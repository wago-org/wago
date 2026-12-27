// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"errors"
	"testing"

	"github.com/wago-org/wago/internal/buildfeatures"
)

func TestStackSwitchingSwitchAndOnSwitchValidation(t *testing.T) {
	if buildfeatures.StackSwitching == 0 {
		t.Skip("stack-switching disabled in build")
	}
	features := ValidationFeatures{StackSwitching: true}

	t.Run("switch checks target and return continuation result subtyping", func(t *testing.T) {
		// Type 0: func () -> (eqref)          (curContFT: expects eqref)
		// Type 1: cont 0                      (curCont)
		// Type 2: func ((ref 1)) -> (i31ref)  (targetFT: returns i31ref <: eqref)
		// Type 3: cont 2                      (targetCont)
		// Type 4: func () -> (eqref)          (tagFT: eqref; i31ref <: eqref <: eqref)
		// Type 5: func ((ref 3)) -> ()
		makeSwitchModule := func(targetRes, tagRes, curRes ValType) *Module {
			return &Module{
				Types: []RecType{
					ft(nil, []ValType{curRes}),
					{SubTypes: []SubType{{Final: true, Comp: CompType{Kind: CompCont, ContFunc: 0}}}},
					ft([]ValType{RefVal(Ref(false, IndexedHeap(TypeIdx{Index: 1}), false))}, []ValType{targetRes}),
					{SubTypes: []SubType{{Final: true, Comp: CompType{Kind: CompCont, ContFunc: 2}}}},
					ft(nil, []ValType{tagRes}),
					ft([]ValType{RefVal(Ref(false, IndexedHeap(TypeIdx{Index: 3}), false))}, nil),
				},
				Tags:      []TagType{{Type: TypeIdx{Index: 4}}},
				FuncTypes: []TypeIdx{{Index: 5}},
				Code: []Func{{Body: Expr{Instrs: []Instruction{
					{Kind: InstrLocalGet, Index: 0},
					{Kind: InstrSwitch, Index: 3, Index2: 0},
				}}}},
			}
		}

		// Valid: i31ref <: eqref <: anyref
		if err := ValidateModuleWithFeatures(makeSwitchModule(I31Ref, EqRef, AnyRef), features); err != nil {
			t.Fatalf("valid switch rejected: %v", err)
		}
		// Invalid: targetRes (anyref) is NOT a subtype of tagRes (eqref)
		if err := ValidateModuleWithFeatures(makeSwitchModule(AnyRef, EqRef, AnyRef), features); !isValidationCode(err, ErrTypeMismatch) {
			t.Fatalf("target result supertype error = %v, want ErrTypeMismatch", err)
		}
		// Invalid: tagRes (anyref) is NOT a subtype of curRes (eqref)
		if err := ValidateModuleWithFeatures(makeSwitchModule(I31Ref, AnyRef, EqRef), features); !isValidationCode(err, ErrTypeMismatch) {
			t.Fatalf("return continuation result subtype error = %v, want ErrTypeMismatch", err)
		}
		// Invalid: target result count mismatch
		badCount := makeSwitchModule(I31Ref, EqRef, AnyRef)
		badCount.Types[2] = ft([]ValType{RefVal(Ref(false, IndexedHeap(TypeIdx{Index: 1}), false))}, nil)
		if err := ValidateModuleWithFeatures(badCount, features); !isValidationCode(err, ErrTypeMismatch) {
			t.Fatalf("target result count mismatch error = %v, want ErrTypeMismatch", err)
		}
	})

	t.Run("on switch requires mutual subtyping between cont and tag results", func(t *testing.T) {
		makeResumeOnSwitch := func(contRes, tagRes ValType) *Module {
			return &Module{
				Types: []RecType{
					ft(nil, []ValType{contRes}),
					{SubTypes: []SubType{{Final: true, Comp: CompType{Kind: CompCont, ContFunc: 0}}}},
					ft(nil, []ValType{tagRes}),
					ft([]ValType{RefVal(Ref(false, IndexedHeap(TypeIdx{Index: 1}), false))}, []ValType{contRes}),
				},
				Tags:      []TagType{{Type: TypeIdx{Index: 2}}},
				FuncTypes: []TypeIdx{{Index: 3}},
				Code: []Func{{Body: Expr{Instrs: []Instruction{
					{Kind: InstrLocalGet, Index: 0},
					{Kind: InstrResume, Index: 1, ext: &instrExt{Catches: []Catch{{Kind: CatchKind(OnSwitch), Tag: 0}}}},
				}}}},
			}
		}

		// Valid: identical result types (mutual subtypes)
		if err := ValidateModuleWithFeatures(makeResumeOnSwitch(EqRef, EqRef), features); err != nil {
			t.Fatalf("valid on switch rejected: %v", err)
		}
		// Invalid: one-way subtyping (eqref <: anyref, but anyref </: eqref)
		if err := ValidateModuleWithFeatures(makeResumeOnSwitch(EqRef, AnyRef), features); !isValidationCode(err, ErrTypeMismatch) {
			t.Fatalf("one-way on switch error = %v, want ErrTypeMismatch", err)
		}
		// Invalid: reverse one-way subtyping (anyref </: eqref)
		if err := ValidateModuleWithFeatures(makeResumeOnSwitch(AnyRef, EqRef), features); !isValidationCode(err, ErrTypeMismatch) {
			t.Fatalf("reverse on switch error = %v, want ErrTypeMismatch", err)
		}
	})
}

func TestCompContTypeSystemSupport(t *testing.T) {
	if buildfeatures.StackSwitching == 0 {
		t.Skip("stack-switching disabled in build")
	}
	features := ValidationFeatures{StackSwitching: true}

	t.Run("recursive group CompCont decode and validate", func(t *testing.T) {
		// (rec (type $c (cont $f)) (type $f (func (param (ref null $c)))))
		// flat 0 = cont 1, flat 1 = func (param (ref null 0)) -> ()
		typeSec := []byte{
			0x01,       // 1 rectype
			0x4e, 0x02, // rec group of 2
			0x5d, 0x01, // type 0: cont 1
			0x60, 0x01, 0x63, 0x00, 0x00, // type 1: func ((ref null 0)) -> ()
		}
		data := module(section(secType, typeSec...))
		m, err := DecodeModule(data)
		if err != nil {
			t.Fatalf("DecodeModule recursive CompCont: %v", err)
		}
		ct := m.Types[0].SubTypes[0].Comp
		if ct.Kind != CompCont || !ct.ContFuncRec || ct.ContFunc != 1 {
			t.Fatalf("decoded CompCont = %+v, want ContFuncRec=true ContFunc=1", ct)
		}
		if err := ValidateModuleWithFeatures(m, features); err != nil {
			t.Fatalf("ValidateModuleWithFeatures recursive CompCont: %v", err)
		}
		if err := ValidateByteBackedModuleWithFeatures(data, features); err != nil {
			t.Fatalf("ValidateByteBackedModuleWithFeatures recursive CompCont: %v", err)
		}

		// Invalid: CompCont targeting a CompStruct in the same rec group must fail.
		badTypeSec := []byte{
			0x01,       // 1 rectype
			0x4e, 0x02, // rec group of 2
			0x5d, 0x01, // type 0: cont 1
			0x5f, 0x00, // type 1: struct ()
		}
		badData := module(section(secType, badTypeSec...))
		badMod, err := DecodeModule(badData)
		if err != nil {
			t.Fatalf("DecodeModule bad CompCont: %v", err)
		}
		if err := ValidateModuleWithFeatures(badMod, features); !isValidationCode(err, ErrTypeMismatch) {
			t.Fatalf("CompCont->struct error = %v, want ErrTypeMismatch", err)
		}
	})

	t.Run("CompCont subtyping equivalence ref.test equality and structural ID", func(t *testing.T) {
		// Type 0: sub (func () -> (anyref))
		// Type 1: sub 0 (func () -> (eqref))
		// Type 2: sub (cont 0)
		// Type 3: sub final 2 (cont 1)  -- valid: 1 <: 0 => cont 1 <: cont 0
		// Type 4: sub (cont 0)          -- equivalent to type 2
		// Type 5: sub (func ((ref 2)) -> ())
		m := &Module{
			Types: []RecType{
				{SubTypes: []SubType{{Final: false, Comp: CompType{Kind: CompFunc, Results: []ValType{AnyRef}}}}},
				{SubTypes: []SubType{{Final: false, Supers: []TypeIdx{{Index: 0}}, Comp: CompType{Kind: CompFunc, Results: []ValType{EqRef}}}}},
				{SubTypes: []SubType{{Final: false, Comp: CompType{Kind: CompCont, ContFunc: 0}}}},
				{SubTypes: []SubType{{Final: true, Supers: []TypeIdx{{Index: 2}}, Comp: CompType{Kind: CompCont, ContFunc: 1}}}},
				{SubTypes: []SubType{{Final: false, Comp: CompType{Kind: CompCont, ContFunc: 0}}}},
				{SubTypes: []SubType{{Final: true, Comp: CompType{Kind: CompFunc, Params: []ValType{RefVal(Ref(false, IndexedHeap(TypeIdx{Index: 2}), false))}}}}},
			},
			FuncTypes: []TypeIdx{{Index: 5}},
			Code: []Func{{Body: Expr{Instrs: []Instruction{
				{Kind: InstrLocalGet, Index: 0},
				{Kind: InstrRefTest, ext: &instrExt{HeapType: IndexedHeap(TypeIdx{Index: 3})}},
				{Kind: InstrDrop},
			}}}},
		}
		if err := ValidateModuleWithFeatures(m, features); err != nil {
			t.Fatalf("valid CompCont subtyping & ref.test rejected: %v", err)
		}

		mv := &moduleValidator{m: m}
		if !mv.typeIdxEquivalent(TypeIdx{Index: 2}, TypeIdx{Index: 4}) {
			t.Fatal("equivalent CompCont types not recognized as equivalent")
		}
		if mv.typeIdxEquivalent(TypeIdx{Index: 2}, TypeIdx{Index: 3}) {
			t.Fatal("distinct CompCont types falsely considered equivalent")
		}
		if equalCompType(CompType{Kind: CompCont, ContFunc: 0}, CompType{Kind: CompCont, ContFunc: 1}) {
			t.Fatal("equalCompType ignored ContFunc")
		}
		if equalCompType(CompType{Kind: CompCont, ContFunc: 0, ContFuncRec: false}, CompType{Kind: CompCont, ContFunc: 0, ContFuncRec: true}) {
			t.Fatal("equalCompType ignored ContFuncRec")
		}
		if key, ok := m.StructuralTypeKeyChecked(5); !ok || key == 0 {
			t.Fatalf("StructuralTypeKeyChecked for func taking CompCont ref = (%#x, %v), want valid key", key, ok)
		}
		if id := m.StructuralTypeID(5); id == 5 {
			t.Fatalf("StructuralTypeID for func taking CompCont ref fell back to index %d", id)
		}

		// Invalid CompCont subtyping: cont 0 </: cont 1
		badSub := &Module{
			Types: []RecType{
				{SubTypes: []SubType{{Final: false, Comp: CompType{Kind: CompFunc, Results: []ValType{AnyRef}}}}},
				{SubTypes: []SubType{{Final: false, Supers: []TypeIdx{{Index: 0}}, Comp: CompType{Kind: CompFunc, Results: []ValType{EqRef}}}}},
				{SubTypes: []SubType{{Final: false, Comp: CompType{Kind: CompCont, ContFunc: 1}}}},
				{SubTypes: []SubType{{Final: true, Supers: []TypeIdx{{Index: 2}}, Comp: CompType{Kind: CompCont, ContFunc: 0}}}},
			},
		}
		if err := ValidateModuleWithFeatures(badSub, features); !isValidationCode(err, ErrTypeMismatch) {
			t.Fatalf("invalid CompCont subtype error = %v, want ErrTypeMismatch", err)
		}
	})
}

func TestExceptionsRejectResultBearingTagsUnderStackSwitching(t *testing.T) {
	if buildfeatures.StackSwitching == 0 {
		t.Skip("stack-switching disabled in build")
	}
	features := ValidationFeatures{StackSwitching: true}

	t.Run("throw rejects tag with results", func(t *testing.T) {
		m := &Module{
			Types:     []RecType{ft(nil, []ValType{I32}), ft(nil, nil)},
			Tags:      []TagType{{Type: TypeIdx{Index: 0}}},
			FuncTypes: []TypeIdx{{Index: 1}},
			Code:      []Func{{Body: Expr{Instrs: []Instruction{{Kind: InstrThrow, Index: 0}}}}},
		}
		if err := ValidateModuleWithFeatures(m, features); !isValidationCode(err, ErrTypeMismatch) {
			t.Fatalf("throw result-bearing tag error = %v, want ErrTypeMismatch", err)
		}
	})

	t.Run("try_table catch and catch_ref reject tag with results", func(t *testing.T) {
		for _, ck := range []CatchKind{CatchTag, CatchRef} {
			var blockRes []ValType
			if ck == CatchRef {
				blockRes = []ValType{RefVal(Ref(false, AbsHeap(HeapExn), false))}
			}
			m := &Module{
				Types:     []RecType{ft(nil, []ValType{I32}), ft(nil, nil)},
				Tags:      []TagType{{Type: TypeIdx{Index: 0}}},
				FuncTypes: []TypeIdx{{Index: 1}},
				Code: []Func{{Body: Expr{Instrs: []Instruction{
					{Kind: InstrBlock, ext: &instrExt{
						BlockType: func() BlockType {
							if len(blockRes) == 0 {
								return BlockType{Kind: BlockVoid}
							}
							return BlockType{Kind: BlockVal, Val: blockRes[0]}
						}(),
						Body: Expr{Instrs: []Instruction{
							{Kind: InstrTryTable, ext: &instrExt{
								Catches: []Catch{{Kind: ck, Tag: 0, Label: 0}},
							}},
							{Kind: InstrUnreachable},
						}},
					}},
					{Kind: InstrUnreachable},
				}}}},
			}
			if err := ValidateModuleWithFeatures(m, features); !isValidationCode(err, ErrTypeMismatch) {
				t.Fatalf("try_table catch kind %d with result-bearing tag = %v, want ErrTypeMismatch", ck, err)
			}
		}
	})
}

func TestStructNewDescAndRefGetDescExactness(t *testing.T) {
	// Type 0: final struct (field i32) (descriptor 1)
	// Type 1: final struct () (describes 0)
	// Type 2: non-final struct () (descriptor 3)
	// Type 3: non-final struct () (describes 2)
	// Type 4: non-final sub 2 struct () (descriptor 5)
	// Type 5: non-final sub 3 struct () (describes 4)
	baseTypes := func() []RecType {
		return []RecType{
			{SubTypes: []SubType{
				{Final: true, Metadata: TypeMetadata{Descriptor: SomeTypeIdx(TypeIdx{Index: 1, Rec: true})}, Comp: CompType{Kind: CompStruct, Fields: []FieldType{field(I32, Const)}}},
				{Final: true, Metadata: TypeMetadata{Describes: SomeTypeIdx(TypeIdx{Index: 0, Rec: true})}, Comp: CompType{Kind: CompStruct}},
			}},
			{SubTypes: []SubType{
				{Final: false, Metadata: TypeMetadata{Descriptor: SomeTypeIdx(TypeIdx{Index: 1, Rec: true})}, Comp: CompType{Kind: CompStruct}},
				{Final: false, Metadata: TypeMetadata{Describes: SomeTypeIdx(TypeIdx{Index: 0, Rec: true})}, Comp: CompType{Kind: CompStruct}},
			}},
			{SubTypes: []SubType{
				{Final: false, Supers: []TypeIdx{{Index: 2}}, Metadata: TypeMetadata{Descriptor: SomeTypeIdx(TypeIdx{Index: 1, Rec: true})}, Comp: CompType{Kind: CompStruct}},
				{Final: false, Supers: []TypeIdx{{Index: 3}}, Metadata: TypeMetadata{Describes: SomeTypeIdx(TypeIdx{Index: 0, Rec: true})}, Comp: CompType{Kind: CompStruct}},
			}},
		}
	}

	t.Run("struct.new_desc pops descriptor before fields accepts nullable descriptor and pushes exact", func(t *testing.T) {
		exactStruct0 := RefVal(Ref(false, IndexedHeap(TypeIdx{Index: 0}), true))
		nullableExactDesc1 := RefVal(Ref(true, IndexedHeap(TypeIdx{Index: 1}), true))
		// Valid order: push field (i32), then push nullable exact descriptor, then struct.new_desc 0 -> (ref (exact 0))
		m := &Module{
			Types:     append(baseTypes(), ft([]ValType{I32, nullableExactDesc1}, []ValType{exactStruct0})),
			FuncTypes: []TypeIdx{{Index: 6}},
			Code: []Func{{Body: Expr{Instrs: []Instruction{
				{Kind: InstrLocalGet, Index: 0},
				{Kind: InstrLocalGet, Index: 1},
				{Kind: InstrStructNewDesc, Index: 0},
			}}}},
		}
		if err := ValidateModule(m); err != nil {
			t.Fatalf("valid struct.new_desc rejected: %v", err)
		}

		// Reversed order: [descriptor, field] must fail
		m.Types[len(m.Types)-1] = ft([]ValType{nullableExactDesc1, I32}, []ValType{exactStruct0})
		if err := ValidateModule(m); !isValidationCode(err, ErrTypeMismatch) {
			t.Fatalf("reversed struct.new_desc operand order = %v, want ErrTypeMismatch", err)
		}
	})

	t.Run("ref.get_desc exactness depends on finality and exact input", func(t *testing.T) {
		exactDesc3 := RefVal(Ref(false, IndexedHeap(TypeIdx{Index: 3}), true))
		inexactDesc3 := RefVal(Ref(false, IndexedHeap(TypeIdx{Index: 3}), false))
		inexactStruct2 := RefVal(Ref(true, IndexedHeap(TypeIdx{Index: 2}), false))
		exactStruct2 := RefVal(Ref(true, IndexedHeap(TypeIdx{Index: 2}), true))
		exactSub4 := RefVal(Ref(true, IndexedHeap(TypeIdx{Index: 4}), true))

		// Non-final struct with inexact ref must NOT produce exact descriptor
		m := &Module{
			Types:     append(baseTypes(), ft([]ValType{inexactStruct2}, []ValType{exactDesc3})),
			FuncTypes: []TypeIdx{{Index: 6}},
			Code:      []Func{{Body: Expr{Instrs: []Instruction{{Kind: InstrLocalGet, Index: 0}, {Kind: InstrRefGetDesc, Index: 2}}}}},
		}
		if err := ValidateModule(m); !isValidationCode(err, ErrTypeMismatch) {
			t.Fatalf("non-final inexact ref.get_desc returned exact: %v, want ErrTypeMismatch", err)
		}
		// Non-final struct with inexact ref produces inexact descriptor
		m.Types[len(m.Types)-1] = ft([]ValType{inexactStruct2}, []ValType{inexactDesc3})
		if err := ValidateModule(m); err != nil {
			t.Fatalf("non-final inexact ref.get_desc rejected for inexact result: %v", err)
		}
		// Non-final struct with exact input ref produces exact descriptor
		m.Types[len(m.Types)-1] = ft([]ValType{exactStruct2}, []ValType{exactDesc3})
		if err := ValidateModule(m); err != nil {
			t.Fatalf("non-final exact ref.get_desc rejected: %v", err)
		}
		// Exact subtype ref passed to supertype's ref.get_desc must NOT yield exact supertype descriptor
		m.Types[len(m.Types)-1] = ft([]ValType{exactSub4}, []ValType{exactDesc3})
		if err := ValidateModule(m); !isValidationCode(err, ErrTypeMismatch) {
			t.Fatalf("exact subtype ref.get_desc supertype returned exact supertype descriptor: %v", err)
		}
	})
}

func TestRefCastDescEqAcceptsNonNullAnyAndSiblingStruct(t *testing.T) {
	// Type 0: struct (descriptor 1)
	// Type 1: struct (describes 0)
	// Type 2: sibling struct (unrelated)
	types := []RecType{
		{SubTypes: []SubType{
			{Final: true, Metadata: TypeMetadata{Descriptor: SomeTypeIdx(TypeIdx{Index: 1, Rec: true})}, Comp: CompType{Kind: CompStruct}},
			{Final: true, Metadata: TypeMetadata{Describes: SomeTypeIdx(TypeIdx{Index: 0, Rec: true})}, Comp: CompType{Kind: CompStruct}},
		}},
		structType([]FieldType{field(I32, Const)}, TypeMetadata{}),
	}
	desc := RefVal(Ref(true, IndexedHeap(TypeIdx{Index: 1}), false))
	nonNullAny := RefVal(Ref(false, AbsHeap(HeapAny), false))
	sibling := RefVal(Ref(false, IndexedHeap(TypeIdx{Index: 2}), false))

	for _, tc := range []struct {
		name     string
		operand  ValType
		nullable bool
		wantErr  bool
	}{
		{"non-null any to ref.cast_desc_eq null", nonNullAny, true, false},
		{"sibling struct to ref.cast_desc_eq", sibling, false, false},
		{"sibling struct to ref.cast_desc_eq null", sibling, true, false},
		{"funcref rejected", FuncRef, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := RefVal(Ref(tc.nullable, IndexedHeap(TypeIdx{Index: 0}), false))
			m := &Module{
				Types:     append(append([]RecType(nil), types...), ft([]ValType{tc.operand, desc}, []ValType{target})),
				FuncTypes: []TypeIdx{{Index: 3}},
				Code: []Func{{Body: Expr{Instrs: []Instruction{
					{Kind: InstrLocalGet, Index: 0},
					{Kind: InstrLocalGet, Index: 1},
					{Kind: InstrRefCastDescEq, Cast: CastOp{TargetNullable: tc.nullable}, ext: &instrExt{HeapType: IndexedHeap(TypeIdx{Index: 0})}},
				}}}},
			}
			err := ValidateModule(m)
			if tc.wantErr && !isValidationCode(err, ErrTypeMismatch) {
				t.Fatalf("got %v, want ErrTypeMismatch", err)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestClassifyFEBytesSetsStructAtomicGetKinds(t *testing.T) {
	for _, tc := range []struct {
		sub  byte
		want InstrKind
	}{
		{0x5c, InstrStructAtomicGet},
		{0x5d, InstrStructAtomicGetS},
		{0x5e, InstrStructAtomicGetU},
	} {
		r := NewReader([]byte{tc.sub, 0x00, 0x03, 0x05})
		imm, err := ClassifyInstructionImmediate(r, 0xfe)
		if err != nil {
			t.Fatalf("sub 0x%x: err = %v", tc.sub, err)
		}
		if imm.Kind != tc.want || imm.Index != 3 || imm.Index2 != 5 {
			t.Fatalf("sub 0x%x: got (%v, %d, %d), want (%v, 3, 5)", tc.sub, imm.Kind, imm.Index, imm.Index2, tc.want)
		}
	}
}

func TestStructuralTypeIDDistinguishesFinalityAndSupers(t *testing.T) {
	m := &Module{
		Types: []RecType{
			{SubTypes: []SubType{{Final: true, Comp: CompType{Kind: CompFunc, Params: []ValType{I32}, Results: []ValType{I32}}}}},
			{SubTypes: []SubType{{Final: false, Comp: CompType{Kind: CompFunc, Params: []ValType{I32}, Results: []ValType{I32}}}}},
			{SubTypes: []SubType{{Final: true, Supers: []TypeIdx{{Index: 1}}, Comp: CompType{Kind: CompFunc, Params: []ValType{I32}, Results: []ValType{I32}}}}},
		},
	}
	idFinal := m.StructuralTypeID(0)
	idNonFinal := m.StructuralTypeID(1)
	idSub := m.StructuralTypeID(2)
	if idFinal == idNonFinal {
		t.Fatalf("final and non-final singleton func types collided: %#x", idFinal)
	}
	if idFinal == idSub || idNonFinal == idSub {
		t.Fatalf("subtype func type collided with non-subtyped func types: final=%#x nonfinal=%#x sub=%#x", idFinal, idNonFinal, idSub)
	}
}

func TestEmptyCompactImport0x7eValidatesSharedType(t *testing.T) {
	if buildfeatures.CompactImports == 0 {
		t.Skip("compact-imports disabled in build")
	}
	features := ValidationFeatures{CompactImports: true}

	// Empty 0x7e group with invalid func type index 99 must fail validation.
	badFunc := module(section(secImport,
		0x01,
		0x01, 'm', 0x00, 0x7e, byte(ExternFunc), 0x63, 0x00,
	))
	for _, tc := range []struct {
		name string
		fn   func() error
	}{
		{"AST", func() error {
			m, err := DecodeModule(badFunc)
			if err != nil {
				return err
			}
			return ValidateModuleWithFeatures(m, features)
		}},
		{"byte-backed", func() error { return ValidateByteBackedModuleWithFeatures(badFunc, features) }},
	} {
		if err := tc.fn(); !isValidationCode(err, ErrUnknownType) {
			t.Fatalf("%s empty 0x7e invalid func type = %v, want ErrUnknownType", tc.name, err)
		}
	}

	// Empty 0x7e group with valid func type index 0 succeeds and adds 0 imports.
	good := module(
		section(secType, 0x01, 0x60, 0x00, 0x00),
		section(secImport, 0x01, 0x01, 'm', 0x00, 0x7e, byte(ExternFunc), 0x00, 0x00),
	)
	m, err := DecodeModule(good)
	if err != nil {
		t.Fatalf("DecodeModule good empty 0x7e: %v", err)
	}
	if len(m.Imports) != 0 {
		t.Fatalf("len(Imports) = %d, want 0", len(m.Imports))
	}
	if err := ValidateModuleWithFeatures(m, features); err != nil {
		t.Fatalf("ValidateModuleWithFeatures good empty 0x7e: %v", err)
	}
	if err := ValidateByteBackedModuleWithFeatures(good, features); err != nil {
		t.Fatalf("ValidateByteBackedModuleWithFeatures good empty 0x7e: %v", err)
	}
}

func TestBrOnCastValidatesHeapTypes(t *testing.T) {
	// Identical invalid type index 99 for both source and target must fail with ErrUnknownType.
	m := &Module{
		Types:     []RecType{ft(nil, nil)},
		FuncTypes: []TypeIdx{{Index: 0}},
		Code: []Func{{Body: Expr{Instrs: []Instruction{
			{Kind: InstrBlock, ext: &instrExt{
				BlockType: BlockType{Kind: BlockVal, Val: AnyRef},
				Body: Expr{Instrs: []Instruction{
					{Kind: InstrUnreachable},
					{Kind: InstrBrOnCast, Index: 0, Cast: CastOp{SourceNullable: true, TargetNullable: true}, ext: &instrExt{
						HeapType:  IndexedHeap(TypeIdx{Index: 99}),
						HeapType2: IndexedHeap(TypeIdx{Index: 99}),
					}},
				}},
			}},
			{Kind: InstrDrop},
		}}}},
	}
	if err := ValidateModule(m); !isValidationCode(err, ErrUnknownType) {
		t.Fatalf("br_on_cast with unknown heap type = %v, want ErrUnknownType", err)
	}
}

func TestValidatedFuncUsesSIMDWithoutFDOpcodes(t *testing.T) {
	if buildfeatures.SIMD == 0 {
		t.Skip("simd disabled in build")
	}

	// Build a module with:
	// - type 0: () -> ()
	// - type 1: (v128) -> (v128)
	// - type 2: () -> (v128)
	// - global 0: (mut v128) = v128.const 0
	// - table 0: funcref 1
	// - func 0 (type 2): global.get 0                   (uses v128 result + v128 global)
	// - func 1 (type 0): global.get 0; global.set 0     (uses v128 global only, no v128 param/result/local/0xfd)
	// - func 2 (type 0): call 0; drop                   (uses call returning v128 only)
	// - func 3 (type 0): i32.const 0; call_indirect 2 0; drop (uses call_indirect returning v128 only)
	// - func 4 (type 1): local.get 0                    (uses v128 param/result only)
	// - func 5 (type 0): (local v128) nop               (uses v128 local only)
	// - func 6 (type 0): block (type 2) call 0 end drop (uses v128 block type)
	v128Zero := append([]byte{0xfd, 0x0c}, make([]byte, 16)...)
	v128Zero = append(v128Zero, 0x0b)
	codeBody := func(locals, instrs []byte) []byte {
		b := append(append([]byte(nil), locals...), instrs...)
		return append([]byte{byte(len(b))}, b...)
	}
	codeBodies := []byte{0x07}
	codeBodies = append(codeBodies, codeBody([]byte{0x00}, []byte{0x23, 0x00, 0x0b})...)
	codeBodies = append(codeBodies, codeBody([]byte{0x00}, []byte{0x23, 0x00, 0x24, 0x00, 0x0b})...)
	codeBodies = append(codeBodies, codeBody([]byte{0x00}, []byte{0x10, 0x00, 0x1a, 0x0b})...)
	codeBodies = append(codeBodies, codeBody([]byte{0x00}, []byte{0x41, 0x00, 0x11, 0x02, 0x00, 0x1a, 0x0b})...)
	codeBodies = append(codeBodies, codeBody([]byte{0x00}, []byte{0x20, 0x00, 0x0b})...)
	codeBodies = append(codeBodies, codeBody([]byte{0x01, 0x01, 0x7b}, []byte{0x01, 0x0b})...)
	codeBodies = append(codeBodies, codeBody([]byte{0x00}, []byte{0x02, 0x02, 0x10, 0x00, 0x0b, 0x1a, 0x0b})...)
	data := module(
		section(secType,
			0x03,
			0x60, 0x00, 0x00,
			0x60, 0x01, 0x7b, 0x01, 0x7b,
			0x60, 0x00, 0x01, 0x7b,
		),
		section(secFunction, 0x07, 0x02, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00),
		section(secTable, 0x01, 0x70, 0x00, 0x01),
		section(secGlobal, append([]byte{0x01, 0x7b, 0x01}, v128Zero...)...),
		section(secCode, codeBodies...),
	)
	dm, err := DecodeModuleByteBacked(data)
	if err != nil {
		t.Fatalf("DecodeModuleByteBacked: %v", err)
	}
	var analysis ValidatedModuleAnalysis
	if err := ValidateModuleWithAnalysis(dm.Module, ValidationFeatures{}, 1, ValidationLimits{}, &analysis); err != nil {
		t.Fatalf("ValidateModuleWithAnalysis: %v", err)
	}
	names := []string{"v128-result-global", "v128-global-only", "v128-call-only", "v128-call-indirect-only", "v128-param-result-only", "v128-local-only", "v128-block-type"}
	for i, name := range names {
		if analysis.Func(i).Flags&ValidatedFuncUsesSIMD == 0 {
			t.Errorf("func %d (%s): ValidatedFuncUsesSIMD not set (flags=%#x)", i, name, analysis.Func(i).Flags)
		}
	}
}

func TestApplyValidatedBodyEditsRespectsConfigAndLimits(t *testing.T) {
	// Module with 2 memories (requires MultiMemory) and 2 functions (func 0 has 3 locals, func 1 has 0 locals).
	data := module(
		section(secType, 0x01, 0x60, 0x00, 0x00),
		section(secFunction, 0x02, 0x00, 0x00),
		section(secMemory, 0x02, 0x00, 0x01, 0x00, 0x01),
		section(secCode,
			0x02,
			0x04, 0x01, 0x03, 0x7f, 0x0b, // func 0: 3 i32 locals
			0x02, 0x00, 0x0b, // func 1: 0 locals
		),
	)
	dm, err := DecodeModuleByteBackedWithFeatures(data, ValidationFeatures{MultiMemory: true})
	if err != nil {
		t.Fatalf("DecodeModuleByteBackedWithFeatures: %v", err)
	}
	var analysis ValidatedModuleAnalysis
	if err := ValidateModuleWithAnalysis(dm.Module, ValidationFeatures{MultiMemory: true}, 1, ValidationLimits{}, &analysis); err != nil {
		t.Fatalf("ValidateModuleWithAnalysis: %v", err)
	}
	edit := []BodyEdit{{LocalFunction: 1, BodyBytes: []byte{0x01, 0x0b}}}

	// Changing MultiMemory from true to false must trigger full revalidation and reject the 2-memory module.
	if _, _, err := ApplyValidatedBodyEdits(dm.Module, &analysis, edit, ValidationFeatures{MultiMemory: false}, 1, ValidationLimits{}); !isValidationCode(err, ErrUnsupportedFeature) {
		t.Fatalf("ApplyValidatedBodyEdits disabling MultiMemory = %v, want ErrUnsupportedFeature", err)
	}

	// Lowering MaxFunctionLocals below unedited func 0's local count (3) must trigger full revalidation and fail.
	if _, _, err := ApplyValidatedBodyEdits(dm.Module, &analysis, edit, ValidationFeatures{MultiMemory: true}, 1, ValidationLimits{MaxFunctionLocals: 1}); !isValidationCode(err, ErrInvalidLimitRange) {
		t.Fatalf("ApplyValidatedBodyEdits tighter MaxFunctionLocals = %v, want ErrInvalidLimitRange", err)
	}

	// Exceeding MaximumFunctionLocals or MaximumMemoriesPerModule must fail with ErrInvalidLimitRange.
	if _, _, err := ApplyValidatedBodyEdits(dm.Module, &analysis, edit, ValidationFeatures{MultiMemory: true}, 1, ValidationLimits{MaxFunctionLocals: MaximumFunctionLocals + 1}); !isValidationCode(err, ErrInvalidLimitRange) {
		t.Fatalf("ApplyValidatedBodyEdits excessive MaxFunctionLocals = %v, want ErrInvalidLimitRange", err)
	}
	if _, _, err := ApplyValidatedBodyEdits(dm.Module, &analysis, edit, ValidationFeatures{MultiMemory: true}, 1, ValidationLimits{MaxMemoriesPerModule: MaximumMemoriesPerModule + 1}); !isValidationCode(err, ErrInvalidLimitRange) {
		t.Fatalf("ApplyValidatedBodyEdits excessive MaxMemoriesPerModule = %v, want ErrInvalidLimitRange", err)
	}

	// Matching config must succeed.
	if _, _, err := ApplyValidatedBodyEdits(dm.Module, &analysis, edit, ValidationFeatures{MultiMemory: true}, 1, ValidationLimits{}); err != nil {
		t.Fatalf("ApplyValidatedBodyEdits matching config failed: %v", err)
	}
}

func TestBytecodeSkipRejectsStackSwitchingWhenDisabled(t *testing.T) {
	cases := []struct {
		op   byte
		rest []byte
	}{
		{0xe0, []byte{0x00}},
		{0xe1, []byte{0x00, 0x01}},
		{0xe2, []byte{0x00}},
		{0xe3, []byte{0x00, 0x00}},
		{0xe4, []byte{0x00, 0x00, 0x00}},
		{0xe5, []byte{0x00, 0x00}},
		{0xe6, []byte{0x00, 0x00}},
	}
	for _, tc := range cases {
		var imm InstructionImmediate
		_, err := classifyExprOpAfterOpcode(newReader(tc.rest), tc.op, &imm)
		if buildfeatures.StackSwitching == 0 {
			var de *DecodeError
			if !errors.As(err, &de) || de.Code != ErrDisabledInstruction {
				t.Fatalf("opcode 0x%x with StackSwitching=0: err=%v, want ErrDisabledInstruction", tc.op, err)
			}
			if feat := disabledOpcodeFeature(tc.op); feat != "stack-switching" {
				t.Fatalf("disabledOpcodeFeature(0x%x) = %q, want stack-switching", tc.op, feat)
			}
		} else if err != nil {
			t.Fatalf("opcode 0x%x with StackSwitching!=0: err=%v", tc.op, err)
		}
	}
}
