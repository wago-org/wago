// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// neonIndexedCopyPlan describes a 1-block bottom-tested indexed contiguous copy
// loop (e.g. clang/LDC/Rust/Zig 1x/4x/8x unrolled memcpy: dst[i+k] = src[i+k],
// i += step) eligible for a 32B/iter NEON LDP Q + STP Q pre-loop.
type neonIndexedCopyPlan struct {
	idxPhiID    uint16
	idxNextID   uint16
	cntPhiID    uint16 // optional second counter Phi (e.g. i += 4 while off += 64); railIRNoVal if single-Phi
	cntNextID   uint16
	cntStep     uint32 // positive power-of-2 step of cntPhiID
	step        uint32 // bytes copied per iteration (1, 2, 4, 8, 16, 32, or 64)
	stepNode    uint16 // railIRNoVal for constant step, or loop-invariant node guarded to +1/-1
	isConstBwd  bool   // true for constant step == -1 backward byte copy
	outOfOrder  bool   // true if multi-store copy writes offsets out of ascending order
	cmpOp       irOp   // normalized continue condition: irI32Ne, irI32LtU, irI32LtS
	limNode     uint16 // limit node or railIRNoVal (for != 0)
	srcInvNode  uint16 // loop-invariant src base node (railIRNoVal if static)
	srcConstOff int64  // 32-bit wrapping add/sub offset
	srcMemOff   uint32 // non-wrapping memarg.offset
	dstInvNode  uint16 // loop-invariant dst base node (railIRNoVal if static)
	dstConstOff int64  // 32-bit wrapping add/sub offset
	dstMemOff   uint32 // non-wrapping memarg.offset
}

func (f *irFunc) isNeonIndexedCopyLoop(hdrID uint16) bool {
	if _, ok := f.matchNeonIndexedCopyLoop(hdrID); ok {
		return true
	}
	_, ok := f.matchNeonPtrCopyLoop(hdrID)
	return ok
}

func (f *irFunc) matchNeonIndexedCopyLoop(hdrID uint16) (neonIndexedCopyPlan, bool) {
	var plan neonIndexedCopyPlan
	b := &f.blocks[hdrID]
	if !b.isLoopHdr || b.term != irTermBranch || len(b.preds) != 2 || b.termCond == railIRNoVal {
		return plan, false
	}
	backTrue := b.succ0 == hdrID
	backFalse := b.succ1 == hdrID
	if backTrue == backFalse {
		return plan, false
	}
	if len(b.nodes) < 3 || len(b.nodes) > 64 {
		return plan, false
	}

	// Allow 1 stepping mtI32 Phi (step in {1,2,4,8,16,32,64} or -1 or dynamic stepNode),
	// OR 2 stepping mtI32 Phis (byte-offset Phi + separate loop-counter Phi, e.g. clang
	// 4x-unrolled 16B struct copy: off += 64, cnt += 4, while cnt != lim).
	type stepCand struct {
		phiID      uint16
		nextID     uint16
		step       uint32
		stepNode   uint16
		isConstBwd bool
	}
	var cands [2]stepCand
	nCands := 0
	for _, pnid := range b.phis {
		pnd := &f.nodes[pnid]
		if pnd.dead || pnd.op != irPhi {
			continue
		}
		pd := &f.phis[pnd.arg0]
		if pd.inCount != 2 {
			return plan, false
		}
		var bv uint16 = railIRNoVal
		for k := uint16(0); k < pd.inCount; k++ {
			if f.phiInputs[pd.inStart+uint32(k)].pred == hdrID {
				bv = f.phiInputs[pd.inStart+uint32(k)].val
			}
		}
		if bv == pnid {
			continue
		}
		if nCands >= 2 || pnd.typ != mtI32 || bv == railIRNoVal {
			return plan, false
		}
		bn := &f.nodes[bv]
		if bn.dead || (bn.op != irI32Add && bn.op != irI32Sub) {
			return plan, false
		}
		var st int32
		var stNode uint16 = railIRNoVal
		if bn.op == irI32Add {
			if bn.arg0 == pnid && f.nodes[bn.arg1].op == irConstI32 {
				st = int32(f.nodes[bn.arg1].imm64)
			} else if bn.arg1 == pnid && f.nodes[bn.arg0].op == irConstI32 {
				st = int32(f.nodes[bn.arg0].imm64)
			} else if bn.arg0 == pnid && bn.arg1 != railIRNoVal && int(bn.arg1) < len(f.nodes) {
				on := &f.nodes[bn.arg1]
				if !on.dead && on.typ == mtI32 && on.block != hdrID {
					st = 1
					stNode = bn.arg1
				}
			} else if bn.arg1 == pnid && bn.arg0 != railIRNoVal && int(bn.arg0) < len(f.nodes) {
				on := &f.nodes[bn.arg0]
				if !on.dead && on.typ == mtI32 && on.block != hdrID {
					st = 1
					stNode = bn.arg0
				}
			} else {
				return plan, false
			}
		} else {
			if bn.arg0 == pnid && f.nodes[bn.arg1].op == irConstI32 && int32(f.nodes[bn.arg1].imm64) == 1 {
				st = -1
			} else {
				return plan, false
			}
		}
		var curStep uint32
		curBwd := false
		if st == -1 {
			curBwd = true
			curStep = 1
		} else if st == 1 || st == 2 || st == 4 || st == 8 || st == 16 || st == 32 || st == 64 {
			curStep = uint32(st)
		} else {
			return plan, false
		}
		cands[nCands] = stepCand{phiID: pnid, nextID: bv, step: curStep, stepNode: stNode, isConstBwd: curBwd}
		nCands++
	}
	if nCands == 0 {
		return plan, false
	}

	// Match exit condition on one of the stepping Phis.
	isLimInv := func(v uint16) bool {
		return v != railIRNoVal && int(v) < len(f.nodes) && (f.nodes[v].op.isConst() || f.nodes[v].block != hdrID)
	}
	condNd := &f.nodes[b.termCond]
	if condNd.dead {
		return plan, false
	}
	matchCondFor := func(nextV uint16) (irOp, uint16, bool) {
		if backTrue {
			if b.termCond == nextV {
				return irI32Ne, railIRNoVal, true
			}
			if condNd.op == irI32Ne || condNd.op == irI32LtU || condNd.op == irI32LtS {
				if condNd.arg0 == nextV && isLimInv(condNd.arg1) {
					return condNd.op, condNd.arg1, true
				}
				if condNd.op == irI32Ne && condNd.arg1 == nextV && isLimInv(condNd.arg0) {
					return irI32Ne, condNd.arg0, true
				}
			} else if condNd.op == irI32GtU || condNd.op == irI32GtS {
				if condNd.arg1 == nextV && isLimInv(condNd.arg0) {
					if condNd.op == irI32GtU {
						return irI32LtU, condNd.arg0, true
					}
					return irI32LtS, condNd.arg0, true
				}
			}
		} else {
			if condNd.op == irI32Eqz && condNd.arg0 == nextV {
				return irI32Ne, railIRNoVal, true
			}
			if condNd.op == irI32Eq {
				if condNd.arg0 == nextV && isLimInv(condNd.arg1) {
					return irI32Ne, condNd.arg1, true
				}
				if condNd.arg1 == nextV && isLimInv(condNd.arg0) {
					return irI32Ne, condNd.arg0, true
				}
			} else if condNd.op == irI32GeU || condNd.op == irI32GeS {
				if condNd.arg0 == nextV && isLimInv(condNd.arg1) {
					if condNd.op == irI32GeU {
						return irI32LtU, condNd.arg1, true
					}
					return irI32LtS, condNd.arg1, true
				}
			}
		}
		return 0, railIRNoVal, false
	}
	var idxPhiID, idxNextID uint16 = railIRNoVal, railIRNoVal
	var cntPhiID, cntNextID uint16 = railIRNoVal, railIRNoVal
	var step, cntStep uint32
	var stepNode uint16 = railIRNoVal
	isConstBwd := false
	matchedCond := false
	if nCands == 1 {
		if op, lim, ok := matchCondFor(cands[0].nextID); ok {
			plan.cmpOp, plan.limNode, matchedCond = op, lim, true
			idxPhiID, idxNextID, step, stepNode, isConstBwd = cands[0].phiID, cands[0].nextID, cands[0].step, cands[0].stepNode, cands[0].isConstBwd
		}
	} else {
		// Two stepping Phis: require constant forward steps on both; the tested one is cntPhi,
		// the other is byte-offset idxPhi.
		if cands[0].isConstBwd || cands[1].isConstBwd || cands[0].stepNode != railIRNoVal || cands[1].stepNode != railIRNoVal {
			return plan, false
		}
		if op, lim, ok := matchCondFor(cands[0].nextID); ok {
			plan.cmpOp, plan.limNode, matchedCond = op, lim, true
			cntPhiID, cntNextID, cntStep = cands[0].phiID, cands[0].nextID, cands[0].step
			idxPhiID, idxNextID, step = cands[1].phiID, cands[1].nextID, cands[1].step
		} else if op, lim, ok := matchCondFor(cands[1].nextID); ok {
			plan.cmpOp, plan.limNode, matchedCond = op, lim, true
			cntPhiID, cntNextID, cntStep = cands[1].phiID, cands[1].nextID, cands[1].step
			idxPhiID, idxNextID, step = cands[0].phiID, cands[0].nextID, cands[0].step
		}
		if cntStep > 16 {
			return plan, false
		}
	}
	if !matchedCond {
		return plan, false
	}
	if stepNode != railIRNoVal && plan.cmpOp != irI32Ne {
		return plan, false
	}

	// Ensure no non-stepping value defined in hdrID escapes.
	for _, bid := range f.rpo {
		if bid == hdrID {
			continue
		}
		ob := &f.blocks[bid]
		checkUse := func(v uint16) bool {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return true
			}
			vn := &f.nodes[v]
			if vn.dead || vn.op.isConst() || vn.block != hdrID {
				return true
			}
			return v == idxPhiID || v == idxNextID || (cntPhiID != railIRNoVal && (v == cntPhiID || v == cntNextID))
		}
		if !checkUse(ob.termCond) {
			return plan, false
		}
		for _, pnid := range ob.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			pd := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				if !checkUse(f.phiInputs[pd.inStart+uint32(k)].val) {
					return plan, false
				}
			}
		}
		for _, nid := range ob.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			args, nA, extra := f.nodeArgs(nd)
			for i := 0; i < nA; i++ {
				if !checkUse(args[i]) {
					return plan, false
				}
			}
			for _, av := range extra {
				if !checkUse(av) {
					return plan, false
				}
			}
		}
	}

	// Decompose address: invBase? + idxPhiID + constOff.
	var matchAddr func(v uint16, depth int) (inv uint16, off int64, ok bool)
	matchAddr = func(v uint16, depth int) (uint16, int64, bool) {
		if depth > 6 || v == railIRNoVal || int(v) >= len(f.nodes) {
			return railIRNoVal, 0, false
		}
		nd := &f.nodes[v]
		if nd.dead {
			return railIRNoVal, 0, false
		}
		if nd.op == irCopy || nd.op == irHostBase {
			return matchAddr(nd.arg0, depth+1)
		}
		if v == idxPhiID {
			return railIRNoVal, 0, true
		}
		if nd.op == irI32Add && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
			if f.nodes[nd.arg1].op == irConstI32 {
				inv, off, ok := matchAddr(nd.arg0, depth+1)
				if ok {
					return inv, off + int64(int32(f.nodes[nd.arg1].imm64)), true
				}
			}
			if f.nodes[nd.arg0].op == irConstI32 {
				inv, off, ok := matchAddr(nd.arg1, depth+1)
				if ok {
					return inv, off + int64(int32(f.nodes[nd.arg0].imm64)), true
				}
			}
			if f.nodes[nd.arg1].block != hdrID && !f.nodes[nd.arg1].op.isConst() {
				inv, off, ok := matchAddr(nd.arg0, depth+1)
				if ok && inv == railIRNoVal {
					return nd.arg1, off, true
				}
			}
			if f.nodes[nd.arg0].block != hdrID && !f.nodes[nd.arg0].op.isConst() {
				inv, off, ok := matchAddr(nd.arg1, depth+1)
				if ok && inv == railIRNoVal {
					return nd.arg0, off, true
				}
			}
		}
		if nd.op == irI32Sub && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
			inv, off, ok := matchAddr(nd.arg0, depth+1)
			if ok {
				return inv, off - int64(int32(f.nodes[nd.arg1].imm64)), true
			}
		}
		return railIRNoVal, 0, false
	}

	decomposeMem := func(nd *irNode) (inv uint16, addOff int64, memOff uint32, ok bool) {
		if nd.sub&irMemScaledIdxFlag != 0 {
			return railIRNoVal, 0, 0, false
		}
		extra := nd.imm32
		if nd.sub&irMemConstBaseFlag != 0 {
			if nd.arg2 == railIRNoVal || int(nd.arg2) >= len(f.nodes) || f.nodes[nd.arg2].op != irHostConstBase {
				return railIRNoVal, 0, 0, false
			}
			extra = f.nodes[nd.arg2].imm32
		}
		inv, o, okA := matchAddr(nd.arg0, 0)
		if !okA {
			return railIRNoVal, 0, 0, false
		}
		return inv, o, extra, true
	}

	// Collect all stores and verify each directly copies a matching-width load
	// covering [0, step) contiguously (even if unrolled stores arrive out of order,
	// e.g. clang 4x-unrolled 16B struct copy writing offsets 8,0,24,16,40,32,48,56).
	type cpPair struct {
		sAdd int64
		sMem uint32
		dAdd int64
		dMem uint32
		sz   uint32
	}
	var pairs [16]cpPair
	var elemSz uint32
	var srcInv, dstInv uint16 = railIRNoVal, railIRNoVal
	var minSAdd, minDAdd int64
	var minSMem, minDMem uint32
	sSameAdd, sSameMem := true, true
	dSameAdd, dSameMem := true, true
	firstPair := true
	nLoads := 0
	nStores := 0
	for _, nid := range b.nodes {
		nd := &f.nodes[nid]
		if nd.dead {
			continue
		}
		if nd.op == irLoad {
			nLoads++
			continue
		}
		if nd.op != irStore {
			if !nd.op.isPure() {
				return plan, false
			}
			continue
		}
		if nStores >= len(pairs) {
			return plan, false
		}
		stKind := nd.sub &^ irMemFlagMask
		var sz uint32
		switch stKind {
		case irMemI8U, irMemI8S:
			sz = 1
		case irMemI16U, irMemI16S:
			sz = 2
		case irMemI32, irMemF32:
			sz = 4
		case irMemI64, irMemF64:
			sz = 8
		default:
			return plan, false
		}
		if firstPair {
			elemSz = sz
		} else if elemSz != sz {
			return plan, false
		}
		valID := nd.arg1
		for hops := 0; hops < 4 && valID != railIRNoVal && f.nodes[valID].op == irCopy; hops++ {
			valID = f.nodes[valID].arg0
		}
		if valID == railIRNoVal || int(valID) >= len(f.nodes) {
			return plan, false
		}
		ld := &f.nodes[valID]
		if ld.dead || ld.op != irLoad || ld.block != hdrID {
			return plan, false
		}
		ldKind := ld.sub &^ irMemFlagMask
		var ldSz uint32
		switch ldKind {
		case irMemI8U, irMemI8S:
			ldSz = 1
		case irMemI16U, irMemI16S:
			ldSz = 2
		case irMemI32, irMemF32:
			ldSz = 4
		case irMemI64, irMemF64:
			ldSz = 8
		default:
			return plan, false
		}
		if ldSz != sz {
			return plan, false
		}
		sInv, sAdd, sMem, okS := decomposeMem(ld)
		dInv, dAdd, dMem, okD := decomposeMem(nd)
		if !okS || !okD {
			return plan, false
		}
		if firstPair {
			srcInv, dstInv = sInv, dInv
			minSAdd, minSMem = sAdd, sMem
			minDAdd, minDMem = dAdd, dMem
			firstPair = false
		} else {
			if sInv != srcInv || dInv != dstInv {
				return plan, false
			}
			if sAdd != pairs[0].sAdd {
				sSameAdd = false
			}
			if sMem != pairs[0].sMem {
				sSameMem = false
			}
			if dAdd != pairs[0].dAdd {
				dSameAdd = false
			}
			if dMem != pairs[0].dMem {
				dSameMem = false
			}
			if sAdd < minSAdd {
				minSAdd = sAdd
			}
			if sMem < minSMem {
				minSMem = sMem
			}
			if dAdd < minDAdd {
				minDAdd = dAdd
			}
			if dMem < minDMem {
				minDMem = dMem
			}
		}
		pairs[nStores] = cpPair{sAdd: sAdd, sMem: sMem, dAdd: dAdd, dMem: dMem, sz: sz}
		nStores++
	}
	if firstPair || nStores == 0 || nLoads != nStores || (!sSameAdd && !sSameMem) || (!dSameAdd && !dSameMem) {
		return plan, false
	}
	var mask uint64
	outOfOrder := false
	prevRel := int64(-1)
	for i := 0; i < nStores; i++ {
		p := pairs[i]
		relS := (p.sAdd - minSAdd) + int64(p.sMem-minSMem)
		relD := (p.dAdd - minDAdd) + int64(p.dMem-minDMem)
		if relD != relS || relS < 0 || uint32(relS)+p.sz > step {
			return plan, false
		}
		rel := relS
		if rel < prevRel {
			outOfOrder = true
		}
		prevRel = rel
		for k := uint32(0); k < p.sz; k++ {
			bit := uint64(1) << (uint32(rel) + k)
			if mask&bit != 0 {
				return plan, false
			}
			mask |= bit
		}
	}
	var wantMask uint64 = ^uint64(0)
	if step < 64 {
		wantMask = (uint64(1) << step) - 1
	}
	if mask != wantMask {
		return plan, false
	}
	if (stepNode != railIRNoVal || isConstBwd) && (nStores != 1 || elemSz != 1 || plan.cmpOp != irI32Ne || (stepNode != railIRNoVal && (minSAdd != 0 || minSMem != 0 || minDAdd != 0 || minDMem != 0))) {
		return plan, false
	}

	plan.idxPhiID = idxPhiID
	plan.idxNextID = idxNextID
	plan.cntPhiID = cntPhiID
	plan.cntNextID = cntNextID
	plan.cntStep = cntStep
	plan.step = step
	plan.stepNode = stepNode
	plan.isConstBwd = isConstBwd
	plan.outOfOrder = outOfOrder
	plan.srcInvNode = srcInv
	plan.srcConstOff = minSAdd
	plan.srcMemOff = minSMem
	plan.dstInvNode = dstInv
	plan.dstConstOff = minDAdd
	plan.dstMemOff = minDMem
	return plan, true
}

// tryEmitNeonIndexedCopyPreLoop emits a 32B/iter NEON LDP Q + STP Q pre-loop
// for 1-phi indexed contiguous copy loops (leaving >= 1 iteration for scalar).
func (e *irEmitter) tryEmitNeonIndexedCopyPreLoop(bid uint16) int {
	if !e.f.guardMode || e.ir.hasV128 {
		return -1
	}
	plan, ok := e.ir.matchNeonIndexedCopyLoop(bid)
	if !ok {
		return e.tryEmitNeonPtrCopyPreLoop(bid)
	}
	isBadGP := func(r Reg) bool {
		return r == regNone || r == X1 || r == X16 || r == X17 || r == linMemReg || r == SP
	}
	idxReg := e.ir.nodes[plan.idxPhiID].physReg
	if isBadGP(idxReg) {
		return -1
	}
	var limReg Reg = regNone
	var limSpillOff int32 = -1
	var limConst uint32
	limIsConst := false
	if plan.limNode == railIRNoVal {
		limIsConst = true
		limConst = 0
	} else {
		ln := &e.ir.nodes[plan.limNode]
		if ln.op == irConstI32 {
			limIsConst = true
			limConst = uint32(ln.imm64)
		} else if ln.physReg == regNone && ln.homeSlot != railIRNoSlot {
			off := e.spillOff(ln.homeSlot)
			if off < 0 || off+16 >= 16384 || off&3 != 0 {
				return -1
			}
			limSpillOff = off
		} else if !isBadGP(ln.physReg) {
			limReg = ln.physReg
		} else {
			return -1
		}
	}
	resolveBase := func(nid uint16, off int64) (Reg, int32, int64, bool) {
		if nid == railIRNoVal {
			return regNone, -1, off, true
		}
		nd := &e.ir.nodes[nid]
		if nd.remat && nd.physReg == regNone {
			if nd.op == irI32Add && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
				if e.ir.nodes[nd.arg1].op == irConstI32 && !e.ir.nodes[nd.arg0].op.isConst() {
					nid = nd.arg0
					off += int64(int32(e.ir.nodes[nd.arg1].imm64))
				} else if e.ir.nodes[nd.arg0].op == irConstI32 && !e.ir.nodes[nd.arg1].op.isConst() {
					nid = nd.arg1
					off += int64(int32(e.ir.nodes[nd.arg0].imm64))
				}
			} else if nd.op == irI32Sub && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && e.ir.nodes[nd.arg1].op == irConstI32 && !e.ir.nodes[nd.arg0].op.isConst() {
				nid = nd.arg0
				off -= int64(int32(e.ir.nodes[nd.arg1].imm64))
			}
		}
		nd = &e.ir.nodes[nid]
		if nd.physReg == regNone && nd.homeSlot != railIRNoSlot {
			so := e.spillOff(nd.homeSlot)
			if so < 0 || so+16 >= 16384 || so&3 != 0 {
				return regNone, -1, 0, false
			}
			return regNone, so, off, true
		}
		if isBadGP(nd.physReg) {
			return regNone, -1, 0, false
		}
		return nd.physReg, -1, off, true
	}
	srcInvReg, srcInvSpill, srcConstOff, okSrc := resolveBase(plan.srcInvNode, plan.srcConstOff)
	if !okSrc {
		return -1
	}
	dstInvReg, dstInvSpill, dstConstOff, okDst := resolveBase(plan.dstInvNode, plan.dstConstOff)
	if !okDst {
		return -1
	}
	plan.srcConstOff = srcConstOff
	plan.dstConstOff = dstConstOff
	var stepReg Reg = regNone
	if plan.stepNode != railIRNoVal {
		stepReg = e.ir.nodes[plan.stepNode].physReg
		if isBadGP(stepReg) {
			return -1
		}
	}
	var cntReg Reg = regNone
	if plan.cntPhiID != railIRNoVal {
		cntReg = e.ir.nodes[plan.cntPhiID].physReg
		if isBadGP(cntReg) || cntReg == idxReg {
			return -1
		}
	}

	// Find 1 free caller-saved GP reg (for dstPtr; srcPtr uses X1, vCnt uses X17)
	// and 2 free caller-saved FP regs (for LDP Q / STP Q).
	// If all caller-saved GP regs are live across the loop, pick any non-conflicting
	// GP reg (e.g. X2..X15) and save/restore it on the stack around the pre-loop.
	usedGP, usedFP := e.liveRegsAtLoopEntry(bid)
	dstPtrReg := regNone
	saveDstPtr := false
	for r := Reg(0); r <= 15; r++ {
		if r == X1 {
			continue
		}
		if usedGP&(1<<r) == 0 {
			dstPtrReg = r
			break
		}
	}
	if dstPtrReg == regNone {
		for r := Reg(2); r <= 15; r++ {
			if r != idxReg && r != cntReg && r != limReg && r != srcInvReg && r != dstInvReg && r != stepReg {
				dstPtrReg = r
				saveDstPtr = true
				break
			}
		}
	}
	if dstPtrReg == regNone {
		return -1
	}
	var q0, q1 Reg = regNone, regNone
	for r := Reg(0); r <= 7; r++ {
		if usedFP&(1<<r) == 0 {
			if q0 == regNone {
				q0 = r
			} else {
				q1 = r
				break
			}
		}
	}
	if q1 == regNone {
		for r := Reg(16); r <= 31; r++ {
			if usedFP&(1<<r) == 0 {
				if q0 == regNone {
					q0 = r
				} else {
					q1 = r
					break
				}
			}
		}
	}
	if q0 == regNone || q1 == regNone {
		return -1
	}

	const chunkBytes uint32 = 32
	a := e.f.a
	e.clobberX16()
	spDelta := int32(0)
	if saveDstPtr {
		a.SubImm64(SP, SP, 16)
		a.Store64(dstPtrReg, SP, 0)
		spDelta = 16
	}
	var bailPatches [64]int
	nBail := 0
	addBail := func(at int) {
		bailPatches[nBail] = at
		nBail++
	}

	bwdJump := -1
	bwdJumpIsB26 := false
	if plan.isConstBwd {
		bwdJump = a.Branch()
		bwdJumpIsB26 = true
	} else if stepReg != regNone {
		a.CmpImm32(stepReg, 1)
		bwdJump = a.Bcond(a64.CondNE)
	}

	// 1. Compute diff = lim - condReg in X17 and derive X17 = vCnt (number of 32B chunks),
	//    always leaving >= 1 full iteration for the scalar tail.
	condReg := idxReg
	condStep := plan.step
	if plan.cntPhiID != railIRNoVal {
		condReg = cntReg
		condStep = plan.cntStep
	}
	if limIsConst {
		if limConst == 0 {
			a.Sub32(X17, a64.ZR, condReg)
		} else {
			a.MovImm32(X16, int32(limConst))
			a.Sub32(X17, X16, condReg)
		}
	} else if limSpillOff >= 0 {
		a.Load32(X16, SP, uint32(limSpillOff+spDelta))
		a.Sub32(X17, X16, condReg)
	} else {
		a.Sub32(X17, limReg, condReg)
	}
	switch plan.cmpOp {
	case irI32LtS:
		if limIsConst {
			a.MovImm32(X16, int32(limConst))
			a.CmpReg32(condReg, X16)
		} else if limSpillOff >= 0 {
			a.Load32(X16, SP, uint32(limSpillOff+spDelta))
			a.CmpReg32(condReg, X16)
		} else {
			a.CmpReg32(condReg, limReg)
		}
		addBail(a.Bcond(a64.CondGE))
	case irI32LtU:
		if limIsConst {
			a.MovImm32(X16, int32(limConst))
			a.CmpReg32(condReg, X16)
		} else if limSpillOff >= 0 {
			a.Load32(X16, SP, uint32(limSpillOff+spDelta))
			a.CmpReg32(condReg, X16)
		} else {
			a.CmpReg32(condReg, limReg)
		}
		addBail(a.Bcond(a64.CondCS))
	case irI32Ne:
		if condStep > 1 {
			a.TstImm32(X17, condStep-1)
			addBail(a.Bcond(a64.CondNE))
		}
	}
	jFwdSmall16 := -1
	log2u := func(v uint32) uint8 {
		var s uint8
		for (uint32(1) << s) < v {
			s++
		}
		return s
	}
	if plan.cntPhiID != railIRNoVal {
		// Separate counter Phi: nIters = (diff - 1) / cntStep (leaving >= 1 full iter).
		a.CmpImm32(X17, condStep)
		addBail(a.Bcond(a64.CondLS))
		a.SubImm32(X17, X17, 1)
		if sh := log2u(condStep); sh > 0 {
			a.LsrImm32(X17, X17, sh)
		}
		if plan.step < chunkBytes {
			sh := log2u(chunkBytes / plan.step)
			a.LsrImm32(X17, X17, sh) // X17 = vCnt = nIters / (32/step)
			addBail(a.Cbz64(X17))
		} else if plan.step > chunkBytes {
			sh := log2u(plan.step / chunkBytes)
			a.LslImm64(X17, X17, sh) // X17 = vCnt = nIters * (step/32)
		}
	} else {
		minBytes := chunkBytes
		if plan.step > minBytes {
			minBytes = plan.step
		}
		a.CmpImm32(X17, minBytes+plan.step-1)
		if plan.step == 1 {
			jFwdSmall16 = a.Bcond(a64.CondLS)
		} else {
			addBail(a.Bcond(a64.CondLS))
		}
		a.SubImm32(X17, X17, plan.step)
		if plan.step > chunkBytes {
			shStep := log2u(plan.step)
			a.LsrImm32(X17, X17, shStep)
			a.LslImm64(X17, X17, shStep-5) // X17 = vCnt (multiple of step/32)
		} else {
			a.LsrImm32(X17, X17, 5) // X17 = vCnt = (diff - step) / 32 (>= 1)
		}
	}

	// 2. Compute 32-bit starting addresses src32 (in X1) and dst32 (in dstPtrReg).
	computeAddr32 := func(dst, invReg Reg, invSpill int32, constOff int64) {
		a.MovReg32(dst, idxReg)
		if invReg != regNone {
			a.Add32(dst, dst, invReg)
		} else if invSpill >= 0 {
			a.Load32(X16, SP, uint32(invSpill+spDelta))
			a.Add32(dst, dst, X16)
		}
		if constOff != 0 {
			a.MovImm32(X16, int32(constOff))
			a.Add32(dst, dst, X16)
		}
	}
	computeAddr32(X1, srcInvReg, srcInvSpill, plan.srcConstOff)
	computeAddr32(dstPtrReg, dstInvReg, dstInvSpill, plan.dstConstOff)

	// 3. Guard against 32-bit wraparound for both src and dst across vCnt*32 bytes,
	//    then apply non-wrapping memarg.offset in 64-bit and verify Wasm memory bounds.
	a.LslImm64(X16, X17, 5) // totalBytes = vCnt * 32
	a.Add64(X16, X1, X16)
	a.LsrImm(X16, X16, 32, false)
	addBail(a.Cbnz64(X16))
	a.LslImm64(X16, X17, 5)
	a.Add64(X16, dstPtrReg, X16)
	a.LsrImm(X16, X16, 32, false)
	addBail(a.Cbnz64(X16))
	if plan.srcMemOff != 0 {
		a.MovImm32(X16, int32(plan.srcMemOff))
		a.Add64(X1, X1, X16)
	}
	if plan.dstMemOff != 0 {
		a.MovImm32(X16, int32(plan.dstMemOff))
		a.Add64(dstPtrReg, dstPtrReg, X16)
	}
	a.LslImm64(X16, X17, 5)
	a.Add64(X1, X1, X16)
	a.Add64(dstPtrReg, dstPtrReg, X16)
	e.f.ld64(X16, linMemReg, -int32(bdCurBytes))
	a.CmpReg64(X1, X16)
	addBail(a.Bcond(a64.CondHI))
	a.CmpReg64(dstPtrReg, X16)
	addBail(a.Bcond(a64.CondHI))
	a.LslImm64(X16, X17, 5)
	a.Sub64(X1, X1, X16)
	a.Sub64(dstPtrReg, dstPtrReg, X16)

	// 4. Overlap guard:
	//    - For out-of-order multi-store or step > 32B copies, require full disjointness
	//      (srcHi <= dstLo || dstHi <= srcLo) so any internal load/store order is identical.
	//    - For ascending <=32B forward copies, unsafe ONLY if 0 < (dst32 - src32) < 32.
	if plan.outOfOrder || plan.step > chunkBytes {
		a.LslImm64(X16, X17, 5)
		a.Add64(X16, X1, X16)
		a.CmpReg64(X16, dstPtrReg)
		jDisjOK := a.Bcond(a64.CondLS)
		a.LslImm64(X16, X17, 5)
		a.Add64(X16, dstPtrReg, X16)
		a.CmpReg64(X16, X1)
		addBail(a.Bcond(a64.CondHI))
		a.PatchBranch19(jDisjOK, a.Len())
	} else {
		a.Sub32(X16, dstPtrReg, X1)
		a.SubImm32(X16, X16, 1)
		a.CmpImm32(X16, chunkBytes-1)
		addBail(a.Bcond(a64.CondCC)) // 0 < dst32 - src32 < 32 -> bail to scalar
	}

	// 5. Materialize 64-bit host pointers and run 32B/iter LDP Q + STP Q loop!
	a.Add64(X1, linMemReg, X1)
	a.Add64(dstPtrReg, linMemReg, dstPtrReg)
	// Update idxReg += vCnt * 32 (and cntReg += nItersUsed * cntStep if separate counter).
	a.LslImm(X16, X17, 5, true)
	a.Add32(idxReg, idxReg, X16)
	if plan.cntPhiID != railIRNoVal {
		// cntAdv = vCnt * 32 / step * cntStep = vCnt << (5 + log2(cntStep) - log2(step))
		sNum := int(5) + int(log2u(plan.cntStep))
		sDen := int(log2u(plan.step))
		if sNum > sDen {
			a.LslImm(X16, X17, uint8(sNum-sDen), true)
			a.Add32(cntReg, cntReg, X16)
		} else if sNum < sDen {
			a.LsrImm32(X16, X17, uint8(sDen-sNum))
			a.Add32(cntReg, cntReg, X16)
		} else {
			a.Add32(cntReg, cntReg, X17)
		}
	}

	vecLoopOff := a.Len()
	a.LdpQ(q0, q1, X1, 0)
	a.StpQ(q0, q1, dstPtrReg, 0)
	a.AddImm64(X1, X1, chunkBytes)
	a.AddImm64(dstPtrReg, dstPtrReg, chunkBytes)
	a.SubImm64(X17, X17, 1)
	cbnzAt := a.Cbnz64(X17)
	a.PatchBranch19(cbnzAt, vecLoopOff)

	if jFwdSmall16 >= 0 {
		jDoneBigFwd := a.Branch()
		a.PatchBranch19(jFwdSmall16, a.Len())
		// 16..31B overlapping NEON copy (17 <= diff <= 32 -> k = diff - 1 in 16..31):
		// load both 16B halves before storing either (100% overlap-safe for memmove!).
		a.CmpImm32(X17, 16)
		addBail(a.Bcond(a64.CondLS))
		a.SubImm32(X17, X17, 1)
		computeAddr32(X1, srcInvReg, srcInvSpill, plan.srcConstOff)
		computeAddr32(dstPtrReg, dstInvReg, dstInvSpill, plan.dstConstOff)
		a.Add64(X16, X1, X17)
		a.LsrImm(X16, X16, 32, false)
		addBail(a.Cbnz64(X16))
		a.Add64(X16, dstPtrReg, X17)
		a.LsrImm(X16, X16, 32, false)
		addBail(a.Cbnz64(X16))
		if plan.srcMemOff != 0 {
			a.MovImm32(X16, int32(plan.srcMemOff))
			a.Add64(X1, X1, X16)
		}
		if plan.dstMemOff != 0 {
			a.MovImm32(X16, int32(plan.dstMemOff))
			a.Add64(dstPtrReg, dstPtrReg, X16)
		}
		a.Add64(X1, X1, X17)
		a.Add64(dstPtrReg, dstPtrReg, X17)
		e.f.ld64(X16, linMemReg, -int32(bdCurBytes))
		a.CmpReg64(X1, X16)
		addBail(a.Bcond(a64.CondHI))
		a.CmpReg64(dstPtrReg, X16)
		addBail(a.Bcond(a64.CondHI))
		a.Sub64(X1, X1, X17)
		a.Sub64(dstPtrReg, dstPtrReg, X17)
		// Forward-copy overlap guard: byte-by-byte forward copy with 0 < dst - src < k
		// repeats written bytes (e.g. LZ4 RLE match copy); bail to scalar.
		a.Sub32(X16, dstPtrReg, X1)
		a.SubImm32(X16, X16, 1)
		a.CmpImm32(X16, chunkBytes-1)
		addBail(a.Bcond(a64.CondCC))
		a.Add64(X1, linMemReg, X1)
		a.Add64(dstPtrReg, linMemReg, dstPtrReg)
		a.Add32(idxReg, idxReg, X17)
		a.SubImm32(X17, X17, 16)
		a.LdrQ(q0, X1, 0)
		a.AddExtUXTW(X1, X1, X17)
		a.LdrQ(q1, X1, 0)
		a.StrQ(dstPtrReg, 0, q0)
		a.AddExtUXTW(dstPtrReg, dstPtrReg, X17)
		a.StrQ(dstPtrReg, 0, q1)
		a.PatchBranch26(jDoneBigFwd, a.Len())
	}

	if bwdJump >= 0 {
		doneFwd := a.Branch()
		if bwdJumpIsB26 {
			a.PatchBranch26(bwdJump, a.Len())
		} else {
			a.PatchBranch19(bwdJump, a.Len())
		}

		// Backward 32B/iter NEON LDP Q + STP Q pre-loop when step == -1
		// (e.g. Binaryen --lower-bulk-memory memmove when dst > src).
		if stepReg != regNone {
			a.MovImm32(X16, -1)
			a.CmpReg32(stepReg, X16)
			addBail(a.Bcond(a64.CondNE))
		}
		if limIsConst {
			if limConst == 0 {
				a.MovReg32(X17, idxReg)
			} else {
				a.MovImm32(X16, int32(limConst))
				a.Sub32(X17, idxReg, X16)
			}
		} else if limSpillOff >= 0 {
			a.Load32(X16, SP, uint32(limSpillOff+spDelta))
			a.Sub32(X17, idxReg, X16)
		} else {
			a.Sub32(X17, idxReg, limReg)
		}
		a.CmpImm32(X17, chunkBytes)
		jBwdSmall16 := a.Bcond(a64.CondLS)
		a.SubImm32(X17, X17, 1)
		a.LsrImm32(X17, X17, 5) // X17 = vCnt = (diff - 1) / 32 (>= 1)

		// Guard idxReg >= totalBytes - 1 so [idx-totalBytes+1 .. idx] does not underflow.
		a.LslImm64(X16, X17, 5)
		a.SubImm64(X16, X16, 1)
		a.CmpReg32(idxReg, X16)
		addBail(a.Bcond(a64.CondCC))
		a.Sub32(X1, idxReg, X16)
		a.MovReg32(dstPtrReg, X1)
		if srcInvReg != regNone {
			a.Add32(X1, X1, srcInvReg)
		} else if srcInvSpill >= 0 {
			a.Load32(X16, SP, uint32(srcInvSpill+spDelta))
			a.Add32(X1, X1, X16)
		}
		if plan.srcConstOff != 0 {
			a.MovImm32(X16, int32(plan.srcConstOff))
			a.Add32(X1, X1, X16)
		}
		if dstInvReg != regNone {
			a.Add32(dstPtrReg, dstPtrReg, dstInvReg)
		} else if dstInvSpill >= 0 {
			a.Load32(X16, SP, uint32(dstInvSpill+spDelta))
			a.Add32(dstPtrReg, dstPtrReg, X16)
		}
		if plan.dstConstOff != 0 {
			a.MovImm32(X16, int32(plan.dstConstOff))
			a.Add32(dstPtrReg, dstPtrReg, X16)
		}

		// Guard against 32-bit wraparound for [srcLow, srcLow+totalBytes) and [dstLow, dstLow+totalBytes).
		a.LslImm64(X16, X17, 5)
		a.Add64(X16, X1, X16)
		a.LsrImm(X16, X16, 32, false)
		addBail(a.Cbnz64(X16))
		a.LslImm64(X16, X17, 5)
		a.Add64(X16, dstPtrReg, X16)
		a.LsrImm(X16, X16, 32, false)
		addBail(a.Cbnz64(X16))
		if plan.srcMemOff != 0 {
			a.MovImm32(X16, int32(plan.srcMemOff))
			a.Add64(X1, X1, X16)
		}
		if plan.dstMemOff != 0 {
			a.MovImm32(X16, int32(plan.dstMemOff))
			a.Add64(dstPtrReg, dstPtrReg, X16)
		}
		a.LslImm64(X16, X17, 5)
		a.Add64(X1, X1, X16)
		a.Add64(dstPtrReg, dstPtrReg, X16)
		e.f.ld64(X16, linMemReg, -int32(bdCurBytes))
		a.CmpReg64(X1, X16)
		addBail(a.Bcond(a64.CondHI))
		a.CmpReg64(dstPtrReg, X16)
		addBail(a.Bcond(a64.CondHI))
		a.LslImm64(X16, X17, 5)
		a.Sub64(X1, X1, X16)
		a.Sub64(dstPtrReg, dstPtrReg, X16)

		// Backward overlap guard: unsafe ONLY if 0 < (srcLow32 - dstLow32) < 32.
		a.Sub32(X16, X1, dstPtrReg)
		a.SubImm32(X16, X16, 1)
		a.CmpImm32(X16, chunkBytes-1)
		addBail(a.Bcond(a64.CondCC))

		// Materialize 64-bit host pointers at high end and advance idxReg -= totalBytes.
		a.LslImm64(X16, X17, 5)
		a.Add64(X1, linMemReg, X1)
		a.Add64(X1, X1, X16)
		a.Add64(dstPtrReg, linMemReg, dstPtrReg)
		a.Add64(dstPtrReg, dstPtrReg, X16)
		a.Sub32(idxReg, idxReg, X16)

		bwdLoopOff := a.Len()
		a.SubImm64(X1, X1, chunkBytes)
		a.SubImm64(dstPtrReg, dstPtrReg, chunkBytes)
		a.LdpQ(q0, q1, X1, 0)
		a.StpQ(q0, q1, dstPtrReg, 0)
		a.SubImm64(X17, X17, 1)
		bwdCbnz := a.Cbnz64(X17)
		a.PatchBranch19(bwdCbnz, bwdLoopOff)

		jDoneBigBwd := a.Branch()
		a.PatchBranch19(jBwdSmall16, a.Len())
		// 16..31B backward overlapping NEON copy: load both 16B halves before storing either!
		a.CmpImm32(X17, 16)
		addBail(a.Bcond(a64.CondLS))
		a.SubImm32(X17, X17, 1)
		a.SubImm64(X16, X17, 1)
		a.CmpReg32(idxReg, X16)
		addBail(a.Bcond(a64.CondCC))
		a.Sub32(X1, idxReg, X16)
		a.MovReg32(dstPtrReg, X1)
		if srcInvReg != regNone {
			a.Add32(X1, X1, srcInvReg)
		} else if srcInvSpill >= 0 {
			a.Load32(X16, SP, uint32(srcInvSpill+spDelta))
			a.Add32(X1, X1, X16)
		}
		if plan.srcConstOff != 0 {
			a.MovImm32(X16, int32(plan.srcConstOff))
			a.Add32(X1, X1, X16)
		}
		if dstInvReg != regNone {
			a.Add32(dstPtrReg, dstPtrReg, dstInvReg)
		} else if dstInvSpill >= 0 {
			a.Load32(X16, SP, uint32(dstInvSpill+spDelta))
			a.Add32(dstPtrReg, dstPtrReg, X16)
		}
		if plan.dstConstOff != 0 {
			a.MovImm32(X16, int32(plan.dstConstOff))
			a.Add32(dstPtrReg, dstPtrReg, X16)
		}
		a.Add64(X16, X1, X17)
		a.LsrImm(X16, X16, 32, false)
		addBail(a.Cbnz64(X16))
		a.Add64(X16, dstPtrReg, X17)
		a.LsrImm(X16, X16, 32, false)
		addBail(a.Cbnz64(X16))
		if plan.srcMemOff != 0 {
			a.MovImm32(X16, int32(plan.srcMemOff))
			a.Add64(X1, X1, X16)
		}
		if plan.dstMemOff != 0 {
			a.MovImm32(X16, int32(plan.dstMemOff))
			a.Add64(dstPtrReg, dstPtrReg, X16)
		}
		a.Add64(X1, X1, X17)
		a.Add64(dstPtrReg, dstPtrReg, X17)
		e.f.ld64(X16, linMemReg, -int32(bdCurBytes))
		a.CmpReg64(X1, X16)
		addBail(a.Bcond(a64.CondHI))
		a.CmpReg64(dstPtrReg, X16)
		addBail(a.Bcond(a64.CondHI))
		a.Sub64(X1, X1, X17)
		a.Sub64(dstPtrReg, dstPtrReg, X17)
		// Backward-copy overlap guard: bail to scalar if 0 < srcLow - dstLow < 32.
		a.Sub32(X16, X1, dstPtrReg)
		a.SubImm32(X16, X16, 1)
		a.CmpImm32(X16, chunkBytes-1)
		addBail(a.Bcond(a64.CondCC))
		a.Add64(X1, linMemReg, X1)
		a.Add64(dstPtrReg, linMemReg, dstPtrReg)
		a.Sub32(idxReg, idxReg, X17)
		a.SubImm32(X17, X17, 16)
		a.LdrQ(q0, X1, 0)
		a.AddExtUXTW(X1, X1, X17)
		a.LdrQ(q1, X1, 0)
		a.StrQ(dstPtrReg, 0, q0)
		a.AddExtUXTW(dstPtrReg, dstPtrReg, X17)
		a.StrQ(dstPtrReg, 0, q1)
		a.PatchBranch26(jDoneBigBwd, a.Len())

		a.PatchBranch26(doneFwd, a.Len())
	}

	bailTarget := a.Len()
	for i := 0; i < nBail; i++ {
		a.PatchBranch19(bailPatches[i], bailTarget)
	}
	if saveDstPtr {
		a.Load64(dstPtrReg, SP, 0)
		a.AddImm64(SP, SP, 16)
	}
	scalarOff := a.Len()
	return scalarOff
}

// neonPtrCopyPlan describes a 1-block bottom-tested or 2-block top-tested
// pointer-stepping contiguous copy loop (2 Phis: src += elemSz, dst += elemSz;
// or 3 Phis: src += elemSz, dst += elemSz, cnt += 1 / cnt -= 1) eligible for a
// 32B/iter NEON LDP Q + STP Q pre-loop.
type neonPtrCopyPlan struct {
	bodyID      uint16
	twoBlock    bool
	srcPhiID    uint16
	dstPhiID    uint16
	cntPhiID    uint16 // railIRNoVal if 2-Phi mode
	condPhiID   uint16 // cntPhiID, srcPhiID, or dstPhiID
	condStep    int64  // +elemSz, +1, or -1
	isCountDn   bool
	cmpOp       irOp   // irI32Ne, irI32LtU, irI32LtS
	limNode     uint16 // railIRNoVal if != 0
	elemSz      uint32 // 1, 2, 4, or 8
	srcConstOff int64  // 32-bit wrapping add/sub offset
	srcMemOff   uint32 // non-wrapping memarg.offset
	dstConstOff int64  // 32-bit wrapping add/sub offset
	dstMemOff   uint32 // non-wrapping memarg.offset
}

func (f *irFunc) matchNeonPtrCopyLoop(hdrID uint16) (neonPtrCopyPlan, bool) {
	var plan neonPtrCopyPlan
	if int(hdrID) >= len(f.blocks) {
		return plan, false
	}
	hdr := &f.blocks[hdrID]
	if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 || hdr.termCond == railIRNoVal {
		return plan, false
	}
	var bodyID, backPred uint16
	var twoBlock, backTrue, backFalse bool
	if (hdr.succ0 == hdrID) != (hdr.succ1 == hdrID) {
		bodyID, backPred, twoBlock = hdrID, hdrID, false
		backTrue, backFalse = hdr.succ0 == hdrID, hdr.succ1 == hdrID
	} else {
		cand := railIRNoBlock
		if hdr.succ0 != railIRNoBlock && hdr.succ0 != hdrID && hdr.succ1 != railIRNoBlock && hdr.succ1 != hdrID {
			b0 := &f.blocks[hdr.succ0]
			if b0.term == irTermJump && b0.succ0 == hdrID && len(b0.preds) == 1 && b0.preds[0] == hdrID && len(b0.phis) == 0 {
				cand = hdr.succ0
				backTrue = true
			} else {
				b1 := &f.blocks[hdr.succ1]
				if b1.term == irTermJump && b1.succ0 == hdrID && len(b1.preds) == 1 && b1.preds[0] == hdrID && len(b1.phis) == 0 {
					cand = hdr.succ1
					backFalse = true
				}
			}
		}
		if cand == railIRNoBlock || len(hdr.nodes) > 16 {
			return plan, false
		}
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irNop {
				continue
			}
			if !nd.op.isPure() {
				return plan, false
			}
		}
		bodyID, backPred, twoBlock = cand, cand, true
	}
	inLoop := func(blk uint16) bool { return blk == hdrID || blk == bodyID }
	body := &f.blocks[bodyID]
	if len(body.nodes) < 2 || len(body.nodes) > 48 {
		return plan, false
	}

	type stepPhi struct {
		phiID  uint16
		nextID uint16
		step   int64
	}
	var phis [3]stepPhi
	nPhis := 0
	for _, pnid := range hdr.phis {
		pnd := &f.nodes[pnid]
		if pnd.dead || pnd.op != irPhi {
			continue
		}
		pd := &f.phis[pnd.arg0]
		if pd.inCount != 2 {
			return plan, false
		}
		var bv uint16 = railIRNoVal
		for k := uint16(0); k < pd.inCount; k++ {
			if f.phiInputs[pd.inStart+uint32(k)].pred == backPred {
				bv = f.phiInputs[pd.inStart+uint32(k)].val
			}
		}
		if bv == pnid {
			continue
		}
		if nPhis >= 3 || pnd.typ != mtI32 || bv == railIRNoVal || int(bv) >= len(f.nodes) {
			return plan, false
		}
		bn := &f.nodes[bv]
		if bn.dead || bn.block != bodyID {
			return plan, false
		}
		var st int64
		if bn.op == irI32Add {
			if bn.arg0 == pnid && f.nodes[bn.arg1].op == irConstI32 {
				st = int64(int32(f.nodes[bn.arg1].imm64))
			} else if bn.arg1 == pnid && f.nodes[bn.arg0].op == irConstI32 {
				st = int64(int32(f.nodes[bn.arg0].imm64))
			}
		} else if bn.op == irI32Sub && bn.arg0 == pnid && f.nodes[bn.arg1].op == irConstI32 {
			st = -int64(int32(f.nodes[bn.arg1].imm64))
		}
		if st != 1 && st != 2 && st != 4 && st != 8 && st != -1 {
			return plan, false
		}
		phis[nPhis] = stepPhi{phiID: pnid, nextID: bv, step: st}
		nPhis++
	}
	if nPhis < 2 {
		return plan, false
	}

	// Scan body: require exactly 1 (irLoad, irStore) pair of identical width.
	var ldNode, stNode *irNode
	nLoads, nStores := 0, 0
	for _, nid := range body.nodes {
		nd := &f.nodes[nid]
		if nd.dead || nd.op.isConst() || nd.op == irNop {
			continue
		}
		if nd.op == irLoad {
			nLoads++
			ldNode = nd
			continue
		}
		if nd.op == irStore {
			nStores++
			stNode = nd
			continue
		}
		if !nd.op.isPure() {
			return plan, false
		}
	}
	if nLoads != 1 || nStores != 1 {
		return plan, false
	}
	valID := stNode.arg1
	for hops := 0; hops < 4 && valID != railIRNoVal && f.nodes[valID].op == irCopy; hops++ {
		valID = f.nodes[valID].arg0
	}
	if valID == railIRNoVal || &f.nodes[valID] != ldNode {
		return plan, false
	}
	if (ldNode.sub&irMemFlagMask) != 0 || (stNode.sub&irMemFlagMask) != 0 {
		return plan, false
	}
	memWidth := func(sub uint8) uint32 {
		switch sub &^ irMemFlagMask {
		case irMemI8U, irMemI8S:
			return 1
		case irMemI16U, irMemI16S:
			return 2
		case irMemI32, irMemF32:
			return 4
		case irMemI64, irMemF64:
			return 8
		}
		return 0
	}
	elemSz := memWidth(stNode.sub)
	if elemSz == 0 || memWidth(ldNode.sub) != elemSz {
		return plan, false
	}

	// Match load/store addresses: phi + addOff (32-bit wrapping) and imm32 (non-wrapping memarg.offset).
	matchPtrAddr := func(addr uint16, imm32 uint32) (uint16, int64, uint32, bool) {
		var off int64
		cur := addr
		for hops := 0; hops < 4 && cur != railIRNoVal && int(cur) < len(f.nodes); hops++ {
			cn := &f.nodes[cur]
			if cn.dead {
				return railIRNoVal, 0, 0, false
			}
			if cn.op == irCopy {
				cur = cn.arg0
				continue
			}
			if cn.op == irI32Add && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
				if f.nodes[cn.arg1].op == irConstI32 {
					off += int64(int32(f.nodes[cn.arg1].imm64))
					cur = cn.arg0
					continue
				}
				if f.nodes[cn.arg0].op == irConstI32 {
					off += int64(int32(f.nodes[cn.arg0].imm64))
					cur = cn.arg1
					continue
				}
			} else if cn.op == irI32Sub && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op == irConstI32 {
				off -= int64(int32(f.nodes[cn.arg1].imm64))
				cur = cn.arg0
				continue
			}
			break
		}
		return cur, off, imm32, true
	}
	srcPhi, srcOff, srcMemOff, okS := matchPtrAddr(ldNode.arg0, ldNode.imm32)
	dstPhi, dstOff, dstMemOff, okD := matchPtrAddr(stNode.arg0, stNode.imm32)
	if !okS || !okD || srcPhi == dstPhi {
		return plan, false
	}

	// Identify srcPhi, dstPhi, and optional cntPhi among phis[0..nPhis-1].
	srcIdx, dstIdx, cntIdx := -1, -1, -1
	for i := 0; i < nPhis; i++ {
		if phis[i].phiID == srcPhi && phis[i].step == int64(elemSz) {
			srcIdx = i
		} else if phis[i].phiID == dstPhi && phis[i].step == int64(elemSz) {
			dstIdx = i
		} else if cntIdx < 0 && (phis[i].step == 1 || phis[i].step == -1) {
			cntIdx = i
		} else {
			return plan, false
		}
	}
	if srcIdx < 0 || dstIdx < 0 || (nPhis == 3 && cntIdx < 0) {
		return plan, false
	}

	// Match loop continue condition against one of the stepping Phis.
	condNd := &f.nodes[hdr.termCond]
	if condNd.dead {
		return plan, false
	}
	isLimInv := func(v uint16) bool {
		return v != railIRNoVal && int(v) < len(f.nodes) && (f.nodes[v].op.isConst() || !inLoop(f.nodes[v].block))
	}
	condSlot := -1
	var cmpOp irOp
	var limNode uint16 = railIRNoVal
	isCountDn := false
	for i := 0; i < nPhis; i++ {
		sp := phis[i]
		testVal := sp.nextID
		if twoBlock {
			testVal = sp.phiID
		}
		if sp.step == -1 {
			if backTrue && hdr.termCond == testVal {
				condSlot, cmpOp, limNode, isCountDn = i, irI32Ne, railIRNoVal, true
				break
			}
			if backFalse && condNd.op == irI32Eqz && condNd.arg0 == testVal {
				condSlot, cmpOp, limNode, isCountDn = i, irI32Ne, railIRNoVal, true
				break
			}
			op := condNd.op
			if backFalse {
				op = invertIntCmpOp(op)
			}
			var other uint16 = railIRNoVal
			if condNd.arg0 == testVal {
				other = condNd.arg1
			} else if condNd.arg1 == testVal {
				other = condNd.arg0
				switch op {
				case irI32LtU:
					op = irI32GtU
				case irI32LtS:
					op = irI32GtS
				case irI32GtU:
					op = irI32LtU
				case irI32GtS:
					op = irI32LtS
				}
			}
			if other != railIRNoVal && f.nodes[other].op == irConstI32 && uint32(f.nodes[other].imm64) == 0 && (op == irI32Ne || op == irI32GtU) {
				condSlot, cmpOp, limNode, isCountDn = i, irI32Ne, railIRNoVal, true
				break
			}
			continue
		}
		if backTrue && hdr.termCond == testVal {
			condSlot, cmpOp, limNode = i, irI32Ne, railIRNoVal
			break
		}
		if backFalse && condNd.op == irI32Eqz && condNd.arg0 == testVal {
			condSlot, cmpOp, limNode = i, irI32Ne, railIRNoVal
			break
		}
		op := condNd.op
		if backFalse {
			op = invertIntCmpOp(op)
		}
		var other uint16 = railIRNoVal
		if condNd.arg0 == testVal {
			other = condNd.arg1
		} else if condNd.arg1 == testVal {
			other = condNd.arg0
			switch op {
			case irI32GtU:
				op = irI32LtU
			case irI32GtS:
				op = irI32LtS
			case irI32Ne:
				op = irI32Ne
			default:
				op = irNop
			}
		}
		if (op == irI32Ne || op == irI32LtU || op == irI32LtS) && isLimInv(other) {
			condSlot, cmpOp, limNode = i, op, other
			break
		}
	}
	if condSlot < 0 {
		return plan, false
	}

	// Ensure no non-Phi value defined in the loop escapes.
	if !twoBlock {
		isAllowed := func(v uint16) bool {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return true
			}
			vn := &f.nodes[v]
			if vn.dead || vn.op.isConst() || !inLoop(vn.block) {
				return true
			}
			for i := 0; i < nPhis; i++ {
				if v == phis[i].phiID || v == phis[i].nextID {
					return true
				}
			}
			return false
		}
		for _, bid := range f.rpo {
			if inLoop(bid) {
				continue
			}
			ob := &f.blocks[bid]
			if !isAllowed(ob.termCond) {
				return plan, false
			}
			for _, pnid := range ob.phis {
				if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					if !isAllowed(f.phiInputs[pd.inStart+uint32(k)].val) {
						return plan, false
					}
				}
			}
			for _, nid := range ob.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				args, nA, extra := f.nodeArgs(nd)
				for i := 0; i < nA; i++ {
					if !isAllowed(args[i]) {
						return plan, false
					}
				}
				for _, av := range extra {
					if !isAllowed(av) {
						return plan, false
					}
				}
			}
		}
	}

	cntPhiID := uint16(railIRNoVal)
	if cntIdx >= 0 {
		cntPhiID = phis[cntIdx].phiID
	}
	plan = neonPtrCopyPlan{
		bodyID:      bodyID,
		twoBlock:    twoBlock,
		srcPhiID:    srcPhi,
		dstPhiID:    dstPhi,
		cntPhiID:    cntPhiID,
		condPhiID:   phis[condSlot].phiID,
		condStep:    phis[condSlot].step,
		isCountDn:   isCountDn,
		cmpOp:       cmpOp,
		limNode:     limNode,
		elemSz:      elemSz,
		srcConstOff: srcOff,
		srcMemOff:   srcMemOff,
		dstConstOff: dstOff,
		dstMemOff:   dstMemOff,
	}
	return plan, true
}

func (e *irEmitter) tryEmitNeonPtrCopyPreLoop(bid uint16) int {
	if !e.f.guardMode || e.ir.hasV128 {
		return -1
	}
	plan, ok := e.ir.matchNeonPtrCopyLoop(bid)
	if !ok {
		return -1
	}
	isBadGP := func(r Reg) bool {
		return r == regNone || r == X1 || r == X16 || r == X17 || r == linMemReg || r == SP
	}
	srcReg := e.ir.nodes[plan.srcPhiID].physReg
	dstReg := e.ir.nodes[plan.dstPhiID].physReg
	condReg := e.ir.nodes[plan.condPhiID].physReg
	if isBadGP(srcReg) || isBadGP(dstReg) || isBadGP(condReg) || srcReg == dstReg {
		return -1
	}
	var cntReg Reg = regNone
	if plan.cntPhiID != railIRNoVal {
		cntReg = e.ir.nodes[plan.cntPhiID].physReg
		if isBadGP(cntReg) || cntReg == srcReg || cntReg == dstReg {
			return -1
		}
	}
	var limReg Reg = regNone
	var limConst uint32
	limIsConst := false
	if !plan.isCountDn {
		if plan.limNode == railIRNoVal {
			limIsConst = true
			limConst = 0
		} else {
			ln := &e.ir.nodes[plan.limNode]
			if ln.op == irConstI32 {
				limIsConst = true
				limConst = uint32(ln.imm64)
			} else if !isBadGP(ln.physReg) {
				limReg = ln.physReg
			} else {
				return -1
			}
		}
	}

	usedGP, usedFP := e.liveRegsAtLoopEntry(bid)
	dstPtrReg := regNone
	saveDstPtr := false
	for r := Reg(0); r <= 15; r++ {
		if r == X1 {
			continue
		}
		if usedGP&(1<<r) == 0 {
			dstPtrReg = r
			break
		}
	}
	if dstPtrReg == regNone {
		for r := Reg(2); r <= 15; r++ {
			if r != srcReg && r != dstReg && r != cntReg && r != condReg && r != limReg {
				dstPtrReg = r
				saveDstPtr = true
				break
			}
		}
	}
	if dstPtrReg == regNone {
		return -1
	}
	var q0, q1 Reg = regNone, regNone
	for r := Reg(0); r <= 7; r++ {
		if usedFP&(1<<r) == 0 {
			if q0 == regNone {
				q0 = r
			} else {
				q1 = r
				break
			}
		}
	}
	if q1 == regNone {
		for r := Reg(16); r <= 31; r++ {
			if usedFP&(1<<r) == 0 {
				if q0 == regNone {
					q0 = r
				} else {
					q1 = r
					break
				}
			}
		}
	}
	if q0 == regNone || q1 == regNone {
		return -1
	}

	const chunkBytes uint32 = 32
	elemShift := uint32(0)
	switch plan.elemSz {
	case 2:
		elemShift = 1
	case 4:
		elemShift = 2
	case 8:
		elemShift = 3
	}
	a := e.f.a
	e.clobberX16()
	if saveDstPtr {
		a.SubImm64(SP, SP, 16)
		a.Store64(dstPtrReg, SP, 0)
	}
	var bailPatches [24]int
	nBail := 0
	addBail := func(at int) {
		bailPatches[nBail] = at
		nBail++
	}

	// 1. Compute X17 = vCnt (number of 32B chunks, leaving >= 1 scalar iteration).
	if plan.isCountDn {
		a.MovReg32(X17, condReg)
		elemsPerChunk := chunkBytes >> elemShift
		a.CmpImm32(X17, elemsPerChunk)
		addBail(a.Bcond(a64.CondLS))
		a.SubImm32(X17, X17, 1)
		a.LsrImm32(X17, X17, uint8(5-elemShift))
	} else {
		if limIsConst {
			if limConst == 0 {
				a.Sub32(X17, a64.ZR, condReg)
			} else {
				a.MovImm32(X16, int32(limConst))
				a.Sub32(X17, X16, condReg)
			}
		} else {
			a.Sub32(X17, limReg, condReg)
		}
		switch plan.cmpOp {
		case irI32LtS:
			if limIsConst {
				a.MovImm32(X16, int32(limConst))
				a.CmpReg32(condReg, X16)
			} else {
				a.CmpReg32(condReg, limReg)
			}
			addBail(a.Bcond(a64.CondGE))
		case irI32LtU:
			if limIsConst {
				a.MovImm32(X16, int32(limConst))
				a.CmpReg32(condReg, X16)
			} else {
				a.CmpReg32(condReg, limReg)
			}
			addBail(a.Bcond(a64.CondCS))
		case irI32Ne:
			if plan.condStep > 1 {
				a.TstImm32(X17, uint32(plan.condStep)-1)
				addBail(a.Bcond(a64.CondNE))
			}
		}
		if plan.condPhiID == plan.cntPhiID {
			// X17 is in element units (condStep == 1).
			elemsPerChunk := chunkBytes >> elemShift
			a.CmpImm32(X17, elemsPerChunk)
			addBail(a.Bcond(a64.CondLS))
			a.SubImm32(X17, X17, 1)
			a.LsrImm32(X17, X17, uint8(5-elemShift))
		} else {
			// X17 is in byte units (condStep == elemSz).
			a.CmpImm32(X17, chunkBytes+plan.elemSz-1)
			addBail(a.Bcond(a64.CondLS))
			a.SubImm32(X17, X17, plan.elemSz)
			a.LsrImm32(X17, X17, 5)
		}
	}

	// 2. Compute 32-bit starting addresses src32 (in X1) and dst32 (in dstPtrReg).
	a.MovReg32(X1, srcReg)
	if plan.srcConstOff != 0 {
		a.MovImm32(X16, int32(plan.srcConstOff))
		a.Add32(X1, X1, X16)
	}
	a.MovReg32(dstPtrReg, dstReg)
	if plan.dstConstOff != 0 {
		a.MovImm32(X16, int32(plan.dstConstOff))
		a.Add32(dstPtrReg, dstPtrReg, X16)
	}

	// 3. Guard against 32-bit wraparound for both src and dst across vCnt*32 bytes,
	//    then apply non-wrapping memarg.offset in 64-bit and verify Wasm memory bounds.
	a.LslImm64(X16, X17, 5)
	a.Add64(X16, X1, X16)
	a.LsrImm(X16, X16, 32, false)
	addBail(a.Cbnz64(X16))
	a.LslImm64(X16, X17, 5)
	a.Add64(X16, dstPtrReg, X16)
	a.LsrImm(X16, X16, 32, false)
	addBail(a.Cbnz64(X16))
	if plan.srcMemOff != 0 {
		a.MovImm32(X16, int32(plan.srcMemOff))
		a.Add64(X1, X1, X16)
	}
	if plan.dstMemOff != 0 {
		a.MovImm32(X16, int32(plan.dstMemOff))
		a.Add64(dstPtrReg, dstPtrReg, X16)
	}
	a.LslImm64(X16, X17, 5)
	a.Add64(X1, X1, X16)
	a.Add64(dstPtrReg, dstPtrReg, X16)
	e.f.ld64(X16, linMemReg, -int32(bdCurBytes))
	a.CmpReg64(X1, X16)
	addBail(a.Bcond(a64.CondHI))
	a.CmpReg64(dstPtrReg, X16)
	addBail(a.Bcond(a64.CondHI))
	a.LslImm64(X16, X17, 5)
	a.Sub64(X1, X1, X16)
	a.Sub64(dstPtrReg, dstPtrReg, X16)

	// 4. Forward-copy overlap guard: unsafe ONLY if 0 < (dst32 - src32) < 32.
	a.Sub32(X16, dstPtrReg, X1)
	a.SubImm32(X16, X16, 1)
	a.CmpImm32(X16, chunkBytes-1)
	addBail(a.Bcond(a64.CondCC))

	// 5. Materialize 64-bit host pointers and advance Phis past vCnt*32 bytes.
	a.Add64(X1, linMemReg, X1)
	a.Add64(dstPtrReg, linMemReg, dstPtrReg)
	a.LslImm(X16, X17, 5, true) // totalBytes = vCnt * 32
	a.Add32(srcReg, srcReg, X16)
	a.Add32(dstReg, dstReg, X16)
	if cntReg != regNone {
		if elemShift > 0 {
			a.LslImm(X16, X17, uint8(5-elemShift), true)
		}
		if plan.isCountDn {
			a.Sub32(cntReg, cntReg, X16)
		} else {
			a.Add32(cntReg, cntReg, X16)
		}
	}

	vecLoopOff := a.Len()
	a.LdpQ(q0, q1, X1, 0)
	a.StpQ(q0, q1, dstPtrReg, 0)
	a.AddImm64(X1, X1, chunkBytes)
	a.AddImm64(dstPtrReg, dstPtrReg, chunkBytes)
	a.SubImm64(X17, X17, 1)
	cbnzAt := a.Cbnz64(X17)
	a.PatchBranch19(cbnzAt, vecLoopOff)

	bailTarget := a.Len()
	for i := 0; i < nBail; i++ {
		a.PatchBranch19(bailPatches[i], bailTarget)
	}
	if saveDstPtr {
		a.Load64(dstPtrReg, SP, 0)
		a.AddImm64(SP, SP, 16)
	}
	return a.Len()
}
