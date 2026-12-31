// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !(tinygo && wago_lean)

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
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

func (zColdNeon) isNeonIndexedCopyLoop(f *irFunc, hdrID uint16) bool {
	if _, ok := (zColdNeon{}).matchNeonIndexedCopyLoop(f, hdrID); ok {
		return true
	}
	_, ok := (zColdNeon{}).matchNeonPtrCopyLoop(f, hdrID)
	return ok
}

func (zColdNeon) matchNeonIndexedCopyLoop(f *irFunc, hdrID uint16) (neonIndexedCopyPlan, bool) {
	var plan neonIndexedCopyPlan
	b := &f.Blocks[hdrID]
	if !b.IsLoopHdr || b.Term != irTermBranch || len(b.Preds) != 2 || b.TermCond == railIRNoVal {
		return plan, false
	}
	backTrue := b.Succ0 == hdrID
	backFalse := b.Succ1 == hdrID
	if backTrue == backFalse {
		return plan, false
	}
	if len(b.Nodes) < 3 || len(b.Nodes) > 64 {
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
	for _, pnid := range b.Phis {
		pnd := &f.Nodes[pnid]
		if pnd.Dead || pnd.Op != irPhi {
			continue
		}
		pd := &f.Phis[pnd.Arg0]
		if pd.InCount != 2 {
			return plan, false
		}
		var bv uint16 = railIRNoVal
		for k := uint16(0); k < pd.InCount; k++ {
			if f.PhiInputs[pd.InStart+uint32(k)].Pred == hdrID {
				bv = f.PhiInputs[pd.InStart+uint32(k)].Val
			}
		}
		if bv == pnid {
			continue
		}
		if nCands >= 2 || pnd.Typ != t2.MtI32 || bv == railIRNoVal {
			return plan, false
		}
		bn := &f.Nodes[bv]
		if bn.Dead || (bn.Op != irI32Add && bn.Op != irI32Sub) {
			return plan, false
		}
		var st int32
		var stNode uint16 = railIRNoVal
		if bn.Op == irI32Add {
			if bn.Arg0 == pnid && f.Nodes[bn.Arg1].Op == irConstI32 {
				st = int32(f.Nodes[bn.Arg1].Imm64)
			} else if bn.Arg1 == pnid && f.Nodes[bn.Arg0].Op == irConstI32 {
				st = int32(f.Nodes[bn.Arg0].Imm64)
			} else if bn.Arg0 == pnid && bn.Arg1 != railIRNoVal && int(bn.Arg1) < len(f.Nodes) {
				on := &f.Nodes[bn.Arg1]
				if !on.Dead && on.Typ == t2.MtI32 && on.Block != hdrID {
					st = 1
					stNode = bn.Arg1
				}
			} else if bn.Arg1 == pnid && bn.Arg0 != railIRNoVal && int(bn.Arg0) < len(f.Nodes) {
				on := &f.Nodes[bn.Arg0]
				if !on.Dead && on.Typ == t2.MtI32 && on.Block != hdrID {
					st = 1
					stNode = bn.Arg0
				}
			} else {
				return plan, false
			}
		} else {
			if bn.Arg0 == pnid && f.Nodes[bn.Arg1].Op == irConstI32 && int32(f.Nodes[bn.Arg1].Imm64) == 1 {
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
		return v != railIRNoVal && int(v) < len(f.Nodes) && (f.Nodes[v].Op.IsConst() || f.Nodes[v].Block != hdrID)
	}
	condNd := &f.Nodes[b.TermCond]
	if condNd.Dead {
		return plan, false
	}
	matchCondFor := func(nextV uint16) (irOp, uint16, bool) {
		if backTrue {
			if b.TermCond == nextV {
				return irI32Ne, railIRNoVal, true
			}
			if condNd.Op == irI32Ne || condNd.Op == irI32LtU || condNd.Op == irI32LtS {
				if condNd.Arg0 == nextV && isLimInv(condNd.Arg1) {
					return condNd.Op, condNd.Arg1, true
				}
				if condNd.Op == irI32Ne && condNd.Arg1 == nextV && isLimInv(condNd.Arg0) {
					return irI32Ne, condNd.Arg0, true
				}
			} else if condNd.Op == irI32GtU || condNd.Op == irI32GtS {
				if condNd.Arg1 == nextV && isLimInv(condNd.Arg0) {
					if condNd.Op == irI32GtU {
						return irI32LtU, condNd.Arg0, true
					}
					return irI32LtS, condNd.Arg0, true
				}
			}
		} else {
			if condNd.Op == irI32Eqz && condNd.Arg0 == nextV {
				return irI32Ne, railIRNoVal, true
			}
			if condNd.Op == irI32Eq {
				if condNd.Arg0 == nextV && isLimInv(condNd.Arg1) {
					return irI32Ne, condNd.Arg1, true
				}
				if condNd.Arg1 == nextV && isLimInv(condNd.Arg0) {
					return irI32Ne, condNd.Arg0, true
				}
			} else if condNd.Op == irI32GeU || condNd.Op == irI32GeS {
				if condNd.Arg0 == nextV && isLimInv(condNd.Arg1) {
					if condNd.Op == irI32GeU {
						return irI32LtU, condNd.Arg1, true
					}
					return irI32LtS, condNd.Arg1, true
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

	// Decompose address: invBase? + idxPhiID + constOff.
	var matchAddr func(v uint16, depth int) (inv uint16, off int64, ok bool)
	matchAddr = func(v uint16, depth int) (uint16, int64, bool) {
		if depth > 6 || v == railIRNoVal || int(v) >= len(f.Nodes) {
			return railIRNoVal, 0, false
		}
		nd := &f.Nodes[v]
		if nd.Dead {
			return railIRNoVal, 0, false
		}
		if nd.Op == irCopy || nd.Op == irHostBase {
			return matchAddr(nd.Arg0, depth+1)
		}
		if v == idxPhiID {
			return railIRNoVal, 0, true
		}
		if nd.Op == irI32Add && nd.Arg0 != railIRNoVal && nd.Arg1 != railIRNoVal {
			if f.Nodes[nd.Arg1].Op == irConstI32 {
				inv, off, ok := matchAddr(nd.Arg0, depth+1)
				if ok {
					return inv, off + int64(int32(f.Nodes[nd.Arg1].Imm64)), true
				}
			}
			if f.Nodes[nd.Arg0].Op == irConstI32 {
				inv, off, ok := matchAddr(nd.Arg1, depth+1)
				if ok {
					return inv, off + int64(int32(f.Nodes[nd.Arg0].Imm64)), true
				}
			}
			if f.Nodes[nd.Arg1].Block != hdrID && !f.Nodes[nd.Arg1].Op.IsConst() {
				inv, off, ok := matchAddr(nd.Arg0, depth+1)
				if ok && inv == railIRNoVal {
					return nd.Arg1, off, true
				}
			}
			if f.Nodes[nd.Arg0].Block != hdrID && !f.Nodes[nd.Arg0].Op.IsConst() {
				inv, off, ok := matchAddr(nd.Arg1, depth+1)
				if ok && inv == railIRNoVal {
					return nd.Arg0, off, true
				}
			}
		}
		if nd.Op == irI32Sub && nd.Arg0 != railIRNoVal && nd.Arg1 != railIRNoVal && f.Nodes[nd.Arg1].Op == irConstI32 {
			inv, off, ok := matchAddr(nd.Arg0, depth+1)
			if ok {
				return inv, off - int64(int32(f.Nodes[nd.Arg1].Imm64)), true
			}
		}
		return railIRNoVal, 0, false
	}

	decomposeMem := func(nd *irNode) (inv uint16, addOff int64, memOff uint32, ok bool) {
		if nd.Sub&irMemScaledIdxFlag != 0 {
			return railIRNoVal, 0, 0, false
		}
		extra := nd.Imm32
		if nd.Sub&irMemConstBaseFlag != 0 {
			if nd.Arg2 == railIRNoVal || int(nd.Arg2) >= len(f.Nodes) || f.Nodes[nd.Arg2].Op != irHostConstBase {
				return railIRNoVal, 0, 0, false
			}
			extra = f.Nodes[nd.Arg2].Imm32
		}
		inv, o, okA := matchAddr(nd.Arg0, 0)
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
	for _, nid := range b.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		if nd.Op == irLoad {
			nLoads++
			continue
		}
		if nd.Op != irStore {
			if !nd.Op.IsPure() {
				return plan, false
			}
			continue
		}
		if nStores >= len(pairs) {
			return plan, false
		}
		stKind := nd.Sub &^ irMemFlagMask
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
		valID := nd.Arg1
		for hops := 0; hops < 4 && valID != railIRNoVal && f.Nodes[valID].Op == irCopy; hops++ {
			valID = f.Nodes[valID].Arg0
		}
		if valID == railIRNoVal || int(valID) >= len(f.Nodes) {
			return plan, false
		}
		ld := &f.Nodes[valID]
		if ld.Dead || ld.Op != irLoad || ld.Block != hdrID {
			return plan, false
		}
		ldKind := ld.Sub &^ irMemFlagMask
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

	// Ensure no non-stepping value defined in hdrID escapes (checked last so
	// 99%+ of non-copy loops reject in O(loopBody) without scanning f.RPO).
	for _, bid := range f.RPO {
		if bid == hdrID {
			continue
		}
		ob := &f.Blocks[bid]
		checkUse := func(v uint16) bool {
			if v == railIRNoVal || int(v) >= len(f.Nodes) {
				return true
			}
			vn := &f.Nodes[v]
			if vn.Dead || vn.Op.IsConst() || vn.Block != hdrID {
				return true
			}
			return v == idxPhiID || v == idxNextID || (cntPhiID != railIRNoVal && (v == cntPhiID || v == cntNextID))
		}
		if !checkUse(ob.TermCond) {
			return plan, false
		}
		for _, pnid := range ob.Phis {
			if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != irPhi {
				continue
			}
			pd := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				if !checkUse(f.PhiInputs[pd.InStart+uint32(k)].Val) {
					return plan, false
				}
			}
		}
		for _, nid := range ob.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			args, nA, extra := f.NodeArgs(nd)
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
func (e *zColdVecEmit) tryEmitNeonIndexedCopyPreLoop(bid uint16) int {
	if !e.f.guardMode {
		return -1
	}
	plan, ok := (zColdNeon{}).matchNeonIndexedCopyLoop(e.ir, bid)
	if !ok {
		return e.tryEmitNeonPtrCopyPreLoop(bid)
	}
	isBadGP := func(r Reg) bool {
		return r == regNone || r == X1 || r == X16 || r == X17 || r == linMemReg || r == SP
	}
	idxReg := e.ir.Nodes[plan.idxPhiID].PhysReg
	if isBadGP(Reg(idxReg)) {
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
		ln := &e.ir.Nodes[plan.limNode]
		if ln.Op == irConstI32 {
			limIsConst = true
			limConst = uint32(ln.Imm64)
		} else if ln.PhysReg == t2.RegNone && ln.HomeSlot != railIRNoSlot {
			off := e.spillOff(ln.HomeSlot)
			if off < 0 || off+16 >= 16384 || off&3 != 0 {
				return -1
			}
			limSpillOff = off
		} else if !isBadGP(Reg(ln.PhysReg)) {
			limReg = Reg(ln.PhysReg)
		} else {
			return -1
		}
	}
	resolveBase := func(nid uint16, off int64) (Reg, int32, int64, bool) {
		if nid == railIRNoVal {
			return regNone, -1, off, true
		}
		nd := &e.ir.Nodes[nid]
		if nd.Remat && nd.PhysReg == t2.RegNone {
			if nd.Op == irI32Add && nd.Arg0 != railIRNoVal && nd.Arg1 != railIRNoVal {
				if e.ir.Nodes[nd.Arg1].Op == irConstI32 && !e.ir.Nodes[nd.Arg0].Op.IsConst() {
					nid = nd.Arg0
					off += int64(int32(e.ir.Nodes[nd.Arg1].Imm64))
				} else if e.ir.Nodes[nd.Arg0].Op == irConstI32 && !e.ir.Nodes[nd.Arg1].Op.IsConst() {
					nid = nd.Arg1
					off += int64(int32(e.ir.Nodes[nd.Arg0].Imm64))
				}
			} else if nd.Op == irI32Sub && nd.Arg0 != railIRNoVal && nd.Arg1 != railIRNoVal && e.ir.Nodes[nd.Arg1].Op == irConstI32 && !e.ir.Nodes[nd.Arg0].Op.IsConst() {
				nid = nd.Arg0
				off -= int64(int32(e.ir.Nodes[nd.Arg1].Imm64))
			}
		}
		nd = &e.ir.Nodes[nid]
		if nd.PhysReg == t2.RegNone && nd.HomeSlot != railIRNoSlot {
			so := e.spillOff(nd.HomeSlot)
			if so < 0 || so+16 >= 16384 || so&3 != 0 {
				return regNone, -1, 0, false
			}
			return regNone, so, off, true
		}
		if isBadGP(Reg(nd.PhysReg)) {
			return regNone, -1, 0, false
		}
		return Reg(nd.PhysReg), -1, off, true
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
		stepReg = Reg(e.ir.Nodes[plan.stepNode].PhysReg)
		if isBadGP(stepReg) {
			return -1
		}
	}
	var cntReg Reg = regNone
	if plan.cntPhiID != railIRNoVal {
		cntReg = Reg(e.ir.Nodes[plan.cntPhiID].PhysReg)
		if isBadGP(cntReg) || cntReg == Reg(idxReg) {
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
			if r != Reg(idxReg) && r != cntReg && r != limReg && r != srcInvReg && r != dstInvReg && r != stepReg {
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
		condReg = t2.Reg(cntReg)
		condStep = plan.cntStep
	}
	if limIsConst {
		if limConst == 0 {
			a.Sub32(X17, a64.ZR, Reg(condReg))
		} else {
			a.MovImm32(X16, int32(limConst))
			a.Sub32(X17, X16, Reg(condReg))
		}
	} else if limSpillOff >= 0 {
		a.Load32(X16, SP, uint32(limSpillOff+spDelta))
		a.Sub32(X17, X16, Reg(condReg))
	} else {
		a.Sub32(X17, limReg, Reg(condReg))
	}
	switch plan.cmpOp {
	case irI32LtS:
		if limIsConst {
			a.MovImm32(X16, int32(limConst))
			a.CmpReg32(Reg(condReg), X16)
		} else if limSpillOff >= 0 {
			a.Load32(X16, SP, uint32(limSpillOff+spDelta))
			a.CmpReg32(Reg(condReg), X16)
		} else {
			a.CmpReg32(Reg(condReg), limReg)
		}
		addBail(a.Bcond(a64.CondGE))
	case irI32LtU:
		if limIsConst {
			a.MovImm32(X16, int32(limConst))
			a.CmpReg32(Reg(condReg), X16)
		} else if limSpillOff >= 0 {
			a.Load32(X16, SP, uint32(limSpillOff+spDelta))
			a.CmpReg32(Reg(condReg), X16)
		} else {
			a.CmpReg32(Reg(condReg), limReg)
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
		a.MovReg32(dst, Reg(idxReg))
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
	a.Add32(Reg(idxReg), Reg(idxReg), X16)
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
		a.Add32(Reg(idxReg), Reg(idxReg), X17)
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
				a.MovReg32(X17, Reg(idxReg))
			} else {
				a.MovImm32(X16, int32(limConst))
				a.Sub32(X17, Reg(idxReg), X16)
			}
		} else if limSpillOff >= 0 {
			a.Load32(X16, SP, uint32(limSpillOff+spDelta))
			a.Sub32(X17, Reg(idxReg), X16)
		} else {
			a.Sub32(X17, Reg(idxReg), limReg)
		}
		a.CmpImm32(X17, chunkBytes)
		jBwdSmall16 := a.Bcond(a64.CondLS)
		a.SubImm32(X17, X17, 1)
		a.LsrImm32(X17, X17, 5) // X17 = vCnt = (diff - 1) / 32 (>= 1)

		// Guard idxReg >= totalBytes - 1 so [idx-totalBytes+1 .. idx] does not underflow.
		a.LslImm64(X16, X17, 5)
		a.SubImm64(X16, X16, 1)
		a.CmpReg32(Reg(idxReg), X16)
		addBail(a.Bcond(a64.CondCC))
		a.Sub32(X1, Reg(idxReg), X16)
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
		a.Sub32(Reg(idxReg), Reg(idxReg), X16)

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
		a.CmpReg32(Reg(idxReg), X16)
		addBail(a.Bcond(a64.CondCC))
		a.Sub32(X1, Reg(idxReg), X16)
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
		a.Sub32(Reg(idxReg), Reg(idxReg), X17)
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

func (zColdNeon) matchNeonPtrCopyLoop(f *irFunc, hdrID uint16) (neonPtrCopyPlan, bool) {
	var plan neonPtrCopyPlan
	if int(hdrID) >= len(f.Blocks) {
		return plan, false
	}
	hdr := &f.Blocks[hdrID]
	if !hdr.IsLoopHdr || hdr.Term != irTermBranch || len(hdr.Preds) != 2 || hdr.TermCond == railIRNoVal {
		return plan, false
	}
	var bodyID, backPred uint16
	var twoBlock, backTrue, backFalse bool
	if (hdr.Succ0 == hdrID) != (hdr.Succ1 == hdrID) {
		bodyID, backPred, twoBlock = hdrID, hdrID, false
		backTrue, backFalse = hdr.Succ0 == hdrID, hdr.Succ1 == hdrID
	} else {
		cand := railIRNoBlock
		if hdr.Succ0 != railIRNoBlock && hdr.Succ0 != hdrID && hdr.Succ1 != railIRNoBlock && hdr.Succ1 != hdrID {
			b0 := &f.Blocks[hdr.Succ0]
			if b0.Term == irTermJump && b0.Succ0 == hdrID && len(b0.Preds) == 1 && b0.Preds[0] == hdrID && len(b0.Phis) == 0 {
				cand = hdr.Succ0
				backTrue = true
			} else {
				b1 := &f.Blocks[hdr.Succ1]
				if b1.Term == irTermJump && b1.Succ0 == hdrID && len(b1.Preds) == 1 && b1.Preds[0] == hdrID && len(b1.Phis) == 0 {
					cand = hdr.Succ1
					backFalse = true
				}
			}
		}
		if cand == railIRNoBlock || len(hdr.Nodes) > 16 {
			return plan, false
		}
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() || nd.Op == irNop {
				continue
			}
			if !nd.Op.IsPure() {
				return plan, false
			}
		}
		bodyID, backPred, twoBlock = cand, cand, true
	}
	inLoop := func(blk uint16) bool { return blk == hdrID || blk == bodyID }
	body := &f.Blocks[bodyID]
	if len(body.Nodes) < 2 || len(body.Nodes) > 48 {
		return plan, false
	}

	type stepPhi struct {
		phiID  uint16
		nextID uint16
		step   int64
	}
	var phis [3]stepPhi
	nPhis := 0
	for _, pnid := range hdr.Phis {
		pnd := &f.Nodes[pnid]
		if pnd.Dead || pnd.Op != irPhi {
			continue
		}
		pd := &f.Phis[pnd.Arg0]
		if pd.InCount != 2 {
			return plan, false
		}
		var bv uint16 = railIRNoVal
		for k := uint16(0); k < pd.InCount; k++ {
			if f.PhiInputs[pd.InStart+uint32(k)].Pred == backPred {
				bv = f.PhiInputs[pd.InStart+uint32(k)].Val
			}
		}
		if bv == pnid {
			continue
		}
		if nPhis >= 3 || pnd.Typ != t2.MtI32 || bv == railIRNoVal || int(bv) >= len(f.Nodes) {
			return plan, false
		}
		bn := &f.Nodes[bv]
		if bn.Dead || bn.Block != bodyID {
			return plan, false
		}
		var st int64
		if bn.Op == irI32Add {
			if bn.Arg0 == pnid && f.Nodes[bn.Arg1].Op == irConstI32 {
				st = int64(int32(f.Nodes[bn.Arg1].Imm64))
			} else if bn.Arg1 == pnid && f.Nodes[bn.Arg0].Op == irConstI32 {
				st = int64(int32(f.Nodes[bn.Arg0].Imm64))
			}
		} else if bn.Op == irI32Sub && bn.Arg0 == pnid && f.Nodes[bn.Arg1].Op == irConstI32 {
			st = -int64(int32(f.Nodes[bn.Arg1].Imm64))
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
	for _, nid := range body.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead || nd.Op.IsConst() || nd.Op == irNop {
			continue
		}
		if nd.Op == irLoad {
			nLoads++
			ldNode = nd
			continue
		}
		if nd.Op == irStore {
			nStores++
			stNode = nd
			continue
		}
		if !nd.Op.IsPure() {
			return plan, false
		}
	}
	if nLoads != 1 || nStores != 1 {
		return plan, false
	}
	valID := stNode.Arg1
	for hops := 0; hops < 4 && valID != railIRNoVal && f.Nodes[valID].Op == irCopy; hops++ {
		valID = f.Nodes[valID].Arg0
	}
	if valID == railIRNoVal || &f.Nodes[valID] != ldNode {
		return plan, false
	}
	if (ldNode.Sub&irMemFlagMask) != 0 || (stNode.Sub&irMemFlagMask) != 0 {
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
	elemSz := memWidth(stNode.Sub)
	if elemSz == 0 || memWidth(ldNode.Sub) != elemSz {
		return plan, false
	}

	// Match load/store addresses: phi + addOff (32-bit wrapping) and imm32 (non-wrapping memarg.offset).
	matchPtrAddr := func(addr uint16, imm32 uint32) (uint16, int64, uint32, bool) {
		var off int64
		cur := addr
		for hops := 0; hops < 4 && cur != railIRNoVal && int(cur) < len(f.Nodes); hops++ {
			cn := &f.Nodes[cur]
			if cn.Dead {
				return railIRNoVal, 0, 0, false
			}
			if cn.Op == irCopy {
				cur = cn.Arg0
				continue
			}
			if cn.Op == irI32Add && cn.Arg0 != railIRNoVal && cn.Arg1 != railIRNoVal {
				if f.Nodes[cn.Arg1].Op == irConstI32 {
					off += int64(int32(f.Nodes[cn.Arg1].Imm64))
					cur = cn.Arg0
					continue
				}
				if f.Nodes[cn.Arg0].Op == irConstI32 {
					off += int64(int32(f.Nodes[cn.Arg0].Imm64))
					cur = cn.Arg1
					continue
				}
			} else if cn.Op == irI32Sub && cn.Arg0 != railIRNoVal && cn.Arg1 != railIRNoVal && f.Nodes[cn.Arg1].Op == irConstI32 {
				off -= int64(int32(f.Nodes[cn.Arg1].Imm64))
				cur = cn.Arg0
				continue
			}
			break
		}
		return cur, off, imm32, true
	}
	srcPhi, srcOff, srcMemOff, okS := matchPtrAddr(ldNode.Arg0, ldNode.Imm32)
	dstPhi, dstOff, dstMemOff, okD := matchPtrAddr(stNode.Arg0, stNode.Imm32)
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
	condNd := &f.Nodes[hdr.TermCond]
	if condNd.Dead {
		return plan, false
	}
	isLimInv := func(v uint16) bool {
		return v != railIRNoVal && int(v) < len(f.Nodes) && (f.Nodes[v].Op.IsConst() || !inLoop(f.Nodes[v].Block))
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
			if backTrue && hdr.TermCond == testVal {
				condSlot, cmpOp, limNode, isCountDn = i, irI32Ne, railIRNoVal, true
				break
			}
			if backFalse && condNd.Op == irI32Eqz && condNd.Arg0 == testVal {
				condSlot, cmpOp, limNode, isCountDn = i, irI32Ne, railIRNoVal, true
				break
			}
			op := condNd.Op
			if backFalse {
				op = invertIntCmpOp(op)
			}
			var other uint16 = railIRNoVal
			if condNd.Arg0 == testVal {
				other = condNd.Arg1
			} else if condNd.Arg1 == testVal {
				other = condNd.Arg0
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
			if other != railIRNoVal && f.Nodes[other].Op == irConstI32 && uint32(f.Nodes[other].Imm64) == 0 && (op == irI32Ne || op == irI32GtU) {
				condSlot, cmpOp, limNode, isCountDn = i, irI32Ne, railIRNoVal, true
				break
			}
			continue
		}
		if backTrue && hdr.TermCond == testVal {
			condSlot, cmpOp, limNode = i, irI32Ne, railIRNoVal
			break
		}
		if backFalse && condNd.Op == irI32Eqz && condNd.Arg0 == testVal {
			condSlot, cmpOp, limNode = i, irI32Ne, railIRNoVal
			break
		}
		op := condNd.Op
		if backFalse {
			op = invertIntCmpOp(op)
		}
		var other uint16 = railIRNoVal
		if condNd.Arg0 == testVal {
			other = condNd.Arg1
		} else if condNd.Arg1 == testVal {
			other = condNd.Arg0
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
			if v == railIRNoVal || int(v) >= len(f.Nodes) {
				return true
			}
			vn := &f.Nodes[v]
			if vn.Dead || vn.Op.IsConst() || !inLoop(vn.Block) {
				return true
			}
			for i := 0; i < nPhis; i++ {
				if v == phis[i].phiID || v == phis[i].nextID {
					return true
				}
			}
			return false
		}
		for _, bid := range f.RPO {
			if inLoop(bid) {
				continue
			}
			ob := &f.Blocks[bid]
			if !isAllowed(ob.TermCond) {
				return plan, false
			}
			for _, pnid := range ob.Phis {
				if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != irPhi {
					continue
				}
				pd := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					if !isAllowed(f.PhiInputs[pd.InStart+uint32(k)].Val) {
						return plan, false
					}
				}
			}
			for _, nid := range ob.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				args, nA, extra := f.NodeArgs(nd)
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

func (e *zColdEmitter) tryEmitNeonPtrCopyPreLoop(bid uint16) int {
	if !e.f.guardMode {
		return -1
	}
	plan, ok := (zColdNeon{}).matchNeonPtrCopyLoop(e.ir, bid)
	if !ok {
		return -1
	}
	isBadGP := func(r Reg) bool {
		return r == regNone || r == X1 || r == X16 || r == X17 || r == linMemReg || r == SP
	}
	srcReg := e.ir.Nodes[plan.srcPhiID].PhysReg
	dstReg := e.ir.Nodes[plan.dstPhiID].PhysReg
	condReg := e.ir.Nodes[plan.condPhiID].PhysReg
	if isBadGP(Reg(srcReg)) || isBadGP(Reg(dstReg)) || isBadGP(Reg(condReg)) || srcReg == dstReg {
		return -1
	}
	var cntReg Reg = regNone
	if plan.cntPhiID != railIRNoVal {
		cntReg = Reg(e.ir.Nodes[plan.cntPhiID].PhysReg)
		if isBadGP(cntReg) || cntReg == Reg(srcReg) || cntReg == Reg(dstReg) {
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
			ln := &e.ir.Nodes[plan.limNode]
			if ln.Op == irConstI32 {
				limIsConst = true
				limConst = uint32(ln.Imm64)
			} else if !isBadGP(Reg(ln.PhysReg)) {
				limReg = Reg(ln.PhysReg)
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
			if r != Reg(srcReg) && r != Reg(dstReg) && r != cntReg && r != Reg(condReg) && r != limReg {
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
		a.MovReg32(X17, Reg(condReg))
		elemsPerChunk := chunkBytes >> elemShift
		a.CmpImm32(X17, elemsPerChunk)
		addBail(a.Bcond(a64.CondLS))
		a.SubImm32(X17, X17, 1)
		a.LsrImm32(X17, X17, uint8(5-elemShift))
	} else {
		if limIsConst {
			if limConst == 0 {
				a.Sub32(X17, a64.ZR, Reg(condReg))
			} else {
				a.MovImm32(X16, int32(limConst))
				a.Sub32(X17, X16, Reg(condReg))
			}
		} else {
			a.Sub32(X17, limReg, Reg(condReg))
		}
		switch plan.cmpOp {
		case irI32LtS:
			if limIsConst {
				a.MovImm32(X16, int32(limConst))
				a.CmpReg32(Reg(condReg), X16)
			} else {
				a.CmpReg32(Reg(condReg), limReg)
			}
			addBail(a.Bcond(a64.CondGE))
		case irI32LtU:
			if limIsConst {
				a.MovImm32(X16, int32(limConst))
				a.CmpReg32(Reg(condReg), X16)
			} else {
				a.CmpReg32(Reg(condReg), limReg)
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
	a.MovReg32(X1, Reg(srcReg))
	if plan.srcConstOff != 0 {
		a.MovImm32(X16, int32(plan.srcConstOff))
		a.Add32(X1, X1, X16)
	}
	a.MovReg32(dstPtrReg, Reg(dstReg))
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
	a.Add32(Reg(srcReg), Reg(srcReg), X16)
	a.Add32(Reg(dstReg), Reg(dstReg), X16)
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
