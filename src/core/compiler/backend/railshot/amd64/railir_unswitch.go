// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

// unswitchInvariantLoops hoists loop-invariant irTermBranch and small (<=4-target)
// irTermBrTable dispatches out of innermost single-entry loops by cloning only
// the blocks reachable for each dispatch arm. This eliminates loop-invariant
// branches/switches inside hot loops, reduces register pressure, and exposes
// straight-line single-block loops to if-conversion, unrolling, and AVX2.
func (f *irFunc) unswitchInvariantLoops() bool {
	if !f.hasAnyLoop || len(f.blocks) < 4 || len(f.nodes) > railIRMaxNodes-512 {
		return false
	}
	anyChanged := false
	cloneRounds := 0
	for round := 0; round < 16; round++ {
		changed, clonedLoop := f.unswitchOneLoop(cloneRounds < 6)
		if !changed {
			break
		}
		if clonedLoop {
			cloneRounds++
		}
		anyChanged = true
		f.rebuildPredsAndPrunePhis()
		if f.mergeSinglePredBlocks() {
			f.computeRPO()
		}
		f.runDCE()
	}
	return anyChanged
}

// rebuildPredsAndPrunePhis recomputes RPO, rebuilds block predecessor lists
// from live edges, and prunes Phi inputs whose predecessor no longer has an
// edge to the block (collapsing 1-input Phis to irCopy).
func (f *irFunc) rebuildPredsAndPrunePhis() {
	f.computeRPO()
	nBlks := len(f.blocks)
	inRPO := make([]bool, nBlks)
	for _, bid := range f.rpo {
		inRPO[bid] = true
		f.blocks[bid].preds = f.blocks[bid].preds[:0]
	}
	addPred := func(tgt, p uint16) {
		if tgt == railIRNoBlock || int(tgt) >= nBlks || !inRPO[tgt] {
			return
		}
		tb := &f.blocks[tgt]
		for _, ep := range tb.preds {
			if ep == p {
				return
			}
		}
		tb.preds = append(tb.preds, p)
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		switch b.term {
		case irTermJump:
			addPred(b.succ0, bid)
		case irTermBranch:
			addPred(b.succ0, bid)
			addPred(b.succ1, bid)
		case irTermBrTable:
			addPred(b.succ0, bid)
			for k := uint32(0); k < b.tableCount; k++ {
				addPred(f.tableTargets[b.tableStart+k], bid)
			}
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		hasPred := func(p uint16) bool {
			for _, ep := range b.preds {
				if ep == p {
					return true
				}
			}
			return false
		}
		wPhi := 0
		for _, pnid := range b.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.op != irPhi {
				continue
			}
			pd := &f.phis[pnd.arg0]
			w := uint16(0)
			for k := uint16(0); k < pd.inCount; k++ {
				in := f.phiInputs[pd.inStart+uint32(k)]
				if hasPred(in.pred) {
					f.phiInputs[pd.inStart+uint32(w)] = in
					w++
				}
			}
			pd.inCount = w
			if w == 0 {
				pnd.dead = true
				continue
			}
			if w == 1 {
				// Collapse 1-input Phi into irCopy at the front of b.nodes.
				pnd.op = irCopy
				pnd.arg0 = f.phiInputs[pd.inStart].val
				pnd.arg1 = railIRNoVal
				pnd.arg2 = railIRNoVal
				b.nodes = append(b.nodes, 0)
				copy(b.nodes[1:], b.nodes[:len(b.nodes)-1])
				b.nodes[0] = pnid
				continue
			}
			b.phis[wPhi] = pnid
			wPhi++
		}
		b.phis = b.phis[:wPhi]
	}
}

func (f *irFunc) unswitchOneLoop(allowClone bool) (bool, bool) {
	uMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(uMark)
	nBlks := len(f.blocks)
	nNodes := len(f.nodes)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, nBlks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for ri, bid := range f.rpo {
		rpoIdx[bid] = ri
	}
	inL := irArenaMake[bool](f.tmpArena, nBlks)
	loopBlks := irArenaCap[uint16](f.tmpArena, 40)
	stack := irArenaCap[uint16](f.tmpArena, 40)

	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || len(hdr.preds) < 2 {
			continue
		}
		// Partition hdr.preds into external entry preds and backedge preds.
		var extPred uint16 = railIRNoBlock
		nExt := 0
		var backPreds [8]uint16
		nBack := 0
		for _, p := range hdr.preds {
			if rpoIdx[p] < 0 {
				continue
			}
			if rpoIdx[p] >= rpoIdx[hdrID] {
				if nBack >= len(backPreds) {
					nBack = -1
					break
				}
				backPreds[nBack] = p
				nBack++
			} else {
				extPred = p
				nExt++
			}
		}
		if nExt != 1 || nBack <= 0 {
			continue
		}

		// Collect natural loop body L via backward DFS from backedge preds.
		for _, lb := range loopBlks {
			inL[lb] = false
		}
		loopBlks = loopBlks[:0]
		stack = stack[:0]
		inL[hdrID] = true
		loopBlks = append(loopBlks, hdrID)
		for i := 0; i < nBack; i++ {
			bp := backPreds[i]
			if !inL[bp] {
				inL[bp] = true
				loopBlks = append(loopBlks, bp)
				stack = append(stack, bp)
			}
		}
		innermost := true
		for len(stack) > 0 && innermost {
			u := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			ub := &f.blocks[u]
			if u != hdrID && ub.isLoopHdr {
				innermost = false
				break
			}
			for _, p := range ub.preds {
				if rpoIdx[p] < 0 {
					continue
				}
				if !inL[p] {
					inL[p] = true
					loopBlks = append(loopBlks, p)
					stack = append(stack, p)
					if len(loopBlks) > 36 {
						innermost = false
						break
					}
				}
			}
		}
		if !innermost || len(loopBlks) < 2 || len(loopBlks) > 36 {
			continue
		}
		// Verify single-entry (no block != hdrID has a pred outside L) and no
		// calls/extraArgs/termOvf inside L.
		okLoop := true
		loopLiveNodes := 0
		for _, bid := range loopBlks {
			b := &f.blocks[bid]
			if b.termOvf {
				okLoop = false
				break
			}
			if bid != hdrID {
				for _, p := range b.preds {
					if rpoIdx[p] >= 0 && !inL[p] {
						okLoop = false
						break
					}
				}
				if !okLoop {
					break
				}
			}
			for _, pnid := range b.phis {
				if !f.nodes[pnid].dead {
					loopLiveNodes++
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irCall || nd.op == irCallIndirect {
					okLoop = false
					break
				}
				if _, _, extra := f.nodeArgs(nd); len(extra) > 0 {
					okLoop = false
					break
				}
				loopLiveNodes++
			}
			if !okLoop || loopLiveNodes > 260 {
				okLoop = false
				break
			}
		}
		if !okLoop {
			continue
		}

		// Find a loop-invariant branch or small br_table (2..4 distinct targets) in L.
		var swBlk uint16 = railIRNoBlock
		var uniqTargets [4]uint16
		nUniq := 0
		for _, bid := range loopBlks {
			b := &f.blocks[bid]
			if b.termCond == railIRNoVal || int(b.termCond) >= nNodes {
				continue
			}
			cnd := &f.nodes[b.termCond]
			if cnd.dead || cnd.op.isConst() || inL[cnd.block] {
				continue
			}
			if b.term == irTermBranch && b.succ0 != railIRNoBlock && b.succ1 != railIRNoBlock && b.succ0 != b.succ1 {
				swBlk = bid
				uniqTargets[0] = b.succ0
				uniqTargets[1] = b.succ1
				nUniq = 2
				break
			}
		}
		if swBlk == railIRNoBlock {
			for _, bid := range loopBlks {
				b := &f.blocks[bid]
				if b.term != irTermBrTable || b.termCond == railIRNoVal || int(b.termCond) >= nNodes || b.tableCount == 0 {
					continue
				}
				cnd := &f.nodes[b.termCond]
				if cnd.dead || cnd.op.isConst() || inL[cnd.block] {
					continue
				}
				nU := 0
				okT := true
				addT := func(t uint16) {
					if t == railIRNoBlock {
						okT = false
						return
					}
					for i := 0; i < nU; i++ {
						if uniqTargets[i] == t {
							return
						}
					}
					if nU >= len(uniqTargets) {
						okT = false
						return
					}
					uniqTargets[nU] = t
					nU++
				}
				for k := uint32(0); k < b.tableCount && okT; k++ {
					addT(f.tableTargets[b.tableStart+k])
				}
				if okT {
					addT(b.succ0)
				}
				if okT && nU >= 2 && nU <= 4 {
					swBlk = bid
					nUniq = nU
					break
				}
			}
		}
		if swBlk == railIRNoBlock {
			continue
		}

		// Verify SSA escape safety: no value defined in L may be used directly
		// (non-Phi) outside L, and any Phi outside L using a value defined in L
		// must receive it on an edge from a block in L.
		escapeOK := true
		var exitPhiBlks []uint16
		for _, obid := range f.rpo {
			if inL[obid] {
				continue
			}
			ob := &f.blocks[obid]
			if ob.termCond != railIRNoVal && int(ob.termCond) < nNodes && !f.nodes[ob.termCond].dead && inL[f.nodes[ob.termCond].block] {
				escapeOK = false
				break
			}
			hasExitPhi := false
			for _, pnid := range ob.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead || pnd.op != irPhi {
					continue
				}
				pd := &f.phis[pnd.arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					in := f.phiInputs[pd.inStart+uint32(k)]
					if in.pred != railIRNoBlock && inL[in.pred] {
						hasExitPhi = true
					} else if in.val != railIRNoVal && int(in.val) < nNodes && !f.nodes[in.val].dead && inL[f.nodes[in.val].block] {
						escapeOK = false
						break
					}
				}
				if !escapeOK {
					break
				}
			}
			if !escapeOK {
				break
			}
			if hasExitPhi {
				exitPhiBlks = append(exitPhiBlks, obid)
			}
			for _, nid := range ob.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				args, nA, extra := f.nodeArgs(nd)
				for i := 0; i < nA; i++ {
					v := args[i]
					if v != railIRNoVal && int(v) < nNodes && !f.nodes[v].dead && !f.nodes[v].op.isConst() && inL[f.nodes[v].block] {
						escapeOK = false
						break
					}
				}
				for _, v := range extra {
					if v != railIRNoVal && int(v) < nNodes && !f.nodes[v].dead && !f.nodes[v].op.isConst() && inL[f.nodes[v].block] {
						escapeOK = false
						break
					}
				}
				if !escapeOK {
					break
				}
			}
			if !escapeOK {
				break
			}
		}
		if !escapeOK {
			continue
		}

		// Compute reachable blocks in L for each arm c = 0..nUniq-1.
		var reachBlks [4][]uint16
		var reachSet [4][]bool
		var armLoops [4]bool
		totalNewBlks := 1 // dispatch block
		totalNewNodes := 0
		for c := 0; c < nUniq; c++ {
			rs := make([]bool, nBlks)
			rs[hdrID] = true
			rb := make([]uint16, 0, len(loopBlks))
			rb = append(rb, hdrID)
			q := []uint16{hdrID}
			for len(q) > 0 {
				u := q[0]
				q = q[1:]
				ub := &f.blocks[u]
				visit := func(t uint16) {
					if t == railIRNoBlock {
						return
					}
					if t == hdrID {
						armLoops[c] = true
						return
					}
					if inL[t] && !rs[t] {
						rs[t] = true
						rb = append(rb, t)
						q = append(q, t)
					}
				}
				if u == swBlk {
					visit(uniqTargets[c])
				} else {
					switch ub.term {
					case irTermJump:
						visit(ub.succ0)
					case irTermBranch:
						visit(ub.succ0)
						visit(ub.succ1)
					case irTermBrTable:
						visit(ub.succ0)
						for k := uint32(0); k < ub.tableCount; k++ {
							visit(f.tableTargets[ub.tableStart+k])
						}
					}
				}
			}
			reachBlks[c] = rb
			reachSet[c] = rs
			if c > 0 {
				totalNewBlks += len(rb)
				for _, bid := range rb {
					for _, pnid := range f.blocks[bid].phis {
						if !f.nodes[pnid].dead {
							totalNewNodes++
						}
					}
					for _, nid := range f.blocks[bid].nodes {
						if !f.nodes[nid].dead {
							totalNewNodes++
						}
					}
				}
			}
		}
		nLoopArms := 0
		for c := 0; c < nUniq; c++ {
			if armLoops[c] {
				nLoopArms++
			}
		}
		clonedLoop := nLoopArms > 1
		if clonedLoop && !allowClone {
			continue
		}
		if totalNewNodes > 480 || len(f.nodes)+totalNewNodes > railIRMaxNodes-256 || len(f.blocks)+totalNewBlks > 2048 {
			continue
		}

		// Save original swBlk dispatch info before mutating swBlk.
		origSwTerm := f.blocks[swBlk].term
		origSwCond := f.blocks[swBlk].termCond
		origSwSucc0 := f.blocks[swBlk].succ0
		origSwTableStart := f.blocks[swBlk].tableStart
		origSwTableCount := f.blocks[swBlk].tableCount
		origHdrLoopDepth := f.blocks[hdrID].loopDepth

		// 1. Create dispatch block before hdrID, redirecting extPred -> dispBlk.
		dispBID := uint16(len(f.blocks))
		dispDepth := uint8(0)
		if origHdrLoopDepth > 0 {
			dispDepth = origHdrLoopDepth - 1
		}
		f.blocks = append(f.blocks, irBlock{
			id:            dispBID,
			loopDepth:     dispDepth,
			loopScalarOff: -1,
			termCond:      origSwCond,
			succ0:         railIRNoBlock,
			succ1:         railIRNoBlock,
		})
		epb := &f.blocks[extPred]
		if epb.succ0 == hdrID {
			epb.succ0 = dispBID
		}
		if epb.succ1 == hdrID {
			epb.succ1 = dispBID
		}
		if epb.term == irTermBrTable {
			for k := uint32(0); k < epb.tableCount; k++ {
				if f.tableTargets[epb.tableStart+k] == hdrID {
					f.tableTargets[epb.tableStart+k] = dispBID
				}
			}
		}
		// Update hdrID's Phi inputs from extPred -> dispBID.
		for _, pnid := range f.blocks[hdrID].phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.op != irPhi {
				continue
			}
			pd := &f.phis[pnd.arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				if f.phiInputs[pd.inStart+uint32(k)].pred == extPred {
					f.phiInputs[pd.inStart+uint32(k)].pred = dispBID
				}
			}
		}

		// 2. Clone arms c = 1..nUniq-1.
		var hdrClones [4]uint16
		hdrClones[0] = hdrID
		for c := 1; c < nUniq; c++ {
			rb := reachBlks[c]
			rs := reachSet[c]
			blkMap := make([]uint16, nBlks)
			for i := range blkMap {
				blkMap[i] = railIRNoBlock
			}
			for _, oldB := range rb {
				newB := uint16(len(f.blocks))
				blkMap[oldB] = newB
				orig := f.blocks[oldB]
				ld := orig.loopDepth
				isHdr := orig.isLoopHdr
				if !armLoops[c] {
					if ld > 0 {
						ld--
					}
					isHdr = false
				}
				f.blocks = append(f.blocks, irBlock{
					id:            newB,
					loopDepth:     ld,
					isLoopHdr:     isHdr,
					loopScalarOff: -1,
					term:          orig.term,
					termCond:      orig.termCond,
					succ0:         orig.succ0,
					succ1:         orig.succ1,
				})
			}
			hdrClones[c] = blkMap[hdrID]

			nodeMap := make([]uint16, nNodes)
			for i := range nodeMap {
				nodeMap[i] = railIRNoVal
			}
			// Clone Phis first so backedges can reference them.
			for _, oldB := range rb {
				newB := blkMap[oldB]
				for _, oldPhi := range f.blocks[oldB].phis {
					pnd := f.nodes[oldPhi]
					if pnd.dead || pnd.op != irPhi {
						continue
					}
					origPD := f.phis[pnd.arg0]
					newInStart := uint32(len(f.phiInputs))
					var newInCount uint16
					for k := uint16(0); k < origPD.inCount; k++ {
						in := f.phiInputs[origPD.inStart+uint32(k)]
						if oldB == hdrID && in.pred == dispBID {
							f.phiInputs = append(f.phiInputs, irPhiInput{pred: dispBID, val: in.val})
							newInCount++
						} else if int(in.pred) < nBlks && rs[in.pred] {
							f.phiInputs = append(f.phiInputs, irPhiInput{pred: blkMap[in.pred], val: in.val})
							newInCount++
						}
					}
					if newInCount == 0 {
						continue
					}
					newPDIdx := uint16(len(f.phis))
					f.phis = append(f.phis, irPhiDesc{
						local:   origPD.local,
						typ:     origPD.typ,
						block:   newB,
						inStart: newInStart,
						inCount: newInCount,
						inCap:   newInCount,
					})
					newNID := uint16(len(f.nodes))
					newNode := pnd
					newNode.block = newB
					newNode.arg0 = newPDIdx
					newNode.physReg = regNone
					newNode.homeSlot = railIRNoSlot
					f.nodes = append(f.nodes, newNode)
					f.blocks[newB].phis = append(f.blocks[newB].phis, newNID)
					nodeMap[oldPhi] = newNID
				}
			}
			// Clone body nodes.
			for _, oldB := range rb {
				newB := blkMap[oldB]
				for _, oldNID := range f.blocks[oldB].nodes {
					nd := f.nodes[oldNID]
					if nd.dead {
						continue
					}
					newNID := uint16(len(f.nodes))
					newNode := nd
					newNode.block = newB
					newNode.physReg = regNone
					newNode.homeSlot = railIRNoSlot
					f.nodes = append(f.nodes, newNode)
					f.blocks[newB].nodes = append(f.blocks[newB].nodes, newNID)
					nodeMap[oldNID] = newNID
				}
			}
			mapVal := func(v uint16) uint16 {
				if v != railIRNoVal && int(v) < nNodes && nodeMap[v] != railIRNoVal {
					return nodeMap[v]
				}
				return v
			}
			mapBlk := func(t uint16) uint16 {
				if t != railIRNoBlock && int(t) < nBlks && blkMap[t] != railIRNoBlock {
					return blkMap[t]
				}
				return t
			}
			// Remap operands of cloned Phis, cloned body nodes, and cloned terminators.
			for _, oldB := range rb {
				newB := blkMap[oldB]
				for _, pnid := range f.blocks[newB].phis {
					pd := &f.phis[f.nodes[pnid].arg0]
					for k := uint16(0); k < pd.inCount; k++ {
						in := &f.phiInputs[pd.inStart+uint32(k)]
						in.val = mapVal(in.val)
					}
				}
				for _, nid := range f.blocks[newB].nodes {
					nd := &f.nodes[nid]
					nd.arg0 = mapVal(nd.arg0)
					nd.arg1 = mapVal(nd.arg1)
					nd.arg2 = mapVal(nd.arg2)
				}
				nb := &f.blocks[newB]
				if oldB == swBlk {
					nb.term = irTermJump
					nb.termCond = railIRNoVal
					nb.succ0 = mapBlk(uniqTargets[c])
					nb.succ1 = railIRNoBlock
					nb.tableStart = 0
					nb.tableCount = 0
				} else {
					nb.termCond = mapVal(nb.termCond)
					nb.succ0 = mapBlk(nb.succ0)
					nb.succ1 = mapBlk(nb.succ1)
					if nb.term == irTermBrTable {
						origB := f.blocks[oldB]
						nb.tableStart = uint32(len(f.tableTargets))
						nb.tableCount = origB.tableCount
						for k := uint32(0); k < origB.tableCount; k++ {
							f.tableTargets = append(f.tableTargets, mapBlk(f.tableTargets[origB.tableStart+k]))
						}
					}
				}
			}
			// Append exit Phi inputs for any exit edges from cloned blocks in reach[c].
			for _, obid := range exitPhiBlks {
				for _, pnid := range f.blocks[obid].phis {
					pnd := &f.nodes[pnid]
					if pnd.dead || pnd.op != irPhi {
						continue
					}
					pd := &f.phis[pnd.arg0]
					origCount := pd.inCount
					var extraIns [8]irPhiInput
					nExtra := 0
					for k := uint16(0); k < origCount; k++ {
						in := f.phiInputs[pd.inStart+uint32(k)]
						if int(in.pred) < nBlks && rs[in.pred] && nExtra < len(extraIns) {
							extraIns[nExtra] = irPhiInput{pred: blkMap[in.pred], val: mapVal(in.val)}
							nExtra++
						}
					}
					if nExtra > 0 {
						newStart := uint32(len(f.phiInputs))
						for k := uint16(0); k < pd.inCount; k++ {
							f.phiInputs = append(f.phiInputs, f.phiInputs[pd.inStart+uint32(k)])
						}
						for ei := 0; ei < nExtra; ei++ {
							f.phiInputs = append(f.phiInputs, extraIns[ei])
						}
						pd.inStart = newStart
						pd.inCount += uint16(nExtra)
						pd.inCap = pd.inCount
					}
				}
			}
		}

		// 3. Specialize arm 0 in-place on swBlk.
		sb := &f.blocks[swBlk]
		sb.term = irTermJump
		sb.termCond = railIRNoVal
		sb.succ0 = uniqTargets[0]
		sb.succ1 = railIRNoBlock
		sb.tableStart = 0
		sb.tableCount = 0
		if !armLoops[0] {
			for _, bid := range reachBlks[0] {
				if f.blocks[bid].loopDepth > 0 {
					f.blocks[bid].loopDepth--
				}
				f.blocks[bid].isLoopHdr = false
			}
		}

		// 4. Populate dispatch block terminator.
		db := &f.blocks[dispBID]
		if origSwTerm == irTermBranch {
			db.term = irTermBranch
			db.termCond = origSwCond
			db.succ0 = hdrClones[0]
			db.succ1 = hdrClones[1]
		} else {
			findClone := func(t uint16) uint16 {
				for i := 0; i < nUniq; i++ {
					if uniqTargets[i] == t {
						return hdrClones[i]
					}
				}
				return hdrClones[0]
			}
			db.term = irTermBrTable
			db.termCond = origSwCond
			db.succ0 = findClone(origSwSucc0)
			db.tableStart = uint32(len(f.tableTargets))
			db.tableCount = origSwTableCount
			for k := uint32(0); k < origSwTableCount; k++ {
				f.tableTargets = append(f.tableTargets, findClone(f.tableTargets[origSwTableStart+k]))
			}
		}
		return true, clonedLoop
	}
	return false, false
}

// fullUnrollSmallConstantLoops fully unrolls small constant-trip multi-block loops
// (2 <= trips <= 6) when the induction variable is used in the loop body (or trips == 2),
// then constant-folds comparisons, selects, and branches so per-iteration dispatches
// (e.g. 2-pass sweeps or 4/6-neighbor direction loops) collapse into straight-line code.
func (f *irFunc) fullUnrollSmallConstantLoops() bool {
	if !f.hasAnyLoop || len(f.blocks) < 3 || len(f.nodes) > railIRMaxNodes-512 {
		return false
	}
	anyChanged := false
	for round := 0; round < 4; round++ {
		if !f.fullUnrollOneSmallConstantLoop() {
			break
		}
		anyChanged = true
		f.rebuildPredsAndPrunePhis()
		for foldPass := 0; foldPass < 4; foldPass++ {
			c1 := f.foldUnrolledConstants()
			c2 := f.foldConstCmpSelectAndBranches()
			if c2 {
				f.rebuildPredsAndPrunePhis()
			}
			if !c1 && !c2 {
				break
			}
		}
		if f.mergeSinglePredBlocks() {
			f.computeRPO()
		}
		f.runDCE()
	}
	return anyChanged
}

func evalI32CmpConst(op irOp, a, b uint32) bool {
	switch op {
	case irI32Eq:
		return a == b
	case irI32Ne:
		return a != b
	case irI32LtS:
		return int32(a) < int32(b)
	case irI32LeS:
		return int32(a) <= int32(b)
	case irI32LtU:
		return a < b
	case irI32LeU:
		return a <= b
	case irI32GtS:
		return int32(a) > int32(b)
	case irI32GeS:
		return int32(a) >= int32(b)
	case irI32GtU:
		return a > b
	case irI32GeU:
		return a >= b
	}
	return false
}

func swapI32CmpConstOp(op irOp) irOp {
	switch op {
	case irI32Eq, irI32Ne:
		return op
	case irI32LtS:
		return irI32GtS
	case irI32LeS:
		return irI32GeS
	case irI32LtU:
		return irI32GtU
	case irI32LeU:
		return irI32GeU
	case irI32GtS:
		return irI32LtS
	case irI32GeS:
		return irI32LeS
	case irI32GtU:
		return irI32LtU
	case irI32GeU:
		return irI32LeU
	}
	return irNop
}

// foldConstCmpSelectAndBranches folds constant i32 comparisons, constant-condition selects,
// and constant-condition irTermBranch/irTermBrTable terminators. Returns true if any CFG
// terminator was simplified.
func (f *irFunc) foldConstCmpSelectAndBranches() bool {
	resolve := func(v uint16) uint16 {
		for steps := 0; steps < 8 && v != railIRNoVal && int(v) < len(f.nodes); steps++ {
			if f.nodes[v].op != irCopy || f.nodes[v].arg0 == railIRNoVal {
				break
			}
			v = f.nodes[v].arg0
		}
		return v
	}
	cfgChanged := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			if nd.op == irI32Eqz && nd.arg0 != railIRNoVal {
				a0 := resolve(nd.arg0)
				if a0 != railIRNoVal && f.nodes[a0].op == irConstI32 {
					v := uint64(0)
					if uint32(f.nodes[a0].imm64) == 0 {
						v = 1
					}
					nd.op = irConstI32
					nd.typ = mtI32
					nd.imm64 = v
					nd.arg0, nd.arg1, nd.arg2 = railIRNoVal, railIRNoVal, railIRNoVal
					nd.remat = true
				}
			} else if nd.op >= irI32Eq && nd.op <= irI32GeU {
				a0 := resolve(nd.arg0)
				a1 := resolve(nd.arg1)
				if a0 != railIRNoVal && a1 != railIRNoVal && f.nodes[a0].op == irConstI32 && f.nodes[a1].op == irConstI32 {
					v := uint64(0)
					if evalI32CmpConst(nd.op, uint32(f.nodes[a0].imm64), uint32(f.nodes[a1].imm64)) {
						v = 1
					}
					nd.op = irConstI32
					nd.typ = mtI32
					nd.imm64 = v
					nd.arg0, nd.arg1, nd.arg2 = railIRNoVal, railIRNoVal, railIRNoVal
					nd.remat = true
				}
			} else if nd.op == irSelect && nd.arg2 != railIRNoVal {
				c := resolve(nd.arg2)
				if c != railIRNoVal && f.nodes[c].op == irConstI32 {
					pick := nd.arg1
					if uint32(f.nodes[c].imm64) != 0 {
						pick = nd.arg0
					}
					nd.op = irCopy
					nd.arg0 = pick
					nd.arg1, nd.arg2 = railIRNoVal, railIRNoVal
				} else if resolve(nd.arg0) == resolve(nd.arg1) {
					nd.op = irCopy
					nd.arg1, nd.arg2 = railIRNoVal, railIRNoVal
				}
			}
		}
		if b.term == irTermBranch && b.termCond != railIRNoVal {
			c := resolve(b.termCond)
			if c != railIRNoVal && f.nodes[c].op == irConstI32 {
				tgt := b.succ1
				if uint32(f.nodes[c].imm64) != 0 {
					tgt = b.succ0
				}
				b.term = irTermJump
				b.termCond = railIRNoVal
				b.succ0 = tgt
				b.succ1 = railIRNoBlock
				cfgChanged = true
			}
		} else if b.term == irTermBrTable && b.termCond != railIRNoVal {
			c := resolve(b.termCond)
			if c != railIRNoVal && f.nodes[c].op == irConstI32 {
				idx := uint32(f.nodes[c].imm64)
				tgt := b.succ0
				if idx < b.tableCount {
					tgt = f.tableTargets[b.tableStart+idx]
				}
				b.term = irTermJump
				b.termCond = railIRNoVal
				b.succ0 = tgt
				b.succ1 = railIRNoBlock
				b.tableStart = 0
				b.tableCount = 0
				cfgChanged = true
			}
		}
	}
	return cfgChanged
}

func (f *irFunc) fullUnrollOneSmallConstantLoop() bool {
	uMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(uMark)
	nBlks := len(f.blocks)
	nNodes := len(f.nodes)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, nBlks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for ri, bid := range f.rpo {
		rpoIdx[bid] = ri
	}
	inLoop := irArenaMake[bool](f.tmpArena, nBlks)
	loopBlks := irArenaCap[uint16](f.tmpArena, 40)

	resolve := func(v uint16) uint16 {
		for steps := 0; steps < 8 && v != railIRNoVal && int(v) < nNodes; steps++ {
			if f.nodes[v].op != irCopy || f.nodes[v].arg0 == railIRNoVal {
				break
			}
			v = f.nodes[v].arg0
		}
		return v
	}

	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || len(hdr.preds) != 2 {
			continue
		}
		var extPred, latchID uint16 = railIRNoBlock, railIRNoBlock
		for _, p := range hdr.preds {
			if rpoIdx[p] < 0 {
				continue
			}
			if rpoIdx[p] >= rpoIdx[hdrID] {
				if latchID != railIRNoBlock {
					latchID = railIRNoBlock
					break
				}
				latchID = p
			} else {
				if extPred != railIRNoBlock {
					extPred = railIRNoBlock
					break
				}
				extPred = p
			}
		}
		if extPred == railIRNoBlock || latchID == railIRNoBlock || latchID == hdrID {
			continue
		}

		// Collect natural loop blocks via backward BFS from latchID stopping at hdrID.
		for _, lb := range loopBlks {
			inLoop[lb] = false
		}
		loopBlks = loopBlks[:0]
		inLoop[hdrID] = true
		inLoop[latchID] = true
		loopBlks = append(loopBlks, hdrID, latchID)
		for q := 1; q < len(loopBlks); q++ {
			cur := loopBlks[q]
			if cur == hdrID {
				continue
			}
			for _, p := range f.blocks[cur].preds {
				if rpoIdx[p] >= 0 && !inLoop[p] {
					inLoop[p] = true
					loopBlks = append(loopBlks, p)
				}
			}
		}
		if len(loopBlks) < 2 || len(loopBlks) > 32 {
			continue
		}

		// Verify single-entry (all live preds of non-header loop blocks are inLoop)
		// and count body nodes, calls, and inner loops.
		singleEntry := true
		hasCall := false
		hasInnerLoop := false
		bodyNodes := 0
		for _, bid := range loopBlks {
			b := &f.blocks[bid]
			if bid != hdrID {
				if b.isLoopHdr {
					hasInnerLoop = true
				}
				for _, p := range b.preds {
					if rpoIdx[p] >= 0 && !inLoop[p] {
						singleEntry = false
						break
					}
				}
				if !singleEntry {
					break
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				bodyNodes++
				if nd.op == irCall || nd.op == irCallIndirect {
					hasCall = true
				}
			}
		}
		if !singleEntry || bodyNodes == 0 || bodyNodes > 260 {
			continue
		}

		// Determine loop exit form: top-tested (hdr branches to exit) or bottom-tested (latch branches to hdr/exit).
		latch := &f.blocks[latchID]
		topTested := false
		var exitID uint16 = railIRNoBlock
		var bodySucc uint16 = railIRNoBlock
		var condVal uint16 = railIRNoVal
		stayTrue := false
		if latch.term == irTermBranch && latch.termCond != railIRNoVal &&
			((latch.succ0 == hdrID && !inLoop[latch.succ1]) || (latch.succ1 == hdrID && !inLoop[latch.succ0])) {
			topTested = false
			condVal = latch.termCond
			if latch.succ0 == hdrID {
				exitID = latch.succ1
				stayTrue = true
			} else {
				exitID = latch.succ0
				stayTrue = false
			}
		} else if hdr.term == irTermBranch && hdr.termCond != railIRNoVal &&
			latch.term == irTermJump && latch.succ0 == hdrID &&
			((inLoop[hdr.succ0] && !inLoop[hdr.succ1]) || (inLoop[hdr.succ1] && !inLoop[hdr.succ0])) {
			topTested = true
			condVal = hdr.termCond
			if inLoop[hdr.succ0] {
				bodySucc = hdr.succ0
				exitID = hdr.succ1
				stayTrue = true
			} else {
				bodySucc = hdr.succ1
				exitID = hdr.succ0
				stayTrue = false
			}
		} else {
			continue
		}
		if exitID == railIRNoBlock || rpoIdx[exitID] < 0 {
			continue
		}
		if topTested {
			// In a top-tested loop, the (trips+1)-th header execution before exiting
			// is omitted by unrolling; require all live header nodes to be pure.
			hdrImpure := false
			for _, nid := range hdr.nodes {
				nd := &f.nodes[nid]
				if !nd.dead && nd.op != irNop && !nd.op.isPure() {
					hdrImpure = true
					break
				}
			}
			if hdrImpure {
				continue
			}
		}

		// Match constant-trip i32 induction variable against condVal.
		condVal = resolve(condVal)
		cnd := &f.nodes[condVal]
		if cnd.dead {
			continue
		}
		// Unwrap irI32Eqz around an i32 comparison (e.g. `i < 2; eqz; br_if exit`).
		if cnd.op == irI32Eqz && cnd.arg0 != railIRNoVal {
			if inner := resolve(cnd.arg0); inner != railIRNoVal && !f.nodes[inner].dead &&
				f.nodes[inner].op >= irI32Eq && f.nodes[inner].op <= irI32GeU {
				condVal = inner
				cnd = &f.nodes[inner]
				stayTrue = !stayTrue
			}
		}
		var cmpOp irOp
		var cmpVar uint16 = railIRNoVal
		var limitC uint32
		if cnd.op == irI32Eqz && cnd.arg0 != railIRNoVal {
			cmpOp = irI32Eq
			cmpVar = resolve(cnd.arg0)
			limitC = 0
		} else if cnd.op >= irI32Eq && cnd.op <= irI32GeU && cnd.arg0 != railIRNoVal && cnd.arg1 != railIRNoVal {
			a0 := resolve(cnd.arg0)
			a1 := resolve(cnd.arg1)
			if f.nodes[a1].op == irConstI32 && !f.nodes[a0].op.isConst() {
				cmpOp = cnd.op
				cmpVar = a0
				limitC = uint32(f.nodes[a1].imm64)
			} else if f.nodes[a0].op == irConstI32 && !f.nodes[a1].op.isConst() {
				cmpOp = swapI32CmpConstOp(cnd.op)
				cmpVar = a1
				limitC = uint32(f.nodes[a0].imm64)
			}
		}
		if cmpVar == railIRNoVal || cmpOp == irNop {
			continue
		}

		// Find matching header Phi ivPhi with constant init and constant add/sub step.
		var ivPhi, nextID uint16 = railIRNoVal, railIRNoVal
		var initC, stepC uint32
		for _, pnid := range hdr.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.op != irPhi || pnd.typ != mtI32 {
				continue
			}
			pd := &f.phis[pnd.arg0]
			if pd.inCount != 2 {
				continue
			}
			var extV, backV uint16 = railIRNoVal, railIRNoVal
			for k := uint16(0); k < pd.inCount; k++ {
				in := f.phiInputs[pd.inStart+uint32(k)]
				if in.pred == extPred {
					extV = resolve(in.val)
				} else if in.pred == latchID {
					backV = resolve(in.val)
				}
			}
			if extV == railIRNoVal || backV == railIRNoVal || f.nodes[extV].op != irConstI32 {
				continue
			}
			bn := &f.nodes[backV]
			if bn.dead || !inLoop[bn.block] {
				continue
			}
			var step uint32
			okStep := false
			if bn.op == irI32Add && bn.arg0 != railIRNoVal && bn.arg1 != railIRNoVal {
				ba0, ba1 := resolve(bn.arg0), resolve(bn.arg1)
				if ba0 == pnid && f.nodes[ba1].op == irConstI32 {
					step, okStep = uint32(f.nodes[ba1].imm64), true
				} else if ba1 == pnid && f.nodes[ba0].op == irConstI32 {
					step, okStep = uint32(f.nodes[ba0].imm64), true
				}
			} else if bn.op == irI32Sub && bn.arg0 != railIRNoVal && bn.arg1 != railIRNoVal {
				ba0, ba1 := resolve(bn.arg0), resolve(bn.arg1)
				if ba0 == pnid && f.nodes[ba1].op == irConstI32 {
					step, okStep = uint32(-int32(uint32(f.nodes[ba1].imm64))), true
				}
			}
			if !okStep || step == 0 {
				continue
			}
			if topTested {
				if cmpVar != pnid {
					continue
				}
			} else {
				if cmpVar != backV && cmpVar != pnid {
					continue
				}
			}
			ivPhi = pnid
			nextID = backV
			initC = uint32(f.nodes[extV].imm64)
			stepC = step
			break
		}
		if ivPhi == railIRNoVal {
			continue
		}

		// Simulate exact 32-bit trip count (2 <= trips <= 8).
		const maxTrips = 8
		trips := 0
		if topTested {
			v := initC
			for evalI32CmpConst(cmpOp, v, limitC) == stayTrue {
				trips++
				if trips > maxTrips {
					trips = 0
					break
				}
				v += stepC
			}
		} else {
			v := initC
			for {
				trips++
				if trips > maxTrips {
					trips = 0
					break
				}
				vNext := v + stepC
				testV := vNext
				if cmpVar == ivPhi {
					testV = v
				}
				if evalI32CmpConst(cmpOp, testV, limitC) != stayTrue {
					break
				}
				v = vNext
			}
		}
		if trips < 2 || trips > maxTrips {
			continue
		}

		// Size and profitability guards.
		maxExpanded := 360
		if trips == 2 {
			maxExpanded = 520
		}
		if bodyNodes*trips > maxExpanded || nNodes+bodyNodes*trips+32 >= railIRMaxNodes-256 || nBlks+len(loopBlks)*trips >= 4096 {
			continue
		}
		if trips > 2 && (hasCall || hasInnerLoop) {
			continue
		}
		ivHasBodyUse := false
		for _, bid := range loopBlks {
			b := &f.blocks[bid]
			for _, nid := range b.nodes {
				if nid == nextID || nid == condVal {
					continue
				}
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.arg0 == ivPhi || nd.arg1 == ivPhi || nd.arg2 == ivPhi {
					ivHasBodyUse = true
					break
				}
			}
			if !ivHasBodyUse && (b.term == irTermBranch || b.term == irTermBrTable) && b.termCond == ivPhi {
				ivHasBodyUse = true
			}
			if ivHasBodyUse {
				break
			}
		}
		if !ivHasBodyUse && (trips > 2 || bodyNodes > 140) {
			continue
		}

		// Check early exits and external uses of values defined inside loopBlks.
		hasEarlyExit := false
		var exitBlks []uint16
		seenExit := make([]bool, nBlks)
		addExit := func(t uint16) {
			if t != railIRNoBlock && int(t) < nBlks && !inLoop[t] && !seenExit[t] {
				seenExit[t] = true
				exitBlks = append(exitBlks, t)
			}
		}
		for _, bid := range loopBlks {
			b := &f.blocks[bid]
			checkEdge := func(t uint16, isMainExit bool) {
				if t == railIRNoBlock || inLoop[t] {
					return
				}
				addExit(t)
				if !isMainExit {
					hasEarlyExit = true
				}
			}
			switch b.term {
			case irTermJump:
				checkEdge(b.succ0, false)
			case irTermBranch:
				main0 := (!topTested && bid == latchID && b.succ0 == exitID) || (topTested && bid == hdrID && b.succ0 == exitID)
				main1 := (!topTested && bid == latchID && b.succ1 == exitID) || (topTested && bid == hdrID && b.succ1 == exitID)
				checkEdge(b.succ0, main0)
				checkEdge(b.succ1, main1)
			case irTermBrTable:
				checkEdge(b.succ0, false)
				for k := uint32(0); k < b.tableCount; k++ {
					checkEdge(f.tableTargets[b.tableStart+k], false)
				}
			}
		}

		// Identify values defined in loopBlks.
		defInLoop := make([]bool, nNodes)
		hdrPhiBack := make([]uint16, nNodes)
		hdrPhiExt := make([]uint16, nNodes)
		for i := range hdrPhiBack {
			hdrPhiBack[i] = railIRNoVal
			hdrPhiExt[i] = railIRNoVal
		}
		for _, bid := range loopBlks {
			b := &f.blocks[bid]
			for _, pnid := range b.phis {
				if !f.nodes[pnid].dead {
					defInLoop[pnid] = true
				}
			}
			for _, nid := range b.nodes {
				if !f.nodes[nid].dead {
					defInLoop[nid] = true
				}
			}
		}
		for _, pnid := range hdr.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.op != irPhi {
				continue
			}
			pd := &f.phis[pnd.arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				in := f.phiInputs[pd.inStart+uint32(k)]
				if in.pred == extPred {
					hdrPhiExt[pnid] = in.val
				} else if in.pred == latchID {
					hdrPhiBack[pnid] = in.val
				}
			}
		}

		// Verify external uses are safe.
		extUseUnsafe := false
		for _, bid := range f.rpo {
			if inLoop[bid] {
				continue
			}
			b := &f.blocks[bid]
			checkExtVal := func(v uint16) bool {
				if v == railIRNoVal || int(v) >= nNodes || !defInLoop[v] {
					return false
				}
				if hasEarlyExit {
					return true
				}
				if topTested && hdrPhiBack[v] == railIRNoVal {
					return true
				}
				return false
			}
			for _, pnid := range b.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead || pnd.op != irPhi {
					continue
				}
				pd := &f.phis[pnd.arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					in := f.phiInputs[pd.inStart+uint32(k)]
					if in.pred != railIRNoBlock && int(in.pred) < nBlks && !inLoop[in.pred] && checkExtVal(in.val) {
						extUseUnsafe = true
						break
					}
					if topTested && in.pred == hdrID && in.val != railIRNoVal && int(in.val) < nNodes && defInLoop[in.val] && hdrPhiBack[in.val] == railIRNoVal {
						extUseUnsafe = true
						break
					}
				}
				if extUseUnsafe {
					break
				}
			}
			if extUseUnsafe {
				break
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if checkExtVal(nd.arg0) || checkExtVal(nd.arg1) || checkExtVal(nd.arg2) {
					extUseUnsafe = true
					break
				}
				if (nd.op == irCall || nd.op == irCallIndirect) && nd.arg1 > 0 {
					for ai := uint16(0); ai < nd.arg1; ai++ {
						if checkExtVal(f.extraArgs[uint32(nd.arg0)+uint32(ai)]) {
							extUseUnsafe = true
							break
						}
					}
					if !extUseUnsafe && nd.op == irCallIndirect && checkExtVal(nd.arg2) {
						extUseUnsafe = true
					}
					if extUseUnsafe {
						break
					}
				}
			}
			if extUseUnsafe {
				break
			}
			if (b.term == irTermBranch || b.term == irTermBrTable || b.term == irTermReturn) && checkExtVal(b.termCond) {
				extUseUnsafe = true
				break
			}
		}
		if extUseUnsafe {
			continue
		}

		// Perform full unrolling: clone loopBlks for iter = 0..trips-1.
		blkMaps := make([][]uint16, trips)
		nodeMaps := make([][]uint16, trips)
		for iter := 0; iter < trips; iter++ {
			bm := make([]uint16, nBlks)
			for i := range bm {
				bm[i] = railIRNoBlock
			}
			nm := make([]uint16, nNodes)
			for i := range nm {
				nm[i] = railIRNoVal
			}
			for _, oldB := range loopBlks {
				newB := uint16(len(f.blocks))
				bm[oldB] = newB
				orig := f.blocks[oldB]
				ld := orig.loopDepth
				if ld > 0 {
					ld--
				}
				isHdr := orig.isLoopHdr && oldB != hdrID
				f.blocks = append(f.blocks, irBlock{
					id:        newB,
					loopDepth: ld,
					isLoopHdr: isHdr,
					term:      orig.term,
					termCond:  orig.termCond,
					succ0:     orig.succ0,
					succ1:     orig.succ1,
				})
			}
			// Map header Phis directly to entry values (iter 0) or previous iteration's backedge values.
			for _, pnid := range hdr.phis {
				if f.nodes[pnid].dead {
					continue
				}
				if iter == 0 {
					nm[pnid] = hdrPhiExt[pnid]
				} else {
					bv := hdrPhiBack[pnid]
					if bv != railIRNoVal && int(bv) < nNodes && nodeMaps[iter-1][bv] != railIRNoVal {
						nm[pnid] = nodeMaps[iter-1][bv]
					} else {
						nm[pnid] = bv
					}
				}
			}
			// Clone non-header Phis.
			for _, oldB := range loopBlks {
				if oldB == hdrID {
					continue
				}
				newB := bm[oldB]
				for _, oldPhi := range f.blocks[oldB].phis {
					pnd := f.nodes[oldPhi]
					if pnd.dead || pnd.op != irPhi {
						continue
					}
					origPD := f.phis[pnd.arg0]
					newInStart := uint32(len(f.phiInputs))
					var newInCount uint16
					for k := uint16(0); k < origPD.inCount; k++ {
						in := f.phiInputs[origPD.inStart+uint32(k)]
						if int(in.pred) < nBlks && bm[in.pred] != railIRNoBlock {
							f.phiInputs = append(f.phiInputs, irPhiInput{pred: bm[in.pred], val: in.val})
							newInCount++
						}
					}
					if newInCount == 0 {
						continue
					}
					newPDIdx := uint16(len(f.phis))
					f.phis = append(f.phis, irPhiDesc{
						local:   origPD.local,
						typ:     origPD.typ,
						block:   newB,
						inStart: newInStart,
						inCount: newInCount,
						inCap:   newInCount,
					})
					newNID := uint16(len(f.nodes))
					newNode := pnd
					newNode.block = newB
					newNode.arg0 = newPDIdx
					newNode.physReg = regNone
					newNode.homeSlot = railIRNoSlot
					f.nodes = append(f.nodes, newNode)
					f.blocks[newB].phis = append(f.blocks[newB].phis, newNID)
					nm[oldPhi] = newNID
				}
			}
			// Clone body nodes.
			for _, oldB := range loopBlks {
				newB := bm[oldB]
				for _, oldNID := range f.blocks[oldB].nodes {
					nd := f.nodes[oldNID]
					if nd.dead {
						continue
					}
					newNID := uint16(len(f.nodes))
					newNode := nd
					newNode.block = newB
					newNode.physReg = regNone
					newNode.homeSlot = railIRNoSlot
					if (nd.op == irCall || nd.op == irCallIndirect) && nd.arg1 > 0 {
						start := uint32(len(f.extraArgs))
						for ai := uint16(0); ai < nd.arg1; ai++ {
							f.extraArgs = append(f.extraArgs, f.extraArgs[uint32(nd.arg0)+uint32(ai)])
						}
						newNode.arg0 = uint16(start)
					}
					f.nodes = append(f.nodes, newNode)
					f.blocks[newB].nodes = append(f.blocks[newB].nodes, newNID)
					nm[oldNID] = newNID
				}
			}
			blkMaps[iter] = bm
			nodeMaps[iter] = nm
		}

		// Remap operands and terminators for each unrolled iteration.
		for iter := 0; iter < trips; iter++ {
			bm := blkMaps[iter]
			nm := nodeMaps[iter]
			mapVal := func(v uint16) uint16 {
				if v != railIRNoVal && int(v) < nNodes && nm[v] != railIRNoVal {
					return nm[v]
				}
				return v
			}
			mapBlk := func(t uint16) uint16 {
				if t != railIRNoBlock && int(t) < nBlks && bm[t] != railIRNoBlock {
					return bm[t]
				}
				return t
			}
			for _, oldB := range loopBlks {
				newB := bm[oldB]
				for _, pnid := range f.blocks[newB].phis {
					pd := &f.phis[f.nodes[pnid].arg0]
					for k := uint16(0); k < pd.inCount; k++ {
						in := &f.phiInputs[pd.inStart+uint32(k)]
						in.val = mapVal(in.val)
					}
				}
				for _, nid := range f.blocks[newB].nodes {
					nd := &f.nodes[nid]
					if nd.op == irCall || nd.op == irCallIndirect {
						for ai := uint16(0); ai < nd.arg1; ai++ {
							idx := uint32(nd.arg0) + uint32(ai)
							f.extraArgs[idx] = mapVal(f.extraArgs[idx])
						}
						if nd.op == irCallIndirect {
							nd.arg2 = mapVal(nd.arg2)
						}
					} else {
						nd.arg0 = mapVal(nd.arg0)
						nd.arg1 = mapVal(nd.arg1)
						nd.arg2 = mapVal(nd.arg2)
					}
				}
				nb := &f.blocks[newB]
				if topTested && oldB == hdrID {
					nb.term = irTermJump
					nb.termCond = railIRNoVal
					nb.succ0 = bm[bodySucc]
					nb.succ1 = railIRNoBlock
				} else if oldB == latchID {
					nb.term = irTermJump
					nb.termCond = railIRNoVal
					if iter+1 < trips {
						nb.succ0 = blkMaps[iter+1][hdrID]
					} else {
						nb.succ0 = exitID
					}
					nb.succ1 = railIRNoBlock
				} else {
					nb.termCond = mapVal(nb.termCond)
					nb.succ0 = mapBlk(nb.succ0)
					nb.succ1 = mapBlk(nb.succ1)
					if nb.term == irTermBrTable {
						origB := f.blocks[oldB]
						nb.tableStart = uint32(len(f.tableTargets))
						nb.tableCount = origB.tableCount
						for k := uint32(0); k < origB.tableCount; k++ {
							f.tableTargets = append(f.tableTargets, mapBlk(f.tableTargets[origB.tableStart+k]))
						}
					}
				}
			}
		}

		// Helper for final value of a loop-defined node at the main loop exit.
		finalExitVal := func(v uint16) uint16 {
			if v == railIRNoVal || int(v) >= nNodes || !defInLoop[v] {
				return v
			}
			if topTested && hdrPhiBack[v] != railIRNoVal {
				bv := hdrPhiBack[v]
				if bv != railIRNoVal && int(bv) < nNodes && nodeMaps[trips-1][bv] != railIRNoVal {
					return nodeMaps[trips-1][bv]
				}
				return bv
			}
			if nodeMaps[trips-1][v] != railIRNoVal {
				return nodeMaps[trips-1][v]
			}
			return v
		}

		// Append exit Phi inputs for all cloned exit edges.
		for _, obid := range exitBlks {
			for _, pnid := range f.blocks[obid].phis {
				pnd := &f.nodes[pnid]
				if pnd.dead || pnd.op != irPhi {
					continue
				}
				pd := &f.phis[pnd.arg0]
				var extraIns []irPhiInput
				for k := uint16(0); k < pd.inCount; k++ {
					in := f.phiInputs[pd.inStart+uint32(k)]
					if in.pred == railIRNoBlock || int(in.pred) >= nBlks || !inLoop[in.pred] {
						continue
					}
					if obid == exitID && ((!topTested && in.pred == latchID) || (topTested && in.pred == hdrID)) {
						extraIns = append(extraIns, irPhiInput{
							pred: blkMaps[trips-1][latchID],
							val:  finalExitVal(in.val),
						})
					} else {
						for iter := 0; iter < trips; iter++ {
							v := in.val
							if v != railIRNoVal && int(v) < nNodes && nodeMaps[iter][v] != railIRNoVal {
								v = nodeMaps[iter][v]
							}
							extraIns = append(extraIns, irPhiInput{
								pred: blkMaps[iter][in.pred],
								val:  v,
							})
						}
					}
				}
				if len(extraIns) > 0 {
					newStart := uint32(len(f.phiInputs))
					for k := uint16(0); k < pd.inCount; k++ {
						f.phiInputs = append(f.phiInputs, f.phiInputs[pd.inStart+uint32(k)])
					}
					f.phiInputs = append(f.phiInputs, extraIns...)
					pd.inStart = newStart
					pd.inCount += uint16(len(extraIns))
					pd.inCap = pd.inCount
				}
			}
		}

		// If there are no early exits, remap any direct external uses of loop values to finalExitVal.
		if !hasEarlyExit {
			for _, bid := range f.rpo {
				if inLoop[bid] {
					continue
				}
				b := &f.blocks[bid]
				for _, pnid := range b.phis {
					pnd := &f.nodes[pnid]
					if pnd.dead || pnd.op != irPhi {
						continue
					}
					pd := &f.phis[pnd.arg0]
					for k := uint16(0); k < pd.inCount; k++ {
						in := &f.phiInputs[pd.inStart+uint32(k)]
						if in.pred != railIRNoBlock && int(in.pred) < nBlks && !inLoop[in.pred] {
							in.val = finalExitVal(in.val)
						}
					}
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead {
						continue
					}
					if nd.op == irCall || nd.op == irCallIndirect {
						for ai := uint16(0); ai < nd.arg1; ai++ {
							idx := uint32(nd.arg0) + uint32(ai)
							f.extraArgs[idx] = finalExitVal(f.extraArgs[idx])
						}
						if nd.op == irCallIndirect {
							nd.arg2 = finalExitVal(nd.arg2)
						}
					} else {
						nd.arg0 = finalExitVal(nd.arg0)
						nd.arg1 = finalExitVal(nd.arg1)
						nd.arg2 = finalExitVal(nd.arg2)
					}
				}
				if b.term == irTermBranch || b.term == irTermBrTable || b.term == irTermReturn {
					b.termCond = finalExitVal(b.termCond)
				}
			}
		}

		// Redirect extPred from hdrID -> blkMaps[0][hdrID].
		ep := &f.blocks[extPred]
		if ep.succ0 == hdrID {
			ep.succ0 = blkMaps[0][hdrID]
		}
		if ep.succ1 == hdrID {
			ep.succ1 = blkMaps[0][hdrID]
		}
		if ep.term == irTermBrTable {
			for k := uint32(0); k < ep.tableCount; k++ {
				if f.tableTargets[ep.tableStart+k] == hdrID {
					f.tableTargets[ep.tableStart+k] = blkMaps[0][hdrID]
				}
			}
		}
		return true
	}
	return false
}
