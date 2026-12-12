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

// TestCallingLoopCalleeSavedAndNoCallerSavedBackedgeReload verifies that:
//  1. Callee-saved pinned locals (X19..X23) stay in registers across internal
//     calls and loop backedges without [SP] spills or reloads.
//  2. Caller-saved pinned locals that are live before a calling loop but unused
//     inside it are demoted to lsMem at loop entry and NOT reloaded from [SP]
//     on every loop backedge.
//  3. Live callee-saved stLocalReg operands held on the operand stack below a
//     nested internal call are NOT spilled to [SP] and reloaded after the call.
func TestCallingLoopCalleeSavedAndNoCallerSavedBackedgeReload(t *testing.T) {
	// Type 0: (i32, i32, i32) -> (i32)
	// Type 1: (i32, i32, i32, i32, i32, i32, i32, i32) -> (i32)
	typeSec := []byte{
		2,
		0x60, 3, 0x7f, 0x7f, 0x7f, 1, 0x7f,
		0x60, 8, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 1, 0x7f,
	}
	funcSec := []byte{2, 0, 1}

	// func 0: non-inlined calling-loop helper (>48B, has a loop so it does not
	// preserve caller pins, forcing full callee-saved ABI behavior).
	var helper []byte
	helper = append(helper, 0x03, 0x40) // loop
	helper = append(helper,
		0x20, 0x00, 0x20, 0x01, 0x6a, 0x20, 0x02, 0x73, 0x21, 0x01,
		0x20, 0x00, 0x41, 0x01, 0x6b, 0x22, 0x00, 0x0d, 0x00,
	)
	helper = append(helper, 0x0b, 0x20, 0x01, 0x0b)

	// func 1: 8 params p0..p7. p5..p7 are modified BEFORE the loop and used
	// AFTER the loop (caller-saved pins unused inside the loop). Inside the
	// loop, only p0..p3 are used, with a nested call pattern `f(p0, f(p0, p1, p2), p3)`
	// where p0 sits on the operand stack below the inner call.
	var caller []byte
	// Touch p5..p7 before the loop so they are dirty before loop entry.
	for k := byte(5); k <= 7; k++ {
		caller = append(caller, 0x20, k, 0x41, 0x03, 0x6a, 0x21, k)
	}
	caller = append(caller, 0x03, 0x40) // loop
	caller = append(caller,
		0x20, 0x00, // p0 on stack below inner call
		0x20, 0x00, 0x20, 0x01, 0x20, 0x02,
		0x10, 0x00, // inner call 0
		0x20, 0x03,
		0x10, 0x00, // outer call 0
		0x21, 0x01, // p1 = result
		0x20, 0x02, 0x41, 0x01, 0x6b, 0x22, 0x02, 0x0d, 0x00, // p2--; br_if 0
	)
	caller = append(caller, 0x0b)
	// Use p1 + p5 + p6 + p7 after loop so p5..p7 stay live.
	caller = append(caller,
		0x20, 0x01, 0x20, 0x05, 0x6a, 0x20, 0x06, 0x6a, 0x20, 0x07, 0x6a, 0x0b,
	)

	var codeSec []byte
	codeSec = encodeU32(codeSec, 2)
	codeSec = append(codeSec, wasmFuncBody(nil, helper)...)
	codeSec = append(codeSec, wasmFuncBody(nil, caller)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, wasmSection(1, typeSec)...)
	mod = append(mod, wasmSection(3, funcSec)...)
	mod = append(mod, wasmSection(10, codeSec)...)

	m, err := wasm.DecodeModule(mod)
	if err != nil {
		t.Fatalf("wasm.DecodeModule failed: %v", err)
	}
	cm, err := CompileModuleWith(m, CompileOptions{ElideBoundsChecks: true})
	if err != nil {
		t.Fatalf("CompileModuleWith failed: %v", err)
	}
	if cm.CodeImage != nil {
		if cm.CodeImage != nil {
			defer cm.CodeImage.Close()
		}
	}

	fStart := cm.Entry[1]
	fEnd := len(cm.Code)
	lStart, lEnd, ok := findTightestBackBranchLoop(cm.Code, fStart, fEnd)
	if !ok {
		t.Fatalf("failed to locate calling loop in func 1 [%d..%d)", fStart, fEnd)
	}

	spLoads, spStores := 0, 0
	for off := lStart; off < lEnd; off += 4 {
		w := binary.LittleEndian.Uint32(cm.Code[off : off+4])
		if isSPStore(w) {
			spStores++
		}
		if isSPLoad(w) {
			spLoads++
		}
	}
	if spStores != 0 || spLoads != 0 {
		t.Fatalf("calling loop [%d..%d) should have 0 SP loads/stores for callee-saved locals and unused caller-saved pins, got spLoads=%d spStores=%d",
			lStart, lEnd, spLoads, spStores)
	}
}

// TestCalleeSavedABIActiveWithTailCallAndEH verifies Stage 1: modules containing
// return_call or try_table still activate the internal callee-saved ABI so
// calling loops in non-EH functions have zero [SP] spill/reload traffic.
func TestCalleeSavedABIActiveWithTailCallAndEH(t *testing.T) {
	// Type 0: (i32, i32, i32) -> (i32)
	// Type 1: () -> () (tag type)
	typeSec := []byte{
		2,
		0x60, 3, 0x7f, 0x7f, 0x7f, 1, 0x7f,
		0x60, 0, 0,
	}
	funcSec := []byte{3, 0, 0, 0}
	tagSec := []byte{1, 0x00, 1} // 1 tag of type 1

	// func 0: non-inlined helper with a loop
	var helper []byte
	helper = append(helper, 0x03, 0x40)
	helper = append(helper,
		0x20, 0x00, 0x20, 0x01, 0x6a, 0x20, 0x02, 0x73, 0x21, 0x01,
		0x20, 0x00, 0x41, 0x01, 0x6b, 0x22, 0x00, 0x0d, 0x00,
	)
	helper = append(helper, 0x0b, 0x20, 0x01, 0x0b)

	// func 1: calling loop over helper (no EH/tail in this function itself)
	var caller []byte
	caller = append(caller, 0x03, 0x40)
	caller = append(caller,
		0x20, 0x00, 0x20, 0x01, 0x20, 0x02, 0x10, 0x00, 0x21, 0x01,
		0x20, 0x02, 0x41, 0x01, 0x6b, 0x22, 0x02, 0x0d, 0x00,
	)
	caller = append(caller, 0x0b, 0x20, 0x01, 0x0b)

	// func 2: uses return_call and try_table in the same module
	var tailAndEH []byte
	tailAndEH = append(tailAndEH,
		0x02, 0x40, // block
		0x1f, 0x40, 0x01, 0x00, 0x00, 0x00, // try_table (catch 0 0)
		0x20, 0x00, 0x20, 0x01, 0x20, 0x02, 0x12, 0x00, // return_call 0
		0x0b, // end try_table
		0x0b, // end block
		0x20, 0x01, 0x0b,
	)

	var codeSec []byte
	codeSec = encodeU32(codeSec, 3)
	codeSec = append(codeSec, wasmFuncBody(nil, helper)...)
	codeSec = append(codeSec, wasmFuncBody(nil, caller)...)
	codeSec = append(codeSec, wasmFuncBody(nil, tailAndEH)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, wasmSection(1, typeSec)...)
	mod = append(mod, wasmSection(3, funcSec)...)
	mod = append(mod, wasmSection(13, tagSec)...)
	mod = append(mod, wasmSection(10, codeSec)...)

	m, err := wasm.DecodeModule(mod)
	if err != nil {
		t.Fatalf("wasm.DecodeModule failed: %v", err)
	}
	cm, err := CompileModuleWith(m, CompileOptions{ElideBoundsChecks: true})
	if err != nil {
		t.Fatalf("CompileModuleWith failed: %v", err)
	}
	if cm.CodeImage != nil {
		if cm.CodeImage != nil {
			defer cm.CodeImage.Close()
		}
	}

	fStart := cm.Entry[1]
	fEnd := cm.Entry[2]
	lStart, lEnd, ok := findTightestBackBranchLoop(cm.Code, fStart, fEnd)
	if !ok {
		t.Fatalf("failed to locate calling loop in func 1 [%d..%d)", fStart, fEnd)
	}
	spLoads, spStores := 0, 0
	for off := lStart; off < lEnd; off += 4 {
		w := binary.LittleEndian.Uint32(cm.Code[off : off+4])
		if isSPStore(w) {
			spStores++
		}
		if isSPLoad(w) {
			spLoads++
		}
	}
	if spStores != 0 || spLoads != 0 {
		t.Fatalf("calling loop [%d..%d) in module with tail calls + EH should have 0 SP loads/stores, got spLoads=%d spStores=%d",
			lStart, lEnd, spLoads, spStores)
	}
}
