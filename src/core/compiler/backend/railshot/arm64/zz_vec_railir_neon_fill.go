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
func (zColdNeon) matchConstFillAddr(f *irFunc, addrNode, targetID, hdrID, bodyID uint16, elemSz, absStep int64, storeOff uint32) (baseNode uint16, baseConst uint32, ok bool) {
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
		if nid == railIRNoVal || int(nid) >= len(f.Nodes) {
			return false
		}
		nd := &f.Nodes[nid]
		if nd.Dead {
			return false
		}
		if nd.Op.IsConst() {
			return true
		}
		return !inLoop(nd.Block)
	}
	matchScaledIdx := func(nid uint16) bool {
		if wantScale == 1 {
			return nid == targetID
		}
		if nid == railIRNoVal || int(nid) >= len(f.Nodes) {
			return false
		}
		nd := &f.Nodes[nid]
		if nd.Dead {
			return false
		}
		if nd.Op == irI32Shl && nd.Arg0 == targetID && nd.Arg1 != railIRNoVal {
			rn := &f.Nodes[nd.Arg1]
			return rn.Op == irConstI32 && (uint32(rn.Imm64)&31) == uint32(wantShift)
		}
		if nd.Op == irI32Mul {
			if nd.Arg0 == targetID && f.Nodes[nd.Arg1].Op == irConstI32 && uint32(f.Nodes[nd.Arg1].Imm64) == uint32(wantScale) {
				return true
			}
			if nd.Arg1 == targetID && f.Nodes[nd.Arg0].Op == irConstI32 && uint32(f.Nodes[nd.Arg0].Imm64) == uint32(wantScale) {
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
			// Support `expr - const` (equivalent to `expr + (-const)` in 32-bit Wasm).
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
	if matchScaledIdx(cur) {
		return baseNode, baseConst, true
	}
	return railIRNoVal, 0, false
}

// matchNeonConstFillLoop recognizes a 1-block bottom-tested or 2-block
// top-tested single-Phi contiguous fill loop at hdrID.
func (zColdNeon) matchNeonConstFillLoop(f *irFunc, hdrID uint16) (neonConstFillPlan, bool) {
	var plan neonConstFillPlan
	hdr := &f.Blocks[hdrID]
	if !hdr.IsLoopHdr || hdr.Term != irTermBranch || len(hdr.Preds) != 2 || hdr.TermCond == railIRNoVal {
		return plan, false
	}

	var bodyID uint16
	var twoBlock bool
	var backPred uint16
	var backTrue, backFalse bool

	if (hdr.Succ0 == hdrID) != (hdr.Succ1 == hdrID) {
		// 1-block bottom-tested self-loop.
		bodyID = hdrID
		twoBlock = false
		backPred = hdrID
		backTrue = hdr.Succ0 == hdrID
		backFalse = hdr.Succ1 == hdrID
	} else {
		// 2-block top-tested loop: hdr -> body (or exit), body -> hdr.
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
		// Header must have no side-effecting nodes (only pure cond/const).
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

	// Require 1 stepping mtI32 Phi, or 2 stepping mtI32 Phis (countdown -1 + forward pointer +1/+2/+4/+8).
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
			continue // invariant phi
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
		if st != 1 && st != 2 && st != 4 && st != 8 && st != 16 && st != 32 && st != 64 && st != 128 &&
			st != -1 && st != -2 && st != -4 && st != -8 && st != -16 {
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
		// 2 Phis: either one countdown (-1/-2/-4/-8/-16) + one forward pointer (+1..+128),
		// or two forward Phis (e.g. LSR'd ptr += elemSz alongside counter i += 1).
		isFwdPtrStep := func(s int64) bool {
			return s == 1 || s == 2 || s == 4 || s == 8 || s == 16 || s == 32 || s == 64 || s == 128
		}
		if stepPhis[0].step < 0 && isFwdPtrStep(stepPhis[1].step) {
			idxPhiID, idxNextID, step = stepPhis[0].phiID, stepPhis[0].nextID, stepPhis[0].step
			ptrPhiID, ptrNextID, ptrStep = stepPhis[1].phiID, stepPhis[1].nextID, stepPhis[1].step
		} else if stepPhis[1].step < 0 && isFwdPtrStep(stepPhis[0].step) {
			idxPhiID, idxNextID, step = stepPhis[1].phiID, stepPhis[1].nextID, stepPhis[1].step
			ptrPhiID, ptrNextID, ptrStep = stepPhis[0].phiID, stepPhis[0].nextID, stepPhis[0].step
		} else if stepPhis[0].step > 0 && stepPhis[1].step > 0 {
			// Pick whichever Phi is referenced by hdr.termCond as the loop counter (idxPhi)
			// and the other as the store pointer (ptrPhi).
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
	st := &f.Nodes[storeIDs[0]]
	stFlags := st.Sub & irMemFlagMask
	stSub := st.Sub &^ irMemFlagMask
	isConstBase := stFlags == irMemConstBaseFlag || stFlags == (irMemConstBaseFlag|irMemScaledIdxFlag)
	isPlainScaled := stFlags == irMemScaledIdxFlag
	if (stFlags != 0 && !isConstBase && !isPlainScaled) || st.Arg1 == railIRNoVal {
		return plan, false
	}
	elemSz := int64(irMemSizeBytes(stSub))
	if elemSz != 1 && elemSz != 2 && elemSz != 4 && elemSz != 8 {
		return plan, false
	}

	// Fill value must be constant or loop-invariant.
	valNd := &f.Nodes[st.Arg1]
	if valNd.Dead || (!valNd.Op.IsConst() && (valNd.Block == hdrID || valNd.Block == bodyID)) {
		return plan, false
	}

	// Match loop continue condition.
	// For 1-block bottom-tested: condition tests idxNext.
	// For 2-block top-tested: condition tests idxPhi.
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

	if step < 0 {
		// Countdown: continue while condTestVal != 0 (or >u 0 / >s 0).
		if step != -1 && ptrPhiID == railIRNoVal {
			return plan, false
		}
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
		// Also handle `br_if(idxNext)` when idx counts up to 0 (e.g. idx = -2048; idx += 64; br_if(idx)).
		if backTrue && hdr.TermCond == condTestVal {
			cmpOp = irI32Ne
			limNode = railIRNoVal
		} else if backFalse && condNd.Op == irI32Eqz && condNd.Arg0 == condTestVal {
			cmpOp = irI32Ne
			limNode = railIRNoVal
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
			if st.Arg0 != targetID || st.Arg2 == railIRNoVal || int(st.Arg2) >= len(f.Nodes) {
				return plan, false
			}
			hb := &f.Nodes[st.Arg2]
			if hb.Dead || hb.Block == hdrID || hb.Block == bodyID {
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
			hostBase = st.Arg2
			// With irMemConstBaseFlag, arm64 irStore always addresses [arg2 + arg0<<scale]
			// and ignores st.imm32; arg2 (irHostConstBase, irHostBase, or irReloadGap thereof)
			// already includes any constant/base offset.
			baseConst = 0
		} else if isPlainScaled {
			if absStep != 1 {
				return plan, false
			}
			if st.Arg0 == targetID {
				memOff = st.Imm32
			} else if isCountDn && ptrPhiID == railIRNoVal && st.Arg0 == idxPhiID {
				baseConst = uint32(elemSz)
				memOff = st.Imm32
			} else {
				return plan, false
			}
		} else {
			var okAddr bool
			memOff = st.Imm32
			baseNode, baseConst, okAddr = (zColdNeon{}).matchConstFillAddr(f, st.Arg0, targetID, hdrID, bodyID, elemSz, absStep, 0)
			if !okAddr && isCountDn && ptrPhiID == railIRNoVal {
				baseNode, baseConst, okAddr = (zColdNeon{}).matchConstFillAddr(f, st.Arg0, idxPhiID, hdrID, bodyID, elemSz, absStep, 0)
				if okAddr {
					baseConst += uint32(elemSz)
				}
			}
			if !okAddr {
				return plan, false
			}
		}
	} else {
		// Multi-store contiguous fill loop (e.g. 2x/4x/8x/16x store(ptr + off, val); ptr += 8/16/32/64/128).
		if twoBlock || (isCountDn && ptrPhiID == railIRNoVal) {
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
			if idxAbsStep != 1 && idxAbsStep != int64(nStores) && idxAbsStep != iterBytes {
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
			si := &f.Nodes[storeIDs[i]]
			siFlags := si.Sub & irMemFlagMask
			if int64(irMemSizeBytes(si.Sub&^irMemFlagMask)) != elemSz {
				return plan, false
			}
			if si.Arg1 != st.Arg1 {
				vn := &f.Nodes[si.Arg1]
				if !valNd.Op.IsConst() || !vn.Op.IsConst() || vn.Imm64 != valNd.Imm64 {
					return plan, false
				}
			}
			var bn uint16 = railIRNoVal
			var bc, mo uint32
			var okA bool
			if siFlags == 0 {
				mo = si.Imm32
				bn, bc, okA = (zColdNeon{}).matchConstFillAddr(f, si.Arg0, targetID, hdrID, bodyID, elemSz, elemSz, 0)
			} else if siFlags == irMemConstBaseFlag && si.Arg2 != railIRNoVal && int(si.Arg2) < len(f.Nodes) && f.Nodes[si.Arg2].Op == irHostConstBase {
				mo = f.Nodes[si.Arg2].Imm32
				bn, bc, okA = (zColdNeon{}).matchConstFillAddr(f, si.Arg0, targetID, hdrID, bodyID, elemSz, elemSz, 0)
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
	if limNode != railIRNoVal && int(limNode) < len(f.Nodes) && f.Nodes[limNode].Op == irConstI32 {
		p := &f.Phis[f.Nodes[idxPhiID].Arg0]
		var initVal uint16 = railIRNoVal
		for k := uint16(0); k < p.InCount; k++ {
			inp := f.PhiInputs[p.InStart+uint32(k)]
			if inp.Pred != bodyID {
				initVal = inp.Val
				break
			}
		}
		if initVal != railIRNoVal && int(initVal) < len(f.Nodes) && f.Nodes[initVal].Op == irConstI32 {
			c0s := int64(int32(f.Nodes[initVal].Imm64))
			c1s := int64(int32(f.Nodes[limNode].Imm64))
			c0u := uint64(uint32(f.Nodes[initVal].Imm64))
			c1u := uint64(uint32(f.Nodes[limNode].Imm64))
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
		valNode:     st.Arg1,
	}
	return plan, true
}

func (zColdNeon) isNeonConstFillLoop(f *irFunc, hdrID uint16) bool {
	_, ok := (zColdNeon{}).matchNeonConstFillLoop(f, hdrID)
	return ok
}

// tryEmitNeonConstFillPreLoop emits a 64B/iter NEON StpQ pre-loop for any
// matched 1-block or 2-block contiguous constant/invariant fill loop.
// Uses only reserved scratch registers (X1, X16, X17, V1) and leaves >= 1
// iteration for the scalar loop so all Wasm semantics & traps are 100% exact.
func (e *zColdVecEmit) tryEmitNeonConstFillPreLoop(hdrID uint16) int {
	plan, ok := (zColdNeon{}).matchNeonConstFillLoop(e.ir, hdrID)
	if !ok {
		return -1
	}

	idxNd := &e.ir.Nodes[plan.idxPhiID]
	idxReg := idxNd.PhysReg
	if Reg(idxReg) == regNone || Reg(idxReg) == X1 || Reg(idxReg) == X16 || Reg(idxReg) == X17 {
		return -1
	}

	var ptrReg Reg = regNone
	if plan.ptrPhiID != railIRNoVal {
		pr := e.ir.Nodes[plan.ptrPhiID].PhysReg
		if Reg(pr) == regNone || pr == idxReg || Reg(pr) == X1 || Reg(pr) == X16 || Reg(pr) == X17 {
			return -1
		}
		ptrReg = Reg(pr)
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
			ln := &e.ir.Nodes[plan.limNode]
			if ln.Op.IsConst() {
				limIsConst = true
				limConst = ln.Imm64
			} else if ln.PhysReg == t2.RegNone && ln.HomeSlot != railIRNoSlot {
				so := e.spillOff(ln.HomeSlot)
				if so < 0 || so >= 16384 || so&3 != 0 {
					return -1
				}
				limSpillOff = so
			} else {
				if ln.PhysReg == t2.RegNone || ln.PhysReg == idxReg || Reg(ln.PhysReg) == ptrReg || Reg(ln.PhysReg) == X1 || Reg(ln.PhysReg) == X16 || Reg(ln.PhysReg) == X17 {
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
			so := e.spillOff(bn.HomeSlot)
			if so < 0 || so >= 16384 || so&3 != 0 {
				return -1
			}
			baseSpillOff = so
		} else {
			if bn.PhysReg == t2.RegNone || bn.PhysReg == idxReg || Reg(bn.PhysReg) == ptrReg || Reg(bn.PhysReg) == X1 || Reg(bn.PhysReg) == X16 || Reg(bn.PhysReg) == X17 {
				return -1
			}
			baseReg = Reg(bn.PhysReg)
		}
	}
	var hostBaseReg Reg = regNone
	if plan.hostBase != railIRNoVal {
		hbn := &e.ir.Nodes[plan.hostBase]
		if hbn.PhysReg == t2.RegNone || hbn.PhysReg == idxReg || Reg(hbn.PhysReg) == ptrReg || Reg(hbn.PhysReg) == X1 || Reg(hbn.PhysReg) == X16 || Reg(hbn.PhysReg) == X17 {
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
		if !valNd.Typ.IsFloat() && (valNd.PhysReg == idxReg || Reg(valNd.PhysReg) == ptrReg || Reg(valNd.PhysReg) == X1 || Reg(valNd.PhysReg) == X16 || Reg(valNd.PhysReg) == X17) {
			return -1
		}
		if valNd.Typ.IsFloat() && (valNd.PhysReg == 1 || valNd.PhysReg == 15 || valNd.PhysReg == 31) {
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
		absDn := uint32(-plan.step)
		if absDn > 1 {
			if !a.TstImm32(Reg(idxReg), absDn-1) {
				return fail()
			}
			addBail(a.Bcond(a64.CondNE))
		}
		a.SubsImm32(X1, Reg(idxReg), absDn)
		addBail(a.Bcond(a64.CondCC)) // idx < absDn -> bail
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
			a.CmpImm32(Reg(idxReg), 0)
			addBail(a.Bcond(a64.CondLT))
			a.CmpReg32(Reg(idxReg), limReg)
			addBail(a.Bcond(a64.CondGE))
			a.Sub32(X1, limReg, Reg(idxReg))
		} else {
			a.Subs32(X1, limReg, Reg(idxReg))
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
		chunkBytes := uint32(64)
		if uint32(absStep) > chunkBytes {
			chunkBytes = uint32(absStep)
		}
		a.CmpImm32(X1, chunkBytes)
		addBail(a.Bcond(a64.CondCC))
		if !a.AndImm32(X1, X1, ^(chunkBytes - 1)) {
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
			a.Subs32(X16, Reg(idxReg), X1)
			addBail(a.Bcond(a64.CondCC))
		} else {
			a.LsrImm32(X17, X1, scaleShift)
			a.Subs32(X16, Reg(idxReg), X17)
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
			a.MovReg32(X16, Reg(idxReg))
		} else {
			ovfMask := ^uint32(0) << (32 - scaleShift)
			if !a.TstImm32(Reg(idxReg), ovfMask) {
				return fail()
			}
			addBail(a.Bcond(a64.CondNE))
			a.LslImm(X16, Reg(idxReg), scaleShift, true)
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
	if valIsConst && valNd.Imm64 == 0 {
		a.NeonMoviB(1, 0)
	} else if valIsConst {
		e.loadImmGP(X17, valNd.Imm64, plan.elemSz == 8)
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
	} else if valNd.Typ.IsFloat() {
		if plan.elemSz == 8 {
			a.NeonDupLaneD(1, Reg(valNd.PhysReg), 0)
		} else {
			a.NeonDupLaneS(1, Reg(valNd.PhysReg), 0)
		}
	} else {
		switch plan.elemSz {
		case 1:
			a.NeonDupGprB(1, Reg(valNd.PhysReg))
		case 2:
			a.NeonDupGprH(1, Reg(valNd.PhysReg))
		case 4:
			a.NeonDupGprS(1, Reg(valNd.PhysReg))
		default:
			a.NeonDupGprD(1, Reg(valNd.PhysReg))
		}
	}

	// Step 5: Advance idxReg (and ptrReg for 2-phi countdown) past kBytes.
	if scaleShift == 0 {
		if plan.isCountDn {
			a.Sub32(Reg(idxReg), Reg(idxReg), X1)
		} else {
			a.Add32(Reg(idxReg), Reg(idxReg), X1)
		}
	} else {
		a.LsrImm32(X17, X1, scaleShift)
		if plan.isCountDn {
			a.Sub32(Reg(idxReg), Reg(idxReg), X17)
		} else {
			a.Add32(Reg(idxReg), Reg(idxReg), X17)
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
