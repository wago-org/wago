// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// TestBugHuntRailIR_SkipBlockType0x63_0x64 covers AMD64-BLD-1:
// scanLoopWrittenLocals, skipConstIfArm, and canInlineCallee must consume the
// heaptype SLEB128 following 0x63/0x64 blocktypes.
func TestBugHuntRailIR_SkipBlockType0x63_0x64(t *testing.T) {
	// scanLoopWrittenLocals across a nested block with 0x63 0x21 (heaptype byte == 0x21 local.set!).
	body := []byte{
		0x02, 0x63, 0x21, // block (ref null type 33)
		0x0b,       // end inner block
		0x21, 0x00, // local.set 0
		0x0b, // end loop
	}
	b := &irBuilder{localTypes: []MachineType{MtI32}}
	r := wasm.NewReader(body)
	written, ok := b.scanLoopWrittenLocals(r, nil)
	if !ok || len(written) != 1 || written[0] != 0 {
		t.Fatalf("scanLoopWrittenLocals = (%v, %v), want ([0], true)", written, ok)
	}

	// skipConstIfArm across a nested block with 0x64 0x0b (heaptype byte == 0x0b end!).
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
// elimRedundantZeroExt must not eliminate OpI64ExtendI32U on OpI32Smulh (whose
// upper 32 bits are sign-extended by SAR, not zero-extended).
func TestBugHuntRailIR_ElimRedundantZeroExtKeepsI32Smulh(t *testing.T) {
	f := &Func{
		RPO: []uint16{0},
		Blocks: []Block{{
			ID:       0,
			Nodes:    []uint16{0, 1, 2, 3},
			Term:     TermReturn,
			TermCond: 3,
		}},
		Nodes: []Node{
			{Op: OpParam, Typ: MtI32, Block: 0},
			{Op: OpConstI32, Typ: MtI32, Imm64: 0x55555556, Block: 0, Remat: true},
			{Op: OpI32Smulh, Typ: MtI32, Arg0: 0, Arg1: 1, Block: 0},
			{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: 2, Arg1: NoVal, Block: 0},
		},
	}
	f.elimRedundantZeroExt()
	if f.Nodes[3].Dead || f.Blocks[0].TermCond != 3 {
		t.Fatalf("elimRedundantZeroExt dropped OpI64ExtendI32U on OpI32Smulh")
	}
}

// TestBugHuntRailIR_UnrollSmallInnerLoopsCountsPhiBackValUses covers RIR-OPT-1:
// unrollSmallInnerLoops must count Phi backVal uses so a Phi whose value or backVal
// is also consumed by another Phi's back-edge is not split into dual accumulators.
func TestBugHuntRailIR_UnrollSmallInnerLoopsCountsPhiBackValUses(t *testing.T) {
	f := &Func{
		HasAnyLoop: true,
		RPO:        []uint16{0, 1, 2},
		Blocks: []Block{
			{ID: 0, Nodes: []uint16{0, 1, 2}, Term: TermJump, Succ0: 1, Succ1: NoBlock},
			{
				ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
				Preds: []uint16{0, 1}, Phis: []uint16{3, 4},
				Nodes: []uint16{5, 6}, Term: TermBranch, TermCond: 6, Succ0: 1, Succ1: 2,
			},
			{ID: 2, Preds: []uint16{1}, Term: TermReturn, TermCond: 4},
		},
		Nodes: []Node{
			{Op: OpParam, Typ: MtI32, Block: 0},                           // 0: n
			{Op: OpConstI32, Typ: MtI32, Imm64: 0, Block: 0, Remat: true}, // 1: 0
			{Op: OpConstI32, Typ: MtI32, Imm64: 1, Block: 0, Remat: true}, // 2: 1
			{Op: OpPhi, Typ: MtI32, Arg0: 0, Block: 1},                    // 3: phi0 (acc)
			{Op: OpPhi, Typ: MtI32, Arg0: 1, Block: 1},                    // 4: phi1 (prev = old phi0)
			{Op: OpI32Add, Typ: MtI32, Arg0: 3, Arg1: 2, Block: 1},        // 5: phi0 + 1
			{Op: OpI32LtU, Typ: MtI32, Arg0: 5, Arg1: 0, Block: 1},        // 6: (phi0+1) <u n
		},
		Phis: []PhiDesc{
			{ValID: 3, Typ: MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2},
			{ValID: 4, Typ: MtI32, Block: 1, InStart: 2, InCount: 2, InCap: 2},
		},
		PhiInputs: []PhiInput{
			{Pred: 0, Val: 1}, {Pred: 1, Val: 5},
			{Pred: 0, Val: 1}, {Pred: 1, Val: 3},
		},
	}
	origPhiCnt := len(f.Blocks[1].Phis)
	(&zColdFunc{f}).unrollSmallInnerLoops(4)
	if len(f.Blocks[1].Phis) > origPhiCnt {
		t.Fatalf("unrollSmallInnerLoops split phi0 into dual accumulators despite phi1 backVal using phi0 (phis=%d)", len(f.Blocks[1].Phis))
	}
}

// TestBugHuntRailIR_CombineAdjacentByteLoadsEpochAcrossBlocks covers RIR-OPT-2:
// loadEpoch must advance monotonically across blocks so a byte load from an
// earlier block (separated by a store or control flow) is never combined with a
// byte load in a later block.
func TestBugHuntRailIR_CombineAdjacentByteLoadsEpochAcrossBlocks(t *testing.T) {
	f := &Func{
		RPO: []uint16{0, 1},
		Blocks: []Block{
			{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4}, Term: TermJump, Succ0: 1, Succ1: NoBlock},
			{ID: 1, Preds: []uint16{0}, Nodes: []uint16{5, 6, 7, 8}, Term: TermReturn, TermCond: 7},
		},
		Nodes: []Node{
			{Op: OpParam, Typ: MtI32, Block: 0},                                 // 0: ptr
			{Op: OpLoad, Typ: MtI32, Sub: MemI8U, Arg0: 0, Imm32: 0, Block: 0},  // 1: b0 = load8_u(ptr+0)
			{Op: OpConstI32, Typ: MtI32, Imm64: 99, Block: 0, Remat: true},      // 2: 99
			{Op: OpStore, Typ: MtNone, Sub: MemI8U, Arg0: 0, Arg1: 2, Block: 0}, // 3: store8(ptr+0, 99)
			{Op: OpConstI32, Typ: MtI32, Imm64: 8, Block: 0, Remat: true},       // 4: 8
			{Op: OpLoad, Typ: MtI32, Sub: MemI8U, Arg0: 0, Imm32: 1, Block: 1},  // 5: b1 = load8_u(ptr+1)
			{Op: OpI32Shl, Typ: MtI32, Arg0: 5, Arg1: 4, Block: 1},              // 6: b1 << 8
			{Op: OpI32Or, Typ: MtI32, Arg0: 6, Arg1: 1, Block: 1},               // 7: (b1 << 8) | b0
			{Op: OpNop, Typ: MtNone, Block: 1},                                  // 8: pad len(b.Nodes)>=4
		},
	}
	if (&zRareFunc{f}).combineAdjacentByteLoads() {
		t.Fatalf("combineAdjacentByteLoads combined loads across blocks separated by a store!")
	}
}

// TestBugHuntRailIR_RotateTopTestedLoopsKeepsExitPhiUsedHdrNode covers RIR-OPT-4:
// rotateTopTestedLoops must not rotate and delete a header node referenced by an
// exit-block Phi (whose useBlk==hdrID but phiBlk==exitID).
func TestBugHuntRailIR_RotateTopTestedLoopsKeepsExitPhiUsedHdrNode(t *testing.T) {
	f := &Func{
		HasAnyLoop: true,
		RPO:        []uint16{0, 1, 2, 3},
		Blocks: []Block{
			{ID: 0, Nodes: []uint16{0, 1, 2}, Term: TermJump, Succ0: 1, Succ1: NoBlock},
			{
				ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 2,
				Preds: []uint16{0, 2}, Phis: []uint16{3},
				Nodes: []uint16{4, 5}, Term: TermBranch, TermCond: 5, Succ0: 2, Succ1: 3,
			},
			{ID: 2, LoopDepth: 1, Preds: []uint16{1}, Nodes: []uint16{6}, Term: TermJump, Succ0: 1, Succ1: NoBlock},
			{ID: 3, Preds: []uint16{1}, Phis: []uint16{7}, Term: TermReturn, TermCond: 7},
		},
		Nodes: []Node{
			{Op: OpParam, Typ: MtI32, Block: 0},                           // 0: n
			{Op: OpConstI32, Typ: MtI32, Imm64: 0, Block: 0, Remat: true}, // 1: 0
			{Op: OpConstI32, Typ: MtI32, Imm64: 1, Block: 0, Remat: true}, // 2: 1
			{Op: OpPhi, Typ: MtI32, Arg0: 0, Block: 1},                    // 3: i
			{Op: OpI32Add, Typ: MtI32, Arg0: 3, Arg1: 2, Block: 1},        // 4: hdr node used by exit Phi!
			{Op: OpI32LtS, Typ: MtI32, Arg0: 3, Arg1: 0, Block: 1},        // 5: i < n
			{Op: OpI32Add, Typ: MtI32, Arg0: 3, Arg1: 2, Block: 2},        // 6: i + 1 (body)
			{Op: OpPhi, Typ: MtI32, Arg0: 1, Block: 3},                    // 7: exit Phi reading node 4
		},
		Phis: []PhiDesc{
			{ValID: 3, Typ: MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2},
			{ValID: 7, Typ: MtI32, Block: 3, InStart: 2, InCount: 1, InCap: 1},
		},
		PhiInputs: []PhiInput{
			{Pred: 0, Val: 1}, {Pred: 2, Val: 6},
			{Pred: 1, Val: 4},
		},
	}
	if (&zColdFunc{f}).rotateTopTestedLoops(false) {
		t.Fatalf("rotateTopTestedLoops rotated loop and deleted header node 4 used by exit-block Phi 7")
	}
}

// TestBugHuntRailIR_SemiDiamondSharedVFAndUseBeforeDef covers RIR-OPT-6:
// 1. Two Phis in merge block sharing vF must not mutate vF in place.
// 2. Rewriting another OpSelect in branchArm to xNext must not create use-before-def.
func TestBugHuntRailIR_SemiDiamondSharedVFAndUseBeforeDef(t *testing.T) {
	t.Run("shared_vF_not_mutated", func(t *testing.T) {
		f := &Func{
			RPO: []uint16{0, 1, 2, 3},
			Blocks: []Block{
				{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4}, Term: TermBranch, TermCond: 3, Succ0: 1, Succ1: 2},
				{ID: 1, Preds: []uint16{0}, Nodes: []uint16{5}, Term: TermJump, Succ0: 3, Succ1: NoBlock},
				{ID: 2, Preds: []uint16{0}, Nodes: []uint16{6, 7, 8}, Term: TermBranch, TermCond: 6, Succ0: 3, Succ1: 3},
				{ID: 3, Preds: []uint16{1, 2}, Phis: []uint16{9, 10}, Term: TermReturn, TermCond: 9},
			},
			Nodes: []Node{
				{Op: OpParam, Typ: MtI32, Block: 0},                             // 0: x
				{Op: OpConstI32, Typ: MtI32, Imm64: 1, Block: 0, Remat: true},   // 1: 1
				{Op: OpConstI32, Typ: MtI32, Imm64: 2, Block: 0, Remat: true},   // 2: 2
				{Op: OpI32Eq, Typ: MtI32, Arg0: 0, Arg1: 1, Block: 0},           // 3: x == 1 (condID)
				{Op: OpConstI32, Typ: MtI32, Imm64: 99, Block: 0, Remat: true},  // 4: 99
				{Op: OpI32Add, Typ: MtI32, Arg0: 0, Arg1: 1, Block: 1},          // 5: x + 1 (vT0)
				{Op: OpI32Eq, Typ: MtI32, Arg0: 0, Arg1: 2, Block: 2},           // 6: x == 2 (mutExInnerCond)
				{Op: OpI32Add, Typ: MtI32, Arg0: 0, Arg1: 2, Block: 2},          // 7: x + 2 (oldSub)
				{Op: OpSelect, Typ: MtI32, Arg0: 7, Arg1: 0, Arg2: 6, Block: 2}, // 8: vF = select(x+2, x, x==2)
				{Op: OpPhi, Typ: MtI32, Arg0: 0, Block: 3},                      // 9: phi0(vT=5, vF=8)
				{Op: OpPhi, Typ: MtI32, Arg0: 1, Block: 3},                      // 10: phi1(vT=4, vF=8)
			},
			Phis: []PhiDesc{
				{ValID: 9, Typ: MtI32, Block: 3, InStart: 0, InCount: 2, InCap: 2},
				{ValID: 10, Typ: MtI32, Block: 3, InStart: 2, InCount: 2, InCap: 2},
			},
			PhiInputs: []PhiInput{
				{Pred: 1, Val: 5}, {Pred: 2, Val: 8},
				{Pred: 1, Val: 4}, {Pred: 2, Val: 8},
			},
		}
		f.Blocks = append(f.Blocks, Block{ID: 4, Preds: []uint16{2}, Term: TermReturn, TermCond: 4})
		f.Blocks[2].Succ1 = 4
		f.RPO = append(f.RPO, 4)
		f.ifConvertDiamonds(false)
		if f.Nodes[8].Arg0 != 7 {
			t.Fatalf("shared vF node 8 was mutated in place: Arg0=%d, want 7", f.Nodes[8].Arg0)
		}
	})

	t.Run("no_use_before_def_on_earlier_select", func(t *testing.T) {
		f := &Func{
			RPO: []uint16{0, 1, 2, 3, 4},
			Blocks: []Block{
				{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4}, Term: TermBranch, TermCond: 3, Succ0: 1, Succ1: 2},
				{ID: 1, Preds: []uint16{0}, Nodes: []uint16{5}, Term: TermJump, Succ0: 3, Succ1: NoBlock},
				{ID: 2, Preds: []uint16{0}, Nodes: []uint16{6, 7, 8, 9}, Term: TermBranch, TermCond: 6, Succ0: 3, Succ1: 4},
				{ID: 3, Preds: []uint16{1, 2}, Phis: []uint16{10}, Term: TermReturn, TermCond: 10},
				{ID: 4, Preds: []uint16{2}, Term: TermReturn, TermCond: 8},
			},
			Nodes: []Node{
				{Op: OpParam, Typ: MtI32, Block: 0},                             // 0: x
				{Op: OpConstI32, Typ: MtI32, Imm64: 1, Block: 0, Remat: true},   // 1: 1
				{Op: OpConstI32, Typ: MtI32, Imm64: 2, Block: 0, Remat: true},   // 2: 2
				{Op: OpI32Eq, Typ: MtI32, Arg0: 0, Arg1: 1, Block: 0},           // 3: x == 1
				{Op: OpConstI32, Typ: MtI32, Imm64: 0, Block: 0, Remat: true},   // 4: 0
				{Op: OpI32Add, Typ: MtI32, Arg0: 0, Arg1: 1, Block: 1},          // 5: x + 1
				{Op: OpI32Eq, Typ: MtI32, Arg0: 0, Arg1: 2, Block: 2},           // 6: x == 2
				{Op: OpI32Add, Typ: MtI32, Arg0: 0, Arg1: 2, Block: 2},          // 7: oldSub = x + 2
				{Op: OpSelect, Typ: MtI32, Arg0: 7, Arg1: 4, Arg2: 6, Block: 2}, // 8: EARLIER select using oldSub!
				{Op: OpSelect, Typ: MtI32, Arg0: 7, Arg1: 0, Arg2: 6, Block: 2}, // 9: vF = select(oldSub, x, x==2)
				{Op: OpPhi, Typ: MtI32, Arg0: 0, Block: 3},                      // 10: phi(5, 9)
			},
			Phis: []PhiDesc{
				{ValID: 10, Typ: MtI32, Block: 3, InStart: 0, InCount: 2, InCap: 2},
			},
			PhiInputs: []PhiInput{
				{Pred: 1, Val: 5}, {Pred: 2, Val: 9},
			},
		}
		f.ifConvertDiamonds(false)
		posOf := make(map[uint16]int, len(f.Blocks[0].Nodes))
		for idx, nid := range f.Blocks[0].Nodes {
			posOf[nid] = idx
		}
		for idx, nid := range f.Blocks[0].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			args, nA, _ := f.NodeArgs(nd)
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
// TermCond is used outside the block.
func TestBugHuntRailIR_SwitchChainKeepsExternallyUsedTermCond(t *testing.T) {
	f := &Func{
		RPO: []uint16{0, 1, 2, 3, 4, 5, 6},
		Blocks: []Block{
			{ID: 0, Nodes: []uint16{0, 1, 2}, Term: TermBranch, TermCond: 2, Succ0: 5, Succ1: 1},
			{ID: 1, Preds: []uint16{0}, Nodes: []uint16{3, 4}, Term: TermBranch, TermCond: 4, Succ0: 5, Succ1: 2},
			{ID: 2, Preds: []uint16{1}, Nodes: []uint16{5, 6}, Term: TermBranch, TermCond: 6, Succ0: 5, Succ1: 3},
			{ID: 3, Preds: []uint16{2}, Nodes: []uint16{7, 8}, Term: TermBranch, TermCond: 8, Succ0: 5, Succ1: 4},
			{ID: 4, Preds: []uint16{3}, Nodes: []uint16{9, 10}, Term: TermBranch, TermCond: 10, Succ0: 5, Succ1: 6},
			{ID: 5, Preds: []uint16{0, 1, 2, 3, 4}, Term: TermReturn, TermCond: 4},
			{ID: 6, Preds: []uint16{4}, Term: TermReturn, TermCond: 0},
		},
		Nodes: []Node{
			{Op: OpParam, Typ: MtI32, Block: 0},
			{Op: OpConstI32, Typ: MtI32, Imm64: 0, Block: 0, Remat: true},
			{Op: OpI32Eq, Typ: MtI32, Arg0: 0, Arg1: 1, Block: 0},
			{Op: OpConstI32, Typ: MtI32, Imm64: 1, Block: 1, Remat: true},
			{Op: OpI32Eq, Typ: MtI32, Arg0: 0, Arg1: 3, Block: 1},
			{Op: OpConstI32, Typ: MtI32, Imm64: 2, Block: 2, Remat: true},
			{Op: OpI32Eq, Typ: MtI32, Arg0: 0, Arg1: 5, Block: 2},
			{Op: OpConstI32, Typ: MtI32, Imm64: 3, Block: 3, Remat: true},
			{Op: OpI32Eq, Typ: MtI32, Arg0: 0, Arg1: 7, Block: 3},
			{Op: OpConstI32, Typ: MtI32, Imm64: 4, Block: 4, Remat: true},
			{Op: OpI32Eq, Typ: MtI32, Arg0: 0, Arg1: 9, Block: 4},
		},
	}
	if (&zColdFunc{f}).foldSwitchChainsToBrTable() {
		t.Fatalf("foldSwitchChainsToBrTable folded chain and dropped intermediate TermCond node 4 used by block 5")
	}
}

// TestBugHuntRailIR_ForwardDominatedLoadsStrongerCond covers RIR-OPT-8:
// forwardDominatedLoads must not set fAddrSafe=true when load2's condition (c1 & c2)
// is strictly stronger than load1's condition (c1).
func TestBugHuntRailIR_ForwardDominatedLoadsStrongerCond(t *testing.T) {
	f := &Func{
		RPO: []uint16{0},
		Blocks: []Block{{
			ID:       0,
			Nodes:    []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
			Term:     TermReturn,
			TermCond: 10,
		}},
		Nodes: []Node{
			{Op: OpParam, Typ: MtI32, Block: 0},
			{Op: OpParam, Typ: MtI32, Block: 0},
			{Op: OpParam, Typ: MtI32, Block: 0},
			{Op: OpParam, Typ: MtI32, Block: 0},
			{Op: OpSelect, Typ: MtI32, Arg0: 0, Arg1: 1, Arg2: 2, Block: 0},
			{Op: OpLoad, Typ: MtI32, Sub: MemI32, Arg0: 4, Block: 0},
			{Op: OpI32And, Typ: MtI32, Arg0: 2, Arg1: 3, Block: 0},
			{Op: OpSelect, Typ: MtI32, Arg0: 0, Arg1: 1, Arg2: 6, Block: 0},
			{Op: OpLoad, Typ: MtI32, Sub: MemI32, Arg0: 7, Block: 0},
			{Op: OpConstI32, Typ: MtI32, Imm64: 0, Block: 0, Remat: true},
			{Op: OpSelect, Typ: MtI32, Arg0: 8, Arg1: 9, Arg2: 6, Block: 0},
		},
	}
	f.forwardDominatedLoads()
	if f.Nodes[8].Dead || f.Nodes[10].Arg0 != 8 {
		t.Fatalf("forwardDominatedLoads dropped load2 even though c1==1 && c2==0 never loaded fAddr in load1")
	}
}

// TestBugHuntRailIR_IfConvertDiamondsNoSinkStorePastDisjointLoad covers RIR-OPT-11:
// Case 3 conditional-store conversion must keep the earlier unconditional store alive
// whenever a potentially trapping disjoint load/store intervenes before the branch.
func TestBugHuntRailIR_IfConvertDiamondsNoSinkStorePastDisjointLoad(t *testing.T) {
	f := &Func{
		RPO: []uint16{0, 1, 2, 3},
		Blocks: []Block{
			{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4, 5}, Term: TermBranch, TermCond: 1, Succ0: 1, Succ1: 2},
			{ID: 1, Preds: []uint16{0}, Nodes: []uint16{6}, Term: TermJump, Succ0: 3, Succ1: NoBlock},
			{ID: 2, Preds: []uint16{0}, Term: TermJump, Succ0: 3, Succ1: NoBlock},
			{ID: 3, Preds: []uint16{1, 2}, Term: TermReturn, TermCond: 5},
		},
		Nodes: []Node{
			{Op: OpParam, Typ: MtI32, Block: 0},
			{Op: OpParam, Typ: MtI32, Block: 0},
			{Op: OpConstI32, Typ: MtI32, Imm64: 11, Block: 0, Remat: true},
			{Op: OpConstI32, Typ: MtI32, Imm64: 22, Block: 0, Remat: true},
			{Op: OpStore, Typ: MtNone, Sub: MemI32, Arg0: 0, Arg1: 2, Imm32: 0, Block: 0},
			{Op: OpLoad, Typ: MtI32, Sub: MemI32, Arg0: 0, Imm32: 4, Block: 0},
			{Op: OpStore, Typ: MtNone, Sub: MemI32, Arg0: 0, Arg1: 3, Imm32: 0, Block: 1},
		},
	}
	f.ifConvertDiamonds(true)
	if f.Nodes[4].Dead {
		t.Fatalf("ifConvertDiamonds killed unconditional store 4, sinking it past trapping disjoint load 5")
	}
}

// TestBugHuntRailIR_SinkBitmaskSelectChainsInitsBlockFields covers RIR-OPT-12:
// Newly created chainID and mergeID blocks must initialize ID, TermCond, and LoopEndBlk.
func TestBugHuntRailIR_SinkBitmaskSelectChainsInitsBlockFields(t *testing.T) {
	f := &Func{
		RPO: []uint16{0},
		Blocks: []Block{{
			ID:         0,
			LoopEndBlk: NoBlock,
			Nodes:      []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21},
			Term:       TermReturn,
			TermCond:   21,
		}},
		Nodes: []Node{
			{Op: OpParam, Typ: MtI32, Block: 0},
			{Op: OpParam, Typ: MtI32, Block: 0},
			{Op: OpConstI32, Typ: MtI32, Imm64: 1, Block: 0, Remat: true},
			{Op: OpI32And, Typ: MtI32, Arg0: 0, Arg1: 2, Block: 0},
			{Op: OpI32Mul, Typ: MtI32, Arg0: 1, Arg1: 2, Block: 0},
			{Op: OpI32Mul, Typ: MtI32, Arg0: 4, Arg1: 2, Block: 0},
			{Op: OpSelect, Typ: MtI32, Arg0: 5, Arg1: 1, Arg2: 3, Block: 0},
			{Op: OpConstI32, Typ: MtI32, Imm64: 2, Block: 0, Remat: true},
			{Op: OpI32And, Typ: MtI32, Arg0: 0, Arg1: 7, Block: 0},
			{Op: OpI32Mul, Typ: MtI32, Arg0: 6, Arg1: 7, Block: 0},
			{Op: OpI32Mul, Typ: MtI32, Arg0: 9, Arg1: 7, Block: 0},
			{Op: OpSelect, Typ: MtI32, Arg0: 10, Arg1: 6, Arg2: 8, Block: 0},
			{Op: OpConstI32, Typ: MtI32, Imm64: 4, Block: 0, Remat: true},
			{Op: OpI32And, Typ: MtI32, Arg0: 0, Arg1: 12, Block: 0},
			{Op: OpI32Mul, Typ: MtI32, Arg0: 11, Arg1: 12, Block: 0},
			{Op: OpI32Mul, Typ: MtI32, Arg0: 14, Arg1: 12, Block: 0},
			{Op: OpSelect, Typ: MtI32, Arg0: 15, Arg1: 11, Arg2: 13, Block: 0},
			{Op: OpConstI32, Typ: MtI32, Imm64: 8, Block: 0, Remat: true},
			{Op: OpI32And, Typ: MtI32, Arg0: 0, Arg1: 17, Block: 0},
			{Op: OpI32Mul, Typ: MtI32, Arg0: 16, Arg1: 17, Block: 0},
			{Op: OpI32Mul, Typ: MtI32, Arg0: 19, Arg1: 17, Block: 0},
			{Op: OpSelect, Typ: MtI32, Arg0: 20, Arg1: 16, Arg2: 18, Block: 0},
		},
	}
	if !(&zColdFunc{f}).sinkBitmaskSelectChains() {
		t.Fatalf("expected sinkBitmaskSelectChains to fire on 4-select bitmask chain")
	}
	if len(f.Blocks) < 3 {
		t.Fatalf("expected 3 blocks after split, got %d", len(f.Blocks))
	}
	chainB, mergeB := &f.Blocks[1], &f.Blocks[2]
	if chainB.ID != 1 || mergeB.ID != 2 {
		t.Fatalf("block ids not initialized: chain=%d merge=%d", chainB.ID, mergeB.ID)
	}
	if chainB.TermCond != NoVal {
		t.Fatalf("chain block TermCond = %d, want NoVal (%d)", chainB.TermCond, NoVal)
	}
	if chainB.LoopEndBlk != NoBlock || mergeB.LoopEndBlk != NoBlock {
		t.Fatalf("LoopEndBlk not initialized to NoBlock: chain=%d merge=%d", chainB.LoopEndBlk, mergeB.LoopEndBlk)
	}
	if len(f.Phis) != 1 || f.Phis[0].Typ != MtI32 || f.Phis[0].InCap != 2 {
		t.Fatalf("PhiDesc not properly initialized: %+v", f.Phis)
	}
}

// TestBugHuntRailIR_PromoteLoopMemScalarsFixes covers RIR-LOOP-3 and RIR-LOOP-4:
// 1. canonMem must NOT equate wrapping add(p, 4) + imm32=0 with non-wrapping p + imm32=4.
// 2. Transitive remap chains across multiple promoted slots must resolve completely.
func TestBugHuntRailIR_PromoteLoopMemScalarsFixes(t *testing.T) {
	t.Run("canonMem_no_wrap_vs_offset_alias", func(t *testing.T) {
		f := &Func{
			HasAnyLoop: true,
			RPO:        []uint16{0, 1, 2},
			Blocks: []Block{
				{ID: 0, Nodes: []uint16{0, 1, 2, 3}, Term: TermJump, Succ0: 1, Succ1: NoBlock},
				{
					ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
					Preds: []uint16{0, 1}, Phis: []uint16{4},
					Nodes: []uint16{5, 6, 7, 8}, Term: TermBranch, TermCond: 8, Succ0: 1, Succ1: 2,
				},
				{ID: 2, Preds: []uint16{1}, Term: TermReturn, TermCond: 4},
			},
			Nodes: []Node{
				{Op: OpParam, Typ: MtI32, Block: 0},
				{Op: OpConstI32, Typ: MtI32, Imm64: 4, Block: 0, Remat: true},
				{Op: OpI32Add, Typ: MtI32, Arg0: 0, Arg1: 1, Block: 0},
				{Op: OpConstI32, Typ: MtI32, Imm64: 1, Block: 0, Remat: true},
				{Op: OpPhi, Typ: MtI32, Arg0: 0, Block: 1},
				{Op: OpLoad, Typ: MtI32, Sub: MemI32, Arg0: 0, Imm32: 4, Block: 1},
				{Op: OpStore, Typ: MtNone, Sub: MemI32, Arg0: 2, Arg1: 5, Imm32: 0, Block: 1},
				{Op: OpI32Add, Typ: MtI32, Arg0: 4, Arg1: 3, Block: 1},
				{Op: OpI32LtU, Typ: MtI32, Arg0: 7, Arg1: 0, Block: 1},
			},
			Phis: []PhiDesc{
				{ValID: 4, Typ: MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2},
			},
			PhiInputs: []PhiInput{
				{Pred: 0, Val: 3}, {Pred: 1, Val: 7},
			},
		}
		dom := func(a, b uint16) bool { return a == 0 || a == b }
		if (&zColdFunc{f}).promoteLoopMemScalars(1, 0, 1, 1, []uint16{1}, dom, make([]bool, len(f.Blocks)), 65536) {
			t.Fatalf("promoteLoopMemScalars equated wrapping add(p,4)+0 with non-wrapping p+4")
		}
	})

	t.Run("transitive_remap", func(t *testing.T) {
		f := &Func{
			HasAnyLoop: true,
			RPO:        []uint16{0, 1, 2},
			Blocks: []Block{
				{ID: 0, Nodes: []uint16{0, 1, 2}, Term: TermJump, Succ0: 1, Succ1: NoBlock},
				{
					ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
					Preds: []uint16{0, 1}, Phis: []uint16{3},
					Nodes: []uint16{4, 5, 6, 7, 8, 9, 10, 11}, Term: TermBranch, TermCond: 11, Succ0: 1, Succ1: 2,
				},
				{ID: 2, Preds: []uint16{1}, Term: TermReturn, TermCond: 3},
			},
			Nodes: []Node{
				{Op: OpParam, Typ: MtI32, Block: 0},
				{Op: OpConstI32, Typ: MtI32, Imm64: 1, Block: 0, Remat: true},
				{Op: OpConstI32, Typ: MtI32, Imm64: 10, Block: 0, Remat: true},
				{Op: OpPhi, Typ: MtI32, Arg0: 0, Block: 1},
				{Op: OpLoad, Typ: MtI32, Sub: MemI32, Arg0: 0, Imm32: 0, Block: 1},
				{Op: OpLoad, Typ: MtI32, Sub: MemI32, Arg0: 0, Imm32: 4, Block: 1},
				{Op: OpStore, Typ: MtNone, Sub: MemI32, Arg0: 0, Arg1: 5, Imm32: 0, Block: 1},
				{Op: OpLoad, Typ: MtI32, Sub: MemI32, Arg0: 0, Imm32: 0, Block: 1},
				{Op: OpI32Add, Typ: MtI32, Arg0: 7, Arg1: 1, Block: 1},
				{Op: OpStore, Typ: MtNone, Sub: MemI32, Arg0: 0, Arg1: 8, Imm32: 4, Block: 1},
				{Op: OpI32Add, Typ: MtI32, Arg0: 3, Arg1: 1, Block: 1},
				{Op: OpI32LtU, Typ: MtI32, Arg0: 10, Arg1: 2, Block: 1},
			},
			Phis: []PhiDesc{
				{ValID: 3, Typ: MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2},
			},
			PhiInputs: []PhiInput{
				{Pred: 0, Val: 1}, {Pred: 1, Val: 10},
			},
		}
		dom := func(a, b uint16) bool { return a == 0 || a == b }
		(&zColdFunc{f}).promoteLoopMemScalars(1, 0, 1, 1, []uint16{1}, dom, make([]bool, len(f.Blocks)), 65536)
		if len(f.Blocks[1].Phis) != 3 || !f.Nodes[4].Dead || !f.Nodes[5].Dead || !f.Nodes[7].Dead {
			t.Fatalf("expected promoteLoopMemScalars to promote both slots (phis=%d, dead4=%v dead5=%v dead7=%v)",
				len(f.Blocks[1].Phis), f.Nodes[4].Dead, f.Nodes[5].Dead, f.Nodes[7].Dead)
		}
		if f.Nodes[f.Nodes[8].Arg0].Dead {
			t.Fatalf("node 8 Arg0=%d is dead (transitive remap failed!)", f.Nodes[8].Arg0)
		}
		for _, pnid := range f.Blocks[1].Phis {
			pd := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				v := f.PhiInputs[pd.InStart+uint32(k)].Val
				if f.Nodes[v].Dead {
					t.Fatalf("phi %d input %d references dead node %d", pnid, k, v)
				}
			}
		}
		for _, nid := range f.Blocks[2].Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && nd.Op == OpStore && f.Nodes[nd.Arg1].Dead {
				t.Fatalf("exit store %d references dead node %d", nid, nd.Arg1)
			}
		}
	})
}

// TestBugHuntRailIR_LendLoopRegistersSideEffectTrapExit covers RIR-LOOP-5:
// An TermTrap exit block containing live side-effecting ops (e.g. OpStore) must
// NOT be skipped as trap-only (lent regs must be reloaded before the side effect).
func TestBugHuntRailIR_LendLoopRegistersSideEffectTrapExit(t *testing.T) {
	const r8 = Reg(8)
	const r9 = Reg(9)
	f := &Func{
		Target:     &TargetAMD64,
		HasAnyLoop: true,
		RPO:        []uint16{0, 1, 2, 3},
		Blocks: []Block{
			{ID: 0, Nodes: []uint16{0, 1}, Term: TermBranch, TermCond: 0, Succ0: 1, Succ1: 2, StartPos: 0, EndPos: 6},
			{
				ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
				Preds: []uint16{0, 1}, Nodes: []uint16{2, 3},
				Term: TermBranch, TermCond: 3, Succ0: 1, Succ1: 2, StartPos: 6, EndPos: 14,
			},
			{ID: 2, Preds: []uint16{0, 1}, Nodes: []uint16{4}, Term: TermTrap, StartPos: 14, EndPos: 18},
			{ID: 3, Preds: nil, Term: TermReturn, TermCond: 0, StartPos: 18, EndPos: 20},
		},
		Nodes: []Node{
			{Op: OpParam, Typ: MtI32, PhysReg: r8, HomeSlot: NoSlot, Block: 0, Pos: 2},
			{Op: OpConstI32, Typ: MtI32, Imm64: 1, Block: 0, Pos: 4, Remat: true},
			{Op: OpI32Add, Typ: MtI32, Arg0: 1, Arg1: 1, PhysReg: RegNone, HomeSlot: 0, Block: 1, Pos: 8},
			{Op: OpI32Ne, Typ: MtI32, Arg0: 2, Arg1: 1, PhysReg: r9, HomeSlot: NoSlot, Block: 1, Pos: 10},
			{Op: OpStore, Typ: MtNone, Sub: MemI32, Arg0: 0, Arg1: 0, Block: 2, Pos: 16},
		},
	}
	valToCross := []uint16{0, NoVal, NoVal, NoVal, NoVal}
	crossToVal := []uint16{0}
	liveIn := []uint64{0, 1, 1, 0}
	liveOut := []uint64{1, 1, 0, 0}
	rpoIdx := []int{0, 1, 2, 3}
	lentGP := make([]RegMask, 4)
	lentFP := make([]RegMask, 4)
	if (&zColdFunc{f}).lendLoopRegisters(liveIn, liveOut, valToCross, crossToVal, 1, rpoIdx, []Reg{r8}, nil, nil, nil, 0, 0, lentGP, lentFP, false) {
		t.Fatalf("lendLoopRegisters lent R8 across a loop whose multi-pred TermTrap exit has a live OpStore using R8!")
	}
}

// TestBugHuntRailIR_FillBlockHoleRegistersParamStartsAtZero covers RIR-LOOP-6:
// fillBlockHoleRegisters must treat OpParam as occupying its PhysReg starting at pos 0.
func TestBugHuntRailIR_FillBlockHoleRegistersParamStartsAtZero(t *testing.T) {
	const r8 = Reg(8)
	const r9 = Reg(9)
	f := &Func{
		Target: &TargetAMD64,
		RPO:    []uint16{0},
		Blocks: []Block{{
			ID:       0,
			Nodes:    []uint16{0, 1, 2, 3},
			Term:     TermReturn,
			TermCond: 3,
			StartPos: 0,
			EndPos:   12,
		}},
		Nodes: []Node{
			{Op: OpConstI32, Typ: MtI32, Imm64: 1, Block: 0, Pos: 2, Remat: true},
			{Op: OpI32Add, Typ: MtI32, Arg0: 0, Arg1: 0, PhysReg: RegNone, HomeSlot: 0, Block: 0, Pos: 4},
			{Op: OpParam, Typ: MtI32, PhysReg: r8, HomeSlot: NoSlot, Block: 0, Pos: 8},
			{Op: OpI32Add, Typ: MtI32, Arg0: 1, Arg1: 2, PhysReg: r9, HomeSlot: NoSlot, Block: 0, Pos: 10},
		},
	}
	(&zColdFunc{f}).fillBlockHoleRegisters(nil, nil, nil, nil, 0, []Reg{r8}, nil, nil, nil, 0, 0)
	if f.Nodes[1].PhysReg == r8 {
		t.Fatalf("fillBlockHoleRegisters assigned R8 to node 1 [pos 4..10], clobbering OpParam node 2 in R8 (live from pos 0)!")
	}
}

// TestBugHuntRailIR_ReduceLoopMulIVsClonesNonDomConstAndPhiDesc covers RIR-PASS-6:
// reduceLoopMulIVs must clone a non-dominating constant kVal into preID and set
// Typ and InCap on the created PhiDesc.
func TestBugHuntRailIR_ReduceLoopMulIVsClonesNonDomConstAndPhiDesc(t *testing.T) {
	f := &Func{
		HasAnyLoop: true,
		RPO:        []uint16{0, 1, 2},
		Blocks: []Block{
			{ID: 0, Nodes: []uint16{0, 1, 2}, Term: TermJump, Succ0: 1, Succ1: NoBlock},
			{
				ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
				Preds: []uint16{0, 1}, Phis: []uint16{3},
				Nodes: []uint16{4, 5, 6, 7}, Term: TermBranch, TermCond: 7, Succ0: 1, Succ1: 2,
			},
			{ID: 2, Preds: []uint16{1}, Term: TermReturn, TermCond: 5},
		},
		Nodes: []Node{
			{Op: OpParam, Typ: MtI32, Block: 0},
			{Op: OpConstI32, Typ: MtI32, Imm64: 1, Block: 0, Remat: true},
			{Op: OpParam, Typ: MtI32, Block: 0},
			{Op: OpPhi, Typ: MtI32, Arg0: 0, Block: 1},
			{Op: OpConstI32, Typ: MtI32, Imm64: 3, Block: 1, Remat: false},
			{Op: OpI32Mul, Typ: MtI32, Arg0: 3, Arg1: 4, Block: 1},
			{Op: OpI32Add, Typ: MtI32, Arg0: 3, Arg1: 1, Block: 1},
			{Op: OpI32LtU, Typ: MtI32, Arg0: 6, Arg1: 2, Block: 1},
		},
		Phis: []PhiDesc{
			{ValID: 3, Typ: MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2},
		},
		PhiInputs: []PhiInput{
			{Pred: 0, Val: 0}, {Pred: 1, Val: 6},
		},
	}
	dom := func(a, b uint16) bool { return a == 0 || a == b }
	(&zColdFunc{f}).reduceLoopMulIVs(1, 0, 1, 1, dom)
	for _, nid := range f.Blocks[0].Nodes {
		nd := &f.Nodes[nid]
		if nd.Op == OpI32Mul && (nd.Arg0 == 4 || nd.Arg1 == 4) {
			t.Fatalf("preheader initMul node %d references non-dominating loop-body constant node 4!", nid)
		}
	}
	if len(f.Phis) < 2 {
		t.Fatalf("expected reduceLoopMulIVs to create a new strength-reduced Phi")
	}
	newP := f.Phis[1]
	if newP.Typ != MtI32 || newP.InCap != 2 {
		t.Fatalf("new PhiDesc has Typ=%v InCap=%d, want Typ=MtI32 InCap=2", newP.Typ, newP.InCap)
	}
}

// TestBugHuntRailIR_PromoteLoopGlobalsTransitiveRemap covers RIR-PASS2-1:
// promoteLoopGlobals must resolve remap chains transitively to fixed point.
func TestBugHuntRailIR_PromoteLoopGlobalsTransitiveRemap(t *testing.T) {
	f := &Func{
		HasAnyLoop: true,
		RPO:        []uint16{0, 1, 2},
		Blocks: []Block{
			{ID: 0, Nodes: []uint16{0, 1}, Term: TermJump, Succ0: 1, Succ1: NoBlock},
			{
				ID: 1, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: 1,
				Preds: []uint16{0, 1}, Phis: []uint16{2},
				Nodes: []uint16{3, 4, 5, 6, 7, 8}, Term: TermBranch, TermCond: 8, Succ0: 1, Succ1: 2,
			},
			{ID: 2, Preds: []uint16{1}, Term: TermReturn, TermCond: 2},
		},
		Nodes: []Node{
			{Op: OpConstI32, Typ: MtI32, Imm64: 1, Block: 0, Remat: true},
			{Op: OpParam, Typ: MtI32, Block: 0},
			{Op: OpPhi, Typ: MtI32, Arg0: 0, Block: 1},
			{Op: OpGlobalGet, Typ: MtI32, Imm32: 0, Block: 1},
			{Op: OpGlobalGet, Typ: MtI32, Imm32: 1, Block: 1},
			{Op: OpGlobalSet, Typ: MtNone, Imm32: 0, Arg0: 4, Block: 1},
			{Op: OpGlobalSet, Typ: MtNone, Imm32: 1, Arg0: 3, Block: 1},
			{Op: OpI32Add, Typ: MtI32, Arg0: 2, Arg1: 0, Block: 1},
			{Op: OpI32LtU, Typ: MtI32, Arg0: 7, Arg1: 1, Block: 1},
		},
		Phis: []PhiDesc{
			{ValID: 2, Typ: MtI32, Block: 1, InStart: 0, InCount: 2, InCap: 2},
		},
		PhiInputs: []PhiInput{
			{Pred: 0, Val: 0}, {Pred: 1, Val: 7},
		},
	}
	rpoIdx := []int{0, 1, 2}
	dom := func(a, b uint16) bool { return a == 0 || a == b }
	f.promoteLoopGlobals(1, 0, 1, []uint16{1}, rpoIdx, dom, nil)
	for _, pnid := range f.Blocks[1].Phis {
		pd := &f.Phis[f.Nodes[pnid].Arg0]
		for k := uint16(0); k < pd.InCount; k++ {
			v := f.PhiInputs[pd.InStart+uint32(k)].Val
			if f.Nodes[v].Dead {
				t.Fatalf("promoted global phi %d input %d references dead node %d", pnid, k, v)
			}
		}
	}
	for _, nid := range f.Blocks[2].Nodes {
		nd := &f.Nodes[nid]
		if !nd.Dead && nd.Op == OpGlobalSet && f.Nodes[nd.Arg0].Dead {
			t.Fatalf("exit global.set %d references dead node %d", nid, nd.Arg0)
		}
	}
}
