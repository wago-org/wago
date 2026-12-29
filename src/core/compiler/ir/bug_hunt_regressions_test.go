// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package ir

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestLowerBrTableUnreachablePolymorphicHeterogeneousLabels(t *testing.T) {
	// (func (result i32)
	//   (block (result i32)
	//     (block (result f32)
	//       unreachable
	//       br_table 0 1)
	//     drop
	//     i32.const 7))
	body := []byte{
		0x02, 0x7f, // block (result i32)
		0x02, 0x7d, // block (result f32)
		0x00,                   // unreachable
		0x0e, 0x01, 0x00, 0x01, // br_table [0] default=1
		0x0b,       // end inner
		0x1a,       // drop f32
		0x41, 0x07, // i32.const 7
		0x0b, // end outer
		0x0b, // end func
	}
	m := &wasm.Module{
		Types:     []wasm.RecType{{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Results: []wasm.ValType{wasm.I32}}}}}},
		FuncTypes: []wasm.TypeIdx{{Index: 0}},
		Code:      []wasm.Func{{BodyBytes: body}},
	}
	im, err := BuildModule(m)
	if err != nil {
		t.Fatalf("BuildModule unreachable polymorphic br_table: %v", err)
	}
	if err := VerifyModule(im); err != nil {
		t.Fatalf("VerifyModule unreachable polymorphic br_table: %v", err)
	}

	// Conflicting concrete stack suffix in unreachable code must still be rejected:
	// (block (result i32) (block (result f32) unreachable i32.const 1 i32.const 0 br_table 0 1) ...)
	badConcrete := []byte{
		0x02, 0x7f,
		0x02, 0x7d,
		0x00,
		0x41, 0x01, // concrete i32 argument
		0x41, 0x00, // br_table index
		0x0e, 0x01, 0x00, 0x01,
		0x0b,
		0x1a,
		0x41, 0x07,
		0x0b,
		0x0b,
	}
	m.Code[0].BodyBytes = badConcrete
	if _, err := BuildModule(m); err == nil {
		t.Fatal("BuildModule accepted conflicting concrete argument for unreachable br_table")
	}
}

func TestSameTypesMatchesShortAndLongFuncRef(t *testing.T) {
	shortFuncRef := wasm.FuncRef
	longFuncRef := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapFunc), false))
	if !sameTypes([]wasm.ValType{shortFuncRef}, []wasm.ValType{longFuncRef}) {
		t.Fatal("sameTypes rejected equivalent funcref vs (ref null func)")
	}

	// Module with structurally identical function types using shorthand funcref
	// vs explicit (ref null func) shares canonical type ID 0; VerifyModule must
	// accept both via sameTypes.
	m := &wasm.Module{
		Types: []wasm.RecType{
			{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{shortFuncRef}}}}},
			{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{longFuncRef}}}}},
			{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Results: []wasm.ValType{wasm.I32}}}}},
		},
		FuncTypes: []wasm.TypeIdx{{Index: 2}},
		Code:      []wasm.Func{{BodyBytes: []byte{0x41, 0x01, 0x0b}}},
	}
	im, err := BuildModule(m)
	if err != nil {
		t.Fatalf("BuildModule short/long funcref types: %v", err)
	}
	if err := VerifyModule(im); err != nil {
		t.Fatalf("VerifyModule rejected equivalent short/long funcref types: %v", err)
	}
}
