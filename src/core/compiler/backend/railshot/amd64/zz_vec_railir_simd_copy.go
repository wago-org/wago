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

// simdCopyPlan describes a recognized 1-block bottom-tested or 2-block
// top-tested contiguous forward memory copy loop (memcpy / forward memmove /
// typed array copy) eligible for a 32B/iter AVX2 YMovdquLoadDisp+StoreDisp
// (or 16B/iter SSE2 MovdquLoadDisp+StoreDisp) pre-loop.
type simdCopyPlan struct {
	bodyID   uint16
	twoBlock bool
	// Pointer-stepping mode (hasSeparatePtrs == true):
	//   srcPhi += elemSz, dstPhi += elemSz, optional cntPhi -= 1 (or limNode on src/dst).
	// Single-index mode (hasSeparatePtrs == false):
	//   idxPhi += step, src = srcBase + idx*scale + srcConst, dst = dstBase + idx*scale + dstConst.
	hasSeparatePtrs bool
	srcPhiID        uint16
	dstPhiID        uint16
	cntPhiID        uint16 // optional countdown (-1) or positive (+cntStep) counter Phi, else railIRNoVal
	cntStep         int64  // positive power-of-2 step of cntPhiID (0 if countdown or unused)
	condPhiID       uint16 // which Phi drives the loop condition (cntPhiID, dstPhiID, srcPhiID, or idxPhiID)
	step            int64  // step of condPhiID (+1/+2/+4/+8/+16/+32/+64 or -1)
	stepNode        uint16 // railIRNoVal for constant step, or loop-invariant node guarded to == 1
	cmpOp           irOp   // normalized continue condition: irI32LtU, irI32LtS, irI32Ne
	limNode         uint16 // loop-invariant limit node, or railIRNoVal for countdown != 0
	isCountDn       bool
	outOfOrder      bool // true if multi-store copy writes offsets out of ascending order
	elemSz          int64
	srcBaseNode     uint16
	srcHostBase     uint16
	srcAddC         uint32
	srcMemOff       uint32
	dstBaseNode     uint16
	dstHostBase     uint16
	dstAddC         uint32
	dstMemOff       uint32
}

// isSIMDConstTripsTooSmall reports whether a loop with known constant start
// and limit has fewer iterations than minTrips (so a SIMD pre-loop would always
// bail to the scalar loop at runtime and needlessly block unrollCountedLoops).
func (zs zColdSIMD) isSIMDConstTripsTooSmall(f *irFunc, phiID, backPred uint16, step int64, cmpOp irOp, limNode uint16, twoBlock bool, minTrips int64) bool {
	if phiID == railIRNoVal || int(phiID) >= len(f.Nodes) || step == 0 {
		return false
	}
	var limC uint32
	if limNode == railIRNoVal {
		limC = 0
	} else if int(limNode) >= len(f.Nodes) || f.Nodes[limNode].Op != irConstI32 {
		return false
	} else {
		limC = uint32(f.Nodes[limNode].Imm64)
	}
	phiNd := &f.Nodes[phiID]
	if phiNd.Op != irPhi {
		return false
	}
	pd := &f.Phis[phiNd.Arg0]
	initID := uint16(railIRNoVal)
	for k := uint16(0); k < pd.InCount; k++ {
		inp := f.PhiInputs[pd.InStart+uint32(k)]
		if inp.Pred != backPred {
			initID = inp.Val
			break
		}
	}
	if initID == railIRNoVal || int(initID) >= len(f.Nodes) || f.Nodes[initID].Op != irConstI32 {
		return false
	}
	initC := uint32(f.Nodes[initID].Imm64)
	if !twoBlock {
		minTrips++
	}
	var diff int64
	if step > 0 {
		switch cmpOp {
		case irI32LtS:
			diff = int64(int32(limC)) - int64(int32(initC))
		case irI32LtU:
			diff = int64(limC) - int64(initC)
		case irI32Ne:
			diff = int64(limC - initC)
		default:
			return false
		}
		return diff <= 0 || (diff+step-1)/step < minTrips
	}
	st := -step
	switch cmpOp {
	case irI32GtS:
		diff = int64(int32(initC)) - int64(int32(limC))
	case irI32GtU:
		diff = int64(initC) - int64(limC)
	case irI32Ne:
		diff = int64(initC - limC)
	default:
		return false
	}
	return diff <= 0 || (diff+st-1)/st < minTrips
}

func (zs zColdSIMD) matchSIMDCopyLoop(f *irFunc, hdrID uint16) (simdCopyPlan, bool) {
	var plan simdCopyPlan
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
	if len(body.Nodes) < 2 || len(body.Nodes) > 96 {
		return plan, false
	}

	// Collect 1..3 stepping mtI32 Phis.
	type stepPhiInfo struct {
		phiID    uint16
		nextID   uint16
		step     int64
		stepNode uint16
	}
	var stepPhis [3]stepPhiInfo
	nStep := 0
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
		if nStep >= 3 || pnd.Typ != t2.MtI32 || bv == railIRNoVal || int(bv) >= len(f.Nodes) {
			return plan, false
		}
		nextNd := &f.Nodes[bv]
		if nextNd.Dead || nextNd.Block != bodyID {
			return plan, false
		}
		st := int64(0)
		var stNode uint16 = railIRNoVal
		switch nextNd.Op {
		case irI32Add:
			if nextNd.Arg0 == pnid && f.Nodes[nextNd.Arg1].Op == irConstI32 {
				st = int64(int32(f.Nodes[nextNd.Arg1].Imm64))
			} else if nextNd.Arg1 == pnid && f.Nodes[nextNd.Arg0].Op == irConstI32 {
				st = int64(int32(f.Nodes[nextNd.Arg0].Imm64))
			} else if nextNd.Arg0 == pnid && nextNd.Arg1 != railIRNoVal {
				on := &f.Nodes[nextNd.Arg1]
				if !on.Dead && on.Typ == t2.MtI32 && on.Block != hdrID && on.Block != bodyID {
					st = 1
					stNode = nextNd.Arg1
				}
			} else if nextNd.Arg1 == pnid && nextNd.Arg0 != railIRNoVal {
				on := &f.Nodes[nextNd.Arg0]
				if !on.Dead && on.Typ == t2.MtI32 && on.Block != hdrID && on.Block != bodyID {
					st = 1
					stNode = nextNd.Arg0
				}
			}
		case irI32Sub:
			if nextNd.Arg0 == pnid && f.Nodes[nextNd.Arg1].Op == irConstI32 {
				st = -int64(int32(f.Nodes[nextNd.Arg1].Imm64))
			}
		}
		if st != 1 && st != 2 && st != 4 && st != 8 && st != 16 && st != 32 && st != 64 && st != -1 {
			return plan, false
		}
		stepPhis[nStep] = stepPhiInfo{phiID: pnid, nextID: bv, step: st, stepNode: stNode}
		nStep++
	}
	if nStep == 0 {
		return plan, false
	}

	// Scan body: require 1, 2, 4, or 8 paired (irLoad, irStore) copies of identical element width.
	var loadIDs [8]uint16
	var storeIDs [8]uint16
	nLoads, nStores := 0, 0
	for _, nid := range body.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead || nd.Op.IsConst() || nd.Op == irNop {
			continue
		}
		switch nd.Op {
		case irLoad:
			if nLoads >= 8 {
				return plan, false
			}
			loadIDs[nLoads] = nid
			nLoads++
		case irStore:
			if nStores >= 8 {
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
	if nLoads == 0 || nLoads != nStores || (nStores != 1 && nStores != 2 && nStores != 4 && nStores != 8) {
		return plan, false
	}

	// Verify 1-to-1 pairing store[si].arg1 == load[li] with uniform element width and valid flags.
	var pairLoad [8]*irNode
	var pairStore [8]*irNode
	var pairLdCB [8]bool
	var pairLdScale [8]uint8
	var pairStCB [8]bool
	var pairStScale [8]uint8
	var usedLoad uint8
	var unitSz int64
	for si := 0; si < nStores; si++ {
		st := &f.Nodes[storeIDs[si]]
		li := -1
		for k := 0; k < nLoads; k++ {
			if loadIDs[k] == st.Arg1 && (usedLoad&(1<<uint(k))) == 0 {
				li = k
				break
			}
		}
		if li < 0 {
			return plan, false
		}
		usedLoad |= 1 << uint(li)
		ld := &f.Nodes[loadIDs[li]]
		ldFlags := (ld.Sub & irMemFlagMask) &^ irMemScaledIdxFlag
		ldSub := ld.Sub &^ irMemFlagMask
		ldScale := ld.MemScale()
		ldConstBase := ldFlags == irMemConstBaseFlag
		if ldFlags != 0 && !ldConstBase {
			return plan, false
		}
		stFlags := (st.Sub & irMemFlagMask) &^ irMemScaledIdxFlag
		stSub := st.Sub &^ irMemFlagMask
		stScale := st.MemScale()
		stConstBase := stFlags == irMemConstBaseFlag
		if stFlags != 0 && !stConstBase {
			return plan, false
		}
		sz := int64(irMemSizeBytes(stSub))
		if int64(irMemSizeBytes(ldSub)) != sz || (sz != 1 && sz != 2 && sz != 4 && sz != 8) {
			return plan, false
		}
		if si == 0 {
			unitSz = sz
		} else if sz != unitSz {
			return plan, false
		}
		pairLoad[si] = ld
		pairStore[si] = st
		pairLdCB[si] = ldConstBase
		pairLdScale[si] = ldScale
		pairStCB[si] = stConstBase
		pairStScale[si] = stScale
	}
	elemSz := unitSz * int64(nStores)
	if elemSz > 64 {
		return plan, false
	}

	// Match loop continue condition against one of the stepping Phis.
	condNd := &f.Nodes[hdr.TermCond]
	if condNd.Dead {
		return plan, false
	}
	matchCond := func(sp stepPhiInfo) (cmpOp irOp, limNode uint16, isCountDn bool, ok bool) {
		condTestVal := sp.nextID
		if twoBlock {
			condTestVal = sp.phiID
		}
		if sp.step == -1 {
			if backTrue && hdr.TermCond == condTestVal {
				return irI32Ne, railIRNoVal, true, true
			}
			if backFalse && condNd.Op == irI32Eqz && condNd.Arg0 == condTestVal {
				return irI32Ne, railIRNoVal, true, true
			}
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
				return irI32Ne, railIRNoVal, true, true
			}
			if op == irI32Ne && other != railIRNoVal && int(other) < len(f.Nodes) {
				on := &f.Nodes[other]
				if !on.Dead && (on.Op.IsConst() || (on.Block != hdrID && on.Block != bodyID)) {
					return irI32Ne, other, false, true
				}
			}
			return 0, railIRNoVal, false, false
		}
		// Positive count-to-zero: `br_if condNext` or `br_if (eqz condNext)`.
		if sp.step > 0 {
			if backTrue && hdr.TermCond == condTestVal {
				return irI32Ne, railIRNoVal, false, true
			}
			if backFalse && condNd.Op == irI32Eqz && condNd.Arg0 == condTestVal {
				return irI32Ne, railIRNoVal, false, true
			}
		}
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
			return 0, railIRNoVal, false, false
		}
		if other == railIRNoVal || int(other) >= len(f.Nodes) {
			return 0, railIRNoVal, false, false
		}
		on := &f.Nodes[other]
		if on.Dead || (!on.Op.IsConst() && (on.Block == hdrID || on.Block == bodyID)) {
			return 0, railIRNoVal, false, false
		}
		if op != irI32LtU && op != irI32LtS && op != irI32Ne {
			return 0, railIRNoVal, false, false
		}
		return op, other, false, true
	}

	condIdx := -1
	var cmpOp irOp
	var limNode uint16
	var isCountDn bool
	for i := 0; i < nStep; i++ {
		if op, lim, cd, ok := matchCond(stepPhis[i]); ok {
			condIdx = i
			cmpOp, limNode, isCountDn = op, lim, cd
			break
		}
	}
	if condIdx < 0 {
		return plan, false
	}

	matchMem := func(nd *irNode, isCB bool, scale uint8, targetID uint16, step int64) (baseNode, hostBase uint16, addC, memOff uint32, ok bool) {
		if isCB {
			if nd.Arg0 != targetID || nd.Arg2 == railIRNoVal || int(nd.Arg2) >= len(f.Nodes) {
				return railIRNoVal, railIRNoVal, 0, 0, false
			}
			hb := &f.Nodes[nd.Arg2]
			if hb.Dead || hb.Block == hdrID || hb.Block == bodyID {
				return railIRNoVal, railIRNoVal, 0, 0, false
			}
			if step*(int64(1)<<scale) != elemSz {
				return railIRNoVal, railIRNoVal, 0, 0, false
			}
			if hb.Op == irHostConstBase {
				if nd.Imm32 != 0 {
					return railIRNoVal, railIRNoVal, 0, 0, false
				}
				return railIRNoVal, railIRNoVal, 0, hb.Imm32, true
			}
			return railIRNoVal, nd.Arg2, 0, nd.Imm32, true
		}
		if scale != 0 {
			if nd.Arg0 == targetID && step*(int64(1)<<scale) == elemSz {
				return railIRNoVal, railIRNoVal, 0, nd.Imm32, true
			}
			return railIRNoVal, railIRNoVal, 0, 0, false
		}
		bn, ac, okA := (zColdSIMD{}).matchSIMDConstFillAddr(f, nd.Arg0, targetID, hdrID, bodyID, elemSz, step, 0)
		return bn, railIRNoVal, ac, nd.Imm32, okA
	}

	// Match all nStores pairs against (srcTarget, srcStep) and (dstTarget, dstStep)
	// verifying contiguous coverage of offsets {0, unitSz, ..., (nStores-1)*unitSz}.
	matchAllPairs := func(srcTarget uint16, srcStep int64, dstTarget uint16, dstStep int64) (sbn, shb uint16, sac, smo uint32, dbn, dhb uint16, dac, dmo uint32, outOfOrder bool, ok bool) {
		var sACs, sMOs [8]uint32
		var dACs, dMOs [8]uint32
		for si := 0; si < nStores; si++ {
			sb, sh, sa, sm, okS := matchMem(pairLoad[si], pairLdCB[si], pairLdScale[si], srcTarget, srcStep)
			if !okS {
				return 0, 0, 0, 0, 0, 0, 0, 0, false, false
			}
			db, dh, da, dm, okD := matchMem(pairStore[si], pairStCB[si], pairStScale[si], dstTarget, dstStep)
			if !okD {
				return 0, 0, 0, 0, 0, 0, 0, 0, false, false
			}
			if si == 0 {
				sbn, shb, dbn, dhb = sb, sh, db, dh
			} else if sb != sbn || sh != shb || db != dbn || dh != dhb {
				return 0, 0, 0, 0, 0, 0, 0, 0, false, false
			}
			sACs[si], sMOs[si] = sa, sm
			dACs[si], dMOs[si] = da, dm
		}
		if nStores == 1 {
			return sbn, shb, sACs[0], sMOs[0], dbn, dhb, dACs[0], dMOs[0], false, true
		}
		checkContig := func(acs, mos *[8]uint32) (baseAC, baseMO uint32, lanes [8]uint64, okC bool) {
			sameMO := true
			sameAC := true
			for si := 1; si < nStores; si++ {
				if mos[si] != mos[0] {
					sameMO = false
				}
				if acs[si] != acs[0] {
					sameAC = false
				}
			}
			if !sameMO && !sameAC {
				return 0, 0, lanes, false
			}
			if sameMO {
				minAC := acs[0]
				for si := 1; si < nStores; si++ {
					if int32(acs[si]-minAC) < 0 {
						minAC = acs[si]
					}
				}
				for si := 0; si < nStores; si++ {
					d := uint64(acs[si] - minAC)
					if d%uint64(unitSz) != 0 || d/uint64(unitSz) >= uint64(nStores) {
						return 0, 0, lanes, false
					}
					lanes[si] = d / uint64(unitSz)
				}
				return minAC, mos[0], lanes, true
			}
			minMO := mos[0]
			for si := 1; si < nStores; si++ {
				if mos[si] < minMO {
					minMO = mos[si]
				}
			}
			for si := 0; si < nStores; si++ {
				d := uint64(mos[si]) - uint64(minMO)
				if d%uint64(unitSz) != 0 || d/uint64(unitSz) >= uint64(nStores) {
					return 0, 0, lanes, false
				}
				lanes[si] = d / uint64(unitSz)
			}
			return acs[0], minMO, lanes, true
		}
		var sLanes, dLanes [8]uint64
		var okS, okD bool
		sac, smo, sLanes, okS = checkContig(&sACs, &sMOs)
		dac, dmo, dLanes, okD = checkContig(&dACs, &dMOs)
		if !okS || !okD {
			return 0, 0, 0, 0, 0, 0, 0, 0, false, false
		}
		var seen uint8
		ooo := false
		for si := 0; si < nStores; si++ {
			if sLanes[si] != dLanes[si] || (seen&(1<<sLanes[si])) != 0 {
				return 0, 0, 0, 0, 0, 0, 0, 0, false, false
			}
			if sLanes[si] != uint64(si) {
				ooo = true
			}
			seen |= 1 << sLanes[si]
		}
		return sbn, shb, sac, smo, dbn, dhb, dac, dmo, ooo, true
	}

	if nStep == 1 {
		sp := stepPhis[0]
		if isCountDn {
			if sp.step != -1 || sp.stepNode != railIRNoVal || elemSz != 1 || nStores != 1 || cmpOp != irI32Ne {
				return plan, false
			}
			isCountDn = false
		}
		if sp.step < 0 {
			if sp.step != -1 || sp.stepNode != railIRNoVal || elemSz != 1 || nStores != 1 || cmpOp != irI32Ne {
				return plan, false
			}
		}
		if sp.stepNode != railIRNoVal && elemSz != 1 {
			return plan, false
		}
		matchStep := sp.step
		if matchStep < 0 {
			matchStep = -matchStep
		}
		sbn, shb, sac, smo, dbn, dhb, dac, dmo, ooo, okP := matchAllPairs(sp.phiID, matchStep, sp.phiID, matchStep)
		if !okP {
			return plan, false
		}
		plan = simdCopyPlan{
			bodyID:          bodyID,
			twoBlock:        twoBlock,
			hasSeparatePtrs: false,
			srcPhiID:        sp.phiID,
			dstPhiID:        sp.phiID,
			cntPhiID:        railIRNoVal,
			condPhiID:       sp.phiID,
			step:            sp.step,
			stepNode:        sp.stepNode,
			cmpOp:           cmpOp,
			limNode:         limNode,
			isCountDn:       false,
			outOfOrder:      ooo,
			elemSz:          elemSz,
			srcBaseNode:     sbn,
			srcHostBase:     shb,
			srcAddC:         sac,
			srcMemOff:       smo,
			dstBaseNode:     dbn,
			dstHostBase:     dhb,
			dstAddC:         dac,
			dstMemOff:       dmo,
		}
		minTrips := int64(32) / elemSz
		if minTrips < 1 {
			minTrips = 1
		}
		if stepPhis[0].stepNode == railIRNoVal && (zColdSIMD{}).isSIMDConstTripsTooSmall(f, stepPhis[0].phiID, backPred, stepPhis[0].step, cmpOp, limNode, twoBlock, minTrips) {
			return plan, false
		}
		return plan, true
	}

	// Single shared index Phi + separate positive counter Phi (e.g. off += 64, cnt += 4, while cnt != lim).
	if nStep == 2 && !isCountDn && stepPhis[0].stepNode == railIRNoVal && stepPhis[1].stepNode == railIRNoVal {
		cSP := stepPhis[condIdx]
		iSP := stepPhis[1-condIdx]
		if cSP.step > 0 && cSP.step <= 16 && iSP.step == elemSz {
			if sbn, shb, sac, smo, dbn, dhb, dac, dmo, ooo, okP := matchAllPairs(iSP.phiID, iSP.step, iSP.phiID, iSP.step); okP {
				plan = simdCopyPlan{
					bodyID:          bodyID,
					twoBlock:        twoBlock,
					hasSeparatePtrs: false,
					srcPhiID:        iSP.phiID,
					dstPhiID:        iSP.phiID,
					cntPhiID:        cSP.phiID,
					cntStep:         cSP.step,
					condPhiID:       cSP.phiID,
					step:            cSP.step,
					stepNode:        railIRNoVal,
					cmpOp:           cmpOp,
					limNode:         limNode,
					isCountDn:       false,
					outOfOrder:      ooo,
					elemSz:          elemSz,
					srcBaseNode:     sbn,
					srcHostBase:     shb,
					srcAddC:         sac,
					srcMemOff:       smo,
					dstBaseNode:     dbn,
					dstHostBase:     dhb,
					dstAddC:         dac,
					dstMemOff:       dmo,
				}
				minTrips := int64(32) / elemSz
				if minTrips < 1 {
					minTrips = 1
				}
				if (zColdSIMD{}).isSIMDConstTripsTooSmall(f, cSP.phiID, backPred, cSP.step, cmpOp, limNode, twoBlock, minTrips) {
					return plan, false
				}
				return plan, true
			}
		}
	}

	// Pointer-stepping mode (2 or 3 Phis):
	// Identify srcPhi and dstPhi among forward Phis stepping by +elemSz.
	for i := 0; i < nStep; i++ {
		if stepPhis[i].stepNode != railIRNoVal {
			return plan, false
		}
	}
	var srcPhi, dstPhi uint16 = railIRNoVal, railIRNoVal
	var cntPhi uint16 = railIRNoVal
	var posCntStep int64
	var sbn, shb, dbn, dhb uint16 = railIRNoVal, railIRNoVal, railIRNoVal, railIRNoVal
	var sac, smo, dac, dmo uint32
	for i := 0; i < nStep; i++ {
		sp := stepPhis[i]
		if sp.step == -1 {
			if cntPhi != railIRNoVal || i != condIdx {
				return plan, false
			}
			cntPhi = sp.phiID
			continue
		}
		if sp.step != elemSz {
			if cntPhi == railIRNoVal && i == condIdx && sp.step > 0 && sp.step <= 16 {
				cntPhi = sp.phiID
				posCntStep = sp.step
				continue
			}
			return plan, false
		}
		if srcPhi == railIRNoVal {
			if _, _, _, _, ok := matchMem(pairLoad[0], pairLdCB[0], pairLdScale[0], sp.phiID, elemSz); ok {
				srcPhi = sp.phiID
				continue
			}
		}
		if dstPhi == railIRNoVal {
			if _, _, _, _, ok := matchMem(pairStore[0], pairStCB[0], pairStScale[0], sp.phiID, elemSz); ok {
				dstPhi = sp.phiID
				continue
			}
		}
		return plan, false
	}
	if srcPhi == railIRNoVal || dstPhi == railIRNoVal || srcPhi == dstPhi {
		return plan, false
	}
	if nStep == 3 && cntPhi == railIRNoVal {
		return plan, false
	}
	sbn, shb, sac, smo, dbn, dhb, dac, dmo, ooo, okP := matchAllPairs(srcPhi, elemSz, dstPhi, elemSz)
	if !okP {
		return plan, false
	}
	plan = simdCopyPlan{
		bodyID:          bodyID,
		twoBlock:        twoBlock,
		hasSeparatePtrs: true,
		srcPhiID:        srcPhi,
		dstPhiID:        dstPhi,
		cntPhiID:        cntPhi,
		cntStep:         posCntStep,
		condPhiID:       stepPhis[condIdx].phiID,
		step:            stepPhis[condIdx].step,
		stepNode:        railIRNoVal,
		cmpOp:           cmpOp,
		limNode:         limNode,
		isCountDn:       isCountDn,
		outOfOrder:      ooo,
		elemSz:          elemSz,
		srcBaseNode:     sbn,
		srcHostBase:     shb,
		srcAddC:         sac,
		srcMemOff:       smo,
		dstBaseNode:     dbn,
		dstHostBase:     dhb,
		dstAddC:         dac,
		dstMemOff:       dmo,
	}
	minTrips := int64(32) / elemSz
	if minTrips < 1 {
		minTrips = 1
	}
	if (zColdSIMD{}).isSIMDConstTripsTooSmall(f, stepPhis[condIdx].phiID, backPred, stepPhis[condIdx].step, cmpOp, limNode, twoBlock, minTrips) {
		return plan, false
	}
	return plan, true
}

func (zs zColdSIMD) isSIMDCopyLoop(f *irFunc, hdrID uint16) bool {
	_, ok := (zColdSIMD{}).matchSIMDCopyLoop(f, hdrID)
	return ok
}

// canSkipScalarTail reports whether a bottom-tested SIMD pre-loop can jump
// directly to exitBlk when zero tail iterations remain (kIters == remaining),
// skipping the scalar loop completely. Requires zero edge moves on condBlk->exitBlk
// and no outside uses of any loop-defined value except coalesced nextVals of okPhis.
func (e *zColdEmitter) canSkipScalarTail(hdrID, condBlk uint16, loopBlks []uint16, okPhis []uint16) (uint16, bool) {
	cb := &e.ir.Blocks[condBlk]
	if cb.Term != irTermBranch || cb.Succ0 == cb.Succ1 {
		return railIRNoBlock, false
	}
	exitBlk := cb.Succ1
	if exitBlk == hdrID {
		exitBlk = cb.Succ0
	}
	if exitBlk == railIRNoBlock || exitBlk == hdrID {
		return railIRNoBlock, false
	}
	inLoop := func(bid uint16) bool {
		for _, lb := range loopBlks {
			if lb == bid {
				return true
			}
		}
		return false
	}
	allowedNext := make([]uint16, 0, len(okPhis))
	for _, phiID := range okPhis {
		if phiID == railIRNoVal || int(phiID) >= len(e.ir.Nodes) {
			continue
		}
		pnd := &e.ir.Nodes[phiID]
		if pnd.Op != irPhi || pnd.PhysReg == t2.RegNone || pnd.HomeSlot != railIRNoSlot {
			continue
		}
		pd := &e.ir.Phis[pnd.Arg0]
		for k := uint16(0); k < pd.InCount; k++ {
			inp := e.ir.PhiInputs[pd.InStart+uint32(k)]
			if inp.Pred == condBlk && inp.Val != railIRNoVal && int(inp.Val) < len(e.ir.Nodes) {
				nn := &e.ir.Nodes[inp.Val]
				if nn.PhysReg == pnd.PhysReg && nn.HomeSlot == railIRNoSlot {
					allowedNext = append(allowedNext, inp.Val)
				}
			}
		}
	}
	isForbiddenLoopVal := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= len(e.ir.Nodes) {
			return false
		}
		vn := &e.ir.Nodes[v]
		if vn.Dead || vn.Op.IsConst() || !inLoop(vn.Block) {
			return false
		}
		for _, okV := range allowedNext {
			if v == okV {
				return false
			}
		}
		return true
	}
	for _, bid := range e.ir.RPO {
		if inLoop(bid) {
			continue
		}
		b := &e.ir.Blocks[bid]
		if isForbiddenLoopVal(b.TermCond) {
			return railIRNoBlock, false
		}
		for _, pnid := range b.Phis {
			if e.ir.Nodes[pnid].Dead {
				continue
			}
			pd := &e.ir.Phis[e.ir.Nodes[pnid].Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				if isForbiddenLoopVal(e.ir.PhiInputs[pd.InStart+uint32(k)].Val) {
					return railIRNoBlock, false
				}
			}
		}
		for _, nid := range b.Nodes {
			nd := &e.ir.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			args, nA, extra := e.ir.NodeArgs(nd)
			for i := 0; i < nA; i++ {
				if isForbiddenLoopVal(args[i]) {
					return railIRNoBlock, false
				}
			}
			for _, av := range extra {
				if isForbiddenLoopVal(av) {
					return railIRNoBlock, false
				}
			}
		}
	}
	return exitBlk, true
}

// emitSkipScalarTailExit branches to exitBlk when ZF==1 (all iterations were
// completed by the SIMD pre-loop), emitting any condBlk->exitBlk Phi edge moves
// inline along the exit path so back-to-back loops skip scalar tails too.
func (e *zColdEmitter) emitSkipScalarTailExit(condBlk, exitBlk uint16) {
	a := e.f.a
	if !e.hasEdgeMoves(condBlk, exitBlk) {
		jExit := a.JccPlaceholder(condE)
		e.branchPatches = append(e.branchPatches, irBranchPatch{at: jExit, target: exitBlk, stubIdx: -1})
		return
	}
	jNotDone := a.JccPlaceholder(condNE)
	e.raxVal, e.rdxVal, e.zfVal = railIRNoVal, railIRNoVal, railIRNoVal
	e.emitEdgeMoves(condBlk, exitBlk)
	e.raxVal, e.rdxVal, e.zfVal = railIRNoVal, railIRNoVal, railIRNoVal
	jExit := a.JmpPlaceholder()
	e.branchPatches = append(e.branchPatches, irBranchPatch{at: jExit, target: exitBlk, stubIdx: -1})
	a.PatchRel32(jNotDone, a.Len())
}

// tryEmitSIMDCopyPreLoop emits a 32B/iter AVX2 (or 16B/iter SSE2) forward copy
// pre-loop using ONLY scratch registers RAX, RCX, RDX, and XMM0/YMM0.
// Leaves >= 1 iteration for the scalar loop so all Wasm semantics & traps are exact.
func (e *zColdVecEmit) tryEmitSIMDCopyPreLoop(hdrID uint16) int {
	if !e.f.guardMode {
		return -1
	}
	plan, ok := (zColdSIMD{}).matchSIMDCopyLoop(e.ir, hdrID)
	if !ok {
		return -1
	}
	isBadReg := func(r Reg) bool {
		return r == regNone || r == RAX || r == RCX || r == RDX || r == RSP || r == RBX
	}
	srcReg := e.ir.Nodes[plan.srcPhiID].PhysReg
	dstReg := e.ir.Nodes[plan.dstPhiID].PhysReg
	condReg := e.ir.Nodes[plan.condPhiID].PhysReg
	if isBadReg(Reg(srcReg)) || isBadReg(Reg(dstReg)) || isBadReg(Reg(condReg)) {
		return -1
	}
	cntReg := regNone
	if plan.cntPhiID != railIRNoVal {
		cntReg = Reg(e.ir.Nodes[plan.cntPhiID].PhysReg)
		if isBadReg(cntReg) {
			return -1
		}
	}
	if plan.hasSeparatePtrs && srcReg == dstReg {
		return -1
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
				// limReg is read in Step 1 before RCX is modified, and RCX is restored
				// via Pop(RCX) before the canSkipTail check, so RCX is safe for limReg.
				if ln.PhysReg == t2.RegNone || Reg(ln.PhysReg) == RAX || Reg(ln.PhysReg) == RDX || Reg(ln.PhysReg) == RSP || Reg(ln.PhysReg) == RBX || ln.PhysReg == condReg {
					return -1
				}
				limReg = Reg(ln.PhysReg)
			}
		}
	}

	getInvReg := func(nid uint16) (Reg, bool) {
		if nid == railIRNoVal {
			return regNone, true
		}
		r := e.ir.Nodes[nid].PhysReg
		if isBadReg(Reg(r)) {
			return regNone, false
		}
		return Reg(r), true
	}
	resolveBaseReg := func(nid uint16, bc uint32) (Reg, int32, uint32, bool) {
		if nid == railIRNoVal {
			return regNone, -1, bc, true
		}
		nd := &e.ir.Nodes[nid]
		if nd.Remat && nd.PhysReg == t2.RegNone {
			if nd.Op == irI32Add && nd.Arg0 != railIRNoVal && nd.Arg1 != railIRNoVal {
				if e.ir.Nodes[nd.Arg1].Op == irConstI32 && !e.ir.Nodes[nd.Arg0].Op.IsConst() {
					nid = nd.Arg0
					bc += uint32(e.ir.Nodes[nd.Arg1].Imm64)
				} else if e.ir.Nodes[nd.Arg0].Op == irConstI32 && !e.ir.Nodes[nd.Arg1].Op.IsConst() {
					nid = nd.Arg1
					bc += uint32(e.ir.Nodes[nd.Arg0].Imm64)
				}
			} else if nd.Op == irI32Sub && nd.Arg0 != railIRNoVal && nd.Arg1 != railIRNoVal && e.ir.Nodes[nd.Arg1].Op == irConstI32 && !e.ir.Nodes[nd.Arg0].Op.IsConst() {
				nid = nd.Arg0
				bc -= uint32(e.ir.Nodes[nd.Arg1].Imm64)
			}
		}
		nd = &e.ir.Nodes[nid]
		if nd.PhysReg == t2.RegNone && nd.HomeSlot != railIRNoSlot {
			return regNone, e.spillOff(nd.HomeSlot), bc, true
		}
		if isBadReg(Reg(nd.PhysReg)) {
			return regNone, -1, 0, false
		}
		return Reg(nd.PhysReg), -1, bc, true
	}
	srcBaseReg, srcBaseSpill, srcAddC, ok1 := resolveBaseReg(plan.srcBaseNode, plan.srcAddC)
	srcHostReg, ok2 := getInvReg(plan.srcHostBase)
	dstBaseReg, dstBaseSpill, dstAddC, ok3 := resolveBaseReg(plan.dstBaseNode, plan.dstAddC)
	dstHostReg, ok4 := getInvReg(plan.dstHostBase)
	// stepReg is only read before RCX is modified, so RCX is safe for stepNode!
	stepReg := regNone
	ok5 := true
	if plan.stepNode != railIRNoVal {
		r := e.ir.Nodes[plan.stepNode].PhysReg
		if Reg(r) == regNone || Reg(r) == RAX || Reg(r) == RDX || Reg(r) == RSP || Reg(r) == RBX {
			ok5 = false
		} else {
			stepReg = Reg(r)
		}
	}
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return -1
	}
	plan.srcAddC = srcAddC
	plan.dstAddC = dstAddC
	// If either side uses an irHostBase/irHostConstBase, bail on overlap check simplicity unless both use RBX.
	if srcHostReg != regNone || dstHostReg != regNone {
		return -1
	}

	useAVX2 := e.f.cpuHas(shared.AMD64AVX2)
	chunk := int32(16)
	if useAVX2 {
		chunk = 32
	}
	a := e.f.a
	a.Push(RCX) // RCX is allocatable in AMD64 RailIR; preserve across pre-loop & bails.
	var bailPatches [64]int
	nBail := 0
	addBail := func(j int) {
		bailPatches[nBail] = j
		nBail++
	}
	isConstBwd := plan.step == -1 && stepReg == regNone && !plan.isCountDn && plan.cmpOp == irI32Ne && plan.elemSz == 1 && !plan.hasSeparatePtrs
	allowBwd := isConstBwd || (stepReg != regNone && !plan.isCountDn && plan.cmpOp == irI32Ne && plan.elemSz == 1 && !plan.hasSeparatePtrs)
	bwdJump := -1
	exitBlk := uint16(railIRNoBlock)
	canSkipTail := false
	if !plan.twoBlock && !allowBwd && (plan.isCountDn || plan.step > 0 || plan.cmpOp == irI32Ne) {
		okPhis := []uint16{plan.srcPhiID, plan.dstPhiID, plan.cntPhiID, plan.condPhiID}
		if eb, okE := e.canSkipScalarTail(hdrID, hdrID, []uint16{hdrID}, okPhis); okE {
			exitBlk, canSkipTail = eb, true
		}
	}

	// Step 1: Compute remaining step-units (- 1 if scalar tail required) in EAX.
	if isConstBwd {
		bwdJump = a.JmpPlaceholder()
	} else if stepReg != regNone {
		a.AluRI(7, stepReg, 1, false)
		if allowBwd {
			bwdJump = a.JccPlaceholder(condNE)
		} else {
			addBail(a.JccPlaceholder(condNE))
		}
	}
	if plan.isCountDn {
		a.MovRegReg32(RAX, Reg(condReg))
		if !plan.twoBlock && !canSkipTail {
			a.AluRI(5, RAX, 1, false) // sub eax, 1
			addBail(a.JccPlaceholder(condB))
		}
	} else if plan.step < 0 {
		// 3-Phi countdown to non-zero limit (`cnt != lim`, `cnt--`): remaining iters = cnt - lim.
		a.MovRegReg32(RAX, Reg(condReg))
		if limIsConst {
			if limConst != 0 {
				a.AluRI(5, RAX, int32(limConst), false)
			}
		} else if limSpillOff >= 0 {
			a.AluRM(0x2B, RAX, RSP, limSpillOff+8, false)
		} else {
			a.AluRR(0x29, RAX, limReg, false)
		}
		a.TestSelf(RAX, false)
		addBail(a.JccPlaceholder(condE))
		if !plan.twoBlock && !canSkipTail {
			a.AluRI(5, RAX, 1, false)
			addBail(a.JccPlaceholder(condB))
		}
	} else {
		if limIsConst {
			if limConst == 0 {
				a.XorSelf32(RAX)
			} else {
				a.MovImm32(RAX, int32(limConst))
			}
		} else if limSpillOff >= 0 {
			a.Load32(RAX, RSP, limSpillOff+8)
		} else {
			a.MovRegReg32(RAX, limReg)
		}
		if plan.cmpOp == irI32LtS {
			a.TestSelf(Reg(condReg), false)
			addBail(a.JccPlaceholder(condL))
			a.AluRR(0x39, RAX, Reg(condReg), false)
			addBail(a.JccPlaceholder(condLE))
			a.AluRR(0x29, RAX, Reg(condReg), false)
		} else if plan.cmpOp == irI32Ne {
			a.AluRR(0x29, RAX, Reg(condReg), false)
			addBail(a.JccPlaceholder(condE))
		} else {
			a.AluRR(0x29, RAX, Reg(condReg), false)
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
	}

	// Step 2: Convert EAX to kBytes (multiple of minBytes = max(chunk, elemSz), >= minBytes).
	minBytes := chunk
	if int32(plan.elemSz) > minBytes {
		minBytes = int32(plan.elemSz)
	}
	absStep := plan.step
	if absStep < 0 {
		absStep = -absStep
	}
	log2i := func(v int64) byte {
		var s byte
		for (int64(1) << s) < v {
			s++
		}
		return s
	}
	scaleShift := byte(0)
	if plan.cntStep == 0 && absStep == 1 {
		scaleShift = log2i(plan.elemSz)
	}
	jFwdSmall16 := -1
	if plan.cntStep > 0 {
		// Separate positive counter Phi (e.g. cnt += 4 while off += 64):
		// EAX holds remaining cnt units (with >= 1 scalar iter already reserved if !canSkipTail).
		itersPerMin := int64(minBytes) / plan.elemSz
		cntPerMin := int32(plan.cntStep * itersPerMin)
		a.AluRI(7, RAX, cntPerMin, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRI(4, RAX, -cntPerMin, false)
		if plan.elemSz > plan.cntStep {
			sh := log2i(plan.elemSz / plan.cntStep)
			ovfMask := ^uint32(0) << (32 - sh)
			a.TestImm(RAX, ovfMask, false)
			addBail(a.JccPlaceholder(condNE))
			a.ShiftImm(4, RAX, sh, false)
		} else if plan.cntStep > plan.elemSz {
			sh := log2i(plan.cntStep / plan.elemSz)
			a.ShiftImm(5, RAX, sh, false)
		}
	} else if scaleShift == 0 {
		a.AluRI(7, RAX, minBytes, false)
		if useAVX2 && absStep == 1 && !plan.outOfOrder {
			jFwdSmall16 = a.JccPlaceholder(condB)
		} else {
			addBail(a.JccPlaceholder(condB))
		}
		a.AluRI(4, RAX, -minBytes, false)
	} else {
		elemsPerMin := minBytes >> scaleShift
		ovfMask := ^uint32(0) << (32 - scaleShift)
		a.AluRI(7, RAX, elemsPerMin, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRI(4, RAX, -elemsPerMin, false)
		a.TestImm(RAX, ovfMask, false)
		addBail(a.JccPlaceholder(condNE))
		a.ShiftImm(4, RAX, scaleShift, false)
	}

	// Step 3: Compute 32-bit Wasm linear addresses: srcAddr in ECX, dstAddr in EDX.
	// Wasm i32.add(phi, base + addC) wraps mod 2^32 (normal for LLVM negative-IV
	// loops), while memOff is a non-wrapping Wasm offset; the accessed range
	// [addr32, addr32 + kBytes) (and [addr32 + memOff, addr32 + memOff + kBytes))
	// must not wrap 32-bit linear memory.
	computeAddr := func(dstScratch, phiReg, baseReg Reg, baseSpill int32, addC, memOff uint32) {
		a.MovRegReg32(dstScratch, phiReg)
		if !plan.hasSeparatePtrs && scaleShift > 0 {
			ovfMask := ^uint32(0) << (32 - scaleShift)
			a.TestImm(dstScratch, ovfMask, false)
			addBail(a.JccPlaceholder(condNE))
			a.ShiftImm(4, dstScratch, scaleShift, false)
		}
		if baseReg != regNone {
			a.AluRR(0x01, dstScratch, baseReg, false)
		} else if baseSpill >= 0 {
			a.AluRM(0x03, dstScratch, RSP, baseSpill+8, false)
		}
		if addC != 0 {
			a.AluRI(0, dstScratch, int32(addC), false)
		}
		// Verify [addr32, addr32 + kBytes) does not wrap 32-bit Wasm address space.
		a.AluRR(0x01, dstScratch, RAX, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRR(0x29, dstScratch, RAX, false)
		if memOff != 0 {
			a.AluRI(0, dstScratch, int32(memOff), false)
			addBail(a.JccPlaceholder(condB))
			a.AluRR(0x01, dstScratch, RAX, false)
			addBail(a.JccPlaceholder(condB))
			a.AluRR(0x29, dstScratch, RAX, false)
		}
	}
	computeAddr(RCX, Reg(srcReg), srcBaseReg, srcBaseSpill, plan.srcAddC, plan.srcMemOff)
	computeAddr(RDX, Reg(dstReg), dstBaseReg, dstBaseSpill, plan.dstAddC, plan.dstMemOff)

	// Step 4: Overlap guard.
	// For out-of-order multi-store or elemSz > chunk copies, require full 64-bit
	// interval disjointness (srcEnd <= dstStart || dstEnd <= srcStart) so any
	// internal load/store ordering produces identical results.
	// For ascending <=chunk forward copies, bail if uint32(dstAddr - srcAddr) < chunk.
	if plan.outOfOrder || plan.elemSz > int64(chunk) {
		a.Push(RCX)
		a.Add64(RCX, RAX)
		a.AluRR(0x39, RCX, RDX, true) // cmp srcEnd, dstAddr
		a.Pop(RCX)
		jDisjOK := a.JccPlaceholder(condBE)
		a.Push(RDX)
		a.Add64(RDX, RAX)
		a.AluRR(0x39, RDX, RCX, true) // cmp dstEnd, srcAddr
		a.Pop(RDX)
		addBail(a.JccPlaceholder(condA))
		a.PatchRel32(jDisjOK, a.Len())
	} else {
		a.Push(RDX)
		a.AluRR(0x29, RDX, RCX, false) // edx = dstAddr - srcAddr (mod 2^32)
		a.AluRI(7, RDX, chunk, false)  // cmp edx, chunk
		a.Pop(RDX)
		addBail(a.JccPlaceholder(condB))
	}

	// Convert to host pointers: RCX = RBX + srcAddr, RDX = RBX + dstAddr.
	a.Add64(RCX, RBX)
	a.Add64(RDX, RBX)

	// Step 5: Advance loop Phis past kBytes.
	advancePosCnt := func() {
		if plan.elemSz == plan.cntStep {
			a.AluRR(0x01, cntReg, RAX, false)
		} else if plan.elemSz > plan.cntStep {
			sh := log2i(plan.elemSz / plan.cntStep)
			a.Push(RAX)
			a.ShiftImm(5, RAX, sh, false)
			a.AluRR(0x01, cntReg, RAX, false)
			a.Pop(RAX)
		} else {
			sh := log2i(plan.cntStep / plan.elemSz)
			a.Push(RAX)
			a.ShiftImm(4, RAX, sh, false)
			a.AluRR(0x01, cntReg, RAX, false)
			a.Pop(RAX)
		}
	}
	if plan.hasSeparatePtrs {
		a.AluRR(0x01, Reg(srcReg), RAX, false)
		a.AluRR(0x01, Reg(dstReg), RAX, false)
		if cntReg != regNone {
			if plan.cntStep > 0 {
				advancePosCnt()
			} else if scaleShift == 0 {
				a.AluRR(0x29, cntReg, RAX, false)
			} else {
				a.Push(RAX)
				a.ShiftImm(5, RAX, scaleShift, false)
				a.AluRR(0x29, cntReg, RAX, false)
				a.Pop(RAX)
			}
		}
	} else if plan.cntStep > 0 {
		a.AluRR(0x01, Reg(srcReg), RAX, false)
		advancePosCnt()
	} else {
		if scaleShift == 0 {
			a.AluRR(0x01, Reg(condReg), RAX, false)
		} else {
			a.Push(RAX)
			a.ShiftImm(5, RAX, scaleShift, false)
			a.AluRR(0x01, Reg(condReg), RAX, false)
			a.Pop(RAX)
		}
	}

	// Step 6: 32B/iter AVX2 (or 16B/iter SSE2) forward copy loop.
	a.Align16()
	innerOff := a.Len()
	if useAVX2 {
		a.YMovdquLoadDisp(0, RCX, 0)
		a.YMovdquStoreDisp(RDX, 0, 0)
	} else {
		a.MovdquLoadDisp(0, RCX, 0)
		a.MovdquStoreDisp(RDX, 0, 0)
	}
	a.AluRI(0, RCX, chunk, true)
	a.AluRI(0, RDX, chunk, true)
	a.AluRI(5, RAX, chunk, false)
	a.PatchRel32(a.JccPlaceholder(condNE), innerOff)
	if useAVX2 {
		a.VZeroUpper()
	}
	if jFwdSmall16 >= 0 {
		jDoneBigFwd := a.JmpPlaceholder()
		a.PatchRel32(jFwdSmall16, a.Len())
		// 16..31B overlapping SSE2 copy: load both 16B halves before storing either
		// (100% overlap-safe even for arbitrary memmove overlap!).
		a.AluRI(7, RAX, 16, false)
		addBail(a.JccPlaceholder(condB))
		computeAddr(RCX, Reg(srcReg), srcBaseReg, srcBaseSpill, plan.srcAddC, plan.srcMemOff)
		computeAddr(RDX, Reg(dstReg), dstBaseReg, dstBaseSpill, plan.dstAddC, plan.dstMemOff)
		// Forward overlap guard: bail to scalar if 0 <= dstAddr - srcAddr < chunk
		// (forward byte-by-byte copy with 0 < dst - src < k repeats written bytes).
		a.Push(RDX)
		a.AluRR(0x29, RDX, RCX, false)
		a.AluRI(7, RDX, chunk, false)
		a.Pop(RDX)
		addBail(a.JccPlaceholder(condB))
		a.Add64(RCX, RBX)
		a.Add64(RDX, RBX)
		if plan.hasSeparatePtrs {
			a.AluRR(0x01, Reg(srcReg), RAX, false)
			a.AluRR(0x01, Reg(dstReg), RAX, false)
			if cntReg != regNone {
				a.AluRR(0x29, cntReg, RAX, false)
			}
		} else {
			a.AluRR(0x01, Reg(condReg), RAX, false)
		}
		a.AluRI(5, RAX, 16, false)
		a.MovdquLoadDisp(0, RCX, 0)
		a.Add64(RCX, RAX)
		a.MovdquLoadDisp(1, RCX, 0)
		a.MovdquStoreDisp(RDX, 0, 0)
		a.Add64(RDX, RAX)
		a.MovdquStoreDisp(RDX, 0, 1)
		a.PatchRel32(jDoneBigFwd, a.Len())
	}
	if canSkipTail {
		a.Pop(RCX)
		if plan.isCountDn {
			a.TestSelf(Reg(condReg), false)
		} else if limIsConst {
			if limConst == 0 {
				a.TestSelf(Reg(condReg), false)
			} else {
				a.AluRI(7, Reg(condReg), int32(limConst), false)
			}
		} else if limSpillOff >= 0 {
			a.AluRM(0x3B, Reg(condReg), RSP, limSpillOff, false)
		} else {
			a.Cmp32(Reg(condReg), limReg)
		}
		e.emitSkipScalarTailExit(hdrID, exitBlk)
		jScalar := a.JmpPlaceholder()
		bailTarget := a.Len()
		for i := 0; i < nBail; i++ {
			a.PatchRel32(bailPatches[i], bailTarget)
		}
		a.Pop(RCX)
		a.PatchRel32(jScalar, a.Len())
		scalarOff := a.Len()
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		return scalarOff
	}

	if allowBwd {
		doneFwd := a.JmpPlaceholder()
		a.PatchRel32(bwdJump, a.Len())
		// Backward 32B/iter AVX2 (or 16B/iter SSE2) copy when step == -1
		// (e.g. memmove when dst > src): idx counts down from condReg to lim.
		if stepReg != regNone {
			a.AluRI(7, stepReg, -1, false)
			addBail(a.JccPlaceholder(condNE))
		}
		a.MovRegReg32(RAX, Reg(condReg))
		if limIsConst {
			if limConst == 0 {
				a.TestSelf(RAX, false)
			} else {
				a.AluRI(5, RAX, int32(limConst), false)
			}
		} else if limSpillOff >= 0 {
			a.AluRM(0x2B, RAX, RSP, limSpillOff+8, false)
		} else {
			a.AluRR(0x29, RAX, limReg, false) // eax = condReg - limReg (mod 2^32)
		}
		addBail(a.JccPlaceholder(condE))
		if !plan.twoBlock {
			a.AluRI(5, RAX, 1, false)
			addBail(a.JccPlaceholder(condB))
		}
		a.AluRI(7, RAX, chunk, false)
		jBwdSmall16 := -1
		if useAVX2 {
			jBwdSmall16 = a.JccPlaceholder(condB)
		} else {
			addBail(a.JccPlaceholder(condB))
		}
		a.AluRI(4, RAX, -chunk, false) // kBytes = floor(rem / chunk) * chunk
		// lowIdx = condReg - kBytes + 1; require condReg >= kBytes - 1 (no wrap).
		a.MovRegReg32(RCX, Reg(condReg))
		a.AluRR(0x29, RCX, RAX, false)
		a.AluRI(0, RCX, 1, false)
		// Check condReg - (kBytes - 1) >= 0 unsigned: (kBytes - 1) <= condReg.
		a.MovRegReg32(RDX, RAX)
		a.AluRI(5, RDX, 1, false)
		a.AluRR(0x39, Reg(condReg), RDX, false)
		addBail(a.JccPlaceholder(condB))
		// Compute srcLow = lowIdx + srcBase + srcAddC (+ srcMemOff), no 32-bit wrap over kBytes.
		a.MovRegReg32(RDX, RCX) // save lowIdx in RDX
		if srcBaseReg != regNone {
			a.AluRR(0x01, RCX, srcBaseReg, false)
		} else if srcBaseSpill >= 0 {
			a.AluRM(0x03, RCX, RSP, srcBaseSpill+8, false)
		}
		if plan.srcAddC != 0 {
			a.AluRI(0, RCX, int32(plan.srcAddC), false)
		}
		a.AluRR(0x01, RCX, RAX, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRR(0x29, RCX, RAX, false)
		if plan.srcMemOff != 0 {
			a.AluRI(0, RCX, int32(plan.srcMemOff), false)
			addBail(a.JccPlaceholder(condB))
			a.AluRR(0x01, RCX, RAX, false)
			addBail(a.JccPlaceholder(condB))
			a.AluRR(0x29, RCX, RAX, false)
		}
		// Compute dstLow = lowIdx + dstBase + dstAddC (+ dstMemOff), no 32-bit wrap over kBytes.
		if dstBaseReg != regNone {
			a.AluRR(0x01, RDX, dstBaseReg, false)
		} else if dstBaseSpill >= 0 {
			a.AluRM(0x03, RDX, RSP, dstBaseSpill+8, false)
		}
		if plan.dstAddC != 0 {
			a.AluRI(0, RDX, int32(plan.dstAddC), false)
		}
		a.AluRR(0x01, RDX, RAX, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRR(0x29, RDX, RAX, false)
		if plan.dstMemOff != 0 {
			a.AluRI(0, RDX, int32(plan.dstMemOff), false)
			addBail(a.JccPlaceholder(condB))
			a.AluRR(0x01, RDX, RAX, false)
			addBail(a.JccPlaceholder(condB))
			a.AluRR(0x29, RDX, RAX, false)
		}
		// Backward overlap check: safe if uint32(srcLow - dstLow) >= chunk
		// (covers both dst >= src + 1 and src >= dst + chunk; bails if 0 <= src - dst < chunk).
		a.Push(RCX)
		a.AluRR(0x29, RCX, RDX, false)
		a.AluRI(7, RCX, chunk, false)
		a.Pop(RCX)
		addBail(a.JccPlaceholder(condB))
		// Convert to host pointers and advance condReg down by kBytes.
		a.Add64(RCX, RBX)
		a.Add64(RDX, RBX)
		a.AluRR(0x29, Reg(condReg), RAX, false)
		// Backward 32B/iter loop: RAX counts down kBytes-chunk .. 0.
		a.Align16()
		bwdInner := a.Len()
		a.AluRI(5, RAX, chunk, false)
		if useAVX2 {
			a.YMovdquLoadIdx(0, RCX, RAX, 0)
			a.YMovdquStoreIdx(RDX, RAX, 0, 0)
		} else {
			a.MovdquLoadIdx(0, RCX, RAX, 0)
			a.MovdquStoreIdx(RDX, RAX, 0, 0)
		}
		a.TestSelf(RAX, false)
		a.PatchRel32(a.JccPlaceholder(condNE), bwdInner)
		if useAVX2 {
			a.VZeroUpper()
		}
		if jBwdSmall16 >= 0 {
			jDoneBigBwd := a.JmpPlaceholder()
			a.PatchRel32(jBwdSmall16, a.Len())
			// 16..31B backward overlapping SSE2 copy: load both 16B halves before storing either!
			a.AluRI(7, RAX, 16, false)
			addBail(a.JccPlaceholder(condB))
			a.MovRegReg32(RCX, Reg(condReg))
			a.AluRR(0x29, RCX, RAX, false)
			a.AluRI(0, RCX, 1, false)
			a.MovRegReg32(RDX, RAX)
			a.AluRI(5, RDX, 1, false)
			a.AluRR(0x39, Reg(condReg), RDX, false)
			addBail(a.JccPlaceholder(condB))
			a.MovRegReg32(RDX, RCX)
			if srcBaseReg != regNone {
				a.AluRR(0x01, RCX, srcBaseReg, false)
			} else if srcBaseSpill >= 0 {
				a.AluRM(0x03, RCX, RSP, srcBaseSpill+8, false)
			}
			if plan.srcAddC != 0 {
				a.AluRI(0, RCX, int32(plan.srcAddC), false)
			}
			a.AluRR(0x01, RCX, RAX, false)
			addBail(a.JccPlaceholder(condB))
			a.AluRR(0x29, RCX, RAX, false)
			if plan.srcMemOff != 0 {
				a.AluRI(0, RCX, int32(plan.srcMemOff), false)
				addBail(a.JccPlaceholder(condB))
				a.AluRR(0x01, RCX, RAX, false)
				addBail(a.JccPlaceholder(condB))
				a.AluRR(0x29, RCX, RAX, false)
			}
			if dstBaseReg != regNone {
				a.AluRR(0x01, RDX, dstBaseReg, false)
			} else if dstBaseSpill >= 0 {
				a.AluRM(0x03, RDX, RSP, dstBaseSpill+8, false)
			}
			if plan.dstAddC != 0 {
				a.AluRI(0, RDX, int32(plan.dstAddC), false)
			}
			a.AluRR(0x01, RDX, RAX, false)
			addBail(a.JccPlaceholder(condB))
			a.AluRR(0x29, RDX, RAX, false)
			if plan.dstMemOff != 0 {
				a.AluRI(0, RDX, int32(plan.dstMemOff), false)
				addBail(a.JccPlaceholder(condB))
				a.AluRR(0x01, RDX, RAX, false)
				addBail(a.JccPlaceholder(condB))
				a.AluRR(0x29, RDX, RAX, false)
			}
			// Backward overlap guard: bail to scalar if 0 <= srcLow - dstLow < chunk.
			a.Push(RCX)
			a.AluRR(0x29, RCX, RDX, false)
			a.AluRI(7, RCX, chunk, false)
			a.Pop(RCX)
			addBail(a.JccPlaceholder(condB))
			a.Add64(RCX, RBX)
			a.Add64(RDX, RBX)
			a.AluRR(0x29, Reg(condReg), RAX, false)
			a.AluRI(5, RAX, 16, false)
			a.MovdquLoadDisp(0, RCX, 0)
			a.Add64(RCX, RAX)
			a.MovdquLoadDisp(1, RCX, 0)
			a.MovdquStoreDisp(RDX, 0, 0)
			a.Add64(RDX, RAX)
			a.MovdquStoreDisp(RDX, 0, 1)
			a.PatchRel32(jDoneBigBwd, a.Len())
		}
		a.PatchRel32(doneFwd, a.Len())
	}

	bailTarget := a.Len()
	for i := 0; i < nBail; i++ {
		a.PatchRel32(bailPatches[i], bailTarget)
	}
	a.Pop(RCX)
	scalarOff := a.Len()
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	return scalarOff
}
