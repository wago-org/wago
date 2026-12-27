// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package frontend

import (
	"testing"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestValidatedFuncAcceptedDoesNotBypassDetailedAdmission(t *testing.T) {
	core3GC := AllFeatures()
	core3GC.GCStructProducts = true
	core3GC.GCArrayProducts = true
	core3GC.GCI31Products = true
	core3GC.ReferenceTypes = true
	core3GC.TypedFunctionReferences = true
	core3GC.WideArithmetic = false
	core3GC.Threads = false
	core3GC.ExceptionHandling = false
	core3GC.ExceptionReferences = false
	core3GC.StackSwitching = false

	t.Run("wide arithmetic rejected despite all GC products enabled", func(t *testing.T) {
		if buildfeatures.WideArithmetic == 0 {
			t.Skip("wide-arithmetic disabled in build")
		}
		// (func (param i64 i64 i64 i64) (result i64 i64) local.get 0..3 i64.add128)
		body := []byte{0x20, 0x00, 0x20, 0x01, 0x20, 0x02, 0x20, 0x03, 0xfc, 0x13, 0x0b}
		data := wasmtest.Module(
			wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I64, wasm.I64, wasm.I64, wasm.I64}, []wasm.ValType{wasm.I64, wasm.I64}))),
			wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
			wasmtest.Section(10, wasmtest.Vec(wasmtest.Code(body))),
		)
		dm, err := wasm.DecodeModuleByteBacked(data)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		var analysis wasm.ValidatedModuleAnalysis
		if err := wasm.ValidateModuleWithAnalysis(dm.Module, wasm.ValidationFeatures{}, 1, wasm.ValidationLimits{}, &analysis); err != nil {
			t.Fatalf("validate: %v", err)
		}
		if err := RejectUnsupportedWithFeaturesFactsAndValidation(dm.Module, core3GC, nil, &analysis); err == nil {
			t.Fatal("wide-arithmetic bypassed admission with core3GC features")
		}
	})

	t.Run("ref.null exn rejected despite all GC products enabled", func(t *testing.T) {
		body := []byte{0xd0, byte(wasm.HeapExn), 0x1a, 0x0b}
		data := wasmtest.Module(
			wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, nil))),
			wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
			wasmtest.Section(10, wasmtest.Vec(wasmtest.Code(body))),
		)
		dm, err := wasm.DecodeModuleByteBacked(data)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		var analysis wasm.ValidatedModuleAnalysis
		if err := wasm.ValidateModuleWithAnalysis(dm.Module, wasm.ValidationFeatures{}, 1, wasm.ValidationLimits{}, &analysis); err != nil {
			t.Fatalf("validate: %v", err)
		}
		if err := RejectUnsupportedWithFeaturesFactsAndValidation(dm.Module, core3GC, nil, &analysis); err == nil {
			t.Fatal("ref.null exn bypassed admission with core3GC features")
		}
	})

	t.Run("struct.atomic.get rejected despite all GC products enabled", func(t *testing.T) {
		// Type 0: struct (mut i32), Type 1: func () -> ()
		typeSec := []byte{0x02, 0x5f, 0x01, 0x7f, 0x01, 0x60, 0x00, 0x00}
		body := []byte{0xfb, 0x01, 0x00, 0xfe, 0x5c, 0x00, 0x00, 0x00, 0x1a, 0x0b}
		data := wasmtest.Module(
			wasmtest.Section(1, typeSec),
			wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(1))),
			wasmtest.Section(10, wasmtest.Vec(wasmtest.Code(body))),
		)
		dm, err := wasm.DecodeModuleByteBacked(data)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		var analysis wasm.ValidatedModuleAnalysis
		if err := wasm.ValidateModuleWithAnalysis(dm.Module, wasm.ValidationFeatures{}, 1, wasm.ValidationLimits{}, &analysis); err != nil {
			t.Fatalf("validate: %v", err)
		}
		if err := RejectUnsupportedWithFeaturesFactsAndValidation(dm.Module, core3GC, nil, &analysis); err == nil {
			t.Fatal("struct.atomic.get bypassed admission with core3GC features")
		}
	})
}

func TestIsRefTypeLeadByteIncludesContAndNoCont(t *testing.T) {
	if !isRefTypeLeadByte(0x68) || !isRefTypeLeadByte(0x75) {
		t.Fatal("isRefTypeLeadByte missing cont (0x68) or nocont (0x75)")
	}
	for _, bt := range []byte{0x68, 0x75} {
		m := &wasm.Module{
			Types:     []wasm.RecType{{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc}}}}},
			FuncTypes: []wasm.TypeIdx{{Index: 0}},
			Code:      []wasm.Func{{BodyBytes: []byte{0x02, bt, 0x00, 0x0b, 0x1a, 0x0b}}},
		}
		if err := RejectUnsupportedWithFeatures(m, AllFeatures()); err == nil {
			t.Fatalf("block with ref lead byte 0x%02x unexpectedly admitted", bt)
		}
	}
}

func TestCheckMemTypeCustomPageSizes(t *testing.T) {
	mem1Byte := wasm.MemType{
		Limits:       wasm.Limits{Min: 100_000},
		HasPageSize:  true,
		PageSizeLog2: 0,
	}
	featOff := AllFeatures()
	featOff.CustomPageSizes = false
	if err := RejectUnsupportedWithFeatures(&wasm.Module{Memories: []wasm.MemType{mem1Byte}}, featOff); err == nil {
		t.Fatal("custom page size admitted with CustomPageSizes disabled")
	}

	featOn := AllFeatures()
	featOn.CustomPageSizes = true
	if err := RejectUnsupportedWithFeatures(&wasm.Module{Memories: []wasm.MemType{mem1Byte}}, featOn); err != nil {
		t.Fatalf("1-byte page memory with 100000 pages rejected: %v", err)
	}

	tooLarge := mem1Byte
	tooLarge.Limits.Min = uint64(^uint32(0)) + 1
	if err := RejectUnsupportedWithFeatures(&wasm.Module{Memories: []wasm.MemType{tooLarge}}, featOn); err == nil {
		t.Fatal("1-byte page memory exceeding 2^32-1 pages unexpectedly admitted")
	}
}

func TestASTAndByteBackedAdmissionParity(t *testing.T) {
	t.Run("try_table catch_ref rejected in AST when ExceptionReferences disabled", func(t *testing.T) {
		feat := AllFeatures()
		feat.ExceptionHandling = true
		feat.ExceptionReferences = false
		for _, tc := range []struct {
			name      string
			catchByte []byte
		}{
			{"catch_ref", []byte{0x01, 0x00, 0x00}},
			{"catch_all_ref", []byte{0x03, 0x00}},
		} {
			body := append([]byte{0x02, 0x69, 0x1f, 0x40, 0x01}, tc.catchByte...)
			body = append(body, 0x0b, 0x00, 0x0b, 0x1a, 0x0b)
			expr, err := wasm.DecodeExprBytes(body)
			if err != nil {
				t.Fatalf("decode %s expr: %v", tc.name, err)
			}
			m := &wasm.Module{
				Types:     []wasm.RecType{{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc}}}}},
				Tags:      []wasm.TagType{{Type: wasm.TypeIdx{Index: 0}}},
				FuncTypes: []wasm.TypeIdx{{Index: 0}},
				Code:      []wasm.Func{{Body: expr}},
			}
			if err := RejectUnsupportedWithFeatures(m, feat); err == nil {
				t.Fatalf("AST try_table %s admitted with ExceptionReferences disabled", tc.name)
			}
		}
	})

	t.Run("array.fill and array.copy admitted in AST under GCArrayProducts", func(t *testing.T) {
		feat := AllFeatures()
		feat.GCArrayProducts = true
		for _, k := range []wasm.InstrKind{wasm.InstrArrayFill, wasm.InstrArrayCopy} {
			m := &wasm.Module{
				Types:     []wasm.RecType{{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc}}}}},
				FuncTypes: []wasm.TypeIdx{{Index: 0}},
				Code:      []wasm.Func{{Body: wasm.Expr{Instrs: []wasm.Instruction{{Kind: k}}}}},
			}
			if err := RejectUnsupportedWithFeatures(m, feat); err != nil {
				t.Fatalf("AST %s rejected under GCArrayProducts: %v", k, err)
			}
		}
	})

	t.Run("ref.test admitted in AST under GCStructProducts", func(t *testing.T) {
		feat := AllFeatures()
		feat.GCStructProducts = true
		feat.GCI31Products = false
		feat.GCTypeSubtypingProducts = false
		m := &wasm.Module{
			Types:     []wasm.RecType{{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc}}}}},
			FuncTypes: []wasm.TypeIdx{{Index: 0}},
			Code:      []wasm.Func{{Body: wasm.Expr{Instrs: []wasm.Instruction{{Kind: wasm.InstrRefTest}}}}},
		}
		if err := RejectUnsupportedWithFeatures(m, feat); err != nil {
			t.Fatalf("AST ref.test rejected under GCStructProducts: %v", err)
		}
	})

	t.Run("memory64 atomic op on implicit mem 0 rejected in both AST and byte-backed", func(t *testing.T) {
		feat := AllFeatures()
		feat.Memory64 = true
		feat.Threads = true
		astMod := &wasm.Module{
			Types:     []wasm.RecType{{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc}}}}},
			FuncTypes: []wasm.TypeIdx{{Index: 0}},
			Memories:  []wasm.MemType{{Limits: wasm.Limits{Min: 1, Max: 2, HasMax: true, Addr64: true}}},
			Code:      []wasm.Func{{Body: wasm.Expr{Instrs: []wasm.Instruction{{Kind: wasm.InstrI32AtomicLoad}}}}},
		}
		if err := RejectUnsupportedWithFeatures(astMod, feat); err == nil {
			t.Fatal("AST i32.atomic.load on memory64 mem 0 unexpectedly admitted")
		}
		byteMod := &wasm.Module{
			Types:     astMod.Types,
			FuncTypes: astMod.FuncTypes,
			Memories:  astMod.Memories,
			Code:      []wasm.Func{{BodyBytes: []byte{0x42, 0x00, 0xfe, 0x10, 0x02, 0x00, 0x1a, 0x0b}}},
		}
		if err := RejectUnsupportedWithFeatures(byteMod, feat); err == nil {
			t.Fatal("byte-backed i32.atomic.load on memory64 mem 0 unexpectedly admitted")
		}
	})
}

func TestSupportedStructuralTypeRefGuards(t *testing.T) {
	if buildfeatures.GC == 0 {
		t.Skip("gc disabled in build")
	}
	m := &wasm.Module{
		Types: []wasm.RecType{
			{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompStruct}}}},
			{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompArray, Array: wasm.NewFieldType(wasm.StorageVal(wasm.I32), wasm.Var)}}}},
		},
	}
	structOnly := supportPass{m: m, feat: Features{GCStructProducts: true}}
	arrayOnly := supportPass{m: m, feat: Features{GCArrayProducts: true}}

	// Reject exact refs
	if structOnly.supportedStructuralTypeRef(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), true)) {
		t.Fatal("supportedStructuralTypeRef admitted exact struct ref")
	}
	// Reject nil module without panic
	if (supportPass{m: nil, feat: Features{GCStructProducts: true}}).supportedStructuralTypeRef(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), false)) {
		t.Fatal("supportedStructuralTypeRef admitted ref on nil module")
	}
	// Reject rec-local TypeIdx
	if structOnly.supportedStructuralTypeRef(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: 0, Rec: true}), false)) {
		t.Fatal("supportedStructuralTypeRef admitted rec-local index")
	}
	// Do not conflate struct vs array product gates
	if structOnly.supportedStructuralTypeRef(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: 1}), false)) {
		t.Fatal("GCStructProducts admitted array type ref")
	}
	if arrayOnly.supportedStructuralTypeRef(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), false)) {
		t.Fatal("GCArrayProducts admitted struct type ref")
	}
	if !structOnly.supportedStructuralTypeRef(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), false)) {
		t.Fatal("GCStructProducts rejected valid struct ref")
	}
	if !arrayOnly.supportedStructuralTypeRef(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: 1}), false)) {
		t.Fatal("GCArrayProducts rejected valid array ref")
	}
}

func TestModuleRequiresSIMDInspectsTryTableBlockType(t *testing.T) {
	// Byte-backed try_table (result v128) (0 catches) unreachable end drop end
	byteMod := &wasm.Module{
		Types:     []wasm.RecType{{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc}}}}},
		FuncTypes: []wasm.TypeIdx{{Index: 0}},
		Code:      []wasm.Func{{BodyBytes: []byte{0x1f, 0x7b, 0x00, 0x00, 0x0b, 0x1a, 0x0b}}},
	}
	if !ModuleRequiresSIMD(byteMod) {
		t.Fatal("ModuleRequiresSIMD missed byte-backed try_table (result v128)")
	}
	// AST try_table (result v128)
	astExpr, err := wasm.DecodeExprBytes([]byte{0x1f, 0x7b, 0x00, 0x00, 0x0b, 0x1a, 0x0b})
	if err != nil {
		t.Fatalf("decode AST try_table v128: %v", err)
	}
	astMod := &wasm.Module{
		Types:     byteMod.Types,
		FuncTypes: byteMod.FuncTypes,
		Code:      []wasm.Func{{Body: astExpr}},
	}
	if !ModuleRequiresSIMD(astMod) {
		t.Fatal("ModuleRequiresSIMD missed AST try_table (result v128)")
	}
}

func TestLowerGCValTypeRejectsNonGCHeapAndCompKinds(t *testing.T) {
	flat, _ := flattenGCTypes([]wasm.RecType{
		{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompCont, ContFunc: 1}}}},
		{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc}}}},
	})
	resolver := gcTypeResolver{flat: flat}
	for _, tc := range []struct {
		name string
		val  wasm.ValType
	}{
		{"stringref", wasm.RefVal(wasm.AbsRef(wasm.HeapString))},
		{"contref", wasm.RefVal(wasm.AbsRef(wasm.HeapCont))},
		{"nocontref", wasm.RefVal(wasm.AbsRef(wasm.HeapNoCont))},
		{"indexed CompCont", wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), false))},
		{"unknown abs heap", wasm.RefVal(wasm.AbsRef(wasm.AbsHeapType(0x01)))},
	} {
		if _, err := lowerGCValType(tc.val, resolver); err == nil {
			t.Errorf("%s: lowerGCValType succeeded, want error", tc.name)
		}
	}
}
