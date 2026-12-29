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
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	encamd64 "github.com/wago-org/wago/src/core/encoder/amd64"
)

func newTestEmitter(ir *irFunc, features shared.AMD64Features) *irEmitter {
	a := &encamd64.Asm{}
	sc := &scratch{amd64Features: features}
	f := &zT1Fn{
		a:         a,
		sc:        sc,
		guardMode: true,
	}
	return &irEmitter{
		f:              f,
		ir:             ir,
		spillBase:      32,
		raxVal:         railIRNoVal,
		rdxVal:         railIRNoVal,
		xmm0Val:        railIRNoVal,
		xmm1Val:        railIRNoVal,
		zfVal:          railIRNoVal,
		cmpFlagVal:     railIRNoVal,
		skippedSpillGP: railIRNoVal,
	}
}

func newTestVecEmitter(e *irEmitter) *zColdVecEmit {
	return &zColdVecEmit{&zColdEmitter{e}}
}

// TestBugHuntRailIR_ParallelMovesHi32AndCallArg0 covers RAILSHOT-5 and RIR-REG-3:
// 1. A const move to R must run before a Hi32(R) write so it does not zero Hi32(R).
// 2. A Hi32(R) write must not run before a read of R, and must not XCHG live-through R.
// 3. Call-arg staging with a Hi32 cycle must break via XCHG without clobbering Arg 0 (RAX).
func TestBugHuntRailIR_ParallelMovesHi32AndCallArg0(t *testing.T) {
	// Subtest 1: const -> R8 and R9 -> Hi32(R8): const must execute BEFORE Hi32(R8).
	t.Run("const_before_hi32", func(t *testing.T) {
		ir := &irFunc{}
		e := newTestEmitter(ir, shared.AMD64AVX2|shared.AMD64BMI2)
		moves := []irParMove{
			{
				dst: irMoveLoc{kind: irLocAltFP, alt: irAltHome{Kind: irAltHi32, Reg: t2.Reg(R8)}, typ: mtI32},
				src: irMoveLoc{kind: irLocReg, reg: R9, typ: mtI32},
			},
			{
				dst: irMoveLoc{kind: irLocReg, reg: R8, typ: mtI32},
				src: irMoveLoc{kind: irLocConst, imm64: 0x12345678, typ: mtI32},
			},
		}
		e.emitParallelMoves(moves, false, RAX)
		// Emit the expected order separately: const->R8 FIRST, then R9->Hi32(R8).
		eExp := newTestEmitter(ir, shared.AMD64AVX2|shared.AMD64BMI2)
		eExp.emitSingleMove(moves[1].dst, moves[1].src, false)
		eExp.emitSingleMove(moves[0].dst, moves[0].src, false)
		if !bytes.Equal(e.f.a.B, eExp.f.a.B) {
			t.Fatalf("expected const->R8 before R9->Hi32(R8):\n got: %x\nwant: %x", e.f.a.B, eExp.f.a.B)
		}
	})

	// Subtest 2: Hi32 RAW cycle {dst: Hi32(R8), src: R9} + {dst: R9, src: R8}
	// R8's low 32 bits are live-through (not a dst), so XCHG64(R9, R8) must NOT be used.
	t.Run("hi32_raw_preserves_live_through_lo32", func(t *testing.T) {
		ir := &irFunc{}
		e := newTestEmitter(ir, shared.AMD64AVX2|shared.AMD64BMI2)
		moves := []irParMove{
			{
				dst: irMoveLoc{kind: irLocAltFP, alt: irAltHome{Kind: irAltHi32, Reg: t2.Reg(R8)}, typ: mtI32},
				src: irMoveLoc{kind: irLocReg, reg: R9, typ: mtI32},
			},
			{
				dst: irMoveLoc{kind: irLocReg, reg: R9, typ: mtI32},
				src: irMoveLoc{kind: irLocReg, reg: R8, typ: mtI32},
			},
		}
		e.emitParallelMoves(moves, false, RAX)
		// Expected: break with RAX saving R9 -> R9=R8 -> Hi32(R8)=RAX (no XCHG!).
		eExp := newTestEmitter(ir, shared.AMD64AVX2|shared.AMD64BMI2)
		eExp.emitSingleMove(irMoveLoc{kind: irLocReg, reg: RAX, typ: mtI64}, irMoveLoc{kind: irLocReg, reg: R9, typ: mtI32}, false)
		eExp.emitSingleMove(irMoveLoc{kind: irLocReg, reg: R9, typ: mtI32}, irMoveLoc{kind: irLocReg, reg: R8, typ: mtI32}, false)
		eExp.emitSingleMove(irMoveLoc{kind: irLocAltFP, alt: irAltHome{Kind: irAltHi32, Reg: t2.Reg(R8)}, typ: mtI32}, irMoveLoc{kind: irLocReg, reg: RAX, typ: mtI32}, false)
		if !bytes.Equal(e.f.a.B, eExp.f.a.B) {
			t.Fatalf("expected tmpReg break preserving live-through R8:\n got: %x\nwant: %x", e.f.a.B, eExp.f.a.B)
		}
	})

	// Subtest 3 (RIR-REG-3): Call staging with Arg 0 = RAX and Hi32 cycle RDI <-> R8.
	// Must break via XCHG64(RDI, R8) and NEVER overwrite RAX after Arg 0 is staged!
	t.Run("call_arg0_rax_not_clobbered_by_hi32_cycle", func(t *testing.T) {
		ir := &irFunc{}
		e := newTestEmitter(ir, shared.AMD64AVX2|shared.AMD64BMI2)
		moves := []irParMove{
			{dst: irMoveLoc{kind: irLocReg, reg: RAX, typ: mtI32}, src: irMoveLoc{kind: irLocReg, reg: R10, typ: mtI32}},
			{dst: irMoveLoc{kind: irLocReg, reg: RDI, typ: mtI32}, src: irMoveLoc{kind: irLocAltFP, alt: irAltHome{Kind: irAltHi32, Reg: t2.Reg(R8)}, typ: mtI32}},
			{dst: irMoveLoc{kind: irLocReg, reg: R8, typ: mtI32}, src: irMoveLoc{kind: irLocAltFP, alt: irAltHome{Kind: irAltHi32, Reg: t2.Reg(RDI)}, typ: mtI32}},
		}
		e.emitParallelMoves(moves, false, RAX)
		// Expected: mov eax, r10d; xchg r8, rdi; rorx r8, r8, 32; mov r8d, r8d; rorx rdi, rdi, 32; mov edi, edi.
		eExp := newTestEmitter(ir, shared.AMD64AVX2|shared.AMD64BMI2)
		eExp.emitSingleMove(moves[0].dst, moves[0].src, false)
		arg0Bytes := append([]byte(nil), eExp.f.a.B...)
		eExp.f.a.Xchg64(R8, RDI)
		eExp.emitSingleMove(irMoveLoc{kind: irLocReg, reg: R8, typ: mtI32}, irMoveLoc{kind: irLocAltFP, alt: irAltHome{Kind: irAltHi32, Reg: t2.Reg(R8)}, typ: mtI32}, false)
		eExp.emitSingleMove(irMoveLoc{kind: irLocReg, reg: RDI, typ: mtI32}, irMoveLoc{kind: irLocAltFP, alt: irAltHome{Kind: irAltHi32, Reg: t2.Reg(RDI)}, typ: mtI32}, false)
		if !bytes.Equal(e.f.a.B, eExp.f.a.B) {
			t.Fatalf("expected XCHG64 cycle break preserving RAX:\n got: %x\nwant: %x", e.f.a.B, eExp.f.a.B)
		}
		if !bytes.HasPrefix(e.f.a.B, arg0Bytes) {
			t.Fatalf("expected Arg 0 move to RAX first")
		}
	})
}

// TestBugHuntRailIR_EdgeMovesCrossBankXMM covers RIR-REG-2:
// When a GP Phi writes an FP alt-home on XMM5 while an FP Phi reads XMM5,
// emitEdgeMoves must execute the FP read before the GP XMM write (and handle
// bidirectional cross-bank XMM conflicts via emitMixedEdgeMoves).
func TestBugHuntRailIR_EdgeMovesCrossBankXMM(t *testing.T) {
	ir := &irFunc{
		Blocks: []irBlock{
			{ID: 0, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
			{ID: 1, Preds: []uint16{0}, Phis: []uint16{2, 3}, Term: irTermReturn},
		},
		Nodes: []irNode{
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Block: 0}, // 0: GP src
			{Op: irParam, Typ: t2.MtF64, PhysReg: 5, Block: 0},          // 1: FP src in XMM5
			{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.RegNone, Arg0: 0},    // 2: GP Phi in altFP(XMM5)
			{Op: irPhi, Typ: t2.MtF64, PhysReg: 6, Arg0: 1},             // 3: FP Phi in XMM6
		},
		Phis: []irPhiDesc{
			{ValID: 2, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 1, InCap: 1},
			{ValID: 3, Typ: t2.MtF64, Block: 1, InStart: 1, InCount: 1, InCap: 1},
		},
		PhiInputs: []irPhiInput{
			{Pred: 0, Val: 0},
			{Pred: 0, Val: 1},
		},
		AltHomes: []irAltHome{
			{},
			{},
			{Kind: irAltFPScalar, Reg: 5},
			{},
		},
	}
	e := newTestEmitter(ir, shared.AMD64AVX2)
	e.emitEdgeMoves(0, 1)

	// Expected: FP move (XMM6 <- XMM5) BEFORE GP move (AltFP(XMM5) <- R8).
	eExp := newTestEmitter(ir, shared.AMD64AVX2)
	eExp.emitSingleMove(irMoveLoc{kind: irLocReg, reg: 6, typ: mtF64}, irMoveLoc{kind: irLocReg, reg: 5, typ: mtF64}, true)
	eExp.emitSingleMove(irMoveLoc{kind: irLocAltFP, alt: irAltHome{Kind: irAltFPScalar, Reg: 5}, typ: mtI32}, irMoveLoc{kind: irLocReg, reg: R8, typ: mtI32}, false)
	if !bytes.Equal(e.f.a.B, eExp.f.a.B) {
		t.Fatalf("expected FP read of XMM5 before GP write to AltFP(XMM5):\n got: %x\nwant: %x", e.f.a.B, eExp.f.a.B)
	}

	// Bidirectional cross-bank cycle: GP writes AltFP(XMM5) from AltFP(XMM6), FP writes XMM6 from XMM5.
	e2 := newTestEmitter(ir, shared.AMD64AVX2)
	gp := []irParMove{{
		dst: irMoveLoc{kind: irLocAltFP, alt: irAltHome{Kind: irAltFPScalar, Reg: 5}, typ: mtI32},
		src: irMoveLoc{kind: irLocAltFP, alt: irAltHome{Kind: irAltFPScalar, Reg: 6}, typ: mtI32},
	}}
	fp := []irParMove{{
		dst: irMoveLoc{kind: irLocReg, reg: 6, typ: mtF64},
		src: irMoveLoc{kind: irLocReg, reg: 5, typ: mtF64},
	}}
	e2.emitMixedEdgeMoves(gp, fp)
	if e2.f.a.Len() == 0 {
		t.Fatalf("expected non-empty machine code for bidirectional cross-bank cycle")
	}
}

// TestBugHuntRailIR_EmitStoreBaseRAXIdxRDXRematAndAltHome covers RIR-REG-6:
// emitStore when base==RAX and idx==RDX must handle remat and altHome values
// rather than reading spillOff(-1)+8.
func TestBugHuntRailIR_EmitStoreBaseRAXIdxRDXRematAndAltHome(t *testing.T) {
	ir := &irFunc{
		Nodes: []irNode{
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R8), HomeSlot: railIRNoSlot},                                 // 0: remat base
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 16, PhysReg: t2.RegNone, HomeSlot: railIRNoSlot, Remat: true},      // 1: remat const
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 0, Arg1: 1, PhysReg: t2.RegNone, HomeSlot: railIRNoSlot, Remat: true}, // 2: remat value (HomeSlot==-1!)
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.RegNone, HomeSlot: railIRNoSlot},                                 // 3: altHome value (HomeSlot==-1!)
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.RegNone, HomeSlot: 0},                                            // 4: spilled base -> loads to RAX
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.RegNone, HomeSlot: 1},                                            // 5: spilled idx -> loads to RDX
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 4, Arg1: 5, PhysReg: t2.RegNone, HomeSlot: railIRNoSlot},              // 6: base+idx
			{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 6, Arg1: 2, Arg2: railIRNoVal},                         // 7: store remat val
			{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 6, Arg1: 3, Arg2: railIRNoVal},                         // 8: store altHome val
		},
		AltHomes: make([]irAltHome, 9),
	}
	ir.AltHomes[3] = irAltHome{Kind: irAltFPScalar, Reg: 5}
	eRemat := newTestEmitter(ir, shared.AMD64AVX2)
	eRemat.f.guardMode = true
	eRemat.fused = make([]bool, len(ir.Nodes))
	eRemat.emitStore(&ir.Nodes[7])
	eAlt := newTestEmitter(ir, shared.AMD64AVX2)
	eAlt.fused = make([]bool, len(ir.Nodes))
	eAlt.emitStore(&ir.Nodes[8])
	var badAsm encamd64.Asm
	badAsm.Load64(RCX, RSP, eRemat.spillOff(railIRNoSlot)+8)
	if bytes.Contains(eRemat.f.a.B, badAsm.B) {
		t.Fatalf("emitStore(remat) emitted bogus load from spillOff(-1)+8: %x", eRemat.f.a.B)
	}
	if bytes.Contains(eAlt.f.a.B, badAsm.B) {
		t.Fatalf("emitStore(altHome) emitted bogus load from spillOff(-1)+8: %x", eAlt.f.a.B)
	}
}

// TestBugHuntRailIR_CompoundSelectCmpUsesRegAndRDX covers RIR-REG-7:
// 1. cmpUsesReg must detect remat / altHi32 / fused-and uses of dest reg d.
// 2. cmpMayClobberRDX must detect fused irI32And inside irI32Eqz.
func TestBugHuntRailIR_CompoundSelectCmpUsesRegAndRDX(t *testing.T) {
	// Case 1: both c0 and c1 read dest reg R8 via remat(R8+4) / altHi32(R8) -> must NOT fuse compound select.
	t.Run("cmpUsesReg_remat_and_hi32", func(t *testing.T) {
		ir := &irFunc{
			RPO: []uint16{0},
			Blocks: []irBlock{{
				ID:       0,
				Nodes:    []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8, 9},
				Term:     irTermReturn,
				TermCond: 9,
			}},
			Nodes: []irNode{
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Block: 0},                                                         // 0: R8
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 0, Remat: true},                                                    // 1: 4
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 0, Arg1: 1, PhysReg: t2.RegNone, HomeSlot: railIRNoSlot, Remat: true, Block: 0}, // 2: remat(R8+4)
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.RegNone, HomeSlot: railIRNoSlot, Block: 0},                                 // 3: altHi32(R8)
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R9), Block: 0},                                                         // 4: T (R9)
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R10), Block: 0},                                                        // 5: F (R10)
				{Op: irI32Eq, Typ: t2.MtI32, Arg0: 2, Arg1: 1, PhysReg: t2.Reg(R11), Block: 0},                                      // 6: c0 uses remat(R8+4)
				{Op: irI32Eq, Typ: t2.MtI32, Arg0: 3, Arg1: 1, PhysReg: t2.Reg(R12), Block: 0},                                      // 7: c1 uses altHi32(R8)
				{Op: irI32And, Typ: t2.MtI32, Arg0: 6, Arg1: 7, PhysReg: t2.Reg(R11), Block: 0},                                     // 8: and(c0, c1)
				{Op: irSelect, Typ: t2.MtI32, Arg0: 4, Arg1: 5, Arg2: 8, PhysReg: t2.Reg(R8), Block: 0},                             // 9: select into R8!
			},
			AltHomes: make([]irAltHome, 10),
		}
		ir.AltHomes[3] = irAltHome{Kind: irAltHi32, Reg: t2.Reg(R8)}
		e := newTestEmitter(ir, shared.AMD64AVX2|shared.AMD64BMI2)
		e.computeUsesAndFusions()
		if e.fused[6] && e.fused[7] {
			t.Fatalf("compound select fused even though both c0 (remat) and c1 (altHi32) read dest reg R8")
		}
	})

	// Case 2: d == F (needRDXSafe) and both c0 and c1 are irI32Eqz(fused irI32And) -> clobbers RDX, must NOT fuse!
	t.Run("cmpMayClobberRDX_eqz_fused_and", func(t *testing.T) {
		ir := &irFunc{
			RPO: []uint16{0},
			Blocks: []irBlock{{
				ID:       0,
				Nodes:    []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8},
				Term:     irTermReturn,
				TermCond: 8,
			}},
			Nodes: []irNode{
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Block: 0},                              // 0: x
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R9), Block: 0},                              // 1: y (T)
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R10), Block: 0},                             // 2: F (also d!)
				{Op: irI32And, Typ: t2.MtI32, Arg0: 0, Arg1: 1, PhysReg: t2.Reg(R11), Block: 0},          // 3: and0 (pre-fused into eqz0)
				{Op: irI32Eqz, Typ: t2.MtI32, Arg0: 3, PhysReg: t2.Reg(R11), Block: 0},                   // 4: c0 = eqz(and0)
				{Op: irI32And, Typ: t2.MtI32, Arg0: 0, Arg1: 2, PhysReg: t2.Reg(R12), Block: 0},          // 5: and1 (pre-fused into eqz1)
				{Op: irI32Eqz, Typ: t2.MtI32, Arg0: 5, PhysReg: t2.Reg(R12), Block: 0},                   // 6: c1 = eqz(and1)
				{Op: irI32And, Typ: t2.MtI32, Arg0: 4, Arg1: 6, PhysReg: t2.Reg(R11), Block: 0},          // 7: and(c0, c1)
				{Op: irSelect, Typ: t2.MtI32, Arg0: 1, Arg1: 2, Arg2: 7, PhysReg: t2.Reg(R10), Block: 0}, // 8: select(T, F, cond) with d == F!
			},
			Fused: []bool{false, false, false, true, false, true, false, false, false},
		}
		e := newTestEmitter(ir, shared.AMD64AVX2)
		e.computeUsesAndFusions()
		if e.fused[4] && e.fused[6] {
			t.Fatalf("compound select fused even though both c0 and c1 are eqz(fused and) which clobber RDX")
		}
	})
}

// TestBugHuntRailIR_NoFuseCompoundSelectInI32Add covers AMD64-EMIT-6:
// irI32Add must not fuse an irSelect whose condition is a compound-fused and/or
// with elided compares.
func TestBugHuntRailIR_NoFuseCompoundSelectInI32Add(t *testing.T) {
	ir := &irFunc{
		RPO: []uint16{0},
		Blocks: []irBlock{{
			ID:       0,
			Nodes:    []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8},
			Term:     irTermReturn,
			TermCond: 8,
		}},
		Nodes: []irNode{
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Block: 0},                              // 0: a
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R9), Block: 0},                              // 1: b
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 1, Block: 0, Remat: true},                         // 2: 1
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},                         // 3: 0
			{Op: irI32LtS, Typ: t2.MtI32, Arg0: 0, Arg1: 1, PhysReg: t2.Reg(R10), Block: 0},          // 4: c0
			{Op: irI32GtS, Typ: t2.MtI32, Arg0: 0, Arg1: 3, PhysReg: t2.Reg(R11), Block: 0},          // 5: c1
			{Op: irI32And, Typ: t2.MtI32, Arg0: 4, Arg1: 5, PhysReg: t2.Reg(R10), Block: 0},          // 6: cond = and(c0, c1)
			{Op: irSelect, Typ: t2.MtI32, Arg0: 2, Arg1: 3, Arg2: 6, PhysReg: t2.Reg(R12), Block: 0}, // 7: sel = select(1, 0, cond)
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 0, Arg1: 7, PhysReg: t2.Reg(R8), Block: 0},           // 8: add(a, sel)
		},
	}
	e := newTestEmitter(ir, shared.AMD64AVX2)
	e.computeUsesAndFusions()
	if e.fused[4] && e.fused[5] && e.fused[6] && e.fused[7] {
		t.Fatalf("irI32Add fused compound-cond irSelect whose compares c0/c1 were elided")
	}
}

// TestBugHuntRailIR_NoSpillRMWAfterSkipSpillStore covers AMD64-EMIT-7:
// tryEmitSpillRMW must refuse to RMW a stack slot whose operand had its spill store skipped.
func TestBugHuntRailIR_NoSpillRMWAfterSkipSpillStore(t *testing.T) {
	ir := &irFunc{
		Nodes: []irNode{
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.RegNone, HomeSlot: 0},                         // 0: skipped spill in slot 0
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 5, PhysReg: t2.RegNone, HomeSlot: railIRNoSlot}, // 1: const 5
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 0, Arg1: 1, PhysReg: t2.RegNone, HomeSlot: 0},      // 2: add(0, 5) also in slot 0
		},
	}
	e := newTestEmitter(ir, shared.AMD64AVX2)
	e.raxVal = 0
	e.skippedSpillGP = 0
	if e.tryEmitSpillRMW(&ir.Nodes[2], 0, 0x01, true, false) {
		t.Fatalf("tryEmitSpillRMW fired on an unwritten stack slot (skippedSpillGP == 0)")
	}
}

// TestBugHuntRailIR_NonAVXFPSkipSpillStoreArg1 covers AMD64-EMIT-8:
// On non-AVX, emitting f64.sub(A, B) or f64.sub(B, B) when B is cached in XMM0
// (with skipSpillStore / unwritten stack slot) must NOT reload B from [RSP+homeSlot].
func TestBugHuntRailIR_NonAVXFPSkipSpillStoreArg1(t *testing.T) {
	ir := &irFunc{
		Nodes: []irNode{
			{Op: irParam, Typ: t2.MtF64, PhysReg: t2.RegNone, HomeSlot: 0},                    // 0: A (spilled slot 0)
			{Op: irParam, Typ: t2.MtF64, PhysReg: t2.RegNone, HomeSlot: 1},                    // 1: B (unwritten slot 1, in XMM0!)
			{Op: irF64Sub, Typ: t2.MtF64, Arg0: 0, Arg1: 1, PhysReg: t2.RegNone, HomeSlot: 2}, // 2: sub(A, B)
			{Op: irF64Sub, Typ: t2.MtF64, Arg0: 1, Arg1: 1, PhysReg: t2.RegNone, HomeSlot: 2}, // 3: sub(B, B)
		},
	}
	var badLoad0, badLoad1 encamd64.Asm
	badLoad0.FLoadDisp(0, RSP, 32+8, true) // slot 1 -> XMM0
	badLoad1.FLoadDisp(1, RSP, 32+8, true) // slot 1 -> XMM1

	for _, nid := range []uint16{2, 3} {
		e := newTestEmitter(ir, 0) // NO AVX!
		e.fused = make([]bool, len(ir.Nodes))
		e.xmm0Val = 1
		e.curEmitNode = nid
		e.emitNode(nid)
		if bytes.Contains(e.f.a.B, badLoad0.B) || bytes.Contains(e.f.a.B, badLoad1.B) {
			t.Fatalf("non-AVX f64.sub (node %d) reloaded skipSpillStore arg1 from stack slot 1: %x", nid, e.f.a.B)
		}
	}
}

// TestBugHuntRailIR_GlobalInitOnlyWritersExportedWithTable covers RIR-OPT-5:
// When a module has a table, an exported sole writer can be inserted into the
// table by the host and reached via call_indirect, so it must NOT be treated as init-only.
func TestBugHuntRailIR_GlobalInitOnlyWritersExportedWithTable(t *testing.T) {
	m := &wasm.Module{
		Globals: []wasm.Global{
			{Type: wasm.GlobalType{Type: wasm.I32, Mutable: true}},
		},
		Exports: []wasm.Export{
			{Name: "writer", Index: wasm.ExternIdx{Kind: wasm.ExternFunc, Index: 0}},
		},
		Tables: []wasm.Table{
			{Type: wasm.TableType{Ref: wasm.AbsRef(wasm.HeapFunc), Limits: wasm.Limits{Min: 1}}},
		},
	}
	hints := []funcHints{
		{globalStart: 0, globalCount: 1},
		{globalStart: 1, globalCount: 1},
	}
	sparse := []shared.GlobalHint{
		{Index: 0, Written: true},
		{Index: 0, Written: false},
	}
	if w := computeGlobalInitOnlyWriters(m, 1, hints, sparse); w != nil {
		t.Fatalf("expected nil (global not init-only when sole writer is exported and table exists), got %v", w)
	}
	// Without any table, exported sole writer with no imports IS safely init-only.
	m.Tables = nil
	w := computeGlobalInitOnlyWriters(m, 1, hints, sparse)
	if len(w) != 1 || w[0] != 0 {
		t.Fatalf("expected writer[0]==0 when no table exists, got %v", w)
	}
}

// TestBugHuntRailIR_LICMNoSpeculativeLoadFromConditionalPreheader covers RIR-PASS-1:
// RunLICM must NOT hoist a potentially trapping irLoad from a loop header into a
// preheader whose terminator is a conditional branch (irTermBranch).
func TestBugHuntRailIR_LICMNoSpeculativeLoadFromConditionalPreheader(t *testing.T) {
	f := &irFunc{
		HasAnyLoop: true,
		RPO:        []uint16{0, 1, 2},
		Blocks: []irBlock{
			{ID: 0, Nodes: []uint16{0, 1}, Term: irTermBranch, TermCond: 1, Succ0: 1, Succ1: 2},
			{
				ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
				Preds: []uint16{0, 1}, Nodes: []uint16{2, 3},
				Term: irTermBranch, TermCond: 3, Succ0: 1, Succ1: 2,
			},
			{ID: 2, Preds: []uint16{0, 1}, Term: irTermReturn, TermCond: 0},
		},
		Nodes: []irNode{
			{Op: irParam, Typ: t2.MtI32, Block: 0},                                  // 0: ptr (may be OOB!)
			{Op: irParam, Typ: t2.MtI32, Block: 0},                                  // 1: enterLoop
			{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 0, Imm32: 0, Block: 1}, // 2: potentially trapping load!
			{Op: irI32Eqz, Typ: t2.MtI32, Arg0: 2, Block: 1},                        // 3
		},
	}
	f.RunLICM(true, false, 0, nil, false, false, false)
	if f.Nodes[2].Block == 0 {
		t.Fatalf("RunLICM speculatively hoisted trapping irLoad 2 into conditional preheader block 0!")
	}
}

// TestBugHuntRailIR_FoldDominatedBranchesFloatCompareEqz covers RIR-PASS2-2:
// FoldDominatedBranches must check !inner.Op.IsFloatCompare() (not !inner.Typ.IsFloat())
// so eqz(f64.lt(a, b)) is not inverted when folding dominated branches.
func TestBugHuntRailIR_FoldDominatedBranchesFloatCompareEqz(t *testing.T) {
	f := &irFunc{
		RPO: []uint16{0, 1, 2, 3, 4, 5},
		Blocks: []irBlock{
			{ID: 0, Nodes: []uint16{0, 1, 2, 3}, Term: irTermBranch, TermCond: 2, Succ0: 1, Succ1: 4},
			{ID: 1, Preds: []uint16{0}, Term: irTermBranch, TermCond: 3, Succ0: 2, Succ1: 3},
			{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 3},
			{ID: 3, Preds: []uint16{1}, Term: irTermReturn, TermCond: 2},
			{ID: 4, Preds: []uint16{0}, Term: irTermBranch, TermCond: 3, Succ0: 5, Succ1: 2},
			{ID: 5, Preds: []uint16{4}, Term: irTermReturn, TermCond: 3},
		},
		Nodes: []irNode{
			{Op: irParam, Typ: t2.MtF64, Block: 0},                   // 0: a
			{Op: irParam, Typ: t2.MtF64, Block: 0},                   // 1: b
			{Op: irF64Lt, Typ: t2.MtI32, Arg0: 0, Arg1: 1, Block: 0}, // 2: a < b (float compare, Typ==MtI32!)
			{Op: irI32Eqz, Typ: t2.MtI32, Arg0: 2, Block: 0},         // 3: eqz(a < b)
		},
	}
	f.FoldDominatedBranches()
	if f.Blocks[1].Term != irTermJump || f.Blocks[1].Succ0 != 3 {
		t.Fatalf("block 1 folded to Term=%v Succ0=%d, want irTermJump to block 3",
			f.Blocks[1].Term, f.Blocks[1].Succ0)
	}
	if f.Blocks[4].Term != irTermJump || f.Blocks[4].Succ0 != 5 {
		t.Fatalf("block 4 folded to Term=%v Succ0=%d, want irTermJump to block 5",
			f.Blocks[4].Term, f.Blocks[4].Succ0)
	}
}

// TestBugHuntRailIR_ThreadConstBranchEdgesHoistsConstsAndPrunesPreds covers RIR-PASS2-3,4:
// When all incoming edges to merge block M are threaded away (p.InCount == 0):
// 1. Live constants in M must be hoisted to block 0 so downstream uses remain dominated.
// 2. M must be pruned from origSucc0/origSucc1 .Preds and .Phis.
func TestBugHuntRailIR_ThreadConstBranchEdgesHoistsConstsAndPrunesPreds(t *testing.T) {
	f := &irFunc{
		RPO: []uint16{0, 1, 2, 3, 4, 5},
		Blocks: []irBlock{
			{ID: 0, Nodes: []uint16{0}, Term: irTermBranch, TermCond: 0, Succ0: 1, Succ1: 2},
			{ID: 1, Preds: []uint16{0}, Nodes: []uint16{1}, Term: irTermJump, Succ0: 3, Succ1: railIRNoBlock},
			{ID: 2, Preds: []uint16{0}, Nodes: []uint16{2}, Term: irTermJump, Succ0: 3, Succ1: railIRNoBlock},
			{ID: 3, Preds: []uint16{1, 2}, Phis: []uint16{3}, Nodes: []uint16{4}, Term: irTermBranch, TermCond: 3, Succ0: 4, Succ1: 5},
			{ID: 4, Preds: []uint16{3}, Phis: []uint16{5}, Nodes: []uint16{6}, Term: irTermReturn, TermCond: 6},
			{ID: 5, Preds: []uint16{3}, Term: irTermReturn, TermCond: 0},
		},
		Nodes: []irNode{
			{Op: irParam, Typ: t2.MtI32, Block: 0},                               // 0: cond
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 1, Block: 1, Remat: true},     // 1: true
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 2, Remat: true},     // 2: false
			{Op: irPhi, Typ: t2.MtI32, Arg0: 0, Block: 3},                        // 3: M's branch phi
			{Op: irConstI64, Typ: t2.MtI64, Imm64: 0x123456789abcdef0, Block: 3}, // 4: live const in M used by block 4!
			{Op: irPhi, Typ: t2.MtI32, Arg0: 1, Block: 4},                        // 5: phi in succ0 (block 4)
			{Op: irI32WrapI64, Typ: t2.MtI32, Arg0: 4, Block: 4},                 // 6: uses const 4 from M!
		},
		Phis: []irPhiDesc{
			{ValID: 3, Typ: t2.MtI32, Block: 3, InStart: 0, InCount: 2, InCap: 2},
			{ValID: 5, Typ: t2.MtI32, Block: 4, InStart: 2, InCount: 1, InCap: 2},
		},
		PhiInputs: []irPhiInput{
			{Pred: 1, Val: 1}, {Pred: 2, Val: 2},
			{Pred: 3, Val: 0}, {},
		},
	}
	if !f.ThreadConstBranchEdges(false) {
		t.Fatalf("expected ThreadConstBranchEdges to thread both constant edges out of block 3")
	}
	if f.Nodes[4].Block != 0 {
		t.Fatalf("const node 4 still in block %d, want block 0", f.Nodes[4].Block)
	}
	for _, bid := range []uint16{4, 5} {
		for _, pr := range f.Blocks[bid].Preds {
			if pr == 3 {
				t.Fatalf("dead block 3 still present in block %d Preds: %v", bid, f.Blocks[bid].Preds)
			}
		}
	}
	p4 := &f.Phis[f.Nodes[5].Arg0]
	for k := uint16(0); k < p4.InCount; k++ {
		if f.PhiInputs[p4.InStart+uint32(k)].Pred == 3 {
			t.Fatalf("dead block 3 still present in block 4 phi inputs")
		}
	}
}

// TestBugHuntRailIR_SIMDCopy3PhiCountdownNonZeroLimit covers VEC-1:
// 3-Phi countdown to non-zero limit must compute cnt - lim (not lim - cnt).
func TestBugHuntRailIR_SIMDCopy3PhiCountdownNonZeroLimit(t *testing.T) {
	f := &irFunc{
		HasAnyLoop: true,
		RPO:        []uint16{0, 1, 2},
		Blocks: []irBlock{
			{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4, 5}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
			{
				ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
				Preds: []uint16{0, 1}, Phis: []uint16{6, 7, 8},
				Nodes: []uint16{9, 10, 11, 12, 13, 14}, Term: irTermBranch, TermCond: 14, Succ0: 1, Succ1: 2,
			},
			{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 8},
		},
		Nodes: []irNode{
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Block: 0},                         // 0: src0
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R9), Block: 0},                         // 1: dst0
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R10), Block: 0},                        // 2: cnt0
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 10, Block: 0, Remat: true},                   // 3: lim = 10
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 0, Remat: true},                    // 4: 4
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 1, Block: 0, Remat: true},                    // 5: 1
			{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Arg0: 0, Block: 1},                  // 6: src
			{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R9), Arg0: 1, Block: 1},                  // 7: dst
			{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R10), Arg0: 2, Block: 1},                 // 8: cnt
			{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 6, PhysReg: t2.Reg(R11), Block: 1}, // 9: load(src)
			{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 7, Arg1: 9, Block: 1},            // 10: store(dst, v)
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 6, Arg1: 4, PhysReg: t2.Reg(R8), Block: 1},      // 11: src + 4
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 7, Arg1: 4, PhysReg: t2.Reg(R9), Block: 1},      // 12: dst + 4
			{Op: irI32Sub, Typ: t2.MtI32, Arg0: 8, Arg1: 5, PhysReg: t2.Reg(R10), Block: 1},     // 13: cnt - 1
			{Op: irI32Ne, Typ: t2.MtI32, Arg0: 13, Arg1: 3, PhysReg: t2.Reg(R11), Block: 1},     // 14: (cnt - 1) != 10
		},
		Phis: []irPhiDesc{
			{ValID: 6, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2},
			{ValID: 7, Typ: t2.MtI32, Block: 1, InStart: 2, InCount: 2, InCap: 2},
			{ValID: 8, Typ: t2.MtI32, Block: 1, InStart: 4, InCount: 2, InCap: 2},
		},
		PhiInputs: []irPhiInput{
			{Pred: 0, Val: 0}, {Pred: 1, Val: 11},
			{Pred: 0, Val: 1}, {Pred: 1, Val: 12},
			{Pred: 0, Val: 2}, {Pred: 1, Val: 13},
		},
	}
	plan, ok := (zColdSIMD{}).matchSIMDCopyLoop(f, 1)
	if !ok || !plan.hasSeparatePtrs || plan.step != -1 || plan.isCountDn {
		t.Fatalf("expected 3-Phi countdown non-zero limit plan, got ok=%v plan=%+v", ok, plan)
	}
	e := newTestEmitter(f, shared.AMD64AVX2)
	off := newTestVecEmitter(e).tryEmitSIMDCopyPreLoop(1)
	if off < 0 {
		t.Fatalf("tryEmitSIMDCopyPreLoop returned -1")
	}
	var wantSeq, wrongSeq encamd64.Asm
	wantSeq.MovRegReg32(RAX, R10)
	wantSeq.AluRI(5, RAX, 10, false)
	wrongSeq.MovImm32(RAX, 10)
	wrongSeq.AluRR(0x29, RAX, R10, false)
	if !bytes.Contains(e.f.a.B, wantSeq.B) {
		t.Fatalf("expected cnt - lim (`mov eax, r10d; sub eax, 10`) in emitted pre-loop")
	}
	if bytes.Contains(e.f.a.B, wrongSeq.B) {
		t.Fatalf("emitted buggy lim - cnt (`mov eax, 10; sub eax, r10d`) in pre-loop!")
	}
}

// TestBugHuntRailIR_SIMDFillFixes covers VEC-2, VEC2-3, and VEC2-11:
// 1. VEC-2: memarg.offset (imm32) is kept separate from wrapping addConst.
// 2. VEC2-3: Invalid iterBytes/absStep bails BEFORE emitting any bytes into a.B.
// 3. VEC2-11: Countdown jSmallFill writes high-to-low (top-down), not bottom-up.
func TestBugHuntRailIR_SIMDFillFixes(t *testing.T) {
	// Subtest 1 (VEC-2): store(add(i, 0xFFFFFFFC), offset=4, 0) must keep addConst=0xFFFFFFFC and memOff=4!
	t.Run("vec2_separate_memOff", func(t *testing.T) {
		f := &irFunc{
			HasAnyLoop: true,
			RPO:        []uint16{0, 1, 2},
			Blocks: []irBlock{
				{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
				{
					ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
					Preds: []uint16{0, 1}, Phis: []uint16{5},
					Nodes: []uint16{6, 7, 8, 9}, Term: irTermBranch, TermCond: 9, Succ0: 1, Succ1: 2,
				},
				{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 5},
			},
			Nodes: []irNode{
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},                   // 0: 0
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 0, Remat: true},                   // 1: 4
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0xFFFFFFFC, Block: 0, Remat: true},          // 2: -4
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R9), Block: 0},                        // 3: lim
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},                   // 4: fillVal=0
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Arg0: 0, Block: 1},                 // 5: i
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 5, Arg1: 2, Block: 1},                          // 6: i + 0xFFFFFFFC
				{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 6, Arg1: 4, Imm32: 4, Block: 1}, // 7: store(i-4, off=4, 0)
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 5, Arg1: 1, Block: 1},                          // 8: i + 4
				{Op: irI32LtU, Typ: t2.MtI32, Arg0: 8, Arg1: 3, Block: 1},                          // 9: i+4 < lim
			},
			Phis:      []irPhiDesc{{ValID: 5, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2}},
			PhiInputs: []irPhiInput{{Pred: 0, Val: 0}, {Pred: 1, Val: 8}},
		}
		plan, ok := (zColdSIMD{}).matchSIMDConstFillLoop(f, 1)
		if !ok {
			t.Fatalf("expected matchSIMDConstFillLoop to match")
		}
		if plan.addConst != 0xFFFFFFFC || plan.memOff != 4 {
			t.Fatalf("expected addConst=0xFFFFFFFC memOff=4 (kept separate!), got addConst=%#x memOff=%#x", plan.addConst, plan.memOff)
		}
	})

	// Subtest 2 (VEC2-11): Countdown byte fill emits top-down stores in jSmallFill!
	t.Run("vec2_11_countdown_small_fill_top_down", func(t *testing.T) {
		f := &irFunc{
			HasAnyLoop: true,
			RPO:        []uint16{0, 1, 2},
			Blocks: []irBlock{
				{ID: 0, Nodes: []uint16{0, 1, 2}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
				{
					ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
					Preds: []uint16{0, 1}, Phis: []uint16{3},
					Nodes: []uint16{4, 5}, Term: irTermBranch, TermCond: 4, Succ0: 1, Succ1: 2,
				},
				{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 3},
			},
			Nodes: []irNode{
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Block: 0},                    // 0: n
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 1, Block: 0, Remat: true},               // 1: 1
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},               // 2: 0
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Arg0: 0, Block: 1},             // 3: i
				{Op: irI32Sub, Typ: t2.MtI32, Arg0: 3, Arg1: 1, PhysReg: t2.Reg(R8), Block: 1}, // 4: i - 1
				{Op: irStore, Typ: t2.MtNone, Sub: irMemI8U, Arg0: 4, Arg1: 2, Block: 1},       // 5: store8(i-1, 0)
			},
			Phis:      []irPhiDesc{{ValID: 3, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2}},
			PhiInputs: []irPhiInput{{Pred: 0, Val: 0}, {Pred: 1, Val: 4}},
		}
		e := newTestEmitter(f, shared.AMD64AVX2)
		if off := newTestVecEmitter(e).tryEmitSIMDConstFillPreLoop(1); off < 0 {
			t.Fatalf("expected tryEmitSIMDConstFillPreLoop to emit countdown byte fill")
		}
		var topDown16 encamd64.Asm
		topDown16.AluRI(5, RAX, 16, false)
		topDown16.Add64(RDX, RAX)
		topDown16.MovdquStoreDisp(RDX, 0, 0)
		topDown16.AluRR(0x29, RDX, RAX, true)
		topDown16.MovdquStoreDisp(RDX, 0, 0)
		if !bytes.Contains(e.f.a.B, topDown16.B) {
			t.Fatalf("expected top-down 16..31B countdown small fill sequence in emitted bytes")
		}
	})

	// Subtest 3 (VEC2-3): tryEmitSIMDConstFillPreLoop leaves ZERO orphan bytes in a.B when bailing.
	t.Run("vec2_3_no_orphan_bytes_on_bail", func(t *testing.T) {
		f := &irFunc{
			HasAnyLoop: true,
			RPO:        []uint16{0, 1, 2},
			Blocks: []irBlock{
				{ID: 0, Nodes: []uint16{0, 1, 2, 3}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
				{
					ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
					Preds: []uint16{0, 1}, Phis: []uint16{4},
					Nodes: []uint16{5, 6, 7}, Term: irTermBranch, TermCond: 7, Succ0: 1, Succ1: 2,
				},
				{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 4},
			},
			Nodes: []irNode{
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},         // 0: 0
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 0, Remat: true},         // 1: step=4
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R9), Block: 0},              // 2: lim
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},         // 3: 0
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.RegNone, Arg0: 0, Block: 1},       // 4: spilled phi -> bail!
				{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 4, Arg1: 3, Block: 1}, // 5
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 4, Arg1: 1, Block: 1},                // 6
				{Op: irI32LtU, Typ: t2.MtI32, Arg0: 6, Arg1: 2, Block: 1},                // 7
			},
			Phis:      []irPhiDesc{{ValID: 4, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2}},
			PhiInputs: []irPhiInput{{Pred: 0, Val: 0}, {Pred: 1, Val: 6}},
		}
		e := newTestEmitter(f, shared.AMD64AVX2)
		if off := newTestVecEmitter(e).tryEmitSIMDConstFillPreLoop(1); off != -1 {
			t.Fatalf("expected bail (-1), got %d", off)
		}
		if e.f.a.Len() != 0 {
			t.Fatalf("tryEmitSIMDConstFillPreLoop left %d orphan bytes on bail!", e.f.a.Len())
		}
	})
}

// TestBugHuntRailIR_SIMDReduceDAGFixes covers VEC-2, VEC-3, VEC2-2, and VEC2-9.
func TestBugHuntRailIR_SIMDReduceDAGFixes(t *testing.T) {
	// Subtest 1 (VEC-3): select(expr, acc, and(cmp(expr, acc), guard)) must set condBit0=true!
	t.Run("vec3_and_guard_uses_bit0", func(t *testing.T) {
		f := &irFunc{
			HasAnyLoop: true,
			RPO:        []uint16{0, 1, 2},
			Blocks: []irBlock{
				{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
				{
					ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
					Preds: []uint16{0, 1}, Phis: []uint16{5, 6},
					Nodes: []uint16{7, 8, 9, 10, 11, 12, 14, 15, 13}, Term: irTermBranch, TermCond: 13, Succ0: 1, Succ1: 2,
				},
				{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 6},
			},
			Nodes: []irNode{
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Block: 0},         // 0: baseA
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R9), Block: 0},         // 1: baseG
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R10), Block: 0},        // 2: lim
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},    // 3: 0
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 0, Remat: true},    // 4: 4
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R11), Arg0: 0, Block: 1}, // 5: i (step +4)
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R12), Arg0: 1, Block: 1}, // 6: acc (min)
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 0, Arg1: 5, Block: 1},           // 7: baseA + i
				{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 7, Block: 1},       // 8: expr = load(baseA + i)
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 1, Arg1: 5, Block: 1},           // 9: baseG + i
				{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 9, Block: 1},       // 10: guard = load(baseG + i)
				{Op: irI32LtS, Typ: t2.MtI32, Arg0: 8, Arg1: 6, Block: 1},           // 11: cmp = expr <s acc
				{Op: irI32And, Typ: t2.MtI32, Arg0: 11, Arg1: 10, Block: 1},         // 12: and(cmp, guard)
				{Op: irI32LtU, Typ: t2.MtI32, Arg0: 15, Arg1: 2, Block: 1},          // 13
				{Op: irSelect, Typ: t2.MtI32, Arg0: 8, Arg1: 6, Arg2: 12, Block: 1}, // 14: select(expr, acc, and(cmp, guard))
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 5, Arg1: 4, Block: 1},           // 15: i + 4
			},
			Phis: []irPhiDesc{
				{ValID: 5, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2},
				{ValID: 6, Typ: t2.MtI32, Block: 1, InStart: 2, InCount: 2, InCap: 2},
			},
			PhiInputs: []irPhiInput{
				{Pred: 0, Val: 3}, {Pred: 1, Val: 15},
				{Pred: 0, Val: 3}, {Pred: 1, Val: 14},
			},
		}
		plan, ok := (zColdSIMD{}).matchSIMDReduceDAGLoop(f, 1)
		if !ok {
			t.Fatalf("expected matchSIMDReduceDAGLoop to match guarded min reduction")
		}
		if !plan.accs[0].condBit0 {
			t.Fatalf("expected plan.accs[0].condBit0 == true for and(cmp, guard)")
		}
	})

	// Subtest 2 (VEC2-9): Live OOB load outside DAG must cause matchSIMDReduceDAGLoop to reject!
	t.Run("vec2_9_reject_unreached_load", func(t *testing.T) {
		f := &irFunc{
			HasAnyLoop: true,
			RPO:        []uint16{0, 1, 2},
			Blocks: []irBlock{
				{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
				{
					ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
					Preds: []uint16{0, 1}, Phis: []uint16{5, 6},
					Nodes: []uint16{7, 8, 9, 10, 11, 12}, Term: irTermBranch, TermCond: 12, Succ0: 1, Succ1: 2,
				},
				{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 6},
			},
			Nodes: []irNode{
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Block: 0},         // 0: baseA
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R9), Block: 0},         // 1: badAddr (may OOB!)
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R10), Block: 0},        // 2: lim
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},    // 3: 0
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 0, Remat: true},    // 4: 4
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R11), Arg0: 0, Block: 1}, // 5: i
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R12), Arg0: 1, Block: 1}, // 6: acc
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 0, Arg1: 5, Block: 1},           // 7: baseA + i
				{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 7, Block: 1},       // 8: load(baseA + i) (in DAG)
				{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 1, Block: 1},       // 9: UNUSED live OOB load outside DAG!
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 6, Arg1: 8, Block: 1},           // 10: acc + load
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 5, Arg1: 4, Block: 1},           // 11: i + 4
				{Op: irI32LtU, Typ: t2.MtI32, Arg0: 11, Arg1: 2, Block: 1},          // 12: i+4 < lim
			},
			Phis: []irPhiDesc{
				{ValID: 5, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2},
				{ValID: 6, Typ: t2.MtI32, Block: 1, InStart: 2, InCount: 2, InCap: 2},
			},
			PhiInputs: []irPhiInput{
				{Pred: 0, Val: 3}, {Pred: 1, Val: 11},
				{Pred: 0, Val: 3}, {Pred: 1, Val: 10},
			},
		}
		if _, ok := (zColdSIMD{}).matchSIMDReduceDAGLoop(f, 1); ok {
			t.Fatalf("matchSIMDReduceDAGLoop accepted loop with live OOB irLoad 9 outside the reduction DAG")
		}
	})

	// Subtest 3 (VEC2-2): ptrReg must not clobber trap guard boundNode.PhysReg!
	t.Run("vec2_2_ptrReg_preserves_trap_bound_reg", func(t *testing.T) {
		f := &irFunc{
			HasAnyLoop: true,
			RPO:        []uint16{0, 1, 2, 3, 4},
			Blocks: []irBlock{
				{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4, 5}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
				{
					ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 2,
					Preds: []uint16{0, 2}, Phis: []uint16{6, 7},
					Nodes: []uint16{8}, Term: irTermBranch, TermCond: 8, Succ0: 2, Succ1: 4,
				},
				{ID: 2, LoopDepth: 1, Preds: []uint16{1}, Nodes: []uint16{9, 10, 11, 12, 13, 14, 15, 16}, Term: irTermBranch, TermCond: 16, Succ0: 1, Succ1: 3},
				{ID: 3, Preds: []uint16{2}, Term: irTermReturn, TermCond: 7},
				{ID: 4, Preds: []uint16{1}, Term: irTermTrap},
			},
			Nodes: []irNode{
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R11), Block: 0},        // 0: baseA
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R12), Block: 0},        // 1: baseB
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R13), Block: 0},        // 2: lim
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Block: 0},         // 3: bound (in R8!)
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},    // 4: 0
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 0, Remat: true},    // 5: 4
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R14), Arg0: 0, Block: 1}, // 6: i
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R15), Arg0: 1, Block: 1}, // 7: acc
				{Op: irI32LtU, Typ: t2.MtI32, Arg0: 6, Arg1: 3, Block: 1},           // 8: guard: i <u bound (R8)
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 0, Arg1: 6, Block: 2},           // 9: baseA + i
				{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 9, Block: 2},       // 10: a[i]
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 1, Arg1: 6, Block: 2},           // 11: baseB + i
				{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 11, Block: 2},      // 12: b[i]
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 10, Arg1: 12, Block: 2},         // 13: a[i] + b[i]
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 7, Arg1: 13, Block: 2},          // 14: acc + (a[i] + b[i])
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 6, Arg1: 5, Block: 2},           // 15: i + 4
				{Op: irI32LtU, Typ: t2.MtI32, Arg0: 15, Arg1: 2, Block: 2},          // 16: i+4 <u lim
			},
			Phis: []irPhiDesc{
				{ValID: 6, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2},
				{ValID: 7, Typ: t2.MtI32, Block: 1, InStart: 2, InCount: 2, InCap: 2},
			},
			PhiInputs: []irPhiInput{
				{Pred: 0, Val: 4}, {Pred: 2, Val: 15},
				{Pred: 0, Val: 4}, {Pred: 2, Val: 14},
			},
		}
		f.Blocks[1].LoopLiveGP = t2.RegMask(1<<uint(RCX)) | t2.RegMask(1<<uint(R11)) | t2.RegMask(1<<uint(R12)) | t2.RegMask(1<<uint(R13)) | t2.RegMask(1<<uint(R14)) | t2.RegMask(1<<uint(R15))
		e := newTestEmitter(f, shared.AMD64AVX2)
		if off := newTestVecEmitter(e).tryEmitSIMDReduceDAGPreLoop(1); off < 0 {
			t.Fatalf("expected tryEmitSIMDReduceDAGPreLoop to succeed")
		}
		if e.ir.SIMDClobGP.Has(t2.Reg(R8)) {
			t.Fatalf("tryEmitSIMDReduceDAGPreLoop clobbered trap guard boundNode reg R8 as a source ptrReg!")
		}
	})

	// Subtest 4 (VEC-2): 2x pre-unrolled reduction must NOT treat add(i, 0xFFFFFFFC)+off=4 as shifted from i+off=0!
	t.Run("vec2_no_wrap_vs_memOff_shift_match", func(t *testing.T) {
		f := &irFunc{
			HasAnyLoop: true,
			RPO:        []uint16{0, 1, 2},
			Blocks: []irBlock{
				{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
				{
					ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
					Preds: []uint16{0, 1}, Phis: []uint16{5, 6},
					Nodes: []uint16{7, 8, 9, 10, 11, 12, 13}, Term: irTermBranch, TermCond: 13, Succ0: 1, Succ1: 2,
				},
				{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 6},
			},
			Nodes: []irNode{
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Block: 0},                    // 0: lim
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},               // 1: 0
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 8, Block: 0, Remat: true},               // 2: step=8
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0xFFFFFFFC, Block: 0, Remat: true},      // 3: -4
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 0, Remat: true},               // 4: 4
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R9), Arg0: 0, Block: 1},             // 5: i
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R10), Arg0: 1, Block: 1},            // 6: acc
				{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 5, Imm32: 0, Block: 1},        // 7: load(i, off=0)
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 5, Arg1: 3, Block: 1},                      // 8: add(i, 0xFFFFFFFC)
				{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 8, Imm32: 8, Block: 1},        // 9: load(i-4, off=8)
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 6, Arg1: 7, Block: 1},                      // 10: acc + ld0
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 10, Arg1: 9, Block: 1},                     // 11: acc + ld0 + ld1
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 5, Arg1: 2, PhysReg: t2.Reg(R9), Block: 1}, // 12: i + 8
				{Op: irI32LtU, Typ: t2.MtI32, Arg0: 12, Arg1: 0, Block: 1},                     // 13: i+8 < lim
			},
			Phis: []irPhiDesc{
				{ValID: 5, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2},
				{ValID: 6, Typ: t2.MtI32, Block: 1, InStart: 2, InCount: 2, InCap: 2},
			},
			PhiInputs: []irPhiInput{
				{Pred: 0, Val: 1}, {Pred: 1, Val: 12},
				{Pred: 0, Val: 1}, {Pred: 1, Val: 11},
			},
		}
		if _, ok := (zColdSIMD{}).matchSIMDReduceDAGLoop(f, 1); ok {
			t.Fatalf("matchSIMDReduceDAGLoop equated wrapping add(i, -4)+off=8 with non-wrapping i+off=4")
		}
	})
}

// TestBugHuntRailIR_SIMDMapFixes covers VEC-4, VEC-5, and SHARED-MAP-1..5.
func TestBugHuntRailIR_SIMDMapFixes(t *testing.T) {
	// Subtest 1 (SHARED-MAP-1): multi-block twoBlock loop where hdr has an impure op (irLoad) must be rejected!
	t.Run("shared_map_1_twoblock_hdr_side_effect", func(t *testing.T) {
		f := &irFunc{
			HasAnyLoop: true,
			RPO:        []uint16{0, 1, 2, 3, 4},
			Blocks: []irBlock{
				{ID: 0, Nodes: []uint16{0, 1, 2, 3}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
				{
					ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 3,
					Preds: []uint16{0, 3}, Phis: []uint16{4},
					Nodes: []uint16{5, 6}, Term: irTermBranch, TermCond: 6, Succ0: 2, Succ1: 4,
				},
				{ID: 2, LoopDepth: 1, Preds: []uint16{1}, Nodes: []uint16{7, 8}, Term: irTermJump, Succ0: 3, Succ1: railIRNoBlock},
				{ID: 3, LoopDepth: 1, Preds: []uint16{2}, Nodes: []uint16{9}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
				{ID: 4, Preds: []uint16{1}, Term: irTermReturn, TermCond: 4},
			},
			Nodes: []irNode{
				{Op: irParam, Typ: t2.MtI32, Block: 0},                                   // 0: base
				{Op: irParam, Typ: t2.MtI32, Block: 0},                                   // 1: lim
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},         // 2: 0
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 0, Remat: true},         // 3: 4
				{Op: irPhi, Typ: t2.MtI32, Arg0: 0, Block: 1},                            // 4: i
				{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 0, Block: 1},            // 5: IMPURE load in hdr!
				{Op: irI32LtU, Typ: t2.MtI32, Arg0: 4, Arg1: 1, Block: 1},                // 6: i < lim
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 0, Arg1: 4, Block: 2},                // 7: base + i
				{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 7, Arg1: 4, Block: 2}, // 8: store(base+i, i)
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 4, Arg1: 3, Block: 3},                // 9: i + 4
			},
			Phis:      []irPhiDesc{{ValID: 4, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2}},
			PhiInputs: []irPhiInput{{Pred: 0, Val: 2}, {Pred: 3, Val: 9}},
		}
		var plan simdMapPlan
		if (zColdSIMD{}).matchSIMDMapLoop(f, 1, &plan) {
			t.Fatalf("matchSIMDMapLoop accepted multi-block twoBlock loop whose hdr contains an impure irLoad")
		}
	})

	// Subtest 2 (SHARED-MAP-2): diamond termCond depending on accPhi must be rejected!
	t.Run("shared_map_2_diamond_termCond_depends_on_acc", func(t *testing.T) {
		f := &irFunc{
			HasAnyLoop: true,
			RPO:        []uint16{0, 1, 2, 3, 4, 5},
			Blocks: []irBlock{
				{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
				{
					ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 4,
					Preds: []uint16{0, 4}, Phis: []uint16{5, 6},
					Nodes: []uint16{7}, Term: irTermBranch, TermCond: 7, Succ0: 2, Succ1: 3,
				},
				{ID: 2, LoopDepth: 1, Preds: []uint16{1}, Nodes: []uint16{8}, Term: irTermJump, Succ0: 4, Succ1: railIRNoBlock},
				{ID: 3, LoopDepth: 1, Preds: []uint16{1}, Nodes: []uint16{9}, Term: irTermJump, Succ0: 4, Succ1: railIRNoBlock},
				{
					ID: 4, LoopDepth: 1, Preds: []uint16{2, 3}, Phis: []uint16{10},
					Nodes: []uint16{11, 12}, Term: irTermBranch, TermCond: 12, Succ0: 1, Succ1: 5,
				},
				{ID: 5, Preds: []uint16{4}, Term: irTermReturn, TermCond: 6},
			},
			Nodes: []irNode{
				{Op: irParam, Typ: t2.MtI32, Block: 0},                           // 0: lim
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true}, // 1: 0
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 1, Block: 0, Remat: true}, // 2: 1
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 2, Block: 0, Remat: true}, // 3: 2
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 5, Block: 0, Remat: true}, // 4: 5
				{Op: irPhi, Typ: t2.MtI32, Arg0: 0, Block: 1},                    // 5: i
				{Op: irPhi, Typ: t2.MtI32, Arg0: 1, Block: 1},                    // 6: acc
				{Op: irI32GtS, Typ: t2.MtI32, Arg0: 6, Arg1: 4, Block: 1},        // 7: diamond termCond: acc > 5!
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 6, Arg1: 2, Block: 2},        // 8: acc + 1
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 6, Arg1: 3, Block: 3},        // 9: acc + 2
				{Op: irPhi, Typ: t2.MtI32, Arg0: 2, Block: 4},                    // 10: merge phi(acc+1, acc+2)
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 5, Arg1: 2, Block: 4},        // 11: i + 1
				{Op: irI32LtU, Typ: t2.MtI32, Arg0: 11, Arg1: 0, Block: 4},       // 12: i+1 < lim
			},
			Phis: []irPhiDesc{
				{ValID: 5, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2},
				{ValID: 6, Typ: t2.MtI32, Block: 1, InStart: 2, InCount: 2, InCap: 2},
				{ValID: 10, Typ: t2.MtI32, Block: 4, InStart: 4, InCount: 2, InCap: 2},
			},
			PhiInputs: []irPhiInput{
				{Pred: 0, Val: 1}, {Pred: 4, Val: 11},
				{Pred: 0, Val: 1}, {Pred: 4, Val: 10},
				{Pred: 2, Val: 8}, {Pred: 3, Val: 9},
			},
		}
		var plan simdMapPlan
		if (zColdSIMD{}).matchSIMDMapLoop(f, 1, &plan) {
			t.Fatalf("matchSIMDMapLoop accepted non-linear acc recurrence whose diamond termCond depends on acc")
		}
	})

	// Subtest 3 (SHARED-MAP-4): 2x preUnroll where both lanes store unshifted `i` must be rejected!
	t.Run("shared_map_4_preUnroll_unshifted_phi_rejected", func(t *testing.T) {
		f := &irFunc{
			HasAnyLoop: true,
			RPO:        []uint16{0, 1, 2},
			Blocks: []irBlock{
				{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
				{
					ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
					Preds: []uint16{0, 1}, Phis: []uint16{5},
					Nodes: []uint16{6, 7, 8, 9, 10, 11}, Term: irTermBranch, TermCond: 11, Succ0: 1, Succ1: 2,
				},
				{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 5},
			},
			Nodes: []irNode{
				{Op: irParam, Typ: t2.MtI32, Block: 0},                                             // 0: base
				{Op: irParam, Typ: t2.MtI32, Block: 0},                                             // 1: lim
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},                   // 2: 0
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 2, Block: 0, Remat: true},                   // 3: step=2
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 1, Block: 0, Remat: true},                   // 4: 1
				{Op: irPhi, Typ: t2.MtI32, Arg0: 0, Block: 1},                                      // 5: i
				{Op: irI32Shl, Typ: t2.MtI32, Arg0: 5, Arg1: 3, Block: 1},                          // 6: i << 2
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 0, Arg1: 6, Block: 1},                          // 7: base + i*4
				{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 7, Arg1: 5, Imm32: 0, Block: 1}, // 8: dst[i] = i
				{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 7, Arg1: 5, Imm32: 4, Block: 1}, // 9: dst[i+1] = i (NOT i+1!)
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 5, Arg1: 3, Block: 1},                          // 10: i + 2
				{Op: irI32LtU, Typ: t2.MtI32, Arg0: 10, Arg1: 1, Block: 1},                         // 11: i+2 < lim
			},
			Phis:      []irPhiDesc{{ValID: 5, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2}},
			PhiInputs: []irPhiInput{{Pred: 0, Val: 2}, {Pred: 1, Val: 10}},
		}
		var plan simdMapPlan
		if (zColdSIMD{}).matchSIMDMapLoop(f, 1, &plan) {
			t.Fatalf("matchSIMDMapLoop falsely matched 2x preUnroll where lane 1 stored unshifted i (irPhi.Arg0 bug)")
		}
	})

	// Subtest 4 (SHARED-MAP-5 & VEC-4): Post-store load from same stream must reject cleanly with zero bytes emitted!
	t.Run("shared_map_5_and_vec4_post_store_load_no_orphan_bytes", func(t *testing.T) {
		f := &irFunc{
			HasAnyLoop: true,
			RPO:        []uint16{0, 1, 2},
			Blocks: []irBlock{
				{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
				{
					ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
					Preds: []uint16{0, 1}, Phis: []uint16{5, 6},
					Nodes: []uint16{7, 8, 9, 10, 11, 12, 13, 14}, Term: irTermBranch, TermCond: 14, Succ0: 1, Succ1: 2,
				},
				{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 6},
			},
			Nodes: []irNode{
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Block: 0},              // 0: dst
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R9), Block: 0},              // 1: src
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R10), Block: 0},             // 2: lim
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},         // 3: 0
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 0, Remat: true},         // 4: 4
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R11), Arg0: 0, Block: 1},      // 5: i
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R12), Arg0: 1, Block: 1},      // 6: acc
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 1, Arg1: 5, Block: 1},                // 7: src + i
				{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 7, Block: 1},            // 8: v = src[i]
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 0, Arg1: 5, Block: 1},                // 9: dst + i
				{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 9, Arg1: 8, Block: 1}, // 10: dst[i] = v (STORE FIRST!)
				{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 9, Block: 1},            // 11: POST-STORE load of dst[i]!
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 6, Arg1: 11, Block: 1},               // 12: acc += dst[i]
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 5, Arg1: 4, Block: 1},                // 13: i + 4
				{Op: irI32LtU, Typ: t2.MtI32, Arg0: 13, Arg1: 2, Block: 1},               // 14: i+4 < lim
			},
			Phis: []irPhiDesc{
				{ValID: 5, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2},
				{ValID: 6, Typ: t2.MtI32, Block: 1, InStart: 2, InCount: 2, InCap: 2},
			},
			PhiInputs: []irPhiInput{
				{Pred: 0, Val: 3}, {Pred: 1, Val: 13},
				{Pred: 0, Val: 3}, {Pred: 1, Val: 12},
			},
		}
		e := newTestEmitter(f, shared.AMD64AVX2)
		before := e.f.a.Len()
		if off := newTestVecEmitter(e).tryEmitSIMDMapPreLoop(1); off >= 0 {
			t.Fatalf("tryEmitSIMDMapPreLoop vectorized loop with post-store load on the exact same stream!")
		}
		if e.f.a.Len() != before {
			t.Fatalf("tryEmitSIMDMapPreLoop left %d orphan bytes in a.B after returning -1", e.f.a.Len()-before)
		}
	})

	// Subtest 5 (VEC-5): delayYMM, hTmp, and XMM0 must be recorded in e.ir.SIMDClobFP!
	t.Run("vec5_simdClobFP_includes_delay_hTmp_xmm0", func(t *testing.T) {
		f := &irFunc{
			HasAnyLoop: true,
			RPO:        []uint16{0, 1, 2},
			Blocks: []irBlock{
				{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
				{
					ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
					Preds: []uint16{0, 1}, Phis: []uint16{5, 6, 7},
					Nodes: []uint16{8, 9, 10, 11, 12, 13, 14, 15}, Term: irTermBranch, TermCond: 15, Succ0: 1, Succ1: 2,
				},
				{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 6},
			},
			Nodes: []irNode{
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Block: 0},                // 0: src
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R9), Block: 0},                // 1: dst
				{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R10), Block: 0},               // 2: lim
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},           // 3: 0
				{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 0, Remat: true},           // 4: 4
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R11), Arg0: 0, Block: 1},        // 5: i
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R12), Arg0: 1, Block: 1},        // 6: acc
				{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R13), Arg0: 2, Block: 1},        // 7: delay (prev)
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 0, Arg1: 5, Block: 1},                  // 8: src + i
				{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 8, Block: 1},              // 9: cur = src[i]
				{Op: irI32Sub, Typ: t2.MtI32, Arg0: 9, Arg1: 7, Block: 1},                  // 10: diff = cur - prev
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 1, Arg1: 5, Block: 1},                  // 11: dst + i
				{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 11, Arg1: 10, Block: 1}, // 12: dst[i] = diff
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 6, Arg1: 10, Block: 1},                 // 13: acc += diff
				{Op: irI32Add, Typ: t2.MtI32, Arg0: 5, Arg1: 4, Block: 1},                  // 14: i + 4
				{Op: irI32LtU, Typ: t2.MtI32, Arg0: 14, Arg1: 2, Block: 1},                 // 15: i+4 < lim
			},
			Phis: []irPhiDesc{
				{ValID: 5, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2},
				{ValID: 6, Typ: t2.MtI32, Block: 1, InStart: 2, InCount: 2, InCap: 2},
				{ValID: 7, Typ: t2.MtI32, Block: 1, InStart: 4, InCount: 2, InCap: 2},
			},
			PhiInputs: []irPhiInput{
				{Pred: 0, Val: 3}, {Pred: 1, Val: 14},
				{Pred: 0, Val: 3}, {Pred: 1, Val: 13},
				{Pred: 0, Val: 3}, {Pred: 1, Val: 9},
			},
		}
		e := newTestEmitter(f, shared.AMD64AVX2)
		if off := newTestVecEmitter(e).tryEmitSIMDMapPreLoop(1); off < 0 {
			t.Fatalf("expected tryEmitSIMDMapPreLoop to succeed on delay+acc loop")
		}
		if !e.ir.SIMDClobFP.Has(0) {
			t.Fatalf("expected XMM0 to be marked in SIMDClobFP, got %#x", uint32(e.ir.SIMDClobFP))
		}
		cnt := 0
		for r := t2.Reg(0); r < 16; r++ {
			if e.ir.SIMDClobFP.Has(r) {
				cnt++
			}
		}
		if cnt < 4 {
			t.Fatalf("expected >=4 XMM regs in SIMDClobFP (including delayYMM & hTmp), got %d (%#x)", cnt, uint32(e.ir.SIMDClobFP))
		}
	})
}

// TestBugHuntRailIR_SIMDArrayUnrolledAliasBailsWithoutDistinctReload covers VEC-10:
// In a 2x unrolled Pattern 1 min-plus loop where both lanes share the same scalarLoadID
// (not distinct post-store reloads), the alias split path must bail to scalar (no bridge!).
func TestBugHuntRailIR_SIMDArrayUnrolledAliasBailsWithoutDistinctReload(t *testing.T) {
	f := &irFunc{
		HasAnyLoop: true,
		RPO:        []uint16{0, 1, 2},
		Blocks: []irBlock{
			{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4, 5}, Term: irTermJump, Succ0: 1, Succ1: railIRNoBlock},
			{
				ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
				Preds: []uint16{0, 1}, Phis: []uint16{6},
				Nodes: []uint16{7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23},
				Term:  irTermBranch, TermCond: 23, Succ0: 1, Succ1: 2,
			},
			{ID: 2, Preds: []uint16{1}, Term: irTermReturn, TermCond: 6},
		},
		Nodes: []irNode{
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R8), Block: 0},                         // 0: dstBase
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R9), Block: 0},                         // 1: srcBase
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R10), Block: 0},                        // 2: sAddr
			{Op: irParam, Typ: t2.MtI32, PhysReg: t2.Reg(R11), Block: 0},                        // 3: lim
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 0, Block: 0, Remat: true},                    // 4: 0
			{Op: irConstI32, Typ: t2.MtI32, Imm64: 8, Block: 0, Remat: true},                    // 5: step=8 (2x unroll!)
			{Op: irPhi, Typ: t2.MtI32, PhysReg: t2.Reg(R12), Arg0: 0, Block: 1},                 // 6: j
			{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 2, Imm32: 0, Block: 1},             // 7: SHARED *sAddr loaded ONCE!
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 0, Arg1: 6, Block: 1},                           // 8: dst + j
			{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 8, Imm32: 0, Block: 1},             // 9: dst[j]
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 1, Arg1: 6, Block: 1},                           // 10: src + j
			{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 10, Imm32: 0, Block: 1},            // 11: src[j]
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 11, Arg1: 7, Block: 1},                          // 12: src[j] + *sAddr
			{Op: irI32LtS, Typ: t2.MtI32, Arg0: 12, Arg1: 9, Block: 1},                          // 13: cmp0
			{Op: irSelect, Typ: t2.MtI32, Arg0: 12, Arg1: 9, Arg2: 13, Block: 1},                // 14: min0
			{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 8, Arg1: 14, Imm32: 0, Block: 1}, // 15: store0
			{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 8, Imm32: 4, Block: 1},             // 16: dst[j+4]
			{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 10, Imm32: 4, Block: 1},            // 17: src[j+4]
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 17, Arg1: 7, Block: 1},                          // 18: src[j+4] + *sAddr (SAME node 7!)
			{Op: irI32LtS, Typ: t2.MtI32, Arg0: 18, Arg1: 16, Block: 1},                         // 19: cmp1
			{Op: irSelect, Typ: t2.MtI32, Arg0: 18, Arg1: 16, Arg2: 19, Block: 1},               // 20: min1
			{Op: irStore, Typ: t2.MtNone, Sub: irMemI32, Arg0: 8, Arg1: 20, Imm32: 4, Block: 1}, // 21: store1
			{Op: irI32Add, Typ: t2.MtI32, Arg0: 6, Arg1: 5, PhysReg: t2.Reg(R12), Block: 1},     // 22: j + 8
			{Op: irI32LtU, Typ: t2.MtI32, Arg0: 22, Arg1: 3, Block: 1},                          // 23: j+8 < lim
		},
		Phis:      []irPhiDesc{{ValID: 6, Typ: t2.MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2}},
		PhiInputs: []irPhiInput{{Pred: 0, Val: 4}, {Pred: 1, Val: 22}},
	}
	eShared := newTestEmitter(f, shared.AMD64SSE41)
	offShared := newTestVecEmitter(eShared).tryEmitSIMDArrayPreLoop(1)
	if offShared < 0 {
		t.Fatalf("expected Pattern 1 to emit fast path for 2x unrolled loop")
	}
	fDistinct := *f
	fDistinct.Nodes = append([]irNode(nil), f.Nodes...)
	fDistinct.Blocks = append([]irBlock(nil), f.Blocks...)
	fDistinct.Nodes = append(fDistinct.Nodes, irNode{Op: irLoad, Typ: t2.MtI32, Sub: irMemI32, Arg0: 2, Imm32: 0, Block: 1}) // 24
	fDistinct.Nodes[18].Arg1 = 24
	fDistinct.Blocks[1].Nodes = []uint16{7, 8, 9, 10, 11, 12, 13, 14, 15, 24, 16, 17, 18, 19, 20, 21, 22, 23}
	eDistinct := newTestEmitter(&fDistinct, shared.AMD64SSE41)
	offDistinct := newTestVecEmitter(eDistinct).tryEmitSIMDArrayPreLoop(1)
	if offDistinct < 0 {
		t.Fatalf("expected Pattern 1 to emit fast+bridge path when lane 1 has distinct post-store reload")
	}
	if len(eShared.f.a.B) >= len(eDistinct.f.a.B) {
		t.Fatalf("expected shared scalarLoadID to bail instead of emitting scalar bridge (shared=%d bytes, distinct=%d bytes)",
			len(eShared.f.a.B), len(eDistinct.f.a.B))
	}
}

// TestBugHuntRailIR_RematExtendsBaseIntervalForHi32 covers RIR-REG-8:
// Same-block rematerialization of `v = add(bNd, const)` must extend bNd's
// interval in f.Intervals up to maxUsePos[v] so irAltHi32 cannot clobber bNd.PhysReg.
func TestBugHuntRailIR_RematExtendsBaseIntervalForHi32(t *testing.T) {
	f := &irFunc{
		Target: &t2.TargetAMD64,
		RPO:    []uint16{0},
		Blocks: []irBlock{{
			ID:         0,
			LoopEndBlk: railIRNoBlock,
			Term:       irTermReturn,
		}},
	}
	for i := 0; i < 13; i++ {
		f.Nodes = append(f.Nodes, irNode{Op: irParam, Typ: t2.MtI32, Imm32: uint32(i), Block: 0, PhysReg: t2.RegNone, HomeSlot: railIRNoSlot})
		f.Blocks[0].Nodes = append(f.Blocks[0].Nodes, uint16(i))
	}
	f.NParams = 13
	c4 := uint16(len(f.Nodes))
	f.Nodes = append(f.Nodes, irNode{Op: irConstI32, Typ: t2.MtI32, Imm64: 4, Block: 0, PhysReg: t2.RegNone, HomeSlot: railIRNoSlot, Remat: true})
	f.Blocks[0].Nodes = append(f.Blocks[0].Nodes, c4)
	vID := uint16(len(f.Nodes))
	f.Nodes = append(f.Nodes, irNode{Op: irI32Add, Typ: t2.MtI32, Arg0: 12, Arg1: c4, Block: 0, PhysReg: t2.RegNone, HomeSlot: railIRNoSlot})
	f.Blocks[0].Nodes = append(f.Blocks[0].Nodes, vID)
	acc := uint16(0)
	for i := uint16(1); i < 12; i++ {
		nid := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, irNode{Op: irI32Add, Typ: t2.MtI32, Arg0: acc, Arg1: i, Block: 0, PhysReg: t2.RegNone, HomeSlot: railIRNoSlot})
		f.Blocks[0].Nodes = append(f.Blocks[0].Nodes, nid)
		acc = nid
	}
	finalID := uint16(len(f.Nodes))
	f.Nodes = append(f.Nodes, irNode{Op: irI32Add, Typ: t2.MtI32, Arg0: acc, Arg1: vID, Block: 0, PhysReg: t2.RegNone, HomeSlot: railIRNoSlot})
	f.Blocks[0].Nodes = append(f.Blocks[0].Nodes, finalID)
	f.Blocks[0].TermCond = finalID
	f.ResultType = t2.MtI32

	exclude := t2.RegMask(1<<uint(RCX)) | t2.RegMask(1<<uint(RDI)) | t2.RegMask(1<<uint(RSI)) | t2.RegMask(1<<uint(RBP)) |
		t2.RegMask(1<<uint(R12)) | t2.RegMask(1<<uint(R13)) | t2.RegMask(1<<uint(R14)) | t2.RegMask(1<<uint(R15))
	if err := f.RunRegAlloc(0, 0, exclude, nil, false, nil, true, false); err != nil {
		t.Fatalf("RunRegAlloc failed: %v", err)
	}
	if f.Nodes[vID].Remat {
		var bEnd, vUsePos int32
		vUsePos = f.Nodes[finalID].Pos
		for _, iv := range f.Intervals {
			if iv.Val == 12 && iv.End > bEnd {
				bEnd = iv.End
			}
		}
		if bEnd < vUsePos {
			t.Fatalf("remat base node 12 interval End=%d < remat maxUsePos=%d", bEnd, vUsePos)
		}
	}
}
