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
	"github.com/wago-org/wago/src/core/compiler/wasm"
	encamd64 "github.com/wago-org/wago/src/core/encoder/amd64"
)

func newTestEmitter(ir *irFunc, features shared.AMD64Features) *irEmitter {
	a := &encamd64.Asm{}
	sc := &scratch{amd64Features: features}
	f := &fn{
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
				dst: irMoveLoc{kind: irLocAltFP, alt: irAltHome{kind: irAltHi32, reg: R8}, typ: mtI32},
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
				dst: irMoveLoc{kind: irLocAltFP, alt: irAltHome{kind: irAltHi32, reg: R8}, typ: mtI32},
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
		eExp.emitSingleMove(irMoveLoc{kind: irLocAltFP, alt: irAltHome{kind: irAltHi32, reg: R8}, typ: mtI32}, irMoveLoc{kind: irLocReg, reg: RAX, typ: mtI32}, false)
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
			{dst: irMoveLoc{kind: irLocReg, reg: RDI, typ: mtI32}, src: irMoveLoc{kind: irLocAltFP, alt: irAltHome{kind: irAltHi32, reg: R8}, typ: mtI32}},
			{dst: irMoveLoc{kind: irLocReg, reg: R8, typ: mtI32}, src: irMoveLoc{kind: irLocAltFP, alt: irAltHome{kind: irAltHi32, reg: RDI}, typ: mtI32}},
		}
		e.emitParallelMoves(moves, false, RAX)
		// Expected: mov eax, r10d; xchg r8, rdi; rorx r8, r8, 32; mov r8d, r8d; rorx rdi, rdi, 32; mov edi, edi.
		eExp := newTestEmitter(ir, shared.AMD64AVX2|shared.AMD64BMI2)
		eExp.emitSingleMove(moves[0].dst, moves[0].src, false)
		arg0Bytes := append([]byte(nil), eExp.f.a.B...)
		eExp.f.a.Xchg64(R8, RDI)
		eExp.emitSingleMove(irMoveLoc{kind: irLocReg, reg: R8, typ: mtI32}, irMoveLoc{kind: irLocAltFP, alt: irAltHome{kind: irAltHi32, reg: R8}, typ: mtI32}, false)
		eExp.emitSingleMove(irMoveLoc{kind: irLocReg, reg: RDI, typ: mtI32}, irMoveLoc{kind: irLocAltFP, alt: irAltHome{kind: irAltHi32, reg: RDI}, typ: mtI32}, false)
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
		blocks: []irBlock{
			{id: 0, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, preds: []uint16{0}, phis: []uint16{2, 3}, term: irTermReturn},
		},
		nodes: []irNode{
			{op: irParam, typ: mtI32, physReg: R8, block: 0},    // 0: GP src
			{op: irParam, typ: mtF64, physReg: 5, block: 0},     // 1: FP src in XMM5
			{op: irPhi, typ: mtI32, physReg: regNone, arg0: 0},  // 2: GP Phi in altFP(XMM5)
			{op: irPhi, typ: mtF64, physReg: 6, arg0: 1},        // 3: FP Phi in XMM6
		},
		phis: []irPhiDesc{
			{valID: 2, typ: mtI32, block: 1, inStart: 0, inCount: 1, inCap: 1},
			{valID: 3, typ: mtF64, block: 1, inStart: 1, inCount: 1, inCap: 1},
		},
		phiInputs: []irPhiInput{
			{pred: 0, val: 0},
			{pred: 0, val: 1},
		},
		altHomes: []irAltHome{
			{},
			{},
			{kind: irAltFPScalar, reg: 5},
			{},
		},
	}
	e := newTestEmitter(ir, shared.AMD64AVX2)
	e.emitEdgeMoves(0, 1)

	// Expected: FP move (XMM6 <- XMM5) BEFORE GP move (AltFP(XMM5) <- R8).
	eExp := newTestEmitter(ir, shared.AMD64AVX2)
	eExp.emitSingleMove(irMoveLoc{kind: irLocReg, reg: 6, typ: mtF64}, irMoveLoc{kind: irLocReg, reg: 5, typ: mtF64}, true)
	eExp.emitSingleMove(irMoveLoc{kind: irLocAltFP, alt: irAltHome{kind: irAltFPScalar, reg: 5}, typ: mtI32}, irMoveLoc{kind: irLocReg, reg: R8, typ: mtI32}, false)
	if !bytes.Equal(e.f.a.B, eExp.f.a.B) {
		t.Fatalf("expected FP read of XMM5 before GP write to AltFP(XMM5):\n got: %x\nwant: %x", e.f.a.B, eExp.f.a.B)
	}

	// Bidirectional cross-bank cycle: GP writes AltFP(XMM5) from AltFP(XMM6), FP writes XMM6 from XMM5.
	e2 := newTestEmitter(ir, shared.AMD64AVX2)
	gp := []irParMove{{
		dst: irMoveLoc{kind: irLocAltFP, alt: irAltHome{kind: irAltFPScalar, reg: 5}, typ: mtI32},
		src: irMoveLoc{kind: irLocAltFP, alt: irAltHome{kind: irAltFPScalar, reg: 6}, typ: mtI32},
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

// TestBugHuntRailIR_AltHomeMarkNeeds64RecursesPhi covers RIR-REG-4:
// markNeeds64 must recurse into reg-allocated irPhis used as addresses so their
// incoming GP register values are marked in gpNonI32Busy (never hosting irAltHi32).
func TestBugHuntRailIR_AltHomeMarkNeeds64RecursesPhi(t *testing.T) {
	orig := amd64AltHomeCfg
	SetAMD64AltHomeMode("tiera")
	defer func() { amd64AltHomeCfg = orig }()

	f := &irFunc{
		numSpillGP: 1,
		rpo:        []uint16{0, 1},
		blocks: []irBlock{
			{id: 0, nodes: []uint16{0, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock, startPos: 0, endPos: 10},
			{id: 1, preds: []uint16{0}, phis: []uint16{1}, nodes: []uint16{3}, term: irTermReturn, termCond: 3, startPos: 10, endPos: 20},
		},
		nodes: []irNode{
			{op: irParam, typ: mtI32, physReg: R10, homeSlot: railIRNoSlot, block: 0, pos: 2},                                     // 0: phi input in R10
			{op: irPhi, typ: mtI32, physReg: R10, homeSlot: railIRNoSlot, arg0: 0, block: 1, pos: 10},                             // 1: reg-allocated i32 Phi in R10
			{op: irI32Add, typ: mtI32, physReg: regNone, homeSlot: 0, arg0: 0, arg1: 0, block: 0, pos: 4},                         // 2: spilled GP candidate
			{op: irLoad, typ: mtI32, sub: irMemI32, physReg: R8, homeSlot: railIRNoSlot, arg0: 1, arg1: railIRNoVal, block: 1, pos: 14}, // 3: load(phi)
		},
		phis: []irPhiDesc{
			{valID: 1, typ: mtI32, block: 1, inStart: 0, inCount: 1, inCap: 1},
		},
		phiInputs: []irPhiInput{
			{pred: 0, val: 0},
		},
		intervals: []irInterval{
			{val: 0, start: 0, end: 10},
			{val: 1, start: 10, end: 16},
			{val: 2, start: 4, end: 8},
			{val: 3, start: 14, end: 20},
		},
	}
	// Exclude all GP host regs EXCEPT R10 so the spilled candidate can ONLY try R10.
	exclude := ^regMask(0) &^ regMask(1<<uint(R10))
	f.assignAltSpillHomes(0, 0, exclude, true, true)
	if len(f.altHomes) > 2 && f.altHomes[2].kind == irAltHi32 && f.altHomes[2].reg == R10 {
		t.Fatalf("node 2 got irAltHi32 on R10 even though R10 feeds reg-allocated address Phi node 1")
	}
}

// TestBugHuntRailIR_EmitStoreBaseRAXIdxRDXRematAndAltHome covers RIR-REG-6:
// emitStore when base==RAX and idx==RDX must handle remat and altHome values
// rather than reading spillOff(-1)+8.
func TestBugHuntRailIR_EmitStoreBaseRAXIdxRDXRematAndAltHome(t *testing.T) {
	// Helper: build an emitStore with base=RAX (non-constBase, computed from non-reg)
	// and idx=RDX (scaled/indexed). Using irMemConstBaseFlag with arg2(physReg=RAX)
	// is impossible since RAX is scratch, so test with arg0 = irI32Add(spilled_base, spilled_idx)
	// where emitMemAddr places base in RAX and idx in RDX!
	ir := &irFunc{
		nodes: []irNode{
			{op: irParam, typ: mtI32, physReg: R8, homeSlot: railIRNoSlot},                               // 0: remat base
			{op: irConstI32, typ: mtI32, imm64: 16, physReg: regNone, homeSlot: railIRNoSlot, remat: true}, // 1: remat const
			{op: irI32Add, typ: mtI32, arg0: 0, arg1: 1, physReg: regNone, homeSlot: railIRNoSlot, remat: true}, // 2: remat value (homeSlot==-1!)
			{op: irParam, typ: mtI32, physReg: regNone, homeSlot: railIRNoSlot},                          // 3: altHome value (homeSlot==-1!)
			{op: irParam, typ: mtI32, physReg: regNone, homeSlot: 0},                                     // 4: spilled base -> loads to RAX
			{op: irParam, typ: mtI32, physReg: regNone, homeSlot: 1},                                     // 5: spilled idx -> loads to RDX
			{op: irI32Add, typ: mtI32, arg0: 4, arg1: 5, physReg: regNone, homeSlot: railIRNoSlot},       // 6: base+idx
			{op: irStore, typ: mtNone, sub: irMemI32, arg0: 6, arg1: 2, arg2: railIRNoVal},               // 7: store remat val
			{op: irStore, typ: mtNone, sub: irMemI32, arg0: 6, arg1: 3, arg2: railIRNoVal},               // 8: store altHome val
		},
		altHomes: make([]irAltHome, 9),
	}
	ir.altHomes[3] = irAltHome{kind: irAltFPScalar, reg: 5}
	// Check that emitStore emits LEA (remat) / MOVD (altHome) instead of Load64(RCX, RSP, spillOff(-1)+8).
	eRemat := newTestEmitter(ir, shared.AMD64AVX2)
	eRemat.f.guardMode = false // force emitMemAddr general path with base=RAX, idx=RDX if needed
	eRemat.f.guardMode = true
	eRemat.fused = make([]bool, len(ir.nodes))
	eRemat.emitStore(&ir.nodes[7])
	eAlt := newTestEmitter(ir, shared.AMD64AVX2)
	eAlt.fused = make([]bool, len(ir.nodes))
	eAlt.emitStore(&ir.nodes[8])
	// Verify neither emits bad Load64(RCX, RSP, spillOff(-1)+8) == Load64(RCX, RSP, 32).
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
			rpo: []uint16{0},
			blocks: []irBlock{{
				id:       0,
				nodes:    []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8, 9},
				term:     irTermReturn,
				termCond: 9,
			}},
			nodes: []irNode{
				{op: irParam, typ: mtI32, physReg: R8, block: 0},                                                      // 0: R8
				{op: irConstI32, typ: mtI32, imm64: 4, block: 0, remat: true},                                         // 1: 4
				{op: irI32Add, typ: mtI32, arg0: 0, arg1: 1, physReg: regNone, homeSlot: railIRNoSlot, remat: true, block: 0}, // 2: remat(R8+4)
				{op: irParam, typ: mtI32, physReg: regNone, homeSlot: railIRNoSlot, block: 0},                         // 3: altHi32(R8)
				{op: irParam, typ: mtI32, physReg: R9, block: 0},                                                      // 4: T (R9)
				{op: irParam, typ: mtI32, physReg: R10, block: 0},                                                     // 5: F (R10)
				{op: irI32Eq, typ: mtI32, arg0: 2, arg1: 1, physReg: R11, block: 0},                                   // 6: c0 uses remat(R8+4)
				{op: irI32Eq, typ: mtI32, arg0: 3, arg1: 1, physReg: R12, block: 0},                                   // 7: c1 uses altHi32(R8)
				{op: irI32And, typ: mtI32, arg0: 6, arg1: 7, physReg: R11, block: 0},                                  // 8: and(c0, c1)
				{op: irSelect, typ: mtI32, arg0: 4, arg1: 5, arg2: 8, physReg: R8, block: 0},                          // 9: select into R8!
			},
			altHomes: make([]irAltHome, 10),
		}
		ir.altHomes[3] = irAltHome{kind: irAltHi32, reg: R8}
		e := newTestEmitter(ir, shared.AMD64AVX2|shared.AMD64BMI2)
		e.computeUsesAndFusions()
		if e.fused[6] && e.fused[7] {
			t.Fatalf("compound select fused even though both c0 (remat) and c1 (altHi32) read dest reg R8")
		}
	})

	// Case 2: d == F (needRDXSafe) and both c0 and c1 are irI32Eqz(fused irI32And) -> clobbers RDX, must NOT fuse!
	t.Run("cmpMayClobberRDX_eqz_fused_and", func(t *testing.T) {
		ir := &irFunc{
			rpo: []uint16{0},
			blocks: []irBlock{{
				id:       0,
				nodes:    []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8},
				term:     irTermReturn,
				termCond: 8,
			}},
			nodes: []irNode{
				{op: irParam, typ: mtI32, physReg: R8, block: 0},                         // 0: x
				{op: irParam, typ: mtI32, physReg: R9, block: 0},                         // 1: y (T)
				{op: irParam, typ: mtI32, physReg: R10, block: 0},                        // 2: F (also d!)
				{op: irI32And, typ: mtI32, arg0: 0, arg1: 1, physReg: R11, block: 0},     // 3: and0 (pre-fused into eqz0)
				{op: irI32Eqz, typ: mtI32, arg0: 3, physReg: R11, block: 0},              // 4: c0 = eqz(and0)
				{op: irI32And, typ: mtI32, arg0: 0, arg1: 2, physReg: R12, block: 0},     // 5: and1 (pre-fused into eqz1)
				{op: irI32Eqz, typ: mtI32, arg0: 5, physReg: R12, block: 0},              // 6: c1 = eqz(and1)
				{op: irI32And, typ: mtI32, arg0: 4, arg1: 6, physReg: R11, block: 0},     // 7: and(c0, c1)
				{op: irSelect, typ: mtI32, arg0: 1, arg1: 2, arg2: 7, physReg: R10, block: 0}, // 8: select(T, F, cond) with d == F!
			},
			fused: []bool{false, false, false, true, false, true, false, false, false},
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
		rpo: []uint16{0},
		blocks: []irBlock{{
			id:       0,
			nodes:    []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8},
			term:     irTermReturn,
			termCond: 8,
		}},
		nodes: []irNode{
			{op: irParam, typ: mtI32, physReg: R8, block: 0},                                  // 0: a
			{op: irParam, typ: mtI32, physReg: R9, block: 0},                                  // 1: b
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0, remat: true},                     // 2: 1
			{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},                     // 3: 0
			{op: irI32LtS, typ: mtI32, arg0: 0, arg1: 1, physReg: R10, block: 0},              // 4: c0
			{op: irI32GtS, typ: mtI32, arg0: 0, arg1: 3, physReg: R11, block: 0},              // 5: c1
			{op: irI32And, typ: mtI32, arg0: 4, arg1: 5, physReg: R10, block: 0},              // 6: cond = and(c0, c1)
			{op: irSelect, typ: mtI32, arg0: 2, arg1: 3, arg2: 6, physReg: R12, block: 0},     // 7: sel = select(1, 0, cond)
			{op: irI32Add, typ: mtI32, arg0: 0, arg1: 7, physReg: R8, block: 0},               // 8: add(a, sel)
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
		nodes: []irNode{
			{op: irParam, typ: mtI32, physReg: regNone, homeSlot: 0},                         // 0: skipped spill in slot 0
			{op: irConstI32, typ: mtI32, imm64: 5, physReg: regNone, homeSlot: railIRNoSlot}, // 1: const 5
			{op: irI32Add, typ: mtI32, arg0: 0, arg1: 1, physReg: regNone, homeSlot: 0},      // 2: add(0, 5) also in slot 0
		},
	}
	e := newTestEmitter(ir, shared.AMD64AVX2)
	e.raxVal = 0
	e.skippedSpillGP = 0
	if e.tryEmitSpillRMW(&ir.nodes[2], 0, 0x01, true, false) {
		t.Fatalf("tryEmitSpillRMW fired on an unwritten stack slot (skippedSpillGP == 0)")
	}
}

// TestBugHuntRailIR_NonAVXFPSkipSpillStoreArg1 covers AMD64-EMIT-8:
// On non-AVX, emitting f64.sub(A, B) or f64.sub(B, B) when B is cached in XMM0
// (with skipSpillStore / unwritten stack slot) must NOT reload B from [RSP+homeSlot].
func TestBugHuntRailIR_NonAVXFPSkipSpillStoreArg1(t *testing.T) {
	ir := &irFunc{
		nodes: []irNode{
			{op: irParam, typ: mtF64, physReg: regNone, homeSlot: 0},                         // 0: A (spilled slot 0)
			{op: irParam, typ: mtF64, physReg: regNone, homeSlot: 1},                         // 1: B (unwritten slot 1, in XMM0!)
			{op: irF64Sub, typ: mtF64, arg0: 0, arg1: 1, physReg: regNone, homeSlot: 2},      // 2: sub(A, B)
			{op: irF64Sub, typ: mtF64, arg0: 1, arg1: 1, physReg: regNone, homeSlot: 2},      // 3: sub(B, B)
		},
	}
	var badLoad0, badLoad1 encamd64.Asm
	badLoad0.FLoadDisp(0, RSP, 32+8, true) // slot 1 -> XMM0
	badLoad1.FLoadDisp(1, RSP, 32+8, true) // slot 1 -> XMM1

	for _, nid := range []uint16{2, 3} {
		e := newTestEmitter(ir, 0) // NO AVX!
		e.fused = make([]bool, len(ir.nodes))
		e.xmm0Val = 1
		e.curEmitNode = nid
		e.emitNode(nid)
		if bytes.Contains(e.f.a.B, badLoad0.B) || bytes.Contains(e.f.a.B, badLoad1.B) {
			t.Fatalf("non-AVX f64.sub (node %d) reloaded skipSpillStore arg1 from stack slot 1: %x", nid, e.f.a.B)
		}
	}
}

// TestBugHuntRailIR_SkipBlockType0x63_0x64 covers AMD64-BLD-1:
// skipRailIRBlockType must consume the heaptype SLEB128 following 0x63/0x64 blocktypes
// in scanLoopWrittenLocals, skipConstIfArm, and canInlineCallee.
func TestBugHuntRailIR_SkipBlockType0x63_0x64(t *testing.T) {
	// Direct test of skipRailIRBlockType.
	for _, tc := range []struct {
		name string
		raw  []byte
		want int // bytes consumed
	}{
		{"void", []byte{0x40, 0x0b}, 1},
		{"i32", []byte{0x7f, 0x0b}, 1},
		{"ref_null_funcref", []byte{0x63, 0x70, 0x0b}, 2},
		{"ref_typeidx_multibyte", []byte{0x64, 0x80, 0x01, 0x0b}, 3},
	} {
		r := wasm.NewReader(tc.raw)
		if err := skipRailIRBlockType(r); err != nil {
			t.Fatalf("%s: unexpected err: %v", tc.name, err)
		}
		b, err := r.Byte()
		if err != nil || b != 0x0b {
			t.Fatalf("%s: next byte = %#x (err=%v), want 0x0b", tc.name, b, err)
		}
	}

	// scanLoopWrittenLocals across a nested block with 0x63 0x21 (heaptype byte == 0x21 local.set!).
	// Without skipRailIRBlockType, 0x21 would be misparsed as `local.set 0x0b`!
	body := []byte{
		0x02, 0x63, 0x21, // block (ref null type 33)
		0x0b, // end inner block
		0x21, 0x00, // local.set 0
		0x0b, // end loop
	}
	b := &irBuilder{localTypes: []machineType{mtI32}}
	r := wasm.NewReader(body)
	written, ok := b.scanLoopWrittenLocals(r)
	if !ok || len(written) != 1 || written[0] != 0 {
		t.Fatalf("scanLoopWrittenLocals = (%v, %v), want ([0], true)", written, ok)
	}

	// skipConstIfArm across a nested block with 0x64 0x0b (heaptype byte == 0x0b end!).
	// Without skipRailIRBlockType, 0x0b would prematurely terminate the skipped arm!
	ifArm := []byte{
		0x02, 0x64, 0x0b, // block (ref type 11)
		0x0b, // end inner block
		0x05, // else
		0x0b, // end if
	}
	r2 := wasm.NewReader(ifArm)
	sawElse, err := b.skipConstIfArm(r2, true)
	if err != nil || !sawElse {
		t.Fatalf("skipConstIfArm = (%v, %v), want (true, nil)", sawElse, err)
	}

	// canInlineCallee across a block with 0x63 0x11 (heaptype byte == 0x11 call_indirect!).
	callee := []byte{
		0x02, 0x63, 0x11, // block (ref null type 17)
		0x0b, // end block
		0x0b, // end func
	}
	okInline, _, _ := b.canInlineCallee(callee)
	if !okInline {
		t.Fatalf("canInlineCallee rejected body because heaptype byte 0x11 was misparsed as call_indirect")
	}
}

// TestBugHuntRailIR_ElimRedundantZeroExtKeepsI32Smulh verifies RIR-OPT-3:
// elimRedundantZeroExt must not eliminate irI64ExtendI32U on irI32Smulh (whose
// upper 32 bits are sign-extended by SAR, not zero-extended).
func TestBugHuntRailIR_ElimRedundantZeroExtKeepsI32Smulh(t *testing.T) {
	f := &irFunc{
		rpo: []uint16{0},
		blocks: []irBlock{{
			id:       0,
			nodes:    []uint16{0, 1, 2, 3},
			term:     irTermReturn,
			termCond: 3,
		}},
		nodes: []irNode{
			{op: irParam, typ: mtI32, block: 0},
			{op: irConstI32, typ: mtI32, imm64: 0x55555556, block: 0, remat: true},
			{op: irI32Smulh, typ: mtI32, arg0: 0, arg1: 1, block: 0},
			{op: irI64ExtendI32U, typ: mtI64, arg0: 2, arg1: railIRNoVal, block: 0},
		},
	}
	f.elimRedundantZeroExt()
	if f.nodes[3].dead || f.blocks[0].termCond != 3 {
		t.Fatalf("elimRedundantZeroExt dropped irI64ExtendI32U on irI32Smulh")
	}
}

// TestBugHuntRailIR_UnrollSmallInnerLoopsCountsPhiBackValUses covers RIR-OPT-1:
// unrollSmallInnerLoops must count Phi backVal uses so a Phi whose value or backVal
// is also consumed by another Phi's back-edge is not split into dual accumulators.
func TestBugHuntRailIR_UnrollSmallInnerLoopsCountsPhiBackValUses(t *testing.T) {
	// Loop: phi0 (acc) = acc + 1; phi1 (prev) = phi0; while (phi0 < n).
	// phi0 is used once in body (add) AND once as phi1's backVal!
	f := &irFunc{
		hasAnyLoop: true,
		rpo:        []uint16{0, 1, 2},
		blocks: []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{
				id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
				preds: []uint16{0, 1}, phis: []uint16{3, 4},
				nodes: []uint16{5, 6}, term: irTermBranch, termCond: 6, succ0: 1, succ1: 2,
			},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 4},
		},
		nodes: []irNode{
			{op: irParam, typ: mtI32, block: 0},                               // 0: n
			{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},     // 1: 0
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0, remat: true},     // 2: 1
			{op: irPhi, typ: mtI32, arg0: 0, block: 1},                        // 3: phi0 (acc)
			{op: irPhi, typ: mtI32, arg0: 1, block: 1},                        // 4: phi1 (prev = old phi0)
			{op: irI32Add, typ: mtI32, arg0: 3, arg1: 2, block: 1},            // 5: phi0 + 1
			{op: irI32LtU, typ: mtI32, arg0: 5, arg1: 0, block: 1},            // 6: (phi0+1) <u n
		},
		phis: []irPhiDesc{
			{valID: 3, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2},
			{valID: 4, typ: mtI32, block: 1, inStart: 2, inCount: 2, inCap: 2},
		},
		phiInputs: []irPhiInput{
			{pred: 0, val: 1}, {pred: 1, val: 5},
			{pred: 0, val: 1}, {pred: 1, val: 3},
		},
	}
	origPhiCnt := len(f.blocks[1].phis)
	f.unrollSmallInnerLoops(4)
	// If phi0 had been erroneously split into dual accumulators, hdr would have gained a 3rd phi!
	if len(f.blocks[1].phis) > origPhiCnt {
		t.Fatalf("unrollSmallInnerLoops split phi0 into dual accumulators despite phi1 backVal using phi0 (phis=%d)", len(f.blocks[1].phis))
	}
}

// TestBugHuntRailIR_CombineAdjacentByteLoadsEpochAcrossBlocks covers RIR-OPT-2:
// loadEpoch must advance monotonically across blocks so a byte load from an
// earlier block (separated by a store or control flow) is never combined with a
// byte load in a later block.
func TestBugHuntRailIR_CombineAdjacentByteLoadsEpochAcrossBlocks(t *testing.T) {
	f := &irFunc{
		rpo: []uint16{0, 1},
		blocks: []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2, 3, 4}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 1, preds: []uint16{0}, nodes: []uint16{5, 6, 7, 8}, term: irTermReturn, termCond: 7},
		},
		nodes: []irNode{
			{op: irParam, typ: mtI32, block: 0},                                   // 0: ptr
			{op: irLoad, typ: mtI32, sub: irMemI8U, arg0: 0, imm32: 0, block: 0},  // 1: b0 = load8_u(ptr+0) at block 0 epoch 1
			{op: irConstI32, typ: mtI32, imm64: 99, block: 0, remat: true},        // 2: 99
			{op: irStore, typ: mtNone, sub: irMemI8U, arg0: 0, arg1: 2, block: 0}, // 3: store8(ptr+0, 99)
			{op: irConstI32, typ: mtI32, imm64: 8, block: 0, remat: true},         // 4: 8
			{op: irLoad, typ: mtI32, sub: irMemI8U, arg0: 0, imm32: 1, block: 1},  // 5: b1 = load8_u(ptr+1) in block 1
			{op: irI32Shl, typ: mtI32, arg0: 5, arg1: 4, block: 1},                // 6: b1 << 8
			{op: irI32Or, typ: mtI32, arg0: 6, arg1: 1, block: 1},                 // 7: (b1 << 8) | b0 (cross-block!)
			{op: irNop, typ: mtNone, block: 1},                                    // 8: pad len(b.nodes)>=4
		},
	}
	if f.combineAdjacentByteLoads() {
		t.Fatalf("combineAdjacentByteLoads combined loads across blocks separated by a store!")
	}
}

// TestBugHuntRailIR_RotateTopTestedLoopsKeepsExitPhiUsedHdrNode covers RIR-OPT-4:
// rotateTopTestedLoops must not rotate and delete a header node referenced by an
// exit-block Phi (whose useBlk==hdrID but phiBlk==exitID).
func TestBugHuntRailIR_RotateTopTestedLoopsKeepsExitPhiUsedHdrNode(t *testing.T) {
	f := &irFunc{
		hasAnyLoop: true,
		rpo:        []uint16{0, 1, 2, 3},
		blocks: []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{
				id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 2,
				preds: []uint16{0, 2}, phis: []uint16{3},
				nodes: []uint16{4, 5}, term: irTermBranch, termCond: 5, succ0: 2, succ1: 3,
			},
			{id: 2, loopDepth: 1, preds: []uint16{1}, nodes: []uint16{6}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{id: 3, preds: []uint16{1}, phis: []uint16{7}, term: irTermReturn, termCond: 7},
		},
		nodes: []irNode{
			{op: irParam, typ: mtI32, block: 0},                           // 0: n
			{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true}, // 1: 0
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0, remat: true}, // 2: 1
			{op: irPhi, typ: mtI32, arg0: 0, block: 1},                    // 3: i
			{op: irI32Add, typ: mtI32, arg0: 3, arg1: 2, block: 1},        // 4: hdr node used by exit Phi!
			{op: irI32LtS, typ: mtI32, arg0: 3, arg1: 0, block: 1},        // 5: i < n
			{op: irI32Add, typ: mtI32, arg0: 3, arg1: 2, block: 2},        // 6: i + 1 (body)
			{op: irPhi, typ: mtI32, arg0: 1, block: 3},                    // 7: exit Phi reading node 4
		},
		phis: []irPhiDesc{
			{valID: 3, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2},
			{valID: 7, typ: mtI32, block: 3, inStart: 2, inCount: 1, inCap: 1},
		},
		phiInputs: []irPhiInput{
			{pred: 0, val: 1}, {pred: 2, val: 6},
			{pred: 1, val: 4},
		},
	}
	if f.rotateTopTestedLoops(false) {
		t.Fatalf("rotateTopTestedLoops rotated loop and deleted header node 4 used by exit-block Phi 7")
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

// TestBugHuntRailIR_SemiDiamondSharedVFAndUseBeforeDef covers RIR-OPT-6:
// 1. Two Phis in merge block sharing vF must not mutate vF in place.
// 2. Rewriting another irSelect in branchArm to xNext must not create use-before-def.
func TestBugHuntRailIR_SemiDiamondSharedVFAndUseBeforeDef(t *testing.T) {
	// Subtest 1: Two Phis in merge block M share the exact same vF (node 8).
	t.Run("shared_vF_not_mutated", func(t *testing.T) {
		f := &irFunc{
			rpo: []uint16{0, 1, 2, 3},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2, 3, 4}, term: irTermBranch, termCond: 3, succ0: 1, succ1: 2},
				{id: 1, preds: []uint16{0}, nodes: []uint16{5}, term: irTermJump, succ0: 3, succ1: railIRNoBlock},
				{id: 2, preds: []uint16{0}, nodes: []uint16{6, 7, 8}, term: irTermBranch, termCond: 6, succ0: 3, succ1: 3},
				{id: 3, preds: []uint16{1, 2}, phis: []uint16{9, 10}, term: irTermReturn, termCond: 9},
			},
			nodes: []irNode{
				{op: irParam, typ: mtI32, block: 0},                           // 0: x
				{op: irConstI32, typ: mtI32, imm64: 1, block: 0, remat: true}, // 1: 1
				{op: irConstI32, typ: mtI32, imm64: 2, block: 0, remat: true}, // 2: 2
				{op: irI32Eq, typ: mtI32, arg0: 0, arg1: 1, block: 0},         // 3: x == 1 (condID)
				{op: irConstI32, typ: mtI32, imm64: 99, block: 0, remat: true},// 4: 99
				{op: irI32Add, typ: mtI32, arg0: 0, arg1: 1, block: 1},        // 5: x + 1 (vT0)
				{op: irI32Eq, typ: mtI32, arg0: 0, arg1: 2, block: 2},         // 6: x == 2 (mutExInnerCond)
				{op: irI32Add, typ: mtI32, arg0: 0, arg1: 2, block: 2},        // 7: x + 2 (oldSub)
				{op: irSelect, typ: mtI32, arg0: 7, arg1: 0, arg2: 6, block: 2}, // 8: vF = select(x+2, x, x==2)
				{op: irPhi, typ: mtI32, arg0: 0, block: 3},                    // 9: phi0(vT=5, vF=8)
				{op: irPhi, typ: mtI32, arg0: 1, block: 3},                    // 10: phi1(vT=4, vF=8) -- SHARES vF=8!
			},
			phis: []irPhiDesc{
				{valID: 9, typ: mtI32, block: 3, inStart: 0, inCount: 2, inCap: 2},
				{valID: 10, typ: mtI32, block: 3, inStart: 2, inCount: 2, inCap: 2},
			},
			phiInputs: []irPhiInput{
				{pred: 1, val: 5}, {pred: 2, val: 8},
				{pred: 1, val: 4}, {pred: 2, val: 8},
			},
		}
		// Give block 2 a distinct target so it's a true semi-diamond (jumpArm=1 -> M=3, branchArm=2 -> M=3 & exit=4).
		f.blocks = append(f.blocks, irBlock{id: 4, preds: []uint16{2}, term: irTermReturn, termCond: 4})
		f.blocks[2].succ1 = 4
		f.rpo = append(f.rpo, 4)
		f.ifConvertDiamonds(false)
		// Node 8 must NOT have been mutated into delta-form (its arg0 must remain 7, not a constant).
		if f.nodes[8].arg0 != 7 {
			t.Fatalf("shared vF node 8 was mutated in place: arg0=%d, want 7", f.nodes[8].arg0)
		}
	})

	// Subtest 2: Another irSelect using oldSub precedes vF in branchArm -> no use-before-def!
	t.Run("no_use_before_def_on_earlier_select", func(t *testing.T) {
		f := &irFunc{
			rpo: []uint16{0, 1, 2, 3, 4},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2, 3, 4}, term: irTermBranch, termCond: 3, succ0: 1, succ1: 2},
				{id: 1, preds: []uint16{0}, nodes: []uint16{5}, term: irTermJump, succ0: 3, succ1: railIRNoBlock},
				{id: 2, preds: []uint16{0}, nodes: []uint16{6, 7, 8, 9}, term: irTermBranch, termCond: 6, succ0: 3, succ1: 4},
				{id: 3, preds: []uint16{1, 2}, phis: []uint16{10}, term: irTermReturn, termCond: 10},
				{id: 4, preds: []uint16{2}, term: irTermReturn, termCond: 8},
			},
			nodes: []irNode{
				{op: irParam, typ: mtI32, block: 0},                               // 0: x
				{op: irConstI32, typ: mtI32, imm64: 1, block: 0, remat: true},     // 1: 1
				{op: irConstI32, typ: mtI32, imm64: 2, block: 0, remat: true},     // 2: 2
				{op: irI32Eq, typ: mtI32, arg0: 0, arg1: 1, block: 0},             // 3: x == 1
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},     // 4: 0
				{op: irI32Add, typ: mtI32, arg0: 0, arg1: 1, block: 1},            // 5: x + 1
				{op: irI32Eq, typ: mtI32, arg0: 0, arg1: 2, block: 2},             // 6: x == 2
				{op: irI32Add, typ: mtI32, arg0: 0, arg1: 2, block: 2},            // 7: oldSub = x + 2
				{op: irSelect, typ: mtI32, arg0: 7, arg1: 4, arg2: 6, block: 2},   // 8: EARLIER select using oldSub!
				{op: irSelect, typ: mtI32, arg0: 7, arg1: 0, arg2: 6, block: 2},   // 9: vF = select(oldSub, x, x==2)
				{op: irPhi, typ: mtI32, arg0: 0, block: 3},                        // 10: phi(5, 9)
			},
			phis: []irPhiDesc{
				{valID: 10, typ: mtI32, block: 3, inStart: 0, inCount: 2, inCap: 2},
			},
			phiInputs: []irPhiInput{
				{pred: 1, val: 5}, {pred: 2, val: 9},
			},
		}
		f.ifConvertDiamonds(false)
		// Verify every node in head (block 0) only uses nodes defined BEFORE it!
		posOf := make(map[uint16]int, len(f.blocks[0].nodes))
		for idx, nid := range f.blocks[0].nodes {
			posOf[nid] = idx
		}
		for idx, nid := range f.blocks[0].nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			args, nA, _ := f.nodeArgs(nd)
			for i := 0; i < nA; i++ {
				if p, ok := posOf[args[i]]; ok && p >= idx {
					t.Fatalf("use-before-def in block 0: node %d at pos %d uses node %d at pos %d", nid, idx, args[i], p)
				}
			}
		}
	})
}

// TestBugHuntRailIR_SwitchChainKeepsExternallyUsedTermCond covers RIR-OPT-7:
// foldSwitchChainsToBrTable must not drop an intermediate link block whose
// termCond is used outside the block.
func TestBugHuntRailIR_SwitchChainKeepsExternallyUsedTermCond(t *testing.T) {
	// Build a 5-case switch chain: blocks 0..4 check key == 0..4, jumping to
	// target block 5 (or default block 6), where block 5 returns block 1's termCond!
	f := &irFunc{
		rpo: []uint16{0, 1, 2, 3, 4, 5, 6},
		blocks: []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2}, term: irTermBranch, termCond: 2, succ0: 5, succ1: 1},
			{id: 1, preds: []uint16{0}, nodes: []uint16{3, 4}, term: irTermBranch, termCond: 4, succ0: 5, succ1: 2},
			{id: 2, preds: []uint16{1}, nodes: []uint16{5, 6}, term: irTermBranch, termCond: 6, succ0: 5, succ1: 3},
			{id: 3, preds: []uint16{2}, nodes: []uint16{7, 8}, term: irTermBranch, termCond: 8, succ0: 5, succ1: 4},
			{id: 4, preds: []uint16{3}, nodes: []uint16{9, 10}, term: irTermBranch, termCond: 10, succ0: 5, succ1: 6},
			{id: 5, preds: []uint16{0, 1, 2, 3, 4}, term: irTermReturn, termCond: 4}, // external use of block 1's termCond!
			{id: 6, preds: []uint16{4}, term: irTermReturn, termCond: 0},
		},
		nodes: []irNode{
			{op: irParam, typ: mtI32, block: 0},                           // 0: key
			{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true}, // 1
			{op: irI32Eq, typ: mtI32, arg0: 0, arg1: 1, block: 0},         // 2
			{op: irConstI32, typ: mtI32, imm64: 1, block: 1, remat: true}, // 3
			{op: irI32Eq, typ: mtI32, arg0: 0, arg1: 3, block: 1},         // 4 (externally used by block 5!)
			{op: irConstI32, typ: mtI32, imm64: 2, block: 2, remat: true}, // 5
			{op: irI32Eq, typ: mtI32, arg0: 0, arg1: 5, block: 2},         // 6
			{op: irConstI32, typ: mtI32, imm64: 3, block: 3, remat: true}, // 7
			{op: irI32Eq, typ: mtI32, arg0: 0, arg1: 7, block: 3},         // 8
			{op: irConstI32, typ: mtI32, imm64: 4, block: 4, remat: true}, // 9
			{op: irI32Eq, typ: mtI32, arg0: 0, arg1: 9, block: 4},         // 10
		},
	}
	if f.foldSwitchChainsToBrTable() {
		t.Fatalf("foldSwitchChainsToBrTable folded chain and dropped intermediate termCond node 4 used by block 5")
	}
}

// TestBugHuntRailIR_ForwardDominatedLoadsStrongerCond covers RIR-OPT-8:
// forwardDominatedLoads must not set fAddrSafe=true when load2's condition (c1 & c2)
// is strictly stronger than load1's condition (c1).
func TestBugHuntRailIR_ForwardDominatedLoadsStrongerCond(t *testing.T) {
	f := &irFunc{
		rpo: []uint16{0},
		blocks: []irBlock{{
			id:       0,
			nodes:    []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
			term:     irTermReturn,
			termCond: 10,
		}},
		nodes: []irNode{
			{op: irParam, typ: mtI32, block: 0},                                   // 0: tAddr
			{op: irParam, typ: mtI32, block: 0},                                   // 1: fAddr
			{op: irParam, typ: mtI32, block: 0},                                   // 2: c1
			{op: irParam, typ: mtI32, block: 0},                                   // 3: c2
			{op: irSelect, typ: mtI32, arg0: 0, arg1: 1, arg2: 2, block: 0},       // 4: sel1 = select(tAddr, fAddr, c1)
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 4, block: 0},            // 5: load1 = load(sel1)
			{op: irI32And, typ: mtI32, arg0: 2, arg1: 3, block: 0},                // 6: cond = c1 & c2
			{op: irSelect, typ: mtI32, arg0: 0, arg1: 1, arg2: 6, block: 0},       // 7: sel2 = select(tAddr, fAddr, c1 & c2)
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 7, block: 0},            // 8: load2 = load(sel2)
			{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},         // 9: 0
			{op: irSelect, typ: mtI32, arg0: 8, arg1: 9, arg2: 6, block: 0},       // 10: select(load2, 0, c1 & c2)
		},
	}
	f.forwardDominatedLoads()
	if f.nodes[8].dead || f.nodes[10].arg0 != 8 {
		t.Fatalf("forwardDominatedLoads dropped load2 even though c1==1 && c2==0 never loaded fAddr in load1")
	}
}

// TestBugHuntRailIR_IfConvertDiamondsNoSinkStorePastDisjointLoad covers RIR-OPT-11:
// Case 3 conditional-store conversion must keep the earlier unconditional store alive
// whenever a potentially trapping disjoint load/store intervenes before the branch.
func TestBugHuntRailIR_IfConvertDiamondsNoSinkStorePastDisjointLoad(t *testing.T) {
	f := &irFunc{
		rpo: []uint16{0, 1, 2, 3},
		blocks: []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2, 3, 4, 5}, term: irTermBranch, termCond: 1, succ0: 1, succ1: 2},
			{id: 1, preds: []uint16{0}, nodes: []uint16{6}, term: irTermJump, succ0: 3, succ1: railIRNoBlock},
			{id: 2, preds: []uint16{0}, term: irTermJump, succ0: 3, succ1: railIRNoBlock},
			{id: 3, preds: []uint16{1, 2}, term: irTermReturn, termCond: 5},
		},
		nodes: []irNode{
			{op: irParam, typ: mtI32, block: 0},                                         // 0: ptr
			{op: irParam, typ: mtI32, block: 0},                                         // 1: cond
			{op: irConstI32, typ: mtI32, imm64: 11, block: 0, remat: true},              // 2: oldVal
			{op: irConstI32, typ: mtI32, imm64: 22, block: 0, remat: true},              // 3: newVal
			{op: irStore, typ: mtNone, sub: irMemI32, arg0: 0, arg1: 2, imm32: 0, block: 0}, // 4: store(ptr+0, oldVal)
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 0, imm32: 4, block: 0},        // 5: load(ptr+4) -- disjoint, may trap!
			{op: irStore, typ: mtNone, sub: irMemI32, arg0: 0, arg1: 3, imm32: 0, block: 1}, // 6: store(ptr+0, newVal)
		},
	}
	f.ifConvertDiamonds(true)
	if f.nodes[4].dead {
		t.Fatalf("ifConvertDiamonds killed unconditional store 4, sinking it past trapping disjoint load 5")
	}
}

// TestBugHuntRailIR_SinkBitmaskSelectChainsInitsBlockFields covers RIR-OPT-12:
// Newly created chainID and mergeID blocks must initialize id, termCond, and loopEndBlk.
func TestBugHuntRailIR_SinkBitmaskSelectChainsInitsBlockFields(t *testing.T) {
	// Build a single block with 4 bitmask-tested irSelects chained on initVal,
	// each with armPureCost >= 6 (2 irI32Mul = cost 8, total 32 >= 20, 4 distinct bits).
	f := &irFunc{
		rpo: []uint16{0},
		blocks: []irBlock{{
			id:         0,
			loopEndBlk: railIRNoBlock,
			nodes:      []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21},
			term:       irTermReturn,
			termCond:   21,
		}},
		nodes: []irNode{
			{op: irParam, typ: mtI32, block: 0},                                // 0: mask
			{op: irParam, typ: mtI32, block: 0},                                // 1: initVal
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0, remat: true},      // 2: bit 0
			{op: irI32And, typ: mtI32, arg0: 0, arg1: 2, block: 0},             // 3
			{op: irI32Mul, typ: mtI32, arg0: 1, arg1: 2, block: 0},             // 4
			{op: irI32Mul, typ: mtI32, arg0: 4, arg1: 2, block: 0},             // 5
			{op: irSelect, typ: mtI32, arg0: 5, arg1: 1, arg2: 3, block: 0},    // 6: sel0
			{op: irConstI32, typ: mtI32, imm64: 2, block: 0, remat: true},      // 7: bit 1
			{op: irI32And, typ: mtI32, arg0: 0, arg1: 7, block: 0},             // 8
			{op: irI32Mul, typ: mtI32, arg0: 6, arg1: 7, block: 0},             // 9
			{op: irI32Mul, typ: mtI32, arg0: 9, arg1: 7, block: 0},             // 10
			{op: irSelect, typ: mtI32, arg0: 10, arg1: 6, arg2: 8, block: 0},   // 11: sel1
			{op: irConstI32, typ: mtI32, imm64: 4, block: 0, remat: true},      // 12: bit 2
			{op: irI32And, typ: mtI32, arg0: 0, arg1: 12, block: 0},            // 13
			{op: irI32Mul, typ: mtI32, arg0: 11, arg1: 12, block: 0},           // 14
			{op: irI32Mul, typ: mtI32, arg0: 14, arg1: 12, block: 0},           // 15
			{op: irSelect, typ: mtI32, arg0: 15, arg1: 11, arg2: 13, block: 0}, // 16: sel2
			{op: irConstI32, typ: mtI32, imm64: 8, block: 0, remat: true},      // 17: bit 3
			{op: irI32And, typ: mtI32, arg0: 0, arg1: 17, block: 0},            // 18
			{op: irI32Mul, typ: mtI32, arg0: 16, arg1: 17, block: 0},           // 19
			{op: irI32Mul, typ: mtI32, arg0: 19, arg1: 17, block: 0},           // 20
			{op: irSelect, typ: mtI32, arg0: 20, arg1: 16, arg2: 18, block: 0}, // 21: sel3
		},
	}
	if !f.sinkBitmaskSelectChains() {
		t.Fatalf("expected sinkBitmaskSelectChains to fire on 4-select bitmask chain")
	}
	if len(f.blocks) < 3 {
		t.Fatalf("expected 3 blocks after split, got %d", len(f.blocks))
	}
	chainB, mergeB := &f.blocks[1], &f.blocks[2]
	if chainB.id != 1 || mergeB.id != 2 {
		t.Fatalf("block ids not initialized: chain=%d merge=%d", chainB.id, mergeB.id)
	}
	if chainB.termCond != railIRNoVal {
		t.Fatalf("chain block termCond = %d, want railIRNoVal (%d)", chainB.termCond, railIRNoVal)
	}
	if chainB.loopEndBlk != railIRNoBlock || mergeB.loopEndBlk != railIRNoBlock {
		t.Fatalf("loopEndBlk not initialized to railIRNoBlock: chain=%d merge=%d", chainB.loopEndBlk, mergeB.loopEndBlk)
	}
	if len(f.phis) != 1 || f.phis[0].typ != mtI32 || f.phis[0].inCap != 2 {
		t.Fatalf("irPhiDesc not properly initialized: %+v", f.phis)
	}
}

// TestBugHuntRailIR_PromoteLoopMemScalarsFixes covers RIR-LOOP-3 and RIR-LOOP-4:
// 1. canonMem must NOT equate wrapping add(p, 4) + imm32=0 with non-wrapping p + imm32=4.
// 2. Transitive remap chains across multiple promoted slots must resolve completely.
func TestBugHuntRailIR_PromoteLoopMemScalarsFixes(t *testing.T) {
	// Subtest 1 (RIR-LOOP-4): load(p, imm32=4) and store(add(p, 4), imm32=0, v) must NOT be equated.
	t.Run("canonMem_no_wrap_vs_offset_alias", func(t *testing.T) {
		f := &irFunc{
			hasAnyLoop: true,
			rpo:        []uint16{0, 1, 2},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2, 3}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{
					id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
					preds: []uint16{0, 1}, phis: []uint16{4},
					nodes: []uint16{5, 6, 7, 8}, term: irTermBranch, termCond: 8, succ0: 1, succ1: 2,
				},
				{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 4},
			},
			nodes: []irNode{
				{op: irParam, typ: mtI32, block: 0},                                         // 0: p
				{op: irConstI32, typ: mtI32, imm64: 4, block: 0, remat: true},               // 1: 4
				{op: irI32Add, typ: mtI32, arg0: 0, arg1: 1, block: 0},                      // 2: add(p, 4)
				{op: irConstI32, typ: mtI32, imm64: 1, block: 0, remat: true},               // 3: 1
				{op: irPhi, typ: mtI32, arg0: 0, block: 1},                                  // 4: i
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 0, imm32: 4, block: 1},        // 5: load(p, off=4)
				{op: irStore, typ: mtNone, sub: irMemI32, arg0: 2, arg1: 5, imm32: 0, block: 1}, // 6: store(add(p,4), off=0, v)
				{op: irI32Add, typ: mtI32, arg0: 4, arg1: 3, block: 1},                      // 7: i+1
				{op: irI32LtU, typ: mtI32, arg0: 7, arg1: 0, block: 1},                      // 8: i+1 < p
			},
			phis: []irPhiDesc{
				{valID: 4, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2},
			},
			phiInputs: []irPhiInput{
				{pred: 0, val: 3}, {pred: 1, val: 7},
			},
		}
		dom := func(a, b uint16) bool { return a == 0 || a == b }
		if f.promoteLoopMemScalars(1, 0, 1, 1, []uint16{1}, dom, 65536) {
			t.Fatalf("promoteLoopMemScalars equated wrapping add(p,4)+0 with non-wrapping p+4")
		}
	})

	// Subtest 2 (RIR-LOOP-3): Two promoted slots forming a 2-hop transitive remap chain:
	// ld0_2 (load p+0 after store(p+0, ld1)) -> remap[ld0_2]=ld1, then slot 1 promotes -> remap[ld1]=phi1!
	t.Run("transitive_remap", func(t *testing.T) {
		f := &irFunc{
			hasAnyLoop: true,
			rpo:        []uint16{0, 1, 2},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{
					id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
					preds: []uint16{0, 1}, phis: []uint16{3},
					nodes: []uint16{4, 5, 6, 7, 8, 9, 10, 11}, term: irTermBranch, termCond: 11, succ0: 1, succ1: 2,
				},
				{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 3},
			},
			nodes: []irNode{
				{op: irParam, typ: mtI32, block: 0},                                              // 0: p
				{op: irConstI32, typ: mtI32, imm64: 1, block: 0, remat: true},                    // 1: 1
				{op: irConstI32, typ: mtI32, imm64: 10, block: 0, remat: true},                   // 2: 10
				{op: irPhi, typ: mtI32, arg0: 0, block: 1},                                       // 3: i
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 0, imm32: 0, block: 1},             // 4: ld0 = load(p+0)
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 0, imm32: 4, block: 1},             // 5: ld1 = load(p+4)
				{op: irStore, typ: mtNone, sub: irMemI32, arg0: 0, arg1: 5, imm32: 0, block: 1},  // 6: store(p+0, ld1)
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 0, imm32: 0, block: 1},             // 7: ld0_2 = load(p+0) -> remaps to ld1!
				{op: irI32Add, typ: mtI32, arg0: 7, arg1: 1, block: 1},                           // 8: ld0_2 + 1
				{op: irStore, typ: mtNone, sub: irMemI32, arg0: 0, arg1: 8, imm32: 4, block: 1},  // 9: store(p+4, ld0_2 + 1)
				{op: irI32Add, typ: mtI32, arg0: 3, arg1: 1, block: 1},                           // 10: i + 1
				{op: irI32LtU, typ: mtI32, arg0: 10, arg1: 2, block: 1},                          // 11: i+1 < 10
			},
			phis: []irPhiDesc{
				{valID: 3, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2},
			},
			phiInputs: []irPhiInput{
				{pred: 0, val: 1}, {pred: 1, val: 10},
			},
		}
		dom := func(a, b uint16) bool { return a == 0 || a == b }
		f.promoteLoopMemScalars(1, 0, 1, 1, []uint16{1}, dom, 65536)
		if len(f.blocks[1].phis) != 3 || !f.nodes[4].dead || !f.nodes[5].dead || !f.nodes[7].dead {
			t.Fatalf("expected promoteLoopMemScalars to promote both slots (phis=%d, dead4=%v dead5=%v dead7=%v)",
				len(f.blocks[1].phis), f.nodes[4].dead, f.nodes[5].dead, f.nodes[7].dead)
		}
		// Verify node 8 (ld0_2 + 1) resolved transitively ld0_2 -> ld1 -> phi1 (not dead node 5!).
		if f.nodes[f.nodes[8].arg0].dead {
			t.Fatalf("node 8 arg0=%d is dead (transitive remap failed!)", f.nodes[8].arg0)
		}
		// Verify no live Phi input or exit store references a dead node (like dead node 4, 5, or 7).
		for _, pnid := range f.blocks[1].phis {
			pd := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				v := f.phiInputs[pd.inStart+uint32(k)].val
				if f.nodes[v].dead {
					t.Fatalf("phi %d input %d references dead node %d", pnid, k, v)
				}
			}
		}
		for _, nid := range f.blocks[2].nodes {
			nd := &f.nodes[nid]
			if !nd.dead && nd.op == irStore && f.nodes[nd.arg1].dead {
				t.Fatalf("exit store %d references dead node %d", nid, nd.arg1)
			}
		}
	})
}

// TestBugHuntRailIR_LendLoopRegistersSideEffectTrapExit covers RIR-LOOP-5:
// An irTermTrap exit block containing live side-effecting ops (e.g. irStore) must
// NOT be skipped as trap-only (lent regs must be reloaded before the side effect).
func TestBugHuntRailIR_LendLoopRegistersSideEffectTrapExit(t *testing.T) {
	// Outer value v0 in R8 is live-through loop 1 and used by a store inside trap exit block 2.
	// Block 2 has 2 preds (from preheader 0 and loop 1) so if block 2 is properly
	// counted as an exit (not skipped!), allExitsSinglePred is false and lending must decline!
	f := &irFunc{
		hasAnyLoop: true,
		rpo:        []uint16{0, 1, 2, 3},
		blocks: []irBlock{
			{id: 0, nodes: []uint16{0, 1}, term: irTermBranch, termCond: 0, succ0: 1, succ1: 2, startPos: 0, endPos: 6},
			{
				id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
				preds: []uint16{0, 1}, nodes: []uint16{2, 3},
				term: irTermBranch, termCond: 3, succ0: 1, succ1: 2, startPos: 6, endPos: 14,
			},
			{id: 2, preds: []uint16{0, 1}, nodes: []uint16{4}, term: irTermTrap, startPos: 14, endPos: 18},
			{id: 3, preds: nil, term: irTermReturn, termCond: 0, startPos: 18, endPos: 20},
		},
		nodes: []irNode{
			{op: irParam, typ: mtI32, physReg: R8, homeSlot: railIRNoSlot, block: 0, pos: 2},                                // 0: v0 in R8 (live-through loop 1!)
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0, pos: 4, remat: true},                                           // 1: 1
			{op: irI32Add, typ: mtI32, arg0: 1, arg1: 1, physReg: regNone, homeSlot: 0, block: 1, pos: 8},                   // 2: spilled loop cand
			{op: irI32Ne, typ: mtI32, arg0: 2, arg1: 1, physReg: R9, homeSlot: railIRNoSlot, block: 1, pos: 10},             // 3: cond
			{op: irStore, typ: mtNone, sub: irMemI32, arg0: 0, arg1: 0, block: 2, pos: 16},                                  // 4: side-effecting store in trap block!
		},
	}
	// Mark v0 (node 0) as cross-block live in blocks 0, 1, 2.
	valToCross := []uint16{0, railIRNoVal, railIRNoVal, railIRNoVal, railIRNoVal}
	crossToVal := []uint16{0}
	liveIn := []uint64{0, 1, 1, 0}
	liveOut := []uint64{1, 1, 0, 0}
	rpoIdx := []int{0, 1, 2, 3}
	lentGP := make([]regMask, 4)
	lentFP := make([]regMask, 4)
	if f.lendLoopRegisters(liveIn, liveOut, valToCross, crossToVal, 1, rpoIdx, []Reg{R8}, nil, nil, nil, 0, 0, lentGP, lentFP, false) {
		t.Fatalf("lendLoopRegisters lent R8 across a loop whose multi-pred irTermTrap exit has a live irStore using R8!")
	}
}

// TestBugHuntRailIR_FillBlockHoleRegistersParamStartsAtZero covers RIR-LOOP-6:
// fillBlockHoleRegisters must treat irParam as occupying its physReg starting at pos 0.
func TestBugHuntRailIR_FillBlockHoleRegistersParamStartsAtZero(t *testing.T) {
	f := &irFunc{
		rpo: []uint16{0},
		blocks: []irBlock{{
			id:       0,
			nodes:    []uint16{0, 1, 2, 3},
			term:     irTermReturn,
			termCond: 3,
			startPos: 0,
			endPos:   12,
		}},
		nodes: []irNode{
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0, pos: 2, remat: true},                      // 0
			{op: irI32Add, typ: mtI32, arg0: 0, arg1: 0, physReg: regNone, homeSlot: 0, block: 0, pos: 4}, // 1: spilled local [4..6]
			{op: irParam, typ: mtI32, physReg: R8, homeSlot: railIRNoSlot, block: 0, pos: 8},           // 2: irParam in R8 at pos 8 (actually live from 0!)
			{op: irI32Add, typ: mtI32, arg0: 1, arg1: 2, physReg: R9, homeSlot: railIRNoSlot, block: 0, pos: 10}, // 3: uses 1 and 2
		},
	}
	f.fillBlockHoleRegisters(nil, nil, nil, nil, 0, []Reg{R8}, nil, nil, nil, 0, 0)
	if f.nodes[1].physReg == R8 {
		t.Fatalf("fillBlockHoleRegisters assigned R8 to node 1 [pos 4..10], clobbering irParam node 2 in R8 (live from pos 0)!")
	}
}

// TestBugHuntRailIR_LICMNoSpeculativeLoadFromConditionalPreheader covers RIR-PASS-1:
// runLICM must NOT hoist a potentially trapping irLoad from a loop header into a
// preheader whose terminator is a conditional branch (irTermBranch).
func TestBugHuntRailIR_LICMNoSpeculativeLoadFromConditionalPreheader(t *testing.T) {
	f := &irFunc{
		hasAnyLoop: true,
		rpo:        []uint16{0, 1, 2},
		blocks: []irBlock{
			{id: 0, nodes: []uint16{0, 1}, term: irTermBranch, termCond: 1, succ0: 1, succ1: 2},
			{
				id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
				preds: []uint16{0, 1}, nodes: []uint16{2, 3},
				term: irTermBranch, termCond: 3, succ0: 1, succ1: 2,
			},
			{id: 2, preds: []uint16{0, 1}, term: irTermReturn, termCond: 0},
		},
		nodes: []irNode{
			{op: irParam, typ: mtI32, block: 0},                                  // 0: ptr (may be OOB!)
			{op: irParam, typ: mtI32, block: 0},                                  // 1: enterLoop
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 0, imm32: 0, block: 1}, // 2: potentially trapping load!
			{op: irI32Eqz, typ: mtI32, arg0: 2, block: 1},                        // 3
		},
	}
	f.runLICM(true, 0, false, nil, false)
	if f.nodes[2].block == 0 {
		t.Fatalf("runLICM speculatively hoisted trapping irLoad 2 into conditional preheader block 0!")
	}
}

// TestBugHuntRailIR_ReduceLoopMulIVsClonesNonDomConstAndPhiDesc covers RIR-PASS-6:
// reduceLoopMulIVs must clone a non-dominating constant kVal into preID and set
// typ and inCap on the created irPhiDesc.
func TestBugHuntRailIR_ReduceLoopMulIVsClonesNonDomConstAndPhiDesc(t *testing.T) {
	f := &irFunc{
		hasAnyLoop: true,
		rpo:        []uint16{0, 1, 2},
		blocks: []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{
				id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
				preds: []uint16{0, 1}, phis: []uint16{3},
				nodes: []uint16{4, 5, 6, 7}, term: irTermBranch, termCond: 7, succ0: 1, succ1: 2,
			},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 5},
		},
		nodes: []irNode{
			{op: irParam, typ: mtI32, block: 0},                                // 0: initVal (non-const!)
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0, remat: true},      // 1: step=1
			{op: irParam, typ: mtI32, block: 0},                                // 2: lim
			{op: irPhi, typ: mtI32, arg0: 0, block: 1},                         // 3: iv
			{op: irConstI32, typ: mtI32, imm64: 3, block: 1, remat: false},     // 4: kVal defined INSIDE loop block 1!
			{op: irI32Mul, typ: mtI32, arg0: 3, arg1: 4, block: 1},             // 5: iv * 3
			{op: irI32Add, typ: mtI32, arg0: 3, arg1: 1, block: 1},             // 6: iv + 1
			{op: irI32LtU, typ: mtI32, arg0: 6, arg1: 2, block: 1},             // 7: iv+1 < lim
		},
		phis: []irPhiDesc{
			{valID: 3, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2},
		},
		phiInputs: []irPhiInput{
			{pred: 0, val: 0}, {pred: 1, val: 6},
		},
	}
	dom := func(a, b uint16) bool { return a == 0 || a == b }
	f.reduceLoopMulIVs(1, 0, 1, 1, dom)
	// Verify preheader's initMul does NOT reference loop-body node 4!
	for _, nid := range f.blocks[0].nodes {
		nd := &f.nodes[nid]
		if nd.op == irI32Mul && (nd.arg0 == 4 || nd.arg1 == 4) {
			t.Fatalf("preheader initMul node %d references non-dominating loop-body constant node 4!", nid)
		}
	}
	if len(f.phis) < 2 {
		t.Fatalf("expected reduceLoopMulIVs to create a new strength-reduced Phi")
	}
	newP := f.phis[1]
	if newP.typ != mtI32 || newP.inCap != 2 {
		t.Fatalf("new irPhiDesc has typ=%v inCap=%d, want typ=mtI32 inCap=2", newP.typ, newP.inCap)
	}
}

// TestBugHuntRailIR_PromoteLoopGlobalsTransitiveRemap covers RIR-PASS2-1:
// promoteLoopGlobals must resolve remap chains transitively to fixed point.
func TestBugHuntRailIR_PromoteLoopGlobalsTransitiveRemap(t *testing.T) {
	f := &irFunc{
		hasAnyLoop: true,
		rpo:        []uint16{0, 1, 2},
		blocks: []irBlock{
			{id: 0, nodes: []uint16{0, 1}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{
				id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
				preds: []uint16{0, 1}, phis: []uint16{2},
				nodes: []uint16{3, 4, 5, 6, 7, 8}, term: irTermBranch, termCond: 8, succ0: 1, succ1: 2,
			},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 2},
		},
		nodes: []irNode{
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0, remat: true}, // 0: 1
			{op: irParam, typ: mtI32, block: 0},                           // 1: lim
			{op: irPhi, typ: mtI32, arg0: 0, block: 1},                    // 2: i
			{op: irGlobalGet, typ: mtI32, imm32: 0, block: 1},             // 3: get g0
			{op: irGlobalGet, typ: mtI32, imm32: 1, block: 1},             // 4: get g1
			{op: irGlobalSet, typ: mtNone, imm32: 0, arg0: 4, block: 1},   // 5: set g0 = get(g1)
			{op: irGlobalSet, typ: mtNone, imm32: 1, arg0: 3, block: 1},   // 6: set g1 = get(g0)
			{op: irI32Add, typ: mtI32, arg0: 2, arg1: 0, block: 1},        // 7: i+1
			{op: irI32LtU, typ: mtI32, arg0: 7, arg1: 1, block: 1},        // 8: i+1 < lim
		},
		phis: []irPhiDesc{
			{valID: 2, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2},
		},
		phiInputs: []irPhiInput{
			{pred: 0, val: 0}, {pred: 1, val: 7},
		},
	}
	rpoIdx := []int{0, 1, 2}
	dom := func(a, b uint16) bool { return a == 0 || a == b }
	f.promoteLoopGlobals(1, 0, 1, []uint16{1}, rpoIdx, dom, nil)
	for _, pnid := range f.blocks[1].phis {
		pd := &f.phis[f.nodes[pnid].arg0]
		for k := uint16(0); k < pd.inCount; k++ {
			v := f.phiInputs[pd.inStart+uint32(k)].val
			if f.nodes[v].dead {
				t.Fatalf("promoted global phi %d input %d references dead node %d", pnid, k, v)
			}
		}
	}
	for _, nid := range f.blocks[2].nodes {
		nd := &f.nodes[nid]
		if !nd.dead && nd.op == irGlobalSet && f.nodes[nd.arg0].dead {
			t.Fatalf("exit global.set %d references dead node %d", nid, nd.arg0)
		}
	}
}

// TestBugHuntRailIR_FoldDominatedBranchesFloatCompareEqz covers RIR-PASS2-2:
// foldDominatedBranches must check !inner.op.isFloatCompare() (not !inner.typ.isFloat())
// so eqz(f64.lt(a, b)) is not inverted when folding dominated branches.
func TestBugHuntRailIR_FoldDominatedBranchesFloatCompareEqz(t *testing.T) {
	f := &irFunc{
		rpo: []uint16{0, 1, 2, 3, 4, 5},
		blocks: []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2, 3}, term: irTermBranch, termCond: 2, succ0: 1, succ1: 4},
			{id: 1, preds: []uint16{0}, term: irTermBranch, termCond: 3, succ0: 2, succ1: 3},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 3},
			{id: 3, preds: []uint16{1}, term: irTermReturn, termCond: 2},
			{id: 4, preds: []uint16{0}, term: irTermBranch, termCond: 3, succ0: 5, succ1: 2},
			{id: 5, preds: []uint16{4}, term: irTermReturn, termCond: 3},
		},
		nodes: []irNode{
			{op: irParam, typ: mtF64, block: 0},                   // 0: a
			{op: irParam, typ: mtF64, block: 0},                   // 1: b
			{op: irF64Lt, typ: mtI32, arg0: 0, arg1: 1, block: 0}, // 2: a < b (float compare, typ==mtI32!)
			{op: irI32Eqz, typ: mtI32, arg0: 2, block: 0},         // 3: eqz(a < b)
		},
	}
	f.foldDominatedBranches()
	// Block 1 is reached when node 2 (a < b) is TRUE, so eqz(a < b) is FALSE -> block 1 must fold to succ1 (block 3)!
	if f.blocks[1].term != irTermJump || f.blocks[1].succ0 != 3 {
		t.Fatalf("block 1 folded to term=%v succ0=%d, want irTermJump to block 3",
			f.blocks[1].term, f.blocks[1].succ0)
	}
	// Block 4 is reached when node 2 (a < b) is FALSE, so eqz(a < b) is TRUE -> block 4 must fold to succ0 (block 5)!
	if f.blocks[4].term != irTermJump || f.blocks[4].succ0 != 5 {
		t.Fatalf("block 4 folded to term=%v succ0=%d, want irTermJump to block 5",
			f.blocks[4].term, f.blocks[4].succ0)
	}
}

// TestBugHuntRailIR_ThreadConstBranchEdgesHoistsConstsAndPrunesPreds covers RIR-PASS2-3,4:
// When all incoming edges to merge block M are threaded away (p.inCount == 0):
// 1. Live constants in M must be hoisted to block 0 so downstream uses remain dominated.
// 2. M must be pruned from origSucc0/origSucc1 .preds and .phis.
func TestBugHuntRailIR_ThreadConstBranchEdgesHoistsConstsAndPrunesPreds(t *testing.T) {
	f := &irFunc{
		rpo: []uint16{0, 1, 2, 3, 4, 5},
		blocks: []irBlock{
			{id: 0, nodes: []uint16{0}, term: irTermBranch, termCond: 0, succ0: 1, succ1: 2},
			{id: 1, preds: []uint16{0}, nodes: []uint16{1}, term: irTermJump, succ0: 3, succ1: railIRNoBlock},
			{id: 2, preds: []uint16{0}, nodes: []uint16{2}, term: irTermJump, succ0: 3, succ1: railIRNoBlock},
			{id: 3, preds: []uint16{1, 2}, phis: []uint16{3}, nodes: []uint16{4}, term: irTermBranch, termCond: 3, succ0: 4, succ1: 5},
			{id: 4, preds: []uint16{3}, phis: []uint16{5}, nodes: []uint16{6}, term: irTermReturn, termCond: 6},
			{id: 5, preds: []uint16{3}, term: irTermReturn, termCond: 0},
		},
		nodes: []irNode{
			{op: irParam, typ: mtI32, block: 0},                               // 0: cond
			{op: irConstI32, typ: mtI32, imm64: 1, block: 1, remat: true},     // 1: true
			{op: irConstI32, typ: mtI32, imm64: 0, block: 2, remat: true},     // 2: false
			{op: irPhi, typ: mtI32, arg0: 0, block: 3},                        // 3: M's branch phi
			{op: irConstI64, typ: mtI64, imm64: 0x123456789abcdef0, block: 3}, // 4: live const in M used by block 4!
			{op: irPhi, typ: mtI32, arg0: 1, block: 4},                        // 5: phi in succ0 (block 4)
			{op: irI32WrapI64, typ: mtI32, arg0: 4, block: 4},                 // 6: uses const 4 from M!
		},
		phis: []irPhiDesc{
			{valID: 3, typ: mtI32, block: 3, inStart: 0, inCount: 2, inCap: 2},
			{valID: 5, typ: mtI32, block: 4, inStart: 2, inCount: 1, inCap: 2},
		},
		phiInputs: []irPhiInput{
			{pred: 1, val: 1}, {pred: 2, val: 2},
			{pred: 3, val: 0}, {},
		},
	}
	if !f.threadConstBranchEdges(false) {
		t.Fatalf("expected threadConstBranchEdges to thread both constant edges out of block 3")
	}
	// 1. Live const node 4 must be hoisted to block 0.
	if f.nodes[4].block != 0 {
		t.Fatalf("const node 4 still in block %d, want block 0", f.nodes[4].block)
	}
	// 2. Dead block 3 must be pruned from block 4 and block 5 preds and block 4's phi!
	for _, bid := range []uint16{4, 5} {
		for _, pr := range f.blocks[bid].preds {
			if pr == 3 {
				t.Fatalf("dead block 3 still present in block %d preds: %v", bid, f.blocks[bid].preds)
			}
		}
	}
	p4 := &f.phis[f.nodes[5].arg0]
	for k := uint16(0); k < p4.inCount; k++ {
		if f.phiInputs[p4.inStart+uint32(k)].pred == 3 {
			t.Fatalf("dead block 3 still present in block 4 phi inputs")
		}
	}
}

// TestBugHuntRailIR_SIMDCopy3PhiCountdownNonZeroLimit covers VEC-1:
// 3-Phi countdown to non-zero limit must compute cnt - lim (not lim - cnt).
func TestBugHuntRailIR_SIMDCopy3PhiCountdownNonZeroLimit(t *testing.T) {
	f := &irFunc{
		hasAnyLoop: true,
		rpo:        []uint16{0, 1, 2},
		blocks: []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2, 3, 4, 5}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{
				id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
				preds: []uint16{0, 1}, phis: []uint16{6, 7, 8},
				nodes: []uint16{9, 10, 11, 12, 13, 14}, term: irTermBranch, termCond: 14, succ0: 1, succ1: 2,
			},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 8},
		},
		nodes: []irNode{
			{op: irParam, typ: mtI32, physReg: R8, block: 0},                            // 0: src0
			{op: irParam, typ: mtI32, physReg: R9, block: 0},                            // 1: dst0
			{op: irParam, typ: mtI32, physReg: R10, block: 0},                           // 2: cnt0
			{op: irConstI32, typ: mtI32, imm64: 10, block: 0, remat: true},              // 3: lim = 10
			{op: irConstI32, typ: mtI32, imm64: 4, block: 0, remat: true},               // 4: 4
			{op: irConstI32, typ: mtI32, imm64: 1, block: 0, remat: true},               // 5: 1
			{op: irPhi, typ: mtI32, physReg: R8, arg0: 0, block: 1},                     // 6: src
			{op: irPhi, typ: mtI32, physReg: R9, arg0: 1, block: 1},                     // 7: dst
			{op: irPhi, typ: mtI32, physReg: R10, arg0: 2, block: 1},                    // 8: cnt
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 6, physReg: R11, block: 1},    // 9: load(src)
			{op: irStore, typ: mtNone, sub: irMemI32, arg0: 7, arg1: 9, block: 1},       // 10: store(dst, v)
			{op: irI32Add, typ: mtI32, arg0: 6, arg1: 4, physReg: R8, block: 1},         // 11: src + 4
			{op: irI32Add, typ: mtI32, arg0: 7, arg1: 4, physReg: R9, block: 1},         // 12: dst + 4
			{op: irI32Sub, typ: mtI32, arg0: 8, arg1: 5, physReg: R10, block: 1},        // 13: cnt - 1
			{op: irI32Ne, typ: mtI32, arg0: 13, arg1: 3, physReg: R11, block: 1},        // 14: (cnt - 1) != 10
		},
		phis: []irPhiDesc{
			{valID: 6, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2},
			{valID: 7, typ: mtI32, block: 1, inStart: 2, inCount: 2, inCap: 2},
			{valID: 8, typ: mtI32, block: 1, inStart: 4, inCount: 2, inCap: 2},
		},
		phiInputs: []irPhiInput{
			{pred: 0, val: 0}, {pred: 1, val: 11},
			{pred: 0, val: 1}, {pred: 1, val: 12},
			{pred: 0, val: 2}, {pred: 1, val: 13},
		},
	}
	plan, ok := f.matchSIMDCopyLoop(1)
	if !ok || !plan.hasSeparatePtrs || plan.step != -1 || plan.isCountDn {
		t.Fatalf("expected 3-Phi countdown non-zero limit plan, got ok=%v plan=%+v", ok, plan)
	}
	e := newTestEmitter(f, shared.AMD64AVX2)
	off := e.tryEmitSIMDCopyPreLoop(1)
	if off < 0 {
		t.Fatalf("tryEmitSIMDCopyPreLoop returned -1")
	}
	// Verify Step 1 emits `mov eax, r10d; sub eax, 10` (cnt - lim), NOT `mov eax, 10; sub eax, r10d`!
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
			hasAnyLoop: true,
			rpo:        []uint16{0, 1, 2},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2, 3, 4}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{
					id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
					preds: []uint16{0, 1}, phis: []uint16{5},
					nodes: []uint16{6, 7, 8, 9}, term: irTermBranch, termCond: 9, succ0: 1, succ1: 2,
				},
				{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 5},
			},
			nodes: []irNode{
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},           // 0: 0
				{op: irConstI32, typ: mtI32, imm64: 4, block: 0, remat: true},           // 1: 4
				{op: irConstI32, typ: mtI32, imm64: 0xFFFFFFFC, block: 0, remat: true},  // 2: -4
				{op: irParam, typ: mtI32, physReg: R9, block: 0},                        // 3: lim
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},           // 4: fillVal=0
				{op: irPhi, typ: mtI32, physReg: R8, arg0: 0, block: 1},                 // 5: i
				{op: irI32Add, typ: mtI32, arg0: 5, arg1: 2, block: 1},                  // 6: i + 0xFFFFFFFC
				{op: irStore, typ: mtNone, sub: irMemI32, arg0: 6, arg1: 4, imm32: 4, block: 1}, // 7: store(i-4, off=4, 0)
				{op: irI32Add, typ: mtI32, arg0: 5, arg1: 1, block: 1},                  // 8: i + 4
				{op: irI32LtU, typ: mtI32, arg0: 8, arg1: 3, block: 1},                  // 9: i+4 < lim
			},
			phis:      []irPhiDesc{{valID: 5, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2}},
			phiInputs: []irPhiInput{{pred: 0, val: 0}, {pred: 1, val: 8}},
		}
		plan, ok := f.matchSIMDConstFillLoop(1)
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
			hasAnyLoop: true,
			rpo:        []uint16{0, 1, 2},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{
					id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
					preds: []uint16{0, 1}, phis: []uint16{3},
					nodes: []uint16{4, 5}, term: irTermBranch, termCond: 4, succ0: 1, succ1: 2,
				},
				{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 3},
			},
			nodes: []irNode{
				{op: irParam, typ: mtI32, physReg: R8, block: 0},                            // 0: n
				{op: irConstI32, typ: mtI32, imm64: 1, block: 0, remat: true},               // 1: 1
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},               // 2: 0
				{op: irPhi, typ: mtI32, physReg: R8, arg0: 0, block: 1},                     // 3: i
				{op: irI32Sub, typ: mtI32, arg0: 3, arg1: 1, physReg: R8, block: 1},         // 4: i - 1
				{op: irStore, typ: mtNone, sub: irMemI8U, arg0: 4, arg1: 2, block: 1},       // 5: store8(i-1, 0)
			},
			phis:      []irPhiDesc{{valID: 3, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2}},
			phiInputs: []irPhiInput{{pred: 0, val: 0}, {pred: 1, val: 4}},
		}
		e := newTestEmitter(f, shared.AMD64AVX2)
		if off := e.tryEmitSIMDConstFillPreLoop(1); off < 0 {
			t.Fatalf("expected tryEmitSIMDConstFillPreLoop to emit countdown byte fill")
		}
		// Top-down 16..31B path emits `sub eax, 16; add rdx, rax; movdqu [rdx], xmm0; sub rdx, rax; movdqu [rdx], xmm0`.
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
			hasAnyLoop: true,
			rpo:        []uint16{0, 1, 2},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2, 3}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{
					id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
					preds: []uint16{0, 1}, phis: []uint16{4},
					nodes: []uint16{5, 6, 7}, term: irTermBranch, termCond: 7, succ0: 1, succ1: 2,
				},
				{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 4},
			},
			nodes: []irNode{
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},       // 0: 0
				{op: irConstI32, typ: mtI32, imm64: 4, block: 0, remat: true},       // 1: step=4
				{op: irParam, typ: mtI32, physReg: R9, block: 0},                    // 2: lim
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},       // 3: 0
				{op: irPhi, typ: mtI32, physReg: regNone, arg0: 0, block: 1},        // 4: spilled phi -> bail!
				{op: irStore, typ: mtNone, sub: irMemI32, arg0: 4, arg1: 3, block: 1}, // 5
				{op: irI32Add, typ: mtI32, arg0: 4, arg1: 1, block: 1},              // 6
				{op: irI32LtU, typ: mtI32, arg0: 6, arg1: 2, block: 1},              // 7
			},
			phis:      []irPhiDesc{{valID: 4, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2}},
			phiInputs: []irPhiInput{{pred: 0, val: 0}, {pred: 1, val: 6}},
		}
		e := newTestEmitter(f, shared.AMD64AVX2)
		if off := e.tryEmitSIMDConstFillPreLoop(1); off != -1 {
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
			hasAnyLoop: true,
			rpo:        []uint16{0, 1, 2},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2, 3, 4}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{
					id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
					preds: []uint16{0, 1}, phis: []uint16{5, 6},
					nodes: []uint16{7, 8, 9, 10, 11, 12, 13}, term: irTermBranch, termCond: 13, succ0: 1, succ1: 2,
				},
				{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 6},
			},
			nodes: []irNode{
				{op: irParam, typ: mtI32, physReg: R8, block: 0},                            // 0: baseA
				{op: irParam, typ: mtI32, physReg: R9, block: 0},                            // 1: baseG
				{op: irParam, typ: mtI32, physReg: R10, block: 0},                           // 2: lim
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},               // 3: 0
				{op: irConstI32, typ: mtI32, imm64: 4, block: 0, remat: true},               // 4: 4
				{op: irPhi, typ: mtI32, physReg: R11, arg0: 0, block: 1},                    // 5: i (step +4)
				{op: irPhi, typ: mtI32, physReg: R12, arg0: 1, block: 1},                    // 6: acc (min)
				{op: irI32Add, typ: mtI32, arg0: 0, arg1: 5, block: 1},                      // 7: baseA + i
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 7, block: 1},                  // 8: expr = load(baseA + i)
				{op: irI32Add, typ: mtI32, arg0: 1, arg1: 5, block: 1},                      // 9: baseG + i
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 9, block: 1},                  // 10: guard = load(baseG + i) (arbitrary int!)
				{op: irI32LtS, typ: mtI32, arg0: 8, arg1: 6, block: 1},                      // 11: cmp = expr <s acc
				{op: irI32And, typ: mtI32, arg0: 11, arg1: 10, block: 1},                    // 12: and(cmp, guard)
				{op: irI32LtU, typ: mtI32, arg0: 15, arg1: 2, block: 1},                     // 13: (patched below)
				{op: irSelect, typ: mtI32, arg0: 8, arg1: 6, arg2: 12, block: 1},            // 14: select(expr, acc, and(cmp, guard))
				{op: irI32Add, typ: mtI32, arg0: 5, arg1: 4, block: 1},                      // 15: i + 4
			},
			phis: []irPhiDesc{
				{valID: 5, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2},
				{valID: 6, typ: mtI32, block: 1, inStart: 2, inCount: 2, inCap: 2},
			},
			phiInputs: []irPhiInput{
				{pred: 0, val: 3}, {pred: 1, val: 15},
				{pred: 0, val: 3}, {pred: 1, val: 14},
			},
		}
		f.blocks[1].nodes = []uint16{7, 8, 9, 10, 11, 12, 14, 15, 13}
		plan, ok := f.matchSIMDReduceDAGLoop(1)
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
			hasAnyLoop: true,
			rpo:        []uint16{0, 1, 2},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2, 3, 4}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{
					id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
					preds: []uint16{0, 1}, phis: []uint16{5, 6},
					nodes: []uint16{7, 8, 9, 10, 11, 12}, term: irTermBranch, termCond: 12, succ0: 1, succ1: 2,
				},
				{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 6},
			},
			nodes: []irNode{
				{op: irParam, typ: mtI32, physReg: R8, block: 0},                            // 0: baseA
				{op: irParam, typ: mtI32, physReg: R9, block: 0},                            // 1: badAddr (may OOB!)
				{op: irParam, typ: mtI32, physReg: R10, block: 0},                           // 2: lim
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},               // 3: 0
				{op: irConstI32, typ: mtI32, imm64: 4, block: 0, remat: true},               // 4: 4
				{op: irPhi, typ: mtI32, physReg: R11, arg0: 0, block: 1},                    // 5: i
				{op: irPhi, typ: mtI32, physReg: R12, arg0: 1, block: 1},                    // 6: acc
				{op: irI32Add, typ: mtI32, arg0: 0, arg1: 5, block: 1},                      // 7: baseA + i
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 7, block: 1},                  // 8: load(baseA + i) (in DAG)
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 1, block: 1},                  // 9: UNUSED live OOB load outside DAG!
				{op: irI32Add, typ: mtI32, arg0: 6, arg1: 8, block: 1},                      // 10: acc + load
				{op: irI32Add, typ: mtI32, arg0: 5, arg1: 4, block: 1},                      // 11: i + 4
				{op: irI32LtU, typ: mtI32, arg0: 11, arg1: 2, block: 1},                     // 12: i+4 < lim
			},
			phis: []irPhiDesc{
				{valID: 5, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2},
				{valID: 6, typ: mtI32, block: 1, inStart: 2, inCount: 2, inCap: 2},
			},
			phiInputs: []irPhiInput{
				{pred: 0, val: 3}, {pred: 1, val: 11},
				{pred: 0, val: 3}, {pred: 1, val: 10},
			},
		}
		if _, ok := f.matchSIMDReduceDAGLoop(1); ok {
			t.Fatalf("matchSIMDReduceDAGLoop accepted loop with live OOB irLoad 9 outside the reduction DAG")
		}
	})

	// Subtest 3 (VEC2-2): ptrReg must not clobber trap guard boundNode.physReg!
	t.Run("vec2_2_ptrReg_preserves_trap_bound_reg", func(t *testing.T) {
		// 2 distinct sources (baseA, baseB) + trap guard `if (i >= bound) trap`, where bound is in R8!
		f := &irFunc{
			hasAnyLoop: true,
			rpo:        []uint16{0, 1, 2, 3, 4},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2, 3, 4, 5}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{
					id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 2,
					preds: []uint16{0, 2}, phis: []uint16{6, 7},
					nodes: []uint16{8}, term: irTermBranch, termCond: 8, succ0: 2, succ1: 4,
				},
				{id: 2, loopDepth: 1, preds: []uint16{1}, nodes: []uint16{9, 10, 11, 12, 13, 14, 15, 16}, term: irTermBranch, termCond: 16, succ0: 1, succ1: 3},
				{id: 3, preds: []uint16{2}, term: irTermReturn, termCond: 7},
				{id: 4, preds: []uint16{1}, term: irTermTrap},
			},
			nodes: []irNode{
				{op: irParam, typ: mtI32, physReg: R11, block: 0},              // 0: baseA
				{op: irParam, typ: mtI32, physReg: R12, block: 0},              // 1: baseB
				{op: irParam, typ: mtI32, physReg: R13, block: 0},              // 2: lim
				{op: irParam, typ: mtI32, physReg: R8, block: 0},               // 3: bound (in R8 — first free reg candidate!)
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},  // 4: 0
				{op: irConstI32, typ: mtI32, imm64: 4, block: 0, remat: true},  // 5: 4
				{op: irPhi, typ: mtI32, physReg: R14, arg0: 0, block: 1},       // 6: i
				{op: irPhi, typ: mtI32, physReg: R15, arg0: 1, block: 1},       // 7: acc
				{op: irI32LtU, typ: mtI32, arg0: 6, arg1: 3, block: 1},         // 8: guard: i <u bound (R8)
				{op: irI32Add, typ: mtI32, arg0: 0, arg1: 6, block: 2},         // 9: baseA + i
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 9, block: 2},     // 10: a[i]
				{op: irI32Add, typ: mtI32, arg0: 1, arg1: 6, block: 2},         // 11: baseB + i
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 11, block: 2},    // 12: b[i]
				{op: irI32Add, typ: mtI32, arg0: 10, arg1: 12, block: 2},       // 13: a[i] + b[i]
				{op: irI32Add, typ: mtI32, arg0: 7, arg1: 13, block: 2},        // 14: acc + (a[i] + b[i])
				{op: irI32Add, typ: mtI32, arg0: 6, arg1: 5, block: 2},         // 15: i + 4
				{op: irI32LtU, typ: mtI32, arg0: 15, arg1: 2, block: 2},        // 16: i+4 <u lim
			},
			phis: []irPhiDesc{
				{valID: 6, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2},
				{valID: 7, typ: mtI32, block: 1, inStart: 2, inCount: 2, inCap: 2},
			},
			phiInputs: []irPhiInput{
				{pred: 0, val: 4}, {pred: 2, val: 15},
				{pred: 0, val: 4}, {pred: 2, val: 14},
			},
		}
		// Notice loopLiveGP intentionally omits R8 (as if R8 died right at block 1's guard)
		// AND RCX is busy so srcs[1].ptrReg scans {R8, R9, R10, ...}!
		f.blocks[1].loopLiveGP = regMask(1<<uint(RCX)) | regMask(1<<uint(R11)) | regMask(1<<uint(R12)) | regMask(1<<uint(R13)) | regMask(1<<uint(R14)) | regMask(1<<uint(R15))
		e := newTestEmitter(f, shared.AMD64AVX2)
		if off := e.tryEmitSIMDReduceDAGPreLoop(1); off < 0 {
			t.Fatalf("expected tryEmitSIMDReduceDAGPreLoop to succeed")
		}
		if e.ir.simdClobGP.has(R8) {
			t.Fatalf("tryEmitSIMDReduceDAGPreLoop clobbered trap guard boundNode reg R8 as a source ptrReg!")
		}
	})

	// Subtest 4 (VEC-2): 2x pre-unrolled reduction must NOT treat add(i, 0xFFFFFFFC)+off=4 as shifted from i+off=0!
	t.Run("vec2_no_wrap_vs_memOff_shift_match", func(t *testing.T) {
		f := &irFunc{
			hasAnyLoop: true,
			rpo:        []uint16{0, 1, 2},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2, 3, 4}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{
					id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
					preds: []uint16{0, 1}, phis: []uint16{5, 6},
					nodes: []uint16{7, 8, 9, 10, 11, 12, 13}, term: irTermBranch, termCond: 13, succ0: 1, succ1: 2,
				},
				{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 6},
			},
			nodes: []irNode{
				{op: irParam, typ: mtI32, physReg: R8, block: 0},                      // 0: lim
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},         // 1: 0
				{op: irConstI32, typ: mtI32, imm64: 8, block: 0, remat: true},         // 2: step=8
				{op: irConstI32, typ: mtI32, imm64: 0xFFFFFFFC, block: 0, remat: true}, // 3: -4
				{op: irConstI32, typ: mtI32, imm64: 4, block: 0, remat: true},         // 4: 4
				{op: irPhi, typ: mtI32, physReg: R9, arg0: 0, block: 1},               // 5: i
				{op: irPhi, typ: mtI32, physReg: R10, arg0: 1, block: 1},              // 6: acc
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 5, imm32: 0, block: 1},  // 7: load(i, off=0)
				{op: irI32Add, typ: mtI32, arg0: 5, arg1: 3, block: 1},                // 8: add(i, 0xFFFFFFFC)
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 8, imm32: 8, block: 1},  // 9: load(i-4, off=8) -- wraps differently from load(i, off=4)!
				{op: irI32Add, typ: mtI32, arg0: 6, arg1: 7, block: 1},                // 10: acc + ld0
				{op: irI32Add, typ: mtI32, arg0: 10, arg1: 9, block: 1},               // 11: acc + ld0 + ld1
				{op: irI32Add, typ: mtI32, arg0: 5, arg1: 2, physReg: R9, block: 1},   // 12: i + 8
				{op: irI32LtU, typ: mtI32, arg0: 12, arg1: 0, block: 1},               // 13: i+8 < lim
			},
			phis: []irPhiDesc{
				{valID: 5, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2},
				{valID: 6, typ: mtI32, block: 1, inStart: 2, inCount: 2, inCap: 2},
			},
			phiInputs: []irPhiInput{
				{pred: 0, val: 1}, {pred: 1, val: 12},
				{pred: 0, val: 1}, {pred: 1, val: 11},
			},
		}
		if _, ok := f.matchSIMDReduceDAGLoop(1); ok {
			t.Fatalf("matchSIMDReduceDAGLoop equated wrapping add(i, -4)+off=8 with non-wrapping i+off=4")
		}
	})
}

// TestBugHuntRailIR_SIMDMapFixes covers VEC-4, VEC-5, and SHARED-MAP-1..5.
func TestBugHuntRailIR_SIMDMapFixes(t *testing.T) {
	// Subtest 1 (SHARED-MAP-1): multi-block twoBlock loop where hdr has an impure op (irLoad) must be rejected!
	t.Run("shared_map_1_twoblock_hdr_side_effect", func(t *testing.T) {
		f := &irFunc{
			hasAnyLoop: true,
			rpo:        []uint16{0, 1, 2, 3, 4},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2, 3}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{
					id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 3,
					preds: []uint16{0, 3}, phis: []uint16{4},
					nodes: []uint16{5, 6}, term: irTermBranch, termCond: 6, succ0: 2, succ1: 4,
				},
				{id: 2, loopDepth: 1, preds: []uint16{1}, nodes: []uint16{7, 8}, term: irTermJump, succ0: 3, succ1: railIRNoBlock},
				{id: 3, loopDepth: 1, preds: []uint16{2}, nodes: []uint16{9}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{id: 4, preds: []uint16{1}, term: irTermReturn, termCond: 4},
			},
			nodes: []irNode{
				{op: irParam, typ: mtI32, block: 0},                               // 0: base
				{op: irParam, typ: mtI32, block: 0},                               // 1: lim
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},     // 2: 0
				{op: irConstI32, typ: mtI32, imm64: 4, block: 0, remat: true},     // 3: 4
				{op: irPhi, typ: mtI32, arg0: 0, block: 1},                        // 4: i
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 0, block: 1},        // 5: IMPURE load in hdr!
				{op: irI32LtU, typ: mtI32, arg0: 4, arg1: 1, block: 1},            // 6: i < lim
				{op: irI32Add, typ: mtI32, arg0: 0, arg1: 4, block: 2},            // 7: base + i
				{op: irStore, typ: mtNone, sub: irMemI32, arg0: 7, arg1: 4, block: 2}, // 8: store(base+i, i)
				{op: irI32Add, typ: mtI32, arg0: 4, arg1: 3, block: 3},            // 9: i + 4
			},
			phis:      []irPhiDesc{{valID: 4, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2}},
			phiInputs: []irPhiInput{{pred: 0, val: 2}, {pred: 3, val: 9}},
		}
		var plan simdMapPlan
		if f.matchSIMDMapLoop(1, &plan) {
			t.Fatalf("matchSIMDMapLoop accepted multi-block twoBlock loop whose hdr contains an impure irLoad")
		}
	})

	// Subtest 2 (SHARED-MAP-2): diamond termCond depending on accPhi must be rejected!
	t.Run("shared_map_2_diamond_termCond_depends_on_acc", func(t *testing.T) {
		f := &irFunc{
			hasAnyLoop: true,
			rpo:        []uint16{0, 1, 2, 3, 4, 5},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2, 3, 4}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{
					id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 4,
					preds: []uint16{0, 4}, phis: []uint16{5, 6},
					nodes: []uint16{7}, term: irTermBranch, termCond: 7, succ0: 2, succ1: 3,
				},
				{id: 2, loopDepth: 1, preds: []uint16{1}, nodes: []uint16{8}, term: irTermJump, succ0: 4, succ1: railIRNoBlock},
				{id: 3, loopDepth: 1, preds: []uint16{1}, nodes: []uint16{9}, term: irTermJump, succ0: 4, succ1: railIRNoBlock},
				{
					id: 4, loopDepth: 1, preds: []uint16{2, 3}, phis: []uint16{10},
					nodes: []uint16{11, 12}, term: irTermBranch, termCond: 12, succ0: 1, succ1: 5,
				},
				{id: 5, preds: []uint16{4}, term: irTermReturn, termCond: 6},
			},
			nodes: []irNode{
				{op: irParam, typ: mtI32, block: 0},                           // 0: lim
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true}, // 1: 0
				{op: irConstI32, typ: mtI32, imm64: 1, block: 0, remat: true}, // 2: 1
				{op: irConstI32, typ: mtI32, imm64: 2, block: 0, remat: true}, // 3: 2
				{op: irConstI32, typ: mtI32, imm64: 5, block: 0, remat: true}, // 4: 5
				{op: irPhi, typ: mtI32, arg0: 0, block: 1},                    // 5: i
				{op: irPhi, typ: mtI32, arg0: 1, block: 1},                    // 6: acc
				{op: irI32GtS, typ: mtI32, arg0: 6, arg1: 4, block: 1},        // 7: diamond termCond: acc > 5!
				{op: irI32Add, typ: mtI32, arg0: 6, arg1: 2, block: 2},        // 8: acc + 1
				{op: irI32Add, typ: mtI32, arg0: 6, arg1: 3, block: 3},        // 9: acc + 2
				{op: irPhi, typ: mtI32, arg0: 2, block: 4},                    // 10: merge phi(acc+1, acc+2)
				{op: irI32Add, typ: mtI32, arg0: 5, arg1: 2, block: 4},        // 11: i + 1
				{op: irI32LtU, typ: mtI32, arg0: 11, arg1: 0, block: 4},       // 12: i+1 < lim
			},
			phis: []irPhiDesc{
				{valID: 5, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2},
				{valID: 6, typ: mtI32, block: 1, inStart: 2, inCount: 2, inCap: 2},
				{valID: 10, typ: mtI32, block: 4, inStart: 4, inCount: 2, inCap: 2},
			},
			phiInputs: []irPhiInput{
				{pred: 0, val: 1}, {pred: 4, val: 11},
				{pred: 0, val: 1}, {pred: 4, val: 10},
				{pred: 2, val: 8}, {pred: 3, val: 9},
			},
		}
		var plan simdMapPlan
		if f.matchSIMDMapLoop(1, &plan) {
			t.Fatalf("matchSIMDMapLoop accepted non-linear acc recurrence whose diamond termCond depends on acc")
		}
	})

	// Subtest 3 (SHARED-MAP-4): 2x preUnroll where both lanes store unshifted `i` must be rejected!
	t.Run("shared_map_4_preUnroll_unshifted_phi_rejected", func(t *testing.T) {
		f := &irFunc{
			hasAnyLoop: true,
			rpo:        []uint16{0, 1, 2},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2, 3, 4}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{
					id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
					preds: []uint16{0, 1}, phis: []uint16{5},
					nodes: []uint16{6, 7, 8, 9, 10, 11}, term: irTermBranch, termCond: 11, succ0: 1, succ1: 2,
				},
				{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 5},
			},
			nodes: []irNode{
				{op: irParam, typ: mtI32, block: 0},                               // 0: base (note: node 0 is loop-inv!)
				{op: irParam, typ: mtI32, block: 0},                               // 1: lim
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},     // 2: 0
				{op: irConstI32, typ: mtI32, imm64: 2, block: 0, remat: true},     // 3: step=2
				{op: irConstI32, typ: mtI32, imm64: 1, block: 0, remat: true},     // 4: 1
				{op: irPhi, typ: mtI32, arg0: 0, block: 1},                        // 5: i (arg0==0 == phiDesc 0!)
				{op: irI32Shl, typ: mtI32, arg0: 5, arg1: 3, block: 1},            // 6: i << 2
				{op: irI32Add, typ: mtI32, arg0: 0, arg1: 6, block: 1},            // 7: base + i*4
				{op: irStore, typ: mtNone, sub: irMemI32, arg0: 7, arg1: 5, imm32: 0, block: 1}, // 8: dst[i] = i
				{op: irStore, typ: mtNone, sub: irMemI32, arg0: 7, arg1: 5, imm32: 4, block: 1}, // 9: dst[i+1] = i (NOT i+1!)
				{op: irI32Add, typ: mtI32, arg0: 5, arg1: 3, block: 1},            // 10: i + 2
				{op: irI32LtU, typ: mtI32, arg0: 10, arg1: 1, block: 1},           // 11: i+2 < lim
			},
			phis:      []irPhiDesc{{valID: 5, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2}},
			phiInputs: []irPhiInput{{pred: 0, val: 2}, {pred: 1, val: 10}},
		}
		var plan simdMapPlan
		if f.matchSIMDMapLoop(1, &plan) {
			t.Fatalf("matchSIMDMapLoop falsely matched 2x preUnroll where lane 1 stored unshifted i (irPhi.arg0 bug)")
		}
	})

	// Subtest 4 (SHARED-MAP-5 & VEC-4): Post-store load from same stream must reject cleanly with zero bytes emitted!
	t.Run("shared_map_5_and_vec4_post_store_load_no_orphan_bytes", func(t *testing.T) {
		f := &irFunc{
			hasAnyLoop: true,
			rpo:        []uint16{0, 1, 2},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2, 3, 4}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{
					id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
					preds: []uint16{0, 1}, phis: []uint16{5, 6},
					nodes: []uint16{7, 8, 9, 10, 11, 12, 13, 14}, term: irTermBranch, termCond: 14, succ0: 1, succ1: 2,
				},
				{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 6},
			},
			nodes: []irNode{
				{op: irParam, typ: mtI32, physReg: R8, block: 0},                            // 0: dst
				{op: irParam, typ: mtI32, physReg: R9, block: 0},                            // 1: src
				{op: irParam, typ: mtI32, physReg: R10, block: 0},                           // 2: lim
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},               // 3: 0
				{op: irConstI32, typ: mtI32, imm64: 4, block: 0, remat: true},               // 4: 4
				{op: irPhi, typ: mtI32, physReg: R11, arg0: 0, block: 1},                    // 5: i
				{op: irPhi, typ: mtI32, physReg: R12, arg0: 1, block: 1},                    // 6: acc
				{op: irI32Add, typ: mtI32, arg0: 1, arg1: 5, block: 1},                      // 7: src + i
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 7, block: 1},                  // 8: v = src[i]
				{op: irI32Add, typ: mtI32, arg0: 0, arg1: 5, block: 1},                      // 9: dst + i
				{op: irStore, typ: mtNone, sub: irMemI32, arg0: 9, arg1: 8, block: 1},       // 10: dst[i] = v (STORE FIRST!)
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 9, block: 1},                  // 11: POST-STORE load of dst[i]!
				{op: irI32Add, typ: mtI32, arg0: 6, arg1: 11, block: 1},                     // 12: acc += dst[i]
				{op: irI32Add, typ: mtI32, arg0: 5, arg1: 4, block: 1},                      // 13: i + 4
				{op: irI32LtU, typ: mtI32, arg0: 13, arg1: 2, block: 1},                     // 14: i+4 < lim
			},
			phis: []irPhiDesc{
				{valID: 5, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2},
				{valID: 6, typ: mtI32, block: 1, inStart: 2, inCount: 2, inCap: 2},
			},
			phiInputs: []irPhiInput{
				{pred: 0, val: 3}, {pred: 1, val: 13},
				{pred: 0, val: 3}, {pred: 1, val: 12},
			},
		}
		e := newTestEmitter(f, shared.AMD64AVX2)
		before := e.f.a.Len()
		if off := e.tryEmitSIMDMapPreLoop(1); off >= 0 {
			t.Fatalf("tryEmitSIMDMapPreLoop vectorized loop with post-store load on the exact same stream!")
		}
		if e.f.a.Len() != before {
			t.Fatalf("tryEmitSIMDMapPreLoop left %d orphan bytes in a.B after returning -1", e.f.a.Len()-before)
		}
	})

	// Subtest 5 (VEC-5): delayYMM, hTmp, and XMM0 must be recorded in e.ir.simdClobFP!
	t.Run("vec5_simdClobFP_includes_delay_hTmp_xmm0", func(t *testing.T) {
		f := &irFunc{
			hasAnyLoop: true,
			rpo:        []uint16{0, 1, 2},
			blocks: []irBlock{
				{id: 0, nodes: []uint16{0, 1, 2, 3, 4}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
				{
					id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
					preds: []uint16{0, 1}, phis: []uint16{5, 6, 7},
					nodes: []uint16{8, 9, 10, 11, 12, 13, 14, 15}, term: irTermBranch, termCond: 15, succ0: 1, succ1: 2,
				},
				{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 6},
			},
			nodes: []irNode{
				{op: irParam, typ: mtI32, physReg: R8, block: 0},                        // 0: src
				{op: irParam, typ: mtI32, physReg: R9, block: 0},                        // 1: dst
				{op: irParam, typ: mtI32, physReg: R10, block: 0},                       // 2: lim
				{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},           // 3: 0
				{op: irConstI32, typ: mtI32, imm64: 4, block: 0, remat: true},           // 4: 4
				{op: irPhi, typ: mtI32, physReg: R11, arg0: 0, block: 1},                // 5: i
				{op: irPhi, typ: mtI32, physReg: R12, arg0: 1, block: 1},                // 6: acc
				{op: irPhi, typ: mtI32, physReg: R13, arg0: 2, block: 1},                // 7: delay (prev)
				{op: irI32Add, typ: mtI32, arg0: 0, arg1: 5, block: 1},                  // 8: src + i
				{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 8, block: 1},              // 9: cur = src[i]
				{op: irI32Sub, typ: mtI32, arg0: 9, arg1: 7, block: 1},                  // 10: diff = cur - prev
				{op: irI32Add, typ: mtI32, arg0: 1, arg1: 5, block: 1},                  // 11: dst + i
				{op: irStore, typ: mtNone, sub: irMemI32, arg0: 11, arg1: 10, block: 1}, // 12: dst[i] = diff
				{op: irI32Add, typ: mtI32, arg0: 6, arg1: 10, block: 1},                 // 13: acc += diff
				{op: irI32Add, typ: mtI32, arg0: 5, arg1: 4, block: 1},                  // 14: i + 4
				{op: irI32LtU, typ: mtI32, arg0: 14, arg1: 2, block: 1},                 // 15: i+4 < lim
			},
			phis: []irPhiDesc{
				{valID: 5, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2},
				{valID: 6, typ: mtI32, block: 1, inStart: 2, inCount: 2, inCap: 2},
				{valID: 7, typ: mtI32, block: 1, inStart: 4, inCount: 2, inCap: 2},
			},
			phiInputs: []irPhiInput{
				{pred: 0, val: 3}, {pred: 1, val: 14},
				{pred: 0, val: 3}, {pred: 1, val: 13},
				{pred: 0, val: 3}, {pred: 1, val: 9},
			},
		}
		e := newTestEmitter(f, shared.AMD64AVX2)
		if off := e.tryEmitSIMDMapPreLoop(1); off < 0 {
			t.Fatalf("expected tryEmitSIMDMapPreLoop to succeed on delay+acc loop")
		}
		if !e.ir.simdClobFP.has(0) {
			t.Fatalf("expected XMM0 to be marked in simdClobFP, got %#x", uint32(e.ir.simdClobFP))
		}
		// At least accYMM, delayYMM, scratch, and hTmp (>= 4 distinct XMM regs) must be marked clobbered.
		cnt := 0
		for r := Reg(0); r < 16; r++ {
			if e.ir.simdClobFP.has(r) {
				cnt++
			}
		}
		if cnt < 4 {
			t.Fatalf("expected >=4 XMM regs in simdClobFP (including delayYMM & hTmp), got %d (%#x)", cnt, uint32(e.ir.simdClobFP))
		}
	})
}

// TestBugHuntRailIR_SIMDArrayUnrolledAliasBailsWithoutDistinctReload covers VEC-10:
// In a 2x unrolled Pattern 1 min-plus loop where both lanes share the same scalarLoadID
// (not distinct post-store reloads), the alias split path must bail to scalar (no bridge!).
func TestBugHuntRailIR_SIMDArrayUnrolledAliasBailsWithoutDistinctReload(t *testing.T) {
	f := &irFunc{
		hasAnyLoop: true,
		rpo:        []uint16{0, 1, 2},
		blocks: []irBlock{
			{id: 0, nodes: []uint16{0, 1, 2, 3, 4, 5}, term: irTermJump, succ0: 1, succ1: railIRNoBlock},
			{
				id: 1, isLoopHdr: true, loopDepth: 1, loopEndBlk: 1,
				preds: []uint16{0, 1}, phis: []uint16{6},
				nodes: []uint16{7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23},
				term: irTermBranch, termCond: 23, succ0: 1, succ1: 2,
			},
			{id: 2, preds: []uint16{1}, term: irTermReturn, termCond: 6},
		},
		nodes: []irNode{
			{op: irParam, typ: mtI32, physReg: R8, block: 0},                            // 0: dstBase
			{op: irParam, typ: mtI32, physReg: R9, block: 0},                            // 1: srcBase
			{op: irParam, typ: mtI32, physReg: R10, block: 0},                           // 2: sAddr
			{op: irParam, typ: mtI32, physReg: R11, block: 0},                           // 3: lim
			{op: irConstI32, typ: mtI32, imm64: 0, block: 0, remat: true},               // 4: 0
			{op: irConstI32, typ: mtI32, imm64: 8, block: 0, remat: true},               // 5: step=8 (2x unroll!)
			{op: irPhi, typ: mtI32, physReg: R12, arg0: 0, block: 1},                    // 6: j
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 2, imm32: 0, block: 1},        // 7: SHARED *sAddr loaded ONCE!
			// Lane 0 (off 0):
			{op: irI32Add, typ: mtI32, arg0: 0, arg1: 6, block: 1},                      // 8: dst + j
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 8, imm32: 0, block: 1},        // 9: dst[j]
			{op: irI32Add, typ: mtI32, arg0: 1, arg1: 6, block: 1},                      // 10: src + j
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 10, imm32: 0, block: 1},       // 11: src[j]
			{op: irI32Add, typ: mtI32, arg0: 11, arg1: 7, block: 1},                     // 12: src[j] + *sAddr
			{op: irI32LtS, typ: mtI32, arg0: 12, arg1: 9, block: 1},                     // 13: cmp0
			{op: irSelect, typ: mtI32, arg0: 12, arg1: 9, arg2: 13, block: 1},           // 14: min0
			{op: irStore, typ: mtNone, sub: irMemI32, arg0: 8, arg1: 14, imm32: 0, block: 1}, // 15: store0
			// Lane 1 (off 4), reusing SHARED node 7!
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 8, imm32: 4, block: 1},        // 16: dst[j+4]
			{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 10, imm32: 4, block: 1},       // 17: src[j+4]
			{op: irI32Add, typ: mtI32, arg0: 17, arg1: 7, block: 1},                     // 18: src[j+4] + *sAddr (SAME node 7!)
			{op: irI32LtS, typ: mtI32, arg0: 18, arg1: 16, block: 1},                    // 19: cmp1
			{op: irSelect, typ: mtI32, arg0: 18, arg1: 16, arg2: 19, block: 1},          // 20: min1
			{op: irStore, typ: mtNone, sub: irMemI32, arg0: 8, arg1: 20, imm32: 4, block: 1}, // 21: store1
			{op: irI32Add, typ: mtI32, arg0: 6, arg1: 5, physReg: R12, block: 1},         // 22: j + 8
			{op: irI32LtU, typ: mtI32, arg0: 22, arg1: 3, block: 1},                     // 23: j+8 < lim
		},
		phis:      []irPhiDesc{{valID: 6, typ: mtI32, block: 1, inStart: 0, inCount: 2, inCap: 2}},
		phiInputs: []irPhiInput{{pred: 0, val: 4}, {pred: 1, val: 22}},
	}
	eShared := newTestEmitter(f, shared.AMD64SSE41)
	offShared := eShared.tryEmitSIMDArrayPreLoop(1)
	if offShared < 0 {
		t.Fatalf("expected Pattern 1 to emit fast path for 2x unrolled loop")
	}
	// Now give lane 1 its OWN distinct post-store reload of *sAddr (after store0 = node 15).
	fDistinct := *f
	fDistinct.nodes = append([]irNode(nil), f.nodes...)
	fDistinct.blocks = append([]irBlock(nil), f.blocks...)
	fDistinct.nodes = append(fDistinct.nodes, irNode{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 2, imm32: 0, block: 1}) // 24
	fDistinct.nodes[18].arg1 = 24
	fDistinct.blocks[1].nodes = []uint16{7, 8, 9, 10, 11, 12, 13, 14, 15, 24, 16, 17, 18, 19, 20, 21, 22, 23}
	eDistinct := newTestEmitter(&fDistinct, shared.AMD64SSE41)
	offDistinct := eDistinct.tryEmitSIMDArrayPreLoop(1)
	if offDistinct < 0 {
		t.Fatalf("expected Pattern 1 to emit fast+bridge path when lane 1 has distinct post-store reload")
	}
	// When lane 1 has a distinct post-store reload, the 4-element scalar bridge IS emitted
	// (strictly larger code than the bail-only split path when shared).
	if len(eShared.f.a.B) >= len(eDistinct.f.a.B) {
		t.Fatalf("expected shared scalarLoadID to bail instead of emitting scalar bridge (shared=%d bytes, distinct=%d bytes)",
			len(eShared.f.a.B), len(eDistinct.f.a.B))
	}
}

// TestBugHuntRailIR_RematExtendsBaseIntervalForHi32 covers RIR-REG-8:
// Same-block rematerialization of `v = add(bNd, const)` must extend bNd's
// interval in f.intervals up to maxUsePos[v] so irAltHi32 cannot clobber bNd.physReg.
func TestBugHuntRailIR_RematExtendsBaseIntervalForHi32(t *testing.T) {
	// Create enough live GP values so regalloc spills node v = add(bNd, 4) and
	// marks it remat, with bNd's only direct use being v (at pos 20) while v is
	// used later in the same block (at pos 30).
	f := &irFunc{
		rpo: []uint16{0},
		blocks: []irBlock{{
			id:         0,
			loopEndBlk: railIRNoBlock,
			term:       irTermReturn,
		}},
	}
	// Add 12 live params + 1 base param (bNd = node 12) + const 4 (node 13) + v = add(bNd, 4) (node 14)
	// + chain of adds keeping all 12 params live across v and using v at the end.
	for i := 0; i < 13; i++ {
		f.nodes = append(f.nodes, irNode{op: irParam, typ: mtI32, imm32: uint32(i), block: 0, physReg: regNone, homeSlot: railIRNoSlot})
		f.blocks[0].nodes = append(f.blocks[0].nodes, uint16(i))
	}
	f.nParams = 13
	c4 := uint16(len(f.nodes))
	f.nodes = append(f.nodes, irNode{op: irConstI32, typ: mtI32, imm64: 4, block: 0, physReg: regNone, homeSlot: railIRNoSlot, remat: true})
	f.blocks[0].nodes = append(f.blocks[0].nodes, c4)
	vID := uint16(len(f.nodes))
	f.nodes = append(f.nodes, irNode{op: irI32Add, typ: mtI32, arg0: 12, arg1: c4, block: 0, physReg: regNone, homeSlot: railIRNoSlot})
	f.blocks[0].nodes = append(f.blocks[0].nodes, vID)
	// Sum params 0..11 after vID so register pressure forces a spill, then finally add vID!
	acc := uint16(0)
	for i := uint16(1); i < 12; i++ {
		nid := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{op: irI32Add, typ: mtI32, arg0: acc, arg1: i, block: 0, physReg: regNone, homeSlot: railIRNoSlot})
		f.blocks[0].nodes = append(f.blocks[0].nodes, nid)
		acc = nid
	}
	finalID := uint16(len(f.nodes))
	f.nodes = append(f.nodes, irNode{op: irI32Add, typ: mtI32, arg0: acc, arg1: vID, block: 0, physReg: regNone, homeSlot: railIRNoSlot})
	f.blocks[0].nodes = append(f.blocks[0].nodes, finalID)
	f.blocks[0].termCond = finalID
	f.resultType = mtI32

	// Exclude all GP regs except R8..R11 (4 regs) so regalloc is guaranteed to spill
	// and rematerialize vID (or spill others while keeping bNd=12 in a reg if allocated).
	exclude := regMask(1<<uint(RCX)) | regMask(1<<uint(RDI)) | regMask(1<<uint(RSI)) | regMask(1<<uint(RBP)) |
		regMask(1<<uint(R12)) | regMask(1<<uint(R13)) | regMask(1<<uint(R14)) | regMask(1<<uint(R15))
	if err := f.runRegAlloc(0, 0, exclude, nil, false, true, true, true, false); err != nil {
		t.Fatalf("runRegAlloc failed: %v", err)
	}
	if f.nodes[vID].remat {
		var bEnd, vUsePos int32
		vUsePos = f.nodes[finalID].pos
		for _, iv := range f.intervals {
			if iv.val == 12 && iv.end > bEnd {
				bEnd = iv.end
			}
		}
		if bEnd < vUsePos {
			t.Fatalf("remat base node 12 interval end=%d < remat maxUsePos=%d", bEnd, vUsePos)
		}
	}
}
