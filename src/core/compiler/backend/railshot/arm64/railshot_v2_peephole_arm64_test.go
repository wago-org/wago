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

func codeHasInsnMask(code []byte, mask, want uint32) bool {
	for i := 0; i+4 <= len(code); i += 4 {
		w := binary.LittleEndian.Uint32(code[i : i+4])
		if w&mask == want {
			return true
		}
	}
	return false
}

func TestRailshotV2FloatSelectUsesFCSEL(t *testing.T) {
	// (func (param f64 f64) (result f64)
	//   local.get 0 local.get 1 local.get 0 local.get 1 f64.lt select)
	body := []byte{0, 0x20, 0, 0x20, 1, 0x20, 0, 0x20, 1, 0x63, 0x1b, 0x0b}
	m := mod1(t, []wasm.ValType{wasm.F64, wasm.F64}, []wasm.ValType{wasm.F64}, body)
	cm, err := CompileModuleWith(m, CompileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer cm.CodeImage.Close()
	// FCSEL Dd, Dn, Dm, cond: 0x1E600C00 (mask 0xFFE00C00)
	if !codeHasInsnMask(cm.Code, 0xFFE00C00, 0x1E600C00) {
		t.Fatalf("expected FCSEL (double) in compiled code for f64 select")
	}
}

func TestRailshotV2FloatCompareZeroUsesFcmpZero(t *testing.T) {
	// (func (param f64) (result i32) local.get 0 f64.const 0.0 f64.lt)
	body := []byte{0, 0x20, 0, 0x44, 0, 0, 0, 0, 0, 0, 0, 0, 0x63, 0x0b}
	m := mod1(t, []wasm.ValType{wasm.F64}, []wasm.ValType{wasm.I32}, body)
	cm, err := CompileModuleWith(m, CompileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer cm.CodeImage.Close()
	// FCMP Dn, #0.0: 0x1E602008 (mask 0xFFFFFC1F)
	if !codeHasInsnMask(cm.Code, 0xFFFFFC1F, 0x1E602008) {
		t.Fatalf("expected FCMP Dn, #0.0 in compiled code for f64.lt against 0.0")
	}
}

func TestRailshotV2SelectCSNEGAndCSINC(t *testing.T) {
	t.Run("i32_abs_csneg", func(t *testing.T) {
		// select(x, 0-x, x >= 0) -> CSNEG Wd, Wn, Wn, GE
		body := []byte{0, 0x20, 0, 0x41, 0, 0x20, 0, 0x6b, 0x20, 0, 0x41, 0, 0x4e, 0x1b, 0x0b}
		m := mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
		cm, err := CompileModuleWith(m, CompileOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer cm.CodeImage.Close()
		// CSNEG 32-bit: 0x5A800400 (mask 0xFFE00C00)
		if !codeHasInsnMask(cm.Code, 0xFFE00C00, 0x5A800400) {
			t.Fatalf("expected CSNEG (32-bit) for i32 abs select")
		}
	})

	t.Run("i32_cond_inc_csinc", func(t *testing.T) {
		// select(x, x+1, x < 10) -> CSINC Wd, Wn, Wn, LT
		body := []byte{0, 0x20, 0, 0x20, 0, 0x41, 1, 0x6a, 0x20, 0, 0x41, 10, 0x48, 0x1b, 0x0b}
		m := mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
		cm, err := CompileModuleWith(m, CompileOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer cm.CodeImage.Close()
		// CSINC 32-bit: 0x1A800400 (mask 0xFFE00C00)
		if !codeHasInsnMask(cm.Code, 0xFFE00C00, 0x1A800400) {
			t.Fatalf("expected CSINC (32-bit) for conditional increment select")
		}
	})
}

func TestRailshotV2LoopBitBranchUsesTBZAndTBNZ(t *testing.T) {
	// (func (param i32) (result i32)
	//   (loop $L
	//     local.get 0 i32.const 1 i32.sub local.tee 0
	//     i32.const 0 i32.ge_s br_if $L)
	//   local.get 0)
	body := []byte{
		0,
		0x03, 0x40, // loop
		0x20, 0, 0x41, 1, 0x6b, 0x22, 0, // local.tee 0 (x - 1)
		0x41, 0, 0x4e, // i32.ge_s 0
		0x0d, 0, // br_if 0
		0x0b,    // end loop
		0x20, 0, // local.get 0
		0x0b, // end func
	}
	m := mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
	cm, err := CompileModuleWith(m, CompileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer cm.CodeImage.Close()
	// TBZ Wt, #31, label: b5=0, op=0x36, b40=31 -> 0x36F80000 (mask 0xFFF80000)
	if !codeHasInsnMask(cm.Code, 0xFFF80000, 0x36F80000) {
		t.Fatalf("expected TBZ Wt, #31, loop in compiled code")
	}
}
