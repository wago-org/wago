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

// sortInPlace sorts n elements in O(n log n) worst-case time without generic
// slices.SortFunc monomorphizations (saving ~44 KB of binary .text).
func sortInPlace(n int, less func(i, j int) bool, swap func(i, j int)) {
	if n <= 1 {
		return
	}
	if n <= 32 {
		for i := 1; i < n; i++ {
			for j := i; j > 0 && less(j, j-1); j-- {
				swap(j, j-1)
			}
		}
		return
	}
	siftDown := func(lo, hi int) {
		root := lo
		for {
			child := 2*root + 1
			if child >= hi {
				break
			}
			if child+1 < hi && less(child, child+1) {
				child++
			}
			if !less(root, child) {
				return
			}
			swap(root, child)
			root = child
		}
	}
	for i := (n - 1) / 2; i >= 0; i-- {
		siftDown(i, n)
	}
	for i := n - 1; i > 0; i-- {
		swap(0, i)
		siftDown(0, i)
	}
}

func sortU16(s []uint16) {
	if len(s) <= 32 {
		for i := 1; i < len(s); i++ {
			x := s[i]
			j := i - 1
			for j >= 0 && s[j] > x {
				s[j+1] = s[j]
				j--
			}
			s[j+1] = x
		}
		return
	}
	sortInPlace(len(s), func(i, j int) bool { return s[i] < s[j] }, func(i, j int) { s[i], s[j] = s[j], s[i] })
}

type irOutUseExtra struct {
	bid  uint16
	next int32
}

type irOutUseIndex struct {
	f          *Func
	origNodes  int
	off        []uint32
	blks       []uint16
	extraHead  []int32
	extraNodes []irOutUseExtra
}

//go:noinline
func (f *Func) forEachNodeUse(nd *Node, visit func(uint16)) {
	switch nd.Op {
	case OpCall, OpTailCall, OpThrow, OpReturn:
		for k := uint16(0); k < nd.Arg1; k++ {
			visit(f.ExtraArgs[nd.Arg0+k])
		}
	case OpCallIndirect:
		for k := uint16(0); k < nd.Arg1; k++ {
			visit(f.ExtraArgs[nd.Arg0+k])
		}
		visit(nd.Arg2)
	default:
		args, n, extra := f.NodeArgs(nd)
		if extra != nil {
			for _, v := range extra {
				visit(v)
			}
		} else {
			for i := 0; i < n; i++ {
				visit(args[i])
			}
		}
	}
}

func (f *Func) buildOutUseIndex() irOutUseIndex {
	origN := len(f.Nodes)
	off := SlabMake[uint32](f.TmpSlab, origN+1)
	lastBlk := SlabMakeNoZero[uint16](f.TmpSlab, origN)
	for i := range lastBlk {
		lastBlk[i] = NoBlock
	}
	countUse := func(v, bid uint16) {
		if v == NoVal || int(v) >= origN {
			return
		}
		nd := &f.Nodes[v]
		if nd.Op.IsConst() || nd.Block == bid {
			return
		}
		if lastBlk[v] != bid {
			lastBlk[v] = bid
			off[v+1]++
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			countUse(b.TermCond, bid)
		}
		for _, pnid := range b.Phis {
			if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				countUse(f.PhiInputs[p.InStart+uint32(k)].Val, bid)
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.forEachNodeUse(nd, func(v uint16) { countUse(v, bid) })
		}
	}
	for i := 1; i <= origN; i++ {
		off[i] += off[i-1]
	}
	total := off[origN]
	blks := SlabMakeNoZero[uint16](f.TmpSlab, int(total))
	cur := SlabMakeNoZero[uint32](f.TmpSlab, origN)
	copy(cur, off[:origN])
	for i := range lastBlk {
		lastBlk[i] = NoBlock
	}
	fillUse := func(v, bid uint16) {
		if v == NoVal || int(v) >= origN {
			return
		}
		nd := &f.Nodes[v]
		if nd.Op.IsConst() || nd.Block == bid {
			return
		}
		if lastBlk[v] != bid {
			lastBlk[v] = bid
			blks[cur[v]] = bid
			cur[v]++
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			fillUse(b.TermCond, bid)
		}
		for _, pnid := range b.Phis {
			if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				fillUse(f.PhiInputs[p.InStart+uint32(k)].Val, bid)
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.forEachNodeUse(nd, func(v uint16) { fillUse(v, bid) })
		}
	}
	return irOutUseIndex{f: f, origNodes: origN, off: off, blks: blks}
}

func (idx *irOutUseIndex) addExtra(v, bid uint16) {
	if v == NoVal || idx.f == nil {
		return
	}
	vi := int(v)
	if vi >= len(idx.extraHead) {
		newLen := max(len(idx.f.Nodes)+256, vi+64)
		if newLen > MaxNodes {
			newLen = MaxNodes
		}
		nh := SlabMakeNoZero[int32](idx.f.Slab, newLen)
		copy(nh, idx.extraHead)
		for i := len(idx.extraHead); i < newLen; i++ {
			nh[i] = -1
		}
		idx.extraHead = nh
		if idx.extraNodes == nil {
			idx.extraNodes = SlabCap[irOutUseExtra](idx.f.Slab, 256)
		}
	}
	h := idx.extraHead[vi]
	if h >= 0 && idx.extraNodes[h].bid == bid {
		return
	}
	if len(idx.extraNodes) == cap(idx.extraNodes) {
		nn := SlabCap[irOutUseExtra](idx.f.Slab, max(256, cap(idx.extraNodes)*2))
		nn = append(nn, idx.extraNodes...)
		idx.extraNodes = nn
	}
	ni := int32(len(idx.extraNodes))
	idx.extraNodes = append(idx.extraNodes, irOutUseExtra{bid: bid, next: h})
	idx.extraHead[vi] = ni
}

func (idx *irOutUseIndex) recordBlockUses(f *Func, bid uint16) {
	b := &f.Blocks[bid]
	rec := func(v uint16) {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return
		}
		nd := &f.Nodes[v]
		if nd.Op.IsConst() || nd.Block == bid {
			return
		}
		idx.addExtra(v, bid)
	}
	if b.TermCond != NoVal {
		rec(b.TermCond)
	}
	for _, pnid := range b.Phis {
		if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
			continue
		}
		p := &f.Phis[f.Nodes[pnid].Arg0]
		for k := uint16(0); k < p.InCount; k++ {
			rec(f.PhiInputs[p.InStart+uint32(k)].Val)
		}
	}
	for _, nid := range b.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead || nd.Op.IsConst() {
			continue
		}
		f.forEachNodeUse(nd, rec)
	}
}

func (idx *irOutUseIndex) forEachUseBlock(v uint16, fn func(uint16)) {
	if int(v) < idx.origNodes {
		s, e := idx.off[v], idx.off[v+1]
		for i := s; i < e; i++ {
			fn(idx.blks[i])
		}
	}
	if int(v) < len(idx.extraHead) {
		for e := idx.extraHead[v]; e >= 0; e = idx.extraNodes[e].next {
			fn(idx.extraNodes[e].bid)
		}
	}
}

func (zc *zRareFunc) splitCallFreeLoopExits() {
	f := zc.Func
	if !f.HasAnyCall {
		return
	}
	nBlocks := len(f.Blocks)
	if cap(f.RARPOIdx) < nBlocks {
		f.RARPOIdx = SlabMakeNoZero[int](f.Slab, nBlocks)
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
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	domIn, domOut := f.buildDomEuler(rpoIdx)
	dominates := func(a, b uint16) bool {
		ia := domIn[a]
		return ia != 0 && ia <= domIn[b] && domOut[b] <= domOut[a]
	}
	var outUses irOutUseIndex
	outUsesBuilt := false
	useBlkEpoch := SlabMake[uint32](f.TmpSlab, nBlocks)
	var curUseEp uint32
	candBlks := SlabCap[uint16](f.TmpSlab, 32)
	for _, hdrID := range f.RPO {
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		endRPO := hdrRPO
		for _, p := range hdr.Preds {
			if rpoIdx[p] > endRPO {
				endRPO = rpoIdx[p]
			}
		}
		if hdr.LoopEndBlk != NoBlock && rpoIdx[hdr.LoopEndBlk] > endRPO {
			endRPO = rpoIdx[hdr.LoopEndBlk]
		}
		if hdrRPO <= 0 {
			continue
		}
		inLoop := func(bid uint16) bool {
			pr := rpoIdx[bid]
			return pr >= hdrRPO && pr <= endRPO && dominates(hdrID, bid)
		}
		// Check if loop body is call-free and find its unique exit block.
		hasCall := false
		var exitBlk uint16 = NoBlock
		multiExit := false
		checkSucc := func(s uint16) {
			if s == NoBlock || rpoIdx[s] < 0 {
				return
			}
			if !inLoop(s) {
				if rpoIdx[s] < hdrRPO {
					multiExit = true
				} else if exitBlk == NoBlock {
					exitBlk = s
				} else if exitBlk != s {
					multiExit = true
				}
			}
		}
		for ri := hdrRPO; ri <= endRPO; ri++ {
			bid := f.RPO[ri]
			if !dominates(hdrID, bid) {
				continue
			}
			b := &f.Blocks[bid]
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && (nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc) {
					hasCall = true
					break
				}
			}
			if hasCall {
				break
			}
			switch b.Term {
			case TermJump:
				checkSucc(b.Succ0)
			case TermBranch:
				checkSucc(b.Succ0)
				checkSucc(b.Succ1)
			case TermBrTable:
				checkSucc(b.Succ0)
				for k := uint32(0); k < b.TableCount; k++ {
					checkSucc(f.TableTargets[b.TableStart+k])
				}
			}
		}
		if hasCall || multiExit || exitBlk == NoBlock {
			continue
		}
		// Verify exitBlk's predecessors are ALL inside inLoop so exitBlk dominates all post-loop uses!
		eb := &f.Blocks[exitBlk]
		allFromLoop := true
		for _, p := range eb.Preds {
			if rpoIdx[p] >= 0 && !inLoop(p) {
				allFromLoop = false
				break
			}
		}
		if !allFromLoop {
			continue
		}
		if !outUsesBuilt {
			outUses = f.buildOutUseIndex()
			outUsesBuilt = true
		}
		// Part A: If the call-free loop has a unique dominating preheader `preID`,
		// split any loop-invariant value (defined in entry/preheader) used >= 2 times
		// inside the loop into a preheader OpCopy, so it gets a caller-saved reg
		// inside the loop even if its outer live range crosses a call!
		var preID uint16 = NoBlock
		preCount := 0
		for _, p := range hdr.Preds {
			if rpoIdx[p] >= 0 && !inLoop(p) {
				preID = p
				preCount++
			}
		}
		if preCount == 1 && preID != NoBlock && rpoIdx[preID] < hdrRPO && f.Blocks[preID].Term == TermJump {
			inLoopUses := make(map[uint16]int)
			countInv := func(v uint16) {
				if v == NoVal || int(v) >= len(f.Nodes) {
					return
				}
				nd := &f.Nodes[v]
				if nd.Dead || (nd.Op.IsConst() && nd.Remat) || !nd.Op.HasResult() {
					return
				}
				if nd.Block == 0 || nd.Block == preID {
					inLoopUses[v]++
				}
			}
			for ri := hdrRPO; ri <= endRPO; ri++ {
				bid := f.RPO[ri]
				if !dominates(hdrID, bid) {
					continue
				}
				b := &f.Blocks[bid]
				if b.TermCond != NoVal {
					countInv(b.TermCond)
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead || nd.Op.IsConst() {
						continue
					}
					f.forEachNodeUse(nd, countInv)
				}
			}
			invOrder := make([]uint16, 0, len(inLoopUses))
			for v, cnt := range inLoopUses {
				if cnt >= 2 {
					invOrder = append(invOrder, v)
				}
			}
			sortU16(invOrder)
			invCopy := make(map[uint16]uint16, len(invOrder))
			for _, v := range invOrder {
				if len(f.Nodes) < MaxNodes-1 {
					cid := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpCopy, Typ: f.Nodes[v].Typ, Arg0: v, Arg1: NoVal,
							Block: preID, PhysReg: RegNone, HomeSlot: NoSlot,
							IsGCRef: f.Nodes[v].IsGCRef, RefKind: f.Nodes[v].RefKind,
						})
					f.Blocks[preID].Nodes = SlabAppendOne(f.Slab,

						f.Blocks[preID].Nodes, cid)
					invCopy[v] = cid
					outUses.addExtra(v, preID)
				}
			}
			if len(invCopy) > 0 {
				for ri := hdrRPO; ri <= endRPO; ri++ {
					bid := f.RPO[ri]
					if !dominates(hdrID, bid) {
						continue
					}
					remapInv := func(v *uint16) {
						if c, ok := invCopy[*v]; ok {
							*v = c
							outUses.addExtra(c, bid)
						}
					}
					b := &f.Blocks[bid]
					if b.TermCond != NoVal {
						remapInv(&b.TermCond)
					}
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead || nd.Op.IsConst() {
							continue
						}
						f.VisitNodeArgs(nd, remapInv)
					}
				}
			}
		}

		// Part B: Collect loop-header Phis and loop-body defs that are used outside inLoop,
		// scanning only outside blocks that reference a def inside inLoop (O(loopSize + uses)).
		curUseEp++
		candBlks = candBlks[:0]
		addCandFrom := func(v uint16) {
			nd := &f.Nodes[v]
			if nd.Dead || nd.Op.IsConst() || !nd.Op.HasResult() {
				return
			}
			outUses.forEachUseBlock(v, func(bid uint16) {
				if !inLoop(bid) && useBlkEpoch[bid] != curUseEp {
					useBlkEpoch[bid] = curUseEp
					candBlks = append(candBlks, bid)
				}
			})
		}
		for ri := hdrRPO; ri <= endRPO; ri++ {
			bid := f.RPO[ri]
			if !dominates(hdrID, bid) {
				continue
			}
			b := &f.Blocks[bid]
			for _, pnid := range b.Phis {
				addCandFrom(pnid)
			}
			for _, nid := range b.Nodes {
				addCandFrom(nid)
			}
		}
		if len(candBlks) == 0 {
			continue
		}
		if len(candBlks) > 1 {
			sortInPlace(len(candBlks), func(i, j int) bool { return rpoIdx[candBlks[i]] < rpoIdx[candBlks[j]] }, func(i, j int) { candBlks[i], candBlks[j] = candBlks[j], candBlks[i] })
		}
		inLoopDef := make(map[uint16]uint16) // oldVal -> newCopyVal
		needCopy := make([]uint16, 0, 16)
		markOutsideUse := func(v uint16) {
			if v == NoVal || int(v) >= len(f.Nodes) {
				return
			}
			nd := &f.Nodes[v]
			if nd.Dead || nd.Op.IsConst() || !nd.Op.HasResult() {
				return
			}
			if inLoop(nd.Block) && dominates(nd.Block, exitBlk) {
				if _, ok := inLoopDef[v]; !ok {
					inLoopDef[v] = NoVal
					needCopy = append(needCopy, v)
				}
			}
		}
		for _, bid := range candBlks {
			b := &f.Blocks[bid]
			if b.TermCond != NoVal {
				markOutsideUse(b.TermCond)
			}
			for _, nid := range b.Phis {
				if f.Nodes[nid].Dead {
					continue
				}
				p := &f.Phis[f.Nodes[nid].Arg0]
				for i := uint16(0); i < p.InCount; i++ {
					inp := f.PhiInputs[p.InStart+uint32(i)]
					if inp.Pred != NoBlock && rpoIdx[inp.Pred] >= 0 && !inLoop(inp.Pred) {
						markOutsideUse(inp.Val)
					}
				}
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				f.forEachNodeUse(nd, markOutsideUse)
			}
		}
		if len(needCopy) == 0 || len(f.Nodes)+len(needCopy) >= MaxNodes {
			continue
		}
		// Insert OpCopy nodes at the beginning of exitBlk.Nodes.
		copies := SlabCap[uint16](f.TmpSlab, len(needCopy))
		for _, v := range needCopy {
			cid := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: OpCopy, Typ: f.Nodes[v].Typ, Arg0: v, Arg1: NoVal,
					Block: exitBlk, PhysReg: RegNone, HomeSlot: NoSlot,
					IsGCRef: f.Nodes[v].IsGCRef, RefKind: f.Nodes[v].RefKind,
				})
			inLoopDef[v] = cid
			copies = SlabAppendOne(f.TmpSlab, copies, cid)
			outUses.addExtra(v, exitBlk)
		}
		eb.Nodes = SlabPrependU16(f.Slab, copies, eb.Nodes)
		// Rewrite all outside uses of v to inLoopDef[v].
		for _, bid := range candBlks {
			remap := func(v *uint16) {
				if c, ok := inLoopDef[*v]; ok && c != NoVal {
					*v = c
					outUses.addExtra(c, bid)
				}
			}
			b := &f.Blocks[bid]
			if b.TermCond != NoVal {
				remap(&b.TermCond)
			}
			for _, nid := range b.Phis {
				if f.Nodes[nid].Dead {
					continue
				}
				p := &f.Phis[f.Nodes[nid].Arg0]
				for i := uint16(0); i < p.InCount; i++ {
					inp := &f.PhiInputs[p.InStart+uint32(i)]
					if inp.Pred != NoBlock && rpoIdx[inp.Pred] >= 0 && !inLoop(inp.Pred) {
						remap(&inp.Val)
					}
				}
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() || (bid == exitBlk && nd.Op == OpCopy && inLoopDef[nd.Arg0] == nid) {
					continue
				}
				f.VisitNodeArgs(nd, remap)
			}
		}
	}
}

// splitOuterLoopGaps implements Switchyard Section 2.3 outer-loop use-gap
// lending (LiveIn(L) \ UsedIn(L)): when a loop L has high register pressure
// and outer values are live across L with zero uses inside L, spill them once
// in L's dominating preheader (OpSpillGap) and reload them once at L's
// dominating exit block (OpReloadGap), freeing their registers for L's body.
func (zc *zRareFunc) splitOuterLoopGaps() {
	f := zc.Func
	nBlocks := len(f.Blocks)
	if nBlocks < 4 || len(f.RPO) < 4 {
		return
	}
	if cap(f.RARPOIdx) < nBlocks {
		f.RARPOIdx = SlabMakeNoZero[int](f.Slab, nBlocks)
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
	if cap(f.RAIdom) < nBlocks {
		f.RAIdom = SlabMakeNoZero[int](f.Slab, nBlocks)
	} else {
		f.RAIdom = f.RAIdom[:nBlocks]
	}
	idom := f.RAIdom
	for i := range idom {
		idom[i] = -1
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
		(&zRareFunc{f}).cseDominatedGCV6Metadata(domIn, domOut)
	}

	tmpMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(tmpMark)
	reachEpoch := SlabMake[uint32](f.TmpSlab, nBlocks)
	var curReach uint32
	bfsQ := SlabCap[uint16](f.TmpSlab, max(64, nBlocks))
	phiBlocks := SlabCap[uint16](f.TmpSlab, max(16, nBlocks/4))
	for _, bid := range f.RPO {
		if len(f.Blocks[bid].Phis) > 0 {
			phiBlocks = append(phiBlocks, bid)
		}
	}
	var inLoopEpoch, usedOuterEpoch, candEpoch, blockedEpoch []uint32
	var curNodeEpoch uint32
	candList := make([]uint16, 0, 32)

	for _, hdrID := range f.RPO {
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		if hdrRPO <= 0 {
			continue
		}
		endRPO := hdrRPO
		var preID uint16 = NoBlock
		preCount := 0
		for _, p := range hdr.Preds {
			pr := rpoIdx[p]
			if pr < 0 {
				continue
			}
			if pr >= hdrRPO {
				if pr > endRPO {
					endRPO = pr
				}
			} else {
				preID = p
				preCount++
			}
		}
		if hdr.LoopEndBlk != NoBlock && rpoIdx[hdr.LoopEndBlk] > endRPO {
			endRPO = rpoIdx[hdr.LoopEndBlk]
		}
		if preCount != 1 || preID == NoBlock || f.Blocks[preID].Term != TermJump {
			continue
		}
		// Find unique post-loop exit block (all loop exits from hdr-dominated blocks must target exitBlk).
		var exitBlk uint16 = NoBlock
		badExit := false
		checkSucc := func(s uint16) {
			if s == NoBlock || rpoIdx[s] < 0 {
				return
			}
			sr := rpoIdx[s]
			if sr < hdrRPO {
				badExit = true
			} else if sr > endRPO || !dominates(hdrID, s) {
				if exitBlk == NoBlock {
					exitBlk = s
				} else if exitBlk != s {
					badExit = true
				}
			}
		}
		for ri := hdrRPO; ri <= endRPO && !badExit; ri++ {
			bid := f.RPO[ri]
			if !dominates(hdrID, bid) {
				continue
			}
			b := &f.Blocks[bid]
			switch b.Term {
			case TermJump:
				checkSucc(b.Succ0)
			case TermBranch:
				checkSucc(b.Succ0)
				checkSucc(b.Succ1)
			case TermBrTable:
				checkSucc(b.Succ0)
				for k := uint32(0); k < b.TableCount; k++ {
					checkSucc(f.TableTargets[b.TableStart+k])
				}
			}
		}
		if badExit || exitBlk == NoBlock {
			continue
		}
		// Verify every predecessor of exitBlk is inside L and dominated by hdrID,
		// so preID strictly dominates both L and exitBlk.
		eb := &f.Blocks[exitBlk]
		validPreds := true
		for _, p := range eb.Preds {
			pr := rpoIdx[p]
			if pr < 0 {
				continue
			}
			if pr < hdrRPO || pr > endRPO || !dominates(hdrID, p) {
				validPreds = false
				break
			}
		}
		if !validPreds {
			continue
		}

		// Compute reachFromExit (BFS from exitBlk).
		curReach++
		bfsQ = bfsQ[:0]
		reachEpoch[exitBlk] = curReach
		bfsQ = append(bfsQ, exitBlk)
		for qi := 0; qi < len(bfsQ); qi++ {
			b := &f.Blocks[bfsQ[qi]]
			pushS := func(s uint16) {
				if s != NoBlock && rpoIdx[s] >= 0 && reachEpoch[s] != curReach {
					reachEpoch[s] = curReach
					bfsQ = append(bfsQ, s)
				}
			}
			switch b.Term {
			case TermJump:
				pushS(b.Succ0)
			case TermBranch:
				pushS(b.Succ0)
				pushS(b.Succ1)
			case TermBrTable:
				pushS(b.Succ0)
				for k := uint32(0); k < b.TableCount; k++ {
					pushS(f.TableTargets[b.TableStart+k])
				}
			}
		}

		// Mark values used or defined inside L, and compute exact lower bound on
		// simultaneously live registers inside L (loop Phis + loop-invariant outer uses).
		nNodes := len(f.Nodes)
		if cap(inLoopEpoch) < nNodes || cap(usedOuterEpoch) < nNodes || cap(candEpoch) < nNodes || cap(blockedEpoch) < nNodes {
			inLoopEpoch = SlabMake[uint32](f.TmpSlab, nNodes+256)
			usedOuterEpoch = SlabMake[uint32](f.TmpSlab, nNodes+256)
			candEpoch = SlabMake[uint32](f.TmpSlab, nNodes+256)
			blockedEpoch = SlabMake[uint32](f.TmpSlab, nNodes+256)
			curNodeEpoch = 0
		} else {
			prevLen := len(inLoopEpoch)
			inLoopEpoch = inLoopEpoch[:nNodes]
			usedOuterEpoch = usedOuterEpoch[:nNodes]
			candEpoch = candEpoch[:nNodes]
			blockedEpoch = blockedEpoch[:nNodes]
			if curNodeEpoch == 0 {
				clear(inLoopEpoch)
				clear(usedOuterEpoch)
				clear(candEpoch)
				clear(blockedEpoch)
			} else if nNodes > prevLen {
				clear(inLoopEpoch[prevLen:])
				clear(usedOuterEpoch[prevLen:])
				clear(candEpoch[prevLen:])
				clear(blockedEpoch[prevLen:])
			}
		}
		curNodeEpoch++
		loopGPPhis, loopFPPhis := 0, 0
		usedOuterGP, usedOuterFP := 0, 0
		preRPO := rpoIdx[preID]
		markInLoop := func(v uint16) {
			if v == NoVal || int(v) >= nNodes {
				return
			}
			inLoopEpoch[v] = curNodeEpoch
			if usedOuterEpoch[v] != curNodeEpoch {
				nd := &f.Nodes[v]
				if !nd.Dead && !nd.Op.IsConst() && nd.Op.HasResult() && rpoIdx[nd.Block] >= 0 && rpoIdx[nd.Block] <= preRPO {
					usedOuterEpoch[v] = curNodeEpoch
					if (nd.Typ).IsFPBank() {
						usedOuterFP++
					} else {
						usedOuterGP++
					}
				}
			}
		}
		for ri := hdrRPO; ri <= endRPO; ri++ {
			b := &f.Blocks[f.RPO[ri]]
			if b.TermCond != NoVal {
				markInLoop(b.TermCond)
			}
			for _, nid := range b.Phis {
				if f.Nodes[nid].Dead {
					continue
				}
				inLoopEpoch[nid] = curNodeEpoch
				if ri == hdrRPO {
					if (f.Nodes[nid].Typ).IsFPBank() {
						loopFPPhis++
					} else {
						loopGPPhis++
					}
				}
				p := &f.Phis[f.Nodes[nid].Arg0]
				for i := uint16(0); i < p.InCount; i++ {
					markInLoop(f.PhiInputs[p.InStart+uint32(i)].Val)
				}
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				if nd.Op.HasResult() {
					inLoopEpoch[nid] = curNodeEpoch
				}
				f.forEachNodeUse(nd, markInLoop)
			}
		}

		// Collect outer values (defined before hdrRPO, not used inside L) that are
		// used in blocks reachable from exitBlk. Block any value that has a
		// reachable use NOT dominated by exitBlk (e.g. an outer loop header).
		candList = candList[:0]
		noteReachUse := func(domExit bool, v uint16) {
			if v == NoVal || int(v) >= nNodes || inLoopEpoch[v] == curNodeEpoch {
				return
			}
			nd := &f.Nodes[v]
			if nd.Dead || nd.Op.IsConst() || !nd.Op.HasResult() || nd.Op == OpHostConstBase || (f.HasGCAlloc && nd.IsGCRef) {
				return
			}
			vr := rpoIdx[nd.Block]
			if vr < 0 || vr > preRPO {
				return
			}
			if !domExit {
				blockedEpoch[v] = curNodeEpoch
			} else if candEpoch[v] != curNodeEpoch {
				candEpoch[v] = curNodeEpoch
				candList = append(candList, v)
			}
		}
		for _, bid := range bfsQ {
			domExit := dominates(exitBlk, bid)
			b := &f.Blocks[bid]
			if b.TermCond != NoVal {
				noteReachUse(domExit, b.TermCond)
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				f.forEachNodeUse(nd, func(v uint16) { noteReachUse(domExit, v) })
			}
		}
		// Check Phi inputs whose predecessor is reachable from exitBlk.
		for _, bid := range phiBlocks {
			b := &f.Blocks[bid]
			for _, nid := range b.Phis {
				if f.Nodes[nid].Dead {
					continue
				}
				p := &f.Phis[f.Nodes[nid].Arg0]
				for i := uint16(0); i < p.InCount; i++ {
					inp := f.PhiInputs[p.InStart+uint32(i)]
					if inp.Pred != NoBlock && reachEpoch[inp.Pred] == curReach {
						noteReachUse(dominates(exitBlk, inp.Pred), inp.Val)
					}
				}
			}
		}

		var gpCands, fpCands []uint16
		for _, v := range candList {
			if blockedEpoch[v] != curNodeEpoch {
				if (f.Nodes[v].Typ).IsFPBank() {
					fpCands = append(fpCands, v)
				} else {
					gpCands = append(gpCands, v)
				}
			}
		}
		var toSplit []uint16
		// Only split when simultaneously live values across L exceed the target's
		// comfortable register budget, and split only the excess candidates so outer
		// values that still fit in registers stay live without spill/reload traffic.
		tgt := f.target()
		gpBudget := len(tgt.Regs.GPCallerOrder) + len(tgt.Regs.GPCalleeOrder) - 2
		if gpBudget < 8 {
			gpBudget = 8
		}
		fpBudget := len(tgt.Regs.FPCallerOrder) + len(tgt.Regs.FPCalleeOrder) - 2
		if fpBudget < 10 {
			fpBudget = 10
		}
		sortColdestFirst := func(cands []uint16) {
			if len(cands) <= 1 {
				return
			}
			sortInPlace(len(cands), func(i, j int) bool {
				a, b := cands[i], cands[j]
				na, nb := &f.Nodes[a], &f.Nodes[b]
				da, db := f.Blocks[na.Block].LoopDepth, f.Blocks[nb.Block].LoopDepth
				if da != db {
					return da < db
				}
				pa, pb := na.Op == OpPhi, nb.Op == OpPhi
				if pa != pb {
					return !pa && pb
				}
				return a < b
			}, func(i, j int) { cands[i], cands[j] = cands[j], cands[i] })
		}
		if len(gpCands) > 0 && loopGPPhis+usedOuterGP+len(gpCands) > gpBudget {
			excess := loopGPPhis + usedOuterGP + len(gpCands) - gpBudget
			if excess > len(gpCands) {
				excess = len(gpCands)
			}
			if excess < len(gpCands) {
				sortColdestFirst(gpCands)
			}
			toSplit = append(toSplit, gpCands[:excess]...)
		}
		if len(fpCands) > 0 && loopFPPhis+usedOuterFP+len(fpCands) > fpBudget {
			excess := loopFPPhis + usedOuterFP + len(fpCands) - fpBudget
			if excess > len(fpCands) {
				excess = len(fpCands)
			}
			if excess < len(fpCands) {
				sortColdestFirst(fpCands)
			}
			toSplit = append(toSplit, fpCands[:excess]...)
		}
		if len(toSplit) == 0 {
			continue
		}
		if len(toSplit) > 32 {
			toSplit = toSplit[:32]
		}
		if len(f.Nodes)+2*len(toSplit) >= MaxNodes || f.NumGapSlots+len(toSplit) > 256 {
			continue
		}

		remapVal := make(map[uint16]uint16, len(toSplit))
		reloads := SlabCap[uint16](f.TmpSlab, len(toSplit))
		for _, v := range toSplit {
			slot := uint32(f.NumGapSlots)
			f.NumGapSlots++
			spillID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: OpSpillGap, Typ: f.Nodes[v].Typ, Arg0: v, Arg1: NoVal,
					Imm32: slot, Block: preID, PhysReg: RegNone, HomeSlot: NoSlot,
				})
			f.Blocks[preID].Nodes = SlabAppendOne(f.Slab,

				f.Blocks[preID].Nodes, spillID)

			rlSub := uint8(0)
			rlImm := uint64(0)
			origV := v
			for steps := 0; steps < 6 && origV != NoVal && int(origV) < len(f.Nodes); steps++ {
				on := &f.Nodes[origV]
				if on.Op == OpCopy {
					origV = on.Arg0
					continue
				}
				if on.Op == OpReloadGap && on.Sub == 1 {
					rlSub = 1
					rlImm = on.Imm64
					break
				}
				if on.Op == OpReloadGap && on.Sub == 2 {
					origV = uint16(on.Imm64)
					continue
				}
				break
			}
			if rlSub == 0 && origV != NoVal && int(origV) < len(f.Nodes) {
				if f.Nodes[origV].Op == OpConstI32 {
					rlSub = 1
					rlImm = f.Nodes[origV].Imm64
				} else {
					rlSub = 2
					rlImm = uint64(origV)
				}
			}
			reloadID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: OpReloadGap, Typ: f.Nodes[v].Typ, Sub: rlSub, Arg0: NoVal, Arg1: NoVal,
					Imm32: slot, Imm64: rlImm, Block: exitBlk, PhysReg: RegNone, HomeSlot: NoSlot,
				})
			reloads = SlabAppendOne(f.TmpSlab, reloads, reloadID)
			remapVal[v] = reloadID
		}
		eb.Nodes = SlabPrependU16(f.Slab, reloads, eb.Nodes)

		remap := func(v *uint16) {
			if nv, ok := remapVal[*v]; ok {
				*v = nv
			}
		}
		for _, bid := range bfsQ {
			if !dominates(exitBlk, bid) {
				continue
			}
			b := &f.Blocks[bid]
			if b.TermCond != NoVal {
				remap(&b.TermCond)
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() || nd.Op == OpReloadGap {
					continue
				}
				f.VisitNodeArgs(nd, remap)
			}
		}
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			for _, nid := range b.Phis {
				if f.Nodes[nid].Dead {
					continue
				}
				p := &f.Phis[f.Nodes[nid].Arg0]
				for i := uint16(0); i < p.InCount; i++ {
					inp := &f.PhiInputs[p.InStart+uint32(i)]
					if inp.Pred != NoBlock && reachEpoch[inp.Pred] == curReach && dominates(exitBlk, inp.Pred) {
						remap(&inp.Val)
					}
				}
			}
		}
	}
}
func (f *Func) markPreRegAllocFusions() {
	n := len(f.Nodes)
	if cap(f.Fused) < n {
		f.Fused = SlabMake[bool](f.Slab, n+64)[:n]
	} else {
		f.Fused = f.Fused[:n]
		clear(f.Fused)
	}
	if cap(f.RAUseCount) < n {
		f.RAUseCount = SlabMake[uint16](f.Slab, n)
	} else {
		f.RAUseCount = f.RAUseCount[:n]
		clear(f.RAUseCount)
	}
	useCount := f.RAUseCount
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, pnid := range b.Phis {
			if f.Nodes[pnid].Dead {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			for i := uint16(0); i < p.InCount; i++ {
				v := f.PhiInputs[p.InStart+uint32(i)].Val
				if v != NoVal && int(v) < n {
					useCount[v]++
				}
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			switch nd.Op {
			case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpReturn:
				for i := uint16(0); i < nd.Arg1; i++ {
					v := f.ExtraArgs[nd.Arg0+i]
					if v != NoVal && int(v) < n {
						useCount[v]++
					}
				}
				if nd.Op == OpCallIndirect && nd.Arg2 != NoVal && int(nd.Arg2) < n {
					useCount[nd.Arg2]++
				}
			case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
				if nd.Arg0 != NoVal && int(nd.Arg0) < n {
					useCount[nd.Arg0]++
				}
				if nd.Arg1 != NoVal && int(nd.Arg1) < n {
					useCount[nd.Arg1]++
				}
				if nd.Arg2 != NoVal && int(nd.Arg2) < n {
					useCount[nd.Arg2]++
				}
			case OpParam, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop:
			case OpLoad:
				if nd.Arg0 != NoVal && int(nd.Arg0) < n {
					useCount[nd.Arg0]++
				}
				if nd.Sub&MemConstBaseFlag != 0 && nd.Arg2 != NoVal && int(nd.Arg2) < n {
					useCount[nd.Arg2]++
				}
			case OpStore:
				if nd.Arg0 != NoVal && int(nd.Arg0) < n {
					useCount[nd.Arg0]++
				}
				if nd.Arg1 != NoVal && int(nd.Arg1) < n {
					useCount[nd.Arg1]++
				}
				if nd.Sub&MemConstBaseFlag != 0 && nd.Arg2 != NoVal && int(nd.Arg2) < n {
					useCount[nd.Arg2]++
				}
			default:
				if nd.Arg0 != NoVal && int(nd.Arg0) < n {
					useCount[nd.Arg0]++
				}
				if nd.Arg1 != NoVal && int(nd.Arg1) < n && nd.Op != OpCopy && nd.Op != OpHostBase && nd.Op != OpGlobalSet && nd.Op != OpSpillGap {
					useCount[nd.Arg1]++
				}
			}
		}
		if b.TermCond != NoVal && int(b.TermCond) < n {
			useCount[b.TermCond]++
		}
	}

	// Belt-and-suspenders: kill any dead 0-use Phis before regalloc so an empty-range
	// Phi can never collide with a live Phi at a block header.
	if len(f.Phis) > 0 {
		for changed := true; changed; {
			changed = false
			for _, bid := range f.RPO {
				for _, pnid := range f.Blocks[bid].Phis {
					if f.Nodes[pnid].Dead || useCount[pnid] != 0 {
						continue
					}
					f.Nodes[pnid].Dead = true
					changed = true
					p := &f.Phis[f.Nodes[pnid].Arg0]
					for i := uint16(0); i < p.InCount; i++ {
						v := f.PhiInputs[p.InStart+uint32(i)].Val
						if v != NoVal && int(v) < n && useCount[v] > 0 {
							useCount[v]--
						}
					}
				}
			}
		}
	}

	hasFusedInput := func(nd *Node) bool {
		if nd.Arg0 != NoVal && int(nd.Arg0) < n && f.Fused[nd.Arg0] {
			return true
		}
		if nd.Arg1 != NoVal && int(nd.Arg1) < n && f.Fused[nd.Arg1] {
			return true
		}
		return false
	}
	switch f.targetArch() {
	case ArchAMD64:
		f.markPreRegAllocFusionsAMD64(n, useCount, hasFusedInput)
		return
	case ArchRISCV64:
		(&zRareFunc{f}).markPreRegAllocFusionsRISCV64(n, useCount, hasFusedInput)
		return
	}
	isConstShift := func(v uint16, is64 bool) bool {
		if v == NoVal || int(v) >= n || useCount[v] != 1 || f.Fused[v] {
			return false
		}
		sn := &f.Nodes[v]
		if sn.Dead || sn.Arg1 == NoVal || int(sn.Arg1) >= n || hasFusedInput(sn) {
			return false
		}
		if !is64 {
			return (sn.Op == OpI32Shl || sn.Op == OpI32ShrU || sn.Op == OpI32ShrS) && f.Nodes[sn.Arg1].Op == OpConstI32
		}
		return (sn.Op == OpI64Shl || sn.Op == OpI64ShrU || sn.Op == OpI64ShrS) && f.Nodes[sn.Arg1].Op == OpConstI64
	}
	// isConstRot matches single-use constant rotates (ROTR/ROTL) which AArch64
	// logical ALU ops (AND/ORR/EOR) can fuse via RegShiftROR in 1 instruction.
	isConstRot := func(v uint16, is64 bool) bool {
		if v == NoVal || int(v) >= n || useCount[v] != 1 || f.Fused[v] {
			return false
		}
		sn := &f.Nodes[v]
		if sn.Dead || hasFusedInput(sn) {
			return false
		}
		if !is64 {
			if sn.Op != OpI32Rotr && sn.Op != OpI32Rotl {
				return false
			}
			return sn.Arg0 != NoVal && int(sn.Arg0) < n && !f.Nodes[sn.Arg0].Op.IsConst() &&
				sn.Arg1 != NoVal && int(sn.Arg1) < n && f.Nodes[sn.Arg1].Op == OpConstI32
		}
		if sn.Op != OpI64Rotr && sn.Op != OpI64Rotl {
			return false
		}
		return sn.Arg0 != NoVal && int(sn.Arg0) < n && !f.Nodes[sn.Arg0].Op.IsConst() &&
			sn.Arg1 != NoVal && int(sn.Arg1) < n && f.Nodes[sn.Arg1].Op == OpConstI64
	}
	// isFusableMul matches single-use multiplies for non-adjacent MADD/MSUB/SMADDL/UMADDL
	// and (3|5|9)<<k shifted-ADD+ADD/SUB strength reductions.
	isFusableMul := func(v uint16, is64, allowWidened bool) bool {
		if v == NoVal || int(v) >= n || useCount[v] != 1 || f.Fused[v] {
			return false
		}
		mn := &f.Nodes[v]
		if mn.Dead {
			return false
		}
		hasFused := hasFusedInput(mn)
		if !is64 {
			if mn.Op != OpI32Mul || hasFused {
				return false
			}
		} else {
			if mn.Op != OpI64Mul || (!allowWidened && hasFused) {
				return false
			}
		}
		if mn.Arg0 == NoVal || int(mn.Arg0) >= n || mn.Arg1 == NoVal || int(mn.Arg1) >= n {
			return false
		}
		c0 := f.Nodes[mn.Arg0].Op.IsConst()
		c1 := f.Nodes[mn.Arg1].Op.IsConst()
		if c0 || c1 {
			if hasFused || (c0 && c1) {
				return false
			}
			var cVal uint64
			if c1 {
				cVal = f.Nodes[mn.Arg1].Imm64
			} else {
				cVal = f.Nodes[mn.Arg0].Imm64
			}
			if !is64 {
				cVal = uint64(uint32(cVal))
			}
			if cVal == 0 {
				return false
			}
			tz := bits.TrailingZeros64(cVal)
			odd := cVal >> uint(tz)
			maxTz := 31
			if is64 {
				maxTz = 63
			}
			return tz <= maxTz && (odd == 3 || odd == 5 || odd == 9)
		}
		return true
	}
	isBitNot := func(v uint16, is64 bool) bool {
		if v == NoVal || int(v) >= n || useCount[v] != 1 || f.Fused[v] {
			return false
		}
		sn := &f.Nodes[v]
		if sn.Dead || sn.Arg0 == NoVal || sn.Arg1 == NoVal || hasFusedInput(sn) {
			return false
		}
		if !is64 {
			if sn.Op != OpI32Xor {
				return false
			}
			return (f.Nodes[sn.Arg1].Op == OpConstI32 && uint32(f.Nodes[sn.Arg1].Imm64) == 0xFFFFFFFF && !f.Nodes[sn.Arg0].Op.IsConst()) ||
				(f.Nodes[sn.Arg0].Op == OpConstI32 && uint32(f.Nodes[sn.Arg0].Imm64) == 0xFFFFFFFF && !f.Nodes[sn.Arg1].Op.IsConst())
		}
		if sn.Op != OpI64Xor {
			return false
		}
		return (f.Nodes[sn.Arg1].Op == OpConstI64 && f.Nodes[sn.Arg1].Imm64 == ^uint64(0) && !f.Nodes[sn.Arg0].Op.IsConst()) ||
			(f.Nodes[sn.Arg0].Op == OpConstI64 && f.Nodes[sn.Arg0].Imm64 == ^uint64(0) && !f.Nodes[sn.Arg1].Op.IsConst())
	}

	// Track per-block call epoch so we never stretch a fusion across an intervening call.
	isU32Widen := func(v uint16, reqUses uint16) bool {
		if v == NoVal || int(v) >= n || useCount[v] != reqUses || f.Fused[v] {
			return false
		}
		wn := &f.Nodes[v]
		if wn.Dead || hasFusedInput(wn) || wn.Arg0 == NoVal || f.Nodes[wn.Arg0].Op.IsConst() {
			return false
		}
		if wn.Op == OpI64ExtendI32U {
			return true
		}
		if wn.Op == OpI64And && wn.Arg1 != NoVal && f.Nodes[wn.Arg1].Op == OpConstI64 && f.Nodes[wn.Arg1].Imm64 == 0xFFFFFFFF {
			return true
		}
		return false
	}
	isKnownU32 := func(v uint16) bool {
		if v == NoVal || int(v) >= n {
			return false
		}
		wn := &f.Nodes[v]
		if wn.Dead {
			return false
		}
		switch wn.Op {
		case OpI64ExtendI32U:
			return true
		case OpI64ShrU:
			return wn.Arg1 != NoVal && f.Nodes[wn.Arg1].Op == OpConstI64 && (f.Nodes[wn.Arg1].Imm64&63) >= 32
		case OpI64And:
			return wn.Arg1 != NoVal && f.Nodes[wn.Arg1].Op == OpConstI64 && f.Nodes[wn.Arg1].Imm64 <= 0xFFFFFFFF
		case OpLoad:
			sub := wn.Sub &^ MemFlagMask
			return sub == MemI8U || sub == MemI16U || sub == MemI32U
		case OpConstI64:
			return wn.Imm64 <= 0xFFFFFFFF
		}
		return false
	}
	isS32Widen := func(v uint16, reqUses uint16) bool {
		if v == NoVal || int(v) >= n || useCount[v] != reqUses || f.Fused[v] {
			return false
		}
		wn := &f.Nodes[v]
		return !wn.Dead && wn.Op == OpI64ExtendI32S && !hasFusedInput(wn) && wn.Arg0 != NoVal && !f.Nodes[wn.Arg0].Op.IsConst()
	}

	if cap(f.RADefEpoch) < n {
		f.RADefEpoch = SlabMake[uint16](f.Slab, n)
	} else {
		f.RADefEpoch = f.RADefEpoch[:n]
		clear(f.RADefEpoch)
	}
	defEpoch := f.RADefEpoch
	isIntCmp := func(v, bid, epoch uint16) bool {
		if v == NoVal || int(v) >= n || f.Fused[v] || useCount[v] != 1 {
			return false
		}
		cn := &f.Nodes[v]
		return !cn.Dead && cn.Block == bid && defEpoch[v] == epoch && ((cn.Op >= OpI32Eq && cn.Op <= OpI64GeU) || cn.Op == OpI32Eqz || cn.Op == OpI64Eqz) && !hasFusedInput(cn)
	}
	isCmpLeaf := func(v, bid, epoch uint16) bool {
		if isIntCmp(v, bid, epoch) {
			return true
		}
		if v == NoVal || int(v) >= n || f.Fused[v] || useCount[v] != 1 {
			return false
		}
		cn := &f.Nodes[v]
		return !cn.Dead && cn.Block == bid && defEpoch[v] == epoch && cn.Op >= OpF32Eq && cn.Op <= OpF64Ge && !hasFusedInput(cn)
	}
	isTestAndEqzLeaf := func(v, bid, epoch uint16) bool {
		if v == NoVal || int(v) >= n || f.Fused[v] || useCount[v] != 1 {
			return false
		}
		cn := &f.Nodes[v]
		if cn.Dead || cn.Block != bid || defEpoch[v] != epoch || cn.Arg0 == NoVal || int(cn.Arg0) >= n || !f.Fused[cn.Arg0] {
			return false
		}
		an := &f.Nodes[cn.Arg0]
		return (cn.Op == OpI32Eqz && an.Op == OpI32And) || (cn.Op == OpI64Eqz && an.Op == OpI64And)
	}
	var canCmpChain func(v, bid, epoch uint16, depth int) bool
	canCmpChain = func(v, bid, epoch uint16, depth int) bool {
		if isCmpLeaf(v, bid, epoch) || (depth > 0 && isTestAndEqzLeaf(v, bid, epoch)) {
			return true
		}
		if depth >= 8 || v == NoVal || int(v) >= n || f.Fused[v] || useCount[v] != 1 {
			return false
		}
		cn := &f.Nodes[v]
		if cn.Dead || cn.Block != bid || defEpoch[v] != epoch || (cn.Op != OpI32Or && cn.Op != OpI32And) || hasFusedInput(cn) {
			return false
		}
		// Keep float FCCMP chains short (<=2 chained FCCMPs) so deep 5-way float
		// predicates don't serialize on NZCV flags.
		if depth >= 2 && cn.Arg1 != NoVal && int(cn.Arg1) < n && f.Nodes[cn.Arg1].Op >= OpF32Eq && f.Nodes[cn.Arg1].Op <= OpF64Ge {
			return false
		}
		if canCmpChain(cn.Arg0, bid, epoch, depth+1) && isCmpLeaf(cn.Arg1, bid, epoch) {
			return true
		}
		if isTestAndEqzLeaf(cn.Arg1, bid, epoch) && isCmpLeaf(cn.Arg0, bid, epoch) {
			cn.Arg0, cn.Arg1 = cn.Arg1, cn.Arg0
			return true
		}
		return false
	}
	var markCmpChain func(v uint16)
	markCmpChain = func(v uint16) {
		f.Fused[v] = true
		cn := &f.Nodes[v]
		if cn.Op == OpI32Or || cn.Op == OpI32And {
			markCmpChain(cn.Arg0)
			f.Fused[cn.Arg1] = true
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		epoch := uint16(1)
		isNearNode := func(v uint16, ni int) bool {
			lo := ni - 8
			if lo < 0 {
				lo = 0
			}
			for k := ni - 1; k >= lo; k-- {
				if b.Nodes[k] == v {
					return true
				}
			}
			return false
		}
		for ni, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op.IsConst() && nd.Remat) || nd.Op == OpParam || nd.Op == OpPhi || nd.Op == OpNop {
				continue
			}
			if nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc {
				epoch++
				defEpoch[nid] = epoch
				continue
			}
			defEpoch[nid] = epoch
			switch nd.Op {
			case OpGCV6ArrayLen, OpGCV6StructGet, OpGCV6StructSet:
				// Fuse single-use same-epoch OpGCV6Decode(ref) into X16 decode cache,
				// freeing a GP register and reusing X16 across consecutive accesses.
				if (nd.Op != OpGCV6StructSet || nd.Sub&MemRefBarrierFlag == 0) &&
					nd.Arg0 != NoVal && int(nd.Arg0) < n && useCount[nd.Arg0] == 1 && !f.Fused[nd.Arg0] {
					dn := &f.Nodes[nd.Arg0]
					if !dn.Dead && dn.Op == OpGCV6Decode && dn.Block == bid && defEpoch[nd.Arg0] == epoch &&
						dn.Arg0 != NoVal && !hasFusedInput(dn) {
						f.Fused[nd.Arg0] = true
					}
				}
			case OpSelect:
				c := nd.Arg2
				if c != NoVal && int(c) < n && !f.Fused[c] && useCount[c] == 1 && f.Nodes[c].Block == bid && defEpoch[c] == epoch {
					cn := &f.Nodes[c]
					if cn.Op.IsCompare() && !hasFusedInput(cn) {
						f.Fused[c] = true
					} else if (cn.Op == OpI32Or || cn.Op == OpI32And) && canCmpChain(c, bid, epoch, 0) {
						markCmpChain(c)
					}
				}
				// CINC fusion: select(x + 1, x, c) or select(x, x + 1, c) -> CSINC d, x, x, cc.
				if (nd.Typ == MtI32 || nd.Typ == MtI64) && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
					isAdd1Of := func(addID, baseID uint16) bool {
						if int(addID) >= n || f.Fused[addID] || useCount[addID] != 1 {
							return false
						}
						an := &f.Nodes[addID]
						if an.Dead || an.Block != bid || defEpoch[addID] != epoch || hasFusedInput(an) {
							return false
						}
						if nd.Typ == MtI32 && an.Op == OpI32Add {
							return (an.Arg0 == baseID && an.Arg1 != NoVal && f.Nodes[an.Arg1].Op == OpConstI32 && f.Nodes[an.Arg1].Imm64 == 1) ||
								(an.Arg1 == baseID && an.Arg0 != NoVal && f.Nodes[an.Arg0].Op == OpConstI32 && f.Nodes[an.Arg0].Imm64 == 1)
						}
						if nd.Typ == MtI64 && an.Op == OpI64Add {
							return (an.Arg0 == baseID && an.Arg1 != NoVal && f.Nodes[an.Arg1].Op == OpConstI64 && f.Nodes[an.Arg1].Imm64 == 1) ||
								(an.Arg1 == baseID && an.Arg0 != NoVal && f.Nodes[an.Arg0].Op == OpConstI64 && f.Nodes[an.Arg0].Imm64 == 1)
						}
						return false
					}
					if isAdd1Of(nd.Arg0, nd.Arg1) && !f.Nodes[nd.Arg1].Op.IsConst() {
						f.Fused[nd.Arg0] = true
					} else if isAdd1Of(nd.Arg1, nd.Arg0) && !f.Nodes[nd.Arg0].Op.IsConst() {
						f.Fused[nd.Arg1] = true
					} else {
						// CSINV fusion: select(~y, x, c) or select(x, ~y, c) -> CSINV d, x, y, cc.
						isBitNot := func(notID uint16) bool {
							if int(notID) >= n || f.Fused[notID] || useCount[notID] != 1 {
								return false
							}
							xn := &f.Nodes[notID]
							if xn.Dead || xn.Block != bid || defEpoch[notID] != epoch || hasFusedInput(xn) {
								return false
							}
							if nd.Typ == MtI32 && xn.Op == OpI32Xor {
								return (xn.Arg1 != NoVal && f.Nodes[xn.Arg1].Op == OpConstI32 && uint32(f.Nodes[xn.Arg1].Imm64) == 0xFFFFFFFF && !f.Nodes[xn.Arg0].Op.IsConst()) ||
									(xn.Arg0 != NoVal && f.Nodes[xn.Arg0].Op == OpConstI32 && uint32(f.Nodes[xn.Arg0].Imm64) == 0xFFFFFFFF && !f.Nodes[xn.Arg1].Op.IsConst())
							}
							if nd.Typ == MtI64 && xn.Op == OpI64Xor {
								return (xn.Arg1 != NoVal && f.Nodes[xn.Arg1].Op == OpConstI64 && f.Nodes[xn.Arg1].Imm64 == ^uint64(0) && !f.Nodes[xn.Arg0].Op.IsConst()) ||
									(xn.Arg0 != NoVal && f.Nodes[xn.Arg0].Op == OpConstI64 && f.Nodes[xn.Arg0].Imm64 == ^uint64(0) && !f.Nodes[xn.Arg1].Op.IsConst())
							}
							return false
						}
						if isBitNot(nd.Arg0) && !f.Nodes[nd.Arg1].Op.IsConst() {
							f.Fused[nd.Arg0] = true
						} else if isBitNot(nd.Arg1) && !f.Nodes[nd.Arg0].Op.IsConst() {
							f.Fused[nd.Arg1] = true
						} else {
							// CSNEG fusion: select(0 - y, x, c) or select(x, 0 - y, c) -> CSNEG d, x, y, cc.
							isNeg := func(negID uint16) bool {
								if int(negID) >= n || f.Fused[negID] || useCount[negID] != 1 {
									return false
								}
								sn := &f.Nodes[negID]
								if sn.Dead || sn.Block != bid || defEpoch[negID] != epoch || hasFusedInput(sn) {
									return false
								}
								if nd.Typ == MtI32 && sn.Op == OpI32Sub {
									return sn.Arg0 != NoVal && f.Nodes[sn.Arg0].Op == OpConstI32 && uint32(f.Nodes[sn.Arg0].Imm64) == 0 && !f.Nodes[sn.Arg1].Op.IsConst()
								}
								if nd.Typ == MtI64 && sn.Op == OpI64Sub {
									return sn.Arg0 != NoVal && f.Nodes[sn.Arg0].Op == OpConstI64 && f.Nodes[sn.Arg0].Imm64 == 0 && !f.Nodes[sn.Arg1].Op.IsConst()
								}
								return false
							}
							if isNeg(nd.Arg0) && !f.Nodes[nd.Arg1].Op.IsConst() {
								f.Fused[nd.Arg0] = true
							} else if isNeg(nd.Arg1) && !f.Nodes[nd.Arg0].Op.IsConst() {
								f.Fused[nd.Arg1] = true
							}
						}
					}
				}
			case OpI32Add:
				if nd.NeedOF() {
					continue
				}
				if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch && isConstShift(nd.Arg1, false) {
					f.Fused[nd.Arg1] = true
				} else if nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch && isConstShift(nd.Arg0, false) {
					f.Fused[nd.Arg0] = true
				} else if nd.Arg1 != NoVal && nd.Arg0 != NoVal && !f.Nodes[nd.Arg0].Op.IsConst() && f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch && isNearNode(nd.Arg1, ni) && isFusableMul(nd.Arg1, false, false) {
					f.Fused[nd.Arg1] = true
				} else if nd.Arg0 != NoVal && nd.Arg1 != NoVal && !f.Nodes[nd.Arg1].Op.IsConst() && f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch && isNearNode(nd.Arg0, ni) && isFusableMul(nd.Arg0, false, false) {
					f.Fused[nd.Arg0] = true
				} else if isIntCmp(nd.Arg1, bid, epoch) && nd.Arg0 != NoVal && !f.Nodes[nd.Arg0].Op.IsConst() {
					f.Fused[nd.Arg1] = true
				} else if isIntCmp(nd.Arg0, bid, epoch) && nd.Arg1 != NoVal && !f.Nodes[nd.Arg1].Op.IsConst() {
					f.Fused[nd.Arg0] = true
				}
			case OpI32And, OpI32Or, OpI32Xor:
				if nd.Op == OpI32Or && nd.Arg0 != NoVal && nd.Arg1 != NoVal && nd.Arg0 != nd.Arg1 &&
					f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch &&
					f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch &&
					isConstShift(nd.Arg0, false) && isConstShift(nd.Arg1, false) {
					s0, s1 := &f.Nodes[nd.Arg0], &f.Nodes[nd.Arg1]
					sh0, sh1 := uint8(s0.Imm64), uint8(s1.Imm64)
					if s0.Arg1 != NoVal {
						sh0 = uint8(f.Nodes[s0.Arg1].Imm64) & 31
					}
					if s1.Arg1 != NoVal {
						sh1 = uint8(f.Nodes[s1.Arg1].Imm64) & 31
					}
					if sh0 != 0 && sh1 != 0 && uint32(sh0)+uint32(sh1) == 32 &&
						((s0.Op == OpI32Shl && s1.Op == OpI32ShrU) || (s0.Op == OpI32ShrU && s1.Op == OpI32Shl)) &&
						!f.Nodes[s0.Arg0].Op.IsConst() && !f.Nodes[s1.Arg0].Op.IsConst() {
						f.Fused[nd.Arg0] = true
						f.Fused[nd.Arg1] = true
						break
					}
				}
				if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch && (isConstShift(nd.Arg1, false) || (nd.Arg0 != NoVal && !f.Nodes[nd.Arg0].Op.IsConst() && isConstRot(nd.Arg1, false))) {
					f.Fused[nd.Arg1] = true
				} else if nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch && (isConstShift(nd.Arg0, false) || (nd.Arg1 != NoVal && !f.Nodes[nd.Arg1].Op.IsConst() && isConstRot(nd.Arg0, false))) {
					f.Fused[nd.Arg0] = true
				} else if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch && isBitNot(nd.Arg1, false) && nd.Arg0 != NoVal && !f.Nodes[nd.Arg0].Op.IsConst() {
					f.Fused[nd.Arg1] = true
				} else if nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch && isBitNot(nd.Arg0, false) && nd.Arg1 != NoVal && !f.Nodes[nd.Arg1].Op.IsConst() {
					f.Fused[nd.Arg0] = true
				}
			case OpI64Add:
				if nd.NeedOF() {
					continue
				}
				isExt32 := func(v uint16) bool {
					if v == NoVal || int(v) >= n || useCount[v] != 1 || f.Fused[v] {
						return false
					}
					en := &f.Nodes[v]
					return !en.Dead && en.Block == bid && defEpoch[v] == epoch &&
						(en.Op == OpI64ExtendI32U || en.Op == OpI64ExtendI32S) &&
						en.Arg0 != NoVal && !f.Nodes[en.Arg0].Op.IsConst() && !hasFusedInput(en)
				}
				if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch && isConstShift(nd.Arg1, true) {
					f.Fused[nd.Arg1] = true
				} else if nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch && isConstShift(nd.Arg0, true) {
					f.Fused[nd.Arg0] = true
				} else if nd.Arg1 != NoVal && nd.Arg0 != NoVal && !f.Nodes[nd.Arg0].Op.IsConst() && f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch && isNearNode(nd.Arg1, ni) && isFusableMul(nd.Arg1, true, true) {
					f.Fused[nd.Arg1] = true
				} else if nd.Arg0 != NoVal && nd.Arg1 != NoVal && !f.Nodes[nd.Arg1].Op.IsConst() && f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch && isNearNode(nd.Arg0, ni) && isFusableMul(nd.Arg0, true, true) {
					f.Fused[nd.Arg0] = true
				} else if nd.Arg1 != NoVal && nd.Arg0 != NoVal && !f.Nodes[nd.Arg0].Op.IsConst() && isExt32(nd.Arg1) {
					f.Fused[nd.Arg1] = true
					if en := &f.Nodes[nd.Arg1]; en.Op == OpI64ExtendI32U && isIntCmp(en.Arg0, bid, epoch) {
						f.Fused[en.Arg0] = true
					}
				} else if nd.Arg0 != NoVal && nd.Arg1 != NoVal && !f.Nodes[nd.Arg1].Op.IsConst() && isExt32(nd.Arg0) {
					f.Fused[nd.Arg0] = true
					if en := &f.Nodes[nd.Arg0]; en.Op == OpI64ExtendI32U && isIntCmp(en.Arg0, bid, epoch) {
						f.Fused[en.Arg0] = true
					}
				}
			case OpI64And, OpI64Or, OpI64Xor:
				if nd.Op == OpI64Or && nd.Arg0 != NoVal && nd.Arg1 != NoVal && nd.Arg0 != nd.Arg1 &&
					f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch &&
					f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch &&
					isConstShift(nd.Arg0, true) && isConstShift(nd.Arg1, true) {
					s0, s1 := &f.Nodes[nd.Arg0], &f.Nodes[nd.Arg1]
					sh0 := uint8(f.Nodes[s0.Arg1].Imm64) & 63
					sh1 := uint8(f.Nodes[s1.Arg1].Imm64) & 63
					if sh0 != 0 && sh1 != 0 && uint32(sh0)+uint32(sh1) == 64 &&
						((s0.Op == OpI64Shl && s1.Op == OpI64ShrU) || (s0.Op == OpI64ShrU && s1.Op == OpI64Shl)) &&
						!f.Nodes[s0.Arg0].Op.IsConst() && !f.Nodes[s1.Arg0].Op.IsConst() {
						f.Fused[nd.Arg0] = true
						f.Fused[nd.Arg1] = true
						break
					}
				}
				if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch && (isConstShift(nd.Arg1, true) || (nd.Arg0 != NoVal && !f.Nodes[nd.Arg0].Op.IsConst() && isConstRot(nd.Arg1, true))) {
					f.Fused[nd.Arg1] = true
				} else if nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch && (isConstShift(nd.Arg0, true) || (nd.Arg1 != NoVal && !f.Nodes[nd.Arg1].Op.IsConst() && isConstRot(nd.Arg0, true))) {
					f.Fused[nd.Arg0] = true
				} else if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch && isBitNot(nd.Arg1, true) && nd.Arg0 != NoVal && !f.Nodes[nd.Arg0].Op.IsConst() {
					f.Fused[nd.Arg1] = true
				} else if nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch && isBitNot(nd.Arg0, true) && nd.Arg1 != NoVal && !f.Nodes[nd.Arg1].Op.IsConst() {
					f.Fused[nd.Arg0] = true
				}
			case OpI32Sub:
				if nd.NeedOF() {
					continue
				}
				if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch && isConstShift(nd.Arg1, false) {
					f.Fused[nd.Arg1] = true
				} else if nd.Arg1 != NoVal && nd.Arg0 != NoVal && !f.Nodes[nd.Arg0].Op.IsConst() && f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch && isNearNode(nd.Arg1, ni) && isFusableMul(nd.Arg1, false, false) {
					f.Fused[nd.Arg1] = true
				} else if isIntCmp(nd.Arg0, bid, epoch) && isIntCmp(nd.Arg1, bid, epoch) && nd.Arg0 != nd.Arg1 {
					c0, c1 := &f.Nodes[nd.Arg0], &f.Nodes[nd.Arg1]
					if c0.Arg0 == c1.Arg0 && c0.Arg1 == c1.Arg1 &&
						((c0.Op == OpI32GtS && c1.Op == OpI32LtS) || (c0.Op == OpI32LtS && c1.Op == OpI32GtS) ||
							(c0.Op == OpI32GtU && c1.Op == OpI32LtU) || (c0.Op == OpI32LtU && c1.Op == OpI32GtU) ||
							(c0.Op == OpI64GtS && c1.Op == OpI64LtS) || (c0.Op == OpI64LtS && c1.Op == OpI64GtS) ||
							(c0.Op == OpI64GtU && c1.Op == OpI64LtU) || (c0.Op == OpI64LtU && c1.Op == OpI64GtU)) {
						f.Fused[nd.Arg0] = true
						f.Fused[nd.Arg1] = true
					}
				}
			case OpI64Sub:
				if nd.NeedOF() {
					continue
				}
				if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch && isConstShift(nd.Arg1, true) {
					f.Fused[nd.Arg1] = true
				} else if nd.Arg1 != NoVal && nd.Arg0 != NoVal && !f.Nodes[nd.Arg0].Op.IsConst() && f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch && isNearNode(nd.Arg1, ni) && isFusableMul(nd.Arg1, true, false) {
					f.Fused[nd.Arg1] = true
				} else if nd.Arg1 != NoVal && nd.Arg0 != NoVal && !f.Nodes[nd.Arg0].Op.IsConst() &&
					int(nd.Arg1) < n && useCount[nd.Arg1] == 1 && !f.Fused[nd.Arg1] {
					en := &f.Nodes[nd.Arg1]
					if !en.Dead && en.Block == bid && defEpoch[nd.Arg1] == epoch &&
						(en.Op == OpI64ExtendI32U || en.Op == OpI64ExtendI32S) &&
						en.Arg0 != NoVal && !f.Nodes[en.Arg0].Op.IsConst() && !hasFusedInput(en) {
						f.Fused[nd.Arg1] = true
					}
				}
			case OpI32ShrU, OpI32ShrS:
				// UBFX/SBFX fusion: (x << s1) >>{u,s} s2 when s2 >= s1 && s2 > 0 -> {U,S}BFX d, x, #(s2-s1), #(32-s2).
				if nd.Arg0 != NoVal && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 &&
					f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch && isConstShift(nd.Arg0, false) {
					s0 := &f.Nodes[nd.Arg0]
					if s0.Op == OpI32Shl && !f.Nodes[s0.Arg0].Op.IsConst() {
						sh1 := uint8(f.Nodes[s0.Arg1].Imm64) & 31
						sh2 := uint8(f.Nodes[nd.Arg1].Imm64) & 31
						if sh2 >= sh1 && sh2 > 0 {
							f.Fused[nd.Arg0] = true
						}
					}
				}
			case OpI64ShrU, OpI64ShrS:
				// UBFX/SBFX fusion: (x << s1) >>{u,s} s2 when s2 >= s1 && s2 > 0 -> {U,S}BFX d, x, #(s2-s1), #(64-s2).
				if nd.Arg0 != NoVal && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 &&
					f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch && isConstShift(nd.Arg0, true) {
					s0 := &f.Nodes[nd.Arg0]
					if s0.Op == OpI64Shl && !f.Nodes[s0.Arg0].Op.IsConst() {
						sh1 := uint8(f.Nodes[s0.Arg1].Imm64) & 63
						sh2 := uint8(f.Nodes[nd.Arg1].Imm64) & 63
						if sh2 >= sh1 && sh2 > 0 {
							f.Fused[nd.Arg0] = true
						}
					}
				}
			case OpI64Mul:
				if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
					same0 := f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch
					same1 := f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch
					if nd.Arg0 == nd.Arg1 {
						if same0 && (isU32Widen(nd.Arg0, 2) || isS32Widen(nd.Arg0, 2)) {
							f.Fused[nd.Arg0] = true
						}
					} else if same0 && same1 && isS32Widen(nd.Arg0, 1) && isS32Widen(nd.Arg1, 1) {
						f.Fused[nd.Arg0] = true
						f.Fused[nd.Arg1] = true
					} else if same0 && isU32Widen(nd.Arg0, 1) && isKnownU32(nd.Arg1) {
						f.Fused[nd.Arg0] = true
						if same1 && isU32Widen(nd.Arg1, 1) {
							f.Fused[nd.Arg1] = true
						}
					} else if same1 && isU32Widen(nd.Arg1, 1) && isKnownU32(nd.Arg0) {
						f.Fused[nd.Arg1] = true
					}
				}
			}
		}
		if b.Term == TermBranch && b.TermCond != NoVal && int(b.TermCond) < n && !f.Fused[b.TermCond] {
			c := b.TermCond
			cn := &f.Nodes[c]
			if useCount[c] == 1 && cn.Block == bid && defEpoch[c] == epoch {
				if !hasFusedInput(cn) {
					if (cn.Op == OpI32Or || cn.Op == OpI32And) && canCmpChain(c, bid, epoch, 0) {
						markCmpChain(c)
					} else if cn.Op == OpI32Eqz && cn.Arg0 != NoVal && int(cn.Arg0) < n &&
						!f.Fused[cn.Arg0] && useCount[cn.Arg0] == 1 && f.Nodes[cn.Arg0].Block == bid && defEpoch[cn.Arg0] == epoch &&
						f.Nodes[cn.Arg0].Op == OpSelect && f.Nodes[cn.Arg0].Typ == MtI32 && !hasFusedInput(&f.Nodes[cn.Arg0]) &&
						(f.Nodes[f.Nodes[cn.Arg0].Arg0].Op == OpConstI32) != (f.Nodes[f.Nodes[cn.Arg0].Arg1].Op == OpConstI32) {
						f.Fused[cn.Arg0] = true
						f.Fused[c] = true
					} else if cn.Op.IsCompare() || cn.Op == OpI32And {
						f.Fused[c] = true
					} else if cn.Op == OpSelect && cn.Typ == MtI32 && cn.Arg0 != NoVal && cn.Arg1 != NoVal && cn.Arg2 != NoVal {
						a0c := f.Nodes[cn.Arg0].Op == OpConstI32
						a1c := f.Nodes[cn.Arg1].Op == OpConstI32
						if a0c != a1c {
							if a1c && f.Nodes[cn.Arg1].Imm64 == 0 && !f.Fused[cn.Arg2] && isIntCmp(cn.Arg0, bid, epoch) {
								f.Fused[cn.Arg0] = true
							}
							f.Fused[c] = true
						}
					}
				}
			}
		}
	}
}

func (f *Func) runRegAlloc(calleeSavedGP, calleeSavedFP, excludeGP RegMask, calleeClobbers []CalleeClobber, calleeSavedABI bool, roModGlobals []ModuleGlobalPin, guardMode, fastTier bool) error {
	tgt := f.target()
	intArgRegs := tgt.Regs.IntArgRegs
	fpArgRegs := tgt.Regs.FPArgRegs
	intRetReg := tgt.Regs.IntRetReg
	fpRetReg := tgt.Regs.FPRetReg
	raTmpMark := f.TmpSlab.Mark()
	defer func() {
		f.RACSLiveVals = nil
		f.RACSByNode = nil
		if !f.HasGCAlloc {
			f.RAValToCross = nil
			f.RACrossToVal = nil
		}
		if raTmpMark.arenaMark == 0 && raTmpMark.off == 0 {
			f.TmpSlab.ReclaimIfLarge(slabReclaimThreshold)
		} else {
			f.TmpSlab.Rewind(raTmpMark)
		}
	}()
	// Ensure every node (including ones synthesized by IR opt passes) starts
	// with unallocated register and spill slot sentinels.
	for i := range f.Nodes {
		f.Nodes[i].PhysReg = RegNone
		f.Nodes[i].HomeSlot = NoSlot
	}
	// Ultra-fast O(N) allocator for trivial single-block call-free leaf functions
	// (no loops, no calls, no GC/V128, <= 256 nodes): assign caller-saved GP/FP
	// registers directly in one pass without Intervals, sorting, or liveness.
	if !f.HasAnyLoop && !f.HasAnyCall && !f.HasGCAlloc && !f.HasV128 &&
		len(f.RPO) == 1 && len(f.Nodes) <= 256 && len(f.Fused) == 0 && len(roModGlobals) == 0 &&
		(tgt.Arch == ArchARM64 || f.OpFlags&FlagDivRem == 0) && (guardMode || f.OpFlags&FlagMem == 0) {
		b0 := &f.Blocks[f.RPO[0]]
		if len(b0.Phis) == 0 {
			var gpAvail, fpAvail RegMask
			for _, r := range tgt.Regs.GPCallerOrder {
				if !excludeGP.Has(r) {
					gpAvail = gpAvail.Add(r)
				}
			}
			for _, r := range tgt.Regs.FPCallerOrder {
				fpAvail = fpAvail.Add(r)
			}
			var lastUse [256]int16
			okFast := true
			for idx, nid := range b0.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				if nd.Op == OpMemCopy || nd.Op == OpMemFill || nd.Op == OpMemGrow {
					okFast = false
					break
				}
				f.forEachNodeUse(nd, func(u uint16) {
					if int(u) < 256 {
						lastUse[u] = int16(idx + 1)
					}
				})
			}
			if okFast && b0.TermCond != NoVal && int(b0.TermCond) < 256 {
				lastUse[b0.TermCond] = int16(len(b0.Nodes) + 1)
			}
			var gpFree, fpFree = gpAvail, fpAvail
			for idx, nid := range b0.Nodes {
				if !okFast {
					break
				}
				nd := &f.Nodes[nid]
				nd.Pos = int32(idx * 2)
				if nd.Dead || !nd.Op.HasResult() || (nd.Op.IsConst() && nd.Remat) || (int(nid) < len(f.Fused) && f.Fused[nid]) {
					continue
				}
				if nd.Typ.IsFPBank() {
					if fpFree == 0 {
						okFast = false
						break
					}
					r := Reg(bits.TrailingZeros64(uint64(fpFree)))
					fpFree = fpFree.Remove(r)
					nd.PhysReg = r
				} else {
					if gpFree == 0 {
						okFast = false
						break
					}
					r := Reg(bits.TrailingZeros64(uint64(gpFree)))
					gpFree = gpFree.Remove(r)
					nd.PhysReg = r
				}
				// Free operands whose last use is at this node (after assigning dst so
				// 2-address architectures never alias dst with a non-commutative src).
				f.forEachNodeUse(nd, func(u uint16) {
					if int(u) < 256 && lastUse[u] == int16(idx+1) {
						un := &f.Nodes[u]
						if un.PhysReg != RegNone && un.PhysReg != nd.PhysReg {
							if un.Typ.IsFPBank() {
								fpFree = fpFree.Add(un.PhysReg)
							} else {
								gpFree = gpFree.Add(un.PhysReg)
							}
						}
					}
				})
			}
			if okFast {
				b0.StartPos = 0
				b0.EndPos = int32(len(b0.Nodes) * 2)
				f.UsedCSGP = 0
				f.UsedCSFP = 0
				f.NumSpillGP = 0
				f.NumSpillFP = 0
				f.CallSaveSlots = 0
				return nil
			}
			for i := range f.Nodes {
				f.Nodes[i].PhysReg = RegNone
				f.Nodes[i].HomeSlot = NoSlot
			}
		}
	}
	// 1. Assign linear program positions in RPO order.
	if cap(f.RARPOIdx) < len(f.Blocks) {
		f.RARPOIdx = SlabMakeNoZero[int](f.Slab, len(f.Blocks))
	} else {
		f.RARPOIdx = f.RARPOIdx[:len(f.Blocks)]
	}
	rpoIdx := f.RARPOIdx
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}

	f.HasCrossCallV128 = false
	if f.HasV128 && (f.HasAnyCall || f.HasGCAlloc) {
		// Determine whether any live MtV128 value can cross a call/alloc/bulk-mem site.
		// Intra-block SLP vector packs never cross calls, so HasCrossCallV128 stays
		// false and scalar FP callee-saved registers remain active.
		nN := len(f.Nodes)
		v128Cross := false
		markV := f.TmpSlab.Mark()
		v128LastUse := SlabMake[int32](f.TmpSlab, nN)
		for i := range v128LastUse {
			v128LastUse[i] = -1
		}
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			for _, pid := range b.Phis {
				if !f.Nodes[pid].Dead && f.Nodes[pid].Typ == MtV128 {
					v128Cross = true
					break
				}
			}
			if v128Cross {
				break
			}
			for idx, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				if nd.Typ == MtV128 && nd.Op == OpParam {
					v128Cross = true
					break
				}
				f.RemapNodeArgs(nd, func(arg uint16) uint16 {
					if arg != NoVal && int(arg) < nN && f.Nodes[arg].Typ == MtV128 {
						if f.Nodes[arg].Block != bid {
							v128Cross = true
						} else if int32(idx) > v128LastUse[arg] {
							v128LastUse[arg] = int32(idx)
						}
					}
					return arg
				})
				if v128Cross {
					break
				}
			}
			if v128Cross {
				break
			}
			if b.TermCond != NoVal && int(b.TermCond) < nN && f.Nodes[b.TermCond].Typ == MtV128 {
				v128Cross = true
				break
			}
		}
		if !v128Cross {
			for pi := range f.Phis {
				p := &f.Phis[pi]
				if f.Nodes[p.ValID].Dead || f.Nodes[p.ValID].Op != OpPhi {
					continue
				}
				for k := uint16(0); k < p.InCount; k++ {
					v := f.PhiInputs[p.InStart+uint32(k)].Val
					if v != NoVal && int(v) < nN && f.Nodes[v].Typ == MtV128 {
						v128Cross = true
						break
					}
				}
				if v128Cross {
					break
				}
			}
		}
		if !v128Cross {
			for _, bid := range f.RPO {
				b := &f.Blocks[bid]
				maxActiveEnd := int32(-1)
				for idx, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					if nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpMemCopy || nd.Op == OpMemFill || nd.Op == OpMemGrow || nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc {
						if maxActiveEnd > int32(idx) {
							v128Cross = true
							break
						}
					}
					if nd.Typ == MtV128 && v128LastUse[nid] > maxActiveEnd {
						maxActiveEnd = v128LastUse[nid]
					}
				}
				if v128Cross {
					break
				}
			}
		}
		f.TmpSlab.Rewind(markV)
		f.HasCrossCallV128 = v128Cross
	}

	pos := int32(2)
	f.CallSites = f.CallSites[:0]
	hasBulkOrGrow := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		b.StartPos = pos
		for _, nid := range b.Phis {
			f.Nodes[nid].Pos = pos
		}
		pos += 2
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op.IsConst() && nd.Remat) || (int(nid) < len(f.Fused) && f.Fused[nid]) {
				nd.Pos = pos
				continue
			}
			nd.Pos = pos
			if nd.Op == OpMemCopy || nd.Op == OpMemFill || nd.Op == OpMemGrow {
				hasBulkOrGrow = true
			}
			if nd.Op == OpCall || nd.Op == OpCallIndirect {
				cgp := ^RegMask(0)
				cfp := ^RegMask(0)
				tgt := -1
				if nd.Op == OpCall {
					tgt = int(nd.Imm32)
				} else if int64(nd.Imm64) >= 0 {
					tgt = int(int64(nd.Imm64))
				}
				if tgt >= 0 && tgt < len(calleeClobbers) && calleeClobbers[tgt].Valid && !(nd.Op == OpCall && nd.Sub == 1) {
					var argGP, argFP RegMask
					nGP, nFP := 0, 0
					if nd.Op == OpCall && nd.Sub == 1 {
						continue
					}
					nArgs := nd.Arg1
					if nd.Op == OpCallIndirect {
						nArgs--
					}
					for ai := uint16(0); ai < nArgs; ai++ {
						if (f.Nodes[f.ExtraArgs[nd.Arg0+ai]].Typ).IsFPBank() {
							if nFP < len(fpArgRegs) {
								argFP = argFP.Add(fpArgRegs[nFP])
							}
							nFP++
						} else {
							if nGP < len(intArgRegs) {
								argGP = argGP.Add(intArgRegs[nGP])
							}
							nGP++
						}
					}
					if nd.Typ != MtNone {
						if (nd.Typ).IsFPBank() {
							argFP = argFP.Add(fpRetReg)
						} else {
							argGP = argGP.Add(intRetReg)
						}
					}
					if nGP <= len(intArgRegs) && nFP <= len(fpArgRegs) {
						cgp = calleeClobbers[tgt].GP | argGP
						cfp = calleeClobbers[tgt].FP | argFP
						if f.HasCrossCallV128 {
							// Callee clobber summaries strip calleeSavedFP assuming 64-bit
							// preservation; when a callee saves only the low 64 bits (e.g.
							// Wasm 1.0 module with SLP V128 in caller), the upper 64 bits
							// of calleeSavedFP are clobbered across the call.
							cfp |= calleeSavedFP
						}
					}
				}
				if calleeSavedABI {
					cgp &^= calleeSavedGP
					if !f.HasCrossCallV128 {
						cfp &^= calleeSavedFP
					}
				}
				f.CallSites = SlabAppendOne(f.Slab, f.CallSites, CallSitePos{
					NodeID: nid, LoopDepth: b.LoopDepth, Pos: pos, ClobGP: cgp, ClobFP: cfp,
				})
			}
			pos += 2
		}
		b.EndPos = pos
		pos += 2
	}

	// 2. Exact backward dataflow liveness over RPO blocks using CrossID-compressed
	// bitsets (only values used outside their defining block or as Phi inputs
	// participate in inter-block dataflow, shrinking bitsets by ~10x).
	nNodes := len(f.Nodes)
	nBlocks := len(f.Blocks)
	var valToCross []uint16
	var crossToVal []uint16
	var crossUses []uint32
	var phiLiveOuts []uint32
	nCross := 0
	wantDense := !fastTier || f.HasGCAlloc || (!t2LeanTinyGo && (tgt.Arch == ArchAMD64 || tgt.Arch == ArchARM64) && f.HasAnyLoop && len(f.RPO) <= 512)
	if wantDense {
		if f.HasGCAlloc {
			if cap(f.RAValToCross) < nNodes {
				f.RAValToCross = SlabMakeNoZero[uint16](f.Slab, nNodes)
			} else {
				f.RAValToCross = f.RAValToCross[:nNodes]
			}
			valToCross = f.RAValToCross
			if cap(f.RACrossToVal) < nNodes {
				f.RACrossToVal = SlabCap[uint16](f.Slab, nNodes)
			}
			crossToVal = f.RACrossToVal[:0]
		} else {
			valToCross = SlabMakeNoZero[uint16](f.TmpSlab, nNodes)
			crossToVal = SlabCap[uint16](f.TmpSlab, nNodes)
			f.RAValToCross = nil
			f.RACrossToVal = nil
		}
		for i := range valToCross {
			valToCross[i] = NoVal
		}
		addCross := func(v uint16) uint16 {
			if v == NoVal || int(v) >= nNodes {
				return NoVal
			}
			if c := valToCross[v]; c != NoVal {
				return c
			}
			nd := &f.Nodes[v]
			if nd.Dead || !nd.Op.HasResult() || (nd.Op.IsConst() && nd.Remat) || rpoIdx[nd.Block] < 0 {
				return NoVal
			}
			c := uint16(len(crossToVal))
			valToCross[v] = c
			crossToVal = append(crossToVal, v)
			return c
		}
		crossUses = SlabCap[uint32](f.TmpSlab, max(64, nNodes/2))
		phiLiveOuts = SlabCap[uint32](f.TmpSlab, max(32, len(f.PhiInputs)))
		fused := f.Fused
		nFused := len(fused)
		nodes := f.Nodes
		var scanFusedCross func(bid uint16, v uint16)
		scanFusedCross = func(bid uint16, v uint16) {
			if v == NoVal || int(v) >= nNodes {
				return
			}
			if int(v) < nFused && fused[v] {
				fn := &nodes[v]
				scanFusedCross(bid, fn.Arg0)
				if fn.Arg1 != NoVal && fn.Op != OpI32Eqz && fn.Op != OpI64Eqz {
					scanFusedCross(bid, fn.Arg1)
				}
				if fn.Op == OpSelect && fn.Arg2 != NoVal {
					scanFusedCross(bid, fn.Arg2)
				}
				return
			}
			if nodes[v].Block != bid {
				if c := addCross(v); c != NoVal {
					crossUses = append(crossUses, uint32(bid)<<16|uint32(c))
				}
			}
		}
		scanCrossUse := func(bid uint16, v uint16) {
			if v == NoVal || int(v) >= nNodes {
				return
			}
			if int(v) < nFused && fused[v] {
				scanFusedCross(bid, v)
				return
			}
			if nodes[v].Block != bid {
				if c := addCross(v); c != NoVal {
					crossUses = append(crossUses, uint32(bid)<<16|uint32(c))
				}
			}
		}
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			for _, nid := range b.Phis {
				if nodes[nid].Dead {
					continue
				}
				p := &f.Phis[nodes[nid].Arg0]
				for i := uint16(0); i < p.InCount; i++ {
					inp := f.PhiInputs[p.InStart+uint32(i)]
					if inp.Pred != NoBlock && rpoIdx[inp.Pred] >= 0 {
						if c := addCross(inp.Val); c != NoVal {
							phiLiveOuts = append(phiLiveOuts, uint32(inp.Pred)<<16|uint32(c))
						}
					}
				}
			}
			for _, nid := range b.Nodes {
				nd := &nodes[nid]
				if nd.Dead || nd.Op.IsConst() || (int(nid) < nFused && fused[nid]) {
					continue
				}
				f.forEachNodeUse(nd, func(v uint16) { scanCrossUse(bid, v) })
			}
			if b.TermCond != NoVal {
				scanCrossUse(bid, b.TermCond)
			}
		}
		if f.HasGCAlloc {
			f.RACrossToVal = crossToVal
		}
		nCross = len(crossToVal)
	}
	crossWords := (nCross + 63) / 64
	if crossWords == 0 {
		crossWords = 1
	}
	bsLen := nBlocks * crossWords
	denseLiveness := f.HasGCAlloc || (wantDense && nCross > 0 && bsLen <= maxDenseLivenessWords)
	var liveIn, liveOut []uint64
	if denseLiveness {
		if f.HasGCAlloc {
			// GC root-map construction reads RALiveIn/RALiveOut after RunRegAlloc.
			if cap(f.RALiveIn) < bsLen {
				f.RALiveIn = SlabMake[uint64](f.Slab, bsLen)
			} else {
				f.RALiveIn = f.RALiveIn[:bsLen]
				clear(f.RALiveIn)
			}
			if cap(f.RALiveOut) < bsLen {
				f.RALiveOut = SlabMake[uint64](f.Slab, bsLen)
			} else {
				f.RALiveOut = f.RALiveOut[:bsLen]
				clear(f.RALiveOut)
			}
			liveIn, liveOut = f.RALiveIn, f.RALiveOut
		} else {
			// Non-GC functions only use liveIn/liveOut inside RunRegAlloc; keep
			// them on TmpSlab so raTmpMark rewinds them and f.Slab stays compact.
			liveIn = SlabMake[uint64](f.TmpSlab, bsLen)
			liveOut = SlabMake[uint64](f.TmpSlab, bsLen)
			f.RALiveIn = nil
			f.RALiveOut = nil
		}
	} else {
		f.RALiveIn = nil
		f.RALiveOut = nil
	}
	if denseLiveness {
		fpMark := f.TmpSlab.Mark()
		// Compact CSR of CrossIDs defined in each block (replaces dense nBlocks*crossWords
		// blkDef and blkUse bitsets, cutting liveness allocation by 50%).
		defStart := SlabMake[uint32](f.TmpSlab, nBlocks+1)
		for _, v := range crossToVal {
			defStart[int(f.Nodes[v].Block)+1]++
		}
		for i := 1; i <= nBlocks; i++ {
			defStart[i] += defStart[i-1]
		}
		defCross := SlabMakeNoZero[uint16](f.TmpSlab, len(crossToVal))
		defCursor := SlabMakeNoZero[uint32](f.TmpSlab, nBlocks)
		copy(defCursor, defStart[:nBlocks])
		for c, v := range crossToVal {
			db := f.Nodes[v].Block
			defCross[defCursor[db]] = uint16(c)
			defCursor[db]++
		}
		for _, u := range crossUses {
			bid := int(u >> 16)
			c := int(u & 0xFFFF)
			liveIn[bid*crossWords+c>>6] |= 1 << (uint(c) & 63)
		}
		for _, u := range phiLiveOuts {
			pred := int(u >> 16)
			c := int(u & 0xFFFF)
			liveOut[pred*crossWords+c>>6] |= 1 << (uint(c) & 63)
		}

		// Fixed-point backward liveness in reverse RPO order with dirty-block filtering.
		tmpOut := SlabMake[uint64](f.TmpSlab, crossWords)
		dirty := SlabMake[bool](f.TmpSlab, nBlocks)
		nextDirty := SlabMake[bool](f.TmpSlab, nBlocks)
		for _, bid := range f.RPO {
			dirty[bid] = true
		}
		for iter := 0; iter < 32; iter++ {
			changed := false
			for ri := len(f.RPO) - 1; ri >= 0; ri-- {
				bid := f.RPO[ri]
				if !dirty[bid] {
					continue
				}
				dirty[bid] = false
				b := &f.Blocks[bid]
				bo := int(bid) * crossWords
				addSucc := func(succ uint16) {
					if succ == NoBlock || rpoIdx[succ] < 0 {
						return
					}
					so := int(succ) * crossWords
					for w := 0; w < crossWords; w++ {
						nv := liveOut[bo+w] | liveIn[so+w]
						if nv != liveOut[bo+w] {
							liveOut[bo+w] = nv
							changed = true
						}
					}
				}
				switch b.Term {
				case TermJump:
					addSucc(b.Succ0)
				case TermBranch:
					addSucc(b.Succ0)
					addSucc(b.Succ1)
				case TermBrTable:
					addSucc(b.Succ0)
					prevT := b.Succ0
					for k := uint32(0); k < b.TableCount; k++ {
						t := f.TableTargets[b.TableStart+k]
						if t == prevT || t == b.Succ0 {
							continue
						}
						prevT = t
						addSucc(t)
					}
				}
				inChanged := false
				ds, de := defStart[bid], defStart[int(bid)+1]
				if ds == de {
					for w := 0; w < crossWords; w++ {
						nv := liveIn[bo+w] | liveOut[bo+w]
						if nv != liveIn[bo+w] {
							liveIn[bo+w] = nv
							inChanged = true
						}
					}
				} else {
					copy(tmpOut, liveOut[bo:bo+crossWords])
					for _, c := range defCross[ds:de] {
						tmpOut[c>>6] &^= 1 << (c & 63)
					}
					for w := 0; w < crossWords; w++ {
						nv := liveIn[bo+w] | tmpOut[w]
						if nv != liveIn[bo+w] {
							liveIn[bo+w] = nv
							inChanged = true
						}
					}
				}
				if inChanged {
					changed = true
					for _, p := range b.Preds {
						rp := rpoIdx[p]
						if rp >= 0 {
							if rp < ri {
								dirty[p] = true
							} else {
								nextDirty[p] = true
							}
						}
					}
				}
			}
			if !changed {
				break
			}
			dirty, nextDirty = nextDirty, dirty
			clear(nextDirty)
		}
		f.TmpSlab.Rewind(fpMark)
	} // end if denseLiveness

	// Build exact conservative live intervals [ivStart, ivEnd], loop-depth-weighted
	// use/def frequencies, lastRealUse, and ABI register hints in a single RPO pass.
	f.RAStart = SlabMakeNoZero[int32](f.TmpSlab, nNodes)
	f.RAEnd = SlabMakeNoZero[int32](f.TmpSlab, nNodes)
	defer func() {
		f.RAStart = nil
		f.RAEnd = nil
	}()
	ivStart := f.RAStart
	ivEnd := f.RAEnd
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead || !nd.Op.HasResult() || (nd.Op.IsConst() && nd.Remat) || (i < len(f.Fused) && f.Fused[i]) || rpoIdx[nd.Block] < 0 {
			ivStart[i] = -1
			continue
		}
		if nd.Op == OpParam {
			ivStart[i] = 0
		} else {
			ivStart[i] = nd.Pos
		}
		ivEnd[i] = nd.Pos
	}
	depthWeight := func(d uint8) uint64 {
		if d > 6 {
			d = 6
		}
		return uint64(1) << (5 * uint(d)) // 1, 32, 1024, 32768, 1M, 33M, 1B (never overflows uint64!)
	}
	if cap(f.RAWeight) < nNodes {
		f.RAWeight = SlabMake[uint64](f.TmpSlab, nNodes)
	} else {
		f.RAWeight = f.RAWeight[:nNodes]
		clear(f.RAWeight)
	}
	valWeight := f.RAWeight
	if cap(f.RALastUse) < nNodes {
		f.RALastUse = SlabMake[int32](f.TmpSlab, nNodes)
	} else {
		f.RALastUse = f.RALastUse[:nNodes]
		clear(f.RALastUse)
	}
	lastRealUse := f.RALastUse // stores pos+1 (0 == unused) to avoid O(N) -1 fill loop
	if cap(f.RAHintReg) < nNodes {
		f.RAHintReg = SlabMake[Reg](f.TmpSlab, nNodes)
	} else {
		f.RAHintReg = f.RAHintReg[:nNodes]
		clear(f.RAHintReg)
	}
	hintRegOf := f.RAHintReg // stores reg+1 (0 == RegNone)
	var hintWeightOf []uint32
	if f.HasAnyCall || f.HasAnyLoop {
		hintWeightOf = SlabMake[uint32](f.TmpSlab, nNodes)
	}
	addHint := func(v uint16, r Reg, weight uint64) {
		if v == NoVal || int(v) >= nNodes || weight == 0 {
			return
		}
		enc := r + 1
		if hintWeightOf == nil {
			if hintRegOf[v] == 0 {
				hintRegOf[v] = enc
			}
			return
		}
		w32 := uint32(weight)
		if weight > 0x7FFFFFFF {
			w32 = 0x7FFFFFFF
		}
		if hintRegOf[v] == enc {
			if hintWeightOf[v] <= 0x7FFFFFFF-w32 {
				hintWeightOf[v] += w32
			} else {
				hintWeightOf[v] = 0x7FFFFFFF
			}
		} else if w32 > hintWeightOf[v] {
			hintRegOf[v] = enc
			hintWeightOf[v] = w32
		}
	}
	gpP, fpP := 0, 0
	for i := 0; i < nNodes && i < f.NParams; i++ {
		nd := &f.Nodes[i]
		if nd.Op != OpParam {
			break
		}
		if (nd.Typ).IsFPBank() {
			if (fpP >= 2 || (tgt.Arch != ArchAMD64 && fpP == 0 && !hasBulkOrGrow)) && fpP < len(fpArgRegs) {
				addHint(uint16(i), fpArgRegs[fpP], 1)
			}
			fpP++
		} else {
			if ((tgt.Arch == ArchAMD64 && gpP >= 3) || (tgt.Arch != ArchAMD64 && (gpP >= 2 || (gpP == 0 && !hasBulkOrGrow)))) && gpP < len(intArgRegs) {
				addHint(uint16(i), intArgRegs[gpP], 1)
			}
			gpP++
		}
	}
	// Compute exact natural-loop effective depth (effDepth[bid]): blocks inside
	// a loop that can only reach return/trap/outer-exit without ever reaching a
	// backedge execute at most once per outer iteration, so they get effDepth=0
	// (or their enclosing loop's depth) instead of inflating cold error values.
	effDepth := SlabMake[uint8](f.TmpSlab, nBlocks)
	if f.HasAnyLoop {
		if fastTier {
			for _, bid := range f.RPO {
				effDepth[bid] = f.Blocks[bid].LoopDepth
			}
		} else {
			var stack []uint16
			for _, hdrID := range f.RPO {
				hdr := &f.Blocks[hdrID]
				if !hdr.IsLoopHdr {
					continue
				}
				d := hdr.LoopDepth
				hdrRPO := rpoIdx[hdrID]
				stack = stack[:0]
				for _, p := range hdr.Preds {
					if rpoIdx[p] >= hdrRPO && f.Blocks[p].LoopDepth >= d {
						if effDepth[p] < d {
							effDepth[p] = d
							stack = append(stack, p)
						}
					}
				}
				if len(stack) > 0 && effDepth[hdrID] < d {
					effDepth[hdrID] = d
				}
				for len(stack) > 0 {
					cur := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					if cur == hdrID {
						continue
					}
					for _, p := range f.Blocks[cur].Preds {
						if rpoIdx[p] >= hdrRPO && f.Blocks[p].LoopDepth >= d && effDepth[p] < d {
							effDepth[p] = d
							stack = append(stack, p)
						}
					}
				}
			}
		}
	}
	for ci := range f.CallSites {
		f.CallSites[ci].LoopDepth = effDepth[f.Nodes[f.CallSites[ci].NodeID].Block]
	}

	var useOp func(v uint16, p int32, w uint64)
	useOp = func(v uint16, p int32, w uint64) {
		if v == NoVal || int(v) >= nNodes {
			return
		}
		if int(v) < len(f.Fused) && f.Fused[v] {
			fn := &f.Nodes[v]
			useOp(fn.Arg0, p, w)
			if fn.Arg1 != NoVal && fn.Op != OpI32Eqz && fn.Op != OpI64Eqz {
				useOp(fn.Arg1, p, w)
			}
			if fn.Op == OpSelect && fn.Arg2 != NoVal {
				useOp(fn.Arg2, p, w)
			}
			return
		}
		valWeight[v] += w
		if p+1 > lastRealUse[v] {
			lastRealUse[v] = p + 1
		}
		if ivStart[v] >= 0 && p > ivEnd[v] {
			ivEnd[v] = p
		}
	}

	// Identify cold-trap leaf blocks sunk after all their hot predecessors whose
	// only non-const instruction is at most one terminal panic/abort call before
	// unreachable. Because control jumps directly from a hot predecessor P -> T
	// without executing any intervening block in (P.EndPos, T.StartPos) and never
	// returns from T, values live into T do not need their linear-scan intervals
	// stretched from P.EndPos all the way to the end of the function!
	var trimColdTrap []bool
	var coldTrapPredEnd []int32
	if denseLiveness && !f.HasGCAlloc && len(f.RPO) >= 4 {
		coldTrap := SlabMake[bool](f.TmpSlab, nBlocks)
		for ri := len(f.RPO) - 1; ri >= 0; ri-- {
			bid := f.RPO[ri]
			b := &f.Blocks[bid]
			switch b.Term {
			case TermTrap:
				coldTrap[bid] = true
			case TermJump:
				if b.Succ0 != NoBlock && coldTrap[b.Succ0] {
					coldTrap[bid] = true
				}
			case TermBranch:
				if b.Succ0 != NoBlock && b.Succ1 != NoBlock && coldTrap[b.Succ0] && coldTrap[b.Succ1] {
					coldTrap[bid] = true
				}
			}
		}
		isEmptyTrap := func(uid uint16) bool {
			if uid == NoBlock || int(uid) >= nBlocks {
				return false
			}
			ub := &f.Blocks[uid]
			if ub.Term != TermTrap || len(ub.Phis) != 0 {
				return false
			}
			for _, nid := range ub.Nodes {
				op := f.Nodes[nid].Op
				if !f.Nodes[nid].Dead && op != OpNop && op != OpUnreachable {
					return false
				}
			}
			return true
		}
		for _, bid := range f.RPO {
			if !coldTrap[bid] {
				continue
			}
			effDepth[bid] = 0
			b := &f.Blocks[bid]
			if b.IsLoopHdr || len(b.Phis) != 0 || len(b.Preds) == 0 {
				continue
			}
			if b.Term != TermTrap && !(b.Term == TermJump && isEmptyTrap(b.Succ0)) {
				continue
			}
			bRPO := rpoIdx[bid]
			predsOK := true
			maxPredEnd := int32(-1)
			for _, pr := range b.Preds {
				if pr == NoBlock || int(pr) >= nBlocks || rpoIdx[pr] < 0 || rpoIdx[pr] >= bRPO || coldTrap[pr] {
					predsOK = false
					break
				}
				if f.Blocks[pr].EndPos > maxPredEnd {
					maxPredEnd = f.Blocks[pr].EndPos
				}
			}
			if !predsOK || maxPredEnd < 0 {
				continue
			}
			nodesOK := true
			seenCall := false
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op == OpNop || nd.Op == OpUnreachable {
					continue
				}
				if seenCall {
					nodesOK = false
					break
				}
				switch nd.Op {
				case OpConstI32, OpConstI64, OpConstF32, OpConstF64:
					// Can be forced remat so it never claims a physReg inside T.
				case OpCall, OpCallIndirect:
					seenCall = true
				default:
					nodesOK = false
				}
				if !nodesOK {
					break
				}
			}
			if !nodesOK {
				continue
			}
			if trimColdTrap == nil {
				trimColdTrap = SlabMake[bool](f.TmpSlab, nBlocks)
				coldTrapPredEnd = SlabMake[int32](f.TmpSlab, nBlocks)
			}
			trimColdTrap[bid] = true
			coldTrapPredEnd[bid] = maxPredEnd
			// Force all scalar constants defined inside T to remat so linear scan
			// never assigns them a register that could alias a trimmed live-in reg.
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && (nd.Op == OpConstI32 || nd.Op == OpConstI64 || nd.Op == OpConstF32 || nd.Op == OpConstF64) {
					nd.Remat = true
					ivStart[nid] = -1
				}
			}
		}
	}

	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		isTrimmedCold := trimColdTrap != nil && trimColdTrap[bid]
		w := depthWeight(effDepth[bid])
		if b.IsLoopHdr && effDepth[bid] > 0 {
			w *= 4
		}
		if denseLiveness && !isTrimmedCold {
			bo := int(bid) * crossWords
			bEnd := b.EndPos
			bStart := b.StartPos
			for ww := 0; ww < crossWords; ww++ {
				wBase := ww * 64
				for m := liveOut[bo+ww]; m != 0; m &= m - 1 {
					v := crossToVal[wBase+bits.TrailingZeros64(m)]
					if ivStart[v] >= 0 && bEnd > ivEnd[v] {
						ivEnd[v] = bEnd
					}
				}
				for m := liveIn[bo+ww]; m != 0; m &= m - 1 {
					v := crossToVal[wBase+bits.TrailingZeros64(m)]
					if ivStart[v] >= 0 {
						if bStart < ivStart[v] {
							ivStart[v] = bStart
						}
						if bStart > ivEnd[v] {
							ivEnd[v] = bStart
						}
					}
				}
			}
		}
		for _, nid := range b.Phis {
			if !f.Nodes[nid].Dead {
				valWeight[nid] += w * 2
				p := &f.Phis[f.Nodes[nid].Arg0]
				isCountedIV := false
				for i := uint16(0); i < p.InCount; i++ {
					inp := f.PhiInputs[p.InStart+uint32(i)]
					if inp.Pred != NoBlock && rpoIdx[inp.Pred] >= 0 {
						useOp(inp.Val, f.Blocks[inp.Pred].EndPos, depthWeight(effDepth[inp.Pred]))
						if b.IsLoopHdr && effDepth[bid] > 0 && rpoIdx[inp.Pred] >= rpoIdx[bid] && inp.Val != NoVal && int(inp.Val) < nNodes {
							bn := &f.Nodes[inp.Val]
							if !bn.Dead && (bn.Op == OpI32Add || bn.Op == OpI32Sub || bn.Op == OpI64Add || bn.Op == OpI64Sub) {
								if (bn.Arg0 == nid && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op.IsConst()) ||
									(bn.Arg1 == nid && bn.Arg0 != NoVal && f.Nodes[bn.Arg0].Op.IsConst()) {
									isCountedIV = true
								}
							}
						}
					}
				}
				if isCountedIV {
					valWeight[nid] += w * 8
				}
			}
		}
		if b.IsLoopHdr && effDepth[bid] > 0 {
			hdrUseW := w * 2
			boostHdrPhi := func(v uint16) {
				if v != NoVal && int(v) < nNodes && f.Nodes[v].Op == OpPhi && f.Nodes[v].Block == bid {
					valWeight[v] += hdrUseW
				}
			}
			boostHdrPhi(b.TermCond)
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				args, nA, extra := f.NodeArgs(nd)
				for ai := 0; ai < nA; ai++ {
					boostHdrPhi(args[ai])
				}
				for _, av := range extra {
					boostHdrPhi(av)
				}
			}
		}
		if b.TermCond != NoVal {
			useOp(b.TermCond, b.EndPos, w)
			if tgt.Arch != ArchAMD64 && !hasBulkOrGrow && b.Term == TermReturn && int(b.TermCond) < nNodes {
				rn := &f.Nodes[b.TermCond]
				if !rn.Dead && !rn.Op.IsConst() {
					if (rn.Typ).IsFPBank() {
						addHint(b.TermCond, fpRetReg, w)
					} else {
						addHint(b.TermCond, intRetReg, w)
					}
				}
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op.IsConst() && nd.Remat) || (int(nid) < len(f.Fused) && f.Fused[nid]) {
				continue
			}
			valWeight[nid] += w
			if nd.Op.IsConst() {
				continue
			}
			usePos := nd.Pos
			useW := w
			if isTrimmedCold {
				usePos = coldTrapPredEnd[bid]
				useW = 1
			}
			switch nd.Op {
			case OpThrow, OpTailCall, OpReturn:
				for i := uint16(0); i < nd.Arg1; i++ {
					useOp(f.ExtraArgs[nd.Arg0+i], usePos, useW)
				}
			case OpCall, OpCallIndirect:
				for i := uint16(0); i < nd.Arg1; i++ {
					useOp(f.ExtraArgs[nd.Arg0+i], usePos, useW)
				}
				if tgt.Arch != ArchAMD64 && !hasBulkOrGrow && nd.Typ != MtNone {
					if (nd.Typ).IsFPBank() {
						addHint(nid, fpRetReg, useW)
					} else {
						addHint(nid, intRetReg, useW)
					}
				}
				if !isTrimmedCold && !(nd.Op == OpCall && nd.Sub == 1) {
					nArgs := nd.Arg1
					if nd.Op == OpCallIndirect {
						nArgs--
					}
					gpA, fpA := 0, 0
					for j := uint16(0); j < nArgs; j++ {
						av := f.ExtraArgs[nd.Arg0+j]
						if int(av) >= nNodes || f.Nodes[av].Op.IsConst() {
							if int(av) < nNodes && (f.Nodes[av].Typ).IsFPBank() {
								fpA++
							} else {
								gpA++
							}
							continue
						}
						if (f.Nodes[av].Typ).IsFPBank() {
							if (fpA >= 2 || (tgt.Arch != ArchAMD64 && fpA == 0 && !hasBulkOrGrow)) && fpA < len(fpArgRegs) {
								addHint(av, fpArgRegs[fpA], useW)
							}
							fpA++
						} else {
							if ((tgt.Arch == ArchAMD64 && gpA >= 3) || (tgt.Arch != ArchAMD64 && (gpA >= 2 || (gpA == 0 && !hasBulkOrGrow)))) && gpA < len(intArgRegs) {
								addHint(av, intArgRegs[gpA], useW)
							}
							gpA++
						}
					}
				}
			case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
				useOp(nd.Arg0, usePos, w)
				useOp(nd.Arg1, usePos, w)
				useOp(nd.Arg2, usePos, w)
			case OpParam, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop:
			case OpLoad:
				useOp(nd.Arg0, usePos, w)
				if nd.Sub&MemConstBaseFlag != 0 {
					useOp(nd.Arg2, usePos, w)
				}
			case OpStore:
				useOp(nd.Arg0, usePos, w)
				useOp(nd.Arg1, usePos, w)
				if nd.Sub&MemConstBaseFlag != 0 {
					useOp(nd.Arg2, usePos, w)
				}
			case OpCopy, OpResult, OpHostBase, OpGlobalSet, OpSpillGap, OpI32Eqz, OpI64Eqz, OpI32Clz, OpI32Ctz, OpI32Popcnt, OpI32Bswap, OpI64Bswap,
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
				useOp(nd.Arg0, usePos, w)
			default:
				useOp(nd.Arg0, usePos, w)
				if nd.Arg1 != NoVal {
					useOp(nd.Arg1, usePos, w)
				}
			}
		}
	}
	if !denseLiveness {
		// Loop-header Phis are visited in RPO before their backedge predecessors,
		// so useOp(backVal, pred.EndPos) ran while ivStart[backVal] was still -1
		// and recorded pred.EndPos in lastRealUse[backVal] but not ivEnd[backVal].
		// Merge lastRealUse into ivEnd before sparse loop-lifetime extension.
		for v := 0; v < nNodes; v++ {
			if ivStart[v] >= 0 && lastRealUse[v]-1 > ivEnd[v] {
				ivEnd[v] = lastRealUse[v] - 1
			}
		}
	}
	if !denseLiveness && f.HasAnyLoop {
		// Sparse O(N) SSA loop-lifetime extension: any value defined before a loop
		// header (or any backedge target) H and used inside loop H must remain live
		// through the loop's end.
		type loopSpan struct {
			startPos int32
			endPos   int32
		}
		spanMark := f.TmpSlab.Mark()
		spans := SlabCap[loopSpan](f.TmpSlab, 64)
		for ri, bid := range f.RPO {
			b := &f.Blocks[bid]
			maxRPO := -1
			if b.IsLoopHdr {
				maxRPO = ri
				if b.LoopEndBlk != NoBlock && int(b.LoopEndBlk) < len(rpoIdx) && rpoIdx[b.LoopEndBlk] > maxRPO {
					maxRPO = rpoIdx[b.LoopEndBlk]
				}
			}
			for _, p := range b.Preds {
				if rp := rpoIdx[p]; rp >= ri && rp > maxRPO {
					maxRPO = rp
				}
			}
			if maxRPO < ri {
				continue
			}
			endP := f.Blocks[f.RPO[maxRPO]].EndPos
			if endP > b.StartPos {
				spans = append(spans, loopSpan{startPos: b.StartPos, endPos: endP})
			}
		}
		if nSpans := len(spans); nSpans > 0 {
			minSpanStart := spans[0].startPos
			maxSpanStart := spans[nSpans-1].startPos
			if nSpans <= 8 {
				for v := 0; v < nNodes; v++ {
					vs, ve := ivStart[v], ivEnd[v]
					if vs < 0 || ve < minSpanStart || vs >= maxSpanStart {
						continue
					}
					defB := &f.Blocks[f.Nodes[v].Block]
					if vs >= defB.StartPos && ve <= defB.EndPos {
						continue
					}
					for _, sp := range spans {
						if vs < sp.startPos && ve >= sp.startPos && ve < sp.endPos {
							ve = sp.endPos
						}
					}
					ivEnd[v] = ve
				}
			} else {
				segSz := 1
				for segSz < nSpans {
					segSz <<= 1
				}
				seg := SlabMake[int32](f.TmpSlab, 2*segSz)
				for i := 0; i < nSpans; i++ {
					seg[segSz+i] = spans[i].endPos
				}
				for i := segSz - 1; i >= 1; i-- {
					a, b := seg[2*i], seg[2*i+1]
					if b > a {
						a = b
					}
					seg[i] = a
				}
				for v := 0; v < nNodes; v++ {
					vs, ve := ivStart[v], ivEnd[v]
					if vs < 0 || ve < minSpanStart || vs >= maxSpanStart {
						continue
					}
					defB := &f.Blocks[f.Nodes[v].Block]
					if vs >= defB.StartPos && ve <= defB.EndPos {
						continue
					}
					// lo = first i with spans[i].StartPos > vs
					lo, hi := 0, nSpans
					for lo < hi {
						mid := (lo + hi) >> 1
						if spans[mid].startPos <= vs {
							lo = mid + 1
						} else {
							hi = mid
						}
					}
					if lo >= nSpans || spans[lo].startPos > ve {
						continue
					}
					for {
						// r = first i in [lo, nSpans) with spans[i].StartPos > ve
						rl, rr := lo, nSpans
						for rl < rr {
							mid := (rl + rr) >> 1
							if spans[mid].startPos <= ve {
								rl = mid + 1
							} else {
								rr = mid
							}
						}
						if rl <= lo {
							break
						}
						var mx int32
						l, r := segSz+lo, segSz+rl
						for l < r {
							if l&1 != 0 {
								if seg[l] > mx {
									mx = seg[l]
								}
								l++
							}
							if r&1 != 0 {
								r--
								if seg[r] > mx {
									mx = seg[r]
								}
							}
							l >>= 1
							r >>= 1
						}
						if mx <= ve {
							break
						}
						ve = mx
					}
					ivEnd[v] = ve
				}
			}
		}
		f.TmpSlab.Rewind(spanMark)
	}

	// Compute exact per-callsite live-across value lists (sparse sorted []uint16)
	// by walking each call-containing block backwards from liveOut[bid] (+ termCond).
	// Storing only the ~5-25 live values per call site instead of a dense
	// (callSites * nNodes/64) bitset matrix eliminates ~30% of compile allocations!
	var csLiveVals []uint16
	var csLiveOff, csLiveEnd []uint32
	var csExtra map[int][]uint16
	var valCrossCall []bool
	var valClobGP, valClobFP []RegMask
	if len(f.CallSites) > 0 {
		if cap(f.RAValCrossCall) < nNodes {
			f.RAValCrossCall = SlabMake[bool](f.TmpSlab, nNodes)
		} else {
			f.RAValCrossCall = f.RAValCrossCall[:nNodes]
			clear(f.RAValCrossCall)
		}
		valCrossCall = f.RAValCrossCall
		if cap(f.RAValClobGP) < nNodes {
			f.RAValClobGP = SlabMake[RegMask](f.TmpSlab, nNodes)
		} else {
			f.RAValClobGP = f.RAValClobGP[:nNodes]
			clear(f.RAValClobGP)
		}
		valClobGP = f.RAValClobGP
		if cap(f.RAValClobFP) < nNodes {
			f.RAValClobFP = SlabMake[RegMask](f.TmpSlab, nNodes)
		} else {
			f.RAValClobFP = f.RAValClobFP[:nNodes]
			clear(f.RAValClobFP)
		}
		valClobFP = f.RAValClobFP
		if !denseLiveness {
			nCS := len(f.CallSites)
			for v := 0; v < nNodes; v++ {
				s, e := ivStart[v], ivEnd[v]
				if s < 0 || e <= s {
					continue
				}
				lo, hi := 0, nCS
				for lo < hi {
					mid := int(uint(lo+hi) >> 1)
					if f.CallSites[mid].Pos <= s {
						lo = mid + 1
					} else {
						hi = mid
					}
				}
				for ci := lo; ci < nCS && f.CallSites[ci].Pos < e; ci++ {
					valCrossCall[v] = true
					valClobGP[v] |= f.CallSites[ci].ClobGP
					valClobFP[v] |= f.CallSites[ci].ClobFP
				}
			}
		} else {
			nCS := len(f.CallSites)
			if cap(f.RACSLiveOff) < nCS {
				f.RACSLiveOff = SlabMake[uint32](f.TmpSlab, nCS)
				f.RACSLiveEnd = SlabMake[uint32](f.TmpSlab, nCS)
			} else {
				f.RACSLiveOff = f.RACSLiveOff[:nCS]
				f.RACSLiveEnd = f.RACSLiveEnd[:nCS]
			}
			csLiveOff = f.RACSLiveOff
			csLiveEnd = f.RACSLiveEnd
			if cap(f.RACSLiveVals) < nCS*16 {
				f.RACSLiveVals = SlabCap[uint16](f.TmpSlab, max(64, nCS*32))
			}
			csLiveVals = f.RACSLiveVals[:0]
			if cap(f.RACSByNode) < nNodes {
				f.RACSByNode = SlabMake[int32](f.TmpSlab, nNodes)
			} else {
				f.RACSByNode = f.RACSByNode[:nNodes]
				clear(f.RACSByNode)
			}
			csByNode := f.RACSByNode
			for ci := range f.CallSites {
				csByNode[f.CallSites[ci].NodeID] = int32(ci + 1)
			}
			csTmpMark := f.TmpSlab.Mark()
			curLivePos := SlabMake[int32](f.TmpSlab, nNodes)
			curLiveList := SlabCap[uint16](f.TmpSlab, min(nNodes, 256))
			setCur := func(v uint16) {
				if v == NoVal || int(v) >= nNodes || ivStart[v] < 0 || curLivePos[v] != 0 {
					return
				}
				curLivePos[v] = int32(len(curLiveList) + 1)
				curLiveList = SlabAppendOne(f.TmpSlab, curLiveList, v)
			}
			clrCur := func(v uint16) {
				if v == NoVal || int(v) >= nNodes {
					return
				}
				p1 := curLivePos[v]
				if p1 == 0 {
					return
				}
				p := p1 - 1
				lastIdx := len(curLiveList) - 1
				if int(p) != lastIdx {
					last := curLiveList[lastIdx]
					curLiveList[p] = last
					curLivePos[last] = p1
				}
				curLiveList = curLiveList[:lastIdx]
				curLivePos[v] = 0
			}
			visitedBlk := SlabMake[bool](f.TmpSlab, nBlocks)
			for ci := range f.CallSites {
				bid := f.Nodes[f.CallSites[ci].NodeID].Block
				if visitedBlk[bid] {
					continue
				}
				visitedBlk[bid] = true
				b := &f.Blocks[bid]
				for _, v := range curLiveList {
					curLivePos[v] = 0
				}
				curLiveList = curLiveList[:0]
				bo := int(bid) * crossWords
				for w := 0; w < crossWords; w++ {
					for m := liveOut[bo+w]; m != 0; m &= m - 1 {
						setCur(crossToVal[w*64+bits.TrailingZeros64(m)])
					}
				}
				if b.TermCond != NoVal {
					setCur(b.TermCond)
				}
				for j := len(b.Nodes) - 1; j >= 0; j-- {
					nid := b.Nodes[j]
					nd := &f.Nodes[nid]
					if nd.Dead || nd.Op.IsConst() {
						continue
					}
					clrCur(nid)
					if nd.Op == OpCall || nd.Op == OpCallIndirect {
						if idx1 := csByNode[nid]; idx1 != 0 {
							idx := idx1 - 1
							off := len(csLiveVals)
							csLiveOff[idx] = uint32(off)
							cgp, cfp := f.CallSites[idx].ClobGP, f.CallSites[idx].ClobFP
							for _, v := range curLiveList {
								csLiveVals = append(csLiveVals, v)
								valCrossCall[v] = true
								valClobGP[v] |= cgp
								valClobFP[v] |= cfp
							}
							end := len(csLiveVals)
							csLiveEnd[idx] = uint32(end)
							sl := csLiveVals[off:end]
							if len(sl) <= 24 {
								for a := 1; a < len(sl); a++ {
									x := sl[a]
									bIdx := a - 1
									for bIdx >= 0 && sl[bIdx] > x {
										sl[bIdx+1] = sl[bIdx]
										bIdx--
									}
									sl[bIdx+1] = x
								}
							} else {
								sortU16(sl)
							}
						}
						for k := uint16(0); k < nd.Arg1; k++ {
							setCur(f.ExtraArgs[nd.Arg0+k])
						}
						continue
					}
					f.forEachNodeUse(nd, setCur)
				}
			}
			f.TmpSlab.Rewind(csTmpMark)
			f.RACSLiveVals = csLiveVals
		}
	}
	csHasVal := func(ci int, v uint16) bool {
		if !denseLiveness {
			pos := f.CallSites[ci].Pos
			return ivStart[v] >= 0 && ivStart[v] < pos && ivEnd[v] > pos
		}
		sl := csLiveVals[csLiveOff[ci]:csLiveEnd[ci]]
		lo, hi := 0, len(sl)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if sl[mid] < v {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo < len(sl) && sl[lo] == v {
			return true
		}
		if csExtra != nil {
			for _, ev := range csExtra[ci] {
				if ev == v {
					return true
				}
			}
		}
		return false
	}

	// High-fanout GEP base promotion: when a depth-0 GP value `base` (e.g. a
	// struct pointer or shadow-stack pointer) feeds >= 3 long-lived `add/sub(base, imm)`
	// offsets, extend `base`'s lifetime across its children and boost its weight so
	// `base` stays in a register while spilled children become zero-slot RematDependent!
	gepMark := f.TmpSlab.Mark()
	var gepBaseFanout []uint16
	var gepBaseMaxEnd []int32
	var gepBaseWeight []uint64
	hasHighFanout := false
	for v := 0; !fastTier && v < nNodes; v++ {
		if ivStart[v] < 0 || ivEnd[v]-ivStart[v] < 32 {
			continue
		}
		nd := &f.Nodes[v]
		if nd.Op != OpI32Add && nd.Op != OpI32Sub && nd.Op != OpI64Add && nd.Op != OpI64Sub {
			continue
		}
		if nd.Arg0 == NoVal || nd.Arg1 == NoVal || int(nd.Arg0) >= nNodes || int(nd.Arg1) >= nNodes {
			continue
		}
		bNd := &f.Nodes[nd.Arg0]
		cNd := &f.Nodes[nd.Arg1]
		if bNd.Dead || ivStart[nd.Arg0] < 0 || !cNd.Op.IsConst() {
			continue
		}
		if !(bNd.Op == OpParam || (bNd.Op != OpPhi && f.Blocks[bNd.Block].LoopDepth == 0)) {
			continue
		}
		immOK := false
		if nd.Op == OpI32Add || nd.Op == OpI32Sub {
			d32 := int32(cNd.Imm64)
			if nd.Op == OpI32Sub {
				d32 = -d32
			}
			immOK = d32 >= -0xFFFFFF && d32 <= 0xFFFFFF
		} else {
			d64 := int64(cNd.Imm64)
			if nd.Op == OpI64Sub {
				d64 = -d64
			}
			immOK = d64 >= -0xFFFFFF && d64 <= 0xFFFFFF
		}
		if !immOK {
			continue
		}
		if gepBaseFanout == nil {
			gepBaseFanout = SlabMake[uint16](f.TmpSlab, nNodes)
			gepBaseMaxEnd = SlabMake[int32](f.TmpSlab, nNodes)
			gepBaseWeight = SlabMake[uint64](f.TmpSlab, nNodes)
		}
		base := nd.Arg0
		gepBaseFanout[base]++
		if ivEnd[v] > gepBaseMaxEnd[base] {
			gepBaseMaxEnd[base] = ivEnd[v]
		}
		gepBaseWeight[base] += valWeight[v]
		if gepBaseFanout[base] == 3 {
			hasHighFanout = true
		}
	}
	if hasHighFanout {
		for base := 0; base < nNodes; base++ {
			if gepBaseFanout[base] < 3 {
				continue
			}
			if gepBaseMaxEnd[base] > ivEnd[base] {
				oldEnd := ivEnd[base]
				ivEnd[base] = gepBaseMaxEnd[base]
				if len(f.CallSites) > 0 {
					for ci, cs := range f.CallSites {
						if cs.Pos > oldEnd && cs.Pos < ivEnd[base] {
							if !csHasVal(ci, uint16(base)) {
								if csExtra == nil {
									csExtra = make(map[int][]uint16, 16)
								}
								csExtra[ci] = append(csExtra[ci], uint16(base))
							}
							valCrossCall[base] = true
							valClobGP[base] |= cs.ClobGP
						}
					}
				}
			}
			valWeight[base] += gepBaseWeight[base] / 2
		}
	}
	f.TmpSlab.Rewind(gepMark)

	// Build sorted intervals list and tag exact call crossings.
	nLiveIv := 0
	for v := 0; v < nNodes; v++ {
		if ivStart[v] >= 0 {
			nLiveIv++
		}
	}
	if f.HasAnyLoop && f.OpFlags&FlagMem != 0 && f.targetArch() == ArchARM64 && !t2LeanTinyGo {
		f.Intervals = SlabCap[Interval](f.Slab, nLiveIv)
	} else {
		f.Intervals = SlabCap[Interval](f.TmpSlab, nLiveIv)
	}
	inOrder := true
	prevStart := int32(-1)
	// Propagate weighted register affinities across Phi edges so loop-carried
	// Phis used as hot call args pull their preheader inits and backedge defs
	// into the same ABI register (Wimmer-Franz affinity propagation).
	if hintWeightOf != nil && len(f.Phis) > 0 {
		for pi := range f.Phis {
			p := &f.Phis[pi]
			pv := p.ValID
			if pv == NoVal || int(pv) >= nNodes || f.Nodes[pv].Dead {
				continue
			}
			if h := hintRegOf[pv]; h != 0 {
				pw := uint64(hintWeightOf[pv] >> 1)
				if pw == 0 {
					pw = 1
				}
				for k := uint16(0); k < p.InCount; k++ {
					iv := f.PhiInputs[p.InStart+uint32(k)].Val
					if iv != NoVal && iv != pv && int(iv) < nNodes && !f.Nodes[iv].Op.IsConst() {
						addHint(iv, h-1, pw)
					}
				}
			} else {
				for k := uint16(0); k < p.InCount; k++ {
					iv := f.PhiInputs[p.InStart+uint32(k)].Val
					if iv != NoVal && iv != pv && int(iv) < nNodes && hintRegOf[iv] != 0 {
						iw := uint64(hintWeightOf[iv] >> 1)
						if iw == 0 {
							iw = 1
						}
						addHint(pv, hintRegOf[iv]-1, iw)
					}
				}
			}
		}
	}
nextLiveIv:
	for v := 0; v < nNodes; v++ {
		if ivStart[v] < 0 {
			continue
		}
		nd := &f.Nodes[v]
		if nd.Op == OpGlobalGet && !(nd.Typ).IsFPBank() && len(roModGlobals) > 0 {
			for _, mg := range roModGlobals {
				if mg.Global == nd.Imm32 {
					nd.PhysReg = mg.Reg
					continue nextLiveIv
				}
			}
		}
		w := valWeight[v]
		if nd.Op.IsConst() || (nd.Op == OpGlobalGet && nd.Sub != 0 && !(nd.Typ).IsFPBank()) {
			// Constants and read-only globals are cheaper to rematerialize than spilling a mutable value.
			w = (w + 1) / 2
		} else if nd.Op == OpHostBase || nd.Op == OpHostConstBase {
			// Hoisted host bases are cheap 1-2 op rematerializations; never evict hotter values.
			w = (w + 3) / 4
		}
		if w == 0 {
			w = 1
		}
		// Chaitin-Briggs / Wimmer-Franz spill-cost density in uint64 (no wraparound!).
		// Dampen very short spans (+64) so 1-use temps do not evict hot loop variables,
		// and cap span for loop Phis and params so long spans do not crush their priority.
		span := uint64(ivEnd[v] - ivStart[v] + 64)
		phiCapSpan := nd.Op == OpPhi
		if phiCapSpan && f.Blocks[nd.Block].EndPos-f.Blocks[nd.Block].StartPos > 1024 {
			hdrW := depthWeight(effDepth[nd.Block])
			if f.Blocks[nd.Block].IsLoopHdr && effDepth[nd.Block] > 0 {
				hdrW *= 4
			}
			// In huge unrolled single-block loops (>512 ops), sparse top/bottom
			// Phis (<=3 uses across thousands of ops, e.g. SHA-256 initial state
			// a0..h0) must use their true span so they don't pin 8 GPRs across
			// all 64 rounds and force 1000+ inner-round spills.
			if w <= hdrW*24 {
				phiCapSpan = false
			}
		}
		if (phiCapSpan || (nd.Op == OpParam && w >= 4) || (hasHighFanout && gepBaseFanout[v] >= 3)) && span > 256 {
			span = 256
		}
		density := (w * 1024) / span
		if density == 0 {
			density = 1
		}
		hr := RegNone
		if h := hintRegOf[v]; h != 0 {
			hr = h - 1
		}
		iv := Interval{
			Val:     uint16(v),
			Start:   ivStart[v],
			End:     ivEnd[v],
			Weight:  density,
			IsFloat: (nd.Typ).IsFPBank(),
			IsConst: nd.Op.IsConst(),
			HintReg: hr,
		}
		if len(valCrossCall) > 0 && valCrossCall[v] {
			iv.CrossCall = true
			iv.ClobGP = valClobGP[v]
			iv.ClobFP = valClobFP[v]
		}
		if iv.Start <= prevStart {
			inOrder = false
		}
		prevStart = iv.Start
		f.Intervals = append(f.Intervals, iv)
	}
	// Sort intervals by (start, end) in O(N + maxPos) via counting sort when
	// positions are dense, falling back to slices.SortFunc for huge/sparse ranges.
	if nIv := len(f.Intervals); !inOrder && nIv >= 32 {
		maxStart := int32(0)
		for i := range f.Intervals {
			if s := f.Intervals[i].Start; s > maxStart {
				maxStart = s
			}
		}
		if nIv <= 2048 && maxStart >= 0 && int(maxStart) <= 65536 && int(maxStart) <= nIv*4+256 {
			sMark := f.TmpSlab.Mark()
			cnt := SlabMake[uint32](f.TmpSlab, int(maxStart)+2)
			for i := range f.Intervals {
				cnt[f.Intervals[i].Start+1]++
			}
			for i := 1; i < len(cnt); i++ {
				cnt[i] += cnt[i-1]
			}
			tmp := SlabMakeNoZero[Interval](f.TmpSlab, nIv)
			for i := range f.Intervals {
				iv := f.Intervals[i]
				pos := cnt[iv.Start]
				cnt[iv.Start] = pos + 1
				tmp[pos] = iv
			}
			for i := 1; i < nIv; i++ {
				iv := tmp[i]
				if iv.Start == tmp[i-1].Start && (tmp[i-1].Weight < iv.Weight || (tmp[i-1].Weight == iv.Weight && tmp[i-1].End > iv.End)) {
					j := i - 1
					for j >= 0 && tmp[j].Start == iv.Start && (tmp[j].Weight < iv.Weight || (tmp[j].Weight == iv.Weight && tmp[j].End > iv.End)) {
						tmp[j+1] = tmp[j]
						j--
					}
					tmp[j+1] = iv
				}
			}
			copy(f.Intervals, tmp)
			f.TmpSlab.Rewind(sMark)
		} else {
			ivs := f.Intervals
			sortInPlace(len(ivs), func(i, j int) bool {
				a, b := ivs[i], ivs[j]
				if a.Start != b.Start {
					return a.Start < b.Start
				}
				if a.Weight != b.Weight {
					return a.Weight > b.Weight
				}
				return a.End < b.End
			}, func(i, j int) { ivs[i], ivs[j] = ivs[j], ivs[i] })
		}
	} else if !inOrder {
		ivs := f.Intervals
		sortInPlace(len(ivs), func(i, j int) bool {
			a, b := ivs[i], ivs[j]
			if a.Start != b.Start {
				return a.Start < b.Start
			}
			if a.Weight != b.Weight {
				return a.Weight > b.Weight
			}
			return a.End < b.End
		}, func(i, j int) { ivs[i], ivs[j] = ivs[j], ivs[i] })
	}

	// 3. Linear-scan allocation for GP and FP banks independently.
	var rawGPCallerBuf [32]Reg
	rawGPCaller := append(rawGPCallerBuf[:0], tgt.Regs.GPCallerOrder...)
	gpCalleeRegs := tgt.Regs.GPCalleeOrder
	var fpCallerBuf [32]Reg
	fpCallerRegs := append(fpCallerBuf[:0], tgt.Regs.FPCallerOrder...)
	if tgt.Arch == ArchARM64 && !hasBulkOrGrow {
		rawGPCaller = append(rawGPCaller, intRetReg)
		fpCallerRegs = append(fpCallerRegs, fpRetReg)
	}
	// Interprocedural register partitioning (32-reg targets): bias compact
	// call-free Wave-0 leaf functions toward the upper end of the caller-saved
	// temporary banks so Wave-1+ callers (which allocate from the lower end)
	// keep hot loop values live across leaf calls with fewer caller-save spills.
	// Gated to ARM64 (where X9..X15 / V16..V30 are pure non-arg temporaries);
	// on 16-reg AMD64, R8..R11 overlap IntArgRegs and R11/XMM8..11 incur REX
	// overhead and scratch pressure.
	if tgt.Arch == ArchARM64 && !f.HasAnyCall && !f.HasTailCall && len(f.Nodes) <= 128 {
		revSlice := func(s []Reg) {
			for l, r := 0, len(s)-1; l < r; l, r = l+1, r-1 {
				s[l], s[r] = s[r], s[l]
			}
		}
		if len(rawGPCaller) >= 7 {
			revSlice(rawGPCaller[:7]) // X9..X15 -> X15..X9
		}
		if len(fpCallerRegs) >= 15 {
			revSlice(fpCallerRegs[:15]) // V16..V30 -> V30..V16
		}
	}
	fpCalleeRegs := tgt.Regs.FPCalleeOrder

	var gpCallerBuf [32]Reg
	gpCallerRegs := gpCallerBuf[:0]
	for _, r := range rawGPCaller {
		if !excludeGP.Has(r) {
			gpCallerRegs = append(gpCallerRegs, r)
		}
	}
	// Put registers in csGP iff calleeSavedABI && calleeSavedGP.has(r); otherwise
	// they are free caller-saved regs (saved at the Go->Wasm trampoline boundary).
	var csGP, csFP []Reg
	if calleeSavedABI {
		for _, r := range gpCalleeRegs {
			if excludeGP.Has(r) {
				continue
			}
			if calleeSavedGP.Has(r) {
				csGP = append(csGP, r)
			} else {
				gpCallerRegs = append(gpCallerRegs, r)
			}
		}
		for _, r := range fpCalleeRegs {
			if calleeSavedFP.Has(r) {
				csFP = append(csFP, r)
			} else {
				fpCallerRegs = append(fpCallerRegs, r)
			}
		}
	} else {
		for _, r := range gpCalleeRegs {
			if !excludeGP.Has(r) {
				gpCallerRegs = append(gpCallerRegs, r)
			}
		}
		fpCallerRegs = append(fpCallerRegs, fpCalleeRegs...)
	}

	// Build bidirectional Phi coalescing hints:
	// - phiTargetOf[src] = phiVal (backedge/merge input -> Phi reg)
	// - phiSourceOf[phiVal] = first non-const incoming value (Phi -> entry input reg)
	if cap(f.RAPhiTgt) < nNodes {
		f.RAPhiTgt = SlabMakeNoZero[uint16](f.TmpSlab, nNodes)
		f.RAPhiSrc = SlabMakeNoZero[uint16](f.TmpSlab, nNodes)
	} else {
		f.RAPhiTgt = f.RAPhiTgt[:nNodes]
		f.RAPhiSrc = f.RAPhiSrc[:nNodes]
	}
	phiTargetOf := f.RAPhiTgt
	phiSourceOf := f.RAPhiSrc
	for i := range phiTargetOf {
		phiTargetOf[i] = NoVal
		phiSourceOf[i] = NoVal
	}
	phiTargetBack := SlabMake[bool](f.TmpSlab, nNodes)
	for pi := range f.Phis {
		p := &f.Phis[pi]
		if f.Nodes[p.ValID].Dead || f.Nodes[p.ValID].Op != OpPhi {
			continue
		}
		pBlk := &f.Blocks[f.Nodes[p.ValID].Block]
		for i := uint16(0); i < p.InCount; i++ {
			inp := f.PhiInputs[p.InStart+uint32(i)]
			src := inp.Val
			isBackedge := pBlk.IsLoopHdr && int(inp.Pred) < len(f.Blocks) &&
				(inp.Pred == f.Nodes[p.ValID].Block || f.Blocks[inp.Pred].StartPos >= pBlk.StartPos) &&
				f.Blocks[inp.Pred].LoopDepth >= pBlk.LoopDepth
			for hops := 0; hops < 4 && src != NoVal && int(src) < nNodes && !f.Nodes[src].Op.IsConst(); hops++ {
				curTgt := phiTargetOf[src]
				if curTgt == NoVal {
					phiTargetOf[src] = p.ValID
					phiTargetBack[src] = isBackedge
				} else if isBackedge {
					// Prefer loop-header backedge Phis over non-backedge entry Phis
					// (e.g. dynamically unrolled loop backedge vs scalar epilogue entry),
					// and deeper loops over shallower loops.
					curBlk := &f.Blocks[f.Nodes[curTgt].Block]
					if !phiTargetBack[src] || !curBlk.IsLoopHdr || pBlk.LoopDepth > curBlk.LoopDepth {
						phiTargetOf[src] = p.ValID
						phiTargetBack[src] = true
					}
				}
				if phiSourceOf[p.ValID] == NoVal {
					phiSourceOf[p.ValID] = src
				}
				if f.Nodes[src].Op != OpCopy || f.Nodes[src].Arg0 == NoVal {
					break
				}
				src = f.Nodes[src].Arg0
			}
		}
		// For loop-header Phis, also propagate the Phi register hint backwards
		// through a short recurrence chain (e.g. unrolled `x1 = op(phi, ...); x2 = op(x1, ...)`)
		// so every intermediate recurrence value stays in the Phi's register with zero moves!
		phiBlk := &f.Blocks[f.Nodes[p.ValID].Block]
		if phiBlk.IsLoopHdr {
			for i := uint16(0); i < p.InCount; i++ {
				inp := f.PhiInputs[p.InStart+uint32(i)]
				if inp.Pred == NoBlock || rpoIdx[inp.Pred] < rpoIdx[phiBlk.ID] {
					continue
				}
				// Walk backwards along arg0/arg1 chains up to 10 hops checking if it reaches p.ValID.
				var chain [10]uint16
				cLen := 0
				cur := inp.Val
				reached := false
				for hops := 0; hops < 10 && cur != NoVal && int(cur) < nNodes; hops++ {
					if cur == p.ValID {
						reached = true
						break
					}
					cnd := &f.Nodes[cur]
					if cnd.Dead || f.Blocks[cnd.Block].LoopDepth < phiBlk.LoopDepth {
						break
					}
					var next uint16 = NoVal
					switch cnd.Op {
					case OpCopy:
						next = cnd.Arg0
					case OpI32Sub, OpI64Sub, OpF32Sub, OpF64Sub:
						next = cnd.Arg0
					case OpI32Add, OpI32And, OpI32Or, OpI32Xor, OpI32Mul,
						OpI64Add, OpI64And, OpI64Or, OpI64Xor, OpI64Mul,
						OpF32Add, OpF32Mul, OpF64Add, OpF64Mul, OpSelect:
						if cnd.Arg1 == p.ValID {
							next = cnd.Arg1
						} else if cnd.Arg0 == p.ValID {
							next = cnd.Arg0
						} else if cnd.Arg0 != NoVal && !f.Nodes[cnd.Arg0].Op.IsConst() && f.Blocks[f.Nodes[cnd.Arg0].Block].LoopDepth >= phiBlk.LoopDepth {
							next = cnd.Arg0
						} else if cnd.Arg1 != NoVal && !f.Nodes[cnd.Arg1].Op.IsConst() && f.Blocks[f.Nodes[cnd.Arg1].Block].LoopDepth >= phiBlk.LoopDepth {
							next = cnd.Arg1
						}
					case OpV128Ternary:
						if cnd.Imm32 >= 261 && cnd.Imm32 <= 264 {
							next = cnd.Arg2
						}
					}
					if next == NoVal {
						break
					}
					chain[cLen] = cur
					cLen++
					cur = next
				}
				if reached {
					for ci := 0; ci < cLen; ci++ {
						if phiTargetOf[chain[ci]] == NoVal {
							phiTargetOf[chain[ci]] = p.ValID
						}
					}
				}
			}
		}
	}

	var gpSpills, fpSpills []HomeHull
	var gpSpillVals, fpSpillVals []uint16
	if cap(f.RAPhiCoalesced) < nNodes {
		f.RAPhiCoalesced = SlabMake[bool](f.TmpSlab, nNodes)
	} else {
		f.RAPhiCoalesced = f.RAPhiCoalesced[:nNodes]
		clear(f.RAPhiCoalesced)
	}
	phiCoalesced := f.RAPhiCoalesced
	holeShared := SlabMake[bool](f.TmpSlab, nNodes)

	// Any OpHostBase / OpHostConstBase consumed by OpSpillGap, OpCopy, OpPhi, or any
	// op other than a direct OpLoad/OpStore base cannot be demoted in-place back to
	// its underlying i32 address without leaving dangling references.
	hasAnyHostBase := false
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if !nd.Dead && (nd.Op == OpHostBase || nd.Op == OpHostConstBase) {
			hasAnyHostBase = true
			break
		}
	}
	var noDemoteHost []bool
	if hasAnyHostBase {
		if cap(f.RANoRemat) < nNodes {
			f.RANoRemat = SlabMake[bool](f.TmpSlab, nNodes)
		} else {
			f.RANoRemat = f.RANoRemat[:nNodes]
			clear(f.RANoRemat)
		}
		noDemoteHost = f.RANoRemat
		markNoDemote := func(v uint16) {
			if v != NoVal && int(v) < nNodes {
				op := f.Nodes[v].Op
				if op == OpHostBase || op == OpHostConstBase {
					noDemoteHost[v] = true
				}
			}
		}
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if b.TermCond != NoVal {
				markNoDemote(b.TermCond)
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() || nd.Op == OpParam || nd.Op == OpPhi || nd.Op == OpNop {
					continue
				}
				f.forEachNodeUse(nd, markNoDemote)
			}
		}
		for pi := range f.Phis {
			p := &f.Phis[pi]
			if f.Nodes[p.ValID].Dead {
				continue
			}
			for k := uint16(0); k < p.InCount; k++ {
				markNoDemote(f.PhiInputs[p.InStart+uint32(k)].Val)
			}
		}
	}
	var hostBaseDemoted map[uint16]bool
	noteHostDemoted := func(v uint16) {
		if nd := &f.Nodes[v]; nd.Op == OpHostBase && nd.Arg0 != NoVal {
			if hostBaseDemoted == nil {
				hostBaseDemoted = make(map[uint16]bool, 4)
			}
			hostBaseDemoted[nd.Arg0] = true
		}
	}
	var noDemoteGlobal []bool
	canDemoteHost := func(val uint16, vIV *Interval) bool {
		vNd := &f.Nodes[val]
		if vNd.Op == OpGlobalGet && vNd.Sub != 0 && !(vNd.Typ).IsFPBank() && valWeight[val] <= 2 {
			if noDemoteGlobal == nil {
				noDemoteGlobal = SlabMake[bool](f.TmpSlab, nNodes)
				for pi := range f.Phis {
					p := &f.Phis[pi]
					if f.Nodes[p.ValID].Dead {
						continue
					}
					for k := uint16(0); k < p.InCount; k++ {
						src := f.PhiInputs[p.InStart+uint32(k)].Val
						if src != NoVal && int(src) < nNodes {
							noDemoteGlobal[src] = true
						}
					}
				}
				for _, bid := range f.RPO {
					for _, nid := range f.Blocks[bid].Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead {
							continue
						}
						switch nd.Op {
						case OpCopy, OpSpillGap:
							if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
								noDemoteGlobal[nd.Arg0] = true
							}
						case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpReturn:
							for k := uint16(0); k < nd.Arg1; k++ {
								if v := f.ExtraArgs[nd.Arg0+k]; v != NoVal && int(v) < nNodes {
									noDemoteGlobal[v] = true
								}
							}
							if nd.Op == OpCallIndirect && nd.Arg2 != NoVal && int(nd.Arg2) < nNodes {
								noDemoteGlobal[nd.Arg2] = true
							}
						case OpLoad, OpStore:
							if nd.Sub&MemConstBaseFlag != 0 && nd.Arg2 != NoVal && int(nd.Arg2) < nNodes {
								noDemoteGlobal[nd.Arg2] = true
							}
						}
					}
				}
			}
			return !noDemoteGlobal[val]
		}
		if noDemoteHost != nil && noDemoteHost[val] {
			return false
		}
		return vNd.Op == OpHostConstBase || (vNd.Op == OpHostBase && vNd.Sub == 0 && !vIV.CrossCall && !phiCoalesced[vNd.Arg0] && !holeShared[vNd.Arg0] && ivEnd[vNd.Arg0] >= vIV.End)
	}

	// Precompute per-call-site weighted save/restore cost: trap-only panic/abort
	// call blocks (coldTrap) execute at most once on trap so cost 0; br_table arms
	// inside loops divide weight by switch arity (capped at 8).
	var csCallWeight []uint64
	if len(f.CallSites) > 0 {
		coldTrap := SlabMake[bool](f.TmpSlab, nBlocks)
		for ri := len(f.RPO) - 1; ri >= 0; ri-- {
			bid := f.RPO[ri]
			b := &f.Blocks[bid]
			switch b.Term {
			case TermTrap:
				coldTrap[bid] = true
			case TermJump:
				if b.Succ0 != NoBlock && coldTrap[b.Succ0] {
					coldTrap[bid] = true
				}
			case TermBranch:
				if b.Succ0 != NoBlock && b.Succ1 != NoBlock && coldTrap[b.Succ0] && coldTrap[b.Succ1] {
					coldTrap[bid] = true
				}
			}
		}
		var swWeight []uint32
		if !fastTier && f.OpFlags&FlagBrTable != 0 {
			swWeight = SlabMake[uint32](f.TmpSlab, nBlocks)
			armTag := SlabMake[uint32](f.TmpSlab, nBlocks)
			seenTgt := SlabMake[uint32](f.TmpSlab, nBlocks)
			var seenEpoch, nextArmTag uint32
			swWeight[f.RPO[0]] = 4096
			addSucc := func(s uint16, fromRI int, tag, add uint32) {
				if s == NoBlock || int(s) >= nBlocks || rpoIdx[s] <= fromRI {
					return
				}
				if swWeight[s] == 0 {
					armTag[s] = tag
					swWeight[s] = add
					return
				}
				if tag != 0 && armTag[s] == tag {
					if add > swWeight[s] {
						swWeight[s] = add
					}
					return
				}
				armTag[s] = 0
				nw := swWeight[s] + add
				if nw > 4096 {
					nw = 4096
				}
				swWeight[s] = nw
			}
			for ri, bid := range f.RPO {
				w := swWeight[bid]
				if w == 0 {
					continue
				}
				tag := armTag[bid]
				b := &f.Blocks[bid]
				switch b.Term {
				case TermJump:
					addSucc(b.Succ0, ri, tag, w)
				case TermBranch:
					addSucc(b.Succ0, ri, tag, w)
					addSucc(b.Succ1, ri, tag, w)
				case TermBrTable:
					seenEpoch++
					var k uint32
					cnt := func(t uint16) {
						if t != NoBlock && int(t) < nBlocks && !coldTrap[t] && seenTgt[t] != seenEpoch {
							seenTgt[t] = seenEpoch
							k++
						}
					}
					for i := uint32(0); i < b.TableCount; i++ {
						cnt(f.TableTargets[b.TableStart+i])
					}
					cnt(b.Succ0)
					armW := w
					split := k >= 4
					if split {
						armW = w / k
						if armW < 1 {
							armW = 1
						}
					}
					seenEpoch++
					prop := func(t uint16) {
						if t != NoBlock && int(t) < nBlocks && !coldTrap[t] && seenTgt[t] != seenEpoch {
							seenTgt[t] = seenEpoch
							tTag := tag
							if split {
								nextArmTag++
								tTag = nextArmTag
							}
							addSucc(t, ri, tTag, armW)
						}
					}
					for i := uint32(0); i < b.TableCount; i++ {
						prop(f.TableTargets[b.TableStart+i])
					}
					prop(b.Succ0)
				}
			}
		}
		csCallWeight = SlabMakeNoZero[uint64](f.TmpSlab, len(f.CallSites))
		for ci, cs := range f.CallSites {
			cb := f.Nodes[cs.NodeID].Block
			if coldTrap[cb] {
				csCallWeight[ci] = 0
			} else {
				w := 2 * depthWeight(cs.LoopDepth)
				if swWeight != nil && swWeight[cb] > 0 && swWeight[cb] < 4096 {
					w = (w*uint64(swWeight[cb]) + 2048) / 4096
					if w == 0 {
						w = 1
					}
				}
				csCallWeight[ci] = w
			}
		}
	}

	allocateBank := func(isFloat bool, callerPool, calleePool []Reg) {
		var poolMask RegMask
		for _, r := range callerPool {
			poolMask = poolMask.Add(r)
		}
		for _, r := range calleePool {
			poolMask = poolMask.Add(r)
		}
		type activeItem struct {
			ivIdx       int
			val         uint16
			end         int32
			pinnedUntil int32
			weight      uint64
			reg         Reg

			holePhiPlus1 uint16 // inner-loop header Phi (+1) currently borrowing this reg in a live-range hole
			holeCurVal   uint16 // latest recurrence value holding the borrowed hole register
		}
		var nodeUsesVal func(v, target uint16) bool
		nodeUsesVal = func(v, target uint16) bool {
			if v == NoVal || int(v) >= nNodes {
				return false
			}
			if v == target {
				return true
			}
			if int(v) < len(f.Fused) && f.Fused[v] {
				fn := &f.Nodes[v]
				if nodeUsesVal(fn.Arg0, target) {
					return true
				}
				if fn.Arg1 != NoVal && fn.Op != OpI32Eqz && fn.Op != OpI64Eqz && nodeUsesVal(fn.Arg1, target) {
					return true
				}
				if fn.Op == OpSelect && fn.Arg2 != NoVal && nodeUsesVal(fn.Arg2, target) {
					return true
				}
			}
			return false
		}
		usedAfterInBlock := func(bid uint16, afterPos int32, target uint16) bool {
			b := &f.Blocks[bid]
			if b.TermCond != NoVal && nodeUsesVal(b.TermCond, target) {
				return true
			}
			for j := len(b.Nodes) - 1; j >= 0; j-- {
				nid := b.Nodes[j]
				nd := &f.Nodes[nid]
				if nd.Pos <= afterPos {
					break
				}
				if nd.Dead || nd.Op.IsConst() || (int(nid) < len(f.Fused) && f.Fused[nid]) {
					continue
				}
				switch nd.Op {
				case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpReturn:
					for k := uint16(0); k < nd.Arg1; k++ {
						if nodeUsesVal(f.ExtraArgs[nd.Arg0+k], target) {
							return true
						}
					}
				case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
					if nodeUsesVal(nd.Arg0, target) || nodeUsesVal(nd.Arg1, target) || nodeUsesVal(nd.Arg2, target) {
						return true
					}
				case OpParam, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop:
				case OpLoad:
					if nodeUsesVal(nd.Arg0, target) || (nd.Sub&MemConstBaseFlag != 0 && nodeUsesVal(nd.Arg2, target)) {
						return true
					}
				case OpStore:
					if nodeUsesVal(nd.Arg0, target) || nodeUsesVal(nd.Arg1, target) || (nd.Sub&MemConstBaseFlag != 0 && nodeUsesVal(nd.Arg2, target)) {
						return true
					}
				default:
					if nodeUsesVal(nd.Arg0, target) {
						return true
					}
					if nd.Arg1 != NoVal && nd.Op != OpI32Eqz && nd.Op != OpI64Eqz && nd.Op != OpGlobalSet && nd.Op != OpSpillGap && nodeUsesVal(nd.Arg1, target) {
						return true
					}
				}
			}
			return false
		}
		var activeBuf [32]activeItem
		active := activeBuf[:0]
		var usedMask RegMask
		var regCount [32]int8
		var loopPhiAvoidUntil [32]int32

		hasHole := func(aVal uint16, ivStart, ivEnd int32, ivStartBlk uint16) bool {
			if !denseLiveness || phiCoalesced[aVal] || hostBaseDemoted[aVal] {
				return false
			}
			c := valToCross[aVal]
			if c == NoVal {
				return false
			}
			cWord := int(c >> 6)
			cBit := uint64(1) << (c & 63)
			startRI := rpoIdx[ivStartBlk]
			if startRI < 0 {
				return false
			}
			for startRI > 0 && f.Blocks[f.RPO[startRI-1]].EndPos > ivStart {
				startRI--
			}
			for ri := startRI; ri < len(f.RPO); ri++ {
				bid := f.RPO[ri]
				b := &f.Blocks[bid]
				if b.StartPos >= ivEnd {
					break
				}
				if b.EndPos <= ivStart {
					continue
				}
				if f.Nodes[aVal].Block == bid {
					return false
				}
				bo := int(bid) * crossWords
				if (liveIn[bo+cWord]&cBit) != 0 || (liveOut[bo+cWord]&cBit) != 0 {
					return false
				}
			}
			return true
		}
		canReuseRegHole := func(r Reg, iv *Interval) bool {
			if !denseLiveness {
				return false
			}
			if iv.IsConst && valToCross[iv.Val] != NoVal {
				return false
			}
			ivBlk := f.Nodes[iv.Val].Block
			found := false
			for ai := range active {
				if active[ai].reg == r {
					found = true
					if active[ai].pinnedUntil > iv.Start || active[ai].holePhiPlus1 != 0 || !hasHole(active[ai].val, iv.Start, iv.End, ivBlk) {
						return false
					}
				}
			}
			return found
		}

		for idx := range f.Intervals {
			iv := &f.Intervals[idx]
			if iv.IsFloat != isFloat {
				continue
			}
			// Expire finished intervals (<= allows dest to reuse dead operand reg & coalesce Phi backedges!).
			w := 0
			for _, a := range active {
				if a.end <= iv.Start {
					regCount[a.reg]--
					if regCount[a.reg] == 0 {
						usedMask = usedMask.Remove(a.reg)
					}
					if f.Nodes[a.val].Op == OpPhi && f.Blocks[f.Nodes[a.val].Block].IsLoopHdr {
						hdrBlk := &f.Blocks[f.Nodes[a.val].Block]
						blkEnd := f.Blocks[f.Nodes[iv.Val].Block].EndPos
						if hdrBlk.LoopEndBlk != NoBlock && int(hdrBlk.LoopEndBlk) < len(f.Blocks) {
							if le := f.Blocks[hdrBlk.LoopEndBlk].EndPos; le > blkEnd {
								blkEnd = le
							}
						}
						if blkEnd > loopPhiAvoidUntil[a.reg] {
							loopPhiAvoidUntil[a.reg] = blkEnd
						}
					}
					continue
				}
				active[w] = a
				w++
			}
			active = active[:w]

			// Choose an available register honoring call clobbers.
			clob := iv.ClobGP
			if isFloat {
				clob = iv.ClobFP
			}
			pick := RegNone
			pickedHole := false
			activeWeight := iv.Weight
			// Try bidirectional Phi coalescing hint first.
			if tgt := phiTargetOf[iv.Val]; tgt != NoVal {
				if hr := f.Nodes[tgt].PhysReg; hr != RegNone && (!iv.CrossCall || !clob.Has(hr)) {
					if !usedMask.Has(hr) {
						pick = hr
						if f.Nodes[tgt].Op == OpPhi && f.Blocks[f.Nodes[tgt].Block].IsLoopHdr {
							// Preserve the loop-header Phi's spill-cost density on its coalesced
							// backedge continuation so short-lived temps do not evict it and
							// break backedge coalescing.
							tSpan := uint64(ivEnd[tgt] - ivStart[tgt] + 64)
							if tSpan > 256 {
								tSpan = 256
							}
							if tw := (valWeight[tgt] * 1024) / tSpan; tw > activeWeight {
								activeWeight = tw
							}
						}
					} else if regCount[hr] == 1 && f.Nodes[tgt].Op == OpPhi {
						// Check if tgt is an inner-loop header Phi currently borrowing hr in a
						// live-range hole of an outer value: advance holeCurVal if dead at iv.start!
						ivBlk := f.Nodes[iv.Val].Block
						for ai := range active {
							if active[ai].reg == hr && active[ai].holePhiPlus1 == tgt+1 && active[ai].pinnedUntil >= iv.End {
								prevH := active[ai].holeCurVal
								if prevH != NoVal && lastRealUse[prevH]-1 <= iv.Start && denseLiveness {
									prevC := valToCross[prevH]
									if prevC == NoVal || (liveOut[int(ivBlk)*crossWords+int(prevC>>6)]&(uint64(1)<<(prevC&63))) == 0 {
										f.Nodes[iv.Val].PhysReg = hr
										active[ai].holeCurVal = iv.Val
										phiCoalesced[tgt] = true
										pick = hr
										break
									}
								}
							}
						}
						if pick != RegNone {
							continue
						}
						if lastRealUse[tgt]-1 <= iv.Start {
							// Zero-move loop backedge Phi coalescing: tgt's last real use is at or
							// before iv.start (e.g. i_next = phi_i + 1) and tgt is not live-out of
							// iv's block. Reuse tgt's register directly!
							if valToCross != nil {
								tgtC := valToCross[tgt]
								if tgtC == NoVal || (denseLiveness && (liveOut[int(ivBlk)*crossWords+int(tgtC>>6)]&(uint64(1)<<(tgtC&63))) == 0) {
									for ai := range active {
										if active[ai].val == tgt && active[ai].reg == hr {
											f.Nodes[iv.Val].PhysReg = hr
											// Shrink tgt's interval end to iv.start so a call at iv.start
											// does not treat dead tgt as live across the call!
											f.Intervals[active[ai].ivIdx].End = iv.Start
											if iv.End > active[ai].end {
												active[ai].end = iv.End
											}
											// Pin coalesced Phi register against eviction: tgt still holds hr,
											// so evicting iv.val and reassigning hr to another interval would clobber tgt!
											active[ai].weight = ^uint64(0)
											active[ai].pinnedUntil = active[ai].end
											active[ai].val = iv.Val
											active[ai].ivIdx = idx
											phiCoalesced[tgt] = true
											phiCoalesced[iv.Val] = true
											pick = hr
											break
										}
									}
									if pick != RegNone {
										continue
									}
								}
							}
						} else {
							// Dead-Phi in-place coalescing (same-block AND multi-block loops):
							// if tgt is not used after iv.start in ivBlk, not live-out of ivBlk,
							// and never simultaneously live with iv.val in any block spanning
							// (ivBlk .. iv.End), write iv.val directly into tgt's register!
							// Eliminates backedge MOVs and branch inversions across multi-block loops.
							blk := &f.Blocks[ivBlk]
							if denseLiveness && iv.Start >= blk.StartPos &&
								(valToCross[tgt] == NoVal || (liveOut[int(ivBlk)*crossWords+int(valToCross[tgt]>>6)]&(uint64(1)<<(valToCross[tgt]&63))) == 0) &&
								!usedAfterInBlock(ivBlk, iv.Start, tgt) {
								disjoint := iv.End <= blk.EndPos
								if !disjoint && valToCross[iv.Val] != NoVal && valToCross[tgt] != NoVal {
									disjoint = true
									ivC, tgtC := valToCross[iv.Val], valToCross[tgt]
									ivW, ivB := int(ivC>>6), uint64(1)<<(ivC&63)
									tgtW, tgtB := int(tgtC>>6), uint64(1)<<(tgtC&63)
									for ri := rpoIdx[ivBlk] + 1; ri < len(f.RPO); ri++ {
										ob := &f.Blocks[f.RPO[ri]]
										if ob.StartPos >= iv.End {
											break
										}
										bo := int(ob.ID) * crossWords
										ivLive := (liveIn[bo+ivW]&ivB) != 0 || (liveOut[bo+ivW]&ivB) != 0
										if ivLive && ((liveIn[bo+tgtW]&tgtB) != 0 || (liveOut[bo+tgtW]&tgtB) != 0) {
											disjoint = false
											break
										}
									}
								}
								if disjoint {
									for ai := range active {
										if active[ai].val == tgt && active[ai].reg == hr && active[ai].end >= iv.End && active[ai].pinnedUntil <= iv.Start {
											f.Nodes[iv.Val].PhysReg = hr
											active[ai].pinnedUntil = iv.End
											phiCoalesced[tgt] = true
											pick = hr
											break
										}
									}
									if pick != RegNone {
										continue
									}
								}
							}
						}
					}
				}
			}
			noCallee := f.HasAllocCall && !isFloat && iv.CrossCall && f.Nodes[iv.Val].IsGCRef
			if pick == RegNone {
				if src := phiSourceOf[iv.Val]; src != NoVal {
					if hr := f.Nodes[src].PhysReg; hr != RegNone && (!iv.CrossCall || !clob.Has(hr)) && !(noCallee && calleeSavedGP.Has(hr)) {
						if !usedMask.Has(hr) {
							pick = hr
						} else if regCount[hr] == 1 && f.Nodes[iv.Val].Op == OpPhi {
							// Hole-aware inner-loop Phi coalescing: if iv.val is a loop-header
							// Phi whose entry value src is completely dead throughout [hdr..LoopEndBlk]
							// (only live in a disjoint RPO hole such as a skipped-loop edge or cold
							// sibling branch), borrow src's register hr for iv.val and its recurrence!
							hdrBlk := &f.Blocks[f.Nodes[iv.Val].Block]
							if denseLiveness && hdrBlk.IsLoopHdr && hdrBlk.LoopEndBlk != NoBlock && int(hdrBlk.LoopEndBlk) < len(f.Blocks) {
								loopEndPos := f.Blocks[hdrBlk.LoopEndBlk].EndPos
								srcC := valToCross[src]
								if loopEndPos >= iv.End && srcC != NoVal && !hostBaseDemoted[src] {
									holeSafe := true
									for _, otherPhi := range hdrBlk.Phis {
										if otherPhi == iv.Val || f.Nodes[otherPhi].Dead || f.Nodes[otherPhi].Op != OpPhi {
											continue
										}
										op := &f.Phis[f.Nodes[otherPhi].Arg0]
										for k := uint16(0); k < op.InCount; k++ {
											if f.PhiInputs[op.InStart+uint32(k)].Val == src {
												holeSafe = false
												break
											}
										}
										if !holeSafe {
											break
										}
									}
									if holeSafe && !denseLiveness {
										holeSafe = false
									}
									if holeSafe {
										srcWord := int(srcC >> 6)
										srcBit := uint64(1) << (srcC & 63)
										startRI := rpoIdx[f.Nodes[iv.Val].Block]
										if startRI < 0 {
											startRI = 0
										}
										for ri := startRI; ri < len(f.RPO); ri++ {
											bid := f.RPO[ri]
											b := &f.Blocks[bid]
											if b.StartPos >= loopEndPos {
												break
											}
											if b.EndPos <= hdrBlk.StartPos {
												continue
											}
											bo := int(bid) * crossWords
											if (liveIn[bo+srcWord]&srcBit) != 0 || (liveOut[bo+srcWord]&srcBit) != 0 {
												holeSafe = false
												break
											}
											if b.TermCond == src || usedAfterInBlock(bid, b.StartPos-1, src) {
												holeSafe = false
												break
											}
										}
									}
									if holeSafe {
										for ai := range active {
											if active[ai].val == src && active[ai].reg == hr && active[ai].end >= loopEndPos && active[ai].pinnedUntil <= iv.Start {
												f.Nodes[iv.Val].PhysReg = hr
												active[ai].pinnedUntil = loopEndPos
												active[ai].weight = ^uint64(0)
												active[ai].holePhiPlus1 = iv.Val + 1
												active[ai].holeCurVal = iv.Val
												phiCoalesced[iv.Val] = true
												phiCoalesced[src] = true
												pick = hr
												break
											}
										}
										if pick != RegNone {
											continue
										}
									}
								}
							}
						}
						if pick == RegNone && usedMask.Has(hr) && (isFloat || !excludeGP.Has(hr)) && canReuseRegHole(hr, iv) {
							pick = hr
							pickedHole = true
						}
					}
				}
			}
			// A phi hint must not reuse an unallocatable or module-global-pinned register.
			if pick != RegNone && (!poolMask.Has(pick) || (!isFloat && excludeGP.Has(pick))) {
				pick = RegNone
			}
			if pick == RegNone && iv.HintReg != RegNone && poolMask.Has(iv.HintReg) && !usedMask.Has(iv.HintReg) && (!iv.CrossCall || !clob.Has(iv.HintReg)) && !(noCallee && calleeSavedGP.Has(iv.HintReg)) {
				if isFloat || !excludeGP.Has(iv.HintReg) {
					pick = iv.HintReg
				}
			}
			// Dead-operand register reuse: if arg0 just expired at iv.start, reuse its
			// register to minimize distinct register footprint and prologue/epilogue saves.
			// For in-place ternary V128 ops (relaxed_madd/nmadd, bitselect), prefer arg2
			// (the accumulator/mask register updated in-place by FMLA/FMLS/BSL/VFMADD231)
			// and avoid arg0/arg1 so the emitter avoids 2 extra MOV.16B copies.
			// Never steal a loop-header Phi's register for an intermediate non-backedge node
			// (e.g. `sub` feeding `csel` backedge), which would force a backedge MOV trampoline.
			var v128TernaryAvoid RegMask
			if pick == RegNone {
				nd := &f.Nodes[iv.Val]
				isInPlaceV128Ternary := nd.Op == OpV128Ternary && (nd.Imm32 == 82 || (nd.Imm32 >= 261 && nd.Imm32 <= 264))
				if isInPlaceV128Ternary {
					if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
						if r := f.Nodes[nd.Arg0].PhysReg; r != RegNone {
							v128TernaryAvoid = v128TernaryAvoid.Add(r)
						}
					}
					if nd.Arg1 != NoVal && int(nd.Arg1) < nNodes {
						if r := f.Nodes[nd.Arg1].PhysReg; r != RegNone {
							v128TernaryAvoid = v128TernaryAvoid.Add(r)
						}
					}
					if nd.Arg2 != NoVal && int(nd.Arg2) < nNodes {
						a2 := &f.Nodes[nd.Arg2]
						if !(a2.Op == OpPhi && f.Blocks[a2.Block].IsLoopHdr && phiTargetOf[iv.Val] != nd.Arg2) &&
							(a2.Typ).IsFPBank() == isFloat && a2.PhysReg != RegNone && !v128TernaryAvoid.Has(a2.PhysReg) &&
							poolMask.Has(a2.PhysReg) && !usedMask.Has(a2.PhysReg) && (!iv.CrossCall || !clob.Has(a2.PhysReg)) {
							pick = a2.PhysReg
						}
					}
				} else if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && nd.Op != OpPhi && nd.Op != OpCall && nd.Op != OpCallIndirect && nd.Op != OpParam && !nd.Op.IsConst() {
					a0 := &f.Nodes[nd.Arg0]
					if !(a0.Op == OpPhi && f.Blocks[a0.Block].IsLoopHdr && phiTargetOf[iv.Val] != nd.Arg0) &&
						(a0.Typ).IsFPBank() == isFloat && a0.PhysReg != RegNone && poolMask.Has(a0.PhysReg) && !usedMask.Has(a0.PhysReg) && (!iv.CrossCall || !clob.Has(a0.PhysReg)) && !(noCallee && calleeSavedGP.Has(a0.PhysReg)) {
						if isFloat || !excludeGP.Has(a0.PhysReg) {
							pick = a0.PhysReg
						}
					}
				}
			}
			tryPool := func(pool []Reg) Reg {
				var fallback Reg = RegNone
				for _, r := range pool {
					if !usedMask.Has(r) && (!iv.CrossCall || !clob.Has(r)) {
						if loopPhiAvoidUntil[r] > iv.Start || v128TernaryAvoid.Has(r) {
							if fallback == RegNone {
								fallback = r
							}
							continue
						}
						return r
					}
				}
				return fallback
			}
			tryHolePool := func(pool []Reg) Reg {
				if !denseLiveness {
					return RegNone
				}
				var fallback Reg = RegNone
				for _, r := range pool {
					if usedMask.Has(r) && (!iv.CrossCall || !clob.Has(r)) && canReuseRegHole(r, iv) {
						if loopPhiAvoidUntil[r] > iv.Start {
							if fallback == RegNone {
								fallback = r
							}
							continue
						}
						return r
					}
				}
				return fallback
			}
			if pick == RegNone {
				pick = tryPool(callerPool)
			}
			// Prefer an already-saved free callee-saved register (0 extra prologue cost),
			// then a dead liveness hole in an already-used caller-saved register (0 extra
			// prologue cost & 0 extra clobbers), before allocating a brand-new CS register.
			if pick == RegNone && !noCallee {
				curCS := f.UsedCSGP
				if isFloat {
					curCS = f.UsedCSFP
				}
				for _, r := range calleePool {
					if curCS.Has(r) && !usedMask.Has(r) && (!iv.CrossCall || !clob.Has(r)) && loopPhiAvoidUntil[r] <= iv.Start {
						pick = r
						break
					}
				}
			}
			if pick == RegNone {
				if r := tryHolePool(callerPool); r != RegNone {
					pick = r
					pickedHole = true
				}
			}
			if pick == RegNone && !noCallee {
				pick = tryPool(calleePool)
			}
			if pick == RegNone && !noCallee {
				if r := tryHolePool(calleePool); r != RegNone {
					pick = r
					pickedHole = true
				}
			}

			// Call-site caller-save: if iv crosses calls and all un-clobbered regs are
			// full, compute per-register weighted save/restore cost in ONE O(log C + k)
			// pass over calls strictly inside (iv.start, iv.end).
			var callCostByReg [32]uint64
			callCostComputed := false
			computeCallCosts := func() {
				if callCostComputed {
					return
				}
				callCostComputed = true
				nCS := len(f.CallSites)
				lo, hi := 0, nCS
				for lo < hi {
					mid := int(uint(lo+hi) >> 1)
					if f.CallSites[mid].Pos <= iv.Start {
						lo = mid + 1
					} else {
						hi = mid
					}
				}
				for ci := lo; ci < nCS; ci++ {
					cs := f.CallSites[ci]
					if cs.Pos >= iv.End {
						break
					}
					if !csHasVal(ci, iv.Val) {
						continue
					}
					cMask := cs.ClobGP
					if isFloat {
						cMask = cs.ClobFP
					}
					wCall := csCallWeight[ci]
					if wCall == 0 {
						continue
					}
					for m := uint32(cMask); m != 0; m &= m - 1 {
						r := bits.TrailingZeros32(m)
						callCostByReg[r] += wCall
					}
				}
			}

			allowCallerSave := false
			ivOp := f.Nodes[iv.Val].Op
			if pick == RegNone && iv.CrossCall && !iv.IsConst && ivOp != OpHostBase && ivOp != OpHostConstBase {
				hasFreeCaller := false
				for _, r := range callerPool {
					if !usedMask.Has(r) {
						hasFreeCaller = true
						break
					}
				}
				if hasFreeCaller {
					computeCallCosts()
					bestReg := RegNone
					bestCost := valWeight[iv.Val]
					for _, r := range callerPool {
						if usedMask.Has(r) {
							continue
						}
						if c := callCostByReg[r]; c < bestCost {
							bestCost = c
							bestReg = r
						}
					}
					if bestReg != RegNone {
						// Check if evicting a truly cold non-clobbered active interval (< half
						// the real call-save cost in matching raw weight units) is strictly
						// cheaper than saving/restoring bestReg at every hot loop call inside iv!
						cheaperVictim := false
						for _, a := range active {
							if a.pinnedUntil > iv.Start || regCount[a.reg] > 1 || clob.Has(a.reg) || (noCallee && calleeSavedGP.Has(a.reg)) {
								continue
							}
							if valWeight[a.val]*2 < bestCost && a.weight*2 < iv.Weight {
								cheaperVictim = true
								break
							}
						}
						if !cheaperVictim {
							allowCallerSave = true
							pick = bestReg
						}
					}
				}
			}

			if pick != RegNone {
				if pickedHole {
					holeShared[iv.Val] = true
					for ai := range active {
						if active[ai].reg == pick {
							holeShared[active[ai].val] = true
							if iv.End > active[ai].pinnedUntil {
								active[ai].pinnedUntil = iv.End
							}
						}
					}
				}
				f.Nodes[iv.Val].PhysReg = pick
				regCount[pick]++
				usedMask = usedMask.Add(pick)
				active = append(active, activeItem{ivIdx: idx, val: iv.Val, end: iv.End, weight: activeWeight, reg: pick})
				if isFloat {
					if calleeSavedFP.Has(pick) {
						f.UsedCSFP = f.UsedCSFP.Add(pick)
					}
				} else {
					if calleeSavedGP.Has(pick) {
						f.UsedCSGP = f.UsedCSGP.Add(pick)
					}
				}
				continue
			}

			// Evict lowest-weight compatible active interval (tie-break by furthest end).
			// Zero-spill-cost remat candidates (constants, OpHostConstBase, demotable
			// OpHostBase) must never evict a real variable that would spill to [SP].
			isZeroSpill := func(val uint16, vIV *Interval) bool {
				return vIV.IsConst || canDemoteHost(val, vIV)
			}
			// Effective spill cost of an active victim: zero-spill rematerializable
			// constants and demotable host bases cost far less to rematerialize than
			// spilling a real variable to [SP], so real variables should evict cheap
			// constants before spilling themselves.
			victimWeight := func(a activeItem, ivIsZero bool) uint64 {
				w := a.weight
				if ivIsZero {
					return w
				}
				vIV := &f.Intervals[a.ivIdx]
				if vIV.IsConst {
					vNd := &f.Nodes[a.val]
					if vNd.Op == OpConstI32 && (vNd.Imm64 <= 0xFFFF || uint32(^vNd.Imm64) <= 0xFFFF) {
						return w >> 3 // 1-insn MOVZ/MOVN: ~8x cheaper than stack spill/reload
					}
					if vNd.Op == OpConstI64 && (vNd.Imm64 <= 0xFFFF || ^vNd.Imm64 <= 0xFFFF) {
						return w >> 3
					}
					return w >> 1 // multi-insn / FP const: ~2x cheaper than stack spill/reload
				}
				if canDemoteHost(a.val, vIV) {
					return w >> 1
				}
				return w
			}
			ivZeroSpill := isZeroSpill(iv.Val, iv)
			bestVictim := -1
			var bestVictimW uint64
			for ai, a := range active {
				if a.pinnedUntil > iv.Start || regCount[a.reg] > 1 || (noCallee && calleeSavedGP.Has(a.reg)) {
					continue
				}
				if iv.CrossCall && !allowCallerSave && clob.Has(a.reg) {
					continue
				}
				if ivZeroSpill && !isZeroSpill(a.val, &f.Intervals[a.ivIdx]) {
					continue
				}
				aw := victimWeight(a, ivZeroSpill)
				if aw < iv.Weight || (aw == iv.Weight && a.end > iv.End) {
					if bestVictim < 0 || aw < bestVictimW ||
						(aw == bestVictimW && a.end > active[bestVictim].end) {
						bestVictim = ai
						bestVictimW = aw
					}
				}
			}
			// If no non-clobbered victim exists for a hot crossCall value, allow
			// evicting a much colder caller-saved interval when call-site save/restore
			// is cheaper than spilling iv.
			if bestVictim < 0 && iv.CrossCall && !allowCallerSave && !iv.IsConst && ivOp != OpHostBase && ivOp != OpHostConstBase {
				for ai, a := range active {
					if a.pinnedUntil > iv.Start || regCount[a.reg] > 1 || !clob.Has(a.reg) || (noCallee && calleeSavedGP.Has(a.reg)) || a.weight*2 >= iv.Weight {
						continue
					}
					computeCallCosts()
					if callCostByReg[a.reg] < valWeight[iv.Val] {
						if bestVictim < 0 || a.weight < active[bestVictim].weight ||
							(a.weight == active[bestVictim].weight && a.end > active[bestVictim].end) {
							bestVictim = ai
						}
					}
				}
			}
			if bestVictim >= 0 {
				vItem := active[bestVictim]
				reg := vItem.reg
				f.Nodes[vItem.val].PhysReg = RegNone
				vIV := f.Intervals[vItem.ivIdx]
				if vIV.IsConst {
					// Evicted constant falls back to zero-spill-slot rematerialization!
					f.Nodes[vItem.val].Remat = true
				} else if canDemoteHost(vItem.val, &vIV) {
					// RematClosed OpHostConstBase or RematDependent OpHostBase whose input
					// already outlives it without intervening call/coalesce clobber: demote with zero spill slot!
					f.Nodes[vItem.val].Remat = true
					noteHostDemoted(vItem.val)
				} else if isFloat {
					fpSpills = SlabAppendOne(f.TmpSlab, fpSpills, HomeHull{HomeID: uint16(len(fpSpillVals)), StartInst: uint32(vIV.Start), EndInst: uint32(vIV.End + 1), Width: 8})
					fpSpillVals = SlabAppendOne(f.TmpSlab, fpSpillVals, vItem.val)
				} else {
					gpSpills = SlabAppendOne(f.TmpSlab, gpSpills, HomeHull{HomeID: uint16(len(gpSpillVals)), StartInst: uint32(vIV.Start), EndInst: uint32(vIV.End + 1), Width: 8})
					gpSpillVals = SlabAppendOne(f.TmpSlab, gpSpillVals, vItem.val)
				}
				f.Nodes[iv.Val].PhysReg = reg
				active[bestVictim] = activeItem{ivIdx: idx, val: iv.Val, end: iv.End, weight: iv.Weight, reg: reg}
				continue
			}

			// Spill current interval (or rematerialize if constant / demotable host base).
			f.Nodes[iv.Val].PhysReg = RegNone
			if iv.IsConst {
				f.Nodes[iv.Val].Remat = true
			} else if canDemoteHost(iv.Val, iv) {
				f.Nodes[iv.Val].Remat = true
				noteHostDemoted(iv.Val)
			} else if isFloat {
				fpSpills = SlabAppendOne(f.TmpSlab, fpSpills, HomeHull{HomeID: uint16(len(fpSpillVals)), StartInst: uint32(iv.Start), EndInst: uint32(iv.End + 1), Width: 8})
				fpSpillVals = SlabAppendOne(f.TmpSlab, fpSpillVals, iv.Val)
			} else {
				gpSpills = SlabAppendOne(f.TmpSlab, gpSpills, HomeHull{HomeID: uint16(len(gpSpillVals)), StartInst: uint32(iv.Start), EndInst: uint32(iv.End + 1), Width: 8})
				gpSpillVals = SlabAppendOne(f.TmpSlab, gpSpillVals, iv.Val)
			}
		}
	}

	allocateBank(false, gpCallerRegs, csGP)
	allocateBank(true, fpCallerRegs, csFP)

	// Second-chance spill reclamation: when a later hot loop evicts outer intervals
	// that occupied all registers during an earlier prefix, intervals spilled during
	// that prefix now have completely free register ranges. Reclaim them without
	// adding any call-site saves or evictions, using un-truncated ivEnd[] bounds.
	reclaimEvictedSpills := func(isFloat bool, callerPool, calleePool []Reg, spills *[]HomeHull, spillVals *[]uint16) {
		nS := len(*spillVals)
		if nS == 0 {
			return
		}
		type ivSeg struct {
			start int32
			end   int32
		}
		var occ [32][]ivSeg
		valToIv := SlabMake[int32](f.TmpSlab, nNodes)
		for i := range valToIv {
			valToIv[i] = -1
		}
		for idx := range f.Intervals {
			iv := &f.Intervals[idx]
			if iv.IsFloat != isFloat {
				continue
			}
			valToIv[iv.Val] = int32(idx)
			r := f.Nodes[iv.Val].PhysReg
			if r != RegNone && int(r) < len(occ) {
				end := iv.End
				if ivEnd[iv.Val] > end {
					end = ivEnd[iv.Val]
				}
				segs := occ[r]
				if n := len(segs); n > 0 && iv.Start <= segs[n-1].end {
					if end > segs[n-1].end {
						segs[n-1].end = end
					}
				} else {
					occ[r] = SlabAppendOne(f.TmpSlab, segs, ivSeg{start: iv.Start, end: end})
				}
			}
		}
		order := SlabMake[int](f.TmpSlab, nS)
		for i := 0; i < nS; i++ {
			order[i] = i
		}
		sv := *spillVals
		useSweep := nS > 512
		if useSweep {
			sortInPlace(len(order), func(i, j int) bool {
				ia, ib := valToIv[sv[order[i]]], valToIv[sv[order[j]]]
				if ia < 0 || ib < 0 {
					return ib < ia
				}
				return f.Intervals[ia].Start < f.Intervals[ib].Start
			}, func(i, j int) { order[i], order[j] = order[j], order[i] })
		} else {
			sortInPlace(len(order), func(i, j int) bool {
				a, b := order[i], order[j]
				ia, ib := valToIv[sv[a]], valToIv[sv[b]]
				if ia < 0 || ib < 0 {
					return ib < ia
				}
				wa, wb := f.Intervals[ia].Weight, f.Intervals[ib].Weight
				if wa != wb {
					return wa > wb
				}
				return (ivEnd[sv[a]] - f.Intervals[ia].Start) < (ivEnd[sv[b]] - f.Intervals[ib].Start)
			}, func(i, j int) { order[i], order[j] = order[j], order[i] })
		}
		var sweepPtr [32]int
		var sweepAddedEnd [32]int32
		isFreeReg := func(r Reg, iv *Interval, vEnd int32, clob RegMask, noCallee bool) bool {
			if (!isFloat && excludeGP.Has(r)) || (iv.CrossCall && clob.Has(r)) || (noCallee && calleeSavedGP.Has(r)) {
				return false
			}
			segs := occ[r]
			if useSweep {
				if sweepAddedEnd[r] > iv.Start {
					return false
				}
				p := sweepPtr[r]
				for p < len(segs) && segs[p].end <= iv.Start {
					p++
				}
				sweepPtr[r] = p
				return p >= len(segs) || segs[p].start >= vEnd
			}
			lo, hi := 0, len(segs)
			for lo < hi {
				mid := int(uint(lo+hi) >> 1)
				if segs[mid].end <= iv.Start {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
			return lo >= len(segs) || segs[lo].start >= vEnd
		}
		insertOcc := func(r Reg, start, end int32) {
			if useSweep {
				sweepAddedEnd[r] = end
				return
			}
			segs := occ[r]
			lo, hi := 0, len(segs)
			for lo < hi {
				mid := int(uint(lo+hi) >> 1)
				if segs[mid].start < start {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
			segs = SlabAppendOne(f.TmpSlab, segs, ivSeg{})
			copy(segs[lo+1:], segs[lo:])
			segs[lo] = ivSeg{start: start, end: end}
			occ[r] = segs
		}
		reclaimed := SlabMake[bool](f.TmpSlab, nS)
		anyReclaimed := false
		for _, si := range order {
			v := sv[si]
			ivIdx := valToIv[v]
			if ivIdx < 0 {
				continue
			}
			iv := &f.Intervals[ivIdx]
			vEnd := iv.End
			if ivEnd[v] > vEnd {
				vEnd = ivEnd[v]
			}
			clob := iv.ClobGP
			if isFloat {
				clob = iv.ClobFP
			}
			noCallee := f.HasAllocCall && !isFloat && iv.CrossCall && f.Nodes[v].IsGCRef
			pick := RegNone
			for _, r := range callerPool {
				if isFreeReg(r, iv, vEnd, clob, noCallee) {
					pick = r
					break
				}
			}
			if pick == RegNone {
				curCS := f.UsedCSGP
				if isFloat {
					curCS = f.UsedCSFP
				}
				for _, r := range calleePool {
					if curCS.Has(r) && isFreeReg(r, iv, vEnd, clob, noCallee) {
						pick = r
						break
					}
				}
			}
			if pick == RegNone && valWeight[v] >= 4 {
				for _, r := range calleePool {
					if isFreeReg(r, iv, vEnd, clob, noCallee) {
						pick = r
						break
					}
				}
			}
			if pick != RegNone {
				f.Nodes[v].PhysReg = pick
				insertOcc(pick, iv.Start, vEnd)
				if isFloat {
					if calleeSavedFP.Has(pick) {
						f.UsedCSFP = f.UsedCSFP.Add(pick)
					}
				} else if calleeSavedGP.Has(pick) {
					f.UsedCSGP = f.UsedCSGP.Add(pick)
				}
				reclaimed[si] = true
				anyReclaimed = true
			}
		}
		if anyReclaimed {
			sp := *spills
			w := 0
			for i := 0; i < nS; i++ {
				if reclaimed[i] {
					continue
				}
				sp[w] = sp[i]
				sp[w].HomeID = uint16(w)
				sv[w] = sv[i]
				w++
			}
			*spills = sp[:w]
			*spillVals = sv[:w]
		}
	}
	if !fastTier {
		reclaimEvictedSpills(false, gpCallerRegs, csGP, &gpSpills, &gpSpillVals)
		reclaimEvictedSpills(true, fpCallerRegs, csFP, &fpSpills, &fpSpillVals)
	}

	// Demote any spilled OpHostBase / OpHostConstBase that was marked remat back to
	// normal emitMemBase so it emits zero spill-slot loads/stores.
	hasDemotedHostBase := false
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if !nd.Dead && nd.Remat && (nd.Op == OpHostBase || nd.Op == OpHostConstBase) {
			nd.Dead = true
			hasDemotedHostBase = true
		}
	}
	if hasDemotedHostBase {
		for i := range f.Nodes {
			nd := &f.Nodes[i]
			if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) {
				continue
			}
			if nd.Sub&MemHostBaseFlag != 0 && f.Nodes[nd.Arg0].Dead {
				nd.Arg0 = f.Nodes[nd.Arg0].Arg0
				nd.Sub &^= MemHostBaseFlag
			}
			if nd.Sub&MemConstBaseFlag != 0 && f.Nodes[nd.Arg2].Dead && f.Nodes[nd.Arg2].Op == OpHostConstBase {
				nd.Arg2 = NoVal
				nd.Sub &^= MemConstBaseFlag
			}
		}
	}

	// Record live caller-saved registers that must be saved/restored around each call site
	// by walking the sparse per-call live value list (or O(N log C) interval scan when !denseLiveness).
	if len(f.CallSites) > 0 {
		if denseLiveness {
			for ci := range f.CallSites {
				cs := &f.CallSites[ci]
				callNd := &f.Nodes[cs.NodeID]
				callReg := callNd.PhysReg
				callFloat := (callNd.Typ).IsFPBank()
				noteCSLive := func(v uint16) {
					vNd := &f.Nodes[v]
					r := vNd.PhysReg
					if r == RegNone {
						return
					}
					vFloat := (vNd.Typ).IsFPBank()
					if callReg == r && callFloat == vFloat {
						return
					}
					if vFloat {
						if cs.ClobFP.Has(r) {
							cs.SaveFP = cs.SaveFP.Add(r)
						}
					} else {
						if cs.ClobGP.Has(r) || (f.HasAllocCall && vNd.IsGCRef) {
							cs.SaveGP = cs.SaveGP.Add(r)
						}
					}
				}
				for _, v := range csLiveVals[csLiveOff[ci]:csLiveEnd[ci]] {
					noteCSLive(v)
				}
				if csExtra != nil {
					for _, v := range csExtra[ci] {
						noteCSLive(v)
					}
				}
			}
		} else {
			nCS := len(f.CallSites)
			for idx := range f.Intervals {
				iv := &f.Intervals[idx]
				if !iv.CrossCall {
					continue
				}
				vNd := &f.Nodes[iv.Val]
				r := vNd.PhysReg
				if r == RegNone {
					continue
				}
				lo, hi := 0, nCS
				for lo < hi {
					mid := int(uint(lo+hi) >> 1)
					if f.CallSites[mid].Pos <= iv.Start {
						lo = mid + 1
					} else {
						hi = mid
					}
				}
				vFloat := (vNd.Typ).IsFPBank()
				for ci := lo; ci < nCS && f.CallSites[ci].Pos < iv.End; ci++ {
					cs := &f.CallSites[ci]
					callNd := &f.Nodes[cs.NodeID]
					if callNd.PhysReg == r && (callNd.Typ).IsFPBank() == vFloat {
						continue
					}
					if vFloat {
						if cs.ClobFP.Has(r) {
							cs.SaveFP = cs.SaveFP.Add(r)
						}
					} else {
						if cs.ClobGP.Has(r) || (f.HasAllocCall && vNd.IsGCRef) {
							cs.SaveGP = cs.SaveGP.Add(r)
						}
					}
				}
			}
		}
		for ci := range f.CallSites {
			cs := &f.CallSites[ci]
			n := cs.SaveGP.Count() + cs.SaveFP.Count()
			if f.HasCrossCallV128 && cs.SaveFP != 0 {
				n = cs.SaveGP.Count() + 1 + 2*cs.SaveFP.Count()
			}
			if n > 0 {
				if n > f.CallSaveSlots {
					f.CallSaveSlots = n
				}
				f.SetCallSiteOf(cs.NodeID, ci)
			}
		}
	}

	// RematDependent: demote spilled add/sub(reg, const) GEPs whose base register
	// stays live and preserved across the entire interval, and spilled store-free
	// constant-address loads ([X26, #ea]) in guardMode.
	hasRematCand := false
	hasConstLoadCand := false
	if !fastTier || f.HasAnyLoop {
		for _, v := range gpSpillVals {
			op := f.Nodes[v].Op
			if op == OpI32Add || op == OpI32Sub || op == OpI64Add || op == OpI64Sub {
				hasRematCand = true
			} else if guardMode && op == OpLoad && (f.Nodes[v].Sub == MemI32 || f.Nodes[v].Sub == MemI64) &&
				f.Nodes[v].Arg0 != NoVal && int(f.Nodes[v].Arg0) < nNodes && f.Nodes[f.Nodes[v].Arg0].Op == OpConstI32 {
				hasRematCand = true
				hasConstLoadCand = true
			}
		}
	}
	if hasRematCand {
		if cap(f.RANoRemat) < nNodes {
			f.RANoRemat = SlabMake[bool](f.TmpSlab, nNodes)
		} else {
			f.RANoRemat = f.RANoRemat[:nNodes]
			clear(f.RANoRemat)
		}
		noRemat := f.RANoRemat
		type memWriteEntry struct {
			pos        int32
			hasConstEA bool
			ea         uint64
			sz         uint64
		}
		var memWrites []memWriteEntry
		maxUsePos := SlabMake[int32](f.TmpSlab, nNodes)
		otherBlkUse := SlabMake[bool](f.TmpSlab, nNodes)
		var noLoadRemat []bool
		for pi := range f.Phis {
			p := &f.Phis[pi]
			if f.Nodes[p.ValID].Dead {
				continue
			}
			for k := uint16(0); k < p.InCount; k++ {
				if v := f.PhiInputs[p.InStart+uint32(k)].Val; v != NoVal && int(v) < nNodes {
					otherBlkUse[v] = true
					if tgt.Arch != ArchARM64 {
						noRemat[v] = true
					}
				}
			}
		}
		if hasConstLoadCand {
			noLoadRemat = SlabMake[bool](f.TmpSlab, nNodes)
			copy(noLoadRemat, otherBlkUse)
		}
		bumpUsePos := func(u uint16, p int32, useBlk uint16) {
			if u != NoVal && int(u) < nNodes {
				if p > maxUsePos[u] {
					maxUsePos[u] = p
				}
				if f.Nodes[u].Block != useBlk {
					otherBlkUse[u] = true
				}
			}
		}
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				if hasConstLoadCand {
					switch nd.Op {
					case OpStore:
						mw := memWriteEntry{pos: nd.Pos}
						if nd.Sub&MemFlagMask == 0 && nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && f.Nodes[nd.Arg0].Op == OpConstI32 {
							mw.hasConstEA = true
							mw.ea = uint64(uint32(f.Nodes[nd.Arg0].Imm64)) + uint64(nd.Imm32)
							mw.sz = uint64(MemSizeBytes(nd.Sub))
						}
						memWrites = append(memWrites, mw)
					case OpCall, OpCallIndirect, OpMemCopy, OpMemFill, OpMemGrow:
						memWrites = append(memWrites, memWriteEntry{pos: nd.Pos})
					}
				}
				useP := nd.Pos
				if int(nid) < len(f.Fused) && f.Fused[nid] {
					useP = b.EndPos
				}
				if nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpTailCall || nd.Op == OpThrow || nd.Op == OpReturn {
					for k := uint16(0); k < nd.Arg1; k++ {
						u := f.ExtraArgs[nd.Arg0+k]
						bumpUsePos(u, useP, bid)
						if u != NoVal && int(u) < nNodes {
							otherBlkUse[u] = true
							if tgt.Arch != ArchARM64 {
								noRemat[u] = true
							}
							if hasConstLoadCand {
								noLoadRemat[u] = true
							}
						}
					}
				} else if !nd.Op.IsConst() {
					bumpUsePos(nd.Arg0, useP, bid)
					if nd.Op != OpCopy && nd.Op != OpHostBase && nd.Op != OpGlobalSet && nd.Op != OpSpillGap && nd.Op != OpI32Eqz && nd.Op != OpI64Eqz {
						bumpUsePos(nd.Arg1, useP, bid)
					}
					if nd.Op == OpSelect || nd.Op == OpMemCopy || nd.Op == OpMemFill || nd.Op == OpV128Ternary || ((nd.Op == OpLoad || nd.Op == OpStore) && nd.Sub&MemConstBaseFlag != 0) {
						bumpUsePos(nd.Arg2, useP, bid)
					}
				}
				if nd.Op == OpCopy || nd.Op == OpSpillGap {
					if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
						noRemat[nd.Arg0] = true
					}
				} else if (nd.Op == OpLoad || nd.Op == OpStore) && nd.Sub&MemConstBaseFlag != 0 {
					if nd.Arg2 != NoVal && int(nd.Arg2) < nNodes {
						noRemat[nd.Arg2] = true
					}
				}
			}
			if b.TermCond != NoVal {
				bumpUsePos(b.TermCond, b.EndPos, bid)
			}
		}
		hasAliasingMemWrite := func(ea, sz uint64, lo, hi int32) bool {
			l, r := 0, len(memWrites)
			for l < r {
				m := int(uint(l+r) >> 1)
				if memWrites[m].pos < lo {
					l = m + 1
				} else {
					r = m
				}
			}
			for ; l < len(memWrites) && memWrites[l].pos <= hi; l++ {
				mw := memWrites[l]
				if !mw.hasConstEA || !(mw.ea+mw.sz <= ea || ea+sz <= mw.ea) {
					return true
				}
			}
			return false
		}
		if cap(f.RAFinalEnd) < nNodes {
			f.RAFinalEnd = SlabMake[int32](f.TmpSlab, nNodes)
		} else {
			f.RAFinalEnd = f.RAFinalEnd[:nNodes]
			clear(f.RAFinalEnd)
		}
		finalEnd := f.RAFinalEnd
		ivIdx := SlabMake[int32](f.TmpSlab, nNodes)
		for idx := range f.Intervals {
			iv := &f.Intervals[idx]
			if iv.End >= finalEnd[iv.Val] {
				finalEnd[iv.Val] = iv.End
				ivIdx[iv.Val] = int32(idx + 1)
			}
		}
		w := 0
		for i, v := range gpSpillVals {
			nd := &f.Nodes[v]
			canRemat := false
			if !noRemat[v] && (nd.Op == OpI32Add || nd.Op == OpI32Sub || nd.Op == OpI64Add || nd.Op == OpI64Sub) &&
				nd.Arg0 != NoVal && nd.Arg1 != NoVal &&
				int(nd.Arg0) < nNodes && int(nd.Arg1) < nNodes {
				bNd := &f.Nodes[nd.Arg0]
				cNd := &f.Nodes[nd.Arg1]
				if !bNd.Dead && bNd.PhysReg != RegNone && cNd.Op.IsConst() {
					d32 := int32(cNd.Imm64)
					if nd.Op == OpI32Sub {
						d32 = -d32
					}
					immOK := (nd.Op == OpI32Add || nd.Op == OpI32Sub) && d32 >= -0xFFFFFF && d32 <= 0xFFFFFF
					if !immOK && (nd.Op == OpI64Add || nd.Op == OpI64Sub) {
						d64 := int64(cNd.Imm64)
						if nd.Op == OpI64Sub {
							d64 = -d64
						}
						immOK = d64 >= -0xFFFFFF && d64 <= 0xFFFFFF
					}
					if immOK {
						if !phiCoalesced[nd.Arg0] && !holeShared[nd.Arg0] &&
							(bNd.Op == OpParam || (bNd.Op != OpPhi && f.Blocks[bNd.Block].LoopDepth == 0)) &&
							finalEnd[nd.Arg0] >= finalEnd[v] {
							callSafe := true
							if len(f.CallSites) > 0 && !(calleeSavedABI && calleeSavedGP.Has(bNd.PhysReg)) {
								for ci, cs := range f.CallSites {
									if cs.ClobGP.Has(bNd.PhysReg) && csHasVal(ci, v) {
										if !csHasVal(ci, nd.Arg0) {
											callSafe = false
											break
										}
									}
								}
							}
							canRemat = callSafe
						} else if !otherBlkUse[v] && maxUsePos[v] > nd.Pos {
							sameSafe := true
							blk := &f.Blocks[nd.Block]
							for _, unid := range blk.Nodes {
								un := &f.Nodes[unid]
								if un.Dead || un.Pos <= nd.Pos {
									continue
								}
								if un.Pos > maxUsePos[v] {
									break
								}
								if !un.Remat && !un.Typ.IsFPBank() && un.PhysReg == bNd.PhysReg {
									sameSafe = false
									break
								}
								switch un.Op {
								case OpCall, OpCallIndirect, OpSpillGap, OpReloadGap,
									OpMemCopy, OpMemFill, OpMemGrow:
									sameSafe = false
								}
								if !sameSafe {
									break
								}
							}
							canRemat = sameSafe
						}
					}
				}
			} else if hasConstLoadCand && !noRemat[v] && !noLoadRemat[v] && nd.Op == OpLoad &&
				(nd.Sub == MemI32 || nd.Sub == MemI64) &&
				nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && f.Nodes[nd.Arg0].Op == OpConstI32 &&
				finalEnd[v] > nd.Pos && finalEnd[v] <= maxUsePos[v] {
				ea := uint64(uint32(f.Nodes[nd.Arg0].Imm64)) + uint64(nd.Imm32)
				sz := uint64(4)
				if nd.Sub == MemI64 {
					sz = 8
				}
				fitsImm := ea <= 0xFFFFFFFF && tgt.OffEncodable(nd.Sub, uint32(ea))
				if fitsImm && ea+sz <= f.MemMinBytes && !hasAliasingMemWrite(ea, sz, nd.Pos, finalEnd[v]) {
					canRemat = true
				}
			}
			if canRemat {
				nd.Remat = true
				nd.HomeSlot = NoSlot
				// Extend bNd's interval to cover the remat's full lifetime so
				// post-RA passes know bNd.PhysReg remains live through every remat site.
				if nd.Op != OpLoad && nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
					needEnd := finalEnd[v]
					if maxUsePos[v] > needEnd {
						needEnd = maxUsePos[v]
					}
					if needEnd > finalEnd[nd.Arg0] {
						finalEnd[nd.Arg0] = needEnd
						if bi1 := ivIdx[nd.Arg0]; bi1 != 0 && f.Intervals[bi1-1].End < needEnd {
							f.Intervals[bi1-1].End = needEnd
						}
					}
				}
				continue
			}
			gpSpills[w] = gpSpills[i]
			gpSpills[w].HomeID = uint16(w)
			gpSpillVals[w] = v
			w++
		}
		gpSpills = gpSpills[:w]
		gpSpillVals = gpSpillVals[:w]
	}

	// Pack spill slots via O(H log H) Switchyard PackHomeHulls, coalescing
	// non-overlapping spilled Phi/input HomeHulls first to eliminate [SP]->[SP] copies!
	packCoalesced := func(spills []HomeHull, spillVals []uint16, baseSlot int) int {
		nS := len(spills)
		if nS == 0 {
			return 0
		}
		if nS < 4 || len(f.Phis) == 0 {
			slots, totalBytes := PackHomeHullsSlab(f.TmpSlab, spills)
			for i, s := range slots {
				f.Nodes[spillVals[i]].HomeSlot = int16(baseSlot + int(s.Offset/8))
			}
			return int(totalBytes / 8)
		}
		curNodes := len(f.Nodes)
		if cap(f.RASpillIdx) < curNodes {
			f.RASpillIdx = SlabMakeNoZero[int32](f.TmpSlab, curNodes)
		} else {
			f.RASpillIdx = f.RASpillIdx[:curNodes]
		}
		spillIdx := f.RASpillIdx
		for i := range spillIdx {
			spillIdx[i] = -1
		}
		pMark := f.TmpSlab.Mark()
		defer f.TmpSlab.Rewind(pMark)
		parent := SlabMakeNoZero[int32](f.TmpSlab, nS)
		hStart := SlabMakeNoZero[uint32](f.TmpSlab, nS)
		hEnd := SlabMakeNoZero[uint32](f.TmpSlab, nS)
		for i := 0; i < nS; i++ {
			spillIdx[spillVals[i]] = int32(i)
			parent[i] = int32(i)
			hStart[i] = spills[i].StartInst
			hEnd[i] = spills[i].EndInst
		}
		find := func(x int32) int32 {
			for parent[x] != x {
				parent[x] = parent[parent[x]]
				x = parent[x]
			}
			return x
		}
		mergedAny := false
		for pi := range f.Phis {
			p := &f.Phis[pi]
			if f.Nodes[p.ValID].Dead || f.Nodes[p.ValID].Op != OpPhi {
				continue
			}
			psi := spillIdx[p.ValID]
			if psi < 0 {
				continue
			}
			for k := uint16(0); k < p.InCount; k++ {
				v := f.PhiInputs[p.InStart+uint32(k)].Val
				if v == NoVal || int(v) >= curNodes {
					continue
				}
				vsi := spillIdx[v]
				if vsi < 0 {
					continue
				}
				rp, rv := find(psi), find(vsi)
				if rp == rv {
					continue
				}
				// Merge iff their merged live hulls are strictly disjoint.
				if hEnd[rp] <= hStart[rv] || hEnd[rv] <= hStart[rp] {
					parent[rv] = rp
					if hStart[rv] < hStart[rp] {
						hStart[rp] = hStart[rv]
					}
					if hEnd[rv] > hEnd[rp] {
						hEnd[rp] = hEnd[rv]
					}
					mergedAny = true
				}
			}
		}
		if !mergedAny {
			slots, totalBytes := PackHomeHullsSlab(f.TmpSlab, spills)
			for i, s := range slots {
				f.Nodes[spillVals[i]].HomeSlot = int16(baseSlot + int(s.Offset/8))
			}
			return int(totalBytes / 8)
		}
		rootMap := SlabMakeNoZero[int32](f.TmpSlab, nS)
		mergedHulls := SlabCap[HomeHull](f.TmpSlab, nS)
		for i := 0; i < nS; i++ {
			if parent[i] == int32(i) {
				rootMap[i] = int32(len(mergedHulls))
				mergedHulls = append(mergedHulls, HomeHull{
					HomeID:    uint16(len(mergedHulls)),
					StartInst: hStart[i],
					EndInst:   hEnd[i],
					Width:     8,
				})
			}
		}
		slots, totalBytes := PackHomeHullsSlab(f.TmpSlab, mergedHulls)
		for i := 0; i < nS; i++ {
			r := find(int32(i))
			s := slots[rootMap[r]]
			f.Nodes[spillVals[i]].HomeSlot = int16(baseSlot + int(s.Offset/8))
		}
		return int(totalBytes / 8)
	}
	mBlkSuccsSafe := func(mBlkID, hBlkID uint16) bool {
		mBlk := &f.Blocks[mBlkID]
		mRPO := rpoIdx[mBlkID]
		checkSucc := func(s uint16) bool {
			return s == NoBlock || s == hBlkID || (int(s) < len(rpoIdx) && rpoIdx[s] > mRPO)
		}
		switch mBlk.Term {
		case TermJump:
			return checkSucc(mBlk.Succ0)
		case TermBranch:
			return checkSucc(mBlk.Succ0) && checkSucc(mBlk.Succ1)
		case TermBrTable:
			if !checkSucc(mBlk.Succ0) {
				return false
			}
			for k := uint32(0); k < mBlk.TableCount; k++ {
				if !checkSucc(f.TableTargets[mBlk.TableStart+k]) {
					return false
				}
			}
			return true
		default:
			return true
		}
	}
	type bypassCoalescePair struct{ mPhi, hPhi uint16 }
	runBypassCoalesce := func(spills []HomeHull, spillVals []uint16) ([]HomeHull, []uint16, []bypassCoalescePair) {
		var pairs []bypassCoalescePair
		if !f.HasAnyLoop || len(spills) == 0 || len(f.Phis) == 0 {
			return spills, spillVals, nil
		}
		spillIdx := SlabMakeNoZero[int32](f.TmpSlab, nNodes)
		for i := range spillIdx {
			spillIdx[i] = -1
		}
		for i, v := range spillVals {
			spillIdx[v] = int32(i)
		}
		var candH []uint16
		var candM []uint16
		var candEnd []int32
		seenM := make(map[uint16]bool, 8)
		seenH := make(map[uint16]bool, 8)
		for _, hPhi := range spillVals {
			hNd := &f.Nodes[hPhi]
			if hNd.Dead || hNd.Op != OpPhi || !f.Blocks[hNd.Block].IsLoopHdr || seenH[hPhi] {
				continue
			}
			hdrRPO := rpoIdx[hNd.Block]
			if hdrRPO < 0 {
				continue
			}
			hPd := &f.Phis[hNd.Arg0]
			for k := uint16(0); k < hPd.InCount; k++ {
				inp := f.PhiInputs[hPd.InStart+uint32(k)]
				if inp.Val == NoVal || int(inp.Val) >= nNodes || rpoIdx[inp.Pred] < hdrRPO {
					continue
				}
				mPhi := inp.Val
				if seenM[mPhi] || mPhi == hPhi {
					continue
				}
				mNd := &f.Nodes[mPhi]
				if mNd.Dead || mNd.Op != OpPhi || mNd.Typ != hNd.Typ {
					continue
				}
				mAlreadySpilled := mNd.PhysReg == RegNone && spillIdx[mPhi] >= 0
				if mNd.PhysReg == RegNone && !mAlreadySpilled {
					continue
				}
				mBlkID := mNd.Block
				mBlk := &f.Blocks[mBlkID]
				if mBlk.IsLoopHdr || mBlk.LoopDepth != f.Blocks[hNd.Block].LoopDepth || rpoIdx[mBlkID] <= hdrRPO {
					continue
				}
				if !mBlkSuccsSafe(mBlkID, hNd.Block) {
					continue
				}
				mPd := &f.Phis[mNd.Arg0]
				hasBypass := false
				for mk := uint16(0); mk < mPd.InCount; mk++ {
					if f.PhiInputs[mPd.InStart+uint32(mk)].Val == hPhi {
						hasBypass = true
						break
					}
				}
				if !hasBypass {
					continue
				}
				if !mAlreadySpilled {
					usedInM := mBlk.TermCond == mPhi
					if !usedInM {
						for _, nid := range mBlk.Nodes {
							un := &f.Nodes[nid]
							if un.Dead {
								continue
							}
							if un.Op == OpCall || un.Op == OpCallIndirect || un.Op == OpTailCall || un.Op == OpThrow || un.Op == OpReturn {
								for ak := uint16(0); ak < un.Arg1; ak++ {
									if f.ExtraArgs[un.Arg0+ak] == mPhi {
										usedInM = true
										break
									}
								}
								if un.Op == OpCallIndirect && un.Arg2 == mPhi {
									usedInM = true
								}
							} else if un.Arg0 == mPhi || un.Arg1 == mPhi || un.Arg2 == mPhi {
								usedInM = true
							}
							if usedInM {
								break
							}
						}
					}
					if usedInM {
						continue
					}
				}
				seenM[mPhi] = true
				seenH[hPhi] = true
				candH = append(candH, hPhi)
				candM = append(candM, mPhi)
				candEnd = append(candEnd, 0)
				break
			}
		}
		if len(candH) == 0 {
			return spills, spillVals, nil
		}
		for idx := range f.Intervals {
			iv := &f.Intervals[idx]
			for ci, mPhi := range candM {
				if iv.Val == mPhi && iv.End > candEnd[ci] {
					candEnd[ci] = iv.End
				}
			}
		}
		badCand := make([]bool, len(candH))
		candMap := make(map[uint16][]int, len(candH))
		for ci, hPhi := range candH {
			candMap[hPhi] = append(candMap[hPhi], ci)
		}
		checkHUse := func(v uint16, useBlk uint16, phiTarget uint16) {
			cis, ok := candMap[v]
			if !ok {
				return
			}
			ur := rpoIdx[useBlk]
			for _, ci := range cis {
				if badCand[ci] {
					continue
				}
				if phiTarget == candM[ci] {
					continue
				}
				if ur >= rpoIdx[f.Nodes[candM[ci]].Block] {
					badCand[ci] = true
				}
			}
		}
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if b.TermCond != NoVal {
				checkHUse(b.TermCond, bid, NoVal)
			}
			for _, pnid := range b.Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				pd := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					if v := f.PhiInputs[pd.InStart+uint32(k)].Val; v != NoVal {
						checkHUse(v, bid, pnid)
					}
				}
			}
			for _, nid := range b.Nodes {
				un := &f.Nodes[nid]
				if un.Dead {
					continue
				}
				if un.Op == OpCall || un.Op == OpCallIndirect || un.Op == OpTailCall || un.Op == OpThrow || un.Op == OpReturn {
					for ak := uint16(0); ak < un.Arg1; ak++ {
						if v := f.ExtraArgs[un.Arg0+ak]; v != NoVal {
							checkHUse(v, bid, NoVal)
						}
					}
					if un.Op == OpCallIndirect && un.Arg2 != NoVal {
						checkHUse(un.Arg2, bid, NoVal)
					}
				} else {
					if un.Arg0 != NoVal {
						checkHUse(un.Arg0, bid, NoVal)
					}
					if un.Arg1 != NoVal {
						checkHUse(un.Arg1, bid, NoVal)
					}
					if un.Arg2 != NoVal {
						checkHUse(un.Arg2, bid, NoVal)
					}
				}
			}
		}
		var dropped []bool
		for ci := range candH {
			if badCand[ci] {
				continue
			}
			hPhi, mPhi := candH[ci], candM[ci]
			hIdx := spillIdx[hPhi]
			if uint32(candEnd[ci]+1) > spills[hIdx].EndInst {
				spills[hIdx].EndInst = uint32(candEnd[ci] + 1)
			}
			if mIdx := spillIdx[mPhi]; mIdx >= 0 {
				if spills[mIdx].EndInst > spills[hIdx].EndInst {
					spills[hIdx].EndInst = spills[mIdx].EndInst
				}
				if dropped == nil {
					dropped = make([]bool, len(spills))
				}
				dropped[mIdx] = true
			}
			f.Nodes[mPhi].PhysReg = RegNone
			pairs = append(pairs, bypassCoalescePair{mPhi: mPhi, hPhi: hPhi})
		}
		if dropped != nil {
			w := 0
			for i := range spills {
				if dropped[i] {
					continue
				}
				spills[w] = spills[i]
				spills[w].HomeID = uint16(w)
				spillVals[w] = spillVals[i]
				w++
			}
			spills = spills[:w]
			spillVals = spillVals[:w]
		}
		return spills, spillVals, pairs
	}
	promoteBypassToHeaderReg := func(spills []HomeHull, spillVals []uint16, isFloat bool) ([]HomeHull, []uint16) {
		if !f.HasAnyLoop || len(spills) == 0 || len(f.Phis) == 0 {
			return spills, spillVals
		}
		spillIdx := SlabMakeNoZero[int32](f.TmpSlab, nNodes)
		for i := range spillIdx {
			spillIdx[i] = -1
		}
		for i, v := range spillVals {
			spillIdx[v] = int32(i)
		}
		var candH, candM []uint16
		seenM := make(map[uint16]bool, 8)
		seenH := make(map[uint16]bool, 8)
		for _, bid := range f.RPO {
			hb := &f.Blocks[bid]
			if !hb.IsLoopHdr {
				continue
			}
			hdrRPO := rpoIdx[bid]
			for _, hPhi := range hb.Phis {
				hNd := &f.Nodes[hPhi]
				if hNd.Dead || hNd.Remat || hNd.PhysReg == RegNone || (hNd.Typ).IsFPBank() != isFloat || holeShared[hPhi] || seenH[hPhi] {
					continue
				}
				hPd := &f.Phis[hNd.Arg0]
				for k := uint16(0); k < hPd.InCount; k++ {
					inp := f.PhiInputs[hPd.InStart+uint32(k)]
					if inp.Val == NoVal || int(inp.Val) >= nNodes || rpoIdx[inp.Pred] < hdrRPO {
						continue
					}
					mPhi := inp.Val
					if seenM[mPhi] || mPhi == hPhi || spillIdx[mPhi] < 0 {
						continue
					}
					mNd := &f.Nodes[mPhi]
					if mNd.Dead || mNd.Op != OpPhi || mNd.PhysReg != RegNone || mNd.Typ != hNd.Typ {
						continue
					}
					mBlkID := mNd.Block
					mBlk := &f.Blocks[mBlkID]
					if mBlk.IsLoopHdr || mBlk.LoopDepth != hb.LoopDepth || rpoIdx[mBlkID] <= hdrRPO || !mBlkSuccsSafe(mBlkID, bid) {
						continue
					}
					mPd := &f.Phis[mNd.Arg0]
					hasBypass := false
					for mk := uint16(0); mk < mPd.InCount; mk++ {
						if f.PhiInputs[mPd.InStart+uint32(mk)].Val == hPhi {
							hasBypass = true
							break
						}
					}
					if !hasBypass {
						continue
					}
					csPool := calleeSavedGP
					if isFloat {
						csPool = calleeSavedFP
					}
					mStart := mBlk.StartPos
					mEnd := mBlk.EndPos
					if ivEnd[mPhi] > mEnd {
						mEnd = ivEnd[mPhi]
					}
					if !csPool.Has(hNd.PhysReg) {
						hasCall := false
						for _, cs := range f.CallSites {
							if cs.Pos >= mStart && cs.Pos <= mEnd {
								hasCall = true
								break
							}
						}
						if hasCall {
							continue
						}
					}
					seenM[mPhi] = true
					seenH[hPhi] = true
					candH = append(candH, hPhi)
					candM = append(candM, mPhi)
					break
				}
			}
		}
		if len(candH) == 0 {
			return spills, spillVals
		}
		badCand := make([]bool, len(candH))
		candHMap := make(map[uint16]int, len(candH))
		candMMap := make(map[uint16]int, len(candM))
		candMStart := make([]int32, len(candH))
		candMEnd := make([]int32, len(candH))
		for ci := range candH {
			candHMap[candH[ci]] = ci
			candMMap[candM[ci]] = ci
			mb := &f.Blocks[f.Nodes[candM[ci]].Block]
			candMStart[ci] = mb.StartPos
			candMEnd[ci] = mb.EndPos
			if ivEnd[candM[ci]] > candMEnd[ci] {
				candMEnd[ci] = ivEnd[candM[ci]]
			}
		}
		checkUse := func(v uint16, useBlk uint16, phiTarget uint16, phiPred uint16) {
			if v != NoVal && int(v) < nNodes && f.Nodes[v].Remat && !f.Nodes[v].Op.IsConst() && f.Nodes[v].Arg0 != NoVal {
				base := f.Nodes[v].Arg0
				if ci, ok := candHMap[base]; ok && !badCand[ci] {
					if rpoIdx[useBlk] >= rpoIdx[f.Nodes[candM[ci]].Block] {
						badCand[ci] = true
					}
				}
			}
			if ci, ok := candHMap[v]; ok && !badCand[ci] {
				if phiTarget != candM[ci] && rpoIdx[useBlk] >= rpoIdx[f.Nodes[candM[ci]].Block] {
					badCand[ci] = true
				}
			}
			if ci, ok := candMMap[v]; ok && !badCand[ci] {
				mBlkID := f.Nodes[candM[ci]].Block
				if !(phiTarget == candH[ci] && phiPred == mBlkID) && rpoIdx[useBlk] < rpoIdx[mBlkID] {
					badCand[ci] = true
				}
			}
		}
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if b.TermCond != NoVal {
				checkUse(b.TermCond, bid, NoVal, NoBlock)
			}
			for _, pnid := range b.Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				pd := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					in := f.PhiInputs[pd.InStart+uint32(k)]
					if in.Val != NoVal {
						checkUse(in.Val, bid, pnid, in.Pred)
					}
				}
			}
			for _, nid := range b.Nodes {
				un := &f.Nodes[nid]
				if un.Dead {
					continue
				}
				if un.Op == OpCall || un.Op == OpCallIndirect || un.Op == OpTailCall || un.Op == OpThrow || un.Op == OpReturn {
					for ak := uint16(0); ak < un.Arg1; ak++ {
						if v := f.ExtraArgs[un.Arg0+ak]; v != NoVal {
							checkUse(v, bid, NoVal, NoBlock)
						}
					}
					if un.Op == OpCallIndirect && un.Arg2 != NoVal {
						checkUse(un.Arg2, bid, NoVal, NoBlock)
					}
				} else {
					if un.Arg0 != NoVal {
						checkUse(un.Arg0, bid, NoVal, NoBlock)
					}
					if un.Arg1 != NoVal {
						checkUse(un.Arg1, bid, NoVal, NoBlock)
					}
					if un.Arg2 != NoVal {
						checkUse(un.Arg2, bid, NoVal, NoBlock)
					}
				}
			}
		}
		for idx := range f.Intervals {
			iv := &f.Intervals[idx]
			if iv.IsFloat != isFloat {
				continue
			}
			r := f.Nodes[iv.Val].PhysReg
			if r == RegNone {
				continue
			}
			for ci := range candH {
				if badCand[ci] {
					continue
				}
				hPhi, mPhi := candH[ci], candM[ci]
				if iv.Val == hPhi || iv.Val == mPhi || r != f.Nodes[hPhi].PhysReg {
					continue
				}
				if iv.End >= candMStart[ci] && iv.Start <= candMEnd[ci] {
					badCand[ci] = true
				}
			}
		}
		var dropped []bool
		type regSpan struct{ s, e int32 }
		usedRegSpans := make(map[Reg][]regSpan, len(candH))
		for ci := range candH {
			if badCand[ci] {
				continue
			}
			hPhi, mPhi := candH[ci], candM[ci]
			r := f.Nodes[hPhi].PhysReg
			ms, me := candMStart[ci], candMEnd[ci]
			conflict := false
			for _, sp := range usedRegSpans[r] {
				if sp.e >= ms && sp.s <= me {
					conflict = true
					break
				}
			}
			if conflict {
				continue
			}
			usedRegSpans[r] = append(usedRegSpans[r], regSpan{ms, me})
			f.Nodes[mPhi].PhysReg = r
			f.Nodes[mPhi].HomeSlot = NoSlot
			if dropped == nil {
				dropped = make([]bool, len(spills))
			}
			dropped[spillIdx[mPhi]] = true
		}
		if dropped != nil {
			w := 0
			for i := range spills {
				if dropped[i] {
					continue
				}
				spills[w] = spills[i]
				spills[w].HomeID = uint16(w)
				spillVals[w] = spillVals[i]
				w++
			}
			spills = spills[:w]
			spillVals = spillVals[:w]
		}
		return spills, spillVals
	}
	gpSpills, gpSpillVals = promoteBypassToHeaderReg(gpSpills, gpSpillVals, false)
	fpSpills, fpSpillVals = promoteBypassToHeaderReg(fpSpills, fpSpillVals, true)
	// Demote register-resident loop-header Phis that are completely unused in
	// their header block when their backedge merge Phi mPhi is spilled with a
	// direct hdr->mBlk bypass edge: sharing mPhi's spill slot eliminates both
	// the hot-path bypass store (hdr->mBlk) and backedge reload (mBlk->hdr).
	demoteColdBypassHeaderPhi := func(spills []HomeHull, spillVals []uint16) ([]HomeHull, []uint16, []bypassCoalescePair) {
		var demoted []bypassCoalescePair
		if f.HasGCAlloc || !f.HasAnyLoop || len(spills) == 0 || len(f.Phis) == 0 {
			return spills, spillVals, nil
		}
		var rematBase RegMask
		for i := range f.Nodes {
			nd := &f.Nodes[i]
			if !nd.Dead && nd.Remat && !nd.Op.IsConst() && nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
				if br := f.Nodes[nd.Arg0].PhysReg; br != RegNone {
					rematBase = rematBase.Add(br)
				}
			}
		}
		for si, mPhi := range spillVals {
			mNd := &f.Nodes[mPhi]
			if mNd.Dead || mNd.Op != OpPhi || mNd.PhysReg != RegNone {
				continue
			}
			mBlkID := mNd.Block
			mBlk := &f.Blocks[mBlkID]
			if mBlk.IsLoopHdr || rpoIdx[mBlkID] < 0 {
				continue
			}
			mPd := &f.Phis[mNd.Arg0]
			for mk := uint16(0); mk < mPd.InCount; mk++ {
				inp := f.PhiInputs[mPd.InStart+uint32(mk)]
				hPhi := inp.Val
				if hPhi == NoVal || hPhi == mPhi || int(hPhi) >= nNodes {
					continue
				}
				hNd := &f.Nodes[hPhi]
				if hNd.Dead || hNd.Op != OpPhi || hNd.PhysReg == RegNone || hNd.Typ != mNd.Typ {
					continue
				}
				hdrID := hNd.Block
				if !f.Blocks[hdrID].IsLoopHdr || f.Blocks[hdrID].LoopDepth != mBlk.LoopDepth || rpoIdx[hdrID] < 0 || rpoIdx[mBlkID] <= rpoIdx[hdrID] {
					continue
				}
				bypassPredOK := inp.Pred == hdrID || (inp.Pred != NoBlock && len(f.Blocks[inp.Pred].Preds) == 1 && f.Blocks[inp.Pred].Preds[0] == hdrID)
				if !bypassPredOK {
					continue
				}
				if phiCoalesced[hPhi] || holeShared[hPhi] || (!(hNd.Typ).IsFPBank() && rematBase.Has(hNd.PhysReg)) {
					continue
				}
				// Verify mPhi feeds hPhi on a backedge into hdrID (either directly from mBlkID
				// or via a latch block dominated by mBlkID).
				hPd := &f.Phis[hNd.Arg0]
				feedsBack := false
				for hk := uint16(0); hk < hPd.InCount; hk++ {
					hinp := f.PhiInputs[hPd.InStart+uint32(hk)]
					if hinp.Pred != NoBlock && rpoIdx[hinp.Pred] >= rpoIdx[hdrID] && hinp.Val == mPhi {
						feedsBack = true
						break
					}
				}
				if !feedsBack {
					continue
				}
				// Verify hPhi is unused in hdr (its fast bypass path) and never used at/after mBlkID (except as mPhi's input).
				hdr := &f.Blocks[hdrID]
				usedInHdrOrAfter := hdr.TermCond == hPhi || mBlk.TermCond == hPhi
				if !usedInHdrOrAfter {
					for _, nid := range hdr.Nodes {
						un := &f.Nodes[nid]
						if !un.Dead {
							f.forEachNodeUse(un, func(v uint16) {
								if v == hPhi {
									usedInHdrOrAfter = true
								}
							})
						}
						if usedInHdrOrAfter {
							break
						}
					}
				}
				if !usedInHdrOrAfter {
					mC := NoVal
					if denseLiveness && int(mPhi) < len(valToCross) {
						mC = valToCross[mPhi]
					}
					mRPO := rpoIdx[mBlkID]
					for _, bid := range f.RPO {
						if bid != mBlkID {
							if mC != NoVal {
								if liveIn[int(bid)*crossWords+int(mC>>6)]&(uint64(1)<<(mC&63)) == 0 {
									continue
								}
							} else if rpoIdx[bid] < mRPO {
								continue
							}
						}
						b := &f.Blocks[bid]
						if b.TermCond == hPhi {
							usedInHdrOrAfter = true
							break
						}
						for _, pnid := range b.Phis {
							if pnid == mPhi || f.Nodes[pnid].Dead {
								continue
							}
							pd := &f.Phis[f.Nodes[pnid].Arg0]
							for k := uint16(0); k < pd.InCount; k++ {
								if f.PhiInputs[pd.InStart+uint32(k)].Val == hPhi {
									usedInHdrOrAfter = true
									break
								}
							}
							if usedInHdrOrAfter {
								break
							}
						}
						if usedInHdrOrAfter {
							break
						}
						for _, nid := range b.Nodes {
							un := &f.Nodes[nid]
							if !un.Dead {
								f.forEachNodeUse(un, func(v uint16) {
									if v == hPhi {
										usedInHdrOrAfter = true
									}
								})
							}
							if usedInHdrOrAfter {
								break
							}
						}
						if usedInHdrOrAfter {
							break
						}
					}
				}
				if usedInHdrOrAfter {
					continue
				}
				// Demote hPhi to share mPhi's spill slot!
				hNd.PhysReg = RegNone
				if uint32(ivStart[hPhi]) < spills[si].StartInst {
					spills[si].StartInst = uint32(ivStart[hPhi])
				}
				if uint32(ivEnd[hPhi]+1) > spills[si].EndInst {
					spills[si].EndInst = uint32(ivEnd[hPhi] + 1)
				}
				demoted = append(demoted, bypassCoalescePair{mPhi: hPhi, hPhi: mPhi})
				break
			}
		}
		return spills, spillVals, demoted
	}
	var demotedGP, demotedFP []bypassCoalescePair
	gpSpills, gpSpillVals, demotedGP = demoteColdBypassHeaderPhi(gpSpills, gpSpillVals)
	fpSpills, fpSpillVals, demotedFP = demoteColdBypassHeaderPhi(fpSpills, fpSpillVals)
	var bypassPairsGP, bypassPairsFP []bypassCoalescePair
	gpSpills, gpSpillVals, bypassPairsGP = runBypassCoalesce(gpSpills, gpSpillVals)
	fpSpills, fpSpillVals, bypassPairsFP = runBypassCoalesce(fpSpills, fpSpillVals)
	f.NumSpillGP = packCoalesced(gpSpills, gpSpillVals, 0)
	for _, bp := range demotedGP {
		f.Nodes[bp.mPhi].HomeSlot = f.Nodes[bp.hPhi].HomeSlot
	}
	for _, bp := range bypassPairsGP {
		f.Nodes[bp.mPhi].HomeSlot = f.Nodes[bp.hPhi].HomeSlot
	}
	f.NumSpillFP = packCoalesced(fpSpills, fpSpillVals, f.NumSpillGP)
	for _, bp := range demotedFP {
		f.Nodes[bp.mPhi].HomeSlot = f.Nodes[bp.hPhi].HomeSlot
	}
	for _, bp := range bypassPairsFP {
		f.Nodes[bp.mPhi].HomeSlot = f.Nodes[bp.hPhi].HomeSlot
	}

	// Protect base registers of any live rematerialized GEP (nd.Remat && !isConst)
	// from being reused or overwritten by post-regalloc hole/lending/coalescing passes.
	var rematBaseGP RegMask
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if !nd.Dead && nd.Remat && !nd.Op.IsConst() && nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
			if br := f.Nodes[nd.Arg0].PhysReg; br != RegNone {
				rematBaseGP = rematBaseGP.Add(br)
			}
		}
	}
	postGPCaller := gpCallerRegs
	postCSGP := csGP
	if rematBaseGP != 0 {
		postGPCaller = make([]Reg, 0, len(gpCallerRegs))
		for _, r := range gpCallerRegs {
			if !rematBaseGP.Has(r) {
				postGPCaller = append(postGPCaller, r)
			}
		}
		postCSGP = make([]Reg, 0, len(csGP))
		for _, r := range csGP {
			if !rematBaseGP.Has(r) {
				postCSGP = append(postCSGP, r)
			}
		}
	}

	if denseLiveness && !fastTier {
		// Post-regalloc backedge/merge Phi-def coalescing: when a block b computes a
		// value v feeding a Phi p in successor succ (e.g. `i_next = i + 1; b hdr`),
		// linear scan assigns v != p.PhysReg because p is live across the loop. If
		// p.PhysReg is dead after v in b and not needed by any other Phi/successor,
		// retarget v.PhysReg = p.PhysReg directly to eliminate the edge MOV.
		if len(f.Phis) > 0 {
			(&zColdFunc{f}).coalesceEdgePhiDefs(liveIn, liveOut, valToCross, crossToVal, crossWords, rpoIdx, rematBaseGP, nil, nil)
		}

		// Post-regalloc block-local lifetime-hole register reuse: linear scan models
		// flat [ivStart, ivEnd] spans without holes, so long-lived outer values can
		// starve unrelated blocks/loops where they are not even live. Reclaim free
		// hole registers inside every block with zero spills and zero reloads.
		holeCap := 64
		lendCap := 48
		if tgt.Arch == ArchAMD64 || tgt.Arch == ArchARM64 {
			holeCap = 512
			lendCap = 512
		}
		if !t2LeanTinyGo && (f.NumSpillGP > 0 || f.NumSpillFP > 0) && len(f.RPO) <= holeCap {
			(&zColdFunc{f}).fillBlockHoleRegisters(liveIn, liveOut, valToCross, crossToVal, crossWords, postGPCaller, postCSGP, fpCallerRegs, csFP, calleeSavedGP, calleeSavedFP)
		}

		// Post-regalloc loop-invariant spill promotion: if a globally spilled value
		// (e.g. evicted by a call or high-pressure block elsewhere) is used inside a
		// loop that has unused registers across the entire loop, hoist a single reload
		// onto the loop entry edge(s) via a self-looping header Phi.
		var lentBlkGP []RegMask
		if !t2LeanTinyGo && f.HasAnyLoop && (f.NumSpillGP > 0 || f.NumSpillFP > 0) {
			lentBlkGP = SlabMake[RegMask](f.TmpSlab, nBlocks)
			lentBlkFP := SlabMake[RegMask](f.TmpSlab, nBlocks)
			(&zColdFunc{f}).promoteSpilledLoopValues(liveIn, liveOut, crossToVal, crossWords, rpoIdx, effDepth, postGPCaller, postCSGP, fpCallerRegs, csFP, calleeSavedGP, calleeSavedFP, lentBlkGP, lentBlkFP)
			if (&zColdFunc{f}).lendLoopRegisters(liveIn, liveOut, valToCross, crossToVal, crossWords, rpoIdx, postGPCaller, postCSGP, fpCallerRegs, csFP, calleeSavedGP, calleeSavedFP, lentBlkGP, lentBlkFP, false) {
				if len(f.Phis) > 0 && len(f.RPO) <= lendCap {
					(&zColdFunc{f}).coalesceEdgePhiDefs(liveIn, liveOut, valToCross, crossToVal, crossWords, rpoIdx, rematBaseGP, lentBlkGP, lentBlkFP)
				}
			}
			if len(f.RPO) <= lendCap {
				(&zColdFunc{f}).lendLoopRegisters(liveIn, liveOut, valToCross, crossToVal, crossWords, rpoIdx, postGPCaller, postCSGP, fpCallerRegs, csFP, calleeSavedGP, calleeSavedFP, lentBlkGP, lentBlkFP, true)
			}
		}

		// Populate exact live-in physical register masks for loop exit blocks so the
		// emitter can hoist dead-on-exit backedge Phi moves before the loop branch
		// and emit a single conditional backedge branch (`cmp; b.cond hdr`).
		if f.HasAnyLoop && len(liveIn) > 0 && crossWords > 0 {
			for _, bid := range f.RPO {
				pb := &f.Blocks[bid]
				if pb.Term != TermBranch || pb.Succ0 == NoBlock || pb.Succ1 == NoBlock || pb.Succ0 == pb.Succ1 {
					continue
				}
				var exitBlk uint16 = NoBlock
				if f.Blocks[pb.Succ0].IsLoopHdr && !f.Blocks[pb.Succ1].IsLoopHdr {
					exitBlk = pb.Succ1
				} else if f.Blocks[pb.Succ1].IsLoopHdr && !f.Blocks[pb.Succ0].IsLoopHdr {
					exitBlk = pb.Succ0
				}
				if exitBlk == NoBlock || f.Blocks[exitBlk].HasExitLiveIn {
					continue
				}
				var gpM, fpM RegMask
				baseOff := int(exitBlk) * crossWords
				for w := 0; w < crossWords; w++ {
					bitsW := liveIn[baseOff+w]
					for bitsW != 0 {
						tz := bits.TrailingZeros64(bitsW)
						bitsW &= bitsW - 1
						ci := (w << 6) + tz
						if ci >= len(crossToVal) {
							continue
						}
						vid := crossToVal[ci]
						nd := &f.Nodes[vid]
						if nd.Dead || nd.PhysReg == RegNone {
							continue
						}
						if nd.Typ.IsFPBank() {
							fpM = fpM.Add(nd.PhysReg)
						} else {
							gpM = gpM.Add(nd.PhysReg)
						}
					}
				}
				// Also include any Phi inputs of exitBlk (from any predecessor).
				for _, pnid := range f.Blocks[exitBlk].Phis {
					pnd := &f.Nodes[pnid]
					if pnd.Dead {
						continue
					}
					p := &f.Phis[pnd.Arg0]
					for k := uint16(0); k < p.InCount; k++ {
						vid := f.PhiInputs[p.InStart+uint32(k)].Val
						if vid == NoVal || int(vid) >= len(f.Nodes) {
							continue
						}
						nd := &f.Nodes[vid]
						if nd.Dead || nd.PhysReg == RegNone {
							continue
						}
						if nd.Typ.IsFPBank() {
							fpM = fpM.Add(nd.PhysReg)
						} else {
							gpM = gpM.Add(nd.PhysReg)
						}
					}
				}
				f.Blocks[exitBlk].ExitLiveInGP = gpM
				f.Blocks[exitBlk].ExitLiveInFP = fpM
				f.Blocks[exitBlk].HasExitLiveIn = true
			}
		}
	}
	// Recompute exact callee-saved register usage after evictions and coalescing
	// so evicted/coalesced phantom registers are never saved/restored in prologues.
	{
		var realCSGP, realCSFP RegMask
		for i := range f.Nodes {
			nd := &f.Nodes[i]
			if nd.Dead || nd.PhysReg == RegNone || (i < len(f.Fused) && f.Fused[i]) {
				continue
			}
			if (nd.Typ).IsFPBank() {
				if calleeSavedFP.Has(nd.PhysReg) {
					realCSFP = realCSFP.Add(nd.PhysReg)
				}
			} else if calleeSavedGP.Has(nd.PhysReg) && !excludeGP.Has(nd.PhysReg) {
				realCSGP = realCSGP.Add(nd.PhysReg)
			}
		}
		f.UsedCSGP = realCSGP
		f.UsedCSFP = realCSFP
	}
	if f.HasAnyLoop && f.targetArch() != ArchARM64 {
		(&zColdFunc{f}).computeLoopLiveMasks()
	}
	f.RegAllocated = true
	return nil
}

func (f *Func) markPreRegAllocFusionsAMD64(n int, useCount []uint16, hasFusedInput func(*Node) bool) {
	isLeaShift := func(v uint16, is64 bool) bool {
		if v == NoVal || int(v) >= n || useCount[v] != 1 || f.Fused[v] {
			return false
		}
		sn := &f.Nodes[v]
		if sn.Dead || sn.Arg1 == NoVal || hasFusedInput(sn) {
			return false
		}
		wantShl := OpI32Shl
		mask := uint64(31)
		if is64 {
			wantShl = OpI64Shl
			mask = 63
		}
		if sn.Op != wantShl {
			return false
		}
		cn := &f.Nodes[sn.Arg1]
		if !cn.Op.IsConst() {
			return false
		}
		amt := cn.Imm64 & mask
		return amt >= 1 && amt <= 3
	}
	if cap(f.RADefEpoch) < n {
		f.RADefEpoch = SlabMake[uint16](f.Slab, n)
	} else {
		f.RADefEpoch = f.RADefEpoch[:n]
		clear(f.RADefEpoch)
	}
	defEpoch := f.RADefEpoch
	hasNonAndFusedInput := func(nd *Node) bool {
		if nd.Arg0 != NoVal && int(nd.Arg0) < n && f.Fused[nd.Arg0] {
			op0 := f.Nodes[nd.Arg0].Op
			if op0 != OpI32And && op0 != OpI64And {
				return true
			}
		}
		if nd.Arg1 != NoVal && int(nd.Arg1) < n && f.Fused[nd.Arg1] {
			op1 := f.Nodes[nd.Arg1].Op
			if op1 != OpI32And && op1 != OpI64And {
				return true
			}
		}
		return false
	}
	isTestAnd := func(v uint16, w bool, bid, epoch uint16) bool {
		if v == NoVal || int(v) >= n || useCount[v] != 1 || f.Fused[v] {
			return false
		}
		an := &f.Nodes[v]
		if an.Dead || an.Block != bid || defEpoch[v] != epoch || hasFusedInput(an) {
			return false
		}
		if w {
			if an.Op != OpI64And {
				return false
			}
		} else if an.Op != OpI32And {
			return false
		}
		return an.Arg0 != NoVal && an.Arg1 != NoVal
	}
	andHasConst := func(v uint16, w bool, want uint64) bool {
		an := &f.Nodes[v]
		wantOp := OpConstI32
		if w {
			wantOp = OpConstI64
		}
		if an.Arg1 != NoVal && f.Nodes[an.Arg1].Op == wantOp {
			c := f.Nodes[an.Arg1].Imm64
			if !w {
				c = uint64(uint32(c))
			}
			if c == want {
				return true
			}
		}
		if an.Arg0 != NoVal && f.Nodes[an.Arg0].Op == wantOp {
			c := f.Nodes[an.Arg0].Imm64
			if !w {
				c = uint64(uint32(c))
			}
			if c == want {
				return true
			}
		}
		return false
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		epoch := uint16(1)
		for ni, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op.IsConst() && nd.Remat) || nd.Op == OpParam || nd.Op == OpPhi || nd.Op == OpNop {
				continue
			}
			if nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc {
				epoch++
				defEpoch[nid] = epoch
				continue
			}
			defEpoch[nid] = epoch
			switch nd.Op {
			case OpGCV6ArrayLen, OpGCV6StructGet, OpGCV6StructSet:
				// Fuse single-use same-epoch OpGCV6Decode(ref) directly into x86-64
				// SIB addressing [gcCageBaseReg + ref*4 + disp], eliminating LEA and
				// freeing a GP register.
				if (nd.Op != OpGCV6StructSet || nd.Sub&MemRefBarrierFlag == 0) &&
					nd.Arg0 != NoVal && int(nd.Arg0) < n && useCount[nd.Arg0] == 1 && !f.Fused[nd.Arg0] {
					dn := &f.Nodes[nd.Arg0]
					if !dn.Dead && dn.Op == OpGCV6Decode && dn.Block == bid && defEpoch[nd.Arg0] == epoch &&
						dn.Arg0 != NoVal && !hasFusedInput(dn) {
						f.Fused[nd.Arg0] = true
					}
				}
			case OpI32Eqz, OpI64Eqz:
				w := nd.Op == OpI64Eqz
				if isTestAnd(nd.Arg0, w, bid, epoch) {
					f.Fused[nd.Arg0] = true
				}
			case OpI32Eq, OpI32Ne, OpI64Eq, OpI64Ne:
				w := nd.Op == OpI64Eq || nd.Op == OpI64Ne
				wantConstOp := OpConstI32
				if w {
					wantConstOp = OpConstI64
				}
				tryFuseAndCmp := func(cand, other uint16) bool {
					if !isTestAnd(cand, w, bid, epoch) || other == NoVal || int(other) >= n {
						return false
					}
					on := &f.Nodes[other]
					if on.Op != wantConstOp {
						return false
					}
					c := on.Imm64
					if !w {
						c = uint64(uint32(c))
					}
					if c == 0 || (c&(c-1) == 0 && andHasConst(cand, w, c)) {
						f.Fused[cand] = true
						return true
					}
					return false
				}
				if !tryFuseAndCmp(nd.Arg0, nd.Arg1) {
					tryFuseAndCmp(nd.Arg1, nd.Arg0)
				}
			case OpSelect:
				c := nd.Arg2
				if c != NoVal && int(c) < n && !f.Fused[c] && f.Nodes[c].Block == bid && defEpoch[c] == epoch {
					cn := &f.Nodes[c]
					canFuseC := (cn.Op.IsCompare() && (!cn.Op.IsFloatCompare() || cn.Op.IsOrderedFloatCompare()) && !hasNonAndFusedInput(cn)) ||
						(cn.Op == OpI32And && !hasFusedInput(cn) && cn.Arg0 != NoVal && cn.Arg1 != NoVal)
					if canFuseC {
						if useCount[c] == 1 {
							f.Fused[c] = true
						} else if useCount[c] > 1 && nd.Arg0 != c && nd.Arg1 != c {
							runUses := uint16(1)
							hitEnd := true
							for nj := ni + 1; nj < len(b.Nodes); nj++ {
								mnid := b.Nodes[nj]
								mnd := &f.Nodes[mnid]
								if mnd.Dead || (mnd.Op.IsConst() && mnd.Remat) || mnd.Op == OpParam || mnd.Op == OpPhi || mnd.Op == OpNop {
									continue
								}
								if mnd.Op == OpSelect && mnd.Arg2 == c && mnd.Arg0 != c && mnd.Arg1 != c {
									runUses++
									continue
								}
								hitEnd = false
								break
							}
							if hitEnd && b.Term == TermBranch && b.TermCond == c {
								runUses++
							}
							if runUses == useCount[c] {
								f.Fused[c] = true
							}
						}
					}
				}
			case OpI32Add:
				if !nd.NeedOF() {
					if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch && isLeaShift(nd.Arg1, false) {
						f.Fused[nd.Arg1] = true
					} else if nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch && isLeaShift(nd.Arg0, false) {
						f.Fused[nd.Arg0] = true
					}
				}
			case OpI64Add:
				if !nd.NeedOF() {
					if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Block == bid && defEpoch[nd.Arg1] == epoch && isLeaShift(nd.Arg1, true) {
						f.Fused[nd.Arg1] = true
					} else if nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Block == bid && defEpoch[nd.Arg0] == epoch && isLeaShift(nd.Arg0, true) {
						f.Fused[nd.Arg0] = true
					}
				}
			}
		}
		if b.Term == TermBranch && b.TermCond != NoVal && int(b.TermCond) < n && !f.Fused[b.TermCond] {
			c := b.TermCond
			cn := &f.Nodes[c]
			if useCount[c] == 1 && cn.Block == bid && defEpoch[c] == epoch {
				isShortCmp := func(v uint16) bool {
					if v == NoVal || int(v) >= n || useCount[v] != 1 || f.Fused[v] {
						return false
					}
					vn := &f.Nodes[v]
					return !vn.Dead && vn.Block == bid && defEpoch[v] == epoch &&
						vn.Op.IsCompare() && !vn.Op.IsFloatCompare() && !hasNonAndFusedInput(vn)
				}
				if (cn.Op == OpI32And || cn.Op == OpI32Or) && isShortCmp(cn.Arg0) && isShortCmp(cn.Arg1) {
					f.Fused[c] = true
					f.Fused[cn.Arg0] = true
					f.Fused[cn.Arg1] = true
				} else if (cn.Op.IsCompare() && (!cn.Op.IsFloatCompare() || cn.Op.IsOrderedFloatCompare()) && !hasNonAndFusedInput(cn)) ||
					(cn.Op == OpI32And && !hasFusedInput(cn) && cn.Arg0 != NoVal && cn.Arg1 != NoVal) {
					f.Fused[c] = true
				}
			}
		}
	}
}

func (zr *zRareFunc) markPreRegAllocFusionsRISCV64(n int, useCount []uint16, hasFusedInput func(*Node) bool) {
	f := zr.Func
	if cap(f.RADefEpoch) < n {
		f.RADefEpoch = SlabMake[uint16](f.Slab, n)
	} else {
		f.RADefEpoch = f.RADefEpoch[:n]
		clear(f.RADefEpoch)
	}
	defEpoch := f.RADefEpoch
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		epoch := uint16(1)
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op.IsConst() && nd.Remat) || nd.Op == OpParam || nd.Op == OpPhi || nd.Op == OpNop {
				continue
			}
			if nd.Op == OpCall || nd.Op == OpCallIndirect {
				epoch++
			}
			defEpoch[nid] = epoch
		}
		// RV64 supports direct fused compare-and-branch (BEQ/BNE/BLT/BGE/BLTU/BGEU)
		// for single-use integer compares in the same block.
		if b.Term == TermBranch && b.TermCond != NoVal && int(b.TermCond) < n && !f.Fused[b.TermCond] {
			c := b.TermCond
			cn := &f.Nodes[c]
			if useCount[c] == 1 && cn.Block == bid && defEpoch[c] == epoch &&
				cn.Op.IsCompare() && !cn.Op.IsFloatCompare() && !hasFusedInput(cn) {
				f.Fused[c] = true
			}
		}
	}
}

func (zc *zColdFunc) coalesceEdgePhiDefs(liveIn, liveOut []uint64, valToCross, crossToVal []uint16, words int, rpoIdx []int, rematBaseGP RegMask, lentBlkGP, lentBlkFP []RegMask) {
	f := zc.Func
	nNodes := len(f.Nodes)
	testLiveIn := func(bid, v uint16) bool {
		if bid == NoBlock || rpoIdx[bid] < 0 || v == NoVal || int(v) >= nNodes {
			return false
		}
		if int(v) >= len(valToCross) {
			return true
		}
		c := valToCross[v]
		if c == NoVal {
			return false
		}
		return liveIn[int(bid)*words+int(c)/64]&(1<<(c&63)) != 0
	}
	// Collect regs live-in to a block (excluding its own Phis, which are defined at startPos).
	liveInRegs := func(bid uint16) (gp, fp RegMask) {
		if bid == NoBlock || rpoIdx[bid] < 0 {
			return 0, 0
		}
		bo := int(bid) * words
		for w := 0; w < words; w++ {
			for m := liveIn[bo+w]; m != 0; m &= m - 1 {
				v := int(crossToVal[w*64+bits.TrailingZeros64(m)])
				if v >= nNodes {
					continue
				}
				nd := &f.Nodes[v]
				if nd.PhysReg != RegNone {
					if (nd.Typ).IsFPBank() {
						fp = fp.Add(nd.PhysReg)
					} else {
						gp = gp.Add(nd.PhysReg)
					}
				} else if nd.Remat && !nd.Op.IsConst() && nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
					if br := f.Nodes[nd.Arg0].PhysReg; br != RegNone {
						gp = gp.Add(br)
					}
				}
			}
		}
		return gp, fp
	}

	tmpMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(tmpMark)
	phiSrcEpoch := SlabMake[uint32](f.TmpSlab, nNodes)
	phiSrcVal := SlabMakeNoZero[uint16](f.TmpSlab, nNodes)
	var curPhiEpoch uint32

	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if len(b.Nodes) == 0 && len(b.Phis) == 0 {
			continue
		}
		var targetSucc, otherSucc uint16 = NoBlock, NoBlock
		switch b.Term {
		case TermJump:
			targetSucc = b.Succ0
		case TermBranch:
			// Prefer the loop-header backedge successor if present.
			if b.Succ0 != NoBlock && f.Blocks[b.Succ0].IsLoopHdr {
				targetSucc, otherSucc = b.Succ0, b.Succ1
			} else if b.Succ1 != NoBlock && f.Blocks[b.Succ1].IsLoopHdr {
				targetSucc, otherSucc = b.Succ1, b.Succ0
			} else if b.Succ0 != NoBlock && len(f.Blocks[b.Succ0].Phis) > 0 {
				targetSucc, otherSucc = b.Succ0, b.Succ1
			} else if b.Succ1 != NoBlock && len(f.Blocks[b.Succ1].Phis) > 0 {
				targetSucc, otherSucc = b.Succ1, b.Succ0
			}
		default:
			continue
		}
		if targetSucc == NoBlock || rpoIdx[targetSucc] < 0 || len(f.Blocks[targetSucc].Phis) == 0 {
			continue
		}
		sb := &f.Blocks[targetSucc]

		// Map srcVal -> target Phi node ID for edge bid -> targetSucc.
		// Track regs live-in to targetSucc, otherSucc, and regs read by other Phis.
		curPhiEpoch++
		phiSrcCount := 0
		for _, pnid := range sb.Phis {
			pnd := &f.Nodes[pnid]
			if pnd.Dead || pnd.PhysReg == RegNone {
				continue
			}
			p := &f.Phis[pnd.Arg0]
			for i := uint16(0); i < p.InCount; i++ {
				inp := f.PhiInputs[p.InStart+uint32(i)]
				if inp.Pred != bid || inp.Val == NoVal || int(inp.Val) >= nNodes {
					continue
				}
				src := &f.Nodes[inp.Val]
				if src.Dead || src.Block != bid || src.PhysReg == pnd.PhysReg {
					continue
				}
				if src.PhysReg == RegNone && (src.HomeSlot == NoSlot || src.Remat) {
					continue
				}
				if src.Op.IsConst() || src.Op == OpParam || src.Op == OpCall || src.Op == OpCallIndirect {
					continue
				}
				if src.Op == OpPhi && b.IsLoopHdr {
					continue
				}
				if phiSrcEpoch[inp.Val] == curPhiEpoch {
					if phiSrcVal[inp.Val] != NoVal {
						phiSrcVal[inp.Val] = NoVal
						phiSrcCount--
					}
				} else {
					phiSrcEpoch[inp.Val] = curPhiEpoch
					phiSrcVal[inp.Val] = pnid
					phiSrcCount++
				}
			}
		}
		if phiSrcCount == 0 {
			continue
		}

		// Compute forbidden registers at block exit:
		// 1. Live-in to targetSucc or otherSucc.
		// 2. Used by any Phi in otherSucc from bid.
		forbGP, forbFP := liveInRegs(targetSucc)
		if lentBlkGP != nil && !sb.IsLoopHdr && int(targetSucc) < len(lentBlkGP) {
			forbGP |= lentBlkGP[targetSucc]
			forbFP |= lentBlkFP[targetSucc]
		}
		if otherSucc != NoBlock && rpoIdx[otherSucc] >= 0 {
			ogp, ofp := liveInRegs(otherSucc)
			forbGP |= ogp
			forbFP |= ofp
			if lentBlkGP != nil && int(otherSucc) < len(lentBlkGP) {
				forbGP |= lentBlkGP[otherSucc]
				forbFP |= lentBlkFP[otherSucc]
			}
			for _, pnid := range f.Blocks[otherSucc].Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				p := &f.Phis[f.Nodes[pnid].Arg0]
				for i := uint16(0); i < p.InCount; i++ {
					inp := f.PhiInputs[p.InStart+uint32(i)]
					if inp.Pred == bid && inp.Val != NoVal && int(inp.Val) < nNodes {
						sn := &f.Nodes[inp.Val]
						if sn.PhysReg != RegNone {
							if (sn.Typ).IsFPBank() {
								forbFP = forbFP.Add(sn.PhysReg)
							} else {
								forbGP = forbGP.Add(sn.PhysReg)
							}
						}
						// Also forbid retargeting inp.val itself since otherSucc's Phi reads it.
						if phiSrcEpoch[inp.Val] == curPhiEpoch && phiSrcVal[inp.Val] != NoVal {
							phiSrcVal[inp.Val] = NoVal
							phiSrcCount--
						}
					}
				}
			}
		}
		if phiSrcCount == 0 {
			continue
		}

		// Walk b.Nodes backward from the end, tracking every register read or written
		// by nodes after the current position (starting with b.TermCond).
		// Stop at any call site (cannot move reg across a call without updating saveGP/saveFP).
		var afterGP, afterFP RegMask
		var noteValReg func(v uint16, depth int)
		noteValReg = func(v uint16, depth int) {
			if v == NoVal || int(v) >= nNodes {
				return
			}
			vn := &f.Nodes[v]
			if vn.PhysReg != RegNone {
				if (vn.Typ).IsFPBank() {
					afterFP = afterFP.Add(vn.PhysReg)
				} else {
					afterGP = afterGP.Add(vn.PhysReg)
				}
			} else if vn.Remat && !vn.Op.IsConst() && vn.Arg0 != NoVal && int(vn.Arg0) < nNodes {
				if br := f.Nodes[vn.Arg0].PhysReg; br != RegNone {
					afterGP = afterGP.Add(br)
				}
			}
			// If vn is defined in this block and fused (or may be fused into a later
			// consumer), recurse through the fused tree so all leaf operands read at
			// the consumer are protected in afterGP/afterFP (including OpSelect.arg2
			// and nested fused compares/compare chains).
			if depth < 8 && vn.Block == bid && ((int(v) < len(f.Fused) && f.Fused[v]) || (depth == 0 && (vn.Op.IsCompare() || vn.Op == OpI32Mul || vn.Op == OpI64Mul ||
				(vn.Op >= OpI32Shl && vn.Op <= OpI32ShrU) || (vn.Op >= OpI64Shl && vn.Op <= OpI64ShrU)))) {
				noteValReg(vn.Arg0, depth+1)
				if vn.Arg1 != NoVal && vn.Op != OpI32Eqz && vn.Op != OpI64Eqz {
					noteValReg(vn.Arg1, depth+1)
				}
				if vn.Op == OpSelect && vn.Arg2 != NoVal {
					noteValReg(vn.Arg2, depth+1)
				}
			}
		}
		if b.TermCond != NoVal {
			noteValReg(b.TermCond, 0)
		}

		hitBarrier := false
		for j := len(b.Nodes) - 1; j >= 0; j-- {
			nid := b.Nodes[j]
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() || (int(nid) < len(f.Fused) && f.Fused[nid]) {
				continue
			}
			if nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpMemCopy || nd.Op == OpMemFill || nd.Op == OpMemGrow {
				hitBarrier = true
				break
			}
			if phiSrcEpoch[nid] == curPhiEpoch && phiSrcVal[nid] != NoVal && !testLiveIn(targetSucc, nid) && !testLiveIn(otherSucc, nid) {
				pnid := phiSrcVal[nid]
				targetReg := f.Nodes[pnid].PhysReg
				isFP := (nd.Typ).IsFPBank()
				// Check targetReg is not forbidden at exit, not touched by any later
				// instruction in b, and not read by any OTHER Phi in targetSucc from bid.
				conflict := false
				if isFP {
					conflict = forbFP.Has(targetReg) || afterFP.Has(targetReg)
				} else {
					conflict = forbGP.Has(targetReg) || afterGP.Has(targetReg) || rematBaseGP.Has(targetReg) || rematBaseGP.Has(nd.PhysReg)
				}
				if !conflict {
					// Check no OTHER Phi in targetSucc reads targetReg from bid or holds targetReg.
					for _, opn := range sb.Phis {
						if opn == pnid || f.Nodes[opn].Dead {
							continue
						}
						if f.Nodes[opn].PhysReg == targetReg && (f.Nodes[opn].Typ).IsFPBank() == isFP {
							conflict = true
							break
						}
						op := &f.Phis[f.Nodes[opn].Arg0]
						for i := uint16(0); i < op.InCount; i++ {
							inp := f.PhiInputs[op.InStart+uint32(i)]
							if inp.Pred == bid && inp.Val != NoVal && int(inp.Val) < nNodes {
								sn := &f.Nodes[inp.Val]
								if sn.PhysReg == targetReg && (sn.Typ).IsFPBank() == isFP {
									conflict = true
									break
								}
							}
						}
						if conflict {
							break
						}
					}
				}
				if !conflict {
					nd.PhysReg = targetReg
					nd.HomeSlot = NoSlot
				}
			}
			// Record nid's def reg and operand regs into afterGP/afterFP for earlier nodes.
			if nd.PhysReg != RegNone {
				if (nd.Typ).IsFPBank() {
					afterFP = afterFP.Add(nd.PhysReg)
				} else {
					afterGP = afterGP.Add(nd.PhysReg)
				}
			}
			f.forEachNodeUse(nd, func(v uint16) { noteValReg(v, 0) })
		}
		// Coalesce diamond-join Phis in b (including spilled ones!) directly into
		// targetSucc's Phi register when targetReg is completely untouched across b
		// and not live-in to b.
		if !hitBarrier && len(b.Phis) > 0 && !b.IsLoopHdr {
			inGP, inFP := liveInRegs(bid)
			if lentBlkGP != nil && int(bid) < len(lentBlkGP) {
				inGP |= lentBlkGP[bid]
				inFP |= lentBlkFP[bid]
			}
			var phiGP, phiFP RegMask
			for _, pid := range b.Phis {
				p := &f.Nodes[pid]
				if !p.Dead && p.PhysReg != RegNone {
					if (p.Typ).IsFPBank() {
						phiFP = phiFP.Add(p.PhysReg)
					} else {
						phiGP = phiGP.Add(p.PhysReg)
					}
				}
			}
			canCoalesceLiveExitPhi := func(pid uint16, targetReg Reg, isFP bool) bool {
				if f.HasGCAlloc || int(pid) >= len(valToCross) {
					return false
				}
				pc := valToCross[pid]
				if pc == NoVal {
					return false
				}
				pW, pB := int(pc>>6), uint64(1)<<(pc&63)
				for _, obID := range f.RPO {
					if obID == bid {
						continue
					}
					bo := int(obID) * words
					lIn := (liveIn[bo+pW] & pB) != 0
					lOut := (liveOut[bo+pW] & pB) != 0
					if !lIn && !lOut {
						continue
					}
					if lentBlkGP != nil && int(obID) < len(lentBlkGP) {
						if isFP && lentBlkFP[obID].Has(targetReg) {
							return false
						}
						if !isFP && lentBlkGP[obID].Has(targetReg) {
							return false
						}
					}
					if lIn {
						ogp, ofp := liveInRegs(obID)
						if (isFP && ofp.Has(targetReg)) || (!isFP && ogp.Has(targetReg)) {
							return false
						}
					}
					if lOut {
						for w := 0; w < words; w++ {
							for m := liveOut[bo+w]; m != 0; m &= m - 1 {
								v := int(crossToVal[w*64+bits.TrailingZeros64(m)])
								if v >= nNodes || uint16(v) == pid {
									continue
								}
								vn := &f.Nodes[v]
								if vn.PhysReg == targetReg && (vn.Typ).IsFPBank() == isFP {
									return false
								}
								if !isFP && vn.PhysReg == RegNone && vn.Remat && !vn.Op.IsConst() && vn.Arg0 != NoVal && int(vn.Arg0) < nNodes {
									if f.Nodes[vn.Arg0].PhysReg == targetReg {
										return false
									}
								}
							}
						}
					}
					ob := &f.Blocks[obID]
					for _, opid := range ob.Phis {
						opn := &f.Nodes[opid]
						if !opn.Dead && opid != pid && opn.PhysReg == targetReg && (opn.Typ).IsFPBank() == isFP {
							return false
						}
					}
					for _, onid := range ob.Nodes {
						on := &f.Nodes[onid]
						if on.Dead {
							continue
						}
						if on.PhysReg == targetReg && (on.Typ).IsFPBank() == isFP {
							return false
						}
						switch on.Op {
						case OpCall, OpCallIndirect, OpTailCall, OpMemCopy, OpMemFill, OpMemGrow, OpGCV6StructAlloc, OpGCV6ArrayAlloc:
							return false
						}
					}
				}
				return true
			}
			for _, pid := range b.Phis {
				if phiSrcEpoch[pid] != curPhiEpoch || phiSrcVal[pid] == NoVal || testLiveIn(targetSucc, pid) {
					continue
				}
				liveOther := testLiveIn(otherSucc, pid)
				pnid := phiSrcVal[pid]
				nd := &f.Nodes[pid]
				if liveOther && nd.PhysReg != RegNone {
					continue
				}
				targetReg := f.Nodes[pnid].PhysReg
				isFP := (nd.Typ).IsFPBank()
				conflict := false
				if isFP {
					conflict = forbFP.Has(targetReg) || afterFP.Has(targetReg) || inFP.Has(targetReg) || phiFP.Has(targetReg)
				} else {
					conflict = forbGP.Has(targetReg) || afterGP.Has(targetReg) || inGP.Has(targetReg) || phiGP.Has(targetReg) || rematBaseGP.Has(targetReg) || rematBaseGP.Has(nd.PhysReg)
				}
				if !conflict && liveOther && !canCoalesceLiveExitPhi(pid, targetReg, isFP) {
					conflict = true
				}
				if !conflict {
					for _, opn := range sb.Phis {
						if opn == pnid || f.Nodes[opn].Dead {
							continue
						}
						if f.Nodes[opn].PhysReg == targetReg && (f.Nodes[opn].Typ).IsFPBank() == isFP {
							conflict = true
							break
						}
						op := &f.Phis[f.Nodes[opn].Arg0]
						for i := uint16(0); i < op.InCount; i++ {
							inp := f.PhiInputs[op.InStart+uint32(i)]
							if inp.Pred == bid && inp.Val != NoVal && int(inp.Val) < nNodes {
								sn := &f.Nodes[inp.Val]
								if sn.PhysReg == targetReg && (sn.Typ).IsFPBank() == isFP {
									conflict = true
									break
								}
							}
						}
						if conflict {
							break
						}
					}
				}
				if !conflict {
					nd.PhysReg = targetReg
					nd.HomeSlot = NoSlot
					if isFP {
						phiFP = phiFP.Add(targetReg)
					} else {
						phiGP = phiGP.Add(targetReg)
					}
				}
			}
		}
	}
}

func (zc *zColdFunc) promoteSpilledLoopValues(
	liveIn, liveOut []uint64, crossToVal []uint16, words int, rpoIdx []int, effDepth []uint8,
	gpCallerRegs, csGP, fpCallerRegs, csFP []Reg,
	calleeSavedGP, calleeSavedFP RegMask,
	promoGP, promoFP []RegMask,
) {
	f := zc.Func
	nOrigNodes := len(f.Nodes)
	nBlocks := len(f.Blocks)
	if f.NumSpillGP == 0 && f.NumSpillFP == 0 {
		hasNonRematConst := false
		for i := range f.Nodes {
			nd := &f.Nodes[i]
			if !nd.Dead && !nd.Remat && nd.PhysReg == RegNone && nd.Op.IsConst() {
				hasNonRematConst = true
				break
			}
		}
		if !hasNonRematConst {
			return
		}
	}

	var csByNode []int32
	if len(f.CallSites) > 0 && len(f.RACSByNode) >= nOrigNodes {
		csByNode = f.RACSByNode
	}

	// Collect loop headers sorted innermost-first (decreasing loopDepth, then smaller RPO span).
	type loopHdrEntry struct {
		ri     int
		endRPO int
		bid    uint16
		depth  uint8
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	hdrs := SlabCap[loopHdrEntry](f.TmpSlab, 64)
	for ri, bid := range f.RPO {
		if b := &f.Blocks[bid]; b.IsLoopHdr {
			endRPO := ri
			for _, p := range b.Preds {
				if rpoIdx[p] > endRPO {
					endRPO = rpoIdx[p]
				}
			}
			if b.LoopEndBlk != NoBlock && rpoIdx[b.LoopEndBlk] > endRPO {
				endRPO = rpoIdx[b.LoopEndBlk]
			}
			hdrs = SlabAppendOne(f.TmpSlab, hdrs, loopHdrEntry{ri: ri, endRPO: endRPO, bid: bid, depth: b.LoopDepth})
		}
	}
	if len(hdrs) == 0 {
		return
	}
	sortInPlace(len(hdrs), func(i, j int) bool {
		a, b := hdrs[i], hdrs[j]
		if a.depth != b.depth {
			return a.depth > b.depth
		}
		da, db := a.endRPO-a.ri, b.endRPO-b.ri
		if da != db {
			return da < db
		}
		return a.ri < b.ri
	}, func(i, j int) { hdrs[i], hdrs[j] = hdrs[j], hdrs[i] })

	inLoop := SlabMake[bool](f.TmpSlab, nBlocks)
	loopBlks := SlabCap[uint16](f.TmpSlab, min(nBlocks, 1024))
	loopCalls := SlabCap[int](f.TmpSlab, 64)
	freeGP := SlabCap[Reg](f.TmpSlab, 32)
	freeFP := SlabCap[Reg](f.TmpSlab, 32)
	csSaveGP := SlabCap[Reg](f.TmpSlab, 32)
	csSaveFP := SlabCap[Reg](f.TmpSlab, 32)
	loopLive := SlabMake[uint64](f.TmpSlab, words)
	useEpoch := SlabMake[uint32](f.TmpSlab, nOrigNodes)
	useCnt := SlabMakeNoZero[int32](f.TmpSlab, nOrigNodes)
	useList := SlabCap[uint16](f.TmpSlab, 64)
	remapEpoch := SlabMake[uint32](f.TmpSlab, nOrigNodes)
	remapVal := SlabMakeNoZero[uint16](f.TmpSlab, nOrigNodes)
	var candEpoch uint32
	seenPhiBlk := SlabMake[uint32](f.TmpSlab, nBlocks)
	var phiEpoch uint32

	for _, he := range hdrs {
		ri := he.ri
		hdrID := he.bid
		hdr := &f.Blocks[hdrID]
		endRPO := ri
		for _, p := range hdr.Preds {
			if rpoIdx[p] > endRPO {
				endRPO = rpoIdx[p]
			}
		}
		if hdr.LoopEndBlk != NoBlock && rpoIdx[hdr.LoopEndBlk] > endRPO {
			endRPO = rpoIdx[hdr.LoopEndBlk]
		}
		if endRPO <= ri {
			continue
		}

		loopBlks = loopBlks[:0]
		for j := ri; j <= endRPO; j++ {
			b := f.RPO[j]
			if f.Blocks[b].LoopDepth >= hdr.LoopDepth {
				inLoop[b] = true
				loopBlks = append(loopBlks, b)
			}
		}
		maxLoopBlks := 1024
		if len(loopBlks) > maxLoopBlks {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			continue
		}

		// Verify reducibility and presence of both entry and backedge preds.
		reducible := true
		hasEntry, hasBack := false, false
		for _, p := range hdr.Preds {
			if rpoIdx[p] < 0 {
				continue
			}
			if inLoop[p] {
				hasBack = true
			} else {
				hasEntry = true
			}
		}
		if !hasEntry || !hasBack {
			reducible = false
		}
		if reducible {
			for _, bid := range loopBlks {
				if bid == hdrID {
					continue
				}
				for _, p := range f.Blocks[bid].Preds {
					if rpoIdx[p] >= 0 && !inLoop[p] {
						reducible = false
						break
					}
				}
				if !reducible {
					break
				}
			}
		}

		if reducible {
			// Compute registers used by values in loopBlks separately from call clobbers.
			var bodyUsedGP, bodyUsedFP RegMask
			var callClobGP, callClobFP RegMask
			loopCalls = loopCalls[:0]
			hasUnknownCall := false
			hotUncondCalls := 0
			allCallsColdExit := true
			hdrEff := effDepth[hdrID]

			addValReg := func(v int) {
				if v >= len(f.Nodes) {
					return
				}
				nd := &f.Nodes[v]
				if nd.PhysReg != RegNone {
					if (nd.Typ).IsFPBank() {
						bodyUsedFP = bodyUsedFP.Add(nd.PhysReg)
					} else {
						bodyUsedGP = bodyUsedGP.Add(nd.PhysReg)
					}
				} else if nd.Remat && !nd.Op.IsConst() && nd.Arg0 != NoVal && int(nd.Arg0) < len(f.Nodes) {
					if br := f.Nodes[nd.Arg0].PhysReg; br != RegNone {
						bodyUsedGP = bodyUsedGP.Add(br)
					}
				}
			}
			for w := 0; w < words; w++ {
				loopLive[w] = 0
			}
			for _, bid := range loopBlks {
				b := &f.Blocks[bid]
				bodyUsedGP |= promoGP[bid]
				bodyUsedFP |= promoFP[bid]
				bo := int(bid) * words
				for w := 0; w < words; w++ {
					loopLive[w] |= liveIn[bo+w] | liveOut[bo+w]
				}
				for _, nid := range b.Phis {
					if !f.Nodes[nid].Dead {
						addValReg(int(nid))
					}
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					addValReg(int(nid))
					switch nd.Op {
					case OpMemCopy, OpMemFill, OpMemGrow:
						bodyUsedGP = bodyUsedGP.Add(f.target().Regs.IntRetReg)
						if f.target().Arch == ArchAMD64 {
							// Bulk ops on amd64 use RAX, RCX, RDX, RSI, RDI.
							bodyUsedGP |= RegMask(1<<0 | 1<<1 | 1<<2 | 1<<6 | 1<<7)
						}
						bodyUsedFP = bodyUsedFP.Add(0).Add(1)
					}
					if nd.Op == OpCall || nd.Op == OpCallIndirect {
						ci := -1
						if int(nid) < len(csByNode) {
							ci = int(csByNode[nid]) - 1
						}
						if ci >= 0 {
							callClobGP |= f.CallSites[ci].ClobGP
							callClobFP |= f.CallSites[ci].ClobFP
							loopCalls = SlabAppendOne(f.TmpSlab, loopCalls, ci)
							if effDepth[bid] > 0 {
								allCallsColdExit = false
							}
							if bid == hdrID || (len(loopBlks) <= 2 && effDepth[bid] >= hdrEff) {
								hotUncondCalls++
							}
						} else {
							callClobGP = ^RegMask(0)
							callClobFP = ^RegMask(0)
							hasUnknownCall = true
						}
					}
				}
			}
			for w := 0; w < words; w++ {
				for m := loopLive[w]; m != 0; m &= m - 1 {
					addValReg(int(crossToVal[w*64+bits.TrailingZeros64(m)]))
				}
			}

			usedGP := bodyUsedGP | callClobGP
			usedFP := bodyUsedFP | callClobFP
			freeGP = freeGP[:0]
			freeFP = freeFP[:0]
			for _, r := range gpCallerRegs {
				if !usedGP.Has(r) {
					freeGP = append(freeGP, r)
				}
			}
			for _, r := range csGP {
				if !usedGP.Has(r) {
					freeGP = append(freeGP, r)
				}
			}
			for _, r := range fpCallerRegs {
				if !usedFP.Has(r) {
					freeFP = append(freeFP, r)
				}
			}
			for _, r := range csFP {
				if !usedFP.Has(r) {
					freeFP = append(freeFP, r)
				}
			}

			// Allow promoting high-use loop-invariant values into body-unused caller-saved
			// registers when all calls in the loop are cold/conditional (or a single call
			// with >= 4 uses), saving/restoring only around those rare call sites.
			csSaveGP = csSaveGP[:0]
			csSaveFP = csSaveFP[:0]
			minCallSaveUses := 0
			if len(loopCalls) > 0 && !hasUnknownCall {
				if allCallsColdExit && len(loopCalls) <= 64 {
					minCallSaveUses = 1
				} else if hotUncondCalls == 0 && len(loopCalls) <= 32 {
					minCallSaveUses = 2
				} else if len(loopCalls) == 1 {
					minCallSaveUses = 4
				}
			}
			if minCallSaveUses > 0 {
				for _, r := range gpCallerRegs {
					if !bodyUsedGP.Has(r) && callClobGP.Has(r) {
						csSaveGP = append(csSaveGP, r)
					}
				}
				for _, r := range fpCallerRegs {
					if !bodyUsedFP.Has(r) && callClobFP.Has(r) {
						csSaveFP = append(csSaveFP, r)
					}
				}
			}

			if len(freeGP) > 0 || len(freeFP) > 0 || len(csSaveGP) > 0 || len(csSaveFP) > 0 {
				candEpoch++
				useList = useList[:0]
				noteCand := func(v uint16) {
					if v == NoVal || int(v) >= nOrigNodes {
						return
					}
					nd := &f.Nodes[v]
					if nd.Dead || nd.Remat || nd.PhysReg != RegNone || (nd.HomeSlot == NoSlot && !nd.Op.IsConst()) {
						return
					}
					if inLoop[nd.Block] {
						return
					}
					if nd.Op != OpParam && (rpoIdx[nd.Block] < 0 || rpoIdx[nd.Block] >= ri) {
						return
					}
					if useEpoch[v] != candEpoch {
						useEpoch[v] = candEpoch
						useCnt[v] = 1
						useList = append(useList, v)
					} else {
						useCnt[v]++
					}
				}
				phiEpoch++
				phiBlks := SlabCap[uint16](f.TmpSlab, 32)
				markPhiBlk := func(s uint16) {
					if s != NoBlock && int(s) < nBlocks && len(f.Blocks[s].Phis) > 0 && seenPhiBlk[s] != phiEpoch {
						seenPhiBlk[s] = phiEpoch
						phiBlks = SlabAppendOne(f.TmpSlab, phiBlks, s)
					}
				}
				for _, bid := range loopBlks {
					b := &f.Blocks[bid]
					if b.TermCond != NoVal {
						noteCand(b.TermCond)
					}
					switch b.Term {
					case TermJump:
						markPhiBlk(b.Succ0)
					case TermBranch:
						markPhiBlk(b.Succ0)
						markPhiBlk(b.Succ1)
					case TermBrTable:
						markPhiBlk(b.Succ0)
						for k := uint32(0); k < b.TableCount; k++ {
							markPhiBlk(f.TableTargets[b.TableStart+k])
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
								noteCand(f.ExtraArgs[nd.Arg0+k])
							}
						case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
							noteCand(nd.Arg0)
							noteCand(nd.Arg1)
							noteCand(nd.Arg2)
						case OpParam, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop, OpPhi:
						case OpLoad:
							noteCand(nd.Arg0)
							if nd.Sub&MemConstBaseFlag != 0 {
								noteCand(nd.Arg2)
							}
						case OpStore:
							noteCand(nd.Arg0)
							noteCand(nd.Arg1)
							if nd.Sub&MemConstBaseFlag != 0 {
								noteCand(nd.Arg2)
							}
						case OpI32DivS, OpI32DivU, OpI32RemS, OpI32RemU, OpI64DivS, OpI64DivU, OpI64RemS, OpI64RemU:
							noteCand(nd.Arg0)
							if nd.Arg1 != NoVal && !f.Nodes[nd.Arg1].Op.IsConst() {
								noteCand(nd.Arg1)
							}
						default:
							noteCand(nd.Arg0)
							if nd.Arg1 != NoVal && nd.Op != OpCopy && nd.Op != OpHostBase && nd.Op != OpGlobalSet && nd.Op != OpSpillGap && nd.Op != OpI32Eqz && nd.Op != OpI64Eqz {
								noteCand(nd.Arg1)
							}
						}
					}
				}
				for _, sbid := range phiBlks {
					for _, phiNID := range f.Blocks[sbid].Phis {
						if f.Nodes[phiNID].Dead {
							continue
						}
						p := &f.Phis[f.Nodes[phiNID].Arg0]
						for k := uint16(0); k < p.InCount; k++ {
							inp := f.PhiInputs[p.InStart+uint32(k)]
							if inp.Pred != NoBlock && inLoop[inp.Pred] {
								noteCand(inp.Val)
							}
						}
					}
				}

				if len(useList) > 0 {
					type cand struct {
						v   uint16
						cnt int
					}
					cands := SlabCap[cand](f.TmpSlab, len(useList))
					for _, v := range useList {
						cands = append(cands, cand{v: v, cnt: int(useCnt[v])})
					}
					sortInPlace(len(cands), func(i, j int) bool {
						if cands[i].cnt != cands[j].cnt {
							return cands[i].cnt > cands[j].cnt
						}
						return cands[i].v < cands[j].v
					}, func(i, j int) { cands[i], cands[j] = cands[j], cands[i] })

					remappedAny := false
					origPhiCount := len(f.Phis)
					gpIdx, fpIdx := 0, 0
					csGPIdx, csFPIdx := 0, 0
					for _, c := range cands {
						if len(f.Nodes) >= MaxNodes-1 {
							break
						}
						vNd := &f.Nodes[c.v]
						var r Reg = RegNone
						needsCallSave := false
						if (vNd.Typ).IsFPBank() {
							if fpIdx < len(freeFP) {
								r = freeFP[fpIdx]
								fpIdx++
							} else if csFPIdx < len(csSaveFP) && c.cnt >= minCallSaveUses {
								r = csSaveFP[csFPIdx]
								csFPIdx++
								needsCallSave = true
							}
						} else {
							if gpIdx < len(freeGP) {
								r = freeGP[gpIdx]
								gpIdx++
							} else if csGPIdx < len(csSaveGP) && c.cnt >= minCallSaveUses {
								r = csSaveGP[csGPIdx]
								csGPIdx++
								needsCallSave = true
							}
						}
						if r == RegNone {
							continue
						}

						if f.HasGCAlloc && vNd.IsGCRef {
							continue
						}
						newID := uint16(len(f.Nodes))
						phiIdx := uint16(len(f.Phis))
						inStart := uint32(len(f.PhiInputs))
						var inCount uint16
						for _, p := range hdr.Preds {
							if rpoIdx[p] < 0 {
								continue
							}
							val := c.v
							if inLoop[p] {
								val = newID
							}
							f.PhiInputs = SlabAppendOne(f.Slab,

								f.PhiInputs, PhiInput{Pred: p, Val: val})
							inCount++
						}
						f.Phis = SlabAppendOne(f.Slab,

							f.Phis, PhiDesc{
								ValID:   newID,
								Block:   hdrID,
								InStart: inStart,
								InCount: inCount,
							})
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op:       OpPhi,
								Typ:      vNd.Typ,
								Block:    hdrID,
								Arg0:     phiIdx,
								Arg1:     NoVal,
								Arg2:     NoVal,
								PhysReg:  r,
								HomeSlot: NoSlot,
								Pos:      hdr.StartPos,
							})
						if len(f.Fused) > 0 {
							f.Fused = SlabAppendOne(f.Slab, f.Fused, false)
						}
						hdr.Phis = SlabAppendOne(f.Slab,

							hdr.Phis, newID)
						if (vNd.Typ).IsFPBank() {
							if calleeSavedFP.Has(r) {
								f.UsedCSFP = f.UsedCSFP.Add(r)
							}
							for _, bid := range loopBlks {
								promoFP[bid] = promoFP[bid].Add(r)
							}
						} else {
							if calleeSavedGP.Has(r) {
								f.UsedCSGP = f.UsedCSGP.Add(r)
							}
							for _, bid := range loopBlks {
								promoGP[bid] = promoGP[bid].Add(r)
							}
						}
						if needsCallSave {
							for _, ci := range loopCalls {
								cs := &f.CallSites[ci]
								added := false
								if (vNd.Typ).IsFPBank() {
									if cs.ClobFP.Has(r) {
										cs.SaveFP = cs.SaveFP.Add(r)
										added = true
									}
								} else {
									if cs.ClobGP.Has(r) {
										cs.SaveGP = cs.SaveGP.Add(r)
										added = true
									}
								}
								if added {
									n := cs.SaveGP.Count() + cs.SaveFP.Count()
									if f.HasCrossCallV128 && cs.SaveFP != 0 {
										n = cs.SaveGP.Count() + 1 + 2*cs.SaveFP.Count()
									}
									if n > f.CallSaveSlots {
										f.CallSaveSlots = n
									}
									f.SetCallSiteOf(cs.NodeID, ci)
								}
							}
						}
						remapEpoch[c.v] = candEpoch
						remapVal[c.v] = newID
						remappedAny = true
					}

					if remappedAny {
						subVal := func(v uint16) uint16 {
							if int(v) < nOrigNodes && remapEpoch[v] == candEpoch {
								return remapVal[v]
							}
							return v
						}
						for _, bid := range loopBlks {
							b := &f.Blocks[bid]
							if b.TermCond != NoVal {
								b.TermCond = subVal(b.TermCond)
							}
							for _, nid := range b.Nodes {
								nd := &f.Nodes[nid]
								if nd.Dead || nd.Op.IsConst() {
									continue
								}
								switch nd.Op {
								case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpReturn:
									for k := uint16(0); k < nd.Arg1; k++ {
										f.ExtraArgs[nd.Arg0+k] = subVal(f.ExtraArgs[nd.Arg0+k])
									}
								case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
									nd.Arg0 = subVal(nd.Arg0)
									nd.Arg1 = subVal(nd.Arg1)
									nd.Arg2 = subVal(nd.Arg2)
								case OpParam, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop, OpPhi:
								case OpLoad:
									nd.Arg0 = subVal(nd.Arg0)
									if nd.Sub&MemConstBaseFlag != 0 {
										nd.Arg2 = subVal(nd.Arg2)
									}
								case OpStore:
									nd.Arg0 = subVal(nd.Arg0)
									nd.Arg1 = subVal(nd.Arg1)
									if nd.Sub&MemConstBaseFlag != 0 {
										nd.Arg2 = subVal(nd.Arg2)
									}
								case OpI32DivS, OpI32DivU, OpI32RemS, OpI32RemU, OpI64DivS, OpI64DivU, OpI64RemS, OpI64RemU:
									nd.Arg0 = subVal(nd.Arg0)
									if nd.Arg1 != NoVal && !f.Nodes[nd.Arg1].Op.IsConst() {
										nd.Arg1 = subVal(nd.Arg1)
									}
								default:
									nd.Arg0 = subVal(nd.Arg0)
									if nd.Arg1 != NoVal && nd.Op != OpCopy && nd.Op != OpHostBase && nd.Op != OpGlobalSet && nd.Op != OpSpillGap && nd.Op != OpI32Eqz && nd.Op != OpI64Eqz {
										nd.Arg1 = subVal(nd.Arg1)
									}
								}
							}
						}
						for _, sbid := range phiBlks {
							for _, phiNID := range f.Blocks[sbid].Phis {
								if f.Nodes[phiNID].Dead {
									continue
								}
								pi := int(f.Nodes[phiNID].Arg0)
								if pi >= origPhiCount {
									continue
								}
								p := &f.Phis[pi]
								for k := uint16(0); k < p.InCount; k++ {
									inp := &f.PhiInputs[p.InStart+uint32(k)]
									if inp.Pred != NoBlock && inLoop[inp.Pred] {
										inp.Val = subVal(inp.Val)
									}
								}
							}
						}
					}
				}
			}
		}

		for _, bid := range loopBlks {
			inLoop[bid] = false
		}
	}
}

// lendLoopRegisters implements post-regalloc live-through register lending for
// innermost loops that still contain spilled Phis or spilled loop-body values.
// When an outer value u holds register R across the loop with zero uses inside
// the loop, u is spilled once in the loop's preheader (OpSpillGap) and reloaded
// once at each non-trapping loop exit (OpReloadGap), lending R to the loop's
// spilled values with zero per-iteration spills.
func (zc *zColdFunc) fillBlockHoleRegisters(
	liveIn, liveOut []uint64,
	valToCross, crossToVal []uint16,
	words int,
	gpCallerRegs, csGP, fpCallerRegs, csFP []Reg,
	calleeSavedGP, calleeSavedFP RegMask,
) {
	f := zc.Func
	nNodes := len(f.Nodes)
	if nNodes == 0 || len(f.RPO) == 0 {
		return
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	var csByNode []int32
	if len(f.CallSites) > 0 {
		csByNode = f.RACSByNode
	}
	var allCallerGP, allCallerFP RegMask
	for _, r := range gpCallerRegs {
		allCallerGP = allCallerGP.Add(r)
	}
	for _, r := range fpCallerRegs {
		allCallerFP = allCallerFP.Add(r)
	}

	type regSpan struct {
		start int32
		end   int32
	}
	type localCand struct {
		v        uint16
		startPos int32
		endPos   int32
		clobGP   RegMask
		clobFP   RegMask
		isFloat  bool
	}
	type blkCall struct {
		pos    int32
		clobGP RegMask
		clobFP RegMask
	}

	var gpSpans [32][]regSpan
	var fpSpans [32][]regSpan
	var cands []localCand
	var calls []blkCall
	succPhiEpoch := SlabMake[uint32](f.TmpSlab, nNodes)
	candEpoch := SlabMake[uint32](f.TmpSlab, nNodes)
	candIdxArr := SlabMakeNoZero[int32](f.TmpSlab, nNodes)
	localRegEpoch := SlabMake[uint32](f.TmpSlab, nNodes)
	localRegEndArr := SlabMakeNoZero[int32](f.TmpSlab, nNodes)
	var localRegList []uint16
	var blkEpoch uint32

	isLiveOut := func(bid, v uint16) bool {
		if int(v) >= len(valToCross) {
			return false
		}
		c := valToCross[v]
		if c == NoVal {
			return false
		}
		return liveOut[int(bid)*words+int(c)/64]&(uint64(1)<<(uint(c)%64)) != 0
	}

	skipCold := len(f.RPO) > 48
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if len(b.Nodes) == 0 || (skipCold && b.LoopDepth == 0) {
			continue
		}
		hasSpill := false
		blkHasGCAlloc := false
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if f.HasGCAlloc && (nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc) {
				blkHasGCAlloc = true
				break
			}
			if !nd.Remat && !nd.Op.IsConst() && nd.Op != OpSpillGap && nd.Op != OpReloadGap &&
				!(f.HasGCAlloc && nd.IsGCRef) &&
				nd.PhysReg == RegNone && nd.HomeSlot != NoSlot && !(int(nid) < len(f.Fused) && f.Fused[nid]) {
				hasSpill = true
			}
		}
		if blkHasGCAlloc || !hasSpill {
			continue
		}

		// Mark registers live across block boundaries (liveIn | liveOut | phis | succPhi inputs).
		var boundGP, boundFP RegMask
		markBoundVal := func(u uint16) {
			if u == NoVal || int(u) >= nNodes {
				return
			}
			und := &f.Nodes[u]
			if und.PhysReg != RegNone {
				if (und.Typ).IsFPBank() {
					boundFP = boundFP.Add(und.PhysReg)
				} else {
					boundGP = boundGP.Add(und.PhysReg)
				}
			} else if und.Remat && !und.Op.IsConst() && und.Arg0 != NoVal && int(und.Arg0) < nNodes {
				if br := f.Nodes[und.Arg0].PhysReg; br != RegNone {
					boundGP = boundGP.Add(br)
				}
			}
		}
		bo := int(bid) * words
		for w := 0; w < words; w++ {
			for m := liveIn[bo+w] | liveOut[bo+w]; m != 0; m &= m - 1 {
				markBoundVal(crossToVal[w*64+bits.TrailingZeros64(m)])
			}
		}
		for _, pnid := range b.Phis {
			if !f.Nodes[pnid].Dead {
				markBoundVal(pnid)
			}
		}
		blkEpoch++
		scanSuccPhis := func(s uint16) {
			if s == NoBlock || int(s) >= len(f.Blocks) {
				return
			}
			for _, pnid := range f.Blocks[s].Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				pd := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					inp := f.PhiInputs[pd.InStart+uint32(k)]
					if inp.Pred == bid && inp.Val != NoVal {
						if int(inp.Val) < nNodes {
							succPhiEpoch[inp.Val] = blkEpoch
						}
						markBoundVal(inp.Val)
					}
				}
			}
		}
		switch b.Term {
		case TermJump:
			scanSuccPhis(b.Succ0)
		case TermBranch:
			scanSuccPhis(b.Succ0)
			scanSuccPhis(b.Succ1)
		case TermBrTable:
			scanSuccPhis(b.Succ0)
			for k := uint32(0); k < b.TableCount; k++ {
				scanSuccPhis(f.TableTargets[b.TableStart+k])
			}
		}

		// Collect block-local spilled candidates, calls, and block-local register spans.
		cands = cands[:0]
		calls = calls[:0]
		localRegList = localRegList[:0]
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpMemCopy || nd.Op == OpMemFill || nd.Op == OpMemGrow {
				calls = append(calls, blkCall{pos: nd.Pos, clobGP: allCallerGP, clobFP: allCallerFP})
			} else if nd.Op == OpCall || nd.Op == OpCallIndirect {
				var cgp, cfp RegMask
				if int(nid) < len(csByNode) && csByNode[nid] != 0 {
					cs := &f.CallSites[csByNode[nid]-1]
					cgp, cfp = cs.ClobGP, cs.ClobFP
				} else {
					cgp, cfp = ^RegMask(0), ^RegMask(0)
				}
				calls = append(calls, blkCall{pos: nd.Pos, clobGP: cgp, clobFP: cfp})
			}
			if nd.PhysReg != RegNone {
				if localRegEpoch[nid] != blkEpoch {
					localRegEpoch[nid] = blkEpoch
					localRegList = append(localRegList, nid)
				}
				localRegEndArr[nid] = nd.Pos
			} else if !nd.Remat && !nd.Op.IsConst() && nd.Op != OpSpillGap && nd.Op != OpReloadGap &&
				!(f.HasGCAlloc && nd.IsGCRef) &&
				nd.HomeSlot != NoSlot && !(int(nid) < len(f.Fused) && f.Fused[nid]) &&
				!isLiveOut(bid, nid) && succPhiEpoch[nid] != blkEpoch {
				candEpoch[nid] = blkEpoch
				candIdxArr[nid] = int32(len(cands))
				startPos := nd.Pos
				if nd.Op == OpParam {
					startPos = 0
				}
				cands = append(cands, localCand{
					v:        nid,
					startPos: startPos,
					endPos:   nd.Pos,
					isFloat:  (nd.Typ).IsFPBank(),
				})
			}
		}
		if len(cands) == 0 {
			continue
		}

		noteUse := func(usePos int32, v uint16) {
			if v == NoVal || int(v) >= nNodes {
				return
			}
			vnd := &f.Nodes[v]
			if vnd.Remat && !vnd.Op.IsConst() && vnd.Arg0 != NoVal && int(vnd.Arg0) < nNodes {
				if br := f.Nodes[vnd.Arg0].PhysReg; br != RegNone {
					boundGP = boundGP.Add(br)
				}
			}
			if candEpoch[v] == blkEpoch {
				idx := candIdxArr[v]
				if usePos > cands[idx].endPos {
					cands[idx].endPos = usePos
				}
			}
			if localRegEpoch[v] == blkEpoch && usePos > localRegEndArr[v] {
				localRegEndArr[v] = usePos
			}
		}
		if b.TermCond != NoVal {
			noteUse(b.EndPos, b.TermCond)
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			uPos := nd.Pos
			if int(nid) < len(f.Fused) && f.Fused[nid] {
				uPos = b.EndPos
			}
			f.forEachNodeUse(nd, func(v uint16) { noteUse(uPos, v) })
		}

		// Record call clobbers strictly inside (startPos, endPos) for each candidate.
		if len(calls) > 0 {
			for i := range cands {
				c := &cands[i]
				for _, cl := range calls {
					if cl.pos > c.startPos && cl.pos < c.endPos {
						if f.HasGCAlloc && f.Nodes[c.v].IsGCRef {
							c.clobGP = ^RegMask(0)
						} else {
							c.clobGP |= cl.clobGP
						}
						c.clobFP |= cl.clobFP
					}
				}
			}
		}

		// Populate per-register occupied spans inside this block for registers
		// that are NOT live across the block boundary.
		for i := range gpSpans {
			gpSpans[i] = gpSpans[i][:0]
			fpSpans[i] = fpSpans[i][:0]
		}
		for _, nid := range localRegList {
			endPos := localRegEndArr[nid]
			nd := &f.Nodes[nid]
			r := nd.PhysReg
			if r == RegNone || int(r) >= 32 {
				continue
			}
			startPos := nd.Pos
			if nd.Op == OpParam {
				startPos = 0
			}
			if (nd.Typ).IsFPBank() {
				if !boundFP.Has(r) {
					fpSpans[r] = append(fpSpans[r], regSpan{start: startPos, end: endPos})
				}
			} else {
				if !boundGP.Has(r) {
					gpSpans[r] = append(gpSpans[r], regSpan{start: startPos, end: endPos})
				}
			}
		}

		tryAssign := func(c *localCand, pool []Reg, bound RegMask, spans *[32][]regSpan, csMask RegMask) bool {
			clob := c.clobGP
			if c.isFloat {
				clob = c.clobFP
			}
			for _, r := range pool {
				if int(r) >= 32 || bound.Has(r) || clob.Has(r) {
					continue
				}
				conflict := false
				for _, sp := range spans[r] {
					if !(c.endPos < sp.start || c.startPos > sp.end) {
						conflict = true
						break
					}
				}
				if conflict {
					continue
				}
				f.Nodes[c.v].PhysReg = r
				f.Nodes[c.v].HomeSlot = NoSlot
				spans[r] = append(spans[r], regSpan{start: c.startPos, end: c.endPos})
				if csMask.Has(r) {
					if c.isFloat {
						f.UsedCSFP = f.UsedCSFP.Add(r)
					} else {
						f.UsedCSGP = f.UsedCSGP.Add(r)
					}
				}
				return true
			}
			return false
		}

		for i := range cands {
			c := &cands[i]
			if c.isFloat {
				if !tryAssign(c, fpCallerRegs, boundFP, &fpSpans, calleeSavedFP) {
					tryAssign(c, csFP, boundFP, &fpSpans, calleeSavedFP)
				}
			} else {
				if !tryAssign(c, gpCallerRegs, boundGP, &gpSpans, calleeSavedGP) {
					tryAssign(c, csGP, boundGP, &gpSpans, calleeSavedGP)
				}
			}
		}
	}
}
func (zc *zColdFunc) lendLoopRegisters(
	liveIn, liveOut []uint64,
	valToCross, crossToVal []uint16,
	words int,
	rpoIdx []int,
	gpCallerRegs, csGP, fpCallerRegs, csFP []Reg,
	calleeSavedGP, calleeSavedFP RegMask,
	lentBlkGP, lentBlkFP []RegMask,
	invOnly bool,
) bool {
	f := zc.Func
	promotedPhi := false
	nBlocks := len(f.Blocks)
	nOrigNodes := len(f.Nodes)
	if nBlocks < 3 || len(f.RPO) < 3 || f.NumGapSlots >= 240 {
		return false
	}

	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)

	type lendHdr struct {
		ri    int
		hdrID uint16
		depth uint8
	}
	var lendHdrBuf [64]lendHdr
	lendHdrs := lendHdrBuf[:0]
	for ri, hdrID := range f.RPO {
		if b := &f.Blocks[hdrID]; b.IsLoopHdr {
			lendHdrs = append(lendHdrs, lendHdr{ri: ri, hdrID: hdrID, depth: b.LoopDepth})
		}
	}
	if len(lendHdrs) == 0 {
		return false
	}
	sortInPlace(len(lendHdrs), func(i, j int) bool {
		if lendHdrs[i].depth != lendHdrs[j].depth {
			return lendHdrs[i].depth > lendHdrs[j].depth
		}
		return lendHdrs[i].ri < lendHdrs[j].ri
	}, func(i, j int) { lendHdrs[i], lendHdrs[j] = lendHdrs[j], lendHdrs[i] })

	var csByNode []int32
	if len(f.CallSites) > 0 {
		csByNode = f.RACSByNode
	}

	inLoop := SlabMake[bool](f.TmpSlab, nBlocks)
	loopBlks := SlabCap[uint16](f.TmpSlab, min(nBlocks, 1024))
	exitBlks := SlabCap[uint16](f.TmpSlab, 32)
	exitSeen := SlabMake[uint32](f.TmpSlab, nBlocks)
	var exitEpoch uint32

	loopLive := SlabMake[uint64](f.TmpSlab, words)
	invUseEpoch := SlabMake[uint32](f.TmpSlab, nOrigNodes)
	invUseCnt := SlabMakeNoZero[int32](f.TmpSlab, nOrigNodes)
	invUseList := SlabCap[uint16](f.TmpSlab, 64)
	exitPhiEpoch := SlabMake[uint32](f.TmpSlab, nOrigNodes)
	bodyIdxEpoch := SlabMake[uint32](f.TmpSlab, nOrigNodes)
	bodyIdxArr := SlabMakeNoZero[int32](f.TmpSlab, nOrigNodes)
	invRemapEpoch := SlabMake[uint32](f.TmpSlab, nOrigNodes)
	invRemapArr := SlabMakeNoZero[uint16](f.TmpSlab, nOrigNodes)
	var loopEpoch uint32

	isLiveInBlk := func(bid, v uint16) bool {
		if int(v) >= len(valToCross) {
			return false
		}
		c := valToCross[v]
		if c == NoVal {
			return false
		}
		return liveIn[int(bid)*words+int(c)/64]&(uint64(1)<<(uint(c)%64)) != 0
	}

	for _, lh := range lendHdrs {
		ri := lh.ri
		hdrID := lh.hdrID
		hdr := &f.Blocks[hdrID]
		var preID uint16 = NoBlock
		preCount := 0
		loopBlks = loopBlks[:0]
		inLoop[hdrID] = true
		loopBlks = SlabAppendOne(f.TmpSlab, loopBlks, hdrID)
		for _, p := range hdr.Preds {
			pr := rpoIdx[p]
			if pr < 0 {
				continue
			}
			if pr >= ri {
				if !inLoop[p] {
					inLoop[p] = true
					loopBlks = SlabAppendOne(f.TmpSlab, loopBlks, p)
				}
			} else {
				preID = p
				preCount++
			}
		}
		if len(loopBlks) < 1 {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			continue
		}
		for qi := 1; qi < len(loopBlks); qi++ {
			for _, p := range f.Blocks[loopBlks[qi]].Preds {
				if rpoIdx[p] >= 0 && !inLoop[p] {
					inLoop[p] = true
					loopBlks = SlabAppendOne(f.TmpSlab, loopBlks, p)
				}
			}
		}
		maxLoopBlks := 1024
		if len(loopBlks) > maxLoopBlks {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			continue
		}
		// Require single-entry reducible loop (no side entries).
		// Sub-loops disable live-through lending (OpSpillGap/OpReloadGap) but still
		// allow zero-cost free hole registers (owner == regOwnerNone)!
		okEntry := true
		hasSubLoop := false
		for _, bid := range loopBlks {
			if bid == hdrID {
				continue
			}
			if f.Blocks[bid].IsLoopHdr {
				hasSubLoop = true
			}
			for _, p := range f.Blocks[bid].Preds {
				if rpoIdx[p] >= 0 && !inLoop[p] {
					okEntry = false
					break
				}
			}
			if !okEntry {
				break
			}
		}
		if !okEntry {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			continue
		}
		if f.HasGCAlloc {
			hasGCSafepoint := false
			for _, bid := range loopBlks {
				for _, nid := range f.Blocks[bid].Nodes {
					nd := &f.Nodes[nid]
					if !nd.Dead && (nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc || nd.Op == OpCall || nd.Op == OpCallIndirect) {
						hasGCSafepoint = true
						break
					}
				}
				if hasGCSafepoint {
					break
				}
			}
			if hasGCSafepoint {
				for _, bid := range loopBlks {
					inLoop[bid] = false
				}
				continue
			}
		}

		// Collect ALL exit blocks; live-through lending requires single-predecessor
		// non-trapping exits and a unique jump preheader, whereas free hole registers
		// work with arbitrary exits and sub-loops.
		exitEpoch++
		exitBlks = exitBlks[:0]
		allExitsSinglePred := true
		addExit := func(s uint16) {
			if s == NoBlock || rpoIdx[s] < 0 || inLoop[s] {
				return
			}
			sb := &f.Blocks[s]
			if sb.Term == TermTrap {
				hasLiveNode := false
				for _, nid := range sb.Nodes {
					nd := &f.Nodes[nid]
					if !nd.Dead && !nd.Op.IsConst() && nd.Op != OpNop && nd.Op != OpUnreachable {
						hasLiveNode = true
						break
					}
				}
				if !hasLiveNode {
					return
				}
			}
			if len(sb.Preds) != 1 {
				allIn := len(sb.Preds) > 0
				for _, ep := range sb.Preds {
					if rpoIdx[ep] >= 0 && !inLoop[ep] {
						allIn = false
						break
					}
				}
				if !allIn {
					allExitsSinglePred = false
				}
			}
			if exitSeen[s] != exitEpoch {
				exitSeen[s] = exitEpoch
				exitBlks = SlabAppendOne(f.TmpSlab, exitBlks, s)
			}
		}
		for _, bid := range loopBlks {
			b := &f.Blocks[bid]
			switch b.Term {
			case TermJump:
				addExit(b.Succ0)
			case TermBranch:
				addExit(b.Succ0)
				addExit(b.Succ1)
			case TermBrTable:
				addExit(b.Succ0)
				for k := uint32(0); k < b.TableCount; k++ {
					addExit(f.TableTargets[b.TableStart+k])
				}
			}
		}
		canLendLiveThrough := allExitsSinglePred && len(exitBlks) > 0 &&
			preCount == 1 && preID != NoBlock && f.Blocks[preID].Term == TermJump &&
			hdr.LoopDepth >= 1 && f.NumGapSlots < 240 && len(f.Nodes) < MaxNodes-16
		_ = hasSubLoop

		// Quick check: are there any spilled candidates for this pass inside L?
		hasSpillInLoop := false
		if !invOnly {
			for _, pnid := range hdr.Phis {
				pnd := &f.Nodes[pnid]
				if !pnd.Dead && !(f.HasGCAlloc && pnd.IsGCRef) && pnd.PhysReg == RegNone && pnd.HomeSlot != NoSlot {
					hasSpillInLoop = true
					break
				}
			}
			if !hasSpillInLoop {
				for _, bid := range loopBlks {
					for _, nid := range f.Blocks[bid].Nodes {
						nd := &f.Nodes[nid]
						if !nd.Dead && !nd.Remat && !nd.Op.IsConst() && !(f.HasGCAlloc && nd.IsGCRef) && nd.PhysReg == RegNone && nd.HomeSlot != NoSlot && !(int(nid) < len(f.Fused) && f.Fused[nid]) {
							hasSpillInLoop = true
							break
						}
					}
					if hasSpillInLoop {
						break
					}
				}
			}
		}
		canLendInv := invOnly && preCount == 1 && preID != NoBlock && f.Blocks[preID].Term == TermJump &&
			len(f.Nodes) < MaxNodes-16
		loopEpoch++
		invUseList = invUseList[:0]
		if canLendInv {
			noteInvCand := func(v uint16) {
				if v == NoVal || int(v) >= nOrigNodes {
					return
				}
				vn := &f.Nodes[v]
				if vn.Dead || vn.Remat || vn.Op.IsConst() || vn.PhysReg != RegNone || vn.HomeSlot == NoSlot || inLoop[vn.Block] || (f.HasGCAlloc && vn.IsGCRef) {
					return
				}
				if invUseEpoch[v] != loopEpoch {
					invUseEpoch[v] = loopEpoch
					invUseCnt[v] = 1
					invUseList = SlabAppendOne(f.TmpSlab, invUseList, v)
				} else {
					invUseCnt[v]++
				}
			}
			for _, bid := range loopBlks {
				b := &f.Blocks[bid]
				if b.TermCond != NoVal {
					noteInvCand(b.TermCond)
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead || nd.Op.IsConst() {
						continue
					}
					f.forEachNodeUse(nd, noteInvCand)
				}
			}
		}
		if (invOnly && len(invUseList) == 0) || (!invOnly && !hasSpillInLoop) {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			continue
		}

		// Compute exit-Phi inputs (values read on exit edges before exitBlks execute).
		for _, ext := range exitBlks {
			for _, pnid := range f.Blocks[ext].Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				pd := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					inp := f.PhiInputs[pd.InStart+uint32(k)]
					if inp.Pred != NoBlock && inLoop[inp.Pred] && inp.Val != NoVal && int(inp.Val) < nOrigNodes {
						exitPhiEpoch[inp.Val] = loopEpoch
					}
				}
			}
		}

		isLiveOutOfLoop := func(v uint16) bool {
			if int(v) < nOrigNodes && exitPhiEpoch[v] == loopEpoch {
				return true
			}
			for _, ext := range exitBlks {
				if isLiveInBlk(ext, v) {
					return true
				}
			}
			return false
		}

		// Compute touched registers inside L, call clobbers, and spilled candidates.
		var touchedGP, touchedFP RegMask
		var callClobGP, callClobFP RegMask
		markValReg := func(v uint16, dstGP, dstFP *RegMask) {
			if v == NoVal || int(v) >= len(f.Nodes) {
				return
			}
			nd := &f.Nodes[v]
			if nd.PhysReg != RegNone {
				if (nd.Typ).IsFPBank() {
					*dstFP = dstFP.Add(nd.PhysReg)
				} else {
					*dstGP = dstGP.Add(nd.PhysReg)
				}
			} else if nd.Remat && !nd.Op.IsConst() && nd.Arg0 != NoVal && int(nd.Arg0) < len(f.Nodes) {
				if br := f.Nodes[nd.Arg0].PhysReg; br != RegNone {
					*dstGP = dstGP.Add(br)
				}
			}
		}

		// Track per-spilled-body-value last use position inside L.
		type bodyCand struct {
			v        uint16
			startPos int32
			endPos   int32
			isFloat  bool
		}
		loopMark := f.TmpSlab.Mark()
		spilledPhis := SlabCap[uint16](f.TmpSlab, 16)
		spilledBody := SlabCap[bodyCand](f.TmpSlab, 16)
		minLoopPos := int32(1 << 30)
		maxLoopPos := int32(0)

		for _, bid := range loopBlks {
			b := &f.Blocks[bid]
			if b.StartPos < minLoopPos {
				minLoopPos = b.StartPos
			}
			if b.EndPos > maxLoopPos {
				maxLoopPos = b.EndPos
			}
		}

		for _, pnid := range hdr.Phis {
			pnd := &f.Nodes[pnid]
			if pnd.Dead {
				continue
			}
			markValReg(pnid, &touchedGP, &touchedFP)
			if pnd.PhysReg == RegNone && pnd.HomeSlot != NoSlot && !(f.HasGCAlloc && pnd.IsGCRef) && !isLiveOutOfLoop(pnid) {
				// Do not break zero-cost bypass slot coalescing: if this header Phi
				// shares its spill slot with a spilled backedge merge Phi and is unused
				// in hdr, promoting only hPhi injects a store+reload on every bypass iter.
				skipBypassSlot := false
				pd := &f.Phis[pnd.Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					inp := f.PhiInputs[pd.InStart+uint32(k)]
					if inp.Pred != NoBlock && rpoIdx[inp.Pred] >= ri && inp.Val != NoVal && inp.Val != pnid && int(inp.Val) < len(f.Nodes) {
						mn := &f.Nodes[inp.Val]
						if mn.Op == OpPhi && mn.PhysReg == RegNone && mn.HomeSlot == pnd.HomeSlot {
							usedInHdr := hdr.TermCond == pnid
							if !usedInHdr {
								for _, hnid := range hdr.Nodes {
									hn := &f.Nodes[hnid]
									if !hn.Dead {
										f.forEachNodeUse(hn, func(v uint16) {
											if v == pnid {
												usedInHdr = true
											}
										})
									}
									if usedInHdr {
										break
									}
								}
							}
							if !usedInHdr {
								skipBypassSlot = true
								break
							}
						}
					}
				}
				if !skipBypassSlot {
					spilledPhis = SlabAppendOne(f.TmpSlab, spilledPhis, pnid)
				}
			}
		}
		for _, bid := range loopBlks {
			b := &f.Blocks[bid]
			for _, pnid := range b.Phis {
				if !f.Nodes[pnid].Dead {
					markValReg(pnid, &touchedGP, &touchedFP)
				}
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				markValReg(nid, &touchedGP, &touchedFP)
				if !nd.Remat && !nd.Op.IsConst() && nd.Op != OpSpillGap && nd.Op != OpReloadGap &&
					!(f.HasGCAlloc && nd.IsGCRef) &&
					nd.PhysReg == RegNone && nd.HomeSlot != NoSlot &&
					!(int(nid) < len(f.Fused) && f.Fused[nid]) && !isLiveOutOfLoop(nid) {
					if int(nid) < nOrigNodes {
						bodyIdxEpoch[nid] = loopEpoch
						bodyIdxArr[nid] = int32(len(spilledBody))
					}
					spilledBody = SlabAppendOne(f.TmpSlab, spilledBody, bodyCand{
						v:        nid,
						startPos: nd.Pos,
						endPos:   nd.Pos,
						isFloat:  (nd.Typ).IsFPBank(),
					})
				}
				if nd.Op == OpMemCopy || nd.Op == OpMemFill || nd.Op == OpMemGrow {
					for _, r := range gpCallerRegs {
						callClobGP = callClobGP.Add(r)
					}
					for _, r := range fpCallerRegs {
						callClobFP = callClobFP.Add(r)
					}
				} else if nd.Op == OpCall || nd.Op == OpCallIndirect {
					ci := -1
					if int(nid) < len(csByNode) {
						ci = int(csByNode[nid]) - 1
					}
					if ci >= 0 {
						callClobGP |= f.CallSites[ci].ClobGP
						callClobFP |= f.CallSites[ci].ClobFP
					} else {
						callClobGP = ^RegMask(0)
						callClobFP = ^RegMask(0)
					}
				}
			}
		}

		type invCand struct {
			v       uint16
			uses    int
			isFloat bool
		}
		spilledInv := SlabCap[invCand](f.TmpSlab, len(invUseList))
		for _, v := range invUseList {
			spilledInv = append(spilledInv, invCand{v: v, uses: int(invUseCnt[v]), isFloat: (f.Nodes[v].Typ).IsFPBank()})
		}
		sortInPlace(len(spilledInv), func(i, j int) bool {
			if spilledInv[i].uses != spilledInv[j].uses {
				return spilledInv[i].uses > spilledInv[j].uses
			}
			return spilledInv[i].v < spilledInv[j].v
		}, func(i, j int) { spilledInv[i], spilledInv[j] = spilledInv[j], spilledInv[i] })

		if len(spilledPhis) == 0 && len(spilledBody) == 0 && len(spilledInv) == 0 {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			f.TmpSlab.Rewind(loopMark)
			continue
		}

		// Record all operand uses inside L (for touchedGP/FP and bodyCand endPos).
		noteUse := func(useBlk uint16, usePos int32, v uint16, crossBlockOnly bool) {
			if v == NoVal || int(v) >= len(f.Nodes) {
				return
			}
			markValReg(v, &touchedGP, &touchedFP)
			if int(v) < nOrigNodes && bodyIdxEpoch[v] == loopEpoch {
				bc := &spilledBody[bodyIdxArr[v]]
				if crossBlockOnly || f.Nodes[v].Block != useBlk {
					bc.startPos = minLoopPos
					bc.endPos = maxLoopPos
				} else if usePos > bc.endPos {
					bc.endPos = usePos
				}
			}
		}
		for _, bid := range loopBlks {
			b := &f.Blocks[bid]
			if b.TermCond != NoVal {
				noteUse(bid, b.EndPos, b.TermCond, false)
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				uPos := nd.Pos
				if int(nid) < len(f.Fused) && f.Fused[nid] {
					uPos = b.EndPos
				}
				f.forEachNodeUse(nd, func(v uint16) { noteUse(bid, uPos, v, false) })
			}
			// Mark Phi inputs on backedges / internal edges.
			for _, pnid := range b.Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				pd := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					inp := f.PhiInputs[pd.InStart+uint32(k)]
					if inp.Pred != NoBlock && inLoop[inp.Pred] {
						noteUse(inp.Pred, f.Blocks[inp.Pred].EndPos, inp.Val, true)
					}
				}
			}
		}

		// Map each register to its unique live-through owner across loopLive.
		for w := 0; w < words; w++ {
			loopLive[w] = 0
		}
		for _, bid := range loopBlks {
			bo := int(bid) * words
			for w := 0; w < words; w++ {
				loopLive[w] |= liveIn[bo+w] | liveOut[bo+w]
			}
		}
		const regOwnerNone = uint16(0xFFFF)
		const regOwnerConflict = uint16(0xFFFE)
		var gpOwner, fpOwner [32]uint16
		for i := range gpOwner {
			gpOwner[i] = regOwnerNone
			fpOwner[i] = regOwnerNone
		}
		for w := 0; w < words; w++ {
			for m := loopLive[w]; m != 0; m &= m - 1 {
				u := crossToVal[w*64+bits.TrailingZeros64(m)]
				if int(u) >= len(f.Nodes) {
					continue
				}
				und := &f.Nodes[u]
				if und.PhysReg != RegNone && int(und.PhysReg) < 32 {
					arr := &gpOwner
					if (und.Typ).IsFPBank() {
						arr = &fpOwner
					}
					if f.HasGCAlloc && und.IsGCRef {
						arr[und.PhysReg] = regOwnerConflict
					} else if arr[und.PhysReg] == regOwnerNone {
						arr[und.PhysReg] = u
					} else if arr[und.PhysReg] != u {
						arr[und.PhysReg] = regOwnerConflict
					}
				} else if und.Remat && !und.Op.IsConst() && und.Arg0 != NoVal && int(und.Arg0) < len(f.Nodes) {
					if br := f.Nodes[und.Arg0].PhysReg; br != RegNone && int(br) < 32 {
						gpOwner[br] = regOwnerConflict
					}
				}
			}
		}
		// Mark registers read on loop-entry Phi edges as touched so free hole
		// registers never collide with entry-edge Phi sources.
		for _, pnid := range hdr.Phis {
			if f.Nodes[pnid].Dead {
				continue
			}
			pd := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred != NoBlock && !inLoop[inp.Pred] {
					markValReg(inp.Val, &touchedGP, &touchedFP)
				}
			}
		}

		type lendCand struct {
			r     Reg
			owner uint16 // regOwnerNone if completely free!
		}
		var gpLendBuf, fpLendBuf [32]lendCand
		gpLend := gpLendBuf[:0]
		fpLend := fpLendBuf[:0]
		var loopLentGP, loopLentFP RegMask
		for _, bid := range loopBlks {
			loopLentGP |= lentBlkGP[bid]
			loopLentFP |= lentBlkFP[bid]
		}
		collectLend := func(pool []Reg, touched, clob, lent RegMask, owners *[32]uint16, out *[]lendCand) {
			for _, r := range pool {
				if touched.Has(r) || clob.Has(r) || lent.Has(r) || int(r) >= 32 {
					continue
				}
				u := owners[r]
				if u == regOwnerConflict {
					continue
				}
				if u != regOwnerNone {
					if !canLendLiveThrough {
						continue
					}
					und := &f.Nodes[u]
					if inLoop[und.Block] || und.Remat || und.Op.IsConst() || (int(u) < nOrigNodes && exitPhiEpoch[u] == loopEpoch) || !isLiveInBlk(hdrID, u) {
						continue
					}
				}
				*out = append(*out, lendCand{r: r, owner: u})
			}
		}
		// Prefer completely free registers first, then lent live-through registers.
		collectLend(gpCallerRegs, touchedGP, callClobGP, loopLentGP, &gpOwner, &gpLend)
		collectLend(csGP, touchedGP, callClobGP, loopLentGP, &gpOwner, &gpLend)
		collectLend(fpCallerRegs, touchedFP, callClobFP, loopLentFP, &fpOwner, &fpLend)
		collectLend(csFP, touchedFP, callClobFP, loopLentFP, &fpOwner, &fpLend)
		sortLend := func(s []lendCand) {
			for i := 1; i < len(s); i++ {
				x := s[i]
				xf := x.owner == regOwnerNone
				j := i - 1
				for j >= 0 {
					yf := s[j].owner == regOwnerNone
					if (xf && !yf) || (xf == yf && x.r < s[j].r) {
						s[j+1] = s[j]
						j--
					} else {
						break
					}
				}
				s[j+1] = x
			}
		}
		sortLend(gpLend)
		sortLend(fpLend)

		if len(gpLend) == 0 && len(fpLend) == 0 {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			f.TmpSlab.Rewind(loopMark)
			continue
		}

		sortInPlace(len(spilledBody), func(i, j int) bool {
			if spilledBody[i].startPos != spilledBody[j].startPos {
				return spilledBody[i].startPos < spilledBody[j].startPos
			}
			return spilledBody[i].endPos < spilledBody[j].endPos
		}, func(i, j int) { spilledBody[i], spilledBody[j] = spilledBody[j], spilledBody[i] })
		bodyAssigned := SlabMake[bool](f.TmpSlab, len(spilledBody))
		phiAssigned := SlabMake[bool](f.TmpSlab, len(spilledPhis))
		invAssigned := SlabMake[bool](f.TmpSlab, len(spilledInv))
		invRemappedAny := false

		applyBank := func(isFloat bool, cands []lendCand, csMask RegMask) {
			for _, lc := range cands {
				if lc.owner != regOwnerNone && (f.NumGapSlots >= 240 || len(f.Nodes)+2+len(exitBlks) >= MaxNodes) {
					break
				}
				// First try assigning a spilled header Phi of this bank.
				assignedAny := false
				promotedInvVal := uint16(NoVal)
				if !invOnly {
					for pi, pnid := range spilledPhis {
						if !phiAssigned[pi] && (f.Nodes[pnid].Typ).IsFPBank() == isFloat && !(f.HasGCAlloc && callClobGP != 0 && f.Nodes[pnid].IsGCRef) {
							phiAssigned[pi] = true
							f.Nodes[pnid].PhysReg = lc.r
							f.Nodes[pnid].HomeSlot = NoSlot
							assignedAny = true
							promotedPhi = true
							break
						}
					}
					// Otherwise pack non-overlapping spilled body nodes into lc.r.
					if !assignedAny {
						lastEnd := int32(-1)
						for bi, bc := range spilledBody {
							if bodyAssigned[bi] || bc.isFloat != isFloat || (f.HasGCAlloc && callClobGP != 0 && f.Nodes[bc.v].IsGCRef) {
								continue
							}
							if bc.startPos > lastEnd {
								bodyAssigned[bi] = true
								f.Nodes[bc.v].PhysReg = lc.r
								f.Nodes[bc.v].HomeSlot = NoSlot
								lastEnd = bc.endPos
								assignedAny = true
							}
						}
					}
				}
				if !assignedAny && canLendInv && len(f.Nodes)+2+len(exitBlks) < MaxNodes {
					for ii, ic := range spilledInv {
						if invAssigned[ii] || ic.isFloat != isFloat {
							continue
						}
						invAssigned[ii] = true
						promotedInvVal = ic.v
						assignedAny = true
						break
					}
				}
				if !assignedAny {
					continue
				}
				for _, bid := range loopBlks {
					if isFloat {
						lentBlkFP[bid] = lentBlkFP[bid].Add(lc.r)
					} else {
						lentBlkGP[bid] = lentBlkGP[bid].Add(lc.r)
					}
				}
				if preID != NoBlock && int(preID) < len(lentBlkGP) {
					if isFloat {
						lentBlkFP[preID] = lentBlkFP[preID].Add(lc.r)
					} else {
						lentBlkGP[preID] = lentBlkGP[preID].Add(lc.r)
					}
				}
				for _, ext := range exitBlks {
					if int(ext) < len(lentBlkGP) {
						if isFloat {
							lentBlkFP[ext] = lentBlkFP[ext].Add(lc.r)
						} else {
							lentBlkGP[ext] = lentBlkGP[ext].Add(lc.r)
						}
					}
				}
				if csMask.Has(lc.r) {
					if isFloat {
						f.UsedCSFP = f.UsedCSFP.Add(lc.r)
					} else {
						f.UsedCSGP = f.UsedCSGP.Add(lc.r)
					}
				}
				if lc.owner != regOwnerNone {
					gapSlot := uint32(f.NumGapSlots)
					f.NumGapSlots++
					uTyp := f.Nodes[lc.owner].Typ
					// Append OpSpillGap(u, gapSlot) at end of preID.
					spID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op:       OpSpillGap,
							Typ:      uTyp,
							Block:    preID,
							Arg0:     lc.owner,
							Arg1:     NoVal,
							Arg2:     NoVal,
							Imm32:    gapSlot,
							PhysReg:  RegNone,
							HomeSlot: NoSlot,
							Pos:      f.Blocks[preID].EndPos,
						})
					if len(f.Fused) > 0 {
						f.Fused = SlabAppendOne(f.Slab, f.Fused, false)
					}
					if len(f.RAUseCount) > 0 {
						f.RAUseCount = SlabAppendOne(f.Slab, f.RAUseCount, 0)
					}
					f.Blocks[preID].Nodes = SlabAppendOne(f.Slab,

						f.Blocks[preID].Nodes, spID)
					// Prepend OpReloadGap(gapSlot -> lc.r) at start of each exit block where lc.owner is live.
					for _, ext := range exitBlks {
						if !isLiveInBlk(ext, lc.owner) {
							continue
						}
						rlID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op:       OpReloadGap,
								Typ:      uTyp,
								Block:    ext,
								Arg0:     NoVal,
								Arg1:     NoVal,
								Arg2:     NoVal,
								Imm32:    gapSlot,
								PhysReg:  lc.r,
								HomeSlot: NoSlot,
								Pos:      f.Blocks[ext].StartPos,
							})
						if len(f.Fused) > 0 {
							f.Fused = SlabAppendOne(f.Slab, f.Fused, false)
						}
						if len(f.RAUseCount) > 0 {
							f.RAUseCount = SlabAppendOne(f.Slab, f.RAUseCount, 0)
						}
						eb := &f.Blocks[ext]
						eb.Nodes = SlabAppendOne(f.Slab,

							eb.Nodes, 0)
						copy(eb.Nodes[1:], eb.Nodes[:len(eb.Nodes)-1])
						eb.Nodes[0] = rlID
					}
				}
				if promotedInvVal != NoVal {
					copyID := uint16(len(f.Nodes))
					vTyp := f.Nodes[promotedInvVal].Typ
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op:       OpCopy,
							Typ:      vTyp,
							Block:    preID,
							Arg0:     promotedInvVal,
							Arg1:     NoVal,
							Arg2:     NoVal,
							PhysReg:  lc.r,
							HomeSlot: NoSlot,
							Pos:      f.Blocks[preID].EndPos,
						})
					if len(f.Fused) > 0 {
						f.Fused = SlabAppendOne(f.Slab, f.Fused, false)
					}
					if len(f.RAUseCount) > 0 {
						f.RAUseCount = SlabAppendOne(f.Slab, f.RAUseCount, 2)
					}
					f.Blocks[preID].Nodes = SlabAppendOne(f.Slab,

						f.Blocks[preID].Nodes, copyID)
					if int(promotedInvVal) < nOrigNodes {
						invRemapEpoch[promotedInvVal] = loopEpoch
						invRemapArr[promotedInvVal] = copyID
						invRemappedAny = true
					}
				}
			}
		}
		applyBank(false, gpLend, calleeSavedGP)
		applyBank(true, fpLend, calleeSavedFP)

		if invRemappedAny {
			subVal := func(v uint16) uint16 {
				if int(v) < nOrigNodes && invRemapEpoch[v] == loopEpoch {
					return invRemapArr[v]
				}
				return v
			}
			for _, bid := range loopBlks {
				b := &f.Blocks[bid]
				if b.TermCond != NoVal {
					b.TermCond = subVal(b.TermCond)
				}
				for _, pnid := range b.Phis {
					if f.Nodes[pnid].Dead {
						continue
					}
					pd := &f.Phis[f.Nodes[pnid].Arg0]
					for k := uint16(0); k < pd.InCount; k++ {
						inp := &f.PhiInputs[pd.InStart+uint32(k)]
						if inp.Pred != NoBlock && inLoop[inp.Pred] {
							inp.Val = subVal(inp.Val)
						}
					}
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead || nd.Op.IsConst() {
						continue
					}
					f.RemapNodeArgs(nd, subVal)
				}
			}
		}

		for _, bid := range loopBlks {
			inLoop[bid] = false
		}
		f.TmpSlab.Rewind(loopMark)
	}
	return promotedPhi
}

// elimRedundantZeroExt eliminates OpI64ExtendI32U(x) when x is already
// architecturally zero-extended to 64 bits on ARM64 (32-bit loads and 32-bit
// W-register ALU/compare/conversion ops). Eliminates redundant `mov w, w`
// instructions and halves GP register pressure when both x and zext(x) are live.

func (zc *zColdFunc) computeLoopLiveMasks() {
	f := zc.Func
	if !f.HasAnyLoop {
		return
	}
	type loopSpan struct {
		bi       uint16
		startPos int32
		endPos   int32
		lgp      RegMask
		lfp      RegMask
		entryFP  RegMask
	}
	var loopsBuf [32]loopSpan
	loops := loopsBuf[:0]
	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		b.LoopLiveGP = 0
		b.LoopLiveFP = 0
		b.LoopEntryFP = 0
		if !b.IsLoopHdr {
			continue
		}
		startPos := b.StartPos
		endPos := b.EndPos
		for _, p := range b.Preds {
			if int(p) >= len(f.Blocks) {
				continue
			}
			pb := &f.Blocks[p]
			if pb.StartPos >= b.StartPos && pb.EndPos > endPos {
				endPos = pb.EndPos
			}
		}
		loops = append(loops, loopSpan{bi: uint16(bi), startPos: startPos, endPos: endPos})
	}
	if len(loops) == 0 {
		return
	}
	// Sort loops by startPos (insertion sort; usually already nearly sorted by block/RPO order).
	for i := 1; i < len(loops); i++ {
		cur := loops[i]
		j := i - 1
		for j >= 0 && loops[j].startPos > cur.startPos {
			loops[j+1] = loops[j]
			j--
		}
		loops[j+1] = cur
	}
	// Precompute prefix max endPos so interval overlap search skips non-overlapping prefixes.
	var maxEndBuf [32]int32
	var prefixMaxEnd []int32
	if len(loops) <= len(maxEndBuf) {
		prefixMaxEnd = maxEndBuf[:len(loops)]
	} else {
		prefixMaxEnd = make([]int32, len(loops))
	}
	var runMax int32
	for i := range loops {
		if loops[i].endPos > runMax {
			runMax = loops[i].endPos
		}
		prefixMaxEnd[i] = runMax
	}

	var maxIvVal uint16
	for idx := range f.Intervals {
		if f.Intervals[idx].Val > maxIvVal {
			maxIvVal = f.Intervals[idx].Val
		}
	}
	nodeMasks := func(nid uint16) (gp, fp, efp RegMask, ok bool) {
		if int(nid) >= len(f.Nodes) {
			return 0, 0, 0, false
		}
		nd := &f.Nodes[nid]
		if nd.Dead {
			return 0, 0, 0, false
		}
		if nd.PhysReg != RegNone {
			if nd.Typ.IsFPBank() {
				fp = fp.Add(nd.PhysReg)
				efp = efp.Add(nd.PhysReg)
			} else {
				gp = gp.Add(nd.PhysReg)
			}
		}
		if int(nid) < len(f.AltHomes) {
			ah := f.AltHomes[nid]
			if ah.Kind != AltNone {
				if ah.Kind == AltHi32 {
					gp = gp.Add(ah.Reg)
				} else {
					fp = fp.Add(ah.Reg)
					efp = efp.Add(ah.Reg)
				}
			}
		}
		return gp, fp, efp, (gp | fp | efp) != 0
	}

	// Single scan over f.Intervals.
	for idx := range f.Intervals {
		iv := &f.Intervals[idx]
		if iv.Start > runMax {
			continue
		}
		gp, fp, efp, ok := nodeMasks(iv.Val)
		if !ok {
			continue
		}
		vnd := &f.Nodes[iv.Val]
		alwaysEntry := vnd.Op == OpPhi || vnd.Pos == 0
		lo, hi := 0, len(loops)
		for lo < hi {
			mid := (lo + hi) >> 1
			if prefixMaxEnd[mid] < iv.Start {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		for li := lo; li < len(loops); li++ {
			lp := &loops[li]
			if lp.startPos > iv.End {
				break
			}
			if lp.endPos >= iv.Start {
				lp.lgp |= gp
				lp.lfp |= fp
				if alwaysEntry || vnd.Block != lp.bi {
					lp.entryFP |= efp
				}
			}
		}
	}

	// Single scan over f.Nodes.
	var globalGP, globalFP, globalEntryFP RegMask
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead || nd.Op.IsConst() {
			continue
		}
		gp, fp, efp, ok := nodeMasks(uint16(i))
		if !ok {
			continue
		}
		if nd.Pos == 0 || nd.Op == OpPhi {
			globalGP |= gp
			globalFP |= fp
			globalEntryFP |= efp
			continue
		}
		if uint16(i) > maxIvVal {
			globalGP |= gp
			globalFP |= fp
			if efp != 0 {
				for li := range loops {
					if nd.Block != loops[li].bi {
						loops[li].entryFP |= efp
					}
				}
			}
			continue
		}
		if nd.Pos > runMax {
			continue
		}
		// Binary search first loop with prefixMaxEnd >= nd.pos, then scan while startPos <= nd.pos.
		lo, hi := 0, len(loops)
		for lo < hi {
			mid := (lo + hi) >> 1
			if prefixMaxEnd[mid] < nd.Pos {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		for li := lo; li < len(loops); li++ {
			lp := &loops[li]
			if lp.startPos > nd.Pos {
				break
			}
			if lp.endPos >= nd.Pos {
				lp.lgp |= gp
				lp.lfp |= fp
				if nd.Block != lp.bi {
					lp.entryFP |= efp
				}
			}
		}
	}
	for li := range loops {
		lp := &loops[li]
		b := &f.Blocks[lp.bi]
		b.LoopLiveGP = lp.lgp | globalGP
		b.LoopLiveFP = lp.lfp | globalFP
		b.LoopEntryFP = lp.entryFP | globalEntryFP
	}
}
