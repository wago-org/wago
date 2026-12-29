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
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
)

// simdConstFillPlan describes a recognized 1-block bottom-tested or 2-block
// top-tested contiguous memory fill loop (memset / array fill) eligible for
// a 64B/iter AVX2 YMovdquStoreDisp (or 32B/iter SSE2 MovdquStoreDisp) pre-loop.
type simdConstFillPlan struct {
	bodyID    uint16
	twoBlock  bool
	idxPhiID  uint16
	idxNextID uint16
	ptrPhiID  uint16 // optional 2nd stepping Phi (dst += elemSz) when idxPhiID is countdown (n -= 1)
	ptrNextID uint16
	step      int64  // +1, +2, +4, +8, +16, +32, or -1 (countdown)
	cmpOp     irOp   // normalized continue condition: irI32LtU, irI32LtS, irI32Ne
	limNode   uint16 // loop-invariant limit node, or railIRNoVal for countdown != 0
	isCountDn bool
	elemSz    int64
	iterBytes int64  // total contiguous bytes written per scalar iteration (elemSz * nStores)
	hostBase  uint16 // optional loop-invariant irHostBase / irHostConstBase
	baseNode  uint16 // optional loop-invariant base GP node
	addConst  uint32 // 32-bit wrapping constant bias from i32.add/i32.sub
	memOff    uint32 // non-wrapping Wasm memarg.offset (must not wrap 32-bit!)
	valNode   uint16 // constant or loop-invariant value node
}

func (zs zColdSIMD) matchSIMDConstFillAddr(f *irFunc, addrNode, targetID, hdrID, bodyID uint16, elemSz, absStep int64, storeOff uint32) (baseNode uint16, baseConst uint32, ok bool) {
	return (zColdSIMD{}).matchSIMDConstFillAddrPred(f, addrNode, targetID, func(bid uint16) bool { return bid == hdrID || bid == bodyID }, elemSz, absStep, storeOff)
}

func (zs zColdSIMD) matchSIMDConstFillAddrPred(f *irFunc, addrNode, targetID uint16, inLoop func(uint16) bool, elemSz, absStep int64, storeOff uint32) (baseNode uint16, baseConst uint32, ok bool) {
	wantScale := elemSz / absStep
	if wantScale*absStep != elemSz || (wantScale != 1 && wantScale != 2 && wantScale != 4 && wantScale != 8) {
		return railIRNoVal, 0, false
	}
	wantShift := uint32(0)
	switch wantScale {
	case 2:
		wantShift = 1
	case 4:
		wantShift = 2
	case 8:
		wantShift = 3
	}
	isInv := func(nid uint16) bool {
		if nid == railIRNoVal || int(nid) >= len(f.Nodes) {
			return false
		}
		nd := &f.Nodes[nid]
		if nd.Dead {
			return false
		}
		if nd.Op.IsConst() || !inLoop(nd.Block) {
			return true
		}
		if nd.Op == irPhi && nd.Block == f.Nodes[targetID].Block {
			pd := &f.Phis[nd.Arg0]
			if pd.InCount == 2 {
				return f.PhiInputs[pd.InStart].Val == nid || f.PhiInputs[pd.InStart+1].Val == nid
			}
		}
		return false
	}
	matchScaledIdx := func(nid uint16) (extraConst uint32, ok bool) {
		if wantScale == 1 {
			return 0, nid == targetID
		}
		if nid == railIRNoVal || int(nid) >= len(f.Nodes) {
			return 0, false
		}
		nd := &f.Nodes[nid]
		if nd.Dead {
			return 0, false
		}
		var inner uint16 = railIRNoVal
		if nd.Op == irI32Shl && nd.Arg1 != railIRNoVal {
			rn := &f.Nodes[nd.Arg1]
			if rn.Op == irConstI32 && (uint32(rn.Imm64)&31) == wantShift {
				inner = nd.Arg0
			}
		} else if nd.Op == irI32Mul && nd.Arg0 != railIRNoVal && nd.Arg1 != railIRNoVal {
			if f.Nodes[nd.Arg1].Op == irConstI32 && uint32(f.Nodes[nd.Arg1].Imm64) == uint32(wantScale) {
				inner = nd.Arg0
			} else if f.Nodes[nd.Arg0].Op == irConstI32 && uint32(f.Nodes[nd.Arg0].Imm64) == uint32(wantScale) {
				inner = nd.Arg1
			}
		}
		if inner == railIRNoVal {
			return 0, false
		}
		if inner == targetID {
			return 0, true
		}
		// Match ((targetID +/- const) << wantShift) == (targetID << wantShift) +/- (const << wantShift) (exact mod 2^32).
		if int(inner) < len(f.Nodes) {
			in := &f.Nodes[inner]
			if !in.Dead {
				if in.Op == irI32Add {
					if in.Arg0 == targetID && in.Arg1 != railIRNoVal && f.Nodes[in.Arg1].Op == irConstI32 {
						return uint32(f.Nodes[in.Arg1].Imm64) << wantShift, true
					}
					if in.Arg1 == targetID && in.Arg0 != railIRNoVal && f.Nodes[in.Arg0].Op == irConstI32 {
						return uint32(f.Nodes[in.Arg0].Imm64) << wantShift, true
					}
				} else if in.Op == irI32Sub {
					if in.Arg0 == targetID && in.Arg1 != railIRNoVal && f.Nodes[in.Arg1].Op == irConstI32 {
						return -(uint32(f.Nodes[in.Arg1].Imm64) << wantShift), true
					}
				}
			}
		}
		return 0, false
	}

	baseNode = railIRNoVal
	baseConst = storeOff
	cur := addrNode
	for depth := 0; depth < 3; depth++ {
		if ec, okM := matchScaledIdx(cur); okM {
			return baseNode, baseConst + ec, true
		}
		if cur == railIRNoVal || int(cur) >= len(f.Nodes) {
			return railIRNoVal, 0, false
		}
		nd := &f.Nodes[cur]
		if nd.Dead {
			return railIRNoVal, 0, false
		}
		switch nd.Op {
		case irI32Add:
			a, b := nd.Arg0, nd.Arg1
			if isInv(b) {
				if f.Nodes[b].Op == irConstI32 {
					baseConst += uint32(f.Nodes[b].Imm64)
				} else if baseNode == railIRNoVal {
					baseNode = b
				} else {
					return railIRNoVal, 0, false
				}
				cur = a
				continue
			}
			if isInv(a) {
				if f.Nodes[a].Op == irConstI32 {
					baseConst += uint32(f.Nodes[a].Imm64)
				} else if baseNode == railIRNoVal {
					baseNode = a
				} else {
					return railIRNoVal, 0, false
				}
				cur = b
				continue
			}
			return railIRNoVal, 0, false
		case irI32Sub:
			if nd.Arg1 != railIRNoVal && f.Nodes[nd.Arg1].Op == irConstI32 {
				baseConst -= uint32(f.Nodes[nd.Arg1].Imm64)
				cur = nd.Arg0
				continue
			}
			return railIRNoVal, 0, false
		default:
			return railIRNoVal, 0, false
		}
	}
	if ec, okM := matchScaledIdx(cur); okM {
		return baseNode, baseConst + ec, true
	}
	return railIRNoVal, 0, false
}

func (zs zColdSIMD) matchSIMDConstFillLoop(f *irFunc, hdrID uint16) (simdConstFillPlan, bool) {
	var plan simdConstFillPlan
	hdr := &f.Blocks[hdrID]
	if !hdr.IsLoopHdr || hdr.Term != irTermBranch || len(hdr.Preds) != 2 || hdr.TermCond == railIRNoVal {
		return plan, false
	}

	var bodyID uint16
	var twoBlock bool
	var backPred uint16
	var backTrue, backFalse bool

	if (hdr.Succ0 == hdrID) != (hdr.Succ1 == hdrID) {
		bodyID = hdrID
		twoBlock = false
		backPred = hdrID
		backTrue = hdr.Succ0 == hdrID
		backFalse = hdr.Succ1 == hdrID
	} else {
		cand := railIRNoBlock
		if hdr.Succ0 != railIRNoBlock && hdr.Succ0 != hdrID {
			b0 := &f.Blocks[hdr.Succ0]
			if b0.Term == irTermJump && b0.Succ0 == hdrID && len(b0.Preds) == 1 && b0.Preds[0] == hdrID && len(b0.Phis) == 0 {
				cand = hdr.Succ0
				backTrue = true
			}
		}
		if cand == railIRNoBlock && hdr.Succ1 != railIRNoBlock && hdr.Succ1 != hdrID {
			b1 := &f.Blocks[hdr.Succ1]
			if b1.Term == irTermJump && b1.Succ0 == hdrID && len(b1.Preds) == 1 && b1.Preds[0] == hdrID && len(b1.Phis) == 0 {
				cand = hdr.Succ1
				backFalse = true
			}
		}
		if cand == railIRNoBlock {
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
		bodyID = cand
		twoBlock = true
		backPred = bodyID
	}

	body := &f.Blocks[bodyID]
	if len(body.Nodes) == 0 || len(body.Nodes) > 128 {
		return plan, false
	}

	// Collect 1 or 2 stepping mtI32 Phis:
	//  - 1 Phi: single index/pointer stepping by +1/+2/+4/+8/+16/+32 or -1.
	//  - 2 Phis: pointer Phi (dst += 1/2/4/8) + countdown Phi (n -= 1; br_if n != 0).
	type stepPhiInfo struct {
		phiID  uint16
		nextID uint16
		step   int64
	}
	var stepPhis [2]stepPhiInfo
	nStepPhis := 0
	for _, pnid := range hdr.Phis {
		pnd := &f.Nodes[pnid]
		if pnd.Dead {
			continue
		}
		pd := &f.Phis[pnd.Arg0]
		if pd.InCount != 2 {
			return plan, false
		}
		bv := uint16(railIRNoVal)
		for k := uint16(0); k < pd.InCount; k++ {
			if f.PhiInputs[pd.InStart+uint32(k)].Pred == backPred {
				bv = f.PhiInputs[pd.InStart+uint32(k)].Val
			}
		}
		if bv == pnid {
			continue
		}
		if nStepPhis >= 2 || pnd.Typ != t2.MtI32 || bv == railIRNoVal || int(bv) >= len(f.Nodes) {
			return plan, false
		}
		nextNd := &f.Nodes[bv]
		if nextNd.Dead || nextNd.Block != bodyID {
			return plan, false
		}
		st := int64(0)
		switch nextNd.Op {
		case irI32Add:
			if nextNd.Arg0 == pnid && f.Nodes[nextNd.Arg1].Op == irConstI32 {
				st = int64(int32(f.Nodes[nextNd.Arg1].Imm64))
			} else if nextNd.Arg1 == pnid && f.Nodes[nextNd.Arg0].Op == irConstI32 {
				st = int64(int32(f.Nodes[nextNd.Arg0].Imm64))
			}
		case irI32Sub:
			if nextNd.Arg0 == pnid && f.Nodes[nextNd.Arg1].Op == irConstI32 {
				st = -int64(int32(f.Nodes[nextNd.Arg1].Imm64))
			}
		}
		if st != 1 && st != 2 && st != 4 && st != 8 && st != 16 && st != 32 && st != 64 && st != -1 {
			return plan, false
		}
		stepPhis[nStepPhis] = stepPhiInfo{phiID: pnid, nextID: bv, step: st}
		nStepPhis++
	}
	if nStepPhis == 0 {
		return plan, false
	}

	idxPhiID := uint16(railIRNoVal)
	idxNextID := uint16(railIRNoVal)
	ptrPhiID := uint16(railIRNoVal)
	ptrNextID := uint16(railIRNoVal)
	step := int64(0)
	ptrStep := int64(0)
	if nStepPhis == 1 {
		idxPhiID = stepPhis[0].phiID
		idxNextID = stepPhis[0].nextID
		step = stepPhis[0].step
	} else {
		// 2 Phis: either one countdown (-1) + one forward pointer (+1/+2/+4/+8),
		// or two forward Phis (e.g. LSR'd ptr += elemSz alongside counter i += 1).
		if stepPhis[0].step == -1 && (stepPhis[1].step == 1 || stepPhis[1].step == 2 || stepPhis[1].step == 4 || stepPhis[1].step == 8) {
			idxPhiID, idxNextID, step = stepPhis[0].phiID, stepPhis[0].nextID, -1
			ptrPhiID, ptrNextID, ptrStep = stepPhis[1].phiID, stepPhis[1].nextID, stepPhis[1].step
		} else if stepPhis[1].step == -1 && (stepPhis[0].step == 1 || stepPhis[0].step == 2 || stepPhis[0].step == 4 || stepPhis[0].step == 8) {
			idxPhiID, idxNextID, step = stepPhis[1].phiID, stepPhis[1].nextID, -1
			ptrPhiID, ptrNextID, ptrStep = stepPhis[0].phiID, stepPhis[0].nextID, stepPhis[0].step
		} else if stepPhis[0].step > 0 && stepPhis[1].step > 0 {
			condNd := &f.Nodes[hdr.TermCond]
			usesPhi := func(sp stepPhiInfo) bool {
				tv := sp.nextID
				if twoBlock {
					tv = sp.phiID
				}
				return hdr.TermCond == tv || condNd.Arg0 == tv || condNd.Arg1 == tv
			}
			if usesPhi(stepPhis[0]) && !usesPhi(stepPhis[1]) {
				idxPhiID, idxNextID, step = stepPhis[0].phiID, stepPhis[0].nextID, stepPhis[0].step
				ptrPhiID, ptrNextID, ptrStep = stepPhis[1].phiID, stepPhis[1].nextID, stepPhis[1].step
			} else if usesPhi(stepPhis[1]) && !usesPhi(stepPhis[0]) {
				idxPhiID, idxNextID, step = stepPhis[1].phiID, stepPhis[1].nextID, stepPhis[1].step
				ptrPhiID, ptrNextID, ptrStep = stepPhis[0].phiID, stepPhis[0].nextID, stepPhis[0].step
			} else {
				return plan, false
			}
		} else {
			return plan, false
		}
	}

	// Scan body: collect 1..32 stores, 0 loads, no other side effects.
	var storeIDs [32]uint16
	nStores := 0
	for _, nid := range body.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead || nd.Op.IsConst() || nd.Op == irNop {
			continue
		}
		switch nd.Op {
		case irStore:
			if nStores >= len(storeIDs) {
				return plan, false
			}
			storeIDs[nStores] = nid
			nStores++
		case irI32Add, irI32Sub, irI32Mul, irI32Shl,
			irI32Eq, irI32Ne, irI32LtU, irI32LtS, irI32GtU, irI32GtS, irI32LeU, irI32LeS, irI32GeU, irI32GeS, irI32Eqz:
		default:
			return plan, false
		}
	}
	if nStores == 0 {
		return plan, false
	}

	// Match loop continue condition.
	condTestVal := idxNextID
	if twoBlock {
		condTestVal = idxPhiID
	}
	condNd := &f.Nodes[hdr.TermCond]
	if condNd.Dead {
		return plan, false
	}

	var cmpOp irOp
	var limNode uint16 = railIRNoVal
	var isCountDn bool

	if step == -1 {
		if backTrue && hdr.TermCond == condTestVal {
			cmpOp, isCountDn = irI32Ne, true
		} else if backFalse && condNd.Op == irI32Eqz && condNd.Arg0 == condTestVal {
			cmpOp, isCountDn = irI32Ne, true
		} else {
			op := condNd.Op
			if backFalse {
				op = invertIntCmpOp(op)
			}
			var other uint16 = railIRNoVal
			if condNd.Arg0 == condTestVal {
				other = condNd.Arg1
			} else if condNd.Arg1 == condTestVal {
				other = condNd.Arg0
				op = swapIntCmpOp(op)
			}
			if other != railIRNoVal && f.Nodes[other].Op == irConstI32 && uint32(f.Nodes[other].Imm64) == 0 && (op == irI32Ne || op == irI32GtU) {
				cmpOp, isCountDn = irI32Ne, true
			}
		}
		if !isCountDn {
			return plan, false
		}
	} else {
		// Also handle `br_if(idxNext)` when idx counts up to 0 (e.g. idx = -6144; idx += 32; br_if(idx)).
		if backTrue && hdr.TermCond == condTestVal {
			cmpOp = irI32Ne
			limNode = railIRNoVal // means limit == 0
		} else if backFalse && condNd.Op == irI32Eqz && condNd.Arg0 == condTestVal {
			cmpOp = irI32Ne
			limNode = railIRNoVal // means limit == 0
		} else {
			op := condNd.Op
			if backFalse {
				op = invertIntCmpOp(op)
			}
			var other uint16 = railIRNoVal
			if condNd.Arg0 == condTestVal {
				other = condNd.Arg1
			} else if condNd.Arg1 == condTestVal {
				other = condNd.Arg0
				op = swapIntCmpOp(op)
			} else {
				return plan, false
			}
			if other == railIRNoVal || int(other) >= len(f.Nodes) {
				return plan, false
			}
			on := &f.Nodes[other]
			if on.Dead || (!on.Op.IsConst() && (on.Block == hdrID || on.Block == bodyID)) {
				return plan, false
			}
			if op != irI32LtU && op != irI32LtS && op != irI32Ne {
				return plan, false
			}
			cmpOp = op
			limNode = other
		}
	}

	absStep := step
	if absStep < 0 {
		absStep = -absStep
	}
	targetID := idxPhiID
	addrStep := absStep
	if ptrPhiID != railIRNoVal {
		targetID = ptrPhiID
		addrStep = ptrStep
	} else if isCountDn {
		targetID = idxNextID
	}

	if nStores == 1 {
		st := &f.Nodes[storeIDs[0]]
		stFlags := (st.Sub & irMemFlagMask) &^ irMemScaledIdxFlag
		stSub := st.Sub &^ irMemFlagMask
		stScale := st.MemScale()
		isConstBase := stFlags == irMemConstBaseFlag
		if (stFlags != 0 && !isConstBase) || st.Arg1 == railIRNoVal {
			return plan, false
		}
		elemSz := int64(irMemSizeBytes(stSub))
		if elemSz != 1 && elemSz != 2 && elemSz != 4 && elemSz != 8 {
			return plan, false
		}
		if ptrPhiID != railIRNoVal && (ptrStep != elemSz || (absStep != 1 && absStep != elemSz)) {
			return plan, false
		}
		valNd := &f.Nodes[st.Arg1]
		if valNd.Dead || (!valNd.Op.IsConst() && (valNd.Block == hdrID || valNd.Block == bodyID)) {
			return plan, false
		}
		var baseNode uint16 = railIRNoVal
		var hostBase uint16 = railIRNoVal
		var addConst uint32
		var memOff uint32
		if isConstBase {
			if st.Arg0 != targetID || st.Arg2 == railIRNoVal || int(st.Arg2) >= len(f.Nodes) {
				return plan, false
			}
			hb := &f.Nodes[st.Arg2]
			if hb.Dead || hb.Block == hdrID || hb.Block == bodyID || (hb.Op != irHostBase && hb.Op != irHostConstBase) {
				return plan, false
			}
			wantScale := int64(1) << stScale
			if addrStep*wantScale != elemSz {
				return plan, false
			}
			hostBase = st.Arg2
			if hb.Op == irHostConstBase {
				if st.Imm32 != 0 {
					return plan, false
				}
				memOff = 0
			} else {
				memOff = st.Imm32
			}
		} else if stScale != 0 {
			wantScale := int64(1) << stScale
			if addrStep*wantScale != elemSz {
				return plan, false
			}
			memOff = st.Imm32
			if st.Arg0 == targetID {
				addConst = 0
			} else if isCountDn && ptrPhiID == railIRNoVal && st.Arg0 == idxPhiID {
				addConst = uint32(elemSz)
			} else {
				return plan, false
			}
		} else {
			var okAddr bool
			memOff = st.Imm32
			baseNode, addConst, okAddr = (zColdSIMD{}).matchSIMDConstFillAddr(f, st.Arg0, targetID, hdrID, bodyID, elemSz, addrStep, 0)
			if !okAddr && isCountDn && ptrPhiID == railIRNoVal {
				baseNode, addConst, okAddr = (zColdSIMD{}).matchSIMDConstFillAddr(f, st.Arg0, idxPhiID, hdrID, bodyID, elemSz, addrStep, 0)
				if okAddr {
					addConst += uint32(elemSz)
				}
			}
			if !okAddr {
				return plan, false
			}
		}
		plan = simdConstFillPlan{
			bodyID:    bodyID,
			twoBlock:  twoBlock,
			idxPhiID:  idxPhiID,
			idxNextID: idxNextID,
			ptrPhiID:  ptrPhiID,
			ptrNextID: ptrNextID,
			step:      step,
			cmpOp:     cmpOp,
			limNode:   limNode,
			isCountDn: isCountDn,
			elemSz:    elemSz,
			iterBytes: elemSz,
			hostBase:  hostBase,
			baseNode:  baseNode,
			addConst:  addConst,
			memOff:    memOff,
			valNode:   st.Arg1,
		}
		if (zColdSIMD{}).isSIMDConstTripsTooSmall(f, idxPhiID, backPred, step, cmpOp, limNode, twoBlock, 16/elemSz) {
			return plan, false
		}
		return plan, true
	}

	// Multi-store contiguous fill loop (e.g. 2x/4x/8x/16x store(ptr + off, val); ptr += 8/16/32).
	if isCountDn || twoBlock {
		return plan, false
	}
	st0 := &f.Nodes[storeIDs[0]]
	if st0.Arg1 == railIRNoVal {
		return plan, false
	}
	elemSz := int64(irMemSizeBytes(st0.Sub &^ irMemFlagMask))
	if elemSz != 1 && elemSz != 2 && elemSz != 4 && elemSz != 8 {
		return plan, false
	}
	st0Scale := st0.MemScale()
	iterBytes := int64(nStores) * elemSz
	addrTarget := idxPhiID
	if ptrPhiID != railIRNoVal {
		if ptrStep != iterBytes || (absStep != 1 && absStep != int64(nStores) && absStep != iterBytes) {
			return plan, false
		}
		addrTarget = ptrPhiID
	} else if st0Scale != 0 {
		if absStep*(int64(1)<<st0Scale) != iterBytes {
			return plan, false
		}
	} else if iterBytes != absStep {
		return plan, false
	}
	val0 := &f.Nodes[st0.Arg1]
	if val0.Dead || (!val0.Op.IsConst() && (val0.Block == hdrID || val0.Block == bodyID)) {
		return plan, false
	}
	var baseNode uint16 = railIRNoVal
	var acs [32]uint32
	var mos [32]uint32
	for i := 0; i < nStores; i++ {
		st := &f.Nodes[storeIDs[i]]
		stFlags := (st.Sub & irMemFlagMask) &^ irMemScaledIdxFlag
		if int64(irMemSizeBytes(st.Sub&^irMemFlagMask)) != elemSz {
			return plan, false
		}
		vn := &f.Nodes[st.Arg1]
		if st.Arg1 != st0.Arg1 {
			if !val0.Op.IsConst() || !vn.Op.IsConst() || vn.Imm64 != val0.Imm64 {
				return plan, false
			}
		}
		var bn uint16 = railIRNoVal
		var ac, mo uint32
		var okA bool
		if stFlags == 0 && st0Scale == 0 {
			bn, ac, okA = (zColdSIMD{}).matchSIMDConstFillAddr(f, st.Arg0, addrTarget, hdrID, bodyID, elemSz, elemSz, 0)
			mo = st.Imm32
		} else if stFlags == 0 && st0Scale != 0 {
			stScale := st.MemScale()
			if stScale == st0Scale && st.Arg0 == addrTarget {
				mo, okA = st.Imm32, true
			}
		} else if stFlags == irMemConstBaseFlag && st0Scale == 0 && st.Arg2 != railIRNoVal && int(st.Arg2) < len(f.Nodes) && f.Nodes[st.Arg2].Op == irHostConstBase && st.Imm32 == 0 {
			hbOff := f.Nodes[st.Arg2].Imm32
			bn, ac, okA = (zColdSIMD{}).matchSIMDConstFillAddr(f, st.Arg0, addrTarget, hdrID, bodyID, elemSz, elemSz, 0)
			mo = hbOff
		}
		if !okA {
			return plan, false
		}
		if i == 0 {
			baseNode = bn
		} else if bn != baseNode {
			return plan, false
		}
		acs[i] = ac
		mos[i] = mo
	}
	// Verify the nStores offsets cover a contiguous range WITHOUT mixing wrapping
	// i32.add constants (acs) with non-wrapping memarg.offset (mos).
	sameMO := true
	sameAC := true
	for i := 1; i < nStores; i++ {
		if mos[i] != mos[0] {
			sameMO = false
		}
		if acs[i] != acs[0] {
			sameAC = false
		}
	}
	if !sameMO && !sameAC {
		return plan, false
	}
	var baseAC, baseMO uint32
	seen := uint64(0)
	if sameMO {
		minAC := acs[0]
		for i := 1; i < nStores; i++ {
			if int32(acs[i]-minAC) < 0 {
				minAC = acs[i]
			}
		}
		for i := 0; i < nStores; i++ {
			d := uint64(acs[i] - minAC)
			if d%uint64(elemSz) != 0 {
				return plan, false
			}
			slot := d / uint64(elemSz)
			if slot >= uint64(nStores) {
				return plan, false
			}
			seen |= uint64(1) << slot
		}
		baseAC, baseMO = minAC, mos[0]
	} else {
		minMO := mos[0]
		for i := 1; i < nStores; i++ {
			if mos[i] < minMO {
				minMO = mos[i]
			}
		}
		for i := 0; i < nStores; i++ {
			d := uint64(mos[i]) - uint64(minMO)
			if d%uint64(elemSz) != 0 {
				return plan, false
			}
			slot := d / uint64(elemSz)
			if slot >= uint64(nStores) {
				return plan, false
			}
			seen |= uint64(1) << slot
		}
		baseAC, baseMO = acs[0], minMO
	}
	if seen != (uint64(1)<<uint(nStores))-1 {
		return plan, false
	}
	plan = simdConstFillPlan{
		bodyID:    bodyID,
		twoBlock:  false,
		idxPhiID:  idxPhiID,
		idxNextID: idxNextID,
		ptrPhiID:  ptrPhiID,
		ptrNextID: ptrNextID,
		step:      step,
		cmpOp:     cmpOp,
		limNode:   limNode,
		isCountDn: false,
		elemSz:    elemSz,
		iterBytes: iterBytes,
		hostBase:  railIRNoVal,
		baseNode:  baseNode,
		addConst:  baseAC,
		memOff:    baseMO,
		valNode:   st0.Arg1,
	}
	minT := int64(32) / iterBytes
	if minT < 1 {
		minT = 1
	}
	if (zColdSIMD{}).isSIMDConstTripsTooSmall(f, idxPhiID, backPred, step, cmpOp, limNode, twoBlock, minT) {
		return plan, false
	}
	return plan, true
}

func (zs zColdSIMD) isSIMDConstFillLoop(f *irFunc, hdrID uint16) bool {
	_, ok := (zColdSIMD{}).matchSIMDConstFillLoop(f, hdrID)
	return ok
}

// tryEmitSIMDConstFillPreLoop emits a 64B/iter AVX2 YMovdquStoreDisp (or 32B/iter
// SSE2 MovdquStoreDisp) pre-loop using ONLY scratch registers RAX, RDX, and XMM0/YMM0.
// Leaves >= 1 iteration for the scalar loop so all Wasm semantics & traps are exact.
func (e *zColdVecEmit) tryEmitSIMDConstFillPreLoop(hdrID uint16) int {
	if !e.f.guardMode {
		return -1
	}
	plan, ok := (zColdSIMD{}).matchSIMDConstFillLoop(e.ir, hdrID)
	if !ok {
		return -1
	}
	idxNd := &e.ir.Nodes[plan.idxPhiID]
	idxReg := idxNd.PhysReg
	if Reg(idxReg) == regNone || Reg(idxReg) == RAX || Reg(idxReg) == RDX || Reg(idxReg) == RSP || Reg(idxReg) == RBX {
		return -1
	}
	ptrReg := regNone
	if plan.ptrPhiID != railIRNoVal {
		pnd := &e.ir.Nodes[plan.ptrPhiID]
		ptrReg = Reg(pnd.PhysReg)
		if ptrReg == regNone || ptrReg == Reg(idxReg) || ptrReg == RAX || ptrReg == RDX || ptrReg == RSP || ptrReg == RBX {
			return -1
		}
	}

	var limReg Reg = regNone
	var limSpillOff int32 = -1
	limIsConst := false
	var limConst uint32
	if !plan.isCountDn {
		if plan.limNode == railIRNoVal {
			limIsConst = true
			limConst = 0
		} else {
			ln := &e.ir.Nodes[plan.limNode]
			if ln.Op.IsConst() {
				limIsConst = true
				limConst = uint32(ln.Imm64)
			} else if ln.PhysReg == t2.RegNone && ln.HomeSlot != railIRNoSlot {
				limSpillOff = e.spillOff(ln.HomeSlot)
			} else {
				if ln.PhysReg == t2.RegNone || ln.PhysReg == idxReg || Reg(ln.PhysReg) == RAX || Reg(ln.PhysReg) == RDX {
					return -1
				}
				limReg = Reg(ln.PhysReg)
			}
		}
	}

	var baseReg Reg = regNone
	var baseSpillOff int32 = -1
	if plan.baseNode != railIRNoVal {
		bn := &e.ir.Nodes[plan.baseNode]
		if bn.PhysReg == t2.RegNone && bn.HomeSlot != railIRNoSlot {
			baseSpillOff = e.spillOff(bn.HomeSlot)
		} else {
			if bn.PhysReg == t2.RegNone || bn.PhysReg == idxReg || Reg(bn.PhysReg) == RAX || Reg(bn.PhysReg) == RDX {
				return -1
			}
			baseReg = Reg(bn.PhysReg)
		}
	}
	var hostBaseReg Reg = regNone
	if plan.hostBase != railIRNoVal {
		hbn := &e.ir.Nodes[plan.hostBase]
		if hbn.PhysReg == t2.RegNone || hbn.PhysReg == idxReg || Reg(hbn.PhysReg) == RAX || Reg(hbn.PhysReg) == RDX {
			return -1
		}
		hostBaseReg = Reg(hbn.PhysReg)
	}

	valNd := &e.ir.Nodes[plan.valNode]
	valIsConst := valNd.Op.IsConst()
	if !valIsConst {
		if valNd.PhysReg == t2.RegNone {
			return -1
		}
		if !valNd.Typ.IsFloat() {
			if valNd.PhysReg == idxReg || Reg(valNd.PhysReg) == ptrReg || Reg(valNd.PhysReg) == RAX || Reg(valNd.PhysReg) == RDX {
				return -1
			}
		} else if valNd.PhysReg == 0 || valNd.PhysReg == 1 {
			return -1
		}
	}

	// Validate step/scale BEFORE emitting any machine code into a.B!
	absStep := plan.step
	if absStep < 0 {
		absStep = -absStep
	}
	if plan.iterBytes < absStep || plan.iterBytes%absStep != 0 {
		return -1
	}
	scaleShift := byte(0)
	switch plan.iterBytes / absStep {
	case 1:
		scaleShift = 0
	case 2:
		scaleShift = 1
	case 4:
		scaleShift = 2
	case 8:
		scaleShift = 3
	case 16:
		scaleShift = 4
	case 32:
		scaleShift = 5
	default:
		return -1
	}

	useAVX2 := e.f.cpuHas(shared.AMD64AVX2)
	a := e.f.a
	var bailPatches [16]int
	nBail := 0
	addBail := func(j int) {
		bailPatches[nBail] = j
		nBail++
	}

	// Step 1: Compute remaining step-units - 1 in EAX (leaving >= 1 iter for scalar).
	exitBlk := uint16(railIRNoBlock)
	canSkipTail := false
	if !plan.twoBlock && !plan.isCountDn && (plan.step == 1 || plan.cmpOp == irI32Ne) {
		okPhis := []uint16{plan.idxPhiID, plan.ptrPhiID}
		if eb, okE := e.canSkipScalarTail(hdrID, hdrID, []uint16{hdrID}, okPhis); okE {
			exitBlk, canSkipTail = eb, true
		}
	}
	if plan.isCountDn {
		a.MovRegReg32(RAX, Reg(idxReg))
		a.AluRI(5, RAX, 1, false) // sub eax, 1
		addBail(a.JccPlaceholder(condB))
	} else {
		if limIsConst {
			if limConst == 0 {
				a.XorSelf32(RAX)
			} else {
				a.MovImm32(RAX, int32(limConst))
			}
		} else if limSpillOff >= 0 {
			a.Load32(RAX, RSP, limSpillOff)
		} else {
			a.MovRegReg32(RAX, limReg)
		}
		if plan.cmpOp == irI32LtS {
			// Require idx >= 0 so unsigned 32-bit linear address arithmetic matches scalar.
			a.TestSelf(Reg(idxReg), false)
			addBail(a.JccPlaceholder(condL))
			a.AluRR(0x39, RAX, Reg(idxReg), false) // cmp lim, idx
			addBail(a.JccPlaceholder(condLE))      // lim <=s idx -> bail
			a.AluRR(0x29, RAX, Reg(idxReg), false) // eax = lim - idx
		} else {
			a.AluRR(0x29, RAX, Reg(idxReg), false) // eax = lim - idx (mod 2^32)
			if limIsConst && limConst == 0 && plan.cmpOp == irI32Ne {
				// Wrapping count-up to 0 (e.g. idx = -6144; idx += 32; br_if(idx != 0)):
				// eax = (0 - idx) mod 2^32 is exact remaining bytes! Bail only if eax == 0.
				addBail(a.JccPlaceholder(condE))
			} else {
				// Standard count-up: bail if lim <=u idx (CF=1 or ZF=1 -> condBE).
				addBail(a.JccPlaceholder(condBE))
			}
		}
		if plan.step > 1 && plan.cmpOp == irI32Ne {
			a.TestImm(RAX, uint32(plan.step-1), false)
			addBail(a.JccPlaceholder(condNE))
		}
		if !canSkipTail {
			a.AluRI(5, RAX, 1, false) // eax -= 1
			addBail(a.JccPlaceholder(condB))
		}
	}

	// Step 2: Convert EAX to kBytes (multiple of 64, >= 64).
	useOverlapTail := scaleShift == 0 && absStep >= 1 && absStep <= 32 && (absStep&(absStep-1)) == 0
	if useOverlapTail {
		if absStep > 1 && (!canSkipTail || plan.cmpOp != irI32Ne) {
			a.AluRI(4, RAX, -int32(absStep), false) // round down to exact multiple of absStep
		}
		a.AluRI(7, RAX, 16, false) // cmp eax, 16
		addBail(a.JccPlaceholder(condB))
	} else if scaleShift == 0 {
		a.AluRI(7, RAX, 64, false) // cmp eax, 64
		addBail(a.JccPlaceholder(condB))
		a.AluRI(4, RAX, -64, false) // and eax, ~63
	} else {
		elemsPer64 := int32(64) >> scaleShift
		ovfMask := ^uint32(0) << (32 - scaleShift)
		a.AluRI(7, RAX, elemsPer64, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRI(4, RAX, -elemsPer64, false)
		a.TestImm(RAX, ovfMask, false)
		addBail(a.JccPlaceholder(condNE))
		a.ShiftImm(4, RAX, scaleShift, false) // shl eax, scaleShift
	}

	// Step 3: Compute lowest 32-bit Wasm linear address of the kBytes range in EDX,
	// checking for 32-bit unsigned wrap (bail to scalar if wrap).
	if ptrReg != regNone {
		// 2-Phi forward memset: start address is simply ptrReg (forward!).
		a.MovRegReg32(RDX, ptrReg)
	} else if plan.isCountDn {
		a.MovRegReg32(RDX, Reg(idxReg))
		if scaleShift == 0 {
			a.AluRR(0x29, RDX, RAX, false) // edx = idx - kBytes
			addBail(a.JccPlaceholder(condB))
		} else {
			// Need kElems = kBytes >> scaleShift without clobbering kBytes (RAX).
			// Check idx >= (kBytes >> scaleShift) via: edx = idx; shl edx, scaleShift (check ovf); sub edx, eax.
			ovfMask := ^uint32(0) << (32 - scaleShift)
			a.TestImm(RDX, ovfMask, false)
			addBail(a.JccPlaceholder(condNE))
			a.ShiftImm(4, RDX, scaleShift, false)
			a.AluRR(0x29, RDX, RAX, false)
			addBail(a.JccPlaceholder(condB))
		}
	} else {
		a.MovRegReg32(RDX, Reg(idxReg))
		if scaleShift > 0 {
			ovfMask := ^uint32(0) << (32 - scaleShift)
			a.TestImm(RDX, ovfMask, false)
			addBail(a.JccPlaceholder(condNE))
			a.ShiftImm(4, RDX, scaleShift, false)
		}
	}

	if baseReg != regNone {
		a.AluRR(0x01, RDX, baseReg, false)
		addBail(a.JccPlaceholder(condB))
	} else if baseSpillOff >= 0 {
		a.AluRM(0x03, RDX, RSP, baseSpillOff, false)
		addBail(a.JccPlaceholder(condB))
	}
	if plan.addConst != 0 {
		// Note: for wrapping count-up to 0 (e.g. idx = -6144 + 71680 = 65536),
		// 32-bit addition intentionally wraps across 0 once to produce the real base address.
		// Check [start, start + kBytes) does NOT wrap below!
		a.AluRI(0, RDX, int32(plan.addConst), false)
		if !(limIsConst && limConst == 0 && plan.cmpOp == irI32Ne && !plan.isCountDn) {
			addBail(a.JccPlaceholder(condB))
		}
	}
	// Verify [EDX, EDX + EAX) does not wrap 32-bit Wasm address space.
	// Use LEA/ADD check: add edx, eax; jc bail; sub edx, eax.
	a.AluRR(0x01, RDX, RAX, false)
	addBail(a.JccPlaceholder(condB))
	a.AluRR(0x29, RDX, RAX, false)
	if plan.memOff != 0 {
		// Non-wrapping Wasm memarg.offset: ALWAYS bail to scalar on 32-bit carry!
		a.AluRI(0, RDX, int32(plan.memOff), false)
		addBail(a.JccPlaceholder(condB))
		a.AluRR(0x01, RDX, RAX, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRR(0x29, RDX, RAX, false)
	}

	// Host pointer to start of kBytes range in RDX (EDX is already zero-extended to RDX).
	if hostBaseReg != regNone {
		a.Add64(RDX, hostBaseReg)
	} else {
		a.Add64(RDX, RBX)
	}

	// Step 4: Splat fill value into XMM0 (and YMM0 if AVX2).
	if valIsConst && valNd.Imm64 == 0 {
		e.loadImmFP(0, 0, true)
	} else if valIsConst {
		var rep uint64
		switch plan.elemSz {
		case 1:
			b := uint64(uint8(valNd.Imm64))
			rep = b * 0x0101010101010101
		case 2:
			h := uint64(uint16(valNd.Imm64))
			rep = h * 0x0001000100010001
		case 4:
			w := uint64(uint32(valNd.Imm64))
			rep = w | (w << 32)
		default:
			rep = valNd.Imm64
		}
		a.Push(RAX)
		a.MovImm64(RAX, rep)
		a.MovGprToXmm(0, RAX, true)
		a.Pop(RAX)
		a.Punpcklqdq(0, 0)
	} else if valNd.Typ.IsFloat() {
		if plan.elemSz == 4 {
			a.Pshufd(0, Reg(valNd.PhysReg), 0x00)
		} else {
			a.Pshufd(0, Reg(valNd.PhysReg), 0x44)
		}
	} else {
		switch plan.elemSz {
		case 1:
			a.Push(RCX)
			a.Movzx8(RCX, Reg(valNd.PhysReg), false)
			a.Push(RAX)
			a.MovImm64(RAX, 0x0101010101010101)
			a.IMul(RCX, RAX, true)
			a.Pop(RAX)
			a.MovGprToXmm(0, RCX, true)
			a.Pop(RCX)
			a.Punpcklqdq(0, 0)
		case 2:
			a.Push(RCX)
			a.Movzx16(RCX, Reg(valNd.PhysReg), false)
			a.Push(RAX)
			a.MovImm64(RAX, 0x0001000100010001)
			a.IMul(RCX, RAX, true)
			a.Pop(RAX)
			a.MovGprToXmm(0, RCX, true)
			a.Pop(RCX)
			a.Punpcklqdq(0, 0)
		case 4:
			a.MovGprToXmm(0, Reg(valNd.PhysReg), false)
			a.Pshufd(0, 0, 0)
		default:
			a.MovGprToXmm(0, Reg(valNd.PhysReg), true)
			a.Punpcklqdq(0, 0)
		}
	}
	// Step 5: Advance idxReg past kBytes (or decrement for countdown) and ptrReg if 2-Phi.
	if ptrReg != regNone {
		a.AluRR(0x01, ptrReg, RAX, false) // ptrReg += kBytes
	}
	if scaleShift == 0 {
		if plan.isCountDn {
			a.AluRR(0x29, Reg(idxReg), RAX, false)
		} else {
			a.AluRR(0x01, Reg(idxReg), RAX, false)
		}
	} else {
		a.Push(RAX)
		a.ShiftImm(5, RAX, scaleShift, false)
		if plan.isCountDn {
			a.AluRR(0x29, Reg(idxReg), RAX, false)
		} else {
			a.AluRR(0x01, Reg(idxReg), RAX, false)
		}
		a.Pop(RAX)
	}

	// Step 6: 64B/iter AVX2 (or SSE2) fill loop, plus 16..63B overlapping XMM fast path.
	jSmallFill := -1
	if useOverlapTail {
		a.AluRI(7, RAX, 64, false)
		jSmallFill = a.JccPlaceholder(condB)
	}
	if useAVX2 {
		// Broadcast low 128 bits of XMM0 to upper 128 bits of YMM0 only on the >=64B AVX2 path
		// so the 16..63B SSE2 path avoids YInsertI128 + VZeroUpper overhead.
		a.YInsertI128(0, 0, 0, 1)
	}
	if plan.isCountDn && ptrReg == regNone {
		a.Add64(RDX, RAX) // RDX = endHostPtr
		a.Align16()
		innerOff := a.Len()
		a.AluRI(5, RDX, 64, true)
		if useAVX2 {
			a.YMovdquStoreDisp(RDX, 32, 0)
			a.YMovdquStoreDisp(RDX, 0, 0)
		} else {
			a.MovdquStoreDisp(RDX, 48, 0)
			a.MovdquStoreDisp(RDX, 32, 0)
			a.MovdquStoreDisp(RDX, 16, 0)
			a.MovdquStoreDisp(RDX, 0, 0)
		}
		if jSmallFill >= 0 {
			a.AluRI(5, RAX, 64, false)
			a.AluRI(7, RAX, 64, false)
			a.PatchRel32(a.JccPlaceholder(condAE), innerOff)
			// Overlapping 64B tail covers remaining 0..63 bytes at [start..start+63].
			a.AluRR(0x29, RDX, RAX, true)
			if useAVX2 {
				a.YMovdquStoreDisp(RDX, 32, 0)
				a.YMovdquStoreDisp(RDX, 0, 0)
			} else {
				a.MovdquStoreDisp(RDX, 48, 0)
				a.MovdquStoreDisp(RDX, 32, 0)
				a.MovdquStoreDisp(RDX, 16, 0)
				a.MovdquStoreDisp(RDX, 0, 0)
			}
		} else {
			a.AluRI(5, RAX, 64, false)
			a.PatchRel32(a.JccPlaceholder(condNE), innerOff)
		}
	} else {
		a.Align16()
		innerOff := a.Len()
		if useAVX2 {
			a.YMovdquStoreDisp(RDX, 0, 0)
			a.YMovdquStoreDisp(RDX, 32, 0)
		} else {
			a.MovdquStoreDisp(RDX, 0, 0)
			a.MovdquStoreDisp(RDX, 16, 0)
			a.MovdquStoreDisp(RDX, 32, 0)
			a.MovdquStoreDisp(RDX, 48, 0)
		}
		a.AluRI(0, RDX, 64, true)
		if jSmallFill >= 0 {
			a.AluRI(5, RAX, 64, false)
			a.AluRI(7, RAX, 64, false)
			a.PatchRel32(a.JccPlaceholder(condAE), innerOff)
			// Overlapping 64B tail covers remaining 0..63 bytes at [end-64..end-1].
			a.Add64(RDX, RAX)
			a.AluRI(5, RDX, 64, true)
			if useAVX2 {
				a.YMovdquStoreDisp(RDX, 0, 0)
				a.YMovdquStoreDisp(RDX, 32, 0)
			} else {
				a.MovdquStoreDisp(RDX, 0, 0)
				a.MovdquStoreDisp(RDX, 16, 0)
				a.MovdquStoreDisp(RDX, 32, 0)
				a.MovdquStoreDisp(RDX, 48, 0)
			}
		} else {
			a.AluRI(5, RAX, 64, false)
			a.PatchRel32(a.JccPlaceholder(condNE), innerOff)
		}
	}
	if useAVX2 {
		a.VZeroUpper()
	}
	if jSmallFill >= 0 {
		jDoneBig := a.JmpPlaceholder()
		a.PatchRel32(jSmallFill, a.Len())
		a.AluRI(7, RAX, 32, false)
		j32to63 := a.JccPlaceholder(condAE)
		if plan.isCountDn && ptrReg == regNone {
			// Countdown fill must write top-down so an iter-0 OOB trap at end-1
			// never observes partial stores at lower addresses.
			// 16..31 bytes: 2 overlapping 16B stores (high first, low second).
			a.AluRI(5, RAX, 16, false)
			a.Add64(RDX, RAX)
			a.MovdquStoreDisp(RDX, 0, 0)
			a.AluRR(0x29, RDX, RAX, true)
			a.MovdquStoreDisp(RDX, 0, 0)
			jDone16 := a.JmpPlaceholder()
			// 32..63 bytes: 4 overlapping 16B stores (highest first, lowest last).
			a.PatchRel32(j32to63, a.Len())
			a.AluRI(5, RAX, 32, false)
			a.Add64(RDX, RAX)
			a.MovdquStoreDisp(RDX, 16, 0)
			a.MovdquStoreDisp(RDX, 0, 0)
			a.AluRR(0x29, RDX, RAX, true)
			a.MovdquStoreDisp(RDX, 16, 0)
			a.MovdquStoreDisp(RDX, 0, 0)
			a.PatchRel32(jDoneBig, a.Len())
			a.PatchRel32(jDone16, a.Len())
		} else {
			// 16..31 bytes: 2 overlapping 16B stores.
			a.MovdquStoreDisp(RDX, 0, 0)
			a.AluRI(5, RAX, 16, false)
			a.Add64(RDX, RAX)
			a.MovdquStoreDisp(RDX, 0, 0)
			jDone16 := a.JmpPlaceholder()
			// 32..63 bytes: 4 overlapping 16B stores.
			a.PatchRel32(j32to63, a.Len())
			a.MovdquStoreDisp(RDX, 0, 0)
			a.MovdquStoreDisp(RDX, 16, 0)
			a.AluRI(5, RAX, 32, false)
			a.Add64(RDX, RAX)
			a.MovdquStoreDisp(RDX, 0, 0)
			a.MovdquStoreDisp(RDX, 16, 0)
			a.PatchRel32(jDoneBig, a.Len())
			a.PatchRel32(jDone16, a.Len())
		}
	}
	if canSkipTail {
		if limIsConst {
			if limConst == 0 {
				a.TestSelf(Reg(idxReg), false)
			} else {
				a.AluRI(7, Reg(idxReg), int32(limConst), false)
			}
		} else if limSpillOff >= 0 {
			a.AluRM(0x3B, Reg(idxReg), RSP, limSpillOff, false)
		} else {
			a.Cmp32(Reg(idxReg), limReg)
		}
		e.emitSkipScalarTailExit(hdrID, exitBlk)
	}

	scalarOff := a.Len()
	for i := 0; i < nBail; i++ {
		a.PatchRel32(bailPatches[i], scalarOff)
	}
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	return scalarOff
}
