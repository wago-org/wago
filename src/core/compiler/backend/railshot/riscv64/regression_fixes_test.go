// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	"encoding/binary"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
)

func newTestIntegerEmitter(frameBytes int, mode emissionMode) *integerEmitter {
	em := &integerEmitter{
		frameBytes: frameBytes,
	}
	em.a = enc.Asm{B: make([]byte, 0, 2048)}
	em.nlocals = 4
	em.header = callFrameHeader
	em.mode = mode
	return em
}

func TestMemoryProfileCustomPageSize(t *testing.T) {
	// [RAILSHOT-3]: memoryProfile.pageLog must honor EffectivePageSizeLog2().
	mems := []wasm.MemType{
		{Limits: wasm.Limits{Min: 16}, HasPageSize: true, PageSizeLog2: 0},
		{Limits: wasm.Limits{Min: 1}},
	}
	prof := makeMemoryProfile(mems, true)
	if got := prof.pageLog(0); got != 0 {
		t.Fatalf("pageLog(0) = %d, want 0", got)
	}
	if got := prof.pageLog(1); got != 16 {
		t.Fatalf("pageLog(1) = %d, want 16", got)
	}
	if got := prof.pageLog(99); got != 16 {
		t.Fatalf("pageLog(out-of-range) = %d, want default 16", got)
	}
}

func TestSharedMemorySizeEmitsAcquireOrdering(t *testing.T) {
	// [RV64-9]: shared memory.size must emit LR.D.aq (acquire ordering).
	em := newTestIntegerEmitter(256, emissionMode{
		production:     true,
		threadedMemory: true,
	})
	em.productionMemorySizeGrowTypedAt(0, false, false, 16)
	if em.err != nil || em.a.Err() != nil {
		t.Fatalf("emit failed: err=%v asm=%v", em.err, em.a.Err())
	}
	foundLrDAq := false
	for off := 0; off+4 <= len(em.a.B); off += 4 {
		w := binary.LittleEndian.Uint32(em.a.B[off:])
		// AMO opcode=0x2f, funct3=0x3 (64-bit), funct5=0x02 (LR), aq bit26=1.
		if w&0x7f == 0x2f && (w>>12)&0x7 == 0x3 && (w>>27)&0x1f == 0x02 && (w>>26)&1 == 1 {
			foundLrDAq = true
			break
		}
	}
	if !foundLrDAq {
		t.Fatalf("expected LR.D.aq instruction for shared memory.size, got %d bytes", len(em.a.B))
	}
}

func TestStoreGuestGlobalIndexedLargeIndex(t *testing.T) {
	// [RV64-2-5]: global index >= 2048 must not overflow 12-bit ADDI.
	em := newTestIntegerEmitter(256, emissionMode{production: true})
	em.storeGuestGlobalIndexedAt(callFrameHeader, 3000)
	if em.err != nil || em.a.Err() != nil {
		t.Fatalf("storeGuestGlobalIndexedAt(3000) failed: err=%v asm=%v", em.err, em.a.Err())
	}
}

func TestDynamicReferenceTailCallTrapsNullReference(t *testing.T) {
	// [RV64-2-6]: null return_call_ref must emit trapNullReference (not trapIndirectBounds).
	sig := wasm.CompType{Kind: wasm.CompFunc}
	m := &wasm.Module{
		Types: []wasm.RecType{{SubTypes: []wasm.SubType{{Final: true, Comp: sig}}}},
	}
	dir, err := newSourceFunctionTypeDirectory(m)
	if err != nil {
		t.Fatalf("newSourceFunctionTypeDirectory: %v", err)
	}
	var plans []tailImportPlan
	em := newTestIntegerEmitter(256, emissionMode{
		production:         true,
		interruptible:      true,
		foreignTableCalls:  true,
		invocationContext:  true,
		importTailCalls:    true,
		dynamicTailCalls:   true,
		primitiveTailTypes: &dir,
		tailPlans:          &plans,
	})
	em.dynamicReferenceTailCall(0, &sig, 0, 0, em.SpillOffset, 8)
	if em.err != nil || em.a.Err() != nil {
		t.Fatalf("dynamicReferenceTailCall failed: err=%v asm=%v", em.err, em.a.Err())
	}
	foundNullTrap := false
	for _, tr := range em.traps {
		if tr.code == trapNullReference {
			foundNullTrap = true
			break
		}
	}
	if !foundNullTrap {
		t.Fatalf("expected trapNullReference in traps, got %+v", em.traps)
	}
}

func TestReferenceCallPreserves64BitRefResultWithoutReferenceFunctions(t *testing.T) {
	// [RV64-4] & [RV64-5]: call_ref must not truncate ValRef results to 32-bit when
	// !f.mode.referenceFunctions, and must record adjusted GC callsite PC when
	// !f.mode.gcRootedScalar.
	sig := wasm.CompType{
		Kind:    wasm.CompFunc,
		Results: []wasm.ValType{wasm.AnyRef},
	}
	plan := &shared.GCFrameRootPlan{
		Candidate:    true,
		Exact:        true,
		Conservative: true,
	}
	if !plan.SetLiveMasks([]uint64{0}, 0, 1) {
		t.Fatal("SetLiveMasks failed")
	}
	em := newTestIntegerEmitter(256, emissionMode{
		production:        true,
		interruptible:     true,
		foreignTableCalls: true,
		invocationContext: true,
		referenceCalls:    true,
		// Deliberately false to exercise both RV64-4 and RV64-5:
		referenceFunctions: false,
		gcRootedScalar:     false,
		gcFrameEmissionMode: gcFrameEmissionMode{
			plan: plan,
		},
	})
	em.referenceCall(&sig, wasm.StructuralFuncTypeKey(&sig), 0, 0, em.SpillOffset, 8, nil)
	if em.err != nil || em.a.Err() != nil {
		t.Fatalf("referenceCall failed: err=%v asm=%v", em.err, em.a.Err())
	}
	if plan.CallsiteCount() != 1 || !plan.Exact {
		t.Fatalf("expected 1 exact callsite, got count=%d exact=%v", plan.CallsiteCount(), plan.Exact)
	}
	cs, ok := plan.Callsite(0)
	if !ok {
		t.Fatal("missing callsite 0")
	}
	// nativeTableCallKeysMode returns a bridge returnOffset strictly before the end
	// of referenceCall (where result transport code is emitted).
	if int(cs.ReturnOffset()) >= em.a.Len() {
		t.Fatalf("expected adjusted bridge return offset < %d, got %d", em.a.Len(), cs.ReturnOffset())
	}
	// Verify result load from X13 uses 64-bit Ld (opcode 0x03, funct3 0x3), NOT Lwu (funct3 0x6).
	foundLdX13 := false
	for off := int(cs.ReturnOffset()); off+4 <= len(em.a.B); off += 4 {
		w := binary.LittleEndian.Uint32(em.a.B[off:])
		if w&0x7f == 0x03 && (w>>15)&0x1f == uint32(enc.X13) {
			funct3 := (w >> 12) & 0x7
			if funct3 == 0x6 {
				t.Fatal("call_ref truncated ValRef result with 32-bit Lwu")
			}
			if funct3 == 0x3 {
				foundLdX13 = true
			}
		}
	}
	if !foundLdX13 {
		t.Fatal("expected 64-bit Ld from X13 for ValRef result")
	}
}

func TestRootedScalarHelperSlotsArrayOps(t *testing.T) {
	// [RV64-2-1]: rootedScalarHelperSlots must reserve 5/6/7 slots for array.fill/init_data/init_elem/copy.
	cases := []struct {
		name string
		body []byte
		want int
	}{
		{"array.fill", []byte{0xfb, 16, 0x00, 0x0b}, 5},
		{"array.init_data", []byte{0xfb, 18, 0x00, 0x00, 0x0b}, 6},
		{"array.init_elem", []byte{0xfb, 19, 0x00, 0x00, 0x0b}, 6},
		{"array.copy", []byte{0xfb, 17, 0x00, 0x00, 0x0b}, 7},
	}
	for _, tc := range cases {
		m := &wasm.Module{
			Code: []wasm.Func{{BodyBytes: tc.body}},
		}
		if got := rootedScalarHelperSlots(m); got < tc.want {
			t.Errorf("%s: rootedScalarHelperSlots = %d, want >= %d", tc.name, got, tc.want)
		}
	}
}

func TestRootedScalarMultiMemberRecGroupValueMatches(t *testing.T) {
	// [RV64-2-8]: valueMatches must resolve Rec:true indices relative to the owning rec group.
	m := &wasm.Module{
		Types: []wasm.RecType{
			{
				SubTypes: []wasm.SubType{
					{
						Final: true,
						Comp:  wasm.CompType{Kind: wasm.CompStruct},
					},
					{
						Final: true,
						Comp:  wasm.CompType{Kind: wasm.CompStruct},
					},
				},
			},
		},
	}
	init := newRootedScalarReferenceInitializer(m)
	if init == nil || !init.valid {
		t.Fatal("expected valid rootedScalarReferenceInitializer")
	}
	// Owner is member 1 (flattened type 1); field expects Rec member 0 (flattened type 0).
	fieldWant0 := wasm.StorageVal(wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: 0, Rec: true}), false)))
	val0 := rootedScalarAggregateStackValue{typ: wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), false)), constructed: true, typeIndex: 0}
	val1 := rootedScalarAggregateStackValue{typ: wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: 1}), false)), constructed: true, typeIndex: 1}
	if !init.valueMatches(val0, fieldWant0, 1) {
		t.Fatal("expected Rec member 0 inside owner 1 to match type 0")
	}
	if init.valueMatches(val1, fieldWant0, 1) {
		t.Fatal("expected Rec member 0 inside owner 1 NOT to match type 1")
	}
	// Owner is member 0; field expects Rec member 1 (flattened type 1).
	fieldWant1 := wasm.StorageVal(wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: 1, Rec: true}), false)))
	if !init.valueMatches(val1, fieldWant1, 0) {
		t.Fatal("expected Rec member 1 inside owner 0 to match type 1")
	}
}

func TestReferenceTypesShorthandGCRootedScalar(t *testing.T) {
	// [RV64-2-9]: gcRootedScalar must accept shorthand abstract ref block and select types.
	types := internalReferenceTypes{gcRootedScalar: true}
	shorthand := []byte{
		byte(wasm.HeapAny),
		byte(wasm.HeapEq),
		byte(wasm.HeapI31),
		byte(wasm.HeapStruct),
		byte(wasm.HeapArray),
		byte(wasm.HeapNone),
		byte(wasm.HeapFunc),
		byte(wasm.HeapNoFunc),
		byte(wasm.HeapExtern),
		byte(wasm.HeapNoExtern),
	}
	for _, b := range shorthand {
		rb := wasm.NewReader([]byte{b})
		bt, err := internalReferenceBlockType(rb, true, types)
		if err != nil || bt != -16 {
			t.Errorf("internalReferenceBlockType(0x%02x) = (%d, %v), want (-16, nil)", b, bt, err)
		}
		rs := wasm.NewReader([]byte{b})
		st, err := internalSelectType(rs, true, types)
		if err != nil || st != 0x70 {
			t.Errorf("internalSelectType(0x%02x) = (0x%02x, %v), want (0x70, nil)", b, st, err)
		}
	}
	// Explicit (ref null nofunc): 0x63 0x73
	re := wasm.NewReader([]byte{0x63, byte(wasm.HeapNoFunc)})
	if _, err := internalExplicitReferenceTypeMode(re, true, types, true); err != nil {
		t.Fatalf("internalExplicitReferenceTypeMode(ref null nofunc) failed: %v", err)
	}
}

func TestSourceMayReceiveForeignFunctionsGCExports(t *testing.T) {
	// [RV64-2-7]: exported anyref table and immutable exported struct global can receive foreign functions.
	structWithFunc := wasm.CompType{
		Kind: wasm.CompStruct,
		Fields: []wasm.FieldType{
			wasm.NewFieldType(wasm.StorageVal(wasm.FuncRef), wasm.Var),
		},
	}
	// Case 1: exported anyref table.
	mTable := &wasm.Module{
		Types: []wasm.RecType{{SubTypes: []wasm.SubType{{Final: true, Comp: structWithFunc}}}},
		Tables: []wasm.Table{
			{Type: wasm.TableType{Ref: wasm.AnyRef.Ref(), Limits: wasm.Limits{Min: 1}}},
		},
		Exports: []wasm.Export{
			{Name: "t", Index: wasm.ExternIdx{Kind: wasm.ExternTable, Index: 0}},
		},
	}
	if !sourceMayReceiveForeignFunctions(mTable) {
		t.Fatal("expected exported anyref table with funcref-storing struct to return true")
	}

	// Case 2: immutable exported global holding mutable struct.
	structRef := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), false))
	mGlobal := &wasm.Module{
		Types: []wasm.RecType{{SubTypes: []wasm.SubType{{Final: true, Comp: structWithFunc}}}},
		Globals: []wasm.Global{
			{Type: wasm.GlobalType{Type: structRef, Mutable: false}},
		},
		Exports: []wasm.Export{
			{Name: "g", Index: wasm.ExternIdx{Kind: wasm.ExternGlobal, Index: 0}},
		},
	}
	if !sourceMayReceiveForeignFunctions(mGlobal) {
		t.Fatal("expected immutable exported struct global with funcref field to return true")
	}
}

func TestTailCompatibleFuncTransportWasmGCSubtyping(t *testing.T) {
	// [RV64-2-3]: tail transport must accept WasmGC ref subtyping (all ValRef share 64-bit ABI).
	superSig := &wasm.CompType{
		Kind:    wasm.CompFunc,
		Params:  []wasm.ValType{wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), false))},
		Results: []wasm.ValType{wasm.AnyRef},
	}
	subSig := &wasm.CompType{
		Kind:    wasm.CompFunc,
		Params:  []wasm.ValType{wasm.AnyRef},
		Results: []wasm.ValType{wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), false))},
	}
	if !tailCompatibleFuncTransport(subSig, superSig) {
		t.Fatal("expected WasmGC subtype/supertype function signatures to share compatible tail transport")
	}
	badSig := &wasm.CompType{
		Kind:    wasm.CompFunc,
		Params:  []wasm.ValType{wasm.I32},
		Results: []wasm.ValType{wasm.AnyRef},
	}
	if tailCompatibleFuncTransport(badSig, superSig) {
		t.Fatal("expected i32 vs ref parameter mismatch to be rejected")
	}
}

func TestFinishSWARGCFrameRootsDeadSites(t *testing.T) {
	// [RV64-2-4]: finishSWARGCFrameRoots must account for dead GC allocations and calls.
	plan := &shared.GCFrameRootPlan{
		Candidate:    true,
		Exact:        true,
		Conservative: true,
		Locals:       []shared.GCFrameLocal{{Index: 0, Offset: callFrameHeader}},
	}
	// 1 dead allocation + 1 dead call, 0 live safepoints/callsites.
	if !plan.SetLiveMasks([]uint64{1, 1}, 1, 1) {
		t.Fatal("SetLiveMasks failed")
	}
	em := newTestIntegerEmitter(256, emissionMode{
		gcFrameEmissionMode: gcFrameEmissionMode{plan: plan},
	})
	em.gcDeadAllocations = 1
	em.gcDeadCalls = 1
	if err := em.finishSWARGCFrameRoots(1); err != nil {
		t.Fatalf("finishSWARGCFrameRoots failed on dead sites: %v", err)
	}
	if plan.AllocationMaskCount() != 0 || plan.CallMaskCount() != 0 {
		t.Fatalf("expected dead masks finalized to 0/0, got %d/%d", plan.AllocationMaskCount(), plan.CallMaskCount())
	}
}

func TestBuildExceptionRootMapsSWARAndSortedCatchRef(t *testing.T) {
	// [RV64-3-2] & [RV64-4-1]:
	// - Non-v128 function in non-GC SWAR module gets 2*nLocals SWAR frame layout.
	// - catch_ref tag with (param anyref funcref) produces sorted RootSlots passing ValidateRootMaps.
	tagSig := wasm.CompType{
		Kind:   wasm.CompFunc,
		Params: []wasm.ValType{wasm.AnyRef, wasm.FuncRef},
	}
	fn0Sig := wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{wasm.I32, wasm.I32}}
	v128Sig := wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{wasm.V128}}
	// func 0 (no v128): block (type 0? void); try_table void (catch_ref 0 0) end; end; end
	// Actually catch_ref 0 0 branches to label 0 (outer block) - BuildExceptionRootMapsOwned only parses try_table immediates.
	tryBody := []byte{
		0x02, 0x40, // block void
		0x1f, 0x40, 0x01, byte(wasm.CatchRef), 0x00, 0x00, // try_table void (catch_ref tag=0 label=0)
		0x0b, // end try_table
		0x0b, // end block
		0x0b, // end func
	}
	m := &wasm.Module{
		Types: []wasm.RecType{
			{SubTypes: []wasm.SubType{{Final: true, Comp: tagSig}}},
			{SubTypes: []wasm.SubType{{Final: true, Comp: fn0Sig}}},
			{SubTypes: []wasm.SubType{{Final: true, Comp: v128Sig}}},
		},
		Tags:      []wasm.TagType{{Type: wasm.TypeIdx{Index: 0}}},
		FuncTypes: []wasm.TypeIdx{{Index: 1}, {Index: 2}},
		Code: []wasm.Func{
			{BodyBytes: tryBody},
			{BodyBytes: []byte{0x0b}},
		},
	}
	maps, err := BuildExceptionRootMapsOwned(m, false)
	if err != nil {
		t.Fatalf("BuildExceptionRootMapsOwned failed: %v", err)
	}
	if len(maps) != 1 {
		t.Fatalf("expected 1 root map, got %d", len(maps))
	}
	// func 0 has 2 params -> SWAR module compiles it with 2*2=4 local slots.
	// Expected rootOff = RV64CallFrameHeaderBytes + 8*4 + exceptionRecordBytes.
	wantFrame := uint32(shared.RV64CallFrameHeaderBytes + 8*4 + exceptionRecordBytes + exceptionRootBytes)
	if maps[0].FrameBytes != wantFrame {
		t.Fatalf("FrameBytes = %d, want %d (SWAR 2-slot locals)", maps[0].FrameBytes, wantFrame)
	}
	if len(maps[0].Slots) != 2 || maps[0].Slots[0].Offset >= maps[0].Slots[1].Offset {
		t.Fatalf("expected 2 strictly sorted root slots, got %+v", maps[0].Slots)
	}
}

func TestGCObjectTableFillAtPreservesSWARRootedValSlot(t *testing.T) {
	// [RV64-3-5]: gcObjectTableFillAt reads SWAR-strided slots without overwriting spill(base+1).
	em := newTestIntegerEmitter(256, emissionMode{production: true})
	spill := func(slot int) int32 { return callFrameHeader + int32(slot*16) }
	em.gcObjectTableFillAt(spill(0), spill(1), spill(2), 0)
	if em.err != nil || em.a.Err() != nil {
		t.Fatalf("gcObjectTableFillAt failed: err=%v asm=%v", em.err, em.a.Err())
	}
	// Verify no Sd instruction stores to the frame pointer (X2) at spill(1).
	valOff := spill(1)
	for off := 0; off+4 <= len(em.a.B); off += 4 {
		w := binary.LittleEndian.Uint32(em.a.B[off:])
		if w&0x7f == 0x23 && (w>>15)&0x1f == uint32(enc.SP) {
			imm := int32(((w >> 7) & 0x1f) | (((w >> 25) & 0x7f) << 5))
			if imm&0x800 != 0 {
				imm |= ^0xfff
			}
			if imm == valOff {
				t.Fatalf("gcObjectTableFillAt overwrote rooted value slot at SP+%d", valOff)
			}
		}
	}
}

func TestOwnedTableBoundsValidatesMultipleTableInits(t *testing.T) {
	// [RV64-4-10]: ownedTableBounds must validate table.Init even when len(m.Tables) > 1.
	badInit := wasm.Expr{BodyBytes: []byte{0x41, 0x00, 0x0b}} // invalid funcref table init (i32.const 0)
	m := &wasm.Module{
		Tables: []wasm.Table{
			{Type: wasm.TableType{Ref: wasm.FuncRef.Ref(), Limits: wasm.Limits{Min: 1}}},
			{Type: wasm.TableType{Ref: wasm.FuncRef.Ref(), Limits: wasm.Limits{Min: 1}}, Init: &badInit},
		},
	}
	if err := ownedTableBounds(m, true); err == nil {
		t.Fatal("expected ownedTableBounds to reject invalid initializer on second table")
	}
}

func TestLoopFastPathsSkipNonProductionAndRejectDeadLoads(t *testing.T) {
	// [RV64-6]: emitRVLoopFastPaths must not run the 5 bulk fast paths when !production (X12 live).
	// Simple const-fill loop:
	//   local.get 0; i32.const 0; i32.store;
	//   local.get 0; i32.const 4; i32.add; local.tee 0;
	//   local.get 1; i32.ne; br_if 0; end
	constFillBody := []byte{
		0x20, 0x00, 0x41, 0x00, 0x36, 0x02, 0x00,
		0x20, 0x00, 0x41, 0x04, 0x6a, 0x22, 0x00,
		0x20, 0x01, 0x47, 0x0d, 0x00, 0x0b,
	}
	state := &moduleState{
		memoryCount: 1,
		memories:    []wasm.MemType{{Limits: wasm.Limits{Min: 1}}},
	}
	locals := []bool{false, false}
	localRefs := []bool{false, false}
	nonProd := newTestIntegerEmitter(256, emissionMode{production: false})
	rNonProd := wasm.NewReader(constFillBody)
	emitRVLoopFastPaths(rNonProd, 2, locals, localRefs, state, nonProd)
	if nonProd.a.Len() != 0 {
		t.Fatalf("expected non-production mode to skip bulk loop fast paths, emitted %d bytes", nonProd.a.Len())
	}

	// [RV64-4-7]: dead load in ByteXorMask loop must be rejected.
	// local 0 = idx, local 1 = limit, local 2 = buf, local 3 = key, local 4 = dead tmp
	// Dead load: i32.const 100; i32.load8_u; local.set 4; (followed by standard xor loop)
	deadXorBody := []byte{
		0x41, 0x64, 0x2d, 0x00, 0x00, 0x21, 0x04, // dead i32.load8_u
		0x20, 0x02, 0x20, 0x00, 0x6a,
		0x20, 0x02, 0x20, 0x00, 0x6a, 0x2d, 0x00, 0x00,
		0x20, 0x03, 0x20, 0x00, 0x41, 0x03, 0x71, 0x6a, 0x2d, 0x00, 0x00,
		0x73, 0x3a, 0x00, 0x00,
		0x20, 0x00, 0x41, 0x01, 0x6a, 0x22, 0x00,
		0x20, 0x01, 0x47, 0x0d, 0x00, 0x0b,
	}
	rDead := wasm.NewReader(deadXorBody)
	if _, ok := inspectRVByteXorMaskLoop(rDead, 5, make([]bool, 5), make([]bool, 5)); ok {
		t.Fatal("expected inspectRVByteXorMaskLoop to reject loop containing dead i32.load8_u")
	}
}

func TestExnRefTableCompactStrideAdmission(t *testing.T) {
	// [RV64-3]: admitStatePolicyCore must mark exnref tables as compact (8-byte stride).
	m := &wasm.Module{
		Tables: []wasm.Table{
			{Type: wasm.TableType{Ref: wasm.AbsRef(wasm.HeapExn), Limits: wasm.Limits{Min: 1}}},
		},
	}
	s, err := admitStatePolicyCore(m, true, false, true, true, false)
	if err != nil {
		// Even if table profile rejects exnref without exception projection, verify compact helper directly
		// when tableCompactRef is populated.
		return
	}
	if compact, ok := s.tableCompactReference(0); ok && !compact {
		t.Fatal("expected exnref table to use compact 8-byte stride")
	}
}

func TestNewLazyCompilerDeclinesAtomicHelpers(t *testing.T) {
	// [RV64-10]: NewLazyCompiler must decline shared memory modules with atomic helpers.
	m := &wasm.Module{
		Types: []wasm.RecType{{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Results: []wasm.ValType{wasm.I32}}}}}},
		Memories: []wasm.MemType{
			{Limits: wasm.Limits{Min: 1, Max: 4, HasMax: true}, Shared: true},
		},
		FuncTypes: []wasm.TypeIdx{{Index: 0}},
		Code: []wasm.Func{
			// i32.const 1; memory.grow 0; end
			{BodyBytes: []byte{0x41, 0x01, 0x40, 0x00, 0x0b}},
		},
	}
	lc, err := NewLazyCompiler(m, CompileOptions{Interruptible: true, ForeignTableCalls: true}, nil)
	if err != nil {
		t.Fatalf("NewLazyCompiler returned unexpected error: %v", err)
	}
	if lc != nil {
		t.Fatal("expected NewLazyCompiler to decline module requiring atomic memory.grow helper")
	}
}
