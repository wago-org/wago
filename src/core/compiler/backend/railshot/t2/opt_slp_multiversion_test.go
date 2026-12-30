// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"math"
	"testing"
)

func TestSLPVersionAliasGuardedLoop(t *testing.T) {
	f := &Func{
		Target:     &TargetARM64,
		HasAnyLoop: true,
		OpFlags:    FlagMem | FlagLoad | FlagStore,
		Blocks: []Block{
			{ID: 0, Term: TermJump, Succ0: 1},
			{ID: 1, IsLoopHdr: true, Term: TermBranch, Succ0: 1, Succ1: 2, Preds: []uint16{0, 1}},
			{ID: 2, Term: TermReturn, Preds: []uint16{1}},
		},
	}
	addN := func(bid uint16, n Node) uint16 {
		n.Block = bid
		n.PhysReg = RegNone
		n.HomeSlot = NoSlot
		id := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, n)
		f.Blocks[bid].Nodes = append(f.Blocks[bid].Nodes, id)
		return id
	}
	addPhi := func(bid uint16, typ MachineType, in0, in1 PhiInput) uint16 {
		inStart := uint32(len(f.PhiInputs))
		f.PhiInputs = append(f.PhiInputs, in0, in1)
		pIdx := uint16(len(f.Phis))
		id := uint16(len(f.Nodes))
		f.Phis = append(f.Phis, PhiDesc{ValID: id, Block: bid, InStart: inStart, InCount: 2})
		f.Nodes = append(f.Nodes, Node{
			Op: OpPhi, Typ: typ, Arg0: pIdx, Arg1: NoVal, Arg2: NoVal,
			Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
		})
		f.Blocks[bid].Phis = append(f.Blocks[bid].Phis, id)
		return id
	}

	// Preheader (block 0): params dst, src, end; constants.
	pDst := addN(0, Node{Op: OpParam, Typ: MtI32, Imm32: 0})
	pSrc := addN(0, Node{Op: OpParam, Typ: MtI32, Imm32: 1})
	pEnd := addN(0, Node{Op: OpParam, Typ: MtI32, Imm32: 2})
	c16 := addN(0, Node{Op: OpConstI32, Typ: MtI32, Imm64: 16})
	cTwo := addN(0, Node{Op: OpConstF32, Typ: MtF32, Imm64: uint64(math.Float32bits(2.0))})

	// Loop header (block 1): stepping dstPhi, srcPhi by +16.
	dstPhi := addPhi(1, MtI32, PhiInput{Pred: 0, Val: pDst}, PhiInput{Pred: 1, Val: NoVal})
	srcPhi := addPhi(1, MtI32, PhiInput{Pred: 0, Val: pSrc}, PhiInput{Pred: 1, Val: NoVal})

	// 4x unrolled interleaved load/mul/store so loads 1..3 appear AFTER store 0!
	for lane := uint32(0); lane < 4; lane++ {
		off := lane * 4
		ld := addN(1, Node{Op: OpLoad, Typ: MtF32, Sub: MemF32, Arg0: srcPhi, Arg1: NoVal, Arg2: NoVal, Imm32: off})
		mul := addN(1, Node{Op: OpF32Mul, Typ: MtF32, Arg0: ld, Arg1: cTwo, Arg2: NoVal})
		addN(1, Node{Op: OpStore, Typ: MtNone, Sub: MemF32, Arg0: dstPhi, Arg1: mul, Arg2: NoVal, Imm32: off})
	}
	dstNext := addN(1, Node{Op: OpI32Add, Typ: MtI32, Arg0: dstPhi, Arg1: c16, Arg2: NoVal})
	srcNext := addN(1, Node{Op: OpI32Add, Typ: MtI32, Arg0: srcPhi, Arg1: c16, Arg2: NoVal})
	cond := addN(1, Node{Op: OpI32LtU, Typ: MtI32, Arg0: dstNext, Arg1: pEnd, Arg2: NoVal})
	f.Blocks[1].TermCond = cond

	// Patch Phi back-edges.
	f.PhiInputs[f.Phis[f.Nodes[dstPhi].Arg0].InStart+1].Val = dstNext
	f.PhiInputs[f.Phis[f.Nodes[srcPhi].Arg0].InStart+1].Val = srcNext
	f.ComputeRPO()

	if err := f.Verify(); err != nil {
		t.Fatalf("initial IR invalid: %v", err)
	}
	if !(&zRareFunc{f}).runSLPVectorize(true) {
		t.Fatal("expected runSLPVectorize to multi-version and vectorize alias-blocked loop")
	}
	if !f.HasV128 {
		t.Fatal("expected f.HasV128 == true after multi-versioned SLP")
	}
	if f.Blocks[0].Term != TermBranch {
		t.Fatalf("expected preheader to branch on runtime alias guard, got term=%v", f.Blocks[0].Term)
	}
	vecBlk := f.Blocks[0].Succ0
	if vecBlk == 1 {
		t.Fatalf("expected preheader Succ0 to be cloned vectorized loop, got original scalar block 1")
	}
	hasV128Store := false
	for _, nid := range f.Blocks[vecBlk].Nodes {
		nd := &f.Nodes[nid]
		if !nd.Dead && nd.Op == OpStore && nd.Sub == MemV128 {
			hasV128Store = true
		}
	}
	if !hasV128Store {
		t.Fatalf("expected cloned loop block %d to contain a MemV128 vector store", vecBlk)
	}
	if err := f.Verify(); err != nil {
		t.Fatalf("IR invalid after multi-versioned SLP: %v", err)
	}
}
