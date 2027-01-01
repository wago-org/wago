// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !(tinygo && wago_lean)

package arm64

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
)

func TestMatchOuterF64MatvecBasic(t *testing.T) {
	// Verify matchOuterF64Matvec matches a canonical 3-block outer/inner/latch
	// f64 matvec nest:
	//   B0 (entry): i0=0, a0=0x1000, xBase=0x2000, dstBase=0x3000, lim=120, jLim=960
	//   B1 (outerHdr): phi i (step 1), phi ptrA (step 960); dstAddr = dstBase + (i<<3); acc0 = load.f64(dstAddr)
	//   B2 (innerHdr): phi j (step 8), phi acc; acc' = acc + load(ptrA+j)*load(xBase+j); store(dstAddr, acc'); br j'!=960 -> B2 else B3
	//   B3 (outerLatch): i' = i+1; ptrA' = ptrA+960; br i'!=120 -> B1 else B4
	//   B4 (exit): return
	f := t2.AcquireFunc()
	defer t2.ReleaseFunc(f)
	f.Target = &t2.TargetARM64
	f.OpFlags = t2.FlagMem | t2.FlagLoad | t2.FlagStore | t2.FlagFloat
	f.Blocks = []t2.Block{
		{ID: 0, Term: t2.TermJump, Succ0: 1, Succ1: t2.NoBlock},
		{ID: 1, IsLoopHdr: true, LoopDepth: 1, Preds: []uint16{0, 3}, Term: t2.TermJump, Succ0: 2, Succ1: t2.NoBlock},
		{ID: 2, IsLoopHdr: true, LoopDepth: 2, Preds: []uint16{1, 2}, Term: t2.TermBranch, Succ0: 2, Succ1: 3},
		{ID: 3, LoopDepth: 1, Preds: []uint16{2}, Term: t2.TermBranch, Succ0: 1, Succ1: 4},
		{ID: 4, Preds: []uint16{3}, Term: t2.TermReturn, TermCond: t2.NoVal, Succ0: t2.NoBlock, Succ1: t2.NoBlock},
	}
	addN := func(bid uint16, n t2.Node) uint16 {
		n.Block = bid
		n.PhysReg = t2.RegNone
		n.HomeSlot = t2.NoSlot
		id := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, n)
		f.Blocks[bid].Nodes = append(f.Blocks[bid].Nodes, id)
		return id
	}
	addPhi := func(bid uint16, typ t2.MachineType, p0, v0, p1, v1 uint16) uint16 {
		inStart := uint32(len(f.PhiInputs))
		f.PhiInputs = append(f.PhiInputs, t2.PhiInput{Pred: p0, Val: v0}, t2.PhiInput{Pred: p1, Val: v1})
		pid := uint16(len(f.Phis))
		nid := uint16(len(f.Nodes))
		f.Phis = append(f.Phis, t2.PhiDesc{ValID: nid, Typ: typ, Block: bid, InStart: inStart, InCount: 2, InCap: 2})
		f.Nodes = append(f.Nodes, t2.Node{Op: t2.OpPhi, Typ: typ, Block: bid, Arg0: pid, PhysReg: t2.RegNone, HomeSlot: t2.NoSlot})
		f.Blocks[bid].Phis = append(f.Blocks[bid].Phis, nid)
		return nid
	}

	c0 := addN(0, t2.Node{Op: t2.OpConstI32, Typ: t2.MtI32, Imm64: 0})
	c1 := addN(0, t2.Node{Op: t2.OpConstI32, Typ: t2.MtI32, Imm64: 1})
	c3 := addN(0, t2.Node{Op: t2.OpConstI32, Typ: t2.MtI32, Imm64: 3})
	c8 := addN(0, t2.Node{Op: t2.OpConstI32, Typ: t2.MtI32, Imm64: 8})
	cA0 := addN(0, t2.Node{Op: t2.OpConstI32, Typ: t2.MtI32, Imm64: 0x1000})
	cX := addN(0, t2.Node{Op: t2.OpConstI32, Typ: t2.MtI32, Imm64: 0x2000})
	cDst := addN(0, t2.Node{Op: t2.OpConstI32, Typ: t2.MtI32, Imm64: 0x3000})
	cStride := addN(0, t2.Node{Op: t2.OpConstI32, Typ: t2.MtI32, Imm64: 960})
	cN := addN(0, t2.Node{Op: t2.OpConstI32, Typ: t2.MtI32, Imm64: 120})

	// Placeholder Phis; backedge inputs patched below.
	iPhi := addPhi(1, t2.MtI32, 0, c0, 3, 0)
	aPhi := addPhi(1, t2.MtI32, 0, cA0, 3, 0)
	iOff := addN(1, t2.Node{Op: t2.OpI32Shl, Typ: t2.MtI32, Arg0: iPhi, Arg1: c3})
	dstAddr := addN(1, t2.Node{Op: t2.OpI32Add, Typ: t2.MtI32, Arg0: cDst, Arg1: iOff})
	accInit := addN(1, t2.Node{Op: t2.OpLoad, Typ: t2.MtF64, Sub: t2.MemF64, Arg0: dstAddr})

	jPhi := addPhi(2, t2.MtI32, 1, c0, 2, 0)
	accPhi := addPhi(2, t2.MtF64, 1, accInit, 2, 0)
	addrA := addN(2, t2.Node{Op: t2.OpI32Add, Typ: t2.MtI32, Arg0: aPhi, Arg1: jPhi})
	addrX := addN(2, t2.Node{Op: t2.OpI32Add, Typ: t2.MtI32, Arg0: cX, Arg1: jPhi})
	ldA := addN(2, t2.Node{Op: t2.OpLoad, Typ: t2.MtF64, Sub: t2.MemF64, Arg0: addrA})
	ldX := addN(2, t2.Node{Op: t2.OpLoad, Typ: t2.MtF64, Sub: t2.MemF64, Arg0: addrX})
	prod := addN(2, t2.Node{Op: t2.OpF64Mul, Typ: t2.MtF64, Arg0: ldA, Arg1: ldX})
	accNext := addN(2, t2.Node{Op: t2.OpF64Add, Typ: t2.MtF64, Arg0: accPhi, Arg1: prod})
	_ = addN(2, t2.Node{Op: t2.OpStore, Typ: t2.MtNone, Sub: t2.MemF64, Arg0: dstAddr, Arg1: accNext})
	jNext := addN(2, t2.Node{Op: t2.OpI32Add, Typ: t2.MtI32, Arg0: jPhi, Arg1: c8})
	jCond := addN(2, t2.Node{Op: t2.OpI32Ne, Typ: t2.MtI32, Arg0: jNext, Arg1: cStride})
	f.Blocks[2].TermCond = jCond

	iNext := addN(3, t2.Node{Op: t2.OpI32Add, Typ: t2.MtI32, Arg0: iPhi, Arg1: c1})
	aNext := addN(3, t2.Node{Op: t2.OpI32Add, Typ: t2.MtI32, Arg0: aPhi, Arg1: cStride})
	iCond := addN(3, t2.Node{Op: t2.OpI32Ne, Typ: t2.MtI32, Arg0: iNext, Arg1: cN})
	f.Blocks[3].TermCond = iCond

	f.PhiInputs[f.Phis[f.Nodes[iPhi].Arg0].InStart+1].Val = iNext
	f.PhiInputs[f.Phis[f.Nodes[aPhi].Arg0].InStart+1].Val = aNext
	f.PhiInputs[f.Phis[f.Nodes[jPhi].Arg0].InStart+1].Val = jNext
	f.PhiInputs[f.Phis[f.Nodes[accPhi].Arg0].InStart+1].Val = accNext

	f.ComputeRPO()
	sp, ok := matchOuterF64Matvec(f, 1, false)
	if !ok {
		t.Fatalf("expected matchOuterF64Matvec to match canonical f64 matvec nest")
	}
	if !sp.iStepIsElem || sp.strideA != 960 || sp.jStep != 8 || sp.accIsZero {
		t.Fatalf("unexpected spec: %+v", sp)
	}
}
