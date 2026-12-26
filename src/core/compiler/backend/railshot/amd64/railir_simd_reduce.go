// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

type simdReduceOp uint8

const (
	simdRedI32Sum simdReduceOp = iota + 1
	simdRedI32Xor
	simdRedI32SMin
	simdRedI32SMax
	simdRedI32UMin
	simdRedI32UMax
	simdRedI32Dot  // acc += load32(a) * load32(b)
	simdRedI8USum  // acc += load8u(a) (32B/iter via VPSADBW!)
	simdRedI64Sum
	simdRedI64Xor
)

type simdReducePlan struct {
	op          simdReduceOp
	bodyID      uint16
	twoBlock    bool
	accPhiID    uint16
	idxPhiID    uint16
	ptrBPhiID   uint16 // optional 2nd pointer Phi for dot-product
	step        int64  // +1, +4, +8
	cmpOp       irOp   // irI32LtU, irI32LtS, irI32Ne
	limNode     uint16
	elemSz      int64
	baseNodeA   uint16
	hostBaseA   uint16
	baseConstA  uint32
	baseNodeB   uint16
	hostBaseB   uint16
	baseConstB  uint32
}

func (f *irFunc) matchSIMDReduceLoop(hdrID uint16) (simdReducePlan, bool) {
	var plan simdReducePlan
	hdr := &f.blocks[hdrID]
	if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 || hdr.termCond == railIRNoVal {
		return plan, false
	}

	var bodyID uint16
	var twoBlock bool
	var backPred uint16
	var backFalse bool

	if (hdr.succ0 == hdrID) != (hdr.succ1 == hdrID) {
		bodyID = hdrID
		twoBlock = false
		backPred = hdrID
		backFalse = hdr.succ1 == hdrID
	} else {
		cand := railIRNoBlock
		if hdr.succ0 != railIRNoBlock && hdr.succ0 != hdrID {
			b0 := &f.blocks[hdr.succ0]
			if b0.term == irTermJump && b0.succ0 == hdrID && len(b0.preds) == 1 && b0.preds[0] == hdrID && len(b0.phis) == 0 {
				cand = hdr.succ0
			}
		}
		if cand == railIRNoBlock && hdr.succ1 != railIRNoBlock && hdr.succ1 != hdrID {
			b1 := &f.blocks[hdr.succ1]
			if b1.term == irTermJump && b1.succ0 == hdrID && len(b1.preds) == 1 && b1.preds[0] == hdrID && len(b1.phis) == 0 {
				cand = hdr.succ1
				backFalse = true
			}
		}
		if cand == railIRNoBlock {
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
		bodyID = cand
		twoBlock = true
		backPred = bodyID
	}

	body := &f.blocks[bodyID]
	if len(body.nodes) < 2 || len(body.nodes) > 28 {
		return plan, false
	}

	// Body must be store-free and call-free, with 1 or 2 loads.
	var loadIDs [2]uint16
	nLoads := 0
	for _, nid := range body.nodes {
		nd := &f.nodes[nid]
		if nd.dead || nd.op.isConst() || nd.op == irNop {
			continue
		}
		if nd.op == irLoad {
			if nLoads >= 2 {
				return plan, false
			}
			loadIDs[nLoads] = nid
			nLoads++
			continue
		}
		if !nd.op.isPure() {
			return plan, false
		}
	}
	if nLoads == 0 {
		return plan, false
	}

	// Collect live non-self Phis: expect 1 accumulator Phi + 1 or 2 stepping Phis.
	type phiInfo struct {
		id     uint16
		backID uint16
		typ    machineType
		step   int64 // non-zero if stepping mtI32 Phi
	}
	var stepPhis [2]phiInfo
	nStep := 0
	var accPhi phiInfo
	hasAcc := false
	for _, pnid := range hdr.phis {
		pnd := &f.nodes[pnid]
		if pnd.dead {
			continue
		}
		pd := &f.phis[pnd.arg0]
		if pd.inCount != 2 {
			return plan, false
		}
		bv := uint16(railIRNoVal)
		for k := uint16(0); k < pd.inCount; k++ {
			if f.phiInputs[pd.inStart+uint32(k)].pred == backPred {
				bv = f.phiInputs[pd.inStart+uint32(k)].val
			}
		}
		if bv == pnid {
			continue
		}
		if bv == railIRNoVal || int(bv) >= len(f.nodes) {
			return plan, false
		}
		bn := &f.nodes[bv]
		if bn.dead || bn.block != bodyID {
			return plan, false
		}
		// Check if stepping i32 Phi (+1, +4, +8).
		st := int64(0)
		if pnd.typ == mtI32 && bn.op == irI32Add {
			if bn.arg0 == pnid && f.nodes[bn.arg1].op == irConstI32 {
				st = int64(int32(f.nodes[bn.arg1].imm64))
			} else if bn.arg1 == pnid && f.nodes[bn.arg0].op == irConstI32 {
				st = int64(int32(f.nodes[bn.arg0].imm64))
			}
		}
		if st == 1 || st == 4 || st == 8 {
			if nStep >= 2 {
				return plan, false
			}
			stepPhis[nStep] = phiInfo{id: pnid, backID: bv, typ: pnd.typ, step: st}
			nStep++
			continue
		}
		if hasAcc || (pnd.typ != mtI32 && pnd.typ != mtI64) {
			return plan, false
		}
		accPhi = phiInfo{id: pnid, backID: bv, typ: pnd.typ}
		hasAcc = true
	}
	if !hasAcc || nStep == 0 {
		return plan, false
	}
	if nStep == 2 && (nLoads != 2 || stepPhis[0].step != stepPhis[1].step) {
		return plan, false
	}

	// Match loop continue condition against one of the stepping Phis.
	condNd := &f.nodes[hdr.termCond]
	if condNd.dead {
		return plan, false
	}
	condIdx := -1
	var cmpOp irOp
	var limNode uint16
	for i := 0; i < nStep; i++ {
		testV := stepPhis[i].backID
		if twoBlock {
			testV = stepPhis[i].id
		}
		op := condNd.op
		if backFalse {
			op = invertIntCmpOp(op)
		}
		var other uint16 = railIRNoVal
		if condNd.arg0 == testV {
			other = condNd.arg1
		} else if condNd.arg1 == testV {
			other = condNd.arg0
			op = swapIntCmpOp(op)
		} else {
			continue
		}
		if other == railIRNoVal || int(other) >= len(f.nodes) {
			continue
		}
		on := &f.nodes[other]
		if on.dead || (!on.op.isConst() && (on.block == hdrID || on.block == bodyID)) {
			continue
		}
		if op == irI32LtU || op == irI32LtS || op == irI32Ne {
			condIdx = i
			cmpOp = op
			limNode = other
			break
		}
	}
	if condIdx < 0 {
		return plan, false
	}
	idxPhi := stepPhis[condIdx]
	ptrBPhiID := uint16(railIRNoVal)
	if nStep == 2 {
		ptrBPhiID = stepPhis[1-condIdx].id
	}

	// Match reduction update on accPhi.backID.
	accBack := &f.nodes[accPhi.backID]
	var redOp simdReduceOp
	var elemSz int64
	var ldA, ldB uint16 = railIRNoVal, railIRNoVal

	if accPhi.typ == mtI32 {
		switch accBack.op {
		case irI32Add:
			var valID uint16 = railIRNoVal
			if accBack.arg0 == accPhi.id {
				valID = accBack.arg1
			} else if accBack.arg1 == accPhi.id {
				valID = accBack.arg0
			} else {
				return plan, false
			}
			vn := &f.nodes[valID]
			if vn.op == irLoad && nLoads == 1 {
				sub := vn.sub &^ irMemFlagMask
				if sub == irMemI32 {
					redOp, elemSz, ldA = simdRedI32Sum, 4, valID
				} else if sub == irMemI8U {
					redOp, elemSz, ldA = simdRedI8USum, 1, valID
				} else {
					return plan, false
				}
			} else if vn.op == irI32Mul && nLoads == 2 {
				l0, l1 := &f.nodes[vn.arg0], &f.nodes[vn.arg1]
				if l0.op == irLoad && l1.op == irLoad &&
					(l0.sub&^irMemFlagMask) == irMemI32 && (l1.sub&^irMemFlagMask) == irMemI32 {
					redOp, elemSz, ldA, ldB = simdRedI32Dot, 4, vn.arg0, vn.arg1
				} else {
					return plan, false
				}
			} else {
				return plan, false
			}
		case irI32Xor:
			var valID uint16 = railIRNoVal
			if accBack.arg0 == accPhi.id {
				valID = accBack.arg1
			} else if accBack.arg1 == accPhi.id {
				valID = accBack.arg0
			} else {
				return plan, false
			}
			vn := &f.nodes[valID]
			if vn.op == irLoad && nLoads == 1 && (vn.sub&^irMemFlagMask) == irMemI32 {
				redOp, elemSz, ldA = simdRedI32Xor, 4, valID
			} else {
				return plan, false
			}
		case irSelect:
			if nLoads != 1 || accBack.arg2 == railIRNoVal {
				return plan, false
			}
			cn := &f.nodes[accBack.arg2]
			var candID uint16
			var pickCandOnTrue bool
			if accBack.arg0 == accPhi.id {
				candID, pickCandOnTrue = accBack.arg1, false
			} else if accBack.arg1 == accPhi.id {
				candID, pickCandOnTrue = accBack.arg0, true
			} else {
				return plan, false
			}
			vn := &f.nodes[candID]
			if vn.op != irLoad || (vn.sub&^irMemFlagMask) != irMemI32 {
				return plan, false
			}
			op := cn.op
			if cn.arg0 == accPhi.id && cn.arg1 == candID {
				op = swapIntCmpOp(op)
			} else if !(cn.arg0 == candID && cn.arg1 == accPhi.id) {
				return plan, false
			}
			if !pickCandOnTrue {
				op = invertIntCmpOp(op)
			}
			// Now `op` is the condition `cand OP acc` under which `cand` is selected.
			switch op {
			case irI32LtS, irI32LeS:
				redOp = simdRedI32SMin
			case irI32GtS, irI32GeS:
				redOp = simdRedI32SMax
			case irI32LtU, irI32LeU:
				redOp = simdRedI32UMin
			case irI32GtU, irI32GeU:
				redOp = simdRedI32UMax
			default:
				return plan, false
			}
			elemSz, ldA = 4, candID
		default:
			return plan, false
		}
	} else {
		// mtI64 sum / xor
		if nLoads != 1 {
			return plan, false
		}
		var valID uint16 = railIRNoVal
		if accBack.arg0 == accPhi.id {
			valID = accBack.arg1
		} else if accBack.arg1 == accPhi.id {
			valID = accBack.arg0
		} else {
			return plan, false
		}
		vn := &f.nodes[valID]
		if vn.op != irLoad || (vn.sub&^irMemFlagMask) != irMemI64 {
			return plan, false
		}
		switch accBack.op {
		case irI64Add:
			redOp = simdRedI64Sum
		case irI64Xor:
			redOp = simdRedI64Xor
		default:
			return plan, false
		}
		elemSz, ldA = 8, valID
	}

	matchLoadAddr := func(ldID, targetPhi uint16) (baseNode, hostBase uint16, baseConst uint32, ok bool) {
		ld := &f.nodes[ldID]
		fl := ld.sub & irMemFlagMask
		sc := (ld.sub & irMemScaleMask) >> irMemScaleShift
		isCB := (fl &^ irMemScaleMask) == irMemConstBaseFlag
		if (fl&^irMemScaleMask) != 0 && !isCB {
			return railIRNoVal, railIRNoVal, 0, false
		}
		if isCB {
			if ld.arg0 != targetPhi || ld.arg2 == railIRNoVal || int(ld.arg2) >= len(f.nodes) {
				return railIRNoVal, railIRNoVal, 0, false
			}
			hb := &f.nodes[ld.arg2]
			if hb.dead || hb.block == hdrID || hb.block == bodyID {
				return railIRNoVal, railIRNoVal, 0, false
			}
			if idxPhi.step*(int64(1)<<sc) != elemSz {
				return railIRNoVal, railIRNoVal, 0, false
			}
			bc := ld.imm32
			if hb.op == irHostConstBase {
				bc = 0
			}
			return railIRNoVal, ld.arg2, bc, true
		}
		if sc != 0 {
			if ld.arg0 == targetPhi && idxPhi.step*(int64(1)<<sc) == elemSz {
				return railIRNoVal, railIRNoVal, ld.imm32, true
			}
			return railIRNoVal, railIRNoVal, 0, false
		}
		bn, bc, okA := f.matchSIMDConstFillAddr(ld.arg0, targetPhi, hdrID, bodyID, elemSz, idxPhi.step, ld.imm32)
		return bn, railIRNoVal, bc, okA
	}

	bnA, hbA, bcA, okA := matchLoadAddr(ldA, idxPhi.id)
	var bnB, hbB uint16 = railIRNoVal, railIRNoVal
	var bcB uint32
	if ldB != railIRNoVal {
		targetB := idxPhi.id
		if ptrBPhiID != railIRNoVal {
			targetB = ptrBPhiID
		}
		var okB bool
		bnB, hbB, bcB, okB = matchLoadAddr(ldB, targetB)
		if !okA || !okB {
			if ptrBPhiID != railIRNoVal {
				// Try swapped assignment (ldA uses ptrBPhiID, ldB uses idxPhi.id).
				bnA, hbA, bcA, okA = matchLoadAddr(ldB, idxPhi.id)
				bnB, hbB, bcB, okB = matchLoadAddr(ldA, ptrBPhiID)
			}
			if !okA || !okB {
				return plan, false
			}
		}
	} else if !okA {
		return plan, false
	}

	plan = simdReducePlan{
		op:         redOp,
		bodyID:     bodyID,
		twoBlock:   twoBlock,
		accPhiID:   accPhi.id,
		idxPhiID:   idxPhi.id,
		ptrBPhiID:  ptrBPhiID,
		step:       idxPhi.step,
		cmpOp:      cmpOp,
		limNode:    limNode,
		elemSz:     elemSz,
		baseNodeA:  bnA,
		hostBaseA:  hbA,
		baseConstA: bcA,
		baseNodeB:  bnB,
		hostBaseB:  hbB,
		baseConstB: bcB,
	}
	if isSIMDConstTripsTooSmall(f, idxPhi.id, backPred, idxPhi.step, cmpOp, limNode, twoBlock, 32/elemSz) {
		return plan, false
	}
	return plan, true
}

func (f *irFunc) isSIMDReduceLoop(hdrID uint16) bool {
	_, ok := f.matchSIMDReduceLoop(hdrID)
	return ok
}

// tryEmitSIMDReducePreLoop emits a 256-bit AVX2 reduction pre-loop (32B/iter:
// 8x i32, 4x i64, or 32x i8u via VPSADBW). Leaves >= 1 scalar iteration so
// all Wasm semantics & traps are 100% bit-exact.
func (e *irEmitter) tryEmitSIMDReducePreLoop(hdrID uint16) int {
	if !e.f.guardMode || !e.f.cpuHas(shared.AMD64AVX2) {
		return -1
	}
	plan, ok := e.ir.matchSIMDReduceLoop(hdrID)
	if !ok {
		return -1
	}
	b := &e.ir.blocks[hdrID]
	isBadReg := func(r Reg) bool {
		return r == regNone || r == RAX || r == RCX || r == RDX || r == RSP || r == RBX
	}
	accReg := e.ir.nodes[plan.accPhiID].physReg
	idxReg := e.ir.nodes[plan.idxPhiID].physReg
	if isBadReg(accReg) || isBadReg(idxReg) || accReg == idxReg {
		return -1
	}
	ptrBReg := regNone
	if plan.ptrBPhiID != railIRNoVal {
		ptrBReg = e.ir.nodes[plan.ptrBPhiID].physReg
		if isBadReg(ptrBReg) || ptrBReg == accReg || ptrBReg == idxReg {
			return -1
		}
	}
	var limReg Reg = regNone
	limIsConst := false
	var limConst uint32
	ln := &e.ir.nodes[plan.limNode]
	if ln.op.isConst() {
		limIsConst = true
		limConst = uint32(ln.imm64)
	} else {
		if isBadReg(ln.physReg) || ln.physReg == idxReg || ln.physReg == accReg {
			return -1
		}
		limReg = ln.physReg
	}

	getInv := func(nid uint16) (Reg, bool) {
		if nid == railIRNoVal {
			return regNone, true
		}
		r := e.ir.nodes[nid].physReg
		if isBadReg(r) {
			return regNone, false
		}
		return r, true
	}
	baseAReg, ok1 := getInv(plan.baseNodeA)
	hostAReg, ok2 := getInv(plan.hostBaseA)
	baseBReg, ok3 := getInv(plan.baseNodeB)
	hostBReg, ok4 := getInv(plan.hostBaseB)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return -1
	}

	// For dot-product and i8u VPSADBW we need a 3rd free YMM register (v2).
	v2 := Reg(regNone)
	needV2 := plan.op == simdRedI32Dot || plan.op == simdRedI8USum
	if needV2 {
		usedFP := uint32(b.loopLiveFP)
		for r := Reg(2); r <= 15; r++ {
			if !e.f.calleeSavedFPMask.has(r) && (usedFP&(1<<uint(r))) == 0 {
				v2 = r
				break
			}
		}
		if v2 == regNone {
			return -1
		}
		e.ir.simdClobFP = e.ir.simdClobFP.add(v2)
	}

	a := e.f.a
	needRCX := plan.op == simdRedI32Dot
	if needRCX {
		a.Push(RCX)
	}
	var bailPatches [20]int
	nBail := 0
	addBail := func(j int) {
		bailPatches[nBail] = j
		nBail++
	}

	exitBlk := uint16(railIRNoBlock)
	canSkipTail := false
	if !plan.twoBlock && (plan.step == 1 || plan.cmpOp == irI32Ne) {
		okPhis := []uint16{plan.idxPhiID, plan.accPhiID, plan.ptrBPhiID}
		if eb, okE := e.canSkipScalarTail(hdrID, hdrID, []uint16{hdrID}, okPhis); okE {
			exitBlk, canSkipTail = eb, true
		}
	}

	// Step 1: Remaining step-units (- 1 if scalar tail required) in EAX.
	if limIsConst {
		if limConst == 0 {
			a.XorSelf32(RAX)
		} else {
			a.MovImm32(RAX, int32(limConst))
		}
	} else {
		a.MovRegReg32(RAX, limReg)
	}
	if plan.cmpOp == irI32LtS {
		a.TestSelf(idxReg, false)
		addBail(a.JccPlaceholder(condL))
		a.AluRR(0x39, RAX, idxReg, false)
		addBail(a.JccPlaceholder(condLE))
		a.AluRR(0x29, RAX, idxReg, false)
	} else {
		a.AluRR(0x29, RAX, idxReg, false)
		addBail(a.JccPlaceholder(condBE))
	}
	if plan.step > 1 && plan.cmpOp == irI32Ne {
		a.TestImm(RAX, uint32(plan.step-1), false)
		addBail(a.JccPlaceholder(condNE))
	}
	if !plan.twoBlock && !canSkipTail {
		a.AluRI(5, RAX, 1, false)
		addBail(a.JccPlaceholder(condB))
	}

	// Step 2: Convert EAX to kBytes (multiple of 32, >= 32).
	scaleShift := byte(0)
	if plan.step == 1 {
		switch plan.elemSz {
		case 4:
			scaleShift = 2
		case 8:
			scaleShift = 3
		}
	}
	if scaleShift == 0 {
		a.AluRI(7, RAX, 32, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRI(4, RAX, -32, false)
	} else {
		elemsPer32 := int32(32) >> scaleShift
		ovfMask := ^uint32(0) << (32 - scaleShift)
		a.AluRI(7, RAX, elemsPer32, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRI(4, RAX, -elemsPer32, false)
		a.TestImm(RAX, ovfMask, false)
		addBail(a.JccPlaceholder(condNE))
		a.ShiftImm(4, RAX, scaleShift, false)
	}

	// Step 3: Compute host pointer A in RDX (and B in RCX for dot-product) with 32-bit no-wrap checks.
	computePtr := func(dstScratch, phiReg, baseReg, hostReg Reg, baseConst uint32) {
		a.MovRegReg32(dstScratch, phiReg)
		if scaleShift > 0 {
			ovfMask := ^uint32(0) << (32 - scaleShift)
			a.TestImm(dstScratch, ovfMask, false)
			addBail(a.JccPlaceholder(condNE))
			a.ShiftImm(4, dstScratch, scaleShift, false)
		}
		if baseReg != regNone {
			a.AluRR(0x01, dstScratch, baseReg, false)
			addBail(a.JccPlaceholder(condB))
		}
		if baseConst != 0 {
			a.AluRI(0, dstScratch, int32(baseConst), false)
			addBail(a.JccPlaceholder(condB))
		}
		a.AluRR(0x01, dstScratch, RAX, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRR(0x29, dstScratch, RAX, false)
		if hostReg != regNone {
			a.Add64(dstScratch, hostReg)
		} else {
			a.Add64(dstScratch, RBX)
		}
	}
	computePtr(RDX, idxReg, baseAReg, hostAReg, plan.baseConstA)
	if plan.op == simdRedI32Dot {
		phiB := idxReg
		if ptrBReg != regNone {
			phiB = ptrBReg
		}
		computePtr(RCX, phiB, baseBReg, hostBReg, plan.baseConstB)
	}

	// Step 4: Initialize YMM0 accumulator (and v2=0 for VPSADBW).
	switch plan.op {
	case simdRedI32SMin, simdRedI32SMax, simdRedI32UMin, simdRedI32UMax:
		a.MovGprToXmm(0, accReg, false)
		a.Pshufd(0, 0, 0)
		a.YInsertI128(0, 0, 0, 1)
	default:
		a.YPxor(0, 0, 0)
		if plan.op == simdRedI8USum {
			a.YPxor(v2, v2, v2)
		}
	}

	// Step 5: Advance loop Phis past kBytes.
	if scaleShift == 0 {
		a.AluRR(0x01, idxReg, RAX, false)
		if ptrBReg != regNone {
			a.AluRR(0x01, ptrBReg, RAX, false)
		}
	} else {
		a.Push(RAX)
		a.ShiftImm(5, RAX, scaleShift, false)
		a.AluRR(0x01, idxReg, RAX, false)
		if ptrBReg != regNone {
			a.AluRR(0x01, ptrBReg, RAX, false)
		}
		a.Pop(RAX)
	}

	// Step 6: 32B/iter AVX2 reduction loop.
	a.Align16()
	innerOff := a.Len()
	a.YMovdquLoadDisp(1, RDX, 0)
	switch plan.op {
	case simdRedI32Sum:
		a.YPaddd(0, 0, 1)
	case simdRedI32Xor:
		a.YPxor(0, 0, 1)
	case simdRedI32SMin:
		a.YPminsd(0, 0, 1)
	case simdRedI32SMax:
		a.YPmaxsd(0, 0, 1)
	case simdRedI32UMin:
		a.YPminud(0, 0, 1)
	case simdRedI32UMax:
		a.YPmaxud(0, 0, 1)
	case simdRedI32Dot:
		a.YMovdquLoadDisp(v2, RCX, 0)
		a.YPmulld(1, 1, v2)
		a.YPaddd(0, 0, 1)
		a.AluRI(0, RCX, 32, true)
	case simdRedI8USum:
		a.YPsadbw(1, 1, v2)
		a.YPaddq(0, 0, 1)
	case simdRedI64Sum:
		a.YPaddq(0, 0, 1)
	case simdRedI64Xor:
		a.YPxor(0, 0, 1)
	}
	a.AluRI(0, RDX, 32, true)
	a.AluRI(5, RAX, 32, false)
	a.PatchRel32(a.JccPlaceholder(condNE), innerOff)

	// Step 7: Horizontal reduction of YMM0 -> accReg.
	emitCombine := func(op simdReduceOp) {
		switch op {
		case simdRedI32Sum, simdRedI32Dot:
			a.YPaddd(0, 0, 1)
		case simdRedI32Xor, simdRedI64Xor:
			a.YPxor(0, 0, 1)
		case simdRedI32SMin:
			a.YPminsd(0, 0, 1)
		case simdRedI32SMax:
			a.YPmaxsd(0, 0, 1)
		case simdRedI32UMin:
			a.YPminud(0, 0, 1)
		case simdRedI32UMax:
			a.YPmaxud(0, 0, 1)
		case simdRedI8USum, simdRedI64Sum:
			a.YPaddq(0, 0, 1)
		}
	}
	a.YExtractI128(1, 0, 1)
	emitCombine(plan.op)
	a.YPshufd(1, 0, 0x4E) // swap 64-bit halves
	emitCombine(plan.op)
	if plan.op != simdRedI8USum && plan.op != simdRedI64Sum && plan.op != simdRedI64Xor {
		a.YPshufd(1, 0, 0x01) // lane 1 -> lane 0
		emitCombine(plan.op)
	}
	is64 := plan.op == simdRedI64Sum || plan.op == simdRedI64Xor
	a.VZeroUpper()
	a.MovXmmToGpr(RAX, 0, is64)
	switch plan.op {
	case simdRedI32Sum, simdRedI32Dot, simdRedI8USum:
		a.AluRR(0x01, accReg, RAX, false)
	case simdRedI32Xor:
		a.AluRR(0x31, accReg, RAX, false)
	case simdRedI32SMin, simdRedI32SMax, simdRedI32UMin, simdRedI32UMax:
		a.MovRegReg32(accReg, RAX)
	case simdRedI64Sum:
		a.Add64(accReg, RAX)
	case simdRedI64Xor:
		a.AluRR(0x31, accReg, RAX, true)
	}

	if canSkipTail {
		if needRCX {
			a.Pop(RCX)
		}
		if limIsConst {
			if limConst == 0 {
				a.TestSelf(idxReg, false)
			} else {
				a.AluRI(7, idxReg, int32(limConst), false)
			}
		} else {
			a.Cmp32(idxReg, limReg)
		}
		jExit := a.JccPlaceholder(condE)
		e.branchPatches = append(e.branchPatches, irBranchPatch{at: jExit, target: exitBlk, stubIdx: -1})
		jScalar := a.JmpPlaceholder()
		bailTarget := a.Len()
		for i := 0; i < nBail; i++ {
			a.PatchRel32(bailPatches[i], bailTarget)
		}
		if needRCX {
			a.Pop(RCX)
		}
		a.PatchRel32(jScalar, a.Len())
	} else {
		bailTarget := a.Len()
		for i := 0; i < nBail; i++ {
			a.PatchRel32(bailPatches[i], bailTarget)
		}
		if needRCX {
			a.Pop(RCX)
		}
	}
	scalarOff := a.Len()
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	return scalarOff
}
