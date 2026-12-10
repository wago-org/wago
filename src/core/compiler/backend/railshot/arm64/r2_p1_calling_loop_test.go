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

func TestR2P1CallingLoopNoHotBrIfOrBackedgeSpills(t *testing.T) {
	// Type 0: (i32) -> (i32)
	// Type 1: (i32) -> (f32)
	typeSec := []byte{
		2,
		0x60, 1, 0x7f, 1, 0x7f,
		0x60, 1, 0x7f, 1, 0x7d,
	}
	funcSec := []byte{3, 0, 0, 1}

	// func 0: integer-only helper with a loop
	var helperCode []byte
	helperCode = append(helperCode, 0x03, 0x40)
	helperCode = append(helperCode, 0x20, 0x01, 0x20, 0x00, 0x6a, 0x21, 0x01)
	helperCode = append(helperCode, 0x20, 0x00, 0x41, 0x01, 0x6b, 0x22, 0x00, 0x0d, 0x00)
	helperCode = append(helperCode, 0x0b, 0x20, 0x01, 0x0b)

	// func 1: calling loop with an inner bounds-check block $fail + 5 dirty pinned GP locals
	// loop $L
	//   block $fail
	//     dirty locals 1..5
	//     if local 1 >= param 0: br_if $fail
	//     local 2 = local 2 + local 3
	//     br $L
	//   end $fail
	//   call 0(local 1); drop
	//   br $L (cold)
	// end $L
	var boundsCode []byte
	boundsCode = append(boundsCode, 0x02, 0x40) // block $exit
	boundsCode = append(boundsCode, 0x03, 0x40) // loop $L
	boundsCode = append(boundsCode, 0x02, 0x40) // block $fail (INSIDE $L!)
	boundsCode = append(boundsCode, 0x20, 0x01, 0x41, 0x01, 0x6a, 0x21, 0x01)
	boundsCode = append(boundsCode, 0x20, 0x02, 0x41, 0x02, 0x6a, 0x21, 0x02)
	boundsCode = append(boundsCode, 0x20, 0x03, 0x41, 0x03, 0x6a, 0x21, 0x03)
	boundsCode = append(boundsCode, 0x20, 0x04, 0x41, 0x04, 0x6a, 0x21, 0x04)
	boundsCode = append(boundsCode, 0x20, 0x05, 0x41, 0x05, 0x6a, 0x21, 0x05)
	// bounds check: local 1 >= param 0 -> br_if $fail (depth 0)
	boundsCode = append(boundsCode, 0x20, 0x01, 0x20, 0x00, 0x4f, 0x0d, 0x00)
	// hot continuation:
	boundsCode = append(boundsCode, 0x20, 0x02, 0x20, 0x03, 0x6a, 0x21, 0x02)
	boundsCode = append(boundsCode, 0x0c, 0x01) // br $L (hot backedge!)
	boundsCode = append(boundsCode, 0x0b)       // end $fail
	// cold path: call helper and exit
	boundsCode = append(boundsCode, 0x20, 0x01, 0x10, 0x00, 0x21, 0x01)
	boundsCode = append(boundsCode, 0x0c, 0x01) // br $exit
	boundsCode = append(boundsCode, 0x0b)       // end $L
	boundsCode = append(boundsCode, 0x0b)       // end $exit
	boundsCode = append(boundsCode, 0x20, 0x01, 0x20, 0x02, 0x6a, 0x0b)

	// func 2: calling loop calling integer-only func 0 with 12 dirty FP locals -> 0 FP SP ops in entire loop!
	var fpLoopCode []byte
	fpLoopCode = append(fpLoopCode, 0x03, 0x40)
	for k := 2; k <= 13; k++ {
		fpLoopCode = append(fpLoopCode, 0x20, byte(k), 0x43)
		fpLoopCode = encodeF32(fpLoopCode, 0x3f800000)
		fpLoopCode = append(fpLoopCode, 0x92, 0x21, byte(k))
	}
	fpLoopCode = append(fpLoopCode, 0x20, 0x01, 0x10, 0x00, 0x1a)
	for k := 2; k <= 13; k++ {
		fpLoopCode = append(fpLoopCode, 0x20, byte(k), 0x43)
		fpLoopCode = encodeF32(fpLoopCode, 0x3f000000)
		fpLoopCode = append(fpLoopCode, 0x92, 0x21, byte(k))
	}
	fpLoopCode = append(fpLoopCode, 0x20, 0x01, 0x41, 0x01, 0x6a, 0x22, 0x01, 0x20, 0x00, 0x48, 0x0d, 0x00)
	fpLoopCode = append(fpLoopCode, 0x0b, 0x20, 0x02, 0x0b)

	var codeSec []byte
	codeSec = encodeU32(codeSec, 3)
	codeSec = append(codeSec, wasmFuncBody([][2]uint32{{1, 0x7f}}, helperCode)...)
	codeSec = append(codeSec, wasmFuncBody([][2]uint32{{5, 0x7f}}, boundsCode)...)
	codeSec = append(codeSec, wasmFuncBody([][2]uint32{{1, 0x7f}, {12, 0x7d}}, fpLoopCode)...)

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
	defer cm.CodeImage.Close()

	// Check func 1: hot loop [loopStart..loopEnd] has 0 SP stores!
	f1Start := cm.Entry[1]
	f1End := cm.Entry[2]
	l1Start, l1End, ok := findTightestBackBranchLoop(cm.Code, f1Start, f1End)
	if !ok {
		t.Fatalf("func 1: failed to find hot loop")
	}
	f1SpStores := 0
	for off := l1Start; off <= l1End; off += 4 {
		if isSPStore(binary.LittleEndian.Uint32(cm.Code[off : off+4])) {
			f1SpStores++
		}
	}
	if f1SpStores != 0 {
		t.Fatalf("func 1 (calling loop with inner bounds-check br_if): expected 0 SP stores on hot path [%d..%d], got %d",
			l1Start, l1End, f1SpStores)
	}

	// Check func 2: entire loop (including backedge!) has 0 FP SP loads/stores!
	f2Start := cm.Entry[2]
	f2End := len(cm.Code)
	l2Start, l2End, ok := findTightestBackBranchLoop(cm.Code, f2Start, f2End)
	if !ok {
		t.Fatalf("func 2: failed to find loop")
	}
	f2FpSpOps := 0
	for off := l2Start; off <= l2End; off += 4 {
		if isFPSPStoreOrLoad(binary.LittleEndian.Uint32(cm.Code[off : off+4])) {
			f2FpSpOps++
		}
	}
	if f2FpSpOps != 0 {
		t.Fatalf("func 2 (register-resident calling loop + calleePreservesFP): expected 0 FP SP ops in entire loop, got %d", f2FpSpOps)
	}
}
