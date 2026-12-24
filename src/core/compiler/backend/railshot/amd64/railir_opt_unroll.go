// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

type smallInnerLoop struct {
	hdrID, b1ID, latchID, e0ID, e1ID uint16
	hSuccIsB1, latchSucc0Back        bool
}

func (lp smallInnerLoop) contains(bid uint16) bool {
	return bid == lp.hdrID || (lp.b1ID != railIRNoBlock && bid == lp.b1ID)
}

type loopUnrollPhi struct {
	phiID   uint16
	backVal uint16
}

type loopExitPhiPlan struct {
	origVal  uint16
	exitBlk  uint16
	origPred uint16
	inputs   []irPhiInput
	newPhiID uint16
}

type loopExistPhiPatch struct {
	phiNID   uint16
	origVal  uint16
	origPred uint16
	isE1     bool
	inputs   []irPhiInput
}

func (f *irFunc) buildRPOIndex() ([]int, []uint16) {
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, len(f.blocks))
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}
	rpoSnap := irArenaMakeNoZero[uint16](f.tmpArena, len(f.rpo))
	copy(rpoSnap, f.rpo)
	return rpoIdx, rpoSnap
}

// matchSmallInnerLoop matches a 1-block [H] or 2-block [H, B1] natural inner loop
// with a unique latch backedge and strictly forward entry predecessors.
func (f *irFunc) matchSmallInnerLoop(hdrID uint16, maxPhis int, rpoIdx []int) (smallInnerLoop, bool) {
	var lp smallInnerLoop
	if int(hdrID) >= len(f.blocks) {
		return lp, false
	}
	hdr := &f.blocks[hdrID]
	if !hdr.isLoopHdr || hdr.term != irTermBranch || hdr.termCond == railIRNoVal ||
		hdr.succ0 == railIRNoBlock || hdr.succ1 == railIRNoBlock || hdr.succ0 == hdr.succ1 ||
		len(hdr.phis) == 0 {
		return lp, false
	}
	livePhis := 0
	for _, pnid := range hdr.phis {
		if !f.nodes[pnid].dead {
			livePhis++
		}
	}
	if livePhis == 0 || livePhis > maxPhis {
		return lp, false
	}
	lp = smallInnerLoop{
		hdrID: hdrID, b1ID: railIRNoBlock, latchID: railIRNoBlock,
		e0ID: railIRNoBlock, e1ID: railIRNoBlock,
	}
	if hdr.succ0 == hdrID || hdr.succ1 == hdrID {
		lp.latchID = hdrID
		if hdr.succ0 == hdrID {
			lp.latchSucc0Back, lp.e1ID = true, hdr.succ1
		} else {
			lp.e1ID = hdr.succ0
		}
	} else {
		tryB1 := func(cand, other uint16, isSucc0 bool) bool {
			cb := &f.blocks[cand]
			if cand == hdrID || cb.isLoopHdr || cb.loopDepth != hdr.loopDepth || len(cb.phis) != 0 ||
				len(cb.preds) != 1 || cb.preds[0] != hdrID || cb.term != irTermBranch || cb.termCond == railIRNoVal ||
				cb.succ0 == railIRNoBlock || cb.succ1 == railIRNoBlock || cb.succ0 == cb.succ1 {
				return false
			}
			if cb.succ0 == hdrID && cb.succ1 != hdrID && cb.succ1 != cand && cb.succ1 != other {
				lp.b1ID, lp.latchID, lp.hSuccIsB1, lp.e0ID, lp.e1ID, lp.latchSucc0Back = cand, cand, isSucc0, other, cb.succ1, true
				return true
			}
			if cb.succ1 == hdrID && cb.succ0 != hdrID && cb.succ0 != cand && cb.succ0 != other {
				lp.b1ID, lp.latchID, lp.hSuccIsB1, lp.e0ID, lp.e1ID, lp.latchSucc0Back = cand, cand, isSucc0, other, cb.succ0, false
				return true
			}
			return false
		}
		if !tryB1(hdr.succ0, hdr.succ1, true) && !tryB1(hdr.succ1, hdr.succ0, false) {
			return lp, false
		}
	}
	if lp.latchID == railIRNoBlock || lp.e1ID == railIRNoBlock {
		return lp, false
	}
	backPreds, entryPreds := 0, 0
	for _, p := range hdr.preds {
		if p == lp.latchID {
			backPreds++
		} else if int(p) < len(rpoIdx) && rpoIdx[p] >= 0 && rpoIdx[p] < rpoIdx[hdrID] {
			entryPreds++
		} else {
			return lp, false
		}
	}
	if backPreds != 1 || entryPreds == 0 {
		return lp, false
	}
	return lp, true
}

func (f *irFunc) collectLoopHeaderPhis(hdrID, latchID uint16) ([]loopUnrollPhi, bool) {
	hdr := &f.blocks[hdrID]
	phis := make([]loopUnrollPhi, 0, len(hdr.phis))
	for _, pnid := range hdr.phis {
		if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
			continue
		}
		p := &f.phis[f.nodes[pnid].arg0]
		backV := railIRNoVal
		for k := uint16(0); k < p.inCount; k++ {
			inp := f.phiInputs[p.inStart+uint32(k)]
			if inp.pred == latchID {
				backV = inp.val
				break
			}
		}
		if backV == railIRNoVal {
			return nil, false
		}
		phis = append(phis, loopUnrollPhi{phiID: pnid, backVal: backV})
	}
	return phis, len(phis) > 0
}

func (f *irFunc) collectLoopDirectUses(lp smallInnerLoop, isInLoopDef func(uint16) bool) map[uint16]map[uint16]bool {
	var directUseBlks map[uint16]map[uint16]bool
	addDirectUse := func(v, useBlk uint16) {
		if !isInLoopDef(v) {
			return
		}
		if directUseBlks == nil {
			directUseBlks = make(map[uint16]map[uint16]bool, 4)
		}
		m := directUseBlks[v]
		if m == nil {
			m = make(map[uint16]bool, 2)
			directUseBlks[v] = m
		}
		m[useBlk] = true
	}
	for _, bid := range f.rpo {
		if lp.contains(bid) {
			continue
		}
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			addDirectUse(b.termCond, bid)
		}
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if !isInLoopDef(inp.val) {
					continue
				}
				if (bid == lp.e1ID && inp.pred == lp.latchID) || (lp.e0ID != railIRNoBlock && bid == lp.e0ID && inp.pred == lp.hdrID) {
					continue
				}
				addDirectUse(inp.val, inp.pred)
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			args, n, extra := f.nodeArgs(nd)
			if extra != nil {
				for _, v := range extra {
					addDirectUse(v, bid)
				}
			} else {
				for i := 0; i < n; i++ {
					addDirectUse(args[i], bid)
				}
			}
		}
	}
	return directUseBlks
}

func (f *irFunc) collectLoopExistPhiPatches(lp smallInnerLoop) []loopExistPhiPatch {
	var patches []loopExistPhiPatch
	collect := func(exitBlk, origPred uint16, isE1 bool) {
		if exitBlk == railIRNoBlock {
			return
		}
		for _, pnid := range f.blocks[exitBlk].phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if inp.pred == origPred {
					patches = append(patches, loopExistPhiPatch{
						phiNID: pnid, origVal: inp.val, origPred: origPred, isE1: isE1,
					})
					break
				}
			}
		}
	}
	collect(lp.e1ID, lp.latchID, true)
	collect(lp.e0ID, lp.hdrID, false)
	return patches
}

func (f *irFunc) finalizeUnrolledLoop(
	lp smallInnerLoop,
	lastLatch uint16,
	phis []loopUnrollPhi,
	curOf func(uint16) uint16,
	existPatches []loopExistPhiPatch,
	replaceOldE1 bool,
	newExitPhis []loopExitPhiPlan,
	clonedBlks map[uint16]bool,
) {
	hdr := &f.blocks[lp.hdrID]
	for i, p := range hdr.preds {
		if p == lp.latchID {
			hdr.preds[i] = lastLatch
		}
	}
	for bi := range f.blocks {
		le := f.blocks[bi].loopEndBlk
		if le == lp.latchID || (lp.b1ID != railIRNoBlock && le == lp.hdrID) {
			f.blocks[bi].loopEndBlk = lastLatch
		}
	}
	for _, up := range phis {
		p := &f.phis[f.nodes[up.phiID].arg0]
		for k := uint16(0); k < p.inCount; k++ {
			inp := &f.phiInputs[p.inStart+uint32(k)]
			if inp.pred == lp.latchID {
				inp.pred = lastLatch
				inp.val = curOf(up.backVal)
			}
		}
	}
	for _, ep := range existPatches {
		if len(ep.inputs) == 0 {
			continue
		}
		p := &f.phis[f.nodes[ep.phiNID].arg0]
		newStart := uint32(len(f.phiInputs))
		for k := uint16(0); k < p.inCount; k++ {
			inp := f.phiInputs[p.inStart+uint32(k)]
			if replaceOldE1 && ep.isE1 && inp.pred == lp.latchID {
				continue
			}
			f.phiInputs = append(f.phiInputs, inp)
		}
		f.phiInputs = append(f.phiInputs, ep.inputs...)
		p.inStart = newStart
		p.inCount = uint16(uint32(len(f.phiInputs)) - newStart)
	}
	if len(newExitPhis) == 0 {
		return
	}
	rewriteMap := make(map[uint16]uint16, len(newExitPhis))
	for pi := range newExitPhis {
		np := &newExitPhis[pi]
		inStart := uint32(len(f.phiInputs))
		f.phiInputs = append(f.phiInputs, np.inputs...)
		phiIdx := uint16(len(f.phis))
		phiNID := uint16(len(f.nodes))
		f.phis = append(f.phis, irPhiDesc{
			valID:   phiNID,
			local:   0xFFFF,
			typ:     f.nodes[np.origVal].typ,
			block:   np.exitBlk,
			inStart: inStart,
			inCount: uint16(len(np.inputs)),
			inCap:   uint16(len(np.inputs)),
		})
		f.nodes = append(f.nodes, irNode{
			op: irPhi, typ: f.nodes[np.origVal].typ, arg0: phiIdx, block: np.exitBlk,
			physReg: regNone, homeSlot: railIRNoSlot,
		})
		f.blocks[np.exitBlk].phis = append(f.blocks[np.exitBlk].phis, phiNID)
		np.newPhiID = phiNID
		rewriteMap[np.origVal] = phiNID
	}
	subOut := func(v uint16) uint16 {
		if nv, ok := rewriteMap[v]; ok {
			return nv
		}
		return v
	}
	for _, bid := range f.rpo {
		if lp.contains(bid) || clonedBlks[bid] {
			continue
		}
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			b.termCond = subOut(b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			f.remapNodeArgs(nd, subOut)
		}
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inp := &f.phiInputs[p.inStart+uint32(k)]
				if lp.contains(inp.pred) || clonedBlks[inp.pred] {
					continue
				}
				inp.val = subOut(inp.val)
			}
		}
	}
}

// 1- or 2-block call-free natural inner loops (<= 20 live non-const nodes)
// without inserting speculative code or trampolines. This halves taken backedge
// branches and separates exit branch PCs for better branch prediction.
func (f *irFunc) unrollSmallInnerLoops(factor int) bool {
	if factor < 2 || len(f.blocks) < 2 || len(f.rpo) < 2 || len(f.nodes) >= railIRMaxNodes-128 {
		return false
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	rpoIdx, rpoSnap := f.buildRPOIndex()
	var inLoopEpoch []uint32
	var loopEpoch uint32
	unrolledAny := false

	for _, hdrID := range rpoSnap {
		if f.isSIMDArrayVectorizable(hdrID) || f.isSIMDConstFillLoop(hdrID) || f.isSIMDCopyLoop(hdrID) || f.isSIMDReduceLoop(hdrID) || f.isSIMDReduceDAGLoop(hdrID) || f.isSIMDMapLoop(hdrID) {
			continue
		}
		lp, ok := f.matchSmallInnerLoop(hdrID, 6, rpoIdx)
		if !ok {
			continue
		}
		hdr := &f.blocks[hdrID]
		loopBlks := make([]uint16, 0, 2)
		loopBlks = append(loopBlks, hdrID)
		if lp.b1ID != railIRNoBlock {
			loopBlks = append(loopBlks, lp.b1ID)
		}
		liveBody, totalNodes := 0, 0
		okBody := true
		for _, bid := range loopBlks {
			b := &f.blocks[bid]
			totalNodes += len(b.nodes)
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect, irMemGrow, irMemCopy, irMemFill, irUnreachable, irSpillGap, irReloadGap, irParam, irPhi:
					okBody = false
				}
				if !okBody {
					break
				}
				if !nd.op.isConst() {
					liveBody++
					if liveBody > 32 {
						okBody = false
						break
					}
				}
			}
			if !okBody {
				break
			}
		}
		if !okBody || liveBody == 0 {
			continue
		}
		phis, okPhis := f.collectLoopHeaderPhis(hdrID, lp.latchID)
		if !okPhis {
			continue
		}
		effFactor := factor
		if effFactor > 4 && (liveBody > 16 || len(phis) > 2) {
			effFactor = 4
		}
		if effFactor > 2 && (liveBody > 20 || len(phis) > 3) {
			effFactor = 2
		}
		if len(f.nodes)+effFactor*(totalNodes+len(phis)+8)+32 >= railIRMaxNodes ||
			len(f.blocks)+effFactor*len(loopBlks)+4 >= railIRMaxBlocks {
			continue
		}

		if cap(inLoopEpoch) < len(f.nodes) {
			inLoopEpoch = irArenaMake[uint32](f.tmpArena, len(f.nodes)+256)
			loopEpoch = 0
		} else {
			prevLen := len(inLoopEpoch)
			inLoopEpoch = inLoopEpoch[:len(f.nodes)]
			if loopEpoch == 0 {
				clear(inLoopEpoch)
			} else if len(inLoopEpoch) > prevLen {
				clear(inLoopEpoch[prevLen:])
			}
		}
		loopEpoch++
		var inLoopDefList []uint16
		markInLoop := func(v uint16) {
			if int(v) < len(inLoopEpoch) && inLoopEpoch[v] != loopEpoch {
				inLoopEpoch[v] = loopEpoch
				inLoopDefList = append(inLoopDefList, v)
			}
		}
		for _, up := range phis {
			markInLoop(up.phiID)
		}
		for _, nid := range hdr.nodes {
			if !f.nodes[nid].dead && !f.nodes[nid].op.isConst() {
				markInLoop(nid)
			}
		}
		if lp.b1ID != railIRNoBlock {
			for _, nid := range f.blocks[lp.b1ID].nodes {
				if !f.nodes[nid].dead {
					markInLoop(nid)
				}
			}
		}
		directUseBlks := f.collectLoopDirectUses(lp, func(v uint16) bool {
			return v != railIRNoVal && int(v) < len(inLoopEpoch) && inLoopEpoch[v] == loopEpoch
		})

		domByExit := func(exitBlk uint16, useBlks map[uint16]bool) bool {
			if len(f.blocks[exitBlk].preds) != 1 {
				return false
			}
			if len(useBlks) == 1 && useBlks[exitBlk] {
				return true
			}
			if exitBlk == 0 {
				return false
			}
			vMark := f.tmpArena.Mark()
			vis := irArenaMake[bool](f.tmpArena, len(f.blocks))
			q := irArenaCap[uint16](f.tmpArena, len(f.blocks))
			defer f.tmpArena.Rewind(vMark)
			q = append(q, 0)
			vis[0] = true
			for len(q) > 0 {
				cur := q[0]
				q = q[1:]
				if useBlks[cur] {
					return false
				}
				cb := &f.blocks[cur]
				push := func(s uint16) {
					if s != railIRNoBlock && s != exitBlk && int(s) < len(vis) && !vis[s] {
						vis[s] = true
						q = append(q, s)
					}
				}
				switch cb.term {
				case irTermJump:
					push(cb.succ0)
				case irTermBranch:
					push(cb.succ0)
					push(cb.succ1)
				case irTermBrTable:
					push(cb.succ0)
					for ti := uint32(0); ti < cb.tableCount; ti++ {
						push(f.tableTargets[cb.tableStart+ti])
					}
				}
			}
			return true
		}

		var newExitPhis []loopExitPhiPlan
		okEscape := true
		for v, ublks := range directUseBlks {
			var chosenExit, chosenPred uint16 = railIRNoBlock, railIRNoBlock
			if lp.e0ID != railIRNoBlock && domByExit(lp.e0ID, ublks) {
				chosenExit, chosenPred = lp.e0ID, hdrID
			} else if domByExit(lp.e1ID, ublks) {
				chosenExit, chosenPred = lp.e1ID, lp.latchID
			} else {
				okEscape = false
				break
			}
			newExitPhis = append(newExitPhis, loopExitPhiPlan{
				origVal: v, exitBlk: chosenExit, origPred: chosenPred,
				inputs: []irPhiInput{{pred: chosenPred, val: v}},
			})
		}
		if !okEscape || len(f.nodes)+effFactor*(totalNodes+len(hdr.phis)+8)+len(newExitPhis)+16 >= railIRMaxNodes {
			continue
		}

		origHNodes := irArenaMakeNoZero[uint16](f.tmpArena, len(f.blocks[hdrID].nodes))
		copy(origHNodes, f.blocks[hdrID].nodes)
		var origB1Nodes []uint16
		if lp.b1ID != railIRNoBlock {
			origB1Nodes = irArenaMakeNoZero[uint16](f.tmpArena, len(f.blocks[lp.b1ID].nodes))
			copy(origB1Nodes, f.blocks[lp.b1ID].nodes)
		}
		existPatches := f.collectLoopExistPhiPatches(lp)

		origN := len(f.nodes)
		uMapMark := f.tmpArena.Mark()
		curValArr := irArenaMakeNoZero[uint16](f.tmpArena, origN)
		curValEpoch := irArenaMake[uint32](f.tmpArena, origN)
		const curEp uint32 = 1
		for _, v := range inLoopDefList {
			if int(v) < origN {
				curValEpoch[v] = curEp
				curValArr[v] = v
			}
		}
		curOf := func(v uint16) uint16 {
			if int(v) < origN && curValEpoch[v] == curEp {
				return curValArr[v]
			}
			return v
		}
		cloneValArr := irArenaMakeNoZero[uint16](f.tmpArena, origN)
		cloneEpoch := irArenaMake[uint32](f.tmpArena, origN)
		var curCloneEp uint32
		prevLatch := lp.latchID
		clonedBlks := make(map[uint16]bool, (effFactor-1)*len(loopBlks))

		for k := 1; k < effFactor; k++ {
			hkID := uint16(len(f.blocks))
			hkPreds := irArenaCap[uint16](f.arena, 2)
			hkPreds = append(hkPreds, prevLatch)
			hkNodes := irArenaCap[uint16](f.arena, max(8, len(origHNodes)))
			f.blocks = append(f.blocks, irBlock{
				id: hkID, loopDepth: f.blocks[hdrID].loopDepth,
				loopEndBlk: railIRNoBlock, succ0: railIRNoBlock, succ1: railIRNoBlock,
				termCond: railIRNoVal, preds: hkPreds, nodes: hkNodes,
			})
			clonedBlks[hkID] = true

			b1kID := railIRNoBlock
			if lp.b1ID != railIRNoBlock {
				b1kID = uint16(len(f.blocks))
				b1Preds := irArenaCap[uint16](f.arena, 2)
				b1Preds = append(b1Preds, hkID)
				b1Nodes := irArenaCap[uint16](f.arena, max(8, len(origB1Nodes)))
				f.blocks = append(f.blocks, irBlock{
					id: b1kID, loopDepth: f.blocks[hdrID].loopDepth,
					loopEndBlk: railIRNoBlock, succ0: railIRNoBlock, succ1: railIRNoBlock,
					termCond: railIRNoVal, preds: b1Preds, nodes: b1Nodes,
				})
				clonedBlks[b1kID] = true
			}

			curCloneEp++
			for _, up := range phis {
				if int(up.phiID) < origN {
					cloneEpoch[up.phiID] = curCloneEp
					cloneValArr[up.phiID] = curOf(up.backVal)
				}
			}
			mapV := func(v uint16) uint16 {
				if int(v) < origN && cloneEpoch[v] == curCloneEp {
					return cloneValArr[v]
				}
				return v
			}
			cloneNodesInto := func(srcNodes []uint16, dstBlk uint16, cloneConsts bool) {
				for _, nid := range srcNodes {
					orig := f.nodes[nid]
					if orig.dead {
						continue
					}
					if orig.op.isConst() && !cloneConsts {
						if int(nid) < origN {
							cloneEpoch[nid] = curCloneEp
							cloneValArr[nid] = nid
						}
						continue
					}
					c := orig
					c.block, c.physReg, c.homeSlot = dstBlk, regNone, railIRNoSlot
					newID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, c)
					f.remapNodeArgs(&f.nodes[newID], mapV)
					f.blocks[dstBlk].nodes = append(f.blocks[dstBlk].nodes, newID)
					if int(nid) < origN {
						cloneEpoch[nid] = curCloneEp
						cloneValArr[nid] = newID
					}
				}
			}

			cloneNodesInto(origHNodes, hkID, false)
			hk := &f.blocks[hkID]
			hk.term, hk.termCond = irTermBranch, mapV(f.blocks[hdrID].termCond)
			var latchK uint16
			if lp.b1ID == railIRNoBlock {
				latchK = hkID
				if lp.latchSucc0Back {
					hk.succ0, hk.succ1 = hdrID, lp.e1ID
				} else {
					hk.succ0, hk.succ1 = lp.e1ID, hdrID
				}
				f.blocks[lp.e1ID].preds = append(f.blocks[lp.e1ID].preds, hkID)
			} else {
				latchK = b1kID
				if lp.hSuccIsB1 {
					hk.succ0, hk.succ1 = b1kID, lp.e0ID
				} else {
					hk.succ0, hk.succ1 = lp.e0ID, b1kID
				}
				f.blocks[lp.e0ID].preds = append(f.blocks[lp.e0ID].preds, hkID)

				cloneNodesInto(origB1Nodes, b1kID, true)
				b1k := &f.blocks[b1kID]
				b1k.term, b1k.termCond = irTermBranch, mapV(f.blocks[lp.b1ID].termCond)
				if lp.latchSucc0Back {
					b1k.succ0, b1k.succ1 = hdrID, lp.e1ID
				} else {
					b1k.succ0, b1k.succ1 = lp.e1ID, hdrID
				}
				f.blocks[lp.e1ID].preds = append(f.blocks[lp.e1ID].preds, b1kID)
			}

			pl := &f.blocks[prevLatch]
			if lp.latchSucc0Back {
				pl.succ0 = hkID
			} else {
				pl.succ1 = hkID
			}

			for pi := range existPatches {
				ep := &existPatches[pi]
				clonedPred := hkID
				if ep.origPred == lp.latchID {
					clonedPred = latchK
				}
				ep.inputs = append(ep.inputs, irPhiInput{pred: clonedPred, val: mapV(ep.origVal)})
			}
			for pi := range newExitPhis {
				np := &newExitPhis[pi]
				clonedPred := hkID
				if np.origPred == lp.latchID {
					clonedPred = latchK
				}
				np.inputs = append(np.inputs, irPhiInput{pred: clonedPred, val: mapV(np.origVal)})
			}

			for _, v := range inLoopDefList {
				if int(v) < origN && cloneEpoch[v] == curCloneEp {
					curValEpoch[v] = curEp
					curValArr[v] = cloneValArr[v]
				}
			}
			prevLatch = latchK
		}

		f.finalizeUnrolledLoop(lp, prevLatch, phis, curOf, existPatches, false, newExitPhis, clonedBlks)
		f.tmpArena.Rewind(uMapMark)
		f.computeRPO()
		rpoIdx, _ = f.buildRPOIndex()
		unrolledAny = true
	}
	return unrolledAny
}

// scheduleTermCondEarly hoists the pure dependency cone of a loop block's
// branch condition ahead of independent pure instructions in the same block.
// Because a downward-closed pure dependency cone has no dependencies on nodes
// outside the cone, moving it before independent pure work is always valid and
// hides branch-condition latency (e.g. SIMD bitmask reductions) behind sibling work.
