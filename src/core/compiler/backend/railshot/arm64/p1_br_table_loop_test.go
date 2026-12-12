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

// isSPStore reports whether an AArch64 instruction is an unsigned-offset STR
// or STP (GP or FP/SIMD) with base register Rn == SP (31).
func isSPStore(word uint32) bool {
	rn := (word >> 5) & 31
	if rn != 31 {
		return false
	}
	// Unsigned immediate STR (GP or FP): bits [29:27] == 111, bits [25:24] == 01, bit 22 == 0 (store)
	if (word>>27)&7 == 7 && (word>>24)&3 == 1 && ((word>>22)&1) == 0 {
		return true
	}
	// STP: bits [29:27] == 101, bit 25 == 0 (load/store pair, not logical ORR), bit 22 == 0 (store)
	if (word>>27)&7 == 5 && ((word>>25)&1) == 0 && ((word>>22)&1) == 0 {
		return true
	}
	return false
}

func buildP1VMDispatchWasm() []byte {
	// Type 0: (i32) -> (i32)
	typeSec := []byte{1, 0x60, 1, 0x7f, 1, 0x7f}
	funcSec := []byte{2, 0, 0}

	// func 0: cold helper (x) -> x + 7
	coldCode := []byte{0x20, 0x00, 0x41, 0x07, 0x6a, 0x0b}

	// func 1: VM dispatch loop with 10 opcodes + 1 cold call opcode + 6 hot locals
	// param 0 = n (iterations)
	// locals 1..6 = a, b, c, d, pc, op
	var body []byte
	body = append(body, 0x02, 0x40) // block $exit
	body = append(body, 0x03, 0x40) // loop $dispatch
	// if pc >= n: br $exit
	body = append(body, 0x20, 0x05, 0x20, 0x00, 0x4e, 0x0d, 0x01) // local.get 5; local.get 0; i32.ge_s; br_if 1
	// pc = pc + 1; a = a + 1; b = b + 2; c = c + 3; d = d + 4 (dirty 5 pinned locals before br_table!)
	body = append(body, 0x20, 0x05, 0x41, 0x01, 0x6a, 0x22, 0x05)
	body = append(body, 0x41, 0x07, 0x71, 0x21, 0x06) // op = pc & 7
	body = append(body, 0x20, 0x01, 0x41, 0x01, 0x6a, 0x21, 0x01)
	body = append(body, 0x20, 0x02, 0x41, 0x02, 0x6a, 0x21, 0x02)
	body = append(body, 0x20, 0x03, 0x41, 0x03, 0x6a, 0x21, 0x03)
	body = append(body, 0x20, 0x04, 0x41, 0x04, 0x6a, 0x21, 0x04)

	// 8 nested blocks for br_table
	for range 8 {
		body = append(body, 0x02, 0x40)
	}
	body = append(body, 0x20, 0x06) // local.get op
	// br_table 0 1 2 3 4 5 6 7 default=7
	body = append(body, 0x0e, 0x08, 0, 1, 2, 3, 4, 5, 6, 7, 7)

	// Cases 0..6: hot ALU cases, branch back to $dispatch
	for k := 0; k < 7; k++ {
		body = append(body, 0x0b) // end block k
		body = append(body, 0x20, 0x01, 0x20, byte(2+(k%3)), 0x6a, 0x21, 0x01)
		// depth to $dispatch is (7 - k)
		body = append(body, 0x0c, byte(7-k))
	}
	// Case 7: cold call to func 0
	body = append(body, 0x0b) // end block 7
	body = append(body, 0x20, 0x01, 0x10, 0x00, 0x21, 0x01)
	body = append(body, 0x0c, 0x00) // br $dispatch

	body = append(body, 0x0b) // end loop
	body = append(body, 0x0b) // end block $exit
	body = append(body, 0x20, 0x01, 0x20, 0x02, 0x6a, 0x20, 0x03, 0x6a, 0x20, 0x04, 0x6a)
	body = append(body, 0x0b) // end func

	var codeSec []byte
	codeSec = encodeU32(codeSec, 2)
	codeSec = append(codeSec, wasmFuncBody(nil, coldCode)...)
	codeSec = append(codeSec, wasmFuncBody([][2]uint32{{6, 0x7f}}, body)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, wasmSection(1, typeSec)...)
	mod = append(mod, wasmSection(3, funcSec)...)
	mod = append(mod, wasmSection(10, codeSec)...)
	return mod
}

func TestP1BrTableNoEagerSpillBeforeDispatch(t *testing.T) {
	m, err := wasm.DecodeModule(buildP1VMDispatchWasm())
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

	start := cm.Entry[1]
	end := len(cm.Code)
	// Find BR X17 (0xd61f0220)
	const brX17 = uint32(0xd61f0220)
	brPos := -1
	for off := start; off+4 <= end; off += 4 {
		if binary.LittleEndian.Uint32(cm.Code[off:off+4]) == brX17 {
			brPos = off
			break
		}
	}
	if brPos < 0 {
		t.Fatalf("expected jump-table BR X17 in func 1 [%d..%d)", start, end)
	}
	// Check from the loop header up to BR X17: there must be 0 SP stores!
	loopStart, _, ok := findTightestBackBranchLoop(cm.Code, start, end)
	if !ok {
		t.Fatalf("failed to locate VM dispatch loop in func 1 [%d..%d)", start, end)
	}
	windowStart := loopStart
	if windowStart > brPos {
		windowStart = brPos - 4*4
	}
	spStores := 0
	for off := windowStart; off < brPos; off += 4 {
		if isSPStore(binary.LittleEndian.Uint32(cm.Code[off : off+4])) {
			spStores++
		}
	}
	if spStores != 0 {
		t.Fatalf("expected 0 SP stores before br_table BR X17 at %d, got %d", brPos, spStores)
	}
}
