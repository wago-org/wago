// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !wago_lean

package wago

import (
	"bytes"
	"debug/dwarf"
	"io"
	"math"
	goruntime "runtime"
	"sort"
	"sync"
	"unsafe"
)

const (
	maxDWARFSectionBytes = 64 << 20 // 64 MiB cap per extracted DWARF section
	maxDWARFCompileUnits = 65536    // cap visited CUs against crafted OOM DoS
	maxDWARFLineEntries  = 1 << 20  // 1M line entries cap against quadratic/amplification DoS
)

type dwarfFuncOffset struct {
	bodyStart  uint32
	firstInstr uint32
}

type dwarfSections struct {
	abbrev     []byte
	info       []byte
	line       []byte
	str        []byte
	ranges     []byte
	lineStr    []byte
	strOffsets []byte
	addr       []byte
	rngLists   []byte
}

func (ds *dwarfSections) empty() bool {
	return ds == nil || (len(ds.info) == 0 && len(ds.line) == 0)
}

type dwarfLineEntry struct {
	pc     uint64
	file   string
	line   int
	column int
	endSeq bool
}

type dwarfIndex struct {
	once        sync.Once
	keys        [2]uintptr
	raw         *dwarfSections
	funcOffsets []dwarfFuncOffset
	entries     []dwarfLineEntry
}

// dwarfRegistry stores optional lazy DWARF symbol tables keyed by the *Compiled
// pointer address (uintptr) so the global map never pins *Compiled objects
// against garbage collection. Every registered *Compiled has finalizeCompiled
// armed, which runs Close() -> unregisterDWARFForCompiled before its address
// can ever be freed or reused.
var (
	dwarfMu       sync.RWMutex
	dwarfRegistry = map[uintptr]*dwarfIndex{}
)

var dwarfDebugPrefix = []byte(".debug_")

func compiledDWARFKey(c *Compiled) uintptr {
	return uintptr(unsafe.Pointer(c))
}

func extractDWARFSections(wasmBytes []byte) *dwarfSections {
	ds, _ := extractDWARFSectionsAndCodeOffsets(wasmBytes)
	return ds
}

func extractDWARFSectionsAndCodeOffsets(wasmBytes []byte) (*dwarfSections, []dwarfFuncOffset) {
	if len(wasmBytes) < 8 || !bytes.Contains(wasmBytes, dwarfDebugPrefix) {
		return nil, nil
	}
	pos := 8
	var ds *dwarfSections
	var codePayload []byte
	for pos < len(wasmBytes) {
		id := wasmBytes[pos]
		pos++
		size, n := readDwarfULEB32(wasmBytes, pos)
		if n == 0 || uint64(size) > uint64(len(wasmBytes)-(pos+n)) {
			break
		}
		pos += n
		payload := wasmBytes[pos : pos+int(size)]
		pos += int(size)
		if id == 10 { // code section
			codePayload = payload
			continue
		}
		if id != 0 { // custom section only
			continue
		}
		nameLen, nn := readDwarfULEB32(payload, 0)
		if nn == 0 || uint64(nameLen) > uint64(len(payload)-nn) {
			continue
		}
		name := string(payload[nn : nn+int(nameLen)])
		body := payload[nn+int(nameLen):]
		if len(body) > maxDWARFSectionBytes {
			continue
		}
		ensure := func() *dwarfSections {
			if ds == nil {
				ds = &dwarfSections{}
			}
			return ds
		}
		switch name {
		case ".debug_abbrev":
			ensure().abbrev = append([]byte(nil), body...)
		case ".debug_info":
			ensure().info = append([]byte(nil), body...)
		case ".debug_line":
			ensure().line = append([]byte(nil), body...)
		case ".debug_str":
			ensure().str = append([]byte(nil), body...)
		case ".debug_ranges":
			ensure().ranges = append([]byte(nil), body...)
		case ".debug_line_str":
			ensure().lineStr = append([]byte(nil), body...)
		case ".debug_str_offsets":
			ensure().strOffsets = append([]byte(nil), body...)
		case ".debug_addr":
			ensure().addr = append([]byte(nil), body...)
		case ".debug_rnglists":
			ensure().rngLists = append([]byte(nil), body...)
		}
	}
	if ds.empty() {
		return nil, nil
	}
	var funcOffsets []dwarfFuncOffset
	if len(codePayload) > 0 {
		funcOffsets = extractCodeSectionFuncOffsets(codePayload)
	}
	return ds, funcOffsets
}

func extractCodeSectionFuncOffsets(codePayload []byte) []dwarfFuncOffset {
	cnt, pos := readDwarfULEB32(codePayload, 0)
	if pos == 0 || uint64(cnt) > uint64(len(codePayload)-pos) {
		return nil
	}
	offsets := make([]dwarfFuncOffset, 0, cnt)
	for i := uint32(0); i < cnt; i++ {
		bodySize, n := readDwarfULEB32(codePayload, pos)
		if n == 0 || uint64(bodySize) > uint64(len(codePayload)-(pos+n)) {
			break
		}
		bodyStart := pos + n
		firstInstr := bodyStart + skipDwarfLocalsHeader(codePayload[bodyStart:bodyStart+int(bodySize)])
		offsets = append(offsets, dwarfFuncOffset{
			bodyStart:  uint32(bodyStart),
			firstInstr: uint32(firstInstr),
		})
		pos = bodyStart + int(bodySize)
	}
	return offsets
}

func skipDwarfLocalsHeader(body []byte) int {
	decls, pos := readDwarfULEB32(body, 0)
	if pos == 0 {
		return 0
	}
	for i := uint32(0); i < decls; i++ {
		_, n := readDwarfULEB32(body, pos)
		if n == 0 {
			return 0
		}
		pos += n
		if pos >= len(body) {
			return 0
		}
		vt := body[pos]
		pos++
		if vt == 0x63 || vt == 0x64 {
			if pos < len(body) && body[pos] == 0x62 {
				pos++
			}
			_, hn := readDwarfSLEB33(body, pos)
			if hn == 0 {
				return 0
			}
			pos += hn
		}
	}
	return pos
}

func readDwarfULEB32(data []byte, pos int) (uint32, int) {
	var r uint32
	var shift uint
	for i := 0; i < 5 && pos+i < len(data); i++ {
		b := data[pos+i]
		if i == 4 && b > 0x0f {
			return 0, 0
		}
		r |= uint32(b&0x7f) << shift
		if b&0x80 == 0 {
			return r, i + 1
		}
		shift += 7
	}
	return 0, 0
}

func readDwarfSLEB33(data []byte, pos int) (int64, int) {
	var r int64
	var shift uint
	for i := 0; i < 5 && pos+i < len(data); i++ {
		b := data[pos+i]
		r |= int64(b&0x7f) << shift
		shift += 7
		if b&0x80 == 0 {
			if shift < 64 && b&0x40 != 0 {
				r |= -1 << shift
			}
			return r, i + 1
		}
	}
	return 0, 0
}

func registerDWARFForCompiled(c *Compiled, wasmBytes []byte) {
	if !nameSectionForImage || c == nil || len(wasmBytes) < 8 {
		return
	}
	ds, funcOffsets := extractDWARFSectionsAndCodeOffsets(wasmBytes)
	if ds.empty() {
		return
	}
	// Break the directLazyState preallocLazy -> mappingOwner -> c cycle on
	// DWARF-bearing modules so Go's finalizer on c can fire when c becomes
	// unreachable without an explicit Close().
	if memo := c.loadValidateMemo(); memo != nil {
		if pre := memo.preallocLazy.Swap(nil); pre != nil {
			pre.lazy.mappingOwner = nil
		}
	}

	// Ensure finalizeCompiled is active on c so dwarfRegistry never leaks
	// if c is garbage-collected without an explicit Close().
	c.ensureCodeCache()
	cc := c.codeCache
	cc.mu.Lock()
	if indexes := c.loadCompileIndexes(); indexes != nil && indexes.pendingFinalizer != nil {
		owner := indexes.pendingFinalizer
		indexes.pendingFinalizer = nil
		goruntime.SetFinalizer(owner, finalizeCompiled)
	}
	cc.mu.Unlock()

	k1 := compiledDWARFKey(c)
	var k2 uintptr
	if view := c.executionView(); view != nil && view != c {
		k2 = compiledDWARFKey(view)
	}
	idx := &dwarfIndex{
		keys:        [2]uintptr{k1, k2},
		raw:         ds,
		funcOffsets: funcOffsets,
	}
	dwarfMu.Lock()
	dwarfRegistry[k1] = idx
	if k2 != 0 {
		dwarfRegistry[k2] = idx
	}
	dwarfMu.Unlock()
	goruntime.KeepAlive(c)
}

func unregisterDWARFForCompiled(c *Compiled) {
	if !nameSectionForImage || c == nil {
		return
	}
	removeKey := func(k uintptr) {
		if k == 0 {
			return
		}
		if idx := dwarfRegistry[k]; idx != nil {
			for _, rk := range idx.keys {
				if rk != 0 {
					delete(dwarfRegistry, rk)
				}
			}
		}
		delete(dwarfRegistry, k)
	}
	dwarfMu.Lock()
	removeKey(compiledDWARFKey(c))
	if view := c.executionView(); view != nil && view != c {
		removeKey(compiledDWARFKey(view))
	}
	dwarfMu.Unlock()
	goruntime.KeepAlive(c)
}

func (idx *dwarfIndex) parse() {
	idx.once.Do(func() {
		raw := idx.raw
		idx.raw = nil // always release raw section bytes after parse attempt
		if raw == nil || len(raw.info) == 0 || len(raw.abbrev) == 0 || len(raw.line) == 0 {
			return
		}
		data, err := dwarf.New(raw.abbrev, nil, nil, raw.info, raw.line, nil, raw.ranges, raw.str)
		if err != nil {
			return
		}
		if len(raw.lineStr) > 0 {
			_ = data.AddSection(".debug_line_str", raw.lineStr)
		}
		if len(raw.strOffsets) > 0 {
			_ = data.AddSection(".debug_str_offsets", raw.strOffsets)
		}
		if len(raw.addr) > 0 {
			_ = data.AddSection(".debug_addr", raw.addr)
		}
		if len(raw.rngLists) > 0 {
			_ = data.AddSection(".debug_rnglists", raw.rngLists)
		}
		var entries []dwarfLineEntry
		seenStmtLists := make(map[int64]struct{}, 8)
		cuCount := 0
		r := data.Reader()
		for cuCount < maxDWARFCompileUnits && len(entries) < maxDWARFLineEntries {
			entry, err := r.Next()
			if err != nil || entry == nil {
				break
			}
			if entry.Tag != dwarf.TagCompileUnit {
				r.SkipChildren()
				continue
			}
			cuCount++
			if off, ok := entry.Val(dwarf.AttrStmtList).(int64); ok {
				if _, dup := seenStmtLists[off]; dup {
					r.SkipChildren()
					continue
				}
				seenStmtLists[off] = struct{}{}
			}
			lr, err := data.LineReader(entry)
			if err != nil || lr == nil {
				r.SkipChildren()
				continue
			}
			var le dwarf.LineEntry
			for len(entries) < maxDWARFLineEntries {
				if err := lr.Next(&le); err != nil {
					if err == io.EOF {
						break
					}
					break
				}
				if le.EndSequence || le.File == nil || le.File.Name == "" || le.Line <= 0 {
					// Emit an explicit unmapped barrier for EndSequence AND line==0
					// entries so prior source locations never bleed into synthetic
					// compiler-generated code ranges.
					entries = append(entries, dwarfLineEntry{
						pc:     le.Address,
						endSeq: true,
					})
					continue
				}
				entries = append(entries, dwarfLineEntry{
					pc:     le.Address,
					file:   le.File.Name,
					line:   le.Line,
					column: le.Column,
				})
			}
			r.SkipChildren()
		}
		sort.SliceStable(entries, func(i, j int) bool {
			if entries[i].pc != entries[j].pc {
				return entries[i].pc < entries[j].pc
			}
			// Non-endSeq entries at the exact same PC sort after endSeq from a prior sequence.
			return entries[i].endSeq && !entries[j].endSeq
		})
		idx.entries = entries
	})
}

func (idx *dwarfIndex) lookupPC(wasmPC uint32) (file string, line int, column int, ok bool) {
	idx.parse()
	if len(idx.entries) == 0 {
		return "", 0, 0, false
	}
	target := uint64(wasmPC)
	pos := sort.Search(len(idx.entries), func(i int) bool {
		return idx.entries[i].pc > target
	})
	if pos == 0 {
		return "", 0, 0, false
	}
	e := idx.entries[pos-1]
	if e.endSeq {
		return "", 0, 0, false
	}
	return e.file, e.line, e.column, true
}

func (c *Compiled) lookupFuncSourceLocation(localFuncIdx int) (file string, line int, column int, ok bool) {
	if !nameSectionForImage || c == nil || localFuncIdx < 0 {
		return "", 0, 0, false
	}
	dwarfMu.RLock()
	idx, found := dwarfRegistry[compiledDWARFKey(c)]
	dwarfMu.RUnlock()
	goruntime.KeepAlive(c)
	if !found || idx == nil {
		return "", 0, 0, false
	}
	if localFuncIdx < len(idx.funcOffsets) {
		fo := idx.funcOffsets[localFuncIdx]
		if f, l, col, hit := idx.lookupPC(fo.firstInstr); hit {
			return f, l, col, true
		}
		if fo.bodyStart != fo.firstInstr {
			if f, l, col, hit := idx.lookupPC(fo.bodyStart); hit {
				return f, l, col, true
			}
		}
	}
	return "", 0, 0, false
}

// LookupSourceLocation resolves a Wasm code-section byte offset to a guest
// source file, line, and column when the compiled module carried embedded
// DWARF debug sections (.debug_info/.debug_abbrev/.debug_line).
func (c *Compiled) LookupSourceLocation(wasmPC uint32) (file string, line int, column int, ok bool) {
	if !nameSectionForImage || c == nil {
		return "", 0, 0, false
	}
	dwarfMu.RLock()
	idx, found := dwarfRegistry[compiledDWARFKey(c)]
	dwarfMu.RUnlock()
	goruntime.KeepAlive(c)
	if !found || idx == nil {
		return "", 0, 0, false
	}
	return idx.lookupPC(wasmPC)
}

// lookupTrapSourceLocation translates a function-body-relative trap PC into a
// Wasm code-section-relative DWARF offset before consulting the line table.
func (c *Compiled) lookupTrapSourceLocation(funcIdx, bodyPC uint32) (file string, line, col int, ok bool) {
	if !nameSectionForImage || c == nil {
		return "", 0, 0, false
	}
	dwarfMu.RLock()
	idx, found := dwarfRegistry[compiledDWARFKey(c)]
	dwarfMu.RUnlock()
	goruntime.KeepAlive(c)
	if !found || idx == nil {
		return "", 0, 0, false
	}
	if len(idx.funcOffsets) != 0 {
		localIdx := int(funcIdx) - c.NumImports
		if localIdx >= 0 && localIdx < len(idx.funcOffsets) {
			sum := uint64(idx.funcOffsets[localIdx].bodyStart) + uint64(bodyPC)
			if sum <= math.MaxUint32 {
				return idx.lookupPC(uint32(sum))
			}
			return "", 0, 0, false
		}
	}
	return idx.lookupPC(bodyPC)
}
