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

// TestR2P4SmallHelperInlining verifies that small leaf helpers (17..48 Wasm
// bytes) with simple branches, linear-memory loads, or float reg-ABI
// signatures are statically inlined (0 BL instructions in caller), while a
// caller with many calls to an expanded helper respects the per-caller growth
// cap and falls back cleanly to BL.
func TestR2P4SmallHelperInlining(t *testing.T) {
	t.Setenv("WAGO_RAILIR_DISABLE", "1")
	// Helper 0 (i32 -> i32): 19-byte memory-accessing leaf with if/else branch.
	// if (addr < 1024) { return i32.load8_u(addr) + 1 } else { return 0 }
	helperMem := []byte{
		0x20, 0x00, // local.get 0
		0x41, 0x80, 0x08, // i32.const 1024
		0x49,       // i32.lt_u
		0x04, 0x7f, // if (result i32)
		0x20, 0x00, // local.get 0
		0x2d, 0x00, 0x00, // i32.load8_u align=0 offset=0
		0x41, 0x01, // i32.const 1
		0x6a,       // i32.add
		0x05,       // else
		0x41, 0x00, // i32.const 0
		0x0b, // end if
		0x0b, // end func
	}
	if len(helperMem) <= inlineSmallBodyBytes || len(helperMem) > inlineMaxBodyBytes {
		t.Fatalf("test setup: helperMem len=%d, want (%d, %d]", len(helperMem), inlineSmallBodyBytes, inlineMaxBodyBytes)
	}

	// Helper 1 (f64, f64 -> f64): 21-byte float leaf helper with branch.
	// if (a > b) { return a - b } else { return b - a }
	helperFP := []byte{
		0x20, 0x00, // local.get 0
		0x20, 0x01, // local.get 1
		0x64,       // f64.gt
		0x04, 0x7c, // if (result f64)
		0x20, 0x00, // local.get 0
		0x20, 0x01, // local.get 1
		0xa1,       // f64.sub
		0x05,       // else
		0x20, 0x01, // local.get 1
		0x20, 0x00, // local.get 0
		0xa1, // f64.sub
		0x0b, // end if
		0x0b, // end func
	}
	if len(helperFP) <= inlineSmallBodyBytes || len(helperFP) > inlineMaxBodyBytes {
		t.Fatalf("test setup: helperFP len=%d, want (%d, %d]", len(helperFP), inlineSmallBodyBytes, inlineMaxBodyBytes)
	}

	// Caller 2: calls helperMem twice -> must inline both (0 BLs).
	callerMem := []byte{
		0x20, 0x00, // local.get 0
		0x10, 0x00, // call 0
		0x20, 0x00, // local.get 0
		0x41, 0x01, // i32.const 1
		0x6a,       // i32.add
		0x10, 0x00, // call 0
		0x6a, // i32.add
		0x0b, // end
	}

	// Caller 3: calls helperFP once -> must inline (0 BLs).
	callerFP := []byte{
		0x20, 0x00, // local.get 0
		0x20, 0x01, // local.get 1
		0x10, 0x01, // call 1
		0x0b, // end
	}

	// Caller 4: calls helperMem 55 times (> inlineMaxCallerGrowthBytes = 1024) ->
	// must inline up to budget and emit BL for the overflow sites.
	var callerCapped []byte
	callerCapped = append(callerCapped, 0x41, 0x00) // i32.const 0
	for i := 0; i < 55; i++ {
		callerCapped = append(callerCapped, 0x20, 0x00, 0x10, 0x00, 0x6a) // local.get 0; call 0; i32.add
	}
	callerCapped = append(callerCapped, 0x0b)

	typeSec := []byte{
		2,
		0x60, 1, 0x7f, 1, 0x7f, // type 0: (i32) -> i32
		0x60, 2, 0x7c, 0x7c, 1, 0x7c, // type 1: (f64, f64) -> f64
	}
	funcSec := []byte{5, 0, 1, 0, 1, 0}
	memSec := []byte{1, 0x00, 1}

	var codeSec []byte
	codeSec = encodeU32(codeSec, 5)
	codeSec = append(codeSec, wasmFuncBody(nil, helperMem)...)
	codeSec = append(codeSec, wasmFuncBody(nil, helperFP)...)
	codeSec = append(codeSec, wasmFuncBody(nil, callerMem)...)
	codeSec = append(codeSec, wasmFuncBody(nil, callerFP)...)
	codeSec = append(codeSec, wasmFuncBody(nil, callerCapped)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, wasmSection(1, typeSec)...)
	mod = append(mod, wasmSection(3, funcSec)...)
	mod = append(mod, wasmSection(5, memSec)...)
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
		defer cm.CodeImage.Close()
	}

	countBL := func(fnIdx int) int {
		start := int(cm.Entry[fnIdx])
		end := len(cm.Code)
		if fnIdx+1 < len(cm.Entry) {
			end = int(cm.Entry[fnIdx+1])
		}
		bls := 0
		for off := start; off+4 <= end; off += 4 {
			w := binary.LittleEndian.Uint32(cm.Code[off : off+4])
			if w&0xfc000000 == 0x94000000 { // BL imm26
				bls++
			}
		}
		return bls
	}

	if bls := countBL(2); bls != 0 {
		t.Fatalf("callerMem emitted %d BL(s), want 0 (helperMem should be statically inlined)", bls)
	}
	if bls := countBL(3); bls != 0 {
		t.Fatalf("callerFP emitted %d BL(s), want 0 (helperFP should be statically inlined)", bls)
	}
	if bls := countBL(4); bls == 0 || bls >= 55 {
		t.Fatalf("callerCapped emitted %d BL(s), want 0 < bls < 55 (budget cap should inline prefix and call remainder)", bls)
	}
}
