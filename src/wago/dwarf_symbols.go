// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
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
}

type dwarfIndex struct {
	once    sync.Once
	raw     *dwarfSections
	entries []dwarfLineEntry
}

// dwarfRegistry stores optional lazy DWARF symbol tables keyed by *Compiled so
// modules without DWARF sections pay zero memory and zero compile-time overhead.
var dwarfRegistry sync.Map // map[*Compiled]*dwarfIndex

func extractDWARFSections(wasmBytes []byte) *dwarfSections {
	if len(wasmBytes) < 8 {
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
	if c == nil || len(wasmBytes) < 8 {
		return
	}
	ds := extractDWARFSections(wasmBytes)
	if ds.empty() {
		return
	}
	idx := &dwarfIndex{raw: ds}
	dwarfRegistry.Store(c, idx)
	if view := c.executionView(); view != nil && view != c {
		dwarfRegistry.Store(view, idx)
	}
}

func unregisterDWARFForCompiled(c *Compiled) {
	if c == nil {
		return
	}
	dwarfRegistry.Delete(c)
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
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].pc < entries[j].pc
		})
		idx.entries = entries
		idx.raw = nil // release raw section bytes after indexing
	})
}

// LookupSourceLocation resolves a Wasm code-section byte offset to a guest
// source file, line, and column when the compiled module carried embedded
// DWARF debug sections (.debug_info/.debug_abbrev/.debug_line).
func (c *Compiled) LookupSourceLocation(wasmPC uint32) (file string, line int, column int, ok bool) {
	if c == nil {
		return "", 0, 0, false
	}
	rawIdx, found := dwarfRegistry.Load(c)
	if !found {
		return "", 0, 0, false
	}
	idx := rawIdx.(*dwarfIndex)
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
	return e.file, e.line, e.column, true
}
