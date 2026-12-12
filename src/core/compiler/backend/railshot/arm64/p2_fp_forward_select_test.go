// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"encoding/binary"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func isSPLoad(word uint32) bool {
	rn := (word >> 5) & 31
	if rn != 31 {
		return false
	}
	// Unsigned immediate LDR (GP or FP): bits [29:27] == 111, bits [25:24] == 01, bit 22 == 1 (load)
	return (word>>27)&7 == 7 && (word>>24)&3 == 1 && ((word>>22)&1) == 1
}

func isLiteralPoolFPLoad(word uint32) bool {
	// LDR St/Dt, label (PC-relative literal): bits [31:24] == 0x1c (S) or 0x5c (D)
	top := word >> 24
	return top == 0x1c || top == 0x5c
}

func TestP2FloatSelectDedupAndFPFrameForward(t *testing.T) {
	// Build a module with:
	// func 0: select(f32.const 3.25, local.get 0, f32.gt(local.get 0, f32.const 3.25))
	//         -> expects at most 1 literal-pool FP load.
	// func 1: 40 f32 locals (so locals 30, 31 are unpinned beyond the 15-pin call-free cap);
	//         touches locals 0..19 repeatedly so 0..19 win the pins, then does:
	//         local.set 30(f32.add(param 0, 1.0)); local.set 31(f32.add(param 0, 2.0));
	//         select(local.get 30, local.get 31, f32.gt(local.get 30, local.get 31))
	//         -> expects <= 2 SP FP loads for the select (and 0 reload for back-to-back local.set; local.get).
	typeSec := []byte{
		1,
		0x60, 1, 0x7d, 1, 0x7d, // (f32) -> (f32)
	}
	funcSec := []byte{3, 0, 0, 0}

	// func 0: clamp against f32.const 3.25 (0x40500000 - non-FMOV-imm8? Use 1.2345679 = 0x3f9e0652!)
	var code0 []byte
	code0 = append(code0, 0x43)
	code0 = encodeF32(code0, 0x3f9e0652)
	code0 = append(code0, 0x20, 0x00)
	code0 = append(code0, 0x20, 0x00, 0x43)
	code0 = encodeF32(code0, 0x3f9e0652)
	code0 = append(code0, 0x5e, 0x1b, 0x0b) // f32.gt; select; end

	// func 1: back-to-back local.set; local.get on an unpinned f32 local (local 30)
	// Keep locals 1..20 hotter than local 30 by touching them 5x each.
	var code1 []byte
	for i := 1; i <= 20; i++ {
		for range 5 {
			code1 = append(code1, 0x20, byte(i), 0x20, 0x00, 0x92, 0x21, byte(i))
		}
	}
	// local.set 30; local.get 30; f32.sqrt (back-to-back set->get, materialized immediately!)
	code1 = append(code1, 0x20, 0x00, 0x20, 0x01, 0x92, 0x21, 30)
	code1 = append(code1, 0x20, 30, 0x91, 0x0b)

	// func 2: select(local.get 30, local.get 31, f32.gt(local.get 30, local.get 31)) with unpinned 30, 31
	var code2 []byte
	for i := 1; i <= 20; i++ {
		for range 5 {
			code2 = append(code2, 0x20, byte(i), 0x20, 0x00, 0x92, 0x21, byte(i))
		}
	}
	code2 = append(code2, 0x20, 0x00, 0x20, 0x01, 0x92, 0x21, 30)
	code2 = append(code2, 0x20, 0x00, 0x20, 0x02, 0x93, 0x21, 31)
	code2 = append(code2, 0x20, 30, 0x20, 31, 0x20, 30, 0x20, 31, 0x5e, 0x1b, 0x0b)

	var codeSec []byte
	codeSec = encodeU32(codeSec, 3)
	codeSec = append(codeSec, wasmFuncBody(nil, code0)...)
	codeSec = append(codeSec, wasmFuncBody([][2]uint32{{35, 0x7d}}, code1)...)
	codeSec = append(codeSec, wasmFuncBody([][2]uint32{{35, 0x7d}}, code2)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, wasmSection(1, typeSec)...)
	mod = append(mod, wasmSection(3, funcSec)...)
	mod = append(mod, wasmSection(10, codeSec)...)

	m, err := wasm.DecodeModule(mod)
	if err != nil {
		t.Fatalf("wasm.DecodeModule failed: %v", err)
	}
	cm, err := CompileModule(m)
	if err != nil {
		t.Fatalf("CompileModule failed: %v", err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}

	// Check func 0: at most 1 literal-pool FP load in the internal entry body
	f0Start := cm.InternalEntry[0]
	f0End := cm.Entry[1]
	litLoads := 0
	for off := f0Start; off+4 <= f0End; off += 4 {
		if isLiteralPoolFPLoad(binary.LittleEndian.Uint32(cm.Code[off : off+4])) {
			litLoads++
		}
	}
	if litLoads > 1 {
		t.Fatalf("func 0 (select with f32.const): expected <= 1 literal-pool load, got %d", litLoads)
	}

	// Check func 1: 0 SP FP loads for local 30 (forwarded from the immediately preceding store!)
	// Note: locals 1..15 are pinned, 16..20 are unpinned so they have SP loads earlier,
	// so check the tail (last 6 instructions before RET) has 0 SP FP loads.
	f1Start := cm.InternalEntry[1]
	f1End := cm.Entry[2]
	retPos := -1
	for off := f1Start; off+4 <= f1End; off += 4 {
		if binary.LittleEndian.Uint32(cm.Code[off:off+4]) == 0xd65f03c0 { // RET
			retPos = off
			break
		}
	}
	if retPos < 0 {
		t.Fatalf("func 1: RET not found")
	}
	// Check after the last FP SP store before RET (the STR for local 30): should be 0 SP FP loads of that same slot!
	tailStart := f1Start
	var storeImm uint32
	for off := f1Start; off < retPos; off += 4 {
		w := binary.LittleEndian.Uint32(cm.Code[off : off+4])
		if (w & 0xffc003e0) == 0xbd0003e0 { // STR St, [SP, #imm]
			tailStart = off + 4
			storeImm = (w >> 10) & 0xfff
		}
	}
	fpSpLoadsInTail := 0
	for off := tailStart; off < retPos; off += 4 {
		w := binary.LittleEndian.Uint32(cm.Code[off : off+4])
		if (w&0xffc003e0) == 0xbd4003e0 && ((w>>10)&0xfff) == storeImm { // LDR St, [SP, #sameImm]
			fpSpLoadsInTail++
		}
	}
	if fpSpLoadsInTail != 0 {
		t.Fatalf("func 1 (back-to-back local.set; local.get unpinned f32): expected 0 FP SP loads in tail, got %d", fpSpLoadsInTail)
	}

	// Check func 2: around FCSEL, at most 2 FP SP loads (not 4!)
	f2Start := cm.InternalEntry[2]
	f2End := len(cm.Code)
	fcselPos := -1
	for off := f2Start; off+4 <= f2End; off += 4 {
		w := binary.LittleEndian.Uint32(cm.Code[off : off+4])
		// FCSEL: bits [31:24]==0x1e, bit 21==1, bits [11:10]==0b11
		if (w>>24) == 0x1e && (w&(1<<21)) != 0 && ((w>>10)&3) == 3 {
			fcselPos = off
			break
		}
	}
	if fcselPos < 0 {
		t.Fatalf("func 2: FCSEL not found")
	}
	winStart := fcselPos - 8*4
	if winStart < f2Start {
		winStart = f2Start
	}
	selectSpLoads := 0
	for off := winStart; off < fcselPos; off += 4 {
		w := binary.LittleEndian.Uint32(cm.Code[off : off+4])
		if isSPLoad(w) && (w&(1<<26)) != 0 {
			selectSpLoads++
		}
	}
	if selectSpLoads > 2 {
		t.Fatalf("func 2 (select on unpinned f32 locals): expected <= 2 FP SP loads before FCSEL, got %d", selectSpLoads)
	}
}
