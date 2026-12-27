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
			switch nd.Op {
			case OpCall, OpCallIndirect:
				for i := uint16(0); i < nd.Arg1; i++ {
					addUse(f.ExtraArgs[nd.Arg0+i])
				}
			case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
				addUse(nd.Arg0)
				addUse(nd.Arg1)
				addUse(nd.Arg2)
			case OpLoad:
				addUse(nd.Arg0)
				if nd.Sub&MemConstBaseFlag != 0 {
					addUse(nd.Arg2)
				}
			case OpStore:
				addUse(nd.Arg0)
				addUse(nd.Arg1)
				if nd.Sub&MemConstBaseFlag != 0 {
					addUse(nd.Arg2)
				}
			case OpParam, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop:
			default:
				addUse(nd.Arg0)
				if nd.Arg1 != NoVal && nd.Op != OpCopy && nd.Op != OpHostBase && nd.Op != OpGlobalSet && nd.Op != OpSpillGap {
					addUse(nd.Arg1)
				}
			}
		}
		if b.TermCond != NoVal {
			addUse(b.TermCond)
		}
	}

	changed := false
	for _, mID := range f.RPO {
		m := &f.Blocks[mID]
		if m.IsLoopHdr || m.Term != TermBranch || m.TermCond == NoVal ||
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
			tgt.Preds = append(tgt.Preds, predID)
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
			m.Nodes = append([]uint16{phiID}, m.Nodes...)
		} else if p.InCount == 0 {
			condNd.Dead = true
			if invertCond {
				f.Nodes[m.TermCond].Dead = true
			}
			m.Phis = m.Phis[:0]
			m.Term = TermNone
			m.Succ0, m.Succ1 = NoBlock, NoBlock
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
			if b.IsLoopHdr || len(b.Preds) != 1 || b.Preds[0] != aID || hasLivePhi(b) {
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
					a.Nodes = append(a.Nodes, nid)
				}
			}
			b.Nodes = b.Nodes[:0]
			a.Term = b.Term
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
			w := len(b.Nodes)
			var keep []uint16
			for i := len(b.Nodes) - 1; i >= 0; i-- {
				nid := b.Nodes[i]
				nd := &f.Nodes[nid]
				if !nd.Dead && isSinkablePure(nd) {
					ub := useBlk[nid]
					if (e0OK && ub == b.Succ0) || (e1OK && ub == b.Succ1) {
						eb := &f.Blocks[ub]
						if !isColdReturnExit(eb) && nonConstArgs(nd) > 1 {
							keep = append(keep, nid)
							continue
						}
						eb.Nodes = append(eb.Nodes, 0)
						copy(eb.Nodes[1:], eb.Nodes[:len(eb.Nodes)-1])
						eb.Nodes[0] = nid
						nd.Block = ub
						roundChanged = true
						changed = true
						continue
					}
				}
				keep = append(keep, nid)
			}
			if len(keep) != w {
				for l, r := 0, len(keep)-1; l < r; l, r = l+1, r-1 {
					keep[l], keep[r] = keep[r], keep[l]
				}
				b.Nodes = keep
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
		case OpLoad, OpStore, OpCall, OpCallIndirect, OpGlobalGet, OpGlobalSet,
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
			case OpCopy, OpHostBase, OpSpillGap, OpI32Eqz, OpI64Eqz, OpI32Clz, OpI32Ctz, OpI32Popcnt, OpI32Bswap,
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
		reordered := make([]uint16, 0, len(b.Nodes)-tailStart)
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
				head.Nodes = append(head.Nodes, nid)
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
		reorderedPhi := make([]bool, len(mBlk.Phis))
		reorderedVal := make([]uint16, len(mBlk.Phis))
		reorderedInPlace := make([]bool, len(mBlk.Phis))
		if mutuallyExclusive && jumpIsTrue && len(f.Nodes)+len(mBlk.Phis)+4 < int(NoVal) {
			onlyTwoPredsPreview := len(mBlk.Preds) == 2 && !mBlk.IsLoopHdr
			usedOutsideMPhi := func(val uint16) bool {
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
					if bid == mID {
						continue
					}
					for _, pnid := range b.Phis {
						if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
							continue
						}
						p := &f.Phis[f.Nodes[pnid].Arg0]
						for k := uint16(0); k < p.InCount; k++ {
							if f.PhiInputs[p.InStart+uint32(k)].Val == val {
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
						f.Nodes[vfn.Arg1].Block != branchArm && !usedOutsideMPhi(vF) {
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
							f.Nodes = append(f.Nodes, Node{Op: constOp, Typ: pnd.Typ, Imm64: 0, Remat: true, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Block: headID})
							cK1 := uint16(len(f.Nodes))
							f.Nodes = append(f.Nodes, Node{Op: constOp, Typ: pnd.Typ, Imm64: k1Bits, Remat: true, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Block: headID})
							cK2 := uint16(len(f.Nodes))
							f.Nodes = append(f.Nodes, Node{Op: constOp, Typ: pnd.Typ, Imm64: k2Bits, Remat: true, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Block: headID})
							d1 := uint16(len(f.Nodes))
							f.Nodes = append(f.Nodes, Node{Op: OpSelect, Typ: pnd.Typ, Arg0: cK1, Arg1: c0, Arg2: condID, Block: headID})
							head.Nodes = append(head.Nodes, c0, cK1, cK2, d1)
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
								f.Nodes = append(f.Nodes, Node{Op: addOp, Typ: pnd.Typ, Arg0: xBase, Arg1: vF, Arg2: NoVal, Block: headID})
							}
							// In branchArm's exit select `select(oldSub, const, innerCond)`, when innerCond is true
							// `d2 == K2` so `xNext == xBase + K2 == oldSub`; substitute `oldSub -> xNext` so `oldSub` becomes dead.
							for _, bnid := range bb.Nodes {
								bn := &f.Nodes[bnid]
								if !bn.Dead && bn.Op == OpSelect && bn.Arg0 == oldSub && bn.Arg2 == innerCond {
									bn.Arg0 = xNext
								}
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
								bb.Nodes = append(bb.Nodes, 0)
								copy(bb.Nodes[posVF+2:], bb.Nodes[posVF+1:])
								bb.Nodes[posVF+1] = xNext
							} else {
								bb.Nodes = append(bb.Nodes, xNext)
							}
							reorderedPhi[pi] = true
							reorderedVal[pi] = xNext
						} else {
							midID := uint16(len(f.Nodes))
							f.Nodes = append(f.Nodes, Node{
								Op: OpSelect, Typ: pnd.Typ,
								Arg0: vT, Arg1: vfn.Arg1, Arg2: condID, Block: headID,
							})
							head.Nodes = append(head.Nodes, midID)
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
				head.Nodes = append(head.Nodes, nid)
			}
		}
		bb.Nodes = bb.Nodes[:0]
		for ti := 0; ti < nTramps; ti++ {
			tb := &f.Blocks[tramps[ti]]
			for _, nid := range tb.Nodes {
				if !f.Nodes[nid].Dead {
					f.Nodes[nid].Block = headID
					head.Nodes = append(head.Nodes, nid)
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
				head.Nodes = append(head.Nodes, pnid)
			} else {
				var combVal uint16
				if reorderedPhi[pi] {
					combVal = reorderedVal[pi]
				} else if vTrue == vFalse {
					combVal = vTrue
				} else {
					selID := uint16(len(f.Nodes))
					f.Nodes = append(f.Nodes, Node{
						Op: OpSelect, Typ: pnd.Typ,
						Arg0: vTrue, Arg1: vFalse, Arg2: condID, Block: headID,
					})
					head.Nodes = append(head.Nodes, selID)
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
			mBlk.Preds = []uint16{headID}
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
			f.Nodes = append(f.Nodes, Node{
				Op: OpConstI32, Typ: MtI32, Imm64: safeConst, Remat: true,
				Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Block: headID,
			})
			selID := uint16(len(f.Nodes))
			arg0, arg1 := cID, bCondID
			if !jumpIsTrue {
				arg0, arg1 = bCondID, cID
			}
			f.Nodes = append(f.Nodes, Node{
				Op: OpSelect, Typ: MtI32,
				Arg0: arg0, Arg1: arg1, Arg2: condID, Block: headID,
			})
			head.Nodes = append(head.Nodes, cID, selID)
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
		tb.Preds = append(tb.Preds, p)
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
				b.Nodes = append(b.Nodes, 0)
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
				}
			}
		}
		if b.Term == TermBranch && b.TermCond != NoVal {
			c := resolve(b.TermCond)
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

func (f *Func) foldRangeCheckBranches() bool {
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
	matchUpper := func(condID uint16, jumpOnTrue bool) (x uint16, kID uint16, strictGt bool, ok bool) {
		if condID == NoVal || int(condID) >= len(f.Nodes) {
			return 0, 0, false, false
		}
		cn := &f.Nodes[condID]
		if cn.Dead {
			return 0, 0, false, false
		}
		c0, ok0 := isConstVal(cn.Arg0)
		c1, ok1 := isConstVal(cn.Arg1)
		if jumpOnTrue {
			switch cn.Op {
			case OpI32GeS:
				if ok1 && c1 > 0 {
					return cn.Arg0, cn.Arg1, false, true
				}
			case OpI32GtS:
				if ok1 && c1 >= 0 {
					return cn.Arg0, cn.Arg1, true, true
				}
			case OpI32LeS:
				if ok0 && c0 > 0 {
					return cn.Arg1, cn.Arg0, false, true
				}
			case OpI32LtS:
				if ok0 && c0 >= 0 {
					return cn.Arg1, cn.Arg0, true, true
				}
			}
		} else {
			switch cn.Op {
			case OpI32LtS:
				if ok1 && c1 > 0 {
					return cn.Arg0, cn.Arg1, false, true
				}
			case OpI32LeS:
				if ok1 && c1 >= 0 {
					return cn.Arg0, cn.Arg1, true, true
				}
			case OpI32GtS:
				if ok0 && c0 > 0 {
					return cn.Arg1, cn.Arg0, false, true
				}
			case OpI32GeS:
				if ok0 && c0 >= 0 {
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
				a.Nodes = append(a.Nodes, nid)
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
			f.Nodes = append(f.Nodes, Node{
				Op:       newOp,
				Typ:      MtI32,
				Arg0:     xID,
				Arg1:     kID,
				Arg2:     NoVal,
				Block:    aID,
				PhysReg:  RegNone,
				HomeSlot: -1,
			})
			a.Nodes = append(a.Nodes, cmpID)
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

func (f *Func) lowerTwoTargetBrTables() bool {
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
			f.Nodes = append(f.Nodes, Node{
				Op: OpConstI32, Typ: MtI32, Imm64: uint64(v), Block: bid,
				PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
			})
			b.Nodes = append(b.Nodes, id)
			return id
		}
		emitBin := func(op Op, a0, a1 uint16) uint16 {
			id := uint16(len(f.Nodes))
			f.Nodes = append(f.Nodes, Node{
				Op: op, Typ: MtI32, Arg0: a0, Arg1: a1, Block: bid,
				PhysReg: RegNone, HomeSlot: NoSlot,
			})
			b.Nodes = append(b.Nodes, id)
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

// markNonTrappingDivs sets nd.sub = 1 on variable integer div/rem nodes when
// a dominating branch proves the divisor cannot trap.

func (f *Func) splitColdTrapOrBranches() bool {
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
	// Index loopEndBlk -> owning loop headers once in O(B) instead of scanning all blocks per split.
	var loopEndHdrs map[uint16][]uint16
	for bi := range f.Blocks {
		if eb := f.Blocks[bi].LoopEndBlk; eb != NoBlock {
			if loopEndHdrs == nil {
				loopEndHdrs = make(map[uint16][]uint16, 8)
			}
			loopEndHdrs[eb] = append(loopEndHdrs[eb], uint16(bi))
		}
	}
	changed := false
	work := make([]uint16, 0, len(f.RPO))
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

		f.Blocks = append(f.Blocks, Block{
			ID:         midID,
			Preds:      []uint16{bid},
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

		f.Blocks[trapID].Preds = append(f.Blocks[trapID].Preds, midID)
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
		if hdrs := loopEndHdrs[bid]; len(hdrs) > 0 {
			for _, bi := range hdrs {
				f.Blocks[bi].LoopEndBlk = midID
			}
			loopEndHdrs[midID] = hdrs
			delete(loopEndHdrs, bid)
		}

		changed = true
		if int(aID) < nNodes && f.Nodes[aID].Op == OpI32Or {
			work = append(work, bid)
		}
		if int(bID) < nNodes && f.Nodes[bID].Op == OpI32Or {
			work = append(work, midID)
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
			case OpStore, OpCall, OpCallIndirect, OpMemCopy, OpMemFill, OpMemGrow,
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
			if inner.Op.IsCompare() && !(inner.Typ).IsFPBank() {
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
							if inn.Op.IsCompare() && !(inn.Typ).IsFPBank() {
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
			if inner.Op.IsCompare() && !(inner.Typ).IsFPBank() {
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

	type domLoadKey struct {
		isConstAddr bool
		addrOrConst uint32
		off         uint32
		sub         uint8
	}
	var domLoads map[domLoadKey]uint16
	var domLoadUndo []domLoadKey
	remappedAny := false
	if !funcHasMemWrite {
		domLoads = make(map[domLoadKey]uint16, 16)
	}

	var facts [32]cmpFact
	nFacts := 0
	folded := false

	var dfs func(bid uint16)
	dfs = func(bid uint16) {
		b := &f.Blocks[bid]
		loadUndoMark := len(domLoadUndo)
		if !funcHasMemWrite {
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op != OpLoad || nd.Sub&MemFlagMask != 0 {
					continue
				}
				var key domLoadKey
				aVal := resolveVal(nd.Arg0)
				if aVal != NoVal && int(aVal) < nNodes && f.Nodes[aVal].Op == OpConstI32 {
					key = domLoadKey{isConstAddr: true, addrOrConst: uint32(f.Nodes[aVal].Imm64), off: nd.Imm32, sub: nd.Sub}
				} else {
					key = domLoadKey{isConstAddr: false, addrOrConst: uint32(aVal), off: nd.Imm32, sub: nd.Sub}
				}
				if prev, ok := domLoads[key]; ok {
					valRemap[nid] = prev
					nd.Dead = true
					remappedAny = true
				} else {
					domLoads[key] = nid
					domLoadUndo = append(domLoadUndo, key)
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
		for len(domLoadUndo) > loadUndoMark {
			k := domLoadUndo[len(domLoadUndo)-1]
			domLoadUndo = domLoadUndo[:len(domLoadUndo)-1]
			delete(domLoads, k)
		}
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
func (f *Func) foldSwitchChainsToBrTable() bool {
	if len(f.RPO) < 6 || len(f.Nodes) >= MaxNodes-4 {
		return false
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

	// Only allow intermediate link blocks that contain nothing except their branch
	// comparison and pure constant nodes (which we hoist to head on fold).
	isPureLinkBlock := func(b *Block) bool {
		if len(b.Phis) != 0 {
			return false
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nid == b.TermCond || nd.Op.IsConst() {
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

	folded := make([]bool, len(f.Blocks))
	changed := false

	for _, headID := range f.RPO {
		if folded[headID] || len(f.Nodes) >= MaxNodes-4 {
			continue
		}
		head := &f.Blocks[headID]
		key, c0, m0, nxt, ok := matchEqConst(head)
		if !ok {
			continue
		}

		// Walk the sequential equality chain from head.
		var cases []switchCase
		cases = append(cases, switchCase{val: c0, tgt: m0})
		chainBlks := []uint16{headID}
		inChain := map[uint16]bool{headID: true}
		seenVal := map[int32]bool{c0: true}
		defaultBlk := nxt
		prev := headID

		for len(chainBlks) < 96 {
			// Skip at most one empty single-predecessor jump trampoline between links.
			cur := nxt
			if cur == NoBlock || inChain[cur] || folded[cur] {
				break
			}
			cb := &f.Blocks[cur]
			if len(cb.Preds) != 1 || cb.Preds[0] != prev {
				break
			}
			if isEmptyJump(cb) {
				trampNext := cb.Succ0
				if trampNext == NoBlock || inChain[trampNext] || folded[trampNext] {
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
				inChain[cur] = true
				chainBlks = append(chainBlks, cur)
				inChain[trampNext] = true
				chainBlks = append(chainBlks, trampNext)
				if !seenVal[c2] {
					seenVal[c2] = true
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
			inChain[cur] = true
			chainBlks = append(chainBlks, cur)
			if !seenVal[c2] {
				seenVal[c2] = true
				cases = append(cases, switchCase{val: c2, tgt: m2})
			}
			defaultBlk = n2
			prev = cur
			nxt = n2
		}

		if len(cases) < 5 || defaultBlk == NoBlock || inChain[defaultBlk] {
			continue
		}
		minC, maxC := int64(cases[0].val), int64(cases[0].val)
		for _, cs := range cases[1:] {
			if int64(cs.val) < minC {
				minC = int64(cs.val)
			}
			if int64(cs.val) > maxC {
				maxC = int64(cs.val)
			}
		}
		var orDiff uint32
		for _, cs := range cases {
			orDiff |= uint32(int64(cs.val) - minC)
		}
		shift := 0
		if orDiff != 0 {
			if tz := bits.TrailingZeros32(orDiff); tz >= 1 && tz <= 3 {
				shift = tz
			}
		}
		scaledSpan := ((maxC - minC) >> uint(shift)) + 1
		maxSpan := int64(128)
		maxInvDensity := int64(2)
		if len(cases) >= 10 {
			maxSpan = 256
			maxInvDensity = 4
		}
		if scaledSpan < 5 || scaledSpan > maxSpan || int64(len(cases))*maxInvDensity < scaledSpan {
			continue
		}
		// Never target an intermediate chain block.
		badTgt := false
		for _, cs := range cases {
			if cs.tgt == NoBlock || inChain[cs.tgt] {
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
					if inChain[inp.Pred] {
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
					head.Nodes = append(head.Nodes, nid)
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
			if lb := f.Blocks[bi].LoopEndBlk; lb != NoBlock && lb != headID && inChain[lb] {
				f.Blocks[bi].LoopEndBlk = headID
			}
		}

		// Compute index = key - minC (if minC != 0).
		idxVal := key
		if minC != 0 {
			cMinID := uint16(len(f.Nodes))
			f.Nodes = append(f.Nodes, Node{
				Op: OpConstI32, Typ: MtI32, Imm64: uint64(uint32(int32(minC))), Block: headID,
				PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
			})
			subID := uint16(len(f.Nodes))
			f.Nodes = append(f.Nodes, Node{
				Op: OpI32Sub, Typ: MtI32, Arg0: key, Arg1: cMinID, Arg2: NoVal, Block: headID,
				PhysReg: RegNone, HomeSlot: NoSlot,
			})
			head.Nodes = append(head.Nodes, cMinID, subID)
			idxVal = subID
		}

		if shift > 0 {
			cShID := uint16(len(f.Nodes))
			f.Nodes = append(f.Nodes, Node{
				Op: OpConstI32, Typ: MtI32, Imm64: uint64(shift), Block: headID,
				PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
			})
			rotID := uint16(len(f.Nodes))
			f.Nodes = append(f.Nodes, Node{
				Op: OpI32Rotr, Typ: MtI32, Arg0: idxVal, Arg1: cShID, Arg2: NoVal, Block: headID,
				PhysReg: RegNone, HomeSlot: NoSlot,
			})
			head.Nodes = append(head.Nodes, cShID, rotID)
			idxVal = rotID
		}

		// Rewrite head into TermBrTable.
		tStart := uint32(len(f.TableTargets))
		for i := int64(0); i < scaledSpan; i++ {
			f.TableTargets = append(f.TableTargets, defaultBlk)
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

		// Rewrite preds and Phi inputs on every outgoing target block.
		for _, t := range uniqTgts {
			tb := &f.Blocks[t]
			hasHead := false
			w := 0
			for _, p := range tb.Preds {
				if inChain[p] {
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
				tb.Preds = append(tb.Preds[:w], headID)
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
					if inChain[inp.Pred] {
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
	for pass := 0; pass < 8; pass++ {
		changed := false
		deadBlk := make([]bool, len(f.Blocks))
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
				loadID := uint16(NoVal)
				safeAddr := uint16(NoVal)
				for _, nid := range arm.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					if nd.Op == OpLoad {
						if !allowSafeLoad || loadID != NoVal || nd.Imm32 != 0 || (nd.Sub&MemConstBaseFlag) != 0 ||
							nd.Arg0 == NoVal || int(nd.Arg0) >= len(f.Nodes) || f.Nodes[nd.Arg0].Typ != MtI32 {
							return false, 0, NoVal, NoVal
						}
						sa, ok := findSafeLoadAddr(irMemAccessWidth(nd.Sub), nd.Arg0)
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
					if !isPureSpeculable(nd) {
						return false, 0, NoVal, NoVal
					}
					if !nd.Op.IsConst() {
						opCost := 1
						switch nd.Op {
						case OpF32Div, OpF64Div, OpF32Sqrt, OpF64Sqrt, OpF32Min, OpF32Max, OpF64Min, OpF64Max:
							opCost = 10
						case OpI32Mul, OpI64Mul, OpF32Add, OpF32Sub, OpF32Mul, OpF64Add, OpF64Sub, OpF64Mul:
							if oneArm {
								opCost = 2
							}
						}
						if nd.Op != OpSelect && !nd.Op.IsCompare() &&
							nd.Op != OpI32And && nd.Op != OpI32Or && nd.Op != OpI32Xor && nd.Op != OpI32Eqz {
							selectChainOnly = false
						}
						cost += opCost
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
						if ld0 == NoVal && ld1 == NoVal && (c0 > 4 || c1 > 4) {
							maxSum = 22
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
					seenAliasingLoad := false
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
							if !isDisjointFromSt(hnd) {
								seenAliasingLoad = true
							}
							continue
						}
						if hnd.Op == OpStore {
							if hnd.Imm32 == st.Imm32 && hnd.Sub == st.Sub &&
								hnd.Arg1 != NoVal && f.Nodes[hnd.Arg1].Typ == wantTyp && sameAddrExpr(hnd.Arg0, st.Arg0, 3) {
								st.Arg0 = hnd.Arg0
								return stID, hnid, seenAliasingLoad, true
							}
							if isDisjointFromSt(hnd) {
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
					if nid == specLoadID {
						origAddr := f.Nodes[nid].Arg0
						arg0, arg1 := origAddr, specSafeAddr
						if !specLoadInTrue {
							arg0, arg1 = specSafeAddr, origAddr
						}
						selAddr := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
							Op: OpSelect, Typ: MtI32,
							Arg0: arg0, Arg1: arg1, Arg2: condID, Block: headID,
						})
						head.Nodes = append(head.Nodes, selAddr)
						f.Nodes[nid].Arg0 = selAddr
					}
					f.Nodes[nid].Block = headID
					head.Nodes = append(head.Nodes, nid)
				}
				f.Blocks[armID].Nodes = f.Blocks[armID].Nodes[:0]
			}
			moveArmNodes(thenID)
			if twoArm {
				moveArmNodes(elseID)
			}
			if dualLoad0 != NoVal && dualLoad1 != NoVal {
				selAddr := uint16(len(f.Nodes))
				f.Nodes = append(f.Nodes, Node{
					Op: OpSelect, Typ: MtI32,
					Arg0: f.Nodes[dualLoad0].Arg0, Arg1: f.Nodes[dualLoad1].Arg0, Arg2: condID,
					Block: headID, PhysReg: RegNone, HomeSlot: NoSlot,
				})
				head.Nodes = append(head.Nodes, selAddr)
				f.Nodes[dualLoad0].Arg0 = selAddr
				f.Nodes[dualLoad0].Block = headID
				head.Nodes = append(head.Nodes, dualLoad0)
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
				f.Nodes = append(f.Nodes, Node{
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
				head.Nodes = append(head.Nodes, selID, condStoreID)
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
						f.Nodes = append(f.Nodes, Node{
							Op:       OpSelect,
							Typ:      pnd.Typ,
							Arg0:     vTrue,
							Arg1:     vFalse,
							Arg2:     condID,
							Block:    headID,
							PhysReg:  RegNone,
							HomeSlot: NoSlot,
						})
						head.Nodes = append(head.Nodes, selID)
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
				mBlk.Preds = append(newPreds, headID)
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
						f.Nodes = append(f.Nodes, Node{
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
				head.Nodes = append(head.Nodes, pnid)
			}
			mBlk.Phis = mBlk.Phis[:0]

			// 3. Append mergeBlk's body and adopt its terminator.
			for _, nid := range mBlk.Nodes {
				if !f.Nodes[nid].Dead {
					f.Nodes[nid].Block = headID
					head.Nodes = append(head.Nodes, nid)
				}
			}
			mBlk.Nodes = mBlk.Nodes[:0]
			head.Term = mBlk.Term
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
func (f *Func) sinkBitmaskSelectChains() bool {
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
			switch nd.Op {
			case OpCall, OpCallIndirect:
				for k := uint16(0); k < nd.Arg1; k++ {
					addUse(f.ExtraArgs[nd.Arg0+k])
				}
			case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
				addUse(nd.Arg0)
				addUse(nd.Arg1)
				addUse(nd.Arg2)
			case OpParam, OpConstI32, OpConstI64, OpConstF32, OpConstF64, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop, OpPhi:
			case OpLoad:
				addUse(nd.Arg0)
				if nd.Sub&MemConstBaseFlag != 0 {
					addUse(nd.Arg2)
				}
			case OpStore:
				addUse(nd.Arg0)
				addUse(nd.Arg1)
				if nd.Sub&MemConstBaseFlag != 0 {
					addUse(nd.Arg2)
				}
			default:
				addUse(nd.Arg0)
				if nd.Arg1 != NoVal && nd.Op != OpI32Eqz && nd.Op != OpI64Eqz && nd.Op != OpGlobalSet && nd.Op != OpSpillGap {
					addUse(nd.Arg1)
				}
			}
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
		origTermCond := b.TermCond
		origSucc0 := b.Succ0
		origSucc1 := b.Succ1
		origTableStart := b.TableStart
		origTableCount := b.TableCount
		origLoopDepth := b.LoopDepth

		var headNodes, chainNodes, mergeNodes []uint16
		for ni, nid := range b.Nodes {
			if ni <= lastIdx {
				if inSlice[nid] {
					chainNodes = append(chainNodes, nid)
				} else {
					headNodes = append(headNodes, nid)
				}
			} else {
				mergeNodes = append(mergeNodes, nid)
			}
		}

		cMaskID := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpConstI32, Typ: MtI32, Block: bid, Imm64: uint64(bestUnion), PhysReg: RegNone, HomeSlot: -1, Remat: true})
		tstID := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpI32And, Typ: MtI32, Block: bid, Arg0: maskVal, Arg1: cMaskID, PhysReg: RegNone, HomeSlot: -1})
		headNodes = append(headNodes, cMaskID, tstID)

		phiInStart := uint32(len(f.PhiInputs))
		f.PhiInputs = append(f.PhiInputs,
			PhiInput{Pred: bid, Val: initVal},
			PhiInput{Pred: chainID, Val: lastSel},
		)
		phiIdx := uint16(len(f.Phis))
		resPhiID := uint16(len(f.Nodes))
		f.Phis = append(f.Phis, PhiDesc{
			ValID:   resPhiID,
			Local:   0xFFFF,
			Typ:     MtI32,
			Block:   mergeID,
			InStart: phiInStart,
			InCount: 2,
			InCap:   2,
		})
		f.Nodes = append(f.Nodes, Node{Op: OpPhi, Typ: MtI32, Block: mergeID, Arg0: phiIdx, PhysReg: RegNone, HomeSlot: -1})

		f.Blocks = append(f.Blocks,
			Block{
				Nodes:     chainNodes,
				Preds:     []uint16{bid},
				Term:      TermJump,
				Succ0:     mergeID,
				Succ1:     NoBlock,
				LoopDepth: origLoopDepth,
			},
			Block{
				Phis:       []uint16{resPhiID},
				Nodes:      mergeNodes,
				Preds:      []uint16{bid, chainID},
				Term:       origTerm,
				TermCond:   origTermCond,
				Succ0:      origSucc0,
				Succ1:      origSucc1,
				TableStart: origTableStart,
				TableCount: origTableCount,
				LoopDepth:  origLoopDepth,
			},
		)
		// Re-fetch b after append.
		b = &f.Blocks[bid]
		b.Nodes = headNodes
		b.Term = TermBranch
		b.TermCond = tstID
		b.Succ0 = chainID
		b.Succ1 = mergeID
		b.TableStart = 0
		b.TableCount = 0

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
				switch nd.Op {
				case OpCall, OpCallIndirect:
					for k := uint16(0); k < nd.Arg1; k++ {
						f.ExtraArgs[nd.Arg0+k] = sub(f.ExtraArgs[nd.Arg0+k])
					}
					if nd.Op == OpCallIndirect {
						nd.Arg2 = sub(nd.Arg2)
					}
				case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
					nd.Arg0 = sub(nd.Arg0)
					nd.Arg1 = sub(nd.Arg1)
					nd.Arg2 = sub(nd.Arg2)
				case OpParam, OpConstI32, OpConstI64, OpConstF32, OpConstF64, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop, OpPhi:
				case OpLoad:
					nd.Arg0 = sub(nd.Arg0)
					if nd.Sub&MemConstBaseFlag != 0 {
						nd.Arg2 = sub(nd.Arg2)
					}
				case OpStore:
					nd.Arg0 = sub(nd.Arg0)
					nd.Arg1 = sub(nd.Arg1)
					if nd.Sub&MemConstBaseFlag != 0 {
						nd.Arg2 = sub(nd.Arg2)
					}
				default:
					nd.Arg0 = sub(nd.Arg0)
					if nd.Arg1 != NoVal && nd.Op != OpI32Eqz && nd.Op != OpI64Eqz && nd.Op != OpGlobalSet && nd.Op != OpSpillGap {
						nd.Arg1 = sub(nd.Arg1)
					}
				}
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
		f.RADomIn = SlabMakeNoZero[int32](f.Slab, n)
		f.RADomOut = SlabMakeNoZero[int32](f.Slab, n)
		f.RADomHead = SlabMakeNoZero[int32](f.Slab, n)
		f.RADomNext = SlabMakeNoZero[int32](f.Slab, n)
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
