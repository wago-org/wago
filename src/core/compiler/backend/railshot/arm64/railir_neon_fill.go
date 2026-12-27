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

// neonConstFillPlan describes a recognized 1-block bottom-tested or 2-block
// top-tested contiguous memory fill loop (memset / array fill) eligible for
// a 64B/iter NEON StpQ pre-loop.
type neonConstFillPlan struct {
	bodyID      uint16
	twoBlock    bool
	idxPhiID    uint16
	idxNextID   uint16
	ptrPhiID    uint16 // optional 2nd Phi for 2-phi countdown memset (ptr += ptrStep, cnt -= 1)
	ptrNextID   uint16
	step        int64  // +1, +elemSz, or -1 (countdown)
	ptrStep     int64  // +1/+2/+4/+8 when ptrPhiID != railIRNoVal
	cmpOp       irOp   // normalized continue condition: irI32LtU, irI32LtS, irI32Ne
	limNode     uint16 // loop-invariant limit node, or railIRNoVal for countdown != 0
	isCountDn   bool
	usesNextIdx bool // true when store address uses idxNext (e.g. countdown cnt = cnt-1; store(base + cnt))
	elemSz      int64
	iterBytes   int64 // bytes filled per scalar iteration (elemSz for 1-store, nStores*elemSz for multi-store)
	storeFlags  uint8
	hostBase    uint16 // optional loop-invariant irHostBase node (when storeFlags has irMemConstBaseFlag)
	baseNode    uint16 // optional loop-invariant base GP node (railIRNoVal if none)
	baseConst   uint32 // 32-bit wrapping constant bias from add/sub arithmetic
	memOff      uint32 // non-wrapping Wasm memarg.offset (added in 64-bit)
	valNode     uint16 // constant or loop-invariant value node
}

// matchConstFillAddr parses addrNode as:
//
//	[baseNode +] (targetID << log2(scale)) + baseConst
//
// where targetID is the stepping index (phi or phiNext) and scale*abs(step) == elemSz.
// Supports irI32Add and irI32Sub with loop-invariant base/const in either order.
func (f *irFunc) matchConstFillAddr(addrNode, targetID, hdrID, bodyID uint16, elemSz, absStep int64, storeOff uint32) (baseNode uint16, baseConst uint32, ok bool) {
	wantScale := elemSz / absStep
	if wantScale*absStep != elemSz || (wantScale != 1 && wantScale != 2 && wantScale != 4 && wantScale != 8) {
		return railIRNoVal, 0, false
	}
	wantShift := uint64(0)
	switch wantScale {
	case 2:
		wantShift = 1
	case 4:
		wantShift = 2
	case 8:
		wantShift = 3
	}

	inLoop := func(bid uint16) bool {
		return bid == hdrID || bid == bodyID
	}
	isInv := func(nid uint16) bool {
		if nid == railIRNoVal || int(nid) >= len(f.nodes) {
			return false
		}
		nd := &f.nodes[nid]
		if nd.dead {
			return false
		}
		if nd.op.isConst() {
			return true
		}
		return !inLoop(nd.block)
	}
	matchScaledIdx := func(nid uint16) bool {
		if wantScale == 1 {
			return nid == targetID
		}
		if nid == railIRNoVal || int(nid) >= len(f.nodes) {
			return false
		}
		nd := &f.nodes[nid]
		if nd.dead {
			return false
		}
		if nd.op == irI32Shl && nd.arg0 == targetID && nd.arg1 != railIRNoVal {
			rn := &f.nodes[nd.arg1]
			return rn.op == irConstI32 && (uint32(rn.imm64)&31) == uint32(wantShift)
		}
		if nd.op == irI32Mul {
			if nd.arg0 == targetID && f.nodes[nd.arg1].op == irConstI32 && uint32(f.nodes[nd.arg1].imm64) == uint32(wantScale) {
				return true
			}
			if nd.arg1 == targetID && f.nodes[nd.arg0].op == irConstI32 && uint32(f.nodes[nd.arg0].imm64) == uint32(wantScale) {
				return true
			}
		}
		return false
	}

	baseNode = railIRNoVal
	baseConst = storeOff
	cur := addrNode
	for depth := 0; depth < 3; depth++ {
		if matchScaledIdx(cur) {
			return baseNode, baseConst, true
		}
		if cur == railIRNoVal || int(cur) >= len(f.nodes) {
			return railIRNoVal, 0, false
		}
		nd := &f.nodes[cur]
		if nd.dead {
			return railIRNoVal, 0, false
		}
		switch nd.op {
		case irI32Add:
			a, b := nd.arg0, nd.arg1
			if isInv(b) {
				if f.nodes[b].op == irConstI32 {
					baseConst += uint32(f.nodes[b].imm64)
				} else if baseNode == railIRNoVal {
					baseNode = b
				} else {
					return railIRNoVal, 0, false
				}
				cur = a
				continue
			}
			if isInv(a) {
				if f.nodes[a].op == irConstI32 {
					baseConst += uint32(f.nodes[a].imm64)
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
			// Support `expr - const` (equivalent to `expr + (-const)` in 32-bit Wasm).
			if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
				baseConst -= uint32(f.nodes[nd.arg1].imm64)
				cur = nd.arg0
				continue
			}
			return railIRNoVal, 0, false
		default:
			return railIRNoVal, 0, false
		}
	}
	if matchScaledIdx(cur) {
		return baseNode, baseConst, true
	}
	return railIRNoVal, 0, false
}

// matchNeonConstFillLoop recognizes a 1-block bottom-tested or 2-block
// top-tested single-Phi contiguous fill loop at hdrID.
func (f *irFunc) matchNeonConstFillLoop(hdrID uint16) (neonConstFillPlan, bool) {
	var plan neonConstFillPlan
	hdr := &f.blocks[hdrID]
	if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 || hdr.termCond == railIRNoVal {
		return plan, false
	}

	var bodyID uint16
	var twoBlock bool
	var backPred uint16
	var backTrue, backFalse bool

	if (hdr.succ0 == hdrID) != (hdr.succ1 == hdrID) {
		// 1-block bottom-tested self-loop.
		bodyID = hdrID
		twoBlock = false
		backPred = hdrID
		backTrue = hdr.succ0 == hdrID
		backFalse = hdr.succ1 == hdrID
	} else {
		// 2-block top-tested loop: hdr -> body (or exit), body -> hdr.
		cand := railIRNoBlock
		if hdr.succ0 != railIRNoBlock && hdr.succ0 != hdrID {
			b0 := &f.blocks[hdr.succ0]
			if b0.term == irTermJump && b0.succ0 == hdrID && len(b0.preds) == 1 && b0.preds[0] == hdrID && len(b0.phis) == 0 {
				cand = hdr.succ0
				backTrue = true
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
		// Header must have no side-effecting nodes (only pure cond/const).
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
	if len(body.nodes) == 0 || len(body.nodes) > 128 {
		return plan, false
	}

	// Require 1 stepping mtI32 Phi, or 2 stepping mtI32 Phis (countdown -1 + forward pointer +1/+2/+4/+8).
	type stepPhiInfo struct {
		phiID  uint16
		nextID uint16
		step   int64
	}
	var stepPhis [2]stepPhiInfo
	nStepPhis := 0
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
			continue // invariant phi
		}
		if nStepPhis >= 2 || pnd.typ != mtI32 || bv == railIRNoVal || int(bv) >= len(f.nodes) {
			return plan, false
		}
		nextNd := &f.nodes[bv]
		if nextNd.dead || nextNd.block != bodyID {
			return plan, false
		}
		st := int64(0)
		switch nextNd.op {
		case irI32Add:
			if nextNd.arg0 == pnid && f.nodes[nextNd.arg1].op == irConstI32 {
				st = int64(int32(f.nodes[nextNd.arg1].imm64))
			} else if nextNd.arg1 == pnid && f.nodes[nextNd.arg0].op == irConstI32 {
				st = int64(int32(f.nodes[nextNd.arg0].imm64))
			}
		case irI32Sub:
			if nextNd.arg0 == pnid && f.nodes[nextNd.arg1].op == irConstI32 {
				st = -int64(int32(f.nodes[nextNd.arg1].imm64))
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
			// Pick whichever Phi is referenced by hdr.termCond as the loop counter (idxPhi)
			// and the other as the store pointer (ptrPhi).
			condNd := &f.nodes[hdr.termCond]
			usesPhi := func(sp stepPhiInfo) bool {
				tv := sp.nextID
				if twoBlock {
					tv = sp.phiID
				}
				return hdr.termCond == tv || condNd.arg0 == tv || condNd.arg1 == tv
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
	for _, nid := range body.nodes {
		nd := &f.nodes[nid]
		if nd.dead || nd.op.isConst() || nd.op == irNop {
			continue
		}
		switch nd.op {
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
	st := &f.nodes[storeIDs[0]]
	stFlags := st.sub & irMemFlagMask
	stSub := st.sub &^ irMemFlagMask
	isConstBase := stFlags == irMemConstBaseFlag || stFlags == (irMemConstBaseFlag|irMemScaledIdxFlag)
	isPlainScaled := stFlags == irMemScaledIdxFlag
	if (stFlags != 0 && !isConstBase && !isPlainScaled) || st.arg1 == railIRNoVal {
		return plan, false
	}
	elemSz := int64(irMemSizeBytes(stSub))
	if elemSz != 1 && elemSz != 2 && elemSz != 4 && elemSz != 8 {
		return plan, false
	}

	// Fill value must be constant or loop-invariant.
	valNd := &f.nodes[st.arg1]
	if valNd.dead || (!valNd.op.isConst() && (valNd.block == hdrID || valNd.block == bodyID)) {
		return plan, false
	}

	// Match loop continue condition.
	// For 1-block bottom-tested: condition tests idxNext.
	// For 2-block top-tested: condition tests idxPhi.
	condTestVal := idxNextID
	if twoBlock {
		condTestVal = idxPhiID
	}
	condNd := &f.nodes[hdr.termCond]
	if condNd.dead {
		return plan, false
	}

	var cmpOp irOp
	var limNode uint16 = railIRNoVal
	var isCountDn bool

	if step == -1 {
		// Countdown: continue while condTestVal != 0 (or >u 0 / >s 0).
		if backTrue && hdr.termCond == condTestVal {
			cmpOp, isCountDn = irI32Ne, true
		} else if backFalse && condNd.op == irI32Eqz && condNd.arg0 == condTestVal {
			cmpOp, isCountDn = irI32Ne, true
		} else {
			op := condNd.op
			if backFalse {
				op = invertIntCmpOp(op)
			}
			var other uint16 = railIRNoVal
			if condNd.arg0 == condTestVal {
				other = condNd.arg1
			} else if condNd.arg1 == condTestVal {
				other = condNd.arg0
				op = swapIntCmpOp(op)
			}
			if other != railIRNoVal && f.nodes[other].op == irConstI32 && uint32(f.nodes[other].imm64) == 0 && (op == irI32Ne || op == irI32GtU) {
				cmpOp, isCountDn = irI32Ne, true
			}
		}
		if !isCountDn {
			return plan, false
		}
	} else {
		// Also handle `br_if(idxNext)` when idx counts up to 0 (e.g. idx = -2048; idx += 64; br_if(idx)).
		if backTrue && hdr.termCond == condTestVal {
			cmpOp = irI32Ne
			limNode = railIRNoVal
		} else if backFalse && condNd.op == irI32Eqz && condNd.arg0 == condTestVal {
			cmpOp = irI32Ne
			limNode = railIRNoVal
		} else {
			op := condNd.op
			if backFalse {
				op = invertIntCmpOp(op)
			}
			var other uint16 = railIRNoVal
			if condNd.arg0 == condTestVal {
				other = condNd.arg1
			} else if condNd.arg1 == condTestVal {
				other = condNd.arg0
				op = swapIntCmpOp(op)
			} else {
				return plan, false
			}
			if other == railIRNoVal || int(other) >= len(f.nodes) {
				return plan, false
			}
			on := &f.nodes[other]
			if on.dead || (!on.op.isConst() && (on.block == hdrID || on.block == bodyID)) {
				return plan, false
			}
			if op != irI32LtU && op != irI32LtS && op != irI32Ne {
				return plan, false
			}
			cmpOp = op
			limNode = other
		}
	}

	// Match store address against ptrPhi (for 2-phi countdown), idxPhi (for count-up), or idxNext (for 1-phi countdown).
	absStep := step
	if absStep < 0 {
		absStep = -absStep
	}
	targetID := idxPhiID
	usesNextIdx := false
	if ptrPhiID != railIRNoVal {
		targetID = ptrPhiID
		absStep = ptrStep
	} else if isCountDn {
		targetID = idxNextID
		usesNextIdx = true
	}
	iterBytes := int64(nStores) * elemSz
	var baseNode uint16 = railIRNoVal
	var hostBase uint16 = railIRNoVal
	var baseConst uint32
	var memOff uint32
	if nStores == 1 {
		if isConstBase {
			// st.arg0 is index, st.arg2 is loop-invariant irHostBase.
			if st.arg0 != targetID || st.arg2 == railIRNoVal || int(st.arg2) >= len(f.nodes) {
				return plan, false
			}
			hb := &f.nodes[st.arg2]
			if hb.dead || hb.block == hdrID || hb.block == bodyID {
				return plan, false
			}
			scaled := (stFlags & irMemScaledIdxFlag) != 0
			if scaled {
				if absStep != 1 {
					return plan, false
				}
			} else {
				if absStep != elemSz {
					return plan, false
				}
			}
			hostBase = st.arg2
			// With irMemConstBaseFlag, arm64 irStore always addresses [arg2 + arg0<<scale]
			// and ignores st.imm32; arg2 (irHostConstBase, irHostBase, or irReloadGap thereof)
			// already includes any constant/base offset.
			baseConst = 0
		} else if isPlainScaled {
			if absStep != 1 {
				return plan, false
			}
			if st.arg0 == targetID {
				memOff = st.imm32
			} else if isCountDn && ptrPhiID == railIRNoVal && st.arg0 == idxPhiID {
				baseConst = uint32(elemSz)
				memOff = st.imm32
			} else {
				return plan, false
			}
		} else {
			var okAddr bool
			memOff = st.imm32
			baseNode, baseConst, okAddr = f.matchConstFillAddr(st.arg0, targetID, hdrID, bodyID, elemSz, absStep, 0)
			if !okAddr && isCountDn && ptrPhiID == railIRNoVal {
				baseNode, baseConst, okAddr = f.matchConstFillAddr(st.arg0, idxPhiID, hdrID, bodyID, elemSz, absStep, 0)
				if okAddr {
					baseConst += uint32(elemSz)
				}
			}
			if !okAddr {
				return plan, false
			}
		}
	} else {
		// Multi-store contiguous fill loop (e.g. 2x/4x/8x/16x store(ptr + off, val); ptr += 8/16/32).
		if isCountDn || twoBlock {
			return plan, false
		}
		if ptrPhiID != railIRNoVal {
			if ptrStep != iterBytes {
				return plan, false
			}
			idxAbsStep := step
			if idxAbsStep < 0 {
				idxAbsStep = -idxAbsStep
			}
			if idxAbsStep != 1 && idxAbsStep != iterBytes {
				return plan, false
			}
		} else if absStep != iterBytes {
			return plan, false
		}
		var minAdd, minMem uint32
		sameAdd, sameMem := true, true
		var addOffs [32]uint32
		var memOffs [32]uint32
		for i := 0; i < nStores; i++ {
			si := &f.nodes[storeIDs[i]]
			siFlags := si.sub & irMemFlagMask
			if int64(irMemSizeBytes(si.sub&^irMemFlagMask)) != elemSz {
				return plan, false
			}
			if si.arg1 != st.arg1 {
				vn := &f.nodes[si.arg1]
				if !valNd.op.isConst() || !vn.op.isConst() || vn.imm64 != valNd.imm64 {
					return plan, false
				}
			}
			var bn uint16 = railIRNoVal
			var bc, mo uint32
			var okA bool
			if siFlags == 0 {
				mo = si.imm32
				bn, bc, okA = f.matchConstFillAddr(si.arg0, targetID, hdrID, bodyID, elemSz, elemSz, 0)
			} else if siFlags == irMemConstBaseFlag && si.arg2 != railIRNoVal && int(si.arg2) < len(f.nodes) && f.nodes[si.arg2].op == irHostConstBase {
				mo = f.nodes[si.arg2].imm32
				bn, bc, okA = f.matchConstFillAddr(si.arg0, targetID, hdrID, bodyID, elemSz, elemSz, 0)
			}
			if !okA {
				return plan, false
			}
			if i == 0 {
				baseNode = bn
				minAdd, minMem = bc, mo
			} else {
				if bn != baseNode {
					return plan, false
				}
				if bc != addOffs[0] {
					sameAdd = false
				}
				if mo != memOffs[0] {
					sameMem = false
				}
				if bc < minAdd {
					minAdd = bc
				}
				if mo < minMem {
					minMem = mo
				}
			}
			addOffs[i] = bc
			memOffs[i] = mo
		}
		if !sameAdd && !sameMem {
			return plan, false
		}
		seen := uint64(0)
		for i := 0; i < nStores; i++ {
			d := (addOffs[i] - minAdd) + (memOffs[i] - minMem)
			if d%uint32(elemSz) != 0 {
				return plan, false
			}
			slot := d / uint32(elemSz)
			if slot >= uint32(nStores) {
				return plan, false
			}
			seen |= uint64(1) << slot
		}
		if seen != (uint64(1)<<uint(nStores))-1 {
			return plan, false
		}
		baseConst = minAdd
		memOff = minMem
	}

	// Reject tiny constant-trip loops (< 64/elemSz trips) so scalar full-unrolling
	// handles them without paying NEON pre-loop setup + immediate bail overhead.
	if limNode != railIRNoVal && int(limNode) < len(f.nodes) && f.nodes[limNode].op == irConstI32 {
		p := &f.phis[f.nodes[idxPhiID].arg0]
		var initVal uint16 = railIRNoVal
		for k := uint16(0); k < p.inCount; k++ {
			inp := f.phiInputs[p.inStart+uint32(k)]
			if inp.pred != bodyID {
				initVal = inp.val
				break
			}
		}
		if initVal != railIRNoVal && int(initVal) < len(f.nodes) && f.nodes[initVal].op == irConstI32 {
			c0s := int64(int32(f.nodes[initVal].imm64))
			c1s := int64(int32(f.nodes[limNode].imm64))
			c0u := uint64(uint32(f.nodes[initVal].imm64))
			c1u := uint64(uint32(f.nodes[limNode].imm64))
			minTrips := int64(64) / iterBytes
			if elemSz == 1 && (step == 1 || step == -1) {
				minTrips = 16
			}
			if minTrips < 1 {
				minTrips = 1
			}
			var trips int64 = -1
			if !isCountDn && step > 0 {
				switch cmpOp {
				case irI32LtS:
					if c1s > c0s {
						trips = (c1s - c0s + step - 1) / step
					} else {
						trips = 0
					}
				case irI32LeS:
					if c1s >= c0s {
						trips = (c1s + 1 - c0s + step - 1) / step
					} else {
						trips = 0
					}
				case irI32LtU:
					if c1u > c0u {
						trips = int64((c1u - c0u + uint64(step) - 1) / uint64(step))
					} else {
						trips = 0
					}
				case irI32Ne:
					if c1s > c0s && (c1s-c0s)%step == 0 {
						trips = (c1s - c0s) / step
					}
				}
			} else if isCountDn && step < 0 {
				st := -step
				if (cmpOp == irI32GtS || cmpOp == irI32Ne) && c0s > c1s {
					trips = (c0s - c1s + st - 1) / st
				}
			}
			if trips >= 0 && trips < minTrips {
				return plan, false
			}
		}
	}

	plan = neonConstFillPlan{
		bodyID:      bodyID,
		twoBlock:    twoBlock,
		idxPhiID:    idxPhiID,
		idxNextID:   idxNextID,
		ptrPhiID:    ptrPhiID,
		ptrNextID:   ptrNextID,
		step:        step,
		ptrStep:     ptrStep,
		cmpOp:       cmpOp,
		limNode:     limNode,
		isCountDn:   isCountDn,
		usesNextIdx: usesNextIdx,
		elemSz:      elemSz,
		iterBytes:   iterBytes,
		storeFlags:  stFlags,
		hostBase:    hostBase,
		baseNode:    baseNode,
		baseConst:   baseConst,
		memOff:      memOff,
		valNode:     st.arg1,
	}
	return plan, true
}

func (f *irFunc) isNeonConstFillLoop(hdrID uint16) bool {
	_, ok := f.matchNeonConstFillLoop(hdrID)
	return ok
}

// tryEmitNeonConstFillPreLoop emits a 64B/iter NEON StpQ pre-loop for any
// matched 1-block or 2-block contiguous constant/invariant fill loop.
// Uses only reserved scratch registers (X1, X16, X17, V1) and leaves >= 1
// iteration for the scalar loop so all Wasm semantics & traps are 100% exact.
func (e *irEmitter) tryEmitNeonConstFillPreLoop(hdrID uint16) int {
	plan, ok := e.ir.matchNeonConstFillLoop(hdrID)
	if !ok {
		return -1
	}

	idxNd := &e.ir.nodes[plan.idxPhiID]
	idxReg := idxNd.physReg
	if idxReg == regNone || idxReg == X1 || idxReg == X16 || idxReg == X17 {
		return -1
	}

	var ptrReg Reg = regNone
	if plan.ptrPhiID != railIRNoVal {
		pr := e.ir.nodes[plan.ptrPhiID].physReg
		if pr == regNone || pr == idxReg || pr == X1 || pr == X16 || pr == X17 {
			return -1
		}
		ptrReg = pr
	}

	var limReg Reg = regNone
	var limSpillOff int32 = -1
	limIsConst := false
	var limConst uint64
	if !plan.isCountDn {
		if plan.limNode == railIRNoVal {
			limIsConst = true
			limConst = 0
		} else {
			ln := &e.ir.nodes[plan.limNode]
			if ln.op.isConst() {
				limIsConst = true
				limConst = ln.imm64
			} else if ln.physReg == regNone && ln.homeSlot != railIRNoSlot {
				so := e.spillOff(ln.homeSlot)
				if so < 0 || so >= 16384 || so&3 != 0 {
					return -1
				}
				limSpillOff = so
			} else {
				if ln.physReg == regNone || ln.physReg == idxReg || ln.physReg == ptrReg || ln.physReg == X1 || ln.physReg == X16 || ln.physReg == X17 {
					return -1
				}
				limReg = ln.physReg
			}
		}
	}

	var baseReg Reg = regNone
	var baseSpillOff int32 = -1
	if plan.baseNode != railIRNoVal {
		bn := &e.ir.nodes[plan.baseNode]
		if bn.physReg == regNone && bn.homeSlot != railIRNoSlot {
			so := e.spillOff(bn.homeSlot)
			if so < 0 || so >= 16384 || so&3 != 0 {
				return -1
			}
			baseSpillOff = so
		} else {
			if bn.physReg == regNone || bn.physReg == idxReg || bn.physReg == ptrReg || bn.physReg == X1 || bn.physReg == X16 || bn.physReg == X17 {
				return -1
			}
			baseReg = bn.physReg
		}
	}
	var hostBaseReg Reg = regNone
	if plan.hostBase != railIRNoVal {
		hbn := &e.ir.nodes[plan.hostBase]
		if hbn.physReg == regNone || hbn.physReg == idxReg || hbn.physReg == ptrReg || hbn.physReg == X1 || hbn.physReg == X16 || hbn.physReg == X17 {
			return -1
		}
		hostBaseReg = hbn.physReg
	}

	valNd := &e.ir.nodes[plan.valNode]
	valIsConst := valNd.op.isConst()
	if !valIsConst {
		if valNd.physReg == regNone {
			return -1
		}
		if !valNd.typ.isFloat() && (valNd.physReg == idxReg || valNd.physReg == ptrReg || valNd.physReg == X1 || valNd.physReg == X16 || valNd.physReg == X17) {
			return -1
		}
		if valNd.typ.isFloat() && (valNd.physReg == 1 || valNd.physReg == 15 || valNd.physReg == 31) {
			return -1
		}
	}

	a := e.f.a
	startCodeOff := a.Len()
	fail := func() int {
		a.B = a.B[:startCodeOff]
		return -1
	}
	var bailPatches [32]int
	nBail := 0
	addBail := func(br int) {
		bailPatches[nBail] = br
		nBail++
	}

	// Step 1: Compute remaining iterations - 1 in W1 (leaving >= 1 iter for scalar tail).
	// For step > 1 (step == elemSz), W1 holds remaining bytes.
	if plan.isCountDn {
		a.SubsImm32(X1, idxReg, 1)
		addBail(a.Bcond(a64.CondCC)) // idx == 0 -> bail
	} else {
		if limIsConst {
			e.loadImmGP(X17, limConst, false)
			limReg = X17
		} else if limSpillOff >= 0 {
			a.Load32(X17, SP, uint32(limSpillOff))
			limReg = X17
		}
		if plan.cmpOp == irI32LtS {
			// Require non-negative idxReg so unsigned 32-bit address arithmetic matches scalar.
			a.CmpImm32(idxReg, 0)
			addBail(a.Bcond(a64.CondLT))
			a.CmpReg32(idxReg, limReg)
			addBail(a.Bcond(a64.CondGE))
			a.Sub32(X1, limReg, idxReg)
		} else {
			a.Subs32(X1, limReg, idxReg)
			if limIsConst && limConst == 0 && plan.cmpOp == irI32Ne {
				// Wrapping count-up to 0 (e.g. idx = -2048; idx += 64; br_if(idx != 0)):
				// W1 = (0 - idx) mod 2^32 is exact remaining bytes! Bail only if W1 == 0.
				addBail(a.Bcond(a64.CondEQ))
			} else {
				addBail(a.Bcond(a64.CondLS)) // lim <=u idx -> bail
			}
		}
		if plan.step > 1 && plan.cmpOp == irI32Ne {
			if !a.TstImm32(X1, uint32(plan.step-1)) {
				return fail()
			}
			addBail(a.Bcond(a64.CondNE))
		}
		a.SubsImm32(X1, X1, 1)
		addBail(a.Bcond(a64.CondCC))
	}

	// Step 2: Convert W1 to kBytes (multiple of 64, >= 64) for 64B/iter STP Q1, Q1 x2!
	absStep := plan.step
	if absStep < 0 {
		absStep = -absStep
	}
	iterBytes := plan.iterBytes
	if iterBytes == 0 {
		iterBytes = plan.elemSz
	}
	if iterBytes%absStep != 0 {
		return fail()
	}
	scaleShift := uint8(0)
	switch iterBytes / absStep {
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
		return fail()
	}

	if scaleShift == 0 && absStep == 1 {
		a.CmpImm32(X1, 16)
		addBail(a.Bcond(a64.CondCC))
	} else if scaleShift == 0 {
		a.CmpImm32(X1, 64)
		addBail(a.Bcond(a64.CondCC))
		if !a.AndImm32(X1, X1, ^uint32(63)) {
			return fail()
		}
	} else {
		elemsPer64 := uint32(64) >> scaleShift
		ovfMask := ^uint32(0) << (32 - scaleShift)
		a.CmpImm32(X1, elemsPer64)
		addBail(a.Bcond(a64.CondCC))
		if !a.AndImm32(X1, X1, ^(elemsPer64 - 1)) {
			return fail()
		}
		if !a.TstImm32(X1, ovfMask) {
			return fail()
		}
		addBail(a.Bcond(a64.CondNE))
		a.LslImm(X1, X1, scaleShift, true)
	}

	// Step 3: Compute lowest 32-bit Wasm linear address of the kBytes range in W16,
	// checking every 32-bit addition/shift for unsigned overflow (bail to scalar if wrap).
	ptrScaleShift := uint8(0)
	if ptrReg != regNone {
		if plan.ptrStep < iterBytes {
			switch iterBytes / plan.ptrStep {
			case 2:
				ptrScaleShift = 1
			case 4:
				ptrScaleShift = 2
			case 8:
				ptrScaleShift = 3
			}
		}
		if ptrScaleShift == 0 {
			a.MovReg32(X16, ptrReg)
		} else {
			ovfMask := ^uint32(0) << (32 - ptrScaleShift)
			if !a.TstImm32(ptrReg, ovfMask) {
				return fail()
			}
			addBail(a.Bcond(a64.CondNE))
			a.LslImm(X16, ptrReg, ptrScaleShift, true)
		}
	} else if plan.isCountDn {
		if scaleShift == 0 {
			a.Subs32(X16, idxReg, X1)
			addBail(a.Bcond(a64.CondCC))
		} else {
			a.LsrImm32(X17, X1, scaleShift)
			a.Subs32(X16, idxReg, X17)
			addBail(a.Bcond(a64.CondCC))
			ovfMask := ^uint32(0) << (32 - scaleShift)
			if !a.TstImm32(X16, ovfMask) {
				return fail()
			}
			addBail(a.Bcond(a64.CondNE))
			a.LslImm(X16, X16, scaleShift, true)
		}
	} else {
		if scaleShift == 0 {
			a.MovReg32(X16, idxReg)
		} else {
			ovfMask := ^uint32(0) << (32 - scaleShift)
			if !a.TstImm32(idxReg, ovfMask) {
				return fail()
			}
			addBail(a.Bcond(a64.CondNE))
			a.LslImm(X16, idxReg, scaleShift, true)
		}
	}

	if baseReg != regNone {
		a.Adds32(X16, X16, baseReg)
		addBail(a.Bcond(a64.CondCS))
	} else if baseSpillOff >= 0 {
		a.Load32(X17, SP, uint32(baseSpillOff))
		a.Adds32(X16, X16, X17)
		addBail(a.Bcond(a64.CondCS))
	}
	if plan.baseConst != 0 {
		e.loadImmGP(X17, uint64(plan.baseConst), false)
		a.Adds32(X16, X16, X17)
		if !(plan.memOff == 0 && limIsConst && limConst == 0 && plan.cmpOp == irI32Ne && !plan.isCountDn) {
			addBail(a.Bcond(a64.CondCS))
		}
	}
	// Verify 32-bit index does not wrap across X1 bytes, then add non-wrapping
	// memarg.offset in 64-bit and verify exact Wasm memory bounds against bdCurBytes
	// before advancing Phis or writing any bytes (including jSmallFill countdowns!).
	if hostBaseReg != regNone {
		a.Sub64(X17, hostBaseReg, linMemReg)
		a.Add64(X16, X17, X16)
		if plan.memOff != 0 {
			e.loadImmGP(X17, uint64(plan.memOff), false)
			a.Add64(X16, X16, X17)
		}
		e.f.ld64(X17, linMemReg, -int32(bdCurBytes))
		a.Subs64(X17, X17, X1)
		addBail(a.Bcond(a64.CondCC))
		a.CmpReg64(X16, X17)
		addBail(a.Bcond(a64.CondHI))
		a.Add64(X16, linMemReg, X16)
	} else {
		a.Adds32(X17, X16, X1)
		addBail(a.Bcond(a64.CondCS))
		if plan.memOff != 0 {
			e.loadImmGP(X17, uint64(plan.memOff), false)
			a.Add64(X16, X16, X17)
		}
		e.f.ld64(X17, linMemReg, -int32(bdCurBytes))
		a.Subs64(X17, X17, X1)
		addBail(a.Bcond(a64.CondCC))
		a.CmpReg64(X16, X17)
		addBail(a.Bcond(a64.CondHI))
		a.Add64(X16, linMemReg, X16)
	}

	// Step 4: Splat fill value into V1.
	if valIsConst && valNd.imm64 == 0 {
		a.NeonMoviB(1, 0)
	} else if valIsConst {
		e.loadImmGP(X17, valNd.imm64, plan.elemSz == 8)
		switch plan.elemSz {
		case 1:
			a.NeonDupGprB(1, X17)
		case 2:
			a.NeonDupGprH(1, X17)
		case 4:
			a.NeonDupGprS(1, X17)
		default:
			a.NeonDupGprD(1, X17)
		}
	} else if valNd.typ.isFloat() {
		if plan.elemSz == 8 {
			a.NeonDupLaneD(1, valNd.physReg, 0)
		} else {
			a.NeonDupLaneS(1, valNd.physReg, 0)
		}
	} else {
		switch plan.elemSz {
		case 1:
			a.NeonDupGprB(1, valNd.physReg)
		case 2:
			a.NeonDupGprH(1, valNd.physReg)
		case 4:
			a.NeonDupGprS(1, valNd.physReg)
		default:
			a.NeonDupGprD(1, valNd.physReg)
		}
	}

	// Step 5: Advance idxReg (and ptrReg for 2-phi countdown) past kBytes.
	if scaleShift == 0 {
		if plan.isCountDn {
			a.Sub32(idxReg, idxReg, X1)
		} else {
			a.Add32(idxReg, idxReg, X1)
		}
	} else {
		a.LsrImm32(X17, X1, scaleShift)
		if plan.isCountDn {
			a.Sub32(idxReg, idxReg, X17)
		} else {
			a.Add32(idxReg, idxReg, X17)
		}
	}
	if ptrReg != regNone {
		if ptrScaleShift == 0 {
			a.Add32(ptrReg, ptrReg, X1)
		} else {
			a.LsrImm32(X17, X1, ptrScaleShift)
			a.Add32(ptrReg, ptrReg, X17)
		}
	}

	// Step 6: 64B/iter NEON fill loop, plus 16..63B overlapping NEON fast path.
	// For 1-phi countdown, fill top-down so an OOB access traps on the highest 64B chunk first,
	// matching scalar order. For 2-phi countdown (ptr += ptrStep, cnt -= 1), stores walk forward!
	jSmallFill := -1
	if scaleShift == 0 && absStep == 1 {
		a.CmpImm32(X1, 64)
		jSmallFill = a.Bcond(a64.CondCC)
	}
	if plan.isCountDn && ptrReg == regNone {
		if jSmallFill >= 0 {
			if !a.AndImm32(X17, X1, 63) {
				return fail()
			}
		}
		a.AddExtUXTW(X16, X16, X1)
		a.LsrImm32(X1, X1, 6)
		innerOff := a.Len()
		a.SubImm64(X16, X16, 64)
		a.StpQ(1, 1, X16, 32)
		a.StpQ(1, 1, X16, 0)
		a.SubsImm32(X1, X1, 1)
		brIn := a.Bcond(a64.CondNE)
		a.PatchBranch19(brIn, innerOff)
		if jSmallFill >= 0 {
			// Overlapping 64B tail covers remaining 0..63 bytes at [start..start+63].
			a.Sub64(X16, X16, X17)
			a.StpQ(1, 1, X16, 32)
			a.StpQ(1, 1, X16, 0)
		}
	} else {
		if jSmallFill >= 0 {
			if !a.AndImm32(X17, X1, 63) {
				return fail()
			}
		}
		a.LsrImm32(X1, X1, 6)
		innerOff := a.Len()
		a.StpQ(1, 1, X16, 0)
		a.StpQ(1, 1, X16, 32)
		a.AddImm64(X16, X16, 64)
		a.SubsImm32(X1, X1, 1)
		brIn := a.Bcond(a64.CondNE)
		a.PatchBranch19(brIn, innerOff)
		if jSmallFill >= 0 {
			// Overlapping 64B tail covers remaining 0..63 bytes at [end-64..end-1].
			a.AddExtUXTW(X16, X16, X17)
			a.SubImm64(X16, X16, 64)
			a.StpQ(1, 1, X16, 0)
			a.StpQ(1, 1, X16, 32)
		}
	}
	if jSmallFill >= 0 {
		jDoneBig := a.Branch()
		a.PatchBranch19(jSmallFill, a.Len())
		a.CmpImm32(X1, 32)
		j32to63 := a.Bcond(a64.CondCS)
		// 16..31 bytes: 2 overlapping 16B stores.
		a.StrQ(X16, 0, 1)
		a.SubImm32(X1, X1, 16)
		a.AddExtUXTW(X16, X16, X1)
		a.StrQ(X16, 0, 1)
		jDone16 := a.Branch()
		// 32..63 bytes: 2 overlapping 32B StpQ stores.
		a.PatchBranch19(j32to63, a.Len())
		a.StpQ(1, 1, X16, 0)
		a.SubImm32(X1, X1, 32)
		a.AddExtUXTW(X16, X16, X1)
		a.StpQ(1, 1, X16, 0)
		a.PatchBranch26(jDoneBig, a.Len())
		a.PatchBranch26(jDone16, a.Len())
	}

	scalarOff := a.Len()
	for i := 0; i < nBail; i++ {
		a.PatchBranch19(bailPatches[i], scalarOff)
	}
	e.clobberX16()
	e.clobberScratchGP()
	e.clobberScratchFP()
	e.clobberFlags()
	return scalarOff
}
