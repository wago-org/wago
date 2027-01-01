// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"math/bits"
)

func (f *Func) threadConstBranchEdges(allowShortCircuit bool) bool {
	if len(f.Blocks) < 3 {
		return false
	}
	// Fast O(blocks) pre-check: only build the whole-function use-count table if
	// at least one non-header branch block is controlled by a Phi (or eqz(Phi)).
	hasCand := false
	for _, mID := range f.RPO {
		m := &f.Blocks[mID]
		if mID == 0 || m.IsLoopHdr || m.Term != TermBranch || m.TermCond == NoVal ||
			m.Succ0 == NoBlock || m.Succ1 == NoBlock || m.Succ0 == m.Succ1 || len(m.Phis) == 0 {
			continue
		}
		phiID := m.TermCond
		if int(phiID) < len(f.Nodes) && f.Nodes[phiID].Op == OpI32Eqz && f.Nodes[phiID].Arg0 != NoVal {
			phiID = f.Nodes[phiID].Arg0
		}
		if int(phiID) < len(f.Nodes) && !f.Nodes[phiID].Dead && f.Nodes[phiID].Op == OpPhi && f.Nodes[phiID].Block == mID {
			hasCand = true
			break
		}
	}
	if !hasCand {
		return false
	}
	// Count all uses, including branch conditions. A Phi may also be the
	// condition of a different block's branch, so the candidate's own branch
	// must be its only use.
	nNodes := len(f.Nodes)
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	otherUses := SlabMake[uint16](f.TmpSlab, nNodes)
	addUse := func(v uint16) {
		if v != NoVal && int(v) < nNodes && otherUses[v] < 2 {
			otherUses[v]++
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, pnid := range b.Phis {
			if f.Nodes[pnid].Dead {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				addUse(f.PhiInputs[p.InStart+uint32(k)].Val)
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.forEachNodeUse(nd, addUse)
		}
		if b.TermCond != NoVal {
			addUse(b.TermCond)
		}
	}

	changed := false
	for _, mID := range f.RPO {
		m := &f.Blocks[mID]
		if mID == 0 || m.IsLoopHdr || m.Term != TermBranch || m.TermCond == NoVal ||
			m.Succ0 == NoBlock || m.Succ1 == NoBlock || m.Succ0 == m.Succ1 {
			continue
		}
		// Unwrap a single in-block OpI32Eqz(phi) branch condition (common in Wasm short-circuit &&/||).
		phiID := m.TermCond
		invertCond := false
		if int(phiID) < len(f.Nodes) && f.Nodes[phiID].Op == OpI32Eqz &&
			f.Nodes[phiID].Block == mID && otherUses[phiID] == 1 && f.Nodes[phiID].Arg0 != NoVal {
			invertCond = true
			phiID = f.Nodes[phiID].Arg0
		}
		// Require M to have no live non-const nodes (other than an unwrapped OpI32Eqz termCond).
		hasLiveNode := false
		for _, nid := range m.Nodes {
			if invertCond && nid == m.TermCond {
				continue
			}
			nd := &f.Nodes[nid]
			if !nd.Dead && !nd.Op.IsConst() && nd.Op != OpNop {
				hasLiveNode = true
				break
			}
		}
		if hasLiveNode {
			continue
		}
		// Require phiID to be M's sole live Phi and unused anywhere else.
		condNd := &f.Nodes[phiID]
		if condNd.Dead || condNd.Op != OpPhi || condNd.Block != mID || condNd.Typ != MtI32 || otherUses[phiID] != 1 {
			continue
		}
		livePhis := 0
		for _, pnid := range m.Phis {
			if !f.Nodes[pnid].Dead {
				livePhis++
			}
		}
		if livePhis != 1 {
			continue
		}
		p := &f.Phis[condNd.Arg0]
		if p.InCount < 2 {
			continue
		}
		// Inspect each incoming edge P -> M.
		origSucc0, origSucc1 := m.Succ0, m.Succ1
		hoistedConsts := false
		hoistMConsts := func() {
			if hoistedConsts {
				return
			}
			hoistedConsts = true
			b0 := &f.Blocks[0]
			kept := m.Nodes[:0]
			for _, nid := range m.Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && nd.Op.IsConst() {
					nd.Block = 0
					if b0.Term == TermBranch && b0.TermCond != NoVal && len(b0.Nodes) > 0 && b0.Nodes[len(b0.Nodes)-1] == b0.TermCond {
						last := b0.Nodes[len(b0.Nodes)-1]
						b0.Nodes[len(b0.Nodes)-1] = nid
						b0.Nodes = SlabAppendOne(f.Slab, b0.Nodes, last)
					} else {
						b0.Nodes = SlabAppendOne(f.Slab, b0.Nodes, nid)
					}
					continue
				}
				kept = append(kept, nid)
			}
			m.Nodes = kept
		}
		for k := uint16(0); k < p.InCount; {
			inp := f.PhiInputs[p.InStart+uint32(k)]
			predID := inp.Pred
			if predID == NoBlock || predID == mID || inp.Val == NoVal || int(inp.Val) >= len(f.Nodes) {
				k++
				continue
			}
			pb := &f.Blocks[predID]
			vn := &f.Nodes[inp.Val]
			knownVal := false
			isTrue := false
			if vn.Op == OpConstI32 {
				knownVal = true
				isTrue = vn.Imm64 != 0
			} else if allowShortCircuit && pb.Term == TermBranch && pb.TermCond != NoVal && pb.Succ0 != pb.Succ1 {
				if pb.TermCond == inp.Val {
					if pb.Succ0 == mID {
						knownVal, isTrue = true, true
					} else if pb.Succ1 == mID {
						knownVal, isTrue = true, false
					}
				} else if int(pb.TermCond) < len(f.Nodes) && f.Nodes[pb.TermCond].Op == OpI32Eqz && f.Nodes[pb.TermCond].Arg0 == inp.Val {
					if pb.Succ0 == mID {
						knownVal, isTrue = true, false
					} else if pb.Succ1 == mID {
						knownVal, isTrue = true, true
					}
				}
			}
			if !knownVal {
				k++
				continue
			}
			if invertCond {
				isTrue = !isTrue
			}
			tgtID := m.Succ1
			if isTrue {
				tgtID = m.Succ0
			}
			if tgtID == mID || tgtID == predID {
				k++
				continue
			}
			// Check whether target can accept the threaded edge from predID.
			// If target has live Phis, require !tgt.IsLoopHdr and that every live Phi
			// has an incoming value from mID not defined in mID (so it dominates predID).
			tgt := &f.Blocks[tgtID]
			tgtHasPhi := false
			tgtPhiOK := true
			for _, pnid := range tgt.Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				tgtHasPhi = true
				if tgt.IsLoopHdr {
					tgtPhiOK = false
					break
				}
				tp := &f.Phis[f.Nodes[pnid].Arg0]
				found := false
				for ti := uint16(0); ti < tp.InCount; ti++ {
					tinp := f.PhiInputs[tp.InStart+uint32(ti)]
					if tinp.Pred == mID {
						if tinp.Val == NoVal || int(tinp.Val) >= len(f.Nodes) ||
							f.Nodes[tinp.Val].Block == mID || tinp.Val == m.TermCond || tinp.Val == phiID {
							tgtPhiOK = false
						}
						found = true
						break
					}
				}
				if !found || !tgtPhiOK {
					tgtPhiOK = false
					break
				}
			}
			if tgtHasPhi && !tgtPhiOK {
				k++
				continue
			}
			if pb.Term != TermJump && pb.Term != TermBranch {
				k++
				continue
			}
			if pb.Succ0 == tgtID || pb.Succ1 == tgtID {
				k++
				continue
			}
			if pb.Term == TermBranch && pb.Succ0 == mID && pb.Succ1 == mID {
				k++
				continue
			}
			alreadyPred := false
			for _, pr := range tgt.Preds {
				if pr == predID {
					alreadyPred = true
					break
				}
			}
			if alreadyPred {
				k++
				continue
			}
			if pb.Succ0 == mID {
				pb.Succ0 = tgtID
			} else if pb.Succ1 == mID {
				pb.Succ1 = tgtID
			} else {
				k++
				continue
			}
			hoistMConsts()
			tgt.Preds = SlabAppendOne(f.Slab,

				tgt.Preds, predID)
			if tgtHasPhi {
				for _, pnid := range tgt.Phis {
					if f.Nodes[pnid].Dead {
						continue
					}
					phiIdx := f.Nodes[pnid].Arg0
					tp := &f.Phis[phiIdx]
					for ti := uint16(0); ti < tp.InCount; ti++ {
						tinp := f.PhiInputs[tp.InStart+uint32(ti)]
						if tinp.Pred == mID {
							f.AppendPhiInputAlloc(phiIdx, predID, tinp.Val)
							break
						}
					}
				}
			}
			for pi, pr := range m.Preds {
				if pr == predID {
					m.Preds = append(m.Preds[:pi], m.Preds[pi+1:]...)
					break
				}
			}
			last := p.InCount - 1
			if k < last {
				f.PhiInputs[p.InStart+uint32(k)] = f.PhiInputs[p.InStart+uint32(last)]
			}
			p.InCount--
			changed = true
		}
		if p.InCount == 1 {
			soleVal := f.PhiInputs[p.InStart].Val
			condNd.Op = OpCopy
			condNd.Arg0 = soleVal
			condNd.Arg1 = NoVal
			condNd.Arg2 = NoVal
			p.InCount = 0
			m.Phis = m.Phis[:0]
			m.Nodes = SlabPrependOneU16(f.Slab, phiID, m.Nodes)
		} else if p.InCount == 0 {
			condNd.Dead = true
			if invertCond {
				f.Nodes[m.TermCond].Dead = true
			}
			m.Phis = m.Phis[:0]
			m.Term = TermNone
			m.TermCond = NoVal
			m.Succ0, m.Succ1 = NoBlock, NoBlock
			pruneDeadPred := func(sID uint16) {
				if sID == NoBlock || int(sID) >= len(f.Blocks) {
					return
				}
				sb := &f.Blocks[sID]
				wp := 0
				for _, pr := range sb.Preds {
					if pr != mID {
						sb.Preds[wp] = pr
						wp++
					}
				}
				sb.Preds = sb.Preds[:wp]
				for _, pnid := range sb.Phis {
					if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
						continue
					}
					sp := &f.Phis[f.Nodes[pnid].Arg0]
					for si := uint16(0); si < sp.InCount; {
						if f.PhiInputs[sp.InStart+uint32(si)].Pred == mID {
							last := sp.InCount - 1
							if si < last {
								f.PhiInputs[sp.InStart+uint32(si)] = f.PhiInputs[sp.InStart+uint32(last)]
							}
							sp.InCount--
						} else {
							si++
						}
					}
				}
			}
			pruneDeadPred(origSucc0)
			if origSucc1 != origSucc0 {
				pruneDeadPred(origSucc1)
			}
		}
	}
	if changed {
		f.ComputeRPO()
	}
	return changed
}

// mergeSinglePredBlocks merges trivial `A -> jump B` chains where B is not a
// loop header, has A as its sole predecessor, and has no live Phis. Exposes
// straight-line fusion opportunities (such as CMP+CCMP branch fusion after
// constant-edge jump threading or if-conversion) and removes redundant jumps.
func (f *Func) mergeSinglePredBlocks() bool {
	if len(f.Blocks) < 2 || len(f.RPO) < 2 {
		return false
	}
	hasLivePhi := func(b *Block) bool {
		for _, pnid := range b.Phis {
			if !f.Nodes[pnid].Dead {
				return true
			}
		}
		return false
	}
	succHasPred := func(s, pred uint16) bool {
		if s == NoBlock {
			return false
		}
		for _, p := range f.Blocks[s].Preds {
			if p == pred {
				return true
			}
		}
		return false
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	deadBlk := SlabMake[bool](f.TmpSlab, len(f.Blocks))
	var mergedInto []uint16
	changed := false
	for _, aID := range f.RPO {
		if deadBlk[aID] {
			continue
		}
		for {
			a := &f.Blocks[aID]
			if a.Term != TermJump || a.Succ0 == NoBlock || a.Succ0 == aID {
				break
			}
			bID := a.Succ0
			if bID == 0 || deadBlk[bID] {
				break
			}
			b := &f.Blocks[bID]
			if b.IsLoopHdr || b.LoopDepth != a.LoopDepth || len(b.Preds) != 1 || b.Preds[0] != aID || hasLivePhi(b) {
				break
			}
			// Avoid creating duplicate predecessor edges on any successor of B.
			dup := false
			switch b.Term {
			case TermJump:
				dup = succHasPred(b.Succ0, aID)
			case TermBranch:
				dup = succHasPred(b.Succ0, aID) || succHasPred(b.Succ1, aID)
			case TermBrTable:
				dup = succHasPred(b.Succ0, aID)
				for k := uint32(0); k < b.TableCount && !dup; k++ {
					if succHasPred(f.TableTargets[b.TableStart+k], aID) {
						dup = true
					}
				}
			}
			if dup {
				break
			}
			for _, nid := range b.Nodes {
				if !f.Nodes[nid].Dead {
					f.Nodes[nid].Block = aID
					a.Nodes = SlabAppendOne(f.Slab,

						a.Nodes, nid)
				}
			}
			b.Nodes = b.Nodes[:0]
			a.Term = b.Term
			a.TermTrapCode = b.TermTrapCode
			a.TermCond = b.TermCond
			for a.TermCond != NoVal && int(a.TermCond) < len(f.Nodes) && f.Nodes[a.TermCond].Op == OpCopy && f.Nodes[a.TermCond].Arg0 != NoVal {
				a.TermCond = f.Nodes[a.TermCond].Arg0
			}
			a.Succ0 = b.Succ0
			a.Succ1 = b.Succ1
			a.TableStart = b.TableStart
			a.TableCount = b.TableCount
			retarget := func(s uint16) {
				if s == NoBlock {
					return
				}
				sb := &f.Blocks[s]
				for i, p := range sb.Preds {
					if p == bID {
						sb.Preds[i] = aID
					}
				}
				for _, pnid := range sb.Phis {
					if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
						continue
					}
					p := &f.Phis[f.Nodes[pnid].Arg0]
					for k := uint16(0); k < p.InCount; k++ {
						if f.PhiInputs[p.InStart+uint32(k)].Pred == bID {
							f.PhiInputs[p.InStart+uint32(k)].Pred = aID
						}
					}
				}
			}
			switch a.Term {
			case TermJump:
				retarget(a.Succ0)
			case TermBranch:
				retarget(a.Succ0)
				if a.Succ1 != a.Succ0 {
					retarget(a.Succ1)
				}
			case TermBrTable:
				retarget(a.Succ0)
				seen := make(map[uint16]bool, a.TableCount+1)
				seen[a.Succ0] = true
				for k := uint32(0); k < a.TableCount; k++ {
					t := f.TableTargets[a.TableStart+k]
					if !seen[t] {
						seen[t] = true
						retarget(t)
					}
				}
			}
			if f.HasAnyLoop {
				if mergedInto == nil {
					mergedInto = SlabMake[uint16](f.TmpSlab, len(f.Blocks))
					for i := range mergedInto {
						mergedInto[i] = NoBlock
					}
				}
				mergedInto[bID] = aID
			}
			b.Term = TermNone
			b.Succ0, b.Succ1 = NoBlock, NoBlock
			b.Preds = b.Preds[:0]
			deadBlk[bID] = true
			changed = true
		}
	}
	if mergedInto != nil {
		for bi := range f.Blocks {
			le := f.Blocks[bi].LoopEndBlk
			if le != NoBlock && int(le) < len(mergedInto) && mergedInto[le] != NoBlock {
				for int(le) < len(mergedInto) && mergedInto[le] != NoBlock {
					le = mergedInto[le]
				}
				f.Blocks[bi].LoopEndBlk = le
			}
		}
	}
	if changed {
		f.ComputeRPO()
	}
	return changed
}

// foldSafeLoadOffsets folds `load(i32.add(base, K), O)` into `load(base, K+O)`
// within a side-effect-free segment of a block whenever the same segment also
// executes `load(base, M)` with `M >= K+O`. Because any 32-bit wrap of `base+K`
// implies `base+M >= 2^32` (guaranteeing an OOB trap in the same segment with
// zero observable side effects), folding is bit-exact and unlocks aligned LDP
// load-pairing across consecutive vector/scalar loads.
// foldSafeLoadOffsets folds safe constant address additions into load/store offsets.

func (f *Func) sinkColdExitPureNodes() bool {
	nNodes := len(f.Nodes)
	if nNodes < 8 {
		return false
	}
	isSinkablePure := func(nd *Node) bool {
		if !nd.Op.IsPure() || nd.Op.IsConst() || nd.Op.IsCompare() {
			return false
		}
		switch nd.Op {
		case OpParam, OpPhi, OpNop, OpCopy, OpSelect, OpHostBase, OpHostConstBase, OpConstV128, OpGCV6RefFunc:
			return false
		}
		return true
	}
	// Only sink into non-return outer-loop blocks when the sunk node does not
	// increase live-out register pressure (at most 1 non-constant operand).
	nonConstArgs := func(nd *Node) int {
		cnt := 0
		args, n, extra := f.NodeArgs(nd)
		if extra != nil {
			for _, v := range extra {
				if v != NoVal && int(v) < nNodes && !f.Nodes[v].Op.IsConst() {
					cnt++
				}
			}
		} else {
			for i := 0; i < n; i++ {
				v := args[i]
				if v != NoVal && int(v) < nNodes && !f.Nodes[v].Op.IsConst() {
					cnt++
				}
			}
		}
		return cnt
	}
	isColdReturnExit := func(eb *Block) bool {
		if eb.Term == TermReturn {
			return true
		}
		return eb.Term == TermJump && eb.Succ0 != NoBlock && f.Blocks[eb.Succ0].Term == TermReturn
	}
	isColdLoopExit := func(eb *Block, loopDepth uint8) bool {
		return eb.LoopDepth == 0 || isColdReturnExit(eb)
	}
	// Fast pre-check: skip allocation/scan when no loop block has a dedicated cold exit.
	hasColdExit := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.LoopDepth == 0 || b.Term != TermBranch {
			continue
		}
		if (b.Succ0 != NoBlock && b.Succ0 != bid && len(f.Blocks[b.Succ0].Preds) == 1 && f.Blocks[b.Succ0].Preds[0] == bid && isColdLoopExit(&f.Blocks[b.Succ0], b.LoopDepth)) ||
			(b.Succ1 != NoBlock && b.Succ1 != bid && len(f.Blocks[b.Succ1].Preds) == 1 && f.Blocks[b.Succ1].Preds[0] == bid && isColdLoopExit(&f.Blocks[b.Succ1], b.LoopDepth)) {
			hasColdExit = true
			break
		}
	}
	if !hasColdExit {
		return false
	}
	changed := false
	// Run up to 4 rounds (stopping immediately when converged) so chained exit-only ops sink together.
	const multiUse uint16 = 0xFFFE
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	useBlk := SlabMakeNoZero[uint16](f.TmpSlab, nNodes)
	for round := 0; round < 4; round++ {
		for i := range useBlk {
			useBlk[i] = NoBlock
		}
		markUse := func(v, blk uint16) {
			if v == NoVal || int(v) >= nNodes {
				return
			}
			if useBlk[v] == NoBlock {
				useBlk[v] = blk
			} else if useBlk[v] != blk {
				useBlk[v] = multiUse
			}
		}
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if b.TermCond != NoVal {
				markUse(b.TermCond, bid)
			}
			for _, pnid := range b.Phis {
				if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
					continue
				}
				p := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < p.InCount; k++ {
					markUse(f.PhiInputs[p.InStart+uint32(k)].Val, multiUse)
				}
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				args, n, extra := f.NodeArgs(nd)
				if extra != nil {
					for _, v := range extra {
						markUse(v, bid)
					}
				} else {
					for i := 0; i < n; i++ {
						markUse(args[i], bid)
					}
				}
			}
		}

		roundChanged := false
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if b.LoopDepth == 0 || b.Term != TermBranch {
				continue
			}
			checkExit := func(s uint16) bool {
				return s != NoBlock && s != bid && len(f.Blocks[s].Preds) == 1 && f.Blocks[s].Preds[0] == bid && isColdLoopExit(&f.Blocks[s], b.LoopDepth)
			}
			e0OK := checkExit(b.Succ0)
			e1OK := checkExit(b.Succ1)
			if !e0OK && !e1OK {
				continue
			}
			// Walk backwards so sunk nodes keep topological order when prepended to E.Nodes.
			// Compact kept nodes in place (zero allocation, stays on f.Slab).
			origLen := len(b.Nodes)
			w := origLen
			for i := origLen - 1; i >= 0; i-- {
				nid := b.Nodes[i]
				nd := &f.Nodes[nid]
				if !nd.Dead && isSinkablePure(nd) {
					ub := useBlk[nid]
					if (e0OK && ub == b.Succ0) || (e1OK && ub == b.Succ1) {
						eb := &f.Blocks[ub]
						if !isColdReturnExit(eb) && nonConstArgs(nd) > 1 {
							w--
							b.Nodes[w] = nid
							continue
						}
						eb.Nodes = SlabAppendOne(f.Slab,

							eb.Nodes, 0)
						copy(eb.Nodes[1:], eb.Nodes[:len(eb.Nodes)-1])
						eb.Nodes[0] = nid
						nd.Block = ub
						roundChanged = true
						changed = true
						continue
					}
				}
				w--
				b.Nodes[w] = nid
			}
			if w > 0 {
				keptN := origLen - w
				copy(b.Nodes[:keptN], b.Nodes[w:origLen])
				b.Nodes = b.Nodes[:keptN]
			}
		}
		if !roundChanged {
			break
		}
	}
	return changed
}

func (f *Func) scheduleTermCondEarly() {
	nNodes := len(f.Nodes)
	if nNodes < 8 {
		return
	}
	isPureSchedOp := func(op Op) bool {
		switch op {
		case OpLoad, OpStore, OpCall, OpCallIndirect, OpGlobalGet, OpGlobalSet, OpTableGet, OpTableSet,
			OpMemCopy, OpMemFill, OpMemGrow, OpMemSize, OpUnreachable,
			OpSpillGap, OpReloadGap, OpParam, OpPhi, OpHostBase, OpHostConstBase,
			OpI32DivS, OpI32DivU, OpI32RemS, OpI32RemU,
			OpI64DivS, OpI64DivU, OpI64RemS, OpI64RemU,
			OpI32TruncF32S, OpI32TruncF32U, OpI32TruncF64S, OpI32TruncF64U,
			OpI64TruncF32S, OpI64TruncF32U, OpI64TruncF64S, OpI64TruncF64U,
			OpGCV6AsNonNull, OpGCV6RefCast, OpGCV6StructAlloc, OpGCV6ArrayAlloc, OpGCV6BoundsCheck,
			OpGCV6StructGet, OpGCV6StructSet, OpGCV6ArrayLoad, OpGCV6ArrayLen:
			return false
		}
		return true
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	inCone := SlabMake[uint32](f.TmpSlab, nNodes)
	var epoch uint32
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.LoopDepth == 0 || b.Term != TermBranch || b.TermCond == NoVal || len(b.Nodes) < 12 {
			continue
		}
		tc := b.TermCond
		if int(tc) >= nNodes || f.Nodes[tc].Dead || f.Nodes[tc].Block != bid {
			continue
		}
		epoch++
		var markCone func(v uint16)
		markCone = func(v uint16) {
			if v == NoVal || int(v) >= nNodes || inCone[v] == epoch {
				return
			}
			nd := &f.Nodes[v]
			if nd.Dead || nd.Block != bid || nd.Op == OpPhi || nd.Op == OpParam {
				return
			}
			inCone[v] = epoch
			switch nd.Op {
			case OpSelect, OpV128Ternary:
				markCone(nd.Arg0)
				markCone(nd.Arg1)
				markCone(nd.Arg2)
			case OpLoad:
				markCone(nd.Arg0)
				if nd.Sub&MemConstBaseFlag != 0 {
					markCone(nd.Arg2)
				}
			case OpCall, OpCallIndirect, OpStore, OpMemCopy, OpMemFill, OpMemGrow, OpGlobalGet, OpGlobalSet, OpMemSize, OpHostConstBase, OpConstV128, OpConstI32, OpConstI64, OpConstF32, OpConstF64, OpReloadGap, OpUnreachable, OpNop:
			case OpCopy, OpHostBase, OpSpillGap, OpI32Eqz, OpI64Eqz, OpI32Clz, OpI32Ctz, OpI32Popcnt, OpI32Bswap, OpI64Bswap,
				OpI64Clz, OpI64Ctz, OpI64Popcnt, OpPrefixXor,
				OpF32Abs, OpF32Neg, OpF32Ceil, OpF32Floor, OpF32Trunc, OpF32Nearest, OpF32Sqrt,
				OpF64Abs, OpF64Neg, OpF64Ceil, OpF64Floor, OpF64Trunc, OpF64Nearest, OpF64Sqrt,
				OpI32WrapI64, OpI64ExtendI32S, OpI64ExtendI32U,
				OpI32Extend8S, OpI32Extend16S, OpI64Extend8S, OpI64Extend16S, OpI64Extend32S,
				OpI32TruncF32S, OpI32TruncF32U, OpI32TruncF64S, OpI32TruncF64U,
				OpI64TruncF32S, OpI64TruncF32U, OpI64TruncF64S, OpI64TruncF64U,
				OpI32TruncSatF32S, OpI32TruncSatF32U, OpI32TruncSatF64S, OpI32TruncSatF64U,
				OpI64TruncSatF32S, OpI64TruncSatF32U, OpI64TruncSatF64S, OpI64TruncSatF64U,
				OpF32ConvertI32S, OpF32ConvertI32U, OpF32ConvertI64S, OpF32ConvertI64U,
				OpF32DemoteF64, OpF64ConvertI32S, OpF64ConvertI32U, OpF64ConvertI64S, OpF64ConvertI64U,
				OpF64PromoteF32, OpI32ReinterpretF32, OpI64ReinterpretF64, OpF32ReinterpretI32, OpF64ReinterpretI64, OpV128Unary:
				markCone(nd.Arg0)
			default:
				markCone(nd.Arg0)
				markCone(nd.Arg1)
			}
		}
		markCone(tc)
		lastImpure := -1
		for i, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && !isPureSchedOp(nd.Op) {
				lastImpure = i
			}
		}
		tailStart := lastImpure + 1
		if len(b.Nodes)-tailStart < 6 {
			continue
		}
		holdLast := f.Nodes[tc].Op.IsCompare()
		if holdLast {
			// The compare may only be held to the end of the block when no
			// other node in this block consumes it; otherwise a use would be
			// scheduled before its definition.
			for _, nid := range b.Nodes {
				if nid == tc {
					continue
				}
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				if nd.Arg0 == tc || nd.Arg1 == tc || nd.Arg2 == tc {
					holdLast = false
					break
				}
			}
		}
		nCone, nOther := 0, 0
		for i := tailStart; i < len(b.Nodes); i++ {
			nid := b.Nodes[i]
			if holdLast && nid == tc {
				continue
			}
			if inCone[nid] == epoch {
				nCone++
			} else if !f.Nodes[nid].Dead && !f.Nodes[nid].Op.IsConst() {
				nOther++
			}
		}
		if nCone == 0 || nOther < 4 {
			continue
		}
		reordMark := f.TmpSlab.Mark()
		reordered := SlabCap[uint16](f.TmpSlab, len(b.Nodes)-tailStart)
		for i := tailStart; i < len(b.Nodes); i++ {
			nid := b.Nodes[i]
			if holdLast && nid == tc {
				continue
			}
			if inCone[nid] == epoch {
				reordered = append(reordered, nid)
			}
		}
		for i := tailStart; i < len(b.Nodes); i++ {
			nid := b.Nodes[i]
			if holdLast && nid == tc {
				continue
			}
			if inCone[nid] != epoch {
				reordered = append(reordered, nid)
			}
		}
		if holdLast {
			for i := tailStart; i < len(b.Nodes); i++ {
				if b.Nodes[i] == tc {
					reordered = append(reordered, tc)
					break
				}
			}
		}
		copy(b.Nodes[tailStart:], reordered)
		f.TmpSlab.Rewind(reordMark)
	}
}

// promotePrivateGlobals promotes dead-on-entry single-function private globals in
// leaf functions into pure SSA values and Phis, eliminating redundant global memory
// traffic and unlocking if-conversion on branches that return struct values via
// module-private scratch globals.

func (f *Func) tryIfConvertSemiDiamond(
	headID, s0, s1 uint16,
	deadBlk []bool,
	hasLivePhi func(*Block) bool,
	isPureSpeculable func(*Node) bool,
	isPureArm func(armID, mergeTarget uint16, allowRemat bool) (bool, int),
) bool {
	head := &f.Blocks[headID]
	isPureBranchArm := func(armID uint16) (bool, int) {
		if deadBlk[armID] {
			return false, 0
		}
		arm := &f.Blocks[armID]
		if arm.IsLoopHdr || len(arm.Preds) != 1 || arm.Preds[0] != headID || hasLivePhi(arm) {
			return false, 0
		}
		if arm.Term != TermBranch || arm.TermCond == NoVal ||
			arm.Succ0 == NoBlock || arm.Succ1 == NoBlock ||
			arm.Succ0 == arm.Succ1 || f.Nodes[arm.TermCond].Typ != MtI32 {
			return false, 0
		}
		cost := 0
		for _, nid := range arm.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if !isPureSpeculable(nd) {
				return false, 0
			}
			if !nd.Op.IsConst() && nd.Op != OpCopy {
				opCost := 1
				switch nd.Op {
				case OpF32Div, OpF64Div, OpF32Sqrt, OpF64Sqrt, OpF32Min, OpF32Max, OpF64Min, OpF64Max:
					opCost = 10
				}
				cost += opCost
				if cost > 6 {
					return false, 0
				}
			}
		}
		return true, cost
	}

	trySemiDiamond := func(jumpArm, branchArm uint16, jumpIsTrue bool) bool {
		jb, bb := &f.Blocks[jumpArm], &f.Blocks[branchArm]
		if jb.Term != TermJump || jb.Succ0 == NoBlock {
			return false
		}
		mID := jb.Succ0
		if mID == headID || mID == jumpArm || mID == branchArm || deadBlk[mID] {
			return false
		}
		okJ, cJ := isPureArm(jumpArm, mID, false)
		if !okJ || cJ > 2 {
			return false
		}
		okB, cB := isPureBranchArm(branchArm)
		if !okB || cJ+cB > 7 {
			return false
		}
		followEmptyTrampolines := func(startID, fromID, targetID uint16) (bool, uint16, [3]uint16, int) {
			var tramps [3]uint16
			nTramps := 0
			prev := fromID
			cur := startID
			for hops := 0; hops < 3; hops++ {
				if cur == NoBlock || deadBlk[cur] || cur == targetID || cur == prev || cur == headID || cur == jumpArm || cur == branchArm {
					return false, 0, tramps, 0
				}
				tb := &f.Blocks[cur]
				if tb.IsLoopHdr || len(tb.Preds) != 1 || tb.Preds[0] != prev || hasLivePhi(tb) || tb.Term != TermJump || tb.Succ0 == NoBlock {
					return false, 0, tramps, 0
				}
				for _, nid := range tb.Nodes {
					nd := &f.Nodes[nid]
					if !nd.Dead && !nd.Op.IsConst() && nd.Op != OpNop {
						return false, 0, tramps, 0
					}
				}
				tramps[nTramps] = cur
				nTramps++
				if tb.Succ0 == targetID {
					return true, cur, tramps, nTramps
				}
				prev = cur
				cur = tb.Succ0
			}
			return false, 0, tramps, 0
		}
		var exitID uint16
		var exitIsBTrue bool
		branchPredInM := branchArm
		var tramps [3]uint16
		nTramps := 0
		if bb.Succ0 == mID {
			exitID = bb.Succ1
			exitIsBTrue = false
		} else if bb.Succ1 == mID {
			exitID = bb.Succ0
			exitIsBTrue = true
		} else if okT, lastT, ts, nt := followEmptyTrampolines(bb.Succ0, branchArm, mID); okT {
			tramps, nTramps = ts, nt
			branchPredInM = lastT
			exitID = bb.Succ1
			exitIsBTrue = false
		} else if okT, lastT, ts, nt := followEmptyTrampolines(bb.Succ1, branchArm, mID); okT {
			tramps, nTramps = ts, nt
			branchPredInM = lastT
			exitID = bb.Succ0
			exitIsBTrue = true
		} else {
			return false
		}
		if exitID == headID || exitID == jumpArm || exitID == branchArm || exitID == mID || deadBlk[exitID] {
			return false
		}
		for ti := 0; ti < nTramps; ti++ {
			if exitID == tramps[ti] {
				return false
			}
		}
		mBlk := &f.Blocks[mID]
		hasJumpPred, hasBranchPred := false, false
		for _, p := range mBlk.Preds {
			if p == headID {
				return false // avoid duplicate pred edge headID -> mID
			}
			if p == jumpArm {
				hasJumpPred = true
			}
			if p == branchPredInM {
				hasBranchPred = true
			}
		}
		if !hasJumpPred || !hasBranchPred {
			return false
		}
		// Ensure exitID does not already have headID as a pred (avoid duplicate pred edges).
		for _, p := range f.Blocks[exitID].Preds {
			if p == headID {
				return false
			}
		}
		livePhis := 0
		for _, pnid := range mBlk.Phis {
			if f.Nodes[pnid].Dead {
				continue
			}
			livePhis++
			if livePhis > 4 {
				return false
			}
		}
		if len(f.Nodes)+livePhis+4 >= int(NoVal) {
			return false
		}

		// Check if headCond (x == C1) and branchArm's select-cond (x == C2, C1 != C2)
		// are provably mutually exclusive so bCond already prevents exiting when jumpArm runs.
		condID := head.TermCond
		bCondID := bb.TermCond
		mutuallyExclusive := false
		mutExInnerCond := uint16(NoVal)
		isEqConst := func(v uint16) (uint16, uint64, bool, bool) {
			if v == NoVal || int(v) >= len(f.Nodes) {
				return 0, 0, false, false
			}
			cn := &f.Nodes[v]
			if cn.Op == OpI32Eq && cn.Arg0 != NoVal && cn.Arg1 != NoVal {
				if f.Nodes[cn.Arg1].Op == OpConstI32 && !f.Nodes[cn.Arg0].Op.IsConst() {
					return cn.Arg0, uint64(uint32(f.Nodes[cn.Arg1].Imm64)), false, true
				}
				if f.Nodes[cn.Arg0].Op == OpConstI32 && !f.Nodes[cn.Arg1].Op.IsConst() {
					return cn.Arg1, uint64(uint32(f.Nodes[cn.Arg0].Imm64)), false, true
				}
			} else if cn.Op == OpI64Eq && cn.Arg0 != NoVal && cn.Arg1 != NoVal {
				if f.Nodes[cn.Arg1].Op == OpConstI64 && !f.Nodes[cn.Arg0].Op.IsConst() {
					return cn.Arg0, f.Nodes[cn.Arg1].Imm64, true, true
				}
				if f.Nodes[cn.Arg0].Op == OpConstI64 && !f.Nodes[cn.Arg1].Op.IsConst() {
					return cn.Arg1, f.Nodes[cn.Arg0].Imm64, true, true
				}
			}
			return 0, 0, false, false
		}
		if jumpIsTrue {
			if hx, hc, h64, okH := isEqConst(condID); okH {
				// Unwrap OpI32Eqz(select(...)) if present.
				selID := bCondID
				effExitIsBTrue := exitIsBTrue
				if f.Nodes[selID].Op == OpI32Eqz && f.Nodes[selID].Arg0 != NoVal {
					selID = f.Nodes[selID].Arg0
					effExitIsBTrue = !effExitIsBTrue
				}
				bcn := &f.Nodes[selID]
				if bcn.Op == OpSelect && bcn.Arg1 != NoVal && bcn.Arg2 != NoVal {
					if bx, bc, b64, okB2 := isEqConst(bcn.Arg2); okB2 && hx == bx && h64 == b64 && hc != bc {
						vf := &f.Nodes[bcn.Arg1]
						if vf.Op == OpConstI32 && ((!effExitIsBTrue && vf.Imm64 != 0) || (effExitIsBTrue && vf.Imm64 == 0)) {
							mutuallyExclusive = true
							mutExInnerCond = bcn.Arg2
						}
					}
				}
			}
		}

		// When the two arms are NOT mutually exclusive, merging them still emits two
		// branches (via OpSelect -> OpI32Or/And); if mBlk also has differing Phis,
		// the merge adds speculative CSEL + edge-move cold stubs on both branches.
		if !mutuallyExclusive {
			hasDiffPhi := false
			for _, pnid := range mBlk.Phis {
				pnd := &f.Nodes[pnid]
				if pnd.Dead {
					continue
				}
				p := &f.Phis[pnd.Arg0]
				var vJ, vB uint16 = NoVal, NoVal
				for k := uint16(0); k < p.InCount; k++ {
					inp := f.PhiInputs[p.InStart+uint32(k)]
					if inp.Pred == jumpArm {
						vJ = inp.Val
					} else if inp.Pred == branchPredInM {
						vB = inp.Val
					}
				}
				if vJ != vB {
					hasDiffPhi = true
					break
				}
			}
			if hasDiffPhi {
				return false
			}
		}

		// 1. Move pure nodes from jumpArm into head.
		for _, nid := range jb.Nodes {
			if !f.Nodes[nid].Dead {
				f.Nodes[nid].Block = headID
				head.Nodes = SlabAppendOne(f.Slab, head.Nodes, nid)
			}
		}
		jb.Nodes = jb.Nodes[:0]

		// When headCond and branchArm's inner compare are mutually exclusive,
		// reorder `select(vJump, select(vInnerT, vBase, innerCond), headCond)` into
		// `select(vInnerT, select(vJump, vBase, headCond), innerCond)` BEFORE moving
		// bb.Nodes so headCond stays adjacent to its CINC/CSEL and innerCond stays
		// live in NZCV flags straight into the terminator CCMP.
		truePred, falsePred := jumpArm, branchPredInM
		if !jumpIsTrue {
			truePred, falsePred = branchPredInM, jumpArm
		}
		phiReordMark := f.TmpSlab.Mark()
		defer f.TmpSlab.Rewind(phiReordMark)
		reorderedPhi := SlabMake[bool](f.TmpSlab, len(mBlk.Phis))
		reorderedVal := SlabMake[uint16](f.TmpSlab, len(mBlk.Phis))
		reorderedInPlace := SlabMake[bool](f.TmpSlab, len(mBlk.Phis))
		if mutuallyExclusive && jumpIsTrue && len(f.Nodes)+len(mBlk.Phis)+4 < int(NoVal) {
			onlyTwoPredsPreview := len(mBlk.Preds) == 2 && !mBlk.IsLoopHdr
			usedOutsideMPhi := func(val uint16, ownerPhiIdx int) bool {
				if bCondID == val {
					return true
				}
				for _, bid := range f.RPO {
					b := &f.Blocks[bid]
					if b.TermCond == val {
						return true
					}
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead || nd.Op.IsConst() {
							continue
						}
						args, n, extra := f.NodeArgs(nd)
						if extra != nil {
							for _, a := range extra {
								if a == val {
									return true
								}
							}
						} else {
							for i := 0; i < n; i++ {
								if args[i] == val {
									return true
								}
							}
						}
					}
					for otherPi, pnid := range b.Phis {
						if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
							continue
						}
						p := &f.Phis[f.Nodes[pnid].Arg0]
						for k := uint16(0); k < p.InCount; k++ {
							inp := f.PhiInputs[p.InStart+uint32(k)]
							if bid == mID && otherPi == ownerPhiIdx && inp.Pred == falsePred {
								continue
							}
							if inp.Val == val {
								return true
							}
						}
					}
				}
				return false
			}
			for pi, pnid := range mBlk.Phis {
				pnd := &f.Nodes[pnid]
				if pnd.Dead {
					continue
				}
				p := &f.Phis[pnd.Arg0]
				var vT, vF uint16 = NoVal, NoVal
				for k := uint16(0); k < p.InCount; k++ {
					inp := f.PhiInputs[p.InStart+uint32(k)]
					if inp.Pred == truePred {
						vT = inp.Val
					} else if inp.Pred == falsePred {
						vF = inp.Val
					}
				}
				if vT != NoVal && vF != NoVal && int(vF) < len(f.Nodes) {
					vfn := &f.Nodes[vF]
					if !vfn.Dead && vfn.Block == branchArm && vfn.Op == OpSelect &&
						vfn.Arg2 == mutExInnerCond &&
						vfn.Arg1 != NoVal && int(vfn.Arg1) < len(f.Nodes) &&
						f.Nodes[vfn.Arg1].Block != branchArm && !usedOutsideMPhi(vF, pi) {
						// Associative recurrence delta extraction (i32 and i64):
						// When `vT = x + K1`, `vInnerT = x + K2`, `vBase = x` (mutually exclusive
						// headCond & innerCond), factor out `x` into `x + select(K2, select(K1, 0, headCond), innerCond)`
						// so the loop-carried latency on `x` drops from 2-3 cycles to 1 cycle.
						xBase := vfn.Arg1
						is64Phi := pnd.Typ == MtI64
						extractAddConst := func(id, base uint16) (int64, bool) {
							if id == NoVal || int(id) >= len(f.Nodes) {
								return 0, false
							}
							an := &f.Nodes[id]
							if an.Dead || an.Typ != pnd.Typ {
								return 0, false
							}
							if !is64Phi {
								if an.Op == OpI32Add {
									if an.Arg0 == base && an.Arg1 != NoVal && f.Nodes[an.Arg1].Op == OpConstI32 {
										return int64(int32(f.Nodes[an.Arg1].Imm64)), true
									}
									if an.Arg1 == base && an.Arg0 != NoVal && f.Nodes[an.Arg0].Op == OpConstI32 {
										return int64(int32(f.Nodes[an.Arg0].Imm64)), true
									}
								} else if an.Op == OpI32Sub && an.Arg0 == base && an.Arg1 != NoVal && f.Nodes[an.Arg1].Op == OpConstI32 {
									c := int32(f.Nodes[an.Arg1].Imm64)
									if c != -0x80000000 {
										return int64(-c), true
									}
								}
							} else {
								if an.Op == OpI64Add {
									if an.Arg0 == base && an.Arg1 != NoVal && f.Nodes[an.Arg1].Op == OpConstI64 {
										return int64(f.Nodes[an.Arg1].Imm64), true
									}
									if an.Arg1 == base && an.Arg0 != NoVal && f.Nodes[an.Arg0].Op == OpConstI64 {
										return int64(f.Nodes[an.Arg0].Imm64), true
									}
								} else if an.Op == OpI64Sub && an.Arg0 == base && an.Arg1 != NoVal && f.Nodes[an.Arg1].Op == OpConstI64 {
									c := int64(f.Nodes[an.Arg1].Imm64)
									if c != (-1 << 63) {
										return -c, true
									}
								}
							}
							return 0, false
						}
						k1, okK1 := extractAddConst(vT, xBase)
						k2, okK2 := extractAddConst(vfn.Arg0, xBase)
						if (pnd.Typ == MtI32 || pnd.Typ == MtI64) && okK1 && okK2 &&
							k1 != 0 && k2 != 0 && ((k1 >= -1 && k1 <= 1) || (k2 >= -1 && k2 <= 1)) &&
							len(f.Nodes)+8 < int(NoVal) {
							oldSub := vfn.Arg0
							innerCond := vfn.Arg2
							constOp, addOp := OpConstI32, OpI32Add
							k1Bits, k2Bits := uint64(uint32(k1)), uint64(uint32(k2))
							if is64Phi {
								constOp, addOp = OpConstI64, OpI64Add
								k1Bits, k2Bits = uint64(k1), uint64(k2)
							}
							c0 := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{Op: constOp, Typ: pnd.Typ, Imm64: 0, Remat: true, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Block: headID})
							cK1 := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{Op: constOp, Typ: pnd.Typ, Imm64: k1Bits, Remat: true, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Block: headID})
							cK2 := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{Op: constOp, Typ: pnd.Typ, Imm64: k2Bits, Remat: true, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Block: headID})
							d1 := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{Op: OpSelect, Typ: pnd.Typ, Arg0: cK1, Arg1: c0, Arg2: condID, Block: headID})
							head.Nodes = SlabAppend(f.Slab,

								head.Nodes, c0, cK1, cK2, d1)
							// Rewrite vF in place to d2 = select(K2, d1, innerCond).
							f.Nodes[vF].Arg0 = cK2
							f.Nodes[vF].Arg1 = d1
							var xNext uint16
							if onlyTwoPredsPreview {
								// Reuse pnid in-place as addOp(xBase, vF) to avoid an extra OpCopy
								// that would interfere with xNext's loop-Phi register coalescing.
								f.Phis[f.Nodes[pnid].Arg0].InCount = 0
								f.Nodes[pnid] = Node{Op: addOp, Typ: pnd.Typ, Arg0: xBase, Arg1: vF, Arg2: NoVal, Block: headID}
								xNext = pnid
								reorderedInPlace[pi] = true
							} else {
								xNext = uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{Op: addOp, Typ: pnd.Typ, Arg0: xBase, Arg1: vF, Arg2: NoVal, Block: headID})
							}
							// Insert xNext right after vF inside bb.Nodes so it precedes any exit select using it.
							posVF := -1
							for bi, bnid := range bb.Nodes {
								if bnid == vF {
									posVF = bi
									break
								}
							}
							if posVF >= 0 {
								// In branchArm's exit select `select(oldSub, const, innerCond)` strictly AFTER vF,
								// when innerCond is true `d2 == K2` so `xNext == xBase + K2 == oldSub`;
								// substitute `oldSub -> xNext` without creating a use-before-def.
								for bi := posVF + 1; bi < len(bb.Nodes); bi++ {
									bn := &f.Nodes[bb.Nodes[bi]]
									if !bn.Dead && bn.Op == OpSelect && bn.Arg0 == oldSub && bn.Arg2 == innerCond {
										bn.Arg0 = xNext
									}
								}
								bb.Nodes = SlabAppendOne(f.Slab,

									bb.Nodes, 0)
								copy(bb.Nodes[posVF+2:], bb.Nodes[posVF+1:])
								bb.Nodes[posVF+1] = xNext
							} else {
								bb.Nodes = SlabAppendOne(f.Slab,

									bb.Nodes, xNext)
							}
							reorderedPhi[pi] = true
							reorderedVal[pi] = xNext
						} else {
							midID := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpSelect, Typ: pnd.Typ,
									Arg0: vT, Arg1: vfn.Arg1, Arg2: condID, Block: headID,
								})
							head.Nodes = SlabAppendOne(f.Slab,

								head.Nodes, midID)
							f.Nodes[vF].Arg1 = midID
							reorderedPhi[pi] = true
							reorderedVal[pi] = vF
						}
					}
				}
			}
		}

		for _, nid := range bb.Nodes {
			if !f.Nodes[nid].Dead {
				f.Nodes[nid].Block = headID
				head.Nodes = SlabAppendOne(f.Slab,

					head.Nodes, nid)
			}
		}
		bb.Nodes = bb.Nodes[:0]
		for ti := 0; ti < nTramps; ti++ {
			tb := &f.Blocks[tramps[ti]]
			for _, nid := range tb.Nodes {
				if !f.Nodes[nid].Dead {
					f.Nodes[nid].Block = headID
					head.Nodes = SlabAppendOne(f.Slab,

						head.Nodes, nid)
				}
			}
			tb.Nodes = tb.Nodes[:0]
		}

		// 2. Combine jumpArm and branchPredInM inputs for each live Phi in mBlk.
		onlyTwoPreds := len(mBlk.Preds) == 2 && !mBlk.IsLoopHdr
		for pi, pnid := range mBlk.Phis {
			if reorderedInPlace[pi] {
				continue
			}
			pnd := &f.Nodes[pnid]
			if pnd.Dead {
				continue
			}
			p := &f.Phis[pnd.Arg0]
			var vTrue, vFalse uint16 = NoVal, NoVal
			idxTrue, idxFalse := -1, -1
			for k := uint16(0); k < p.InCount; k++ {
				inp := f.PhiInputs[p.InStart+uint32(k)]
				if inp.Pred == truePred {
					vTrue = inp.Val
					idxTrue = int(k)
				} else if inp.Pred == falsePred {
					vFalse = inp.Val
					idxFalse = int(k)
				}
			}
			if onlyTwoPreds {
				p.InCount = 0
				if reorderedPhi[pi] {
					pnd.Op = OpCopy
					pnd.Arg0 = reorderedVal[pi]
					pnd.Arg1 = NoVal
					pnd.Arg2 = NoVal
				} else if vTrue == vFalse {
					pnd.Op = OpCopy
					pnd.Arg0 = vTrue
					pnd.Arg1 = NoVal
					pnd.Arg2 = NoVal
				} else {
					pnd.Op = OpSelect
					pnd.Arg0 = vTrue
					pnd.Arg1 = vFalse
					pnd.Arg2 = condID
				}
				pnd.Block = headID
				head.Nodes = SlabAppendOne(f.Slab,

					head.Nodes, pnid)
			} else {
				var combVal uint16
				if reorderedPhi[pi] {
					combVal = reorderedVal[pi]
				} else if vTrue == vFalse {
					combVal = vTrue
				} else {
					selID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpSelect, Typ: pnd.Typ,
							Arg0: vTrue, Arg1: vFalse, Arg2: condID, Block: headID,
						})
					head.Nodes = SlabAppendOne(f.Slab,

						head.Nodes, selID)
					combVal = selID
				}
				// Replace truePred entry with (headID, combVal) and drop falsePred entry.
				if idxTrue >= 0 {
					f.PhiInputs[p.InStart+uint32(idxTrue)].Pred = headID
					f.PhiInputs[p.InStart+uint32(idxTrue)].Val = combVal
				}
				if idxFalse >= 0 {
					last := int(p.InCount - 1)
					if idxFalse != last {
						f.PhiInputs[p.InStart+uint32(idxFalse)] = f.PhiInputs[p.InStart+uint32(last)]
					}
					p.InCount--
				}
			}
		}
		if onlyTwoPreds {
			mBlk.Phis = mBlk.Phis[:0]
			mBlk.Preds = SlabU16_1(f.Slab, headID)
		} else {
			newPreds := mBlk.Preds[:0]
			for _, p := range mBlk.Preds {
				if p == jumpArm {
					newPreds = append(newPreds, headID)
				} else if p != branchPredInM {
					newPreds = append(newPreds, p)
				}
			}
			mBlk.Preds = newPreds
		}

		// 3. Build combined exit branch condition in head.
		newCond := bCondID
		if !mutuallyExclusive {
			var safeConst uint64
			if !exitIsBTrue {
				safeConst = 1 // non-zero goes to M (skip exit)
			} else {
				safeConst = 0 // zero goes to M (skip exit)
			}
			cID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: OpConstI32, Typ: MtI32, Imm64: safeConst, Remat: true,
					Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Block: headID,
				})
			selID := uint16(len(f.Nodes))
			arg0, arg1 := cID, bCondID
			if !jumpIsTrue {
				arg0, arg1 = bCondID, cID
			}
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: OpSelect, Typ: MtI32,
					Arg0: arg0, Arg1: arg1, Arg2: condID, Block: headID,
				})
			head.Nodes = SlabAppend(f.Slab,

				head.Nodes, cID, selID)
			newCond = selID
		}

		// 4. Update head terminator and retarget exitID pred/phis from branchArm -> headID.
		head.Term = TermBranch
		head.TermCond = newCond
		if exitIsBTrue {
			head.Succ0 = exitID
			head.Succ1 = mID
		} else {
			head.Succ0 = mID
			head.Succ1 = exitID
		}
		eb := &f.Blocks[exitID]
		for i, p := range eb.Preds {
			if p == branchArm {
				eb.Preds[i] = headID
			}
		}
		for _, pnid := range eb.Phis {
			if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				if f.PhiInputs[p.InStart+uint32(k)].Pred == branchArm {
					f.PhiInputs[p.InStart+uint32(k)].Pred = headID
				}
			}
		}
		for bi := range f.Blocks {
			le := f.Blocks[bi].LoopEndBlk
			hit := le == jumpArm || le == branchArm
			for ti := 0; !hit && ti < nTramps; ti++ {
				if le == tramps[ti] {
					hit = true
				}
			}
			if hit {
				f.Blocks[bi].LoopEndBlk = headID
			}
		}
		jb.Term = TermNone
		jb.Succ0, jb.Succ1 = NoBlock, NoBlock
		jb.Preds = jb.Preds[:0]
		bb.Term = TermNone
		bb.Succ0, bb.Succ1 = NoBlock, NoBlock
		bb.Preds = bb.Preds[:0]
		deadBlk[jumpArm] = true
		deadBlk[branchArm] = true
		for ti := 0; ti < nTramps; ti++ {
			tb := &f.Blocks[tramps[ti]]
			tb.Term = TermNone
			tb.Succ0, tb.Succ1 = NoBlock, NoBlock
			tb.Preds = tb.Preds[:0]
			deadBlk[tramps[ti]] = true
		}
		return true
	}
	return trySemiDiamond(s0, s1, true) || trySemiDiamond(s1, s0, false)
}

func (f *Func) rebuildPredsAndPrunePhis() {
	f.ComputeRPO()
	nBlks := len(f.Blocks)
	inRPO := make([]bool, nBlks)
	for _, bid := range f.RPO {
		inRPO[bid] = true
		f.Blocks[bid].Preds = f.Blocks[bid].Preds[:0]
	}
	addPred := func(tgt, p uint16) {
		if tgt == NoBlock || int(tgt) >= nBlks || !inRPO[tgt] {
			return
		}
		tb := &f.Blocks[tgt]
		for _, ep := range tb.Preds {
			if ep == p {
				return
			}
		}
		tb.Preds = SlabAppendOne(f.Slab,

			tb.Preds, p)
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		switch b.Term {
		case TermJump:
			addPred(b.Succ0, bid)
		case TermBranch:
			addPred(b.Succ0, bid)
			addPred(b.Succ1, bid)
		case TermBrTable:
			addPred(b.Succ0, bid)
			for k := uint32(0); k < b.TableCount; k++ {
				addPred(f.TableTargets[b.TableStart+k], bid)
			}
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		hasPred := func(p uint16) bool {
			for _, ep := range b.Preds {
				if ep == p {
					return true
				}
			}
			return false
		}
		wPhi := 0
		for _, pnid := range b.Phis {
			pnd := &f.Nodes[pnid]
			if pnd.Dead || pnd.Op != OpPhi {
				continue
			}
			pd := &f.Phis[pnd.Arg0]
			w := uint16(0)
			for k := uint16(0); k < pd.InCount; k++ {
				in := f.PhiInputs[pd.InStart+uint32(k)]
				if hasPred(in.Pred) {
					f.PhiInputs[pd.InStart+uint32(w)] = in
					w++
				}
			}
			pd.InCount = w
			if w == 0 {
				pnd.Dead = true
				continue
			}
			if w == 1 {
				// Collapse 1-input Phi into OpCopy at the front of b.Nodes.
				pnd.Op = OpCopy
				pnd.Arg0 = f.PhiInputs[pd.InStart].Val
				pnd.Arg1 = NoVal
				pnd.Arg2 = NoVal
				b.Nodes = SlabAppendOne(f.Slab,

					b.Nodes, 0)
				copy(b.Nodes[1:], b.Nodes[:len(b.Nodes)-1])
				b.Nodes[0] = pnid
				continue
			}
			b.Phis[wPhi] = pnid
			wPhi++
		}
		b.Phis = b.Phis[:wPhi]
	}
}

func evalI32CmpConst(op Op, a, b uint32) bool {
	switch op {
	case OpI32Eq:
		return a == b
	case OpI32Ne:
		return a != b
	case OpI32LtS:
		return int32(a) < int32(b)
	case OpI32LeS:
		return int32(a) <= int32(b)
	case OpI32LtU:
		return a < b
	case OpI32LeU:
		return a <= b
	case OpI32GtS:
		return int32(a) > int32(b)
	case OpI32GeS:
		return int32(a) >= int32(b)
	case OpI32GtU:
		return a > b
	case OpI32GeU:
		return a >= b
	}
	return false
}
func evalI64CmpConst(op Op, a, b uint64) bool {
	switch op {
	case OpI64Eq:
		return a == b
	case OpI64Ne:
		return a != b
	case OpI64LtS:
		return int64(a) < int64(b)
	case OpI64LtU:
		return a < b
	case OpI64GtS:
		return int64(a) > int64(b)
	case OpI64GtU:
		return a > b
	case OpI64LeS:
		return int64(a) <= int64(b)
	case OpI64LeU:
		return a <= b
	case OpI64GeS:
		return int64(a) >= int64(b)
	case OpI64GeU:
		return a >= b
	}
	return false
}

func (f *Func) foldConstCmpSelectAndBranches() bool {
	resolve := func(v uint16) uint16 {
		for steps := 0; steps < 8 && v != NoVal && int(v) < len(f.Nodes); steps++ {
			if f.Nodes[v].Op != OpCopy || f.Nodes[v].Arg0 == NoVal {
				break
			}
			v = f.Nodes[v].Arg0
		}
		return v
	}
	isBoolOp := func(op Op) bool {
		return op == OpI32Eqz || (op >= OpI32Eq && op <= OpI32GeU) ||
			op == OpI64Eqz || (op >= OpI64Eq && op <= OpI64GeU) ||
			(op >= OpF32Eq && op <= OpF32Ge) || (op >= OpF64Eq && op <= OpF64Ge) ||
			op == OpGCV6RefTest
	}
	cfgChanged := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			if nd.Op == OpI32Eqz && nd.Arg0 != NoVal {
				a0 := resolve(nd.Arg0)
				if a0 != NoVal && f.Nodes[a0].Op == OpConstI32 {
					v := uint64(0)
					if uint32(f.Nodes[a0].Imm64) == 0 {
						v = 1
					}
					nd.Op = OpConstI32
					nd.Typ = MtI32
					nd.Imm64 = v
					nd.Arg0, nd.Arg1, nd.Arg2 = NoVal, NoVal, NoVal
					nd.Remat = true
				} else if a0 != NoVal && !f.Nodes[a0].Dead && f.Nodes[a0].Op == OpI32Eqz && f.Nodes[a0].Arg0 != NoVal {
					inner := resolve(f.Nodes[a0].Arg0)
					if inner != NoVal && !f.Nodes[inner].Dead && isBoolOp(f.Nodes[inner].Op) {
						nd.Op = OpCopy
						nd.Arg0 = inner
						nd.Arg1, nd.Arg2 = NoVal, NoVal
					}
				} else if a0 != NoVal && !f.Nodes[a0].Dead && f.Nodes[a0].Op == OpSelect && f.Nodes[a0].Arg2 != NoVal {
					sn := &f.Nodes[a0]
					s0, s1, sc := resolve(sn.Arg0), resolve(sn.Arg1), resolve(sn.Arg2)
					if s0 != NoVal && s1 != NoVal && sc != NoVal && f.Nodes[s0].Op == OpConstI32 && f.Nodes[s1].Op == OpConstI32 {
						r0 := uint32(f.Nodes[s0].Imm64) == 0
						r1 := uint32(f.Nodes[s1].Imm64) == 0
						if r0 == r1 {
							v := uint64(0)
							if r0 {
								v = 1
							}
							nd.Op, nd.Typ, nd.Imm64, nd.Remat = OpConstI32, MtI32, v, true
							nd.Arg0, nd.Arg1, nd.Arg2 = NoVal, NoVal, NoVal
						} else if !r0 && r1 {
							nd.Arg0 = sc
						} else if r0 && !r1 && !f.Nodes[sc].Dead && isBoolOp(f.Nodes[sc].Op) {
							nd.Op = OpCopy
							nd.Arg0 = sc
							nd.Arg1, nd.Arg2 = NoVal, NoVal
						}
					}
				}
			} else if nd.Op == OpI64Eqz && nd.Arg0 != NoVal {
				a0 := resolve(nd.Arg0)
				if a0 != NoVal && f.Nodes[a0].Op == OpConstI64 {
					v := uint64(0)
					if f.Nodes[a0].Imm64 == 0 {
						v = 1
					}
					nd.Op = OpConstI32
					nd.Typ = MtI32
					nd.Imm64 = v
					nd.Arg0, nd.Arg1, nd.Arg2 = NoVal, NoVal, NoVal
					nd.Remat = true
				}
			} else if nd.Op >= OpI32Eq && nd.Op <= OpI32GeU {
				a0 := resolve(nd.Arg0)
				a1 := resolve(nd.Arg1)
				if a0 != NoVal && a1 != NoVal && f.Nodes[a0].Op == OpConstI32 && f.Nodes[a1].Op == OpConstI32 {
					v := uint64(0)
					if evalI32CmpConst(nd.Op, uint32(f.Nodes[a0].Imm64), uint32(f.Nodes[a1].Imm64)) {
						v = 1
					}
					nd.Op = OpConstI32
					nd.Typ = MtI32
					nd.Imm64 = v
					nd.Arg0, nd.Arg1, nd.Arg2 = NoVal, NoVal, NoVal
					nd.Remat = true
				} else if a0 != NoVal && a1 != NoVal {
					// Fold cmp(select(C1, C2, cond), C3) and cmp(C3, select(C1, C2, cond)).
					var selID uint16 = NoVal
					var c3 uint32
					selOnLeft := false
					if !f.Nodes[a0].Dead && f.Nodes[a0].Op == OpSelect && f.Nodes[a1].Op == OpConstI32 {
						selID, c3, selOnLeft = a0, uint32(f.Nodes[a1].Imm64), true
					} else if !f.Nodes[a1].Dead && f.Nodes[a1].Op == OpSelect && f.Nodes[a0].Op == OpConstI32 {
						selID, c3, selOnLeft = a1, uint32(f.Nodes[a0].Imm64), false
					}
					if selID != NoVal && f.Nodes[selID].Arg2 != NoVal {
						sn := &f.Nodes[selID]
						s0, s1, sc := resolve(sn.Arg0), resolve(sn.Arg1), resolve(sn.Arg2)
						if s0 != NoVal && s1 != NoVal && sc != NoVal && f.Nodes[s0].Op == OpConstI32 && f.Nodes[s1].Op == OpConstI32 {
							v0, v1 := uint32(f.Nodes[s0].Imm64), uint32(f.Nodes[s1].Imm64)
							var r0, r1 bool
							if selOnLeft {
								r0 = evalI32CmpConst(nd.Op, v0, c3)
								r1 = evalI32CmpConst(nd.Op, v1, c3)
							} else {
								r0 = evalI32CmpConst(nd.Op, c3, v0)
								r1 = evalI32CmpConst(nd.Op, c3, v1)
							}
							if r0 == r1 {
								v := uint64(0)
								if r0 {
									v = 1
								}
								nd.Op, nd.Typ, nd.Imm64, nd.Remat = OpConstI32, MtI32, v, true
								nd.Arg0, nd.Arg1, nd.Arg2 = NoVal, NoVal, NoVal
							} else if !r0 && r1 {
								nd.Op = OpI32Eqz
								nd.Arg0 = sc
								nd.Arg1, nd.Arg2 = NoVal, NoVal
							} else if r0 && !r1 && !f.Nodes[sc].Dead && isBoolOp(f.Nodes[sc].Op) {
								nd.Op = OpCopy
								nd.Arg0 = sc
								nd.Arg1, nd.Arg2 = NoVal, NoVal
							}
						}
					}
				}
			} else if nd.Op >= OpI64Eq && nd.Op <= OpI64GeU {
				a0 := resolve(nd.Arg0)
				a1 := resolve(nd.Arg1)
				if a0 != NoVal && a1 != NoVal && f.Nodes[a0].Op == OpConstI64 && f.Nodes[a1].Op == OpConstI64 {
					v := uint64(0)
					if evalI64CmpConst(nd.Op, f.Nodes[a0].Imm64, f.Nodes[a1].Imm64) {
						v = 1
					}
					nd.Op = OpConstI32
					nd.Typ = MtI32
					nd.Imm64 = v
					nd.Arg0, nd.Arg1, nd.Arg2 = NoVal, NoVal, NoVal
					nd.Remat = true
				}
			} else if nd.Op == OpSelect && nd.Arg2 != NoVal {
				c := resolve(nd.Arg2)
				if c != NoVal && f.Nodes[c].Op == OpConstI32 {
					pick := nd.Arg1
					if uint32(f.Nodes[c].Imm64) != 0 {
						pick = nd.Arg0
					}
					nd.Op = OpCopy
					nd.Arg0 = pick
					nd.Arg1, nd.Arg2 = NoVal, NoVal
				} else if resolve(nd.Arg0) == resolve(nd.Arg1) {
					nd.Op = OpCopy
					nd.Arg1, nd.Arg2 = NoVal, NoVal
				} else if c != NoVal && !f.Nodes[c].Dead {
					// Fold inverted/zero-compared select conditions so the underlying
					// comparison fuses directly into CSEL/CMOV without an extra eqz/cmp.
					cn := &f.Nodes[c]
					switch cn.Op {
					case OpI32Eqz:
						if cn.Arg0 != NoVal {
							nd.Arg0, nd.Arg1 = nd.Arg1, nd.Arg0
							nd.Arg2 = cn.Arg0
							c = resolve(nd.Arg2)
						}
					case OpI32Eq:
						if cn.Arg1 != NoVal && f.Nodes[cn.Arg1].Op == OpConstI32 && uint32(f.Nodes[cn.Arg1].Imm64) == 0 {
							nd.Arg0, nd.Arg1 = nd.Arg1, nd.Arg0
							nd.Arg2 = cn.Arg0
							c = resolve(nd.Arg2)
						} else if cn.Arg0 != NoVal && f.Nodes[cn.Arg0].Op == OpConstI32 && uint32(f.Nodes[cn.Arg0].Imm64) == 0 {
							nd.Arg0, nd.Arg1 = nd.Arg1, nd.Arg0
							nd.Arg2 = cn.Arg1
							c = resolve(nd.Arg2)
						}
					case OpI32Ne:
						if cn.Arg1 != NoVal && f.Nodes[cn.Arg1].Op == OpConstI32 && uint32(f.Nodes[cn.Arg1].Imm64) == 0 {
							nd.Arg2 = cn.Arg0
							c = resolve(nd.Arg2)
						} else if cn.Arg0 != NoVal && f.Nodes[cn.Arg0].Op == OpConstI32 && uint32(f.Nodes[cn.Arg0].Imm64) == 0 {
							nd.Arg2 = cn.Arg1
							c = resolve(nd.Arg2)
						}
					}
					// select(1, 0, bool) -> bool; select(0, 1, bool) -> eqz(bool)
					if nd.Typ == MtI32 && c != NoVal && !f.Nodes[c].Dead {
						cop := f.Nodes[c].Op
						isBool := cop == OpI32Eqz || (cop >= OpI32Eq && cop <= OpI32GeU) ||
							cop == OpI64Eqz || (cop >= OpI64Eq && cop <= OpI64GeU) ||
							(cop >= OpF32Eq && cop <= OpF32Ge) || (cop >= OpF64Eq && cop <= OpF64Ge) ||
							cop == OpGCV6RefTest
						if isBool {
							a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
							if a0 != NoVal && a1 != NoVal && f.Nodes[a0].Op == OpConstI32 && f.Nodes[a1].Op == OpConstI32 {
								v0, v1 := uint32(f.Nodes[a0].Imm64), uint32(f.Nodes[a1].Imm64)
								if v0 == 1 && v1 == 0 {
									nd.Op = OpCopy
									nd.Arg0 = c
									nd.Arg1, nd.Arg2 = NoVal, NoVal
								} else if v0 == 0 && v1 == 1 {
									nd.Op = OpI32Eqz
									nd.Arg0 = c
									nd.Arg1, nd.Arg2 = NoVal, NoVal
								}
							}
						}
					}
				}
			}
		}
		if b.Term == TermBranch && b.TermCond != NoVal {
			c := resolve(b.TermCond)
			if !b.TermOvf && c != NoVal && !f.Nodes[c].Dead && f.Nodes[c].Op == OpI32Eqz && f.Nodes[c].Arg0 != NoVal {
				inner := resolve(f.Nodes[c].Arg0)
				if inner != NoVal && !f.Nodes[inner].Dead && f.Nodes[inner].Typ == MtI32 {
					b.TermCond = inner
					b.Succ0, b.Succ1 = b.Succ1, b.Succ0
					c = inner
				}
			}
			if c != NoVal && f.Nodes[c].Op == OpConstI32 {
				tgt := b.Succ1
				if uint32(f.Nodes[c].Imm64) != 0 {
					tgt = b.Succ0
				}
				b.Term = TermJump
				b.TermCond = NoVal
				b.Succ0 = tgt
				b.Succ1 = NoBlock
				cfgChanged = true
			}
		} else if b.Term == TermBrTable && b.TermCond != NoVal {
			c := resolve(b.TermCond)
			if c != NoVal && f.Nodes[c].Op == OpConstI32 {
				idx := uint32(f.Nodes[c].Imm64)
				tgt := b.Succ0
				if idx < b.TableCount {
					tgt = f.TableTargets[b.TableStart+idx]
				}
				b.Term = TermJump
				b.TermCond = NoVal
				b.Succ0 = tgt
				b.Succ1 = NoBlock
				b.TableStart = 0
				b.TableCount = 0
				cfgChanged = true
			}
		}
	}
	return cfgChanged
}

//go:noinline
func (zr *zColdFunc) foldRangeCheckBranches() bool {
	f := zr.Func
	if len(f.Blocks) < 3 || len(f.RPO) < 3 {
		return false
	}
	isConstVal := func(v uint16) (int32, bool) {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return 0, false
		}
		nd := &f.Nodes[v]
		if nd.Op == OpConstI32 {
			return int32(nd.Imm64), true
		}
		return 0, false
	}
	matchLtZero := func(condID uint16, jumpOnTrue bool) (uint16, bool) {
		if condID == NoVal || int(condID) >= len(f.Nodes) {
			return 0, false
		}
		cn := &f.Nodes[condID]
		if cn.Dead {
			return 0, false
		}
		c0, ok0 := isConstVal(cn.Arg0)
		c1, ok1 := isConstVal(cn.Arg1)
		if jumpOnTrue {
			switch cn.Op {
			case OpI32LtS:
				if ok1 && c1 == 0 {
					return cn.Arg0, true
				}
			case OpI32LeS:
				if ok1 && c1 == -1 {
					return cn.Arg0, true
				}
			case OpI32GtS:
				if ok0 && c0 == 0 {
					return cn.Arg1, true
				}
			case OpI32GeS:
				if ok0 && c0 == -1 {
					return cn.Arg1, true
				}
			}
		} else {
			switch cn.Op {
			case OpI32GeS:
				if ok1 && c1 == 0 {
					return cn.Arg0, true
				}
			case OpI32GtS:
				if ok1 && c1 == -1 {
					return cn.Arg0, true
				}
			case OpI32LeS:
				if ok0 && c0 == 0 {
					return cn.Arg1, true
				}
			case OpI32LtS:
				if ok0 && c0 == -1 {
					return cn.Arg1, true
				}
			}
		}
		return 0, false
	}
	isNonNegVal := func(v uint16) bool {
		if c, ok := isConstVal(v); ok {
			return c >= 0
		}
		return f.irKnownLZ32(v) >= 1
	}
	matchUpper := func(condID uint16, jumpOnTrue bool) (x uint16, kID uint16, strictGt bool, ok bool) {
		if condID == NoVal || int(condID) >= len(f.Nodes) {
			return 0, 0, false, false
		}
		cn := &f.Nodes[condID]
		if cn.Dead {
			return 0, 0, false, false
		}
		if jumpOnTrue {
			switch cn.Op {
			case OpI32GeS:
				if isNonNegVal(cn.Arg1) {
					return cn.Arg0, cn.Arg1, false, true
				}
			case OpI32GtS:
				if isNonNegVal(cn.Arg1) {
					return cn.Arg0, cn.Arg1, true, true
				}
			case OpI32LeS:
				if isNonNegVal(cn.Arg0) {
					return cn.Arg1, cn.Arg0, false, true
				}
			case OpI32LtS:
				if isNonNegVal(cn.Arg0) {
					return cn.Arg1, cn.Arg0, true, true
				}
			}
		} else {
			switch cn.Op {
			case OpI32LtS:
				if isNonNegVal(cn.Arg1) {
					return cn.Arg0, cn.Arg1, false, true
				}
			case OpI32LeS:
				if isNonNegVal(cn.Arg1) {
					return cn.Arg0, cn.Arg1, true, true
				}
			case OpI32GtS:
				if isNonNegVal(cn.Arg0) {
					return cn.Arg1, cn.Arg0, false, true
				}
			case OpI32GeS:
				if isNonNegVal(cn.Arg0) {
					return cn.Arg1, cn.Arg0, true, true
				}
			}
		}
		return 0, 0, false, false
	}
	hasLivePhi := func(blk *Block) bool {
		for _, pnid := range blk.Phis {
			if !f.Nodes[pnid].Dead {
				return true
			}
		}
		return false
	}
	hasPred := func(blk *Block, predID uint16) bool {
		for _, p := range blk.Preds {
			if p == predID {
				return true
			}
		}
		return false
	}
	changed := false
	for _, aID := range f.RPO {
		if len(f.Nodes) >= MaxNodes-2 {
			break
		}
		a := &f.Blocks[aID]
		if a.Term != TermBranch || a.TermCond == NoVal ||
			a.Succ0 == NoBlock || a.Succ1 == NoBlock ||
			a.Succ0 == a.Succ1 || a.Succ0 == aID || a.Succ1 == aID {
			continue
		}
		for dir := 0; dir < 2; dir++ {
			var tID, bID uint16
			aJumpOnTrue := dir == 0
			if aJumpOnTrue {
				tID, bID = a.Succ0, a.Succ1
			} else {
				tID, bID = a.Succ1, a.Succ0
			}
			if bID == 0 {
				continue
			}
			b := &f.Blocks[bID]
			if b.IsLoopHdr || b.LoopDepth != a.LoopDepth || len(b.Preds) != 1 || b.Preds[0] != aID || hasLivePhi(b) {
				continue
			}
			if b.Term != TermBranch || b.TermCond == NoVal ||
				b.Succ0 == NoBlock || b.Succ1 == NoBlock ||
				b.Succ0 == b.Succ1 || b.Succ0 == bID || b.Succ1 == bID ||
				b.Succ0 == aID || b.Succ1 == aID {
				continue
			}
			var cID uint16
			var bJumpOnTrue bool
			if b.Succ0 == tID {
				cID = b.Succ1
				bJumpOnTrue = true
			} else if b.Succ1 == tID {
				cID = b.Succ0
				bJumpOnTrue = false
			} else {
				continue
			}
			if cID == tID || cID == aID || cID == bID || hasPred(&f.Blocks[cID], aID) {
				continue
			}
			// B must contain only pure nodes (<= 2 non-const) so hoisting is zero-cost.
			nonConst := 0
			okB := true
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				if !nd.Op.IsPure() || nd.Op == OpParam || nd.Op == OpPhi || nd.Op == OpNop || nd.Op == OpHostBase || nd.Op == OpHostConstBase {
					okB = false
					break
				}
				nonConst++
				if nonConst > 2 {
					okB = false
					break
				}
			}
			if !okB {
				continue
			}
			var xID, kID uint16
			var strictGt bool
			if x1, ok1 := matchLtZero(a.TermCond, aJumpOnTrue); ok1 {
				if x2, k2, sg, ok2 := matchUpper(b.TermCond, bJumpOnTrue); ok2 && x1 == x2 {
					xID, kID, strictGt = x1, k2, sg
				} else {
					continue
				}
			} else if x1, k1, sg, ok1 := matchUpper(a.TermCond, aJumpOnTrue); ok1 {
				if x2, ok2 := matchLtZero(b.TermCond, bJumpOnTrue); ok2 && x1 == x2 {
					xID, kID, strictGt = x1, k1, sg
				} else {
					continue
				}
			} else {
				continue
			}
			// Verify live phis in T agree on incoming values from A and B.
			tBlk := &f.Blocks[tID]
			phiOK := true
			for _, pnid := range tBlk.Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				p := &f.Phis[f.Nodes[pnid].Arg0]
				var vA, vB uint16 = NoVal, NoVal
				for k := uint16(0); k < p.InCount; k++ {
					inp := f.PhiInputs[p.InStart+uint32(k)]
					if inp.Pred == aID {
						vA = inp.Val
					} else if inp.Pred == bID {
						vB = inp.Val
					}
				}
				if vA != vB {
					phiOK = false
					break
				}
			}
			if !phiOK {
				continue
			}

			// Hoist B's nodes (constants/pure) into A.
			for _, nid := range b.Nodes {
				f.Nodes[nid].Block = aID
				a.Nodes = SlabAppendOne(f.Slab,

					a.Nodes, nid)
			}
			b.Nodes = nil
			b.Preds = nil
			b.Term = TermNone
			b.TermCond = NoVal
			b.Succ0 = NoBlock
			b.Succ1 = NoBlock

			newOp := OpI32GeU
			if strictGt {
				newOp = OpI32GtU
			}
			cmpID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op:       newOp,
					Typ:      MtI32,
					Arg0:     xID,
					Arg1:     kID,
					Arg2:     NoVal,
					Block:    aID,
					PhysReg:  RegNone,
					HomeSlot: -1,
				})
			a.Nodes = SlabAppendOne(f.Slab,

				a.Nodes, cmpID)
			a.TermCond = cmpID
			a.Succ0 = tID
			a.Succ1 = cID

			// Remove B from T.Preds and T.Phis.
			newPreds := tBlk.Preds[:0]
			for _, p := range tBlk.Preds {
				if p != bID {
					newPreds = append(newPreds, p)
				}
			}
			tBlk.Preds = newPreds
			for _, pnid := range tBlk.Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				p := &f.Phis[f.Nodes[pnid].Arg0]
				w := uint16(0)
				for k := uint16(0); k < p.InCount; k++ {
					inp := f.PhiInputs[p.InStart+uint32(k)]
					if inp.Pred != bID {
						f.PhiInputs[p.InStart+uint32(w)] = inp
						w++
					}
				}
				p.InCount = w
			}

			// Replace B with A in C.Preds and C.Phis.
			cBlk := &f.Blocks[cID]
			for pi := range cBlk.Preds {
				if cBlk.Preds[pi] == bID {
					cBlk.Preds[pi] = aID
				}
			}
			for _, pnid := range cBlk.Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				p := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < p.InCount; k++ {
					if f.PhiInputs[p.InStart+uint32(k)].Pred == bID {
						f.PhiInputs[p.InStart+uint32(k)].Pred = aID
					}
				}
			}

			for bi := range f.Blocks {
				if f.Blocks[bi].LoopEndBlk == bID {
					f.Blocks[bi].LoopEndBlk = aID
				}
			}

			changed = true
			break
		}
	}
	if changed {
		f.ComputeRPO()
	}
	return changed
}

// combineAdjacentByteLoads fuses same-block pairs of adjacent i32.load8_u loads
// combined via `(load8_u(p) << 8) | load8_u(p+1)` (big-endian) or
// `(load8_u(p+1) << 8) | load8_u(p)` (little-endian) into a single i32.load16_u
// (with byte-swap for big-endian).

func (zr *zRareFunc) lowerTwoTargetBrTables() bool {
	f := zr.Func
	changed := false
	dedupPredInSucc := func(predBlk, succBlk uint16) {
		sb := &f.Blocks[succBlk]
		seen := false
		w := 0
		for _, p := range sb.Preds {
			if p == predBlk {
				if seen {
					continue
				}
				seen = true
			}
			sb.Preds[w] = p
			w++
		}
		sb.Preds = sb.Preds[:w]
		for _, pnid := range sb.Phis {
			phi := &f.Phis[f.Nodes[pnid].Arg0]
			seenPhi := false
			pw := uint16(0)
			for k := uint16(0); k < phi.InCount; k++ {
				in := f.PhiInputs[phi.InStart+uint32(k)]
				if in.Pred == predBlk {
					if seenPhi {
						continue
					}
					seenPhi = true
				}
				f.PhiInputs[phi.InStart+uint32(pw)] = in
				pw++
			}
			phi.InCount = pw
		}
	}

	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.Term != TermBrTable || b.TermCond == NoVal || b.Succ0 == NoBlock {
			continue
		}
		idxID := b.TermCond
		if int(idxID) >= len(f.Nodes) || f.Nodes[idxID].Typ != MtI32 {
			continue
		}
		def := b.Succ0
		cnt := b.TableCount
		alt := NoBlock
		multi := false
		for k := uint32(0); k < cnt; k++ {
			t := f.TableTargets[b.TableStart+k]
			if t != def {
				if alt == NoBlock {
					alt = t
				} else if t != alt {
					multi = true
					break
				}
			}
		}
		if multi {
			continue
		}
		if alt == NoBlock {
			b.Term = TermJump
			b.Succ0 = def
			b.Succ1 = NoBlock
			b.TermCond = NoVal
			b.TableCount = 0
			dedupPredInSucc(bid, def)
			changed = true
			continue
		}
		if cnt > 32 || len(f.Nodes)+8 >= int(NoVal) {
			continue
		}
		firstBit, lastBit, bitCount := -1, -1, 0
		b0, b1 := -1, -1
		for k := uint32(0); k < cnt; k++ {
			if f.TableTargets[b.TableStart+k] == alt {
				if firstBit < 0 {
					firstBit = int(k)
					b0 = int(k)
				} else if b1 < 0 {
					b1 = int(k)
				}
				lastBit = int(k)
				bitCount++
			}
		}
		if bitCount == 0 {
			continue
		}

		emitConst := func(v uint32) uint16 {
			id := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: OpConstI32, Typ: MtI32, Imm64: uint64(v), Block: bid,
					PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
				})
			b.Nodes = SlabAppendOne(f.Slab,

				b.Nodes, id)
			return id
		}
		emitBin := func(op Op, a0, a1 uint16) uint16 {
			id := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: op, Typ: MtI32, Arg0: a0, Arg1: a1, Block: bid,
					PhysReg: RegNone, HomeSlot: NoSlot,
				})
			b.Nodes = SlabAppendOne(f.Slab,

				b.Nodes, id)
			return id
		}

		var condID uint16
		switch {
		case bitCount == 1:
			condID = emitBin(OpI32Eq, idxID, emitConst(uint32(b0)))
		case lastBit-firstBit+1 == bitCount:
			if firstBit == 0 {
				condID = emitBin(OpI32LeU, idxID, emitConst(uint32(lastBit)))
			} else {
				sub := emitBin(OpI32Sub, idxID, emitConst(uint32(firstBit)))
				condID = emitBin(OpI32LeU, sub, emitConst(uint32(lastBit-firstBit)))
			}
		case bitCount == 2:
			eq0 := emitBin(OpI32Eq, idxID, emitConst(uint32(b0)))
			eq1 := emitBin(OpI32Eq, idxID, emitConst(uint32(b1)))
			condID = emitBin(OpI32Or, eq0, eq1)
		default:
			continue
		}

		b.Term = TermBranch
		b.TermCond = condID
		b.Succ0 = alt
		b.Succ1 = def
		b.TableCount = 0
		dedupPredInSucc(bid, alt)
		dedupPredInSucc(bid, def)
		changed = true
	}
	if changed {
		f.ComputeRPO()
	}
	return changed
}

// inlineTrivialReturnBlocks folds jumps into empty return-merge blocks (blocks
// containing zero non-dead body nodes, only optional OpPhi feeding TermReturn,
// or chaining through <= 2 empty TermJump blocks to TermReturn) directly into
// TermReturn on the predecessor block. Eliminates redundant jumps/phi-copies on
// early exits and exposes direct fast-path returns for prologue shrink-wrapping.
func (f *Func) inlineTrivialReturnBlocks() bool {
	if f.NumResults > 1 || len(f.RPO) < 3 {
		return false
	}
	isEmptyBlk := func(bid uint16) bool {
		for _, nid := range f.Blocks[bid].Nodes {
			if !f.Nodes[nid].Dead {
				return false
			}
		}
		return true
	}
	resolveReturn := func(fromBlk, targetBlk uint16) (uint16, bool) {
		prev := fromBlk
		cur := targetBlk
		var trace [4]struct{ pred, blk uint16 }
		depth := 0
		for depth < 3 {
			if cur == NoBlock || int(cur) >= len(f.Blocks) || f.Blocks[cur].IsLoopHdr || !isEmptyBlk(cur) {
				return NoVal, false
			}
			trace[depth] = struct{ pred, blk uint16 }{prev, cur}
			depth++
			cb := &f.Blocks[cur]
			if cb.Term == TermReturn {
				val := cb.TermCond
				for d := depth - 1; d >= 0 && val != NoVal; d-- {
					nd := &f.Nodes[val]
					if nd.Op == OpPhi && nd.Block == trace[d].blk {
						p := &f.Phis[nd.Arg0]
						found := false
						for k := uint16(0); k < p.InCount; k++ {
							inp := f.PhiInputs[p.InStart+uint32(k)]
							if inp.Pred == trace[d].pred {
								val = inp.Val
								found = true
								break
							}
						}
						if !found {
							return NoVal, false
						}
					}
				}
				return val, true
			}
			if cb.Term == TermJump && cb.Succ0 != cur {
				prev = cur
				cur = cb.Succ0
				continue
			}
			return NoVal, false
		}
		return NoVal, false
	}

	changed := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.Term != TermJump || b.Succ0 == NoBlock || b.Succ0 == bid {
			continue
		}
		retVal, ok := resolveReturn(bid, b.Succ0)
		if !ok {
			continue
		}
		b.Term = TermReturn
		b.TermCond = retVal
		b.Succ0 = NoBlock
		b.Succ1 = NoBlock
		changed = true
	}
	if changed {
		f.ComputeRPO()
		f.rebuildPredsAndPrunePhis()
	}
	return changed
}

// markNonTrappingDivs sets nd.sub = 1 on variable integer div/rem nodes when
// a dominating branch proves the divisor cannot trap.

//go:noinline
func (zr *zRareFunc) splitColdTrapOrBranches() bool {
	f := zr.Func
	if len(f.Blocks) < 2 || len(f.RPO) < 2 || len(f.Blocks) >= MaxBlocks-16 {
		return false
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)

	alwaysTraps := SlabMake[bool](f.TmpSlab, len(f.Blocks))
	hasAnyTrap := false
	for ri := len(f.RPO) - 1; ri >= 0; ri-- {
		bid := f.RPO[ri]
		b := &f.Blocks[bid]
		switch b.Term {
		case TermTrap:
			alwaysTraps[bid] = true
			hasAnyTrap = true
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
	if !hasAnyTrap {
		return false
	}

	isBoolOrCmp := func(v uint16) bool {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return false
		}
		op := f.Nodes[v].Op
		return op.IsCompare() || op == OpI32Or || op == OpI32And
	}

	hasLivePhi := func(bid uint16) bool {
		for _, pnid := range f.Blocks[bid].Phis {
			if !f.Nodes[pnid].Dead {
				return true
			}
		}
		return false
	}

	hasCand := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.Term != TermBranch || b.TermCond == NoVal || b.Succ0 == b.Succ1 {
			continue
		}
		if b.Succ0 == NoBlock || b.Succ1 == NoBlock {
			continue
		}
		if !alwaysTraps[b.Succ0] || alwaysTraps[b.Succ1] || hasLivePhi(b.Succ0) {
			continue
		}
		cn := &f.Nodes[b.TermCond]
		if !cn.Dead && cn.Op == OpI32Or && cn.Block == bid && cn.Arg0 != cn.Arg1 &&
			(isBoolOrCmp(cn.Arg0) || isBoolOrCmp(cn.Arg1)) {
			hasCand = true
			break
		}
	}
	if !hasCand {
		return false
	}

	nNodes := len(f.Nodes)
	uses := SlabMake[int32](f.TmpSlab, nNodes)
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal && int(b.TermCond) < nNodes {
			uses[b.TermCond]++
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op == OpPhi {
				continue
			}
			args, nA, extra := f.NodeArgs(nd)
			for i := 0; i < nA; i++ {
				if args[i] != NoVal && int(args[i]) < nNodes {
					uses[args[i]]++
				}
			}
			for _, arg := range extra {
				if arg != NoVal && int(arg) < nNodes {
					uses[arg]++
				}
			}
		}
		for _, pid := range b.Phis {
			pnd := &f.Nodes[pid]
			if pnd.Dead || pnd.Op != OpPhi {
				continue
			}
			pd := &f.Phis[pnd.Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				v := f.PhiInputs[pd.InStart+uint32(k)].Val
				if v != NoVal && int(v) < nNodes {
					uses[v]++
				}
			}
		}
	}

	sunk := SlabMake[bool](f.TmpSlab, nNodes)
	// Lazily collect blocks with LoopEndBlk != NoBlock only when a split occurs.
	var loopEndHdrs []uint16
	loopEndBuilt := false
	ensureLoopEndHdrs := func() {
		if loopEndBuilt {
			return
		}
		loopEndBuilt = true
		for bi := range f.Blocks {
			if f.Blocks[bi].LoopEndBlk != NoBlock {
				loopEndHdrs = SlabAppendOne(f.TmpSlab, loopEndHdrs, uint16(bi))
			}
		}
	}
	changed := false
	work := SlabCap[uint16](f.TmpSlab, len(f.RPO)+32)
	work = append(work, f.RPO...)
	for wi := 0; wi < len(work) && len(f.Blocks) < MaxBlocks-16; wi++ {
		bid := work[wi]
		b := &f.Blocks[bid]
		if b.Term != TermBranch || b.TermCond == NoVal || b.Succ0 == b.Succ1 {
			continue
		}
		trapID, contID := b.Succ0, b.Succ1
		if trapID == NoBlock || contID == NoBlock || int(trapID) >= len(alwaysTraps) {
			continue
		}
		contIsTrap := int(contID) < len(alwaysTraps) && alwaysTraps[contID]
		if !alwaysTraps[trapID] || contIsTrap || hasLivePhi(trapID) {
			continue
		}
		orID := b.TermCond
		if int(orID) >= nNodes || uses[orID] != 1 {
			continue
		}
		orn := &f.Nodes[orID]
		if orn.Dead || orn.Op != OpI32Or || orn.Block != bid || orn.Arg0 == NoVal || orn.Arg1 == NoVal || orn.Arg0 == orn.Arg1 {
			continue
		}
		aID, bID := orn.Arg0, orn.Arg1
		if !isBoolOrCmp(aID) && !isBoolOrCmp(bID) {
			continue
		}

		var sunkList [16]uint16
		nSunk := 0
		if int(bID) < nNodes {
			bn := &f.Nodes[bID]
			if !bn.Dead && bn.Block == bid && bn.Op.IsPure() && bn.Op != OpPhi && bn.Op != OpParam && !bn.Op.IsConst() && uses[bID] == 1 {
				sunk[bID] = true
				sunkList[nSunk] = bID
				nSunk++
			}
		}
		if nSunk > 0 {
			for i := len(b.Nodes) - 1; i >= 0 && nSunk < len(sunkList); i-- {
				nid := b.Nodes[i]
				if nid == orID || nid == aID || int(nid) >= nNodes || sunk[nid] {
					continue
				}
				nd := &f.Nodes[nid]
				if nd.Dead || !nd.Op.IsPure() || nd.Op == OpPhi || nd.Op == OpParam || nd.Op.IsConst() {
					continue
				}
				sunkUses := int32(0)
				for si := 0; si < nSunk; si++ {
					sn := &f.Nodes[sunkList[si]]
					args, nA, extra := f.NodeArgs(sn)
					for k := 0; k < nA; k++ {
						if args[k] == nid {
							sunkUses++
						}
					}
					for _, arg := range extra {
						if arg == nid {
							sunkUses++
						}
					}
				}
				if sunkUses > 0 && sunkUses == uses[nid] {
					sunk[nid] = true
					sunkList[nSunk] = nid
					nSunk++
				}
			}
		}

		midID := uint16(len(f.Blocks))
		midNodes := SlabCap[uint16](f.Slab, nSunk)
		kept := b.Nodes[:0]
		for _, nid := range b.Nodes {
			if nid == orID {
				continue
			}
			if int(nid) < nNodes && sunk[nid] {
				f.Nodes[nid].Block = midID
				midNodes = append(midNodes, nid)
				continue
			}
			kept = append(kept, nid)
		}
		b.Nodes = kept
		for si := 0; si < nSunk; si++ {
			sunk[sunkList[si]] = false
		}
		orn.Dead = true
		uses[orID] = 0

		f.AppendBlock(Block{
			ID:         midID,
			Preds:      SlabU16_1(f.Slab, bid),
			Nodes:      midNodes,
			Term:       TermBranch,
			TermCond:   bID,
			Succ0:      trapID,
			Succ1:      contID,
			LoopDepth:  b.LoopDepth,
			LoopEndBlk: NoBlock,
		})
		b = &f.Blocks[bid]
		b.TermCond = aID
		b.Succ1 = midID

		f.Blocks[trapID].Preds = SlabAppendOne(f.Slab,

			f.Blocks[trapID].Preds, midID)
		cBlk := &f.Blocks[contID]
		for pi := range cBlk.Preds {
			if cBlk.Preds[pi] == bid {
				cBlk.Preds[pi] = midID
				break
			}
		}
		for _, pnid := range cBlk.Phis {
			if f.Nodes[pnid].Dead {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				if f.PhiInputs[p.InStart+uint32(k)].Pred == bid {
					f.PhiInputs[p.InStart+uint32(k)].Pred = midID
				}
			}
		}
		ensureLoopEndHdrs()
		for _, bi := range loopEndHdrs {
			if f.Blocks[bi].LoopEndBlk == bid {
				f.Blocks[bi].LoopEndBlk = midID
			}
		}

		changed = true
		if int(aID) < nNodes && f.Nodes[aID].Op == OpI32Or {
			work = SlabAppendOne(f.TmpSlab, work, bid)
		}
		if int(bID) < nNodes && f.Nodes[bID].Op == OpI32Or {
			work = SlabAppendOne(f.TmpSlab, work, midID)
		}
	}
	if changed {
		f.ComputeRPO()
	}
	return changed
}

func (f *Func) foldDominatedBranches() bool {
	nBlks := len(f.Blocks)
	if len(f.RPO) < 6 {
		return false
	}
	nBranch := 0
	for _, bid := range f.RPO {
		if f.Blocks[bid].Term == TermBranch && f.Blocks[bid].Succ0 != f.Blocks[bid].Succ1 {
			nBranch++
			if nBranch >= 2 {
				break
			}
		}
	}
	if nBranch < 2 {
		return false
	}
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
	if cap(f.RAIdom) < nBlks {
		f.RAIdom = SlabMakeNoZero[int](f.Slab, nBlks)
	} else {
		f.RAIdom = f.RAIdom[:nBlks]
	}
	idom := f.RAIdom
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
	changed := true
	for changed {
		changed = false
		for i := 1; i < len(f.RPO); i++ {
			bid := f.RPO[i]
			newIdom := -1
			for _, p := range f.Blocks[bid].Preds {
				pi := rpoIdx[p]
				if pi >= 0 && idom[p] >= 0 {
					if newIdom < 0 {
						newIdom = pi
					} else {
						newIdom = intersect(pi, newIdom)
					}
				}
			}
			if newIdom >= 0 && idom[bid] != newIdom {
				idom[bid] = newIdom
				changed = true
			}
		}
	}

	// Build dominator-tree child linked lists indexed by block ID.
	domMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(domMark)
	firstChild := SlabMakeNoZero[int32](f.TmpSlab, nBlks)
	nextSib := SlabMakeNoZero[int32](f.TmpSlab, nBlks)
	for i := range firstChild {
		firstChild[i] = -1
		nextSib[i] = -1
	}
	for i := 1; i < len(f.RPO); i++ {
		bid := f.RPO[i]
		pRPO := idom[bid]
		if pRPO >= 0 {
			pBid := f.RPO[pRPO]
			nextSib[bid] = firstChild[pBid]
			firstChild[pBid] = int32(bid)
		}
	}

	// Check if the function has any memory-mutating instruction; if not, any
	// dominated OpLoad at the same (addr, offset, sub) is 100% redundant.
	funcHasMemWrite := false
	for _, bid := range f.RPO {
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			switch nd.Op {
			case OpStore, OpCall, OpCallIndirect, OpMemCopy, OpMemFill, OpMemGrow, OpTableSet,
				OpGCV6StructSet, OpGCV6StructAlloc, OpGCV6ArrayAlloc:
				funcHasMemWrite = true
			}
			if funcHasMemWrite {
				break
			}
		}
		if funcHasMemWrite {
			break
		}
	}

	// Detect non-negative i32 loop induction variables:
	//   phi(init >= 0, phi + 1) in a loop header whose body-entry edge checks phi <s bound.
	// Because phi <s bound => phi <= INT32_MAX-1, phi + 1 cannot wrap negative.
	nNodes := len(f.Nodes)
	nonNegI32 := SlabMake[bool](f.TmpSlab, nNodes)
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if !b.IsLoopHdr || len(b.Preds) != 2 || b.Term != TermBranch || b.TermCond == NoVal || b.Succ0 == b.Succ1 {
			continue
		}
		// Identify preheader (rpoIdx < rpoIdx[bid]) and backedge latch (rpoIdx >= rpoIdx[bid]).
		p0, p1 := b.Preds[0], b.Preds[1]
		var preBlk, latchBlk uint16
		if rpoIdx[p0] >= 0 && rpoIdx[p1] >= 0 {
			if rpoIdx[p0] < rpoIdx[bid] && rpoIdx[p1] >= rpoIdx[bid] {
				preBlk, latchBlk = p0, p1
			} else if rpoIdx[p1] < rpoIdx[bid] && rpoIdx[p0] >= rpoIdx[bid] {
				preBlk, latchBlk = p1, p0
			} else {
				continue
			}
		} else {
			continue
		}
		// Determine which successor enters the loop body (dominates latchBlk).
		domsLatch := func(cand uint16) bool {
			if len(f.Blocks[cand].Preds) != 1 || f.Blocks[cand].Preds[0] != bid {
				return false
			}
			cur := latchBlk
			for cur != cand && cur != bid && rpoIdx[cur] > rpoIdx[bid] {
				pr := idom[cur]
				if pr < 0 {
					return false
				}
				cur = f.RPO[pr]
			}
			return cur == cand
		}
		var bodyWantTrue bool
		if domsLatch(b.Succ0) {
			bodyWantTrue = true
		} else if domsLatch(b.Succ1) {
			bodyWantTrue = false
		} else {
			continue
		}
		// Check if b.TermCond (with bodyWantTrue) proves iv <s bound.
		cnd := &f.Nodes[b.TermCond]
		neg := false
		if cnd.Op == OpI32Eqz && cnd.Arg0 != NoVal {
			inner := &f.Nodes[cnd.Arg0]
			if inner.Op.IsCompare() && !inner.Op.IsFloatCompare() {
				cnd = inner
				neg = true
			}
		}
		tr := bodyWantTrue != neg
		var guardedIV, guardedBound uint16 = NoVal, NoVal
		if tr {
			if cnd.Op == OpI32LtS {
				guardedIV, guardedBound = cnd.Arg0, cnd.Arg1
			} else if cnd.Op == OpI32GtS {
				guardedIV, guardedBound = cnd.Arg1, cnd.Arg0
			}
		} else {
			if cnd.Op == OpI32GeS {
				guardedIV, guardedBound = cnd.Arg0, cnd.Arg1
			} else if cnd.Op == OpI32LeS {
				guardedIV, guardedBound = cnd.Arg1, cnd.Arg0
			}
		}
		if guardedIV == NoVal || int(guardedIV) >= nNodes {
			continue
		}
		pnd := &f.Nodes[guardedIV]
		if pnd.Dead || pnd.Op != OpPhi || pnd.Block != bid || pnd.Typ != MtI32 {
			continue
		}
		pd := &f.Phis[pnd.Arg0]
		if pd.InCount != 2 {
			continue
		}
		var initV, stepV uint16 = NoVal, NoVal
		for k := uint16(0); k < pd.InCount; k++ {
			inp := f.PhiInputs[pd.InStart+uint32(k)]
			if inp.Pred == preBlk {
				initV = inp.Val
			} else if inp.Pred == latchBlk {
				stepV = inp.Val
			}
		}
		if initV == NoVal || stepV == NoVal {
			continue
		}
		if in := &f.Nodes[initV]; in.Op != OpConstI32 || int32(in.Imm64) < 0 {
			continue
		}
		sn := &f.Nodes[stepV]
		if sn.Op != OpI32Add {
			continue
		}
		var stepBase uint16 = NoVal
		var stepK int32
		if sn.Arg0 != NoVal && sn.Arg1 != NoVal {
			if f.Nodes[sn.Arg1].Op == OpConstI32 {
				stepBase, stepK = sn.Arg0, int32(f.Nodes[sn.Arg1].Imm64)
			} else if f.Nodes[sn.Arg0].Op == OpConstI32 {
				stepBase, stepK = sn.Arg1, int32(f.Nodes[sn.Arg0].Imm64)
			}
		}
		if stepBase == NoVal || stepK <= 0 {
			continue
		}
		isNonNegStep := false
		if stepBase == guardedIV {
			if stepK == 1 {
				isNonNegStep = true
			} else if guardedBound != NoVal && int(guardedBound) < nNodes && f.Nodes[guardedBound].Op == OpConstI32 {
				bVal := int64(int32(f.Nodes[guardedBound].Imm64))
				if bVal+int64(stepK)-1 <= 0x7fffffff {
					isNonNegStep = true
				}
			}
		} else if stepK == 1 {
			// Also prove multi-step lexer/parser IVs: stepBase is a merge Phi inside
			// the loop whose inputs are either guardedIV or (guardedIV + 1) guarded by
			// a dominating (v <s anyBound) check on the incoming edge.
			isAddOneOf := func(v, base uint16) bool {
				if v == NoVal || int(v) >= nNodes {
					return false
				}
				vn := &f.Nodes[v]
				if vn.Dead || vn.Op != OpI32Add || vn.Arg0 == NoVal || vn.Arg1 == NoVal {
					return false
				}
				return (vn.Arg0 == base && f.Nodes[vn.Arg1].Op == OpConstI32 && int32(f.Nodes[vn.Arg1].Imm64) == 1) ||
					(vn.Arg1 == base && f.Nodes[vn.Arg0].Op == OpConstI32 && int32(f.Nodes[vn.Arg0].Imm64) == 1)
			}
			domProvesLtS := func(fromBlk, v uint16) bool {
				cur := fromBlk
				for steps := 0; steps < 8 && cur != bid && rpoIdx[cur] > rpoIdx[bid]; steps++ {
					pr := idom[cur]
					if pr < 0 {
						return false
					}
					pBlk := f.RPO[pr]
					pb := &f.Blocks[pBlk]
					if pb.Term == TermBranch && pb.TermCond != NoVal && pb.Succ0 != pb.Succ1 &&
						len(f.Blocks[cur].Preds) == 1 && f.Blocks[cur].Preds[0] == pBlk {
						wantT := cur == pb.Succ0
						cn := &f.Nodes[pb.TermCond]
						ng := false
						if cn.Op == OpI32Eqz && cn.Arg0 != NoVal {
							inn := &f.Nodes[cn.Arg0]
							if inn.Op.IsCompare() && !inn.Op.IsFloatCompare() {
								cn = inn
								ng = true
							}
						}
						t := wantT != ng
						if (t && ((cn.Op == OpI32LtS && cn.Arg0 == v) || (cn.Op == OpI32GtS && cn.Arg1 == v))) ||
							(!t && ((cn.Op == OpI32GeS && cn.Arg0 == v) || (cn.Op == OpI32LeS && cn.Arg1 == v))) {
							return true
						}
					}
					cur = pBlk
				}
				return false
			}
			var checkMergeVal func(v, predBlk uint16, depth int) bool
			checkMergeVal = func(v, predBlk uint16, depth int) bool {
				if v == guardedIV {
					return true
				}
				if isAddOneOf(v, guardedIV) && domProvesLtS(predBlk, v) {
					return true
				}
				if depth >= 3 || v == NoVal || int(v) >= nNodes {
					return false
				}
				vn := &f.Nodes[v]
				if vn.Dead || vn.Op != OpPhi || vn.Block == bid || rpoIdx[vn.Block] <= rpoIdx[bid] {
					return false
				}
				vpd := &f.Phis[vn.Arg0]
				if vpd.InCount == 0 {
					return false
				}
				for k := uint16(0); k < vpd.InCount; k++ {
					inp := f.PhiInputs[vpd.InStart+uint32(k)]
					if !checkMergeVal(inp.Val, inp.Pred, depth+1) {
						return false
					}
				}
				return true
			}
			if checkMergeVal(stepBase, latchBlk, 0) {
				isNonNegStep = true
			}
		}
		if isNonNegStep {
			nonNegI32[guardedIV] = true
		}
	}

	// Value replacement table for store-free dominated load CSE.
	var valRemap []uint16
	if !funcHasMemWrite {
		valRemap = SlabMake[uint16](f.TmpSlab, nNodes)
		for i := range valRemap {
			valRemap[i] = uint16(i)
		}
	}
	resolveVal := func(v uint16) uint16 {
		if len(valRemap) == 0 || v == NoVal || int(v) >= len(valRemap) {
			return v
		}
		return valRemap[v]
	}

	// Canonical comparison representation:
	//   op in {OpI32LtU, OpI32GeU, OpI32LtS, OpI32GeS, OpI32Eq, OpI32Ne,
	//          OpI64LtU, OpI64GeU, OpI64LtS, OpI64GeS, OpI64Eq, OpI64Ne}
	// or raw boolean (op == OpNop, a == condVal, b == NoVal).
	type cmpFact struct {
		op     Op
		a, b   uint16
		isTrue bool
	}
	invertCmp := func(op Op) Op {
		switch op {
		case OpI32LtU:
			return OpI32GeU
		case OpI32GeU:
			return OpI32LtU
		case OpI32LtS:
			return OpI32GeS
		case OpI32GeS:
			return OpI32LtS
		case OpI32Eq:
			return OpI32Ne
		case OpI32Ne:
			return OpI32Eq
		case OpI64LtU:
			return OpI64GeU
		case OpI64GeU:
			return OpI64LtU
		case OpI64LtS:
			return OpI64GeS
		case OpI64GeS:
			return OpI64LtS
		case OpI64Eq:
			return OpI64Ne
		case OpI64Ne:
			return OpI64Eq
		}
		return OpNop
	}
	extractCmp := func(v uint16, wantTrue bool) cmpFact {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return cmpFact{op: OpNop, a: v, b: NoVal, isTrue: wantTrue}
		}
		nd := &f.Nodes[v]
		neg := false
		if nd.Op == OpI32Eqz && nd.Arg0 != NoVal && int(nd.Arg0) < len(f.Nodes) {
			inner := &f.Nodes[nd.Arg0]
			if inner.Op.IsCompare() && !inner.Op.IsFloatCompare() {
				nd = inner
				neg = true
			}
		}
		tr := wantTrue != neg
		switch nd.Op {
		case OpI32LtU, OpI32GeU, OpI32LtS, OpI32GeS, OpI32Eq, OpI32Ne,
			OpI64LtU, OpI64GeU, OpI64LtS, OpI64GeS, OpI64Eq, OpI64Ne:
			op := nd.Op
			if !tr {
				op = invertCmp(op)
				tr = true
			}
			return cmpFact{op: op, a: nd.Arg0, b: nd.Arg1, isTrue: true}
		case OpI32GtU:
			op := OpI32LtU
			if !tr {
				op = OpI32GeU
			}
			return cmpFact{op: op, a: nd.Arg1, b: nd.Arg0, isTrue: true}
		case OpI32LeU:
			op := OpI32GeU
			if !tr {
				op = OpI32LtU
			}
			return cmpFact{op: op, a: nd.Arg1, b: nd.Arg0, isTrue: true}
		case OpI32GtS:
			op := OpI32LtS
			if !tr {
				op = OpI32GeS
			}
			return cmpFact{op: op, a: nd.Arg1, b: nd.Arg0, isTrue: true}
		case OpI32LeS:
			op := OpI32GeS
			if !tr {
				op = OpI32LtS
			}
			return cmpFact{op: op, a: nd.Arg1, b: nd.Arg0, isTrue: true}
		case OpI64GtU:
			op := OpI64LtU
			if !tr {
				op = OpI64GeU
			}
			return cmpFact{op: op, a: nd.Arg1, b: nd.Arg0, isTrue: true}
		case OpI64LeU:
			op := OpI64GeU
			if !tr {
				op = OpI64LtU
			}
			return cmpFact{op: op, a: nd.Arg1, b: nd.Arg0, isTrue: true}
		case OpI64GtS:
			op := OpI64LtS
			if !tr {
				op = OpI64GeS
			}
			return cmpFact{op: op, a: nd.Arg1, b: nd.Arg0, isTrue: true}
		case OpI64LeS:
			op := OpI64GeS
			if !tr {
				op = OpI64LtS
			}
			return cmpFact{op: op, a: nd.Arg1, b: nd.Arg0, isTrue: true}
		case OpI32Eqz:
			return cmpFact{op: OpI32Eqz, a: nd.Arg0, b: NoVal, isTrue: tr}
		case OpI64Eqz:
			return cmpFact{op: OpI64Eqz, a: nd.Arg0, b: NoVal, isTrue: tr}
		}
		return cmpFact{op: OpNop, a: v, b: NoVal, isTrue: tr}
	}

	matchSubOne32 := func(v uint16) (uint16, bool) {
		v = resolveVal(v)
		if v == NoVal || int(v) >= nNodes {
			return NoVal, false
		}
		n := &f.Nodes[v]
		if n.Op == OpI32Sub && n.Arg1 != NoVal && f.Nodes[n.Arg1].Op == OpConstI32 && int32(f.Nodes[n.Arg1].Imm64) == 1 {
			return resolveVal(n.Arg0), true
		}
		if n.Op == OpI32Add {
			if n.Arg1 != NoVal && f.Nodes[n.Arg1].Op == OpConstI32 && int32(f.Nodes[n.Arg1].Imm64) == -1 {
				return resolveVal(n.Arg0), true
			}
			if n.Arg0 != NoVal && f.Nodes[n.Arg0].Op == OpConstI32 && int32(f.Nodes[n.Arg0].Imm64) == -1 {
				return resolveVal(n.Arg1), true
			}
		}
		return NoVal, false
	}
	matchAddOne32 := func(v uint16) (uint16, bool) {
		v = resolveVal(v)
		if v == NoVal || int(v) >= nNodes {
			return NoVal, false
		}
		n := &f.Nodes[v]
		if n.Op == OpI32Add {
			if n.Arg1 != NoVal && f.Nodes[n.Arg1].Op == OpConstI32 && int32(f.Nodes[n.Arg1].Imm64) == 1 {
				return resolveVal(n.Arg0), true
			}
			if n.Arg0 != NoVal && f.Nodes[n.Arg0].Op == OpConstI32 && int32(f.Nodes[n.Arg0].Imm64) == 1 {
				return resolveVal(n.Arg1), true
			}
		}
		return NoVal, false
	}
	matchSubOne64 := func(v uint16) (uint16, bool) {
		v = resolveVal(v)
		if v == NoVal || int(v) >= nNodes {
			return NoVal, false
		}
		n := &f.Nodes[v]
		if n.Op == OpI64Sub && n.Arg1 != NoVal && f.Nodes[n.Arg1].Op == OpConstI64 && int64(f.Nodes[n.Arg1].Imm64) == 1 {
			return resolveVal(n.Arg0), true
		}
		if n.Op == OpI64Add {
			if n.Arg1 != NoVal && f.Nodes[n.Arg1].Op == OpConstI64 && int64(f.Nodes[n.Arg1].Imm64) == -1 {
				return resolveVal(n.Arg0), true
			}
			if n.Arg0 != NoVal && f.Nodes[n.Arg0].Op == OpConstI64 && int64(f.Nodes[n.Arg0].Imm64) == -1 {
				return resolveVal(n.Arg1), true
			}
		}
		return NoVal, false
	}

	// evalAgainst returns +1 if known proves query TRUE, -1 if FALSE, 0 if unknown.
	evalAgainst := func(known, query cmpFact) int {
		known.a = resolveVal(known.a)
		known.b = resolveVal(known.b)
		query.a = resolveVal(query.a)
		query.b = resolveVal(query.b)
		if known.op == OpNop {
			if query.op == OpNop && query.a == known.a {
				if known.isTrue == query.isTrue {
					return 1
				}
				return -1
			}
			if query.op == OpI32Eqz && query.a == known.a {
				if known.isTrue == query.isTrue {
					return -1
				}
				return 1
			}
			// If known is (X != 0) and X is non-negative i32, then (X - 1) >=s 0.
			if known.isTrue && int(known.a) < len(nonNegI32) && nonNegI32[known.a] &&
				(query.op == OpI32LtS || query.op == OpI32GeS) &&
				query.b != NoVal && f.Nodes[query.b].Op == OpConstI32 && int32(f.Nodes[query.b].Imm64) == 0 {
				if base, ok := matchSubOne32(query.a); ok && base == known.a {
					if query.op == OpI32GeS {
						return 1
					}
					return -1
				}
			}
			return 0
		}
		if known.op == OpI32Eqz {
			if query.op == OpI32Eqz && query.a == known.a {
				if known.isTrue == query.isTrue {
					return 1
				}
				return -1
			}
			if query.op == OpNop && query.a == known.a {
				if known.isTrue == query.isTrue {
					return -1
				}
				return 1
			}
			if !known.isTrue && int(known.a) < len(nonNegI32) && nonNegI32[known.a] &&
				(query.op == OpI32LtS || query.op == OpI32GeS) &&
				query.b != NoVal && f.Nodes[query.b].Op == OpConstI32 && int32(f.Nodes[query.b].Imm64) == 0 {
				if base, ok := matchSubOne32(query.a); ok && base == known.a {
					if query.op == OpI32GeS {
						return 1
					}
					return -1
				}
			}
			return 0
		}
		if known.op == OpI64Eqz {
			if query.op == OpI64Eqz && query.a == known.a {
				if known.isTrue == query.isTrue {
					return 1
				}
				return -1
			}
			return 0
		}
		// Both are normalized binary comparisons (isTrue == true).
		if query.op == OpNop || query.op == OpI32Eqz || query.op == OpI64Eqz {
			return 0
		}
		if known.a == query.a && known.b == query.b {
			if known.op == query.op {
				return 1
			}
			if invertCmp(known.op) == query.op {
				return -1
			}
			switch known.op {
			case OpI32LtU, OpI32LtS:
				if query.op == OpI32Ne {
					return 1
				}
				if query.op == OpI32Eq {
					return -1
				}
			case OpI64LtU, OpI64LtS:
				if query.op == OpI64Ne {
					return 1
				}
				if query.op == OpI64Eq {
					return -1
				}
			case OpI32Eq:
				if query.op == OpI32GeU || query.op == OpI32GeS {
					return 1
				}
				if query.op == OpI32LtU || query.op == OpI32LtS {
					return -1
				}
			case OpI64Eq:
				if query.op == OpI64GeU || query.op == OpI64GeS {
					return 1
				}
				if query.op == OpI64LtU || query.op == OpI64LtS {
					return -1
				}
			}
		}
		// Symmetric equality/inequality: (a == b) <=> (b == a), (a != b) <=> (b != a).
		if known.a == query.b && known.b == query.a {
			if (known.op == OpI32Eq && query.op == OpI32Eq) || (known.op == OpI32Ne && query.op == OpI32Ne) ||
				(known.op == OpI64Eq && query.op == OpI64Eq) || (known.op == OpI64Ne && query.op == OpI64Ne) {
				return 1
			}
			if (known.op == OpI32Eq && query.op == OpI32Ne) || (known.op == OpI32Ne && query.op == OpI32Eq) ||
				(known.op == OpI64Eq && query.op == OpI64Ne) || (known.op == OpI64Ne && query.op == OpI64Eq) {
				return -1
			}
			// a <u b => b >=u a (TRUE) and b <u a (FALSE).
			if (known.op == OpI32LtU && query.op == OpI32GeU) || (known.op == OpI32LtS && query.op == OpI32GeS) ||
				(known.op == OpI64LtU && query.op == OpI64GeU) || (known.op == OpI64LtS && query.op == OpI64GeS) {
				return 1
			}
			if (known.op == OpI32LtU && query.op == OpI32LtU) || (known.op == OpI32LtS && query.op == OpI32LtS) ||
				(known.op == OpI64LtU && query.op == OpI64LtU) || (known.op == OpI64LtS && query.op == OpI64LtS) {
				return -1
			}
		}
		// Constant unsigned range implication: a <u K1 => a <u K2 (K1 <= K2), a >=u K2 FALSE, a == K2 FALSE.
		if known.op == OpI32LtU && known.a == query.a &&
			f.Nodes[known.b].Op == OpConstI32 && f.Nodes[query.b].Op == OpConstI32 {
			k1 := uint32(f.Nodes[known.b].Imm64)
			k2 := uint32(f.Nodes[query.b].Imm64)
			if k1 <= k2 {
				if query.op == OpI32LtU || query.op == OpI32Ne {
					return 1
				}
				if query.op == OpI32GeU || query.op == OpI32Eq {
					return -1
				}
			}
		}
		// Constant signed range implications.
		if known.op == OpI32LtS && known.a == query.a &&
			f.Nodes[known.b].Op == OpConstI32 && f.Nodes[query.b].Op == OpConstI32 {
			k1 := int32(f.Nodes[known.b].Imm64)
			k2 := int32(f.Nodes[query.b].Imm64)
			if k1 <= k2 {
				if query.op == OpI32LtS || query.op == OpI32Ne {
					return 1
				}
				if query.op == OpI32GeS || query.op == OpI32Eq {
					return -1
				}
			}
		}
		if known.op == OpI32GeS && known.a == query.a &&
			f.Nodes[known.b].Op == OpConstI32 && f.Nodes[query.b].Op == OpConstI32 {
			k1 := int32(f.Nodes[known.b].Imm64)
			k2 := int32(f.Nodes[query.b].Imm64)
			if k1 >= k2 {
				if query.op == OpI32GeS {
					return 1
				}
				if query.op == OpI32LtS {
					return -1
				}
				if k1 > k2 {
					if query.op == OpI32Ne {
						return 1
					}
					if query.op == OpI32Eq {
						return -1
					}
				}
			}
		}
		// Exact theorem: a <s b => (b - 1) >=s a (TRUE) and (b - 1) <s a (FALSE).
		// Because a <s b guarantees b != INT_MIN, b - 1 cannot underflow.
		if known.op == OpI32LtS && query.b == known.a && (query.op == OpI32GeS || query.op == OpI32LtS) {
			if base, ok := matchSubOne32(query.a); ok && base == known.b {
				if query.op == OpI32GeS {
					return 1
				}
				return -1
			}
		}
		if known.op == OpI64LtS && query.b == known.a && (query.op == OpI64GeS || query.op == OpI64LtS) {
			if base, ok := matchSubOne64(query.a); ok && base == known.b {
				if query.op == OpI64GeS {
					return 1
				}
				return -1
			}
		}
		// Exact theorem: a <u b => (b - 1) >=u a (TRUE) and (b - 1) <u a (FALSE).
		// Because a <u b guarantees b != 0, b - 1 cannot underflow.
		if known.op == OpI32LtU && query.b == known.a && (query.op == OpI32GeU || query.op == OpI32LtU) {
			if base, ok := matchSubOne32(query.a); ok && base == known.b {
				if query.op == OpI32GeU {
					return 1
				}
				return -1
			}
		}
		if known.op == OpI64LtU && query.b == known.a && (query.op == OpI64GeU || query.op == OpI64LtU) {
			if base, ok := matchSubOne64(query.a); ok && base == known.b {
				if query.op == OpI64GeU {
					return 1
				}
				return -1
			}
		}
		// Non-negative i32 IV implications:
		// If known is (X <s Y) and X >= 0, then X <u Y, (X + 1) >=s 0, and (X - 1) <s Y (if X != 0).
		if known.op == OpI32LtS && int(known.a) < len(nonNegI32) && nonNegI32[known.a] {
			if query.a == known.a && query.b == known.b {
				if query.op == OpI32LtU {
					return 1
				}
				if query.op == OpI32GeU {
					return -1
				}
			}
			if (query.op == OpI32GeS || query.op == OpI32LtS) &&
				query.b != NoVal && f.Nodes[query.b].Op == OpConstI32 && int32(f.Nodes[query.b].Imm64) == 0 {
				if base, ok := matchAddOne32(query.a); ok && base == known.a {
					if query.op == OpI32GeS {
						return 1
					}
					return -1
				}
			}
			// If X >= 0 and X <s Y, then (Y - 1) >=s (X - 1) (neither can underflow:
			// X >= 0 => X - 1 >= -1, Y > X >= 0 => Y - 1 >= 0).
			if qBase, okB := matchSubOne32(query.b); okB && qBase == known.a && (query.op == OpI32GeS || query.op == OpI32LtS) {
				if base, ok := matchSubOne32(query.a); ok && base == known.b {
					if query.op == OpI32GeS {
						return 1
					}
					return -1
				}
			}
		}
		return 0
	}

	removePredEdge := func(from, to uint16) {
		tb := &f.Blocks[to]
		out := tb.Preds[:0]
		for _, p := range tb.Preds {
			if p != from {
				out = append(out, p)
			}
		}
		tb.Preds = out
		for _, pnid := range tb.Phis {
			pnd := &f.Nodes[pnid]
			if pnd.Dead {
				continue
			}
			pd := &f.Phis[pnd.Arg0]
			w := uint16(0)
			for k := uint16(0); k < pd.InCount; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred != from {
					f.PhiInputs[pd.InStart+uint32(w)] = inp
					w++
				}
			}
			pd.InCount = w
		}
	}

	type domLoadEntry struct {
		addrOrConst uint32
		off         uint32
		val         uint16
		sub         uint8
		isConstAddr bool
	}
	var domLoadStack []domLoadEntry
	remappedAny := false
	if !funcHasMemWrite {
		domLoadStack = SlabCap[domLoadEntry](f.TmpSlab, 32)
	}

	var facts [32]cmpFact
	nFacts := 0
	folded := false

	var dfs func(bid uint16)
	dfs = func(bid uint16) {
		b := &f.Blocks[bid]
		loadUndoMark := len(domLoadStack)
		if !funcHasMemWrite {
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op != OpLoad || nd.Sub&MemFlagMask != 0 {
					continue
				}
				var key domLoadEntry
				aVal := resolveVal(nd.Arg0)
				if aVal != NoVal && int(aVal) < nNodes && f.Nodes[aVal].Op == OpConstI32 {
					key = domLoadEntry{isConstAddr: true, addrOrConst: uint32(f.Nodes[aVal].Imm64), off: nd.Imm32, sub: nd.Sub, val: nid}
				} else {
					key = domLoadEntry{isConstAddr: false, addrOrConst: uint32(aVal), off: nd.Imm32, sub: nd.Sub, val: nid}
				}
				found := uint16(NoVal)
				for i := len(domLoadStack) - 1; i >= 0; i-- {
					e := &domLoadStack[i]
					if e.addrOrConst == key.addrOrConst && e.off == key.off && e.sub == key.sub && e.isConstAddr == key.isConstAddr {
						found = e.val
						break
					}
				}
				if found != NoVal {
					valRemap[nid] = found
					nd.Dead = true
					remappedAny = true
				} else if len(domLoadStack) < 128 {
					domLoadStack = SlabAppendOne(f.TmpSlab, domLoadStack, key)
				}
			}
		}
		if nFacts > 0 {
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				if (nd.Op >= OpI32Eq && nd.Op <= OpI64GeU) || nd.Op == OpI32Eqz || nd.Op == OpI64Eqz {
					q := extractCmp(nid, true)
					if q.op != OpNop {
						res := 0
						for i := nFacts - 1; i >= 0; i-- {
							if r := evalAgainst(facts[i], q); r != 0 {
								res = r
								break
							}
						}
						if res != 0 {
							v := uint64(0)
							if res > 0 {
								v = 1
							}
							nd.Op = OpConstI32
							nd.Typ = MtI32
							nd.Imm64 = v
							nd.Arg0, nd.Arg1, nd.Arg2 = NoVal, NoVal, NoVal
							nd.Remat = true
							folded = true
						}
					}
				} else if nd.Op == OpI32And && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
					a0, a1 := resolveVal(nd.Arg0), resolveVal(nd.Arg1)
					if (f.Nodes[a0].Op == OpConstI32 && uint32(f.Nodes[a0].Imm64) == 0) ||
						(f.Nodes[a1].Op == OpConstI32 && uint32(f.Nodes[a1].Imm64) == 0) {
						nd.Op = OpConstI32
						nd.Typ = MtI32
						nd.Imm64 = 0
						nd.Arg0, nd.Arg1, nd.Arg2 = NoVal, NoVal, NoVal
						nd.Remat = true
						folded = true
					}
				} else if nd.Op == OpSelect && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
					a0, a1 := resolveVal(nd.Arg0), resolveVal(nd.Arg1)
					if a0 == a1 || (f.Nodes[a0].Op == OpConstI32 && f.Nodes[a1].Op == OpConstI32 && uint32(f.Nodes[a0].Imm64) == uint32(f.Nodes[a1].Imm64)) {
						nd.Op = OpCopy
						nd.Arg0 = a0
						nd.Arg1, nd.Arg2 = NoVal, NoVal
						folded = true
					} else if nd.Arg2 != NoVal {
						c := resolveVal(nd.Arg2)
						if c != NoVal && f.Nodes[c].Op == OpConstI32 {
							pick := nd.Arg1
							if uint32(f.Nodes[c].Imm64) != 0 {
								pick = nd.Arg0
							}
							nd.Op = OpCopy
							nd.Arg0 = pick
							nd.Arg1, nd.Arg2 = NoVal, NoVal
							folded = true
						}
					}
				}
			}
		}
		if b.Term == TermBranch && b.TermCond != NoVal && b.Succ0 != b.Succ1 {
			res := 0
			if tc := resolveVal(b.TermCond); tc != NoVal && f.Nodes[tc].Op == OpConstI32 {
				if uint32(f.Nodes[tc].Imm64) != 0 {
					res = 1
				} else {
					res = -1
				}
			}
			var q cmpFact
			if res == 0 {
				q = extractCmp(b.TermCond, true)
			}
			// Direct non-negative IV check (even if nFacts == 0): iv >=s 0 is TRUE, iv <s 0 is FALSE.
			if res == 0 {
				qa := resolveVal(q.a)
				if int(qa) < len(nonNegI32) && nonNegI32[qa] &&
					(q.op == OpI32LtS || q.op == OpI32GeS) &&
					q.b != NoVal && f.Nodes[q.b].Op == OpConstI32 && int32(f.Nodes[q.b].Imm64) == 0 {
					if q.op == OpI32GeS {
						res = 1
					} else {
						res = -1
					}
				}
			}
			if res == 0 && nFacts > 0 {
				for i := nFacts - 1; i >= 0; i-- {
					if r := evalAgainst(facts[i], q); r != 0 {
						res = r
						break
					}
				}
			}
			if res > 0 {
				deadSucc := b.Succ1
				b.Term = TermJump
				b.TermCond = NoVal
				b.Succ1 = NoBlock
				removePredEdge(bid, deadSucc)
				folded = true
			} else if res < 0 {
				deadSucc := b.Succ0
				b.Term = TermJump
				b.TermCond = NoVal
				b.Succ0 = b.Succ1
				b.Succ1 = NoBlock
				removePredEdge(bid, deadSucc)
				folded = true
			}
		}
		for ch := firstChild[bid]; ch >= 0; ch = nextSib[ch] {
			cbid := uint16(ch)
			pushed := false
			if b.Term == TermBranch && b.TermCond != NoVal && b.Succ0 != b.Succ1 &&
				len(f.Blocks[cbid].Preds) == 1 && f.Blocks[cbid].Preds[0] == bid && nFacts < len(facts) {
				if cbid == b.Succ0 {
					facts[nFacts] = extractCmp(b.TermCond, true)
					nFacts++
					pushed = true
				} else if cbid == b.Succ1 {
					facts[nFacts] = extractCmp(b.TermCond, false)
					nFacts++
					pushed = true
				}
			}
			dfs(cbid)
			if pushed {
				nFacts--
			}
		}
		domLoadStack = domLoadStack[:loadUndoMark]
	}
	dfs(f.RPO[0])

	if remappedAny {
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if b.TermCond != NoVal {
				b.TermCond = resolveVal(b.TermCond)
			}
			for _, pnid := range b.Phis {
				pnd := &f.Nodes[pnid]
				if pnd.Dead {
					continue
				}
				pd := &f.Phis[pnd.Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					inp := &f.PhiInputs[pd.InStart+uint32(k)]
					inp.Val = resolveVal(inp.Val)
				}
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				f.RemapNodeArgs(nd, resolveVal)
			}
		}
	}

	if folded {
		f.ComputeRPO()
		// Recompute hasAnyCall in case all dead panic/trap calls became unreachable.
		hasCall := false
		for _, bid := range f.RPO {
			for _, nid := range f.Blocks[bid].Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && (nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc) {
					hasCall = true
					break
				}
			}
			if hasCall {
				break
			}
		}
		f.HasAnyCall = hasCall
		f.runDCE()
		return false
	}
	// Convert raIdom from RPO indices to block IDs so runLICM can reuse it directly.
	idom[f.RPO[0]] = int(f.RPO[0])
	for i := 1; i < len(f.RPO); i++ {
		bid := f.RPO[i]
		if pRPO := idom[bid]; pRPO >= 0 {
			idom[bid] = int(f.RPO[pRPO])
		}
	}
	return true
}

// foldSwitchChainsToBrTable rewrites dense sequential `if (x == c0) ... else if (x == c1) ...`
// dispatch chains (>= 5 cases on the same i32 ValueID, span <= 64, density >= 50%)
// into a single TermBrTable jump table.
//
//go:noinline
func (zr *zColdFunc) foldSwitchChainsToBrTable() bool {
	f := zr.Func
	if len(f.RPO) < 6 || len(f.Nodes) >= MaxNodes-4 {
		return false
	}
	nInitNodes := len(f.Nodes)
	useMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(useMark)
	useCnt := SlabMake[uint16](f.TmpSlab, nInitNodes)
	bumpUse := func(v uint16) {
		if v != NoVal && int(v) < nInitNodes && useCnt[v] < 0xFFFF {
			useCnt[v]++
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		bumpUse(b.TermCond)
		for _, pnid := range b.Phis {
			if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
				continue
			}
			pd := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				bumpUse(f.PhiInputs[pd.InStart+uint32(k)].Val)
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			args, nA, extra := f.NodeArgs(nd)
			for i := 0; i < nA; i++ {
				bumpUse(args[i])
			}
			for _, v := range extra {
				bumpUse(v)
			}
		}
	}

	matchEqConst := func(b *Block) (key uint16, c int32, matchBlk, nextBlk uint16, ok bool) {
		if b.Term != TermBranch || b.TermCond == NoVal || int(b.TermCond) >= len(f.Nodes) {
			return 0, 0, 0, 0, false
		}
		if b.Succ0 == NoBlock || b.Succ1 == NoBlock || b.Succ0 == b.Succ1 {
			return 0, 0, 0, 0, false
		}
		cnd := &f.Nodes[b.TermCond]
		if cnd.Dead {
			return 0, 0, 0, 0, false
		}
		switch cnd.Op {
		case OpI32Eqz:
			if cnd.Arg0 != NoVal && int(cnd.Arg0) < len(f.Nodes) && f.Nodes[cnd.Arg0].Typ == MtI32 && !f.Nodes[cnd.Arg0].Op.IsConst() {
				return cnd.Arg0, 0, b.Succ0, b.Succ1, true
			}
		case OpI32Eq, OpI32Ne:
			if cnd.Arg0 == NoVal || cnd.Arg1 == NoVal || int(cnd.Arg0) >= len(f.Nodes) || int(cnd.Arg1) >= len(f.Nodes) {
				return 0, 0, 0, 0, false
			}
			a0, a1 := &f.Nodes[cnd.Arg0], &f.Nodes[cnd.Arg1]
			var k uint16
			var cv int32
			if a1.Op == OpConstI32 && a0.Typ == MtI32 && !a0.Op.IsConst() {
				k, cv = cnd.Arg0, int32(a1.Imm64)
			} else if a0.Op == OpConstI32 && a1.Typ == MtI32 && !a1.Op.IsConst() {
				k, cv = cnd.Arg1, int32(a0.Imm64)
			} else {
				return 0, 0, 0, 0, false
			}
			if cnd.Op == OpI32Eq {
				return k, cv, b.Succ0, b.Succ1, true
			}
			return k, cv, b.Succ1, b.Succ0, true
		}
		return 0, 0, 0, 0, false
	}

	// Only allow intermediate link blocks that contain nothing except their
	// single-use branch comparison and pure constant nodes (which we hoist to head on fold).
	isPureLinkBlock := func(b *Block) bool {
		if len(b.Phis) != 0 {
			return false
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			if nid == b.TermCond && int(nid) < nInitNodes && useCnt[nid] == 1 {
				continue
			}
			return false
		}
		return true
	}

	isEmptyJump := func(b *Block) bool {
		if b.Term != TermJump || b.Succ0 == NoBlock || len(b.Phis) != 0 {
			return false
		}
		for _, nid := range b.Nodes {
			if !f.Nodes[nid].Dead {
				return false
			}
		}
		return true
	}

	type switchCase struct {
		val int32
		tgt uint16
	}

	tmpMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(tmpMark)
	folded := SlabMake[bool](f.TmpSlab, len(f.Blocks))
	changed := false
	var casesBuf [96]switchCase
	var chainBuf [96]uint16

	for _, headID := range f.RPO {
		if folded[headID] || len(f.Nodes) >= MaxNodes-4 {
			continue
		}
		head := &f.Blocks[headID]
		key, c0, m0, nxt, ok := matchEqConst(head)
		if !ok {
			continue
		}

		// Walk the sequential equality chain from head using stack scratch (zero heap maps).
		cases := casesBuf[:0]
		cases = append(cases, switchCase{val: c0, tgt: m0})
		chainBlks := chainBuf[:0]
		chainBlks = append(chainBlks, headID)
		inChain := func(id uint16) bool {
			for _, b := range chainBlks {
				if b == id {
					return true
				}
			}
			return false
		}
		seenVal := func(v int32) bool {
			for i := range cases {
				if cases[i].val == v {
					return true
				}
			}
			return false
		}
		defaultBlk := nxt
		prev := headID

		for len(chainBlks) < 96 {
			// Skip at most one empty single-predecessor jump trampoline between links.
			cur := nxt
			if cur == NoBlock || inChain(cur) || folded[cur] {
				break
			}
			cb := &f.Blocks[cur]
			if len(cb.Preds) != 1 || cb.Preds[0] != prev {
				break
			}
			if isEmptyJump(cb) {
				trampNext := cb.Succ0
				if trampNext == NoBlock || inChain(trampNext) || folded[trampNext] {
					break
				}
				tb := &f.Blocks[trampNext]
				if len(tb.Preds) != 1 || tb.Preds[0] != cur || !isPureLinkBlock(tb) {
					break
				}
				k2, c2, m2, n2, ok2 := matchEqConst(tb)
				if !ok2 || k2 != key {
					break
				}
				if len(chainBlks)+2 > len(chainBuf) {
					break
				}
				chainBlks = append(chainBlks, cur, trampNext)
				if !seenVal(c2) && len(cases) < len(casesBuf) {
					cases = append(cases, switchCase{val: c2, tgt: m2})
				}
				defaultBlk = n2
				prev = trampNext
				nxt = n2
				continue
			}
			if !isPureLinkBlock(cb) {
				break
			}
			k2, c2, m2, n2, ok2 := matchEqConst(cb)
			if !ok2 || k2 != key {
				break
			}
			chainBlks = append(chainBlks, cur)
			if !seenVal(c2) && len(cases) < len(casesBuf) {
				cases = append(cases, switchCase{val: c2, tgt: m2})
			}
			defaultBlk = n2
			prev = cur
			nxt = n2
		}

		if len(cases) < 2 || defaultBlk == NoBlock || inChain(defaultBlk) {
			continue
		}
		minC, maxC := int64(cases[0].val), int64(cases[0].val)
		allSameMatch := cases[0].tgt != NoBlock && !inChain(cases[0].tgt) && cases[0].tgt != defaultBlk
		for _, cs := range cases[1:] {
			if int64(cs.val) < minC {
				minC = int64(cs.val)
			}
			if int64(cs.val) > maxC {
				maxC = int64(cs.val)
			}
			if cs.tgt != cases[0].tgt {
				allSameMatch = false
			}
		}
		termCondOK := len(cases) >= 5 || (int(head.TermCond) < len(useCnt) && useCnt[head.TermCond] == 1)
		isContigRange := allSameMatch && len(cases) >= 4 && (maxC-minC) == int64(len(cases)-1) && (maxC-minC) <= 0x7FFFFFFF && len(f.Nodes) < MaxNodes-8 && termCondOK
		var bitDiff2 uint32
		if allSameMatch && !isContigRange && len(cases) == 2 && len(f.Nodes) < MaxNodes-8 && termCondOK {
			d := uint32(cases[0].val) ^ uint32(cases[1].val)
			if d != 0 && (d&(d-1)) == 0 {
				bitDiff2 = d
			}
		}
		useBitmask := isContigRange || bitDiff2 != 0 ||
			(allSameMatch && len(cases) >= 4 && (maxC-minC) >= 0 && (maxC-minC) < 64 && len(f.Nodes) < MaxNodes-16 && termCondOK)
		var orDiff uint32
		shift := 0
		var scaledSpan int64
		if !useBitmask {
			if len(cases) < 5 {
				continue
			}
			for _, cs := range cases {
				orDiff |= uint32(int64(cs.val) - minC)
			}
			if orDiff != 0 {
				if tz := bits.TrailingZeros32(orDiff); tz >= 1 && tz <= 3 {
					shift = tz
				}
			}
			scaledSpan = ((maxC - minC) >> uint(shift)) + 1
			maxSpan := int64(128)
			maxInvDensity := int64(2)
			if len(cases) >= 12 {
				maxSpan = 256
				maxInvDensity = 8
			} else if len(cases) >= 10 {
				maxSpan = 256
				maxInvDensity = 4
			}
			if scaledSpan < 5 || scaledSpan > maxSpan || int64(len(cases))*maxInvDensity < scaledSpan {
				continue
			}
		}
		// Never target an intermediate chain block.
		badTgt := false
		for _, cs := range cases {
			if cs.tgt == NoBlock || inChain(cs.tgt) {
				badTgt = true
				break
			}
		}
		if badTgt {
			continue
		}

		// Collect unique outgoing targets (all cases + defaultBlk) and verify Phi
		// compatibility: every target with Phis must agree on incoming values across
		// all predecessors in chainBlks.
		uniqTgts := make([]uint16, 0, len(cases)+1)
		seenTgt := make(map[uint16]bool, len(cases)+1)
		addTgt := func(t uint16) {
			if !seenTgt[t] {
				seenTgt[t] = true
				uniqTgts = append(uniqTgts, t)
			}
		}
		addTgt(defaultBlk)
		for _, cs := range cases {
			addTgt(cs.tgt)
		}

		phiOK := true
		for _, t := range uniqTgts {
			tb := &f.Blocks[t]
			if len(tb.Phis) == 0 {
				continue
			}
			for _, pnid := range tb.Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				pd := &f.Phis[f.Nodes[pnid].Arg0]
				var agreed uint16 = NoVal
				hasAgreed := false
				for k := uint16(0); k < pd.InCount; k++ {
					inp := f.PhiInputs[pd.InStart+uint32(k)]
					if inChain(inp.Pred) {
						if !hasAgreed {
							agreed = inp.Val
							hasAgreed = true
						} else if inp.Val != agreed {
							phiOK = false
							break
						}
					}
				}
				if !phiOK {
					break
				}
			}
			if !phiOK {
				break
			}
		}
		if !phiOK {
			continue
		}

		// Hoist any constant nodes from intermediate chain blocks into head so no
		// surviving target can reference a dead block's constant.
		for _, bid := range chainBlks[1:] {
			folded[bid] = true
			for _, nid := range f.Blocks[bid].Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && nd.Op.IsConst() {
					nd.Block = headID
					head.Nodes = SlabAppendOne(f.Slab,

						head.Nodes, nid)
				}
			}
			f.Blocks[bid].Nodes = nil
			f.Blocks[bid].Term = TermTrap
			f.Blocks[bid].TermCond = NoVal
			f.Blocks[bid].Succ0 = NoBlock
			f.Blocks[bid].Succ1 = NoBlock
		}
		// Update any loopEndBlk pointing to a removed chain block.
		for bi := range f.Blocks {
			if lb := f.Blocks[bi].LoopEndBlk; lb != NoBlock && lb != headID && inChain(lb) {
				f.Blocks[bi].LoopEndBlk = headID
			}
		}

		if useBitmask {
			matchBlk := cases[0].tgt
			if isContigRange {
				// Contiguous same-target chain {minC..maxC} -> single unsigned range check:
				//   (key - minC) <=u (maxC - minC)  (or key <=u maxC when minC == 0)
				diffVal := key
				if minC != 0 {
					cMinID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpConstI32, Typ: MtI32, Imm64: uint64(uint32(int32(minC))), Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
					})
					subID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpI32Sub, Typ: MtI32, Arg0: key, Arg1: cMinID, Arg2: NoVal, Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot,
					})
					head.Nodes = SlabAppend(f.Slab, head.Nodes, cMinID, subID)
					diffVal = subID
				}
				cSpanID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpConstI32, Typ: MtI32, Imm64: uint64(uint32(maxC - minC)), Block: headID,
					PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
				})
				condID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpI32LeU, Typ: MtI32, Arg0: diffVal, Arg1: cSpanID, Arg2: NoVal, Block: headID,
					PhysReg: RegNone, HomeSlot: NoSlot,
				})
				head.Nodes = SlabAppend(f.Slab, head.Nodes, cSpanID, condID)
				head.Term = TermBranch
				head.TermCond = condID
				head.Succ0 = matchBlk
				head.Succ1 = defaultBlk
				head.TableStart = 0
				head.TableCount = 0
			} else if bitDiff2 != 0 {
				// 2-case single-bit-diff chain (e.g. 'E'|'e') -> (key | bit) == (c0 | bit).
				cBitID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpConstI32, Typ: MtI32, Imm64: uint64(bitDiff2), Block: headID,
					PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
				})
				orID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpI32Or, Typ: MtI32, Arg0: key, Arg1: cBitID, Arg2: NoVal, Block: headID,
					PhysReg: RegNone, HomeSlot: NoSlot,
				})
				cTgtID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpConstI32, Typ: MtI32, Imm64: uint64(uint32(cases[0].val) | bitDiff2), Block: headID,
					PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
				})
				condID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpI32Eq, Typ: MtI32, Arg0: orID, Arg1: cTgtID, Arg2: NoVal, Block: headID,
					PhysReg: RegNone, HomeSlot: NoSlot,
				})
				head.Nodes = SlabAppend(f.Slab, head.Nodes, cBitID, orID, cTgtID, condID)
				head.Term = TermBranch
				head.TermCond = condID
				head.Succ0 = matchBlk
				head.Succ1 = defaultBlk
				head.TableStart = 0
				head.TableCount = 0
				f.OpFlags |= FlagBitwise
			} else {
				// Single-branch bitmask dispatch:
				//   diff = key (if 0 <= minC && maxC < width) else key - minC
				//   cond = (diff <=u hi) & ((mask >> diff) & 1)
				//   br_if cond -> matchBlk else defaultBlk
				use64 := (maxC - minC) >= 32
				base := minC
				hi := maxC - minC
				if minC >= 0 && ((!use64 && maxC < 32) || (use64 && maxC < 64)) {
					base = 0
					hi = maxC
				}
				diffVal := key
				if base != 0 {
					cBaseID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpConstI32, Typ: MtI32, Imm64: uint64(uint32(int32(base))), Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
					})
					subID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpI32Sub, Typ: MtI32, Arg0: key, Arg1: cBaseID, Arg2: NoVal, Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot,
					})
					head.Nodes = SlabAppend(f.Slab, head.Nodes, cBaseID, subID)
					diffVal = subID
				}
				cHiID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpConstI32, Typ: MtI32, Imm64: uint64(uint32(hi)), Block: headID,
					PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
				})
				inRangeID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpI32LeU, Typ: MtI32, Arg0: diffVal, Arg1: cHiID, Arg2: NoVal, Block: headID,
					PhysReg: RegNone, HomeSlot: NoSlot,
				})
				var mask uint64
				for _, cs := range cases {
					mask |= uint64(1) << uint(int64(cs.val)-base)
				}
				var bitID uint16
				if !use64 {
					cMaskID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpConstI32, Typ: MtI32, Imm64: mask & 0xFFFFFFFF, Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
					})
					shrID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpI32ShrU, Typ: MtI32, Arg0: cMaskID, Arg1: diffVal, Arg2: NoVal, Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot,
					})
					head.Nodes = SlabAppend(f.Slab, head.Nodes, cHiID, inRangeID, cMaskID, shrID)
					bitID = shrID
				} else {
					cMaskID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpConstI64, Typ: MtI64, Imm64: mask, Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
					})
					extID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpI64ExtendI32U, Typ: MtI64, Arg0: diffVal, Arg1: NoVal, Arg2: NoVal, Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot,
					})
					shrID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpI64ShrU, Typ: MtI64, Arg0: cMaskID, Arg1: extID, Arg2: NoVal, Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot,
					})
					wrapID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpI32WrapI64, Typ: MtI32, Arg0: shrID, Arg1: NoVal, Arg2: NoVal, Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot,
					})
					head.Nodes = SlabAppend(f.Slab, head.Nodes, cHiID, inRangeID, cMaskID, extID, shrID, wrapID)
					bitID = wrapID
				}
				// Since inRangeID is 0 or 1, (inRangeID & bitID) extracts bit 0 AND gates by range in 1 op!
				condID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpI32And, Typ: MtI32, Arg0: inRangeID, Arg1: bitID, Arg2: NoVal, Block: headID,
					PhysReg: RegNone, HomeSlot: NoSlot,
				})
				head.Nodes = SlabAppendOne(f.Slab, head.Nodes, condID)
				head.Term = TermBranch
				head.TermCond = condID
				head.Succ0 = matchBlk
				head.Succ1 = defaultBlk
				head.TableStart = 0
				head.TableCount = 0
				f.OpFlags |= FlagShift | FlagBitwise
			}
		} else {
			// Compute index = key - minC (if minC != 0).
			idxVal := key
			if minC != 0 {
				cMinID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: OpConstI32, Typ: MtI32, Imm64: uint64(uint32(int32(minC))), Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
					})
				subID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: OpI32Sub, Typ: MtI32, Arg0: key, Arg1: cMinID, Arg2: NoVal, Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot,
					})
				head.Nodes = SlabAppend(f.Slab,

					head.Nodes, cMinID, subID)
				idxVal = subID
			}

			if shift > 0 {
				cShID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: OpConstI32, Typ: MtI32, Imm64: uint64(shift), Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
					})
				rotID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: OpI32Rotr, Typ: MtI32, Arg0: idxVal, Arg1: cShID, Arg2: NoVal, Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot,
					})
				head.Nodes = SlabAppend(f.Slab,

					head.Nodes, cShID, rotID)
				idxVal = rotID
			}

			// Rewrite head into TermBrTable.
			tStart := uint32(len(f.TableTargets))
			for i := int64(0); i < scaledSpan; i++ {
				f.TableTargets = SlabAppendOne(f.Slab, f.TableTargets, defaultBlk)
			}
			for _, cs := range cases {
				f.TableTargets[tStart+uint32((int64(cs.val)-minC)>>uint(shift))] = cs.tgt
			}
			head.Term = TermBrTable
			head.TermCond = idxVal
			head.Succ0 = defaultBlk
			head.Succ1 = NoBlock
			head.TableStart = tStart
			head.TableCount = uint32(scaledSpan)
		}

		// Rewrite preds and Phi inputs on every outgoing target block.
		for _, t := range uniqTgts {
			tb := &f.Blocks[t]
			hasHead := false
			w := 0
			for _, p := range tb.Preds {
				if inChain(p) {
					if !hasHead {
						tb.Preds[w] = headID
						w++
						hasHead = true
					}
					continue
				}
				tb.Preds[w] = p
				w++
			}
			if !hasHead {
				tb.Preds = SlabAppendOne(f.Slab, tb.Preds[:w], headID)
			} else {
				tb.Preds = tb.Preds[:w]
			}
			for _, pnid := range tb.Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				pd := &f.Phis[f.Nodes[pnid].Arg0]
				hasHeadPhi := false
				pw := uint16(0)
				for k := uint16(0); k < pd.InCount; k++ {
					inp := f.PhiInputs[pd.InStart+uint32(k)]
					if inChain(inp.Pred) {
						if !hasHeadPhi {
							inp.Pred = headID
							f.PhiInputs[pd.InStart+uint32(pw)] = inp
							pw++
							hasHeadPhi = true
						}
						continue
					}
					f.PhiInputs[pd.InStart+uint32(pw)] = inp
					pw++
				}
				pd.InCount = pw
			}
		}
		changed = true
	}

	if changed {
		f.ComputeRPO()
	}
	return changed
}
func (f *Func) ifConvertDiamonds(allowCondStore bool) bool {
	if len(f.Blocks) < 3 || len(f.RPO) < 3 {
		return false
	}
	isPureSpeculable := func(nd *Node) bool {
		if nd.Op.IsConst() {
			return true
		}
		if !nd.Op.IsPure() {
			// Power-of-2 constant div/rem can never trap (divisor != 0 && != -1)
			// and lowers to 2-3 cheap shift/mask instructions.
			switch nd.Op {
			case OpI32DivS, OpI32DivU, OpI32RemS, OpI32RemU:
				if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
					d := int32(f.Nodes[nd.Arg1].Imm64)
					if d > 0 && (d&(d-1)) == 0 {
						return true
					}
				}
			case OpI64DivS, OpI64DivU, OpI64RemS, OpI64RemU:
				if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 {
					d := int64(f.Nodes[nd.Arg1].Imm64)
					if d > 0 && (d&(d-1)) == 0 {
						return true
					}
				}
			}
			return false
		}
		switch nd.Op {
		case OpParam, OpPhi, OpNop, OpHostBase, OpHostConstBase,
			OpF32Div, OpF64Div, OpF32Sqrt, OpF64Sqrt:
			return false
		}
		return true
	}
	anyChanged := false
	deadMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(deadMark)
	deadBlk := SlabMake[bool](f.TmpSlab, len(f.Blocks))
	for pass := 0; pass < 8; pass++ {
		changed := false
		if len(deadBlk) < len(f.Blocks) {
			deadBlk = SlabMake[bool](f.TmpSlab, len(f.Blocks))
		} else {
			clear(deadBlk[:len(f.Blocks)])
		}
		for _, headID := range f.RPO {
			if deadBlk[headID] {
				continue
			}
			head := &f.Blocks[headID]
			if head.Term != TermBranch || head.TermCond == NoVal ||
				head.Succ0 == NoBlock || head.Succ1 == NoBlock ||
				head.Succ0 == head.Succ1 || head.Succ0 == headID || head.Succ1 == headID {
				continue
			}
			if f.Nodes[head.TermCond].Typ != MtI32 {
				continue
			}
			hasLivePhi := func(blk *Block) bool {
				for _, pnid := range blk.Phis {
					if !f.Nodes[pnid].Dead {
						return true
					}
				}
				return false
			}
			irMemAccessWidth := func(sub uint8) uint8 {
				switch sub &^ MemFlagMask {
				case MemI8S, MemI8U:
					return 1
				case MemI16S, MemI16U:
					return 2
				case MemI32, MemI32S, MemI32U, MemF32:
					return 4
				case MemI64, MemF64:
					return 8
				case MemV128:
					return 16
				}
				return 0
			}
			findSafeLoadAddr := func(minW uint8, targetAddr uint16) (uint16, bool) {
				if minW == 0 {
					return 0, false
				}
				// Extract base pointer of targetAddr (if targetAddr = base + const or base - const)
				// so non-zero-offset dominating loads only speculate on the same object/buffer.
				targetBase := targetAddr
				if targetAddr != NoVal && int(targetAddr) < len(f.Nodes) {
					tn := &f.Nodes[targetAddr]
					if tn.Op == OpI32Add || tn.Op == OpI32Sub {
						if tn.Arg0 != NoVal && tn.Arg1 != NoVal && f.Nodes[tn.Arg1].Op == OpConstI32 && !f.Nodes[tn.Arg0].Op.IsConst() {
							targetBase = tn.Arg0
						} else if tn.Op == OpI32Add && tn.Arg0 != NoVal && tn.Arg1 != NoVal && f.Nodes[tn.Arg0].Op == OpConstI32 && !f.Nodes[tn.Arg1].Op.IsConst() {
							targetBase = tn.Arg1
						}
					}
				}
				cur := headID
				for hops := 0; hops < 5; hops++ {
					cb := &f.Blocks[cur]
					for _, nid := range cb.Nodes {
						ld := &f.Nodes[nid]
						if ld.Dead || ld.Op != OpLoad || (ld.Sub&MemFlagMask) != 0 {
							continue
						}
						if ld.Imm32 != 0 && ld.Arg0 != targetBase {
							continue
						}
						// In Wasm linear memory, effective address is 33-bit (uint64(arg0) + uint64(imm32)),
						// so a dominating non-trapping load of width >= minW proves uint64(arg0) + minW <= memSize.
						if ld.Arg0 != NoVal && int(ld.Arg0) < len(f.Nodes) && !f.Nodes[ld.Arg0].Dead &&
							f.Nodes[ld.Arg0].Typ == MtI32 && irMemAccessWidth(ld.Sub) >= minW {
							return ld.Arg0, true
						}
					}
					if len(cb.Preds) != 1 || cb.Preds[0] == cur {
						break
					}
					cur = cb.Preds[0]
				}
				return 0, false
			}
			isPureOrSafeLoadArm := func(armID, mergeID uint16, oneArm, allowSafeLoad bool) (bool, int, uint16, uint16) {
				if deadBlk[armID] {
					return false, 0, NoVal, NoVal
				}
				arm := &f.Blocks[armID]
				if arm.IsLoopHdr || len(arm.Preds) != 1 || arm.Preds[0] != headID || hasLivePhi(arm) {
					return false, 0, NoVal, NoVal
				}
				if arm.Term != TermJump || arm.Succ0 != mergeID {
					return false, 0, NoVal, NoVal
				}
				cost := 0
				selectChainOnly := true
				hasI64Mul := false
				loadID := uint16(NoVal)
				safeAddr := uint16(NoVal)
				for _, nid := range arm.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					if nd.Op == OpLoad {
						if !allowSafeLoad || loadID != NoVal || (nd.Sub&MemConstBaseFlag) != 0 ||
							nd.Arg0 == NoVal || int(nd.Arg0) >= len(f.Nodes) || f.Nodes[nd.Arg0].Typ != MtI32 {
							return false, 0, NoVal, NoVal
						}
						w := irMemAccessWidth(nd.Sub)
						var sa uint16
						var ok bool
						if nd.Imm32 == 0 {
							sa, ok = findSafeLoadAddr(w, nd.Arg0)
						} else if w > 0 {
							// Non-zero offset on nd.Arg0 is provably non-trapping if a dominating
							// load on the exact same base reaches >= nd.Imm32 + w.
							needEnd := uint64(nd.Imm32) + uint64(w)
							cur := headID
							for hops := 0; hops < 5 && !ok; hops++ {
								cb := &f.Blocks[cur]
								for _, dnid := range cb.Nodes {
									ld := &f.Nodes[dnid]
									if !ld.Dead && ld.Op == OpLoad && (ld.Sub&MemFlagMask) == 0 && ld.Arg0 == nd.Arg0 {
										if uint64(ld.Imm32)+uint64(irMemAccessWidth(ld.Sub)) >= needEnd {
											sa, ok = nd.Arg0, true
											break
										}
									}
								}
								if len(cb.Preds) != 1 || cb.Preds[0] == cur {
									break
								}
								cur = cb.Preds[0]
							}
						}
						if !ok || f.Nodes[sa].Typ != MtI32 {
							return false, 0, NoVal, NoVal
						}
						loadID = nid
						safeAddr = sa
						cost += 2
						if cost > 4 {
							return false, 0, NoVal, NoVal
						}
						continue
					}
					if ((nd.Op == OpGCV6StructGet && nd.Flags&FlagGCArrayAccess == 0) || nd.Op == OpGCV6ArrayLen) && nd.Arg0 != NoVal {
						// A WasmGC struct.get or array.len on a decoded address is
						// guaranteed non-null and statically in-bounds (100% safe to
						// speculate into head) if either:
						//  (a) f.isNonNullAddr(nd.Arg0) holds (e.g. non-null param,
						//      AsNonNull, Alloc, non-null RefCast, RefKind==2) and
						//      its decode is in arm or dominates head without a GC
						//      safepoint, OR
						//  (b) the exact same decoded address was already dereferenced
						//      in head (or a single-pred ancestor without a GC safepoint).
						okGC := false
						if f.isNonNullAddr(nd.Arg0) {
							dec := &f.Nodes[nd.Arg0]
							if dec.Block == armID {
								// Decode is inside arm and will be hoisted alongside nd;
								// verify its ref operand is defined outside arm.
								okGC = dec.Arg0 != NoVal && f.Nodes[dec.Arg0].Block != armID
							} else if dec.Block == headID {
								okGC = true
							}
						}
						if !okGC {
							cur := headID
							for hops := 0; hops < 4 && !okGC; hops++ {
								cb := &f.Blocks[cur]
								gcBarrier := false
								for ri := len(cb.Nodes) - 1; ri >= 0; ri-- {
									dn := &f.Nodes[cb.Nodes[ri]]
									if dn.Dead {
										continue
									}
									if ((dn.Op == OpGCV6StructGet && dn.Flags&FlagGCArrayAccess == 0) || dn.Op == OpGCV6ArrayLen) && dn.Arg0 == nd.Arg0 {
										okGC = true
										break
									}
									if dn.Op == OpGCV6StructAlloc || dn.Op == OpGCV6ArrayAlloc || dn.Op == OpCall || dn.Op == OpCallIndirect {
										gcBarrier = true
										break
									}
								}
								if okGC || gcBarrier || len(cb.Preds) != 1 || cb.Preds[0] == cur {
									break
								}
								cur = cb.Preds[0]
							}
						}
						if !okGC {
							return false, 0, NoVal, NoVal
						}
						selectChainOnly = false
						cost += 2
						maxC := 4
						if head.LoopDepth > 0 && loadID == NoVal {
							maxC = 8
						}
						if cost > maxC {
							return false, 0, NoVal, NoVal
						}
						continue
					}
					if !isPureSpeculable(nd) {
						return false, 0, NoVal, NoVal
					}
					if !nd.Op.IsConst() {
						opCost := 1
						switch nd.Op {
						case OpF32Div, OpF64Div, OpF32Sqrt, OpF64Sqrt:
							opCost = 10
						case OpF32Min, OpF32Max, OpF64Min, OpF64Max:
							opCost = 2
						case OpI64Mul:
							hasI64Mul = true
							if oneArm {
								opCost = 2
							}
						case OpI32Mul, OpF32Mul, OpF64Mul, OpF32Add, OpF32Sub, OpF64Add, OpF64Sub:
							if oneArm {
								opCost = 2
							}
						}
						if nd.Op != OpSelect && !nd.Op.IsCompare() &&
							nd.Op != OpI32And && nd.Op != OpI32Or && nd.Op != OpI32Xor && nd.Op != OpI32Eqz {
							selectChainOnly = false
						}
						cost += opCost
						// Do not speculate a multi-op 64-bit multiply chain (e.g. periodic PRNG/hash step)
						// out of a 1-arm triangle inside a loop: it multiplies execution count and
						// turns a predictable conditional update into a serial loop-carried latency chain.
						if oneArm && head.LoopDepth > 0 && hasI64Mul && cost >= 3 {
							return false, 0, NoVal, NoVal
						}
						maxC := 4
						if head.LoopDepth > 0 && loadID == NoVal {
							maxC = 8
						}
						if selectChainOnly && loadID == NoVal && (!oneArm || head.LoopDepth > 0) {
							maxC = 20
						}
						if cost > maxC {
							return false, 0, NoVal, NoVal
						}
					}
				}
				return true, cost, loadID, safeAddr
			}
			isPureArm := func(armID, mergeID uint16, oneArm bool) (bool, int) {
				ok, c, _, _ := isPureOrSafeLoadArm(armID, mergeID, oneArm, false)
				return ok, c
			}

			var thenID, elseID, mergeID uint16 = NoBlock, NoBlock, NoBlock
			twoArm := false
			condTrueIsThen := true
			specLoadID := uint16(NoVal)
			specSafeAddr := uint16(NoVal)
			specLoadInTrue := true
			var dualLoad0, dualLoad1 uint16 = NoVal, NoVal
			var condStoreID, condStoreOldLoad uint16 = NoVal, NoVal
			condStoreKeepOld := false

			hasPredM := func(m *Block, p uint16) bool {
				for _, x := range m.Preds {
					if x == p {
						return true
					}
				}
				return false
			}
			s0, s1 := head.Succ0, head.Succ1
			b0, b1 := &f.Blocks[s0], &f.Blocks[s1]
			// Case 1: 2-arm diamond (head -> s0 -> M, head -> s1 -> M), including when M has >2 preds!
			if b0.Term == TermJump && b1.Term == TermJump && b0.Succ0 == b1.Succ0 && b0.Succ0 != NoBlock {
				mID := b0.Succ0
				if mID != headID && mID != s0 && mID != s1 && !deadBlk[mID] {
					m := &f.Blocks[mID]
					if !m.IsLoopHdr && len(m.Preds) >= 2 && hasPredM(m, s0) && hasPredM(m, s1) && (len(m.Preds) == 2 || !hasPredM(m, headID)) {
						ok0, c0, ld0, sa0 := isPureOrSafeLoadArm(s0, mID, false, len(f.Nodes)+4 < int(NoVal))
						ok1, c1, ld1, sa1 := isPureOrSafeLoadArm(s1, mID, false, ld0 == NoVal && len(f.Nodes)+4 < int(NoVal))
						maxSum := 5
						if ld0 == NoVal && ld1 == NoVal {
							if c0 > 4 || c1 > 4 {
								maxSum = 22
							} else if head.LoopDepth > 0 {
								maxSum = 12
							}
						}
						if ok0 && ok1 && c0+c1 <= maxSum && !(ld0 != NoVal && ld1 != NoVal) {
							thenID, elseID, mergeID = s0, s1, mID
							twoArm = true
							if ld0 != NoVal {
								specLoadID, specSafeAddr, specLoadInTrue = ld0, sa0, true
							} else if ld1 != NoVal {
								specLoadID, specSafeAddr, specLoadInTrue = ld1, sa1, false
							}
						}
					}
					// Case 1b: 2-arm dual-load diamond (`if c { *p0 } else { *p1 }` -> `*select(p0, p1, c)`).
					// 100% sound with zero speculation: the exact selected address is loaded on both paths.
					if mergeID == NoBlock && len(f.Nodes)+4 < MaxNodes &&
						(!m.IsLoopHdr || (len(m.Preds) > 2 && head.LoopDepth >= m.LoopDepth)) &&
						len(m.Preds) >= 2 && hasPredM(m, s0) && hasPredM(m, s1) && (len(m.Preds) == 2 || !hasPredM(m, headID)) {
						matchDualLoadArm := func(armID uint16) (uint16, int, bool) {
							if deadBlk[armID] {
								return NoVal, 0, false
							}
							arm := &f.Blocks[armID]
							if arm.IsLoopHdr || len(arm.Preds) != 1 || arm.Preds[0] != headID || hasLivePhi(arm) ||
								arm.Term != TermJump || arm.Succ0 != mID {
								return NoVal, 0, false
							}
							ldID := uint16(NoVal)
							cost := 0
							for _, nid := range arm.Nodes {
								nd := &f.Nodes[nid]
								if nd.Dead {
									continue
								}
								if nd.Op == OpLoad {
									if ldID != NoVal || (nd.Sub&MemFlagMask) != 0 ||
										nd.Arg0 == NoVal || int(nd.Arg0) >= len(f.Nodes) || f.Nodes[nd.Arg0].Typ != MtI32 {
										return NoVal, 0, false
									}
									ldID = nid
									continue
								}
								if !isPureSpeculable(nd) {
									return NoVal, 0, false
								}
								if ldID != NoVal && (nd.Arg0 == ldID || nd.Arg1 == ldID || nd.Arg2 == ldID) {
									return NoVal, 0, false
								}
								if !nd.Op.IsConst() {
									cost++
									if cost > 4 {
										return NoVal, 0, false
									}
								}
							}
							return ldID, cost, ldID != NoVal
						}
						if ld0, c0, ok0 := matchDualLoadArm(s0); ok0 {
							if ld1, c1, ok1 := matchDualLoadArm(s1); ok1 && c0+c1 <= 6 {
								n0, n1 := &f.Nodes[ld0], &f.Nodes[ld1]
								if n0.Sub == n1.Sub && n0.Imm32 == n1.Imm32 && n0.Typ == n1.Typ {
									thenID, elseID, mergeID, twoArm = s0, s1, mID, true
									dualLoad0, dualLoad1 = ld0, ld1
								}
							}
						}
					}
				}
			}
			// Case 2: 1-arm triangle (head -> arm -> M, head -> M), including when M has >2 preds!
			if mergeID == NoBlock {
				maxOneArm := 3
				if head.LoopDepth > 0 {
					maxOneArm = 20 // non-select-chain arms are already capped at 6 in isPureOrSafeLoadArm
				}
				if b0.Term == TermJump && b0.Succ0 == s1 && !deadBlk[s1] {
					m := &f.Blocks[s1]
					if !m.IsLoopHdr && len(m.Preds) >= 2 && hasPredM(m, headID) && hasPredM(m, s0) {
						if ok0, c0, ld0, sa0 := isPureOrSafeLoadArm(s0, s1, true, len(f.Nodes)+4 < int(NoVal)); ok0 && ((ld0 == NoVal && c0 <= maxOneArm) || (ld0 != NoVal && c0 <= 4)) {
							thenID, mergeID, condTrueIsThen = s0, s1, true
							specLoadID, specSafeAddr, specLoadInTrue = ld0, sa0, true
						}
					}
				} else if b1.Term == TermJump && b1.Succ0 == s0 && !deadBlk[s0] {
					m := &f.Blocks[s0]
					if !m.IsLoopHdr && len(m.Preds) >= 2 && hasPredM(m, headID) && hasPredM(m, s1) {
						if ok1, c1, ld1, sa1 := isPureOrSafeLoadArm(s1, s0, true, len(f.Nodes)+4 < int(NoVal)); ok1 && ((ld1 == NoVal && c1 <= maxOneArm) || (ld1 != NoVal && c1 <= 4)) {
							thenID, mergeID, condTrueIsThen = s1, s0, false
							specLoadID, specSafeAddr, specLoadInTrue = ld1, sa1, false
						}
					}
				}
			}
			// Case 2b: Conditional store after unconditional load/store of the exact
			// same address & width in head (`old = *p; if (c) *p = v` -> `*p = select(v, old, c)`).
			if mergeID == NoBlock && allowCondStore && len(f.Nodes)+2 < MaxNodes {
				matchCondStoreArm := func(armID, mID uint16) (uint16, uint16, bool, bool) {
					if deadBlk[armID] {
						return NoVal, NoVal, false, false
					}
					arm := &f.Blocks[armID]
					if arm.IsLoopHdr || len(arm.Preds) != 1 || arm.Preds[0] != headID || hasLivePhi(arm) ||
						arm.Term != TermJump || arm.Succ0 != mID {
						return NoVal, NoVal, false, false
					}
					stID := uint16(NoVal)
					pureCost := 0
					for _, nid := range arm.Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead || nd.Op.IsConst() || nd.Op == OpNop {
							continue
						}
						if nd.Op == OpStore {
							if stID != NoVal || nd.Arg1 == NoVal || (nd.Sub&MemFlagMask) != 0 {
								return NoVal, NoVal, false, false
							}
							switch nd.Sub {
							case MemI32, MemI64, MemF32, MemF64:
							default:
								return NoVal, NoVal, false, false
							}
							stID = nid
							continue
						}
						if !isPureSpeculable(nd) {
							return NoVal, NoVal, false, false
						}
						pureCost++
						if pureCost > 4 {
							return NoVal, NoVal, false, false
						}
					}
					if stID == NoVal {
						return NoVal, NoVal, false, false
					}
					var sameAddrExpr func(a, b uint16, depth int) bool
					sameAddrExpr = func(a, b uint16, depth int) bool {
						if a == b {
							return true
						}
						if depth <= 0 || a == NoVal || b == NoVal || int(a) >= len(f.Nodes) || int(b) >= len(f.Nodes) {
							return false
						}
						na, nb := &f.Nodes[a], &f.Nodes[b]
						if na.Dead || nb.Dead || na.Op != nb.Op {
							return false
						}
						switch na.Op {
						case OpConstI32:
							return uint32(na.Imm64) == uint32(nb.Imm64)
						case OpConstI64:
							return na.Imm64 == nb.Imm64
						case OpCopy:
							return sameAddrExpr(na.Arg0, nb.Arg0, depth-1)
						case OpI32Add, OpI32Mul, OpI32And, OpI32Or, OpI32Xor:
							return (sameAddrExpr(na.Arg0, nb.Arg0, depth-1) && sameAddrExpr(na.Arg1, nb.Arg1, depth-1)) ||
								(sameAddrExpr(na.Arg0, nb.Arg1, depth-1) && sameAddrExpr(na.Arg1, nb.Arg0, depth-1))
						case OpI32Sub, OpI32Shl, OpI32ShrU, OpI32ShrS:
							return sameAddrExpr(na.Arg0, nb.Arg0, depth-1) && sameAddrExpr(na.Arg1, nb.Arg1, depth-1)
						}
						return false
					}
					st := &f.Nodes[stID]
					// Skip if-converting conditional stores to indirect/scattered addresses
					// (e.g. DP/graph updates `if (cand < dp[next[i]]) dp[next[i]] = cand`)
					// where the address depends on an in-loop load: those loops cannot be
					// vectorized and unconditional stores trigger store-to-load forwarding
					// stalls whenever indices repeat.
					if head.LoopDepth > 0 {
						var addrUsesLoad func(v uint16, depth int) bool
						addrUsesLoad = func(v uint16, depth int) bool {
							if depth <= 0 || v == NoVal || int(v) >= len(f.Nodes) {
								return false
							}
							an := &f.Nodes[v]
							if an.Dead || an.Op.IsConst() || f.Blocks[an.Block].LoopDepth < head.LoopDepth {
								return false
							}
							if an.Op == OpLoad {
								return true
							}
							if an.Op == OpPhi {
								return false
							}
							return addrUsesLoad(an.Arg0, depth-1) || addrUsesLoad(an.Arg1, depth-1)
						}
						if addrUsesLoad(st.Arg0, 5) {
							return NoVal, NoVal, false, false
						}
					}
					wantTyp := f.Nodes[st.Arg1].Typ
					stSz := uint32(MemSizeBytes(st.Sub &^ MemFlagMask))
					unwrapAddr := func(v uint16) (uint16, uint32) {
						if v == NoVal || int(v) >= len(f.Nodes) {
							return v, 0
						}
						an := &f.Nodes[v]
						if an.Dead {
							return v, 0
						}
						if an.Op == OpI32Add && an.Arg0 != NoVal && an.Arg1 != NoVal {
							if f.Nodes[an.Arg1].Op == OpConstI32 {
								return an.Arg0, uint32(f.Nodes[an.Arg1].Imm64)
							}
							if f.Nodes[an.Arg0].Op == OpConstI32 {
								return an.Arg1, uint32(f.Nodes[an.Arg0].Imm64)
							}
						} else if an.Op == OpI32Sub && an.Arg0 != NoVal && an.Arg1 != NoVal && f.Nodes[an.Arg1].Op == OpConstI32 {
							return an.Arg0, -uint32(f.Nodes[an.Arg1].Imm64)
						}
						return v, 0
					}
					stBase, stAdd := unwrapAddr(st.Arg0)
					stCanonOff := stAdd + st.Imm32
					isDisjointFromSt := func(hnd *Node) bool {
						if (hnd.Sub & MemFlagMask) != 0 {
							return false
						}
						hSz := uint32(MemSizeBytes(hnd.Sub &^ MemFlagMask))
						hBase, hAdd := unwrapAddr(hnd.Arg0)
						if hBase == stBase {
							hCanonOff := hAdd + hnd.Imm32
							return (stCanonOff-hCanonOff) >= hSz && (hCanonOff-stCanonOff) >= stSz
						}
						return false
					}
					seenLaterMemOp := false
					for hi := len(head.Nodes) - 1; hi >= 0; hi-- {
						hnid := head.Nodes[hi]
						hnd := &f.Nodes[hnid]
						if hnd.Dead || hnd.Op.IsConst() || hnd.Op == OpNop {
							continue
						}
						if hnd.Op == OpLoad {
							if hnd.Imm32 == st.Imm32 && hnd.Sub == st.Sub && hnd.Typ == wantTyp && sameAddrExpr(hnd.Arg0, st.Arg0, 3) {
								st.Arg0 = hnd.Arg0
								return stID, hnid, false, true
							}
							seenLaterMemOp = true
							continue
						}
						if hnd.Op == OpStore {
							if hnd.Imm32 == st.Imm32 && hnd.Sub == st.Sub &&
								hnd.Arg1 != NoVal && f.Nodes[hnd.Arg1].Typ == wantTyp && sameAddrExpr(hnd.Arg0, st.Arg0, 3) {
								st.Arg0 = hnd.Arg0
								return stID, hnid, seenLaterMemOp, true
							}
							if isDisjointFromSt(hnd) {
								seenLaterMemOp = true
								continue
							}
							break
						}
						if !hnd.Op.IsPure() {
							break
						}
					}
					return NoVal, NoVal, false, false
				}
				isEmptyArm := func(armID, mID uint16) bool {
					if deadBlk[armID] {
						return false
					}
					arm := &f.Blocks[armID]
					if arm.IsLoopHdr || len(arm.Preds) != 1 || arm.Preds[0] != headID || hasLivePhi(arm) ||
						arm.Term != TermJump || arm.Succ0 != mID {
						return false
					}
					for _, nid := range arm.Nodes {
						nd := &f.Nodes[nid]
						if !nd.Dead && !nd.Op.IsConst() && nd.Op != OpNop {
							return false
						}
					}
					return true
				}
				hasPred := func(m *Block, p uint16) bool {
					for _, x := range m.Preds {
						if x == p {
							return true
						}
					}
					return false
				}
				if b0.Term == TermJump && b1.Term == TermJump && b0.Succ0 == b1.Succ0 && b0.Succ0 != NoBlock {
					mID := b0.Succ0
					if mID != headID && mID != s0 && mID != s1 && !deadBlk[mID] {
						m := &f.Blocks[mID]
						if !m.IsLoopHdr && len(m.Preds) == 2 && hasPred(m, s0) && hasPred(m, s1) && !hasLivePhi(m) {
							if stID, oldID, keepOld, okS := matchCondStoreArm(s0, mID); okS && isEmptyArm(s1, mID) {
								thenID, elseID, mergeID, twoArm, condTrueIsThen = s0, s1, mID, true, true
								condStoreID, condStoreOldLoad, condStoreKeepOld = stID, oldID, keepOld
							} else if stID, oldID, keepOld, okS := matchCondStoreArm(s1, mID); okS && isEmptyArm(s0, mID) {
								thenID, elseID, mergeID, twoArm, condTrueIsThen = s1, s0, mID, true, false
								condStoreID, condStoreOldLoad, condStoreKeepOld = stID, oldID, keepOld
							} else {
								matchSingleStoreArm := func(armID uint16) (uint16, bool) {
									if deadBlk[armID] {
										return NoVal, false
									}
									arm := &f.Blocks[armID]
									if arm.IsLoopHdr || len(arm.Preds) != 1 || arm.Preds[0] != headID || hasLivePhi(arm) ||
										arm.Term != TermJump || arm.Succ0 != mID {
										return NoVal, false
									}
									stID := uint16(NoVal)
									pureCost := 0
									for _, nid := range arm.Nodes {
										nd := &f.Nodes[nid]
										if nd.Dead || nd.Op.IsConst() || nd.Op == OpNop {
											continue
										}
										if nd.Op == OpStore {
											if stID != NoVal || nd.Arg1 == NoVal || (nd.Sub&MemFlagMask) != 0 {
												return NoVal, false
											}
											switch nd.Sub {
											case MemI32, MemI64, MemF32, MemF64:
											default:
												return NoVal, false
											}
											stID = nid
											continue
										}
										if !isPureSpeculable(nd) {
											return NoVal, false
										}
										pureCost++
										if pureCost > 4 {
											return NoVal, false
										}
									}
									return stID, stID != NoVal
								}
								if st0, ok0 := matchSingleStoreArm(s0); ok0 {
									if st1, ok1 := matchSingleStoreArm(s1); ok1 {
										n0, n1 := &f.Nodes[st0], &f.Nodes[st1]
										var sameAddr func(a, b uint16, depth int) bool
										sameAddr = func(a, b uint16, depth int) bool {
											if a == b {
												return true
											}
											if depth <= 0 || a == NoVal || b == NoVal || int(a) >= len(f.Nodes) || int(b) >= len(f.Nodes) {
												return false
											}
											na, nb := &f.Nodes[a], &f.Nodes[b]
											if na.Dead || nb.Dead || na.Op != nb.Op {
												return false
											}
											switch na.Op {
											case OpConstI32:
												return uint32(na.Imm64) == uint32(nb.Imm64)
											case OpConstI64:
												return na.Imm64 == nb.Imm64
											case OpCopy:
												return sameAddr(na.Arg0, nb.Arg0, depth-1)
											case OpI32Add, OpI32Mul, OpI32And, OpI32Or, OpI32Xor:
												return (sameAddr(na.Arg0, nb.Arg0, depth-1) && sameAddr(na.Arg1, nb.Arg1, depth-1)) ||
													(sameAddr(na.Arg0, nb.Arg1, depth-1) && sameAddr(na.Arg1, nb.Arg0, depth-1))
											case OpI32Sub, OpI32Shl, OpI32ShrU, OpI32ShrS:
												return sameAddr(na.Arg0, nb.Arg0, depth-1) && sameAddr(na.Arg1, nb.Arg1, depth-1)
											}
											return false
										}
										if n0.Sub == n1.Sub && n0.Imm32 == n1.Imm32 &&
											f.Nodes[n0.Arg1].Typ == f.Nodes[n1.Arg1].Typ &&
											sameAddr(n0.Arg0, n1.Arg0, 4) {
											thenID, elseID, mergeID, twoArm, condTrueIsThen = s0, s1, mID, true, true
											condStoreID, condStoreOldLoad = st0, st1
										}
									}
								}
							}
						}
					}
				}
				if mergeID == NoBlock {
					if b0.Term == TermJump && b0.Succ0 == s1 && !deadBlk[s1] {
						m := &f.Blocks[s1]
						if !m.IsLoopHdr && len(m.Preds) == 2 && hasPred(m, headID) && hasPred(m, s0) && !hasLivePhi(m) {
							if stID, oldID, keepOld, okS := matchCondStoreArm(s0, s1); okS {
								thenID, mergeID, condTrueIsThen = s0, s1, true
								condStoreID, condStoreOldLoad, condStoreKeepOld = stID, oldID, keepOld
							}
						}
					} else if b1.Term == TermJump && b1.Succ0 == s0 && !deadBlk[s0] {
						m := &f.Blocks[s0]
						if !m.IsLoopHdr && len(m.Preds) == 2 && hasPred(m, headID) && hasPred(m, s1) && !hasLivePhi(m) {
							if stID, oldID, keepOld, okS := matchCondStoreArm(s1, s0); okS {
								thenID, mergeID, condTrueIsThen = s1, s0, false
								condStoreID, condStoreOldLoad, condStoreKeepOld = stID, oldID, keepOld
							}
						}
					}
				}
			}
			// Case 3: Semi-diamond (head -> jumpArm -> M, head -> branchArm -> (Exit | M)).
			if mergeID == NoBlock && len(f.Nodes)+4 < int(NoVal) &&
				f.tryIfConvertSemiDiamond(headID, s0, s1, deadBlk, hasLivePhi, isPureSpeculable, isPureArm) {
				changed = true
				anyChanged = true
				continue
			}
			if mergeID == NoBlock {
				continue
			}
			mBlk := &f.Blocks[mergeID]
			multiPred := len(mBlk.Preds) > 2
			livePhis := 0
			okPhis := true
			for _, pnid := range mBlk.Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				livePhis++
				if livePhis > 4 {
					okPhis = false
					break
				}
				p := &f.Phis[f.Nodes[pnid].Arg0]
				if int(p.InCount) != len(mBlk.Preds) {
					okPhis = false
					break
				}
			}
			if !okPhis || (multiPred && len(f.Nodes)+livePhis+4 >= MaxNodes) {
				continue
			}

			if !multiPred {
				succHasHead := func(s uint16) bool {
					if s == NoBlock {
						return false
					}
					for _, p := range f.Blocks[s].Preds {
						if p == headID {
							return true
						}
					}
					return false
				}
				badSucc := false
				switch mBlk.Term {
				case TermJump:
					badSucc = succHasHead(mBlk.Succ0)
				case TermBranch:
					badSucc = succHasHead(mBlk.Succ0) || succHasHead(mBlk.Succ1)
				case TermBrTable:
					if succHasHead(mBlk.Succ0) {
						badSucc = true
					}
					for k := uint32(0); k < mBlk.TableCount && !badSucc; k++ {
						if succHasHead(f.TableTargets[mBlk.TableStart+k]) {
							badSucc = true
						}
					}
				}
				if badSucc {
					continue
				}
			}

			// 1. Move pure (or safe-address speculated load) arm nodes into headBlk.
			condID := head.TermCond
			moveArmNodes := func(armID uint16) {
				for _, nid := range f.Blocks[armID].Nodes {
					if f.Nodes[nid].Dead {
						continue
					}
					if nid == dualLoad0 || nid == dualLoad1 {
						continue
					}
					if nid == specLoadID && f.Nodes[nid].Arg0 != specSafeAddr {
						origAddr := f.Nodes[nid].Arg0
						arg0, arg1 := origAddr, specSafeAddr
						if !specLoadInTrue {
							arg0, arg1 = specSafeAddr, origAddr
						}
						selAddr := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpSelect, Typ: MtI32,
								Arg0: arg0, Arg1: arg1, Arg2: condID, Block: headID,
							})
						head.Nodes = SlabAppendOne(f.Slab,

							head.Nodes, selAddr)
						f.Nodes[nid].Arg0 = selAddr
					}
					f.Nodes[nid].Block = headID
					head.Nodes = SlabAppendOne(f.Slab,

						head.Nodes, nid)
				}
				f.Blocks[armID].Nodes = f.Blocks[armID].Nodes[:0]
			}
			moveArmNodes(thenID)
			if twoArm {
				moveArmNodes(elseID)
			}
			if dualLoad0 != NoVal && dualLoad1 != NoVal {
				selAddr := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: OpSelect, Typ: MtI32,
						Arg0: f.Nodes[dualLoad0].Arg0, Arg1: f.Nodes[dualLoad1].Arg0, Arg2: condID,
						Block: headID, PhysReg: RegNone, HomeSlot: NoSlot,
					})
				head.Nodes = SlabAppendOne(f.Slab,

					head.Nodes, selAddr)
				f.Nodes[dualLoad0].Arg0 = selAddr
				f.Nodes[dualLoad0].Block = headID
				head.Nodes = SlabAppendOne(f.Slab,

					head.Nodes, dualLoad0)
				f.Nodes[dualLoad1].Dead = true
				for _, pnid := range mBlk.Phis {
					if f.Nodes[pnid].Dead {
						continue
					}
					p := &f.Phis[f.Nodes[pnid].Arg0]
					for k := uint16(0); k < p.InCount; k++ {
						inp := &f.PhiInputs[p.InStart+uint32(k)]
						if inp.Val == dualLoad1 {
							inp.Val = dualLoad0
						}
					}
				}
			}
			if condStoreID != NoVal {
				st := &f.Nodes[condStoreID]
				oldVal := condStoreOldLoad
				if f.Nodes[condStoreOldLoad].Op == OpStore {
					oldVal = f.Nodes[condStoreOldLoad].Arg1
					if !condStoreKeepOld {
						f.Nodes[condStoreOldLoad].Dead = true
					}
				}
				newVal := st.Arg1
				a0, a1 := newVal, oldVal
				if !condTrueIsThen {
					a0, a1 = oldVal, newVal
				}
				selID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: OpSelect, Typ: f.Nodes[newVal].Typ,
						Arg0: a0, Arg1: a1, Arg2: condID, Block: headID,
						PhysReg: RegNone, HomeSlot: NoSlot,
					})
				f.Nodes[condStoreID].Arg1 = selID
				// Remove condStoreID from its earlier position and append selID + condStoreID
				// at the end of head.Nodes so both arms' pure value computations dominate selID.
				for hi := len(head.Nodes) - 1; hi >= 0; hi-- {
					if head.Nodes[hi] == condStoreID {
						copy(head.Nodes[hi:], head.Nodes[hi+1:])
						head.Nodes = head.Nodes[:len(head.Nodes)-1]
						break
					}
				}
				head.Nodes = SlabAppend(f.Slab,

					head.Nodes, selID, condStoreID)
			}

			// 2. Rewrite each live Phi in mergeBlk in-place into OpSelect (or collapse 2 inputs for multiPred).
			truePred, falsePred := thenID, elseID
			if !twoArm {
				if condTrueIsThen {
					truePred, falsePred = thenID, headID
				} else {
					truePred, falsePred = headID, thenID
				}
			}
			if multiPred {
				for _, pnid := range mBlk.Phis {
					pnd := &f.Nodes[pnid]
					if pnd.Dead {
						continue
					}
					p := &f.Phis[pnd.Arg0]
					var vTrue, vFalse uint16 = NoVal, NoVal
					for k := uint16(0); k < p.InCount; k++ {
						inp := f.PhiInputs[p.InStart+uint32(k)]
						if inp.Pred == truePred {
							vTrue = inp.Val
						} else if inp.Pred == falsePred {
							vFalse = inp.Val
						}
					}
					selID := vTrue
					if vTrue != vFalse {
						selID = uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op:       OpSelect,
								Typ:      pnd.Typ,
								Arg0:     vTrue,
								Arg1:     vFalse,
								Arg2:     condID,
								Block:    headID,
								PhysReg:  RegNone,
								HomeSlot: NoSlot,
							})
						head.Nodes = SlabAppendOne(f.Slab,

							head.Nodes, selID)
					}
					w := uint16(0)
					for k := uint16(0); k < p.InCount; k++ {
						inp := f.PhiInputs[p.InStart+uint32(k)]
						if inp.Pred == truePred || inp.Pred == falsePred {
							continue
						}
						f.PhiInputs[p.InStart+uint32(w)] = inp
						w++
					}
					f.PhiInputs[p.InStart+uint32(w)] = PhiInput{Pred: headID, Val: selID}
					p.InCount = w + 1
				}
				newPreds := mBlk.Preds[:0]
				for _, p := range mBlk.Preds {
					if p != truePred && p != falsePred {
						newPreds = append(newPreds, p)
					}
				}
				mBlk.Preds = SlabAppendOne(f.Slab, newPreds, headID)
				if mBlk.IsLoopHdr && (mBlk.LoopEndBlk == thenID || mBlk.LoopEndBlk == elseID) {
					mBlk.LoopEndBlk = headID
				}
				head.Term = TermJump
				head.TermCond = NoVal
				head.Succ0 = mergeID
				head.Succ1 = NoBlock
				deadBlk[thenID] = true
				f.Blocks[thenID].Preds = f.Blocks[thenID].Preds[:0]
				f.Blocks[thenID].Term = TermNone
				if twoArm {
					deadBlk[elseID] = true
					f.Blocks[elseID].Preds = f.Blocks[elseID].Preds[:0]
					f.Blocks[elseID].Term = TermNone
				}
				changed = true
				anyChanged = true
				continue
			}
			for _, pnid := range mBlk.Phis {
				pnd := &f.Nodes[pnid]
				if pnd.Dead {
					continue
				}
				p := &f.Phis[pnd.Arg0]
				var vTrue, vFalse uint16 = NoVal, NoVal
				for k := uint16(0); k < p.InCount; k++ {
					inp := f.PhiInputs[p.InStart+uint32(k)]
					if inp.Pred == truePred {
						vTrue = inp.Val
					} else if inp.Pred == falsePred {
						vFalse = inp.Val
					}
				}
				p.InCount = 0
				if vTrue == vFalse {
					pnd.Op = OpCopy
					pnd.Arg0 = vTrue
					pnd.Arg1 = NoVal
					pnd.Arg2 = NoVal
				} else {
					// On the false arm of condID, condID is guaranteed 0; normalize
					// select(vTrue, condID, condID) -> select(vTrue, 0, condID) so
					// terminator branch fusion can lower it to CMP + CCMP.
					if vFalse == condID && pnd.Typ == MtI32 && len(f.Nodes)+1 < int(NoVal) {
						zID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: 0, Remat: true,
								Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Block: headID,
							})
						vFalse = zID
						pnd = &f.Nodes[pnid]
					}
					pnd.Op = OpSelect
					pnd.Arg0 = vTrue
					pnd.Arg1 = vFalse
					pnd.Arg2 = condID
				}
				pnd.Block = headID
				head.Nodes = SlabAppendOne(f.Slab,

					head.Nodes, pnid)
			}
			mBlk.Phis = mBlk.Phis[:0]

			// 3. Append mergeBlk's body and adopt its terminator.
			for _, nid := range mBlk.Nodes {
				if !f.Nodes[nid].Dead {
					f.Nodes[nid].Block = headID
					head.Nodes = SlabAppendOne(f.Slab,

						head.Nodes, nid)
				}
			}
			mBlk.Nodes = mBlk.Nodes[:0]
			head.Term = mBlk.Term
			head.TermTrapCode = mBlk.TermTrapCode
			head.TermCond = mBlk.TermCond
			head.Succ0 = mBlk.Succ0
			head.Succ1 = mBlk.Succ1
			head.TableStart = mBlk.TableStart
			head.TableCount = mBlk.TableCount

			// 4. Retarget successor pred & Phi references from mergeID -> headID.
			retargetSucc := func(s uint16) {
				if s == NoBlock {
					return
				}
				sb := &f.Blocks[s]
				for i, p := range sb.Preds {
					if p == mergeID {
						sb.Preds[i] = headID
					}
				}
				for _, pnid := range sb.Phis {
					if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
						continue
					}
					p := &f.Phis[f.Nodes[pnid].Arg0]
					for k := uint16(0); k < p.InCount; k++ {
						if f.PhiInputs[p.InStart+uint32(k)].Pred == mergeID {
							f.PhiInputs[p.InStart+uint32(k)].Pred = headID
						}
					}
				}
			}
			switch head.Term {
			case TermJump:
				retargetSucc(head.Succ0)
			case TermBranch:
				retargetSucc(head.Succ0)
				if head.Succ1 != head.Succ0 {
					retargetSucc(head.Succ1)
				}
			case TermBrTable:
				retargetSucc(head.Succ0)
				for k := uint32(0); k < head.TableCount; k++ {
					retargetSucc(f.TableTargets[head.TableStart+k])
				}
			}
			for bi := range f.Blocks {
				le := f.Blocks[bi].LoopEndBlk
				if le == mergeID || le == thenID || (twoArm && le == elseID) {
					f.Blocks[bi].LoopEndBlk = headID
				}
			}

			deadBlk[thenID] = true
			if twoArm {
				deadBlk[elseID] = true
			}
			deadBlk[mergeID] = true
			changed = true
		}
		if !changed {
			break
		}
		anyChanged = true
		f.ComputeRPO()
	}
	return anyChanged
}

// sinkBitmaskSelectChains guards chains of >= 3 expensive bitmask-controlled
// pure OpSelect updates (`h = select(f_i(h), h, mask & bit_i)`) behind a single
// `if (mask & unionMask) != 0` branch so the common zero-mask fast path skips
// the entire speculative multiply/hash chain.
//
//go:noinline
func (zr *zColdFunc) sinkBitmaskSelectChains() bool {
	f := zr.Func
	if len(f.Blocks)+2 >= MaxBlocks || len(f.Nodes)+8 >= MaxNodes {
		return false
	}
	hasCandidate := false
	for _, bid := range f.RPO {
		nSel := 0
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && nd.Op == OpSelect && nd.Typ == MtI32 {
				nSel++
				if nSel >= 3 {
					hasCandidate = true
					break
				}
			}
		}
		if hasCandidate {
			break
		}
	}
	if !hasCandidate {
		return false
	}

	nNodes := len(f.Nodes)
	tmpMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(tmpMark)
	useCount := SlabMake[uint16](f.TmpSlab, nNodes)
	addUse := func(v uint16) {
		if v != NoVal && int(v) < nNodes {
			useCount[v]++
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, pnid := range b.Phis {
			pnd := &f.Nodes[pnid]
			if pnd.Dead {
				continue
			}
			p := &f.Phis[pnd.Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				addUse(f.PhiInputs[p.InStart+uint32(k)].Val)
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			f.forEachNodeUse(nd, addUse)
		}
		switch b.Term {
		case TermBranch, TermBrTable, TermReturn:
			addUse(b.TermCond)
		}
	}

	matchBitMask := func(condID uint16) (maskVal uint16, bit uint32, ok bool) {
		if condID == NoVal || int(condID) >= nNodes {
			return 0, 0, false
		}
		cn := &f.Nodes[condID]
		if cn.Op == OpI32Ne {
			if cn.Arg1 != NoVal && f.Nodes[cn.Arg1].Op == OpConstI32 && f.Nodes[cn.Arg1].Imm64 == 0 {
				condID = cn.Arg0
			} else if cn.Arg0 != NoVal && f.Nodes[cn.Arg0].Op == OpConstI32 && f.Nodes[cn.Arg0].Imm64 == 0 {
				condID = cn.Arg1
			} else {
				return 0, 0, false
			}
			if condID == NoVal || int(condID) >= nNodes {
				return 0, 0, false
			}
			cn = &f.Nodes[condID]
		}
		if cn.Op != OpI32And {
			return 0, 0, false
		}
		if cn.Arg1 != NoVal && f.Nodes[cn.Arg1].Op == OpConstI32 && cn.Arg0 != NoVal && !f.Nodes[cn.Arg0].Op.IsConst() {
			b := uint32(f.Nodes[cn.Arg1].Imm64)
			return cn.Arg0, b, b != 0
		}
		if cn.Arg0 != NoVal && f.Nodes[cn.Arg0].Op == OpConstI32 && cn.Arg1 != NoVal && !f.Nodes[cn.Arg1].Op.IsConst() {
			b := uint32(f.Nodes[cn.Arg0].Imm64)
			return cn.Arg1, b, b != 0
		}
		return 0, 0, false
	}

	isPureChainOp := func(op Op) bool {
		if !op.IsPure() || op.IsConst() {
			return false
		}
		switch op {
		case OpParam, OpPhi, OpNop, OpHostBase, OpHostConstBase, OpCopy:
			return false
		}
		return true
	}

	changed := false
	origRPO := SlabMakeNoZero[uint16](f.TmpSlab, len(f.RPO))
	copy(origRPO, f.RPO)
	for _, bid := range origRPO {
		if len(f.Blocks)+2 >= MaxBlocks || len(f.Nodes)+8 >= MaxNodes {
			break
		}
		b := &f.Blocks[bid]
		type selLink struct {
			nid     uint16
			nodeIdx int
			maskVal uint16
			bit     uint32
			cost    int
		}
		// Compute local speculative cost of a single select's true-arm pure tree.
		armPureCost := func(trueID, falseID uint16) int {
			if trueID == falseID || trueID == NoVal || int(trueID) >= nNodes {
				return 0
			}
			seen := make(map[uint16]struct{}, 8)
			cost := 0
			var walk func(v uint16, depth int)
			walk = func(v uint16, depth int) {
				if depth > 12 || v == falseID || v == NoVal || int(v) >= nNodes {
					return
				}
				if _, ok := seen[v]; ok {
					return
				}
				nd := &f.Nodes[v]
				if nd.Dead || nd.Block != bid || !isPureChainOp(nd.Op) || nd.Op == OpSelect {
					return
				}
				seen[v] = struct{}{}
				if nd.Op == OpI32Mul || nd.Op == OpI64Mul {
					cost += 4
				} else {
					cost += 1
				}
				walk(nd.Arg0, depth+1)
				if nd.Arg1 != NoVal && nd.Op != OpI32Eqz && nd.Op != OpI64Eqz {
					walk(nd.Arg1, depth+1)
				}
			}
			walk(trueID, 0)
			return cost
		}

		// Find longest qualifying chain of >= 3 expensive selects on the same maskVal.
		var bestChain []selLink
		var bestUnion uint32
		var bestCost int
		var curChain []selLink
		var curMask uint16 = NoVal
		var curUnion uint32
		curCost := 0
		flushChain := func() {
			if len(curChain) >= 3 && curCost >= 20 && bits.OnesCount32(curUnion) >= 4 && curCost > bestCost {
				bestChain = append(bestChain[:0], curChain...)
				bestUnion = curUnion
				bestCost = curCost
			}
			curChain = curChain[:0]
			curMask = NoVal
			curUnion = 0
			curCost = 0
		}
		for ni, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op != OpSelect || nd.Typ != MtI32 {
				continue
			}
			mv, bit, ok := matchBitMask(nd.Arg2)
			if !ok {
				flushChain()
				continue
			}
			c := armPureCost(nd.Arg0, nd.Arg1)
			if c < 6 {
				flushChain()
				continue
			}
			if len(curChain) > 0 && mv == curMask && nd.Arg1 == curChain[len(curChain)-1].nid {
				curChain = append(curChain, selLink{nid: nid, nodeIdx: ni, maskVal: mv, bit: bit, cost: c})
				curUnion |= bit
				curCost += c
			} else {
				flushChain()
				curChain = append(curChain, selLink{nid: nid, nodeIdx: ni, maskVal: mv, bit: bit, cost: c})
				curMask = mv
				curUnion = bit
				curCost = c
			}
		}
		flushChain()
		if len(bestChain) < 3 {
			continue
		}

		initVal := f.Nodes[bestChain[0].nid].Arg1
		lastSel := bestChain[len(bestChain)-1].nid
		lastIdx := bestChain[len(bestChain)-1].nodeIdx
		maskVal := bestChain[0].maskVal
		if maskVal == initVal {
			continue
		}

		// Collect the exact closed pure slice inside bid belonging strictly to bestChain.
		inSlice := make(map[uint16]bool, len(bestChain)*6)
		var collect func(v uint16) bool
		collect = func(v uint16) bool {
			if v == NoVal || int(v) >= nNodes || v == initVal || v == maskVal {
				return true
			}
			if inSlice[v] {
				return true
			}
			nd := &f.Nodes[v]
			if nd.Dead || nd.Block != bid || nd.Op.IsConst() {
				return true
			}
			if !isPureChainOp(nd.Op) || (nd.Op != OpSelect && useCount[v] != 1) {
				return true
			}
			inSlice[v] = true
			if !collect(nd.Arg0) {
				return false
			}
			if nd.Op == OpSelect {
				if !collect(nd.Arg1) || !collect(nd.Arg2) {
					return false
				}
			} else if nd.Arg1 != NoVal && nd.Op != OpI32Eqz && nd.Op != OpI64Eqz {
				if !collect(nd.Arg1) {
					return false
				}
			}
			return true
		}
		sliceOK := true
		for _, lk := range bestChain {
			inSlice[lk.nid] = true
		}
		for _, lk := range bestChain {
			nd := &f.Nodes[lk.nid]
			if !collect(nd.Arg0) || !collect(nd.Arg2) {
				sliceOK = false
				break
			}
		}
		if !sliceOK || inSlice[initVal] || inSlice[maskVal] {
			continue
		}

		// Verify every node in inSlice (except lastSel) has ZERO uses outside inSlice.
		sliceUses := make(map[uint16]uint16, len(inSlice))
		for v := range inSlice {
			nd := &f.Nodes[v]
			if inSlice[nd.Arg0] {
				sliceUses[nd.Arg0]++
			}
			if nd.Op == OpSelect {
				if inSlice[nd.Arg1] {
					sliceUses[nd.Arg1]++
				}
				if inSlice[nd.Arg2] {
					sliceUses[nd.Arg2]++
				}
			} else if nd.Arg1 != NoVal && nd.Op != OpI32Eqz && nd.Op != OpI64Eqz {
				if inSlice[nd.Arg1] {
					sliceUses[nd.Arg1]++
				}
			}
		}
		for v := range inSlice {
			if v == lastSel {
				continue
			}
			if sliceUses[v] != useCount[v] {
				sliceOK = false
				break
			}
		}
		if !sliceOK {
			continue
		}

		// Split bid into: bid (prefix + if (mask & bestUnion)) -> chainBlk (slice) -> mergeBlk (phi + suffix).
		chainID := uint16(len(f.Blocks))
		mergeID := chainID + 1
		origTerm := b.Term
		origTermOvf := b.TermOvf
		origTermCond := b.TermCond
		origSucc0 := b.Succ0
		origSucc1 := b.Succ1
		origTableStart := b.TableStart
		origTableCount := b.TableCount
		origLoopDepth := b.LoopDepth

		headNodes := SlabCap[uint16](f.Slab, len(b.Nodes)+2)
		chainNodes := SlabCap[uint16](f.Slab, len(b.Nodes))
		mergeNodes := SlabCap[uint16](f.Slab, len(b.Nodes))
		for ni, nid := range b.Nodes {
			if ni <= lastIdx {
				if inSlice[nid] {
					chainNodes = SlabAppendOne(f.Slab, chainNodes, nid)
				} else {
					headNodes = SlabAppendOne(f.Slab, headNodes, nid)
				}
			} else {
				mergeNodes = SlabAppendOne(f.Slab, mergeNodes, nid)
			}
		}

		cMaskID := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{Op: OpConstI32, Typ: MtI32, Block: bid, Imm64: uint64(bestUnion), PhysReg: RegNone, HomeSlot: -1, Remat: true})
		tstID := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{Op: OpI32And, Typ: MtI32, Block: bid, Arg0: maskVal, Arg1: cMaskID, PhysReg: RegNone, HomeSlot: -1})
		headNodes = SlabAppendOne(f.Slab, headNodes, cMaskID)
		headNodes = SlabAppendOne(f.Slab, headNodes, tstID)

		phiInStart := uint32(len(f.PhiInputs))
		f.PhiInputs = SlabAppend(f.Slab,

			f.PhiInputs,
			PhiInput{Pred: bid, Val: initVal},
			PhiInput{Pred: chainID, Val: lastSel},
		)
		phiIdx := uint16(len(f.Phis))
		resPhiID := uint16(len(f.Nodes))
		f.Phis = SlabAppendOne(f.Slab,

			f.Phis, PhiDesc{
				ValID:   resPhiID,
				Local:   0xFFFF,
				Typ:     MtI32,
				Block:   mergeID,
				InStart: phiInStart,
				InCount: 2,
				InCap:   2,
			})
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{Op: OpPhi, Typ: MtI32, Block: mergeID, Arg0: phiIdx, PhysReg: RegNone, HomeSlot: -1})

		f.AppendBlock(Block{
			ID:            chainID,
			Nodes:         chainNodes,
			Preds:         SlabU16_1(f.Slab, bid),
			Term:          TermJump,
			TermCond:      NoVal,
			Succ0:         mergeID,
			Succ1:         NoBlock,
			LoopDepth:     origLoopDepth,
			LoopEndBlk:    NoBlock,
			Idom:          NoBlock,
			LoopScalarOff: -1,
		})
		f.AppendBlock(Block{
			ID:            mergeID,
			Phis:          SlabU16_1(f.Slab, resPhiID),
			Nodes:         mergeNodes,
			Preds:         SlabU16_2(f.Slab, bid, chainID),
			Term:          origTerm,
			TermOvf:       origTermOvf,
			TermCond:      origTermCond,
			Succ0:         origSucc0,
			Succ1:         origSucc1,
			TableStart:    origTableStart,
			TableCount:    origTableCount,
			LoopDepth:     origLoopDepth,
			LoopEndBlk:    NoBlock,
			Idom:          NoBlock,
			LoopScalarOff: -1,
		})
		// Re-fetch b after append.
		b = &f.Blocks[bid]
		b.Nodes = headNodes
		b.Term = TermBranch
		b.TermOvf = false
		b.TermCond = tstID
		b.Succ0 = chainID
		b.Succ1 = mergeID
		b.TableStart = 0
		b.TableCount = 0
		for bi := range f.Blocks {
			if f.Blocks[bi].LoopEndBlk == bid {
				f.Blocks[bi].LoopEndBlk = mergeID
			}
		}

		for _, nid := range chainNodes {
			f.Nodes[nid].Block = chainID
		}
		for _, nid := range mergeNodes {
			f.Nodes[nid].Block = mergeID
		}

		// Retarget successors' pred & Phi references from bid -> mergeID.
		retarget := func(s uint16) {
			if s == NoBlock {
				return
			}
			sb := &f.Blocks[s]
			for i, p := range sb.Preds {
				if p == bid {
					sb.Preds[i] = mergeID
				}
			}
			for _, pnid := range sb.Phis {
				if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
					continue
				}
				p := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < p.InCount; k++ {
					if f.PhiInputs[p.InStart+uint32(k)].Pred == bid {
						f.PhiInputs[p.InStart+uint32(k)].Pred = mergeID
					}
				}
			}
		}
		switch origTerm {
		case TermJump:
			retarget(origSucc0)
		case TermBranch:
			retarget(origSucc0)
			if origSucc1 != origSucc0 {
				retarget(origSucc1)
			}
		case TermBrTable:
			retarget(origSucc0)
			for k := uint32(0); k < origTableCount; k++ {
				retarget(f.TableTargets[origTableStart+k])
			}
		}
		for bi := range f.Blocks {
			if f.Blocks[bi].LoopEndBlk == bid {
				f.Blocks[bi].LoopEndBlk = mergeID
			}
		}

		// Rewrite all uses of lastSel outside chainBlk to resPhiID.
		sub := func(v uint16) uint16 {
			if v == lastSel {
				return resPhiID
			}
			return v
		}
		for bi := range f.Blocks {
			if uint16(bi) == chainID {
				continue
			}
			blk := &f.Blocks[bi]
			for _, pnid := range blk.Phis {
				if pnid == resPhiID || f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
					continue
				}
				p := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < p.InCount; k++ {
					if f.PhiInputs[p.InStart+uint32(k)].Val == lastSel {
						f.PhiInputs[p.InStart+uint32(k)].Val = resPhiID
					}
				}
			}
			for _, nid := range blk.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				f.RemapNodeArgs(nd, sub)
			}
			switch blk.Term {
			case TermBranch, TermBrTable, TermReturn:
				blk.TermCond = sub(blk.TermCond)
			}
		}
		changed = true
		nNodes = len(f.Nodes)
		useCount = append(useCount, 0, 0, 0)
	}
	if changed {
		f.ComputeRPO()
	}
	return changed
}

// rotateTopTestedLoops converts top-tested `while (cond) { body }` loops into
// bottom-tested `if (cond) { do { body } while (cond); }` loops right before
// runLICM. Reuses hdrID as the dedicated fallthrough preheader (so LICM/spills
// hoisted into hdrID never execute on the 0-trip path, and emitIR threads hdrID
// away with zero cost when empty). Cuts hot-loop branches in half (2 -> 1/iter)
// and turns 2-block `while` loops into 1-block loops for LICM & scalar promotion.

func (f *Func) buildDomTimes(idom []int) ([]int32, []int32) {
	n := len(f.Blocks)
	if cap(f.RADomIn) < n {
		growN := max(n+n/4, n+64)
		f.RADomIn = SlabMakeNoZero[int32](f.Slab, growN)[:n]
		f.RADomOut = SlabMakeNoZero[int32](f.Slab, growN)[:n]
		f.RADomHead = SlabMakeNoZero[int32](f.Slab, growN)[:n]
		f.RADomNext = SlabMakeNoZero[int32](f.Slab, growN)[:n]
	} else {
		f.RADomIn = f.RADomIn[:n]
		f.RADomOut = f.RADomOut[:n]
		f.RADomHead = f.RADomHead[:n]
		f.RADomNext = f.RADomNext[:n]
	}
	domIn := f.RADomIn
	domOut := f.RADomOut
	head := f.RADomHead
	next := f.RADomNext
	clear(domIn)
	clear(domOut)
	for i := range head {
		head[i] = -1
	}
	if len(f.RPO) == 0 {
		return domIn, domOut
	}
	root := int(f.RPO[0])
	for _, bid := range f.RPO[1:] {
		b := int(bid)
		p := idom[b]
		if p >= 0 && p != b {
			next[b] = head[p]
			head[p] = int32(b)
		}
	}
	tmpMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(tmpMark)
	stack := SlabCap[int32](f.TmpSlab, max(64, n*2))
	stack = append(stack, int32(root))
	var timer int32
	for len(stack) > 0 {
		u := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if u < 0 {
			domOut[^u] = timer
			continue
		}
		timer++
		domIn[u] = timer
		stack = append(stack, ^u)
		for ch := head[u]; ch >= 0; ch = next[ch] {
			stack = append(stack, ch)
		}
	}
	return domIn, domOut
}

// deReloopConstBrTable de-reloops state-machine TermBrTable dispatchers whose
// dispatch state Phi receives an OpConstI32 along every incoming edge (common in
// V-lang, Wa-lang, and Binaryen/Relooper compiled Wasm). Redirecting each
// constant-state transition directly to its target case and reconstructing
// minimal SSA via Braun's algorithm eliminates indirect jump-table dispatch,
// exposes real inner loops to LICM/unrolling/vectorization, and cuts register
// pressure dramatically by breaking the mega-header's live-everywhere Phis.
//
//go:noinline
func (zr *zRareFunc) deReloopConstBrTable() bool {
	f := zr.Func
	if len(f.Blocks) < 4 || len(f.RPO) < 4 || len(f.Nodes) >= MaxNodes-8192 || len(f.Blocks) >= MaxBlocks-256 {
		return false
	}
	changed := false
	for iter := 0; iter < 12; iter++ {
		if len(f.Nodes) >= MaxNodes-8192 || len(f.Blocks) >= MaxBlocks-256 {
			break
		}
		var mID uint16 = NoBlock
		var statePhi uint16 = NoVal
		var idxNode uint16 = NoVal
		type edgeRec struct {
			origPred uint16
			edgeBlk  uint16
			tgt      uint16
		}
		var edges []edgeRec

		for _, bid := range f.RPO {
			if bid == f.RPO[0] {
				continue
			}
			m := &f.Blocks[bid]
			isBrTbl := m.Term == TermBrTable && m.TermCond != NoVal && m.Succ0 != NoBlock && m.TableCount >= 2
			isBrCmp := m.Term == TermBranch && m.TermCond != NoVal && m.Succ0 != NoBlock && m.Succ1 != NoBlock && m.Succ0 != m.Succ1
			if !isBrTbl && !isBrCmp {
				continue
			}
			if len(m.Phis) == 0 || len(m.Phis) > 384 || len(m.Preds) < 2 {
				continue
			}
			candIdx := m.TermCond
			candPhi := candIdx
			var candSub uint32
			var candIdxNode uint16 = NoVal
			var brCmpOp Op
			var brCmpConst uint32
			var brCmpSwapped bool
			if int(candIdx) >= len(f.Nodes) || f.Nodes[candIdx].Dead {
				continue
			}
			cn := &f.Nodes[candIdx]
			if isBrTbl {
				if cn.Block == bid && cn.Op == OpI32Sub && cn.Arg0 != NoVal && cn.Arg1 != NoVal && f.Nodes[cn.Arg1].Op == OpConstI32 {
					candPhi = cn.Arg0
					candSub = uint32(f.Nodes[cn.Arg1].Imm64)
					candIdxNode = candIdx
				} else if cn.Block == bid && cn.Op == OpI32Add && cn.Arg0 != NoVal && cn.Arg1 != NoVal {
					if f.Nodes[cn.Arg1].Op == OpConstI32 {
						candPhi = cn.Arg0
						candSub = -uint32(f.Nodes[cn.Arg1].Imm64)
						candIdxNode = candIdx
					} else if f.Nodes[cn.Arg0].Op == OpConstI32 {
						candPhi = cn.Arg1
						candSub = -uint32(f.Nodes[cn.Arg0].Imm64)
						candIdxNode = candIdx
					}
				}
			} else {
				// TermBranch: match phi directly, OpI32Eqz(phi), or i32 cmp(phi, const).
				if cn.Block == bid {
					switch cn.Op {
					case OpI32Eqz:
						candPhi = cn.Arg0
						brCmpOp = OpI32Eqz
						candIdxNode = candIdx
					case OpI32Eq, OpI32Ne, OpI32LtS, OpI32LtU, OpI32LeS, OpI32LeU, OpI32GtS, OpI32GtU, OpI32GeS, OpI32GeU:
						if cn.Arg0 != NoVal && cn.Arg1 != NoVal {
							if f.Nodes[cn.Arg1].Op == OpConstI32 {
								candPhi = cn.Arg0
								brCmpOp = cn.Op
								brCmpConst = uint32(f.Nodes[cn.Arg1].Imm64)
								candIdxNode = candIdx
							} else if f.Nodes[cn.Arg0].Op == OpConstI32 {
								candPhi = cn.Arg1
								brCmpOp = cn.Op
								brCmpConst = uint32(f.Nodes[cn.Arg0].Imm64)
								brCmpSwapped = true
								candIdxNode = candIdx
							}
						}
					}
				}
			}
			if candPhi == NoVal || int(candPhi) >= len(f.Nodes) {
				continue
			}
			pn := &f.Nodes[candPhi]
			if pn.Dead || pn.Op != OpPhi || pn.Block != bid || pn.Typ != MtI32 {
				continue
			}
			// Require m to have no side-effecting or non-const live nodes besides candIdxNode.
			okNodes := true
			for _, nid := range m.Nodes {
				if nid == candIdxNode {
					continue
				}
				nd := &f.Nodes[nid]
				if !nd.Dead && !nd.Op.IsConst() && nd.Op != OpNop {
					okNodes = false
					break
				}
			}
			if !okNodes {
				continue
			}
			// If candIdxNode exists, ensure it has no uses outside m's TermCond.
			if candIdxNode != NoVal {
				idxUsedOutside := false
				for _, obid := range f.RPO {
					ob := &f.Blocks[obid]
					if obid != bid && ob.TermCond == candIdxNode {
						idxUsedOutside = true
						break
					}
					for _, opn := range ob.Phis {
						if f.Nodes[opn].Dead {
							continue
						}
						op := &f.Phis[f.Nodes[opn].Arg0]
						for k := uint16(0); k < op.InCount; k++ {
							if f.PhiInputs[op.InStart+uint32(k)].Val == candIdxNode {
								idxUsedOutside = true
								break
							}
						}
						if idxUsedOutside {
							break
						}
					}
					if idxUsedOutside {
						break
					}
					for _, onid := range ob.Nodes {
						ond := &f.Nodes[onid]
						if ond.Dead {
							continue
						}
						f.VisitNodeArgs(ond, func(vp *uint16) {
							if *vp == candIdxNode {
								idxUsedOutside = true
							}
						})
						if idxUsedOutside {
							break
						}
					}
					if idxUsedOutside {
						break
					}
				}
				if idxUsedOutside {
					continue
				}
			}
			p := &f.Phis[pn.Arg0]
			if int(p.InCount) != len(m.Preds) {
				continue
			}
			candEdges := make([]edgeRec, 0, p.InCount)
			allConst := true
			for k := uint16(0); k < p.InCount; k++ {
				inp := f.PhiInputs[p.InStart+uint32(k)]
				if inp.Pred == NoBlock || inp.Pred == bid || inp.Val == NoVal || int(inp.Val) >= len(f.Nodes) {
					allConst = false
					break
				}
				vn := &f.Nodes[inp.Val]
				if vn.Op != OpConstI32 {
					allConst = false
					break
				}
				cVal := uint32(vn.Imm64)
				var tgt uint16
				if isBrTbl {
					idx := cVal - candSub
					tgt = m.Succ0
					if idx < m.TableCount {
						tgt = f.TableTargets[m.TableStart+idx]
					}
				} else {
					var takeTrue bool
					if brCmpOp == 0 {
						takeTrue = cVal != 0
					} else if brCmpOp == OpI32Eqz {
						takeTrue = cVal == 0
					} else {
						lhs, rhs := cVal, brCmpConst
						if brCmpSwapped {
							lhs, rhs = rhs, lhs
						}
						switch brCmpOp {
						case OpI32Eq:
							takeTrue = lhs == rhs
						case OpI32Ne:
							takeTrue = lhs != rhs
						case OpI32LtS:
							takeTrue = int32(lhs) < int32(rhs)
						case OpI32LtU:
							takeTrue = lhs < rhs
						case OpI32LeS:
							takeTrue = int32(lhs) <= int32(rhs)
						case OpI32LeU:
							takeTrue = lhs <= rhs
						case OpI32GtS:
							takeTrue = int32(lhs) > int32(rhs)
						case OpI32GtU:
							takeTrue = lhs > rhs
						case OpI32GeS:
							takeTrue = int32(lhs) >= int32(rhs)
						case OpI32GeU:
							takeTrue = lhs >= rhs
						}
					}
					if takeTrue {
						tgt = m.Succ0
					} else {
						tgt = m.Succ1
					}
				}
				if tgt == NoBlock || tgt == bid || int(tgt) >= len(f.Blocks) {
					allConst = false
					break
				}
				// Require target case block to have no pre-existing live Phis.
				for _, tpn := range f.Blocks[tgt].Phis {
					if !f.Nodes[tpn].Dead {
						allConst = false
						break
					}
				}
				if !allConst {
					break
				}
				candEdges = append(candEdges, edgeRec{origPred: inp.Pred, tgt: tgt})
			}
			if !allConst || len(candEdges) < 2 {
				continue
			}
			// Verify every live Phi of m covers all candEdges predecessors.
			predIdx := make(map[uint16]int, len(candEdges))
			for ei, e := range candEdges {
				if _, dup := predIdx[e.origPred]; dup {
					allConst = false
					break
				}
				predIdx[e.origPred] = ei
			}
			if !allConst {
				continue
			}
			for _, pnid := range m.Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				mp := &f.Phis[f.Nodes[pnid].Arg0]
				if int(mp.InCount) != len(candEdges) {
					allConst = false
					break
				}
				for k := uint16(0); k < mp.InCount; k++ {
					if _, ok := predIdx[f.PhiInputs[mp.InStart+uint32(k)].Pred]; !ok {
						allConst = false
						break
					}
				}
				if !allConst {
					break
				}
			}
			if !allConst {
				continue
			}
			mID = bid
			statePhi = candPhi
			idxNode = candIdxNode
			edges = candEdges
			break
		}
		if mID == NoBlock {
			break
		}

		drMark := f.TmpSlab.Mark()
		// Snapshot live Phis of mID and their per-edge input values BEFORE mutating CFG.
		predToEdge := make(map[uint16]int, len(edges))
		for ei, e := range edges {
			predToEdge[e.origPred] = ei
		}
		m := &f.Blocks[mID]
		livePhis := SlabCap[uint16](f.TmpSlab, len(m.Phis))
		for _, pnid := range m.Phis {
			if !f.Nodes[pnid].Dead {
				livePhis = SlabAppendOne(f.TmpSlab, livePhis, pnid)
			}
		}
		nPhis := len(livePhis)
		nEdges := len(edges)
		inVals := SlabMakeNoZero[uint16](f.TmpSlab, nPhis*nEdges)
		for k := range inVals {
			inVals[k] = NoVal
		}
		for i, pnid := range livePhis {
			base := i * nEdges
			mp := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < mp.InCount; k++ {
				inp := f.PhiInputs[mp.InStart+uint32(k)]
				if ei, ok := predToEdge[inp.Pred]; ok {
					inVals[base+ei] = inp.Val
				}
			}
		}

		// Redirect each incoming edge pred -> mID directly to edges[ei].tgt,
		// splitting non-TermJump predecessors with a 0-node trampoline block so
		// edge definitions never leak to sibling successors.
		for ei := range edges {
			predID := edges[ei].origPred
			tgt := edges[ei].tgt
			pb := &f.Blocks[predID]
			if pb.Term == TermJump && pb.Succ0 == mID {
				pb.Succ0 = tgt
				edges[ei].edgeBlk = predID
				continue
			}
			trampID := uint16(len(f.Blocks))
			f.AppendBlock(Block{
				ID:    trampID,
				Term:  TermJump,
				Succ0: tgt,
				Succ1: NoBlock,
			})
			pb = &f.Blocks[predID]
			switch pb.Term {
			case TermJump:
				if pb.Succ0 == mID {
					pb.Succ0 = trampID
				}
			case TermBranch:
				if pb.Succ0 == mID {
					pb.Succ0 = trampID
				}
				if pb.Succ1 == mID {
					pb.Succ1 = trampID
				}
			case TermBrTable:
				if pb.Succ0 == mID {
					pb.Succ0 = trampID
				}
				for ti := uint32(0); ti < pb.TableCount; ti++ {
					if f.TableTargets[pb.TableStart+ti] == mID {
						f.TableTargets[pb.TableStart+ti] = trampID
					}
				}
			}
			edges[ei].edgeBlk = trampID
		}

		// Disconnect mID and kill its dispatcher nodes/Phis.
		m = &f.Blocks[mID]
		if idxNode != NoVal {
			f.Nodes[idxNode].Dead = true
		}
		for _, pnid := range livePhis {
			f.Nodes[pnid].Dead = true
		}
		m.Phis = nil
		m.Term = TermTrap
		m.TermCond = NoVal
		m.Succ0 = NoBlock
		m.Succ1 = NoBlock
		m.TableCount = 0
		_ = statePhi

		f.rebuildPredsAndPrunePhis()
		nBlks := len(f.Blocks)
		inRPO := SlabMake[bool](f.TmpSlab, nBlks)
		for _, bid := range f.RPO {
			inRPO[bid] = true
		}

		// Reconstruct minimal SSA for each former Phi of mID that is still used.
		edgeDef := SlabMakeNoZero[uint16](f.TmpSlab, nBlks)
		valAtEntry := SlabMakeNoZero[uint16](f.TmpSlab, nBlks)
		for i, oldPhi := range livePhis {
			// Quick use check across reachable blocks + remaining inVals rows.
			used := false
			for j := i + 1; j < nPhis && !used; j++ {
				jBase := j * nEdges
				for ei := 0; ei < nEdges; ei++ {
					if inVals[jBase+ei] == oldPhi {
						used = true
						break
					}
				}
			}
			for _, bid := range f.RPO {
				if used {
					break
				}
				b := &f.Blocks[bid]
				if b.TermCond == oldPhi {
					used = true
					break
				}
				for _, pnid := range b.Phis {
					if f.Nodes[pnid].Dead {
						continue
					}
					p := &f.Phis[f.Nodes[pnid].Arg0]
					for k := uint16(0); k < p.InCount; k++ {
						if f.PhiInputs[p.InStart+uint32(k)].Val == oldPhi {
							used = true
							break
						}
					}
					if used {
						break
					}
				}
				if used {
					break
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					f.VisitNodeArgs(nd, func(vp *uint16) {
						if *vp == oldPhi {
							used = true
						}
					})
					if used {
						break
					}
				}
			}
			if !used {
				continue
			}

			for bi := range edgeDef {
				edgeDef[bi] = NoVal
				valAtEntry[bi] = NoVal
			}
			iBase := i * nEdges
			for ei, e := range edges {
				if int(e.edgeBlk) < nBlks && inRPO[e.edgeBlk] {
					if v := inVals[iBase+ei]; v != NoVal && v != oldPhi {
						edgeDef[e.edgeBlk] = v
					}
				}
			}

			oldNd := f.Nodes[oldPhi]
			var createdPhis []uint16
			var readVarEntry func(bid uint16) uint16
			readVarExit := func(bid uint16) uint16 {
				if edgeDef[bid] != NoVal {
					return edgeDef[bid]
				}
				return readVarEntry(bid)
			}
			readVarEntry = func(bid uint16) uint16 {
				if v := valAtEntry[bid]; v != NoVal {
					return v
				}
				b := &f.Blocks[bid]
				if len(b.Preds) == 0 {
					// Defensive zero constant (unreachable from mID's entry).
					cid := uint16(len(f.Nodes))
					cOp := OpConstI32
					switch oldNd.Typ {
					case MtI64:
						cOp = OpConstI64
					case MtF32:
						cOp = OpConstF32
					case MtF64:
						cOp = OpConstF64
					}
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: cOp, Typ: oldNd.Typ, Block: bid, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
					b.Nodes = SlabPrependOneU16(f.Slab, cid, b.Nodes)
					valAtEntry[bid] = cid
					return cid
				}
				if len(b.Preds) == 1 {
					v := readVarExit(b.Preds[0])
					valAtEntry[bid] = v
					return v
				}
				// Allocate a new Phi in bid and cache it first to break loops cleanly.
				phiIdx := uint16(len(f.Phis))
				phiID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: OpPhi, Typ: oldNd.Typ, Arg0: phiIdx, Arg1: NoVal,
						Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
						IsGCRef: oldNd.IsGCRef, RefKind: oldNd.RefKind,
					})
				f.Phis = SlabAppendOne(f.Slab,

					f.Phis, PhiDesc{ValID: phiID, Block: bid})
				valAtEntry[bid] = phiID
				preds := b.Preds
				vMark := f.TmpSlab.Mark()
				vals := SlabMakeNoZero[uint16](f.TmpSlab, len(preds))
				for pi, pred := range preds {
					vals[pi] = readVarExit(pred)
				}
				inStart := uint32(len(f.PhiInputs))
				for pi, pred := range preds {
					f.PhiInputs = SlabAppendOne(f.Slab,

						f.PhiInputs, PhiInput{Pred: pred, Val: vals[pi]})
				}
				f.TmpSlab.Rewind(vMark)
				f.Phis[phiIdx].InStart = inStart
				f.Phis[phiIdx].InCount = uint16(len(preds))
				f.Blocks[bid].Phis = SlabAppendOne(f.Slab,

					f.Blocks[bid].Phis, phiID)
				createdPhis = append(createdPhis, phiID)
				return phiID
			}

			// Replace every use of oldPhi across reachable blocks and remaining inVals.
			// Always compute readVarEntry/readVarExit BEFORE taking pointers into
			// f.Nodes or f.PhiInputs because creating Phis may reallocate both slices.
			for _, bid := range f.RPO {
				if f.Blocks[bid].TermCond == oldPhi {
					f.Blocks[bid].TermCond = readVarEntry(bid)
				}
				nBlPhis := len(f.Blocks[bid].Phis)
				for pi := 0; pi < nBlPhis; pi++ {
					pnid := f.Blocks[bid].Phis[pi]
					if f.Nodes[pnid].Dead {
						continue
					}
					pIdx := f.Nodes[pnid].Arg0
					inStart := f.Phis[pIdx].InStart
					inCount := f.Phis[pIdx].InCount
					for k := uint16(0); k < inCount; k++ {
						if f.PhiInputs[inStart+uint32(k)].Val == oldPhi {
							pred := f.PhiInputs[inStart+uint32(k)].Pred
							repl := readVarExit(pred)
							f.PhiInputs[inStart+uint32(k)].Val = repl
						}
					}
				}
				var blkRepl uint16 = NoVal
				nBlNodes := len(f.Blocks[bid].Nodes)
				for ni := 0; ni < nBlNodes; ni++ {
					nid := f.Blocks[bid].Nodes[ni]
					if f.Nodes[nid].Dead {
						continue
					}
					hasUse := false
					f.VisitNodeArgs(&f.Nodes[nid], func(vp *uint16) {
						if *vp == oldPhi {
							hasUse = true
						}
					})
					if !hasUse {
						continue
					}
					if blkRepl == NoVal {
						blkRepl = readVarEntry(bid)
					}
					f.VisitNodeArgs(&f.Nodes[nid], func(vp *uint16) {
						if *vp == oldPhi {
							*vp = blkRepl
						}
					})
				}
			}
			for j := i + 1; j < nPhis; j++ {
				jBase := j * nEdges
				for ei, e := range edges {
					if inVals[jBase+ei] == oldPhi && int(e.edgeBlk) < nBlks && inRPO[e.edgeBlk] {
						inVals[jBase+ei] = readVarEntry(e.edgeBlk)
					}
				}
			}

			// Collapse trivial created Phis (where all non-self inputs are identical)
			// to keep the SSA graph minimal and avoid bloating register pressure.
			if len(createdPhis) > 0 {
				var trivMap map[uint16]uint16
				for {
					prog := false
					for _, cpid := range createdPhis {
						if f.Nodes[cpid].Dead {
							continue
						}
						cp := &f.Phis[f.Nodes[cpid].Arg0]
						var same uint16 = NoVal
						triv := true
						for k := uint16(0); k < cp.InCount; k++ {
							v := f.PhiInputs[cp.InStart+uint32(k)].Val
							for trivMap != nil {
								if nv, ok := trivMap[v]; ok && nv != v {
									v = nv
								} else {
									break
								}
							}
							if v == cpid {
								continue
							}
							if same == NoVal {
								same = v
							} else if same != v {
								triv = false
								break
							}
						}
						if triv && same != NoVal {
							if trivMap == nil {
								trivMap = make(map[uint16]uint16, 8)
							}
							trivMap[cpid] = same
							f.Nodes[cpid].Dead = true
							prog = true
						}
					}
					if !prog {
						break
					}
				}
				if trivMap != nil {
					resolve := func(v uint16) uint16 {
						for hops := 0; hops < 16; hops++ {
							nv, ok := trivMap[v]
							if !ok || nv == v {
								break
							}
							v = nv
						}
						return v
					}
					for _, bid := range f.RPO {
						b := &f.Blocks[bid]
						if b.TermCond != NoVal {
							b.TermCond = resolve(b.TermCond)
						}
						w := 0
						for _, pnid := range b.Phis {
							if f.Nodes[pnid].Dead {
								continue
							}
							b.Phis[w] = pnid
							w++
							p := &f.Phis[f.Nodes[pnid].Arg0]
							for k := uint16(0); k < p.InCount; k++ {
								pIdx := p.InStart + uint32(k)
								f.PhiInputs[pIdx].Val = resolve(f.PhiInputs[pIdx].Val)
							}
						}
						b.Phis = b.Phis[:w]
						for _, nid := range b.Nodes {
							nd := &f.Nodes[nid]
							if nd.Dead {
								continue
							}
							f.VisitNodeArgs(nd, func(vp *uint16) {
								if *vp != NoVal {
									*vp = resolve(*vp)
								}
							})
						}
					}
					for j := i + 1; j < nPhis; j++ {
						jBase := j * nEdges
						for ei := range edges {
							if inVals[jBase+ei] != NoVal {
								inVals[jBase+ei] = resolve(inVals[jBase+ei])
							}
						}
					}
				}
			}
		}

		f.TmpSlab.Rewind(drMark)
		changed = true
		f.ComputeRPO()
		f.rebuildPredsAndPrunePhis()
		f.mergeSinglePredBlocks()
	}
	if changed {
		f.ComputeRPO()
		f.rebuildPredsAndPrunePhis()
	}
	return changed
}

func (f *Func) buildDomEuler(rpoIdx []int) (domIn, domOut []int32) {
	nBlocks := len(f.Blocks)
	if cap(f.RAIdom) < nBlocks {
		f.RAIdom = SlabMakeNoZero[int](f.Slab, nBlocks)
	} else {
		f.RAIdom = f.RAIdom[:nBlocks]
	}
	idom := f.RAIdom
	for i := range idom {
		idom[i] = -1
	}
	domIn = SlabMake[int32](f.TmpSlab, nBlocks)
	domOut = SlabMake[int32](f.TmpSlab, nBlocks)
	if len(f.RPO) == 0 {
		return domIn, domOut
	}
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
				if int(p) < nBlocks && rpoIdx[p] >= 0 && idom[p] >= 0 {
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
	domHead := SlabMakeNoZero[int32](f.TmpSlab, nBlocks)
	domNext := SlabMakeNoZero[int32](f.TmpSlab, nBlocks)
	for i := range domHead {
		domHead[i] = -1
	}
	root := int(f.RPO[0])
	for _, bid := range f.RPO[1:] {
		b := int(bid)
		p := idom[b]
		if p >= 0 && p != b {
			domNext[b] = domHead[p]
			domHead[p] = int32(b)
		}
	}
	stk := SlabCap[int32](f.TmpSlab, max(64, nBlocks*2))
	stk = append(stk, int32(root))
	var timer int32
	for len(stk) > 0 {
		u := stk[len(stk)-1]
		stk = stk[:len(stk)-1]
		if u < 0 {
			domOut[^u] = timer
			continue
		}
		timer++
		domIn[u] = timer
		stk = append(stk, ^u)
		for ch := domHead[u]; ch >= 0; ch = domNext[ch] {
			stk = append(stk, ch)
		}
	}
	return domIn, domOut
}

// propagateBranchFacts simplifies post-branch uses of a branch condition `c`
// and any `OpSelect(T, F, c)` defined in the branching block:
//   - On edge `bid -> Succ0` (`c != 0`): Phi inputs from `bid` using `OpSelect(T, F, c)`
//     receive `T` directly (or `1` if `c` is a 0/1 compare). If `Succ0` has `bid` as
//     its sole predecessor, every node in `Succ0` (and its terminator) rewrites
//     `OpSelect(T, F, c)` -> `T` and boolean `c` -> `1`.
//   - Symmetrically on edge `bid -> Succ1` (`c == 0`): `OpSelect(T, F, c)` -> `F`,
//     and boolean `c` -> `0`.
//
// Eliminates redundant `cset` / `csel` / `add x, c` chains left behind by
// if-conversion + loop unrolling on `if-break` loops.
//
//go:noinline
func (f *Func) propagateBranchFacts() bool {
	if len(f.Blocks) < 2 || len(f.Nodes) >= MaxNodes-4 {
		return false
	}
	var const0, const1, const64Zero uint16 = NoVal, NoVal, NoVal
	getConst := func(val uint64) uint16 {
		if val == 0 && const0 != NoVal {
			return const0
		}
		if val == 1 && const1 != NoVal {
			return const1
		}
		id := uint16(len(f.Nodes))
		entry := f.RPO[0]
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{
				Op: OpConstI32, Typ: MtI32, Imm64: val, Block: entry,
				PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
			})
		f.Blocks[entry].Nodes = SlabAppendOne(f.Slab,

			f.Blocks[entry].Nodes, id)
		if val == 0 {
			const0 = id
		} else {
			const1 = id
		}
		return id
	}
	getConst64Zero := func() uint16 {
		if const64Zero != NoVal {
			return const64Zero
		}
		id := uint16(len(f.Nodes))
		entry := f.RPO[0]
		f.Nodes = SlabAppendOne(f.Slab,
			f.Nodes, Node{
				Op: OpConstI64, Typ: MtI64, Imm64: 0, Block: entry,
				PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
			})
		f.Blocks[entry].Nodes = SlabAppendOne(f.Slab,
			f.Blocks[entry].Nodes, id)
		const64Zero = id
		return id
	}

	changed := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.Term != TermBranch || b.TermCond == NoVal || b.TermOvf || b.Succ0 == b.Succ1 {
			continue
		}
		c := b.TermCond
		cn := &f.Nodes[c]
		if cn.Dead {
			continue
		}
		trueSucc, falseSucc := b.Succ0, b.Succ1
		for cn.Op == OpI32Eqz && cn.Arg0 != NoVal && int(cn.Arg0) < len(f.Nodes) && !f.Nodes[cn.Arg0].Dead && f.Nodes[cn.Arg0].Op.IsCompare() {
			c = cn.Arg0
			cn = &f.Nodes[c]
			trueSucc, falseSucc = falseSucc, trueSucc
		}
		cIsBool := cn.Op.IsCompare()
		// Also recognize an equivalent or inverted compare in bid on the same operands
		// (e.g. `c = (a <= b)` with `b.TermCond = (a > b)`).
		invCmpOp := func(op Op) Op {
			switch op {
			case OpI32Eq:
				return OpI32Ne
			case OpI32Ne:
				return OpI32Eq
			case OpI32LtS:
				return OpI32GeS
			case OpI32GeS:
				return OpI32LtS
			case OpI32GtS:
				return OpI32LeS
			case OpI32LeS:
				return OpI32GtS
			case OpI32LtU:
				return OpI32GeU
			case OpI32GeU:
				return OpI32LtU
			case OpI32GtU:
				return OpI32LeU
			case OpI32LeU:
				return OpI32GtU
			case OpI64Eq:
				return OpI64Ne
			case OpI64Ne:
				return OpI64Eq
			case OpI64LtS:
				return OpI64GeS
			case OpI64GeS:
				return OpI64LtS
			case OpI64GtS:
				return OpI64LeS
			case OpI64LeS:
				return OpI64GtS
			case OpI64LtU:
				return OpI64GeU
			case OpI64GeU:
				return OpI64LtU
			case OpI64GtU:
				return OpI64LeU
			case OpI64LeU:
				return OpI64GtU
			}
			return OpNop
		}
		var cInv uint16 = NoVal
		if cIsBool {
			wantInv := invCmpOp(cn.Op)
			if wantInv != OpNop {
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if !nd.Dead && nd.Op == wantInv && nd.Arg0 == cn.Arg0 && nd.Arg1 == cn.Arg1 {
						cInv = nid
						break
					}
				}
			}
		}
		// Collect up to 8 OpSelect(T, F, c) or OpSelect(T, F, cInv) nodes in bid.
		type selRec struct {
			id, t, f uint16
			inv      bool
		}
		var sels [8]selRec
		nSels := 0
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && nd.Op == OpSelect && nd.Arg0 != NoVal && nd.Arg1 != NoVal && nSels < len(sels) {
				if nd.Arg2 == c {
					sels[nSels] = selRec{id: nid, t: nd.Arg0, f: nd.Arg1}
					nSels++
				} else if cInv != NoVal && nd.Arg2 == cInv {
					sels[nSels] = selRec{id: nid, t: nd.Arg0, f: nd.Arg1, inv: true}
					nSels++
				}
			}
		}
		var eqVar, eqConst uint16 = NoVal, NoVal
		eqOnTrue := false
		switch cn.Op {
		case OpI32Eq, OpI32Ne:
			if cn.Arg0 != NoVal && cn.Arg1 != NoVal {
				n0, n1 := &f.Nodes[cn.Arg0], &f.Nodes[cn.Arg1]
				if n1.Op == OpConstI32 && !n0.Op.IsConst() && !n0.IsGCRef && n0.Typ == MtI32 {
					eqVar, eqConst, eqOnTrue = cn.Arg0, cn.Arg1, cn.Op == OpI32Eq
				} else if n0.Op == OpConstI32 && !n1.Op.IsConst() && !n1.IsGCRef && n1.Typ == MtI32 {
					eqVar, eqConst, eqOnTrue = cn.Arg1, cn.Arg0, cn.Op == OpI32Eq
				}
			}
		case OpI64Eq, OpI64Ne:
			if cn.Arg0 != NoVal && cn.Arg1 != NoVal {
				n0, n1 := &f.Nodes[cn.Arg0], &f.Nodes[cn.Arg1]
				if n1.Op == OpConstI64 && !n0.Op.IsConst() && !n0.IsGCRef && n0.Typ == MtI64 {
					eqVar, eqConst, eqOnTrue = cn.Arg0, cn.Arg1, cn.Op == OpI64Eq
				} else if n0.Op == OpConstI64 && !n1.Op.IsConst() && !n1.IsGCRef && n1.Typ == MtI64 {
					eqVar, eqConst, eqOnTrue = cn.Arg1, cn.Arg0, cn.Op == OpI64Eq
				}
			}
		case OpI32Eqz:
			if cn.Arg0 != NoVal && !f.Nodes[cn.Arg0].Op.IsConst() && !f.Nodes[cn.Arg0].IsGCRef && f.Nodes[cn.Arg0].Typ == MtI32 {
				eqVar, eqConst, eqOnTrue = cn.Arg0, getConst(0), true
			}
		case OpI64Eqz:
			if cn.Arg0 != NoVal && !f.Nodes[cn.Arg0].Op.IsConst() && !f.Nodes[cn.Arg0].IsGCRef && f.Nodes[cn.Arg0].Typ == MtI64 && len(f.Nodes) < MaxNodes-2 {
				eqVar, eqConst, eqOnTrue = cn.Arg0, getConst64Zero(), true
			}
		default:
			if !cIsBool && !cn.Op.IsConst() && !cn.IsGCRef && cn.Typ == MtI32 {
				eqVar, eqConst, eqOnTrue = c, getConst(0), false
			}
		}
		extractConstCmp := func(n *Node) (v uint16, op Op, c uint64, is64 bool, ok bool) {
			if n.Dead {
				return 0, OpNop, 0, false, false
			}
			switch n.Op {
			case OpI32Eqz:
				if n.Arg0 != NoVal && !f.Nodes[n.Arg0].Op.IsConst() {
					return n.Arg0, OpI32Eq, 0, false, true
				}
			case OpI64Eqz:
				if n.Arg0 != NoVal && !f.Nodes[n.Arg0].Op.IsConst() {
					return n.Arg0, OpI64Eq, 0, true, true
				}
			case OpI32Eq, OpI32Ne, OpI32LtS, OpI32LeS, OpI32GtS, OpI32GeS, OpI32LtU, OpI32LeU, OpI32GtU, OpI32GeU:
				if n.Arg0 != NoVal && n.Arg1 != NoVal {
					n0, n1 := &f.Nodes[n.Arg0], &f.Nodes[n.Arg1]
					if n1.Op == OpConstI32 && !n0.Op.IsConst() {
						return n.Arg0, n.Op, uint64(uint32(n1.Imm64)), false, true
					}
					if n0.Op == OpConstI32 && !n1.Op.IsConst() {
						return n.Arg1, SwapIntCmpOp(n.Op), uint64(uint32(n0.Imm64)), false, true
					}
				}
			case OpI64Eq, OpI64Ne, OpI64LtS, OpI64LeS, OpI64GtS, OpI64GeS, OpI64LtU, OpI64LeU, OpI64GtU, OpI64GeU:
				if n.Arg0 != NoVal && n.Arg1 != NoVal {
					n0, n1 := &f.Nodes[n.Arg0], &f.Nodes[n.Arg1]
					if n1.Op == OpConstI64 && !n0.Op.IsConst() {
						return n.Arg0, n.Op, n1.Imm64, true, true
					}
					if n0.Op == OpConstI64 && !n1.Op.IsConst() {
						return n.Arg1, SwapIntCmpOp(n.Op), n0.Imm64, true, true
					}
				}
			}
			return 0, OpNop, 0, false, false
		}
		evalImpliedCmp := func(kOp Op, kC uint64, tOp Op, tC uint64, is64 bool) (uint64, bool) {
			if kOp == tOp && kC == tC {
				return 1, true
			}
			if invCmpOp(kOp) == tOp && kC == tC {
				return 0, true
			}
			// Normalize 64-bit opcodes to 32-bit equivalents for uniform switch.
			normOp := func(op Op) Op {
				if !is64 {
					return op
				}
				return op - (OpI64Eq - OpI32Eq)
			}
			ko, to := normOp(kOp), normOp(tOp)
			ks, ts := int64(int32(kC)), int64(int32(tC))
			if is64 {
				ks, ts = int64(kC), int64(tC)
			}
			switch ko {
			case OpI32LtU:
				if tC >= kC {
					switch to {
					case OpI32LtU, OpI32Ne:
						return 1, true
					case OpI32GeU, OpI32Eq:
						return 0, true
					}
				}
				if kC > 0 && tC >= kC-1 {
					switch to {
					case OpI32LeU:
						return 1, true
					case OpI32GtU:
						return 0, true
					}
				}
			case OpI32LeU:
				if tC >= kC {
					switch to {
					case OpI32LeU:
						return 1, true
					case OpI32GtU:
						return 0, true
					}
				}
				if tC > kC {
					switch to {
					case OpI32LtU, OpI32Ne:
						return 1, true
					case OpI32GeU, OpI32Eq:
						return 0, true
					}
				}
			case OpI32GeU:
				if tC <= kC {
					switch to {
					case OpI32GeU:
						return 1, true
					case OpI32LtU:
						return 0, true
					}
				}
				if tC < kC {
					switch to {
					case OpI32GtU, OpI32Ne:
						return 1, true
					case OpI32LeU, OpI32Eq:
						return 0, true
					}
				}
			case OpI32GtU:
				if tC <= kC {
					switch to {
					case OpI32GtU, OpI32GeU, OpI32Ne:
						return 1, true
					case OpI32LeU, OpI32LtU, OpI32Eq:
						return 0, true
					}
				}
			case OpI32LtS:
				if ts >= ks {
					switch to {
					case OpI32LtS, OpI32Ne:
						return 1, true
					case OpI32GeS, OpI32Eq:
						return 0, true
					}
				}
				if ts >= ks-1 && ks > -1<<63 {
					switch to {
					case OpI32LeS:
						return 1, true
					case OpI32GtS:
						return 0, true
					}
				}
			case OpI32LeS:
				if ts >= ks {
					switch to {
					case OpI32LeS:
						return 1, true
					case OpI32GtS:
						return 0, true
					}
				}
				if ts > ks {
					switch to {
					case OpI32LtS, OpI32Ne:
						return 1, true
					case OpI32GeS, OpI32Eq:
						return 0, true
					}
				}
			case OpI32GeS:
				if ts <= ks {
					switch to {
					case OpI32GeS:
						return 1, true
					case OpI32LtS:
						return 0, true
					}
				}
				if ts < ks {
					switch to {
					case OpI32GtS, OpI32Ne:
						return 1, true
					case OpI32LeS, OpI32Eq:
						return 0, true
					}
				}
			case OpI32GtS:
				if ts <= ks {
					switch to {
					case OpI32GtS, OpI32GeS, OpI32Ne:
						return 1, true
					case OpI32LeS, OpI32LtS, OpI32Eq:
						return 0, true
					}
				}
			}
			return 0, false
		}
		cmpVar, cmpOp, cmpC, cmpIs64, hasCmpFact := extractConstCmp(cn)
		if !hasCmpFact && !cIsBool && !cn.Op.IsConst() && cn.Typ == MtI32 {
			cmpVar, cmpOp, cmpC, cmpIs64, hasCmpFact = c, OpI32Ne, 0, false, true
		}
		if nSels == 0 && !cIsBool && eqVar == NoVal && !hasCmpFact {
			continue
		}
		rewriteVal := func(v uint16, isTrue bool) (uint16, bool) {
			if eqVar != NoVal && v == eqVar && isTrue == eqOnTrue {
				return eqConst, true
			}
			if cIsBool {
				if v == c {
					if isTrue {
						return getConst(1), true
					}
					return getConst(0), true
				}
				if cInv != NoVal && v == cInv {
					if isTrue {
						return getConst(0), true
					}
					return getConst(1), true
				}
			}
			for i := 0; i < nSels; i++ {
				if sels[i].id == v {
					eff := isTrue
					if sels[i].inv {
						eff = !eff
					}
					if eff {
						return sels[i].t, true
					}
					return sels[i].f, true
				}
			}
			return v, false
		}
		handleEdge := func(succ uint16, isTrue bool) {
			if succ == NoBlock || int(succ) >= len(f.Blocks) {
				return
			}
			sb := &f.Blocks[succ]
			// Always rewrite Phi inputs coming specifically from bid.
			for _, pnid := range sb.Phis {
				if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
					continue
				}
				p := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < p.InCount; k++ {
					inp := &f.PhiInputs[p.InStart+uint32(k)]
					if inp.Pred == bid {
						if nv, ok := rewriteVal(inp.Val, isTrue); ok {
							inp.Val = nv
							changed = true
						}
					}
				}
			}
			// If bid is the sole predecessor of succ, rewrite all uses inside succ too.
			if len(sb.Preds) != 1 || sb.Preds[0] != bid {
				return
			}
			if sb.TermCond != NoVal {
				if nv, ok := rewriteVal(sb.TermCond, isTrue); ok {
					sb.TermCond = nv
					changed = true
				}
			}
			var edgeCmpOp Op = OpNop
			if hasCmpFact {
				edgeCmpOp = cmpOp
				if !isTrue {
					edgeCmpOp = invCmpOp(cmpOp)
				}
			}
			for _, nid := range sb.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				if edgeCmpOp != OpNop {
					if tv, top, tc, t64, ok := extractConstCmp(nd); ok && tv == cmpVar && t64 == cmpIs64 {
						if res, implied := evalImpliedCmp(edgeCmpOp, cmpC, top, tc, cmpIs64); implied {
							nd.Op, nd.Typ, nd.Arg0, nd.Arg1, nd.Arg2, nd.Imm64, nd.Remat = OpConstI32, MtI32, NoVal, NoVal, NoVal, res, true
							changed = true
							continue
						}
					}
				}
				if nd.Op == OpSelect && nd.Arg2 == c {
					rep := nd.Arg1
					if isTrue {
						rep = nd.Arg0
					}
					nd.Op = OpCopy
					nd.Arg0 = rep
					nd.Arg1 = NoVal
					nd.Arg2 = NoVal
					changed = true
					continue
				}
				f.VisitNodeArgs(nd, func(vp *uint16) {
					if nv, ok := rewriteVal(*vp, isTrue); ok {
						*vp = nv
						changed = true
					}
				})
			}
		}
		handleEdge(trueSucc, true)
		handleEdge(falseSucc, false)
	}
	return changed
}

// unswitchInvariantLoopBranches hoists strictly loop-invariant conditional
// branches out of compact inner loops by specializing the loop into true/false
// copies dispatched once in the loop preheader. Folding the dead arm in each
// copy removes per-iteration branches and turns multi-block diamond loops into
// single-block straight-line loops eligible for NEON/AVX2 vectorization,
// dynamic counted unrolling, and SLP vectorization.
//
//go:noinline
func (f *zRareFunc) unswitchInvariantLoopBranches() bool {
	if !f.HasAnyLoop || len(f.Blocks) < 4 || len(f.Blocks) >= MaxBlocks-24 || len(f.Nodes) >= MaxNodes-256 || len(f.Phis) >= 65000 {
		return false
	}
	nBlks := len(f.Blocks)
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
		if int(a) >= nBlks || int(b) >= nBlks {
			return false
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

	inLoopEpoch := SlabMake[uint32](f.TmpSlab, nBlks)
	var curEpoch uint32
	natBlks := SlabCap[uint16](f.TmpSlab, 16)
	bfsQ := SlabCap[uint16](f.TmpSlab, 16)
	touched := SlabMake[bool](f.TmpSlab, nBlks)
	unswitches := 0
	const maxUnswitches = 3

	origRPO := SlabMakeNoZero[uint16](f.TmpSlab, len(f.RPO))
	copy(origRPO, f.RPO)

	for _, hdrID := range origRPO {
		if unswitches >= maxUnswitches || len(f.Blocks) >= MaxBlocks-24 || len(f.Nodes) >= MaxNodes-256 || len(f.Phis) >= 65000 {
			break
		}
		if int(hdrID) >= nBlks || touched[hdrID] {
			continue
		}
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || len(hdr.Preds) != 2 || len(hdr.Phis) > 8 {
			continue
		}
		var preID, backID uint16 = NoBlock, NoBlock
		p0, p1 := hdr.Preds[0], hdr.Preds[1]
		if int(p0) < nBlks && int(p1) < nBlks && rpoIdx[p0] >= 0 && rpoIdx[p1] >= 0 {
			if dominates(hdrID, p0) && !dominates(hdrID, p1) {
				backID, preID = p0, p1
			} else if dominates(hdrID, p1) && !dominates(hdrID, p0) {
				backID, preID = p1, p0
			}
		}
		if preID == NoBlock || backID == NoBlock || touched[preID] || !dominates(preID, hdrID) {
			continue
		}
		pre := &f.Blocks[preID]
		if pre.Term != TermJump || pre.Succ0 != hdrID {
			continue
		}
		// Collect natural loop blocks via backward BFS from backID.
		curEpoch++
		natBlks = natBlks[:0]
		bfsQ = bfsQ[:0]
		inLoopEpoch[hdrID] = curEpoch
		natBlks = SlabAppendOne(f.TmpSlab, natBlks, hdrID)
		if backID != hdrID {
			inLoopEpoch[backID] = curEpoch
			natBlks = SlabAppendOne(f.TmpSlab, natBlks, backID)
			bfsQ = SlabAppendOne(f.TmpSlab, bfsQ, backID)
		}
		for head := 0; head < len(bfsQ); head++ {
			cur := bfsQ[head]
			for _, pr := range f.Blocks[cur].Preds {
				if int(pr) < nBlks && inLoopEpoch[pr] != curEpoch && rpoIdx[pr] >= 0 && dominates(hdrID, pr) {
					inLoopEpoch[pr] = curEpoch
					natBlks = SlabAppendOne(f.TmpSlab, natBlks, pr)
					bfsQ = SlabAppendOne(f.TmpSlab, bfsQ, pr)
				}
			}
		}
		if len(natBlks) < 2 || len(natBlks) > 8 {
			continue
		}
		// Require innermost loop, compact body, no br_table/call/eh inside, and all
		// internal predecessors inside natBlks (no irreducible entries).
		okLoop := true
		liveOps := 0
		var invCond uint16 = NoVal
		for _, bid := range natBlks {
			if touched[bid] {
				okLoop = false
				break
			}
			b := &f.Blocks[bid]
			if b.LoopDepth != hdr.LoopDepth || (bid != hdrID && b.IsLoopHdr) {
				okLoop = false
				break
			}
			if b.Term == TermBrTable {
				okLoop = false
				break
			}
			if bid != hdrID {
				for _, pr := range b.Preds {
					if int(pr) >= nBlks || inLoopEpoch[pr] != curEpoch {
						okLoop = false
						break
					}
				}
				if !okLoop {
					break
				}
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				switch nd.Op {
				case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpMemGrow, OpGCV6StructAlloc, OpGCV6ArrayAlloc:
					okLoop = false
				}
				if !okLoop {
					break
				}
				if !nd.Op.IsConst() {
					liveOps++
					if liveOps > 48 {
						okLoop = false
						break
					}
				}
			}
			if !okLoop {
				break
			}
			// Look for an internal TermBranch whose TermCond is strictly loop-invariant.
			if invCond == NoVal && b.Term == TermBranch && b.TermCond != NoVal &&
				b.Succ0 != NoBlock && b.Succ1 != NoBlock && b.Succ0 != b.Succ1 &&
				int(b.Succ0) < nBlks && int(b.Succ1) < nBlks &&
				inLoopEpoch[b.Succ0] == curEpoch && inLoopEpoch[b.Succ1] == curEpoch {
				cn := &f.Nodes[b.TermCond]
				if !cn.Dead && !cn.Op.IsConst() && int(cn.Block) < nBlks && inLoopEpoch[cn.Block] != curEpoch && dominates(cn.Block, preID) {
					invCond = b.TermCond
				}
			}
		}
		if !okLoop || invCond == NoVal {
			continue
		}
		// Collect exit blocks and check external uses of loop-defined nodes:
		// Allow existing Phis in exit blocks (updated with cloned edge) AND direct
		// non-Phi uses ONLY when there is a single exit block whose sole preds are in natBlks.
		var exitBlks [8]uint16
		nExits := 0
		addExit := func(eb uint16) bool {
			for i := 0; i < nExits; i++ {
				if exitBlks[i] == eb {
					return true
				}
			}
			if nExits >= len(exitBlks) {
				return false
			}
			exitBlks[nExits] = eb
			nExits++
			return true
		}
		for _, bid := range natBlks {
			b := &f.Blocks[bid]
			if b.Succ0 != NoBlock && (int(b.Succ0) >= nBlks || inLoopEpoch[b.Succ0] != curEpoch) {
				if !addExit(b.Succ0) {
					okLoop = false
					break
				}
			}
			if b.Succ1 != NoBlock && (int(b.Succ1) >= nBlks || inLoopEpoch[b.Succ1] != curEpoch) {
				if !addExit(b.Succ1) {
					okLoop = false
					break
				}
			}
		}
		if !okLoop {
			continue
		}
		for ei := 0; ei < nExits; ei++ {
			if int(exitBlks[ei]) < nBlks && touched[exitBlks[ei]] {
				okLoop = false
				break
			}
		}
		if !okLoop {
			continue
		}
		// Reject if any block outside natBlks directly uses a node defined inside natBlks
		// (Phi inputs in exit blocks are fine and will be updated with cloned edges).
		directExtUse := false
		for _, bid := range f.RPO {
			if int(bid) < nBlks && inLoopEpoch[bid] == curEpoch {
				continue
			}
			b := &f.Blocks[bid]
			chk := func(v uint16) {
				if v != NoVal && int(v) < len(f.Nodes) {
					vb := f.Nodes[v].Block
					if int(vb) < nBlks && inLoopEpoch[vb] == curEpoch {
						directExtUse = true
					}
				}
			}
			chk(b.TermCond)
			for _, pnid := range b.Phis {
				pn := &f.Nodes[pnid]
				if pn.Dead || pn.Op != OpPhi {
					continue
				}
				// Check whether bid is one of our exit blocks; non-exit Phis cannot reference loop defs directly.
				isExit := false
				for ei := 0; ei < nExits; ei++ {
					if exitBlks[ei] == bid {
						isExit = true
						break
					}
				}
				pd := &f.Phis[pn.Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					inp := f.PhiInputs[pd.InStart+uint32(k)]
					if isExit && int(inp.Pred) < nBlks && inLoopEpoch[inp.Pred] == curEpoch {
						continue
					}
					chk(inp.Val)
				}
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				f.VisitNodeArgs(nd, func(vp *uint16) { chk(*vp) })
			}
			if directExtUse {
				break
			}
		}
		if directExtUse {
			continue
		}

		// Clone natBlks into loopF (invCond == 0); keep original natBlks as loopT (invCond != 0).
		blkMap := SlabMake[uint16](f.TmpSlab, nBlks)
		for i := range blkMap {
			blkMap[i] = NoBlock
		}
		origNodeCnt := len(f.Nodes)
		nodeMap := SlabMake[uint16](f.TmpSlab, origNodeCnt)
		for i := range nodeMap {
			nodeMap[i] = NoVal
		}
		for _, bid := range natBlks {
			newBID := uint16(len(f.Blocks))
			blkMap[bid] = newBID
			ob := f.Blocks[bid]
			f.AppendBlock(Block{
				ID:           newBID,
				LoopDepth:    ob.LoopDepth,
				IsLoopHdr:    ob.IsLoopHdr,
				Unrolled:     ob.Unrolled,
				Term:         ob.Term,
				TermCond:     ob.TermCond,
				TermTrapCode: ob.TermTrapCode,
				Succ0:        ob.Succ0,
				Succ1:        ob.Succ1,
			})
		}
		// Clone Phis first so nodeMap has all Phi IDs before cloning body nodes.
		for _, bid := range natBlks {
			newBID := blkMap[bid]
			for _, pnid := range f.Blocks[bid].Phis {
				pn := f.Nodes[pnid]
				if pn.Dead || pn.Op != OpPhi {
					continue
				}
				opd := f.Phis[pn.Arg0]
				newPhiIdx := uint16(len(f.Phis))
				inStart := uint32(len(f.PhiInputs))
				for k := uint16(0); k < opd.InCount; k++ {
					f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, f.PhiInputs[opd.InStart+uint32(k)])
				}
				newPID := uint16(len(f.Nodes))
				pn.Arg0 = newPhiIdx
				pn.Block = newBID
				pn.PhysReg = RegNone
				pn.HomeSlot = NoSlot
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, pn)
				f.Phis = SlabAppendOne(f.Slab, f.Phis, PhiDesc{
					ValID: newPID, Local: opd.Local, Typ: opd.Typ, Block: newBID,
					InStart: inStart, InCount: opd.InCount, InCap: opd.InCount,
				})
				f.Blocks[newBID].Phis = SlabAppendOne(f.Slab, f.Blocks[newBID].Phis, newPID)
				nodeMap[pnid] = newPID
			}
		}
		// Clone body nodes.
		for _, bid := range natBlks {
			newBID := blkMap[bid]
			for _, nid := range f.Blocks[bid].Nodes {
				nd := f.Nodes[nid]
				if nd.Dead {
					continue
				}
				newNID := uint16(len(f.Nodes))
				nd.Block = newBID
				nd.PhysReg = RegNone
				nd.HomeSlot = NoSlot
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, nd)
				f.Blocks[newBID].Nodes = SlabAppendOne(f.Slab, f.Blocks[newBID].Nodes, newNID)
				nodeMap[nid] = newNID
			}
		}
		remapV := func(v uint16) uint16 {
			if v != NoVal && int(v) < origNodeCnt && nodeMap[v] != NoVal {
				return nodeMap[v]
			}
			return v
		}
		remapB := func(b uint16) uint16 {
			if b != NoBlock && int(b) < nBlks && blkMap[b] != NoBlock {
				return blkMap[b]
			}
			return b
		}
		// Fix up operands, Phis, Preds, Succs in cloned blocks AND specialize invCond!
		for _, bid := range natBlks {
			newBID := blkMap[bid]
			nb := &f.Blocks[newBID]
			nb.Succ0 = remapB(nb.Succ0)
			nb.Succ1 = remapB(nb.Succ1)
			nb.TermCond = remapV(nb.TermCond)
			for _, pr := range f.Blocks[bid].Preds {
				if bid == hdrID && pr == preID {
					nb.Preds = SlabAppendOne(f.Slab, nb.Preds, preID)
				} else {
					nb.Preds = SlabAppendOne(f.Slab, nb.Preds, remapB(pr))
				}
			}
			for _, pnid := range nb.Phis {
				pd := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					inp := &f.PhiInputs[pd.InStart+uint32(k)]
					if !(bid == hdrID && inp.Pred == preID) {
						inp.Pred = remapB(inp.Pred)
					}
					inp.Val = remapV(inp.Val)
				}
			}
			for _, nid := range nb.Nodes {
				nd := &f.Nodes[nid]
				f.VisitNodeArgs(nd, func(vp *uint16) { *vp = remapV(*vp) })
				if nd.Op == OpSelect && nd.Arg2 == invCond {
					nd.Op = OpCopy
					nd.Arg0 = nd.Arg1
					nd.Arg1 = NoVal
					nd.Arg2 = NoVal
				}
			}
			if nb.Term == TermBranch && nb.TermCond == invCond {
				nb.Term = TermJump
				nb.TermCond = NoVal
				nb.Succ0 = nb.Succ1
				nb.Succ1 = NoBlock
			}
			// Specialize original block for invCond != 0 (loopT).
			ob := &f.Blocks[bid]
			for _, nid := range ob.Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && nd.Op == OpSelect && nd.Arg2 == invCond {
					nd.Op = OpCopy
					nd.Arg1 = NoVal
					nd.Arg2 = NoVal
				}
			}
			if ob.Term == TermBranch && ob.TermCond == invCond {
				ob.Term = TermJump
				ob.TermCond = NoVal
				ob.Succ1 = NoBlock
			}
		}
		// Update exit blocks' Preds and Phis for edges from cloned loop blocks.
		for ei := 0; ei < nExits; ei++ {
			eb := &f.Blocks[exitBlks[ei]]
			origPreds := eb.Preds
			for _, pr := range origPreds {
				if int(pr) < nBlks && inLoopEpoch[pr] == curEpoch {
					eb.Preds = SlabAppendOne(f.Slab, eb.Preds, blkMap[pr])
				}
			}
			for _, pnid := range eb.Phis {
				pn := &f.Nodes[pnid]
				if pn.Dead || pn.Op != OpPhi {
					continue
				}
				pd := &f.Phis[pn.Arg0]
				oldCount := pd.InCount
				extraCnt := uint16(0)
				for k := uint16(0); k < oldCount; k++ {
					inp := f.PhiInputs[pd.InStart+uint32(k)]
					if int(inp.Pred) < nBlks && inLoopEpoch[inp.Pred] == curEpoch {
						extraCnt++
					}
				}
				if extraCnt == 0 {
					continue
				}
				newStart := uint32(len(f.PhiInputs))
				for k := uint16(0); k < oldCount; k++ {
					f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, f.PhiInputs[pd.InStart+uint32(k)])
				}
				for k := uint16(0); k < oldCount; k++ {
					inp := f.PhiInputs[pd.InStart+uint32(k)]
					if int(inp.Pred) < nBlks && inLoopEpoch[inp.Pred] == curEpoch {
						f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, PhiInput{
							Pred: blkMap[inp.Pred],
							Val:  remapV(inp.Val),
						})
					}
				}
				pd.InStart = newStart
				pd.InCount = oldCount + extraCnt
				pd.InCap = pd.InCount
			}
		}
		// Wire preheader branch: invCond ? hdrID : hdrCloneID.
		pre = &f.Blocks[preID]
		pre.Term = TermBranch
		pre.TermCond = invCond
		pre.Succ0 = hdrID
		pre.Succ1 = blkMap[hdrID]

		touched[preID] = true
		for _, bid := range natBlks {
			touched[bid] = true
		}
		for ei := 0; ei < nExits; ei++ {
			if int(exitBlks[ei]) < nBlks {
				touched[exitBlks[ei]] = true
			}
		}
		unswitches++
	}

	if unswitches > 0 {
		f.ComputeRPO()
		f.rebuildPredsAndPrunePhis()
		f.mergeSinglePredBlocks()
		f.ComputeRPO()
		return true
	}
	return false
}

// versionCountedLoopTrapGuards versions compact counted inner loops whose only
// internal branches guard against cold traps on linear IV bounds checks
// (e.g. Rust/Zig/Go/MoonBit/D/Odin/Pascal/Swift slice indexing `i >=u len` or
// `(i + k) >=u len` inside `for i = init; i < lim; i++`).
//
// When a preheader check proves every iteration is in-bounds (zero traps
// possible), control enters a single-block trap-free fast loop clone eligible
// for host-pointer promotion, NEON/AVX2 vectorization, 4x dynamic unrolling,
// and SLP; otherwise control enters the unmodified slow loop so any trap fires
// at the exact iteration with identical side effects.
//
//go:noinline
func (f *zRareFunc) versionCountedLoopTrapGuards() bool {
	if !f.HasAnyLoop || len(f.Blocks) < 4 || len(f.Blocks) >= MaxBlocks-24 || len(f.Nodes) >= MaxNodes-256 || len(f.Phis) >= 65000 {
		return false
	}
	nBlks := len(f.Blocks)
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
		if int(a) >= nBlks || int(b) >= nBlks {
			return false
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

	isColdTrapBlk := func(bid uint16) bool {
		if bid == NoBlock || int(bid) >= nBlks {
			return false
		}
		b := &f.Blocks[bid]
		if b.Term == TermTrap {
			return true
		}
		if b.Term == TermJump && b.Succ0 != NoBlock && int(b.Succ0) < nBlks && f.Blocks[b.Succ0].Term == TermTrap {
			return true
		}
		return false
	}
	isConstU32 := func(v uint16) (uint32, bool) {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return 0, false
		}
		nd := &f.Nodes[v]
		if !nd.Dead && nd.Op == OpConstI32 {
			return uint32(nd.Imm64), true
		}
		return 0, false
	}
	unwrapEqz := func(v uint16, wantTrue bool) (uint16, bool) {
		for depth := 0; depth < 4 && v != NoVal && int(v) < len(f.Nodes); depth++ {
			nd := &f.Nodes[v]
			if nd.Dead || nd.Op != OpI32Eqz || nd.Arg0 == NoVal {
				break
			}
			v = nd.Arg0
			wantTrue = !wantTrue
		}
		return v, wantTrue
	}

	inLoopEpoch := SlabMake[uint32](f.TmpSlab, nBlks)
	var curEpoch uint32
	touched := SlabMake[bool](f.TmpSlab, nBlks)
	origRPO := SlabMakeNoZero[uint16](f.TmpSlab, len(f.RPO))
	copy(origRPO, f.RPO)

	versioned := 0
	const maxVersions = 8

	for _, hdrID := range origRPO {
		if versioned >= maxVersions || len(f.Blocks) >= MaxBlocks-24 || len(f.Nodes) >= MaxNodes-256 || len(f.Phis) >= 65000 {
			break
		}
		if int(hdrID) >= nBlks || touched[hdrID] {
			continue
		}
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || len(hdr.Preds) != 2 || len(hdr.Phis) == 0 || len(hdr.Phis) > 12 {
			continue
		}
		var preID, latchID uint16 = NoBlock, NoBlock
		p0, p1 := hdr.Preds[0], hdr.Preds[1]
		if int(p0) < nBlks && int(p1) < nBlks && rpoIdx[p0] >= 0 && rpoIdx[p1] >= 0 {
			if dominates(hdrID, p0) && !dominates(hdrID, p1) {
				latchID, preID = p0, p1
			} else if dominates(hdrID, p1) && !dominates(hdrID, p0) {
				latchID, preID = p1, p0
			}
		}
		if preID == NoBlock || latchID == NoBlock || touched[preID] || !dominates(preID, hdrID) {
			continue
		}
		pre := &f.Blocks[preID]
		if pre.Term != TermJump && pre.Term != TermBranch {
			continue
		}
		if pre.Term == TermBranch && pre.Succ0 == pre.Succ1 {
			continue
		}

		// Walk the linear chain hdrID = chain[0] -> chain[1] -> ... -> chain[k-1] = latchID
		// where every intermediate block either jumps to chain[j+1] or branches between
		// chain[j+1] and a cold trap block outside the loop.
		var chain [6]uint16
		var trapConds [6]uint16
		var trapOnTrue [6]bool
		var trapBlks [6]uint16
		nChain := 0
		nTraps := 0
		curEpoch++
		cur := hdrID
		okChain := true
		for {
			if nChain >= len(chain) || int(cur) >= nBlks || touched[cur] {
				okChain = false
				break
			}
			b := &f.Blocks[cur]
			if b.LoopDepth != hdr.LoopDepth || (cur != hdrID && (b.IsLoopHdr || len(b.Phis) != 0 || len(b.Preds) != 1 || b.Preds[0] != chain[nChain-1])) {
				okChain = false
				break
			}
			chain[nChain] = cur
			inLoopEpoch[cur] = curEpoch
			nChain++
			if cur == latchID {
				break
			}
			switch b.Term {
			case TermJump:
				if b.Succ0 == NoBlock || b.Succ0 == hdrID || (int(b.Succ0) < nBlks && inLoopEpoch[b.Succ0] == curEpoch) {
					okChain = false
				} else {
					cur = b.Succ0
				}
			case TermBranch:
				if b.TermOvf || b.TermCond == NoVal || b.Succ0 == NoBlock || b.Succ1 == NoBlock || b.Succ0 == b.Succ1 {
					okChain = false
					break
				}
				t0 := isColdTrapBlk(b.Succ0)
				t1 := isColdTrapBlk(b.Succ1)
				if t0 == t1 {
					okChain = false
					break
				}
				var nextB, trapB uint16
				var onTrue bool
				if t0 {
					trapB, nextB, onTrue = b.Succ0, b.Succ1, true
				} else {
					trapB, nextB, onTrue = b.Succ1, b.Succ0, false
				}
				if nextB == hdrID || (int(nextB) < nBlks && inLoopEpoch[nextB] == curEpoch) {
					okChain = false
					break
				}
				trapConds[nTraps] = b.TermCond
				trapOnTrue[nTraps] = onTrue
				trapBlks[nTraps] = trapB
				nTraps++
				cur = nextB
			default:
				okChain = false
			}
			if !okChain {
				break
			}
		}
		if !okChain || nChain == 0 || (nChain > 1 && nTraps == 0) {
			continue
		}

		// Latch must branch back to hdrID and exit to a single non-loop exitBlk.
		lb := &f.Blocks[latchID]
		if lb.Term != TermBranch || lb.TermOvf || lb.TermCond == NoVal || lb.Succ0 == NoBlock || lb.Succ1 == NoBlock || lb.Succ0 == lb.Succ1 {
			continue
		}
		var exitBlk uint16 = NoBlock
		latchLoopOnTrue := false
		if lb.Succ0 == hdrID && (int(lb.Succ1) >= nBlks || inLoopEpoch[lb.Succ1] != curEpoch) {
			exitBlk = lb.Succ1
			latchLoopOnTrue = true
		} else if lb.Succ1 == hdrID && (int(lb.Succ0) >= nBlks || inLoopEpoch[lb.Succ0] != curEpoch) {
			exitBlk = lb.Succ0
			latchLoopOnTrue = false
		}
		if exitBlk == NoBlock || int(exitBlk) >= nBlks || touched[exitBlk] {
			continue
		}

		// Require compact, call-free body inside chain.
		liveOps := 0
		hasGCV6BC := false
		okBody := true
		for ci := 0; ci < nChain; ci++ {
			b := &f.Blocks[chain[ci]]
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				switch nd.Op {
				case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpMemGrow, OpGCV6StructAlloc, OpGCV6ArrayAlloc, OpGCV6AsNonNull, OpGCV6RefCast:
					okBody = false
				case OpGCV6BoundsCheck:
					hasGCV6BC = true
				}
				if !okBody {
					break
				}
				if !nd.Op.IsConst() {
					liveOps++
					if liveOps > 80 {
						okBody = false
						break
					}
				}
			}
			if !okBody {
				break
			}
		}
		if !okBody || (nTraps == 0 && !hasGCV6BC) {
			continue
		}

		isLoopInv := func(v uint16) bool {
			if v == NoVal || int(v) >= len(f.Nodes) {
				return false
			}
			nd := &f.Nodes[v]
			if nd.Dead {
				return false
			}
			if nd.Op.IsConst() || nd.Op == OpParam {
				return true
			}
			return int(nd.Block) < nBlks && inLoopEpoch[nd.Block] != curEpoch && dominates(nd.Block, preID)
		}

		// Find a positive constant-step linear i32 IV matching latch's loop-back condition:
		//   kind=1: iNext != lim (step == 1 only)
		//   kind=2: iNext <u lim (1 <= step <= 64)
		//   kind=3: iNext <s lim (1 <= step <= 64)
		var ivPhi, ivInit, ivLim uint16 = NoVal, NoVal, NoVal
		var ivStep uint32
		ivKind := 0
		ivInitZero := false
		for _, pnid := range hdr.Phis {
			pnd := &f.Nodes[pnid]
			if pnd.Dead || pnd.Op != OpPhi || pnd.Typ != MtI32 {
				continue
			}
			pd := &f.Phis[pnd.Arg0]
			if pd.InCount != 2 {
				continue
			}
			var initV, backV uint16 = NoVal, NoVal
			for k := uint16(0); k < pd.InCount; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred == preID {
					initV = inp.Val
				} else if inp.Pred == latchID {
					backV = inp.Val
				}
			}
			if !isLoopInv(initV) || backV == NoVal || int(backV) >= len(f.Nodes) {
				continue
			}
			bn := &f.Nodes[backV]
			if bn.Dead || bn.Op != OpI32Add {
				continue
			}
			var candStep uint32
			if bn.Arg0 == pnid {
				if c, ok := isConstU32(bn.Arg1); ok && c >= 1 && c <= 64 {
					candStep = c
				}
			} else if bn.Arg1 == pnid {
				if c, ok := isConstU32(bn.Arg0); ok && c >= 1 && c <= 64 {
					candStep = c
				}
			}
			if candStep == 0 {
				continue
			}
			cv, wantT := unwrapEqz(lb.TermCond, latchLoopOnTrue)
			if cv == NoVal || int(cv) >= len(f.Nodes) {
				continue
			}
			cn := &f.Nodes[cv]
			if cn.Dead {
				continue
			}
			op := cn.Op
			a0, a1 := cn.Arg0, cn.Arg1
			if !wantT {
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
					continue
				}
			}
			var candLim uint16 = NoVal
			candKind := 0
			switch op {
			case OpI32Ne:
				if candStep == 1 {
					if a0 == backV {
						candLim, candKind = a1, 1
					} else if a1 == backV {
						candLim, candKind = a0, 1
					}
				}
			case OpI32LtU:
				if a0 == backV {
					candLim, candKind = a1, 2
				}
			case OpI32GtU:
				if a1 == backV {
					candLim, candKind = a0, 2
				}
			case OpI32LtS:
				if a0 == backV {
					candLim, candKind = a1, 3
				}
			case OpI32GtS:
				if a1 == backV {
					candLim, candKind = a0, 3
				}
			}
			if candLim != NoVal && isLoopInv(candLim) {
				ivPhi, ivInit, ivLim, ivKind, ivStep = pnid, initV, candLim, candKind, candStep
				if c, ok := isConstU32(initV); ok && c == 0 {
					ivInitZero = true
				}
				break
			}
		}
		if ivPhi == NoVal {
			continue
		}

		// Match every trap branch condition (and any OpGCV6BoundsCheck nodes) into
		// sufficient preheader upper-bound requirements: (iv + offVal) <u bound.
		type boundReq struct {
			bound  uint16
			offVal uint16 // NoVal = 0, else loop-invariant i32 offset node
			signed bool   // also require bound >s 0 (for signed `<s bound`)
		}
		var reqs [8]boundReq
		nReqs := 0
		needNonNeg := ivKind == 3
		addReq := func(bound uint16, offVal uint16, signed bool) bool {
			for i := 0; i < nReqs; i++ {
				if reqs[i].bound == bound && reqs[i].offVal == offVal {
					if signed {
						reqs[i].signed = true
					}
					return true
				}
			}
			if nReqs >= len(reqs) {
				return false
			}
			reqs[nReqs] = boundReq{bound: bound, offVal: offVal, signed: signed}
			nReqs++
			return true
		}
		matchIVPlusInv := func(v uint16) (uint16, bool) {
			if v == ivPhi {
				return NoVal, true
			}
			if v == NoVal || int(v) >= len(f.Nodes) {
				return NoVal, false
			}
			nd := &f.Nodes[v]
			if !nd.Dead && nd.Op == OpI32Add {
				if nd.Arg0 == ivPhi && isLoopInv(nd.Arg1) {
					if c, ok := isConstU32(nd.Arg1); ok && c == 0 {
						return NoVal, true
					}
					return nd.Arg1, true
				}
				if nd.Arg1 == ivPhi && isLoopInv(nd.Arg0) {
					if c, ok := isConstU32(nd.Arg0); ok && c == 0 {
						return NoVal, true
					}
					return nd.Arg0, true
				}
			}
			return NoVal, false
		}
		// matchTrapFalse proves that `cond == trapTrue` is FALSE on every iteration
		// whenever all recorded `reqs` hold (and `ivInit <u ivLim`, plus `needNonNeg` if set).
		var matchTrapFalse func(cond uint16, trapTrue bool, depth int) bool
		matchTrapFalse = func(cond uint16, trapTrue bool, depth int) bool {
			if depth <= 0 || cond == NoVal || int(cond) >= len(f.Nodes) {
				return false
			}
			cond, trapTrue = unwrapEqz(cond, trapTrue)
			if cond == NoVal || int(cond) >= len(f.Nodes) {
				return false
			}
			cn := &f.Nodes[cond]
			if cn.Dead {
				return false
			}
			// Trap when (A || B) is true -> need BOTH A and B false!
			if trapTrue && cn.Op == OpI32Or {
				return matchTrapFalse(cn.Arg0, true, depth-1) && matchTrapFalse(cn.Arg1, true, depth-1)
			}
			// Trap when (A && B) is false -> i.e., !A || !B -> need BOTH A and B true!
			if !trapTrue && cn.Op == OpI32And {
				return matchTrapFalse(cn.Arg0, false, depth-1) && matchTrapFalse(cn.Arg1, false, depth-1)
			}
			op := cn.Op
			a0, a1 := cn.Arg0, cn.Arg1
			if !trapTrue {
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
					return false
				}
			}
			// Now `op(a0, a1)` is the TRAP condition (must be proven FALSE for all iterations).
			switch op {
			case OpI32GeU: // trap if a0 >=u a1 -> safe if a0 <u a1
				if offV, ok := matchIVPlusInv(a0); ok && isLoopInv(a1) {
					return addReq(a1, offV, false)
				}
			case OpI32LeU: // trap if a0 <=u a1 -> safe if a1 <u a0
				if offV, ok := matchIVPlusInv(a1); ok && isLoopInv(a0) {
					return addReq(a0, offV, false)
				}
			case OpI32Eq: // trap if a0 == a1 -> safe if a0 <u a1 (so a0 != a1)
				if offV, ok := matchIVPlusInv(a0); ok && isLoopInv(a1) {
					return addReq(a1, offV, false)
				}
				if offV, ok := matchIVPlusInv(a1); ok && isLoopInv(a0) {
					return addReq(a0, offV, false)
				}
			case OpI32GeS: // trap if a0 >=s a1 -> safe if 0 <= a0 <u a1 <= 0x7fffffff
				if offV, ok := matchIVPlusInv(a0); ok && isLoopInv(a1) {
					needNonNeg = true
					return addReq(a1, offV, true)
				}
			case OpI32LeS: // trap if a0 <=s a1 -> safe if 0 <= a1 <u a0 <= 0x7fffffff
				if offV, ok := matchIVPlusInv(a1); ok && isLoopInv(a0) {
					needNonNeg = true
					return addReq(a0, offV, true)
				}
			case OpI32LtS: // trap if iv <s 0 -> safe if 0 <= iv <u lim <= 0x7fffffff
				if offV, ok := matchIVPlusInv(a0); ok && offV == NoVal {
					if c, okC := isConstU32(a1); okC && c == 0 {
						needNonNeg = true
						return true
					}
				}
			case OpI32GtS: // trap if 0 >s iv
				if offV, ok := matchIVPlusInv(a1); ok && offV == NoVal {
					if c, okC := isConstU32(a0); okC && c == 0 {
						needNonNeg = true
						return true
					}
				}
			}
			return false
		}

		allMatched := true
		for ti := 0; ti < nTraps; ti++ {
			if !matchTrapFalse(trapConds[ti], trapOnTrue[ti], 3) {
				allMatched = false
				break
			}
		}
		if !allMatched {
			continue
		}
		// Also match any OpGCV6BoundsCheck(idx, arrLen) inside chain so fastID drops them!
		var matchedGC [16]uint16
		nMatchedGC := 0
		if hasGCV6BC {
			for ci := 0; ci < nChain; ci++ {
				for _, nid := range f.Blocks[chain[ci]].Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead || nd.Op != OpGCV6BoundsCheck || nMatchedGC >= len(matchedGC) {
						continue
					}
					if offV, ok := matchIVPlusInv(nd.Arg0); ok && isLoopInv(nd.Arg1) {
						if addReq(nd.Arg1, offV, false) {
							matchedGC[nMatchedGC] = nid
							nMatchedGC++
						}
					}
				}
			}
		}
		if nTraps == 0 && nMatchedGC == 0 {
			continue
		}

		// Check external uses of loop-defined values:
		// Only allow uses inside trapBlks (only reachable from slow loop),
		// inside exitBlk.Phis (from latchID), or in blocks dominated by exitBlk
		// when exitBlk's sole predecessor is latchID (so mergeExit dominates them).
		isTrapBlk := func(bid uint16) bool {
			for ti := 0; ti < nTraps; ti++ {
				tb := trapBlks[ti]
				if bid == tb {
					return true
				}
				if int(tb) < nBlks && f.Blocks[tb].Term == TermJump && f.Blocks[tb].Succ0 == bid {
					return true
				}
			}
			return false
		}
		origNodeCnt := len(f.Nodes)
		liveOut := SlabCap[uint16](f.TmpSlab, 8)
		seenLiveOut := SlabMake[bool](f.TmpSlab, origNodeCnt)
		badExtUse := false
		soleExitPred := len(f.Blocks[exitBlk].Preds) == 1 && f.Blocks[exitBlk].Preds[0] == latchID
		recordExt := func(v uint16, useBlk uint16) {
			if v == NoVal || int(v) >= origNodeCnt {
				return
			}
			vb := f.Nodes[v].Block
			if int(vb) >= nBlks || inLoopEpoch[vb] != curEpoch {
				return
			}
			if !soleExitPred || !dominates(exitBlk, useBlk) {
				badExtUse = true
				return
			}
			if !seenLiveOut[v] {
				seenLiveOut[v] = true
				liveOut = SlabAppendOne(f.TmpSlab, liveOut, v)
			}
		}
		for _, bid := range f.RPO {
			if int(bid) < nBlks && inLoopEpoch[bid] == curEpoch {
				continue
			}
			if isTrapBlk(bid) {
				continue
			}
			b := &f.Blocks[bid]
			recordExt(b.TermCond, bid)
			for _, pnid := range b.Phis {
				pn := &f.Nodes[pnid]
				if pn.Dead || pn.Op != OpPhi {
					continue
				}
				pd := &f.Phis[pn.Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					inp := f.PhiInputs[pd.InStart+uint32(k)]
					if bid == exitBlk && inp.Pred == latchID {
						if inp.Val != NoVal && int(inp.Val) < origNodeCnt {
							vb := f.Nodes[inp.Val].Block
							if int(vb) < nBlks && inLoopEpoch[vb] == curEpoch && !seenLiveOut[inp.Val] {
								seenLiveOut[inp.Val] = true
								liveOut = SlabAppendOne(f.TmpSlab, liveOut, inp.Val)
							}
						}
						continue
					}
					if int(inp.Pred) < nBlks && inLoopEpoch[inp.Pred] == curEpoch {
						badExtUse = true
						break
					}
					recordExt(inp.Val, bid)
				}
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				f.VisitNodeArgs(nd, func(vp *uint16) { recordExt(*vp, bid) })
			}
			if badExtUse {
				break
			}
		}
		if badExtUse || len(liveOut) > 12 {
			continue
		}

		// Create 3 new blocks: guardBlk (preID -> fastHdr / hdrID), fastHdr (1-block fast loop),
		// and mergeExit (latchID / fastHdr -> exitBlk).
		guardID := uint16(len(f.Blocks))
		f.AppendBlock(Block{
			ID:        guardID,
			LoopDepth: f.Blocks[preID].LoopDepth,
			Term:      TermBranch,
		})
		fastID := uint16(len(f.Blocks))
		f.AppendBlock(Block{
			ID:        fastID,
			LoopDepth: hdr.LoopDepth,
			IsLoopHdr: true,
			Unrolled:  hdr.Unrolled,
			Term:      TermBranch,
		})
		mergeID := uint16(len(f.Blocks))
		f.AppendBlock(Block{
			ID:        mergeID,
			LoopDepth: f.Blocks[exitBlk].LoopDepth,
			Term:      TermJump,
			Succ0:     exitBlk,
			Succ1:     NoBlock,
		})

		emitGuardNode := func(nd Node) uint16 {
			nid := uint16(len(f.Nodes))
			nd.Block = guardID
			nd.PhysReg = RegNone
			nd.HomeSlot = NoSlot
			f.Nodes = SlabAppendOne(f.Slab, f.Nodes, nd)
			f.Blocks[guardID].Nodes = SlabAppendOne(f.Slab, f.Blocks[guardID].Nodes, nid)
			return nid
		}
		emitGuardConst := func(v uint32) uint16 {
			return emitGuardNode(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(v), Remat: true})
		}
		var guardCond uint16 = NoVal
		andGuard := func(c uint16) {
			if guardCond == NoVal {
				guardCond = c
			} else {
				guardCond = emitGuardNode(Node{Op: OpI32And, Typ: MtI32, Arg0: guardCond, Arg1: c})
			}
		}

		// 1. Entry range guard: ivInit <u ivLim (and if signed/needNonNeg: ivLim >s 0 && ivInit >=s 0).
		if ivInitZero {
			c0 := emitGuardConst(0)
			if needNonNeg {
				andGuard(emitGuardNode(Node{Op: OpI32GtS, Typ: MtI32, Arg0: ivLim, Arg1: c0}))
			} else {
				andGuard(emitGuardNode(Node{Op: OpI32Ne, Typ: MtI32, Arg0: ivLim, Arg1: c0}))
			}
		} else {
			andGuard(emitGuardNode(Node{Op: OpI32LtU, Typ: MtI32, Arg0: ivInit, Arg1: ivLim}))
			if needNonNeg {
				c0 := emitGuardConst(0)
				andGuard(emitGuardNode(Node{Op: OpI32GeS, Typ: MtI32, Arg0: ivInit, Arg1: c0}))
				andGuard(emitGuardNode(Node{Op: OpI32GtS, Typ: MtI32, Arg0: ivLim, Arg1: c0}))
			}
		}
		if ivStep > 1 {
			maxLim := uint32(0xFFFFFFFF) - ivStep
			if needNonNeg {
				maxLim = uint32(0x7FFFFFFF) - ivStep
			}
			cMax := emitGuardConst(maxLim)
			andGuard(emitGuardNode(Node{Op: OpI32LeU, Typ: MtI32, Arg0: ivLim, Arg1: cMax}))
		}
		// 2. Bounds guards: for each (bound, offVal, signed):
		//   if offVal == NoVal: ivLim <=u bound (and if signed: bound >s 0)
		//   if offVal != NoVal: bound >=u offVal && ivLim <=u (bound - offVal) (and if signed: bound >s 0)
		for ri := 0; ri < nReqs; ri++ {
			r := reqs[ri]
			if r.signed {
				c0 := emitGuardConst(0)
				andGuard(emitGuardNode(Node{Op: OpI32GtS, Typ: MtI32, Arg0: r.bound, Arg1: c0}))
			}
			if r.offVal == NoVal {
				andGuard(emitGuardNode(Node{Op: OpI32LeU, Typ: MtI32, Arg0: ivLim, Arg1: r.bound}))
			} else {
				andGuard(emitGuardNode(Node{Op: OpI32GeU, Typ: MtI32, Arg0: r.bound, Arg1: r.offVal}))
				adj := emitGuardNode(Node{Op: OpI32Sub, Typ: MtI32, Arg0: r.bound, Arg1: r.offVal})
				andGuard(emitGuardNode(Node{Op: OpI32LeU, Typ: MtI32, Arg0: ivLim, Arg1: adj}))
			}
		}
		f.Blocks[guardID].TermCond = guardCond
		f.Blocks[guardID].Succ0 = fastID
		f.Blocks[guardID].Succ1 = hdrID
		f.Blocks[guardID].Preds = SlabAppendOne(f.Slab, f.Blocks[guardID].Preds, preID)

		// Redirect preID -> hdrID edge to preID -> guardID, and update hdrID Preds/Phis.
		pre = &f.Blocks[preID]
		if pre.Succ0 == hdrID {
			pre.Succ0 = guardID
		}
		if pre.Succ1 == hdrID {
			pre.Succ1 = guardID
		}
		hdr = &f.Blocks[hdrID]
		for i, pr := range hdr.Preds {
			if pr == preID {
				hdr.Preds[i] = guardID
			}
		}
		for _, pnid := range hdr.Phis {
			pn := &f.Nodes[pnid]
			if pn.Dead || pn.Op != OpPhi {
				continue
			}
			pd := &f.Phis[pn.Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				inp := &f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred == preID {
					inp.Pred = guardID
				}
			}
		}

		// Clone hdr.Phis and chain[0..nChain-1] body nodes into single block fastID!
		nodeMap := SlabMake[uint16](f.TmpSlab, origNodeCnt)
		for i := range nodeMap {
			nodeMap[i] = NoVal
		}
		for _, pnid := range f.Blocks[hdrID].Phis {
			pn := f.Nodes[pnid]
			if pn.Dead || pn.Op != OpPhi {
				continue
			}
			opd := f.Phis[pn.Arg0]
			newPhiIdx := uint16(len(f.Phis))
			inStart := uint32(len(f.PhiInputs))
			for k := uint16(0); k < opd.InCount; k++ {
				inp := f.PhiInputs[opd.InStart+uint32(k)]
				if inp.Pred == latchID {
					inp.Pred = fastID
				}
				f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, inp)
			}
			newPID := uint16(len(f.Nodes))
			pn.Arg0 = newPhiIdx
			pn.Block = fastID
			pn.PhysReg = RegNone
			pn.HomeSlot = NoSlot
			f.Nodes = SlabAppendOne(f.Slab, f.Nodes, pn)
			f.Phis = SlabAppendOne(f.Slab, f.Phis, PhiDesc{
				ValID: newPID, Local: opd.Local, Typ: opd.Typ, Block: fastID,
				InStart: inStart, InCount: opd.InCount, InCap: opd.InCount,
			})
			f.Blocks[fastID].Phis = SlabAppendOne(f.Slab, f.Blocks[fastID].Phis, newPID)
			nodeMap[pnid] = newPID
		}
		for ci := 0; ci < nChain; ci++ {
			bid := chain[ci]
			for _, nid := range f.Blocks[bid].Nodes {
				nd := f.Nodes[nid]
				if nd.Dead {
					continue
				}
				if nMatchedGC > 0 && nd.Op == OpGCV6BoundsCheck {
					skip := false
					for gi := 0; gi < nMatchedGC; gi++ {
						if matchedGC[gi] == nid {
							skip = true
							break
						}
					}
					if skip {
						continue
					}
				}
				newNID := uint16(len(f.Nodes))
				nd.Block = fastID
				nd.PhysReg = RegNone
				nd.HomeSlot = NoSlot
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, nd)
				f.Blocks[fastID].Nodes = SlabAppendOne(f.Slab, f.Blocks[fastID].Nodes, newNID)
				nodeMap[nid] = newNID
			}
		}
		remapV := func(v uint16) uint16 {
			if v != NoVal && int(v) < origNodeCnt && nodeMap[v] != NoVal {
				return nodeMap[v]
			}
			return v
		}
		fb := &f.Blocks[fastID]
		fb.Preds = SlabAppendOne(f.Slab, fb.Preds, guardID)
		fb.Preds = SlabAppendOne(f.Slab, fb.Preds, fastID)
		for _, pnid := range fb.Phis {
			pd := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				inp := &f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred == fastID {
					inp.Val = remapV(inp.Val)
				}
			}
		}
		for _, nid := range fb.Nodes {
			nd := &f.Nodes[nid]
			f.VisitNodeArgs(nd, func(vp *uint16) { *vp = remapV(*vp) })
		}
		fb.TermCond = remapV(f.Blocks[latchID].TermCond)
		if latchLoopOnTrue {
			fb.Succ0 = fastID
			fb.Succ1 = mergeID
		} else {
			fb.Succ0 = mergeID
			fb.Succ1 = fastID
		}

		// Redirect latchID's exit edge from exitBlk -> mergeID.
		lb = &f.Blocks[latchID]
		if latchLoopOnTrue {
			lb.Succ1 = mergeID
		} else {
			lb.Succ0 = mergeID
		}
		mb := &f.Blocks[mergeID]
		mb.Preds = SlabAppendOne(f.Slab, mb.Preds, latchID)
		mb.Preds = SlabAppendOne(f.Slab, mb.Preds, fastID)

		// Emit merge Phis in mergeID for every live-out loop value.
		mergeMap := SlabMake[uint16](f.TmpSlab, origNodeCnt)
		for i := range mergeMap {
			mergeMap[i] = NoVal
		}
		for _, lv := range liveOut {
			newPhiIdx := uint16(len(f.Phis))
			inStart := uint32(len(f.PhiInputs))
			f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, PhiInput{Pred: latchID, Val: lv})
			f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, PhiInput{Pred: fastID, Val: remapV(lv)})
			newPID := uint16(len(f.Nodes))
			typ := f.Nodes[lv].Typ
			f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
				Op: OpPhi, Typ: typ, Arg0: newPhiIdx, Block: mergeID,
				PhysReg: RegNone, HomeSlot: NoSlot,
			})
			f.Phis = SlabAppendOne(f.Slab, f.Phis, PhiDesc{
				ValID: newPID, Local: 0xFFFF, Typ: typ, Block: mergeID,
				InStart: inStart, InCount: 2, InCap: 2,
			})
			f.Blocks[mergeID].Phis = SlabAppendOne(f.Slab, f.Blocks[mergeID].Phis, newPID)
			mergeMap[lv] = newPID
		}

		// Update exitBlk Preds & Phis and rewrite dominated external uses to mergeMap.
		eb := &f.Blocks[exitBlk]
		for i, pr := range eb.Preds {
			if pr == latchID {
				eb.Preds[i] = mergeID
			}
		}
		for _, pnid := range eb.Phis {
			pn := &f.Nodes[pnid]
			if pn.Dead || pn.Op != OpPhi {
				continue
			}
			pd := &f.Phis[pn.Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				inp := &f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred == latchID {
					inp.Pred = mergeID
					if inp.Val != NoVal && int(inp.Val) < origNodeCnt && mergeMap[inp.Val] != NoVal {
						inp.Val = mergeMap[inp.Val]
					}
				}
			}
		}
		if len(liveOut) > 0 && soleExitPred {
			rewriteV := func(vp *uint16) {
				v := *vp
				if v != NoVal && int(v) < origNodeCnt && mergeMap[v] != NoVal {
					*vp = mergeMap[v]
				}
			}
			for _, bid := range f.RPO {
				if int(bid) < nBlks && inLoopEpoch[bid] == curEpoch {
					continue
				}
				if isTrapBlk(bid) || !dominates(exitBlk, bid) {
					continue
				}
				b := &f.Blocks[bid]
				rewriteV(&b.TermCond)
				for _, pnid := range b.Phis {
					pn := &f.Nodes[pnid]
					if pn.Dead || pn.Op != OpPhi {
						continue
					}
					pd := &f.Phis[pn.Arg0]
					for k := uint16(0); k < pd.InCount; k++ {
						inp := &f.PhiInputs[pd.InStart+uint32(k)]
						if bid == exitBlk && inp.Pred == mergeID {
							continue
						}
						rewriteV(&inp.Val)
					}
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					f.VisitNodeArgs(nd, rewriteV)
				}
			}
		}

		touched[preID] = true
		touched[exitBlk] = true
		for ci := 0; ci < nChain; ci++ {
			touched[chain[ci]] = true
		}
		versioned++
	}

	if versioned > 0 {
		f.ComputeRPO()
		f.rebuildPredsAndPrunePhis()
		f.mergeSinglePredBlocks()
		f.ComputeRPO()
		return true
	}
	return false
}

// ensureLoopPreheaders inserts a dedicated TermJump preheader block on any
// TermBranch -> loopHdr entry edge when loopHdr has a single non-backedge
// predecessor. Guarantees that LICM, divrem hoisting, mul-IV strength
// reduction, host-pointer IV promotion, loop unswitching, idiom recognition,
// dynamic counted loop unrolling, and global scalar promotion can always hoist
// into and split a dedicated preheader.
func (f *zColdFunc) ensureLoopPreheaders() bool {
	if !f.HasAnyLoop || len(f.Blocks) >= MaxBlocks-8 {
		return false
	}
	nBlks := len(f.Blocks)
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	rpoIdx := SlabMakeNoZero[int](f.TmpSlab, nBlks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}
	origRPO := SlabMakeNoZero[uint16](f.TmpSlab, len(f.RPO))
	copy(origRPO, f.RPO)

	changed := false
	for _, hdrID := range origRPO {
		if len(f.Blocks) >= MaxBlocks-8 {
			break
		}
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || len(hdr.Preds) < 2 {
			continue
		}
		hr := rpoIdx[hdrID]
		var entryPreds [8]uint16
		preCount := 0
		backCount := 0
		tooMany := false
		for _, p := range hdr.Preds {
			if int(p) < nBlks && rpoIdx[p] >= 0 && rpoIdx[p] < hr {
				if preCount >= len(entryPreds) {
					tooMany = true
					break
				}
				entryPreds[preCount] = p
				preCount++
			} else {
				backCount++
			}
		}
		if tooMany || preCount == 0 || backCount == 0 {
			continue
		}
		if preCount == 1 {
			preID := entryPreds[0]
			pre := &f.Blocks[preID]
			if pre.Term != TermBranch || pre.Succ0 == pre.Succ1 || (pre.Succ0 != hdrID && pre.Succ1 != hdrID) {
				continue
			}
			phID := uint16(len(f.Blocks))
			f.AppendBlock(Block{
				ID:        phID,
				LoopDepth: pre.LoopDepth,
				Term:      TermJump,
				Succ0:     hdrID,
				Succ1:     NoBlock,
			})
			f.Blocks[phID].Preds = SlabAppendOne(f.Slab, f.Blocks[phID].Preds, preID)
			pre = &f.Blocks[preID]
			if pre.Succ0 == hdrID {
				pre.Succ0 = phID
			} else {
				pre.Succ1 = phID
			}
			hdr = &f.Blocks[hdrID]
			for i, p := range hdr.Preds {
				if p == preID {
					hdr.Preds[i] = phID
				}
			}
			for _, pnid := range hdr.Phis {
				pn := &f.Nodes[pnid]
				if pn.Dead || pn.Op != OpPhi {
					continue
				}
				pd := &f.Phis[pn.Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					inp := &f.PhiInputs[pd.InStart+uint32(k)]
					if inp.Pred == preID {
						inp.Pred = phID
					}
				}
			}
			changed = true
			continue
		}
		// Multi-entry preheader (2..8 forward entry predecessors, e.g. if/else before a loop):
		// merge all forward entry edges into a single dedicated TermJump preheader phID.
		if backCount != 1 || len(hdr.Phis) > 24 || len(f.Nodes)+len(hdr.Phis)+8 >= MaxNodes || len(f.Phis)+len(hdr.Phis) >= 65000 {
			continue
		}
		okMulti := true
		minDepth := f.Blocks[entryPreds[0]].LoopDepth
		for ei := 0; ei < preCount; ei++ {
			pb := &f.Blocks[entryPreds[ei]]
			if pb.Term != TermJump && pb.Term != TermBranch {
				okMulti = false
				break
			}
			if pb.Term == TermBranch && pb.Succ0 == pb.Succ1 {
				okMulti = false
				break
			}
			if pb.LoopDepth < minDepth {
				minDepth = pb.LoopDepth
			}
		}
		if !okMulti {
			continue
		}
		isEntryPred := func(p uint16) bool {
			for ei := 0; ei < preCount; ei++ {
				if entryPreds[ei] == p {
					return true
				}
			}
			return false
		}
		phID := uint16(len(f.Blocks))
		f.AppendBlock(Block{
			ID:        phID,
			LoopDepth: minDepth,
			Term:      TermJump,
			Succ0:     hdrID,
			Succ1:     NoBlock,
		})
		for ei := 0; ei < preCount; ei++ {
			pid := entryPreds[ei]
			f.Blocks[phID].Preds = SlabAppendOne(f.Slab, f.Blocks[phID].Preds, pid)
			pb := &f.Blocks[pid]
			if pb.Succ0 == hdrID {
				pb.Succ0 = phID
			}
			if pb.Succ1 == hdrID {
				pb.Succ1 = phID
			}
		}
		// Rebuild hdr.Preds with phID replacing all entryPreds.
		hdr = &f.Blocks[hdrID]
		var backPred uint16 = NoBlock
		for _, p := range hdr.Preds {
			if !isEntryPred(p) {
				backPred = p
				break
			}
		}
		hdr.Preds = hdr.Preds[:0]
		hdr.Preds = SlabAppendOne(f.Slab, hdr.Preds, phID)
		hdr.Preds = SlabAppendOne(f.Slab, hdr.Preds, backPred)
		// Split entry Phi inputs into phID (reusing single value if all entry inputs match).
		for _, pnid := range hdr.Phis {
			pn := &f.Nodes[pnid]
			if pn.Dead || pn.Op != OpPhi {
				continue
			}
			pd := &f.Phis[pn.Arg0]
			var entryInps [8]PhiInput
			nEnt := 0
			var backVal uint16 = NoVal
			allSame := true
			var firstVal uint16 = NoVal
			for k := uint16(0); k < pd.InCount; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if isEntryPred(inp.Pred) {
					if nEnt == 0 {
						firstVal = inp.Val
					} else if inp.Val != firstVal {
						allSame = false
					}
					if nEnt < len(entryInps) {
						entryInps[nEnt] = inp
						nEnt++
					}
				} else if inp.Pred == backPred {
					backVal = inp.Val
				}
			}
			var phVal uint16 = firstVal
			if !allSame && nEnt > 1 {
				newPhiIdx := uint16(len(f.Phis))
				inStart := uint32(len(f.PhiInputs))
				for k := 0; k < nEnt; k++ {
					f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, entryInps[k])
				}
				newPID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpPhi, Typ: pd.Typ, Arg0: newPhiIdx, Block: phID,
					PhysReg: RegNone, HomeSlot: NoSlot,
					IsGCRef: pn.IsGCRef, RefKind: pn.RefKind,
				})
				f.Phis = SlabAppendOne(f.Slab, f.Phis, PhiDesc{
					ValID: newPID, Local: pd.Local, Typ: pd.Typ, Block: phID,
					InStart: inStart, InCount: uint16(nEnt), InCap: uint16(nEnt),
				})
				f.Blocks[phID].Phis = SlabAppendOne(f.Slab, f.Blocks[phID].Phis, newPID)
				phVal = newPID
			}
			// Rewrite hdr Phi to 2 inputs: (phID: phVal, backPred: backVal).
			pd = &f.Phis[f.Nodes[pnid].Arg0]
			newStart := uint32(len(f.PhiInputs))
			f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, PhiInput{Pred: phID, Val: phVal})
			f.PhiInputs = SlabAppendOne(f.Slab, f.PhiInputs, PhiInput{Pred: backPred, Val: backVal})
			pd.InStart = newStart
			pd.InCount = 2
			pd.InCap = 2
		}
		changed = true
	}
	if changed {
		f.ComputeRPO()
	}
	return changed
}
