// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestProvenMinimumAccessCustomPageSize(t *testing.T) {
	// 1-byte custom page size with min=16 bytes: offset 12, size 4 is in bounds;
	// offset 16, size 4 is out of bounds (would falsely pass if <<16 were hardcoded).
	mt1 := wasm.MemType{
		Limits:       wasm.Limits{Min: 16},
		HasPageSize:  true,
		PageSizeLog2: 0,
	}
	if !ProvenMinimumAccess(mt1, 0, 12, 4) {
		t.Fatal("expected 4-byte access at offset 12 within 16-byte custom-page memory to be proven")
	}
	if ProvenMinimumAccess(mt1, 0, 16, 4) {
		t.Fatal("expected 4-byte access at offset 16 to be rejected for 16-byte custom-page memory")
	}
	if ProvenMinimumAccess(mt1, 100, 0, 4) {
		t.Fatal("expected access at max=100 to be rejected for 16-byte custom-page memory")
	}

	// Standard 64KiB page size still works.
	mtStd := wasm.MemType{Limits: wasm.Limits{Min: 1}}
	if !ProvenMinimumAccess(mtStd, 65532, 0, 4) {
		t.Fatal("expected 4-byte access at 65532 in 1-page standard memory to be proven")
	}
	if ProvenMinimumAccess(mtStd, 65533, 0, 4) {
		t.Fatal("expected 4-byte access at 65533 in 1-page standard memory to be rejected")
	}

	// Invalid/overflowing page sizes and limits must be rejected cleanly.
	mtBadShift32 := wasm.MemType{
		Limits:       wasm.Limits{Min: 1},
		HasPageSize:  true,
		PageSizeLog2: 33,
	}
	if ProvenMinimumAccess(mtBadShift32, 0, 0, 1) {
		t.Fatal("expected shift>32 on mem32 to be rejected")
	}
	mtBadShift64 := wasm.MemType{
		Limits:       wasm.Limits{Min: 1, Addr64: true},
		HasPageSize:  true,
		PageSizeLog2: 64,
	}
	if ProvenMinimumAccess(mtBadShift64, 0, 0, 1) {
		t.Fatal("expected shift>63 on mem64 to be rejected")
	}
	mtOverflow32 := wasm.MemType{
		Limits:       wasm.Limits{Min: (uint64(1) << 32) + 1},
		HasPageSize:  true,
		PageSizeLog2: 0,
	}
	if ProvenMinimumAccess(mtOverflow32, 0, 0, 1) {
		t.Fatal("expected mem32 min exceeding 4GiB to be rejected")
	}
}

func TestProvenAtomicAddressCustomPageSize(t *testing.T) {
	mt1 := wasm.MemType{
		Limits:       wasm.Limits{Min: 16},
		HasPageSize:  true,
		PageSizeLog2: 0,
	}
	if ea, ok := ProvenAtomicAddress(mt1, 8, 4, 4); !ok || ea != 12 {
		t.Fatalf("ProvenAtomicAddress(in-bounds custom page) = (%d, %v), want (12, true)", ea, ok)
	}
	if _, ok := ProvenAtomicAddress(mt1, 16, 0, 4); ok {
		t.Fatal("expected out-of-bounds atomic access in 16-byte custom-page memory to be rejected")
	}
	mtBadShift := wasm.MemType{
		Limits:       wasm.Limits{Min: 1},
		HasPageSize:  true,
		PageSizeLog2: 33,
	}
	if _, ok := ProvenAtomicAddress(mtBadShift, 0, 0, 4); ok {
		t.Fatal("expected shift>32 in ProvenAtomicAddress to be rejected")
	}
}

func TestComputeStartGlobalConstsEdgeCases(t *testing.T) {
	startIdx := wasm.FuncIdx(0)
	baseMod := func(startBody []byte) *wasm.Module {
		return &wasm.Module{
			Start: &startIdx,
			Code: []wasm.Func{
				{BodyBytes: startBody},
			},
		}
	}

	// 1. depth > 0 return before global.set must abort propagation.
	// block void; return; end; i32.const 42; global.set 0; end
	modReturn := baseMod([]byte{0x02, 0x40, 0x0f, 0x0b, 0x41, 42, 0x24, 0x00, 0x0b})
	if consts, _, _ := ComputeStartGlobalConsts(modReturn, []int32{0}); consts != nil && consts[0].Valid {
		t.Fatal("expected depth>0 return to prevent start global constant propagation")
	}

	// 2. depth > 0 br targeting function label (br 1 inside depth=1 block) must abort.
	// block void; br 1; end; i32.const 42; global.set 0; end
	modBrOut := baseMod([]byte{0x02, 0x40, 0x0c, 0x01, 0x0b, 0x41, 42, 0x24, 0x00, 0x0b})
	if consts, _, _ := ComputeStartGlobalConsts(modBrOut, []int32{0}); consts != nil && consts[0].Valid {
		t.Fatal("expected depth>0 br to function label to prevent start global constant propagation")
	}

	// 3. depth > 0 br targeting inner block (br 0 inside depth=1 block) still reaches global.set.
	// block void; br 0; end; i32.const 42; global.set 0; end
	modBrInner := baseMod([]byte{0x02, 0x40, 0x0c, 0x00, 0x0b, 0x41, 42, 0x24, 0x00, 0x0b})
	if consts, _, _ := ComputeStartGlobalConsts(modBrInner, []int32{0}); consts == nil || !consts[0].Valid || consts[0].Bits != 42 {
		t.Fatalf("expected inner br 0 to still allow constant propagation, got %+v", consts)
	}

	// 4. br_on_null targeting function label (depth=0, label=0) must abort.
	// ref.null func; br_on_null 0; drop; i32.const 7; global.set 0; end
	modBrNull := baseMod([]byte{0xd0, 0x70, 0xd5, 0x00, 0x1a, 0x41, 7, 0x24, 0x00, 0x0b})
	if consts, _, _ := ComputeStartGlobalConsts(modBrNull, []int32{0}); consts != nil && consts[0].Valid {
		t.Fatal("expected br_on_null to function label to prevent start global constant propagation")
	}

	// 5. br_on_cast targeting function label (depth=1, label=1) must abort.
	// block void; ref.null any; br_on_cast 0x03 1 any any; drop; end; i32.const 9; global.set 0; end
	modBrCast := baseMod([]byte{0x02, 0x40, 0xd0, 0x6e, 0xfb, 24, 0x03, 0x01, 0x6e, 0x6e, 0x1a, 0x0b, 0x41, 9, 0x24, 0x00, 0x0b})
	if consts, _, _ := ComputeStartGlobalConsts(modBrCast, []int32{0}); consts != nil && consts[0].Valid {
		t.Fatal("expected br_on_cast to function label to prevent start global constant propagation")
	}

	// 6. Host import call before global.set must invalidate post-call constants.
	startIdx1 := wasm.FuncIdx(1) // func 0 is imported, func 1 is local 0 (start)
	modHostCall := &wasm.Module{
		Imports: []wasm.Import{{Type: wasm.ExternType{Kind: wasm.ExternFunc}}},
		Start:   &startIdx1,
		Code: []wasm.Func{
			// call 0 (host import); i32.const 55; global.set 0; end
			{BodyBytes: []byte{0x10, 0x00, 0x41, 55, 0x24, 0x00, 0x0b}},
			// local 1 (exported reader)
			{BodyBytes: []byte{0x23, 0x00, 0x0b}},
		},
	}
	if consts, _, _ := ComputeStartGlobalConsts(modHostCall, []int32{0}); consts != nil && consts[0].Valid {
		t.Fatal("expected host import call before global.set to prevent post-call constant propagation")
	}

	// 7. Indirect call with e.Kind.Exprs must conservatively bail out on post-call constants.
	modElemExprs := &wasm.Module{
		Start: &startIdx,
		Elements: []wasm.Elem{
			{
				Kind: wasm.ElemKind{
					Exprs: []wasm.Expr{{Instrs: []wasm.Instruction{{Kind: wasm.InstrRefFunc, Index: 1}}}},
				},
			},
		},
		Code: []wasm.Func{
			// i32.const 0; call_indirect 0 0; i32.const 88; global.set 0; end
			{BodyBytes: []byte{0x41, 0x00, 0x11, 0x00, 0x00, 0x41, 88, 0x24, 0x00, 0x0b}},
			// local 1
			{BodyBytes: []byte{0x0b}},
		},
	}
	if consts, _, _ := ComputeStartGlobalConsts(modElemExprs, []int32{0}); consts != nil && consts[0].Valid {
		t.Fatal("expected e.Kind.Exprs with indirect call to conservatively bail out on post-call constants")
	}

	// 8. ref.func + call_ref must mark the referenced function as start-reachable.
	modRefFunc := &wasm.Module{
		Start: &startIdx,
		Code: []wasm.Func{
			// ref.func 1; call_ref 0; i32.const 77; global.set 0; end
			{BodyBytes: []byte{0xd2, 0x01, 0x14, 0x00, 0x41, 77, 0x24, 0x00, 0x0b}},
			// local 1
			{BodyBytes: []byte{0x0b}},
			// local 2 (unreachable from start)
			{BodyBytes: []byte{0x0b}},
		},
	}
	consts, reachable, _ := ComputeStartGlobalConsts(modRefFunc, []int32{0})
	if consts != nil && consts[0].Valid {
		if reachable == nil || !reachable[1] {
			t.Fatalf("expected ref.func target (local 1) to be marked start-reachable, got reachable=%v", reachable)
		}
	}
}

func TestInlineDirectLeafCallsRejectsUnreachableAndThrowRef(t *testing.T) {
	voidType := wasm.CompType{Kind: wasm.CompFunc}
	m := &wasm.Module{
		Types: []wasm.RecType{
			{SubTypes: []wasm.SubType{{Final: true, Comp: voidType}}},
		},
		FuncTypes: []wasm.TypeIdx{{Index: 0}, {Index: 0}, {Index: 0}, {Index: 0}},
		Code: []wasm.Func{
			// func 0: caller calling func 1 (unreachable), func 2 (throw_ref), func 3 (nop)
			{BodyBytes: []byte{0x10, 0x01, 0x0b}},
			// func 1: unreachable; end
			{BodyBytes: []byte{0x00, 0x0b}},
			// func 2: ref.null exn; throw_ref; end
			{BodyBytes: []byte{0xd0, 0x69, 0x0a, 0x0b}},
			// func 3: nop; end
			{BodyBytes: []byte{0x01, 0x0b}},
		},
	}

	// Callee with unreachable must NOT be inlined.
	insts1, ok := decodeSRInstsInto(m.Code[0].BodyBytes, nil)
	if !ok {
		t.Fatal("failed to decode caller 0")
	}
	if _, changed := inlineDirectLeafCallsFunc(m, &voidType, m.Code[0], 0, 0, insts1); changed {
		t.Fatal("expected inlineDirectLeafCallsFunc to reject callee containing unreachable (0x00)")
	}

	// Callee with throw_ref must NOT be inlined.
	callerThrow := wasm.Func{BodyBytes: []byte{0x10, 0x02, 0x0b}}
	insts2, ok := decodeSRInstsInto(callerThrow.BodyBytes, nil)
	if !ok {
		t.Fatal("failed to decode caller for throw_ref")
	}
	if _, changed := inlineDirectLeafCallsFunc(m, &voidType, callerThrow, 0, 0, insts2); changed {
		t.Fatal("expected inlineDirectLeafCallsFunc to reject callee containing throw_ref (0x0a)")
	}

	// Pure leaf callee (nop) still inlines cleanly.
	callerNop := wasm.Func{BodyBytes: []byte{0x10, 0x03, 0x0b}}
	insts3, ok := decodeSRInstsInto(callerNop.BodyBytes, nil)
	if !ok {
		t.Fatal("failed to decode caller for nop")
	}
	if _, changed := inlineDirectLeafCallsFunc(m, &voidType, callerNop, 0, 0, insts3); !changed {
		t.Fatal("expected inlineDirectLeafCallsFunc to inline pure leaf callee")
	}
}

func TestFactNoOOBUint32Overflow(t *testing.T) {
	reg := NewRailRegion(CapacitySpec{
		MaxNodes:  16,
		MaxBlocks: 4,
		FactSlots: 8,
	})
	blk, err := reg.AddBlock(BlockMeta{})
	if err != nil {
		t.Fatalf("AddBlock: %v", err)
	}
	if !reg.RecordFact(DomFact{
		Kind:       FactNoOOB,
		Val0:       1,
		Offset:     0xFFFFFF00,
		Width:      8,
		WitnessBlk: blk,
	}) {
		t.Fatal("RecordFact failed")
	}

	// Accessing [0xFFFFFFFC, 0xFFFFFFFC+8) overflows uint32 to 4, which is < 0xFFFFFF08.
	// Must NOT be considered covered by [0xFFFFFF00, 0xFFFFFF08).
	if reg.HasDominatingFact(FactNoOOB, 1, 0, 0xFFFFFFFC, 8, blk) {
		t.Fatal("FactNoOOB overflowed uint32 and falsely matched out-of-bounds access")
	}
	// Exact covered range [0xFFFFFF00, 0xFFFFFF08) must still match.
	if !reg.HasDominatingFact(FactNoOOB, 1, 0, 0xFFFFFF00, 8, blk) {
		t.Fatal("expected covered FactNoOOB range to match")
	}
}

func TestScanForwardMergeDeadLocalsInlinedReturn(t *testing.T) {
	cands := []MergeLocalCandidate{
		{Local: 0, Reg: 3, FP: false},
	}

	// At physical function level (localBase == 0), return (0x0f) kills active locals.
	r0 := wasm.NewReader([]byte{0x0f})
	deadGP, deadFP, ok := ScanForwardMergeDeadLocals(r0, 0, cands)
	if !ok || deadGP != (1<<3) || deadFP != 0 {
		t.Fatalf("localBase=0 return: got (0x%x, 0x%x, %v), want (0x%x, 0, true)", deadGP, deadFP, ok, uint64(1<<3))
	}

	// Inside an inlined callee (localBase > 0), return (0x0f) only exits the callee
	// and MUST NOT kill caller locals.
	r1 := wasm.NewReader([]byte{0x0f})
	deadGP, deadFP, ok = ScanForwardMergeDeadLocals(r1, 4, cands)
	if ok || deadGP != 0 || deadFP != 0 {
		t.Fatalf("localBase>0 return: got (0x%x, 0x%x, %v), want (0, 0, false)", deadGP, deadFP, ok)
	}

	// unreachable (0x00) still kills locals even when localBase > 0.
	r2 := wasm.NewReader([]byte{0x00})
	deadGP, deadFP, ok = ScanForwardMergeDeadLocals(r2, 4, cands)
	if !ok || deadGP != (1<<3) || deadFP != 0 {
		t.Fatalf("localBase>0 unreachable: got (0x%x, 0x%x, %v), want (0x%x, 0, true)", deadGP, deadFP, ok, uint64(1<<3))
	}
}

func TestLocalFuncRefsMayEscapeASTNestedBlocks(t *testing.T) {
	// Build a valid Wasm binary with:
	//   type 0: (func (param funcref))
	//   type 1: (func)
	//   table 0: 1 funcref
	//   func 0 (type 1): block; ref.null func; i32.const 0; call_indirect (type 0) 0; end; end
	// Decode with wasm.DecodeModule (AST mode, BodyBytes empty, Body.Instrs populated).
	sec := func(id byte, payload []byte) []byte {
		out := []byte{id, byte(len(payload))}
		return append(out, payload...)
	}
	makeMod := func(body []byte) *wasm.Module {
		bin := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
		// Type section: 2 types: (param funcref) -> (), () -> ()
		bin = append(bin, sec(1, []byte{
			0x02,
			0x60, 0x01, 0x70, 0x00, // type 0: (param funcref)
			0x60, 0x00, 0x00, // type 1: ()
		})...)
		// Function section: 1 func of type 1
		bin = append(bin, sec(3, []byte{0x01, 0x01})...)
		// Table section: 1 table of funcref min=1
		bin = append(bin, sec(4, []byte{0x01, 0x70, 0x00, 0x01})...)
		// Code section: 1 func
		funcBody := append([]byte{0x00}, body...)
		codePayload := append([]byte{0x01, byte(len(funcBody))}, funcBody...)
		bin = append(bin, sec(10, codePayload)...)
		m, err := wasm.DecodeModule(bin)
		if err != nil {
			t.Fatalf("DecodeModule: %v", err)
		}
		expr, err := wasm.DecodeExprBytes(m.Code[0].BodyBytes)
		if err != nil {
			t.Fatalf("DecodeExprBytes: %v", err)
		}
		m.Code[0].BodyBytes = nil
		m.Code[0].Body = expr
		if len(m.Code[0].BodyBytes) != 0 || len(m.Code[0].Body.Instrs) == 0 {
			t.Fatalf("expected AST-decoded function body, got BodyBytes=%d Instrs=%d", len(m.Code[0].BodyBytes), len(m.Code[0].Body.Instrs))
		}
		return m
	}

	// Inside block
	mBlock := makeMod([]byte{0x02, 0x40, 0xd0, 0x70, 0x41, 0x00, 0x11, 0x00, 0x00, 0x0b, 0x0b})
	if !LocalFuncRefsMayEscape(mBlock) {
		t.Fatal("expected LocalFuncRefsMayEscape to detect call_indirect inside AST block")
	}

	// Inside if-else branch
	mElse := makeMod([]byte{0x41, 0x00, 0x04, 0x40, 0x01, 0x05, 0xd0, 0x70, 0x41, 0x00, 0x11, 0x00, 0x00, 0x0b, 0x0b})
	if !LocalFuncRefsMayEscape(mElse) {
		t.Fatal("expected LocalFuncRefsMayEscape to detect call_indirect inside AST else branch")
	}

	// Inside loop
	mLoop := makeMod([]byte{0x03, 0x40, 0xd0, 0x70, 0x41, 0x00, 0x11, 0x00, 0x00, 0x0b, 0x0b})
	if !LocalFuncRefsMayEscape(mLoop) {
		t.Fatal("expected LocalFuncRefsMayEscape to detect call_indirect inside AST loop")
	}

	// Inside try_table
	mTryTable := makeMod([]byte{0x1f, 0x40, 0x00, 0xd0, 0x70, 0x41, 0x00, 0x11, 0x00, 0x00, 0x0b, 0x0b})
	if !LocalFuncRefsMayEscape(mTryTable) {
		t.Fatal("expected LocalFuncRefsMayEscape to detect call_indirect inside AST try_table")
	}

	// Without dynamic ref call inside nested block, should return false.
	mSafe := makeMod([]byte{0x02, 0x40, 0x01, 0x0b, 0x0b})
	if LocalFuncRefsMayEscape(mSafe) {
		t.Fatal("expected LocalFuncRefsMayEscape to return false when no ref-carrying dynamic call exists")
	}
}
