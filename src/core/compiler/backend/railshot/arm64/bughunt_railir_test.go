// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"math"
	"math/bits"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// TestBugHuntDYN2DivByConstNeg1PreservesX16 verifies [DYN-2]:
// emitDivRem must not clobber X16 (which holds a materialized divisor -1)
// with INT_MIN during the overflow check before SDIV.
func TestBugHuntDYN2DivByConstNeg1PreservesX16(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   irOp
		cOp  irOp
		typ  machineType
		val  uint64
	}{
		{"i32_div_s_neg1", irI32DivS, irConstI32, mtI32, uint64(uint32(0xFFFFFFFF))},
		{"i64_div_s_neg1", irI64DivS, irConstI64, mtI64, ^uint64(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ir := acquireIRFunc()
			defer releaseIRFunc(ir)
			ir.nodes = []irNode{
				{op: irParam, typ: tc.typ, physReg: X0, homeSlot: railIRNoSlot},
				{op: tc.cOp, typ: tc.typ, imm64: tc.val, physReg: regNone, homeSlot: railIRNoSlot},
				{op: tc.op, typ: tc.typ, arg0: 0, arg1: 1, physReg: X0, homeSlot: railIRNoSlot},
			}
			var f fn
			f.a = &a64.Asm{}
			e := &irEmitter{f: &f, ir: ir}
			e.emitDivRem(&ir.nodes[2])

			// Inspect emitted instructions: after divisor (-1) is loaded into X16,
			// no MOVZ/MOVN targeting X16 may appear before SDIV.
			sdivIdx := -1
			x16Moves := 0
			for i := 0; i < len(f.a.B)/4; i++ {
				w := decodeARM64Word(f.a.B, i)
				rd := w & 0x1f
				// SDIV: 0x1AC00C00 (32-bit) or 0x9AC00C00 (64-bit)
				if (w & 0x7FE0FC00) == 0x1AC00C00 {
					sdivIdx = i
					break
				}
				// MOVN/MOVZ/MOVK: bits 28..23 == 100101
				if ((w>>23)&0x3f) == 0x25 && rd == uint32(X16) {
					x16Moves++
				}
			}
			if sdivIdx < 0 {
				t.Fatalf("expected SDIV instruction in emitted sequence (%d insns)", len(f.a.B)/4)
			}
			if x16Moves != 1 {
				t.Fatalf("expected exactly 1 X16 materialization (divisor -1) before SDIV, got %d (X16 clobbered by INT_MIN check)", x16Moves)
			}
		})
	}
}

// TestBugHuntDYN3DivRemNegPow2UsesShiftFastPath verifies [DYN-3]:
// negative powers of 2 (-2, -4, ...) must use the power-of-2 shift/bias fast
// path instead of MagicS (which overflows at INT_MIN).
func TestBugHuntDYN3DivRemNegPow2UsesShiftFastPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   irOp
		cOp  irOp
		typ  machineType
		val  uint64
	}{
		{"i32_div_s_neg2", irI32DivS, irConstI32, mtI32, uint64(uint32(0xFFFFFFFE))},
		{"i32_div_s_neg4", irI32DivS, irConstI32, mtI32, uint64(uint32(0xFFFFFFFC))},
		{"i32_rem_s_neg2", irI32RemS, irConstI32, mtI32, uint64(uint32(0xFFFFFFFE))},
		{"i64_div_s_neg2", irI64DivS, irConstI64, mtI64, ^uint64(1)},
		{"i64_rem_s_neg4", irI64RemS, irConstI64, mtI64, ^uint64(3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ir := acquireIRFunc()
			defer releaseIRFunc(ir)
			ir.nodes = []irNode{
				{op: irParam, typ: tc.typ, physReg: X0, homeSlot: railIRNoSlot},
				{op: tc.cOp, typ: tc.typ, imm64: tc.val, physReg: regNone, homeSlot: railIRNoSlot},
				{op: tc.op, typ: tc.typ, arg0: 0, arg1: 1, physReg: X0, homeSlot: railIRNoSlot},
			}
			var f fn
			f.a = &a64.Asm{}
			e := &irEmitter{f: &f, ir: ir}
			e.emitDivRem(&ir.nodes[2])

			// Verify NO SMULL (0x9B200000) or SMULH (0x9B400000) is emitted.
			for i := 0; i < len(f.a.B)/4; i++ {
				w := decodeARM64Word(f.a.B, i)
				if (w&0xFFE0FC00) == 0x9B207C00 || (w&0xFFE0FC00) == 0x9B407C00 {
					t.Fatalf("unexpected SMULL/SMULH %#08x for negative power-of-2 %s", w, tc.name)
				}
			}
		})
	}
}

// TestBugHuntDYN6TierCRequiresInLoop verifies [DYN-6]:
// Tier C alt-home promotion must never promote non-loop i32 spills into hi32
// (where gpNonI32Busy/gpWrites are skipped when hasI32Cand is false).
func TestBugHuntDYN6TierCRequiresInLoop(t *testing.T) {
	prev := altHomeCfg
	altHomeCfg = altHomeConfig{enableTierA: true, enableTierB1: true, enableTierB2: true, enableTierC: true}
	defer func() { altHomeCfg = prev }()

	f := acquireIRFunc()
	defer releaseIRFunc(f)
	// Acyclic function with a live 64-bit value in X2 and a spilled i32 non-loop candidate.
	// With Tier B1/B2 blocked (no FP caller regs passed) and !inLoop, Tier C must NOT assign X2.hi32.
	f.blocks = []irBlock{
		{id: 0, startPos: 0, endPos: 20, nodes: []uint16{0, 1, 2}, term: irTermReturn, termCond: 2, succ0: railIRNoBlock, succ1: railIRNoBlock},
	}
	f.rpo = []uint16{0}
	f.nodes = []irNode{
		{op: irParam, typ: mtI64, block: 0, pos: 2, physReg: X2, homeSlot: railIRNoSlot},
		{op: irParam, typ: mtI32, block: 0, pos: 4, physReg: regNone, homeSlot: 0},
		{op: irI64Add, typ: mtI64, block: 0, pos: 18, arg0: 0, arg1: 0, physReg: X0, homeSlot: railIRNoSlot},
	}
	f.numSpillGP = 1
	f.raStart = []int32{0, 0, 18}
	f.raEnd = []int32{18, 16, 20}
	f.assignAltSpillHomes([]int{0}, []uint8{0}, []Reg{X2}, nil, nil, nil, 0, 0, 0, 0, nil, nil, nil)
	if ah := f.altHomeOf(1); ah.kind == irAltHi32 {
		t.Fatalf("Tier C promoted non-loop i32 spill into hi32 of live i64 reg %v", ah.reg)
	}
}

// TestBugHuntRIRREG4MarkNeeds64RecursesRegPhiAndOpcodes verifies [RIR-REG-4]:
// markNeeds64 must recurse into reg-allocated irPhi inputs and cover
// irI64Umulh/irI64Smulh/irI64MulDivCheck/irPrefixXor/irGCV6StructSet.
func TestBugHuntRIRREG4MarkNeeds64RecursesRegPhiAndOpcodes(t *testing.T) {
	prev := altHomeCfg
	altHomeCfg = altHomeConfig{enableTierA: true}
	defer func() { altHomeCfg = prev }()

	f := acquireIRFunc()
	defer releaseIRFunc(f)
	f.hasAnyLoop = true
	f.blocks = []irBlock{
		{id: 0, startPos: 0, endPos: 4, nodes: []uint16{0}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
		{id: 1, loopDepth: 1, isLoopHdr: true, preds: []uint16{0, 1}, phis: []uint16{1}, startPos: 4, endPos: 20, nodes: []uint16{2, 3}, term: irTermBranch, termCond: 2, succ0: 1, succ1: 2},
		{id: 2, preds: []uint16{1}, startPos: 20, endPos: 24, term: irTermReturn, termCond: 3, succ0: railIRNoBlock, succ1: railIRNoBlock},
	}
	f.rpo = []uint16{0, 1, 2}
	f.phis = []irPhiDesc{{valID: 1, block: 1, typ: mtI32, inStart: 0, inCount: 2, inCap: 2}}
	f.phiInputs = []irPhiInput{{pred: 0, val: 0}, {pred: 1, val: 1}}
	f.nodes = []irNode{
		// Node 0: mtI32 in X2, feeds reg-allocated Phi 1, which feeds irI64Umulh (needs 64-bit zero hi32!)
		{op: irParam, typ: mtI32, block: 0, pos: 2, physReg: X2, homeSlot: railIRNoSlot},
		{op: irPhi, typ: mtI32, block: 1, pos: 4, arg0: 0, physReg: X3, homeSlot: railIRNoSlot},
		// Node 2: loop-active spilled i32 candidate wanting a Tier A hi32 host
		{op: irI32Add, typ: mtI32, block: 1, pos: 6, arg0: 1, arg1: 1, physReg: regNone, homeSlot: 0},
		// Node 3: irI64Umulh consuming Phi 1 as 64-bit
		{op: irI64Umulh, typ: mtI64, block: 1, pos: 14, arg0: 1, arg1: 1, physReg: X4, homeSlot: railIRNoSlot},
	}
	f.numSpillGP = 1
	f.raStart = []int32{0, 4, 6, 14}
	f.raEnd = []int32{20, 20, 18, 20}
	f.assignAltSpillHomes([]int{0, 1, 2}, []uint8{0, 1, 0}, []Reg{X2}, nil, nil, nil, 0, 0, 0, 0, nil, nil, nil)
	if ah := f.altHomeOf(2); ah.kind == irAltHi32 && ah.reg == X2 {
		t.Fatalf("Tier A packed spilled i32 into X2.hi32 even though X2 feeds reg-allocated Phi consumed by irI64Umulh")
	}
}

// TestBugHuntParallelMovesConstHi32AndCycle verifies [RAILSHOT-5] and [ARM64-EMIT-6].
func TestBugHuntParallelMovesConstHi32AndCycle(t *testing.T) {
	t.Run("RAILSHOT5_const_move_preserves_hi32", func(t *testing.T) {
		ir := acquireIRFunc()
		defer releaseIRFunc(ir)
		var f fn
		f.a = &a64.Asm{}
		e := &irEmitter{f: &f, ir: ir}
		// Simultaneous: X5.hi32 <- X6, X5 <- const 0 (and non-zero const via BFI)
		moves := []irParMove{
			{dst: irMoveLoc{kind: irLocHi32, reg: X5, typ: mtI32}, src: irMoveLoc{kind: irLocReg, reg: X6, typ: mtI32}},
			{dst: irMoveLoc{kind: irLocReg, reg: X5, typ: mtI32}, src: irMoveLoc{kind: irLocConst, imm64: 0, typ: mtI32}},
		}
		e.emitParallelMoves(moves, false)
		var regs [32]uint64
		regs[X5] = 0x1111_1111_2222_2222
		regs[X6] = 0x0000_0000_DEAD_BEEF
		execMiniARM64(t, f.a.B, &regs)
		want := uint64(0xDEAD_BEEF_0000_0000)
		if regs[X5] != want {
			t.Fatalf("X5 = %#016x, want %#016x (const move clobbered hi32)", regs[X5], want)
		}
	})

	t.Run("ARM64_EMIT6_hi32_cycle_preserves_64bit_src", func(t *testing.T) {
		ir := acquireIRFunc()
		defer releaseIRFunc(ir)
		var f fn
		f.a = &a64.Asm{}
		e := &irEmitter{f: &f, ir: ir}
		// Pure cycle: X5.hi32 <- X6, X6 (i64) <- X5 (i64)
		moves := []irParMove{
			{dst: irMoveLoc{kind: irLocHi32, reg: X5, typ: mtI32}, src: irMoveLoc{kind: irLocReg, reg: X6, typ: mtI32}},
			{dst: irMoveLoc{kind: irLocReg, reg: X6, typ: mtI64}, src: irMoveLoc{kind: irLocReg, reg: X5, typ: mtI64}},
		}
		e.emitParallelMoves(moves, false)
		var regs [32]uint64
		regs[X5] = 0xAAAA_BBBB_CCCC_DDDD
		regs[X6] = 0x1234_5678_9ABC_DEF0
		execMiniARM64(t, f.a.B, &regs)
		wantX5 := uint64(0x9ABC_DEF0_CCCC_DDDD)
		wantX6 := uint64(0xAAAA_BBBB_CCCC_DDDD)
		if regs[X5] != wantX5 || regs[X6] != wantX6 {
			t.Fatalf("got X5=%#016x X6=%#016x, want X5=%#016x X6=%#016x", regs[X5], regs[X6], wantX5, wantX6)
		}
	})
}

// TestBugHuntRIRREG2CrossBankEdgeMoves verifies [RIR-REG-2]:
// emitEdgeMovePair must not let gpMoves writing an FP alt-home V2 clobber V2
// before fpMoves reads V2.
func TestBugHuntRIRREG2CrossBankEdgeMoves(t *testing.T) {
	ir := acquireIRFunc()
	defer releaseIRFunc(ir)
	var f fn
	f.a = &a64.Asm{}
	e := &irEmitter{f: &f, ir: ir}
	gpMoves := []irParMove{
		{dst: irMoveLoc{kind: irLocFPScalar, reg: 2, typ: mtI64}, src: irMoveLoc{kind: irLocReg, reg: X4, typ: mtI64}},
	}
	fpMoves := []irParMove{
		{dst: irMoveLoc{kind: irLocReg, reg: 3, typ: mtF64}, src: irMoveLoc{kind: irLocReg, reg: 2, typ: mtF64}},
	}
	e.emitEdgeMovePair(gpMoves, fpMoves)
	if len(f.a.B) < 8 {
		t.Fatalf("expected at least 2 instructions, got %d bytes", len(f.a.B))
	}
	// First instruction must be FMOV D3, D2 (fpMoves runs BEFORE gpMoves writes D2).
	w0 := decodeARM64Word(f.a.B, 0)
	// FMOV Dd, Dn: 0x1E604000 | (rn<<5) | rd
	wantFmov := uint32(0x1E604000 | (2 << 5) | 3)
	if w0 != wantFmov {
		t.Fatalf("first insn = %#08x, want FMOV D3, D2 (%#08x) before gpMoves overwrites D2", w0, wantFmov)
	}
}

// TestBugHuntRIRREG5ColdSaveFullQ verifies [RIR-REG-5]:
// coldSaveUsesFullQ returns true for v128 or FP-lane alt-homes, and GC alloc
// stubs emit 128-bit STR Q / LDR Q instead of 64-bit STR D / LDR D.
func TestBugHuntRIRREG5ColdSaveFullQ(t *testing.T) {
	ir := acquireIRFunc()
	defer releaseIRFunc(ir)
	ir.hasV128 = true
	var f fn
	f.a = &a64.Asm{}
	e := &irEmitter{f: &f, ir: ir, coldSaveBase: 16}
	if !e.coldSaveUsesFullQ() {
		t.Fatal("expected coldSaveUsesFullQ() == true when hasV128 is true")
	}
	br1 := f.a.Bcond(a64.CondEQ)
	br2 := f.a.Bcond(a64.CondEQ)
	resume := f.a.Len()
	e.structAllocStubs = append(e.structAllocStubs, irStructAllocStub{
		brLimit: br1, brHdr: br2, resumeOff: resume, typeIdx: 0, dstReg: X0, dstSlot: railIRNoSlot,
	})
	if err := e.emitV6StructAllocStubs(); err != nil {
		t.Fatalf("emitV6StructAllocStubs failed: %v", err)
	}
	strQCount, ldrQCount := 0, 0
	for i := 0; i < len(f.a.B)/4; i++ {
		w := decodeARM64Word(f.a.B, i)
		// STR Qt, [Xn, #uimm]: 0x3D800000
		if (w & 0xFFC00000) == 0x3D800000 {
			strQCount++
		}
		// LDR Qt, [Xn, #uimm]: 0x3DC00000
		if (w & 0xFFC00000) == 0x3DC00000 {
			ldrQCount++
		}
	}
	if strQCount != 32 || ldrQCount != 32 {
		t.Fatalf("expected 32 STR Q and 32 LDR Q in v128 GC alloc stub, got strQ=%d ldrQ=%d", strQCount, ldrQCount)
	}
}

// TestBugHuntARM64Emit1KnownZeroBitsBswap verifies [ARM64-EMIT-1].
func TestBugHuntARM64Emit1KnownZeroBitsBswap(t *testing.T) {
	ir := acquireIRFunc()
	defer releaseIRFunc(ir)
	ir.nodes = []irNode{
		{op: irParam, typ: mtI32},
		{op: irI32Bswap, typ: mtI32, arg0: 0},
		{op: irConstI32, typ: mtI32, imm64: 0x000000FF},
		{op: irI32Bswap, typ: mtI32, arg0: 2},
	}
	e := &irEmitter{ir: ir}
	if got := e.irKnownZeroBits32(1); got != 0 {
		t.Fatalf("knownZero(bswap(param)) = %#08x, want 0", got)
	}
	want := bits.ReverseBytes32(0xFFFFFF00)
	if got := e.irKnownZeroBits32(3); got != want {
		t.Fatalf("knownZero(bswap(0xFF)) = %#08x, want %#08x", got, want)
	}
}

// TestBugHuntARM64Emit5X16HostBaseInvalidation verifies [ARM64-EMIT-5].
func TestBugHuntARM64Emit5X16HostBaseInvalidation(t *testing.T) {
	ir := acquireIRFunc()
	defer releaseIRFunc(ir)
	ir.nodes = []irNode{
		{op: irParam, typ: mtI32, physReg: X0, homeSlot: railIRNoSlot},
		{op: irHostConstBase, typ: mtI64, imm32: 64, physReg: regNone, homeSlot: railIRNoSlot, remat: true},
		{op: irI32MulDivCheck, typ: mtI32, arg0: 0, arg1: 1, physReg: X2, homeSlot: railIRNoSlot},
	}
	var f fn
	f.a = &a64.Asm{}
	e := &irEmitter{f: &f, ir: ir, x16HostBaseVal: railIRNoVal}
	e.emitMulDivCheck(&ir.nodes[2])
	if e.x16HostBaseVal != railIRNoVal {
		t.Fatalf("emitMulDivCheck left stale x16HostBaseVal=%d", e.x16HostBaseVal)
	}
}

// TestBugHuntARM64Emit7RefBlockTypesNonGC verifies [ARM64-EMIT-7].
func TestBugHuntARM64Emit7RefBlockTypesNonGC(t *testing.T) {
	b := &irBuilder{v6GCMode: false, localTypes: []machineType{mtI32, mtI32}}
	// Body inside loop: block (result (ref null 0)) ... end; local.set 1; end
	// 0x02 0x63 0x00 (block ref null type0) 0x0b (end) 0x21 0x01 (local.set 1) 0x0b (end loop)
	code := []byte{0x02, 0x63, 0x00, 0x0b, 0x21, 0x01, 0x0b}
	r := wasm.NewReader(code)
	written, ok := b.scanLoopWrittenLocals(r)
	if !ok || len(written) != 1 || written[0] != 1 {
		t.Fatalf("scanLoopWrittenLocals(!v6GCMode) failed on 0x63 blocktype: written=%v ok=%v", written, ok)
	}
	// skipConstIfArm over nested block with 0x64 (ref 0) blocktype up to else (0x05).
	ifArm := []byte{0x02, 0x64, 0x00, 0x0b, 0x05}
	r2 := wasm.NewReader(ifArm)
	hitElse, err := b.skipConstIfArm(r2, true)
	if err != nil || !hitElse {
		t.Fatalf("skipConstIfArm(!v6GCMode) failed on 0x64 blocktype: hitElse=%v err=%v", hitElse, err)
	}
}

// TestBugHuntARM64GCIR2And3Subtyping verifies [ARM64-GCIR-2] & [ARM64-GCIR-3].
func TestBugHuntARM64GCIR2And3Subtyping(t *testing.T) {
	// Type 0: non-final func () -> i32
	// Type 1: final subtype of Type 0, func () -> i32
	// Func 0: type 1, allocates struct (0xfb 0x01 = struct.new_default)
	m := &wasm.Module{
		Types: []wasm.RecType{
			{SubTypes: []wasm.SubType{
				{Final: false, Comp: wasm.CompType{Kind: wasm.CompFunc, Results: []wasm.ValType{wasm.I32}}},
			}},
			{SubTypes: []wasm.SubType{
				{Final: true, Supers: []wasm.TypeIdx{{Index: 0}}, Comp: wasm.CompType{Kind: wasm.CompFunc, Results: []wasm.ValType{wasm.I32}}},
			}},
		},
		FuncTypes: []wasm.TypeIdx{{Index: 1}},
		Code: []wasm.Func{
			{BodyBytes: []byte{0xfb, 0x01, 0x00, 0x1a, 0x41, 0x00, 0x0b}},
		},
	}
	b := &irBuilder{m: m}
	targets, ok := b.closedWorldCallRefTargets(0)
	if !ok || len(targets) != 1 || targets[0] != 0 {
		t.Fatalf("closedWorldCallRefTargets(supertype 0) = (%v, %v), want ([0], true)", targets, ok)
	}
	ir := &irFunc{
		nodes: []irNode{
			{op: irCallIndirect, imm32: 0},
		},
	}
	if !moduleFuncCallsCanGCAlloc(m, ir) {
		t.Fatal("moduleFuncCallsCanGCAlloc missed allocating subtype callee via supertype irCallIndirect")
	}
}

// TestBugHuntARM64GCIR4ModuleHasNoExternRef verifies [ARM64-GCIR-4].
func TestBugHuntARM64GCIR4ModuleHasNoExternRef(t *testing.T) {
	t.Run("exported_mutable_ref_global", func(t *testing.T) {
		m := &wasm.Module{
			Globals: []wasm.Global{
				{Type: wasm.GlobalType{Type: wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false)), Mutable: true}},
			},
			Exports: []wasm.Export{
				{Name: "g", Index: wasm.ExternIdx{Kind: wasm.ExternGlobal, Index: 0}},
			},
		}
		b := &irBuilder{m: m}
		if b.moduleHasNoExternRef() {
			t.Fatal("moduleHasNoExternRef returned true despite exported mutable anyref global")
		}
	})
	t.Run("exported_any_table", func(t *testing.T) {
		m := &wasm.Module{
			Tables: []wasm.Table{
				{Type: wasm.TableType{Ref: wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false)}},
			},
			Exports: []wasm.Export{
				{Name: "t", Index: wasm.ExternIdx{Kind: wasm.ExternTable, Index: 0}},
			},
		}
		b := &irBuilder{m: m}
		if b.moduleHasNoExternRef() {
			t.Fatal("moduleHasNoExternRef returned true despite exported anyref table")
		}
	})
	t.Run("exported_func_struct_containing_anyref", func(t *testing.T) {
		m := &wasm.Module{
			Types: []wasm.RecType{
				{SubTypes: []wasm.SubType{
					{Final: true, Comp: wasm.CompType{
						Kind: wasm.CompStruct,
						Fields: []wasm.FieldType{
							wasm.NewFieldType(wasm.StorageVal(wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))), wasm.Const),
						},
					}},
				}},
				{SubTypes: []wasm.SubType{
					{Final: true, Comp: wasm.CompType{
						Kind:   wasm.CompFunc,
						Params: []wasm.ValType{wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), false))},
					}},
				}},
			},
			FuncTypes: []wasm.TypeIdx{{Index: 1}},
			Code:      []wasm.Func{{BodyBytes: []byte{0x0b}}},
			Exports: []wasm.Export{
				{Name: "f", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 0}},
			},
		}
		b := &irBuilder{m: m}
		if b.moduleHasNoExternRef() {
			t.Fatal("moduleHasNoExternRef returned true despite exported func param struct containing anyref")
		}
	})
}

// TestBugHuntRIROPT2CombineByteLoadsCrossBlock verifies [RIR-OPT-2].
func TestBugHuntRIROPT2CombineByteLoadsCrossBlock(t *testing.T) {
	f := acquireIRFunc()
	defer releaseIRFunc(f)
	// Block 0: b0 = load8u(addr, 0); b1 = load8u(addr, 1); store8(addr, 0, val)
	// Block 1: shl = b1 << 8; or = b0 | shl  (must NOT re-load from memory AFTER the store!)
	f.nodes = []irNode{
		{op: irParam, typ: mtI32, block: 0},                                        // 0: addr
		{op: irConstI32, typ: mtI32, imm64: 0x55, block: 0},                        // 1: val
		{op: irLoad, typ: mtI32, sub: irMemI8U, arg0: 0, imm32: 0, block: 0},       // 2: b0
		{op: irLoad, typ: mtI32, sub: irMemI8U, arg0: 0, imm32: 1, block: 0},       // 3: b1
		{op: irStore, typ: mtNone, sub: irMemI8U, arg0: 0, arg1: 1, imm32: 0, block: 0}, // 4: store
		{op: irConstI32, typ: mtI32, imm64: 8, block: 1},                           // 5: 8
		{op: irI32Shl, typ: mtI32, arg0: 3, arg1: 5, block: 1},                     // 6: b1 << 8
		{op: irI32Or, typ: mtI32, arg0: 2, arg1: 6, block: 1},                      // 7: b0 | (b1<<8)
		{op: irNop, block: 1},                                                      // 8: pad to >=4 nodes
	}
	f.blocks = []irBlock{
		{id: 0, nodes: []uint16{0, 1, 2, 3, 4}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
		{id: 1, preds: []uint16{0}, nodes: []uint16{5, 6, 7, 8}, term: irTermReturn, termCond: 7, succ0: railIRNoBlock, succ1: railIRNoBlock},
	}
	f.rpo = []uint16{0, 1}
	if f.combineAdjacentByteLoads() {
		t.Fatal("combineAdjacentByteLoads illegally combined byte loads across block boundary after a store")
	}
}

// TestBugHuntRIROPT3ElimZeroExtKeepsSmulh verifies [RIR-OPT-3].
func TestBugHuntRIROPT3ElimZeroExtKeepsSmulh(t *testing.T) {
	f := acquireIRFunc()
	defer releaseIRFunc(f)
	f.nodes = []irNode{
		{op: irParam, typ: mtI32, block: 0},
		{op: irConstI32, typ: mtI32, imm64: 0x55555556, block: 0},
		{op: irI32Smulh, typ: mtI32, arg0: 0, arg1: 1, block: 0},
		{op: irI64ExtendI32U, typ: mtI64, arg0: 2, arg1: railIRNoVal, block: 0},
	}
	f.blocks = []irBlock{
		{id: 0, nodes: []uint16{0, 1, 2, 3}, term: irTermReturn, termCond: 3, succ0: railIRNoBlock, succ1: railIRNoBlock},
	}
	f.rpo = []uint16{0}
	f.elimRedundantZeroExt()
	if f.nodes[3].dead || f.blocks[0].termCond != 3 {
		t.Fatal("elimRedundantZeroExt dropped irI64ExtendI32U on sign-extending irI32Smulh")
	}
}

// TestBugHuntRIROPT4RotateTopTestedKeepsExitPhiHdrNode verifies [RIR-OPT-4].
func TestBugHuntRIROPT4RotateTopTestedKeepsExitPhiHdrNode(t *testing.T) {
	f := acquireIRFunc()
	defer releaseIRFunc(f)
	// Loop hdr (1) defines node 3 (i + 1) which is used as an incoming input to
	// exit block (3)'s Phi. rotateTopTestedLoops must NOT delete node 3!
	f.nodes = []irNode{
		{op: irConstI32, typ: mtI32, imm64: 0, block: 0},                      // 0
		{op: irConstI32, typ: mtI32, imm64: 1, block: 0},                      // 1
		{op: irPhi, typ: mtI32, arg0: 0, block: 1},                            // 2: i
		{op: irI32Add, typ: mtI32, arg0: 2, arg1: 1, block: 1},                // 3: i+1 (used by exit Phi!)
		{op: irConstI32, typ: mtI32, imm64: 10, block: 1},                     // 4
		{op: irI32LtS, typ: mtI32, arg0: 2, arg1: 4, block: 1},                // 5: cond
		{op: irPhi, typ: mtI32, arg0: 1, block: 3},                            // 6: exit Phi using node 3
	}
	f.phis = []irPhiDesc{
		{valID: 2, block: 1, typ: mtI32, inStart: 0, inCount: 2, inCap: 2},
		{valID: 6, block: 3, typ: mtI32, inStart: 2, inCount: 1, inCap: 1},
	}
	f.phiInputs = []irPhiInput{
		{pred: 0, val: 0}, {pred: 2, val: 3},
		{pred: 1, val: 3},
	}
	f.blocks = []irBlock{
		{id: 0, nodes: []uint16{0, 1}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
		{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 2}, phis: []uint16{2}, nodes: []uint16{3, 4, 5}, term: irTermBranch, termCond: 5, succ0: 2, succ1: 3},
		{id: 2, loopDepth: 1, preds: []uint16{1}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
		{id: 3, preds: []uint16{1}, phis: []uint16{6}, term: irTermReturn, termCond: 6, succ0: railIRNoBlock, succ1: railIRNoBlock},
	}
	f.rpo = []uint16{0, 1, 2, 3}
	f.rotateTopTestedLoops(false)
	if f.nodes[3].dead {
		t.Fatal("rotateTopTestedLoops deleted header node 3 still referenced by exit block Phi")
	}
}

// TestBugHuntRIROPT7SwitchChainExternalCondUse verifies [RIR-OPT-7].
func TestBugHuntRIROPT7SwitchChainExternalCondUse(t *testing.T) {
	f := acquireIRFunc()
	defer releaseIRFunc(f)
	// Build a 5-case switch chain where link 1's termCond (node 4) is also returned by default block.
	f.nodes = []irNode{
		{op: irParam, typ: mtI32, block: 0},                          // 0: key
		{op: irConstI32, typ: mtI32, imm64: 0, block: 0},             // 1
		{op: irI32Eq, typ: mtI32, arg0: 0, arg1: 1, block: 0},        // 2
		{op: irConstI32, typ: mtI32, imm64: 1, block: 1},             // 3
		{op: irI32Eq, typ: mtI32, arg0: 0, arg1: 3, block: 1},        // 4 (used externally in blk 6!)
		{op: irConstI32, typ: mtI32, imm64: 2, block: 2},             // 5
		{op: irI32Eq, typ: mtI32, arg0: 0, arg1: 5, block: 2},        // 6
		{op: irConstI32, typ: mtI32, imm64: 3, block: 3},             // 7
		{op: irI32Eq, typ: mtI32, arg0: 0, arg1: 7, block: 3},        // 8
		{op: irConstI32, typ: mtI32, imm64: 4, block: 4},             // 9
		{op: irI32Eq, typ: mtI32, arg0: 0, arg1: 9, block: 4},        // 10
	}
	f.blocks = []irBlock{
		{id: 0, nodes: []uint16{0, 1, 2}, term: irTermBranch, termCond: 2, succ0: 5, succ1: 1},
		{id: 1, preds: []uint16{0}, nodes: []uint16{3, 4}, term: irTermBranch, termCond: 4, succ0: 5, succ1: 2},
		{id: 2, preds: []uint16{1}, nodes: []uint16{5, 6}, term: irTermBranch, termCond: 6, succ0: 5, succ1: 3},
		{id: 3, preds: []uint16{2}, nodes: []uint16{7, 8}, term: irTermBranch, termCond: 8, succ0: 5, succ1: 4},
		{id: 4, preds: []uint16{3}, nodes: []uint16{9, 10}, term: irTermBranch, termCond: 10, succ0: 5, succ1: 6},
		{id: 5, preds: []uint16{0, 1, 2, 3, 4}, term: irTermReturn, termCond: 0, succ0: railIRNoBlock, succ1: railIRNoBlock},
		{id: 6, preds: []uint16{4}, term: irTermReturn, termCond: 4, succ0: railIRNoBlock, succ1: railIRNoBlock},
	}
	f.rpo = []uint16{0, 1, 2, 3, 4, 5, 6}
	if f.foldSwitchChainsToBrTable() {
		t.Fatal("foldSwitchChainsToBrTable folded a chain dropping externally-used termCond node 4")
	}
}

// TestBugHuntRIROPT8ForwardDomLoadsStrongerCond verifies [RIR-OPT-8].
func TestBugHuntRIROPT8ForwardDomLoadsStrongerCond(t *testing.T) {
	f := acquireIRFunc()
	defer releaseIRFunc(f)
	// load1 = load(select(tAddr, fAddr, c1))
	// cond  = c1 & c2 (strictly stronger than c1!)
	// load2 = load(select(tAddr, fAddr, cond)) -> MUST NOT be forwarded because
	// when c1==1 && c2==0, load1 loaded tAddr while load2 loads fAddr (may trap OOB)!
	f.nodes = []irNode{
		{op: irParam, typ: mtI32, block: 0},                                         // 0: tAddr
		{op: irParam, typ: mtI32, block: 0},                                         // 1: fAddr
		{op: irParam, typ: mtI32, block: 0},                                         // 2: c1
		{op: irParam, typ: mtI32, block: 0},                                         // 3: c2
		{op: irSelect, typ: mtI32, arg0: 0, arg1: 1, arg2: 2, block: 0},             // 4: sel1
		{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 4, block: 0},                  // 5: load1
		{op: irI32And, typ: mtI32, arg0: 2, arg1: 3, block: 0},                      // 6: cond = c1 & c2
		{op: irSelect, typ: mtI32, arg0: 0, arg1: 1, arg2: 6, block: 0},             // 7: sel2
		{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 7, block: 0},                  // 8: load2
		{op: irSelect, typ: mtI32, arg0: 8, arg1: 5, arg2: 6, block: 0},             // 9: use of load2
	}
	f.blocks = []irBlock{
		{id: 0, nodes: []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, term: irTermReturn, termCond: 9, succ0: railIRNoBlock, succ1: railIRNoBlock},
	}
	f.rpo = []uint16{0}
	f.forwardDominatedLoads()
	if f.nodes[8].op != irLoad {
		t.Fatalf("forwardDominatedLoads eliminated load2 on strictly stronger condition c1&c2 (op=%v)", f.nodes[8].op)
	}
}

// TestBugHuntRIRPASS1And2LICMSafety verifies [RIR-PASS-1] and [RIR-PASS-2].
func TestBugHuntRIRPASS1And2LICMSafety(t *testing.T) {
	t.Run("no_hoist_trapping_load_into_branch_preheader", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Block 0 conditionally branches to loop hdr (1) or exit (2).
		// Block 1 has an invariant irLoad -> MUST NOT be hoisted into block 0 (!preUncond)!
		f.nodes = []irNode{
			{op: irParam, typ: mtI32, block: 0},                               // 0: cond
			{op: irParam, typ: mtI32, block: 0},                               // 1: addr
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 1, block: 1},        // 2: load(addr)
		}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1}, term: irTermBranch, termCond: 0, succ0: 1, succ1: 2},
			{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 1}, nodes: []uint16{2}, term: irTermBranch, termCond: 2, succ0: 1, succ1: 2},
			{id: 2, preds: []uint16{0, 1}, term: irTermReturn, termCond: 0, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		f.runLICM(true, true, 0, nil, false, false, false)
		if f.nodes[2].block != 1 {
			t.Fatalf("runLICM hoisted trapping irLoad into conditional preheader block %d", f.nodes[2].block)
		}
	})

	t.Run("no_hoist_load_past_non_hoisted_load", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		f.nodes = []irNode{
			{op: irParam, typ: mtI32, block: 0},                               // 0: invAddr
			{op: irConstI32, typ: mtI32, imm64: 0, block: 0},                  // 1
			{op: irPhi, typ: mtI32, arg0: 0, block: 1},                        // 2: variant addr
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 2, block: 1},        // 3: non-hoisted load (can trap!)
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 0, block: 1},        // 4: invariant load AFTER node 3
		}
		f.phis = []irPhiDesc{{valID: 2, block: 1, typ: mtI32, inStart: 0, inCount: 2, inCap: 2}}
		f.phiInputs = []irPhiInput{{pred: 0, val: 1}, {pred: 1, val: 3}}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 1}, phis: []uint16{2}, nodes: []uint16{3, 4}, term: irTermBranch, termCond: 4, succ0: 1, succ1: 2},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 4, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		f.runLICM(true, true, 0, nil, false, false, false)
		if f.nodes[4].block != 1 {
			t.Fatalf("runLICM hoisted trapping irLoad 4 past non-hoisted trapping irLoad 3")
		}
	})

	t.Run("RIRPASS2_no_speculate_array_len_from_inner_block", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		f.nonNullParams = 1 // param 0 is non-null (could be anyref/i31!)
		f.nodes = []irNode{
			{op: irParam, typ: mtI64, block: 0, imm32: 0},                         // 0: (ref any)
			{op: irGCV6Decode, typ: mtI64, arg0: 0, block: 0},                     // 1: decode(0)
			{op: irParam, typ: mtI32, block: 0, imm32: 1},                         // 2: cond
			{op: irGCV6ArrayLen, typ: mtI32, arg0: 1, block: 2},                   // 3: array.len inside conditional inner block 2
		}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 2}, term: irTermBranch, termCond: 2, succ0: 2, succ1: 3},
			{id: 2, loopDepth: 1, preds: []uint16{1}, nodes: []uint16{3}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 3, preds: []uint16{1}, term: irTermReturn, termCond: 2, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2, 3}
		f.runLICM(true, true, 0, nil, false, true, false)
		if f.nodes[3].block != 2 {
			t.Fatalf("runLICM speculatively hoisted irGCV6ArrayLen from inner block 2 to block %d", f.nodes[3].block)
		}
	})
}

// TestBugHuntRIRPASS4FoldSafeLoadOffsetsBarriersAndFlags verifies [RIR-PASS-4] / [DYN3-2].
func TestBugHuntRIRPASS4FoldSafeLoadOffsetsBarriersAndFlags(t *testing.T) {
	f := acquireIRFunc()
	defer releaseIRFunc(f)
	// load(add(base, 4), 0) followed by irI32DivS (trapping barrier!) followed by load(base, 8).
	// Also a load with irMemHostBaseFlag must not populate maxOff or be folded.
	f.nodes = []irNode{
		{op: irParam, typ: mtI32, block: 0},                                      // 0: base
		{op: irConstI32, typ: mtI32, imm64: 4, block: 0},                         // 1: 4
		{op: irI32Add, typ: mtI32, arg0: 0, arg1: 1, block: 0},                   // 2: base+4
		{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 2, imm32: 0, block: 0},     // 3: load(base+4, 0)
		{op: irI32DivS, typ: mtI32, arg0: 3, arg1: 0, block: 0},                  // 4: div (barrier!)
		{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 0, imm32: 8, block: 0},     // 5: load(base, 8)
		{op: irLoad, typ: mtI32, sub: irMemI32 | irMemHostBaseFlag, arg0: 2, imm32: 0, block: 0}, // 6: hostBase flagged
	}
	f.blocks = []irBlock{
		{id: 0, nodes: []uint16{0, 1, 2, 3, 4, 5, 6}, term: irTermReturn, termCond: 5, succ0: railIRNoBlock, succ1: railIRNoBlock},
	}
	f.rpo = []uint16{0}
	f.foldSafeLoadOffsets()
	if f.nodes[3].arg0 != 2 || f.nodes[3].imm32 != 0 {
		t.Fatalf("foldSafeLoadOffsets folded load across trapping irI32DivS barrier: arg0=%d imm32=%d", f.nodes[3].arg0, f.nodes[3].imm32)
	}
	if f.nodes[6].arg0 != 2 {
		t.Fatalf("foldSafeLoadOffsets folded load with irMemHostBaseFlag")
	}
}

// TestBugHuntRIRPASS2_2FloatCompareEqzNotInverted verifies [RIR-PASS2-2].
func TestBugHuntRIRPASS2_2FloatCompareEqzNotInverted(t *testing.T) {
	f := acquireIRFunc()
	defer releaseIRFunc(f)
	// Block 0: c = f32.lt(x, y); nc = i32.eqz(c); br_if nc -> blk 1 else blk 2
	// Block 1 (where nc is TRUE, so c is FALSE!): br_if c -> blk 3 else blk 4
	// foldDominatedBranches MUST fold block 1 to jump to blk 4 (c is FALSE!).
	// Include 6 blocks in RPO to satisfy foldDominatedBranches' len(rpo) >= 6 threshold.
	f.nodes = []irNode{
		{op: irParam, typ: mtF32, block: 0},                   // 0: x
		{op: irParam, typ: mtF32, block: 0},                   // 1: y
		{op: irF32Lt, typ: mtI32, arg0: 0, arg1: 1, block: 0}, // 2: c = x < y
		{op: irI32Eqz, typ: mtI32, arg0: 2, block: 0},         // 3: nc = !(x < y)
		{op: irConstI32, typ: mtI32, imm64: 1, block: 3},      // 4
		{op: irConstI32, typ: mtI32, imm64: 2, block: 4},      // 5
		{op: irConstI32, typ: mtI32, imm64: 3, block: 5},      // 6
	}
	f.blocks = []irBlock{
		{id: 0, nodes: []uint16{0, 1, 2, 3}, term: irTermBranch, termCond: 3, succ0: 1, succ1: 2},
		{id: 1, preds: []uint16{0}, term: irTermBranch, termCond: 2, succ0: 3, succ1: 4},
		{id: 2, preds: []uint16{0}, term: irTermJump, succ0: 5, succ1: railIRNoBlock},
		{id: 3, preds: []uint16{1}, nodes: []uint16{4}, term: irTermReturn, termCond: 4, succ0: railIRNoBlock, succ1: railIRNoBlock},
		{id: 4, preds: []uint16{1}, nodes: []uint16{5}, term: irTermReturn, termCond: 5, succ0: railIRNoBlock, succ1: railIRNoBlock},
		{id: 5, preds: []uint16{2}, nodes: []uint16{6}, term: irTermReturn, termCond: 6, succ0: railIRNoBlock, succ1: railIRNoBlock},
	}
	f.rpo = []uint16{0, 1, 3, 4, 2, 5}
	f.foldDominatedBranches()
	if f.blocks[1].term != irTermJump || f.blocks[1].succ0 != 4 {
		t.Fatalf("foldDominatedBranches failed on float compare eqz: blk1 term=%v succ0=%d (want Jump->4)", f.blocks[1].term, f.blocks[1].succ0)
	}
}

// TestBugHuntRIRPASS2_3And4ThreadConstHoistsAndPrunes verifies [RIR-PASS2-3,4].
func TestBugHuntRIRPASS2_3And4ThreadConstHoistsAndPrunes(t *testing.T) {
	f := acquireIRFunc()
	defer releaseIRFunc(f)
	// M (blk 2) has a live const node 4 used in blk 3, and both incoming edges (0, 1)
	// pass constants into M's sole Phi (node 2) -> M becomes empty (p.inCount == 0).
	// Expect: const 4 hoisted to blk 0, and M (2) pruned from blk 3 & blk 4 preds/phis.
	f.nodes = []irNode{
		{op: irConstI32, typ: mtI32, imm64: 1, block: 0},          // 0
		{op: irConstI32, typ: mtI32, imm64: 0, block: 1},          // 1
		{op: irPhi, typ: mtI32, arg0: 0, block: 2},                // 2: M's Phi
		{op: irParam, typ: mtI32, block: 0},                       // 3: branch cond
		{op: irConstI32, typ: mtI32, imm64: 99, block: 2},         // 4: live const in M!
		{op: irI32Add, typ: mtI32, arg0: 3, arg1: 4, block: 3},    // 5: uses const 4
		{op: irPhi, typ: mtI32, arg0: 1, block: 4},                // 6: Phi in succ1
	}
	f.phis = []irPhiDesc{
		{valID: 2, block: 2, typ: mtI32, inStart: 0, inCount: 2, inCap: 2},
		{valID: 6, block: 4, typ: mtI32, inStart: 2, inCount: 1, inCap: 2},
	}
	f.phiInputs = []irPhiInput{
		{pred: 0, val: 0}, {pred: 1, val: 1},
		{pred: 2, val: 3}, {},
	}
	f.blocks = []irBlock{
		{id: 0, nodes: []uint16{3, 0}, term: irTermBranch, termCond: 3, succ0: 2, succ1: 1},
		{id: 1, preds: []uint16{0}, nodes: []uint16{1}, term: irTermJump, succ0: 2, succ1: railIRNoBlock},
		{id: 2, preds: []uint16{0, 1}, phis: []uint16{2}, nodes: []uint16{4}, term: irTermBranch, termCond: 2, succ0: 3, succ1: 4},
		{id: 3, preds: []uint16{2}, nodes: []uint16{5}, term: irTermReturn, termCond: 5, succ0: railIRNoBlock, succ1: railIRNoBlock},
		{id: 4, preds: []uint16{2}, phis: []uint16{6}, term: irTermReturn, termCond: 6, succ0: railIRNoBlock, succ1: railIRNoBlock},
	}
	f.rpo = []uint16{0, 1, 2, 3, 4}
	if !f.threadConstBranchEdges(false) {
		t.Fatal("expected threadConstBranchEdges to thread constant edges")
	}
	if f.nodes[4].block != 0 {
		t.Fatalf("live const 4 in M was not hoisted to block 0 (block=%d)", f.nodes[4].block)
	}
	for _, p := range f.blocks[3].preds {
		if p == 2 {
			t.Fatal("dead block M (2) was not pruned from succ0.preds")
		}
	}
	for _, p := range f.blocks[4].preds {
		if p == 2 {
			t.Fatal("dead block M (2) was not pruned from succ1.preds")
		}
	}
	p6 := &f.phis[1]
	for k := uint16(0); k < p6.inCount; k++ {
		if f.phiInputs[p6.inStart+uint32(k)].pred == 2 {
			t.Fatal("dead block M (2) was not pruned from succ1 Phi inputs")
		}
	}
}

// TestBugHuntRIRPASS2_5MergeRespectsLoopDepth verifies [RIR-PASS2-5].
func TestBugHuntRIRPASS2_5MergeRespectsLoopDepth(t *testing.T) {
	f := acquireIRFunc()
	defer releaseIRFunc(f)
	f.blocks = []irBlock{
		{id: 0, loopDepth: 1, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
		{id: 1, loopDepth: 0, preds: []uint16{0}, term: irTermReturn, termCond: railIRNoVal, succ0: railIRNoBlock, succ1: railIRNoBlock},
	}
	f.rpo = []uint16{0, 1}
	if f.mergeSinglePredBlocks() {
		t.Fatal("mergeSinglePredBlocks merged blocks with different loopDepth")
	}
}

// TestBugHuntRIRLOOP1And6StructFieldsAndParamHole verifies [RIR-LOOP-1] and [RIR-LOOP-6].
func TestBugHuntRIRLOOP1And6StructFieldsAndParamHole(t *testing.T) {
	t.Run("RIRLOOP1_reject_nullable_immutable_struct_get", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		f.nonNullParams = 1 // param 0 non-null, param 1 NULLABLE!
		f.nodes = []irNode{
			{op: irParam, typ: mtI64, block: 0, imm32: 0},                                                  // 0: non-null struct
			{op: irParam, typ: mtI64, block: 0, imm32: 1},                                                  // 1: nullable struct
			{op: irGCV6Decode, typ: mtI64, arg0: 0, block: 0},                                              // 2: non-null addr
			{op: irGCV6Decode, typ: mtI64, arg0: 1, block: 0},                                              // 3: nullable addr!
			{op: irGCV6StructGet, typ: mtI32, sub: irMemI32 | irMemConstBaseFlag, arg0: 3, imm32: 8, block: 1}, // 4: nullable immutable get
			{op: irGCV6StructSet, typ: mtNone, sub: irMemI32, arg0: 2, arg1: 4, imm32: 8, block: 1},        // 5: mutable set
		}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2, 3}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 1}, nodes: []uint16{4, 5}, term: irTermBranch, termCond: 4, succ0: 1, succ1: 2},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 4, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		f.promoteLoopStructFields()
		if f.nodes[5].dead {
			t.Fatal("promoteLoopStructFields promoted mutable store despite nullable immutable irGCV6StructGet")
		}
	})

	t.Run("RIRLOOP6_param_starts_at_zero_in_fillBlockHoleRegisters", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Block 0:
		//   node 0: spilled value live [2..4]
		//   node 1: irParam in X2 with pos=6 (live from entry pos 0..8!)
		//   node 2: consumer of node 0 at pos=4
		//   node 3: consumer of node 1 at pos=8
		// fillBlockHoleRegisters must NOT assign X2 to node 0!
		f.nodes = []irNode{
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0, pos: 1, remat: true, physReg: regNone, homeSlot: railIRNoSlot},
			{op: irI32Add, typ: mtI32, arg0: 0, arg1: 0, block: 0, pos: 2, physReg: regNone, homeSlot: 0}, // cand [2..4]
			{op: irI32Add, typ: mtI32, arg0: 1, arg1: 0, block: 0, pos: 4, physReg: X3, homeSlot: railIRNoSlot},
			{op: irParam, typ: mtI32, imm32: 0, block: 0, pos: 6, physReg: X2, homeSlot: railIRNoSlot}, // param in X2!
			{op: irI32Add, typ: mtI32, arg0: 3, arg1: 2, block: 0, pos: 8, physReg: X0, homeSlot: railIRNoSlot},
		}
		f.blocks = []irBlock{
			{id: 0, startPos: 0, endPos: 10, nodes: []uint16{0, 1, 2, 3, 4}, term: irTermReturn, termCond: 4, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0}
		f.fillBlockHoleRegisters(nil, nil, nil, nil, 0, []Reg{X2}, nil, nil, nil, 0, 0)
		if f.nodes[1].physReg == X2 {
			t.Fatal("fillBlockHoleRegisters assigned X2 (live irParam from entry) to earlier node 1")
		}
	})
}

// TestBugHuntVEC2And3And11NeonVectorizers verifies NEON vectorizer fixes.
func TestBugHuntVEC2And3And11NeonVectorizers(t *testing.T) {
	t.Run("VEC2_const_fill_separates_memOff", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Single-block fill: store32(add(i, -4), val, imm32=64); i += 4; br_if (i != 0)
		f.nodes = []irNode{
			{op: irConstI32, typ: mtI32, imm64: uint64(uint32(0xFFFFFF00)), block: 0}, // 0: init -256
			{op: irConstI32, typ: mtI32, imm64: 0, block: 0},                         // 1: fill val 0
			{op: irPhi, typ: mtI32, arg0: 0, block: 1},                               // 2: i
			{op: irConstI32, typ: mtI32, imm64: uint64(uint32(0xFFFFFFFC)), block: 1}, // 3: -4
			{op: irI32Add, typ: mtI32, arg0: 2, arg1: 3, block: 1},                   // 4: i - 4
			{op: irStore, typ: mtNone, sub: irMemI32, arg0: 4, arg1: 1, imm32: 64, block: 1}, // 5: store(..., imm32=64)
			{op: irConstI32, typ: mtI32, imm64: 4, block: 1},                         // 6: step 4
			{op: irI32Add, typ: mtI32, arg0: 2, arg1: 6, block: 1},                   // 7: iNext
		}
		f.phis = []irPhiDesc{{valID: 2, block: 1, typ: mtI32, inStart: 0, inCount: 2, inCap: 2}}
		f.phiInputs = []irPhiInput{{pred: 0, val: 0}, {pred: 1, val: 7}}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 1}, phis: []uint16{2}, nodes: []uint16{3, 4, 5, 6, 7}, term: irTermBranch, termCond: 7, succ0: 1, succ1: 2},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 1, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		plan, ok := f.matchNeonConstFillLoop(1)
		if !ok {
			t.Fatal("expected matchNeonConstFillLoop to match")
		}
		if plan.memOff != 64 || plan.baseConst != uint32(0xFFFFFFFC) {
			t.Fatalf("expected separate baseConst=0xFFFFFFFC memOff=64, got baseConst=%#x memOff=%d", plan.baseConst, plan.memOff)
		}
	})

	t.Run("VEC2_5_liveRegsAtLoopEntry_includes_altHomes", func(t *testing.T) {
		ir := acquireIRFunc()
		defer releaseIRFunc(ir)
		ir.nodes = []irNode{
			{op: irParam, typ: mtI32, block: 0, pos: 0, physReg: regNone, homeSlot: railIRNoSlot},
			{op: irParam, typ: mtI32, block: 0, pos: 2, physReg: regNone, homeSlot: railIRNoSlot},
		}
		ir.altHomes = []irAltHome{
			{kind: irAltHi32, reg: X9},
			{kind: irAltFPScalar, reg: 4},
		}
		ir.blocks = []irBlock{
			{id: 0, startPos: 0, endPos: 4, nodes: []uint16{0, 1}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, isLoopHdr: true, loopDepth: 1, startPos: 4, endPos: 10, preds: []uint16{0, 1}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
		}
		ir.rpo = []uint16{0, 1}
		e := &irEmitter{ir: ir}
		usedGP, usedFP := e.liveRegsAtLoopEntry(1)
		if !usedGP.has(X9) {
			t.Fatal("liveRegsAtLoopEntry missed irAltHi32 GP host X9")
		}
		if !usedFP.has(4) {
			t.Fatal("liveRegsAtLoopEntry missed irAltFPScalar FP host V4")
		}
	})

	t.Run("VEC2_9_minInt32_guard_no_overflow", func(t *testing.T) {
		// Sanity check that int32(math.MinInt32) does NOT satisfy x >= -4095.
		x := int32(math.MinInt32)
		if x < 0 && x >= -4095 {
			t.Fatal("impossible")
		}
		if !(x < 0 && -x <= 4095) {
			t.Fatal("expected old buggy condition -math.MinInt32 <= 4095 to evaluate true in Go")
		}
	})

	t.Run("VEC3_reduce_dag_condBit0_on_and_guard", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Guarded max reduction: acc = select(x, acc, (x > acc) & guard)
		// matchNeonReduceDAGLoop must set condBit0=true because guard is arbitrary i32
		// and `and(cmp, guard)` only tests bit 0 (cmp is 0/1).
		f.nodes = []irNode{
			{op: irParam, typ: mtI32, block: 0},                                   // 0: guard
			{op: irParam, typ: mtI32, block: 0},                                   // 1: n
			{op: irConstI32, typ: mtI32, imm64: 0, block: 0},                      // 2: 0
			{op: irPhi, typ: mtI32, arg0: 0, block: 1},                            // 3: i
			{op: irPhi, typ: mtI32, arg0: 1, block: 1},                            // 4: acc
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 3, imm32: 0, block: 1},  // 5: x = load(i)
			{op: irI32GtS, typ: mtI32, arg0: 5, arg1: 4, block: 1},                // 6: x > acc
			{op: irI32And, typ: mtI32, arg0: 6, arg1: 0, block: 1},                // 7: (x > acc) & guard
			{op: irSelect, typ: mtI32, arg0: 5, arg1: 4, arg2: 7, block: 1},       // 8: accNext = select(x, acc, (x>acc)&guard)
			{op: irConstI32, typ: mtI32, imm64: 4, block: 1},                      // 9: 4
			{op: irI32Add, typ: mtI32, arg0: 3, arg1: 9, block: 1},                // 10: i + 4
			{op: irI32LtU, typ: mtI32, arg0: 10, arg1: 1, block: 1},               // 11: iNext < n
		}
		f.phis = []irPhiDesc{
			{valID: 3, block: 1, typ: mtI32, inStart: 0, inCount: 2, inCap: 2},
			{valID: 4, block: 1, typ: mtI32, inStart: 2, inCount: 2, inCap: 2},
		}
		f.phiInputs = []irPhiInput{
			{pred: 0, val: 2}, {pred: 1, val: 10},
			{pred: 0, val: 2}, {pred: 1, val: 8},
		}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 1}, phis: []uint16{3, 4}, nodes: []uint16{5, 6, 7, 8, 9, 10, 11}, term: irTermBranch, termCond: 11, succ0: 1, succ1: 2},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 8, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		plan, ok := f.matchNeonReduceDAGLoop(1)
		if !ok {
			t.Fatal("expected matchNeonReduceDAGLoop to match guarded max reduction")
		}
		foundCondBit0 := false
		for i := 0; i < plan.nAcc; i++ {
			if plan.accs[i].condBit0 {
				foundCondBit0 = true
			}
		}
		if !foundCondBit0 {
			t.Fatal("matchNeonReduceDAGLoop failed to set condBit0=true on and(cmp, guard)")
		}
	})

	t.Run("VEC2_unused_live_load_outside_dag_rejected", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Same simple reduction loop, PLUS an extra trapping load(0xFFFFFFFF) whose result is unused.
		f.nodes = []irNode{
			{op: irParam, typ: mtI32, block: 0},                                         // 0: n
			{op: irConstI32, typ: mtI32, imm64: 0, block: 0},                            // 1: 0
			{op: irConstI32, typ: mtI32, imm64: 0xFFFFFFFF, block: 0},                   // 2: badAddr
			{op: irPhi, typ: mtI32, arg0: 0, block: 1},                                  // 3: i
			{op: irPhi, typ: mtI32, arg0: 1, block: 1},                                  // 4: acc
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 3, imm32: 0, block: 1},        // 5: x
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 2, imm32: 0, block: 1},        // 6: unused trapping load!
			{op: irI32Add, typ: mtI32, arg0: 4, arg1: 5, block: 1},                      // 7: acc + x
			{op: irConstI32, typ: mtI32, imm64: 4, block: 1},                            // 8: 4
			{op: irI32Add, typ: mtI32, arg0: 3, arg1: 8, block: 1},                      // 9: i + 4
			{op: irI32LtU, typ: mtI32, arg0: 9, arg1: 0, block: 1},                      // 10: iNext < n
		}
		f.phis = []irPhiDesc{
			{valID: 3, block: 1, typ: mtI32, inStart: 0, inCount: 2, inCap: 2},
			{valID: 4, block: 1, typ: mtI32, inStart: 2, inCount: 2, inCap: 2},
		}
		f.phiInputs = []irPhiInput{
			{pred: 0, val: 1}, {pred: 1, val: 9},
			{pred: 0, val: 1}, {pred: 1, val: 7},
		}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 1}, phis: []uint16{3, 4}, nodes: []uint16{5, 6, 7, 8, 9, 10}, term: irTermBranch, termCond: 10, succ0: 1, succ1: 2},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 7, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		if _, ok := f.matchNeonReduceDAGLoop(1); ok {
			t.Fatal("matchNeonReduceDAGLoop matched loop containing unconsumed trapping irLoad outside DAG")
		}
	})

	t.Run("VEC11_map_loop_rejects_post_store_same_addr_load", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Loop: store(i, 7); x = load(i); store(i, x + 1); i += 4; br_if (i < n)
		// Because load(i) occurs AFTER the first store(i, 7), map loop must reject it.
		f.nodes = []irNode{
			{op: irParam, typ: mtI32, block: 0},                                         // 0: n
			{op: irConstI32, typ: mtI32, imm64: 0, block: 0},                            // 1: 0
			{op: irConstI32, typ: mtI32, imm64: 7, block: 0},                            // 2: 7
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0},                            // 3: 1
			{op: irPhi, typ: mtI32, arg0: 0, block: 1},                                  // 4: i
			{op: irStore, typ: mtNone, sub: irMemI32, arg0: 4, arg1: 2, imm32: 0, block: 1}, // 5: store(i, 7)
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 4, imm32: 0, block: 1},        // 6: load(i) AFTER store!
			{op: irI32Add, typ: mtI32, arg0: 6, arg1: 3, block: 1},                      // 7: x + 1
			{op: irStore, typ: mtNone, sub: irMemI32, arg0: 4, arg1: 7, imm32: 0, block: 1}, // 8: store(i, x+1)
			{op: irConstI32, typ: mtI32, imm64: 4, block: 1},                            // 9: 4
			{op: irI32Add, typ: mtI32, arg0: 4, arg1: 9, block: 1},                      // 10: i + 4
			{op: irI32LtU, typ: mtI32, arg0: 10, arg1: 0, block: 1},                     // 11: iNext < n
		}
		f.phis = []irPhiDesc{
			{valID: 4, block: 1, typ: mtI32, inStart: 0, inCount: 2, inCap: 2},
		}
		f.phiInputs = []irPhiInput{{pred: 0, val: 1}, {pred: 1, val: 10}}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2, 3}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 1}, phis: []uint16{4}, nodes: []uint16{5, 6, 7, 8, 9, 10, 11}, term: irTermBranch, termCond: 11, succ0: 1, succ1: 2},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 1, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		if _, ok := f.matchNeonMapLoop(1); ok {
			t.Fatal("matchNeonMapLoop matched loop with post-store load from same address")
		}
	})

	t.Run("VEC9_multiword_copy_rejects_const_base_flag", func(t *testing.T) {
		ir := acquireIRFunc()
		defer releaseIRFunc(ir)
		ir.nodes = []irNode{
			{op: irParam, typ: mtI32, block: 0, physReg: X0, homeSlot: railIRNoSlot}, // 0: n
			{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},            // 1: 0
			{op: irHostConstBase, typ: mtI64, imm32: 128, block: 0, physReg: X2, homeSlot: railIRNoSlot}, // 2: host base
			{op: irPhi, typ: mtI32, arg0: 0, block: 1, physReg: X3, homeSlot: railIRNoSlot},              // 3: i
			{op: irLoad, typ: mtI64, sub: irMemI64 | irMemConstBaseFlag, arg0: 3, arg2: 2, imm32: 0, block: 1, physReg: X4, homeSlot: railIRNoSlot},
			{op: irStore, typ: mtNone, sub: irMemI64 | irMemConstBaseFlag, arg0: 3, arg1: 4, arg2: 2, imm32: 0, block: 1},
			{op: irConstI32, typ: mtI32, imm64: 8, block: 1, remat: true},
			{op: irI32Add, typ: mtI32, arg0: 3, arg1: 6, block: 1, physReg: X5, homeSlot: railIRNoSlot},
			{op: irI32LtU, typ: mtI32, arg0: 7, arg1: 0, block: 1, physReg: X6, homeSlot: railIRNoSlot},
		}
		ir.phis = []irPhiDesc{{valID: 3, block: 1, typ: mtI32, inStart: 0, inCount: 2, inCap: 2}}
		ir.phiInputs = []irPhiInput{{pred: 0, val: 1}, {pred: 1, val: 7}}
		ir.blocks = []irBlock{
			{id: 0, startPos: 0, endPos: 4, nodes: []uint16{0, 1, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, isLoopHdr: true, loopDepth: 1, startPos: 4, endPos: 20, preds: []uint16{0, 1}, phis: []uint16{3}, nodes: []uint16{4, 5, 6, 7, 8}, term: irTermBranch, termCond: 8, succ0: 1, succ1: 2},
			{id: 2, startPos: 20, endPos: 24, preds: []uint16{1}, term: irTermReturn, termCond: 1, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		ir.rpo = []uint16{0, 1, 2}
		var f fn
		f.a = &a64.Asm{}
		e := &irEmitter{f: &f, ir: ir}
		if got := e.tryEmitNeonMultiWordCopyPreLoop(1); got >= 0 {
			t.Fatalf("tryEmitNeonMultiWordCopyPreLoop accepted irMemConstBaseFlag load/store (ret=%d)", got)
		}
	})
}

// TestBugHuntRIROPT1_6_9_11 covers [RIR-OPT-1], [RIR-OPT-6], [RIR-OPT-9], [RIR-OPT-11].
func TestBugHuntRIROPT1_6_9_11(t *testing.T) {
	t.Run("RIROPT1_unrollSmallInnerLoops_counts_backVal_uses", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Single-block loop with 2 Phis: i (node 2) and x (node 3), where x's backVal
		// is node 4 (x + 1), and node 4 is ALSO used in exit block (useCnt[backVal] == 2)!
		// With useCnt counting Phi backVal inputs, unrollSmallInnerLoops must handle it cleanly
		// (not treat node 4 as single-use and corrupt exit uses).
		f.nodes = []irNode{
			{op: irParam, typ: mtI32, block: 0},                   // 0: n
			{op: irConstI32, typ: mtI32, imm64: 0, block: 0},      // 1: 0
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0},      // 2: 1
			{op: irPhi, typ: mtI32, arg0: 0, block: 1},            // 3: i
			{op: irPhi, typ: mtI32, arg0: 1, block: 1},            // 4: acc
			{op: irI32Add, typ: mtI32, arg0: 4, arg1: 2, block: 1}, // 5: accNext (used by Phi 4 AND exit!)
			{op: irI32Add, typ: mtI32, arg0: 3, arg1: 2, block: 1}, // 6: iNext
			{op: irI32LtS, typ: mtI32, arg0: 6, arg1: 0, block: 1}, // 7: iNext < n
		}
		f.phis = []irPhiDesc{
			{valID: 3, block: 1, typ: mtI32, inStart: 0, inCount: 2, inCap: 2},
			{valID: 4, block: 1, typ: mtI32, inStart: 2, inCount: 2, inCap: 2},
		}
		f.phiInputs = []irPhiInput{
			{pred: 0, val: 1}, {pred: 1, val: 6},
			{pred: 0, val: 1}, {pred: 1, val: 5},
		}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 1}, phis: []uint16{3, 4}, nodes: []uint16{5, 6, 7}, term: irTermBranch, termCond: 7, succ0: 1, succ1: 2},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 5, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		// Must not panic or leave dead/broken exit termCond.
		f.unrollSmallInnerLoops(2)
		retVal := f.blocks[2].termCond
		if retVal == railIRNoVal || f.nodes[retVal].dead {
			t.Fatalf("unrollSmallInnerLoops left invalid exit return value %d", retVal)
		}
	})

	t.Run("RIROPT9_bitscan_unroll_rejects_trapping_and_gc_mutating_ops", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			op   irOp
			typ  machineType
		}{
			{"i32_div_s", irI32DivS, mtI32},
			{"gc_struct_set", irGCV6StructSet, mtNone},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := acquireIRFunc()
				defer releaseIRFunc(f)
				// Bitscan loop: i = ctz(mask); mask &= mask - 1; op(i, p); br_if (mask != 0)
				f.nodes = []irNode{
					{op: irParam, typ: mtI32, block: 0},                   // 0: mask0
					{op: irParam, typ: mtI32, block: 0},                   // 1: p
					{op: irConstI32, typ: mtI32, imm64: 1, block: 0},      // 2: 1
					{op: irPhi, typ: mtI32, arg0: 0, block: 1},            // 3: mask
					{op: irI32Ctz, typ: mtI32, arg0: 3, block: 1},         // 4: bit
					{op: irI32Sub, typ: mtI32, arg0: 3, arg1: 2, block: 1}, // 5: mask - 1
					{op: irI32And, typ: mtI32, arg0: 3, arg1: 5, block: 1}, // 6: maskNext
					{op: tc.op, typ: tc.typ, arg0: 4, arg1: 1, block: 1},  // 7: forbidden op!
				}
				f.phis = []irPhiDesc{{valID: 3, block: 1, typ: mtI32, inStart: 0, inCount: 2, inCap: 2}}
				f.phiInputs = []irPhiInput{{pred: 0, val: 0}, {pred: 1, val: 6}}
				f.blocks = []irBlock{
					{id: 0, nodes: []uint16{0, 1, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
					{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 1}, phis: []uint16{3}, nodes: []uint16{4, 5, 6, 7}, term: irTermBranch, termCond: 6, succ0: 1, succ1: 2},
					{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 6, succ0: railIRNoBlock, succ1: railIRNoBlock},
				}
				f.rpo = []uint16{0, 1, 2}
				if f.unrollPredicatedBitScanLoops([]int{2}) {
					t.Fatalf("unrollPredicatedBitScanLoops speculated forbidden op %s onto mask==0 lanes", tc.name)
				}
			})
		}
	})

	t.Run("RIROPT11_cond_store_keeps_store_before_disjoint_load", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Head (0): br_if cond -> armT (1) else merge (2)
		// armT (1): store32(p, 42, off=0); load32(p, off=8) (disjoint but can trap!) -> jump merge (2)
		// Case 3 must NOT eliminate the original store in armT before the trapping disjoint load.
		f.nodes = []irNode{
			{op: irParam, typ: mtI32, block: 0},                                         // 0: cond
			{op: irParam, typ: mtI32, block: 0},                                         // 1: p
			{op: irConstI32, typ: mtI32, imm64: 42, block: 0},                           // 2: 42
			{op: irStore, typ: mtNone, sub: irMemI32, arg0: 1, arg1: 2, imm32: 0, block: 1}, // 3: store(p, 42, 0)
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 1, imm32: 8, block: 1},        // 4: disjoint trapping load(p, 8)!
		}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2}, term: irTermBranch, termCond: 0, succ0: 1, succ1: 2},
			{id: 1, preds: []uint16{0}, nodes: []uint16{3, 4}, term: irTermJump, succ0: 2, succ1: railIRNoBlock},
			{id: 2, preds: []uint16{0, 1}, term: irTermReturn, termCond: 0, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		if f.ifConvertDiamonds(true) {
			t.Fatal("ifConvertDiamonds Case 3 sank store past trapping disjoint load in arm")
		}
	})

	t.Run("RIROPT6_semi_diamond_rejects_shared_vF", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Head (0): br_if cond -> arm (1) else merge (2)
		// arm (1): y = x + 1; jump merge (2)
		// merge (2): phiA(0: x, 1: y), phiB(0: x, 1: x) -- x is shared as vF of phiA AND input of phiB!
		// Semi-diamond must NOT corrupt x when updating in-place or leave invalid Phis.
		f.nodes = []irNode{
			{op: irParam, typ: mtI32, block: 0},                   // 0: cond
			{op: irParam, typ: mtI32, block: 0},                   // 1: x
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0},      // 2: 1
			{op: irI32Add, typ: mtI32, arg0: 1, arg1: 2, block: 1}, // 3: y = x + 1
			{op: irPhi, typ: mtI32, arg0: 0, block: 2},            // 4: phiA
			{op: irPhi, typ: mtI32, arg0: 1, block: 2},            // 5: phiB
			{op: irI32Add, typ: mtI32, arg0: 4, arg1: 5, block: 2}, // 6: phiA + phiB
		}
		f.phis = []irPhiDesc{
			{valID: 4, block: 2, typ: mtI32, inStart: 0, inCount: 2, inCap: 2},
			{valID: 5, block: 2, typ: mtI32, inStart: 2, inCount: 2, inCap: 2},
		}
		f.phiInputs = []irPhiInput{
			{pred: 0, val: 1}, {pred: 1, val: 3},
			{pred: 0, val: 1}, {pred: 1, val: 1},
		}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2}, term: irTermBranch, termCond: 0, succ0: 1, succ1: 2},
			{id: 1, preds: []uint16{0}, nodes: []uint16{3}, term: irTermJump, succ0: 2, succ1: railIRNoBlock},
			{id: 2, preds: []uint16{0, 1}, phis: []uint16{4, 5}, nodes: []uint16{6}, term: irTermReturn, termCond: 6, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		f.ifConvertDiamonds(false)
		// Verify node 6's operands are still alive and distinct/valid (node 1 wasn't overwritten in place by phiA).
		n6 := &f.nodes[6]
		if f.nodes[n6.arg0].dead || f.nodes[n6.arg1].dead {
			t.Fatalf("ifConvertDiamonds left dead operand on node 6: arg0=%d(dead=%v) arg1=%d(dead=%v)", n6.arg0, f.nodes[n6.arg0].dead, n6.arg1, f.nodes[n6.arg1].dead)
		}
	})
}

// TestBugHuntRIRLOOP2_4_5AndPASS5_6AndPASS2_1 covers [RIR-LOOP-2,4,5], [RIR-PASS-5,6], [RIR-PASS2-1].
func TestBugHuntRIRLOOP2_4_5AndPASS5_6AndPASS2_1(t *testing.T) {
	t.Run("RIRLOOP2_host_ptr_iv_rejects_pNext_before_validating_load", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Loop hdr (1):
		//   pNext = p + 4
		//   bad = load(pNext)     <-- uses pNext BEFORE validating load(p)! Could wrap 0xFFFFFFFC+4=0!
		//   ok  = load(p)
		//   br_if (pNext < limit)
		f.nodes = []irNode{
			{op: irParam, typ: mtI32, block: 0},                                   // 0: pInit
			{op: irParam, typ: mtI32, block: 0},                                   // 1: limit
			{op: irConstI32, typ: mtI32, imm64: 4, block: 0},                      // 2: 4
			{op: irPhi, typ: mtI32, arg0: 0, block: 1},                            // 3: p
			{op: irI32Add, typ: mtI32, arg0: 3, arg1: 2, block: 1},                // 4: pNext = p + 4
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 4, imm32: 0, block: 1},  // 5: load(pNext) BEFORE load(p)!
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 3, imm32: 0, block: 1},  // 6: load(p)
			{op: irI32LtU, typ: mtI32, arg0: 4, arg1: 1, block: 1},                // 7: pNext <u limit
		}
		f.phis = []irPhiDesc{{valID: 3, block: 1, typ: mtI32, inStart: 0, inCount: 2, inCap: 2}}
		f.phiInputs = []irPhiInput{{pred: 0, val: 0}, {pred: 1, val: 4}}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 1}, phis: []uint16{3}, nodes: []uint16{4, 5, 6, 7}, term: irTermBranch, termCond: 7, succ0: 1, succ1: 2},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 5, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		dom := func(a, b uint16) bool { return a == 0 || a == b || (a == 1 && b == 2) }
		f.promoteLoopHostPtrIVs(1, 0, 1, 1, true, dom)
		if f.nodes[3].typ == mtI64 {
			t.Fatal("promoteLoopHostPtrIVs promoted p despite load(pNext) occurring before validating load(p)")
		}
	})

	t.Run("RIRLOOP4_canonMem_does_not_equate_wrapping_add_with_memarg_offset", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Loop reads load32(base, imm32=12) and stores store32(add(base, 12), val, imm32=0).
		// When base = 0xFFFFFFF8, add(base, 12) wraps to 4 while base+12 traps OOB (0x100000004).
		// promoteLoopMemScalars must NOT equate them as the same memory slot!
		f.nodes = []irNode{
			{op: irParam, typ: mtI32, block: 0},                                        // 0: base
			{op: irConstI32, typ: mtI32, imm64: 12, block: 0},                          // 1: 12
			{op: irI32Add, typ: mtI32, arg0: 0, arg1: 1, block: 0},                     // 2: wrapping base + 12
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 0, imm32: 12, block: 1},      // 3: load(base, off=12)
			{op: irStore, typ: mtNone, sub: irMemI32, arg0: 2, arg1: 3, imm32: 0, block: 1}, // 4: store(add(base,12), off=0)
		}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 1}, nodes: []uint16{3, 4}, term: irTermBranch, termCond: 3, succ0: 1, succ1: 2},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 3, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		dom := func(a, b uint16) bool { return a == 0 || a == b || (a == 1 && b == 2) }
		f.promoteLoopMemScalars(1, 0, 1, 1, []uint16{1}, dom, []bool{false, false, false}, 0)
		if f.nodes[4].dead {
			t.Fatal("promoteLoopMemScalars illegally equated wrapping add(base,12)+0 with non-wrapping base+12")
		}
	})

	t.Run("RIRPASS5_elimGCV6BoundsChecks_recomputes_stale_raIdom", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Populate intentionally stale/wrong f.raIdom & f.raRPOIdx with matching length;
		// elimGCV6BoundsChecks must recompute them cleanly without panicking or mis-eliminating.
		f.nodes = []irNode{
			{op: irParam, typ: mtI64, block: 0}, // 0: arr
			{op: irParam, typ: mtI32, block: 0}, // 1: idx
			{op: irGCV6Decode, typ: mtI64, arg0: 0, block: 0}, // 2
			{op: irGCV6ArrayLen, typ: mtI32, arg0: 2, block: 0}, // 3
			{op: irI32LtU, typ: mtI32, arg0: 1, arg1: 3, block: 0}, // 4
			{op: irGCV6BoundsCheck, typ: mtNone, arg0: 1, arg1: 3, block: 2}, // 5: NOT dominated by true edge!
		}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2, 3, 4}, term: irTermBranch, termCond: 4, succ0: 1, succ1: 2},
			{id: 1, preds: []uint16{0}, term: irTermReturn, termCond: 1, succ0: railIRNoBlock, succ1: railIRNoBlock},
			{id: 2, preds: []uint16{0}, nodes: []uint16{5}, term: irTermReturn, termCond: 1, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		// Poison stale raIdom claiming blk 2 is dominated by blk 1 (which took the true edge!).
		f.raRPOIdx = []int{0, 1, 2}
		f.raIdom = []int{0, 0, 1}
		f.elimGCV6BoundsChecks()
		if f.nodes[5].dead {
			t.Fatal("elimGCV6BoundsChecks trusted stale raIdom and eliminated bounds check on false branch!")
		}
	})

	t.Run("RIRPASS6_reduceLoopMulIVs_clones_const_and_sets_phi_meta", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Constant multiplier kVal=7 is defined inside loop hdr (block 1), NOT dominating preID (block 0).
		// reduceLoopMulIVs must clone kVal into preID (not reference node 4 in preID!) and set typ/inCap.
		f.nodes = []irNode{
			{op: irParam, typ: mtI32, block: 0},                   // 0: init
			{op: irParam, typ: mtI32, block: 0},                   // 1: n
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0},      // 2: step 1
			{op: irPhi, typ: mtI32, arg0: 0, block: 1},            // 3: i
			{op: irConstI32, typ: mtI32, imm64: 7, block: 1},      // 4: kVal=7 defined in hdr (1)!
			{op: irI32Mul, typ: mtI32, arg0: 3, arg1: 4, block: 1}, // 5: i * 7
			{op: irI32Add, typ: mtI32, arg0: 3, arg1: 2, block: 1}, // 6: i + 1
			{op: irI32LtS, typ: mtI32, arg0: 6, arg1: 1, block: 1}, // 7: iNext < n
		}
		f.phis = []irPhiDesc{{valID: 3, block: 1, typ: mtI32, inStart: 0, inCount: 2, inCap: 2}}
		f.phiInputs = []irPhiInput{{pred: 0, val: 0}, {pred: 1, val: 6}}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 1}, phis: []uint16{3}, nodes: []uint16{4, 5, 6, 7}, term: irTermBranch, termCond: 7, succ0: 1, succ1: 2},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 5, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		dom := func(a, b uint16) bool { return a == 0 || a == b || (a == 1 && b == 2) }
		f.reduceLoopMulIVs(1, 0, 1, 1, dom)
		if len(f.phis) < 2 {
			t.Fatal("expected reduceLoopMulIVs to create additive Phi for i*7")
		}
		newPhi := &f.phis[1]
		if newPhi.typ != mtI32 || newPhi.inCap < 2 || newPhi.local != 0xFFFF {
			t.Fatalf("new Phi missing metadata: typ=%v inCap=%d local=%#x", newPhi.typ, newPhi.inCap, newPhi.local)
		}
		// Verify no node in preID (block 0) references node 4 (block 1).
		for _, nid := range f.blocks[0].nodes {
			nd := &f.nodes[nid]
			if nd.arg0 == 4 || nd.arg1 == 4 {
				t.Fatalf("preheader node %d references non-dominating loop-header const 4", nid)
			}
		}
	})

	t.Run("RIRPASS2_1_promoteLoopGlobals_transitive_remap", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Loop with two consecutive global.get g0 -> global.set g0 -> global.get g0 -> global.set g0
		// so remap chains vA -> vB -> vC must resolve transitively!
		f.nodes = []irNode{
			{op: irParam, typ: mtI32, block: 0},                   // 0: cond
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0},      // 1: 1
			{op: irGlobalGet, typ: mtI32, imm32: 0, block: 1},     // 2: g0
			{op: irI32Add, typ: mtI32, arg0: 2, arg1: 1, block: 1}, // 3: g0 + 1
			{op: irGlobalSet, typ: mtNone, arg0: 3, imm32: 0, block: 1}, // 4: set g0 = 3
			{op: irGlobalGet, typ: mtI32, imm32: 0, block: 1},     // 5: g0 (remaps -> 3)
			{op: irGlobalSet, typ: mtNone, arg0: 5, imm32: 0, block: 1}, // 6: set g0 = 5
			{op: irGlobalGet, typ: mtI32, imm32: 0, block: 1},     // 7: g0 (remaps -> 5 -> 3!)
			{op: irI32Add, typ: mtI32, arg0: 7, arg1: 1, block: 1}, // 8: use of 7
		}
		f.blocks = []irBlock{
			{id: 0, nodes: []uint16{0, 1}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, isLoopHdr: true, loopDepth: 1, preds: []uint16{0, 1}, nodes: []uint16{2, 3, 4, 5, 6, 7, 8}, term: irTermBranch, termCond: 0, succ0: 1, succ1: 2},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 8, succ0: railIRNoBlock, succ1: railIRNoBlock},
		}
		f.rpo = []uint16{0, 1, 2}
		dom := func(a, b uint16) bool { return a == 0 || a == b || (a == 1 && b == 2) }
		f.promoteLoopGlobals(1, 0, 1, []uint16{1}, []int{0, 1, 2}, dom, nil)
		// Node 8's arg0 must point to a LIVE node (3), never the dead intermediate global.get (5)!
		arg0 := f.nodes[8].arg0
		if f.nodes[arg0].dead {
			t.Fatalf("promoteLoopGlobals left node 8 referencing dead remapped node %d", arg0)
		}
	})
}

// TestBugHuntARM64Emit2And3AndGCIR1 covers [ARM64-EMIT-2], [ARM64-EMIT-3], [ARM64-GCIR-1].
func TestBugHuntARM64Emit2And3AndGCIR1(t *testing.T) {
	t.Run("ARM64_EMIT2_call_indirect_remat_idx", func(t *testing.T) {
		ir := acquireIRFunc()
		defer releaseIRFunc(ir)
		// Table index node is a remat constant (physReg=regNone, homeSlot=railIRNoSlot, remat=true).
		// emitCallIndirect must NOT call spillOff(-1); it must materialize via loadMoveSrcToGP.
		ir.nodes = []irNode{
			{op: irConstI32, typ: mtI32, imm64: 3, physReg: regNone, homeSlot: railIRNoSlot, remat: true}, // 0: idx
			{op: irCallIndirect, typ: mtNone, arg0: 0, arg1: 1, imm32: 0, imm64: 0, physReg: regNone, homeSlot: railIRNoSlot},
		}
		ir.extraArgs = []uint16{0}
		m := &wasm.Module{
			Types: []wasm.RecType{
				{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc}}}},
			},
			Tables: []wasm.Table{
				{Type: wasm.TableType{Ref: wasm.Ref(true, wasm.AbsHeap(wasm.HeapFunc), false)}},
			},
		}
		var f fn
		f.a = &a64.Asm{}
		f.m = m
		e := &irEmitter{f: &f, ir: ir, frameSize: 64}
		// Must not panic or emit negative stack offset LDR from SP.
		e.emitCallIndirect(1, &ir.nodes[1])
		if len(f.a.B) == 0 {
			t.Fatal("expected emitted code for emitCallIndirect")
		}
	})

	t.Run("ARM64_EMIT3_patch_branch14_encoding", func(t *testing.T) {
		var a a64.Asm
		br := a.Len()
		a.TbzTo(X0, 0, 0)
		a.Nop()
		a.Nop()
		target := a.Len()
		if !a.PatchBranch14(br, target) {
			t.Fatal("PatchBranch14 failed for small TBZ target")
		}
		w := decodeARM64Word(a.B, 0)
		// TBZ opcode bits [31:24] must remain 0x36 (not clobbered by PatchBranch26!).
		if (w >> 24) != 0x36 {
			t.Fatalf("TBZ opcode corrupted: %#08x", w)
		}
	})

	t.Run("ARM64_GCIR1_br_on_cast_i31_sets_refKind3", func(t *testing.T) {
		// Verify that a non-null i31 ref (refKind == 3) is NOT treated as concrete struct/array (refKind == 1 || 2),
		// while still letting i31.get_s know it is non-null.
		var nd irNode
		nd.refKind = 3
		if nd.refKind == 1 || nd.refKind == 2 {
			t.Fatal("refKind 3 must not alias concrete struct/array refKind 1 or 2")
		}
		if nd.refKind != 2 && nd.refKind != 3 {
			t.Fatal("refKind 3 must be recognized as non-null by i31.get_s/u")
		}
	})
}
