// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"encoding/binary"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// foldReadOnlyDataLoads folds constant-address linear-memory loads (`OpLoad`
// with `OpConstI32` address) directly into immediate constants when the module
// has a single private, unexported, unimported, store-free memory (proven
// read-only `.rodata` across the entire module via CalleeClobbers or scan).
//
//go:noinline
func (f *Func) foldReadOnlyDataLoads(m *wasm.Module, memReadOnly bool) bool {
	if !memReadOnly || m == nil || f.MemAddr64 || f.OpFlags&FlagLoad == 0 ||
		len(m.Memories) != 1 || len(m.Data) == 0 || len(f.Nodes) == 0 {
		return false
	}
	// Resolve constant-offset active data segments once for this function.
	type dataSpan struct {
		start uint64
		bytes []byte
	}
	var spans []dataSpan
	for i := range m.Data {
		d := &m.Data[i]
		if d.Mode.Kind != wasm.DataActive || d.Mode.Mem != 0 || len(d.Init) == 0 {
			continue
		}
		off, ok := evalConstI32Expr(&d.Mode.Offset)
		if !ok {
			return false // non-constant data offset could overlap any address
		}
		spans = append(spans, dataSpan{start: uint64(off), bytes: d.Init})
	}
	if len(spans) == 0 {
		return false
	}

	readBytes := func(addr uint64, sz uint64) ([8]byte, bool) {
		var buf [8]byte
		if sz == 0 || sz > 8 || addr+sz > f.MemMinBytes {
			return buf, false
		}
		// Later active segments overwrite earlier ones (Wasm instantiation order).
		for b := uint64(0); b < sz; b++ {
			pos := addr + b
			var val byte
			for si := len(spans) - 1; si >= 0; si-- {
				sp := spans[si]
				if pos >= sp.start && pos < sp.start+uint64(len(sp.bytes)) {
					val = sp.bytes[pos-sp.start]
					break
				}
			}
			buf[b] = val
		}
		return buf, true
	}

	changed := false
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead || nd.Op != OpLoad || (nd.Sub&MemFlagMask) != 0 || nd.Arg0 == NoVal || int(nd.Arg0) >= len(f.Nodes) {
			continue
		}
		an := &f.Nodes[nd.Arg0]
		if an.Op != OpConstI32 {
			continue
		}
		sub := nd.Sub &^ MemFlagMask
		sz := uint64(MemSizeBytes(sub))
		if sz == 0 || sz > 8 {
			continue
		}
		effAddr := uint64(uint32(an.Imm64)) + uint64(nd.Imm32)
		buf, ok := readBytes(effAddr, sz)
		if !ok {
			continue
		}
		var imm uint64
		var cOp Op
		switch sub {
		case MemI8U:
			imm, cOp = uint64(buf[0]), OpConstI32
		case MemI8S:
			imm, cOp = uint64(uint32(int32(int8(buf[0])))), OpConstI32
		case MemI16U:
			imm, cOp = uint64(binary.LittleEndian.Uint16(buf[:2])), OpConstI32
		case MemI16S:
			imm, cOp = uint64(uint32(int32(int16(binary.LittleEndian.Uint16(buf[:2]))))), OpConstI32
		case MemI32:
			imm, cOp = uint64(binary.LittleEndian.Uint32(buf[:4])), OpConstI32
		case MemI32U:
			imm, cOp = uint64(binary.LittleEndian.Uint32(buf[:4])), OpConstI64
		case MemI32S:
			imm, cOp = uint64(int64(int32(binary.LittleEndian.Uint32(buf[:4])))), OpConstI64
		case MemI64:
			imm, cOp = binary.LittleEndian.Uint64(buf[:8]), OpConstI64
		case MemF32:
			imm, cOp = uint64(binary.LittleEndian.Uint32(buf[:4])), OpConstF32
		case MemF64:
			imm, cOp = binary.LittleEndian.Uint64(buf[:8]), OpConstF64
		default:
			continue
		}
		nd.Op = cOp
		nd.Sub = 0
		nd.Flags = 0
		nd.Arg0 = NoVal
		nd.Arg1 = NoVal
		nd.Arg2 = NoVal
		nd.Imm32 = 0
		nd.Imm64 = imm
		changed = true
	}
	return changed
}

func evalConstI32Expr(e *wasm.Expr) (uint32, bool) {
	if e == nil {
		return 0, false
	}
	if len(e.BodyBytes) > 0 {
		r := wasm.NewReader(e.BodyBytes)
		op, err := r.Byte()
		if err != nil || op != 0x41 { // i32.const
			return 0, false
		}
		v, err := r.I32()
		if err != nil {
			return 0, false
		}
		end, err := r.Byte()
		if err != nil || end != 0x0b || r.HasNext() {
			return 0, false
		}
		return uint32(v), true
	}
	if len(e.Instrs) == 1 && e.Instrs[0].Kind == wasm.InstrI32Const {
		return uint32(e.Instrs[0].I32), true
	}
	return 0, false
}
