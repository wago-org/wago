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
	for round := 0; round < 3; round++ {
		if !f.unswitchOneLoop() {
			break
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

func (f *irFunc) unswitchOneLoop() bool {
	nBlks := len(f.blocks)
	nNodes := len(f.nodes)
	rpoIdx := make([]int, nBlks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for ri, bid := range f.rpo {
		rpoIdx[bid] = ri
	}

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
		inL := make([]bool, nBlks)
		inL[hdrID] = true
		loopBlks := make([]uint16, 0, 16)
		loopBlks = append(loopBlks, hdrID)
		stack := make([]uint16, 0, 16)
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
					if len(loopBlks) > 20 {
						innermost = false
						break
					}
				}
			}
		}
		if !innermost || len(loopBlks) < 3 || len(loopBlks) > 20 {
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
		return true
	}
	return false
}
