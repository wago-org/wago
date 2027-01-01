// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

func (f *zColdFunc) rotateTopTestedLoops(idomValid bool) bool {
	nBlocks := len(f.Blocks)
	if nBlocks < 3 || len(f.RPO) < 3 || len(f.Nodes) >= MaxNodes-64 {
		return false
	}
	// Fast O(B) pre-check: skip dominator computation entirely if no loop header
	// has the 2-pred conditional-branch shape eligible for rotation.
	hasRotCand := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.IsLoopHdr && b.Term == TermBranch && len(b.Preds) == 2 &&
			b.Succ0 != NoBlock && b.Succ1 != NoBlock &&
			b.Succ0 != b.Succ1 && b.Succ0 != bid && b.Succ1 != bid {
			hasRotCand = true
			break
		}
	}
	if !hasRotCand {
		return false
	}
	if cap(f.RARPOIdx) < nBlocks {
		f.RARPOIdx = SlabMakeNoZero[int](f.Slab, max(nBlocks+nBlocks/4, nBlocks+64))[:nBlocks]
	} else {
		f.RARPOIdx = f.RARPOIdx[:nBlocks]
	}
	rpoIdx := f.RARPOIdx
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}
	if !idomValid || len(f.RAIdom) != nBlocks {
		if cap(f.RAIdom) < nBlocks {
			f.RAIdom = SlabMakeNoZero[int](f.Slab, max(nBlocks+nBlocks/4, nBlocks+64))[:nBlocks]
		} else {
			f.RAIdom = f.RAIdom[:nBlocks]
		}
		idom := f.RAIdom
		for i := range idom {
			idom[i] = -1
		}
		if len(f.RPO) > 0 {
			idom[f.RPO[0]] = int(f.RPO[0])
			intersect := func(b1, b2 int) int {
				for b1 != b2 {
					for rpoIdx[b1] > rpoIdx[b2] {
						b1 = idom[b1]
					}
					for rpoIdx[b2] > rpoIdx[b1] {
						b2 = idom[b2]
					}
				}
				return b1
			}
			for {
				changed := false
				for ri := 1; ri < len(f.RPO); ri++ {
					bid := f.RPO[ri]
					newIDom := -1
					for _, p := range f.Blocks[bid].Preds {
						if rpoIdx[p] >= 0 && idom[p] >= 0 {
							if newIDom < 0 {
								newIDom = int(p)
							} else {
								newIDom = intersect(int(p), newIDom)
							}
						}
					}
					if newIDom >= 0 && idom[bid] != newIDom {
						idom[bid] = newIDom
						changed = true
					}
				}
				if !changed {
					break
				}
			}
		}
	}
	idom := f.RAIdom
	domIn, domOut := f.buildDomTimes(idom)
	dominates := func(a, b uint16) bool {
		if int(a) >= len(domIn) || int(b) >= len(domIn) {
			return false
		}
		ia := domIn[a]
		return ia != 0 && ia <= domIn[b] && domOut[b] <= domOut[a]
	}

	evalConstCond := func(v uint16) (known bool, val bool) {
		nd := &f.Nodes[v]
		switch nd.Op {
		case OpConstI32:
			return true, uint32(nd.Imm64) != 0
		case OpI32Eqz:
			if f.Nodes[nd.Arg0].Op == OpConstI32 {
				return true, uint32(f.Nodes[nd.Arg0].Imm64) == 0
			}
		case OpI64Eqz:
			if f.Nodes[nd.Arg0].Op == OpConstI64 {
				return true, f.Nodes[nd.Arg0].Imm64 == 0
			}
		case OpI32Eq, OpI32Ne, OpI32LtS, OpI32LtU, OpI32GtS, OpI32GtU, OpI32LeS, OpI32LeU, OpI32GeS, OpI32GeU:
			a, b := &f.Nodes[nd.Arg0], &f.Nodes[nd.Arg1]
			if a.Op == OpConstI32 && b.Op == OpConstI32 {
				ua, ub := uint32(a.Imm64), uint32(b.Imm64)
				sa, sb := int32(ua), int32(ub)
				switch nd.Op {
				case OpI32Eq:
					return true, ua == ub
				case OpI32Ne:
					return true, ua != ub
				case OpI32LtS:
					return true, sa < sb
				case OpI32LtU:
					return true, ua < ub
				case OpI32GtS:
					return true, sa > sb
				case OpI32GtU:
					return true, ua > ub
				case OpI32LeS:
					return true, sa <= sb
				case OpI32LeU:
					return true, ua <= ub
				case OpI32GeS:
					return true, sa >= sb
				case OpI32GeU:
					return true, ua >= ub
				}
			}
		case OpI64Eq, OpI64Ne, OpI64LtS, OpI64LtU, OpI64GtS, OpI64GtU, OpI64LeS, OpI64LeU, OpI64GeS, OpI64GeU:
			a, b := &f.Nodes[nd.Arg0], &f.Nodes[nd.Arg1]
			if a.Op == OpConstI64 && b.Op == OpConstI64 {
				ua, ub := a.Imm64, b.Imm64
				sa, sb := int64(ua), int64(ub)
				switch nd.Op {
				case OpI64Eq:
					return true, ua == ub
				case OpI64Ne:
					return true, ua != ub
				case OpI64LtS:
					return true, sa < sb
				case OpI64LtU:
					return true, ua < ub
				case OpI64GtS:
					return true, sa > sb
				case OpI64GtU:
					return true, ua > ub
				case OpI64LeS:
					return true, sa <= sb
				case OpI64LeU:
					return true, ua <= ub
				case OpI64GeS:
					return true, sa >= sb
				case OpI64GeU:
					return true, ua >= ub
				}
			}
		}
		return false, false
	}

	rotTmpMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(rotTmpMark)
	touched := SlabMake[bool](f.TmpSlab, nBlocks+16)[:nBlocks]
	retiredHdr := SlabMake[bool](f.TmpSlab, nBlocks+16)[:nBlocks]
	natEpoch := SlabMake[uint32](f.TmpSlab, nBlocks+16)[:nBlocks]
	var curNat uint32
	natQ := SlabCap[uint16](f.TmpSlab, max(16, nBlocks))

	// Pre-index all uses of nodes/phis defined in candidate loop headers in one O(N) pass
	// so each loop checks only its own header uses instead of rescanning the entire CFG.
	nInitNodes := len(f.Nodes)
	isCandHdr := SlabMake[bool](f.TmpSlab, nBlocks)
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.IsLoopHdr && b.Term == TermBranch && len(b.Preds) == 2 &&
			b.Succ0 != NoBlock && b.Succ1 != NoBlock &&
			b.Succ0 != b.Succ1 && b.Succ0 != bid && b.Succ1 != bid {
			isCandHdr[bid] = true
		}
	}
	type rotUse struct {
		useBlk uint16
		phiBlk uint16 // NoBlock for non-phi use, else block owning the Phi
	}
	type rotExtraUse struct {
		val    uint16
		useBlk uint16
		phiBlk uint16
	}
	useCount := SlabMake[uint32](f.TmpSlab, nInitNodes)
	countCandUse := func(v uint16) {
		if v == NoVal || int(v) >= nInitNodes {
			return
		}
		vn := &f.Nodes[v]
		if !vn.Dead && !vn.Op.IsConst() && int(vn.Block) < nBlocks && isCandHdr[vn.Block] {
			useCount[v]++
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			countCandUse(b.TermCond)
		}
		for _, pnid := range b.Phis {
			if f.Nodes[pnid].Dead {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				inp := f.PhiInputs[p.InStart+uint32(k)]
				if inp.Pred != NoBlock && rpoIdx[inp.Pred] >= 0 {
					countCandUse(inp.Val)
				}
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.forEachNodeUse(nd, countCandUse)
		}
	}
	useOff := SlabMakeNoZero[uint32](f.TmpSlab, nInitNodes+1)
	var totalCandUses uint32
	for i := 0; i < nInitNodes; i++ {
		useOff[i] = totalCandUses
		totalCandUses += useCount[i]
	}
	useOff[nInitNodes] = totalCandUses
	useBuf := SlabMakeNoZero[rotUse](f.TmpSlab, int(totalCandUses))
	useCur := SlabMakeNoZero[uint32](f.TmpSlab, nInitNodes)
	copy(useCur, useOff[:nInitNodes])
	addCandUse := func(v, useBlk, phiBlk uint16) {
		if v == NoVal || int(v) >= nInitNodes {
			return
		}
		vn := &f.Nodes[v]
		if !vn.Dead && !vn.Op.IsConst() && int(vn.Block) < nBlocks && isCandHdr[vn.Block] {
			idx := useCur[v]
			useBuf[idx] = rotUse{useBlk: useBlk, phiBlk: phiBlk}
			useCur[v] = idx + 1
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			addCandUse(b.TermCond, bid, NoBlock)
		}
		for _, pnid := range b.Phis {
			if f.Nodes[pnid].Dead {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				inp := f.PhiInputs[p.InStart+uint32(k)]
				if inp.Pred != NoBlock && rpoIdx[inp.Pred] >= 0 {
					addCandUse(inp.Val, inp.Pred, bid)
				}
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.forEachNodeUse(nd, func(v uint16) { addCandUse(v, bid, NoBlock) })
		}
	}
	var extraUses []rotExtraUse
	recordExtraUse := func(v, useBlk, phiBlk uint16) {
		if v == NoVal || int(v) >= nInitNodes {
			return
		}
		vn := &f.Nodes[v]
		if !vn.Dead && !vn.Op.IsConst() && int(vn.Block) < nBlocks && isCandHdr[vn.Block] {
			extraUses = append(extraUses, rotExtraUse{val: v, useBlk: useBlk, phiBlk: phiBlk})
		}
	}
	rewriteBodyEpoch := SlabMake[uint32](f.TmpSlab, nBlocks+16)[:nBlocks]
	rewritePhiEpoch := SlabMake[uint32](f.TmpSlab, nBlocks+16)[:nBlocks]
	var curRewriteEpoch uint32
	rewriteBodyBlks := SlabCap[uint16](f.TmpSlab, 16)
	rewritePhiBlks := SlabCap[uint16](f.TmpSlab, 16)

	anyRotated := false
	for pass := 0; pass < 1; pass++ {
		if pass > 0 {
			nBlocks = len(f.Blocks)
			if cap(f.RARPOIdx) < nBlocks {
				f.RARPOIdx = SlabMakeNoZero[int](f.Slab, nBlocks)
			} else {
				f.RARPOIdx = f.RARPOIdx[:nBlocks]
			}
			rpoIdx = f.RARPOIdx
			for i := range rpoIdx {
				rpoIdx[i] = -1
			}
			for i, bid := range f.RPO {
				rpoIdx[bid] = i
			}
			if cap(f.RAIdom) < nBlocks {
				f.RAIdom = SlabMakeNoZero[int](f.Slab, nBlocks)
			} else {
				f.RAIdom = f.RAIdom[:nBlocks]
			}
			idom = f.RAIdom
			for i := range idom {
				idom[i] = -1
			}
			if len(f.RPO) > 0 {
				idom[f.RPO[0]] = int(f.RPO[0])
				intersect := func(b1, b2 int) int {
					for b1 != b2 {
						for rpoIdx[b1] > rpoIdx[b2] {
							b1 = idom[b1]
						}
						for rpoIdx[b2] > rpoIdx[b1] {
							b2 = idom[b2]
						}
					}
					return b1
				}
				for {
					changed := false
					for ri := 1; ri < len(f.RPO); ri++ {
						bid := f.RPO[ri]
						newIDom := -1
						for _, p := range f.Blocks[bid].Preds {
							if rpoIdx[p] >= 0 && idom[p] >= 0 {
								if newIDom < 0 {
									newIDom = int(p)
								} else {
									newIDom = intersect(int(p), newIDom)
								}
							}
						}
						if newIDom >= 0 && idom[bid] != newIDom {
							idom[bid] = newIDom
							changed = true
						}
					}
					if !changed {
						break
					}
				}
			}
			if len(touched) < nBlocks {
				touched = make([]bool, nBlocks)
			} else {
				clear(touched[:nBlocks])
			}
			if len(natEpoch) < nBlocks {
				natEpoch = make([]uint32, nBlocks)
			}
		}
		rotated := false
		skippedTouched := false
		// Walk in reverse RPO so innermost loops rotate before enclosing outer loops!
		for ri := len(f.RPO) - 1; ri >= 0; ri-- {
			hdrID := f.RPO[ri]
			hdr := &f.Blocks[hdrID]
			if !hdr.IsLoopHdr || hdr.Term != TermBranch || len(hdr.Preds) != 2 {
				continue
			}
			if touched[hdrID] {
				skippedTouched = true
				continue
			}
			if hdr.Succ0 == NoBlock || hdr.Succ1 == NoBlock || hdr.Succ0 == hdr.Succ1 ||
				hdr.Succ0 == hdrID || hdr.Succ1 == hdrID || hdr.TermCond == NoVal {
				continue
			}
			hdrRPO := rpoIdx[hdrID]
			if hdrRPO <= 0 {
				continue
			}
			var preID, latchID uint16 = NoBlock, NoBlock
			for _, p := range hdr.Preds {
				pr := rpoIdx[p]
				if pr < 0 {
					continue
				}
				if pr < hdrRPO {
					if preID != NoBlock {
						preID = NoBlock
						break
					}
					preID = p
				} else if pr > hdrRPO {
					if latchID != NoBlock {
						latchID = NoBlock
						break
					}
					latchID = p
				}
			}
			if preID == NoBlock || latchID == NoBlock {
				continue
			}
			if touched[preID] || touched[latchID] {
				skippedTouched = true
				continue
			}
			pre := &f.Blocks[preID]
			latch := &f.Blocks[latchID]
			preIsJump := pre.Term == TermJump && pre.Succ0 == hdrID
			preIsBranch := pre.Term == TermBranch && (pre.Succ0 == hdrID || pre.Succ1 == hdrID) && pre.Succ0 != pre.Succ1
			if (!preIsJump && !preIsBranch) || latch.Term != TermJump || latch.Succ0 != hdrID {
				continue
			}
			var bodyID, exitID uint16
			var condTrueEntersBody bool
			if dominates(hdr.Succ0, latchID) && !dominates(hdr.Succ1, latchID) {
				bodyID, exitID, condTrueEntersBody = hdr.Succ0, hdr.Succ1, true
			} else if dominates(hdr.Succ1, latchID) && !dominates(hdr.Succ0, latchID) {
				bodyID, exitID, condTrueEntersBody = hdr.Succ1, hdr.Succ0, false
			} else {
				continue
			}
			if bodyID == hdrID || bodyID == preID || exitID == hdrID || exitID == preID || exitID == latchID {
				continue
			}
			if touched[bodyID] || touched[exitID] {
				skippedTouched = true
				continue
			}
			body := &f.Blocks[bodyID]
			exit := &f.Blocks[exitID]
			if body.IsLoopHdr || len(body.Preds) != 1 || body.Preds[0] != hdrID || len(body.Phis) != 0 {
				continue
			}
			exitHasLivePhi := false
			for _, pnid := range exit.Phis {
				if !f.Nodes[pnid].Dead {
					exitHasLivePhi = true
					break
				}
			}
			exitMultiPred := len(exit.Preds) != 1 || exit.Preds[0] != hdrID || exitHasLivePhi
			if exitMultiPred {
				hasHdrPred := false
				hasLatchPred := false
				for _, p := range exit.Preds {
					if p == hdrID {
						hasHdrPred = true
					}
					if p == latchID {
						hasLatchPred = true
					}
				}
				if !hasHdrPred || hasLatchPred {
					continue
				}
			}

			liveHdrNodes := 0
			okHdr := true
			for _, nid := range hdr.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				if !nd.Op.IsConst() {
					liveHdrNodes++
					if liveHdrNodes > 14 {
						okHdr = false
						break
					}
				}
				if !nd.Op.IsConst() && (!nd.Op.IsPure() || nd.Op == OpParam || nd.Op == OpPhi || nd.Op == OpNop ||
					nd.Op == OpHostBase || nd.Op == OpHostConstBase || nd.Op == OpCopy) {
					okHdr = false
					break
				}
			}
			if !okHdr || len(f.Nodes)+2*liveHdrNodes+len(hdr.Phis)+4 >= MaxNodes {
				continue
			}

			type phiPair struct {
				phiID   uint16
				initVal uint16
				nextVal uint16
			}
			phiPairs := make([]phiPair, 0, len(hdr.Phis))
			phiIdxOf := make(map[uint16]int, len(hdr.Phis))
			okPhis := true
			for _, pnid := range hdr.Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				p := &f.Phis[f.Nodes[pnid].Arg0]
				var initV, nextV uint16 = NoVal, NoVal
				for k := uint16(0); k < p.InCount; k++ {
					inp := f.PhiInputs[p.InStart+uint32(k)]
					if inp.Pred == preID {
						initV = inp.Val
					} else if inp.Pred == latchID {
						nextV = inp.Val
					}
				}
				if initV == NoVal || nextV == NoVal {
					okPhis = false
					break
				}
				phiIdxOf[pnid] = len(phiPairs)
				phiPairs = append(phiPairs, phiPair{phiID: pnid, initVal: initV, nextVal: nextV})
			}
			if !okPhis {
				continue
			}

			// Reject if any hdr.phi's initVal or nextVal is defined inside hdr.Nodes
			// (since hdr.Nodes will be retired/deleted).
			hdrNodeSet := make(map[uint16]bool, liveHdrNodes)
			for _, nid := range hdr.Nodes {
				if !f.Nodes[nid].Dead && !f.Nodes[nid].Op.IsConst() {
					hdrNodeSet[nid] = true
				}
			}
			for _, pp := range phiPairs {
				if hdrNodeSet[pp.initVal] || hdrNodeSet[pp.nextVal] {
					okPhis = false
					break
				}
			}
			if !okPhis {
				continue
			}

			// Ensure exitID is not itself a loop header at this depth.
			if exit.LoopDepth >= hdr.LoopDepth && exit.IsLoopHdr {
				continue
			}

			curNat++
			natEpoch[hdrID] = curNat
			natQ = natQ[:0]
			if natEpoch[latchID] != curNat {
				natEpoch[latchID] = curNat
				natQ = append(natQ, latchID)
			}
			for qi := 0; qi < len(natQ); qi++ {
				for _, p := range f.Blocks[natQ[qi]].Preds {
					if rpoIdx[p] >= 0 && natEpoch[p] != curNat {
						natEpoch[p] = curNat
						natQ = append(natQ, p)
					}
				}
			}
			// Compute actual max-RPO block inside the natural loop for body.LoopEndBlk.
			maxNatBlk := latchID
			maxNatRPO := rpoIdx[latchID]
			for _, nb := range natQ {
				if rpoIdx[nb] > maxNatRPO {
					maxNatRPO = rpoIdx[nb]
					maxNatBlk = nb
				}
			}
			// Check only uses of hdr.Nodes and hdr.Phis via the O(N) CSR index (plus any
			// uses introduced by earlier rotations in this pass).
			var phiNeedsBuf [16]bool
			var phiNeedsExit []bool
			if len(phiPairs) <= len(phiNeedsBuf) {
				phiNeedsExit = phiNeedsBuf[:len(phiPairs)]
			} else {
				phiNeedsExit = make([]bool, len(phiPairs))
			}
			badUse := false
			for _, nid := range hdr.Nodes {
				if f.Nodes[nid].Dead || f.Nodes[nid].Op.IsConst() || int(nid) >= nInitNodes {
					continue
				}
				for ui := useOff[nid]; ui < useOff[nid+1]; ui++ {
					u := useBuf[ui]
					if u.phiBlk == hdrID || (u.phiBlk == NoBlock && u.useBlk == hdrID) {
						continue
					}
					if (u.phiBlk != NoBlock && retiredHdr[u.phiBlk]) || (u.phiBlk == NoBlock && retiredHdr[u.useBlk]) {
						continue
					}
					if u.phiBlk != NoBlock || u.useBlk != hdrID {
						badUse = true
						break
					}
				}
				if badUse {
					break
				}
			}
			if !badUse {
				for pi, pp := range phiPairs {
					if int(pp.phiID) >= nInitNodes {
						continue
					}
					for ui := useOff[pp.phiID]; ui < useOff[pp.phiID+1]; ui++ {
						u := useBuf[ui]
						if u.phiBlk == hdrID || (u.phiBlk == NoBlock && u.useBlk == hdrID) {
							continue
						}
						if (u.phiBlk != NoBlock && retiredHdr[u.phiBlk]) || (u.phiBlk == NoBlock && retiredHdr[u.useBlk]) {
							continue
						}
						if natEpoch[u.useBlk] != curNat {
							if dominates(exitID, u.useBlk) {
								phiNeedsExit[pi] = true
							} else if !dominates(bodyID, u.useBlk) {
								badUse = true
								break
							}
						}
					}
					if badUse {
						break
					}
				}
			}
			if !badUse && len(extraUses) > 0 {
				for _, eu := range extraUses {
					if eu.phiBlk == hdrID || (eu.phiBlk == NoBlock && eu.useBlk == hdrID) {
						continue
					}
					if hdrNodeSet[eu.val] {
						if eu.phiBlk != NoBlock || eu.useBlk != hdrID {
							badUse = true
							break
						}
					} else if pi, ok := phiIdxOf[eu.val]; ok {
						if int(eu.useBlk) < len(natEpoch) && natEpoch[eu.useBlk] != curNat {
							if int(eu.useBlk) < nBlocks && dominates(exitID, eu.useBlk) {
								phiNeedsExit[pi] = true
							} else if int(eu.useBlk) >= nBlocks || !dominates(bodyID, eu.useBlk) {
								badUse = true
								break
							}
						}
					}
				}
			}
			if exitMultiPred {
				for _, need := range phiNeedsExit {
					if need {
						badUse = true
						break
					}
				}
			}
			if badUse {
				continue
			}

			cloneNodesInto := func(dstBlk uint16, srcNodes []uint16, srcCond uint16, useNext bool) uint16 {
				subMap := make(map[uint16]uint16, len(phiPairs)+liveHdrNodes)
				for _, pp := range phiPairs {
					if useNext {
						subMap[pp.phiID] = pp.nextVal
					} else {
						subMap[pp.phiID] = pp.initVal
					}
				}
				mapV := func(v uint16) uint16 {
					if v == NoVal {
						return v
					}
					if nv, ok := subMap[v]; ok {
						return nv
					}
					return v
				}
				for _, nid := range srcNodes {
					orig := f.Nodes[nid]
					if orig.Dead || orig.Op.IsConst() {
						continue
					}
					c := orig
					c.Block = dstBlk
					c.PhysReg = RegNone
					c.HomeSlot = NoSlot
					if !c.Op.IsConst() {
						c.Arg0 = mapV(c.Arg0)
						recordExtraUse(c.Arg0, dstBlk, NoBlock)
						if c.Arg1 != NoVal && c.Op != OpI32Eqz && c.Op != OpI64Eqz {
							c.Arg1 = mapV(c.Arg1)
							recordExtraUse(c.Arg1, dstBlk, NoBlock)
						}
						if c.Op == OpSelect || c.Op == OpV128Ternary || c.Op == OpMemCopy || c.Op == OpMemFill {
							c.Arg2 = mapV(c.Arg2)
							recordExtraUse(c.Arg2, dstBlk, NoBlock)
						}
					}
					newID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, c)
					f.Blocks[dstBlk].Nodes = SlabAppendOne(f.Slab,

						f.Blocks[dstBlk].Nodes, newID)
					subMap[nid] = newID
				}
				resCond := mapV(srcCond)
				recordExtraUse(resCond, dstBlk, NoBlock)
				return resCond
			}

			preNodesBefore := len(f.Blocks[preID].Nodes)
			nodesBefore := len(f.Nodes)
			extraBefore := len(extraUses)
			preCond := cloneNodesInto(preID, hdr.Nodes, hdr.TermCond, false)
			knownPre, preTaken := evalConstCond(preCond)
			if knownPre && preTaken != condTrueEntersBody {
				// Roll back cloned nodes for 0-trip constant loop.
				f.Blocks[preID].Nodes = f.Blocks[preID].Nodes[:preNodesBefore]
				f.Nodes = f.Nodes[:nodesBefore]
				extraUses = extraUses[:extraBefore]
				continue
			}
			alwaysEnters := knownPre && preTaken == condTrueEntersBody
			guardInHdr := false
			if alwaysEnters {
				f.Blocks[preID].Nodes = f.Blocks[preID].Nodes[:preNodesBefore]
				f.Nodes = f.Nodes[:nodesBefore]
				extraUses = extraUses[:extraBefore]
			} else if exitMultiPred {
				f.Blocks[preID].Nodes = f.Blocks[preID].Nodes[:preNodesBefore]
				f.Nodes = f.Nodes[:nodesBefore]
				extraUses = extraUses[:extraBefore]
				continue
			} else if !preIsJump {
				f.Blocks[preID].Nodes = f.Blocks[preID].Nodes[:preNodesBefore]
				f.Nodes = f.Nodes[:nodesBefore]
				extraUses = extraUses[:extraBefore]
				if len(f.Blocks) >= MaxBlocks-4 {
					continue
				}
				guardInHdr = true
			}
			origHdrNodes := hdr.Nodes
			origHdrCond := hdr.TermCond
			latchCond := cloneNodesInto(latchID, origHdrNodes, origHdrCond, true)

			var prehdrID uint16 = hdrID
			var guardCond uint16 = preCond
			if guardInHdr {
				prehdrID = uint16(len(f.Blocks))
				f.AppendBlock(Block{
					ID:         prehdrID,
					LoopDepth:  pre.LoopDepth,
					LoopEndBlk: NoBlock,
					Preds:      SlabU16_1(f.Slab, hdrID),
					Term:       TermJump,
					TermCond:   NoVal,
					Succ0:      bodyID,
					Succ1:      NoBlock,
				})
				touched = append(touched, true)
				retiredHdr = append(retiredHdr, false)
				natEpoch = append(natEpoch, 0)
				rewriteBodyEpoch = append(rewriteBodyEpoch, 0)
				rewritePhiEpoch = append(rewritePhiEpoch, 0)
				pre = &f.Blocks[preID]
				hdr = &f.Blocks[hdrID]
				body = &f.Blocks[bodyID]
				latch = &f.Blocks[latchID]
				exit = &f.Blocks[exitID]
				hdr.Nodes = nil
				guardCond = cloneNodesInto(hdrID, origHdrNodes, origHdrCond, false)
			}

			constDstID := preID
			if guardInHdr {
				constDstID = hdrID
			}
			var keepConsts []uint16
			for _, nid := range origHdrNodes {
				if !f.Nodes[nid].Dead && f.Nodes[nid].Op.IsConst() {
					f.Nodes[nid].Block = constDstID
					keepConsts = append(keepConsts, nid)
				} else {
					f.Nodes[nid].Dead = true
				}
			}
			if !guardInHdr {
				hdr.Nodes = hdr.Nodes[:0]
			}
			if len(keepConsts) > 0 {
				dstB := &f.Blocks[constDstID]
				dstB.Nodes = SlabPrependU16(f.Slab, keepConsts, dstB.Nodes)
			}
			body.Phis = hdr.Phis
			hdr.Phis = nil
			body.IsLoopHdr = true
			hdr.IsLoopHdr = false
			body.LoopEndBlk = maxNatBlk
			hdr.LoopEndBlk = NoBlock
			hdr.LoopDepth = pre.LoopDepth
			if exit.LoopDepth >= body.LoopDepth {
				exit.LoopDepth = pre.LoopDepth
			}
			for _, pnid := range body.Phis {
				f.Nodes[pnid].Block = bodyID
				p := &f.Phis[f.Nodes[pnid].Arg0]
				p.Block = bodyID
				livePhi := !f.Nodes[pnid].Dead
				for k := uint16(0); k < p.InCount; k++ {
					inp := &f.PhiInputs[p.InStart+uint32(k)]
					if inp.Pred == preID {
						inp.Pred = prehdrID
					}
					if livePhi {
						useB := inp.Pred
						if int(useB) >= nBlocks {
							useB = hdrID
						}
						recordExtraUse(inp.Val, useB, bodyID)
					}
				}
			}

			if guardInHdr {
				hdr.Term = TermBranch
				hdr.TermCond = guardCond
				if condTrueEntersBody {
					hdr.Succ0 = prehdrID
					hdr.Succ1 = exitID
				} else {
					hdr.Succ0 = exitID
					hdr.Succ1 = prehdrID
				}
				hdr.Preds = SlabU16_1(f.Slab, preID)
				body.Preds = SlabU16_2(f.Slab, prehdrID, latchID)
				exit.Preds = SlabU16_2(f.Slab, hdrID, latchID)
			} else {
				hdr.Term = TermJump
				hdr.Succ0 = bodyID
				hdr.Succ1 = NoBlock
				hdr.TermCond = NoVal
				hdr.Preds = SlabU16_1(f.Slab, preID)

				body.Preds = SlabU16_2(f.Slab, hdrID, latchID)

				if alwaysEnters {
					if preIsJump {
						pre.Term = TermJump
						pre.Succ0 = hdrID
						pre.Succ1 = NoBlock
						pre.TermCond = NoVal
					}
					if exitMultiPred {
						for i, p := range exit.Preds {
							if p == hdrID {
								exit.Preds[i] = latchID
							}
						}
						for _, pnid := range exit.Phis {
							if f.Nodes[pnid].Dead {
								continue
							}
							ep := &f.Phis[f.Nodes[pnid].Arg0]
							for k := uint16(0); k < ep.InCount; k++ {
								inp := &f.PhiInputs[ep.InStart+uint32(k)]
								if inp.Pred == hdrID {
									inp.Pred = latchID
									if pi, ok := phiIdxOf[inp.Val]; ok {
										inp.Val = phiPairs[pi].nextVal
									}
									recordExtraUse(inp.Val, latchID, exitID)
								}
							}
						}
					} else {
						exit.Preds = SlabU16_1(f.Slab, latchID)
					}
				} else {
					pre.Term = TermBranch
					pre.TermCond = preCond
					if condTrueEntersBody {
						pre.Succ0 = hdrID
						pre.Succ1 = exitID
					} else {
						pre.Succ0 = exitID
						pre.Succ1 = hdrID
					}
					exit.Preds = SlabU16_2(f.Slab, preID, latchID)
				}
			}

			latch.Term = TermBranch
			latch.TermCond = latchCond
			if condTrueEntersBody {
				latch.Succ0 = bodyID
				latch.Succ1 = exitID
			} else {
				latch.Succ0 = exitID
				latch.Succ1 = bodyID
			}

			guardPred := preID
			if guardInHdr {
				guardPred = hdrID
			}
			var exitRemap map[uint16]uint16
			for pi, pp := range phiPairs {
				if !phiNeedsExit[pi] {
					continue
				}
				if exitRemap == nil {
					exitRemap = make(map[uint16]uint16, len(phiPairs))
				}
				if alwaysEnters {
					exitRemap[pp.phiID] = pp.nextVal
					continue
				}
				phiIdx := uint16(len(f.Phis))
				inStart := uint32(len(f.PhiInputs))
				f.PhiInputs = SlabAppend(f.Slab,

					f.PhiInputs,
					PhiInput{Pred: guardPred, Val: pp.initVal},
					PhiInput{Pred: latchID, Val: pp.nextVal},
				)
				recordExtraUse(pp.initVal, guardPred, exitID)
				recordExtraUse(pp.nextVal, latchID, exitID)
				exID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op:       OpPhi,
						Typ:      f.Nodes[pp.phiID].Typ,
						Arg0:     phiIdx,
						Arg1:     NoVal,
						Arg2:     NoVal,
						Block:    exitID,
						PhysReg:  RegNone,
						HomeSlot: NoSlot,
						IsGCRef:  f.Nodes[pp.phiID].IsGCRef,
						RefKind:  f.Nodes[pp.phiID].RefKind,
					})
				f.Phis = SlabAppendOne(f.Slab,

					f.Phis, PhiDesc{
						ValID:   exID,
						Block:   exitID,
						InStart: inStart,
						InCount: 2,
					})
				exit.Phis = SlabAppendOne(f.Slab,

					exit.Phis, exID)
				exitRemap[pp.phiID] = exID
			}
			if len(exitRemap) > 0 {
				subEx := func(v uint16) uint16 {
					if nv, ok := exitRemap[v]; ok {
						return nv
					}
					return v
				}
				curRewriteEpoch++
				rewriteBodyBlks = rewriteBodyBlks[:0]
				rewritePhiBlks = rewritePhiBlks[:0]
				markRewrite := func(useBlk, phiBlk uint16) {
					if !dominates(exitID, useBlk) {
						return
					}
					if phiBlk == NoBlock {
						if int(useBlk) < len(rewriteBodyEpoch) && rewriteBodyEpoch[useBlk] != curRewriteEpoch {
							rewriteBodyEpoch[useBlk] = curRewriteEpoch
							rewriteBodyBlks = append(rewriteBodyBlks, useBlk)
						}
					} else if int(phiBlk) < len(rewritePhiEpoch) && rewritePhiEpoch[phiBlk] != curRewriteEpoch {
						rewritePhiEpoch[phiBlk] = curRewriteEpoch
						rewritePhiBlks = append(rewritePhiBlks, phiBlk)
					}
				}
				for oldV := range exitRemap {
					if int(oldV) < nInitNodes {
						for ui := useOff[oldV]; ui < useOff[oldV+1]; ui++ {
							u := useBuf[ui]
							markRewrite(u.useBlk, u.phiBlk)
						}
					}
				}
				for _, eu := range extraUses {
					if _, ok := exitRemap[eu.val]; ok {
						markRewrite(eu.useBlk, eu.phiBlk)
					}
				}
				for _, bid := range rewriteBodyBlks {
					b := &f.Blocks[bid]
					if b.TermCond != NoVal {
						nv := subEx(b.TermCond)
						if nv != b.TermCond {
							b.TermCond = nv
							recordExtraUse(nv, bid, NoBlock)
						}
					}
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead || nd.Op.IsConst() {
							continue
						}
						switch nd.Op {
						case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpReturn:
							for k := uint16(0); k < nd.Arg1; k++ {
								ov := f.ExtraArgs[nd.Arg0+k]
								nv := subEx(ov)
								if nv != ov {
									f.ExtraArgs[nd.Arg0+k] = nv
									recordExtraUse(nv, bid, NoBlock)
								}
							}
							if nd.Op == OpCallIndirect {
								if nv := subEx(nd.Arg2); nv != nd.Arg2 {
									nd.Arg2 = nv
									recordExtraUse(nv, bid, NoBlock)
								}
							}
						case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
							if nv := subEx(nd.Arg0); nv != nd.Arg0 {
								nd.Arg0 = nv
								recordExtraUse(nv, bid, NoBlock)
							}
							if nv := subEx(nd.Arg1); nv != nd.Arg1 {
								nd.Arg1 = nv
								recordExtraUse(nv, bid, NoBlock)
							}
							if nv := subEx(nd.Arg2); nv != nd.Arg2 {
								nd.Arg2 = nv
								recordExtraUse(nv, bid, NoBlock)
							}
						case OpParam, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop, OpPhi:
						case OpLoad:
							if nv := subEx(nd.Arg0); nv != nd.Arg0 {
								nd.Arg0 = nv
								recordExtraUse(nv, bid, NoBlock)
							}
							if nd.Sub&MemConstBaseFlag != 0 {
								if nv := subEx(nd.Arg2); nv != nd.Arg2 {
									nd.Arg2 = nv
									recordExtraUse(nv, bid, NoBlock)
								}
							}
						case OpStore:
							if nv := subEx(nd.Arg0); nv != nd.Arg0 {
								nd.Arg0 = nv
								recordExtraUse(nv, bid, NoBlock)
							}
							if nv := subEx(nd.Arg1); nv != nd.Arg1 {
								nd.Arg1 = nv
								recordExtraUse(nv, bid, NoBlock)
							}
							if nd.Sub&MemConstBaseFlag != 0 {
								if nv := subEx(nd.Arg2); nv != nd.Arg2 {
									nd.Arg2 = nv
									recordExtraUse(nv, bid, NoBlock)
								}
							}
						default:
							if nv := subEx(nd.Arg0); nv != nd.Arg0 {
								nd.Arg0 = nv
								recordExtraUse(nv, bid, NoBlock)
							}
							if nd.Arg1 != NoVal && nd.Op != OpCopy && nd.Op != OpHostBase && nd.Op != OpGlobalSet && nd.Op != OpSpillGap && nd.Op != OpI32Eqz && nd.Op != OpI64Eqz {
								if nv := subEx(nd.Arg1); nv != nd.Arg1 {
									nd.Arg1 = nv
									recordExtraUse(nv, bid, NoBlock)
								}
							}
						}
					}
				}
				for _, bid := range rewritePhiBlks {
					b := &f.Blocks[bid]
					for _, pnid := range b.Phis {
						if f.Nodes[pnid].Dead {
							continue
						}
						p := &f.Phis[f.Nodes[pnid].Arg0]
						for k := uint16(0); k < p.InCount; k++ {
							inp := &f.PhiInputs[p.InStart+uint32(k)]
							if inp.Pred != NoBlock && int(inp.Pred) < len(rpoIdx) && rpoIdx[inp.Pred] >= 0 && dominates(exitID, inp.Pred) {
								if nv := subEx(inp.Val); nv != inp.Val {
									inp.Val = nv
									recordExtraUse(nv, inp.Pred, bid)
								}
							}
						}
					}
				}
			}

			touched[preID] = true
			touched[hdrID] = true
			retiredHdr[hdrID] = true
			touched[bodyID] = true
			touched[latchID] = true
			touched[exitID] = true
			rotated = true
		}
		if !rotated {
			break
		}
		anyRotated = true
		f.ComputeRPO()
		if !skippedTouched {
			break
		}
	}
	return anyRotated
}

// unrollCountedLoops performs exact 2x scalar unrolling on tight single-block
// bottom-tested call-free loops whose constant trip count T is guaranteed even
// (T >= 4 && T%2 == 0). Halves branch/latch overhead and exposes back-to-back
// loads/stores & independent ALU chains with zero epilogue and exact trap/FP order.

func (f *zColdFunc) runLICM(guardMode bool, memBelow4GiB bool, memMinBytes uint64, calleeClobbers []CalleeClobber, idomValid bool, v6ReadOnly bool, fastTier bool) (bool, bool) {
	promotedDiamond := false
	hoistedConstLoad := false
	splitAnyExit := false
	if !fastTier {
		f.foldSafeAddOffsets(guardMode, memBelow4GiB, false)
	}
	var rpoIdx, idom []int
	if idomValid && len(f.RAIdom) == len(f.Blocks) && len(f.RARPOIdx) == len(f.Blocks) {
		rpoIdx = f.RARPOIdx
		idom = f.RAIdom
	} else {
		// Map block ID -> RPO index for dominance/preheader checks.
		if cap(f.RARPOIdx) < len(f.Blocks) {
			nB := len(f.Blocks)
			f.RARPOIdx = SlabMakeNoZero[int](f.Slab, max(nB+nB/4, nB+64))[:nB]
		} else {
			f.RARPOIdx = f.RARPOIdx[:len(f.Blocks)]
		}
		rpoIdx = f.RARPOIdx
		for i := range rpoIdx {
			rpoIdx[i] = -1
		}
		for i, bid := range f.RPO {
			rpoIdx[bid] = i
		}

		// Compute exact immediate dominators (Cooper-Harvey-Kennedy over RPO).
		if cap(f.RAIdom) < len(f.Blocks) {
			nB := len(f.Blocks)
			f.RAIdom = SlabMakeNoZero[int](f.Slab, max(nB+nB/4, nB+64))[:nB]
		} else {
			f.RAIdom = f.RAIdom[:len(f.Blocks)]
		}
		idom = f.RAIdom
		for i := range idom {
			idom[i] = -1
		}
		if len(f.RPO) > 0 {
			idom[f.RPO[0]] = int(f.RPO[0])
			intersect := func(b1, b2 int) int {
				for b1 != b2 {
					for rpoIdx[b1] > rpoIdx[b2] {
						b1 = idom[b1]
					}
					for rpoIdx[b2] > rpoIdx[b1] {
						b2 = idom[b2]
					}
				}
				return b1
			}
			for {
				changed := false
				for _, bid := range f.RPO[1:] {
					newIDom := -1
					for _, p := range f.Blocks[bid].Preds {
						if rpoIdx[p] >= 0 && idom[p] >= 0 {
							if newIDom < 0 {
								newIDom = int(p)
							} else {
								newIDom = intersect(int(p), newIDom)
							}
						}
					}
					if newIDom >= 0 && idom[bid] != newIDom {
						idom[bid] = newIDom
						changed = true
					}
				}
				if !changed {
					break
				}
			}
		}
	}
	domIn, domOut := f.buildDomTimes(idom)
	dominates := func(a, b uint16) bool {
		ia := domIn[a]
		return ia != 0 && ia <= domIn[b] && domOut[b] <= domOut[a]
	}

	// Dominator-based CSE for immutable/idempotent WasmGC v6 metadata ops
	// (OpGCV6AsNonNull, OpGCV6Decode, OpGCV6ArrayLen, and payload addr+8).
	// Unifying dominated duplicates BEFORE loop hoisting lets LICM hoist one
	// shared base/len/payload out of loops and lets elimGCV6BoundsChecks match
	// a single canonical arrLen SSA value across all blocks.
	if f.OpFlags&FlagGC != 0 {
		rareCSEGC(f.Func, domIn, domOut)
	}

	// Compute alwaysTraps: blocks that can only reach TermTrap (including
	// multi-block panic/abort diamonds). Side effects in always-trapping blocks
	// never return to the loop and do not inhibit LICM.
	licmMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(licmMark)
	alwaysTraps := SlabMake[bool](f.TmpSlab, len(f.Blocks))
	for ri := len(f.RPO) - 1; ri >= 0; ri-- {
		bid := f.RPO[ri]
		b := &f.Blocks[bid]
		switch b.Term {
		case TermTrap:
			alwaysTraps[bid] = true
		case TermJump:
			if b.Succ0 != NoBlock && alwaysTraps[b.Succ0] {
				alwaysTraps[bid] = true
			}
		case TermBranch:
			if b.Succ0 != NoBlock && b.Succ1 != NoBlock && alwaysTraps[b.Succ0] && alwaysTraps[b.Succ1] {
				alwaysTraps[bid] = true
			}
		}
	}

	natEpoch := SlabMake[uint32](f.TmpSlab, len(f.Blocks))
	var curNatEpoch uint32
	natBlks := SlabCap[uint16](f.TmpSlab, len(f.Blocks))
	var addUseCnt []int32
	var addUseEp []uint32
	var curAddEp uint32
	resetAddUse := func() {
		if len(addUseCnt) < len(f.Nodes) {
			sz := max(len(f.Nodes)+256, len(addUseCnt)*2)
			if sz > MaxNodes {
				sz = MaxNodes
			}
			addUseCnt = SlabMakeNoZero[int32](f.TmpSlab, sz)
			addUseEp = SlabMake[uint32](f.TmpSlab, sz)
			curAddEp = 0
		}
		curAddEp++
	}
	bumpAddUse := func(v uint16) {
		if v != NoVal && int(v) < len(addUseCnt) {
			if addUseEp[v] != curAddEp {
				addUseEp[v] = curAddEp
				addUseCnt[v] = 1
			} else {
				addUseCnt[v]++
			}
		}
	}
	getAddUse := func(v uint16) int32 {
		if v != NoVal && int(v) < len(addUseCnt) && addUseEp[v] == curAddEp {
			return addUseCnt[v]
		}
		return 0
	}
	reassocChanged := false

	for _, hdrID := range f.RPO {
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		endRPO := hdrRPO
		hasBack := false
		reducible := true
		for _, p := range hdr.Preds {
			if rpoIdx[p] >= hdrRPO {
				hasBack = true
				if !dominates(hdrID, p) {
					reducible = false
					break
				}
				if rpoIdx[p] > endRPO {
					endRPO = rpoIdx[p]
				}
			}
		}
		if !hasBack || !reducible {
			continue
		}
		if hdr.LoopEndBlk != NoBlock && int(hdr.LoopEndBlk) < len(rpoIdx) && rpoIdx[hdr.LoopEndBlk] > endRPO {
			endRPO = rpoIdx[hdr.LoopEndBlk]
		}
		if hdrRPO <= 0 {
			continue
		}
		// Find unique preheader (single predecessor before hdrRPO).
		var preID uint16 = NoBlock
		preCount := 0
		for _, p := range hdr.Preds {
			if rpoIdx[p] >= 0 && rpoIdx[p] < hdrRPO {
				preID = p
				preCount++
			}
		}
		if preCount != 1 || preID == NoBlock {
			continue
		}
		preUncond := f.Blocks[preID].Term == TermJump
		// Compute exact natural loop membership (blocks reaching a backedge of hdrID)
		// BEFORE scanning for loop stores/calls/globals, so exit merge blocks sitting
		// inside hdrRPO..endRPO (e.g. `(loop (if cond (then ... br 1)))` exit stores)
		// do not falsely poison a store-free inner loop!
		curNatEpoch++
		natBlks = natBlks[:0]
		natEpoch[hdrID] = curNatEpoch
		natBlks = append(natBlks, hdrID)
		for _, p := range hdr.Preds {
			if rpoIdx[p] >= hdrRPO && natEpoch[p] != curNatEpoch {
				natEpoch[p] = curNatEpoch
				natBlks = append(natBlks, p)
			}
		}
		for qi := 1; qi < len(natBlks) && reducible; qi++ {
			for _, p := range f.Blocks[natBlks[qi]].Preds {
				if rpoIdx[p] >= 0 && natEpoch[p] != curNatEpoch {
					if !dominates(hdrID, p) {
						reducible = false
						break
					}
					natEpoch[p] = curNatEpoch
					natBlks = append(natBlks, p)
				}
			}
		}
		if !reducible || (fastTier && len(natBlks) > 128) {
			continue
		}

		// Check if loop body has any store, call, or global.set.
		type loopStoreInfo struct {
			base uint16
			off  uint32
			sz   uint32
		}
		var loopStores [8]loopStoreInfo
		loopStoreCount := 0
		loopHasUnknownStore := false
		loopHasGCStore := false
		loopHasArrayStore := false
		loopHasGCAlloc := false
		loopHasGCOps := false
		loopHasCall := false
		loopHasMemClobberCall := false
		loopHasGCClobberCall := false
		gcStructGetUnaliased := func(nd *Node) bool {
			if v6ReadOnly {
				return true
			}
			if nd.Flags&FlagGCArrayAccess != 0 {
				return !loopHasGCClobberCall && !loopHasArrayStore
			}
			return nd.Sub&MemConstBaseFlag != 0 || (!loopHasGCClobberCall && !loopHasGCStore)
		}
		var loopWrittenGlobals uint64 // bitmask for globals 0..63
		loopWritesHighGlobal := false
		for _, bid := range natBlks {
			b := &f.Blocks[bid]
			if alwaysTraps[bid] {
				continue
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				if nd.Op == OpCall {
					loopHasCall = true
					if f.HasAllocCall {
						loopHasGCAlloc = true
					}
					tgt := int(nd.Imm32)
					if tgt >= 0 && tgt < len(calleeClobbers) && calleeClobbers[tgt].GlobalsValid {
						loopWrittenGlobals |= calleeClobbers[tgt].WrittenGlobals
						if calleeClobbers[tgt].WritesHighGlobal {
							loopWritesHighGlobal = true
						}
						if !calleeClobbers[tgt].NoMemWrite {
							loopHasMemClobberCall = true
						}
						if !calleeClobbers[tgt].NoGCWrite {
							loopHasGCClobberCall = true
						}
					} else {
						loopWrittenGlobals = ^uint64(0)
						loopWritesHighGlobal = true
						loopHasMemClobberCall = true
						loopHasGCClobberCall = true
					}
				} else if nd.Op == OpCallIndirect {
					loopHasCall = true
					loopHasMemClobberCall = true
					loopHasGCClobberCall = true
					if f.HasAllocCall {
						loopHasGCAlloc = true
					}
					loopWrittenGlobals = ^uint64(0)
					loopWritesHighGlobal = true
				} else if nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc {
					loopHasGCAlloc = true
				} else if nd.Op == OpGCV6Decode || nd.Op == OpGCV6StructGet || nd.Op == OpGCV6RefFunc {
					loopHasGCOps = true
				} else if nd.Op == OpStore {
					if loopStoreCount < len(loopStores) {
						loopStores[loopStoreCount] = loopStoreInfo{
							base: nd.Arg0,
							off:  nd.Imm32,
							sz:   uint32(MemSizeBytes(nd.Sub &^ MemFlagMask)),
						}
						loopStoreCount++
					} else {
						loopHasUnknownStore = true
					}
				} else if nd.Op == OpMemGrow {
					loopHasCall = true
					loopHasMemClobberCall = true
					loopHasUnknownStore = true
				} else if nd.Op == OpMemCopy || nd.Op == OpMemFill {
					loopHasUnknownStore = true
				} else if nd.Op == OpGCV6StructSet {
					if nd.Flags&FlagGCArrayAccess != 0 {
						loopHasArrayStore = true
					} else {
						loopHasGCStore = true
					}
				} else if nd.Op == OpGlobalSet {
					if nd.Imm32 < 64 {
						loopWrittenGlobals |= 1 << nd.Imm32
					} else {
						loopWritesHighGlobal = true
					}
				}
			}
		}
		unwrapBaseConst := func(v uint16) (uint16, uint32) {
			if v == NoVal || int(v) >= len(f.Nodes) {
				return v, 0
			}
			nd := &f.Nodes[v]
			if nd.Dead {
				return v, 0
			}
			if nd.Op == OpI32Add && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
				if f.Nodes[nd.Arg1].Op == OpConstI32 {
					return nd.Arg0, uint32(f.Nodes[nd.Arg1].Imm64)
				}
				if f.Nodes[nd.Arg0].Op == OpConstI32 {
					return nd.Arg1, uint32(f.Nodes[nd.Arg0].Imm64)
				}
			} else if nd.Op == OpI32Sub && nd.Arg0 != NoVal && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
				return nd.Arg0, -uint32(f.Nodes[nd.Arg1].Imm64)
			}
			return v, 0
		}
		// Extract bounds [lo, hi] for a counted non-negative ascending header IV
		// `phi(initC, phi + stepC)` bounded by a header exit guard `phi < limitC` / `<= limitC`.
		countedIVBounds := func(v uint16) (uint64, uint64, bool) {
			if v == NoVal || int(v) >= len(f.Nodes) {
				return 0, 0, false
			}
			pn := &f.Nodes[v]
			if pn.Dead || pn.Op != OpPhi || pn.Typ != MtI32 || pn.Block != hdrID {
				return 0, 0, false
			}
			pd := &f.Phis[pn.Arg0]
			if pd.InCount != 2 {
				return 0, 0, false
			}
			var initV, backV uint16 = NoVal, NoVal
			for k := uint16(0); k < 2; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred == preID {
					initV = inp.Val
				} else {
					backV = inp.Val
				}
			}
			if initV == NoVal || backV == NoVal || f.Nodes[initV].Op != OpConstI32 {
				return 0, 0, false
			}
			initC := int32(f.Nodes[initV].Imm64)
			if initC < 0 || initC > 0x3FFF_FFFF {
				return 0, 0, false
			}
			bn := &f.Nodes[backV]
			if bn.Dead || bn.Op != OpI32Add {
				return 0, 0, false
			}
			var stepC int32
			if bn.Arg0 == v && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op == OpConstI32 {
				stepC = int32(f.Nodes[bn.Arg1].Imm64)
			} else if bn.Arg1 == v && bn.Arg0 != NoVal && f.Nodes[bn.Arg0].Op == OpConstI32 {
				stepC = int32(f.Nodes[bn.Arg0].Imm64)
			} else {
				return 0, 0, false
			}
			if stepC <= 0 || stepC > 256 {
				return 0, 0, false
			}
			if hdr.Term != TermBranch || hdr.TermCond == NoVal || hdr.Succ0 == hdrID || hdr.Succ1 == hdrID {
				return 0, 0, false
			}
			// Only trust the header exit guard for stores in loop body blocks
			// guarded by hdr's branch — if hdr itself contains a store, that store
			// executes BEFORE hdr.TermCond is checked (so v can exceed lim).
			for _, hnid := range hdr.Nodes {
				if hnd := &f.Nodes[hnid]; !hnd.Dead && hnd.Op == OpStore {
					return 0, 0, false
				}
			}
			// Determine which successor stays inside the loop.
			s0In := hdr.Succ0 != NoBlock && int(hdr.Succ0) < len(natEpoch) && natEpoch[hdr.Succ0] == curNatEpoch
			s1In := hdr.Succ1 != NoBlock && int(hdr.Succ1) < len(natEpoch) && natEpoch[hdr.Succ1] == curNatEpoch
			if s0In == s1In {
				return 0, 0, false
			}
			cond := hdr.TermCond
			inWhenTrue := s0In
			for hops := 0; hops < 2 && cond != NoVal && f.Nodes[cond].Op == OpI32Eqz; hops++ {
				cond = f.Nodes[cond].Arg0
				inWhenTrue = !inWhenTrue
			}
			cn := &f.Nodes[cond]
			if cn.Dead || cn.Arg0 == NoVal || cn.Arg1 == NoVal {
				return 0, 0, false
			}
			cop := cn.Op
			var limV uint16 = NoVal
			if cn.Arg0 == v && f.Nodes[cn.Arg1].Op == OpConstI32 {
				limV = cn.Arg1
			} else if cn.Arg1 == v && f.Nodes[cn.Arg0].Op == OpConstI32 {
				limV = cn.Arg0
				cop = SwapIntCmpOp(cop)
			} else {
				return 0, 0, false
			}
			if !inWhenTrue {
				cop = InvertIntCmpOp(cop)
			}
			lim := int32(f.Nodes[limV].Imm64)
			if lim < 0 || lim > 0x3FFF_FFFF {
				return 0, 0, false
			}
			var hi int64
			switch cop {
			case OpI32LtS, OpI32LtU:
				hi = int64(lim) - 1
			case OpI32LeS, OpI32LeU:
				hi = int64(lim)
			default:
				return 0, 0, false
			}
			if hi < int64(initC) {
				return 0, 0, false
			}
			return uint64(initC), uint64(hi), true
		}
		// Peel additive constants and one scaled counted IV from an i32 address:
		// returns (base, constOff, iv, scale, isConstBase).
		unwrapAffineAddr := func(v uint16) (uint16, uint32, uint16, uint64, bool) {
			cur := v
			var constOff uint32
			var iv uint16 = NoVal
			var scale uint64
			peelScaledIV := func(x uint16) (uint16, uint64, bool) {
				if x == NoVal || int(x) >= len(f.Nodes) || f.Nodes[x].Dead {
					return NoVal, 0, false
				}
				xn := &f.Nodes[x]
				if xn.Op == OpPhi && xn.Block == hdrID {
					return x, 1, true
				}
				if xn.Op == OpI32Shl && xn.Arg0 != NoVal && xn.Arg1 != NoVal && f.Nodes[xn.Arg1].Op == OpConstI32 {
					sh := uint32(f.Nodes[xn.Arg1].Imm64) & 31
					if sh <= 4 && f.Nodes[xn.Arg0].Op == OpPhi && f.Nodes[xn.Arg0].Block == hdrID {
						return xn.Arg0, uint64(1) << sh, true
					}
				}
				if xn.Op == OpI32Mul && xn.Arg0 != NoVal && xn.Arg1 != NoVal {
					if f.Nodes[xn.Arg1].Op == OpConstI32 && f.Nodes[xn.Arg0].Op == OpPhi && f.Nodes[xn.Arg0].Block == hdrID {
						c := uint32(f.Nodes[xn.Arg1].Imm64)
						if c >= 1 && c <= 256 {
							return xn.Arg0, uint64(c), true
						}
					} else if f.Nodes[xn.Arg0].Op == OpConstI32 && f.Nodes[xn.Arg1].Op == OpPhi && f.Nodes[xn.Arg1].Block == hdrID {
						c := uint32(f.Nodes[xn.Arg0].Imm64)
						if c >= 1 && c <= 256 {
							return xn.Arg1, uint64(c), true
						}
					}
				}
				return NoVal, 0, false
			}
			for hops := 0; hops < 4 && cur != NoVal && int(cur) < len(f.Nodes); hops++ {
				cn := &f.Nodes[cur]
				if cn.Dead {
					break
				}
				if cn.Op == OpConstI32 {
					constOff += uint32(cn.Imm64)
					return NoVal, constOff, iv, scale, true
				}
				if cn.Op == OpI32Add && cn.Arg0 != NoVal && cn.Arg1 != NoVal {
					if f.Nodes[cn.Arg1].Op == OpConstI32 {
						constOff += uint32(f.Nodes[cn.Arg1].Imm64)
						cur = cn.Arg0
						continue
					}
					if f.Nodes[cn.Arg0].Op == OpConstI32 {
						constOff += uint32(f.Nodes[cn.Arg0].Imm64)
						cur = cn.Arg1
						continue
					}
					if iv == NoVal {
						if pIV, pSc, ok := peelScaledIV(cn.Arg1); ok {
							iv, scale = pIV, pSc
							cur = cn.Arg0
							continue
						}
						if pIV, pSc, ok := peelScaledIV(cn.Arg0); ok {
							iv, scale = pIV, pSc
							cur = cn.Arg1
							continue
						}
					}
				} else if cn.Op == OpI32Sub && cn.Arg0 != NoVal && cn.Arg1 != NoVal && f.Nodes[cn.Arg1].Op == OpConstI32 {
					constOff -= uint32(f.Nodes[cn.Arg1].Imm64)
					cur = cn.Arg0
					continue
				}
				if iv == NoVal {
					if pIV, pSc, ok := peelScaledIV(cur); ok {
						return NoVal, constOff, pIV, pSc, true
					}
				}
				break
			}
			return cur, constOff, iv, scale, false
		}
		loadUnaliased := func(ld *Node) bool {
			if loopHasMemClobberCall || loopHasUnknownStore {
				return false
			}
			if loopStoreCount == 0 {
				return true
			}
			ldSz := uint32(MemSizeBytes(ld.Sub &^ MemFlagMask))
			ldStart := uint64(ld.Imm32)
			ldEnd := ldStart + uint64(ldSz)
			ldBase, ldAdd := unwrapBaseConst(ld.Arg0)
			ldCanonOff := ldAdd + ld.Imm32
			ldIsConst := ld.Arg0 != NoVal && int(ld.Arg0) < len(f.Nodes) && f.Nodes[ld.Arg0].Op == OpConstI32
			var ldConstAddr uint64
			if ldIsConst {
				ldConstAddr = uint64(uint32(f.Nodes[ld.Arg0].Imm64)) + uint64(ld.Imm32)
			}
			for i := 0; i < loopStoreCount; i++ {
				st := loopStores[i]
				if st.base == ld.Arg0 {
					stStart := uint64(st.off)
					stEnd := stStart + uint64(st.sz)
					if stEnd <= ldStart || ldEnd <= stStart {
						continue
					}
					return false
				}
				stBase, stAdd := unwrapBaseConst(st.base)
				if stBase == ldBase {
					stCanonOff := stAdd + st.off
					// Modular 2^32 disjointness: [ldCanonOff, ldCanonOff+ldSz) and [stCanonOff, stCanonOff+st.sz)
					// cannot overlap for any uint32 base value when both modular distances >= other size.
					if (ldCanonOff-stCanonOff) >= st.sz && (stCanonOff-ldCanonOff) >= ldSz {
						continue
					}
				}
				// Disjoint counted-IV array store vs invariant header/length load:
				// Case A: constant-address load vs constant-base + iv*scale store.
				// Case B: [base + off] load vs [base + stOff + iv*scale] store (same base, equal Imm32).
				affBase, affOff, affIV, affScale, affConst := unwrapAffineAddr(st.base)
				if affIV != NoVal {
					if lo, hi, ok := countedIVBounds(affIV); ok {
						if ldIsConst && affConst {
							if uint64(affOff)+hi*affScale < 0x1_0000_0000 {
								stMin := uint64(affOff) + lo*affScale + uint64(st.off)
								stMax := uint64(affOff) + hi*affScale + uint64(st.off) + uint64(st.sz)
								if stMax <= ldConstAddr || ldConstAddr+uint64(ldSz) <= stMin {
									continue
								}
							}
						} else if !ldIsConst && !affConst && affBase == ldBase && ld.Imm32 == st.off {
							d0 := uint64(uint32((affOff + uint32(lo*affScale)) - ldAdd))
							span := (hi-lo)*affScale + uint64(st.sz)
							if d0 >= uint64(ldSz) && d0+span <= 0x1_0000_0000 {
								continue
							}
						}
					}
				}
				return false
			}
			return true
		}
		loadNeverTraps := func(ld *Node) bool {
			if memMinBytes == 0 || ld.Sub&MemFlagMask != 0 || ld.Arg0 == NoVal || f.Nodes[ld.Arg0].Op != OpConstI32 {
				return false
			}
			sz := uint64(MemSizeBytes(ld.Sub &^ MemFlagMask))
			return uint64(uint32(f.Nodes[ld.Arg0].Imm64))+uint64(ld.Imm32)+sz <= memMinBytes
		}
		loadDominatedAccess := func(ld *Node) bool {
			if ld.Sub&MemFlagMask != 0 || ld.Arg0 == NoVal {
				return false
			}
			ldSz := uint32(MemSizeBytes(ld.Sub &^ MemFlagMask))
			ldBase, ldAdd := unwrapBaseConst(ld.Arg0)
			cur := int(preID)
			for hops := 0; hops < 8 && cur >= 0; hops++ {
				cb := &f.Blocks[cur]
				for _, pid := range cb.Nodes {
					pn := &f.Nodes[pid]
					if pn.Dead || (pn.Op != OpLoad && pn.Op != OpStore) || pn.Sub&MemFlagMask != 0 || pn.Arg0 == NoVal {
						continue
					}
					pSz := uint32(MemSizeBytes(pn.Sub &^ MemFlagMask))
					if pSz < ldSz {
						continue
					}
					if pn.Arg0 == ld.Arg0 && pn.Imm32 == ld.Imm32 {
						return true
					}
					pBase, pAdd := unwrapBaseConst(pn.Arg0)
					if pBase == ldBase && pAdd == ldAdd && pn.Imm32 == ld.Imm32 {
						return true
					}
				}
				next := idom[cur]
				if next == cur || next < 0 {
					break
				}
				cur = next
			}
			return false
		}
		isInvariant := func(v uint16) bool {
			if v == NoVal {
				return true
			}
			defBlk := f.Nodes[v].Block
			if defBlk != hdrID && dominates(defBlk, preID) {
				return true
			}
			return f.Nodes[v].Op.IsConst() && f.Nodes[v].Remat && len(f.Nodes) < MaxNodes-8
		}

		var appendToPreheader func(nid uint16)
		appendToPreheader = func(nid uint16) {
			// Ensure any remat-constant operand whose defining block does not
			// dominate preID is cloned into preID before nid. Otherwise, if
			// regalloc later un-remats the constant (e.g. large i64/f32/f64),
			// preID would read its register before the inner loop block defines it.
			ndCopy := f.Nodes[nid]
			remapped := false
			f.RemapNodeArgs(&ndCopy, func(v uint16) uint16 {
				if v == NoVal || int(v) >= len(f.Nodes) {
					return v
				}
				cn := f.Nodes[v]
				if cn.Op.IsConst() && cn.Block != preID && !dominates(cn.Block, preID) && len(f.Nodes) < MaxNodes-1 {
					newID := uint16(len(f.Nodes))
					cn.Block = preID
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, cn)
					appendToPreheader(newID)
					remapped = true
					return newID
				}
				return v
			})
			if remapped {
				f.Nodes[nid] = ndCopy
			}
			pb := &f.Blocks[preID]
			if pb.Term == TermBranch && pb.TermCond != NoVal && len(pb.Nodes) > 0 && pb.Nodes[len(pb.Nodes)-1] == pb.TermCond {
				nd := &f.Nodes[nid]
				if nd.Arg0 != pb.TermCond && nd.Arg1 != pb.TermCond && nd.Arg2 != pb.TermCond {
					last := pb.Nodes[len(pb.Nodes)-1]
					pb.Nodes[len(pb.Nodes)-1] = nid
					pb.Nodes = SlabAppendOne(f.Slab,

						pb.Nodes, last)
					return
				}
			}
			pb.Nodes = SlabAppendOne(f.Slab,

				pb.Nodes, nid)
		}

		// Hoist invariant pure ops, non-remat constants, and (if read-only loop) invariant loads from hdrID.
		// First: for alloc-free loops, distribute OpGCV6Decode and immutable OpGCV6StructGet
		// over OpSelect(invA, invB, cond) when both arms are loop-invariant non-null refs/addrs,
		// so LICM hoists both decodes and both immutable field loads into preID!
		if !loopHasGCAlloc && (loopHasGCOps || f.OpFlags&FlagSelect != 0) && len(f.Nodes)+16 < int(NoVal) {
			if loopHasGCOps {
				isNonNullRef := func(v uint16) bool {
					if v == NoVal || int(v) >= len(f.Nodes) {
						return false
					}
					vn := &f.Nodes[v]
					return (vn.Op == OpParam && vn.Imm32 < 64 && f.NonNullParams&(1<<vn.Imm32) != 0) ||
						vn.Op == OpGCV6AsNonNull || vn.Op == OpGCV6StructAlloc || vn.Op == OpGCV6ArrayAlloc ||
						(vn.Op == OpGCV6RefCast && vn.Sub&1 == 0) || vn.RefKind == 2
				}
				for _, bid := range natBlks {
					b := &f.Blocks[bid]
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead || nd.Op != OpGCV6Decode || nd.Arg0 == NoVal {
							continue
						}
						sel := &f.Nodes[nd.Arg0]
						if sel.Dead || sel.Op != OpSelect || sel.Arg0 == NoVal || sel.Arg1 == NoVal {
							continue
						}
						if !isInvariant(sel.Arg0) || !isInvariant(sel.Arg1) || !isNonNullRef(sel.Arg0) || !isNonNullRef(sel.Arg1) {
							continue
						}
						if len(f.Nodes)+4 >= int(NoVal) {
							break
						}
						sArg0, sArg1, sArg2 := sel.Arg0, sel.Arg1, sel.Arg2
						d0 := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: sArg0, Arg1: NoVal, Arg2: NoVal, Block: preID})
						appendToPreheader(d0)
						d1 := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: sArg1, Arg1: NoVal, Arg2: NoVal, Block: preID})
						appendToPreheader(d1)
						nd = &f.Nodes[nid]
						nd.Op = OpSelect
						nd.Arg0 = d0
						nd.Arg1 = d1
						nd.Arg2 = sArg2
					}
				}
				findImmutableAllocField := func(addrID uint16, off uint32, memKind uint8) uint16 {
					if addrID == NoVal || int(addrID) >= len(f.Nodes) || f.Nodes[addrID].Op != OpGCV6Decode {
						return NoVal
					}
					allocID := f.Nodes[addrID].Arg0
					if allocID == NoVal || int(allocID) >= len(f.Nodes) || f.Nodes[allocID].Op != OpGCV6StructAlloc {
						return NoVal
					}
					if memKind != MemI32 && memKind != MemI64 {
						return NoVal
					}
					ab := &f.Blocks[f.Nodes[allocID].Block]
					for _, snid := range ab.Nodes {
						sn := &f.Nodes[snid]
						if sn.Dead || sn.Op != OpGCV6StructSet || sn.Imm32 != off || (sn.Sub&^MemFlagMask) != memKind {
							continue
						}
						if sn.Arg0 != NoVal && f.Nodes[sn.Arg0].Op == OpGCV6Decode && f.Nodes[sn.Arg0].Arg0 == allocID {
							if sn.Arg1 != NoVal && dominates(f.Nodes[sn.Arg1].Block, preID) {
								return sn.Arg1
							}
						}
					}
					return NoVal
				}
				for _, bid := range natBlks {
					b := &f.Blocks[bid]
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead || nd.Op != OpGCV6StructGet || nd.Sub&MemConstBaseFlag == 0 || nd.Arg0 == NoVal {
							continue
						}
						sel := &f.Nodes[nd.Arg0]
						if sel.Dead || sel.Op != OpSelect || sel.Arg0 == NoVal || sel.Arg1 == NoVal {
							continue
						}
						if !isInvariant(sel.Arg0) || !isInvariant(sel.Arg1) || !f.isNonNullAddr(sel.Arg0) || !f.isNonNullAddr(sel.Arg1) {
							continue
						}
						if len(f.Nodes)+4 >= int(NoVal) {
							break
						}
						sArg0, sArg1, sArg2 := sel.Arg0, sel.Arg1, sel.Arg2
						ndTyp, ndSub, ndImm32, ndIsGCRef, ndRefKind := nd.Typ, nd.Sub, nd.Imm32, nd.IsGCRef, nd.RefKind
						mk := ndSub &^ MemFlagMask
						g0 := findImmutableAllocField(sArg0, ndImm32, mk)
						g1 := findImmutableAllocField(sArg1, ndImm32, mk)
						// Only emit speculative OpGCV6StructGet loads for header word (off==0)
						// on concrete non-null heap refs (RefKind==2) in unconditional header;
						// otherwise require both arms to forward directly from dominating allocs.
						canSpecHdr := preUncond && bid == hdrID && ndImm32 == 0 && mk == MemI32 &&
							f.Nodes[sArg0].Op == OpGCV6Decode && f.Nodes[f.Nodes[sArg0].Arg0].RefKind == 2 &&
							f.Nodes[sArg1].Op == OpGCV6Decode && f.Nodes[f.Nodes[sArg1].Arg0].RefKind == 2
						if (g0 == NoVal || g1 == NoVal) && !canSpecHdr {
							continue
						}
						if g0 == NoVal {
							g0 = uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpGCV6StructGet, Typ: ndTyp, Sub: ndSub,
									Arg0: sArg0, Arg1: NoVal, Arg2: NoVal,
									Imm32: ndImm32, Block: preID, IsGCRef: ndIsGCRef, RefKind: ndRefKind,
								})
							appendToPreheader(g0)
						}
						if g1 == NoVal {
							g1 = uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpGCV6StructGet, Typ: ndTyp, Sub: ndSub,
									Arg0: sArg1, Arg1: NoVal, Arg2: NoVal,
									Imm32: ndImm32, Block: preID, IsGCRef: ndIsGCRef, RefKind: ndRefKind,
								})
							appendToPreheader(g1)
						}
						nd = &f.Nodes[nid]
						nd.Op = OpSelect
						nd.Sub = 0
						nd.Imm32 = 0
						nd.Arg0 = g0
						nd.Arg1 = g1
						nd.Arg2 = sArg2
					}
				}
				// Simplify OpI64Eq(OpSelect(fn0, fn1, cond), fn0/fn1) when fn0 != fn1 are
				// distinct OpGCV6RefFunc nodes, and fold OpSelect(x, y, cond) inside
				// single-predecessor blocks guarded by branch on cond.
				for _, bid := range natBlks {
					b := &f.Blocks[bid]
					if b.Term == TermBranch && b.TermCond != NoVal {
						cn := &f.Nodes[b.TermCond]
						if !cn.Dead && cn.Op == OpI64Eq && cn.Arg0 != NoVal && cn.Arg1 != NoVal {
							selID, kID := cn.Arg0, cn.Arg1
							if f.Nodes[selID].Op != OpSelect && f.Nodes[kID].Op == OpSelect {
								selID, kID = kID, selID
							}
							sn := &f.Nodes[selID]
							kn := &f.Nodes[kID]
							if !sn.Dead && sn.Op == OpSelect && sn.Arg0 != NoVal && sn.Arg1 != NoVal && sn.Arg2 != NoVal &&
								kn.Op == OpGCV6RefFunc && f.Nodes[sn.Arg0].Op == OpGCV6RefFunc && f.Nodes[sn.Arg1].Op == OpGCV6RefFunc &&
								f.Nodes[sn.Arg0].Imm32 != f.Nodes[sn.Arg1].Imm32 {
								if kn.Imm32 == f.Nodes[sn.Arg0].Imm32 {
									b.TermCond = sn.Arg2
								} else if kn.Imm32 == f.Nodes[sn.Arg1].Imm32 {
									b.TermCond = sn.Arg2
									b.Succ0, b.Succ1 = b.Succ1, b.Succ0
								}
							}
						}
					}
				}
			}
			var selRemap map[uint16]uint16
			if f.OpFlags&FlagSelect != 0 {
				for _, bid := range natBlks {
					b := &f.Blocks[bid]
					if len(b.Preds) != 1 {
						continue
					}
					pb := &f.Blocks[b.Preds[0]]
					if pb.Term != TermBranch || pb.TermCond == NoVal || pb.Succ0 == pb.Succ1 {
						continue
					}
					isTrue := pb.Succ0 == bid
					if !isTrue && pb.Succ1 != bid {
						continue
					}
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if !nd.Dead && nd.Op == OpSelect && nd.Arg2 == pb.TermCond {
							rep := nd.Arg1
							if isTrue {
								rep = nd.Arg0
							}
							if selRemap == nil {
								selRemap = make(map[uint16]uint16, 4)
							}
							selRemap[nid] = rep
							nd.Dead = true
						}
					}
				}
			}
			if selRemap != nil {
				resSel := func(v uint16) uint16 {
					for {
						nv, ok := selRemap[v]
						if !ok || nv == v {
							return v
						}
						v = nv
					}
				}
				for _, bid := range natBlks {
					b := &f.Blocks[bid]
					if b.TermCond != NoVal {
						b.TermCond = resSel(b.TermCond)
					}
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if !nd.Dead && nd.Op != OpPhi {
							f.RemapNodeArgs(nd, resSel)
						}
					}
				}
				for i := range f.PhiInputs {
					if f.PhiInputs[i].Val != NoVal {
						f.PhiInputs[i].Val = resSel(f.PhiInputs[i].Val)
					}
				}
			}
		}
		isSafeConstDivRem := func(nd *Node) bool {
			switch nd.Op {
			case OpI32DivS, OpI32DivU, OpI32RemS, OpI32RemU, OpI64DivS, OpI64DivU, OpI64RemS, OpI64RemU:
				if nd.Arg1 == NoVal || !f.Nodes[nd.Arg1].Op.IsConst() {
					return false
				}
				c := f.Nodes[nd.Arg1].Imm64
				if c == 0 {
					return false
				}
				if nd.Op == OpI32DivS && int32(c) == -1 {
					return false
				}
				if nd.Op == OpI64DivS && int64(c) == -1 {
					return false
				}
				return isInvariant(nd.Arg0) && isInvariant(nd.Arg1)
			}
			return false
		}
		isHoistablePure := func(nd *Node) bool {
			if nd.Op.IsPure() && nd.Op != OpPhi && nd.Op != OpParam && !nd.Op.IsConst() {
				if loopHasGCAlloc && (nd.Op == OpGCV6Decode || nd.Op == OpGCV6ElemAddr ||
					(nd.Op == OpI64Add && ((nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Op == OpGCV6Decode) || (nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpGCV6Decode)))) {
					return false
				}
				switch nd.Op {
				case OpConstV128:
					return true
				case OpSelect, OpV128Ternary:
					return isInvariant(nd.Arg0) && isInvariant(nd.Arg1) && isInvariant(nd.Arg2)
				default:
					if nd.Arg1 == NoVal || nd.Op == OpI32Eqz || nd.Op == OpI64Eqz {
						return isInvariant(nd.Arg0)
					}
					return isInvariant(nd.Arg0) && isInvariant(nd.Arg1)
				}
			}
			return isSafeConstDivRem(nd)
		}
		isArrayAllocAddr := func(addrID uint16) bool {
			if addrID == NoVal || int(addrID) >= len(f.Nodes) {
				return false
			}
			an := &f.Nodes[addrID]
			return an.Op == OpGCV6Decode && an.Arg0 != NoVal && int(an.Arg0) < len(f.Nodes) &&
				f.Nodes[an.Arg0].Op == OpGCV6ArrayAlloc
		}
		// Hoisting from hdrID alone guarantees unconditional first-iteration execution
		// only when preID jumps unconditionally into hdrID (preUncond).
		var preDecodes [4]struct{ ref, dec uint16 }
		nPreDecodes := 0
		sawEffectOrTrap := false
		hoistImmutableGCOverDecode := func(nid uint16) bool {
			if !loopHasGCAlloc || !preUncond || sawEffectOrTrap || len(f.Nodes) >= MaxNodes-16 {
				return false
			}
			arg0 := f.Nodes[nid].Arg0
			if arg0 == NoVal || int(arg0) >= len(f.Nodes) {
				return false
			}
			dec := &f.Nodes[arg0]
			if dec.Op != OpGCV6Decode || dec.Arg0 == NoVal || !isInvariant(dec.Arg0) {
				return false
			}
			ref := dec.Arg0
			decSub := dec.Sub
			var preDec uint16 = NoVal
			for k := 0; k < nPreDecodes; k++ {
				if preDecodes[k].ref == ref {
					preDec = preDecodes[k].dec
					break
				}
			}
			if preDec == NoVal {
				preDec = uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpGCV6Decode, Typ: MtI64, Sub: decSub, Block: preID,
					Arg0: ref, Arg1: NoVal, Arg2: NoVal, HomeSlot: NoSlot,
				})
				appendToPreheader(preDec)
				if nPreDecodes < len(preDecodes) {
					preDecodes[nPreDecodes] = struct{ ref, dec uint16 }{ref, preDec}
					nPreDecodes++
				}
			}
			f.Nodes[nid].Arg0 = preDec
			return true
		}
		kept := hdr.Nodes[:0]
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			canHoist := false
			if nd.Op.IsConst() && !nd.Remat {
				canHoist = true
			} else if isHoistablePure(nd) {
				canHoist = true
			} else if nd.Op == OpLoad && ((preUncond && !sawEffectOrTrap) || loadDominatedAccess(nd) || loadNeverTraps(nd)) && loadUnaliased(nd) {
				canHoist = isInvariant(nd.Arg0)
			} else if nd.Op == OpGCV6ArrayLen && ((preUncond && !sawEffectOrTrap) || isArrayAllocAddr(nd.Arg0)) {
				canHoist = isInvariant(nd.Arg0) || hoistImmutableGCOverDecode(nid)
				nd = &f.Nodes[nid]
			} else if nd.Op == OpGCV6AsNonNull && preUncond && !sawEffectOrTrap {
				canHoist = isInvariant(nd.Arg0)
			} else if nd.Op == OpGCV6StructGet && preUncond && !sawEffectOrTrap && gcStructGetUnaliased(nd) {
				canHoist = isInvariant(nd.Arg0) || (nd.Flags&FlagGCArrayAccess == 0 && nd.Sub&MemConstBaseFlag != 0 && hoistImmutableGCOverDecode(nid))
				nd = &f.Nodes[nid]
			} else if nd.Op == OpMemSize && !loopHasMemClobberCall {
				canHoist = true
			} else if nd.Op == OpGlobalGet {
				if nd.Sub == 1 {
					canHoist = true
				} else if nd.Imm32 < 64 {
					canHoist = (loopWrittenGlobals & (1 << nd.Imm32)) == 0
				} else {
					canHoist = !loopWritesHighGlobal
				}
			}
			if canHoist {
				nd.Block = preID
				appendToPreheader(nid)
				continue
			}
			if !nd.Op.IsPure() && !isSafeConstDivRem(nd) && nd.Op != OpGlobalGet && nd.Op != OpMemSize {
				sawEffectOrTrap = true
			}
			kept = append(kept, nid)
		}
		hdr.Nodes = kept

		// Also hoist loop-invariant pure ops, unaliased global.get, and (when iteration 0
		// is statically proven to enter bodyBlk before any trap) unaliased loads from the
		// unconditional loop body block when hdr is a while/for loop-exit guard.
		if hdr.Term == TermBranch {
			bodyBlk := NoBlock
			s0In := hdr.Succ0 != NoBlock && hdr.Succ0 != hdrID && natEpoch[hdr.Succ0] == curNatEpoch
			s1In := hdr.Succ1 != NoBlock && hdr.Succ1 != hdrID && natEpoch[hdr.Succ1] == curNatEpoch
			if s0In && !s1In && len(f.Blocks[hdr.Succ0].Preds) == 1 {
				bodyBlk = hdr.Succ0
			} else if s1In && !s0In && len(f.Blocks[hdr.Succ1].Preds) == 1 {
				bodyBlk = hdr.Succ1
			}
			guaranteedFirstTrip := false
			if preUncond && bodyBlk != NoBlock && !sawEffectOrTrap && hdr.TermCond != NoVal && int(hdr.TermCond) < len(f.Nodes) {
				var evalEntryConst func(v uint16, depth int) (uint64, bool)
				evalEntryConst = func(v uint16, depth int) (uint64, bool) {
					if depth > 4 || v == NoVal || int(v) >= len(f.Nodes) {
						return 0, false
					}
					vn := &f.Nodes[v]
					if vn.Op.IsConst() {
						return vn.Imm64, true
					}
					if vn.Op == OpPhi && vn.Block == hdrID {
						pd := &f.Phis[vn.Arg0]
						for k := uint16(0); k < pd.InCount; k++ {
							inp := f.PhiInputs[pd.InStart+uint32(k)]
							if inp.Pred == preID && inp.Val != NoVal && int(inp.Val) < len(f.Nodes) && f.Nodes[inp.Val].Op.IsConst() {
								return f.Nodes[inp.Val].Imm64, true
							}
						}
					}
					switch vn.Op {
					case OpSelect:
						if c, ok := evalEntryConst(vn.Arg2, depth+1); ok {
							if uint32(c) != 0 {
								return evalEntryConst(vn.Arg0, depth+1)
							}
							return evalEntryConst(vn.Arg1, depth+1)
						}
					case OpI32Eqz:
						if a, ok := evalEntryConst(vn.Arg0, depth+1); ok {
							if uint32(a) == 0 {
								return 1, true
							}
							return 0, true
						}
					case OpI32LtS, OpI32LtU, OpI32GtS, OpI32GtU, OpI32LeS, OpI32LeU, OpI32GeS, OpI32GeU, OpI32Eq, OpI32Ne:
						a, okA := evalEntryConst(vn.Arg0, depth+1)
						b, okB := evalEntryConst(vn.Arg1, depth+1)
						if okA && okB {
							au, bu := uint32(a), uint32(b)
							as, bs := int32(au), int32(bu)
							var res bool
							switch vn.Op {
							case OpI32Eq:
								res = au == bu
							case OpI32Ne:
								res = au != bu
							case OpI32LtS:
								res = as < bs
							case OpI32LtU:
								res = au < bu
							case OpI32GtS:
								res = as > bs
							case OpI32GtU:
								res = au > bu
							case OpI32LeS:
								res = as <= bs
							case OpI32LeU:
								res = au <= bu
							case OpI32GeS:
								res = as >= bs
							case OpI32GeU:
								res = au >= bu
							}
							if res {
								return 1, true
							}
							return 0, true
						}
					}
					return 0, false
				}
				cnd := &f.Nodes[hdr.TermCond]
				condTrue, condKnown := false, false
				if v, ok := evalEntryConst(hdr.TermCond, 0); ok {
					condTrue, condKnown = uint32(v) != 0, true
				}
				if !condKnown {
					switch cnd.Op {
					case OpI32Eqz:
						if a, ok := evalEntryConst(cnd.Arg0, 0); ok {
							condTrue, condKnown = uint32(a) == 0, true
						}
					case OpI64Eqz:
						if a, ok := evalEntryConst(cnd.Arg0, 0); ok {
							condTrue, condKnown = a == 0, true
						}
					case OpI32Eq, OpI32Ne, OpI32LtS, OpI32LtU, OpI32GtS, OpI32GtU, OpI32LeS, OpI32LeU, OpI32GeS, OpI32GeU:
						a, okA := evalEntryConst(cnd.Arg0, 0)
						b, okB := evalEntryConst(cnd.Arg1, 0)
						if okA && okB {
							condKnown = true
							au, bu := uint32(a), uint32(b)
							as, bs := int32(au), int32(bu)
							switch cnd.Op {
							case OpI32Eq:
								condTrue = au == bu
							case OpI32Ne:
								condTrue = au != bu
							case OpI32LtS:
								condTrue = as < bs
							case OpI32LtU:
								condTrue = au < bu
							case OpI32GtS:
								condTrue = as > bs
							case OpI32GtU:
								condTrue = au > bu
							case OpI32LeS:
								condTrue = as <= bs
							case OpI32LeU:
								condTrue = au <= bu
							case OpI32GeS:
								condTrue = as >= bs
							case OpI32GeU:
								condTrue = au >= bu
							}
						}
					case OpI64Eq, OpI64Ne, OpI64LtS, OpI64LtU, OpI64GtS, OpI64GtU, OpI64LeS, OpI64LeU, OpI64GeS, OpI64GeU:
						a, okA := evalEntryConst(cnd.Arg0, 0)
						b, okB := evalEntryConst(cnd.Arg1, 0)
						if okA && okB {
							condKnown = true
							as, bs := int64(a), int64(b)
							switch cnd.Op {
							case OpI64Eq:
								condTrue = a == b
							case OpI64Ne:
								condTrue = a != b
							case OpI64LtS:
								condTrue = as < bs
							case OpI64LtU:
								condTrue = a < b
							case OpI64GtS:
								condTrue = as > bs
							case OpI64GtU:
								condTrue = a > b
							case OpI64LeS:
								condTrue = as <= bs
							case OpI64LeU:
								condTrue = a <= b
							case OpI64GeS:
								condTrue = as >= bs
							case OpI64GeU:
								condTrue = a >= b
							}
						}
					}
				}
				if condKnown {
					firstTarget := hdr.Succ1
					if condTrue {
						firstTarget = hdr.Succ0
					}
					if firstTarget == bodyBlk {
						guaranteedFirstTrip = true
					}
				}
			}
			if bodyBlk != NoBlock {
				bb := &f.Blocks[bodyBlk]
				bkept := bb.Nodes[:0]
				bodyHoisted := 0
				sawBodyEffectOrTrap := false
				for _, nid := range bb.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					canHoist := false
					if isHoistablePure(nd) {
						canHoist = true
					} else if bodyHoisted < 8 {
						if nd.Op == OpMemSize && !loopHasMemClobberCall {
							canHoist = true
						} else if nd.Op == OpGlobalGet {
							if nd.Sub == 1 {
								canHoist = true
							} else if nd.Imm32 < 64 {
								canHoist = (loopWrittenGlobals & (1 << nd.Imm32)) == 0
							} else {
								canHoist = !loopWritesHighGlobal
							}
						} else if nd.Op == OpLoad && ((guaranteedFirstTrip && !sawBodyEffectOrTrap) || loadDominatedAccess(nd) || loadNeverTraps(nd)) && loadUnaliased(nd) {
							canHoist = isInvariant(nd.Arg0)
							if canHoist && loadNeverTraps(nd) {
								hoistedConstLoad = true
							}
						} else if nd.Op == OpGCV6ArrayLen && ((guaranteedFirstTrip && !sawBodyEffectOrTrap) || isArrayAllocAddr(nd.Arg0)) {
							canHoist = isInvariant(nd.Arg0)
						} else if nd.Op == OpGCV6AsNonNull && guaranteedFirstTrip && !sawBodyEffectOrTrap {
							canHoist = isInvariant(nd.Arg0)
						} else if nd.Op == OpGCV6StructGet && guaranteedFirstTrip && !sawBodyEffectOrTrap && gcStructGetUnaliased(nd) {
							canHoist = isInvariant(nd.Arg0)
						}
					}
					if canHoist {
						nd.Block = preID
						appendToPreheader(nid)
						bodyHoisted++
						continue
					}
					if !nd.Op.IsPure() && !isSafeConstDivRem(nd) && nd.Op != OpGlobalGet && nd.Op != OpMemSize {
						sawBodyEffectOrTrap = true
					}
					bkept = append(bkept, nid)
				}
				bb.Nodes = bkept
			}
		}
		// Also hoist non-remat constants and provably non-null invariant
		// OpGCV6Decode / OpGCV6ArrayLen(alloc) / payload(+8) from all inner blocks
		// dominated by hdrID to preID (they are immutable and can never trap).
		innerConstLoadsHoisted := 0
		for ri := hdrRPO + 1; ri <= endRPO; ri++ {
			bid := f.RPO[ri]
			b := &f.Blocks[bid]
			if b.LoopDepth < hdr.LoopDepth || !dominates(hdrID, bid) {
				continue
			}
			bk := b.Nodes[:0]
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				hoistInner := false
				if !nd.Dead {
					if (nd.Op.IsConst() && !nd.Remat) || nd.Op == OpConstV128 || nd.Op == OpGCV6TypeHeader {
						hoistInner = true
					} else if natEpoch[bid] == curNatEpoch && isHoistablePure(nd) {
						hoistInner = true
					} else if natEpoch[bid] == curNatEpoch && innerConstLoadsHoisted < 8 && nd.Op == OpLoad && isInvariant(nd.Arg0) && (loadNeverTraps(nd) || loadDominatedAccess(nd)) && loadUnaliased(nd) {
						hoistInner = true
						innerConstLoadsHoisted++
						hoistedConstLoad = true
					} else if !loopHasGCAlloc && natEpoch[bid] == curNatEpoch && nd.Op == OpGCV6Decode && isInvariant(nd.Arg0) {
						hoistInner = true
					} else if !loopHasGCAlloc && natEpoch[bid] == curNatEpoch && nd.Op == OpGCV6ArrayLen && isArrayAllocAddr(nd.Arg0) && isInvariant(nd.Arg0) {
						hoistInner = true
					} else if !loopHasGCAlloc && natEpoch[bid] == curNatEpoch && nd.Op == OpI64Add && nd.Arg0 != NoVal && nd.Arg1 != NoVal &&
						f.Nodes[nd.Arg0].Op == OpGCV6Decode && f.Nodes[nd.Arg1].Op == OpConstI64 && f.Nodes[nd.Arg1].Imm64 == 8 &&
						isInvariant(nd.Arg0) && isInvariant(nd.Arg1) {
						hoistInner = true
					}
				}
				// Large natural loops can carry many independent constants and
				// live ranges. Keep their constants local to avoid overwhelming
				// register allocation in nested loops.
				if hoistInner && len(natBlks) <= 64 {
					nd.Block = preID
					appendToPreheader(nid)
					continue
				}
				bk = append(bk, nid)
			}
			b.Nodes = bk
		}
		// Distributive LICM for 2D/strided array addressing:
		//   (inv + var) << sh -> (inv << sh) [hoisted] + (var << sh)
		// Only when (inv + var) is single-use inside the loop so it becomes dead
		// (avoiding duplicating work when (inv + var) is also used by a bounds check).
		if !loopHasCall && len(natBlks) <= 8 && len(f.Nodes) < MaxNodes-32 {
			resetAddUse()
			for _, bid := range natBlks {
				b := &f.Blocks[bid]
				if b.TermCond != NoVal {
					bumpAddUse(b.TermCond)
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					if nd.Arg0 != NoVal {
						bumpAddUse(nd.Arg0)
					}
					if nd.Arg1 != NoVal {
						bumpAddUse(nd.Arg1)
					}
					if nd.Arg2 != NoVal {
						bumpAddUse(nd.Arg2)
					}
				}
			}
			type shlKey struct {
				v  uint16
				sh uint32
			}
			var hoistedShl [8]struct {
				k  shlKey
				id uint16
			}
			nHoistedShl := 0
			for _, bid := range natBlks {
				b := &f.Blocks[bid]
				var localVarShl [8]struct {
					k  shlKey
					id uint16
				}
				nLocalVarShl := 0
				for ni := 0; ni < len(b.Nodes); ni++ {
					if len(f.Nodes) >= MaxNodes-16 {
						break
					}
					nid := b.Nodes[ni]
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					if nd.Op == OpI32Shl && nd.Arg0 != NoVal && nd.Arg1 != NoVal &&
						f.Nodes[nd.Arg1].Op == OpConstI32 && getAddUse(nd.Arg0) == 1 {
						sh := uint32(f.Nodes[nd.Arg1].Imm64) & 31
						if sh >= 1 && sh <= 3 {
							an := &f.Nodes[nd.Arg0]
							if !an.Dead && an.Op == OpI32Add && an.Arg0 != NoVal && an.Arg1 != NoVal && !isInvariant(nd.Arg0) {
								invArg, varArg := uint16(NoVal), uint16(NoVal)
								if isInvariant(an.Arg0) && !isInvariant(an.Arg1) {
									invArg, varArg = an.Arg0, an.Arg1
								} else if isInvariant(an.Arg1) && !isInvariant(an.Arg0) {
									invArg, varArg = an.Arg1, an.Arg0
								}
								if invArg != NoVal && !f.Nodes[invArg].Op.IsConst() {
									shConst := nd.Arg1
									var invShl uint16 = NoVal
									for hi := 0; hi < nHoistedShl; hi++ {
										if hoistedShl[hi].k.v == invArg && hoistedShl[hi].k.sh == sh {
											invShl = hoistedShl[hi].id
											break
										}
									}
									if invShl == NoVal {
										invShl = uint16(len(f.Nodes))
										f.Nodes = SlabAppendOne(f.Slab,

											f.Nodes, Node{
												Op: OpI32Shl, Typ: MtI32, Block: preID,
												Arg0: invArg, Arg1: shConst, Arg2: NoVal,
												PhysReg: RegNone, HomeSlot: NoSlot,
											})
										appendToPreheader(invShl)
										if nHoistedShl < len(hoistedShl) {
											hoistedShl[nHoistedShl] = struct {
												k  shlKey
												id uint16
											}{shlKey{invArg, sh}, invShl}
											nHoistedShl++
										}
									}
									var varShl uint16 = NoVal
									for li := 0; li < nLocalVarShl; li++ {
										if localVarShl[li].k.v == varArg && localVarShl[li].k.sh == sh {
											varShl = localVarShl[li].id
											break
										}
									}
									if varShl == NoVal {
										varShl = uint16(len(f.Nodes))
										f.Nodes = SlabAppendOne(f.Slab,

											f.Nodes, Node{
												Op: OpI32Shl, Typ: MtI32, Block: bid,
												Arg0: varArg, Arg1: shConst, Arg2: NoVal,
												PhysReg: RegNone, HomeSlot: NoSlot,
											})
										b.Nodes = SlabAppendOne(f.Slab,

											b.Nodes, 0)
										copy(b.Nodes[ni+1:], b.Nodes[ni:])
										b.Nodes[ni] = varShl
										ni++
										if nLocalVarShl < len(localVarShl) {
											localVarShl[nLocalVarShl] = struct {
												k  shlKey
												id uint16
											}{shlKey{varArg, sh}, varShl}
											nLocalVarShl++
										}
									}
									nd = &f.Nodes[nid]
									nd.Op = OpI32Add
									nd.Arg0 = invShl
									nd.Arg1 = varShl
								}
							}
						}
					}
				}
			}
		}
		// Hoist and deduplicate loop-invariant OpGlobalGet appearing across inner
		// blocks (loopWrittenGlobals already unions calleeClobbers.WrittenGlobals).
		{
			livePhis := 0
			for _, pnid := range hdr.Phis {
				if !f.Nodes[pnid].Dead {
					livePhis++
				}
			}
			maxHoist := 8
			if loopHasCall {
				maxHoist = 4
			}
			if livePhis <= 10 {
				type gKey struct {
					idx uint32
					typ MachineType
				}
				var gCounts map[gKey]int
				for _, bid := range natBlks {
					if bid == hdrID || alwaysTraps[bid] {
						continue
					}
					for _, nid := range f.Blocks[bid].Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead || nd.Op != OpGlobalGet {
							continue
						}
						inv := nd.Sub == 1
						if !inv {
							if nd.Imm32 < 64 {
								inv = (loopWrittenGlobals & (1 << nd.Imm32)) == 0
							} else {
								inv = !loopWritesHighGlobal
							}
						}
						if inv {
							if gCounts == nil {
								gCounts = make(map[gKey]int, 8)
							}
							gCounts[gKey{idx: nd.Imm32, typ: nd.Typ}]++
						}
					}
				}
				if len(gCounts) > 0 {
					var hoistedG map[gKey]uint16
					// Pre-seed hoistedG with invariant irGlobalGets already present in preID
					// whose value is guaranteed live at the end of preID (invalidating on
					// intervening OpGlobalSet of that global or clobbering calls in preID).
					for _, pid := range f.Blocks[preID].Nodes {
						pnd := &f.Nodes[pid]
						if pnd.Dead {
							continue
						}
						switch pnd.Op {
						case OpGlobalGet:
							pk := gKey{idx: pnd.Imm32, typ: pnd.Typ}
							if gCounts[pk] >= 1 {
								if hoistedG == nil {
									hoistedG = make(map[gKey]uint16, 8)
								}
								hoistedG[pk] = pid
							}
						case OpGlobalSet:
							for pk := range hoistedG {
								if pk.idx == pnd.Imm32 {
									delete(hoistedG, pk)
								}
							}
						case OpCall, OpCallIndirect:
							for pk, hid := range hoistedG {
								if f.Nodes[hid].Sub == 0 {
									delete(hoistedG, pk)
								}
							}
						}
					}
					var remapG map[uint16]uint16
					for _, bid := range natBlks {
						if bid == hdrID || alwaysTraps[bid] {
							continue
						}
						b := &f.Blocks[bid]
						bk := b.Nodes[:0]
						for _, nid := range b.Nodes {
							nd := &f.Nodes[nid]
							if !nd.Dead && nd.Op == OpGlobalGet {
								k := gKey{idx: nd.Imm32, typ: nd.Typ}
								if gCounts[k] >= 1 {
									if cid, ok := hoistedG[k]; ok {
										nd.Dead = true
										if remapG == nil {
											remapG = make(map[uint16]uint16, 8)
										}
										remapG[nid] = cid
										continue
									}
									if len(hoistedG) < maxHoist {
										if hoistedG == nil {
											hoistedG = make(map[gKey]uint16, 8)
										}
										hoistedG[k] = nid
										nd.Block = preID
										appendToPreheader(nid)
										continue
									}
								}
							}
							bk = append(bk, nid)
						}
						b.Nodes = bk
					}
					if len(remapG) > 0 {
						subG := func(v uint16) uint16 {
							if nv, ok := remapG[v]; ok {
								return nv
							}
							return v
						}
						for _, bid := range f.RPO {
							b := &f.Blocks[bid]
							if b.TermCond != NoVal {
								b.TermCond = subG(b.TermCond)
							}
							for _, nid := range b.Nodes {
								nd := &f.Nodes[nid]
								if nd.Dead || nd.Op.IsConst() {
									continue
								}
								f.RemapNodeArgs(nd, subG)
							}
						}
						for pi := range f.Phis {
							p := &f.Phis[pi]
							if f.Nodes[p.ValID].Dead {
								continue
							}
							for k := uint16(0); k < p.InCount; k++ {
								inp := &f.PhiInputs[p.InStart+uint32(k)]
								inp.Val = subG(inp.Val)
							}
						}
					}
				}
			}
		}
		// Bit-exact modular ADD/SUB reassociation for non-12-bit constant offsets in
		// innermost call-free loops: `((inv + var) + C) -> ((inv + C)_hoisted + var)`
		// (and `((inv - var) + C) -> ((inv + C)_hoisted - var)`). Eliminates multi-insn
		// MOVZ/MOVK offset materializations inside stencil/SoA/grid loops.
		if !loopHasCall && (f.Blocks[preID].Term == TermJump || f.Blocks[preID].Term == TermBranch) {
			hasSub := false
			for _, bid := range natBlks {
				if bid != hdrID && f.Blocks[bid].IsLoopHdr {
					hasSub = true
					break
				}
			}
			liveP := 0
			for _, pnid := range hdr.Phis {
				if !f.Nodes[pnid].Dead {
					liveP++
				}
			}
			if !hasSub && liveP <= 10 && len(f.Nodes) < MaxNodes-16 {
				isArm64AddSubImm := func(v int64) bool {
					if v < 0 {
						v = -v
					}
					return v <= 4095 || (v&0xFFF == 0 && (v>>12) <= 4095)
				}
				type reassocKey struct {
					inv   uint16
					delta uint64
					is64  bool
				}
				var hoistedReassoc map[reassocKey]uint16
				for _, bid := range natBlks {
					if alwaysTraps[bid] {
						continue
					}
					for _, nid := range f.Blocks[bid].Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead || (nd.Op != OpI32Add && nd.Op != OpI32Sub && nd.Op != OpI64Add && nd.Op != OpI64Sub) {
							continue
						}
						if nd.Arg0 == NoVal || nd.Arg1 == NoVal {
							continue
						}
						is64 := nd.Op == OpI64Add || nd.Op == OpI64Sub
						isSub := nd.Op == OpI32Sub || nd.Op == OpI64Sub
						// Match (x + C), (C + x), or (x - C).
						var xID, cID uint16 = NoVal, NoVal
						if f.Nodes[nd.Arg1].Op.IsConst() {
							xID, cID = nd.Arg0, nd.Arg1
						} else if !isSub && f.Nodes[nd.Arg0].Op.IsConst() {
							xID, cID = nd.Arg1, nd.Arg0
						} else {
							continue
						}
						var delta int64
						if is64 {
							delta = int64(f.Nodes[cID].Imm64)
						} else {
							delta = int64(int32(f.Nodes[cID].Imm64))
						}
						if isSub {
							delta = -delta
						}
						if delta == 0 || isArm64AddSubImm(delta) {
							continue
						}
						xNd := &f.Nodes[xID]
						if xNd.Dead || isInvariant(xID) {
							continue
						}
						xAddOp, xSubOp := OpI32Add, OpI32Sub
						if is64 {
							xAddOp, xSubOp = OpI64Add, OpI64Sub
						}
						if xNd.Op != xAddOp && xNd.Op != xSubOp {
							continue
						}
						var invID, varID uint16 = NoVal, NoVal
						outOp := xAddOp
						if xNd.Op == xAddOp {
							if isInvariant(xNd.Arg0) && !f.Nodes[xNd.Arg0].Op.IsConst() && !isInvariant(xNd.Arg1) {
								invID, varID = xNd.Arg0, xNd.Arg1
							} else if isInvariant(xNd.Arg1) && !f.Nodes[xNd.Arg1].Op.IsConst() && !isInvariant(xNd.Arg0) {
								invID, varID = xNd.Arg1, xNd.Arg0
							}
						} else {
							// (inv - var) + delta == (inv + delta) - var
							if isInvariant(xNd.Arg0) && !f.Nodes[xNd.Arg0].Op.IsConst() && !isInvariant(xNd.Arg1) {
								invID, varID = xNd.Arg0, xNd.Arg1
								outOp = xSubOp
							}
						}
						if invID == NoVal {
							continue
						}
						var uDelta uint64
						if is64 {
							uDelta = uint64(delta)
						} else {
							uDelta = uint64(uint32(int32(delta)))
						}
						rk := reassocKey{inv: invID, delta: uDelta, is64: is64}
						hoistID, exists := hoistedReassoc[rk]
						if !exists {
							if len(hoistedReassoc) >= 5 || len(f.Nodes) >= MaxNodes-2 {
								continue
							}
							constOp := OpConstI32
							if is64 {
								constOp = OpConstI64
							}
							cNew := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: constOp, Typ: nd.Typ, Imm64: uDelta, Block: preID,
									PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
								})
							hNew := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: xAddOp, Typ: nd.Typ, Arg0: invID, Arg1: cNew, Arg2: NoVal, Block: preID,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
							appendToPreheader(cNew)
							appendToPreheader(hNew)
							if hoistedReassoc == nil {
								hoistedReassoc = make(map[reassocKey]uint16, 5)
							}
							hoistedReassoc[rk] = hNew
							hoistID = hNew
							nd = &f.Nodes[nid] // re-fetch after f.Nodes append!
						}
						nd.Op = outOp
						nd.Arg0 = hoistID
						nd.Arg1 = varID
						reassocChanged = true
					}
				}
				// Bit-exact modular shift distribution in innermost call-free loops:
				//   ((var + inv) << k) -> ((var << k) + (inv << k)_hoisted)  (and sub, k in {1,2,3}).
				// Hoists inv<<k out of the loop, enables CSE on var<<k across sibling
				// arrays, and unlocks scaled-load folding & NEON map/reduce vectorization.
				type shKey struct {
					val uint16
					sh  uint8
				}
				var hoistedSh map[shKey]uint16
				for _, bid := range natBlks {
					if alwaysTraps[bid] {
						continue
					}
					var localSh map[shKey]uint16
					var origNodes []uint16
					var newNodes []uint16
					b := &f.Blocks[bid]
					for ni := 0; ni < len(b.Nodes); ni++ {
						nid := b.Nodes[ni]
						nd := &f.Nodes[nid]
						if nd.Dead || nd.Op != OpI32Shl || nd.Arg0 == NoVal || nd.Arg1 == NoVal || len(f.Nodes) >= MaxNodes-4 {
							if newNodes != nil {
								newNodes = append(newNodes, nid)
							}
							continue
						}
						kn := &f.Nodes[nd.Arg1]
						if kn.Op != OpConstI32 {
							if newNodes != nil {
								newNodes = append(newNodes, nid)
							}
							continue
						}
						sh := uint8(uint32(kn.Imm64) & 31)
						if sh < 1 || sh > 3 {
							if newNodes != nil {
								newNodes = append(newNodes, nid)
							}
							continue
						}
						an := &f.Nodes[nd.Arg0]
						if an.Dead || (an.Op != OpI32Add && an.Op != OpI32Sub) || an.Arg0 == NoVal || an.Arg1 == NoVal {
							if newNodes != nil {
								newNodes = append(newNodes, nid)
							}
							continue
						}
						a0, a1 := an.Arg0, an.Arg1
						n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
						isConst0 := n0.Op == OpConstI32
						isConst1 := n1.Op == OpConstI32
						inv0 := isConst0 || (!n0.Op.IsConst() && n0.Block != hdrID && !dominates(hdrID, n0.Block) && dominates(n0.Block, preID))
						inv1 := isConst1 || (!n1.Op.IsConst() && n1.Block != hdrID && !dominates(hdrID, n1.Block) && dominates(n1.Block, preID))
						var invID, varID uint16
						invIsConst := false
						varOnLHS := true
						if inv1 && !inv0 && !n0.Op.IsConst() {
							invID, varID, invIsConst, varOnLHS = a1, a0, isConst1, true
						} else if inv0 && !inv1 && !n1.Op.IsConst() {
							invID, varID, invIsConst, varOnLHS = a0, a1, isConst0, false
						} else {
							if newNodes != nil {
								newNodes = append(newNodes, nid)
							}
							continue
						}
						var shInv uint16
						if invIsConst {
							shiftedC := uint32(f.Nodes[invID].Imm64) << sh
							shInv = uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpConstI32, Typ: MtI32, Imm64: uint64(shiftedC),
									Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
									Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
								})
							if newNodes == nil {
								origNodes = b.Nodes
								newNodes = SlabCap[uint16](f.Slab, len(origNodes)+4)
								newNodes = SlabAppendSlice(f.Slab, newNodes, origNodes[:ni])
							}
							newNodes = SlabAppendOne(f.Slab, newNodes, shInv)
						} else {
							hk := shKey{val: invID, sh: sh}
							var exists bool
							shInv, exists = hoistedSh[hk]
							if !exists {
								if len(hoistedSh) >= 6 || len(f.Nodes) >= MaxNodes-4 {
									if newNodes != nil {
										newNodes = SlabAppendOne(f.Slab, newNodes, nid)
									}
									continue
								}
								cID := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpConstI32, Typ: MtI32, Imm64: uint64(sh),
										Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
										Block: preID, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
									})
								f.Blocks[preID].Nodes = SlabAppendOne(f.Slab,

									f.Blocks[preID].Nodes, cID)
								shInv = uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI32Shl, Typ: MtI32,
										Arg0: invID, Arg1: cID, Arg2: NoVal,
										Block: preID, PhysReg: RegNone, HomeSlot: NoSlot,
									})
								f.Blocks[preID].Nodes = SlabAppendOne(f.Slab,

									f.Blocks[preID].Nodes, shInv)
								if hoistedSh == nil {
									hoistedSh = make(map[shKey]uint16, 6)
								}
								hoistedSh[hk] = shInv
							}
						}
						lk := shKey{val: varID, sh: sh}
						shVar, hasLocal := localSh[lk]
						if !hasLocal {
							shVar = uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpI32Shl, Typ: MtI32,
									Arg0: varID, Arg1: f.Nodes[nid].Arg1, Arg2: NoVal,
									Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
								})
							if localSh == nil {
								localSh = make(map[shKey]uint16, 4)
							}
							localSh[lk] = shVar
							if newNodes == nil {
								origNodes = b.Nodes
								newNodes = SlabCap[uint16](f.Slab, len(origNodes)+4)
								newNodes = SlabAppendSlice(f.Slab, newNodes, origNodes[:ni])
							}
							newNodes = SlabAppendOne(f.Slab, newNodes, shVar)
						}
						nd = &f.Nodes[nid]
						an = &f.Nodes[nd.Arg0]
						nd.Op = an.Op
						if an.Op == OpI32Add || varOnLHS {
							nd.Arg0 = shVar
							nd.Arg1 = shInv
						} else {
							nd.Arg0 = shInv
							nd.Arg1 = shVar
						}
						if newNodes != nil {
							newNodes = SlabAppendOne(f.Slab, newNodes, nid)
						}
						reassocChanged = true
					}
					if newNodes != nil {
						b.Nodes = SlabOwnU16(f.Slab, newNodes)
					}
				}
				// Reassociate `((var + inv1) + inv2) -> var + (inv1 + inv2)_hoisted`
				// for non-constant loop-invariant operands when `(var + inv1)` is single-use
				// in the loop. Chains with distributive shift LICM above to collapse 2D
				// array addressing `((col<<k) + (row<<k)_inv) + base_inv` into one add.
				resetAddUse()
				for _, bid := range natBlks {
					b := &f.Blocks[bid]
					if b.TermCond != NoVal {
						bumpAddUse(b.TermCond)
					}
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead {
							continue
						}
						if nd.Arg0 != NoVal {
							bumpAddUse(nd.Arg0)
						}
						if nd.Arg1 != NoVal {
							bumpAddUse(nd.Arg1)
						}
						if nd.Arg2 != NoVal {
							bumpAddUse(nd.Arg2)
						}
					}
				}
				type invSumKey struct {
					a, b uint16
					is64 bool
				}
				var hoistedInvSum [8]struct {
					k  invSumKey
					id uint16
				}
				nHoistedInvSum := 0
				isStrictInv := func(id uint16) bool {
					n := &f.Nodes[id]
					return !n.Op.IsConst() && n.Block != hdrID && !dominates(hdrID, n.Block) && dominates(n.Block, preID)
				}
				for _, bid := range natBlks {
					if alwaysTraps[bid] {
						continue
					}
					for _, nid := range f.Blocks[bid].Nodes {
						if len(f.Nodes) >= MaxNodes-8 {
							break
						}
						nd := &f.Nodes[nid]
						if nd.Dead || (nd.Op != OpI32Add && nd.Op != OpI64Add) || nd.Arg0 == NoVal || nd.Arg1 == NoVal {
							continue
						}
						var inv2, innerID uint16 = NoVal, NoVal
						if isStrictInv(nd.Arg0) && !isInvariant(nd.Arg1) {
							inv2, innerID = nd.Arg0, nd.Arg1
						} else if isStrictInv(nd.Arg1) && !isInvariant(nd.Arg0) {
							inv2, innerID = nd.Arg1, nd.Arg0
						} else {
							continue
						}
						if getAddUse(innerID) != 1 {
							continue
						}
						inNd := &f.Nodes[innerID]
						if inNd.Dead || inNd.Op != nd.Op || inNd.Arg0 == NoVal || inNd.Arg1 == NoVal {
							continue
						}
						var inv1, varID uint16 = NoVal, NoVal
						if isStrictInv(inNd.Arg0) && !isInvariant(inNd.Arg1) {
							inv1, varID = inNd.Arg0, inNd.Arg1
						} else if isStrictInv(inNd.Arg1) && !isInvariant(inNd.Arg0) {
							inv1, varID = inNd.Arg1, inNd.Arg0
						} else {
							continue
						}
						is64 := nd.Op == OpI64Add
						ka, kb := inv1, inv2
						if ka > kb {
							ka, kb = kb, ka
						}
						var hoistID uint16 = NoVal
						for hi := 0; hi < nHoistedInvSum; hi++ {
							if hoistedInvSum[hi].k.a == ka && hoistedInvSum[hi].k.b == kb && hoistedInvSum[hi].k.is64 == is64 {
								hoistID = hoistedInvSum[hi].id
								break
							}
						}
						if hoistID == NoVal {
							if nHoistedInvSum >= len(hoistedInvSum) {
								continue
							}
							hoistID = uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: nd.Op, Typ: nd.Typ, Block: preID,
									Arg0: ka, Arg1: kb, Arg2: NoVal,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
							appendToPreheader(hoistID)
							hoistedInvSum[nHoistedInvSum] = struct {
								k  invSumKey
								id uint16
							}{invSumKey{ka, kb, is64}, hoistID}
							nHoistedInvSum++
							nd = &f.Nodes[nid]
						}
						nd.Arg0 = varID
						nd.Arg1 = hoistID
						reassocChanged = true
					}
				}
			}
		}
		// Hoist loop-invariant host base addresses (X26 + UXTW(addr)) and static table
		// bases (X26 + offset). In guardMode X26 never relocates across calls, and
		// allocateBank demotes any spilled OpHostBase/OpHostConstBase back to remat
		// with zero spill slot when GP registers are full.
		if guardMode && (f.Blocks[preID].Term == TermJump || f.Blocks[preID].Term == TermBranch) {
			hasSubHB := false
			for _, bid := range natBlks {
				if bid != hdrID && f.Blocks[bid].IsLoopHdr {
					hasSubHB = true
					break
				}
			}
			liveGPPhis, liveFPPhis := 0, 0
			for _, pnid := range hdr.Phis {
				if !f.Nodes[pnid].Dead {
					if (f.Nodes[pnid].Typ).IsFPBank() {
						liveFPPhis++
					} else {
						liveGPPhis++
					}
				}
			}
			minBaseUses, maxBaseHoist := 2, 4
			minConstUses, maxConstHoist := 1, 4
			if f.target().AddrModes.HasRegRegDisp {
				// Targets with native [base + idx + disp32] (AMD64) encode
				// [RBX + addr + disp32] in one instruction and add nd.Imm32 on
				// top of Arg2 for MemConstBaseFlag; skip ARM64/RV64 host-base hoisting.
				minBaseUses, maxBaseHoist = 999, 0
				minConstUses, maxConstHoist = 999, 0
			} else if loopHasCall {
				if hasSubHB || liveGPPhis > 6 {
					minBaseUses, maxBaseHoist = 999, 0
				} else {
					minBaseUses, maxBaseHoist = 4, 2
				}
				minConstUses, maxConstHoist = 999, 0
			} else if !hasSubHB && liveGPPhis <= 8 {
				minBaseUses = 1
			}
			// Hoist non-zero FP constants and multi-instruction GP constants (including
			// Remat=false magic-div multipliers created by lowerLoopConstDivRem) out of
			// innermost call-free loops. allocateBank automatically demotes any excess
			// back to Remat=true with zero spill slot when registers are full.
			gpPhiCap, gpHoistCap := 8, 4
			if f.target().Arch != ArchAMD64 {
				gpPhiCap, gpHoistCap = 16, 8
			}
			if !loopHasCall && !hasSubHB && (liveFPPhis <= 14 || liveGPPhis <= gpPhiCap) {
				fpConstHoist := 0
				gpConstHoist := 0
				isSimpleI64Imm := func(v uint64) bool {
					if v <= 0xFFFF || ^v <= 0xFFFF {
						return true
					}
					// Single MOVZ/MOVN shifted 16-bit chunk.
					for s := uint(16); s <= 48; s += 16 {
						if (v &^ (uint64(0xFFFF) << s)) == 0 {
							return true
						}
						if ((^v) &^ (uint64(0xFFFF) << s)) == 0 {
							return true
						}
					}
					return false
				}
				isMultiInsnI32 := func(v uint32) bool {
					if f.target().Arch == ArchAMD64 {
						return false
					}
					return v > 0xFFFF && ^v > 0xFFFF && !arm64LogicalImm32(v)
				}
				for _, bid := range natBlks {
					if alwaysTraps[bid] {
						continue
					}
					b := &f.Blocks[bid]
					bk := b.Nodes[:0]
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if !nd.Dead && liveFPPhis <= 14 && fpConstHoist < 8 &&
							((nd.Op == OpConstF32 && (nd.Imm64&0x7FFFFFFF) != 0) ||
								(nd.Op == OpConstF64 && (nd.Imm64&0x7FFFFFFFFFFFFFFF) != 0)) {
							nd.Remat = false
							nd.Block = preID
							appendToPreheader(nid)
							fpConstHoist++
							continue
						}
						if !nd.Dead && liveGPPhis <= gpPhiCap && gpConstHoist < gpHoistCap &&
							((nd.Op == OpConstI64 && !isSimpleI64Imm(nd.Imm64)) ||
								(nd.Op == OpConstI32 && isMultiInsnI32(uint32(nd.Imm64)))) {
							nd.Remat = false
							nd.Block = preID
							appendToPreheader(nid)
							gpConstHoist++
							continue
						}
						bk = append(bk, nid)
					}
					b.Nodes = bk
				}
			}
			var baseKeys [32]uint16
			var baseCnts [32]int
			nBaseKeys := 0
			for _, bid := range natBlks {
				b := &f.Blocks[bid]
				if b.LoopDepth < hdr.LoopDepth || !dominates(hdrID, bid) {
					continue
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Sub&MemHostBaseFlag != 0 {
						continue
					}
					if nd.Imm32 == 0 || !isInvariant(nd.Arg0) || f.Nodes[nd.Arg0].Op.IsConst() {
						continue
					}
					if f.target().OffEncodable(nd.Sub, nd.Imm32) {
						found := false
						for bi := 0; bi < nBaseKeys; bi++ {
							if baseKeys[bi] == nd.Arg0 {
								baseCnts[bi]++
								found = true
								break
							}
						}
						if !found && nBaseKeys < len(baseKeys) {
							baseKeys[nBaseKeys] = nd.Arg0
							baseCnts[nBaseKeys] = 1
							nBaseKeys++
						}
					}
				}
			}
			for i := 1; i < nBaseKeys; i++ {
				bk, bc := baseKeys[i], baseCnts[i]
				k := i - 1
				for k >= 0 && baseCnts[k] < bc {
					baseKeys[k+1], baseCnts[k+1] = baseKeys[k], baseCnts[k]
					k--
				}
				baseKeys[k+1], baseCnts[k+1] = bk, bc
			}
			var hoistedBaseK [16]uint16
			var hoistedBaseV [16]uint16
			hoistCount := 0
			for bi := 0; bi < nBaseKeys; bi++ {
				if baseCnts[bi] >= minBaseUses && hoistCount < maxBaseHoist && hoistCount < len(hoistedBaseK) && len(f.Nodes) < MaxNodes-1 {
					addrV := baseKeys[bi]
					hbID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpHostBase, Typ: MtI64, Arg0: addrV, Arg1: NoVal,
							Block: preID, PhysReg: RegNone, HomeSlot: NoSlot,
						})
					appendToPreheader(hbID)
					hoistedBaseK[hoistCount] = addrV
					hoistedBaseV[hoistCount] = hbID
					hoistCount++
				}
			}
			if hoistCount > 0 {
				for _, bid := range natBlks {
					b := &f.Blocks[bid]
					if b.LoopDepth < hdr.LoopDepth || !dominates(hdrID, bid) {
						continue
					}
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Sub&MemFlagMask != 0 {
							continue
						}
						for hi := 0; hi < hoistCount; hi++ {
							if hoistedBaseK[hi] == nd.Arg0 {
								if nd.Imm32 == 0 || f.target().OffEncodable(nd.Sub, nd.Imm32) {
									nd.Arg0 = hoistedBaseV[hi]
									nd.Sub |= MemHostBaseFlag
								}
								break
							}
						}
					}
				}
			}
			// Hoist static table bases X_table = X26 + uint64(offset) for loads/stores
			// with unencodable or large constant offsets (collapsing 5 insns -> 1 LDR/STR!).
			var constOffKeys [32]uint32
			var constOffCnts [32]int
			nConstOffs := 0
			for _, bid := range natBlks {
				b := &f.Blocks[bid]
				if b.LoopDepth < hdr.LoopDepth || !dominates(hdrID, bid) {
					continue
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Sub&MemFlagMask != 0 || nd.Imm32 == 0 {
						continue
					}
					if f.Nodes[nd.Arg0].Op.IsConst() {
						continue
					}
					sz := uint32(MemSizeBytes(nd.Sub &^ MemFlagMask))
					if nd.Imm32 > 4095 || nd.Imm32%sz != 0 || nd.Imm32/sz > 4095 {
						found := false
						for ci := 0; ci < nConstOffs; ci++ {
							if constOffKeys[ci] == nd.Imm32 {
								constOffCnts[ci]++
								found = true
								break
							}
						}
						if !found && nConstOffs < len(constOffKeys) {
							constOffKeys[nConstOffs] = nd.Imm32
							constOffCnts[nConstOffs] = 1
							nConstOffs++
						}
					}
				}
			}
			for i := 1; i < nConstOffs; i++ {
				ck, cc := constOffKeys[i], constOffCnts[i]
				k := i - 1
				for k >= 0 && constOffCnts[k] < cc {
					constOffKeys[k+1], constOffCnts[k+1] = constOffKeys[k], constOffCnts[k]
					k--
				}
				constOffKeys[k+1], constOffCnts[k+1] = ck, cc
			}
			var hoistedConstK [16]uint32
			var hoistedConstV [16]uint16
			constCount := 0
			for ci := 0; ci < nConstOffs; ci++ {
				if constOffCnts[ci] >= minConstUses && constCount < maxConstHoist && constCount < len(hoistedConstK) && len(f.Nodes) < MaxNodes-1 {
					off := constOffKeys[ci]
					cbID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpHostConstBase, Typ: MtI64, Arg0: NoVal, Arg1: NoVal, Imm32: off,
							Block: preID, PhysReg: RegNone, HomeSlot: NoSlot,
						})
					appendToPreheader(cbID)
					hoistedConstK[constCount] = off
					hoistedConstV[constCount] = cbID
					constCount++
				}
			}
			if constCount > 0 {
				for _, bid := range natBlks {
					b := &f.Blocks[bid]
					if b.LoopDepth < hdr.LoopDepth || !dominates(hdrID, bid) {
						continue
					}
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Sub&MemFlagMask != 0 || nd.Imm32 == 0 {
							continue
						}
						if f.Nodes[nd.Arg0].Op.IsConst() {
							continue
						}
						for hi := 0; hi < constCount; hi++ {
							if hoistedConstK[hi] == nd.Imm32 {
								nd.Arg2 = hoistedConstV[hi]
								nd.Sub |= MemConstBaseFlag
								break
							}
						}
					}
				}
			}
			// Loop-carried memory scalar promotion: promote loop-modified struct
			// fields / stack slots `[base + off]` into register Phis across single-block
			// call-free loops when provably unaliased and trap-exact.
			if !fastTier && !loopHasCall && !loopHasUnknownStore && loopStoreCount > 0 {
				origNBlocks := len(f.Blocks)
				if f.promoteLoopMemScalars(hdrID, preID, hdrRPO, endRPO, natBlks, dominates, alwaysTraps, memMinBytes) {
					promotedDiamond = true
				}
				if len(f.Blocks) > origNBlocks {
					splitAnyExit = true
					for len(alwaysTraps) < len(f.Blocks) {
						alwaysTraps = SlabAppendOne(f.TmpSlab, alwaysTraps, false)
						natEpoch = SlabAppendOne(f.TmpSlab, natEpoch, uint32(0))
						f.RARPOIdx = SlabAppendOne(f.Slab, f.RARPOIdx, rpoIdx[hdrID]+1)
						f.RAIdom = SlabAppendOne(f.Slab, f.RAIdom, int(hdrID))
					}
					rpoIdx = f.RARPOIdx
					idom = f.RAIdom
				}
				f.forwardLoopCarriedStores(hdrID, preID, natBlks, dominates, alwaysTraps)
			}
			// Loop-carried Wasm global promotion: in innermost loops (including multi-block
			// loops with cold-branch calls and if/else diamonds), promote read-modify-write
			// globals into register Phis while keeping OpGlobalSet write-through and reloading
			// after any call that may modify the global.
			if f.OpFlags&FlagGlobal != 0 && len(natBlks) <= 96 && f.Blocks[preID].Term == TermJump && len(hdr.Phis) <= 14 {
				f.promoteLoopGlobals(hdrID, preID, hdrRPO, natBlks, rpoIdx, dominates, calleeClobbers)
			}
		}
		if !fastTier && f.Blocks[preID].Term == TermJump {
			// Induction-variable strength reduction: replace loop mul(iv, K) with
			// an additive Phi acc += step*K (1-cycle ADD instead of 3-cycle MUL).
			if f.OpFlags&FlagIntMul != 0 {
				if !t2LeanTinyGo {
					f.reduceLoopMulIVs(hdrID, preID, hdrRPO, endRPO, dominates)
				}
			}

			// Host-pointer induction variable strength reduction: promote ascending
			// i32 pointer Phis p = phi(pInit, p + stride) into 64-bit host pointers
			// X_p = X26 + UXTW(p) when unconditional header/body accesses prove
			// p + stride cannot wrap 32-bit unsigned (safe across calls in guardMode
			// because X26 never relocates and X_p replaces p in-place with 0 extra regs).
			if guardMode && f.OpFlags&FlagMem != 0 && !f.hasRegRegDisp() {
				f.promoteLoopHostPtrIVs(hdrID, preID, hdrRPO, endRPO, memBelow4GiB, dominates)
				if !fastTier && !loopHasCall {
					f.promoteLoopInvHostBases(hdrID, preID, natBlks, dominates)
				}
			}
		}
	}

	// Fold mathematically provable non-wrapping load/store(i32.add(base, C), off)
	// before promoteLoopHostPtrIVs and promoteBlockHostBases so adjacent accesses
	// share host bases and pair into LDP/STP.
	if !fastTier && f.OpFlags&FlagMem != 0 && f.foldSafeAddOffsets(guardMode, memBelow4GiB, false) {
		reassocChanged = true
	}

	if reassocChanged {
		f.runDCE()
	}

	// Intra-block host-base materialization for targets without [base + idx + disp32].
	if !fastTier && f.OpFlags&FlagMem != 0 && !f.hasRegRegDisp() {
		f.promoteBlockHostBases(guardMode)
	}

	if guardMode {
		// Rule E1: Fold i32.shl(idx, log2(size)) into scaled ARM64 [base, W_idx, UXTW #s]
		// (both linMemReg and MemConstBaseFlag) when offset == 0 and either
		// KnownLZ32(idx) >= log2(size) or a dominating unsigned bounds check proves
		// idx < (1 << (32 - shift)) (zero 32-bit wraparound).
		domBoundedBelow := func(bid, idxV uint16, limit uint64) bool {
			cur := bid
			for hops := 0; hops < 3; hops++ {
				cb := &f.Blocks[cur]
				if len(cb.Preds) != 1 {
					return false
				}
				p := cb.Preds[0]
				pb := &f.Blocks[p]
				if pb.Term == TermBranch && pb.TermCond != NoVal && (pb.Succ0 == cur) != (pb.Succ1 == cur) {
					taken := pb.Succ0 == cur
					cn := &f.Nodes[pb.TermCond]
					if !cn.Dead && cn.Arg0 != NoVal && cn.Arg1 != NoVal {
						var op Op = cn.Op
						var c uint32
						okCmp := false
						if cn.Arg0 == idxV && f.Nodes[cn.Arg1].Op == OpConstI32 {
							c, okCmp = uint32(f.Nodes[cn.Arg1].Imm64), true
						} else if cn.Arg1 == idxV && f.Nodes[cn.Arg0].Op == OpConstI32 {
							c, okCmp = uint32(f.Nodes[cn.Arg0].Imm64), true
							switch op {
							case OpI32LtU:
								op = OpI32GtU
							case OpI32LeU:
								op = OpI32GeU
							case OpI32GtU:
								op = OpI32LtU
							case OpI32GeU:
								op = OpI32LeU
							default:
								okCmp = false
							}
						}
						if okCmp {
							if !taken {
								switch op {
								case OpI32LtU:
									op = OpI32GeU
								case OpI32LeU:
									op = OpI32GtU
								case OpI32GtU:
									op = OpI32LeU
								case OpI32GeU:
									op = OpI32LtU
								default:
									okCmp = false
								}
							}
							if okCmp {
								if (op == OpI32LtU && uint64(c) <= limit) || (op == OpI32LeU && uint64(c)+1 <= limit) {
									return true
								}
							}
						}
					}
				}
				cur = p
			}
			return false
		}
		foldedScale := false
		if tgt := f.target(); tgt.AddrModes.HasScaledIndex {
			isAMD64 := f.targetArch() == ArchAMD64
			type constBaseKey struct {
				pre uint16
				imm uint32
			}
			var hoistedCB map[constBaseKey]uint16
			var preCBCount map[uint16]int
			// findCallFreePreheader finds the dominating preheader for the
			// enclosing call-free natural loop of bid (or NoBlock).
			findCallFreePreheader := func(bid uint16) uint16 {
				if f.Blocks[bid].LoopDepth == 0 {
					return NoBlock
				}
				// Walk up idom to enclosing loop header.
				cur := bid
				var hdr uint16 = NoBlock
				for steps := 0; steps < 32; steps++ {
					if f.Blocks[cur].IsLoopHdr {
						hdr = cur
						break
					}
					if cur == f.RPO[0] || idom[cur] < 0 {
						break
					}
					cur = uint16(idom[cur])
				}
				if hdr == NoBlock {
					return NoBlock
				}
				// Require single preheader outside the loop.
				hdrRPO := rpoIdx[hdr]
				var pre uint16 = NoBlock
				for _, p := range f.Blocks[hdr].Preds {
					if rpoIdx[p] >= 0 && rpoIdx[p] < hdrRPO {
						if pre != NoBlock {
							return NoBlock
						}
						pre = p
					}
				}
				if pre == NoBlock {
					return NoBlock
				}
				// Verify loop blocks dominated by hdr have no calls or mem.grow.
				for _, lbid := range f.RPO[hdrRPO:] {
					if f.Blocks[lbid].LoopDepth < f.Blocks[hdr].LoopDepth {
						continue
					}
					// Check hdr dominates lbid.
					c2 := lbid
					dom := false
					for st := 0; st < 32; st++ {
						if c2 == hdr {
							dom = true
							break
						}
						if c2 == f.RPO[0] || idom[c2] < 0 || rpoIdx[c2] < hdrRPO {
							break
						}
						c2 = uint16(idom[c2])
					}
					if !dom {
						continue
					}
					for _, lnid := range f.Blocks[lbid].Nodes {
						lnd := &f.Nodes[lnid]
						if !lnd.Dead && (lnd.Op == OpCall || lnd.Op == OpCallIndirect || lnd.Op == OpMemGrow || lnd.Op == OpGCV6StructAlloc || lnd.Op == OpGCV6ArrayAlloc) {
							return NoBlock
						}
					}
				}
				return pre
			}
			for _, bid := range f.RPO {
				b := &f.Blocks[bid]
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					fl := nd.Sub & MemFlagMask
					needConstBase := !isAMD64 && guardMode && fl == 0 && nd.Imm32 != 0 && b.LoopDepth > 0
					if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || (fl != 0 && fl != MemConstBaseFlag) || (!isAMD64 && fl == 0 && nd.Imm32 != 0 && !needConstBase) || (isAMD64 && nd.Imm32 > 0x7FFF_FFFF) {
						continue
					}
					if isAMD64 && nd.MemScale() != 0 {
						continue
					}
					sub := nd.Sub &^ MemFlagMask
					sz := MemSizeBytes(sub)
					shNd := &f.Nodes[nd.Arg0]
					if shNd.Op != OpI32Shl || shNd.Arg1 == NoVal || f.Nodes[shNd.Arg1].Op != OpConstI32 {
						continue
					}
					shift := f.Nodes[shNd.Arg1].Imm64 & 31
					if isAMD64 {
						if shift < 1 || shift > 3 {
							continue
						}
					} else {
						var wantShift uint64
						switch sz {
						case 2:
							wantShift = 1
						case 4:
							wantShift = 2
						case 8:
							wantShift = 3
						default:
							continue
						}
						if shift != wantShift {
							continue
						}
					}
					idxV := shNd.Arg0
					if !f.Nodes[idxV].Op.IsConst() && (f.irKnownLZ32(idxV) >= int(shift) || domBoundedBelow(bid, idxV, uint64(1)<<(32-shift))) {
						if needConstBase {
							if len(f.Nodes) >= MaxNodes-8 {
								continue
							}
							pre := findCallFreePreheader(bid)
							if pre == NoBlock {
								continue
							}
							k := constBaseKey{pre: pre, imm: nd.Imm32}
							hbID, exists := hoistedCB[k]
							if !exists {
								if preCBCount[pre] >= 4 {
									continue
								}
								hbID = uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op:       OpHostConstBase,
										Typ:      MtI64,
										Arg0:     NoVal,
										Arg1:     NoVal,
										Arg2:     NoVal,
										Imm32:    nd.Imm32,
										Block:    pre,
										PhysReg:  RegNone,
										HomeSlot: NoSlot,
									})
								f.Blocks[pre].Nodes = SlabAppendOne(f.Slab,

									f.Blocks[pre].Nodes, hbID)
								if hoistedCB == nil {
									hoistedCB = make(map[constBaseKey]uint16, 4)
									preCBCount = make(map[uint16]int, 4)
								}
								hoistedCB[k] = hbID
								preCBCount[pre]++
							}
							nd = &f.Nodes[nid]
							nd.Arg0 = idxV
							nd.Arg2 = hbID
							nd.Imm32 = 0
							nd.Sub |= MemConstBaseFlag | MemScaledIdxFlag
							foldedScale = true
							continue
						}
						nd.Arg0 = idxV
						if isAMD64 {
							nd.SetMemScale(uint8(shift))
						} else {
							nd.Sub |= MemScaledIdxFlag
						}
						foldedScale = true
					}
				}
			}
		}
		if foldedScale {
			f.runDCE()
		}
	}
	if splitAnyExit {
		f.ComputeRPO()
		f.RAIdom = f.RAIdom[:0]
	}
	return promotedDiamond, hoistedConstLoad
}

// forwardLoopCarriedStores performs write-through loop-carried store-to-load
// forwarding for memory slots `[base + off]` in call-free loops (including
// multi-block loops where other loads may alias `[base + off]`). Because the
// store remains in place (write-through), only non-aliasing against other
// stores in the loop is required — eliminating the 5-cycle store-to-load
// reload stall on every iteration of parser/lexer/stream loops.
func (f *zColdFunc) forwardLoopCarriedStores(
	hdrID, preID uint16,
	natBlks []uint16,
	dominates func(a, b uint16) bool,
	alwaysTraps []bool,
) {
	hdr := &f.Blocks[hdrID]
	pre := &f.Blocks[preID]
	if pre.Term != TermJump || len(hdr.Preds) != 2 || len(hdr.Phis) > 12 || len(f.Nodes) >= MaxNodes-32 {
		return
	}
	var latchID uint16 = NoBlock
	for _, p := range hdr.Preds {
		if p != preID {
			latchID = p
			break
		}
	}
	if latchID == NoBlock || alwaysTraps[latchID] {
		return
	}
	// Collect all live stores in the natural loop.
	type stInfo struct {
		nid uint16
		blk uint16
	}
	var stores [8]stInfo
	nStores := 0
	for _, bid := range natBlks {
		if alwaysTraps[bid] {
			continue
		}
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpStore {
				if nStores >= len(stores) {
					return
				}
				stores[nStores] = stInfo{nid: nid, blk: bid}
				nStores++
			}
		}
	}
	if nStores == 0 {
		return
	}
	isInv := func(v uint16) bool {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return false
		}
		vn := &f.Nodes[v]
		if vn.Op.IsConst() || vn.Op == OpParam {
			return true
		}
		return vn.Block != hdrID && dominates(vn.Block, preID)
	}
	// Find header loads before any store or trapping op in hdrID.
	type cand struct {
		ldNID uint16
		stNID uint16
	}
	var cands [4]cand
	nCands := 0
	for _, nid := range hdr.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		if nd.Op == OpStore || nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpMemCopy || nd.Op == OpMemFill || nd.Op == OpMemGrow || nd.Op == OpUnreachable {
			break
		}
		if nd.Op != OpLoad || nd.Sub&MemFlagMask != 0 {
			continue
		}
		switch nd.Sub {
		case MemI32, MemI64, MemF32, MemF64:
		default:
			continue
		}
		if !isInv(nd.Arg0) {
			continue
		}
		ldSz := uint64(MemSizeBytes(nd.Sub))
		// Find the unique store in natBlks that writes to [nd.Arg0 + nd.Imm32] and dominates latchID,
		// with every other store in natBlks provably disjoint (same base, non-overlapping offset).
		var matchSt uint16 = NoVal
		ok := true
		for si := 0; si < nStores; si++ {
			st := &f.Nodes[stores[si].nid]
			if st.Sub&MemFlagMask == 0 && st.Arg0 == nd.Arg0 && st.Imm32 == nd.Imm32 && st.Sub == nd.Sub {
				if matchSt != NoVal || !dominates(stores[si].blk, latchID) {
					ok = false
					break
				}
				matchSt = stores[si].nid
			} else if st.Sub&MemFlagMask == 0 && st.Arg0 == nd.Arg0 {
				stSz := uint64(MemSizeBytes(st.Sub))
				if uint64(st.Imm32)+stSz > uint64(nd.Imm32) && uint64(nd.Imm32)+ldSz > uint64(st.Imm32) {
					ok = false
					break
				}
			} else {
				ok = false
				break
			}
		}
		if !ok || matchSt == NoVal {
			continue
		}
		if nCands < len(cands) && len(hdr.Phis)+nCands < 14 {
			cands[nCands] = cand{ldNID: nid, stNID: matchSt}
			nCands++
		}
	}
	if nCands == 0 {
		return
	}
	for ci := 0; ci < nCands; ci++ {
		if len(f.Nodes) >= MaxNodes-8 {
			break
		}
		ld := &f.Nodes[cands[ci].ldNID]
		st := &f.Nodes[cands[ci].stNID]
		if ld.Dead || st.Dead {
			continue
		}
		ldTyp, ldSub, ldArg0, ldImm32 := ld.Typ, ld.Sub, ld.Arg0, ld.Imm32
		stArg1 := st.Arg1
		// Hoist initial load to preID.
		initID := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op:       OpLoad,
			Typ:      ldTyp,
			Sub:      ldSub,
			Arg0:     ldArg0,
			Arg1:     NoVal,
			Arg2:     NoVal,
			Imm32:    ldImm32,
			Block:    preID,
			PhysReg:  RegNone,
			HomeSlot: NoSlot,
		})
		pre.Nodes = SlabAppendOne(f.Slab, pre.Nodes, initID)
		// Create header Phi(preID: initID, latchID: stArg1).
		phiIdx := uint16(len(f.Phis))
		inStart := uint32(len(f.PhiInputs))
		f.PhiInputs = SlabAppend(f.Slab, f.PhiInputs,
			PhiInput{Pred: preID, Val: initID},
			PhiInput{Pred: latchID, Val: stArg1},
		)
		phiValID := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op:       OpPhi,
			Typ:      ldTyp,
			Arg0:     phiIdx,
			Arg1:     NoVal,
			Arg2:     NoVal,
			Block:    hdrID,
			PhysReg:  RegNone,
			HomeSlot: NoSlot,
		})
		f.Phis = SlabAppendOne(f.Slab, f.Phis, PhiDesc{
			ValID:   phiValID,
			Local:   NoVal,
			Typ:     ldTyp,
			Block:   hdrID,
			InStart: inStart,
			InCount: 2,
			InCap:   2,
		})
		hdr.Phis = SlabAppendOne(f.Slab, hdr.Phis, phiValID)
		// Replace all uses of ldNID with phiValID and kill ldNID.
		oldID := cands[ci].ldNID
		f.Nodes[oldID].Dead = true
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if b.TermCond == oldID {
				b.TermCond = phiValID
			}
			for _, nid := range b.Nodes {
				nn := &f.Nodes[nid]
				if nn.Dead {
					continue
				}
				switch nn.Op {
				case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpReturn:
					for k := uint16(0); k < nn.Arg1; k++ {
						if f.ExtraArgs[nn.Arg0+k] == oldID {
							f.ExtraArgs[nn.Arg0+k] = phiValID
						}
					}
					if nn.Op == OpCallIndirect && nn.Arg2 == oldID {
						nn.Arg2 = phiValID
					}
				case OpParam, OpConstI32, OpConstI64, OpConstF32, OpConstF64, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop:
				default:
					if nn.Arg0 == oldID {
						nn.Arg0 = phiValID
					}
					if nn.Arg1 == oldID && nn.Op != OpLoad && nn.Op != OpGlobalSet && nn.Op != OpSpillGap && nn.Op != OpCopy && nn.Op != OpHostBase {
						nn.Arg1 = phiValID
					}
					if nn.Arg2 == oldID && (nn.Op == OpSelect || nn.Op == OpMemCopy || nn.Op == OpMemFill || nn.Op == OpV128Ternary || nn.Op == OpGCV6StructSet) {
						nn.Arg2 = phiValID
					}
				}
			}
		}
		for pi := range f.Phis {
			p := &f.Phis[pi]
			if f.Nodes[p.ValID].Dead {
				continue
			}
			for k := uint16(0); k < p.InCount; k++ {
				if f.PhiInputs[p.InStart+uint32(k)].Val == oldID {
					f.PhiInputs[p.InStart+uint32(k)].Val = phiValID
				}
			}
		}
	}
}

// promoteLoopMemScalars promotes loop-modified unaliased memory slots
// `[base + off]` (i32/i64/f32/f64) into header Phis across single-block
// and 1-arm diamond call-free loops, hoisting the initial load to preID
// and sinking the final store to the unique dedicated exit block.
// Returns true if a multi-block diamond loop had scalars promoted.
func (f *zColdFunc) promoteLoopMemScalars(
	hdrID, preID uint16,
	hdrRPO, endRPO int,
	natBlks []uint16,
	dominates func(a, b uint16) bool,
	alwaysTraps []bool,
	memMinBytes uint64,
) bool {
	hdr := &f.Blocks[hdrID]
	pre := &f.Blocks[preID]
	if (pre.Term != TermJump && pre.Term != TermBranch) || hdr.Term != TermBranch || len(hdr.Preds) != 2 || len(hdr.Phis) > 10 || len(f.Nodes) >= MaxNodes-32 {
		return false
	}
	if pre.Term != TermJump {
		return false
	}
	// Require a single-block loop (hdr -> hdr backedge, or hdr -> empty backBlk -> hdr,
	// with hdr -> exitBlk dedicated exit).
	var exitBlk uint16 = NoBlock
	var backPred uint16 = hdrID
	isEmptyBack := func(cid uint16) bool {
		if cid == NoBlock || cid == hdrID {
			return false
		}
		cb := &f.Blocks[cid]
		if cb.Term != TermJump || cb.Succ0 != hdrID || len(cb.Preds) != 1 || cb.Preds[0] != hdrID || len(cb.Phis) != 0 {
			return false
		}
		for _, nid := range cb.Nodes {
			if !f.Nodes[nid].Dead && !f.Nodes[nid].Op.IsConst() {
				return false
			}
		}
		return true
	}
	if len(natBlks) == 1 {
		if hdr.Succ0 == hdrID && hdr.Succ1 != hdrID && hdr.Succ1 != NoBlock {
			exitBlk = hdr.Succ1
		} else if hdr.Succ1 == hdrID && hdr.Succ0 != hdrID && hdr.Succ0 != NoBlock {
			exitBlk = hdr.Succ0
		} else {
			return false
		}
	} else if len(natBlks) == 2 {
		if isEmptyBack(hdr.Succ0) && hdr.Succ1 != hdrID && hdr.Succ1 != NoBlock {
			backPred, exitBlk = hdr.Succ0, hdr.Succ1
		} else if isEmptyBack(hdr.Succ1) && hdr.Succ0 != hdrID && hdr.Succ0 != NoBlock {
			backPred, exitBlk = hdr.Succ1, hdr.Succ0
		} else {
			return false
		}
	} else {
		return false
	}
	if alwaysTraps[exitBlk] || len(f.Blocks[exitBlk].Preds) == 0 {
		return false
	}
	needSplitExit := len(f.Blocks[exitBlk].Preds) != 1 || f.Blocks[exitBlk].Preds[0] != hdrID
	if needSplitExit {
		if len(f.Blocks) >= MaxBlocks-4 {
			return false
		}
		hasHdrPred := false
		for _, p := range f.Blocks[exitBlk].Preds {
			if p == hdrID {
				hasHdrPred = true
				break
			}
		}
		if !hasHdrPred {
			return false
		}
	}

	isInv := func(v uint16) bool {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return false
		}
		if f.Nodes[v].Op.IsConst() {
			return true
		}
		defBlk := f.Nodes[v].Block
		return defBlk != hdrID && dominates(defBlk, preID)
	}
	isFullWordSub := func(sub uint8) bool {
		s := sub &^ MemFlagMask
		return s == MemI32 || s == MemI64 || s == MemF32 || s == MemF64 || s == MemV128
	}
	mayTrapOther := func(nd *Node) bool {
		if nd.Op.IsPure() {
			return false
		}
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) {
			bn := &f.Nodes[nd.Arg1]
			switch nd.Op {
			case OpI32DivS:
				if bn.Op == OpConstI32 && int32(bn.Imm64) != 0 && int32(bn.Imm64) != -1 {
					return false
				}
			case OpI32RemS, OpI32DivU, OpI32RemU:
				if bn.Op == OpConstI32 && uint32(bn.Imm64) != 0 {
					return false
				}
			case OpI64DivS:
				if bn.Op == OpConstI64 && int64(bn.Imm64) != 0 && int64(bn.Imm64) != -1 {
					return false
				}
			case OpI64RemS, OpI64DivU, OpI64RemU:
				if bn.Op == OpConstI64 && bn.Imm64 != 0 {
					return false
				}
			}
		}
		return true
	}

	// Canonicalize (arg0, imm32) without equating 32-bit wrapping OpI32Add/OpI32Sub
	// with non-wrapping memarg offsets (e.g., i32.add(FP, 12)+0 wraps modulo 2^32
	// whereas FP+12 traps OOB when FP >= 2^32-12).
	canonMem := func(arg0 uint16, imm32 uint32) (uint16, uint64, bool) {
		if arg0 == NoVal || int(arg0) >= len(f.Nodes) {
			return NoVal, 0, false
		}
		if !f.MemAddr64 && f.Nodes[arg0].Op == OpConstI32 {
			return NoVal, uint64(uint32(f.Nodes[arg0].Imm64)) + uint64(imm32), true
		}
		if !isInv(arg0) || f.Nodes[arg0].Op.IsConst() {
			return NoVal, 0, false
		}
		return arg0, uint64(imm32), true
	}

	type slotKey struct {
		base uint16
		off  uint64
		sub  uint8
		typ  MachineType
	}
	type slotCand struct {
		key      slotKey
		rawArg0  uint16
		rawImm32 uint32
		loads    int
		stores   int
		firstIdx int
		firstSt  int
	}
	var cands []slotCand
	for idx, nid := range hdr.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Sub&MemFlagMask != 0 {
			continue
		}
		if !isFullWordSub(nd.Sub) {
			continue
		}
		cBase, cOff, ok := canonMem(nd.Arg0, nd.Imm32)
		if !ok {
			continue
		}
		typ := nd.Typ
		if nd.Op == OpStore {
			typ = f.Nodes[nd.Arg1].Typ
		}
		k := slotKey{base: cBase, off: cOff, sub: nd.Sub, typ: typ}
		found := -1
		for i := range cands {
			if cands[i].key == k {
				found = i
				break
			}
		}
		if found < 0 {
			if len(cands) >= 12 {
				continue
			}
			cands = append(cands, slotCand{key: k, rawArg0: nd.Arg0, rawImm32: nd.Imm32, firstIdx: idx, firstSt: -1})
			found = len(cands) - 1
		}
		if nd.Op == OpLoad {
			cands[found].loads++
		} else {
			cands[found].stores++
			if cands[found].firstSt < 0 {
				cands[found].firstSt = idx
			}
		}
	}

	promoted := 0
	storeBlk := exitBlk
	pMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(pMark)
	var remap []uint16
	remappedAny := false
	for _, c := range cands {
		if promoted >= 4 || len(hdr.Phis) >= 12 || len(f.Nodes) >= MaxNodes-12 {
			break
		}
		if c.stores == 0 || (c.loads == 0 && c.stores < 2) {
			continue
		}
		if !isInv(c.rawArg0) {
			continue
		}
		cSz := uint64(MemSizeBytes(c.key.sub))
		cStart := c.key.off
		cEnd := cStart + cSz
		cRawEnd := uint64(c.rawImm32) + cSz

		// Track highest provably in-bounds end offset on c.rawArg0 reached at or before firstSt.
		maxCheckedEnd := cRawEnd
		for idx, nid := range hdr.Nodes {
			if idx > c.firstSt {
				break
			}
			nd := &f.Nodes[nid]
			if !nd.Dead && (nd.Op == OpLoad || nd.Op == OpStore) && nd.Sub&MemFlagMask == 0 && nd.Arg0 == c.rawArg0 {
				if e := uint64(nd.Imm32) + uint64(MemSizeBytes(nd.Sub)); e > maxCheckedEnd {
					maxCheckedEnd = e
				}
			}
		}

		// Check whether a dominating preheader store already provides the initial value
		// for [cStart, cEnd), avoiding any hoisted preheader load (which makes earlier
		// potentially-trapping loads in hdr safe to keep before c.firstIdx).
		vInit := uint16(NoVal)
		scanBlk := preID
		for hop := 0; hop < 2 && vInit == NoVal; hop++ {
			sb := &f.Blocks[scanBlk]
			blocked := false
			for pi := len(sb.Nodes) - 1; pi >= 0; pi-- {
				pnd := &f.Nodes[sb.Nodes[pi]]
				if pnd.Dead {
					continue
				}
				if pnd.Op == OpCall || pnd.Op == OpCallIndirect || pnd.Op == OpMemCopy || pnd.Op == OpMemFill || pnd.Op == OpMemGrow {
					blocked = true
					break
				}
				if pnd.Op != OpStore {
					continue
				}
				oBase, oOff, cok := canonMem(pnd.Arg0, pnd.Imm32)
				if !cok || oBase != c.key.base {
					blocked = true
					break
				}
				if oOff == c.key.off && pnd.Sub == c.key.sub && pnd.Arg1 != NoVal && f.Nodes[pnd.Arg1].Typ == c.key.typ {
					vInit = pnd.Arg1
					break
				}
				oEnd := oOff + uint64(MemSizeBytes(pnd.Sub))
				if cEnd > 0x1000_0000 || oEnd > 0x1000_0000 || !(oEnd <= cStart || cEnd <= oOff) {
					blocked = true
					break
				}
			}
			if blocked || vInit != NoVal || len(sb.Preds) != 1 || sb.Preds[0] == scanBlk {
				break
			}
			scanBlk = sb.Preds[0]
		}

		// Verify:
		// 1. Every other load/store in hdr is provably disjoint from [cStart, cEnd) on same base
		//    (a load from an unknown base could read slot c on iteration 2+ after c's store is deferred!).
		// 2. No earlier non-load trapping op before first access (unless vInit != NoVal).
		// 3. No potentially trapping op after first store (exact trap-observable memory).
		ok := true
		for idx, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpLoad || nd.Op == OpStore {
				if nd.Sub&MemFlagMask != 0 {
					ok = false
					break
				}
				oBase, oStart, cok := canonMem(nd.Arg0, nd.Imm32)
				if !cok || oBase != c.key.base {
					ok = false
					break
				}
				if oStart == cStart && nd.Sub == c.key.sub &&
					((nd.Op == OpLoad && nd.Typ == c.key.typ) || (nd.Op == OpStore && f.Nodes[nd.Arg1].Typ == c.key.typ)) {
					continue
				}
				oEnd := oStart + uint64(MemSizeBytes(nd.Sub))
				// Guard against 32-bit wraparound aliasing when canonicalizing i32.add offsets.
				if cEnd > 0x1000_0000 || oEnd > 0x1000_0000 || !(oEnd <= cStart || cEnd <= oStart) {
					ok = false
					break
				}
				if idx < c.firstIdx && vInit == NoVal && nd.Op == OpStore {
					// Store before first access of c: safe only if c cannot trap when nd succeeded.
					cNoTrap := c.key.base == NoVal && cEnd <= memMinBytes
					if !cNoTrap && (nd.Arg0 != c.rawArg0 || cRawEnd > uint64(nd.Imm32)+uint64(MemSizeBytes(nd.Sub))) {
						ok = false
						break
					}
				}
				if idx > c.firstSt {
					// Access after first store of c: safe only if nd cannot trap (dominated by an earlier in-bounds check).
					ndNoTrap := oBase == NoVal && oEnd <= memMinBytes
					if !ndNoTrap && (nd.Arg0 != c.rawArg0 || uint64(nd.Imm32)+uint64(MemSizeBytes(nd.Sub)) > maxCheckedEnd) {
						ok = false
						break
					}
				}
				continue
			}
			if idx < c.firstIdx && vInit == NoVal && mayTrapOther(nd) {
				ok = false
				break
			}
			if idx > c.firstSt && mayTrapOther(nd) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}

		// 0. If exitBlk has multiple predecessors (e.g., rotated loop where preID
		//    and hdrID both branch to exitBlk), split edge hdrID -> exitBlk with
		//    a dedicated sink block so exit stores run ONLY when the loop ran.
		if promoted == 0 && needSplitExit {
			sinkID := uint16(len(f.Blocks))
			f.AppendBlock(Block{
				ID:         sinkID,
				Preds:      SlabU16_1(f.Slab, hdrID),
				Nodes:      SlabCap[uint16](f.Slab, 4),
				LoopDepth:  f.Blocks[exitBlk].LoopDepth,
				LoopEndBlk: NoBlock,
				Idom:       NoBlock,
				Term:       TermJump,
				TermCond:   NoVal,
				Succ0:      exitBlk,
				Succ1:      NoBlock,
			})
			// Re-fetch hdr/pre pointers in case AppendBlock grew f.Blocks.
			hdr = &f.Blocks[hdrID]
			pre = &f.Blocks[preID]
			if hdr.Succ0 == exitBlk {
				hdr.Succ0 = sinkID
			}
			if hdr.Succ1 == exitBlk {
				hdr.Succ1 = sinkID
			}
			eb := &f.Blocks[exitBlk]
			for pi, p := range eb.Preds {
				if p == hdrID {
					eb.Preds[pi] = sinkID
				}
			}
			for _, pnid := range eb.Phis {
				pnd := &f.Nodes[pnid]
				if pnd.Dead || pnd.Op != OpPhi {
					continue
				}
				pd := &f.Phis[pnd.Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					if f.PhiInputs[pd.InStart+uint32(k)].Pred == hdrID {
						f.PhiInputs[pd.InStart+uint32(k)].Pred = sinkID
					}
				}
			}
			storeBlk = sinkID
			needSplitExit = false
		}

		// 1. Reuse vInit from dominating preheader store, or emit initial load in preheader.
		if vInit == NoVal {
			vInit = uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: OpLoad, Typ: c.key.typ, Sub: c.key.sub, Arg0: c.rawArg0, Arg1: NoVal,
					Arg2: NoVal, Imm32: c.rawImm32, Block: preID, PhysReg: RegNone, HomeSlot: NoSlot,
				})
			pre.Nodes = SlabAppendOne(f.Slab,

				pre.Nodes, vInit)
		}

		// 2. Create header Phi vPhi.
		vPhi := uint16(len(f.Nodes))
		phiIdx := uint16(len(f.Phis))
		inStart := uint32(len(f.PhiInputs))
		f.PhiInputs = SlabAppend(f.Slab,

			f.PhiInputs,
			PhiInput{Pred: preID, Val: vInit},
			PhiInput{Pred: backPred, Val: vPhi}, // backedge patched below
		)
		f.Phis = SlabAppendOne(f.Slab,

			f.Phis, PhiDesc{
				ValID: vPhi, Local: NoVal, Typ: c.key.typ, Block: hdrID, InStart: inStart, InCount: 2, InCap: 2,
			})
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{
				Op: OpPhi, Typ: c.key.typ, Block: hdrID, Arg0: phiIdx,
				Arg1: NoVal, Arg2: NoVal, PhysReg: RegNone, HomeSlot: NoSlot,
			})
		hdr.Phis = SlabAppendOne(f.Slab,

			hdr.Phis, vPhi)

		// 3. Walk hdr.Nodes: forward loads and elide stores.
		curVal := vPhi
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Sub != c.key.sub {
				continue
			}
			oBase, oOff, cok := canonMem(nd.Arg0, nd.Imm32)
			if !cok || oBase != c.key.base || oOff != c.key.off {
				continue
			}
			if nd.Op == OpLoad && nd.Typ == c.key.typ {
				nd.Dead = true
				if remap == nil {
					remap = SlabMakeNoZero[uint16](f.TmpSlab, len(f.Nodes)+16)
					for ri := range remap {
						remap[ri] = NoVal
					}
				}
				if int(nid) < len(remap) {
					remap[nid] = curVal
					remappedAny = true
				}
			} else if nd.Op == OpStore && f.Nodes[nd.Arg1].Typ == c.key.typ {
				nd.Dead = true
				val := nd.Arg1
				for remap != nil && int(val) < len(remap) && remap[val] != NoVal && remap[val] != val {
					val = remap[val]
				}
				curVal = val
			}
		}
		f.PhiInputs[inStart+1].Val = curVal

		// 4. Prepend final store to dedicated exit/sink block.
		stExit := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{
				Op: OpStore, Typ: MtNone, Sub: c.key.sub, Arg0: c.rawArg0, Arg1: curVal,
				Arg2: NoVal, Imm32: c.rawImm32, Block: storeBlk, PhysReg: RegNone, HomeSlot: NoSlot,
			})
		eb := &f.Blocks[storeBlk]
		eb.Nodes = SlabPrependOneU16(f.Slab, stExit, eb.Nodes)
		promoted++
	}

	if promoted == 0 {
		return false
	}
	if !remappedAny {
		return false
	}
	sub := func(v uint16) uint16 {
		for int(v) < len(remap) {
			nv := remap[v]
			if nv == NoVal {
				return v
			}
			v = nv
		}
		return v
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			b.TermCond = sub(b.TermCond)
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.RemapNodeArgs(nd, sub)
		}
	}
	for pi := range f.Phis {
		p := &f.Phis[pi]
		if f.Nodes[p.ValID].Dead {
			continue
		}
		for k := uint16(0); k < p.InCount; k++ {
			inp := &f.PhiInputs[p.InStart+uint32(k)]
			inp.Val = sub(inp.Val)
		}
	}
	return false
}

// reduceLoopMulIVs strength-reduces loop-body multiplies `iv * K` (where `iv` is
// an integer induction variable `phi(init, iv + step)` and `K` is loop-invariant)
// into additive recurrence Phis `acc = phi(init*K, acc + step*K)`. Exact under
// Wasm 32-bit and 64-bit modular arithmetic by ring distributivity.
func (f *zColdFunc) reduceLoopMulIVs(
	hdrID, preID uint16,
	hdrRPO, endRPO int,
	dominates func(a, b uint16) bool,
) {
	hdr := &f.Blocks[hdrID]
	pre := &f.Blocks[preID]
	if pre.Term != TermJump || len(hdr.Phis) == 0 || len(hdr.Phis) > 10 || len(f.Nodes) >= MaxNodes-32 {
		return
	}
	hasInnerLoop := false
	for ri := hdrRPO; ri <= endRPO; ri++ {
		if f.Blocks[f.RPO[ri]].LoopDepth > hdr.LoopDepth {
			hasInnerLoop = true
			break
		}
	}
	if hasInnerLoop && len(hdr.Phis) > 6 {
		return
	}
	type ivInfo struct {
		phiID    uint16
		typ      MachineType
		initVal  uint16
		backPred uint16
		nextID   uint16
		updBlk   uint16
		step     int64
	}
	mulMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mulMark)
	ivs := SlabCap[ivInfo](f.TmpSlab, 16)
	for _, p := range hdr.Phis {
		pnd := &f.Nodes[p]
		if pnd.Dead || (pnd.Typ != MtI32 && pnd.Typ != MtI64) {
			continue
		}
		pd := &f.Phis[pnd.Arg0]
		if pd.InCount != 2 {
			continue
		}
		ins := f.PhiInputs[pd.InStart : pd.InStart+2]
		var initVal, nextID, backPred uint16 = NoVal, NoVal, NoBlock
		if ins[0].Pred == preID && ins[1].Pred != preID {
			initVal, nextID, backPred = ins[0].Val, ins[1].Val, ins[1].Pred
		} else if ins[1].Pred == preID && ins[0].Pred != preID {
			initVal, nextID, backPred = ins[1].Val, ins[0].Val, ins[0].Pred
		} else {
			continue
		}
		if nextID == NoVal || int(nextID) >= len(f.Nodes) || !dominates(hdrID, backPred) {
			continue
		}
		nnd := &f.Nodes[nextID]
		if nnd.Dead || (nnd.Block != hdrID && nnd.Block != backPred) {
			continue
		}
		var step int64
		okStep := false
		if pnd.Typ == MtI32 {
			if nnd.Op == OpI32Add {
				if nnd.Arg0 == p && f.Nodes[nnd.Arg1].Op == OpConstI32 {
					step, okStep = int64(int32(f.Nodes[nnd.Arg1].Imm64)), true
				} else if nnd.Arg1 == p && f.Nodes[nnd.Arg0].Op == OpConstI32 {
					step, okStep = int64(int32(f.Nodes[nnd.Arg0].Imm64)), true
				}
			} else if nnd.Op == OpI32Sub && nnd.Arg0 == p && f.Nodes[nnd.Arg1].Op == OpConstI32 {
				step, okStep = -int64(int32(f.Nodes[nnd.Arg1].Imm64)), true
			}
		} else {
			if nnd.Op == OpI64Add {
				if nnd.Arg0 == p && f.Nodes[nnd.Arg1].Op == OpConstI64 {
					step, okStep = int64(f.Nodes[nnd.Arg1].Imm64), true
				} else if nnd.Arg1 == p && f.Nodes[nnd.Arg0].Op == OpConstI64 {
					step, okStep = int64(f.Nodes[nnd.Arg0].Imm64), true
				}
			} else if nnd.Op == OpI64Sub && nnd.Arg0 == p && f.Nodes[nnd.Arg1].Op == OpConstI64 {
				step, okStep = -int64(f.Nodes[nnd.Arg1].Imm64), true
			}
		}
		if !okStep || step == 0 {
			continue
		}
		ivs = SlabAppendOne(f.TmpSlab, ivs, ivInfo{
			phiID: p, typ: pnd.Typ, initVal: initVal, backPred: backPred,
			nextID: nextID, updBlk: nnd.Block, step: step,
		})
	}
	if len(ivs) == 0 {
		return
	}

	isInv := func(v uint16) bool {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return false
		}
		if f.Nodes[v].Op.IsConst() {
			return true
		}
		defBlk := f.Nodes[v].Block
		return defBlk != hdrID && dominates(defBlk, preID)
	}

	type mulCand struct {
		nid     uint16
		iv      ivInfo
		kVal    uint16
		useNext bool
	}
	maxCands := 3
	if hasInnerLoop {
		maxCands = 2
	} else if (!f.target().AddrModes.HasRegRegDisp && len(hdr.Phis) <= 8) || len(hdr.Phis) <= 5 {
		maxCands = 4
	}
	cands := SlabCap[mulCand](f.TmpSlab, 16)
	for ri := hdrRPO; ri <= endRPO && len(cands) < maxCands; ri++ {
		bid := f.RPO[ri]
		b := &f.Blocks[bid]
		if b.LoopDepth < hdr.LoopDepth || (hasInnerLoop && b.LoopDepth != hdr.LoopDepth) || !dominates(hdrID, bid) {
			continue
		}
		for _, nid := range b.Nodes {
			if len(cands) >= maxCands {
				break
			}
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpI32Mul && nd.Op != OpI64Mul) {
				continue
			}
			for _, iv := range ivs {
				if (nd.Op == OpI32Mul && iv.typ != MtI32) || (nd.Op == OpI64Mul && iv.typ != MtI64) {
					continue
				}
				var kVal uint16 = NoVal
				useNext := false
				if nd.Arg0 == iv.phiID && isInv(nd.Arg1) {
					kVal = nd.Arg1
				} else if nd.Arg1 == iv.phiID && isInv(nd.Arg0) {
					kVal = nd.Arg0
				} else if nd.Arg0 == iv.nextID && isInv(nd.Arg1) && dominates(iv.updBlk, bid) {
					kVal = nd.Arg1
					useNext = true
				} else if nd.Arg1 == iv.nextID && isInv(nd.Arg0) && dominates(iv.updBlk, bid) {
					kVal = nd.Arg0
					useNext = true
				}
				if kVal == NoVal {
					continue
				}
				if hasInnerLoop && !f.Nodes[kVal].Op.IsConst() {
					continue
				}
				// Skip power-of-2 constants (cheaper as shifts / scaled loads).
				if kNd := &f.Nodes[kVal]; kNd.Op.IsConst() {
					u := kNd.Imm64
					if iv.typ == MtI32 {
						u = uint64(uint32(u))
					}
					if u == 0 || (u&(u-1)) == 0 {
						continue
					}
				}
				cands = SlabAppendOne(f.TmpSlab, cands, mulCand{nid: nid, iv: iv, kVal: kVal, useNext: useNext})
				break
			}
		}
	}
	neonChecked := false
	if len(cands) > 0 {
		neonChecked = true
		if f.IsVectorizableLoop(hdrID) {
			return
		}
		type remapPair struct{ old, new uint16 }
		var remapBuf [4]remapPair
		remap := remapBuf[:0]
		for _, c := range cands {
			if len(f.Nodes) >= MaxNodes-10 {
				break
			}
			is64 := c.iv.typ == MtI64
			constOp := OpConstI32
			mulOp := OpI32Mul
			addOp := OpI32Add
			if is64 {
				constOp = OpConstI64
				mulOp = OpI64Mul
				addOp = OpI64Add
			}

			// 1. Compute initMul = iv.initVal * kVal in preheader.
			// Copy const metadata before appending to f.Nodes (which may reallocate).
			initIsConst := f.Nodes[c.iv.initVal].Op.IsConst()
			initImm := f.Nodes[c.iv.initVal].Imm64
			kIsConst := f.Nodes[c.kVal].Op.IsConst()
			kImm := f.Nodes[c.kVal].Imm64
			kVal := c.kVal
			if kIsConst && !dominates(f.Nodes[kVal].Block, preID) {
				kVal = uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: constOp, Typ: c.iv.typ, Imm64: kImm, Block: preID,
						PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
					})
				f.appendPureToPreheader(preID, kVal)
			}
			var initMul uint16
			if initIsConst && kIsConst {
				var prod uint64
				if is64 {
					prod = initImm * kImm
				} else {
					prod = uint64(uint32(initImm) * uint32(kImm))
				}
				initMul = uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: constOp, Typ: c.iv.typ, Imm64: prod, Block: preID,
						PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
					})
				f.appendPureToPreheader(preID, initMul)
			} else {
				initMul = uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: mulOp, Typ: c.iv.typ, Arg0: c.iv.initVal, Arg1: kVal, Block: preID,
						PhysReg: RegNone, HomeSlot: NoSlot,
					})
				f.appendPureToPreheader(preID, initMul)
			}

			// 2. Compute stepMul = iv.step * kVal in preheader.
			var stepMul uint16
			if c.iv.step == 1 {
				stepMul = kVal
			} else if kIsConst {
				var sprod uint64
				if is64 {
					sprod = uint64(c.iv.step) * kImm
				} else {
					sprod = uint64(uint32(int32(c.iv.step)) * uint32(kImm))
				}
				stepMul = uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: constOp, Typ: c.iv.typ, Imm64: sprod, Block: preID,
						PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
					})
				f.appendPureToPreheader(preID, stepMul)
			} else {
				stepC := uint16(len(f.Nodes))
				var scBits uint64
				if is64 {
					scBits = uint64(c.iv.step)
				} else {
					scBits = uint64(uint32(int32(c.iv.step)))
				}
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: constOp, Typ: c.iv.typ, Imm64: scBits, Block: preID,
						PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
					})
				f.appendPureToPreheader(preID, stepC)
				stepMul = uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: mulOp, Typ: c.iv.typ, Arg0: stepC, Arg1: kVal, Block: preID,
						PhysReg: RegNone, HomeSlot: NoSlot,
					})
				f.appendPureToPreheader(preID, stepMul)
			}

			// 3. Create header Phi mPhi and update mNext = mPhi + stepMul in iv.updBlk.
			mPhi := uint16(len(f.Nodes))
			mNext := mPhi + 1
			phiIdx := uint16(len(f.Phis))
			inStart := uint32(len(f.PhiInputs))
			f.PhiInputs = SlabAppend(f.Slab,

				f.PhiInputs,
				PhiInput{Pred: preID, Val: initMul},
				PhiInput{Pred: c.iv.backPred, Val: mNext},
			)
			f.Phis = SlabAppendOne(f.Slab,

				f.Phis, PhiDesc{
					ValID: mPhi, Local: NoVal, Typ: c.iv.typ, Block: hdrID, InStart: inStart, InCount: 2, InCap: 2,
				})
			f.Nodes = SlabAppend(f.Slab,

				f.Nodes,
				Node{
					Op: OpPhi, Typ: c.iv.typ, Block: hdrID, Arg0: phiIdx,
					Arg1: NoVal, Arg2: NoVal, PhysReg: RegNone, HomeSlot: NoSlot,
				},
				Node{
					Op: addOp, Typ: c.iv.typ, Block: c.iv.updBlk, Arg0: mPhi, Arg1: stepMul,
					Arg2: NoVal, PhysReg: RegNone, HomeSlot: NoSlot,
				},
			)
			hdr.Phis = SlabAppendOne(f.Slab,

				hdr.Phis, mPhi)
			// Insert mNext right after c.iv.nextID in iv.updBlk.
			ub := &f.Blocks[c.iv.updBlk]
			newUB := SlabCap[uint16](f.Slab, len(ub.Nodes)+1)
			inserted := false
			for _, id := range ub.Nodes {
				newUB = SlabAppendOne(f.Slab, newUB, id)
				if id == c.iv.nextID {
					newUB = SlabAppendOne(f.Slab, newUB, mNext)
					inserted = true
				}
			}
			if !inserted {
				newUB = SlabAppendOne(f.Slab, newUB, mNext)
			}
			ub.Nodes = newUB

			f.Nodes[c.nid].Dead = true
			rep := mPhi
			if c.useNext {
				rep = mNext
			}
			remap = append(remap, remapPair{old: c.nid, new: rep})
		}

		if len(remap) == 0 {
			return
		}
		sub := func(v uint16) uint16 {
			for _, p := range remap {
				if v == p.old {
					return p.new
				}
			}
			return v
		}
		for _, bid := range f.RPO[hdrRPO:] {
			if !dominates(hdrID, bid) {
				continue
			}
			b := &f.Blocks[bid]
			if b.TermCond != NoVal {
				b.TermCond = sub(b.TermCond)
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				f.RemapNodeArgs(nd, sub)
			}
		}
		for pi := range f.Phis {
			p := &f.Phis[pi]
			if f.Nodes[p.ValID].Dead || f.Nodes[p.ValID].Op != OpPhi {
				continue
			}
			for k := uint16(0); k < p.InCount; k++ {
				inp := &f.PhiInputs[p.InStart+uint32(k)]
				inp.Val = sub(inp.Val)
			}
		}
	}

	// Bit-exact modular linear addressing strength reduction:
	// Pattern 1: invBase + ((iv + invOff) << s2)          -> ptr_phi += (step << s2)
	// Pattern 2: invBase + ((invOff + (iv << s1)) << s2)  -> ptr_phi += (step << (s1+s2))
	// 100% bit-exact in modular 32/64-bit arithmetic (zero overflow assumption!).
	// On AMD64, hardware SIB handles scaled indexed addressing with fewer live GP registers.
	if f.target().Arch == ArchAMD64 || hasInnerLoop || len(hdr.Phis) >= 11 || len(f.Nodes) >= MaxNodes-24 {
		return
	}
	type addrCand struct {
		nid     uint16
		iv      ivInfo
		invBase uint16
		invOff  uint16
		s1      uint8
		s2      uint8
		stride  int64
	}
	maxAddrCands := 12 - len(hdr.Phis)
	if maxAddrCands > 3 {
		maxAddrCands = 3
	}
	// Build fast set of nodes used as OpLoad/OpStore addresses in the loop (for s2==0 invBase+iv SR).
	var memAddrUsed []bool
	mMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mMark)
	if len(hdr.Phis) <= 8 && f.OpFlags&FlagMem != 0 {
		for ri := hdrRPO; ri <= endRPO; ri++ {
			b := &f.Blocks[f.RPO[ri]]
			if b.LoopDepth < hdr.LoopDepth || !dominates(hdrID, f.RPO[ri]) {
				continue
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && (nd.Op == OpLoad || nd.Op == OpStore) && nd.Sub&MemFlagMask == 0 && nd.Arg0 != NoVal && int(nd.Arg0) < len(f.Nodes) {
					if memAddrUsed == nil {
						memAddrUsed = SlabMake[bool](f.TmpSlab, len(f.Nodes))
					}
					memAddrUsed[nd.Arg0] = true
				}
			}
		}
	}
	aCands := SlabCap[addrCand](f.TmpSlab, 16)
	for ri := hdrRPO; ri <= endRPO && len(aCands) < maxAddrCands; ri++ {
		bid := f.RPO[ri]
		b := &f.Blocks[bid]
		if b.LoopDepth < hdr.LoopDepth || !dominates(hdrID, bid) {
			continue
		}
		for _, nid := range b.Nodes {
			if len(aCands) >= maxAddrCands {
				break
			}
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpI32Add && nd.Op != OpI64Add) {
				continue
			}
			is64 := nd.Op == OpI64Add
			shlOp := OpI32Shl
			addOp := OpI32Add
			if is64 {
				shlOp = OpI64Shl
				addOp = OpI64Add
			}
			var invBase, scaledID uint16 = NoVal, NoVal
			if isInv(nd.Arg0) && !f.Nodes[nd.Arg0].Op.IsConst() && !isInv(nd.Arg1) {
				invBase, scaledID = nd.Arg0, nd.Arg1
			} else if isInv(nd.Arg1) && !f.Nodes[nd.Arg1].Op.IsConst() && !isInv(nd.Arg0) {
				invBase, scaledID = nd.Arg1, nd.Arg0
			} else {
				continue
			}
			var invOff uint16 = NoVal
			var s1, s2 uint8
			var ivID uint16 = NoVal
			scNd := &f.Nodes[scaledID]
			if !scNd.Dead && scNd.Op == shlOp && f.Nodes[scNd.Arg1].Op.IsConst() {
				sh2 := uint8(f.Nodes[scNd.Arg1].Imm64 & 31)
				if is64 {
					sh2 = uint8(f.Nodes[scNd.Arg1].Imm64 & 63)
				}
				if sh2 == 0 || sh2 > 8 {
					continue
				}
				s2 = sh2
				inNd := &f.Nodes[scNd.Arg0]
				if !inNd.Dead && inNd.Op == addOp {
					var varPart uint16 = NoVal
					if isInv(inNd.Arg0) && !isInv(inNd.Arg1) {
						invOff, varPart = inNd.Arg0, inNd.Arg1
					} else if isInv(inNd.Arg1) && !isInv(inNd.Arg0) {
						invOff, varPart = inNd.Arg1, inNd.Arg0
					} else {
						continue
					}
					ivID = varPart
					vpNd := &f.Nodes[varPart]
					if !vpNd.Dead && vpNd.Op == shlOp && f.Nodes[vpNd.Arg1].Op.IsConst() {
						sh := uint8(f.Nodes[vpNd.Arg1].Imm64 & 31)
						if is64 {
							sh = uint8(f.Nodes[vpNd.Arg1].Imm64 & 63)
						}
						if sh > 0 && sh+s2 <= 11 {
							s1 = sh
							ivID = vpNd.Arg0
						}
					}
				} else {
					// Direct invBase + (iv << s2) (no inner invOff).
					ivID = scNd.Arg0
				}
			} else if memAddrUsed != nil && int(nid) < len(memAddrUsed) && memAddrUsed[nid] {
				// Direct invBase + iv feeding a memory load/store (e.g. byte/struct scan).
				ivID = scaledID
			} else {
				continue
			}
			for _, iv := range ivs {
				if iv.phiID != ivID || (is64 != (iv.typ == MtI64)) {
					continue
				}
				stride := iv.step << (s1 + s2)
				absStride := stride
				if absStride < 0 {
					absStride = -absStride
				}
				if absStride == 0 || absStride > 4095 {
					continue
				}
				aCands = SlabAppendOne(f.TmpSlab, aCands, addrCand{
					nid: nid, iv: iv, invBase: invBase, invOff: invOff,
					s1: s1, s2: s2, stride: stride,
				})
				break
			}
		}
	}
	if len(aCands) == 0 {
		return
	}
	if !neonChecked {
		if f.IsVectorizableLoop(hdrID) {
			return
		}
	}
	ensurePreConst := func(v uint16) uint16 {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return v
		}
		vn := &f.Nodes[v]
		if !vn.Op.IsConst() || dominates(vn.Block, preID) {
			return v
		}
		cid := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab,
			f.Nodes, Node{
				Op: vn.Op, Typ: vn.Typ, Imm64: vn.Imm64, Block: preID,
				PhysReg: RegNone, HomeSlot: NoSlot, Remat: vn.Remat,
			})
		f.appendPureToPreheader(preID, cid)
		return cid
	}
	type aRemapPair struct{ old, new uint16 }
	var aRemapBuf [4]aRemapPair
	aRemap := aRemapBuf[:0]
	for _, c := range aCands {
		if len(f.Nodes) >= MaxNodes-12 {
			break
		}
		is64 := c.iv.typ == MtI64
		constOp, addOp, shlOp := OpConstI32, OpI32Add, OpI32Shl
		if is64 {
			constOp, addOp, shlOp = OpConstI64, OpI64Add, OpI64Shl
		}
		invBase := ensurePreConst(c.invBase)
		invOff := ensurePreConst(c.invOff)
		var initAddr uint16
		if invOff == NoVal {
			curInit := c.iv.initVal
			if f.Nodes[curInit].Op.IsConst() && f.Nodes[curInit].Imm64 == 0 {
				initAddr = invBase
			} else {
				term := curInit
				if c.s2 > 0 {
					cS2 := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{Op: constOp, Typ: c.iv.typ, Imm64: uint64(c.s2), Block: preID, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true})
					pre.Nodes = SlabAppendOne(f.Slab,

						pre.Nodes, cS2)
					scaledInit := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{Op: shlOp, Typ: c.iv.typ, Arg0: curInit, Arg1: cS2, Arg2: NoVal, Block: preID, PhysReg: RegNone, HomeSlot: NoSlot})
					pre.Nodes = SlabAppendOne(f.Slab,

						pre.Nodes, scaledInit)
					term = scaledInit
				}
				initAddr = uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{Op: addOp, Typ: c.iv.typ, Arg0: invBase, Arg1: term, Arg2: NoVal, Block: preID, PhysReg: RegNone, HomeSlot: NoSlot})
				pre.Nodes = SlabAppendOne(f.Slab,

					pre.Nodes, initAddr)
			}
		} else {
			curInit := c.iv.initVal
			if f.Nodes[curInit].Op.IsConst() && f.Nodes[curInit].Imm64 == 0 {
				curInit = invOff
			} else {
				if c.s1 > 0 {
					cS1 := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{Op: constOp, Typ: c.iv.typ, Imm64: uint64(c.s1), Block: preID, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true})
					pre.Nodes = SlabAppendOne(f.Slab,

						pre.Nodes, cS1)
					shID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{Op: shlOp, Typ: c.iv.typ, Arg0: curInit, Arg1: cS1, Arg2: NoVal, Block: preID, PhysReg: RegNone, HomeSlot: NoSlot})
					pre.Nodes = SlabAppendOne(f.Slab,

						pre.Nodes, shID)
					curInit = shID
				}
				sumID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{Op: addOp, Typ: c.iv.typ, Arg0: invOff, Arg1: curInit, Arg2: NoVal, Block: preID, PhysReg: RegNone, HomeSlot: NoSlot})
				pre.Nodes = SlabAppendOne(f.Slab,

					pre.Nodes, sumID)
				curInit = sumID
			}
			cS2 := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{Op: constOp, Typ: c.iv.typ, Imm64: uint64(c.s2), Block: preID, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true})
			pre.Nodes = SlabAppendOne(f.Slab,

				pre.Nodes, cS2)
			scaledInit := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{Op: shlOp, Typ: c.iv.typ, Arg0: curInit, Arg1: cS2, Arg2: NoVal, Block: preID, PhysReg: RegNone, HomeSlot: NoSlot})
			pre.Nodes = SlabAppendOne(f.Slab,

				pre.Nodes, scaledInit)
			initAddr = uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{Op: addOp, Typ: c.iv.typ, Arg0: invBase, Arg1: scaledInit, Arg2: NoVal, Block: preID, PhysReg: RegNone, HomeSlot: NoSlot})
			pre.Nodes = SlabAppendOne(f.Slab,

				pre.Nodes, initAddr)
		}

		var strideBits uint64
		if is64 {
			strideBits = uint64(c.stride)
		} else {
			strideBits = uint64(uint32(int32(c.stride)))
		}
		cStride := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{Op: constOp, Typ: c.iv.typ, Imm64: strideBits, Block: preID, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true})
		pre.Nodes = SlabAppendOne(f.Slab,

			pre.Nodes, cStride)

		aPhi := uint16(len(f.Nodes))
		aNext := aPhi + 1
		phiIdx := uint16(len(f.Phis))
		inStart := uint32(len(f.PhiInputs))
		f.PhiInputs = SlabAppend(f.Slab,

			f.PhiInputs,
			PhiInput{Pred: preID, Val: initAddr},
			PhiInput{Pred: c.iv.backPred, Val: aNext},
		)
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{
				Op: OpPhi, Typ: c.iv.typ, Arg0: phiIdx, Arg1: NoVal, Arg2: NoVal,
				Block: hdrID, PhysReg: RegNone, HomeSlot: NoSlot,
			})
		f.Phis = SlabAppendOne(f.Slab,

			f.Phis, PhiDesc{
				ValID:   aPhi,
				Local:   0xFFFF,
				Typ:     c.iv.typ,
				Block:   hdrID,
				InStart: inStart,
				InCount: 2,
				InCap:   2,
			})
		hdr.Phis = SlabAppendOne(f.Slab,

			hdr.Phis, aPhi)

		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{
				Op: addOp, Typ: c.iv.typ, Arg0: aPhi, Arg1: cStride, Arg2: NoVal,
				Block: c.iv.updBlk, PhysReg: RegNone, HomeSlot: NoSlot,
			})
		ub := &f.Blocks[c.iv.updBlk]
		insPos := len(ub.Nodes)
		for i, id := range ub.Nodes {
			if id == c.iv.nextID {
				insPos = i + 1
				break
			}
		}
		newUB := SlabCap[uint16](f.Slab, len(ub.Nodes)+1)
		newUB = append(newUB, ub.Nodes[:insPos]...)
		newUB = append(newUB, aNext)
		newUB = append(newUB, ub.Nodes[insPos:]...)
		ub.Nodes = newUB

		f.Nodes[c.nid].Dead = true
		aRemap = append(aRemap, aRemapPair{old: c.nid, new: aPhi})
	}
	if len(aRemap) == 0 {
		return
	}
	subA := func(v uint16) uint16 {
		for _, p := range aRemap {
			if v == p.old {
				return p.new
			}
		}
		return v
	}
	for _, bid := range f.RPO[hdrRPO:] {
		if !dominates(hdrID, bid) {
			continue
		}
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			b.TermCond = subA(b.TermCond)
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.RemapNodeArgs(nd, subA)
		}
	}
	for pi := range f.Phis {
		p := &f.Phis[pi]
		if f.Nodes[p.ValID].Dead || f.Nodes[p.ValID].Op != OpPhi {
			continue
		}
		for k := uint16(0); k < p.InCount; k++ {
			inp := &f.PhiInputs[p.InStart+uint32(k)]
			inp.Val = subA(inp.Val)
		}
	}
}

// promoteLoopInvHostBases hoists OpHostBase(invBase) into preID for
// loop-invariant i32 base pointers used by non-zero-offset loads/stores inside
// a call-free guard-mode loop on targets without [base + idx + disp] addressing
// (ARM64/RISC-V). Eliminates per-iteration `ADD X16, linMemReg, W_base, UXTW`
// with zero wraparound assumptions (exact 33-bit Wasm effective address).
func (f *zColdFunc) promoteLoopInvHostBases(
	hdrID, preID uint16,
	natBlks []uint16,
	dominates func(a, b uint16) bool,
) {
	if len(natBlks) == 0 || len(natBlks) > 16 || len(f.Nodes) >= MaxNodes-32 {
		return
	}
	// Bail if the loop contains OpMemGrow (could relocate on non-guard, though
	// guardMode reserves fixed base; stay extra conservative).
	for _, bid := range natBlks {
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && nd.Op == OpMemGrow {
				return
			}
		}
	}
	type baseCand struct {
		baseV   uint16
		nzUses  int
		allUses int
	}
	var cands [12]baseCand
	nCands := 0
	for _, bid := range natBlks {
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Sub&MemFlagMask != 0 {
				continue
			}
			baseV := nd.Arg0
			if baseV == NoVal || int(baseV) >= len(f.Nodes) {
				continue
			}
			bn := &f.Nodes[baseV]
			if bn.Dead || bn.Typ != MtI32 || bn.Op.IsConst() || bn.Block == hdrID || !dominates(bn.Block, preID) {
				continue
			}
			if !f.target().OffEncodable(nd.Sub, nd.Imm32) {
				continue
			}
			found := -1
			for i := 0; i < nCands; i++ {
				if cands[i].baseV == baseV {
					found = i
					break
				}
			}
			if found < 0 {
				if nCands >= len(cands) {
					continue
				}
				found = nCands
				cands[found] = baseCand{baseV: baseV}
				nCands++
			}
			cands[found].allUses++
			if nd.Imm32 > 0 {
				cands[found].nzUses++
			}
		}
	}
	if nCands == 0 {
		return
	}
	// Sort candidates by total uses descending (small array <= 12).
	for i := 1; i < nCands; i++ {
		c := cands[i]
		k := i - 1
		for k >= 0 && cands[k].allUses < c.allUses {
			cands[k+1] = cands[k]
			k--
		}
		cands[k+1] = c
	}
	promoted := 0
	for i := 0; i < nCands && promoted < 4 && len(f.Nodes) < MaxNodes-8; i++ {
		c := cands[i]
		if c.nzUses == 0 {
			continue
		}
		hbID := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{
				Op:       OpHostBase,
				Typ:      MtI64,
				Arg0:     c.baseV,
				Arg1:     NoVal,
				Arg2:     NoVal,
				Block:    preID,
				PhysReg:  RegNone,
				HomeSlot: NoSlot,
			})
		f.appendPureToPreheader(preID, hbID)
		for _, bid := range natBlks {
			for _, nid := range f.Blocks[bid].Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Sub&MemFlagMask != 0 || nd.Arg0 != c.baseV {
					continue
				}
				if f.target().OffEncodable(nd.Sub, nd.Imm32) {
					nd.Arg0 = hbID
					nd.Sub |= MemHostBaseFlag
				}
			}
		}
		promoted++
	}
}

// promoteLoopHostPtrIVs promotes ascending i32 pointer induction variables
// p = phi(pInit, p + stride) into 64-bit host pointers X_p = X26 + UXTW(p)
// when unconditional header memory accesses prove p + stride cannot wrap
// 32-bit unsigned. Eliminates per-iteration ADD X16, X26, W_p, UXTW!
func (f *zColdFunc) promoteLoopHostPtrIVs(
	hdrID, preID uint16,
	hdrRPO, endRPO int,
	memBelow4GiB bool,
	dominates func(a, b uint16) bool,
) {
	if f.target().AddrModes.HasRegRegDisp {
		return
	}
	hdr := &f.Blocks[hdrID]
	if len(hdr.Phis) == 0 || len(f.Nodes) >= MaxNodes-32 {
		return
	}
	neonChecked := false
	tmpMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(tmpMark)
	var inLoop []bool
	ensureInLoop := func() {
		if inLoop != nil {
			return
		}
		inLoop = SlabMake[bool](f.TmpSlab, len(f.Blocks))
		for ri := hdrRPO; ri <= endRPO; ri++ {
			bid := f.RPO[ri]
			if f.Blocks[bid].LoopDepth >= hdr.LoopDepth && dominates(hdrID, bid) {
				inLoop[bid] = true
			}
		}
	}

	var xLimitCache map[uint16]uint16
	promoted := 0
	for _, p := range hdr.Phis {
		if promoted >= 4 || len(f.Nodes) >= MaxNodes-32 {
			break
		}
		pnd := &f.Nodes[p]
		if pnd.Dead || pnd.Typ != MtI32 {
			continue
		}
		pd := &f.Phis[pnd.Arg0]
		if pd.InCount != 2 {
			continue
		}
		ins := f.PhiInputs[pd.InStart : pd.InStart+2]
		var preInIdx int = -1
		var pInit, pNext uint16 = NoVal, NoVal
		if ins[0].Pred == preID {
			preInIdx = 0
			pInit, pNext = ins[0].Val, ins[1].Val
		} else if ins[1].Pred == preID {
			preInIdx = 1
			pInit, pNext = ins[1].Val, ins[0].Val
		} else {
			continue
		}
		if pInit == NoVal || pNext == NoVal || pNext == p {
			continue
		}
		nextNd := &f.Nodes[pNext]
		if nextNd.Dead || nextNd.Op != OpI32Add || nextNd.Arg0 == NoVal || nextNd.Arg1 == NoVal {
			continue
		}
		var strideArg uint16
		if nextNd.Arg0 == p {
			strideArg = nextNd.Arg1
		} else if nextNd.Arg1 == p {
			strideArg = nextNd.Arg0
		} else {
			continue
		}
		strideNd := &f.Nodes[strideArg]
		if strideNd.Op != OpConstI32 {
			continue
		}
		stride := int32(strideNd.Imm64)
		if stride <= 0 || stride > 4095 {
			continue
		}
		ensureInLoop()
		backPred := ins[1-preInIdx].Pred
		if !inLoop[backPred] || !inLoop[nextNd.Block] {
			continue
		}

		// Quick header/body pre-check before full-function use scan: require an
		// unconditional load/store on p in hdr (or single-pred bodyBlk dominating
		// backPred for while-loops) that satisfies non-wraparound.
		hasHdrMemUse := false
		var maxHdrEnd uint64
		validBlk := uint16(NoBlock)
		validIdx := -1
		var validEnd uint64
		scanUncondBlk := func(blkID uint16, blk *Block) {
			for idx, nid := range blk.Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && (nd.Op == OpLoad || nd.Op == OpStore) &&
					nd.Arg0 == p && (nd.Op == OpLoad || nd.Arg1 != p) &&
					nd.Sub&MemFlagMask == 0 && f.target().OffEncodable(nd.Sub, nd.Imm32) {
					hasHdrMemUse = true
					endOff := uint64(nd.Imm32) + uint64(MemSizeBytes(nd.Sub))
					if endOff > maxHdrEnd {
						maxHdrEnd = endOff
					}
					if validIdx < 0 && (memBelow4GiB || endOff > uint64(stride)) {
						validBlk = blkID
						validIdx = idx
						validEnd = endOff
					}
				}
			}
		}
		scanUncondBlk(hdrID, hdr)
		if validIdx < 0 && hdr.Term == TermBranch {
			var bodyBlk uint16 = NoBlock
			if hdr.Succ0 != NoBlock && inLoop[hdr.Succ0] && hdr.Succ0 != hdrID &&
				len(f.Blocks[hdr.Succ0].Preds) == 1 && f.Blocks[hdr.Succ0].Preds[0] == hdrID &&
				dominates(hdr.Succ0, backPred) {
				bodyBlk = hdr.Succ0
			} else if hdr.Succ1 != NoBlock && inLoop[hdr.Succ1] && hdr.Succ1 != hdrID &&
				len(f.Blocks[hdr.Succ1].Preds) == 1 && f.Blocks[hdr.Succ1].Preds[0] == hdrID &&
				dominates(hdr.Succ1, backPred) {
				bodyBlk = hdr.Succ1
			}
			if bodyBlk != NoBlock {
				scanUncondBlk(bodyBlk, &f.Blocks[bodyBlk])
			}
		}
		if !hasHdrMemUse || validIdx < 0 || (!memBelow4GiB && maxHdrEnd <= uint64(stride)) {
			continue
		}
		isAfterValidMem := func(bid uint16, idx int) bool {
			if bid == validBlk {
				return idx > validIdx
			}
			return dominates(validBlk, bid)
		}
		if !neonChecked {
			neonChecked = true
			if f.IsVectorizableLoop(hdrID) {
				return
			}
		}

		// Verify EVERY use of p and pNext across blocks dominated by hdrID.
		valid := true
		var memUses []uint16
		type cmpUse struct {
			nid      uint16
			other    uint16
			otherRHS bool
		}
		var cmpUses []cmpUse
		type addOffUse struct {
			nid uint16
			off uint32
		}
		var addUses []addOffUse

		checkSuccPhis := func(succ uint16) bool {
			if succ == NoBlock {
				return true
			}
			sb := &f.Blocks[succ]
			for _, pnid := range sb.Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				opd := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < opd.InCount; k++ {
					inp := f.PhiInputs[opd.InStart+uint32(k)]
					if inp.Val == p || inp.Val == pNext {
						if pnid == p && inp.Val == pNext && inLoop[inp.Pred] {
							continue
						}
						return false
					}
				}
			}
			return true
		}

		for _, bid := range f.RPO[hdrRPO:] {
			if !dominates(hdrID, bid) {
				continue
			}
			b := &f.Blocks[bid]
			if b.TermCond == p || b.TermCond == pNext {
				valid = false
				break
			}
			switch b.Term {
			case TermJump:
				if !checkSuccPhis(b.Succ0) {
					valid = false
				}
			case TermBranch:
				if !checkSuccPhis(b.Succ0) || !checkSuccPhis(b.Succ1) {
					valid = false
				}
			case TermBrTable:
				if !checkSuccPhis(b.Succ0) {
					valid = false
				} else {
					prevT := b.Succ0
					for k := uint32(0); k < b.TableCount; k++ {
						t := f.TableTargets[b.TableStart+k]
						if t == prevT || t == b.Succ0 {
							continue
						}
						prevT = t
						if !checkSuccPhis(t) {
							valid = false
							break
						}
					}
				}
			}
			if !valid {
				break
			}
			for nodeIdx, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nid == pNext {
					continue
				}
				usesP := false
				usesPNext := false
				switch nd.Op {
				case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpReturn:
					for k := uint16(0); k < nd.Arg1; k++ {
						av := f.ExtraArgs[nd.Arg0+k]
						if av == p {
							usesP = true
						} else if av == pNext {
							usesPNext = true
						}
					}
				case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
					if nd.Arg0 == p || nd.Arg1 == p || nd.Arg2 == p {
						usesP = true
					}
					if nd.Arg0 == pNext || nd.Arg1 == pNext || nd.Arg2 == pNext {
						usesPNext = true
					}
				case OpParam, OpConstI32, OpConstI64, OpConstF32, OpConstF64, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop:
				default:
					if nd.Arg0 == p {
						usesP = true
					} else if nd.Arg0 == pNext {
						usesPNext = true
					}
					if nd.Arg1 != NoVal && nd.Op != OpLoad && nd.Op != OpGlobalSet && nd.Op != OpSpillGap && nd.Op != OpCopy && nd.Op != OpHostBase {
						if nd.Arg1 == p {
							usesP = true
						} else if nd.Arg1 == pNext {
							usesPNext = true
						}
					}
				}
				if !usesP && !usesPNext {
					continue
				}
				if !inLoop[bid] {
					valid = false
					break
				}
				if (usesP != usesPNext) && (nd.Op == OpLoad || nd.Op == OpStore) &&
					((usesP && nd.Arg0 == p && (nd.Op == OpLoad || nd.Arg1 != p)) ||
						(usesPNext && nd.Arg0 == pNext && (nd.Op == OpLoad || nd.Arg1 != pNext) && isAfterValidMem(bid, nodeIdx))) &&
					nd.Sub&MemFlagMask == 0 && f.target().OffEncodable(nd.Sub, nd.Imm32) {
					memUses = append(memUses, nid)
					if usesP && bid == hdrID {
						hasHdrMemUse = true
						endOff := uint64(nd.Imm32) + uint64(MemSizeBytes(nd.Sub))
						if endOff > maxHdrEnd {
							maxHdrEnd = endOff
						}
					}
					continue
				}
				if usesP && !usesPNext && nd.Op == OpI32Add && len(addUses) < 4 {
					var cOff uint32
					okAdd := false
					if nd.Arg0 == p && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
						cOff = uint32(f.Nodes[nd.Arg1].Imm64)
						okAdd = true
					} else if nd.Arg1 == p && nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Op == OpConstI32 {
						cOff = uint32(f.Nodes[nd.Arg0].Imm64)
						okAdd = true
					}
					if okAdd && cOff > 0 && ((memBelow4GiB && uint64(cOff) <= uint64(stride)) || uint64(cOff) < validEnd) {
						addUses = append(addUses, addOffUse{nid: nid, off: cOff})
						continue
					}
				}
				if nd.Op == OpI32LtU || nd.Op == OpI32LeU || nd.Op == OpI32GtU || nd.Op == OpI32GeU || nd.Op == OpI32Eq || nd.Op == OpI32Ne {
					if usesP && usesPNext {
						valid = false
						break
					}
					if usesPNext && !isAfterValidMem(bid, nodeIdx) {
						valid = false
						break
					}
					var other uint16
					var otherRHS bool
					if nd.Arg0 == p || nd.Arg0 == pNext {
						other, otherRHS = nd.Arg1, true
					} else {
						other, otherRHS = nd.Arg0, false
					}
					if other != NoVal && other != p && other != pNext &&
						f.Nodes[other].Block != hdrID && dominates(f.Nodes[other].Block, preID) {
						cmpUses = append(cmpUses, cmpUse{nid: nid, other: other, otherRHS: otherRHS})
						continue
					}
				}
				valid = false
				break
			}
			if !valid {
				break
			}
		}
		if !valid || !hasHdrMemUse || (!memBelow4GiB && maxHdrEnd <= uint64(stride)) {
			continue
		}
		// If p feeds OpI32Add(p, const C) struct-field offset nodes, verify every use of
		// each add node is a safe in-loop load/store whose folded offset is ARM64-encodable.
		type foldedAddMem struct {
			memNID uint16
			addOff uint32
		}
		var foldedMems []foldedAddMem
		if len(addUses) > 0 {
			for _, au := range addUses {
				aid := au.nid
				for _, bid := range f.RPO[hdrRPO:] {
					if !dominates(hdrID, bid) {
						continue
					}
					b := &f.Blocks[bid]
					if b.TermCond == aid {
						valid = false
						break
					}
					checkAddSuccPhis := func(succ uint16) bool {
						if succ == NoBlock {
							return true
						}
						for _, pnid := range f.Blocks[succ].Phis {
							if f.Nodes[pnid].Dead {
								continue
							}
							opd := &f.Phis[f.Nodes[pnid].Arg0]
							for k := uint16(0); k < opd.InCount; k++ {
								if f.PhiInputs[opd.InStart+uint32(k)].Val == aid {
									return false
								}
							}
						}
						return true
					}
					switch b.Term {
					case TermJump:
						if !checkAddSuccPhis(b.Succ0) {
							valid = false
						}
					case TermBranch:
						if !checkAddSuccPhis(b.Succ0) || !checkAddSuccPhis(b.Succ1) {
							valid = false
						}
					case TermBrTable:
						if !checkAddSuccPhis(b.Succ0) {
							valid = false
						} else {
							prevT := b.Succ0
							for k := uint32(0); k < b.TableCount; k++ {
								t := f.TableTargets[b.TableStart+k]
								if t == prevT || t == b.Succ0 {
									continue
								}
								prevT = t
								if !checkAddSuccPhis(t) {
									valid = false
									break
								}
							}
						}
					}
					if !valid {
						break
					}
					for nodeIdx, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead || nid == aid {
							continue
						}
						usesA := false
						switch nd.Op {
						case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpReturn:
							for k := uint16(0); k < nd.Arg1; k++ {
								if f.ExtraArgs[nd.Arg0+k] == aid {
									usesA = true
									break
								}
							}
							if nd.Op == OpCallIndirect && nd.Arg2 == aid {
								usesA = true
							}
						case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
							usesA = nd.Arg0 == aid || nd.Arg1 == aid || nd.Arg2 == aid
						case OpParam, OpConstI32, OpConstI64, OpConstF32, OpConstF64, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop:
						default:
							if nd.Arg0 == aid {
								usesA = true
							}
							if nd.Arg1 != NoVal && nd.Op != OpLoad && nd.Op != OpGlobalSet && nd.Op != OpSpillGap && nd.Op != OpCopy && nd.Op != OpHostBase && nd.Arg1 == aid {
								usesA = true
							}
						}
						if !usesA {
							continue
						}
						if !inLoop[bid] {
							valid = false
							break
						}
						if (nd.Op == OpLoad || nd.Op == OpStore) && nd.Arg0 == aid && (nd.Op == OpLoad || nd.Arg1 != aid) &&
							isAfterValidMem(bid, nodeIdx) &&
							nd.Sub&MemFlagMask == 0 && uint64(nd.Imm32)+uint64(au.off) <= 0xFFFFFFFF &&
							f.target().OffEncodable(nd.Sub, nd.Imm32+au.off) {
							foldedMems = append(foldedMems, foldedAddMem{memNID: nid, addOff: au.off})
							continue
						}
						valid = false
						break
					}
					if !valid {
						break
					}
				}
				if !valid {
					break
				}
			}
			if !valid {
				continue
			}
		}
		if len(f.Nodes)+4+len(cmpUses) >= MaxNodes {
			continue
		}

		// Promote p to 64-bit host pointer X_p = X26 + UXTW(p).
		xInitID := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{
				Op: OpHostBase, Typ: MtI64, Sub: 1, Arg0: pInit, Arg1: NoVal,
				Block: preID, PhysReg: RegNone, HomeSlot: NoSlot,
			})
		f.appendPureToPreheader(preID, xInitID)

		f.Nodes[p].Typ = MtI64
		f.Phis[f.Nodes[p].Arg0].Typ = MtI64
		f.PhiInputs[pd.InStart+uint32(preInIdx)].Val = xInitID

		cStrideID := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{
				Op: OpConstI64, Typ: MtI64, Imm64: uint64(stride), Remat: true,
				Block: nextNd.Block, PhysReg: RegNone, HomeSlot: NoSlot,
			})
		f.Blocks[nextNd.Block].Nodes = SlabAppendOne(f.Slab,

			f.Blocks[nextNd.Block].Nodes, cStrideID)
		f.Nodes[pNext].Op = OpI64Add
		f.Nodes[pNext].Typ = MtI64
		f.Nodes[pNext].Arg0 = p
		f.Nodes[pNext].Arg1 = cStrideID

		for _, mid := range memUses {
			f.Nodes[mid].Sub |= MemHostBaseFlag
		}
		for _, fm := range foldedMems {
			f.Nodes[fm.memNID].Arg0 = p
			f.Nodes[fm.memNID].Imm32 += fm.addOff
			f.Nodes[fm.memNID].Sub |= MemHostBaseFlag
		}
		for _, au := range addUses {
			f.Nodes[au.nid].Dead = true
		}
		for _, cu := range cmpUses {
			if xLimitCache == nil {
				xLimitCache = make(map[uint16]uint16, 4)
			}
			xOther, ok := xLimitCache[cu.other]
			if !ok {
				xOther = uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: OpHostBase, Typ: MtI64, Sub: 1, Arg0: cu.other, Arg1: NoVal,
						Block: preID, PhysReg: RegNone, HomeSlot: NoSlot,
					})
				f.appendPureToPreheader(preID, xOther)
				xLimitCache[cu.other] = xOther
			}
			cn := &f.Nodes[cu.nid]
			switch cn.Op {
			case OpI32LtU:
				cn.Op = OpI64LtU
			case OpI32LeU:
				cn.Op = OpI64LeU
			case OpI32GtU:
				cn.Op = OpI64GtU
			case OpI32GeU:
				cn.Op = OpI64GeU
			case OpI32Eq:
				cn.Op = OpI64Eq
			case OpI32Ne:
				cn.Op = OpI64Ne
			}
			if cu.otherRHS {
				cn.Arg1 = xOther
			} else {
				cn.Arg0 = xOther
			}
		}
		promoted++
	}
}

// appendPureToPreheader inserts a pure hoisted node into preID, placing it
// right before preID.TermCond when preID ends in a TermBranch so condition
// flag fusion on the guard branch is preserved.
func (f *Func) appendPureToPreheader(preID, nid uint16) {
	pb := &f.Blocks[preID]
	if pb.Term == TermBranch && pb.TermCond != NoVal && len(pb.Nodes) > 0 && pb.Nodes[len(pb.Nodes)-1] == pb.TermCond {
		nd := &f.Nodes[nid]
		if nd.Arg0 != pb.TermCond && nd.Arg1 != pb.TermCond && nd.Arg2 != pb.TermCond {
			last := pb.Nodes[len(pb.Nodes)-1]
			pb.Nodes[len(pb.Nodes)-1] = nid
			pb.Nodes = SlabAppendOne(f.Slab, pb.Nodes, last)
			return
		}
	}
	pb.Nodes = SlabAppendOne(f.Slab, pb.Nodes, nid)
}

// splitCallFreeLoopExits inserts an OpCopy at the unique exit block of any
// call-free loop (in a function that has calls elsewhere) for loop-defined
// values that are used outside the loop. This breaks their live ranges at the
// loop exit so they stay in caller-saved registers inside the hot loop instead
// of being forced into the small callee-saved pool or spilled!

func (f *zColdFunc) reassociateLoopAdds() bool {
	if !f.HasAnyLoop || len(f.Nodes) == 0 {
		return false
	}
	rMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(rMark)
	nBlks := len(f.Blocks)
	rpoIdx := SlabMakeNoZero[int](f.TmpSlab, nBlks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for ri, bid := range f.RPO {
		rpoIdx[bid] = ri
	}
	preOfBlk := SlabMakeNoZero[uint16](f.TmpSlab, nBlks)
	preDepth := SlabMake[uint8](f.TmpSlab, nBlks)
	for i := range preOfBlk {
		preOfBlk[i] = NoBlock
	}
	natQ := SlabCap[uint16](f.TmpSlab, nBlks)
	inNat := SlabMake[uint32](f.TmpSlab, nBlks)
	var natEpoch uint32
	for _, hdrID := range f.RPO {
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || hdr.LoopDepth == 0 || len(hdr.Preds) != 2 {
			continue
		}
		p0, p1 := hdr.Preds[0], hdr.Preds[1]
		r0, r1 := rpoIdx[p0], rpoIdx[p1]
		hr := rpoIdx[hdrID]
		var preID, backID uint16 = NoBlock, NoBlock
		if r0 >= 0 && r0 < hr && r1 >= hr {
			preID, backID = p0, p1
		} else if r1 >= 0 && r1 < hr && r0 >= hr {
			preID, backID = p1, p0
		}
		if preID == NoBlock || f.Blocks[preID].Term != TermJump {
			continue
		}
		natEpoch++
		inNat[hdrID] = natEpoch
		preOfBlk[hdrID] = preID
		preDepth[hdrID] = hdr.LoopDepth
		if backID != hdrID {
			inNat[backID] = natEpoch
			preOfBlk[backID] = preID
			preDepth[backID] = hdr.LoopDepth
			natQ = append(natQ[:0], backID)
			for q := 0; q < len(natQ); q++ {
				cur := natQ[q]
				for _, pr := range f.Blocks[cur].Preds {
					if int(pr) < nBlks && rpoIdx[pr] >= 0 && inNat[pr] != natEpoch {
						inNat[pr] = natEpoch
						preOfBlk[pr] = preID
						preDepth[pr] = hdr.LoopDepth
						natQ = append(natQ, pr)
					}
				}
			}
		}
	}
	type invAddKey struct {
		pre uint16
		a   uint16
		b   uint16
	}
	type invConstKey struct {
		pre uint16
		a   uint16
		c   uint32
	}
	var hoistedInvAdd map[invAddKey]uint16
	var hoistedInvConst map[invConstKey]uint16
	hoistInvPlusConst := func(preID, inv uint16, c uint32) uint16 {
		key := invConstKey{pre: preID, a: inv, c: c}
		if sumID, ok := hoistedInvConst[key]; ok {
			return sumID
		}
		cID := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{
				Op: OpConstI32, Typ: MtI32, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
				Imm64: uint64(c), Block: preID, PhysReg: RegNone, HomeSlot: NoSlot,
			})
		f.Blocks[preID].Nodes = SlabAppendOne(f.Slab,

			f.Blocks[preID].Nodes, cID)
		sumID := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{
				Op: OpI32Add, Typ: MtI32, Arg0: inv, Arg1: cID, Arg2: NoVal, Block: preID,
				PhysReg: RegNone, HomeSlot: NoSlot,
			})
		f.Blocks[preID].Nodes = SlabAppendOne(f.Slab,

			f.Blocks[preID].Nodes, sumID)
		if hoistedInvConst == nil {
			hoistedInvConst = make(map[invConstKey]uint16, 8)
		}
		hoistedInvConst[key] = sumID
		return sumID
	}
	var idom []int
	dominates := func(a, b uint16) bool {
		if a == b || a == f.RPO[0] {
			return true
		}
		if rpoIdx[a] < 0 || rpoIdx[b] < 0 || rpoIdx[a] > rpoIdx[b] {
			return false
		}
		if idom == nil {
			idom = SlabMakeNoZero[int](f.TmpSlab, nBlks)
			for i := range idom {
				idom[i] = -1
			}
			idom[f.RPO[0]] = 0
			intersect := func(b1, b2 int) int {
				for b1 != b2 {
					for b1 > b2 {
						b1 = idom[f.RPO[b1]]
					}
					for b2 > b1 {
						b2 = idom[f.RPO[b2]]
					}
				}
				return b1
			}
			for ch := true; ch; {
				ch = false
				for i := 1; i < len(f.RPO); i++ {
					b0 := f.RPO[i]
					newIdom := -1
					for _, p := range f.Blocks[b0].Preds {
						if int(p) < nBlks && rpoIdx[p] >= 0 && idom[p] >= 0 {
							if newIdom < 0 {
								newIdom = rpoIdx[p]
							} else {
								newIdom = intersect(rpoIdx[p], newIdom)
							}
						}
					}
					if newIdom >= 0 && idom[b0] != newIdom {
						idom[b0] = newIdom
						ch = true
					}
				}
			}
		}
		aRPO := rpoIdx[a]
		cur := b
		for steps := 0; steps <= len(f.RPO); steps++ {
			pr := idom[cur]
			if pr < 0 || pr < aRPO {
				return false
			}
			if pr == aRPO {
				return true
			}
			next := f.RPO[pr]
			if next == cur {
				return false
			}
			cur = next
		}
		return false
	}
	changed := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		preID := preOfBlk[bid]
		bDepth := preDepth[bid]
		isInvNonConst := func(v uint16) bool {
			if v == NoVal || int(v) >= len(f.Nodes) {
				return false
			}
			vn := &f.Nodes[v]
			if vn.Dead || vn.Op.IsConst() {
				return false
			}
			vb := vn.Block
			return int(vb) < nBlks && rpoIdx[vb] >= 0 && rpoIdx[vb] <= rpoIdx[preID] && f.Blocks[vb].LoopDepth < bDepth && dominates(vb, preID)
		}
		var newNodes []uint16
		for idx, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpI32Add && nd.Op != OpI32Sub) || nd.Arg0 == NoVal || nd.Arg1 == NoVal {
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			if preID != NoBlock && nd.Op == OpI32Add && len(f.Nodes) < MaxNodes-16 {
				var inv2, inner uint16 = NoVal, NoVal
				if isInvNonConst(nd.Arg1) && !f.Nodes[nd.Arg0].Op.IsConst() {
					inv2, inner = nd.Arg1, nd.Arg0
				} else if isInvNonConst(nd.Arg0) && !f.Nodes[nd.Arg1].Op.IsConst() {
					inv2, inner = nd.Arg0, nd.Arg1
				}
				if inv2 != NoVal && int(inner) < len(f.Nodes) {
					inNd := &f.Nodes[inner]
					if !inNd.Dead && (inNd.Op == OpI32Add || inNd.Op == OpI32Sub) && inNd.Arg0 != NoVal && inNd.Arg1 != NoVal {
						var inv1, varID uint16 = NoVal, NoVal
						isSubVar := false
						if inNd.Op == OpI32Add {
							if isInvNonConst(inNd.Arg1) && f.Blocks[f.Nodes[inNd.Arg0].Block].LoopDepth >= bDepth {
								inv1, varID = inNd.Arg1, inNd.Arg0
							} else if isInvNonConst(inNd.Arg0) && f.Blocks[f.Nodes[inNd.Arg1].Block].LoopDepth >= bDepth {
								inv1, varID = inNd.Arg0, inNd.Arg1
							}
						} else if isInvNonConst(inNd.Arg0) && f.Blocks[f.Nodes[inNd.Arg1].Block].LoopDepth >= bDepth {
							inv1, varID, isSubVar = inNd.Arg0, inNd.Arg1, true
						}
						if inv1 != NoVal {
							ka, kb := inv1, inv2
							if ka > kb {
								ka, kb = kb, ka
							}
							key := invAddKey{pre: preID, a: ka, b: kb}
							sumID, okH := hoistedInvAdd[key]
							if !okH {
								sumID = uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI32Add, Typ: MtI32, Arg0: ka, Arg1: kb, Arg2: NoVal, Block: preID,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								f.Blocks[preID].Nodes = SlabAppendOne(f.Slab,

									f.Blocks[preID].Nodes, sumID)
								if hoistedInvAdd == nil {
									hoistedInvAdd = make(map[invAddKey]uint16, 8)
								}
								hoistedInvAdd[key] = sumID
								nd = &f.Nodes[nid]
							}
							if isSubVar {
								nd.Op = OpI32Sub
								nd.Arg0 = sumID
								nd.Arg1 = varID
							} else {
								nd.Arg0 = varID
								nd.Arg1 = sumID
							}
							if newNodes != nil {
								newNodes = append(newNodes, nid)
							}
							changed = true
							continue
						}
					}
				}
			}
			var innerID uint16 = NoVal
			var c2 uint32
			if nd.Op == OpI32Add {
				if f.Nodes[nd.Arg1].Op == OpConstI32 && !f.Nodes[nd.Arg0].Op.IsConst() {
					innerID = nd.Arg0
					c2 = uint32(f.Nodes[nd.Arg1].Imm64)
				} else if f.Nodes[nd.Arg0].Op == OpConstI32 && !f.Nodes[nd.Arg1].Op.IsConst() {
					innerID = nd.Arg1
					c2 = uint32(f.Nodes[nd.Arg0].Imm64)
				}
			} else {
				// OpI32Sub: (inner - C2)
				if f.Nodes[nd.Arg1].Op == OpConstI32 && !f.Nodes[nd.Arg0].Op.IsConst() {
					innerID = nd.Arg0
					c2 = -uint32(f.Nodes[nd.Arg1].Imm64)
				}
			}
			if innerID == NoVal || int(innerID) >= len(f.Nodes) {
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			inNd := &f.Nodes[innerID]
			if inNd.Dead || (inNd.Op != OpI32Add && inNd.Op != OpI32Sub) || inNd.Arg0 == NoVal || inNd.Arg1 == NoVal {
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			// Reassociate (inv - var) + C -> (inv + C) - var, hoisting (inv + C) into preID
			// so reverse-indexed loop addressing drops the per-iteration constant add.
			// On architectures without [base + reg + large_disp] (ARM64), also hoist
			// (inv + var) + C -> (inv + C) + var when C exceeds 12-bit load/store displacement
			// (e.g. +65536 static array base) so the loop avoids a per-iteration add.
			if preID != NoBlock && c2 != 0 && len(f.Nodes) < MaxNodes-16 {
				if inNd.Op == OpI32Sub && isInvNonConst(inNd.Arg0) && f.Blocks[f.Nodes[inNd.Arg1].Block].LoopDepth >= bDepth {
					inv1, varID := inNd.Arg0, inNd.Arg1
					sumID := hoistInvPlusConst(preID, inv1, c2)
					nd = &f.Nodes[nid]
					nd.Op = OpI32Sub
					nd.Arg0 = sumID
					nd.Arg1 = varID
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					changed = true
					continue
				}
				if inNd.Op == OpI32Add && !f.target().AddrModes.HasRegRegDisp && (int32(c2) < -256 || int32(c2) > 4095) {
					var inv1, varID uint16 = NoVal, NoVal
					if isInvNonConst(inNd.Arg0) && f.Blocks[f.Nodes[inNd.Arg1].Block].LoopDepth >= bDepth {
						inv1, varID = inNd.Arg0, inNd.Arg1
					} else if isInvNonConst(inNd.Arg1) && f.Blocks[f.Nodes[inNd.Arg0].Block].LoopDepth >= bDepth {
						inv1, varID = inNd.Arg1, inNd.Arg0
					}
					if inv1 != NoVal {
						sumID := hoistInvPlusConst(preID, inv1, c2)
						nd = &f.Nodes[nid]
						nd.Op = OpI32Add
						nd.Arg0 = sumID
						nd.Arg1 = varID
						if newNodes != nil {
							newNodes = append(newNodes, nid)
						}
						changed = true
						continue
					}
				}
			}
			var xID uint16 = NoVal
			var c1 uint32
			if inNd.Op == OpI32Add {
				if f.Nodes[inNd.Arg1].Op == OpConstI32 && !f.Nodes[inNd.Arg0].Op.IsConst() {
					xID = inNd.Arg0
					c1 = uint32(f.Nodes[inNd.Arg1].Imm64)
				} else if f.Nodes[inNd.Arg0].Op == OpConstI32 && !f.Nodes[inNd.Arg1].Op.IsConst() {
					xID = inNd.Arg1
					c1 = uint32(f.Nodes[inNd.Arg0].Imm64)
				}
			} else {
				// OpI32Sub: (x - C1)
				if f.Nodes[inNd.Arg1].Op == OpConstI32 && !f.Nodes[inNd.Arg0].Op.IsConst() {
					xID = inNd.Arg0
					c1 = -uint32(f.Nodes[inNd.Arg1].Imm64)
				}
			}
			if xID != NoVal {
				net := c1 + c2
				// Do not rewrite (phi + c1) + c2 -> phi + (c1 + c2) when innerID = phi + c1
				// is phi's own loop-backedge value (and net != 0): innerID stays live for the
				// backedge anyway, so rewriting extends phi's live range past innerID,
				// destroying phi-coalescing and forcing a mov + unconditional branch per iter!
				if net != 0 && f.Nodes[xID].Op == OpPhi {
					pi := f.Nodes[xID].Arg0
					if int(pi) < len(f.Phis) {
						p := &f.Phis[pi]
						isBackUpdate := false
						for k := uint16(0); k < p.InCount; k++ {
							if f.PhiInputs[p.InStart+uint32(k)].Val == innerID {
								isBackUpdate = true
								break
							}
						}
						if isBackUpdate {
							if newNodes != nil {
								newNodes = append(newNodes, nid)
							}
							continue
						}
					}
				}
				if net == 0 {
					nd.Op = OpCopy
					nd.Arg0 = xID
					nd.Arg1 = NoVal
					nd.Arg2 = NoVal
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					changed = true
					continue
				}
				if newNodes == nil {
					newNodes = SlabCap[uint16](f.Slab, len(b.Nodes)+4)
					newNodes = append(newNodes, b.Nodes[:idx]...)
				}
				cSumID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: OpConstI32, Typ: MtI32, Imm64: uint64(net), Block: bid,
						PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
					})
				newNodes = SlabAppendOne(f.Slab, newNodes, cSumID)
				newNodes = SlabAppendOne(f.Slab, newNodes, nid)
				nd = &f.Nodes[nid]
				nd.Op = OpI32Add
				nd.Arg0 = xID
				nd.Arg1 = cSumID
				changed = true
				continue
			}
			if newNodes != nil {
				newNodes = SlabAppendOne(f.Slab, newNodes, nid)
			}
		}
		if newNodes != nil {
			b.Nodes = SlabOwnU16(f.Slab, newNodes)
		}
	}
	return changed
}

// promoteLoopDerivedStepPhis strength-reduces repeated memory-address additions
// of the form `stepPhi + inv` (e.g. 2D row offset + stepping column pointer) and
// clustered static-base additions `stepPhi + C_i` (where C_i > 4095 / requires
// multi-instruction materialization) into derived stepping pointer Phis.
// Because `(phi_0 + k*S) + B == (phi_0 + B) + k*S (mod 2^32)`, this transform is
// bit-exact without any no-wrap assumption, and unlocks foldSafeAddOffsets,
// HostBase promotion, LDP/STP coalescing, and NEON loop vectorization.
//
//go:noinline
func (f *zColdFunc) promoteLoopDerivedStepPhis() bool {
	if !f.HasAnyLoop || len(f.Nodes) >= MaxNodes-64 || len(f.Phis) >= 65500 || f.MemAddr64 {
		return false
	}
	nBlks := len(f.Blocks)
	if nBlks < 2 || len(f.RPO) < 2 {
		return false
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)

	rpoIdx := SlabMakeNoZero[int](f.TmpSlab, nBlks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}
	idom := SlabMakeNoZero[int](f.TmpSlab, nBlks)
	for i := range idom {
		idom[i] = -1
	}
	idom[f.RPO[0]] = 0
	intersect := func(b1, b2 int) int {
		for b1 != b2 {
			for b1 > b2 {
				b1 = idom[f.RPO[b1]]
			}
			for b2 > b1 {
				b2 = idom[f.RPO[b2]]
			}
		}
		return b1
	}
	for ch := true; ch; {
		ch = false
		for i := 1; i < len(f.RPO); i++ {
			bid := f.RPO[i]
			newIdom := -1
			for _, p := range f.Blocks[bid].Preds {
				if int(p) < nBlks && rpoIdx[p] >= 0 && idom[p] >= 0 {
					if newIdom < 0 {
						newIdom = rpoIdx[p]
					} else {
						newIdom = intersect(rpoIdx[p], newIdom)
					}
				}
			}
			if newIdom >= 0 && idom[bid] != newIdom {
				idom[bid] = newIdom
				ch = true
			}
		}
	}
	dominates := func(a, b uint16) bool {
		if a == b {
			return true
		}
		aRPO := rpoIdx[a]
		if aRPO < 0 || rpoIdx[b] < 0 {
			return false
		}
		cur := b
		for steps := 0; steps <= len(f.RPO); steps++ {
			pr := idom[cur]
			if pr < 0 || pr < aRPO {
				return false
			}
			if pr == aRPO {
				return true
			}
			next := f.RPO[pr]
			if next == cur {
				return false
			}
			cur = next
		}
		return false
	}

	// Mark nodes directly or indirectly used as linear memory load/store addresses.
	origN := len(f.Nodes)
	addrUsed := SlabMake[bool](f.TmpSlab, origN)
	for _, bid := range f.RPO {
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if (nd.Op == OpLoad || nd.Op == OpStore) && nd.Sub&MemFlagMask == 0 && nd.Arg0 != NoVal && int(nd.Arg0) < origN {
				a := nd.Arg0
				addrUsed[a] = true
				if an := &f.Nodes[a]; !an.Dead && (an.Op == OpI32Add || an.Op == OpI32Sub) {
					if an.Arg0 != NoVal && int(an.Arg0) < origN && f.Nodes[an.Arg1].Op == OpConstI32 {
						addrUsed[an.Arg0] = true
					} else if an.Op == OpI32Add && an.Arg1 != NoVal && int(an.Arg1) < origN && f.Nodes[an.Arg0].Op == OpConstI32 {
						addrUsed[an.Arg1] = true
					}
				}
			}
		}
	}

	inLoopEpoch := SlabMake[uint32](f.TmpSlab, nBlks)
	var curEpoch uint32
	loopBlks := SlabCap[uint16](f.TmpSlab, 32)
	bfsQ := SlabCap[uint16](f.TmpSlab, 32)
	changed := false

	for _, hdrID := range f.RPO {
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || len(hdr.Preds) != 2 || len(hdr.Phis) == 0 || len(hdr.Phis) > 8 {
			continue
		}
		if f.IsVectorizableLoop(hdrID) {
			continue
		}
		if _, ok := f.MatchCopyLoop(hdrID); ok {
			continue
		}
		if _, ok := f.MatchFillLoop(hdrID); ok {
			continue
		}
		if len(f.Nodes) >= MaxNodes-32 || len(f.Phis) >= 65500 {
			break
		}
		var preID, backID uint16 = NoBlock, NoBlock
		p0, p1 := hdr.Preds[0], hdr.Preds[1]
		if rpoIdx[p0] >= 0 && rpoIdx[p1] >= 0 {
			if dominates(hdrID, p0) && !dominates(hdrID, p1) {
				backID, preID = p0, p1
			} else if dominates(hdrID, p1) && !dominates(hdrID, p0) {
				backID, preID = p1, p0
			}
		}
		if preID == NoBlock || backID == NoBlock || !dominates(preID, hdrID) {
			continue
		}
		// Collect natural loop blocks via backward BFS from backID stopping at hdrID.
		curEpoch++
		loopBlks = loopBlks[:0]
		bfsQ = bfsQ[:0]
		inLoopEpoch[hdrID] = curEpoch
		loopBlks = SlabAppendOne(f.TmpSlab, loopBlks, hdrID)
		if backID != hdrID {
			inLoopEpoch[backID] = curEpoch
			loopBlks = SlabAppendOne(f.TmpSlab, loopBlks, backID)
			bfsQ = SlabAppendOne(f.TmpSlab, bfsQ, backID)
		}
		for head := 0; head < len(bfsQ); head++ {
			cur := bfsQ[head]
			for _, pr := range f.Blocks[cur].Preds {
				if inLoopEpoch[pr] != curEpoch && rpoIdx[pr] >= 0 && dominates(hdrID, pr) {
					inLoopEpoch[pr] = curEpoch
					loopBlks = SlabAppendOne(f.TmpSlab, loopBlks, pr)
					bfsQ = SlabAppendOne(f.TmpSlab, bfsQ, pr)
				}
			}
		}
		if len(loopBlks) > 48 {
			continue
		}

		// Collect simple stepping i32 Phis: phiNext = phi + step (or phi - step).
		type stepPhi struct {
			phiID  uint16
			initID uint16
			step   uint32
		}
		var steps [8]stepPhi
		nSteps := 0
		for _, pnid := range hdr.Phis {
			pn := &f.Nodes[pnid]
			if pn.Dead || pn.Op != OpPhi || pn.Typ != MtI32 || nSteps >= len(steps) {
				continue
			}
			pd := &f.Phis[pn.Arg0]
			if pd.InCount != 2 {
				continue
			}
			var initV, backV uint16 = NoVal, NoVal
			for k := uint16(0); k < pd.InCount; k++ {
				in := f.PhiInputs[pd.InStart+uint32(k)]
				if in.Pred == preID {
					initV = in.Val
				} else if in.Pred == backID {
					backV = in.Val
				}
			}
			if initV == NoVal || backV == NoVal || backV == pnid || int(backV) >= len(f.Nodes) {
				continue
			}
			bn := &f.Nodes[backV]
			if bn.Dead || inLoopEpoch[bn.Block] != curEpoch {
				continue
			}
			var st uint32
			if bn.Op == OpI32Add {
				if bn.Arg0 == pnid && f.Nodes[bn.Arg1].Op == OpConstI32 {
					st = uint32(f.Nodes[bn.Arg1].Imm64)
				} else if bn.Arg1 == pnid && f.Nodes[bn.Arg0].Op == OpConstI32 {
					st = uint32(f.Nodes[bn.Arg0].Imm64)
				}
			} else if bn.Op == OpI32Sub && bn.Arg0 == pnid && f.Nodes[bn.Arg1].Op == OpConstI32 {
				st = -uint32(f.Nodes[bn.Arg1].Imm64)
			}
			if st == 0 {
				continue
			}
			steps[nSteps] = stepPhi{phiID: pnid, initID: initV, step: st}
			nSteps++
		}
		if nSteps == 0 {
			continue
		}

		// Helper to create one derived stepping Phi p = phi + baseID (either const or inv).
		addedPhis := 0
		const maxAddedPerLoop = 3
		createDerivedPhi := func(sp stepPhi, baseConst uint32, hasConst bool, baseInv uint16) uint16 {
			if len(f.Nodes) >= MaxNodes-8 || len(f.Phis) >= 65500 || addedPhis >= maxAddedPerLoop {
				return NoVal
			}
			// 1. Preheader init value: pInit = phiInit + base.
			var pInit uint16
			if hasConst && f.Nodes[sp.initID].Op == OpConstI32 {
				pInit = uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpConstI32, Typ: MtI32, Imm64: uint64(uint32(f.Nodes[sp.initID].Imm64) + baseConst),
					Block: preID, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
				})
				f.Blocks[preID].Nodes = SlabAppendOne(f.Slab, f.Blocks[preID].Nodes, pInit)
			} else {
				rhs := baseInv
				if hasConst {
					rhs = uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpConstI32, Typ: MtI32, Imm64: uint64(baseConst),
						Block: preID, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
					})
					f.Blocks[preID].Nodes = SlabAppendOne(f.Slab, f.Blocks[preID].Nodes, rhs)
				}
				pInit = uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpI32Add, Typ: MtI32, Arg0: sp.initID, Arg1: rhs,
					Block: preID, PhysReg: RegNone, HomeSlot: NoSlot,
				})
				f.Blocks[preID].Nodes = SlabAppendOne(f.Slab, f.Blocks[preID].Nodes, pInit)
			}

			// 2. Loop header Phi p.
			phiIdx := uint16(len(f.Phis))
			inStart := uint32(len(f.PhiInputs))
			f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, PhiInput{Pred: preID, Val: pInit})
			f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, PhiInput{Pred: backID, Val: NoVal})
			pID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
				Op: OpPhi, Typ: MtI32, Arg0: phiIdx, Block: hdrID,
				PhysReg: RegNone, HomeSlot: NoSlot,
			})
			f.Blocks[hdrID].Phis = SlabAppendOne(f.Slab, f.Blocks[hdrID].Phis, pID)
			f.Phis = SlabAppendOne(f.Slab, f.Phis, PhiDesc{
				ValID: pID, Local: 0xFFFF, Typ: MtI32, Block: hdrID,
				InStart: inStart, InCount: 2, InCap: 2,
			})

			// 3. Backedge update pNext = p + sp.step placed at end of backID.
			cStepID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
				Op: OpConstI32, Typ: MtI32, Imm64: uint64(sp.step),
				Block: backID, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
			})
			pNext := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
				Op: OpI32Add, Typ: MtI32, Arg0: pID, Arg1: cStepID,
				Block: backID, PhysReg: RegNone, HomeSlot: NoSlot,
			})
			f.Blocks[backID].Nodes = SlabAppendOne(f.Slab, f.Blocks[backID].Nodes, cStepID)
			f.Blocks[backID].Nodes = SlabAppendOne(f.Slab, f.Blocks[backID].Nodes, pNext)
			f.PhiInputs[inStart+1].Val = pNext
			addedPhis++
			return pID
		}

		// Collect candidate address additions inside this loop.
		type constAddCand struct {
			nid  uint16
			bid  uint16
			cVal uint32
		}
		type invAddKey struct {
			stepIdx int
			invID   uint16
		}
		var invNodes [12]struct {
			key  invAddKey
			nids [8]uint16
			cnt  int
		}
		nInvKeys := 0
		var constByStep [8][]constAddCand
		for _, bid := range loopBlks {
			// Skip blocks belonging to a deeper inner loop (let inner loop handle itself).
			if f.Blocks[bid].LoopDepth != f.Blocks[hdrID].LoopDepth {
				continue
			}
			for _, nid := range f.Blocks[bid].Nodes {
				if int(nid) >= origN || !addrUsed[nid] {
					continue
				}
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op != OpI32Add || nd.Arg0 == NoVal || nd.Arg1 == NoVal {
					continue
				}
				for si := 0; si < nSteps; si++ {
					sp := steps[si]
					other := NoVal
					if nd.Arg0 == sp.phiID {
						other = nd.Arg1
					} else if nd.Arg1 == sp.phiID {
						other = nd.Arg0
					} else {
						continue
					}
					on := &f.Nodes[other]
					if on.Dead {
						continue
					}
					if on.Op == OpConstI32 {
						c := uint32(on.Imm64)
						if int32(c) > 4095 || int32(c) < -256 {
							constByStep[si] = append(constByStep[si], constAddCand{nid: nid, bid: bid, cVal: c})
						}
					} else if on.Typ == MtI32 && inLoopEpoch[on.Block] != curEpoch && dominates(on.Block, preID) {
						k := invAddKey{stepIdx: si, invID: other}
						found := -1
						for j := 0; j < nInvKeys; j++ {
							if invNodes[j].key == k {
								found = j
								break
							}
						}
						if found < 0 && nInvKeys < len(invNodes) {
							found = nInvKeys
							invNodes[found].key = k
							nInvKeys++
						}
						if found >= 0 && invNodes[found].cnt < len(invNodes[found].nids) {
							invNodes[found].nids[invNodes[found].cnt] = nid
							invNodes[found].cnt++
						}
					}
					break
				}
			}
		}

		// Pattern 1: Promote clustered static-base additions `stepPhi + C_i` (C_i > 4095).
		for si := 0; si < nSteps && addedPhis < maxAddedPerLoop; si++ {
			cands := constByStep[si]
			if len(cands) == 0 {
				continue
			}
			// Simple insertion sort by cVal ascending.
			for i := 1; i < len(cands); i++ {
				cur := cands[i]
				j := i - 1
				for j >= 0 && cands[j].cVal > cur.cVal {
					cands[j+1] = cands[j]
					j--
				}
				cands[j+1] = cur
			}
			for start := 0; start < len(cands) && addedPhis < maxAddedPerLoop; {
				cMin := cands[start].cVal
				end := start + 1
				distinct := 1
				for end < len(cands) && uint64(cands[end].cVal)-uint64(cMin) <= 4095 {
					if cands[end].cVal != cands[end-1].cVal {
						distinct++
					}
					end++
				}
				// Promote if cluster has >=2 distinct bases OR single base needs 2-insn mov+movk (>65535).
				if distinct >= 2 || (cMin > 0xFFFF && ^cMin > 0xFFFF) {
					pID := createDerivedPhi(steps[si], cMin, true, NoVal)
					if pID == NoVal {
						break
					}
					for k := start; k < end; k++ {
						c := cands[k]
						delta := c.cVal - cMin
						nd := &f.Nodes[c.nid]
						if delta == 0 {
							nd.Op = OpCopy
							nd.Arg0 = pID
							nd.Arg1 = NoVal
						} else {
							cDeltaID := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: uint64(delta),
								Block: c.bid, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
							})
							// Insert cDeltaID immediately before c.nid in c.bid.Nodes.
							blk := &f.Blocks[c.bid]
							for idx, bnid := range blk.Nodes {
								if bnid == c.nid {
									blk.Nodes = SlabAppendOne(f.Slab, blk.Nodes, 0)
									copy(blk.Nodes[idx+1:], blk.Nodes[idx:])
									blk.Nodes[idx] = cDeltaID
									break
								}
							}
							nd = &f.Nodes[c.nid]
							nd.Op = OpI32Add
							nd.Arg0 = pID
							nd.Arg1 = cDeltaID
						}
					}
					changed = true
				}
				start = end
			}
		}

		// Pattern 2: Promote `stepPhi + loopInv` into derived stepping pointer Phi
		// only when header register pressure is low and the sum is reused across
		// multiple accesses (avoiding extra live Phi pressure on single-use sums).
		if len(hdr.Phis)+addedPhis <= 5 {
			for j := 0; j < nInvKeys && addedPhis < maxAddedPerLoop && len(hdr.Phis)+addedPhis <= 5; j++ {
				if invNodes[j].cnt < 2 {
					continue
				}
				k := invNodes[j].key
				pID := createDerivedPhi(steps[k.stepIdx], 0, false, k.invID)
				if pID == NoVal {
					break
				}
				for m := 0; m < invNodes[j].cnt; m++ {
					nid := invNodes[j].nids[m]
					nd := &f.Nodes[nid]
					nd.Op = OpCopy
					nd.Arg0 = pID
					nd.Arg1 = NoVal
				}
				changed = true
			}
		}
	}
	return changed
}

// simplifyDeadOnExitLoopSelects breaks spurious loop-carried select chains on
// induction/accumulator Phis whose exit-iteration value is dead. When a loop
// header exits unconditionally if a boolean loop-continue Phi `flagPhi == 0`
// (e.g. `br select(i < N, 0, flagPhi)` or `br flagPhi`), and another header Phi
// `xPhi` is dead outside the loop and updated as `select(valT, valF, flagNext)`,
// replacing `xPhi`'s backedge input with `valT` is observationally identical and
// eliminates long load->cmp->select->index serial dependency chains.
func (f *zColdFunc) simplifyDeadOnExitLoopSelects() bool {
	if !f.HasAnyLoop || f.OpFlags&FlagSelect == 0 || len(f.Blocks) < 2 || len(f.RPO) < 2 {
		return false
	}
	nBlocks := len(f.Blocks)
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	rpoIdx := SlabMake[int](f.TmpSlab, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}
	natEpoch := SlabMake[uint32](f.TmpSlab, nBlocks)
	var curNat uint32
	queue := SlabCap[uint16](f.TmpSlab, nBlocks)
	changed := false

	for _, hdrID := range f.RPO {
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || hdr.Term != TermBranch || len(hdr.Preds) != 2 || hdr.TermCond == NoVal || len(hdr.Phis) < 2 {
			continue
		}
		// Require pure trap-free header so changing a dead Phi on the exit
		// iteration cannot alter traps or observable effects in hdr.
		hdrPure := true
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && !nd.Op.IsPure() && !nd.Op.IsConst() {
				hdrPure = false
				break
			}
		}
		if !hdrPure {
			continue
		}
		// Identify backedge pred (rpoIdx >= rpoIdx[hdrID]) and preheader pred.
		p0, p1 := hdr.Preds[0], hdr.Preds[1]
		var latchID uint16 = NoBlock
		if rpoIdx[p0] >= rpoIdx[hdrID] && rpoIdx[p1] >= 0 && rpoIdx[p1] < rpoIdx[hdrID] {
			latchID = p0
		} else if rpoIdx[p1] >= rpoIdx[hdrID] && rpoIdx[p0] >= 0 && rpoIdx[p0] < rpoIdx[hdrID] {
			latchID = p1
		} else {
			continue
		}
		// Compute natural loop blocks (backward BFS from latchID stopping at hdrID).
		curNat++
		natEpoch[hdrID] = curNat
		queue = queue[:0]
		if latchID != hdrID {
			natEpoch[latchID] = curNat
			queue = append(queue, latchID)
		}
		validNat := true
		for qi := 0; qi < len(queue); qi++ {
			cur := queue[qi]
			for _, pr := range f.Blocks[cur].Preds {
				if rpoIdx[pr] < 0 {
					continue
				}
				if pr == hdrID || natEpoch[pr] == curNat {
					continue
				}
				if rpoIdx[pr] < rpoIdx[hdrID] {
					validNat = false
					break
				}
				natEpoch[pr] = curNat
				queue = append(queue, pr)
			}
			if !validNat {
				break
			}
		}
		if !validNat {
			continue
		}
		s0In := hdr.Succ0 != NoBlock && natEpoch[hdr.Succ0] == curNat
		s1In := hdr.Succ1 != NoBlock && natEpoch[hdr.Succ1] == curNat
		if s0In == s1In {
			continue
		}
		stayTrue := s0In

		// Match a header Phi `flagPhi` whose zero/non-zero value unconditionally forces exit.
		isConstZero := func(v uint16) bool {
			return v != NoVal && int(v) < len(f.Nodes) && f.Nodes[v].Op == OpConstI32 && uint32(f.Nodes[v].Imm64) == 0
		}
		isConstNonZero := func(v uint16) bool {
			return v != NoVal && int(v) < len(f.Nodes) && f.Nodes[v].Op == OpConstI32 && uint32(f.Nodes[v].Imm64) != 0
		}
		var flagPhi uint16 = NoVal
		var exitWhenZero bool
		tc := hdr.TermCond
		tcn := &f.Nodes[tc]
		tryFlag := func(cand uint16, exZero bool) {
			if flagPhi != NoVal || cand == NoVal || int(cand) >= len(f.Nodes) {
				return
			}
			if f.Nodes[cand].Op == OpPhi && f.Nodes[cand].Block == hdrID && !f.Nodes[cand].Dead {
				flagPhi = cand
				exitWhenZero = exZero
			}
		}
		if stayTrue {
			tryFlag(tc, true)
			if tcn.Op == OpSelect {
				if isConstZero(tcn.Arg1) {
					tryFlag(tcn.Arg2, true)
				} else if isConstZero(tcn.Arg0) {
					tryFlag(tcn.Arg2, false)
				}
			} else if tcn.Op == OpI32And {
				tryFlag(tcn.Arg0, true)
				tryFlag(tcn.Arg1, true)
			}
		} else {
			tryFlag(tc, false)
			if tcn.Op == OpI32Eqz {
				tryFlag(tcn.Arg0, true)
			} else if tcn.Op == OpSelect {
				if isConstNonZero(tcn.Arg0) {
					tryFlag(tcn.Arg2, false)
				} else if isConstNonZero(tcn.Arg1) {
					tryFlag(tcn.Arg2, true)
				}
			}
		}
		if flagPhi == NoVal {
			continue
		}

		// Find flagPhi's latch backedge input.
		var flagNext uint16 = NoVal
		fpd := &f.Phis[f.Nodes[flagPhi].Arg0]
		for k := uint16(0); k < fpd.InCount; k++ {
			inp := f.PhiInputs[fpd.InStart+uint32(k)]
			if inp.Pred == latchID {
				flagNext = inp.Val
				break
			}
		}
		if flagNext == NoVal {
			continue
		}

		// Check each other header Phi whose latch input is OpSelect(_, _, flagNext).
		for _, pnid := range hdr.Phis {
			if pnid == flagPhi || f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
				continue
			}
			pd := &f.Phis[f.Nodes[pnid].Arg0]
			latchIdx := -1
			var xNext uint16 = NoVal
			for k := uint16(0); k < pd.InCount; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred == latchID {
					latchIdx = int(k)
					xNext = inp.Val
					break
				}
			}
			if latchIdx < 0 || xNext == NoVal || int(xNext) >= len(f.Nodes) {
				continue
			}
			xn := &f.Nodes[xNext]
			if xn.Dead || xn.Op != OpSelect || xn.Arg2 != flagNext {
				continue
			}
			// Verify pnid (and any node in hdr.Nodes, which may depend on pnid)
			// has ZERO uses outside the natural loop.
			hdrDef := func(v uint16) bool {
				if v == pnid {
					return true
				}
				return v != NoVal && int(v) < len(f.Nodes) && f.Nodes[v].Block == hdrID && f.Nodes[v].Op != OpPhi && !f.Nodes[v].Op.IsConst()
			}
			usedOutside := false
			for _, bid := range f.RPO {
				if natEpoch[bid] == curNat {
					continue
				}
				b := &f.Blocks[bid]
				if hdrDef(b.TermCond) {
					usedOutside = true
					break
				}
				for _, bpnid := range b.Phis {
					if f.Nodes[bpnid].Dead || f.Nodes[bpnid].Op != OpPhi {
						continue
					}
					bpd := &f.Phis[f.Nodes[bpnid].Arg0]
					for k := uint16(0); k < bpd.InCount; k++ {
						if hdrDef(f.PhiInputs[bpd.InStart+uint32(k)].Val) {
							usedOutside = true
							break
						}
					}
					if usedOutside {
						break
					}
				}
				if usedOutside {
					break
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					f.VisitNodeArgs(nd, func(vp *uint16) {
						if hdrDef(*vp) {
							usedOutside = true
						}
					})
					if usedOutside {
						break
					}
				}
				if usedOutside {
					break
				}
			}
			if usedOutside {
				continue
			}
			repl := xn.Arg0
			if !exitWhenZero {
				repl = xn.Arg1
			}
			if repl == NoVal {
				continue
			}
			f.PhiInputs[pd.InStart+uint32(latchIdx)].Val = repl
			changed = true
		}
	}
	return changed
}

// rebiaseNegativeLoopIVs normalizes LLVM/Clang/Rust/Zig negative-to-zero loop
// induction variables `p = phi(-N, p + step)` (with `0 < N <= 16 MiB` and
// `step > 0`) into zero-based ascending IVs `p' = phi(0, p' + step)`.
// Every rewrite is an exact algebraic identity in Z / 2^32 Z:
//   - `add(p, K)`            -> `add(p', uint32(K - N))`
//   - `add(add(p, v), K)`    -> `add(add(p', v), uint32(K - N))`
//   - `eq/ne(p, K)`          -> `eq/ne(p', uint32(K + N))`
//   - `eqz(p)` / `br_if(p)`  -> `eq(p', N)` / `ne(p', N)`
//
// Exposing zero-based IVs unlocks irKnownLZ32, foldSafeAddOffsets,
// foldSafeScaledLoads, OpHostConstBase, promoteLoopHostPtrIVs, LDP/STP, and
// NEON/AVX2/SLP vectorization on negative-offset LLVM loops.
func (f *zColdFunc) rebiaseNegativeLoopIVs() bool {
	if !f.HasAnyLoop || len(f.Phis) == 0 || len(f.Nodes) >= MaxNodes-64 {
		return false
	}
	changed := false
	for _, hdrID := range f.RPO {
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || len(hdr.Phis) == 0 {
			continue
		}
		for _, p := range hdr.Phis {
			if len(f.Nodes) >= MaxNodes-64 {
				break
			}
			pnd := &f.Nodes[p]
			if pnd.Dead || pnd.Op != OpPhi || pnd.Typ != MtI32 || int(pnd.Arg0) >= len(f.Phis) {
				continue
			}
			pd := &f.Phis[pnd.Arg0]
			if pd.InCount != 2 {
				continue
			}
			ins := f.PhiInputs[pd.InStart : pd.InStart+2]
			var preInIdx int = -1
			var initV, nextV uint16
			var preID uint16
			matchStep := func(v uint16) bool {
				if v == NoVal || int(v) >= len(f.Nodes) {
					return false
				}
				sn := &f.Nodes[v]
				if sn.Dead || sn.Op != OpI32Add || sn.Arg0 == NoVal || sn.Arg1 == NoVal || sn.Arg0 == sn.Arg1 {
					return false
				}
				var stepArg uint16 = NoVal
				if sn.Arg0 == p {
					stepArg = sn.Arg1
				} else if sn.Arg1 == p {
					stepArg = sn.Arg0
				} else {
					return false
				}
				if f.Nodes[stepArg].Op != OpConstI32 {
					return false
				}
				st := int32(f.Nodes[stepArg].Imm64)
				return st > 0 && st <= 0x10000
			}
			if matchStep(ins[1].Val) {
				preInIdx, preID, initV, nextV = 0, ins[0].Pred, ins[0].Val, ins[1].Val
			} else if matchStep(ins[0].Val) {
				preInIdx, preID, initV, nextV = 1, ins[1].Pred, ins[1].Val, ins[0].Val
			} else {
				continue
			}
			if initV == NoVal || int(initV) >= len(f.Nodes) || f.Nodes[initV].Op != OpConstI32 || preID == NoBlock || int(preID) >= len(f.Blocks) {
				continue
			}
			initC := uint32(f.Nodes[initV].Imm64)
			if int32(initC) >= 0 {
				continue
			}
			bias := uint32(-int32(initC))
			if bias == 0 || bias > 0x0100_0000 {
				continue
			}

			// Verify every use of p and nextV across the entire function.
			type addConstRec struct {
				nid      uint16
				constArg int // 0 or 1
				newConst uint32
			}
			type cmpConstRec struct {
				nid      uint16
				constArg int
				newConst uint32
			}
			var addConsts [32]addConstRec
			nAddConsts := 0
			var cmpConsts [8]cmpConstRec
			nCmpConsts := 0
			var eqzUses [8]uint16
			nEqzUses := 0
			var termUses [8]uint16
			nTermUses := 0
			var addVars [8]uint16
			nAddVars := 0
			unwrappedCount := 0
			ok := true

			// Check all Phis first.
			for pi := range f.Phis {
				opd := &f.Phis[pi]
				if f.Nodes[opd.ValID].Dead || f.Nodes[opd.ValID].Op != OpPhi {
					continue
				}
				for k := uint16(0); k < opd.InCount; k++ {
					inp := f.PhiInputs[opd.InStart+uint32(k)]
					if inp.Val == p || inp.Val == nextV {
						if opd.ValID == p && inp.Val == nextV && int(k) == 1-preInIdx {
							continue
						}
						ok = false
						break
					}
				}
				if !ok {
					break
				}
			}
			if !ok {
				continue
			}

			for _, bid := range f.RPO {
				b := &f.Blocks[bid]
				if b.TermCond == p || b.TermCond == nextV {
					if b.Term != TermBranch || nTermUses >= len(termUses) {
						ok = false
						break
					}
					termUses[nTermUses] = bid
					nTermUses++
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead || nid == p || nid == nextV || nd.Op == OpPhi {
						continue
					}
					usesP := false
					f.VisitNodeArgs(nd, func(vp *uint16) {
						if *vp == p || *vp == nextV {
							usesP = true
						}
					})
					if !usesP {
						continue
					}
					switch nd.Op {
					case OpI32Add:
						if nd.Arg0 == nd.Arg1 {
							ok = false
							break
						}
						var other uint16
						var cArg int
						if nd.Arg0 == p || nd.Arg0 == nextV {
							other, cArg = nd.Arg1, 1
						} else if nd.Arg1 == p || nd.Arg1 == nextV {
							other, cArg = nd.Arg0, 0
						} else {
							ok = false
							break
						}
						if other != NoVal && f.Nodes[other].Op == OpConstI32 {
							if nAddConsts >= len(addConsts) {
								ok = false
								break
							}
							oldK := uint32(f.Nodes[other].Imm64)
							newK := oldK - bias
							if newK < oldK {
								unwrappedCount++
							}
							addConsts[nAddConsts] = addConstRec{nid: nid, constArg: cArg, newConst: newK}
							nAddConsts++
						} else if other != NoVal && !f.Nodes[other].Op.IsConst() && nAddVars < len(addVars) {
							addVars[nAddVars] = nid
							nAddVars++
						} else {
							ok = false
						}
					case OpI32Eqz:
						if nd.Arg0 == p || nd.Arg0 == nextV {
							if nEqzUses >= len(eqzUses) {
								ok = false
								break
							}
							eqzUses[nEqzUses] = nid
							nEqzUses++
						} else {
							ok = false
						}
					case OpI32Eq, OpI32Ne:
						if nd.Arg0 == nd.Arg1 {
							ok = false
							break
						}
						var other uint16
						var cArg int
						if nd.Arg0 == p || nd.Arg0 == nextV {
							other, cArg = nd.Arg1, 1
						} else if nd.Arg1 == p || nd.Arg1 == nextV {
							other, cArg = nd.Arg0, 0
						} else {
							ok = false
							break
						}
						if other != NoVal && f.Nodes[other].Op == OpConstI32 && nCmpConsts < len(cmpConsts) {
							oldK := uint32(f.Nodes[other].Imm64)
							cmpConsts[nCmpConsts] = cmpConstRec{nid: nid, constArg: cArg, newConst: oldK + bias}
							nCmpConsts++
						} else {
							ok = false
						}
					default:
						ok = false
					}
					if !ok {
						break
					}
				}
				if !ok {
					break
				}
			}
			if !ok {
				continue
			}

			// If p feeds add(p, v), verify every use of each add(p, v) is add(t, constK).
			for avi := 0; avi < nAddVars && ok; avi++ {
				av := addVars[avi]
				for pi := range f.Phis {
					opd := &f.Phis[pi]
					if f.Nodes[opd.ValID].Dead || f.Nodes[opd.ValID].Op != OpPhi {
						continue
					}
					for k := uint16(0); k < opd.InCount; k++ {
						if f.PhiInputs[opd.InStart+uint32(k)].Val == av {
							ok = false
							break
						}
					}
					if !ok {
						break
					}
				}
				for _, bid := range f.RPO {
					if !ok {
						break
					}
					b := &f.Blocks[bid]
					if b.TermCond == av {
						ok = false
						break
					}
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead || nid == av || nd.Op == OpPhi {
							continue
						}
						usesAV := false
						f.VisitNodeArgs(nd, func(vp *uint16) {
							if *vp == av {
								usesAV = true
							}
						})
						if !usesAV {
							continue
						}
						if nd.Op != OpI32Add || nd.Arg0 == nd.Arg1 || nAddConsts >= len(addConsts) {
							ok = false
							break
						}
						var other uint16
						var cArg int
						if nd.Arg0 == av {
							other, cArg = nd.Arg1, 1
						} else if nd.Arg1 == av {
							other, cArg = nd.Arg0, 0
						} else {
							ok = false
							break
						}
						if other == NoVal || f.Nodes[other].Op != OpConstI32 {
							ok = false
							break
						}
						oldK := uint32(f.Nodes[other].Imm64)
						newK := oldK - bias
						if newK < oldK {
							unwrappedCount++
						}
						addConsts[nAddConsts] = addConstRec{nid: nid, constArg: cArg, newConst: newK}
						nAddConsts++
					}
				}
			}
			if !ok || unwrappedCount == 0 {
				continue
			}
			needNodes := 2 + nAddConsts + nCmpConsts + nEqzUses + nTermUses*2
			if len(f.Nodes)+needNodes >= MaxNodes-8 {
				continue
			}

			// Commit the exact mod-2^32 re-bias! Place new Remat constants in entry
			// block (f.RPO[0]) so def-before-use strictly holds for every block.
			entryID := f.RPO[0]
			if hdrID == entryID {
				continue
			}
			zeroID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
				Op: OpConstI32, Typ: MtI32, Imm64: 0, Remat: true,
				Block: entryID, PhysReg: RegNone, HomeSlot: NoSlot,
			})
			f.Blocks[entryID].Nodes = SlabAppendOne(f.Slab, f.Blocks[entryID].Nodes, zeroID)
			f.PhiInputs[pd.InStart+uint32(preInIdx)].Val = zeroID

			for i := 0; i < nAddConsts; i++ {
				rec := addConsts[i]
				cid := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpConstI32, Typ: MtI32, Imm64: uint64(rec.newConst), Remat: true,
					Block: entryID, PhysReg: RegNone, HomeSlot: NoSlot,
				})
				f.Blocks[entryID].Nodes = SlabAppendOne(f.Slab, f.Blocks[entryID].Nodes, cid)
				if rec.constArg == 0 {
					f.Nodes[rec.nid].Arg0 = cid
				} else {
					f.Nodes[rec.nid].Arg1 = cid
				}
			}
			for i := 0; i < nCmpConsts; i++ {
				rec := cmpConsts[i]
				cid := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpConstI32, Typ: MtI32, Imm64: uint64(rec.newConst), Remat: true,
					Block: entryID, PhysReg: RegNone, HomeSlot: NoSlot,
				})
				f.Blocks[entryID].Nodes = SlabAppendOne(f.Slab, f.Blocks[entryID].Nodes, cid)
				if rec.constArg == 0 {
					f.Nodes[rec.nid].Arg0 = cid
				} else {
					f.Nodes[rec.nid].Arg1 = cid
				}
			}
			for i := 0; i < nEqzUses; i++ {
				eid := eqzUses[i]
				cid := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpConstI32, Typ: MtI32, Imm64: uint64(bias), Remat: true,
					Block: entryID, PhysReg: RegNone, HomeSlot: NoSlot,
				})
				f.Blocks[entryID].Nodes = SlabAppendOne(f.Slab, f.Blocks[entryID].Nodes, cid)
				f.Nodes[eid].Op = OpI32Eq
				f.Nodes[eid].Arg1 = cid
			}
			for i := 0; i < nTermUses; i++ {
				tbid := termUses[i]
				tb := &f.Blocks[tbid]
				condV := tb.TermCond
				cid := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpConstI32, Typ: MtI32, Imm64: uint64(bias), Remat: true,
					Block: tbid, PhysReg: RegNone, HomeSlot: NoSlot,
				})
				cmpID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpI32Ne, Typ: MtI32, Arg0: condV, Arg1: cid, Arg2: NoVal,
					Block: tbid, PhysReg: RegNone, HomeSlot: NoSlot,
				})
				tb.Nodes = SlabAppendOne(f.Slab, tb.Nodes, cid)
				tb.Nodes = SlabAppendOne(f.Slab, tb.Nodes, cmpID)
				tb.TermCond = cmpID
			}
			changed = true
		}
	}
	return changed
}

// elimLoopBoundsChecks eliminates provably redundant in-loop bounds checks
// (e.g. Rust/Zig/Go/MoonBit/Kotlin `if i >=u len { trap }` inside
// `for (i = 0; i != len; i++)` or `while (i <u len)`) by proving `0 <= i <u lim`
// inductively from the loop header/latch and dominating preheader facts.
// Collapsing checked multi-block loops into single-block loops unlocks
// promoteLoopMemScalars, unrollDynamicCountedLoops, SLP, and NEON/AVX2.
func (f *zRareFunc) elimLoopBoundsChecks() bool {
	if !f.HasAnyLoop || len(f.RPO) < 3 || len(f.Phis) == 0 || len(f.Nodes) >= MaxNodes-16 {
		return false
	}
	nBlks := len(f.Blocks)
	nNodes := len(f.Nodes)
	if cap(f.RARPOIdx) < nBlks {
		f.RARPOIdx = SlabMakeNoZero[int](f.Slab, nBlks)
	} else {
		f.RARPOIdx = f.RARPOIdx[:nBlks]
	}
	rpoIdx := f.RARPOIdx
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}
	entryID := f.RPO[0]
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	domIn, domOut := f.buildDomEuler(rpoIdx)
	idom := f.RAIdom
	dominates := func(a, b uint16) bool {
		ia := domIn[a]
		return ia != 0 && ia <= domIn[b] && domOut[b] <= domOut[a]
	}
	isLoopInv := func(v, hdrID uint16) bool {
		if v == NoVal || int(v) >= nNodes {
			return false
		}
		nd := &f.Nodes[v]
		if nd.Dead {
			return false
		}
		return nd.Op.IsConst() || nd.Op == OpParam || (nd.Block != hdrID && dominates(nd.Block, hdrID))
	}
	isConstU32 := func(v uint16) (uint32, bool) {
		if v == NoVal || int(v) >= nNodes {
			return 0, false
		}
		nd := &f.Nodes[v]
		if !nd.Dead && nd.Op == OpConstI32 {
			return uint32(nd.Imm64), true
		}
		return 0, false
	}
	unwrapEqz := func(v uint16, wantTrue bool) (uint16, bool) {
		for depth := 0; depth < 4 && v != NoVal && int(v) < nNodes; depth++ {
			nd := &f.Nodes[v]
			if nd.Dead || nd.Op != OpI32Eqz || nd.Arg0 == NoVal {
				break
			}
			v = nd.Arg0
			wantTrue = !wantTrue
		}
		return v, wantTrue
	}
	intrinsicNonNeg := func(v uint16) bool {
		if v == NoVal || int(v) >= nNodes {
			return false
		}
		nd := &f.Nodes[v]
		if nd.Dead {
			return false
		}
		switch nd.Op {
		case OpConstI32:
			return int32(nd.Imm64) >= 0
		case OpGCV6ArrayLen, OpMemSize:
			return true
		case OpI32And:
			if c, ok := isConstU32(nd.Arg0); ok && c <= 0x7FFFFFFF {
				return true
			}
			if c, ok := isConstU32(nd.Arg1); ok && c <= 0x7FFFFFFF {
				return true
			}
		case OpI32ShrU:
			if c, ok := isConstU32(nd.Arg1); ok && (c&31) >= 1 {
				return true
			}
		}
		return false
	}

	inLoopEpoch := SlabMake[uint32](f.TmpSlab, nBlks)
	var loopGen uint32
	natBlks := SlabCap[uint16](f.TmpSlab, 64)
	var c0Node, c1Node uint16 = NoVal, NoVal
	getConst := func(val bool) uint16 {
		if val {
			if c1Node == NoVal {
				c1Node = uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpConstI32, Typ: MtI32, Imm64: 1, Remat: true,
					Block: entryID, PhysReg: RegNone, HomeSlot: NoSlot,
				})
				f.Blocks[entryID].Nodes = SlabAppendOne(f.Slab, f.Blocks[entryID].Nodes, c1Node)
			}
			return c1Node
		}
		if c0Node == NoVal {
			c0Node = uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
				Op: OpConstI32, Typ: MtI32, Imm64: 0, Remat: true,
				Block: entryID, PhysReg: RegNone, HomeSlot: NoSlot,
			})
			f.Blocks[entryID].Nodes = SlabAppendOne(f.Slab, f.Blocks[entryID].Nodes, c0Node)
		}
		return c0Node
	}

	changed := false
	for _, hdrID := range f.RPO {
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || len(hdr.Phis) == 0 || len(hdr.Preds) != 2 {
			continue
		}
		ri := rpoIdx[hdrID]
		var preID, latchID uint16 = NoBlock, NoBlock
		for _, p := range hdr.Preds {
			pr := rpoIdx[p]
			if pr < 0 {
				continue
			}
			if pr < ri {
				preID = p
			} else {
				latchID = p
			}
		}
		if preID == NoBlock || latchID == NoBlock {
			continue
		}

		// Collect natural loop blocks for (hdrID, latchID); skip single-block loops
		// (nothing inside can have an extra bounds-check branch to eliminate).
		if latchID == hdrID {
			continue
		}
		loopGen++
		inLoopEpoch[hdrID] = loopGen
		inLoopEpoch[latchID] = loopGen
		natBlks = append(natBlks[:0], hdrID, latchID)
		tooBig := false
		for qi := 1; qi < len(natBlks); qi++ {
			cur := natBlks[qi]
			for _, p := range f.Blocks[cur].Preds {
				if rpoIdx[p] < 0 || inLoopEpoch[p] == loopGen {
					continue
				}
				if len(natBlks) >= 128 {
					tooBig = true
					break
				}
				inLoopEpoch[p] = loopGen
				natBlks = append(natBlks, p)
			}
			if tooBig {
				break
			}
		}
		if tooBig || len(natBlks) < 2 {
			continue
		}
		// Require single-entry reducible loop.
		reducible := true
		for _, bid := range natBlks {
			if bid == hdrID {
				continue
			}
			for _, p := range f.Blocks[bid].Preds {
				if rpoIdx[p] >= 0 && inLoopEpoch[p] != loopGen {
					reducible = false
					break
				}
			}
			if !reducible {
				break
			}
		}
		if !reducible {
			continue
		}

		// Quick check: does any block in natBlks other than the loop exit have a TermBranch?
		branchCount := 0
		for _, bid := range natBlks {
			b := &f.Blocks[bid]
			if b.Term == TermBranch && b.TermCond != NoVal && b.Succ0 != b.Succ1 {
				branchCount++
			}
		}
		if branchCount < 2 {
			continue
		}

		// Inspect each i32 linear induction variable Phi in hdr.
		for _, phiNID := range hdr.Phis {
			pnd := &f.Nodes[phiNID]
			if pnd.Dead || pnd.Op != OpPhi || pnd.Typ != MtI32 {
				continue
			}
			pd := &f.Phis[pnd.Arg0]
			if pd.InCount != 2 {
				continue
			}
			var initVal, backVal uint16 = NoVal, NoVal
			for k := uint16(0); k < pd.InCount; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred == preID {
					initVal = inp.Val
				} else if inp.Pred == latchID {
					backVal = inp.Val
				}
			}
			c0, okC0 := isConstU32(initVal)
			if !okC0 || backVal == NoVal || int(backVal) >= nNodes {
				continue
			}
			bn := &f.Nodes[backVal]
			if bn.Dead || bn.Op != OpI32Add {
				continue
			}
			var step uint32
			var varStrideBase uint16 = NoVal
			if bn.Arg0 == phiNID {
				if s, ok := isConstU32(bn.Arg1); ok {
					step = s
				}
			} else if bn.Arg1 == phiNID {
				if s, ok := isConstU32(bn.Arg0); ok {
					step = s
				}
			} else if s, ok := isConstU32(bn.Arg1); ok && s == 1 && bn.Arg0 != NoVal && int(bn.Arg0) < nNodes {
				b0 := &f.Nodes[bn.Arg0]
				if !b0.Dead && b0.Op == OpPhi && inLoopEpoch[b0.Block] == loopGen {
					step = 1
					varStrideBase = bn.Arg0
				}
			} else if s, ok := isConstU32(bn.Arg0); ok && s == 1 && bn.Arg1 != NoVal && int(bn.Arg1) < nNodes {
				b1 := &f.Nodes[bn.Arg1]
				if !b1.Dead && b1.Op == OpPhi && inLoopEpoch[b1.Block] == loopGen {
					step = 1
					varStrideBase = bn.Arg1
				}
			}
			if step == 0 || step > 4096 {
				continue
			}
			isPhiPlusOne := func(v uint16) bool {
				if v == NoVal || int(v) >= nNodes {
					return false
				}
				vn := &f.Nodes[v]
				if vn.Dead || vn.Op != OpI32Add {
					return false
				}
				if vn.Arg0 == phiNID {
					c, ok := isConstU32(vn.Arg1)
					return ok && c == 1
				}
				if vn.Arg1 == phiNID {
					c, ok := isConstU32(vn.Arg0)
					return ok && c == 1
				}
				return false
			}
			isPhiMinusOne := func(v uint16) bool {
				if v == NoVal || int(v) >= nNodes {
					return false
				}
				vn := &f.Nodes[v]
				if vn.Dead {
					return false
				}
				if vn.Op == OpI32Sub && vn.Arg0 == phiNID {
					c, ok := isConstU32(vn.Arg1)
					return ok && c == 1
				}
				if vn.Op == OpI32Add {
					if vn.Arg0 == phiNID {
						c, ok := isConstU32(vn.Arg1)
						return ok && c == 0xFFFFFFFF
					}
					if vn.Arg1 == phiNID {
						c, ok := isConstU32(vn.Arg0)
						return ok && c == 0xFFFFFFFF
					}
				}
				return false
			}

			// Helper: extract (lim, kind) from a branch condition `cv == wantTrue` testing `testV`.
			// kind: 1 = testV != lim, 2 = testV <u lim, 3 = testV <s lim.
			matchBoundCond := func(cv uint16, wantTrue bool, testV uint16) (uint16, int) {
				cv, wantTrue = unwrapEqz(cv, wantTrue)
				if cv == NoVal || int(cv) >= nNodes {
					return NoVal, 0
				}
				cn := &f.Nodes[cv]
				if cn.Dead {
					return NoVal, 0
				}
				op := cn.Op
				a0, a1 := cn.Arg0, cn.Arg1
				if !wantTrue {
					switch op {
					case OpI32Eq:
						op = OpI32Ne
					case OpI32Ne:
						op = OpI32Eq
					case OpI32LtU:
						op = OpI32GeU
					case OpI32GeU:
						op = OpI32LtU
					case OpI32GtU:
						op = OpI32LeU
					case OpI32LeU:
						op = OpI32GtU
					case OpI32LtS:
						op = OpI32GeS
					case OpI32GeS:
						op = OpI32LtS
					case OpI32GtS:
						op = OpI32LeS
					case OpI32LeS:
						op = OpI32GtS
					default:
						return NoVal, 0
					}
				}
				switch op {
				case OpI32Ne:
					if a0 == testV {
						return a1, 1
					}
					if a1 == testV {
						return a0, 1
					}
				case OpI32LtU:
					if a0 == testV {
						return a1, 2
					}
				case OpI32GtU:
					if a1 == testV {
						return a0, 2
					}
				case OpI32LtS:
					if a0 == testV {
						return a1, 3
					}
				case OpI32GtS:
					if a1 == testV {
						return a0, 3
					}
				}
				return NoVal, 0
			}

			// Walk dominator chain above `startBlk` collecting facts about `lim`.
			walkDomFacts := func(startBlk, lim uint16) (c0LtU, nonNeg bool, caps [8]uint16, nCaps int) {
				if c, ok := isConstU32(lim); ok {
					if c0 < c {
						c0LtU = true
					}
					if int32(c) >= 0 {
						nonNeg = true
					}
				} else if intrinsicNonNeg(lim) {
					nonNeg = true
				}
				addCap := func(capV uint16) {
					if capV == lim || !isLoopInv(capV, hdrID) || nCaps >= len(caps) {
						return
					}
					for i := 0; i < nCaps; i++ {
						if caps[i] == capV {
							return
						}
					}
					caps[nCaps] = capV
					nCaps++
				}
				var checkAtom func(v uint16, wantTrue bool, depth int)
				checkAtom = func(v uint16, wantTrue bool, depth int) {
					if depth <= 0 || v == NoVal || int(v) >= nNodes {
						return
					}
					v, wantTrue = unwrapEqz(v, wantTrue)
					if v == NoVal || int(v) >= nNodes {
						return
					}
					nd := &f.Nodes[v]
					if nd.Dead {
						return
					}
					if wantTrue && nd.Op == OpI32And {
						checkAtom(nd.Arg0, true, depth-1)
						checkAtom(nd.Arg1, true, depth-1)
						return
					}
					if !wantTrue && nd.Op == OpI32Or {
						checkAtom(nd.Arg0, false, depth-1)
						checkAtom(nd.Arg1, false, depth-1)
						return
					}
					if wantTrue && v == lim && c0 == 0 {
						c0LtU = true
						return
					}
					op := nd.Op
					a0, a1 := nd.Arg0, nd.Arg1
					if !wantTrue {
						switch op {
						case OpI32Eq:
							op = OpI32Ne
						case OpI32Ne:
							op = OpI32Eq
						case OpI32LtU:
							op = OpI32GeU
						case OpI32GeU:
							op = OpI32LtU
						case OpI32GtU:
							op = OpI32LeU
						case OpI32LeU:
							op = OpI32GtU
						case OpI32LtS:
							op = OpI32GeS
						case OpI32GeS:
							op = OpI32LtS
						case OpI32GtS:
							op = OpI32LeS
						case OpI32LeS:
							op = OpI32GtS
						default:
							return
						}
					}
					switch op {
					case OpI32Ne:
						if c0 == 0 {
							if (a0 == lim && func() bool { c, ok := isConstU32(a1); return ok && c == 0 }()) ||
								(a1 == lim && func() bool { c, ok := isConstU32(a0); return ok && c == 0 }()) {
								c0LtU = true
							}
						}
					case OpI32Eq:
						if a0 == lim {
							addCap(a1)
						} else if a1 == lim {
							addCap(a0)
						}
					case OpI32GtU:
						if a0 == lim {
							if c, ok := isConstU32(a1); ok && c >= c0 {
								c0LtU = true
							}
						} else if a1 == lim {
							addCap(a0)
						}
					case OpI32LtU:
						if a1 == lim {
							if c, ok := isConstU32(a0); ok && c >= c0 {
								c0LtU = true
							}
						} else if a0 == lim {
							addCap(a1)
						}
					case OpI32GeU:
						if a0 == lim {
							if c, ok := isConstU32(a1); ok && c > c0 {
								c0LtU = true
							}
						} else if a1 == lim {
							addCap(a0)
						}
					case OpI32LeU:
						if a1 == lim {
							if c, ok := isConstU32(a0); ok && c > c0 {
								c0LtU = true
							}
						} else if a0 == lim {
							addCap(a1)
						}
					case OpI32GtS:
						if a0 == lim {
							if c, ok := isConstU32(a1); ok && int32(c) >= 0 {
								nonNeg = true
								if int32(c0) >= 0 && c >= c0 {
									c0LtU = true
								}
							}
						} else if a1 == lim && nonNeg {
							addCap(a0)
						}
					case OpI32LtS:
						if a1 == lim {
							if c, ok := isConstU32(a0); ok && int32(c) >= 0 {
								nonNeg = true
								if int32(c0) >= 0 && c >= c0 {
									c0LtU = true
								}
							}
						} else if a0 == lim && nonNeg {
							addCap(a1)
						}
					case OpI32GeS:
						if a0 == lim {
							if c, ok := isConstU32(a1); ok && int32(c) >= 0 {
								nonNeg = true
								if int32(c0) >= 0 && c > c0 {
									c0LtU = true
								}
							}
						} else if a1 == lim && nonNeg {
							addCap(a0)
						}
					case OpI32LeS:
						if a1 == lim {
							if c, ok := isConstU32(a0); ok && int32(c) >= 0 {
								nonNeg = true
								if int32(c0) >= 0 && c > c0 {
									c0LtU = true
								}
							}
						} else if a0 == lim && nonNeg {
							addCap(a1)
						}
					}
				}
				// Also check the loop-entry edge preID -> hdrID directly when preID dominates hdrID.
				if startBlk == hdrID && preID != NoBlock && dominates(preID, hdrID) {
					pb := &f.Blocks[preID]
					if pb.Term == TermBranch && pb.TermCond != NoVal && pb.Succ0 != pb.Succ1 &&
						(pb.Succ0 == hdrID || pb.Succ1 == hdrID) {
						checkAtom(pb.TermCond, pb.Succ0 == hdrID, 3)
					}
				}
				cur := startBlk
				for steps := 0; steps < 32 && cur != entryID; steps++ {
					if len(f.Blocks[cur].Preds) == 1 {
						pred := f.Blocks[cur].Preds[0]
						pb := &f.Blocks[pred]
						if pb.Term == TermBranch && pb.TermCond != NoVal && pb.Succ0 != pb.Succ1 {
							checkAtom(pb.TermCond, pb.Succ0 == cur, 3)
						}
					}
					pid := idom[cur]
					if pid < 0 || pid >= nBlks {
						break
					}
					next := uint16(pid)
					if next == cur {
						break
					}
					cur = next
				}
				return
			}

			var lim uint16 = NoVal
			var proofDom uint16 = NoBlock
			var provedNonNeg bool
			var caps [8]uint16
			nCaps := 0

			// Verify guarded variable-stride base Phi: every incoming path is either
			// phiNID itself or (phiNID + 1) dominated in-loop by a branch proving
			// (phiNID + 1) < candLim (so base + 1 <= candLim cannot wrap).
			edgeProvesInLoopBound := func(startBlk, testV, candLim uint16, kind int) bool {
				matchPhiPlusOneBound := func(cv uint16, wantT bool) bool {
					if cl, k := matchBoundCond(cv, wantT, testV); cl == candLim && k == kind {
						return true
					}
					cv, wantT = unwrapEqz(cv, wantT)
					if cv == NoVal || int(cv) >= nNodes {
						return false
					}
					cn := &f.Nodes[cv]
					if cn.Dead {
						return false
					}
					if isPhiPlusOne(cn.Arg0) {
						if cl, k := matchBoundCond(cv, wantT, cn.Arg0); cl == candLim && k == kind {
							return true
						}
					}
					if isPhiPlusOne(cn.Arg1) {
						if cl, k := matchBoundCond(cv, wantT, cn.Arg1); cl == candLim && k == kind {
							return true
						}
					}
					return false
				}
				cur := startBlk
				for steps := 0; steps < 12 && cur != NoBlock && inLoopEpoch[cur] == loopGen; steps++ {
					cb := &f.Blocks[cur]
					if len(cb.Preds) == 1 {
						pred := cb.Preds[0]
						pb := &f.Blocks[pred]
						if pb.Term == TermBranch && pb.TermCond != NoVal && pb.Succ0 != pb.Succ1 {
							wantT := pb.Succ0 == cur
							if matchPhiPlusOneBound(pb.TermCond, wantT) {
								return true
							}
							// Short-circuit `&&` / `||` Phi: if pb branches on a Phi where
							// only one incoming edge can satisfy `wantT` (all others are
							// constant 0 for wantT, or non-zero for !wantT), step to that pred.
							cv, wt := unwrapEqz(pb.TermCond, wantT)
							if cv != NoVal && int(cv) < nNodes && f.Nodes[cv].Op == OpPhi {
								ppd := &f.Phis[f.Nodes[cv].Arg0]
								var onlyPred uint16 = NoBlock
								okOnly := true
								for k := uint16(0); k < ppd.InCount; k++ {
									pin := f.PhiInputs[ppd.InStart+uint32(k)]
									if c, okC := isConstU32(pin.Val); okC && ((wt && c == 0) || (!wt && c != 0)) {
										continue
									}
									if onlyPred != NoBlock {
										okOnly = false
										break
									}
									onlyPred = pin.Pred
								}
								if okOnly && onlyPred != NoBlock && onlyPred != cur && inLoopEpoch[onlyPred] == loopGen {
									cur = onlyPred
									continue
								}
							}
						}
						if cur == hdrID {
							break
						}
						cur = pred
						continue
					}
					if cur == hdrID {
						break
					}
					pid := idom[cur]
					if pid < 0 || pid >= nBlks {
						break
					}
					next := uint16(pid)
					if next == cur {
						break
					}
					cur = next
				}
				return false
			}
			var verifyVarStride func(v, candLim uint16, kind, depth int) bool
			verifyVarStride = func(v, candLim uint16, kind, depth int) bool {
				if v == phiNID {
					return true
				}
				if depth <= 0 || v == NoVal || int(v) >= nNodes {
					return false
				}
				vn := &f.Nodes[v]
				if vn.Dead || vn.Op != OpPhi || inLoopEpoch[vn.Block] != loopGen {
					return false
				}
				vpd := &f.Phis[vn.Arg0]
				if vpd.InCount == 0 {
					return false
				}
				for k := uint16(0); k < vpd.InCount; k++ {
					inp := f.PhiInputs[vpd.InStart+uint32(k)]
					if inp.Val == phiNID {
						continue
					}
					if isPhiPlusOne(inp.Val) {
						if !edgeProvesInLoopBound(inp.Pred, inp.Val, candLim, kind) {
							return false
						}
						continue
					}
					if !verifyVarStride(inp.Val, candLim, kind, depth-1) {
						return false
					}
				}
				return true
			}

			// Case A: Bottom-tested latch branches back to hdrID on `iNext` vs `lim`.
			lb := &f.Blocks[latchID]
			if lb.Term == TermBranch && lb.TermCond != NoVal && lb.Succ0 != lb.Succ1 &&
				(lb.Succ0 == hdrID || lb.Succ1 == hdrID) {
				wantTrue := lb.Succ0 == hdrID
				candLim, kind := matchBoundCond(lb.TermCond, wantTrue, backVal)
				if candLim != NoVal && isLoopInv(candLim, hdrID) &&
					(varStrideBase == NoVal || ((kind == 2 || kind == 3) && verifyVarStride(varStrideBase, candLim, kind, 4))) {
					c0LtU, nn, cs, nc := walkDomFacts(hdrID, candLim)
					// Also check single-pred edge preID -> hdrID if preID branches to hdrID.
					if !c0LtU && f.Blocks[preID].Term == TermBranch && f.Blocks[preID].Succ0 != f.Blocks[preID].Succ1 {
						// preID -> hdrID: hdrID has 2 preds so walkDomFacts(hdrID) skipped preID's branch;
						// check preID directly if preID dominates hdrID!
						if dominates(preID, hdrID) {
							pb := &f.Blocks[preID]
							wantPre := pb.Succ0 == hdrID
							cLim2, k2 := matchBoundCond(pb.TermCond, wantPre, initVal)
							if cLim2 != candLim {
								// Preheader guard may compare a different OpConstI32(c0) node against candLim.
								cvPre, _ := unwrapEqz(pb.TermCond, wantPre)
								if cvPre != NoVal && int(cvPre) < nNodes {
									pnd := &f.Nodes[cvPre]
									if c, okC := isConstU32(pnd.Arg0); okC && c == c0 {
										cLim2, k2 = matchBoundCond(pb.TermCond, wantPre, pnd.Arg0)
									} else if c, okC := isConstU32(pnd.Arg1); okC && c == c0 {
										cLim2, k2 = matchBoundCond(pb.TermCond, wantPre, pnd.Arg1)
									}
								}
							}
							if cLim2 == candLim && (k2 == 2 || (k2 == 1 && c0 == 0) || (k2 == 3 && int32(c0) >= 0)) {
								c0LtU = true
								if k2 == 3 {
									nn = true
								}
							}
						}
					}
					ok := false
					switch kind {
					case 1: // iNext != lim
						ok = step == 1 && c0LtU
					case 2: // iNext <u lim
						ok = c0LtU
					case 3: // iNext <s lim
						ok = step == 1 && int32(c0) >= 0 && c0LtU && nn
					}
					if ok {
						lim = candLim
						proofDom = hdrID
						provedNonNeg = nn && int32(c0) >= 0
						caps, nCaps = cs, nc
					}
				}
			}

			// Case B: Top-tested header branches into loop body on `i` vs `lim`.
			if lim == NoVal && hdr.Term == TermBranch && hdr.TermCond != NoVal && hdr.Succ0 != hdr.Succ1 {
				in0 := hdr.Succ0 != NoBlock && inLoopEpoch[hdr.Succ0] == loopGen
				in1 := hdr.Succ1 != NoBlock && inLoopEpoch[hdr.Succ1] == loopGen
				if in0 != in1 {
					bodySucc := hdr.Succ0
					wantTrue := true
					if in1 {
						bodySucc = hdr.Succ1
						wantTrue = false
					}
					candLim, kind := matchBoundCond(hdr.TermCond, wantTrue, phiNID)
					if candLim != NoVal && isLoopInv(candLim, hdrID) &&
						(varStrideBase == NoVal || ((kind == 2 || kind == 3) && verifyVarStride(varStrideBase, candLim, kind, 4))) {
						_, nn, cs, nc := walkDomFacts(hdrID, candLim)
						ok := false
						switch kind {
						case 1: // i != lim (starting at 0, step 1 -> 0 <= i <u lim inside body!)
							ok = step == 1 && c0 == 0
						case 2: // i <u lim
							ok = true
						case 3: // i <s lim (starting at c0 >= 0, step 1 -> entering body proves 0 <= c0 <s lim, so lim > 0!)
							if step == 1 && int32(c0) >= 0 {
								ok = true
								nn = true
							}
						}
						if ok {
							lim = candLim
							proofDom = bodySucc
							provedNonNeg = nn && int32(c0) >= 0
							caps, nCaps = cs, nc
						}
					}
				}
			}

			if lim == NoVal || proofDom == NoBlock {
				continue
			}

			// Build list of proven upper bounds: lim + transitive caps.
			var bounds [9]uint16
			bounds[0] = lim
			nBounds := 1
			for ci := 0; ci < nCaps; ci++ {
				bounds[nBounds] = caps[ci]
				nBounds++
			}
			limConst, limIsConst := isConstU32(lim)
			isUpperBound := func(v uint16) bool {
				for bi := 0; bi < nBounds; bi++ {
					if bounds[bi] == v {
						return true
					}
				}
				if limIsConst {
					if c, ok := isConstU32(v); ok && c >= limConst {
						return true
					}
				}
				return false
			}

			isLimMinusOne := func(v uint16) bool {
				if v == NoVal || int(v) >= nNodes {
					return false
				}
				vn := &f.Nodes[v]
				if vn.Dead {
					return false
				}
				if vn.Op == OpI32Sub && vn.Arg0 == lim {
					c, ok := isConstU32(vn.Arg1)
					return ok && c == 1
				}
				if vn.Op == OpI32Add {
					if vn.Arg0 == lim {
						c, ok := isConstU32(vn.Arg1)
						return ok && c == 0xFFFFFFFF
					}
					if vn.Arg1 == lim {
						c, ok := isConstU32(vn.Arg0)
						return ok && c == 0xFFFFFFFF
					}
				}
				if limIsConst && limConst >= 1 {
					c, ok := isConstU32(v)
					return ok && c == limConst-1
				}
				return false
			}
			blkProvesPhiPos := func(bid uint16) bool {
				cur := bid
				for steps := 0; steps < 12 && cur != NoBlock && inLoopEpoch[cur] == loopGen; steps++ {
					cb := &f.Blocks[cur]
					if len(cb.Preds) == 1 {
						pred := cb.Preds[0]
						pb := &f.Blocks[pred]
						if pb.Term == TermBranch && pb.TermCond != NoVal && pb.Succ0 != pb.Succ1 {
							cv, wantTrue := unwrapEqz(pb.TermCond, pb.Succ0 == cur)
							if wantTrue && cv == phiNID {
								return true
							}
							if cv != NoVal && int(cv) < nNodes {
								cn := &f.Nodes[cv]
								if !cn.Dead {
									if wantTrue && cn.Op == OpI32Ne {
										if (cn.Arg0 == phiNID && func() bool { c, ok := isConstU32(cn.Arg1); return ok && c == 0 }()) ||
											(cn.Arg1 == phiNID && func() bool { c, ok := isConstU32(cn.Arg0); return ok && c == 0 }()) {
											return true
										}
									}
									if wantTrue && (cn.Op == OpI32GtS || cn.Op == OpI32GtU) && cn.Arg0 == phiNID {
										if c, ok := isConstU32(cn.Arg1); ok && c == 0 {
											return true
										}
									}
									if !wantTrue && cn.Op == OpI32Eq {
										if (cn.Arg0 == phiNID && func() bool { c, ok := isConstU32(cn.Arg1); return ok && c == 0 }()) ||
											(cn.Arg1 == phiNID && func() bool { c, ok := isConstU32(cn.Arg0); return ok && c == 0 }()) {
											return true
										}
									}
								}
							}
						}
					}
					if cur == hdrID {
						break
					}
					pid := idom[cur]
					if pid < 0 || pid >= nBlks {
						break
					}
					next := uint16(pid)
					if next == cur {
						break
					}
					cur = next
				}
				return false
			}

			// Match phi - k (where 0 <= k <= c0), so 0 <= c0-k <= phi-k < lim-k <= lim.
			phiMinusConst := func(v uint16) (uint32, bool) {
				if v == NoVal || int(v) >= nNodes || c0 == 0 {
					return 0, false
				}
				vn := &f.Nodes[v]
				if vn.Dead {
					return 0, false
				}
				if vn.Op == OpI32Sub && vn.Arg0 == phiNID {
					if k, ok := isConstU32(vn.Arg1); ok && k > 0 && k <= c0 {
						return k, true
					}
				} else if vn.Op == OpI32Add {
					var c uint32
					var ok bool
					if vn.Arg0 == phiNID {
						c, ok = isConstU32(vn.Arg1)
					} else if vn.Arg1 == phiNID {
						c, ok = isConstU32(vn.Arg0)
					}
					if ok && c != 0 {
						k := uint32(0) - c
						if k > 0 && k <= c0 {
							return k, true
						}
					}
				}
				return 0, false
			}
			isUpperBoundShifted := func(v uint16, k uint32) bool {
				if isUpperBound(v) {
					return true
				}
				if limIsConst && limConst >= k {
					if c, ok := isConstU32(v); ok && c >= limConst-k {
						return true
					}
				}
				return false
			}

			var evalKnown func(v, bid uint16, depth int) (val bool, known bool)
			evalKnown = func(v, bid uint16, depth int) (bool, bool) {
				if depth <= 0 || v == NoVal || int(v) >= nNodes {
					return false, false
				}
				nd := &f.Nodes[v]
				if nd.Dead {
					return false, false
				}
				switch nd.Op {
				case OpI32Eqz:
					if bv, ok := evalKnown(nd.Arg0, bid, depth-1); ok {
						return !bv, true
					}
				case OpSelect:
					if cv, ok := evalKnown(nd.Arg2, bid, depth-1); ok {
						chosen := nd.Arg1
						if cv {
							chosen = nd.Arg0
						}
						if c, okC := isConstU32(chosen); okC {
							return c != 0, true
						}
						return evalKnown(chosen, bid, depth-1)
					}
				case OpI32Or:
					v0, k0 := evalKnown(nd.Arg0, bid, depth-1)
					if k0 && v0 {
						return true, true
					}
					v1, k1 := evalKnown(nd.Arg1, bid, depth-1)
					if k1 && v1 {
						return true, true
					}
					if k0 && k1 {
						return false, true
					}
				case OpI32And:
					v0, k0 := evalKnown(nd.Arg0, bid, depth-1)
					if k0 && !v0 {
						return false, true
					}
					v1, k1 := evalKnown(nd.Arg1, bid, depth-1)
					if k1 && !v1 {
						return false, true
					}
					if k0 && k1 {
						return true, true
					}
				case OpI32LtU:
					if nd.Arg0 == phiNID && isUpperBound(nd.Arg1) {
						return true, true
					}
					if k, ok := phiMinusConst(nd.Arg0); ok && isUpperBoundShifted(nd.Arg1, k) {
						return true, true
					}
				case OpI32GeU:
					if nd.Arg0 == phiNID && isUpperBound(nd.Arg1) {
						return false, true
					}
					if k, ok := phiMinusConst(nd.Arg0); ok && isUpperBoundShifted(nd.Arg1, k) {
						return false, true
					}
				case OpI32GtU:
					if nd.Arg1 == phiNID && isUpperBound(nd.Arg0) {
						return true, true
					}
					if k, ok := phiMinusConst(nd.Arg1); ok && isUpperBoundShifted(nd.Arg0, k) {
						return true, true
					}
				case OpI32LeU:
					if nd.Arg1 == phiNID && isUpperBound(nd.Arg0) {
						return false, true
					}
					if k, ok := phiMinusConst(nd.Arg1); ok && isUpperBoundShifted(nd.Arg0, k) {
						return false, true
					}
				case OpI32Eq:
					if (nd.Arg0 == phiNID && isUpperBound(nd.Arg1)) || (nd.Arg1 == phiNID && isUpperBound(nd.Arg0)) {
						return false, true
					}
				case OpI32Ne:
					if (nd.Arg0 == phiNID && isUpperBound(nd.Arg1)) || (nd.Arg1 == phiNID && isUpperBound(nd.Arg0)) {
						return true, true
					}
				case OpI32LtS:
					if provedNonNeg {
						if nd.Arg0 == phiNID {
							if nd.Arg1 == lim || (limIsConst && func() bool { c, ok := isConstU32(nd.Arg1); return ok && int32(c) >= 0 && c >= limConst }()) {
								return true, true
							}
							if c, ok := isConstU32(nd.Arg1); ok && int32(c) <= 0 {
								return false, true
							}
						}
						if isPhiPlusOne(nd.Arg0) {
							if c, ok := isConstU32(nd.Arg1); ok && int32(c) <= 0 {
								return false, true
							}
						}
						if isPhiMinusOne(nd.Arg0) && blkProvesPhiPos(bid) {
							if c, ok := isConstU32(nd.Arg1); ok && int32(c) <= 0 {
								return false, true
							}
						}
						if isLimMinusOne(nd.Arg0) && nd.Arg1 == phiNID {
							return false, true
						}
						if k, ok := phiMinusConst(nd.Arg0); ok {
							if c, okC := isConstU32(nd.Arg1); okC {
								if int32(c) <= int32(c0-k) {
									return false, true
								}
								if limIsConst && int32(c) >= 0 && c >= limConst-k {
									return true, true
								}
							} else if nd.Arg1 == lim {
								return true, true
							}
						}
					}
				case OpI32GeS:
					if provedNonNeg {
						if nd.Arg0 == phiNID {
							if nd.Arg1 == lim || (limIsConst && func() bool { c, ok := isConstU32(nd.Arg1); return ok && int32(c) >= 0 && c >= limConst }()) {
								return false, true
							}
							if c, ok := isConstU32(nd.Arg1); ok && int32(c) <= 0 {
								return true, true
							}
						}
						if isPhiPlusOne(nd.Arg0) {
							if c, ok := isConstU32(nd.Arg1); ok && int32(c) <= 0 {
								return true, true
							}
						}
						if isPhiMinusOne(nd.Arg0) && blkProvesPhiPos(bid) {
							if c, ok := isConstU32(nd.Arg1); ok && int32(c) <= 0 {
								return true, true
							}
						}
						if isLimMinusOne(nd.Arg0) && nd.Arg1 == phiNID {
							return true, true
						}
						if k, ok := phiMinusConst(nd.Arg0); ok {
							if c, okC := isConstU32(nd.Arg1); okC {
								if int32(c) <= int32(c0-k) {
									return true, true
								}
								if limIsConst && int32(c) >= 0 && c >= limConst-k {
									return false, true
								}
							} else if nd.Arg1 == lim {
								return false, true
							}
						}
					}
				case OpI32GtS:
					if provedNonNeg {
						if nd.Arg1 == phiNID {
							if nd.Arg0 == lim || (limIsConst && func() bool { c, ok := isConstU32(nd.Arg0); return ok && int32(c) >= 0 && c >= limConst }()) {
								return true, true
							}
						}
						if nd.Arg0 == phiNID && isLimMinusOne(nd.Arg1) {
							return false, true
						}
					}
				case OpI32LeS:
					if provedNonNeg {
						if nd.Arg1 == phiNID {
							if nd.Arg0 == lim || (limIsConst && func() bool { c, ok := isConstU32(nd.Arg0); return ok && int32(c) >= 0 && c >= limConst }()) {
								return false, true
							}
						}
						if nd.Arg0 == phiNID && isLimMinusOne(nd.Arg1) {
							return true, true
						}
						if isPhiMinusOne(nd.Arg0) && isLimMinusOne(nd.Arg1) && blkProvesPhiPos(bid) {
							return true, true
						}
					}
				}
				return false, false
			}

			// Fold provably constant branches (and simplify partial OpI32Or/OpI32And
			// branch conditions like `i >=u lenA || otherCheck` -> `otherCheck`) in
			// every loop block dominated by proofDom.
			for _, bid := range natBlks {
				if !dominates(proofDom, bid) {
					continue
				}
				b := &f.Blocks[bid]
				if b.Term != TermBranch || b.TermCond == NoVal || b.Succ0 == b.Succ1 {
					continue
				}
				if bv, ok := evalKnown(b.TermCond, bid, 4); ok {
					b.TermCond = getConst(bv)
					changed = true
					continue
				}
				// Partial simplification of top-level Or/And branch conditions.
				cn := &f.Nodes[b.TermCond]
				if !cn.Dead && cn.Op == OpI32Or {
					if v0, k0 := evalKnown(cn.Arg0, bid, 3); k0 && !v0 {
						b.TermCond = cn.Arg1
						changed = true
					} else if v1, k1 := evalKnown(cn.Arg1, bid, 3); k1 && !v1 {
						b.TermCond = cn.Arg0
						changed = true
					}
				} else if !cn.Dead && cn.Op == OpI32And {
					if v0, k0 := evalKnown(cn.Arg0, bid, 3); k0 && v0 {
						b.TermCond = cn.Arg1
						changed = true
					} else if v1, k1 := evalKnown(cn.Arg1, bid, 3); k1 && v1 {
						b.TermCond = cn.Arg0
						changed = true
					}
				}
			}
		}
	}
	return changed
}

// lowerTwoTargetBrTables lowers any TermBrTable with <= 2 distinct targets
// into a direct TermJump or conditional TermBranch.
