// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import "math/bits"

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
	return f.collectLoopDirectUsesInBlks(lp, isInLoopDef, f.rpo)
}

func (f *irFunc) collectLoopDirectUsesInBlks(lp smallInnerLoop, isInLoopDef func(uint16) bool, blks []uint16) map[uint16]map[uint16]bool {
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
	for _, bid := range blks {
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
			f.forEachNodeUse(nd, func(v uint16) { addDirectUse(v, bid) })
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
	f.finalizeUnrolledLoopInBlks(lp, lastLatch, phis, curOf, existPatches, replaceOldE1, newExitPhis, clonedBlks, f.rpo, nil)
}

func (f *irFunc) finalizeUnrolledLoopInBlks(
	lp smallInnerLoop,
	lastLatch uint16,
	phis []loopUnrollPhi,
	curOf func(uint16) uint16,
	existPatches []loopExistPhiPatch,
	replaceOldE1 bool,
	newExitPhis []loopExitPhiPlan,
	clonedBlks map[uint16]bool,
	rewriteBlks []uint16,
	outUses *irOutUseIndex,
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
	for _, bid := range rewriteBlks {
		if lp.contains(bid) || clonedBlks[bid] {
			continue
		}
		subAndTrack := func(v uint16) uint16 {
			if nv, ok := rewriteMap[v]; ok {
				if outUses != nil {
					outUses.addExtra(nv, bid)
				}
				return nv
			}
			return v
		}
		_ = subOut
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			b.termCond = subAndTrack(b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			f.remapNodeArgs(nd, subAndTrack)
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
				inp.val = subAndTrack(inp.val)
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
	var outUses irOutUseIndex
	var domIn, domOut []int32
	var clonedDomProxy map[uint16]uint16
	lazyBuilt := false
	origNBlocks := len(f.blocks)
	var useBlkEpoch []uint32
	var curUseEp uint32
	candBlks := irArenaCap[uint16](f.tmpArena, 16)
	unrolledAny := false

	for _, hdrID := range rpoSnap {
		if !f.blocks[hdrID].isLoopHdr {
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
		hasMemOp := false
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
				case irLoad, irStore:
					hasMemOp = true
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
		// Skip unrolling memory-free serial FP-compare loops (e.g. angle-wrapping
		// `while (a > pi) a -= 2*pi`): serial FP recurrences have zero ILP and
		// unrolling bloats code size / destroys I-cache locality.
		if !hasMemOp && len(phis) == 1 && f.nodes[phis[0].phiID].typ.isFloat() {
			if tc := f.blocks[lp.latchID].termCond; tc != railIRNoVal {
				op := f.nodes[tc].op
				if (op >= irF32Eq && op <= irF32Ge) || (op >= irF64Eq && op <= irF64Ge) {
					continue
				}
			}
		}
		if hasMemOp && (f.isSIMDArrayVectorizable(hdrID) || f.isSIMDConstFillLoop(hdrID) || f.isSIMDCopyLoop(hdrID) || f.isSIMDReduceDAGLoop(hdrID) || f.isSIMDMapLoop(hdrID)) {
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
		if !lazyBuilt {
			outUses = f.buildOutUseIndex()
			domIn, domOut = f.buildDomEuler(rpoIdx)
			lazyBuilt = true
		}
		if len(useBlkEpoch) < len(f.blocks) {
			useBlkEpoch = irArenaMake[uint32](f.tmpArena, len(f.blocks)+64)
			curUseEp = 0
		}
		curUseEp++
		candBlks = candBlks[:0]
		for _, v := range inLoopDefList {
			outUses.forEachUseBlock(v, func(bid uint16) {
				if !lp.contains(bid) && int(bid) < len(useBlkEpoch) && useBlkEpoch[bid] != curUseEp {
					useBlkEpoch[bid] = curUseEp
					candBlks = append(candBlks, bid)
				}
			})
		}
		directUseBlks := f.collectLoopDirectUsesInBlks(lp, func(v uint16) bool {
			return v != railIRNoVal && int(v) < len(inLoopEpoch) && inLoopEpoch[v] == loopEpoch
		}, candBlks)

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
			if int(exitBlk) < origNBlocks && domIn[exitBlk] != 0 {
				ein, eout := domIn[exitBlk], domOut[exitBlk]
				for u := range useBlks {
					uu := u
					if int(uu) >= origNBlocks {
						if p, ok := clonedDomProxy[uu]; ok {
							uu = p
						} else {
							return false
						}
					}
					if domIn[uu] != 0 && !(ein <= domIn[uu] && domOut[uu] <= eout) {
						return false
					}
				}
				return true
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

		// Detect associative integer reduction Phis (acc_next = op(acc_phi, term))
		// eligible for 2-accumulator ILP splitting across 2x/4x unrolled lanes.
		type splitAccInfo struct {
			phiIdx      int
			phiID       uint16
			backVal     uint16
			op          irOp
			typ         machineType
			phiB        uint16
			curA        uint16
			curB        uint16
			exitPhiIdx  int // index into newExitPhis, or -1
			existPhiNID uint16
			exitInputsA []irPhiInput
			exitInputsB []irPhiInput
		}
		var splitAccs []splitAccInfo
		splitByPhi := make(map[uint16]int)
		var preHdrID uint16 = railIRNoBlock
		preHdrCnt := 0
		for _, p := range f.blocks[hdrID].preds {
			if p != lp.latchID {
				preHdrID = p
				preHdrCnt++
			}
		}
		useMergeBlk := len(f.blocks[lp.e1ID].preds) > 1 || len(existPatches) > 0
		canSplitAcc := effFactor >= 2 && lp.b1ID == railIRNoBlock && preHdrCnt == 1 && preHdrID != railIRNoBlock && len(phis) <= 3 &&
			(!useMergeBlk || len(newExitPhis) == 0)
		if canSplitAcc {
			useCnt := make(map[uint16]int, len(origHNodes)+len(phis))
			bumpUse := func(v uint16) {
				if v != railIRNoVal {
					useCnt[v]++
				}
			}
			if f.blocks[hdrID].termCond != railIRNoVal {
				bumpUse(f.blocks[hdrID].termCond)
			}
			for _, nid := range origHNodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irSelect:
					bumpUse(nd.arg0)
					bumpUse(nd.arg1)
					bumpUse(nd.arg2)
				case irLoad:
					bumpUse(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						bumpUse(nd.arg2)
					}
				case irStore:
					bumpUse(nd.arg0)
					bumpUse(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						bumpUse(nd.arg2)
					}
				default:
					bumpUse(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet {
						bumpUse(nd.arg1)
					}
				}
			}
			for pi, up := range phis {
				if len(splitAccs) >= 2 {
					break
				}
				if up.backVal == railIRNoVal || int(up.backVal) >= len(f.nodes) {
					continue
				}
				bn := &f.nodes[up.backVal]
				if bn.dead || bn.block != hdrID {
					continue
				}
				switch bn.op {
				case irI32Add, irI64Add, irI32Xor, irI64Xor, irI32Or, irI64Or, irI32And, irI64And:
				default:
					continue
				}
				if !((bn.arg0 == up.phiID && bn.arg1 != up.phiID) || (bn.arg1 == up.phiID && bn.arg0 != up.phiID)) {
					continue
				}
				if useCnt[up.phiID] != 1 || useCnt[up.backVal] != 0 {
					continue
				}
				if _, escPhi := directUseBlks[up.phiID]; escPhi {
					continue
				}
				exitIdx := -1
				for ni := range newExitPhis {
					if newExitPhis[ni].origVal == up.backVal {
						exitIdx = ni
						break
					}
				}
				var existPhiNID uint16 = railIRNoVal
				if useMergeBlk {
					for ei := range existPatches {
						if existPatches[ei].origVal == up.backVal {
							if existPhiNID != railIRNoVal || !existPatches[ei].isE1 {
								existPhiNID = railIRNoVal
								break
							}
							existPhiNID = existPatches[ei].phiNID
						}
					}
					if existPhiNID == railIRNoVal || len(existPatches) != 1 {
						continue
					}
				}
				var idOp irOp = irConstI32
				var idVal uint64 = 0
				if bn.typ == mtI64 {
					idOp = irConstI64
				}
				if bn.op == irI32And {
					idVal = 0xFFFFFFFF
				} else if bn.op == irI64And {
					idVal = ^uint64(0)
				}
				idNID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: idOp, typ: bn.typ, imm64: idVal,
					arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
					block: preHdrID, physReg: regNone, homeSlot: railIRNoSlot,
				})
				f.blocks[preHdrID].nodes = append(f.blocks[preHdrID].nodes, idNID)

				phiBIdx := uint16(len(f.phis))
				phiBNID := uint16(len(f.nodes))
				inStart := uint32(len(f.phiInputs))
				f.phiInputs = append(f.phiInputs,
					irPhiInput{pred: preHdrID, val: idNID},
					irPhiInput{pred: lp.latchID, val: phiBNID},
				)
				f.phis = append(f.phis, irPhiDesc{
					valID: phiBNID, block: hdrID, inStart: inStart, inCount: 2,
				})
				f.nodes = append(f.nodes, irNode{
					op: irPhi, typ: bn.typ, arg0: phiBIdx, arg1: railIRNoVal, arg2: railIRNoVal,
					block: hdrID, physReg: regNone, homeSlot: railIRNoSlot,
				})
				f.blocks[hdrID].phis = append(f.blocks[hdrID].phis, phiBNID)

				saIdx := len(splitAccs)
				splitByPhi[up.phiID] = saIdx
				splitAccs = append(splitAccs, splitAccInfo{
					phiIdx:      pi,
					phiID:       up.phiID,
					backVal:     up.backVal,
					op:          bn.op,
					typ:         bn.typ,
					phiB:        phiBNID,
					curA:        up.backVal,
					curB:        phiBNID,
					exitPhiIdx:  exitIdx,
					existPhiNID: existPhiNID,
					exitInputsA: []irPhiInput{{pred: hdrID, val: up.backVal}},
					exitInputsB: []irPhiInput{{pred: hdrID, val: phiBNID}},
				})
			}
		}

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
					if saIdx, okSA := splitByPhi[up.phiID]; okSA {
						if k%2 == 1 {
							cloneValArr[up.phiID] = splitAccs[saIdx].curB
						} else {
							cloneValArr[up.phiID] = splitAccs[saIdx].curA
						}
					} else {
						cloneValArr[up.phiID] = curOf(up.backVal)
					}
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

			for si := range splitAccs {
				sa := &splitAccs[si]
				nv := mapV(sa.backVal)
				if k%2 == 1 {
					sa.curB = nv
				} else {
					sa.curA = nv
				}
				sa.exitInputsA = append(sa.exitInputsA, irPhiInput{pred: latchK, val: sa.curA})
				sa.exitInputsB = append(sa.exitInputsB, irPhiInput{pred: latchK, val: sa.curB})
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
				ev := mapV(np.origVal)
				for si := range splitAccs {
					if splitAccs[si].exitPhiIdx == pi {
						ev = splitAccs[si].curA
						break
					}
				}
				np.inputs = append(np.inputs, irPhiInput{pred: clonedPred, val: ev})
			}

			for _, v := range inLoopDefList {
				if int(v) < origN && cloneEpoch[v] == curCloneEp {
					curValEpoch[v] = curEp
					curValArr[v] = cloneValArr[v]
				}
			}
			prevLatch = latchK
		}

		prevExitPhiCount := len(f.blocks[lp.e1ID].phis)
		if useMergeBlk && len(splitAccs) > 0 {
			existPatches = nil
		}
		f.finalizeUnrolledLoopInBlks(lp, prevLatch, phis, curOf, existPatches, false, newExitPhis, clonedBlks, candBlks, &outUses)
		if clonedDomProxy == nil {
			clonedDomProxy = make(map[uint16]uint16, 16)
		}
		for cbid := range clonedBlks {
			clonedDomProxy[cbid] = hdrID
			outUses.recordBlockUses(f, cbid)
		}
		if len(splitAccs) > 0 {
			for si := range splitAccs {
				sa := &splitAccs[si]
				pA := &f.phis[f.nodes[sa.phiID].arg0]
				for k := uint16(0); k < pA.inCount; k++ {
					if f.phiInputs[pA.inStart+uint32(k)].pred == prevLatch {
						f.phiInputs[pA.inStart+uint32(k)].val = sa.curA
					}
				}
				pB := &f.phis[f.nodes[sa.phiB].arg0]
				for k := uint16(0); k < pB.inCount; k++ {
					if f.phiInputs[pB.inStart+uint32(k)].pred == lp.latchID {
						f.phiInputs[pB.inStart+uint32(k)].pred = prevLatch
						f.phiInputs[pB.inStart+uint32(k)].val = sa.curB
					}
				}
				if useMergeBlk && sa.existPhiNID != railIRNoVal {
					mergeBlkID := uint16(len(f.blocks))
					mPreds := irArenaCap[uint16](f.arena, len(sa.exitInputsA))
					for _, inp := range sa.exitInputsA {
						mPreds = append(mPreds, inp.pred)
						pb := &f.blocks[inp.pred]
						if pb.succ0 == lp.e1ID {
							pb.succ0 = mergeBlkID
						}
						if pb.succ1 == lp.e1ID {
							pb.succ1 = mergeBlkID
						}
					}
					eb := &f.blocks[lp.e1ID]
					newEPreds := irArenaCap[uint16](f.arena, len(eb.preds))
					for _, p := range eb.preds {
						if p == hdrID || clonedBlks[p] {
							continue
						}
						newEPreds = append(newEPreds, p)
					}
					newEPreds = append(newEPreds, mergeBlkID)
					eb.preds = newEPreds

					f.blocks = append(f.blocks, irBlock{
						id: mergeBlkID, loopDepth: f.blocks[lp.e1ID].loopDepth,
						loopEndBlk: railIRNoBlock, term: irTermJump,
						succ0: lp.e1ID, succ1: railIRNoBlock, termCond: railIRNoVal,
						preds: mPreds,
					})
					inStartA := uint32(len(f.phiInputs))
					f.phiInputs = append(f.phiInputs, sa.exitInputsA...)
					paIdx := uint16(len(f.phis))
					exitPhiA := uint16(len(f.nodes))
					f.phis = append(f.phis, irPhiDesc{
						valID: exitPhiA, block: mergeBlkID, inStart: inStartA, inCount: uint16(len(sa.exitInputsA)),
					})
					f.nodes = append(f.nodes, irNode{
						op: irPhi, typ: sa.typ, arg0: paIdx, arg1: railIRNoVal, arg2: railIRNoVal,
						block: mergeBlkID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					inStartB := uint32(len(f.phiInputs))
					f.phiInputs = append(f.phiInputs, sa.exitInputsB...)
					pbIdx := uint16(len(f.phis))
					exitPhiB := uint16(len(f.nodes))
					f.phis = append(f.phis, irPhiDesc{
						valID: exitPhiB, block: mergeBlkID, inStart: inStartB, inCount: uint16(len(sa.exitInputsB)),
					})
					f.nodes = append(f.nodes, irNode{
						op: irPhi, typ: sa.typ, arg0: pbIdx, arg1: railIRNoVal, arg2: railIRNoVal,
						block: mergeBlkID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					f.blocks[mergeBlkID].phis = append(f.blocks[mergeBlkID].phis, exitPhiA, exitPhiB)

					mergeID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: sa.op, typ: sa.typ, arg0: exitPhiA, arg1: exitPhiB, arg2: railIRNoVal,
						block: mergeBlkID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					f.blocks[mergeBlkID].nodes = append(f.blocks[mergeBlkID].nodes, mergeID)

					ep := &f.phis[f.nodes[sa.existPhiNID].arg0]
					for k := uint16(0); k < ep.inCount; k++ {
						if f.phiInputs[ep.inStart+uint32(k)].pred == hdrID {
							f.phiInputs[ep.inStart+uint32(k)].pred = mergeBlkID
							f.phiInputs[ep.inStart+uint32(k)].val = mergeID
						}
					}
					clonedDomProxy[mergeBlkID] = hdrID
					outUses.recordBlockUses(f, mergeBlkID)
					outUses.addExtra(mergeID, lp.e1ID)
					continue
				}
				if sa.exitPhiIdx >= 0 {
					exitPhiA := f.blocks[lp.e1ID].phis[prevExitPhiCount+sa.exitPhiIdx]
					inStart := uint32(len(f.phiInputs))
					f.phiInputs = append(f.phiInputs, sa.exitInputsB...)
					pbIdx := uint16(len(f.phis))
					exitPhiB := uint16(len(f.nodes))
					f.phis = append(f.phis, irPhiDesc{
						valID: exitPhiB, block: lp.e1ID, inStart: inStart, inCount: uint16(len(sa.exitInputsB)),
					})
					f.nodes = append(f.nodes, irNode{
						op: irPhi, typ: sa.typ, arg0: pbIdx, arg1: railIRNoVal, arg2: railIRNoVal,
						block: lp.e1ID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					f.blocks[lp.e1ID].phis = append(f.blocks[lp.e1ID].phis, exitPhiB)

					mergeID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: sa.op, typ: sa.typ, arg0: exitPhiA, arg1: exitPhiB, arg2: railIRNoVal,
						block: lp.e1ID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					eb := &f.blocks[lp.e1ID]
					eb.nodes = append(eb.nodes, 0)
					copy(eb.nodes[1:], eb.nodes[:len(eb.nodes)-1])
					eb.nodes[0] = mergeID

					for _, bid := range candBlks {
						remapMerge := func(v uint16) uint16 {
							if v == exitPhiA {
								outUses.addExtra(mergeID, bid)
								return mergeID
							}
							return v
						}
						b := &f.blocks[bid]
						if b.termCond == exitPhiA {
							b.termCond = mergeID
							outUses.addExtra(mergeID, bid)
						}
						for _, pnid := range b.phis {
							if f.nodes[pnid].dead {
								continue
							}
							pd := &f.phis[f.nodes[pnid].arg0]
							for k := uint16(0); k < pd.inCount; k++ {
								if f.phiInputs[pd.inStart+uint32(k)].val == exitPhiA {
									f.phiInputs[pd.inStart+uint32(k)].val = mergeID
									outUses.addExtra(mergeID, bid)
								}
							}
						}
						for _, nid := range b.nodes {
							if nid == mergeID || f.nodes[nid].dead {
								continue
							}
							f.remapNodeArgs(&f.nodes[nid], remapMerge)
						}
					}
				}
			}
		}
		f.tmpArena.Rewind(uMapMark)
		for len(rpoIdx) < len(f.blocks) {
			rpoIdx = append(rpoIdx, rpoIdx[hdrID])
		}
		unrolledAny = true
	}
	if unrolledAny {
		f.computeRPO()
	}
	return unrolledAny
}

func evalConstIntOp(op irOp, sub uint8, c0, c1 uint64, ok0, ok1 bool) (uint64, bool) {
	b2u := func(b bool) uint64 {
		if b {
			return 1
		}
		return 0
	}
	if ok0 {
		switch op {
		case irI32WrapI64, irI64ExtendI32U:
			return uint64(uint32(c0)), true
		case irI64ExtendI32S:
			return uint64(int64(int32(c0))), true
		case irI32Extend8S:
			return uint64(uint32(int32(int8(c0)))), true
		case irI32Extend16S:
			return uint64(uint32(int32(int16(c0)))), true
		case irI64Extend8S:
			return uint64(int64(int8(c0))), true
		case irI64Extend16S:
			return uint64(int64(int16(c0))), true
		case irI64Extend32S:
			return uint64(int64(int32(c0))), true
		case irI32Eqz:
			return b2u(uint32(c0) == 0), true
		case irI64Eqz:
			return b2u(c0 == 0), true
		}
	}
	if !ok0 || !ok1 {
		return 0, false
	}
	a32, b32 := uint32(c0), uint32(c1)
	switch op {
	case irI32And:
		return uint64(a32 & b32), true
	case irI64And:
		return c0 & c1, true
	case irI32Or:
		return uint64(a32 | b32), true
	case irI64Or:
		return c0 | c1, true
	case irI32Xor:
		return uint64(a32 ^ b32), true
	case irI64Xor:
		return c0 ^ c1, true
	case irI32Add:
		return uint64(a32 + b32), true
	case irI64Add:
		return c0 + c1, true
	case irI32Sub:
		return uint64(a32 - b32), true
	case irI64Sub:
		return c0 - c1, true
	case irI32Mul:
		return uint64(a32 * b32), true
	case irI64Mul:
		return c0 * c1, true
	case irI32Umulh:
		if sub < 32 {
			return uint64(uint32((uint64(a32) * uint64(b32)) >> (32 + uint(sub)))), true
		}
		return 0, false
	case irI32Smulh:
		if sub < 32 {
			return uint64(uint32(int32((int64(int32(a32)) * int64(int32(b32))) >> (32 + uint(sub))))), true
		}
		return 0, false
	case irI64Umulh:
		if sub < 64 {
			hi, _ := bits.Mul64(c0, c1)
			return hi >> uint(sub), true
		}
		return 0, false
	case irI64Smulh:
		if sub < 64 {
			hi, _ := bits.Mul64(c0, c1)
			if int64(c0) < 0 {
				hi -= c1
			}
			if int64(c1) < 0 {
				hi -= c0
			}
			return uint64(int64(hi) >> uint(sub)), true
		}
		return 0, false
	case irI32Shl:
		return uint64(a32 << (b32 & 31)), true
	case irI32ShrU:
		return uint64(a32 >> (b32 & 31)), true
	case irI32ShrS:
		return uint64(uint32(int32(a32) >> (b32 & 31))), true
	case irI64Shl:
		return c0 << (c1 & 63), true
	case irI64ShrU:
		return c0 >> (c1 & 63), true
	case irI64ShrS:
		return uint64(int64(c0) >> (c1 & 63)), true
	case irI32Eq:
		return b2u(a32 == b32), true
	case irI32Ne:
		return b2u(a32 != b32), true
	case irI32LtU:
		return b2u(a32 < b32), true
	case irI32GtU:
		return b2u(a32 > b32), true
	case irI32LeU:
		return b2u(a32 <= b32), true
	case irI32GeU:
		return b2u(a32 >= b32), true
	case irI32LtS:
		return b2u(int32(a32) < int32(b32)), true
	case irI32GtS:
		return b2u(int32(a32) > int32(b32)), true
	case irI32LeS:
		return b2u(int32(a32) <= int32(b32)), true
	case irI32GeS:
		return b2u(int32(a32) >= int32(b32)), true
	case irI64Eq:
		return b2u(c0 == c1), true
	case irI64Ne:
		return b2u(c0 != c1), true
	case irI64LtU:
		return b2u(c0 < c1), true
	case irI64GtU:
		return b2u(c0 > c1), true
	case irI64LeU:
		return b2u(c0 <= c1), true
	case irI64GeU:
		return b2u(c0 >= c1), true
	case irI64LtS:
		return b2u(int64(c0) < int64(c1)), true
	case irI64GtS:
		return b2u(int64(c0) > int64(c1)), true
	case irI64LeS:
		return b2u(int64(c0) <= int64(c1)), true
	case irI64GeS:
		return b2u(int64(c0) >= int64(c1)), true
	}
	return 0, false
}

// scheduleTermCondEarly hoists the pure dependency cone of a loop block's
// branch condition ahead of independent pure instructions in the same block.
// Because a downward-closed pure dependency cone has no dependencies on nodes
// outside the cone, moving it before independent pure work is always valid and
// hides branch-condition latency (e.g. SIMD bitmask reductions) behind sibling work.
