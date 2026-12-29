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
	"sort"
	"sync"
)

type dwarfSections struct {
	abbrev []byte
	info   []byte
	line   []byte
	str    []byte
	ranges []byte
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
	once    sync.Once
	raw     *dwarfSections
	entries []dwarfLineEntry
}

// dwarfRegistry stores optional lazy DWARF symbol tables keyed by *Compiled so
// modules without DWARF sections pay zero memory and zero compile-time overhead.
var (
	dwarfMu       sync.RWMutex
	dwarfRegistry = map[*Compiled]*dwarfIndex{}
)

var dwarfDebugPrefix = []byte(".debug_")

func extractDWARFSections(wasmBytes []byte) *dwarfSections {
	if len(wasmBytes) < 8 || !bytes.Contains(wasmBytes, dwarfDebugPrefix) {
		return nil
	}
	pos := 8
	var ds *dwarfSections
	for pos < len(wasmBytes) {
		id := wasmBytes[pos]
		pos++
		size, n := readDwarfULEB32(wasmBytes, pos)
		if n == 0 || pos+n+int(size) > len(wasmBytes) {
			break
		}
		pos += n
		payload := wasmBytes[pos : pos+int(size)]
		pos += int(size)
		if id != 0 { // custom section only
			continue
		}
		nameLen, nn := readDwarfULEB32(payload, 0)
		if nn == 0 || nn+int(nameLen) > len(payload) {
			continue
		}
		name := string(payload[nn : nn+int(nameLen)])
		body := payload[nn+int(nameLen):]
		switch name {
		case ".debug_abbrev":
			if ds == nil {
				ds = &dwarfSections{}
			}
			ds.abbrev = append([]byte(nil), body...)
		case ".debug_info":
			if ds == nil {
				ds = &dwarfSections{}
			}
			ds.info = append([]byte(nil), body...)
		case ".debug_line":
			if ds == nil {
				ds = &dwarfSections{}
			}
			ds.line = append([]byte(nil), body...)
		case ".debug_str":
			if ds == nil {
				ds = &dwarfSections{}
			}
			ds.str = append([]byte(nil), body...)
		case ".debug_ranges":
			if ds == nil {
				ds = &dwarfSections{}
			}
			ds.ranges = append([]byte(nil), body...)
		}
	}
	return ds
}

func readDwarfULEB32(data []byte, pos int) (uint32, int) {
	var r uint32
	var shift uint
	for i := 0; i < 5 && pos+i < len(data); i++ {
		b := data[pos+i]
		r |= uint32(b&0x7f) << shift
		if b&0x80 == 0 {
			return r, i + 1
		}
		shift += 7
	}
	return 0, 0
}

func registerDWARFForCompiled(c *Compiled, wasmBytes []byte) {
	if !nameSectionForImage || c == nil || len(wasmBytes) < 8 {
		return
	}
	ds := extractDWARFSections(wasmBytes)
	if ds.empty() {
		return
	}
	idx := &dwarfIndex{raw: ds}
	dwarfMu.Lock()
	dwarfRegistry[c] = idx
	if view := c.executionView(); view != nil && view != c {
		dwarfRegistry[view] = idx
	}
	dwarfMu.Unlock()
}

func unregisterDWARFForCompiled(c *Compiled) {
	if !nameSectionForImage || c == nil {
		return
	}
	dwarfMu.Lock()
	delete(dwarfRegistry, c)
	if view := c.executionView(); view != nil && view != c {
		delete(dwarfRegistry, view)
	}
	dwarfMu.Unlock()
}

func (idx *dwarfIndex) parse() {
	idx.once.Do(func() {
		if idx.raw == nil || len(idx.raw.info) == 0 || len(idx.raw.abbrev) == 0 || len(idx.raw.line) == 0 {
			return
		}
		data, err := dwarf.New(idx.raw.abbrev, nil, nil, idx.raw.info, idx.raw.line, nil, idx.raw.ranges, idx.raw.str)
		if err != nil {
			return
		}
		var entries []dwarfLineEntry
		r := data.Reader()
		for {
			entry, err := r.Next()
			if err != nil || entry == nil {
				break
			}
			if entry.Tag != dwarf.TagCompileUnit {
				r.SkipChildren()
				continue
			}
			lr, err := data.LineReader(entry)
			if err != nil || lr == nil {
				r.SkipChildren()
				continue
			}
			var le dwarf.LineEntry
			for {
				if err := lr.Next(&le); err != nil {
					if err == io.EOF {
						break
					}
					break
				}
				if le.EndSequence {
					entries = append(entries, dwarfLineEntry{
						pc:     le.Address,
						endSeq: true,
					})
					continue
				}
				if le.File == nil || le.File.Name == "" || le.Line <= 0 {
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
		idx.raw = nil // release raw section bytes after indexing
	})
}

// LookupSourceLocation resolves a Wasm code-section byte offset to a guest
// source file, line, and column when the compiled module carried embedded
// DWARF debug sections (.debug_info/.debug_abbrev/.debug_line).
func (c *Compiled) LookupSourceLocation(wasmPC uint32) (file string, line int, column int, ok bool) {
	if !nameSectionForImage || c == nil {
		return "", 0, 0, false
	}
	dwarfMu.RLock()
	idx, found := dwarfRegistry[c]
	dwarfMu.RUnlock()
	if !found || idx == nil {
		return "", 0, 0, false
	}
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
