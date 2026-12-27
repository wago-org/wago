// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	x64 "github.com/wago-org/wago/src/core/encoder/amd64"
)

func newTestFn(m *wasm.Module) *fn {
	var st stack
	st.initWithCap(16)
	return &fn{
		m:  m,
		a:  &x64.Asm{},
		s:  &st,
		sc: &scratch{},
	}
}

func testEncodeU32(b []byte, v uint32) []byte {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b = append(b, c|0x80)
		} else {
			return append(b, c)
		}
	}
}

func testEncodeI32(b []byte, v int32) []byte {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && c&0x40 == 0) || (v == -1 && c&0x40 != 0) {
			return append(b, c)
		}
		b = append(b, c|0x80)
	}
}

// [RIR-REG-1] Verify resolveSelection initializes bindings, respects defaultOff
// options (bmi2-rorx), and initializes all AMD64 GC booleans consistently.
func TestBugHunt_RIR_REG_1_KnobsSelectionConsistency(t *testing.T) {
	sel, err := resolveSelection(CompileOptions{})
	if err != nil {
		t.Fatalf("resolveSelection failed: %v", err)
	}
	if sel.Enabled("bmi2-rorx") {
		t.Fatal("default selection enabled defaultOff option bmi2-rorx by name")
	}
	if sel.EnabledOption(optBMI2Rorx) {
		t.Fatal("default selection enabled defaultOff optBMI2Rorx")
	}
	if !sel.Enabled("reg-abi") || !sel.EnabledOption(optRegABI) {
		t.Fatal("default selection disabled default-on reg-abi")
	}
	if buildfeatures.GC != 0 && !hasWagoEnv {
		for _, tc := range []struct {
			name string
			val  bool
		}{
			{"nativeGCArrayScratchEnabled", nativeGCArrayScratchEnabled},
			{"nativeGCStructInlineEnabled", nativeGCStructInlineEnabled},
			{"nativeGCStructDirectSlotsEnabled", nativeGCStructDirectSlotsEnabled},
			{"gcSharedStubsEnabled", gcSharedStubsEnabled},
			{"gcResolveReuseEnabled", gcResolveReuseEnabled},
			{"gcInlineCastsEnabled", gcInlineCastsEnabled},
			{"gcPrivateSinkDropEnabled", gcPrivateSinkDropEnabled},
		} {
			if !tc.val {
				t.Errorf("%s = false after default resolveSelection, want true", tc.name)
			}
		}
	}
}

// [AMD64-BLD-4] Verify atomicZeroNotify emits a memory-access probe in
// guardedShared mode so OOB addresses fault on the guard page.
func TestBugHunt_AMD64_BLD_4_AtomicZeroNotifyGuardedShared(t *testing.T) {
	if buildfeatures.Threads == 0 {
		t.Skip("threads disabled in build")
	}
	funcSig := wasm.SubType{Final: true, Comp: wasm.CompType{
		Kind:    wasm.CompFunc,
		Params:  []wasm.ValType{wasm.I32},
		Results: []wasm.ValType{wasm.I32},
	}}
	// (local.get 0) (i32.const 0) (memory.atomic.notify align=2 offset=0) (end)
	body := []byte{
		0x20, 0x00,
		0x41, 0x00,
		0xfe, 0x00, 0x02, 0x00,
		0x0b,
	}
	m := &wasm.Module{
		Types:     []wasm.RecType{{SubTypes: []wasm.SubType{funcSig}}},
		FuncTypes: []wasm.TypeIdx{{Index: 0}},
		Memories:  []wasm.MemType{{Limits: wasm.Limits{Min: 1, Max: 1, HasMax: true}, Shared: true}},
		Code:      []wasm.Func{{BodyBytes: body}},
		Exports:   []wasm.Export{{Name: "f", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 0}}},
	}
	cmGuarded, err := CompileModuleWith(m, CompileOptions{ElideBoundsChecks: true})
	if err != nil {
		t.Fatalf("CompileModule guarded failed: %v", err)
	}
	// MFENCE is 0x0F 0xAE 0xF0; a 32-bit indexed load (opcode 0x8B) must precede
	// MFENCE in the guarded shared path so OOB addresses trigger TrapMemOOB.
	mfenceIdx := bytes.Index(cmGuarded.Code, []byte{0x0f, 0xae, 0xf0})
	if mfenceIdx < 0 {
		t.Fatalf("expected MFENCE in atomicZeroNotify guarded code")
	}
	if bytes.IndexByte(cmGuarded.Code[:mfenceIdx], 0x8b) < 0 {
		t.Fatalf("expected 32-bit load probe (0x8b) before MFENCE in guarded atomicZeroNotify")
	}
}

// [AMD64-BLD-10] Verify straightLineLoadExtent offsets local indices by f.localBase.
func TestBugHunt_AMD64_BLD_10_StraightLineLoadExtentLocalBase(t *testing.T) {
	// local.get 0; i32.load align=2 offset=16; local.set 0; local.get 0; i32.load align=2 offset=64; end
	var body []byte
	body = append(body, 0x20, 0x00)
	body = append(body, 0x28, 0x02, 16)
	body = append(body, 0x21, 0x00)
	body = append(body, 0x20, 0x00)
	body = append(body, 0x28, 0x02, 64)
	body = append(body, 0x0b)

	f := &fn{localBase: 4}
	r := wasm.NewReader(body)
	// Caller/inlined local index is 0 + localBase = 4.
	got := f.straightLineLoadExtent(r, 1, 4, 4)
	if got != 20 {
		t.Fatalf("straightLineLoadExtent with localBase=4 got %d, want 20 (must stop at local.set 0)", got)
	}
}

// [GCOPT-1 / AMD64-BLD-2 / AMD64-GC2-3] Verify gcArrayNewFillPlan.finish clears
// gcPendingReference and array.new skips skipProvedGCAllocationCast when fused.
func TestBugHunt_GCOPT_1_ArrayNewFillClearsPendingRef(t *testing.T) {
	if buildfeatures.GC == 0 {
		t.Skip("GC disabled in build")
	}
	arrType := wasm.SubType{Final: true, Comp: wasm.CompType{
		Kind:  wasm.CompArray,
		Array: wasm.NewFieldType(wasm.StorageVal(wasm.I32), wasm.Var),
	}}
	anyref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
	arrRef := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), false))
	funcSig := wasm.SubType{Final: true, Comp: wasm.CompType{
		Kind:    wasm.CompFunc,
		Params:  []wasm.ValType{wasm.I32, anyref},
		Results: []wasm.ValType{arrRef},
	}}
	// local 0: i32 fillVal, local 1: anyref other, local 2: (ref null $arr)
	// i32.const 0; i32.const 4; array.new 0; local.set 2;
	// local.get 2; i32.const 0; local.get 0; i32.const 4; array.fill 0;
	// local.get 1; ref.cast (ref 0); end
	body := []byte{
		0x41, 0x00,
		0x41, 0x04,
		0xfb, 0x06, 0x00,
		0x21, 0x02,
		0x20, 0x02,
		0x41, 0x00,
		0x20, 0x00,
		0x41, 0x04,
		0xfb, 0x10, 0x00,
		0x20, 0x01,
		0xfb, 0x16, 0x00,
		0x0b,
	}
	m := &wasm.Module{
		Types: []wasm.RecType{
			{SubTypes: []wasm.SubType{arrType}},
			{SubTypes: []wasm.SubType{funcSig}},
		},
		FuncTypes: []wasm.TypeIdx{{Index: 1}},
		Code: []wasm.Func{{
			Locals:    wasm.Locals{Runs: []wasm.LocalRun{{Count: 1, Type: arrRef}}},
			BodyBytes: body,
		}},
		Exports: []wasm.Export{{Name: "f", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 0}}},
	}
	opts := CompileOptions{GCStructHelpers: true, GCArrayHelpers: true}
	var stats ModuleStats
	if diagnosticsEnabled {
		opts.Stats = &stats
	}
	cm, err := CompileModuleWith(m, opts)
	if err != nil {
		t.Fatalf("CompileModule failed: %v", err)
	}
	if diagnosticsEnabled && len(stats.Funcs) > 0 && stats.Funcs[0] != nil && stats.Funcs[0].Peephole["gc-allocation-cast-elide"] != 0 {
		t.Fatalf("gc-allocation-cast-elide fired %d times on fused array.new+fill followed by unrelated ref.cast", stats.Funcs[0].Peephole["gc-allocation-cast-elide"])
	}
	// If the unrelated ref.cast on local 1 (anyref) were erroneously elided,
	// no GC cast helper or null/type check would be emitted for it; verify
	// compiled code is non-empty and differs from a version without ref.cast.
	mNoCast := *m
	mNoCast.Code = []wasm.Func{{
		Locals:    m.Code[0].Locals,
		BodyBytes: append(append([]byte(nil), body[:len(body)-4]...), 0x0b), // drop ref.cast (3 bytes), keep local.get 1 + end
	}}
	cmNoCast, err := CompileModuleWith(&mNoCast, CompileOptions{GCStructHelpers: true, GCArrayHelpers: true})
	if err != nil {
		t.Fatalf("CompileModule without ref.cast failed: %v", err)
	}
	if len(cm.Code) <= len(cmNoCast.Code) {
		t.Fatalf("fused array.new+fill + unrelated ref.cast code size %d <= no-cast size %d (cast was elided!)", len(cm.Code), len(cmNoCast.Code))
	}
	// Also directly verify gcArrayNewFillPlan.finish clears gcPendingReference
	// and propagates the fact to objectLocal.
	sel, err := resolveSelection(CompileOptions{})
	if err != nil {
		t.Fatalf("resolveSelection failed: %v", err)
	}
	f := newTestFn(m)
	f.policy = CodegenPolicy{Selection: sel}
	f.gcStructHelpers = true
	f.nLocals = 3
	f.localType = []machineType{mtI32, mtI64, mtI64}
	f.localSlot = []uint32{0, 1, 2}
	f.locals = []localDef{
		{reg: regNone, typ: mtI32, state: lsMem},
		{reg: regNone, typ: mtI64, state: lsMem},
		{reg: regNone, typ: mtI64, state: lsMem},
	}
	f.pushReg(RAX, mtI64)
	f.gcPendingReference = gcReferenceTypeFact{
		typeIndex: 0,
		flags:     gcReferenceFactValid | gcReferenceFactExact,
	}
	p := gcArrayNewFillPlan{
		objectLocal: 2,
		afterSet:    *wasm.NewReader([]byte{0x0b}),
		afterFill:   *wasm.NewReader([]byte{0x0b}),
	}
	r := wasm.NewReader(body)
	p.finish(f, r)
	if f.gcPendingReference.valid() {
		t.Fatal("gcArrayNewFillPlan.finish left f.gcPendingReference.valid() == true")
	}
	if fact, ok := f.gcLocalTypeFacts.get(2); !ok || fact.typeIndex != 0 || fact.flags&gcReferenceFactExact == 0 {
		t.Fatalf("gcArrayNewFillPlan.finish did not propagate fact to objectLocal 2: (%+v, %v)", fact, ok)
	}
}

// [SIMD-GC-3 / GCABI-3,4 / AMD64-BLD-5] Verify v6 direct struct/array ops
// compile cleanly under register pressure and with deferred operands.
func TestBugHunt_GCABI_V6DirectOpsCompile(t *testing.T) {
	if buildfeatures.GC == 0 {
		t.Skip("GC disabled in build")
	}
	arrType := wasm.SubType{Final: true, Comp: wasm.CompType{
		Kind:  wasm.CompArray,
		Array: wasm.NewFieldType(wasm.StorageVal(wasm.I32), wasm.Var),
	}}
	stType := wasm.SubType{Final: true, Comp: wasm.CompType{
		Kind: wasm.CompStruct,
		Fields: []wasm.FieldType{
			wasm.NewFieldType(wasm.StorageVal(wasm.I32), wasm.Var),
			wasm.NewFieldType(wasm.StorageVal(wasm.F64), wasm.Var),
		},
	}}
	arrRef := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), false))
	stRef := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: 1}), false))
	funcSig := wasm.SubType{Final: true, Comp: wasm.CompType{
		Kind:    wasm.CompFunc,
		Params:  []wasm.ValType{arrRef, stRef, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.F64},
		Results: []wasm.ValType{wasm.I32},
	}}
	// Exercise struct.set, struct.get, array.len, array.set, array.get, array.fill
	// with deferred trapping/arithmetic expressions on the stack.
	body := []byte{
		// struct.set 1 0 with deferred i32.div_s value
		0x20, 0x01,
		0x20, 0x02, 0x20, 0x03, 0x6d, // div_s
		0xfb, 0x05, 0x01, 0x00,
		// struct.set 1 1 (f64)
		0x20, 0x01, 0x20, 0x06,
		0xfb, 0x05, 0x01, 0x01,
		// array.set 0 with deferred idx & val
		0x20, 0x00,
		0x20, 0x02, 0x41, 0x01, 0x6a,
		0x20, 0x03, 0x20, 0x04, 0x74, // shl
		0xfb, 0x0e, 0x00,
		// array.fill 0 with deferred expressions (div_s, add, shl)
		0x20, 0x00,
		0x20, 0x02, 0x41, 0x00, 0x6a,
		0x20, 0x03, 0x20, 0x04, 0x6d,
		0x20, 0x05, 0x41, 0x01, 0x6a,
		0xfb, 0x10, 0x00,
		// push pending div_s, then array.get + struct.get + array.len
		0x20, 0x02, 0x20, 0x03, 0x6d,
		0x20, 0x00, 0x20, 0x04, 0xfb, 0x0b, 0x00,
		0x6a,
		0x20, 0x01, 0xfb, 0x02, 0x01, 0x00,
		0x6a,
		0x20, 0x00, 0xfb, 0x0f,
		0x6a,
		0x0b,
	}
	m := &wasm.Module{
		Types: []wasm.RecType{
			{SubTypes: []wasm.SubType{arrType}},
			{SubTypes: []wasm.SubType{stType}},
			{SubTypes: []wasm.SubType{funcSig}},
		},
		FuncTypes: []wasm.TypeIdx{{Index: 2}},
		Code:      []wasm.Func{{BodyBytes: body}},
		Exports:   []wasm.Export{{Name: "f", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 0}}},
	}
	if _, err := CompileModuleWith(m, CompileOptions{GCStructHelpers: true, GCArrayHelpers: true, GCV6ABI: true}); err != nil {
		t.Fatalf("CompileModule with GCV6ABI failed: %v", err)
	}
}

// [AMD64-EMIT-1 / AMD64-BLD-6] Verify emitGCI31Test uses FuncTypeIndex rather
// than indexing FuncTypes with a global function index when imports exist.
func TestBugHunt_AMD64_EMIT_1_I31TestWithImportedFuncs(t *testing.T) {
	if buildfeatures.GC == 0 {
		t.Skip("GC disabled in build")
	}
	sig0 := wasm.SubType{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Results: []wasm.ValType{wasm.I32}}}
	sig1 := wasm.SubType{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{wasm.I64}, Results: []wasm.ValType{wasm.I64}}}
	m := &wasm.Module{
		Types: []wasm.RecType{
			{SubTypes: []wasm.SubType{sig0}},
			{SubTypes: []wasm.SubType{sig1}},
		},
		Imports: []wasm.Import{
			{Module: "env", Name: "imp0", Type: wasm.NewFuncExternType(wasm.TypeIdx{Index: 0})},
			{Module: "env", Name: "imp1", Type: wasm.NewFuncExternType(wasm.TypeIdx{Index: 0})},
		},
		// Global func 2 -> local 0 (sig0); global func 3 -> local 1 (sig1).
		FuncTypes: []wasm.TypeIdx{{Index: 0}, {Index: 1}},
	}
	f := newTestFn(m)
	f.pushValue(storage{kind: stFuncRef, typ: mtI64, aux: 3}) // global idx 3 == local 1 (sig1)
	r := wasm.NewReader([]byte{0x01})                         // heap type 1 (sig1)
	if err := f.emitGCI31Test(20, r); err != nil {
		t.Fatalf("emitGCI31Test failed: %v", err)
	}
	top := f.s.back()
	if top == nil || !top.isValue() || top.st.kind != stConst || top.st.cval != 1 {
		t.Fatalf("ref.test (ref sig1) on global func 3 (type sig1) = %+v, want const 1", top.st)
	}
	f.popValue()
	f.pushValue(storage{kind: stFuncRef, typ: mtI64, aux: 3})
	r2 := wasm.NewReader([]byte{0x00}) // heap type 0 (sig0)
	if err := f.emitGCI31Test(20, r2); err != nil {
		t.Fatalf("emitGCI31Test mismatch failed: %v", err)
	}
	top = f.s.back()
	if top == nil || !top.isValue() || top.st.kind != stConst || top.st.cval != 0 {
		t.Fatalf("ref.test (ref sig0) on global func 3 (type sig1) = %+v, want const 0", top.st)
	}
}

// [AMD64-EMIT-2] Verify gcFrameRefType and gcFrameRefTypeInType preserve TypeIdx.Rec.
func TestBugHunt_AMD64_EMIT_2_GCFrameRefTypeRec(t *testing.T) {
	funcType := wasm.SubType{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc}}
	structType := wasm.SubType{Final: true, Comp: wasm.CompType{Kind: wasm.CompStruct}}
	m := &wasm.Module{
		Types: []wasm.RecType{
			{SubTypes: []wasm.SubType{funcType}},             // flat 0: func
			{SubTypes: []wasm.SubType{structType, funcType}}, // flat 1: struct, flat 2: func
		},
	}
	recLocal0 := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: 0, Rec: true}), false))
	recLocal1 := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: 1, Rec: true}), false))
	if !gcFrameRefType(m, recLocal0) {
		t.Fatal("gcFrameRefType(rec-local 0) = false, want true (must not confuse with module type 0 func)")
	}
	if !gcFrameRefTypeInType(m, 1, recLocal0) {
		t.Fatal("gcFrameRefTypeInType(owner=1, rec-local 0) = false, want true (struct)")
	}
	if gcFrameRefTypeInType(m, 1, recLocal1) {
		t.Fatal("gcFrameRefTypeInType(owner=1, rec-local 1) = true, want false (func)")
	}
}

// [AMD64-BLD-7 / SIMD-GC-4 / AMD64-BLD-8] Verify nullable i31/func casts hoist
// allocReg before conditional jump and br_on_cast handles defined func targets
// without marking non-GC refs as GC roots.
func TestBugHunt_AMD64_BLD_7_8_CastsAndBranchCastFuncTarget(t *testing.T) {
	if buildfeatures.GC == 0 {
		t.Skip("GC disabled in build")
	}
	funcTarget := wasm.SubType{Final: false, Comp: wasm.CompType{Kind: wasm.CompFunc, Results: []wasm.ValType{wasm.I32}}}
	funcref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapFunc), false))
	externref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapExtern), false))
	anyref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
	callerSig := wasm.SubType{Final: true, Comp: wasm.CompType{
		Kind:    wasm.CompFunc,
		Params:  []wasm.ValType{funcref, anyref, externref},
		Results: []wasm.ValType{wasm.I32},
	}}
	// Block returning (ref null 0) via br_on_cast on funcref param 0, then
	// nullable ref.cast (ref null i31) under live values, then br_on_cast on externref.
	body := []byte{
		// block (result (ref null 0))
		0x02, 0x63, 0x00,
		0x20, 0x00,
		0xfb, 0x18, 0x03, 0x00, 0x70, 0x00, // br_on_cast flags=3 depth=0 src=func dst=0
		0x1a,             // drop non-matching funcref
		0xd0, 0x00,       // ref.null 0
		0x0b,
		0x1a, // drop
		// ref.cast (ref null i31)
		0x20, 0x01,
		0xfb, 0x17, 0x6c, // ref.cast null i31
		0x1a,
		// block (result externref)
		0x02, 0x6f,
		0x20, 0x02,
		0xfb, 0x18, 0x01, 0x00, 0x6f, 0x6f, // br_on_cast flags=1 (src null, dst non-null) externref -> (ref extern)
		0x0b,
		0x1a,
		0x41, 0x01,
		0x0b,
	}
	m := &wasm.Module{
		Types: []wasm.RecType{
			{SubTypes: []wasm.SubType{funcTarget}},
			{SubTypes: []wasm.SubType{callerSig}},
		},
		FuncTypes: []wasm.TypeIdx{{Index: 1}},
		Code:      []wasm.Func{{BodyBytes: body}},
		Exports:   []wasm.Export{{Name: "f", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 0}}},
	}
	if gcAnyHierarchyHeap(m, 0) {
		t.Fatal("gcAnyHierarchyHeap(func type 0) = true, want false")
	}
	if gcAnyHierarchyHeap(m, -16) || gcAnyHierarchyHeap(m, -17) {
		t.Fatal("gcAnyHierarchyHeap(func/extern) = true, want false")
	}
	if !gcAnyHierarchyHeap(m, -18) || !gcAnyHierarchyHeap(m, -20) {
		t.Fatal("gcAnyHierarchyHeap(any/i31) = false, want true")
	}
	if _, err := CompileModuleWith(m, CompileOptions{GCStructHelpers: true, GCTypeSubtypingRefTest: true}); err != nil {
		t.Fatalf("CompileModule br_on_cast + nullable i31 cast failed: %v", err)
	}
}

// [GCOPT-3,4 / AMD64-BLD-9] Verify local-backed constructor forwarding declines
// when dead-call-local-store is active (len(intervalLast) == nLocals), and
// tryForwardGCFreshArray16Get uses pushGCForwardedValue.
func TestBugHunt_GCOPT_3_4_ForwardDeclineAndPinnedPush(t *testing.T) {
	st := wasm.SubType{Final: true, Comp: wasm.CompType{
		Kind:   wasm.CompStruct,
		Fields: []wasm.FieldType{wasm.NewFieldType(wasm.StorageVal(wasm.I32), wasm.Var)},
	}}
	arr := wasm.SubType{Final: true, Comp: wasm.CompType{
		Kind:  wasm.CompArray,
		Array: wasm.NewFieldType(wasm.StorageVal(wasm.I32), wasm.Var),
	}}
	m := &wasm.Module{
		Types: []wasm.RecType{
			{SubTypes: []wasm.SubType{st}},
			{SubTypes: []wasm.SubType{arr}},
		},
	}
	f := newTestFn(m)
	f.nLocals = 2
	f.localType = []machineType{mtI32, mtI64}
	f.locals = []localDef{{reg: R9, typ: mtI32, state: lsReg}, {reg: regNone, typ: mtI64, state: lsMem}}
	f.intervalLast = []uint32{5, 10} // len == nLocals -> dead-call-local-store active
	f.pushValue(storage{kind: stLocalReg, typ: mtI32, reg: R9, aux: 0})
	if _, ok := f.gcFreshStructCandidate(st); ok {
		t.Fatal("gcFreshStructCandidate admitted local-backed forwarding under dead-call-local-store")
	}
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: 16})
	if _, ok := f.gcFreshArray16Candidate(1, arr.Comp.Array); ok {
		t.Fatal("gcFreshArray16Candidate admitted local-backed forwarding under dead-call-local-store")
	}
	// Now verify tryForwardGCFreshArray16Get recovers pinned local via pushGCForwardedValue.
	f.s.initWithCap(16)
	f.intervalLast = nil
	f.setGCFreshStructFact(gcFreshStructFact{
		objectLocal: 1,
		typeIndex:   1,
		value:       storage{kind: stLocalRef, typ: mtI32, aux: 0},
	})
	f.pushValue(storage{kind: stLocalRef, typ: mtI64, aux: 1})
	f.pushValue(storage{kind: stLocalRef, typ: mtI32, aux: 0})
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: 15})
	f.pushBinOp(opAnd, mtI32)
	if !f.tryForwardGCFreshArray16Get(1) {
		t.Fatal("tryForwardGCFreshArray16Get failed on valid fresh array16 fact")
	}
	top := f.s.back()
	if top == nil || !top.isValue() || top.st.kind != stLocalReg || top.st.reg != R9 {
		t.Fatalf("tryForwardGCFreshArray16Get pushed %+v, want stLocalReg R9 via pushGCForwardedValue", top.st)
	}
}

// [GCOPT-2,7 / AMD64-GC2-2,4,5,6] Verify spill-backed gcResolved invalidation
// across flush/prepareGCPureIf/retainGCResolvedAddress, and foreign anyref
// upper-32-bit checks in emitModuleGCResolveObjectStub.
func TestBugHunt_GCOPT_2_7_SpillFloorAndForeignAnyref(t *testing.T) {
	f := newTestFn(nil)
	f.spillFloor = 3
	f.gcResolved = gcResolvedObject{
		valid:         true,
		local:         0,
		typeIndex:     0,
		requiredBytes: 16,
		reg:           regNone,
		spill:         true,
		spillSlot:     2,
		previousFloor: 0,
	}
	// prepareGCPureIf and retainGCResolvedAddress must reject spill-backed certificates.
	r := wasm.NewReader([]byte{0x40, 0x0b})
	f.prepareGCPureIf(r, 0x04, 0)
	if f.gcPureIfEndPC != 0 {
		t.Fatal("prepareGCPureIf admitted spill-backed gcResolved")
	}
	r2 := wasm.NewReader([]byte{0x20, 0x00, 0xfb, 0x02, 0x00, 0x00})
	if f.retainGCResolvedAddress(r2, 1, true) {
		t.Fatal("retainGCResolvedAddress admitted spill-backed gcResolved")
	}
	// flush() must cleanly invalidate spill-backed gcResolved and restore spillFloor.
	f.flush()
	if f.gcResolved.valid || f.spillFloor != 0 {
		t.Fatalf("after flush: gcResolved.valid=%v spillFloor=%d, want false and 0", f.gcResolved.valid, f.spillFloor)
	}

	// Verify emitModuleGCResolveObjectStub checks upper 32 bits even when arrayOperand == false.
	var asm x64.Asm
	emitModuleGCResolveObjectStub(&asm, false, false, false)
	// SHR R10, 32 is REX.WB (0x49) 0xC1 0xEA 0x20.
	if bytes.Index(asm.B, []byte{0x49, 0xc1, 0xea, 0x20}) < 0 {
		t.Fatal("emitModuleGCResolveObjectStub(arrayOperand=false) missing SHR R10, 32 foreign-anyref check")
	}

	// Verify emitNativeBarrierSafeStructRefSetStub checks upper 32 bits for foreign anyref.
	fSet := newTestFn(nil)
	fSet.emitNativeBarrierSafeStructRefSetStub()
	if bytes.Index(fSet.a.B, []byte{0x49, 0xc1, 0xea, 0x20}) < 0 {
		t.Fatal("emitNativeBarrierSafeStructRefSetStub missing SHR R10, 32 foreign-anyref check")
	}
}

// [BASE-3,4,5,6,7,8,10 / WAGO2-6 / DYN-5] Verify lazy table init reachability,
// 3-table GC externref table.set, EH pinned globals, and stack-reg=false.
func TestBugHunt_BASE_LazyTableInitAndThreeTableExternrefAndStackRegOff(t *testing.T) {
	// 1. Lazy compiler reaches funcref in m.Tables[0].Init.
	sig := wasm.SubType{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Results: []wasm.ValType{wasm.I32}}}
	tblInit := wasm.Expr{BodyBytes: []byte{0xd2, 0x01, 0x0b}} // ref.func 1; end
	mLazy := &wasm.Module{
		Types:     []wasm.RecType{{SubTypes: []wasm.SubType{sig}}},
		FuncTypes: []wasm.TypeIdx{{Index: 0}, {Index: 0}},
		Tables: []wasm.Table{{
			Type: wasm.TableType{
				Ref:    wasm.Ref(true, wasm.AbsHeap(wasm.HeapFunc), false),
				Limits: wasm.Limits{Min: 1, Max: 1, HasMax: true},
			},
			Init: &tblInit,
		}},
		Code: []wasm.Func{
			{BodyBytes: []byte{0x41, 0x00, 0x11, 0x00, 0x00, 0x0b}}, // call_indirect 0
			{BodyBytes: []byte{0x41, 0x2a, 0x0b}},                   // i32.const 42
		},
		Exports: []wasm.Export{{Name: "run", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 0}}},
	}
	lc, err := NewLazyCompiler(mLazy, CompileOptions{}, nil)
	if err != nil {
		t.Fatalf("NewLazyCompiler failed: %v", err)
	}
	defer lc.Close()
	if _, err := lc.EnsureReachable(0); err != nil {
		t.Fatalf("LazyCompiler.EnsureReachable failed: %v", err)
	}
	if lc.compiled[1].Load() == 0 {
		t.Fatal("LazyCompiler failed to compile function referenced by m.Tables[0].Init")
	}

	// 2. [WAGO2-6] 3-table GC module table.set 2 (externref) must not use gcStructTableSet.
	if buildfeatures.GC != 0 && buildfeatures.ReferenceTypes != 0 {
		externref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapExtern), false))
		setSig := wasm.SubType{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{wasm.I32, externref}}}
		m3 := &wasm.Module{
			Types:     []wasm.RecType{{SubTypes: []wasm.SubType{setSig}}},
			FuncTypes: []wasm.TypeIdx{{Index: 0}},
			Tables: []wasm.Table{
				{Type: wasm.TableType{Ref: wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false), Limits: wasm.Limits{Min: 1}}},
				{Type: wasm.TableType{Ref: wasm.Ref(true, wasm.AbsHeap(wasm.HeapFunc), false), Limits: wasm.Limits{Min: 1}}},
				{Type: wasm.TableType{Ref: wasm.Ref(true, wasm.AbsHeap(wasm.HeapExtern), false), Limits: wasm.Limits{Min: 1}}},
			},
			Code:    []wasm.Func{{BodyBytes: []byte{0x20, 0x00, 0x20, 0x01, 0x26, 0x02, 0x0b}}},
			Exports: []wasm.Export{{Name: "set", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 0}}},
		}
		cm3, err := CompileModuleWith(m3, CompileOptions{GCStructHelpers: true})
		if err != nil {
			t.Fatalf("CompileModule 3-table externref failed: %v", err)
		}
		if cm3.GCHelperUses&shared.GCHelperUseBit(gcStructTableSet) != 0 {
			t.Fatal("3-table GC module table.set 2 (externref) erroneously dispatched gcStructTableSet")
		}
	}

	// 3. [DYN-5] Compile with stack-reg=false and callee-saved pinned locals across calls.
	callSig := wasm.SubType{Final: true, Comp: wasm.CompType{
		Kind:    wasm.CompFunc,
		Params:  []wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32},
		Results: []wasm.ValType{wasm.I32},
	}}
	// Caller modifies pinned locals, calls local callee, then reads them back.
	callerBody := []byte{
		0x20, 0x00, 0x41, 0x01, 0x6a, 0x21, 0x00,
		0x20, 0x01, 0x41, 0x02, 0x6a, 0x21, 0x01,
		0x20, 0x02, 0x41, 0x03, 0x6a, 0x21, 0x02,
		0x20, 0x03, 0x41, 0x04, 0x6a, 0x21, 0x03,
		0x20, 0x00, 0x20, 0x01, 0x20, 0x02, 0x20, 0x03, 0x10, 0x01,
		0x20, 0x00, 0x6a, 0x20, 0x01, 0x6a, 0x20, 0x02, 0x6a, 0x20, 0x03, 0x6a,
		0x0b,
	}
	calleeBody := []byte{0x20, 0x00, 0x20, 0x01, 0x6a, 0x0b}
	mDyn5 := &wasm.Module{
		Types:     []wasm.RecType{{SubTypes: []wasm.SubType{callSig}}},
		FuncTypes: []wasm.TypeIdx{{Index: 0}, {Index: 0}},
		Code:      []wasm.Func{{BodyBytes: callerBody}, {BodyBytes: calleeBody}},
		Exports:   []wasm.Export{{Name: "f", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 0}}},
	}
	if _, err := CompileModuleWith(mDyn5, CompileOptions{Optimizations: map[string]bool{"stack-reg": false}}); err != nil {
		t.Fatalf("CompileModule with stack-reg=false failed: %v", err)
	}

	// 4. [BASE-7] computeCalleeSaveArea must save callee-saved regs on call_indirect even without imports.
	{
		f := newTestFn(&wasm.Module{})
		f.calleeSavedABI = true
		f.calleeSavedGPMask = maskOf(R12)
		f.calleeSavedFPMask = calleeSavedFPBaseMask
		var hints funcHintView
		hints.markNonDirectCall()
		f.computeCalleeSaveArea(&hints, nil)
		if f.calleeSaveGP != f.calleeSavedGPMask || f.calleeSaveFP != f.calleeSavedFPMask {
			t.Fatalf("computeCalleeSaveArea with call_indirect did not save full callee-saved set: gp=%v fp=%v", f.calleeSaveGP, f.calleeSaveFP)
		}
	}
}

// [AMD64-W4-1..4] Verify BuildExceptionRootMaps handles v128 locals and sorts
// mixed GC+funcref catch_ref slots; vectorRegion flushes on 0xd5/0xd6;
// integerMapGuardEmitter handles >96 failure sites without panicking.
func TestBugHunt_AMD64_W4_EHRootMapVectorRegionAndGuardEmitter(t *testing.T) {
	if buildfeatures.ExceptionHandling != 0 && buildfeatures.GC != 0 && buildfeatures.SIMD != 0 {
		anyref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
		funcref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapFunc), false))
		exnref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapExn), false))
		// Tag with GC ref FIRST (high lane) and funcref SECOND (low lane).
		tagSig := wasm.SubType{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{anyref, funcref}}}
		fnSig := wasm.SubType{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{wasm.V128}}}
		// block (result anyref funcref exnref) -> use blocktype idx 2
		blkSig := wasm.SubType{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Results: []wasm.ValType{anyref, funcref, exnref}}}
		body := []byte{
			0x02, 0x02, // block (type 2)
			0x1f, 0x40, 0x01, // try_table void, 1 catch
			byte(wasm.CatchRef), 0x00, 0x00, // catch_ref tag=0 label=0
			0x0b, // end try_table
			0xd0, 0x6e, 0xd0, 0x70, 0xd0, 0x69,
			0x0b, // end block
			0x1a, 0x1a, 0x1a,
			0x0b,
		}
		m := &wasm.Module{
			Types: []wasm.RecType{
				{SubTypes: []wasm.SubType{tagSig}},
				{SubTypes: []wasm.SubType{fnSig}},
				{SubTypes: []wasm.SubType{blkSig}},
			},
			Tags:      []wasm.TagType{{Type: wasm.TypeIdx{Index: 0}}},
			FuncTypes: []wasm.TypeIdx{{Index: 1}},
			Code:      []wasm.Func{{BodyBytes: body}},
		}
		maps, err := BuildExceptionRootMaps(m)
		if err != nil {
			t.Fatalf("BuildExceptionRootMaps failed: %v", err)
		}
		if len(maps) != 1 || len(maps[0].Slots) != 2 {
			t.Fatalf("unexpected root maps: %+v", maps)
		}
		// v128 param takes 2 slots (16 bytes), so base rootOff = frameHdrBytes + 16 + 1*ehRecordSlots*8.
		wantRootOff := uint32(frameHdrBytes + 16 + ehRecordSlots*8)
		if maps[0].Slots[0].Offset >= maps[0].Slots[1].Offset {
			t.Fatalf("catch_ref root slots not strictly sorted: %+v", maps[0].Slots)
		}
		if maps[0].Slots[0].Offset < wantRootOff {
			t.Fatalf("catch_ref slot offset %d < expected v128-adjusted rootOff %d", maps[0].Slots[0].Offset, wantRootOff)
		}
	}

	// Verify integerMapGuardEmitter handles >96 failures without panicking.
	var asm x64.Asm
	ge := integerMapGuardEmitter{a: &asm}
	for i := 0; i < 120; i++ {
		ge.fail(condA)
	}
	ge.patchFallback(asm.Len())
	if len(ge.failures) != 120 {
		t.Fatalf("ge.failures len = %d, want 120", len(ge.failures))
	}

	// Verify vectorRegionWillRead stops at 0xd5 (br_on_null) and 0xd6 (br_on_non_null).
	for _, op := range []byte{0xd5, 0xd6} {
		f := &fn{}
		r := wasm.NewReader([]byte{op, 0x00, 0x20, 0x00, 0x0b})
		if f.vectorRegionWillRead(r, 0) {
			t.Fatalf("vectorRegionWillRead crossed opcode %#x", op)
		}
	}
}

// [SCALAR-SIMD-2,4,5,9 / BASE-LOOP2-1..4,6 / BLOOP-1..5,7]
func TestBugHunt_ScalarSIMDAndLoops(t *testing.T) {
	// 1. [SCALAR-SIMD-2] materializeZeroLocal zeros both 8-byte halves for mtV128.
	{
		f := newTestFn(nil)
		f.nLocals = 1
		f.localType = []machineType{mtV128}
		f.localSlot = []uint32{0}
		f.locals = []localDef{{reg: regNone, typ: mtV128, state: lsConstZero}}
		f.materializeZeroLocal(0, true)
		// Two 64-bit stores (REX.W 0x89) must be emitted for a 16-byte v128 local.
		if len(f.a.B) < 10 {
			t.Fatalf("materializeZeroLocal(mtV128) emitted too few bytes (%d) to zero both halves", len(f.a.B))
		}
	}

	// 2. [SCALAR-SIMD-4,9 / BASE-LOOP2-4] Spill victim sitting in relinquished pin reg
	// and reload stLocalReg when state == lsMem.
	{
		f := newTestFn(nil)
		f.nLocals = 1
		f.localType = []machineType{mtI64}
		f.localSlot = []uint32{0}
		f.locals = []localDef{{reg: R10, typ: mtI64, state: lsMem}}
		f.pinnedLocals = []int{0}
		f.pinnedLocalMask = maskOf(R10)
		// Block every GP reg except R10, and place a stack value in R10.
		for _, r := range gpAlloc {
			if r != R10 {
				f.reserved = f.reserved.add(r)
			}
		}
		e := f.pushReg(R10, mtI64)
		got := f.allocRegOrNone(0)
		if got != R10 {
			t.Fatalf("allocRegOrNone failed to spill stack value sitting in relinquished reg R10 (got %v)", got)
		}
		if e.st.kind != stSlot {
			t.Fatalf("expected stack value in relinquished reg to be spilled to stSlot, got kind %v", e.st.kind)
		}
		// materializeRead on stLocalReg with state == lsMem must not return borrowed reg.
		f.reserved = f.reserved.remove(RAX)
		lr := f.pushValue(storage{kind: stLocalReg, typ: mtI64, reg: R10, aux: 0})
		reg, owned := f.materializeRead(lr)
		if !owned || reg == R10 {
			t.Fatalf("materializeRead on lsMem stLocalReg returned (%v, owned=%v), want owned reloaded reg", reg, owned)
		}
		f.release(reg)
	}

	// 3. [BLOOP-1] packAdjacentOutputs rejects reordering right-lane load across completed store pair.
	{
		var p regionLoopPlan
		p.localN = 1
		p.locals[0] = regionLoopLocal{Index: 0, Type: mtI32, Written: true, Step: 16}
		// Node 1: addr a+0; Node 2: addr a+8; Node 3: addr b+0; Node 4: addr b+8
		p.nodes[1] = regionLoopNode{op: 0, bits: 0}
		p.nodes[1].coeff[0] = 1
		p.nodes[2] = regionLoopNode{op: 0, bits: 8}
		p.nodes[2].coeff[0] = 1
		p.nodes[3] = regionLoopNode{op: 0, bits: 64}
		p.nodes[3].coeff[0] = 1
		p.nodes[4] = regionLoopNode{op: 0, bits: 72}
		p.nodes[4].coeff[0] = 1
		// Node 5: const 1.0, Node 6: load a+0 (before stores), Node 7: load a+8 (after stores 0,1!)
		p.nodes[5] = regionLoopNode{op: 0x44, bits: 0x3ff0000000000000}
		p.nodes[6] = regionLoopNode{op: 0x2b, left: 1}
		p.nodes[7] = regionLoopNode{op: 0x2b, left: 2}
		p.stores[0] = regionLoopStore{Address: 1, Value: 5}
		p.stores[1] = regionLoopStore{Address: 2, Value: 5}
		p.stores[2] = regionLoopStore{Address: 3, Value: 6}
		p.stores[3] = regionLoopStore{Address: 4, Value: 7}
		p.storeN = 4
		// Events: load a+0, store 0 (a+0), store 1 (a+8), load a+8, store 2 (b+0), store 3 (b+8)
		p.events = [regionLoopMaxOps]uint8{6, 0x80 | 0, 0x80 | 1, 7, 0x80 | 2, 0x80 | 3}
		p.eventN = 6
		if p.packAdjacentOutputs() {
			t.Fatal("packAdjacentOutputs erroneously hoisted right-lane load across completed store pair")
		}
	}

	// 4. [BLOOP-3] pureLaneLoop must not prove (x | 8) + 0x7ffffff5 <= 0x7fffffff
	// when x in [0, 8] (since 7 | 8 = 15, and 15 + 0x7ffffff5 overflows i32!).
	{
		// Build loop: local 0 = i (step +1, limit 16), local 1 = acc
		// d = ((i & 8) | 8) + 0x7ffffff5  (can be 0x80000004 when i&8==0? wait: (i&8) is 0 or 8;
		// use (i & 15) & 8? No: use ((i & 7) + 1) which has posMax=8, then | 8 -> true max 15!
		// Wait: 7 | 8 = 15, and 15 + 0x7ffffff5 = 0x80000004 (negative!), or + 0x7ffffff8 -> can be 0 or negative!)
		// Here: t = (i & 7) + 1 -> posMax = 8; u = t | 8 -> true max 15, old unsound posMax = 8|8 = 8!
		// v = u + 0x7ffffff7 -> old unsound posMax = 8 + 0x7ffffff7 = 0x7fffffff (posOK=true!),
		// true max = 15 + 0x7ffffff7 = 0x80000006 (wraps to negative/INT_MIN)!
		// acc += i /_s v
		var body []byte
		// local.get 1; local.get 0;
		body = append(body, 0x20, 0x01, 0x20, 0x00)
		// ((i & 7) + 1) | 8 + 0x7ffffff7
		body = append(body, 0x20, 0x00, 0x41, 0x07, 0x71) // i & 7
		body = append(body, 0x41, 0x01, 0x6a)             // + 1  (posMax = 8)
		body = append(body, 0x41, 0x08, 0x72)             // | 8  (true max = 15)
		body = append(body, 0x41)
		body = testEncodeI32(body, 0x7ffffff7)
		body = append(body, 0x6a)             // + 0x7ffffff7 (overflows!)
		body = append(body, 0x6d)             // i32.div_s
		body = append(body, 0x6a, 0x21, 0x01) // acc += ...
		// i = i + 1; br_if 0 (i != 16); end
		body = append(body, 0x20, 0x00, 0x41, 0x01, 0x6a, 0x22, 0x00, 0x41, 0x10, 0x47, 0x0d, 0x00, 0x0b)
		f := &fn{nLocals: 2, localType: []machineType{mtI32, mtI32}}
		r := wasm.NewReader(body)
		if _, ok := f.inspectPureLaneLoop(r); ok {
			t.Fatal("inspectPureLaneLoop admitted i32.div_s with overflowing divisor via unsound i32.or posMax")
		}
	}

	// 5. [BLOOP-5 / BASE-LOOP2-2,3] minplus_branch_loop rejects local.set after br_if
	// and rejects unconsumed i32.load.
	{
		// Minimal block with a local.set after br_if inside block.
		body := []byte{
			0x02, 0x40, // block
			0x20, 0x00, 0x20, 0x01, 0x4e, // ge_s
			0x0d, 0x00, // br_if 0
			0x41, 0x01, 0x21, 0x02, // local.set 2 AFTER br_if!
			0x20, 0x00, 0x20, 0x01, 0x36, 0x02, 0x00, // i32.store
			0x0b, // end block
			0x41, 0x00, 0x0d, 0x00, 0x0b,
		}
		f := &fn{nLocals: 4, localType: []machineType{mtI32, mtI32, mtI32, mtI32}}
		r := wasm.NewReader(body)
		if _, ok := f.inspectMinPlusBranchLoop(r); ok {
			t.Fatal("inspectMinPlusBranchLoop admitted local.set after br_if inside block")
		}
	}

	// 6. [BLOOP-7 / BASE-LOOP2-3] float_dot_loop and byte_xor_mask_loop reject unconsumed loads.
	{
		// float_dot_loop with an extra dead f64.load stored to local 4 (never read).
		var body []byte
		// dead load: local.get 0; f64.load offset=9999; local.set 4
		body = append(body, 0x20, 0x00, 0x2b, 0x03)
		body = testEncodeU32(body, 9999)
		body = append(body, 0x21, 0x04)
		// 2-way dot product: acc += a[0]*b[0] + a[8]*b[8]
		body = append(body, 0x20, 0x03)
		body = append(body, 0x20, 0x00, 0x2b, 0x03, 0x00, 0x20, 0x01, 0x2b, 0x03, 0x00, 0xa2, 0xa0)
		body = append(body, 0x20, 0x00, 0x2b, 0x03, 0x08, 0x20, 0x01, 0x2b, 0x03, 0x08, 0xa2, 0xa0)
		body = append(body, 0x21, 0x03)
		// ptrA += 16, ptrB += 16, br_if (ptrA != limit)
		body = append(body, 0x20, 0x00, 0x41, 0x10, 0x6a, 0x22, 0x00)
		body = append(body, 0x20, 0x01, 0x41, 0x10, 0x6a, 0x21, 0x01)
		body = append(body, 0x20, 0x02, 0x47, 0x0d, 0x00, 0x0b)
		f := &fn{
			m:         &wasm.Module{Memories: []wasm.MemType{{Limits: wasm.Limits{Min: 1}}}},
			nLocals:   5,
			localType: []machineType{mtI32, mtI32, mtI32, mtF64, mtF64},
		}
		r := wasm.NewReader(body)
		if _, ok := f.inspectFloatDotLoop(r); ok {
			t.Fatal("inspectFloatDotLoop admitted loop with unconsumed f64.load")
		}
	}
	{
		// byte_xor_mask_loop with an extra dead i32.load8_u stored to local 3 (never read).
		var body []byte
		// dead load: local.get 0; i32.load8_u offset=9999; local.set 3
		body = append(body, 0x20, 0x00, 0x2d, 0x00)
		body = testEncodeU32(body, 9999)
		body = append(body, 0x21, 0x03)
		// buf[i] = buf[i] ^ key[i & 3]
		body = append(body, 0x20, 0x00)
		body = append(body, 0x20, 0x00, 0x2d, 0x00, 0x00)
		body = append(body, 0x20, 0x00, 0x41, 0x03, 0x71, 0x20, 0x02, 0x6a, 0x2d, 0x00, 0x00)
		body = append(body, 0x73, 0x3a, 0x00, 0x00)
		// i += 1; br_if (i != limit); end
		body = append(body, 0x20, 0x00, 0x41, 0x01, 0x6a, 0x22, 0x00, 0x20, 0x01, 0x47, 0x0d, 0x00, 0x0b)
		f := &fn{
			m:         &wasm.Module{Memories: []wasm.MemType{{Limits: wasm.Limits{Min: 1}}}},
			nLocals:   4,
			localType: []machineType{mtI32, mtI32, mtI32, mtI32},
		}
		r := wasm.NewReader(body)
		if _, ok := f.inspectByteXorMaskLoop(r); ok {
			t.Fatal("inspectByteXorMaskLoop admitted loop with unconsumed i32.load8_u")
		}
	}
	// 7. [BASE-LOOP2-6] condenseBinary/condenseShift must preserve f.pinned.
	{
		f := newTestFn(nil)
		f.pinned = maskOf(RBX)
		f.pushReg(RAX, mtI32)
		f.pushReg(RCX, mtI32)
		f.pushBinOp(opAdd, mtI32)
		f.condenseBinary(f.s.back(), regNone)
		if f.pinned != maskOf(RBX) {
			t.Fatalf("condenseBinary clobbered f.pinned: got %v, want %v", f.pinned, maskOf(RBX))
		}
		f.s.initWithCap(16)
		f.pinned = maskOf(RBX)
		f.pushReg(RAX, mtI32)
		f.pushReg(RCX, mtI32)
		f.pushBinOp(opShl, mtI32)
		f.condenseShift(f.s.back(), regNone)
		if f.pinned != maskOf(RBX) {
			t.Fatalf("condenseShift clobbered f.pinned: got %v, want %v", f.pinned, maskOf(RBX))
		}
	}
	_ = binary.LittleEndian
}
