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

func isBL(word uint32) bool {
	return (word >> 26) == 0x25 // BL imm26
}

func isFPSPStoreOrLoad(word uint32) bool {
	return isSPStackLoadOrStore(word) && (word&(1<<26)) != 0
}

func TestR2P0CalleePreservesFPNoSpillReload(t *testing.T) {
	// Type 0: (i32) -> (i32)   (integer-only helper with a loop!)
	// Type 1: (i32) -> (f32)   (caller with 12 hot f32 locals calling func 0 in a loop)
	typeSec := []byte{
		2,
		0x60, 1, 0x7f, 1, 0x7f,
		0x60, 1, 0x7f, 1, 0x7d,
	}
	funcSec := []byte{2, 0, 1}

	// func 0: loop-free integer-only helper (> T3 inline threshold so it is not inlined and has
	// no loop so NEON auto-vectorizers cannot run; tests calleePreservesFP specifically).
	var helperCode []byte
	helperCode = append(helperCode, 0x20, 0x00) // local.get 0
	for i := 0; i < 260; i++ {
		helperCode = append(helperCode, 0x41, byte((i%30)+3), 0x6c, 0x41, byte((i%30)+7), 0x73) // i32.mul; i32.xor
	}
	helperCode = append(helperCode, 0x0b)

	// func 1: param 0 = n (i32), local 1 = i (i32), locals 2..13 = 12 f32 accumulators
	var callerCode []byte
	callerCode = append(callerCode, 0x03, 0x40) // loop
	// Dirty all 12 FP locals
	for k := 2; k <= 13; k++ {
		callerCode = append(callerCode, 0x20, byte(k), 0x43)
		callerCode = encodeF32(callerCode, 0x3f800000)
		callerCode = append(callerCode, 0x92, 0x21, byte(k))
	}
	// Call integer-only helper func 0!
	callerCode = append(callerCode, 0x20, 0x01, 0x10, 0x00, 0x1a)
	// Read all 12 FP locals again after the call
	for k := 2; k <= 13; k++ {
		callerCode = append(callerCode, 0x20, byte(k), 0x43)
		callerCode = encodeF32(callerCode, 0x3f000000)
		callerCode = append(callerCode, 0x92, 0x21, byte(k))
	}
	// i = i + 1; br_if 0 (i < n)
	callerCode = append(callerCode, 0x20, 0x01, 0x41, 0x01, 0x6a, 0x22, 0x01, 0x20, 0x00, 0x48, 0x0d, 0x00)
	callerCode = append(callerCode, 0x0b)
	callerCode = append(callerCode, 0x20, 0x02, 0x0b)

	var codeSec []byte
	codeSec = encodeU32(codeSec, 2)
	codeSec = append(codeSec, wasmFuncBody([][2]uint32{{1, 0x7f}}, helperCode)...)
	codeSec = append(codeSec, wasmFuncBody([][2]uint32{{1, 0x7f}, {12, 0x7d}}, callerCode)...)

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

	start := cm.Entry[1]
	end := len(cm.Code)
	loopStart, loopEnd, ok := findTightestBackBranchLoop(cm.Code, start, end)
	if !ok {
		t.Fatalf("failed to locate loop in func 1")
	}
	blPos := -1
	fpSpLoads := 0
	fpSpStoresBeforeBL := 0
	for off := loopStart; off <= loopEnd; off += 4 {
		w := binary.LittleEndian.Uint32(cm.Code[off : off+4])
		if isBL(w) && blPos < 0 {
			blPos = off
		}
		if isSPLoad(w) && (w&(1<<26)) != 0 {
			fpSpLoads++
		}
		if blPos < 0 && isSPStore(w) && (w&(1<<26)) != 0 {
			fpSpStoresBeforeBL++
		}
	}
	if blPos < 0 {
		t.Fatalf("expected direct BL inside caller loop")
	}
	if fpSpStoresBeforeBL != 0 || fpSpLoads != 0 {
		t.Fatalf("expected 0 FP SP stores before BL and 0 FP SP reloads after BL, got storesBeforeBL=%d loads=%d",
			fpSpStoresBeforeBL, fpSpLoads)
	}
}
