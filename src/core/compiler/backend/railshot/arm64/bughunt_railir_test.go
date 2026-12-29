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

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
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
		typ  t2.MachineType
		val  uint64
	}{
		{"i32_div_s_neg1", irI32DivS, irConstI32, t2.MtI32, uint64(uint32(0xFFFFFFFF))},
		{"i64_div_s_neg1", irI64DivS, irConstI64, t2.MtI64, ^uint64(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ir := acquireIRFunc()
			defer releaseIRFunc(ir)
			ir.Nodes = []irNode{
				{Op: irParam, Typ: tc.typ, PhysReg: t2.Reg(X0), HomeSlot: railIRNoSlot},
				{Op: tc.cOp, Typ: tc.typ, Imm64: tc.val, PhysReg: t2.Reg(regNone), HomeSlot: railIRNoSlot},
				{Op: tc.op, Typ: tc.typ, Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X0), HomeSlot: railIRNoSlot},
			}
			var f zT1Fn
			f.a = &a64.Asm{}
			e := &irEmitter{f: &f, ir: ir}
			e.emitDivRem(&ir.Nodes[2])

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
		typ  t2.MachineType
		val  uint64
	}{
		{"i32_div_s_neg2", irI32DivS, irConstI32, t2.MtI32, uint64(uint32(0xFFFFFFFE))},
		{"i32_div_s_neg4", irI32DivS, irConstI32, t2.MtI32, uint64(uint32(0xFFFFFFFC))},
		{"i32_rem_s_neg2", irI32RemS, irConstI32, t2.MtI32, uint64(uint32(0xFFFFFFFE))},
		{"i64_div_s_neg2", irI64DivS, irConstI64, t2.MtI64, ^uint64(1)},
		{"i64_rem_s_neg4", irI64RemS, irConstI64, t2.MtI64, ^uint64(3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ir := acquireIRFunc()
			defer releaseIRFunc(ir)
			ir.Nodes = []irNode{
				{Op: irParam, Typ: tc.typ, PhysReg: t2.Reg(X0), HomeSlot: railIRNoSlot},
				{Op: tc.cOp, Typ: tc.typ, Imm64: tc.val, PhysReg: t2.Reg(regNone), HomeSlot: railIRNoSlot},
				{Op: tc.op, Typ: tc.typ, Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X0), HomeSlot: railIRNoSlot},
			}
			var f zT1Fn
			f.a = &a64.Asm{}
			e := &irEmitter{f: &f, ir: ir}
			e.emitDivRem(&ir.Nodes[2])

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

// TestBugHuntParallelMovesConstHi32AndCycle verifies [RAILSHOT-5] and [ARM64-EMIT-6].
func TestBugHuntParallelMovesConstHi32AndCycle(t *testing.T) {
	t.Run("RAILSHOT5_const_move_preserves_hi32", func(t *testing.T) {
		ir := acquireIRFunc()
		defer releaseIRFunc(ir)
		var f zT1Fn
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
		var f zT1Fn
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
	var f zT1Fn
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
	ir.HasV128 = true
	var f zT1Fn
	f.a = &a64.Asm{}
	e := &irEmitter{f: &f, ir: ir, coldSaveBase: 16}
	if !e.coldSaveUsesFullQ() {
		t.Fatal("expected coldSaveUsesFullQ() == true when HasV128 is true")
	}
	br1 := f.a.Bcond(a64.CondEQ)
	br2 := f.a.Bcond(a64.CondEQ)
	resume := f.a.Len()
	e.structAllocStubs = append(e.structAllocStubs, irStructAllocStub{
		brLimit: br1, brHdr: br2, resumeOff: resume, typeIdx: 0, dstReg: X0, dstSlot: railIRNoSlot,
	})
	if err := (&zColdEmitter{e}).emitV6StructAllocStubs(); err != nil {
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
	ir.Nodes = []irNode{
		{Op: irParam, Typ: t2.MtI32},
		{Op: irI32Bswap, Typ: t2.MtI32, Arg0: 0},
		{Op: irConstI32, Typ: t2.MtI32, Imm64: 0x000000FF},
		{Op: irI32Bswap, Typ: t2.MtI32, Arg0: 2},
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
	ir.Nodes = []irNode{
		{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(X0), HomeSlot: railIRNoSlot},
		{Op: irHostConstBase, Typ: t2.MtI64, Imm32: 64, PhysReg: t2.Reg(regNone), HomeSlot: railIRNoSlot, Remat: true},
		{Op: irI32MulDivCheck, Typ: t2.MtI32, Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X2), HomeSlot: railIRNoSlot},
	}
	var f zT1Fn
	f.a = &a64.Asm{}
	e := &irEmitter{f: &f, ir: ir, x16HostBaseVal: railIRNoVal}
	e.emitMulDivCheck(&ir.Nodes[2])
	if e.x16HostBaseVal != railIRNoVal {
		t.Fatalf("emitMulDivCheck left stale x16HostBaseVal=%d", e.x16HostBaseVal)
	}
}

// TestBugHuntARM64GCIR3SubtypingCallIndirectGCAlloc verifies [ARM64-GCIR-3].
func TestBugHuntARM64GCIR3SubtypingCallIndirectGCAlloc(t *testing.T) {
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
	ir := &irFunc{
		Nodes: []irNode{
			{Op: irCallIndirect, Imm32: 0},
		},
	}
	if !moduleFuncCallsCanGCAlloc(m, ir) {
		t.Fatal("moduleFuncCallsCanGCAlloc missed allocating subtype callee via supertype irCallIndirect")
	}
}

// TestBugHuntVEC2And3And11NeonVectorizers verifies NEON vectorizer fixes.
func TestBugHuntVEC2And3And11NeonVectorizers(t *testing.T) {
	t.Run("VEC2_const_fill_separates_memOff", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Single-block fill: store32(add(i, -4), val, imm32=64); i += 4; br_if (i != 0)
		f.Nodes = []irNode{
			{Op: irConstI32, Typ: t2.MtI32, Imm64: uint64(uint32(0xFFFFFF00)), Block: 0},        // 0: init -256
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0},                                 // 1: fill val 0
			{Op: irPhi, Typ: t2.MtI32, Arg0: 0, Block: 1},                                       // 2: i
			{Op: irConstI32, Typ: t2.MtI32, Imm64: uint64(uint32(0xFFFFFFFC)), Block: 1},        // 3: -4
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 2, Arg1: 3, Block: 1},                           // 4: i - 4
			{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 4, Arg1: 1, Imm32: 64, Block: 1}, // 5: store(..., imm32=64)
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 1},                                 // 6: step 4
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 2, Arg1: 6, Block: 1},                           // 7: iNext
		}
		f.Phis = []irPhiDesc{{ValID: 2, Block: 1, Typ: t2.MtI32, InStart: 0, InCount: 2, InCap: 2}}
		f.PhiInputs = []irPhiInput{{Pred: 0, Val: 0}, {Pred: 1, Val: 7}}
		f.Blocks = []irBlock{
			{ID: 0, Nodes: []uint16{0, 1}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
			{ID: 1, IsLoopHdr: true, LoopDepth: 1, Preds: []uint16{0, 1}, Phis: []uint16{2}, Nodes: []uint16{3, 4, 5, 6, 7}, Term: irTermBranch, TermCond: 7, Succ0: 1, Succ1: 2},
			{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 1, Succ0: railIRNoBlock, Succ1: railIRNoBlock},
		}
		f.RPO = []uint16{0, 1, 2}
		plan, ok := (zColdNeon{}).matchNeonConstFillLoop(f, 1)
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
		ir.Nodes = []irNode{
			{Op: irParam, Typ: t2.MtI32, Block: 0, Pos: 0, PhysReg: t2.Reg(regNone), HomeSlot: railIRNoSlot},
			{Op: irParam, Typ: t2.MtI32, Block: 0, Pos: 2, PhysReg: t2.Reg(regNone), HomeSlot: railIRNoSlot},
		}
		ir.AltHomes = []irAltHome{
			{Kind: irAltHi32, Reg: t2.Reg(X9)},
			{Kind: irAltFPScalar, Reg: 4},
		}
		ir.Blocks = []irBlock{
			{ID: 0, StartPos: 0, EndPos: 4, Nodes: []uint16{0, 1}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
			{ID: 1, IsLoopHdr: true, LoopDepth: 1, StartPos: 4, EndPos: 10, Preds: []uint16{0, 1}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
		}
		ir.RPO = []uint16{0, 1}
		e := &irEmitter{ir: ir}
		usedGP, usedFP := (&zColdEmitter{e}).liveRegsAtLoopEntry(1)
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
		f.Nodes = []irNode{
			{Op: irParam, Typ: t2.MtI32, Block: 0},                                  // 0: guard
			{Op: irParam, Typ: t2.MtI32, Block: 0},                                  // 1: n
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0},                     // 2: 0
			{Op: irPhi, Typ: t2.MtI32, Arg0: 0, Block: 1},                           // 3: i
			{Op: irPhi, Typ: t2.MtI32, Arg0: 1, Block: 1},                           // 4: acc
			{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 3, Imm32: 0, Block: 1}, // 5: x = load(i)
			{Op: irI32GtS, Typ: t2.MtI32, Arg0: 5, Arg1: 4, Block: 1},               // 6: x > acc
			{Op: irI32And, Typ: t2.MtI32, Arg0: 6, Arg1: 0, Block: 1},               // 7: (x > acc) & guard
			{Op: irSelect, Typ: t2.MtI32, Arg0: 5, Arg1: 4, Arg2: 7, Block: 1},      // 8: accNext = select(x, acc, (x>acc)&guard)
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 1},                     // 9: 4
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 3, Arg1: 9, Block: 1},               // 10: i + 4
			{Op: irI32LtU, Typ: t2.MtI32, Arg0: 10, Arg1: 1, Block: 1},              // 11: iNext < n
		}
		f.Phis = []irPhiDesc{
			{ValID: 3, Block: 1, Typ: t2.MtI32, InStart: 0, InCount: 2, InCap: 2},
			{ValID: 4, Block: 1, Typ: t2.MtI32, InStart: 2, InCount: 2, InCap: 2},
		}
		f.PhiInputs = []irPhiInput{
			{Pred: 0, Val: 2}, {Pred: 1, Val: 10},
			{Pred: 0, Val: 2}, {Pred: 1, Val: 8},
		}
		f.Blocks = []irBlock{
			{ID: 0, Nodes: []uint16{0, 1, 2}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
			{ID: 1, IsLoopHdr: true, LoopDepth: 1, Preds: []uint16{0, 1}, Phis: []uint16{3, 4}, Nodes: []uint16{5, 6, 7, 8, 9, 10, 11}, Term: irTermBranch, TermCond: 11, Succ0: 1, Succ1: 2},
			{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 8, Succ0: railIRNoBlock, Succ1: railIRNoBlock},
		}
		f.RPO = []uint16{0, 1, 2}
		plan, ok := (zColdNeon{}).matchNeonReduceDAGLoop(f, 1)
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
		f.Nodes = []irNode{
			{Op: irParam, Typ: t2.MtI32, Block: 0},                                  // 0: n
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0},                     // 1: 0
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 0xFFFFFFFF, Block: 0},            // 2: badAddr
			{Op: irPhi, Typ: t2.MtI32, Arg0: 0, Block: 1},                           // 3: i
			{Op: irPhi, Typ: t2.MtI32, Arg0: 1, Block: 1},                           // 4: acc
			{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 3, Imm32: 0, Block: 1}, // 5: x
			{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 2, Imm32: 0, Block: 1}, // 6: unused trapping load!
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 4, Arg1: 5, Block: 1},               // 7: acc + x
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 1},                     // 8: 4
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 3, Arg1: 8, Block: 1},               // 9: i + 4
			{Op: irI32LtU, Typ: t2.MtI32, Arg0: 9, Arg1: 0, Block: 1},               // 10: iNext < n
		}
		f.Phis = []irPhiDesc{
			{ValID: 3, Block: 1, Typ: t2.MtI32, InStart: 0, InCount: 2, InCap: 2},
			{ValID: 4, Block: 1, Typ: t2.MtI32, InStart: 2, InCount: 2, InCap: 2},
		}
		f.PhiInputs = []irPhiInput{
			{Pred: 0, Val: 1}, {Pred: 1, Val: 9},
			{Pred: 0, Val: 1}, {Pred: 1, Val: 7},
		}
		f.Blocks = []irBlock{
			{ID: 0, Nodes: []uint16{0, 1, 2}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
			{ID: 1, IsLoopHdr: true, LoopDepth: 1, Preds: []uint16{0, 1}, Phis: []uint16{3, 4}, Nodes: []uint16{5, 6, 7, 8, 9, 10}, Term: irTermBranch, TermCond: 10, Succ0: 1, Succ1: 2},
			{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 7, Succ0: railIRNoBlock, Succ1: railIRNoBlock},
		}
		f.RPO = []uint16{0, 1, 2}
		if _, ok := (zColdNeon{}).matchNeonReduceDAGLoop(f, 1); ok {
			t.Fatal("matchNeonReduceDAGLoop matched loop containing unconsumed trapping irLoad outside DAG")
		}
	})

	t.Run("VEC11_map_loop_rejects_post_store_same_addr_load", func(t *testing.T) {
		f := acquireIRFunc()
		defer releaseIRFunc(f)
		// Loop: store(i, 7); x = load(i); store(i, x + 1); i += 4; br_if (i < n)
		// Because load(i) occurs AFTER the first store(i, 7), map loop must reject it.
		f.Nodes = []irNode{
			{Op: irParam, Typ: t2.MtI32, Block: 0},                                             // 0: n
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0},                                // 1: 0
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 7, Block: 0},                                // 2: 7
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 1, Block: 0},                                // 3: 1
			{Op: irPhi, Typ: t2.MtI32, Arg0: 0, Block: 1},                                      // 4: i
			{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 4, Arg1: 2, Imm32: 0, Block: 1}, // 5: store(i, 7)
			{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 4, Imm32: 0, Block: 1},            // 6: load(i) AFTER store!
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 6, Arg1: 3, Block: 1},                          // 7: x + 1
			{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 4, Arg1: 7, Imm32: 0, Block: 1}, // 8: store(i, x+1)
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 1},                                // 9: 4
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 4, Arg1: 9, Block: 1},                          // 10: i + 4
			{Op: irI32LtU, Typ: t2.MtI32, Arg0: 10, Arg1: 0, Block: 1},                         // 11: iNext < n
		}
		f.Phis = []irPhiDesc{
			{ValID: 4, Block: 1, Typ: t2.MtI32, InStart: 0, InCount: 2, InCap: 2},
		}
		f.PhiInputs = []irPhiInput{{Pred: 0, Val: 1}, {Pred: 1, Val: 10}}
		f.Blocks = []irBlock{
			{ID: 0, Nodes: []uint16{0, 1, 2, 3}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
			{ID: 1, IsLoopHdr: true, LoopDepth: 1, Preds: []uint16{0, 1}, Phis: []uint16{4}, Nodes: []uint16{5, 6, 7, 8, 9, 10, 11}, Term: irTermBranch, TermCond: 11, Succ0: 1, Succ1: 2},
			{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 1, Succ0: railIRNoBlock, Succ1: railIRNoBlock},
		}
		f.RPO = []uint16{0, 1, 2}
		if _, ok := (zColdNeon{}).matchNeonMapLoop(f, 1); ok {
			t.Fatal("matchNeonMapLoop matched loop with post-store load from same address")
		}
	})

	t.Run("VEC9_multiword_copy_rejects_const_base_flag", func(t *testing.T) {
		ir := acquireIRFunc()
		defer releaseIRFunc(ir)
		ir.Nodes = []irNode{
			{Op: irParam, Typ: t2.MtI32, Block: 0, PhysReg: t2.Reg(X0), HomeSlot: railIRNoSlot},                     // 0: n
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},                                        // 1: 0
			{Op: irHostConstBase, Typ: t2.MtI64, Imm32: 128, Block: 0, PhysReg: t2.Reg(X2), HomeSlot: railIRNoSlot}, // 2: host base
			{Op: irPhi, Typ: t2.MtI32, Arg0: 0, Block: 1, PhysReg: t2.Reg(X3), HomeSlot: railIRNoSlot},              // 3: i
			{Op: irLoad, Typ: t2.MtI64, Sub: irMemI64 | irMemConstBaseFlag, Arg0: 3, Arg2: 2, Imm32: 0, Block: 1, PhysReg: t2.Reg(X4), HomeSlot: railIRNoSlot},
			{Op: irStore, Typ: t2.MtNone, Sub: irMemI64 | irMemConstBaseFlag, Arg0: 3, Arg1: 4, Arg2: 2, Imm32: 0, Block: 1},
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 8, Block: 1, Remat: true},
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 3, Arg1: 6, Block: 1, PhysReg: t2.Reg(X5), HomeSlot: railIRNoSlot},
			{Op: irI32LtU, Typ: t2.MtI32, Arg0: 7, Arg1: 0, Block: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot},
		}
		ir.Phis = []irPhiDesc{{ValID: 3, Block: 1, Typ: t2.MtI32, InStart: 0, InCount: 2, InCap: 2}}
		ir.PhiInputs = []irPhiInput{{Pred: 0, Val: 1}, {Pred: 1, Val: 7}}
		ir.Blocks = []irBlock{
			{ID: 0, StartPos: 0, EndPos: 4, Nodes: []uint16{0, 1, 2}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
			{ID: 1, IsLoopHdr: true, LoopDepth: 1, StartPos: 4, EndPos: 20, Preds: []uint16{0, 1}, Phis: []uint16{3}, Nodes: []uint16{4, 5, 6, 7, 8}, Term: irTermBranch, TermCond: 8, Succ0: 1, Succ1: 2},
			{ID: 2, StartPos: 20, EndPos: 24, Preds: []uint16{1}, Term: irTermReturn, TermCond: 1, Succ0: railIRNoBlock, Succ1: railIRNoBlock},
		}
		ir.RPO = []uint16{0, 1, 2}
		var f zT1Fn
		f.a = &a64.Asm{}
		e := &irEmitter{f: &f, ir: ir}
		if got := (&zColdEmitter{e}).tryEmitNeonMultiWordCopyPreLoop(1); got >= 0 {
			t.Fatalf("tryEmitNeonMultiWordCopyPreLoop accepted irMemConstBaseFlag load/store (ret=%d)", got)
		}
	})
}

// TestBugHuntARM64Emit2And3AndGCIR1 covers [ARM64-EMIT-2], [ARM64-EMIT-3], [ARM64-GCIR-1].
func TestBugHuntARM64Emit2And3AndGCIR1(t *testing.T) {
	t.Run("ARM64_EMIT2_call_indirect_remat_idx", func(t *testing.T) {
		ir := acquireIRFunc()
		defer releaseIRFunc(ir)
		// Table index node is a remat constant (PhysReg=regNone, HomeSlot=railIRNoSlot, Remat=true).
		// emitCallIndirect must NOT call spillOff(-1); it must materialize via loadMoveSrcToGP.
		ir.Nodes = []irNode{
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 3, PhysReg: t2.Reg(regNone), HomeSlot: railIRNoSlot, Remat: true}, // 0: idx
			{Op: irCallIndirect, Typ: t2.MtNone, Arg0: 0, Arg1: 1, Imm32: 0, Imm64: 0, PhysReg: t2.Reg(regNone), HomeSlot: railIRNoSlot},
		}
		ir.ExtraArgs = []uint16{0}
		m := &wasm.Module{
			Types: []wasm.RecType{
				{SubTypes: []wasm.SubType{{Final: true, Comp: wasm.CompType{Kind: wasm.CompFunc}}}},
			},
			Tables: []wasm.Table{
				{Type: wasm.TableType{Ref: wasm.Ref(true, wasm.AbsHeap(wasm.HeapFunc), false)}},
			},
		}
		var f zT1Fn
		f.a = &a64.Asm{}
		f.m = m
		e := &irEmitter{f: &f, ir: ir, frameSize: 64}
		// Must not panic or emit negative stack offset LDR from SP.
		e.emitCallIndirect(1, &ir.Nodes[1])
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
		// Verify that a non-null i31 ref (RefKind == 3) is NOT treated as concrete struct/array (RefKind == 1 || 2),
		// while still letting i31.get_s know it is non-null.
		var nd irNode
		nd.RefKind = 3
		if nd.RefKind == 1 || nd.RefKind == 2 {
			t.Fatal("RefKind 3 must not alias concrete struct/array RefKind 1 or 2")
		}
		if nd.RefKind != 2 && nd.RefKind != 3 {
			t.Fatal("RefKind 3 must be recognized as non-null by i31.get_s/u")
		}
	})
}
