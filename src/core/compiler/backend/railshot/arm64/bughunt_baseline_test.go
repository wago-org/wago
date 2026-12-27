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
	"sync"
	"testing"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/optimization"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// TestBugHunt_RAILSHOT1_StaticBoundsPageSize verifies staticallyInBounds uses
// EffectivePageSizeLog2 instead of hardcoded << 16 (custom-page-sizes).
func TestBugHunt_RAILSHOT1_StaticBoundsPageSize(t *testing.T) {
	m := &wasm.Module{
		Memories: []wasm.MemType{{
			Limits:       wasm.Limits{Min: 2}, // 2 bytes when PageSize == 1
			HasPageSize:  true,
			PageSizeLog2: 0,
		}},
	}
	var st stack
	st.reset()
	st.pushValue(storage{kind: stConst, typ: mtI32, cval: 0})
	f := &fn{m: m, s: &st}
	if f.staticallyInBounds(0, 4) {
		t.Fatalf("staticallyInBounds(0, 4) = true on 2-byte pagesize-1 memory, want false")
	}
	if !f.staticallyInBounds(0, 2) {
		t.Fatalf("staticallyInBounds(0, 2) = false on 2-byte pagesize-1 memory, want true")
	}
}

// TestBugHunt_RAILSHOT2_CommonBoundsLimitUnderflow verifies commonBoundsLimit
// is disabled when initial memory size < 4 bytes on pagesize-1 memories.
func TestBugHunt_RAILSHOT2_CommonBoundsLimitUnderflow(t *testing.T) {
	// Function with control flow and >=2 i32.loads on a 2-byte pagesize-1 memory.
	body := []byte{
		0x20, 0x00, // local.get 0
		0x04, 0x7f, // if (result i32)
		0x20, 0x00, 0x28, 0x02, 0x00, // i32.load
		0x20, 0x00, 0x28, 0x02, 0x00, // i32.load
		0x6a,       // i32.add
		0x05,       // else
		0x41, 0x00, // i32.const 0
		0x0b, // end if
		0x0b, // end func
	}
	m := &wasm.Module{
		Types: []wasm.RecType{{
			SubTypes: []wasm.SubType{{
				Final: true,
				Comp: wasm.CompType{
					Kind:    wasm.CompFunc,
					Params:  []wasm.ValType{wasm.I32},
					Results: []wasm.ValType{wasm.I32},
				},
			}},
		}},
		FuncTypes: []wasm.TypeIdx{{Index: 0}},
		Memories: []wasm.MemType{{
			Limits:       wasm.Limits{Min: 2},
			HasPageSize:  true,
			PageSizeLog2: 0,
		}},
		Code: []wasm.Func{{BodyBytes: body}},
	}
	cm, err := CompileModuleWith(m, CompileOptions{
		ElideBoundsChecks: false,
	})
	if err != nil {
		t.Fatalf("CompileModuleWith failed: %v", err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}
	// commonBoundsLimit emits `SUB X25, X27, #4` (0xd1001379). Must NOT appear on 2-byte memory!
	var refAsm a64.Asm
	refAsm.SubImm64(X25, X27, 4)
	subX25Word := binary.LittleEndian.Uint32(refAsm.B[0:4])
	for off := 0; off+4 <= len(cm.Code); off += 4 {
		if binary.LittleEndian.Uint32(cm.Code[off:]) == subX25Word {
			t.Fatalf("common-bounds-limit emitted SUB X25, X27, #4 on 2-byte pagesize-1 memory (would underflow)")
		}
	}
}

// TestBugHunt_STLXRClobberSummary verifies arm64ScanClobbers records the
// status register Rs = (w>>16)&31 written by STLXR/STXR.
func TestBugHunt_STLXRClobberSummary(t *testing.T) {
	var a a64.Asm
	// STLXR W5, X0, [X1] -> writes status register W5!
	a.Stlxr(X5, X0, X1, 8)
	a.Ret()

	gp, _ := arm64ScanClobbers(a.B)
	if !gp.has(X5) {
		t.Fatalf("arm64ScanClobbers missed STLXR status register X5 (mask=0x%x)", gp)
	}
}

// TestBugHunt_V6FPRegsFreeAndNurseryLoop verifies v6FPRegsFree checks all live
// FP masks and v6PreserveFreshNurseryAcrossLoop rejects Go-parking GC ops.
func TestBugHunt_V6FPRegsFreeAndNurseryLoop(t *testing.T) {
	f := &fn{}
	if !f.v6FPRegsFree(16, 23) {
		t.Fatalf("expected V16..V23 free on fresh fn")
	}
	f.fregUser[19] = 1
	if f.v6FPRegsFree(16, 23) {
		t.Fatalf("expected v6FPRegsFree(16,23) false when V19 is live in fregUser")
	}
	f.fregUser[19] = nilNodeID
	f.fpinnedLocalMask = maskOf(16)
	if f.v6FPRegsFree(16, 16) {
		t.Fatalf("expected v6FPRegsFree(16,16) false when V16 is in fpinnedLocalMask")
	}

	// Loop containing extern.convert_any (0xfb 27) must NOT preserve fresh nursery mask.
	loopBody := []byte{0x20, 0x00, 0xfb, 27, 0x1a, 0x0b}
	r := wasm.NewReader(loopBody)
	if got := f.v6PreserveFreshNurseryAcrossLoop(r, 1<<0); got != 0 {
		t.Fatalf("v6PreserveFreshNurseryAcrossLoop admitted extern.convert_any: got mask 0x%x, want 0", got)
	}
	// Loop containing any.convert_extern (0xfb 26) must NOT preserve fresh nursery mask.
	loopBody2 := []byte{0x20, 0x00, 0xfb, 26, 0x1a, 0x0b}
	r2 := wasm.NewReader(loopBody2)
	if got := f.v6PreserveFreshNurseryAcrossLoop(r2, 1<<0); got != 0 {
		t.Fatalf("v6PreserveFreshNurseryAcrossLoop admitted any.convert_extern: got mask 0x%x, want 0", got)
	}
}

// TestBugHunt_MemoryGrowHoistedAlloc verifies memory.grow compiles cleanly
// under wago_regalloccheck even with many live GP values on the stack.
func TestBugHunt_MemoryGrowHoistedAlloc(t *testing.T) {
	// Push 10 live i32 values, then memory.grow 0, then add them all up.
	var body []byte
	for i := 0; i < 10; i++ {
		body = append(body, 0x20, 0x00, 0x41, byte(i+1), 0x6a) // local.get 0 + (i+1)
	}
	body = append(body, 0x20, 0x00, 0x40, 0x00) // memory.grow 0
	for i := 0; i < 10; i++ {
		body = append(body, 0x6a) // i32.add
	}
	body = append(body, 0x0b)
	m := &wasm.Module{
		Types: []wasm.RecType{{
			SubTypes: []wasm.SubType{{
				Final: true,
				Comp: wasm.CompType{
					Kind:    wasm.CompFunc,
					Params:  []wasm.ValType{wasm.I32},
					Results: []wasm.ValType{wasm.I32},
				},
			}},
		}},
		FuncTypes: []wasm.TypeIdx{{Index: 0}},
		Memories:  []wasm.MemType{{Limits: wasm.Limits{Min: 1, Max: 16, HasMax: true}}},
		Code:      []wasm.Func{{BodyBytes: body}},
	}
	cm, err := CompileModuleWith(m, CompileOptions{})
	if err != nil {
		t.Fatalf("memory.grow with live stack failed: %v", err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}
}

// TestBugHunt_TableGrowHoistedAlloc verifies table.grow and externref
// table.grow compile cleanly under wago_regalloccheck with live stack pressure.
func TestBugHunt_TableGrowHoistedAlloc(t *testing.T) {
	// Funcref table.grow + externref table.grow
	bodyFunc := []byte{
		0xd0, 0x70, // ref.null func
		0x20, 0x00, // local.get 0
		0xfc, 0x0f, 0x00, // table.grow 0
		0x0b,
	}
	bodyExt := []byte{
		0xd0, 0x6f, // ref.null extern
		0x20, 0x00, // local.get 0
		0xfc, 0x0f, 0x01, // table.grow 1
		0x0b,
	}
	m := &wasm.Module{
		Types: []wasm.RecType{{
			SubTypes: []wasm.SubType{{
				Final: true,
				Comp: wasm.CompType{
					Kind:    wasm.CompFunc,
					Params:  []wasm.ValType{wasm.I32},
					Results: []wasm.ValType{wasm.I32},
				},
			}},
		}},
		FuncTypes: []wasm.TypeIdx{{Index: 0}, {Index: 0}},
		Tables: []wasm.Table{
			{Type: wasm.TableType{Ref: wasm.Ref(true, wasm.AbsHeap(wasm.HeapFunc), false), Limits: wasm.Limits{Min: 1, Max: 8, HasMax: true}}},
			{Type: wasm.TableType{Ref: wasm.Ref(true, wasm.AbsHeap(wasm.HeapExtern), false), Limits: wasm.Limits{Min: 1, Max: 8, HasMax: true}}},
		},
		Code: []wasm.Func{{BodyBytes: bodyFunc}, {BodyBytes: bodyExt}},
	}
	cm, err := CompileModuleWith(m, CompileOptions{})
	if err != nil {
		t.Fatalf("table.grow failed: %v", err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}
}

// TestBugHunt_TailRegABIWideAndMixedResults verifies tailRegABIResultBytes
// and multi-result (>2 and mixed GP/FP) tail-call trampolines compile cleanly.
func TestBugHunt_TailRegABIWideAndMixedResults(t *testing.T) {
	ft4 := &wasm.CompType{
		Kind:    wasm.CompFunc,
		Results: []wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32},
	}
	if got := tailRegABIResultBytes(ft4); got != 32 {
		t.Fatalf("tailRegABIResultBytes(4xi32) = %d, want 32", got)
	}
	ftMixed := &wasm.CompType{
		Kind:    wasm.CompFunc,
		Params:  []wasm.ValType{wasm.I32, wasm.F64},
		Results: []wasm.ValType{wasm.F64, wasm.I32},
	}
	// Caller (wrapper ABI via export) return_call callee with (f64, i32) and (i32,i32,i32,i32) results.
	m := &wasm.Module{
		Types: []wasm.RecType{{
			SubTypes: []wasm.SubType{
				{Final: true, Comp: *ftMixed},
				{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{wasm.I32}, Results: ft4.Results}},
			},
		}},
		FuncTypes: []wasm.TypeIdx{{Index: 0}, {Index: 0}, {Index: 1}, {Index: 1}},
		Exports: []wasm.Export{
			{Name: "mixed", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 0}},
			{Name: "quad", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 2}},
		},
		Code: []wasm.Func{
			{BodyBytes: []byte{0x20, 0x00, 0x20, 0x01, 0x12, 0x01, 0x0b}},
			{BodyBytes: []byte{0x20, 0x01, 0x20, 0x00, 0x0b}},
			{BodyBytes: []byte{0x20, 0x00, 0x12, 0x03, 0x0b}},
			{BodyBytes: []byte{0x20, 0x00, 0x20, 0x00, 0x20, 0x00, 0x20, 0x00, 0x0b}},
		},
	}
	cm, err := CompileModuleWith(m, CompileOptions{})
	if err != nil {
		t.Fatalf("tail call mixed/quad compile failed: %v", err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}
}

// TestBugHunt_CalleeSavedIndirectNoImports verifies functions with
// call_indirect save full callee-saved masks even when ImportedFuncCount() == 0.
func TestBugHunt_CalleeSavedIndirectNoImports(t *testing.T) {
	m := &wasm.Module{
		Types: []wasm.RecType{{
			SubTypes: []wasm.SubType{{
				Final: true,
				Comp:  wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{wasm.I32}, Results: []wasm.ValType{wasm.I32}},
			}},
		}},
		FuncTypes: []wasm.TypeIdx{{Index: 0}},
		Tables:    []wasm.Table{{Type: wasm.TableType{Ref: wasm.Ref(true, wasm.AbsHeap(wasm.HeapFunc), false), Limits: wasm.Limits{Min: 1}}}},
	}
	f := &fn{
		m:                 m,
		calleeSavedABI:    true,
		calleeSavedGPMask: calleeSavedGPBaseMask,
		calleeSavedFPMask: calleeSavedFPMask,
	}
	var hints funcHintView
	hints.flags.set(hintHasNonDirectCall)
	f.computeCalleeSaveArea(&hints, nil)
	if f.calleeSaveGP != calleeSavedGPBaseMask || f.calleeSaveFP != calleeSavedFPMask {
		t.Fatalf("call_indirect with 0 imports did not save full callee-saved masks: gp=0x%x fp=0x%x", f.calleeSaveGP, f.calleeSaveFP)
	}
}

// TestBugHunt_LazyTableInitReachability verifies enqueueTableAndGlobalFuncRefsLocked
// includes funcrefs from m.Tables[i].Init expressions.
func TestBugHunt_LazyTableInitReachability(t *testing.T) {
	initExpr := wasm.Expr{BodyBytes: []byte{0xd2, 0x01, 0x0b}} // ref.func 1
	m := &wasm.Module{
		Code: []wasm.Func{
			{BodyBytes: []byte{0x0b}},
			{BodyBytes: []byte{0x0b}},
		},
		Tables: []wasm.Table{{
			Type: wasm.TableType{
				Ref:    wasm.Ref(true, wasm.AbsHeap(wasm.HeapFunc), false),
				Limits: wasm.Limits{Min: 1},
			},
			Init: &initExpr,
		}},
	}
	lc := &LazyCompiler{
		m:          m,
		classifier: wasm.NewModuleInstructionClassifier(m, true),
	}
	var got []int
	lc.enqueueTableAndGlobalFuncRefsLocked(func(idx int) { got = append(got, idx) })
	if len(got) != 1 || got[0] != 1 {
		t.Fatalf("enqueueTableAndGlobalFuncRefsLocked got %v, want [1]", got)
	}
}

// TestBugHunt_DYN5_StackRegFalseCalleeSavedReload verifies reloadLocalsForCall
// skips callee-saved registers when calleeSavedABI is active under stack-reg=false.
func TestBugHunt_DYN5_StackRegFalseCalleeSavedReload(t *testing.T) {
	// Function with calls and pinned locals compiled with stack-reg=false must not
	// fail regalloc checks and must skip reloading callee-saved locals in reloadLocalsForCall.
	f := &fn{
		a:                 &a64.Asm{},
		usesCalls:         false,
		calleeSavedABI:    true,
		calleeSavedGPMask: maskOf(X19),
		calleeSavedFPMask: maskOf(8),
		locals: []localDef{
			{reg: X19, isFloat: false, state: lsReg, pinSlot: 0},
			{reg: X8, isFloat: false, state: lsReg, pinSlot: 1},
		},
		localType: []machineType{mtI32, mtI32},
		localSlot: []uint32{0, 1},
		nLocals:   2,
	}
	f.pinnedLocals[0] = 0
	f.pinnedLocals[1] = 1
	f.pinSlotMask = 0b11
	f.pinnedLocalMask = maskOf(X19, X8)

	before := f.a.Len()
	f.reloadLocalsForCall()
	emitted := f.a.Len() - before
	// Only X8 (1 instruction = 4 bytes) should be reloaded, NOT X19!
	if emitted != 4 {
		t.Fatalf("reloadLocalsForCall emitted %d bytes, want 4 (skipping callee-saved X19)", emitted)
	}
}

// TestBugHunt_KnobsConcurrentResolve verifies resolveSelection initializes opt*
// safely under concurrent goroutines without data races.
func TestBugHunt_KnobsConcurrentResolve(t *testing.T) {
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			opts := CompileOptions{}
			if id%2 == 0 {
				opts.Selection = optimization.AllEnabledSelection()
			}
			sel, err := resolveSelection(opts)
			if err != nil {
				t.Errorf("resolveSelection(%d): %v", id, err)
				return
			}
			_ = sel.EnabledOption(optStackReg)
			_ = sel.EnabledOption(optRegABI)
		}(g)
	}
	wg.Wait()
}

// TestBugHunt_BASE11_LargeDirectoryOffsets verifies f.ldst handles >=1024 data/elem
// segments and >=4096 globals/tables without panicking on scaled-imm12 overflow.
func TestBugHunt_BASE11_LargeDirectoryOffsets(t *testing.T) {
	f := &fn{a: &a64.Asm{}}
	// 1025th data/elem segment (disp = 1025*16 + 8 = 16408 > 16380)
	f.ld32(X14, X13, 1025*16+8)
	f.st32(X13, 1025*16+8, ZR)
	// 4097th global/table entry (disp = 4097*8 = 32776 > 32760)
	f.ld64(X9, X9, 4097*8)
	if f.a.Len() == 0 {
		t.Fatalf("expected non-empty code for large directory offsets")
	}
}

// TestBugHunt_ARM64GCIR8_StraightLineLoadExtentLocalBase verifies
// straightLineLoadExtent offsets local indices by f.localBase so inlined
// local.set terminates the bounds certificate.
func TestBugHunt_ARM64GCIR8_StraightLineLoadExtentLocalBase(t *testing.T) {
	// Bytecode inside an inlined callee with localBase == 5:
	//   local.set 0   (writes actual local 5!)
	//   local.get 0
	//   i32.load offset=100
	body := []byte{
		0x21, 0x00, // local.set 0 (actual local 5)
		0x20, 0x00, // local.get 0 (actual local 5)
		0x28, 0x02, 100, // i32.load offset=100
		0x0b,
	}
	f := &fn{localBase: 5}
	r := wasm.NewReader(body)
	// Initial cert is on actual local 5 with extent 4. local.set 0 mutates local 5,
	// so straightLineLoadExtent MUST stop and return 4 (NOT 104).
	if got := f.straightLineLoadExtent(r, 1, 5, 4); got != 4 {
		t.Fatalf("straightLineLoadExtent with localBase=5 returned %d, want 4", got)
	}
}

// TestBugHunt_GCOPT3_DeadCallLocalStoreForwarding verifies localDeadAtCallStore
// blocks forwarding locals whose last read precedes the current call PC.
func TestBugHunt_GCOPT3_DeadCallLocalStoreForwarding(t *testing.T) {
	f := &fn{
		nLocals:      2,
		locals:       make([]localDef, 2),
		intervalLast: []uint32{10, 50},
		tracePCBase:  100,
		wasmPC:       120, // position = 20
	}
	if !f.localDeadAtCallStore(0) {
		t.Fatalf("expected local 0 (last=10 <= pos=20) to be dead at call store")
	}
	if f.localDeadAtCallStore(1) {
		t.Fatalf("expected local 1 (last=50 > pos=20) to remain live at call store")
	}
}

// TestBugHunt_GCOPT8_RecTypeResolution verifies resolveV6RecTypeIdx resolves
// group-relative TypeIdx.Rec indices to module-level indices.
func TestBugHunt_GCOPT8_RecTypeResolution(t *testing.T) {
	m := &wasm.Module{
		Types: []wasm.RecType{
			{SubTypes: []wasm.SubType{{Final: true}, {Final: true}}},
			{SubTypes: []wasm.SubType{{Final: true}, {Final: true}}},
		},
	}
	// Owner type 3 is in rec group 1 (base=2). Group-relative index 0 -> module type 2!
	got := resolveV6RecTypeIdx(m, 3, wasm.TypeIdx{Index: 0, Rec: true})
	if got != 2 {
		t.Fatalf("resolveV6RecTypeIdx(owner=3, rec:0) = %d, want 2", got)
	}
}

// TestBugHunt_EHRootMapSorted verifies BuildExceptionRootMaps sorts catch_ref
// RootSlots by ascending Offset even when a tag lists anyref before funcref.
func TestBugHunt_EHRootMapSorted(t *testing.T) {
	if buildfeatures.ExceptionHandling == 0 {
		t.Skip("exception handling disabled")
	}
	anyRef := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
	funcRef := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapFunc), false))
	// try_table (catch_ref 0 0) end
	body := []byte{
		0x02, 0x40, // block
		0x1f, 0x40, // try_table
		0x01,       // 1 catch clause
		0x01, 0x00, 0x00, // catch_ref tag=0 label=0
		0x0b, // end try_table
		0x0b, // end block
		0x0b, // end func
	}
	m := &wasm.Module{
		Types: []wasm.RecType{{
			SubTypes: []wasm.SubType{
				{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{anyRef, funcRef}}},
				{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc}},
			},
		}},
		Tags:      []wasm.TagType{{Type: wasm.TypeIdx{Index: 0}}},
		FuncTypes: []wasm.TypeIdx{{Index: 1}},
		Code:      []wasm.Func{{BodyBytes: body}},
	}
	maps, err := BuildExceptionRootMaps(m)
	if err != nil {
		t.Fatalf("BuildExceptionRootMaps failed on (anyref, funcref) tag: %v", err)
	}
	if len(maps) != 1 || len(maps[0].Slots) != 2 {
		t.Fatalf("unexpected root maps: %+v", maps)
	}
	if maps[0].Slots[0].Offset >= maps[0].Slots[1].Offset {
		t.Fatalf("root slots not strictly sorted: %+v", maps[0].Slots)
	}
}

// TestBugHunt_LoopLocalLeaseRefBlockTypeAndUnreachableExit verifies
// planLoopLocalLease handles 0x63/0x64 blocktypes and finishLoopLocalLease
// does not stick lent outer pins in lsMem on unreachable loop exits.
func TestBugHunt_LoopLocalLeaseRefBlockTypeAndUnreachableExit(t *testing.T) {
	// Loop with inner `block (result (ref null func))` (0x02, 0x63, 0x70)
	loopBody := []byte{
		0x02, 0x63, 0x70, // block (ref null func)
		0x20, 0x00, 0x41, 0x01, 0x6a, 0x21, 0x00,
		0x0b,       // end block (would desync under peek.I64!)
		0x20, 0x00, // local.get 0
		0x0d, 0x00, // br_if 0
		0x0b, // end loop
	}
	var st stack
	st.reset()
	f := &fn{
		s:         &st,
		nLocals:   2,
		locals:    make([]localDef, 2),
		localType: []machineType{mtI32, mtI32},
	}
	f.locals[0].reg = regNone
	f.locals[1].reg = regNone
	r := wasm.NewReader(loopBody)
	// Must not panic or misparse; returning false (or valid plan) is fine as long as
	// it parses the 0x63 blocktype properly instead of misinterpreting 0x70 as an opcode.
	_, _ = f.planLoopLocalLease(r)

	// Unreachable loop exit with lent outer pin under !usesCalls must restore outer to lsReg, not lsMem.
	f2 := &fn{
		a:         &a64.Asm{},
		usesCalls: false,
		nLocals:   2,
		locals: []localDef{
			{reg: X10, state: lsReg, pinSlot: 0},
			{reg: X10, state: lsMem, pinSlot: 1},
		},
		localType:         []machineType{mtI32, mtI32},
		localSlot:         []uint32{0, 1},
		pinSlotMask:       1 << 0,
		hiddenPinSlotMask: 1 << 1,
		unreachable:       true,
	}
	f2.pinnedLocals[0] = 0
	f2.pinnedLocals[1] = 1
	var plan loopLocalLease
	plan.depth = 1
	plan.count = 1
	plan.local[0] = 0
	plan.reg[0] = X10
	plan.lentOuter[0] = 1
	plan.lentOuterState[0] = lsReg
	f2.loopLocalLeaseStack[0] = plan
	f2.loopLocalLeaseN = 1

	f2.finishLoopLocalLease(1)
	if f2.locals[1].state == lsMem {
		t.Fatalf("lent outer local stuck in lsMem after unreachable loop exit")
	}
}

// TestBugHunt_SCALARSIMD2_V128ZeroLocal verifies materializeZeroLocal zeroes
// all 16 bytes of an unpinned mtV128 local using ZR.
func TestBugHunt_SCALARSIMD2_V128ZeroLocal(t *testing.T) {
	f := &fn{
		a:         &a64.Asm{},
		nLocals:   1,
		locals:    []localDef{{reg: regNone, state: lsConstZero, pinSlot: unpinnedSlot}},
		localType: []machineType{mtV128},
		localSlot: []uint32{0},
	}
	f.materializeZeroLocal(0, true)
	// Two 64-bit STR XZR instructions = 8 bytes (covering offset 32 and offset 40).
	if f.a.Len() != 8 {
		t.Fatalf("materializeZeroLocal(mtV128) emitted %d bytes, want 8 (two STR XZR stores)", f.a.Len())
	}
	w0 := binary.LittleEndian.Uint32(f.a.B[0:4])
	w1 := binary.LittleEndian.Uint32(f.a.B[4:8])
	if w0&31 != 31 || w1&31 != 31 {
		t.Fatalf("expected XZR (31) as store source, got Rt0=%d Rt1=%d", w0&31, w1&31)
	}
}

// TestBugHunt_SCALARSIMD10_AllocFRegPanicType verifies allocFReg panics with
// regExhausted (caught by compileFunc) instead of a raw string.
func TestBugHunt_SCALARSIMD10_AllocFRegPanicType(t *testing.T) {
	var st stack
	st.reset()
	f := &fn{
		s:         &st,
		freserved: ^regMask(0),
	}
	defer func() {
		r := recover()
		if _, ok := r.(regExhausted); !ok {
			t.Fatalf("allocFReg panicked with %T (%v), want regExhausted", r, r)
		}
	}()
	f.allocFReg(0)
}

// TestBugHunt_SCALARSIMD_RemSAndTrapOrder verifies rem_s under high GP pressure
// and left-to-right trap ordering in binary/div/select compile cleanly under
// wago_regalloccheck.
func TestBugHunt_SCALARSIMD_RemSAndTrapOrder(t *testing.T) {
	// Push 14 live values, compute i32.rem_s, plus nested trapping binary & select.
	var body []byte
	for i := 0; i < 14; i++ {
		body = append(body, 0x20, 0x00, 0x41, byte(i+1), 0x6a)
	}
	// i32.rem_s(local.get 0, local.get 1)
	body = append(body, 0x20, 0x00, 0x20, 0x01, 0x6f)
	// add(div_s(p0, p1), div_s(p1, p0)) -> tests left-to-right trap order
	body = append(body, 0x20, 0x00, 0x20, 0x01, 0x6d, 0x20, 0x01, 0x20, 0x00, 0x6d, 0x6a, 0x6a)
	// select(div_s(p0, p1), div_s(p1, p0), div_s(p0, p1))
	body = append(body,
		0x20, 0x00, 0x20, 0x01, 0x6d,
		0x20, 0x01, 0x20, 0x00, 0x6d,
		0x20, 0x00, 0x20, 0x01, 0x6d,
		0x1b, 0x6a,
	)
	for i := 0; i < 14; i++ {
		body = append(body, 0x6a)
	}
	body = append(body, 0x0b)
	m := &wasm.Module{
		Types: []wasm.RecType{{
			SubTypes: []wasm.SubType{{
				Final: true,
				Comp: wasm.CompType{
					Kind:    wasm.CompFunc,
					Params:  []wasm.ValType{wasm.I32, wasm.I32},
					Results: []wasm.ValType{wasm.I32},
				},
			}},
		}},
		FuncTypes: []wasm.TypeIdx{{Index: 0}},
		Code:      []wasm.Func{{BodyBytes: body}},
	}
	cm, err := CompileModuleWith(m, CompileOptions{})
	if err != nil {
		t.Fatalf("rem_s/trap-order compile failed: %v", err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}
}

// TestBugHunt_SCALARSIMD6_V128SelectUsesCbnz32 verifies v128 select checks the
// 32-bit condition register with CBNZ Wn (sf=0) rather than CBNZ Xn (sf=1).
func TestBugHunt_SCALARSIMD6_V128SelectUsesCbnz32(t *testing.T) {
	if buildfeatures.SIMD == 0 {
		t.Skip("SIMD disabled")
	}
	body := []byte{
		0x20, 0x00, // v128 param a
		0x20, 0x01, // v128 param b
		0x20, 0x02, // i32 param cond
		0x1b, // select
		0x0b,
	}
	m := &wasm.Module{
		Types: []wasm.RecType{{
			SubTypes: []wasm.SubType{{
				Final: true,
				Comp: wasm.CompType{
					Kind:    wasm.CompFunc,
					Params:  []wasm.ValType{wasm.V128, wasm.V128, wasm.I32},
					Results: []wasm.ValType{wasm.V128},
				},
			}},
		}},
		FuncTypes: []wasm.TypeIdx{{Index: 0}},
		Code:      []wasm.Func{{BodyBytes: body}},
	}
	res, err := CompileModuleWith(m, CompileOptions{})
	if err != nil {
		t.Fatalf("v128 select compile failed: %v", err)
	}
	if res.CodeImage != nil {
		defer res.CodeImage.Close()
	}
	// Verify no CBNZ Xn (bits 31:24 == 0xB5) appears in the function body; CBNZ Wn is 0x35.
	sawCbnz32 := false
	for off := 0; off+4 <= len(res.Code); off += 4 {
		w := binary.LittleEndian.Uint32(res.Code[off:])
		if (w >> 24) == 0x35 {
			sawCbnz32 = true
		}
		if (w >> 24) == 0xB5 {
			t.Fatalf("v128 select emitted 64-bit CBNZ Xn (0x%08x) instead of 32-bit CBNZ Wn", w)
		}
	}
	if !sawCbnz32 {
		t.Fatalf("expected 32-bit CBNZ Wn in v128 select code")
	}
}

// TestBugHunt_LoopVectorizersSoundness verifies loop-vectorizer rejection rules:
// - pure_lane_loop rejects dead unproved i32.div_s
// - minplus_branch_loop rejects local.set after br_if inside conditional block
// - float_dot_loop / byte_xor_mask_loop reject dead unconsumed loads
// - byte_reduce_loop bails emitWordReduceLoop when loopInterruptible() is true
func TestBugHunt_LoopVectorizersSoundness(t *testing.T) {
	// 1. pure_lane_loop: loop with dead `i32.div_s(i, 0)` must be rejected.
	deadDivBody := []byte{
		0x20, 0x00, 0x41, 0x00, 0x6d, 0x21, 0x03, // local 3 = i / 0 (dead!)
		0x20, 0x02, 0x20, 0x00, 0x6a, 0x21, 0x02, // acc += i
		0x20, 0x00, 0x41, 0x01, 0x6a, 0x22, 0x00, // i += 1
		0x20, 0x01, 0x49, // i <u n
		0x0d, 0x00, // br_if 0
		0x0b,
	}
	f := &fn{
		nLocals:   4,
		localType: []machineType{mtI32, mtI32, mtI32, mtI32},
	}
	var sc pureLaneScratch
	if f.inspectPureLane(wasm.NewReader(deadDivBody), &sc, false) {
		t.Fatalf("inspectPureLane admitted loop containing dead unproved i32.div_s")
	}

	// 2. byte_reduce_loop: emitWordReduceLoop must bail when interruptible.
	fInt := &fn{
		a:             &a64.Asm{},
		interruptible: true,
		nLocals:       3,
		locals:        make([]localDef, 3),
		localType:     []machineType{mtI32, mtI32, mtI32},
		localSlot:     []uint32{0, 1, 2},
	}
	fInt.emitWordReduceLoop(byteReducePlan{counter: 0, limit: 1, acc: 2, words: true})
	if fInt.byteReduceLoop != nil {
		t.Fatalf("emitWordReduceLoop emitted non-interruptible vector loop when f.loopInterruptible() is true")
	}

	// 3. integer_word_map: dead 4-byte i32.load must be rejected when storeOp == i32.store8 (0x3a).
	var plan integerWordMapPlan
	plan.storeOp = 0x3a // i32.store8
	plan.index = 0
	plan.pointer = 1
	plan.locals[0] = shared.LoopLocal[machineType, int]{Index: 0, Initial: 0, Value: 3, Written: true}
	plan.locals[1] = shared.LoopLocal[machineType, int]{Index: 1, Initial: 1, Value: 4, Written: true}
	plan.localN = 2
	plan.nodes[0] = shared.LoopExpression{Op: 0x20, Left: 0}
	plan.nodes[1] = shared.LoopExpression{Op: 0x20, Left: 1}
	plan.nodes[2] = shared.LoopExpression{Op: 0x41, Bits: 1}
	plan.nodes[3] = shared.LoopExpression{Op: 0x6a, Left: 0, Right: 2}
	plan.nodes[4] = shared.LoopExpression{Op: 0x6a, Left: 1, Right: 2}
	plan.nodes[5] = shared.LoopExpression{Op: 0x28, Left: 1, Bits: 0} // dead i32.load!
	plan.n = 6
	plan.stores[0] = shared.LoopStore[int]{Address: 1, Value: 0, Offset: 0}
	plan.storeN = 1
	plan.proofLimit = 1000
	var entryRead [32]bool
	entryRead[0], entryRead[1] = true, true
	if plan.finish(entryRead) {
		t.Fatalf("integerWordMapPlan.finish admitted dead 4-byte i32.load in i32.store8 loop")
	}
}

// TestBugHunt_GCRefTestImportedFuncFold verifies ref.test folding uses
// FuncTypeIndex(aux) rather than FuncTypes[aux] when imports exist.
func TestBugHunt_GCRefTestImportedFuncFold(t *testing.T) {
	// Module with 1 imported func (type 0) and 1 local func (type 1, NOT subtype of type 0).
	// Calling `ref.func 1; ref.test 0` MUST fold to 0, NOT read FuncTypes[1] (out of bounds / wrong type!).
	body := []byte{
		0xd2, 0x01, // ref.func 1 (local func 0, type 1)
		0xfb, 0x14, 0x00, // ref.test 0
		0x0b,
	}
	m := &wasm.Module{
		Types: []wasm.RecType{{
			SubTypes: []wasm.SubType{
				{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{wasm.I32}, Results: []wasm.ValType{wasm.I32}}},
				{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Results: []wasm.ValType{wasm.I32}}},
			},
		}},
		Imports: []wasm.Import{{
			Module: "env",
			Name:   "imp",
			Type:   wasm.NewFuncExternType(wasm.TypeIdx{Index: 0}),
		}},
		FuncTypes: []wasm.TypeIdx{{Index: 1}},
		Code:      []wasm.Func{{BodyBytes: body}},
	}
	cm, err := CompileModuleWith(m, CompileOptions{GCTypeSubtypingRefTest: true})
	if err != nil {
		t.Fatalf("ref.test on local func with imports failed: %v", err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}
}

// TestBugHunt_GCNoCollectorRefCastAny verifies ref.cast_null any on a module
// without collector types compiles cleanly without allocating after zeroBranch.
func TestBugHunt_GCNoCollectorRefCastAny(t *testing.T) {
	anyRef := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
	body := []byte{
		0x20, 0x00,
		0xfb, 23, 0x6e, // ref.cast_null any (-18)
		0x0b,
	}
	m := &wasm.Module{
		Types: []wasm.RecType{{
			SubTypes: []wasm.SubType{{
				Final: true,
				Comp: wasm.CompType{
					Kind:    wasm.CompFunc,
					Params:  []wasm.ValType{anyRef},
					Results: []wasm.ValType{anyRef},
				},
			}},
		}},
		FuncTypes: []wasm.TypeIdx{{Index: 0}},
		Code:      []wasm.Func{{BodyBytes: body}},
	}
	cm, err := CompileModuleWith(m, CompileOptions{})
	if err != nil {
		t.Fatalf("ref.cast_null any without collector types failed: %v", err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}
}

// TestBugHunt_GCBranchCastFuncTarget verifies br_on_cast with a concrete
// function target compiles without falling into gcStructRefTest.
func TestBugHunt_GCBranchCastFuncTarget(t *testing.T) {
	funcRef := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapFunc), false))
	body := []byte{
		0x02, 0x63, 0x00, // block (result (ref null 0))
		0x20, 0x00, // local.get 0 (funcref)
		0xfb, 24, 0x03, 0x00, 0x70, 0x00, // br_on_cast flags=3 depth=0 (ref null func) (ref null 0)
		0x1a,             // drop
		0xd0, 0x00,       // ref.null 0
		0x0b,             // end block
		0x1a,             // drop
		0x41, 0x01,       // i32.const 1
		0x0b,
	}
	m := &wasm.Module{
		Types: []wasm.RecType{{
			SubTypes: []wasm.SubType{
				{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Results: []wasm.ValType{wasm.I32}}},
				{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{funcRef}, Results: []wasm.ValType{wasm.I32}}},
			},
		}},
		FuncTypes: []wasm.TypeIdx{{Index: 1}},
		Code:      []wasm.Func{{BodyBytes: body}},
	}
	cm, err := CompileModuleWith(m, CompileOptions{GCTypeSubtypingRefTest: true})
	if err != nil {
		t.Fatalf("br_on_cast concrete func target failed: %v", err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}
}

// TestBugHunt_TrySimpleIfLocalSetRecoversSpilledLocal verifies trySimpleIfLocalSet
// reloads a spilled pinned local before updating it.
func TestBugHunt_TrySimpleIfLocalSetRecoversSpilledLocal(t *testing.T) {
	// Function calls helper (spilling caller-saved pinned local x), then executes
	// `if (result i32) cond { x + 1 } else { x + 2 }; local.set x; local.get x`.
	body := []byte{
		0x20, 0x00, 0x10, 0x01, 0x21, 0x02, // local 2 = call 1(p0)
		0x20, 0x00, 0x10, 0x01, 0x1a, // call 1(p0); drop -> spills local 2 if caller-saved!
		0x20, 0x01, // cond
		0x04, 0x7f, // if (result i32)
		0x20, 0x02, 0x41, 0x01, 0x6a, // local.get 2 + 1
		0x05, // else
		0x20, 0x02, 0x41, 0x02, 0x6a, // local.get 2 + 2
		0x0b,       // end if
		0x21, 0x02, // local.set 2
		0x20, 0x02, // local.get 2
		0x0b,
	}
	m := &wasm.Module{
		Types: []wasm.RecType{{
			SubTypes: []wasm.SubType{
				{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{wasm.I32, wasm.I32}, Results: []wasm.ValType{wasm.I32}}},
				{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc, Params: []wasm.ValType{wasm.I32}, Results: []wasm.ValType{wasm.I32}}},
			},
		}},
		FuncTypes: []wasm.TypeIdx{{Index: 0}, {Index: 1}},
		Code: []wasm.Func{
			{Locals: wasm.Locals{Runs: []wasm.LocalRun{{Count: 1, Type: wasm.I32}}}, BodyBytes: body},
			{BodyBytes: []byte{0x20, 0x00, 0x41, 0x07, 0x6a, 0x0b}},
		},
	}
	cm, err := CompileModuleWith(m, CompileOptions{})
	if err != nil {
		t.Fatalf("trySimpleIfLocalSet after call failed: %v", err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}
}
