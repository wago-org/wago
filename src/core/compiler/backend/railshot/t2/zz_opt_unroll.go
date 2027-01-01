// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !(tinygo && wago_lean)

package t2

import (
	"math/bits"
)

type zColdFunc struct{ *Func }

type smallInnerLoop struct {
	hdrID, b1ID, latchID, e0ID, e1ID uint16
	hSuccIsB1, latchSucc0Back        bool
}

func (lp smallInnerLoop) contains(bid uint16) bool {
	return bid == lp.hdrID || (lp.b1ID != NoBlock && bid == lp.b1ID)
}

type loopUnrollPhi struct {
	phiID   uint16
	backVal uint16
}

type loopExitPhiPlan struct {
	origVal  uint16
	exitBlk  uint16
	origPred uint16
	inputs   []PhiInput
	newPhiID uint16
}

type loopExistPhiPatch struct {
	phiNID   uint16
	origVal  uint16
	origPred uint16
	isE1     bool
	inputs   []PhiInput
}

func (f *zColdFunc) buildRPOIndex() ([]int, []uint16) {
	rpoIdx := SlabMakeNoZero[int](f.TmpSlab, len(f.Blocks))
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}
	rpoSnap := SlabMakeNoZero[uint16](f.TmpSlab, len(f.RPO))
	copy(rpoSnap, f.RPO)
	return rpoIdx, rpoSnap
}

// matchSmallInnerLoop matches a 1-block [H] or 2-block [H, B1] natural inner loop
// with a unique latch backedge and strictly forward entry predecessors.
func (f *zColdFunc) matchSmallInnerLoop(hdrID uint16, maxPhis int, rpoIdx []int) (smallInnerLoop, bool) {
	var lp smallInnerLoop
	if int(hdrID) >= len(f.Blocks) {
		return lp, false
	}
	hdr := &f.Blocks[hdrID]
	if !hdr.IsLoopHdr || hdr.Term != TermBranch || hdr.TermCond == NoVal ||
		hdr.Succ0 == NoBlock || hdr.Succ1 == NoBlock || hdr.Succ0 == hdr.Succ1 ||
		len(hdr.Phis) == 0 || len(hdr.Phis) > maxPhis {
		return lp, false
	}
	lp = smallInnerLoop{
		hdrID: hdrID, b1ID: NoBlock, latchID: NoBlock,
		e0ID: NoBlock, e1ID: NoBlock,
	}
	if hdr.Succ0 == hdrID || hdr.Succ1 == hdrID {
		lp.latchID = hdrID
		if hdr.Succ0 == hdrID {
			lp.latchSucc0Back, lp.e1ID = true, hdr.Succ1
		} else {
			lp.e1ID = hdr.Succ0
		}
	} else {
		tryB1 := func(cand, other uint16, isSucc0 bool) bool {
			cb := &f.Blocks[cand]
			if cand == hdrID || cb.IsLoopHdr || cb.LoopDepth != hdr.LoopDepth || len(cb.Phis) != 0 ||
				len(cb.Preds) != 1 || cb.Preds[0] != hdrID || cb.Term != TermBranch || cb.TermCond == NoVal ||
				cb.Succ0 == NoBlock || cb.Succ1 == NoBlock || cb.Succ0 == cb.Succ1 {
				return false
			}
			if cb.Succ0 == hdrID && cb.Succ1 != hdrID && cb.Succ1 != cand && cb.Succ1 != other {
				lp.b1ID, lp.latchID, lp.hSuccIsB1, lp.e0ID, lp.e1ID, lp.latchSucc0Back = cand, cand, isSucc0, other, cb.Succ1, true
				return true
			}
			if cb.Succ1 == hdrID && cb.Succ0 != hdrID && cb.Succ0 != cand && cb.Succ0 != other {
				lp.b1ID, lp.latchID, lp.hSuccIsB1, lp.e0ID, lp.e1ID, lp.latchSucc0Back = cand, cand, isSucc0, other, cb.Succ0, false
				return true
			}
			return false
		}
		if !tryB1(hdr.Succ0, hdr.Succ1, true) && !tryB1(hdr.Succ1, hdr.Succ0, false) {
			return lp, false
		}
	}
	if lp.latchID == NoBlock || lp.e1ID == NoBlock {
		return lp, false
	}
	backPreds, entryPreds := 0, 0
	for _, p := range hdr.Preds {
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

func (f *zColdFunc) collectLoopHeaderPhis(hdrID, latchID uint16) ([]loopUnrollPhi, bool) {
	hdr := &f.Blocks[hdrID]
	phis := SlabCap[loopUnrollPhi](f.TmpSlab, len(hdr.Phis))
	for _, pnid := range hdr.Phis {
		if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
			continue
		}
		p := &f.Phis[f.Nodes[pnid].Arg0]
		backV := NoVal
		for k := uint16(0); k < p.InCount; k++ {
			inp := f.PhiInputs[p.InStart+uint32(k)]
			if inp.Pred == latchID {
				backV = inp.Val
				break
			}
		}
		if backV == NoVal {
			return nil, false
		}
		phis = append(phis, loopUnrollPhi{phiID: pnid, backVal: backV})
	}
	return phis, len(phis) > 0
}

type loopDirectUse struct {
	val uint16
	blk uint16
}

type loopDirectUses struct {
	vals  []uint16
	pairs []loopDirectUse
}

func (d *loopDirectUses) hasVal(v uint16) bool {
	for _, dv := range d.vals {
		if dv == v {
			return true
		}
	}
	return false
}

func (d *loopDirectUses) hasBlk(v, blk uint16) bool {
	for _, p := range d.pairs {
		if p.val == v && p.blk == blk {
			return true
		}
	}
	return false
}

func (d *loopDirectUses) onlyBlk(v, blk uint16) bool {
	seen := false
	for _, p := range d.pairs {
		if p.val == v {
			if p.blk != blk {
				return false
			}
			seen = true
		}
	}
	return seen
}

func (f *zColdFunc) collectLoopDirectUses(lp smallInnerLoop, isInLoopDef func(uint16) bool) loopDirectUses {
	return f.collectLoopDirectUsesInBlks(lp, isInLoopDef, f.RPO)
}

func (f *zColdFunc) collectLoopDirectUsesInBlks(lp smallInnerLoop, isInLoopDef func(uint16) bool, blks []uint16) loopDirectUses {
	var res loopDirectUses
	addDirectUse := func(v, useBlk uint16) {
		if !isInLoopDef(v) {
			return
		}
		if res.vals == nil {
			res.vals = SlabCap[uint16](f.TmpSlab, 8)
			res.pairs = SlabCap[loopDirectUse](f.TmpSlab, 16)
		}
		foundVal := false
		for _, dv := range res.vals {
			if dv == v {
				foundVal = true
				break
			}
		}
		if !foundVal {
			res.vals = SlabAppendOne(f.TmpSlab, res.vals, v)
		}
		for _, p := range res.pairs {
			if p.val == v && p.blk == useBlk {
				return
			}
		}
		res.pairs = SlabAppendOne(f.TmpSlab, res.pairs, loopDirectUse{val: v, blk: useBlk})
	}
	for _, bid := range blks {
		if lp.contains(bid) {
			continue
		}
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			addDirectUse(b.TermCond, bid)
		}
		for _, pnid := range b.Phis {
			if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				inp := f.PhiInputs[p.InStart+uint32(k)]
				if !isInLoopDef(inp.Val) {
					continue
				}
				if (bid == lp.e1ID && inp.Pred == lp.latchID) || (lp.e0ID != NoBlock && bid == lp.e0ID && inp.Pred == lp.hdrID) {
					continue
				}
				addDirectUse(inp.Val, inp.Pred)
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.forEachNodeUse(nd, func(v uint16) { addDirectUse(v, bid) })
		}
	}
	return res
}

func (f *zColdFunc) collectLoopExistPhiPatches(lp smallInnerLoop) []loopExistPhiPatch {
	var patches []loopExistPhiPatch
	collect := func(exitBlk, origPred uint16, isE1 bool) {
		if exitBlk == NoBlock {
			return
		}
		for _, pnid := range f.Blocks[exitBlk].Phis {
			if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				inp := f.PhiInputs[p.InStart+uint32(k)]
				if inp.Pred == origPred {
					if patches == nil {
						patches = SlabCap[loopExistPhiPatch](f.TmpSlab, 8)
					}
					patches = SlabAppendOne(f.TmpSlab, patches, loopExistPhiPatch{
						phiNID: pnid, origVal: inp.Val, origPred: origPred, isE1: isE1,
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

func (f *zColdFunc) finalizeUnrolledLoop(
	lp smallInnerLoop,
	lastLatch uint16,
	phis []loopUnrollPhi,
	curOf func(uint16) uint16,
	existPatches []loopExistPhiPatch,
	replaceOldE1 bool,
	newExitPhis []loopExitPhiPlan,
	clonedBlks []uint16,
) {
	f.finalizeUnrolledLoopInBlks(lp, lastLatch, phis, curOf, existPatches, replaceOldE1, newExitPhis, clonedBlks, f.RPO, nil)
}

func (f *zColdFunc) finalizeUnrolledLoopInBlks(
	lp smallInnerLoop,
	lastLatch uint16,
	phis []loopUnrollPhi,
	curOf func(uint16) uint16,
	existPatches []loopExistPhiPatch,
	replaceOldE1 bool,
	newExitPhis []loopExitPhiPlan,
	clonedBlks []uint16,
	rewriteBlks []uint16,
	outUses *irOutUseIndex,
) {
	hdr := &f.Blocks[lp.hdrID]
	for i, p := range hdr.Preds {
		if p == lp.latchID {
			hdr.Preds[i] = lastLatch
		}
	}
	for bi := range f.Blocks {
		le := f.Blocks[bi].LoopEndBlk
		if le == lp.latchID || (lp.b1ID != NoBlock && le == lp.hdrID) {
			f.Blocks[bi].LoopEndBlk = lastLatch
		}
	}
	for _, up := range phis {
		p := &f.Phis[f.Nodes[up.phiID].Arg0]
		for k := uint16(0); k < p.InCount; k++ {
			inp := &f.PhiInputs[p.InStart+uint32(k)]
			if inp.Pred == lp.latchID {
				inp.Pred = lastLatch
				inp.Val = curOf(up.backVal)
			}
		}
	}
	for _, ep := range existPatches {
		if len(ep.inputs) == 0 {
			continue
		}
		p := &f.Phis[f.Nodes[ep.phiNID].Arg0]
		newStart := uint32(len(f.PhiInputs))
		for k := uint16(0); k < p.InCount; k++ {
			inp := f.PhiInputs[p.InStart+uint32(k)]
			if replaceOldE1 && ep.isE1 && inp.Pred == lp.latchID {
				continue
			}
			f.PhiInputs = SlabAppendOne(f.Slab,

				f.PhiInputs, inp)
		}
		f.PhiInputs = SlabAppendSlice(f.Slab,

			f.PhiInputs, ep.inputs)
		p.InStart = newStart
		p.InCount = uint16(uint32(len(f.PhiInputs)) - newStart)
	}
	if len(newExitPhis) == 0 {
		return
	}
	for pi := range newExitPhis {
		np := &newExitPhis[pi]
		inStart := uint32(len(f.PhiInputs))
		f.PhiInputs = SlabAppendSlice(f.Slab,

			f.PhiInputs, np.inputs)
		phiIdx := uint16(len(f.Phis))
		phiNID := uint16(len(f.Nodes))
		f.Phis = SlabAppendOne(f.Slab,

			f.Phis, PhiDesc{
				ValID:   phiNID,
				Local:   0xFFFF,
				Typ:     f.Nodes[np.origVal].Typ,
				Block:   np.exitBlk,
				InStart: inStart,
				InCount: uint16(len(np.inputs)),
				InCap:   uint16(len(np.inputs)),
			})
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{
				Op: OpPhi, Typ: f.Nodes[np.origVal].Typ, Arg0: phiIdx, Block: np.exitBlk,
				PhysReg: RegNone, HomeSlot: NoSlot,
			})
		f.Blocks[np.exitBlk].Phis = SlabAppendOne(f.Slab,

			f.Blocks[np.exitBlk].Phis, phiNID)
		np.newPhiID = phiNID
	}
	isCloned := func(bid uint16) bool {
		for _, c := range clonedBlks {
			if c == bid {
				return true
			}
		}
		return false
	}
	lookupRewrite := func(v uint16) (uint16, bool) {
		for pi := range newExitPhis {
			if newExitPhis[pi].origVal == v {
				return newExitPhis[pi].newPhiID, true
			}
		}
		return v, false
	}
	for _, bid := range rewriteBlks {
		if lp.contains(bid) || isCloned(bid) {
			continue
		}
		subAndTrack := func(v uint16) uint16 {
			if nv, ok := lookupRewrite(v); ok {
				if outUses != nil {
					outUses.addExtra(nv, bid)
				}
				return nv
			}
			return v
		}
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			b.TermCond = subAndTrack(b.TermCond)
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.RemapNodeArgs(nd, subAndTrack)
		}
		for _, pnid := range b.Phis {
			if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				inp := &f.PhiInputs[p.InStart+uint32(k)]
				if lp.contains(inp.Pred) || isCloned(inp.Pred) {
					continue
				}
				inp.Val = subAndTrack(inp.Val)
			}
		}
	}
}

func evalConstIntOp(op Op, sub uint8, c0, c1 uint64, ok0, ok1 bool) (uint64, bool) {
	b2u := func(b bool) uint64 {
		if b {
			return 1
		}
		return 0
	}
	if ok0 {
		switch op {
		case OpI32WrapI64, OpI64ExtendI32U:
			return uint64(uint32(c0)), true
		case OpI64ExtendI32S:
			return uint64(int64(int32(c0))), true
		case OpI32Extend8S:
			return uint64(uint32(int32(int8(c0)))), true
		case OpI32Extend16S:
			return uint64(uint32(int32(int16(c0)))), true
		case OpI64Extend8S:
			return uint64(int64(int8(c0))), true
		case OpI64Extend16S:
			return uint64(int64(int16(c0))), true
		case OpI64Extend32S:
			return uint64(int64(int32(c0))), true
		case OpI32Eqz:
			return b2u(uint32(c0) == 0), true
		case OpI64Eqz:
			return b2u(c0 == 0), true
		}
	}
	if !ok0 || !ok1 {
		return 0, false
	}
	a32, b32 := uint32(c0), uint32(c1)
	switch op {
	case OpI32And:
		return uint64(a32 & b32), true
	case OpI64And:
		return c0 & c1, true
	case OpI32Or:
		return uint64(a32 | b32), true
	case OpI64Or:
		return c0 | c1, true
	case OpI32Xor:
		return uint64(a32 ^ b32), true
	case OpI64Xor:
		return c0 ^ c1, true
	case OpI32Add:
		return uint64(a32 + b32), true
	case OpI64Add:
		return c0 + c1, true
	case OpI32Sub:
		return uint64(a32 - b32), true
	case OpI64Sub:
		return c0 - c1, true
	case OpI32Mul:
		return uint64(a32 * b32), true
	case OpI64Mul:
		return c0 * c1, true
	case OpI32Umulh:
		if sub < 32 {
			return uint64(uint32((uint64(a32) * uint64(b32)) >> (32 + uint(sub)))), true
		}
		return 0, false
	case OpI32Smulh:
		if sub < 32 {
			return uint64(uint32(int32((int64(int32(a32)) * int64(int32(b32))) >> (32 + uint(sub))))), true
		}
		return 0, false
	case OpI64Umulh:
		if sub < 64 {
			hi, _ := bits.Mul64(c0, c1)
			return hi >> uint(sub), true
		}
		return 0, false
	case OpI64Smulh:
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
	case OpI32Shl:
		return uint64(a32 << (b32 & 31)), true
	case OpI32ShrU:
		return uint64(a32 >> (b32 & 31)), true
	case OpI32ShrS:
		return uint64(uint32(int32(a32) >> (b32 & 31))), true
	case OpI64Shl:
		return c0 << (c1 & 63), true
	case OpI64ShrU:
		return c0 >> (c1 & 63), true
	case OpI64ShrS:
		return uint64(int64(c0) >> (c1 & 63)), true
	case OpI32Eq:
		return b2u(a32 == b32), true
	case OpI32Ne:
		return b2u(a32 != b32), true
	case OpI32LtU:
		return b2u(a32 < b32), true
	case OpI32GtU:
		return b2u(a32 > b32), true
	case OpI32LeU:
		return b2u(a32 <= b32), true
	case OpI32GeU:
		return b2u(a32 >= b32), true
	case OpI32LtS:
		return b2u(int32(a32) < int32(b32)), true
	case OpI32GtS:
		return b2u(int32(a32) > int32(b32)), true
	case OpI32LeS:
		return b2u(int32(a32) <= int32(b32)), true
	case OpI32GeS:
		return b2u(int32(a32) >= int32(b32)), true
	case OpI64Eq:
		return b2u(c0 == c1), true
	case OpI64Ne:
		return b2u(c0 != c1), true
	case OpI64LtU:
		return b2u(c0 < c1), true
	case OpI64GtU:
		return b2u(c0 > c1), true
	case OpI64LeU:
		return b2u(c0 <= c1), true
	case OpI64GeU:
		return b2u(c0 >= c1), true
	case OpI64LtS:
		return b2u(int64(c0) < int64(c1)), true
	case OpI64GtS:
		return b2u(int64(c0) > int64(c1)), true
	case OpI64LeS:
		return b2u(int64(c0) <= int64(c1)), true
	case OpI64GeS:
		return b2u(int64(c0) >= int64(c1)), true
	}
	return 0, false
}

// unrollPredicatedBitScanLoops transforms tight natural inner Kernighan bit-scan
// loops (`while (mask) { idx = ctz(mask); mask &= mask-1; v = load[base+idx*sz]; ... }`)
// into predicated multi-bit groups (e.g. 2 groups of 3 bits = 1 exit branch per 3 bits).
// Soundness is proved purely by abstract constant-evaluation: if setting the loaded
// value `v = 0` makes every non-mask Phi update an identity (`phi + 0 == phi`) and
// makes the early-exit branch condition statically NOT-EXIT, and the load uses
// proved-safe scaled addressing (`[hBase, idx, uxtw #shift]`), then clamping
// `idx & 63` and masking `v = (mask != 0) ? v : 0` makes zero-mask lanes a bit-exact
// trap-free no-op — cutting unpredictable loop-exit branch mispredictions by ~4-5x.
//
//go:noinline
func (f *zColdFunc) unrollPredicatedBitScanLoops(groupSizes []int) bool {
	groups := len(groupSizes)
	totalBits := 0
	for _, gs := range groupSizes {
		if gs < 1 {
			return false
		}
		totalBits += gs
	}
	if groups < 1 || totalBits < 2 || totalBits > 8 || len(f.Blocks) < 2 || len(f.RPO) < 2 || len(f.Nodes) >= MaxNodes-256 {
		return false
	}
	nNodes := len(f.Nodes)
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	rpoIdx, rpoSnap := f.buildRPOIndex()
	changedAny := false

	for _, hdrID := range rpoSnap {
		lp, ok := f.matchSmallInnerLoop(hdrID, 4, rpoIdx)
		if !ok {
			continue
		}
		hdr := &f.Blocks[hdrID]
		// Require B1 (if present) to have no live non-const nodes besides its backedge compare.
		if lp.b1ID != NoBlock {
			b1OK := true
			for _, nid := range f.Blocks[lp.b1ID].Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() || nid == f.Blocks[lp.b1ID].TermCond {
					continue
				}
				b1OK = false
				break
			}
			if !b1OK {
				continue
			}
		}
		phis, okPhis := f.collectLoopHeaderPhis(hdrID, lp.latchID)
		if !okPhis || len(phis) > 3 {
			continue
		}

		// Identify Kernighan bit-scan mask Phi (i32 or i64):
		//   M_next = M & (M - 1)  OR  M ^ (M & (0 - M))
		// and latch loops iff M_next != 0.
		maskPhiIdx := -1
		var maskPhiID, maskNextID uint16 = NoVal, NoVal
		var maskIs64 bool
		for pi, up := range phis {
			mTyp := f.Nodes[up.phiID].Typ
			if (mTyp != MtI64 && mTyp != MtI32) || int(up.backVal) >= nNodes {
				continue
			}
			is64 := mTyp == MtI64
			bn := &f.Nodes[up.backVal]
			if bn.Dead || bn.Arg0 == NoVal || bn.Arg1 == NoVal {
				continue
			}
			andOp, xorOp, subOp, addOp, constOp := OpI32And, OpI32Xor, OpI32Sub, OpI32Add, OpConstI32
			neOp, eqOp, eqzOp := OpI32Ne, OpI32Eq, OpI32Eqz
			allOnes := uint64(^uint32(0))
			if is64 {
				andOp, xorOp, subOp, addOp, constOp = OpI64And, OpI64Xor, OpI64Sub, OpI64Add, OpConstI64
				neOp, eqOp, eqzOp = OpI64Ne, OpI64Eq, OpI64Eqz
				allOnes = ^uint64(0)
			}
			isConstEq := func(v uint16, want uint64) bool {
				if v == NoVal || int(v) >= nNodes || f.Nodes[v].Op != constOp {
					return false
				}
				if is64 {
					return f.Nodes[v].Imm64 == want
				}
				return uint32(f.Nodes[v].Imm64) == uint32(want)
			}
			isSub1 := func(v uint16) bool {
				if int(v) >= nNodes || f.Nodes[v].Dead {
					return false
				}
				sn := &f.Nodes[v]
				return (sn.Op == subOp && sn.Arg0 == up.phiID && isConstEq(sn.Arg1, 1)) ||
					(sn.Op == addOp && ((sn.Arg0 == up.phiID && isConstEq(sn.Arg1, allOnes)) || (sn.Arg1 == up.phiID && isConstEq(sn.Arg0, allOnes))))
			}
			isIsolateLSB := func(v uint16) bool {
				if int(v) >= nNodes || f.Nodes[v].Dead || f.Nodes[v].Op != andOp {
					return false
				}
				in := &f.Nodes[v]
				isNeg := func(nv uint16) bool {
					return int(nv) < nNodes && !f.Nodes[nv].Dead && f.Nodes[nv].Op == subOp && isConstEq(f.Nodes[nv].Arg0, 0) && f.Nodes[nv].Arg1 == up.phiID
				}
				return (in.Arg0 == up.phiID && isNeg(in.Arg1)) || (in.Arg1 == up.phiID && isNeg(in.Arg0))
			}
			matchedClear := (bn.Op == andOp && ((bn.Arg0 == up.phiID && isSub1(bn.Arg1)) || (bn.Arg1 == up.phiID && isSub1(bn.Arg0)))) ||
				(bn.Op == xorOp && ((bn.Arg0 == up.phiID && isIsolateLSB(bn.Arg1)) || (bn.Arg1 == up.phiID && isIsolateLSB(bn.Arg0))))
			if matchedClear {
				lb := &f.Blocks[lp.latchID]
				lcn := &f.Nodes[lb.TermCond]
				loopsNonZero := (!is64 && lb.TermCond == up.backVal && lp.latchSucc0Back) ||
					(lcn.Op == neOp && ((lcn.Arg0 == up.backVal && isConstEq(lcn.Arg1, 0)) || (lcn.Arg1 == up.backVal && isConstEq(lcn.Arg0, 0))) && lp.latchSucc0Back) ||
					(lcn.Op == eqzOp && lcn.Arg0 == up.backVal && !lp.latchSucc0Back) ||
					(lcn.Op == eqOp && ((lcn.Arg0 == up.backVal && isConstEq(lcn.Arg1, 0)) || (lcn.Arg1 == up.backVal && isConstEq(lcn.Arg0, 0))) && !lp.latchSucc0Back)
				if loopsNonZero {
					maskPhiIdx, maskPhiID, maskNextID, maskIs64 = pi, up.phiID, up.backVal, is64
					break
				}
			}
		}
		if maskPhiIdx < 0 {
			continue
		}

		// Inspect H body: call-free, store-free, <= 18 live non-const nodes, exactly 1 safe indexed load on ctz(maskPhi).
		liveBody, loadCount := 0, 0
		okBody := true
		var ldNID, ctzNID uint16 = NoVal, NoVal
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpLoad {
				loadCount++
				ldNID = nid
			} else if (!nd.Op.IsPure() && nd.Op != OpGlobalGet && nd.Op != OpMemSize) || nd.Op == OpParam || nd.Op == OpPhi {
				okBody = false
			}
			if !okBody || loadCount > 1 {
				okBody = false
				break
			}
			if !nd.Op.IsConst() {
				liveBody++
				if liveBody > 18 {
					okBody = false
					break
				}
			}
		}
		if !okBody || loadCount != 1 || ldNID == NoVal {
			continue
		}
		ldNd := &f.Nodes[ldNID]
		ldSz := MemSizeBytes(ldNd.Sub &^ MemFlagMask)
		reqFlags := MemConstBaseFlag | MemScaledIdxFlag
		if ldSz == 1 {
			reqFlags = MemConstBaseFlag
		}
		if (ldNd.Sub&reqFlags) != reqFlags || (ldNd.Typ != MtI32 && ldNd.Typ != MtI64) || ldNd.Imm32 != 0 {
			continue
		}
		idxV := ldNd.Arg0
		if f.Nodes[idxV].Op == OpI32WrapI64 && f.Nodes[idxV].Arg0 != NoVal {
			idxV = f.Nodes[idxV].Arg0
		}
		wantCtzOp := OpI32Ctz
		if maskIs64 {
			wantCtzOp = OpI64Ctz
		}
		if f.Nodes[idxV].Op != wantCtzOp || f.Nodes[idxV].Arg0 != maskPhiID {
			continue
		}
		ctzNID = idxV

		// Abstract constant-evaluation proof: substituting ldNID = 0 must make every
		// non-mask Phi update an identity and make H's early-exit branch NOT-EXIT.
		kVal := make(map[uint16]uint64, len(hdr.Nodes)+8)
		kOK := make(map[uint16]bool, len(hdr.Nodes)+8)
		sameAs := make(map[uint16]uint16, len(hdr.Nodes)+8)
		for _, up := range phis {
			sameAs[up.phiID] = up.phiID
		}
		kVal[ldNID], kOK[ldNID] = 0, true
		getConst := func(v uint16) (uint64, bool) {
			if v == NoVal || int(v) >= len(f.Nodes) {
				return 0, false
			}
			if kOK[v] {
				return kVal[v], true
			}
			if f.Nodes[v].Op == OpConstI32 || f.Nodes[v].Op == OpConstI64 {
				return f.Nodes[v].Imm64, true
			}
			return 0, false
		}
		getSame := func(v uint16) uint16 {
			if s, ok := sameAs[v]; ok {
				return s
			}
			return v
		}
		isZero := func(op Op, v uint64) bool {
			if op == OpI32And || op == OpI32Or || op == OpI32Xor || op == OpI32Add || op == OpI32Sub || op == OpI32Mul {
				return uint32(v) == 0
			}
			return v == 0
		}
		isOne := func(op Op, v uint64) bool {
			if op == OpI32Mul {
				return uint32(v) == 1
			}
			return v == 1
		}
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nid == ldNID || nd.Op.IsConst() {
				continue
			}
			c0, ok0 := getConst(nd.Arg0)
			c1, ok1 := getConst(nd.Arg1)
			if nd.Op == OpCopy {
				if ok0 {
					kVal[nid], kOK[nid] = c0, true
				} else {
					sameAs[nid] = getSame(nd.Arg0)
				}
				continue
			}
			if nd.Op == OpSelect {
				if cc, okC := getConst(nd.Arg2); okC {
					chosen := nd.Arg1
					if uint32(cc) != 0 {
						chosen = nd.Arg0
					}
					if cv, okV := getConst(chosen); okV {
						kVal[nid], kOK[nid] = cv, true
					} else {
						sameAs[nid] = getSame(chosen)
					}
				}
				continue
			}
			if val, ok := evalConstIntOp(nd.Op, nd.Sub, c0, c1, ok0, ok1); ok {
				kVal[nid], kOK[nid] = val, true
				continue
			}
			switch nd.Op {
			case OpI32And, OpI64And:
				if (ok0 && isZero(nd.Op, c0)) || (ok1 && isZero(nd.Op, c1)) {
					kVal[nid], kOK[nid] = 0, true
				}
			case OpI32Or, OpI64Or, OpI32Xor, OpI64Xor, OpI32Add, OpI64Add:
				if ok1 && isZero(nd.Op, c1) {
					sameAs[nid] = getSame(nd.Arg0)
				} else if ok0 && isZero(nd.Op, c0) {
					sameAs[nid] = getSame(nd.Arg1)
				}
			case OpI32Sub, OpI64Sub:
				if ok1 && isZero(nd.Op, c1) {
					sameAs[nid] = getSame(nd.Arg0)
				}
			case OpI32Mul, OpI64Mul:
				if (ok0 && isZero(nd.Op, c0)) || (ok1 && isZero(nd.Op, c1)) {
					kVal[nid], kOK[nid] = 0, true
				} else if ok1 && isOne(nd.Op, c1) {
					sameAs[nid] = getSame(nd.Arg0)
				} else if ok0 && isOne(nd.Op, c0) {
					sameAs[nid] = getSame(nd.Arg1)
				}
			}
		}
		proofOK := true
		for pi, up := range phis {
			if pi != maskPhiIdx && getSame(up.backVal) != up.phiID {
				proofOK = false
				break
			}
		}
		if proofOK && lp.b1ID != NoBlock {
			tcVal, okTC := getConst(hdr.TermCond)
			if !okTC || (lp.hSuccIsB1 && uint32(tcVal) == 0) || (!lp.hSuccIsB1 && uint32(tcVal) != 0) {
				proofOK = false
			}
		}
		if !proofOK {
			continue
		}

		// Verify escaping values outside L.
		inLoopDef := make(map[uint16]bool, len(phis)+len(hdr.Nodes)+4)
		for _, up := range phis {
			inLoopDef[up.phiID] = true
		}
		for _, nid := range hdr.Nodes {
			if !f.Nodes[nid].Dead && !f.Nodes[nid].Op.IsConst() {
				inLoopDef[nid] = true
			}
		}
		if lp.b1ID != NoBlock {
			for _, nid := range f.Blocks[lp.b1ID].Nodes {
				if !f.Nodes[nid].Dead {
					inLoopDef[nid] = true
				}
			}
		}
		directUseBlks := f.collectLoopDirectUses(lp, func(v uint16) bool { return inLoopDef[v] })
		var newExitPhis []loopExitPhiPlan
		okEscape := true
		for _, v := range directUseBlks.vals {
			if lp.e0ID != NoBlock && len(f.Blocks[lp.e0ID].Preds) == 1 && directUseBlks.onlyBlk(v, lp.e0ID) {
				inps := SlabCap[PhiInput](f.TmpSlab, totalBits+2)
				inps = append(inps, PhiInput{Pred: hdrID, Val: v})
				newExitPhis = append(newExitPhis, loopExitPhiPlan{
					origVal: v, exitBlk: lp.e0ID, origPred: hdrID,
					inputs: inps,
				})
			} else if len(f.Blocks[lp.e1ID].Preds) == 1 && directUseBlks.onlyBlk(v, lp.e1ID) {
				newExitPhis = append(newExitPhis, loopExitPhiPlan{
					origVal: v, exitBlk: lp.e1ID, origPred: lp.latchID,
				})
			} else {
				okEscape = false
				break
			}
		}
		if !okEscape {
			continue
		}
		if len(f.Nodes)+totalBits*(len(hdr.Nodes)+12)+len(newExitPhis)+32 >= MaxNodes ||
			len(f.Blocks)+totalBits+groups+4 >= MaxBlocks {
			continue
		}

		origHNodes := make([]uint16, len(f.Blocks[hdrID].Nodes))
		copy(origHNodes, f.Blocks[hdrID].Nodes)
		existPatches := f.collectLoopExistPhiPatches(lp)

		// Remove original latchID from E1.Preds (replaced by group-end latch blocks).
		eb := &f.Blocks[lp.e1ID]
		w := 0
		for _, p := range eb.Preds {
			if p != lp.latchID {
				eb.Preds[w] = p
				w++
			}
		}
		eb.Preds = eb.Preds[:w]

		addConst := func(op Op, typ MachineType, val uint64) uint16 {
			cid := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: op, Typ: typ, Imm64: val, Block: hdrID,
					PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
				})
			f.Blocks[hdrID].Nodes = SlabAppendOne(f.Slab,

				f.Blocks[hdrID].Nodes, cid)
			return cid
		}
		clampBits := uint64(31)
		maskNeOp := OpI32Ne
		c0Mask := addConst(OpConstI32, MtI32, 0)
		if maskIs64 {
			clampBits = 63
			maskNeOp = OpI64Ne
			c0Mask = addConst(OpConstI64, MtI64, 0)
		}
		cClamp := addConst(OpConstI32, MtI32, clampBits)
		ldTyp := f.Nodes[ldNID].Typ
		c0Ld := c0Mask
		if ldTyp == MtI64 && !maskIs64 {
			c0Ld = addConst(OpConstI64, MtI64, 0)
		} else if ldTyp != MtI64 && maskIs64 {
			c0Ld = addConst(OpConstI32, MtI32, 0)
		}

		curVal := make(map[uint16]uint16, len(inLoopDef))
		for v := range inLoopDef {
			curVal[v] = v
		}
		curOf := func(v uint16) uint16 {
			if nv, ok := curVal[v]; ok {
				return nv
			}
			return v
		}
		clonedBlks := SlabCap[uint16](f.TmpSlab, totalBits+groups)
		prevBlk := hdrID
		prevWasLatch := false
		var lastLatch uint16

		for g := 0; g < groups; g++ {
			for bit := 0; bit < groupSizes[g]; bit++ {
				if g == 0 && bit == 0 {
					continue
				}
				predicated := bit > 0
				hbID := uint16(len(f.Blocks))
				f.AppendBlock(Block{
					ID: hbID, LoopDepth: f.Blocks[hdrID].LoopDepth,
					LoopEndBlk: NoBlock, Succ0: NoBlock, Succ1: NoBlock,
					TermCond: NoVal, Preds: SlabU16_1(f.Slab, prevBlk),
				})
				clonedBlks = SlabAppendOne(f.TmpSlab, clonedBlks, hbID)

				pb := &f.Blocks[prevBlk]
				if prevWasLatch {
					pb.Succ0 = hbID
				} else if lp.b1ID != NoBlock {
					if lp.hSuccIsB1 {
						pb.Succ0 = hbID
					} else {
						pb.Succ1 = hbID
					}
				} else {
					pb.Term, pb.Succ0, pb.Succ1, pb.TermCond = TermJump, hbID, NoBlock, NoVal
				}

				cloneMap := make(map[uint16]uint16, len(phis)+len(origHNodes)+4)
				for _, up := range phis {
					cloneMap[up.phiID] = curOf(up.backVal)
				}
				curMask := cloneMap[maskPhiID]
				mapV := func(v uint16) uint16 {
					if nv, ok := cloneMap[v]; ok {
						return nv
					}
					return v
				}
				idxMasked := NoVal
				for _, nid := range origHNodes {
					orig := f.Nodes[nid]
					if orig.Dead {
						continue
					}
					if orig.Op.IsConst() {
						cloneMap[nid] = nid
						continue
					}
					c := orig
					c.Block, c.PhysReg, c.HomeSlot = hbID, RegNone, NoSlot
					if c.Op == OpLoad && predicated && nid == ldNID && idxMasked != NoVal {
						c.Arg0 = idxMasked
						if c.Sub&MemConstBaseFlag != 0 {
							c.Arg2 = mapV(c.Arg2)
						}
					} else {
						f.RemapNodeArgs(&c, mapV)
					}
					newID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, c)
					f.Blocks[hbID].Nodes = SlabAppendOne(f.Slab,

						f.Blocks[hbID].Nodes, newID)
					cloneMap[nid] = newID

					if predicated && nid == ctzNID {
						andID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpI32And, Typ: MtI32, Arg0: newID, Arg1: cClamp, Block: hbID,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						f.Blocks[hbID].Nodes = SlabAppendOne(f.Slab,

							f.Blocks[hbID].Nodes, andID)
						idxMasked = andID
					}
					if predicated && nid == ldNID {
						nzID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: maskNeOp, Typ: MtI32, Arg0: curMask, Arg1: c0Mask, Block: hbID,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						selID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpSelect, Typ: ldTyp, Arg0: newID, Arg1: c0Ld, Arg2: nzID, Block: hbID,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						f.Blocks[hbID].Nodes = SlabAppend(f.Slab,

							f.Blocks[hbID].Nodes, nzID, selID)
						cloneMap[ldNID] = selID
					}
				}

				hb := &f.Blocks[hbID]
				if lp.b1ID != NoBlock {
					hb.Term = TermBranch
					hb.TermCond = mapV(f.Blocks[hdrID].TermCond)
					if lp.hSuccIsB1 {
						hb.Succ1 = lp.e0ID
					} else {
						hb.Succ0 = lp.e0ID
					}
					f.Blocks[lp.e0ID].Preds = SlabAppendOne(f.Slab,

						f.Blocks[lp.e0ID].Preds, hbID)
					for pi := range existPatches {
						if !existPatches[pi].isE1 {
							existPatches[pi].inputs = append(existPatches[pi].inputs, PhiInput{Pred: hbID, Val: mapV(existPatches[pi].origVal)})
						}
					}
					for pi := range newExitPhis {
						if newExitPhis[pi].exitBlk == lp.e0ID {
							newExitPhis[pi].inputs = append(newExitPhis[pi].inputs, PhiInput{Pred: hbID, Val: mapV(newExitPhis[pi].origVal)})
						}
					}
				}
				for v := range inLoopDef {
					if nv, ok := cloneMap[v]; ok {
						curVal[v] = nv
					}
				}
				prevBlk, prevWasLatch = hbID, false
			}

			// End of group: emit latch checking `curMaskNext != 0`.
			lgID := uint16(len(f.Blocks))
			f.AppendBlock(Block{
				ID: lgID, LoopDepth: f.Blocks[hdrID].LoopDepth,
				LoopEndBlk: NoBlock, Succ0: hdrID, Succ1: lp.e1ID,
				Term: TermBranch, TermCond: NoVal, Preds: SlabU16_1(f.Slab, prevBlk),
			})
			clonedBlks = SlabAppendOne(f.TmpSlab, clonedBlks, lgID)
			pb := &f.Blocks[prevBlk]
			if lp.b1ID != NoBlock {
				if lp.hSuccIsB1 {
					pb.Succ0 = lgID
				} else {
					pb.Succ1 = lgID
				}
			} else {
				pb.Term, pb.Succ0, pb.Succ1, pb.TermCond = TermJump, lgID, NoBlock, NoVal
			}
			neID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: maskNeOp, Typ: MtI32, Arg0: curOf(maskNextID), Arg1: c0Mask, Block: lgID,
					PhysReg: RegNone, HomeSlot: NoSlot,
				})
			f.Blocks[lgID].Nodes = SlabAppendOne(f.Slab,

				f.Blocks[lgID].Nodes, neID)
			f.Blocks[lgID].TermCond = neID
			f.Blocks[lp.e1ID].Preds = SlabAppendOne(f.Slab,

				f.Blocks[lp.e1ID].Preds, lgID)
			for pi := range existPatches {
				if existPatches[pi].isE1 {
					existPatches[pi].inputs = append(existPatches[pi].inputs, PhiInput{Pred: lgID, Val: curOf(existPatches[pi].origVal)})
				}
			}
			for pi := range newExitPhis {
				if newExitPhis[pi].exitBlk == lp.e1ID {
					newExitPhis[pi].inputs = append(newExitPhis[pi].inputs, PhiInput{Pred: lgID, Val: curOf(newExitPhis[pi].origVal)})
				}
			}
			prevBlk, prevWasLatch, lastLatch = lgID, true, lgID
		}

		f.finalizeUnrolledLoop(lp, lastLatch, phis, curOf, existPatches, true, newExitPhis, clonedBlks)
		if lp.b1ID != NoBlock {
			f.Blocks[lp.b1ID].Preds = nil
		}
		f.ComputeRPO()
		rpoIdx, _ = f.buildRPOIndex()
		changedAny = true
	}
	return changedAny
}

// unrollSmallInnerLoops performs clean non-predicated K-way unrolling of small
// 1- or 2-block call-free natural inner loops (<= 20 live non-const nodes)
// without inserting speculative code or trampolines. This halves taken backedge
// branches and separates exit branch PCs for better branch prediction.
//
//go:noinline
func (f *zColdFunc) unrollSmallInnerLoops(factor int) bool {
	if factor < 2 || len(f.Blocks) < 2 || len(f.RPO) < 2 || len(f.Nodes) >= MaxNodes-128 {
		return false
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	rpoIdx, rpoSnap := f.buildRPOIndex()
	var inLoopEpoch []uint32
	var loopEpoch uint32
	var outUses irOutUseIndex
	var domIn, domOut []int32
	origNBlocks := len(f.Blocks)
	var clonedDomProxy []uint16
	setClonedDomProxy := func(cbid, proxy uint16) {
		di := int(cbid) - origNBlocks
		if di < 0 {
			return
		}
		if di >= len(clonedDomProxy) {
			need := max(di+16, len(clonedDomProxy)*2)
			next := SlabMakeNoZero[uint16](f.TmpSlab, need)
			copy(next, clonedDomProxy)
			for k := len(clonedDomProxy); k < need; k++ {
				next[k] = NoBlock
			}
			clonedDomProxy = next
		}
		clonedDomProxy[di] = proxy
	}
	lazyBuilt := false
	var useBlkEpoch []uint32
	var curUseEp uint32
	var curValArr []uint16
	var curValEpoch []uint32
	var curEp uint32
	var cloneValArr []uint16
	var cloneEpoch []uint32
	var curCloneEp uint32
	candBlks := SlabCap[uint16](f.TmpSlab, 16)
	unrolledAny := false

	for _, hdrID := range rpoSnap {
		if !f.Blocks[hdrID].IsLoopHdr || f.Blocks[hdrID].Unrolled {
			continue
		}
		lp, ok := f.matchSmallInnerLoop(hdrID, 8, rpoIdx)
		if !ok {
			continue
		}
		hdr := &f.Blocks[hdrID]
		var loopBlksBuf [2]uint16
		loopBlks := loopBlksBuf[:0]
		loopBlks = append(loopBlks, hdrID)
		if lp.b1ID != NoBlock {
			loopBlks = append(loopBlks, lp.b1ID)
		}
		liveBody, totalNodes := 0, 0
		hasMemOp := false
		okBody := true
		for _, bid := range loopBlks {
			b := &f.Blocks[bid]
			totalNodes += len(b.Nodes)
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				switch nd.Op {
				case OpCall, OpCallIndirect, OpMemGrow, OpMemCopy, OpMemFill, OpUnreachable, OpSpillGap, OpReloadGap, OpParam, OpPhi, OpGCV6StructAlloc, OpGCV6ArrayAlloc:
					okBody = false
				case OpLoad, OpStore, OpGCV6StructGet, OpGCV6StructSet, OpGCV6ArrayLoad:
					hasMemOp = true
				}
				if !okBody {
					break
				}
				if !nd.Op.IsConst() {
					liveBody++
					if liveBody > 44 {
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
		if !hasMemOp && len(phis) == 1 && f.Nodes[phis[0].phiID].Typ.IsFloat() {
			if tc := f.Blocks[lp.latchID].TermCond; tc != NoVal {
				op := f.Nodes[tc].Op
				if (op >= OpF32Eq && op <= OpF32Ge) || (op >= OpF64Eq && op <= OpF64Ge) {
					continue
				}
			}
		}
		if hasMemOp && f.IsVectorizableLoop(hdrID) {
			continue
		}
		effFactor := factor
		if effFactor > 4 && (liveBody > 16 || len(phis) > 2) {
			effFactor = 4
		}
		if effFactor > 2 && (liveBody > 20 || len(phis) > 3) {
			effFactor = 2
		}
		if len(f.Nodes)+effFactor*(totalNodes+len(phis)+8)+32 >= MaxNodes ||
			len(f.Blocks)+effFactor*len(loopBlks)+4 >= MaxBlocks {
			continue
		}

		if cap(inLoopEpoch) < len(f.Nodes) {
			inLoopEpoch = SlabMake[uint32](f.TmpSlab, len(f.Nodes)+256)
			loopEpoch = 0
		} else {
			prevLen := len(inLoopEpoch)
			inLoopEpoch = inLoopEpoch[:len(f.Nodes)]
			if loopEpoch == 0 {
				clear(inLoopEpoch)
			} else if len(inLoopEpoch) > prevLen {
				clear(inLoopEpoch[prevLen:])
			}
		}
		loopEpoch++
		inLoopDefList := SlabCap[uint16](f.TmpSlab, 32)
		markInLoop := func(v uint16) {
			if int(v) < len(inLoopEpoch) && inLoopEpoch[v] != loopEpoch {
				inLoopEpoch[v] = loopEpoch
				inLoopDefList = append(inLoopDefList, v)
			}
		}
		for _, up := range phis {
			markInLoop(up.phiID)
		}
		for _, nid := range hdr.Nodes {
			if !f.Nodes[nid].Dead && !f.Nodes[nid].Op.IsConst() {
				markInLoop(nid)
			}
		}
		if lp.b1ID != NoBlock {
			for _, nid := range f.Blocks[lp.b1ID].Nodes {
				if !f.Nodes[nid].Dead {
					markInLoop(nid)
				}
			}
		}
		if !lazyBuilt {
			outUses = f.buildOutUseIndex()
			domIn, domOut = f.buildDomEuler(rpoIdx)
			lazyBuilt = true
		}
		if len(useBlkEpoch) < len(f.Blocks) {
			useBlkEpoch = SlabMake[uint32](f.TmpSlab, len(f.Blocks)+64)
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
			return v != NoVal && int(v) < len(inLoopEpoch) && inLoopEpoch[v] == loopEpoch
		}, candBlks)

		domByExit := func(exitBlk, val uint16) bool {
			if len(f.Blocks[exitBlk].Preds) != 1 {
				return false
			}
			if directUseBlks.onlyBlk(val, exitBlk) {
				return true
			}
			if exitBlk == 0 {
				return false
			}
			if int(exitBlk) < origNBlocks && domIn[exitBlk] != 0 {
				ein, eout := domIn[exitBlk], domOut[exitBlk]
				for _, p := range directUseBlks.pairs {
					if p.val != val {
						continue
					}
					uu := p.blk
					if int(uu) >= origNBlocks {
						di := int(uu) - origNBlocks
						if di < len(clonedDomProxy) && clonedDomProxy[di] != NoBlock {
							uu = clonedDomProxy[di]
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
			vMark := f.TmpSlab.Mark()
			vis := SlabMake[bool](f.TmpSlab, len(f.Blocks))
			q := SlabCap[uint16](f.TmpSlab, len(f.Blocks))
			defer f.TmpSlab.Rewind(vMark)
			q = append(q, 0)
			vis[0] = true
			for len(q) > 0 {
				cur := q[0]
				q = q[1:]
				if directUseBlks.hasBlk(val, cur) {
					return false
				}
				cb := &f.Blocks[cur]
				push := func(s uint16) {
					if s != NoBlock && s != exitBlk && int(s) < len(vis) && !vis[s] {
						vis[s] = true
						q = append(q, s)
					}
				}
				switch cb.Term {
				case TermJump:
					push(cb.Succ0)
				case TermBranch:
					push(cb.Succ0)
					push(cb.Succ1)
				case TermBrTable:
					push(cb.Succ0)
					for ti := uint32(0); ti < cb.TableCount; ti++ {
						push(f.TableTargets[cb.TableStart+ti])
					}
				}
			}
			return true
		}

		var newExitPhis []loopExitPhiPlan
		if len(directUseBlks.vals) > 0 {
			newExitPhis = SlabCap[loopExitPhiPlan](f.TmpSlab, len(directUseBlks.vals))
		}
		okEscape := true
		for _, v := range directUseBlks.vals {
			var chosenExit, chosenPred uint16 = NoBlock, NoBlock
			if lp.e0ID != NoBlock && domByExit(lp.e0ID, v) {
				chosenExit, chosenPred = lp.e0ID, hdrID
			} else if domByExit(lp.e1ID, v) {
				chosenExit, chosenPred = lp.e1ID, lp.latchID
			} else {
				okEscape = false
				break
			}
			inps := SlabCap[PhiInput](f.TmpSlab, effFactor)
			inps = append(inps, PhiInput{Pred: chosenPred, Val: v})
			newExitPhis = append(newExitPhis, loopExitPhiPlan{
				origVal: v, exitBlk: chosenExit, origPred: chosenPred,
				inputs: inps,
			})
		}
		if !okEscape || len(f.Nodes)+effFactor*(totalNodes+len(hdr.Phis)+8)+len(newExitPhis)+16 >= MaxNodes {
			continue
		}

		origHNodes := SlabMakeNoZero[uint16](f.TmpSlab, len(f.Blocks[hdrID].Nodes))
		copy(origHNodes, f.Blocks[hdrID].Nodes)
		var origB1Nodes []uint16
		if lp.b1ID != NoBlock {
			origB1Nodes = SlabMakeNoZero[uint16](f.TmpSlab, len(f.Blocks[lp.b1ID].Nodes))
			copy(origB1Nodes, f.Blocks[lp.b1ID].Nodes)
		}
		existPatches := f.collectLoopExistPhiPatches(lp)

		// Detect associative integer reduction Phis (acc_next = op(acc_phi, term))
		// eligible for 2-accumulator ILP splitting across 2x/4x unrolled lanes.
		type splitAccInfo struct {
			phiIdx      int
			phiID       uint16
			backVal     uint16
			op          Op
			typ         MachineType
			phiB        uint16
			curA        uint16
			curB        uint16
			exitPhiIdx  int // index into newExitPhis, or -1
			existPhiNID uint16
			exitInputsA []PhiInput
			exitInputsB []PhiInput
		}
		var splitAccs []splitAccInfo
		var preHdrID uint16 = NoBlock
		preHdrCnt := 0
		for _, p := range f.Blocks[hdrID].Preds {
			if p != lp.latchID {
				preHdrID = p
				preHdrCnt++
			}
		}
		useMergeBlk := len(f.Blocks[lp.e1ID].Preds) > 1 || len(existPatches) > 0
		canSplitAcc := effFactor >= 2 && lp.b1ID == NoBlock && preHdrCnt == 1 && preHdrID != NoBlock && len(phis) <= 3 &&
			(!useMergeBlk || len(newExitPhis) == 0)
		if canSplitAcc {
			// Count in-loop uses of each candidate phiID and backVal in hdrID (stack-only, <= 3 phis).
			var phiUseCnt [3]int
			var backUseCnt [3]int
			bumpUse := func(v uint16) {
				if v == NoVal {
					return
				}
				for pi, up := range phis {
					if v == up.phiID {
						phiUseCnt[pi]++
					}
					if v == up.backVal {
						backUseCnt[pi]++
					}
				}
			}
			if f.Blocks[hdrID].TermCond != NoVal {
				bumpUse(f.Blocks[hdrID].TermCond)
			}
			for _, up := range phis {
				bumpUse(up.backVal)
			}
			for _, nid := range origHNodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				switch nd.Op {
				case OpSelect:
					bumpUse(nd.Arg0)
					bumpUse(nd.Arg1)
					bumpUse(nd.Arg2)
				case OpLoad:
					bumpUse(nd.Arg0)
					if nd.Sub&MemConstBaseFlag != 0 {
						bumpUse(nd.Arg2)
					}
				case OpStore:
					bumpUse(nd.Arg0)
					bumpUse(nd.Arg1)
					if nd.Sub&MemConstBaseFlag != 0 {
						bumpUse(nd.Arg2)
					}
				default:
					bumpUse(nd.Arg0)
					if nd.Arg1 != NoVal && nd.Op != OpCopy && nd.Op != OpHostBase && nd.Op != OpGlobalSet {
						bumpUse(nd.Arg1)
					}
				}
			}
			for pi, up := range phis {
				if len(splitAccs) >= 2 {
					break
				}
				if up.backVal == NoVal || int(up.backVal) >= len(f.Nodes) {
					continue
				}
				bn := &f.Nodes[up.backVal]
				if bn.Dead || bn.Block != hdrID {
					continue
				}
				switch bn.Op {
				case OpI32Add, OpI64Add, OpI32Xor, OpI64Xor, OpI32Or, OpI64Or, OpI32And, OpI64And:
				default:
					continue
				}
				if !((bn.Arg0 == up.phiID && bn.Arg1 != up.phiID) || (bn.Arg1 == up.phiID && bn.Arg0 != up.phiID)) {
					continue
				}
				if phiUseCnt[pi] != 1 || backUseCnt[pi] != 1 {
					continue
				}
				if directUseBlks.hasVal(up.phiID) {
					continue
				}
				exitIdx := -1
				for ni := range newExitPhis {
					if newExitPhis[ni].origVal == up.backVal {
						exitIdx = ni
						break
					}
				}
				var existPhiNID uint16 = NoVal
				if useMergeBlk {
					// Require up.backVal to appear in at most one existPatch (targeting lp.e1ID)
					// and not be shadowed by any other existPatch on a different value if we redirect edges.
					for ei := range existPatches {
						if existPatches[ei].origVal == up.backVal {
							if existPhiNID != NoVal || !existPatches[ei].isE1 {
								existPhiNID = NoVal
								break
							}
							existPhiNID = existPatches[ei].phiNID
						}
					}
					if existPhiNID == NoVal || len(existPatches) != 1 {
						continue
					}
				}
				// Create identity constant in preheader and second accumulator Phi in hdrID.
				var idOp Op = OpConstI32
				var idVal uint64 = 0
				if bn.Typ == MtI64 {
					idOp = OpConstI64
				}
				if bn.Op == OpI32And {
					idVal = 0xFFFFFFFF
				} else if bn.Op == OpI64And {
					idVal = ^uint64(0)
				}
				idNID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: idOp, Typ: bn.Typ, Imm64: idVal,
						Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
						Block: preHdrID, PhysReg: RegNone, HomeSlot: NoSlot,
					})
				f.Blocks[preHdrID].Nodes = SlabAppendOne(f.Slab,

					f.Blocks[preHdrID].Nodes, idNID)

				phiBIdx := uint16(len(f.Phis))
				phiBNID := uint16(len(f.Nodes))
				inStart := uint32(len(f.PhiInputs))
				f.PhiInputs = SlabAppend(f.Slab,

					f.PhiInputs,
					PhiInput{Pred: preHdrID, Val: idNID},
					PhiInput{Pred: lp.latchID, Val: phiBNID},
				)
				f.Phis = SlabAppendOne(f.Slab,

					f.Phis, PhiDesc{
						ValID: phiBNID, Block: hdrID, InStart: inStart, InCount: 2,
					})
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: OpPhi, Typ: bn.Typ, Arg0: phiBIdx, Arg1: NoVal, Arg2: NoVal,
						Block: hdrID, PhysReg: RegNone, HomeSlot: NoSlot,
					})
				f.Blocks[hdrID].Phis = SlabAppendOne(f.Slab,

					f.Blocks[hdrID].Phis, phiBNID)

				inA := SlabCap[PhiInput](f.TmpSlab, effFactor)
				inA = append(inA, PhiInput{Pred: hdrID, Val: up.backVal})
				inB := SlabCap[PhiInput](f.TmpSlab, effFactor)
				inB = append(inB, PhiInput{Pred: hdrID, Val: phiBNID})
				splitAccs = append(splitAccs, splitAccInfo{
					phiIdx:      pi,
					phiID:       up.phiID,
					backVal:     up.backVal,
					op:          bn.Op,
					typ:         bn.Typ,
					phiB:        phiBNID,
					curA:        up.backVal,
					curB:        phiBNID,
					exitPhiIdx:  exitIdx,
					existPhiNID: existPhiNID,
					exitInputsA: inA,
					exitInputsB: inB,
				})
			}
		}

		origN := len(f.Nodes)
		if cap(curValArr) < origN {
			sz := origN + 256
			curValArr = SlabMakeNoZero[uint16](f.TmpSlab, sz)[:origN]
			curValEpoch = SlabMake[uint32](f.TmpSlab, sz)[:origN]
			curEp = 0
		} else {
			prevLen := len(curValEpoch)
			curValArr = curValArr[:origN]
			curValEpoch = curValEpoch[:origN]
			if origN > prevLen {
				clear(curValEpoch[prevLen:])
			}
		}
		curEp++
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
		if cap(cloneValArr) < origN {
			sz := origN + 256
			cloneValArr = SlabMakeNoZero[uint16](f.TmpSlab, sz)[:origN]
			cloneEpoch = SlabMake[uint32](f.TmpSlab, sz)[:origN]
			curCloneEp = 0
		} else {
			prevLen := len(cloneEpoch)
			cloneValArr = cloneValArr[:origN]
			cloneEpoch = cloneEpoch[:origN]
			if origN > prevLen {
				clear(cloneEpoch[prevLen:])
			}
		}
		prevLatch := lp.latchID
		clonedBlks := SlabCap[uint16](f.TmpSlab, (effFactor-1)*len(loopBlks))
		for pi := range existPatches {
			existPatches[pi].inputs = SlabCap[PhiInput](f.TmpSlab, effFactor)
		}

		for k := 1; k < effFactor; k++ {
			hkID := uint16(len(f.Blocks))
			hkPreds := SlabCap[uint16](f.Slab, 2)
			hkPreds = append(hkPreds, prevLatch)
			hkNodes := SlabCap[uint16](f.Slab, max(8, len(origHNodes)))
			f.AppendBlock(Block{
				ID: hkID, LoopDepth: f.Blocks[hdrID].LoopDepth,
				LoopEndBlk: NoBlock, Succ0: NoBlock, Succ1: NoBlock,
				TermCond: NoVal, Preds: hkPreds, Nodes: hkNodes,
			})
			clonedBlks = append(clonedBlks, hkID)

			b1kID := NoBlock
			if lp.b1ID != NoBlock {
				b1kID = uint16(len(f.Blocks))
				b1Preds := SlabCap[uint16](f.Slab, 2)
				b1Preds = append(b1Preds, hkID)
				b1Nodes := SlabCap[uint16](f.Slab, max(8, len(origB1Nodes)))
				f.AppendBlock(Block{
					ID: b1kID, LoopDepth: f.Blocks[hdrID].LoopDepth,
					LoopEndBlk: NoBlock, Succ0: NoBlock, Succ1: NoBlock,
					TermCond: NoVal, Preds: b1Preds, Nodes: b1Nodes,
				})
				clonedBlks = append(clonedBlks, b1kID)
			}

			curCloneEp++
			for _, up := range phis {
				if int(up.phiID) < origN {
					cloneEpoch[up.phiID] = curCloneEp
					saIdx := -1
					for si := range splitAccs {
						if splitAccs[si].phiID == up.phiID {
							saIdx = si
							break
						}
					}
					if saIdx >= 0 {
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
					orig := f.Nodes[nid]
					if orig.Dead {
						continue
					}
					if orig.Op.IsConst() && !cloneConsts {
						if int(nid) < origN {
							cloneEpoch[nid] = curCloneEp
							cloneValArr[nid] = nid
						}
						continue
					}
					c := orig
					c.Block, c.PhysReg, c.HomeSlot = dstBlk, RegNone, NoSlot
					newID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, c)
					f.RemapNodeArgs(&f.Nodes[newID], mapV)
					f.Blocks[dstBlk].Nodes = SlabAppendOne(f.Slab,

						f.Blocks[dstBlk].Nodes, newID)
					if int(nid) < origN {
						cloneEpoch[nid] = curCloneEp
						cloneValArr[nid] = newID
					}
				}
			}

			cloneNodesInto(origHNodes, hkID, false)
			hk := &f.Blocks[hkID]
			hk.Term, hk.TermCond = TermBranch, mapV(f.Blocks[hdrID].TermCond)
			var latchK uint16
			if lp.b1ID == NoBlock {
				latchK = hkID
				if lp.latchSucc0Back {
					hk.Succ0, hk.Succ1 = hdrID, lp.e1ID
				} else {
					hk.Succ0, hk.Succ1 = lp.e1ID, hdrID
				}
				f.Blocks[lp.e1ID].Preds = SlabAppendOne(f.Slab,

					f.Blocks[lp.e1ID].Preds, hkID)
			} else {
				latchK = b1kID
				if lp.hSuccIsB1 {
					hk.Succ0, hk.Succ1 = b1kID, lp.e0ID
				} else {
					hk.Succ0, hk.Succ1 = lp.e0ID, b1kID
				}
				f.Blocks[lp.e0ID].Preds = SlabAppendOne(f.Slab,

					f.Blocks[lp.e0ID].Preds, hkID)

				cloneNodesInto(origB1Nodes, b1kID, true)
				b1k := &f.Blocks[b1kID]
				b1k.Term, b1k.TermCond = TermBranch, mapV(f.Blocks[lp.b1ID].TermCond)
				if lp.latchSucc0Back {
					b1k.Succ0, b1k.Succ1 = hdrID, lp.e1ID
				} else {
					b1k.Succ0, b1k.Succ1 = lp.e1ID, hdrID
				}
				f.Blocks[lp.e1ID].Preds = SlabAppendOne(f.Slab,

					f.Blocks[lp.e1ID].Preds, b1kID)
			}

			pl := &f.Blocks[prevLatch]
			if lp.latchSucc0Back {
				pl.Succ0 = hkID
			} else {
				pl.Succ1 = hkID
			}

			for si := range splitAccs {
				sa := &splitAccs[si]
				nv := mapV(sa.backVal)
				if k%2 == 1 {
					sa.curB = nv
				} else {
					sa.curA = nv
				}
				sa.exitInputsA = append(sa.exitInputsA, PhiInput{Pred: latchK, Val: sa.curA})
				sa.exitInputsB = append(sa.exitInputsB, PhiInput{Pred: latchK, Val: sa.curB})
			}

			for pi := range existPatches {
				ep := &existPatches[pi]
				clonedPred := hkID
				if ep.origPred == lp.latchID {
					clonedPred = latchK
				}
				ep.inputs = append(ep.inputs, PhiInput{Pred: clonedPred, Val: mapV(ep.origVal)})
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
				np.inputs = append(np.inputs, PhiInput{Pred: clonedPred, Val: ev})
			}

			for _, v := range inLoopDefList {
				if int(v) < origN && cloneEpoch[v] == curCloneEp {
					curValEpoch[v] = curEp
					curValArr[v] = cloneValArr[v]
				}
			}
			prevLatch = latchK
		}

		prevExitPhiCount := len(f.Blocks[lp.e1ID].Phis)
		if useMergeBlk && len(splitAccs) > 0 {
			// Clear existPatches for splitAccs; we will route all loop exits through a dedicated mergeBlk.
			existPatches = nil
		}
		f.finalizeUnrolledLoopInBlks(lp, prevLatch, phis, curOf, existPatches, false, newExitPhis, clonedBlks, candBlks, &outUses)
		for _, cbid := range clonedBlks {
			setClonedDomProxy(cbid, hdrID)
			outUses.recordBlockUses(f.Func, cbid)
		}
		if len(splitAccs) > 0 {
			for si := range splitAccs {
				sa := &splitAccs[si]
				// Wire backedge of phiA -> curA and phiB -> curB.
				pA := &f.Phis[f.Nodes[sa.phiID].Arg0]
				for k := uint16(0); k < pA.InCount; k++ {
					if f.PhiInputs[pA.InStart+uint32(k)].Pred == prevLatch {
						f.PhiInputs[pA.InStart+uint32(k)].Val = sa.curA
					}
				}
				pB := &f.Phis[f.Nodes[sa.phiB].Arg0]
				for k := uint16(0); k < pB.InCount; k++ {
					if f.PhiInputs[pB.InStart+uint32(k)].Pred == lp.latchID {
						f.PhiInputs[pB.InStart+uint32(k)].Pred = prevLatch
						f.PhiInputs[pB.InStart+uint32(k)].Val = sa.curB
					}
				}
				if useMergeBlk && sa.existPhiNID != NoVal {
					// Create mergeBlk: all loop exits (hdrID + cloned latches) -> mergeBlk -> lp.e1ID.
					mergeBlkID := uint16(len(f.Blocks))
					mPreds := SlabCap[uint16](f.Slab, len(sa.exitInputsA))
					for _, inp := range sa.exitInputsA {
						mPreds = append(mPreds, inp.Pred)
						pb := &f.Blocks[inp.Pred]
						if pb.Succ0 == lp.e1ID {
							pb.Succ0 = mergeBlkID
						}
						if pb.Succ1 == lp.e1ID {
							pb.Succ1 = mergeBlkID
						}
					}
					// Update lp.e1ID.Preds: remove hdrID + cloned latches, add mergeBlkID.
					eb := &f.Blocks[lp.e1ID]
					newEPreds := SlabCap[uint16](f.Slab, len(eb.Preds)+1)
					for _, p := range eb.Preds {
						isC := p == hdrID
						if !isC {
							for _, cb := range clonedBlks {
								if cb == p {
									isC = true
									break
								}
							}
						}
						if isC {
							continue
						}
						newEPreds = SlabAppendOne(f.Slab, newEPreds, p)
					}
					newEPreds = SlabAppendOne(f.Slab, newEPreds, mergeBlkID)
					eb.Preds = newEPreds

					f.AppendBlock(Block{
						ID: mergeBlkID, LoopDepth: f.Blocks[lp.e1ID].LoopDepth,
						LoopEndBlk: NoBlock, Term: TermJump,
						Succ0: lp.e1ID, Succ1: NoBlock, TermCond: NoVal,
						Preds: mPreds,
					})
					// Emit exitPhiA, exitPhiB, and mergeID = op(exitPhiA, exitPhiB) in mergeBlk.
					inStartA := uint32(len(f.PhiInputs))
					f.PhiInputs = SlabAppendSlice(f.Slab,

						f.PhiInputs, sa.exitInputsA)
					paIdx := uint16(len(f.Phis))
					exitPhiA := uint16(len(f.Nodes))
					f.Phis = SlabAppendOne(f.Slab,

						f.Phis, PhiDesc{
							ValID: exitPhiA, Block: mergeBlkID, InStart: inStartA, InCount: uint16(len(sa.exitInputsA)),
						})
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpPhi, Typ: sa.typ, Arg0: paIdx, Arg1: NoVal, Arg2: NoVal,
							Block: mergeBlkID, PhysReg: RegNone, HomeSlot: NoSlot,
						})
					inStartB := uint32(len(f.PhiInputs))
					f.PhiInputs = SlabAppendSlice(f.Slab,

						f.PhiInputs, sa.exitInputsB)
					pbIdx := uint16(len(f.Phis))
					exitPhiB := uint16(len(f.Nodes))
					f.Phis = SlabAppendOne(f.Slab,

						f.Phis, PhiDesc{
							ValID: exitPhiB, Block: mergeBlkID, InStart: inStartB, InCount: uint16(len(sa.exitInputsB)),
						})
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpPhi, Typ: sa.typ, Arg0: pbIdx, Arg1: NoVal, Arg2: NoVal,
							Block: mergeBlkID, PhysReg: RegNone, HomeSlot: NoSlot,
						})
					f.Blocks[mergeBlkID].Phis = SlabAppend(f.Slab,

						f.Blocks[mergeBlkID].Phis, exitPhiA, exitPhiB)

					mergeID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: sa.op, Typ: sa.typ, Arg0: exitPhiA, Arg1: exitPhiB, Arg2: NoVal,
							Block: mergeBlkID, PhysReg: RegNone, HomeSlot: NoSlot,
						})
					f.Blocks[mergeBlkID].Nodes = SlabAppendOne(f.Slab,

						f.Blocks[mergeBlkID].Nodes, mergeID)

					// Patch existPhiNID in lp.e1ID: replace (pred: hdrID, val: up.backVal) with (pred: mergeBlkID, val: mergeID).
					ep := &f.Phis[f.Nodes[sa.existPhiNID].Arg0]
					for k := uint16(0); k < ep.InCount; k++ {
						if f.PhiInputs[ep.InStart+uint32(k)].Pred == hdrID {
							f.PhiInputs[ep.InStart+uint32(k)].Pred = mergeBlkID
							f.PhiInputs[ep.InStart+uint32(k)].Val = mergeID
						}
					}
					setClonedDomProxy(mergeBlkID, hdrID)
					outUses.recordBlockUses(f.Func, mergeBlkID)
					outUses.addExtra(mergeID, lp.e1ID)
					continue
				}
				if sa.exitPhiIdx >= 0 {
					// Find exitPhiA created by finalizeUnrolledLoop in lp.e1ID.
					exitPhiA := f.Blocks[lp.e1ID].Phis[prevExitPhiCount+sa.exitPhiIdx]
					inStart := uint32(len(f.PhiInputs))
					f.PhiInputs = SlabAppendSlice(f.Slab,

						f.PhiInputs, sa.exitInputsB)
					pbIdx := uint16(len(f.Phis))
					exitPhiB := uint16(len(f.Nodes))
					f.Phis = SlabAppendOne(f.Slab,

						f.Phis, PhiDesc{
							ValID: exitPhiB, Block: lp.e1ID, InStart: inStart, InCount: uint16(len(sa.exitInputsB)),
						})
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpPhi, Typ: sa.typ, Arg0: pbIdx, Arg1: NoVal, Arg2: NoVal,
							Block: lp.e1ID, PhysReg: RegNone, HomeSlot: NoSlot,
						})
					f.Blocks[lp.e1ID].Phis = SlabAppendOne(f.Slab,

						f.Blocks[lp.e1ID].Phis, exitPhiB)

					mergeID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: sa.op, Typ: sa.typ, Arg0: exitPhiA, Arg1: exitPhiB, Arg2: NoVal,
							Block: lp.e1ID, PhysReg: RegNone, HomeSlot: NoSlot,
						})
					eb := &f.Blocks[lp.e1ID]
					eb.Nodes = SlabAppendOne(f.Slab,

						eb.Nodes, 0)
					copy(eb.Nodes[1:], eb.Nodes[:len(eb.Nodes)-1])
					eb.Nodes[0] = mergeID

					// Rewrite all uses of exitPhiA (except mergeID itself) to mergeID.
					for _, bid := range candBlks {
						remapMerge := func(v uint16) uint16 {
							if v == exitPhiA {
								outUses.addExtra(mergeID, bid)
								return mergeID
							}
							return v
						}
						b := &f.Blocks[bid]
						if b.TermCond == exitPhiA {
							b.TermCond = mergeID
							outUses.addExtra(mergeID, bid)
						}
						for _, pnid := range b.Phis {
							if f.Nodes[pnid].Dead {
								continue
							}
							pd := &f.Phis[f.Nodes[pnid].Arg0]
							for k := uint16(0); k < pd.InCount; k++ {
								if f.PhiInputs[pd.InStart+uint32(k)].Val == exitPhiA {
									f.PhiInputs[pd.InStart+uint32(k)].Val = mergeID
									outUses.addExtra(mergeID, bid)
								}
							}
						}
						for _, nid := range b.Nodes {
							if nid == mergeID || f.Nodes[nid].Dead {
								continue
							}
							f.RemapNodeArgs(&f.Nodes[nid], remapMerge)
						}
					}
				}
			}
		}
		for len(rpoIdx) < len(f.Blocks) {
			rpoIdx = SlabAppendOne(f.TmpSlab, rpoIdx, rpoIdx[hdrID])
		}
		unrolledAny = true
	}
	if unrolledAny {
		f.ComputeRPO()
	}
	return unrolledAny
}

// scheduleTermCondEarly hoists the pure dependency cone of a loop block's
// branch condition ahead of independent pure instructions in the same block.
// Because a downward-closed pure dependency cone has no dependencies on nodes
// outside the cone, moving it before independent pure work is always valid and
// hides branch-condition latency (e.g. SIMD bitmask reductions) behind sibling work.

//go:noinline
func (f *zColdFunc) unrollCountedLoops() bool {
	nBlocks := len(f.Blocks)
	if nBlocks < 2 || len(f.RPO) < 2 || len(f.Nodes) >= MaxNodes-128 {
		return false
	}
	unrolledAny := false
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	var outUses irOutUseIndex
	outUsesBuilt := false
	var useBlkEpoch []uint32
	var curUseEp uint32
	candBlks := SlabCap[uint16](f.TmpSlab, 16)
	for _, hdrID := range f.RPO {
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || hdr.Term != TermBranch || len(hdr.Preds) != 2 || hdr.TermCond == NoVal {
			continue
		}
		var condTrueLoops bool
		if hdr.Succ0 == hdrID && hdr.Succ1 != hdrID && hdr.Succ1 != NoBlock {
			condTrueLoops = true
		} else if hdr.Succ1 == hdrID && hdr.Succ0 != hdrID && hdr.Succ0 != NoBlock {
			condTrueLoops = false
		} else {
			continue
		}
		var preID uint16 = NoBlock
		if hdr.Preds[0] == hdrID && hdr.Preds[1] != hdrID {
			preID = hdr.Preds[1]
		} else if hdr.Preds[1] == hdrID && hdr.Preds[0] != hdrID {
			preID = hdr.Preds[0]
		} else {
			continue
		}
		if preID == NoBlock || len(hdr.Phis) == 0 {
			continue
		}
		liveHdrPhis := 0
		for _, pnid := range hdr.Phis {
			if !f.Nodes[pnid].Dead {
				liveHdrPhis++
			}
		}
		if liveHdrPhis == 0 || liveHdrPhis > 8 {
			continue
		}

		// Require tight call-free body (<= 24 live non-const nodes).
		liveBody := 0
		okBody := true
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			switch nd.Op {
			case OpCall, OpCallIndirect, OpMemGrow, OpMemCopy, OpMemFill, OpUnreachable, OpSpillGap, OpReloadGap, OpParam, OpPhi, OpGCV6StructAlloc, OpGCV6ArrayAlloc:
				okBody = false
			}
			if !okBody {
				break
			}
			if !nd.Op.IsConst() {
				liveBody++
				if liveBody > 40 {
					okBody = false
					break
				}
			}
		}
		if !okBody || liveBody == 0 || len(f.Nodes)+2*len(hdr.Nodes)+8 >= MaxNodes {
			continue
		}

		// Collect live header Phis and their (initVal, nextVal) pairs.
		type uPhi struct {
			phiID   uint16
			initVal uint16
			nextVal uint16
		}
		var phisBuf [8]uPhi
		phis := phisBuf[:0]
		phiByID := make(map[uint16]int, len(hdr.Phis))
		okPhis := true
		for _, pnid := range hdr.Phis {
			if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			var initV, nextV uint16 = NoVal, NoVal
			for k := uint16(0); k < p.InCount; k++ {
				inp := f.PhiInputs[p.InStart+uint32(k)]
				if inp.Pred == preID {
					initV = inp.Val
				} else if inp.Pred == hdrID {
					nextV = inp.Val
				}
			}
			if initV == NoVal || nextV == NoVal {
				okPhis = false
				break
			}
			phiByID[pnid] = len(phis)
			phis = append(phis, uPhi{phiID: pnid, initVal: initV, nextVal: nextV})
		}
		if !okPhis || len(phis) == 0 {
			continue
		}

		// Match exact constant trip count on hdr.TermCond.
		condNd := &f.Nodes[hdr.TermCond]
		if condNd.Dead || condNd.Block != hdrID {
			continue
		}
		var exactTrips int64
		for _, up := range phis {
			initNd := &f.Nodes[up.initVal]
			nextNd := &f.Nodes[up.nextVal]
			if initNd.Op != OpConstI32 || nextNd.Dead || nextNd.Block != hdrID || f.Nodes[up.phiID].Typ != MtI32 {
				continue
			}
			var step int64
			okStep := false
			if nextNd.Op == OpI32Add {
				if nextNd.Arg0 == up.phiID && f.Nodes[nextNd.Arg1].Op == OpConstI32 {
					step, okStep = int64(int32(f.Nodes[nextNd.Arg1].Imm64)), true
				} else if nextNd.Arg1 == up.phiID && f.Nodes[nextNd.Arg0].Op == OpConstI32 {
					step, okStep = int64(int32(f.Nodes[nextNd.Arg0].Imm64)), true
				}
			} else if nextNd.Op == OpI32Sub && nextNd.Arg0 == up.phiID && f.Nodes[nextNd.Arg1].Op == OpConstI32 {
				step, okStep = -int64(int32(f.Nodes[nextNd.Arg1].Imm64)), true
			}
			if !okStep || step == 0 {
				continue
			}
			c0s := int64(int32(initNd.Imm64))
			c0u := uint64(uint32(initNd.Imm64))

			// Check condNd tests up.nextVal against a constant limit.
			var c1s int64
			var c1u uint64
			var op Op
			matched := false
			if condNd.Op == OpI32Eqz && condNd.Arg0 == up.nextVal && !condTrueLoops {
				op, c1s, c1u, matched = OpI32Ne, 0, 0, true
			} else if condNd.Arg0 == up.nextVal && condNd.Arg1 != NoVal && f.Nodes[condNd.Arg1].Op == OpConstI32 {
				c1s = int64(int32(f.Nodes[condNd.Arg1].Imm64))
				c1u = uint64(uint32(f.Nodes[condNd.Arg1].Imm64))
				op = condNd.Op
				if !condTrueLoops {
					op = InvertIntCmpOp(op)
				}
				matched = op != OpNop
			}
			if !matched {
				continue
			}
			var trips int64
			switch op {
			case OpI32LtS:
				if step > 0 && c0s < c1s {
					t := (c1s - c0s + step - 1) / step
					if t >= 2 && c0s+t*step <= 0x7FFFFFFF {
						trips = t
					}
				}
			case OpI32LeS:
				if step > 0 && c0s <= c1s && c1s < 0x7FFFFFFF {
					t := (c1s + 1 - c0s + step - 1) / step
					if t >= 2 && c0s+t*step <= 0x7FFFFFFF {
						trips = t
					}
				}
			case OpI32LtU:
				if step > 0 && c0u < c1u {
					tu := (c1u - c0u + uint64(step) - 1) / uint64(step)
					if tu >= 2 && c0u+tu*uint64(step) <= 0xFFFFFFFF {
						trips = int64(tu)
					}
				}
			case OpI32GtS:
				if step < 0 && c0s > c1s {
					st := -step
					t := (c0s - c1s + st - 1) / st
					if t >= 2 && c0s-t*st >= -0x80000000 {
						trips = t
					}
				}
			case OpI32Ne:
				if step > 0 && c1s > c0s && (c1s-c0s)%step == 0 {
					t := (c1s - c0s) / step
					if t >= 2 {
						trips = t
					}
				} else if step < 0 && c0s > c1s && (c0s-c1s)%(-step) == 0 {
					t := (c0s - c1s) / (-step)
					if t >= 2 {
						trips = t
					}
				}
			}
			if trips >= 2 {
				exactTrips = trips
				break
			}
		}
		fullUnroll := exactTrips >= 2 && exactTrips <= 12 && int64(liveBody)*exactTrips <= 320 &&
			len(f.Nodes)+int(exactTrips)*len(hdr.Nodes)+32 < MaxNodes
		if !fullUnroll && !(liveBody <= 24 && exactTrips >= 4 && exactTrips%2 == 0) {
			continue
		}
		if f.IsVectorizableLoop(hdrID) {
			continue
		}

		origNodes := SlabMakeNoZero[uint16](f.TmpSlab, len(hdr.Nodes))
		copy(origNodes, hdr.Nodes)
		var cloneMap map[uint16]uint16
		if fullUnroll {
			origSnap := SlabMakeNoZero[Node](f.TmpSlab, len(origNodes))
			for i, nid := range origNodes {
				origSnap[i] = f.Nodes[nid]
			}
			rewriteNodeArgs := func(nd *Node, mv func(uint16) uint16) {
				switch nd.Op {
				case OpSelect, OpV128Ternary, OpMemCopy, OpMemFill:
					nd.Arg0 = mv(nd.Arg0)
					nd.Arg1 = mv(nd.Arg1)
					nd.Arg2 = mv(nd.Arg2)
				case OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpGCV6TypeHeader, OpGCV6RefFunc, OpGCV6StructAlloc:
				case OpLoad:
					nd.Arg0 = mv(nd.Arg0)
					if nd.Sub&MemConstBaseFlag != 0 {
						nd.Arg2 = mv(nd.Arg2)
					}
				case OpStore:
					nd.Arg0 = mv(nd.Arg0)
					nd.Arg1 = mv(nd.Arg1)
					if nd.Sub&MemConstBaseFlag != 0 {
						nd.Arg2 = mv(nd.Arg2)
					}
				default:
					nd.Arg0 = mv(nd.Arg0)
					if nd.Arg1 != NoVal && nd.Op != OpCopy && nd.Op != OpHostBase && nd.Op != OpGlobalSet && nd.Op != OpI32Eqz && nd.Op != OpI64Eqz {
						nd.Arg1 = mv(nd.Arg1)
					}
				}
			}
			curMap := make(map[uint16]uint16, len(phis)+len(origNodes))
			for _, up := range phis {
				curMap[up.phiID] = up.initVal
			}
			mapCur := func(v uint16) uint16 {
				if nv, ok := curMap[v]; ok {
					return nv
				}
				return v
			}
			for _, nid := range origNodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && !nd.Op.IsConst() {
					rewriteNodeArgs(nd, mapCur)
				}
				curMap[nid] = nid
			}
			for iter := int64(1); iter < exactTrips; iter++ {
				nextMap := make(map[uint16]uint16, len(phis)+len(origNodes))
				for _, up := range phis {
					nextMap[up.phiID] = mapCur(up.nextVal)
				}
				mapNext := func(v uint16) uint16 {
					if nv, ok := nextMap[v]; ok {
						return nv
					}
					return v
				}
				for i, nid := range origNodes {
					orig := origSnap[i]
					if orig.Dead {
						continue
					}
					if orig.Op.IsConst() {
						nextMap[nid] = nid
						continue
					}
					c := orig
					c.PhysReg = RegNone
					c.HomeSlot = NoSlot
					rewriteNodeArgs(&c, mapNext)
					newID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, c)
					hdr.Nodes = SlabAppendOne(f.Slab,

						hdr.Nodes, newID)
					nextMap[nid] = newID
				}
				curMap = nextMap
			}
			cloneMap = curMap
			exitID := hdr.Succ1
			if !condTrueLoops {
				exitID = hdr.Succ0
			}
			for _, up := range phis {
				f.Nodes[up.phiID].Dead = true
			}
			hdr.Phis = hdr.Phis[:0]
			hdr.IsLoopHdr = false
			hdr.Term = TermJump
			hdr.Succ0 = exitID
			hdr.Succ1 = NoBlock
			hdr.TermCond = NoVal
			newPreds := hdr.Preds[:0]
			for _, p := range hdr.Preds {
				if p != hdrID {
					newPreds = append(newPreds, p)
				}
			}
			hdr.Preds = newPreds
		} else {
			// Clone hdr.Nodes once for iteration 1, mapping each header Phi -> its iter-0 nextVal.
			cloneMap = make(map[uint16]uint16, len(phis)+len(origNodes))
			for _, up := range phis {
				cloneMap[up.phiID] = up.nextVal
			}
			mapV := func(v uint16) uint16 {
				if v == NoVal {
					return v
				}
				if nv, ok := cloneMap[v]; ok {
					return nv
				}
				return v
			}
			for _, nid := range origNodes {
				orig := f.Nodes[nid]
				if orig.Dead {
					continue
				}
				if orig.Op.IsConst() {
					cloneMap[nid] = nid
					continue
				}
				c := orig
				c.PhysReg = RegNone
				c.HomeSlot = NoSlot
				switch c.Op {
				case OpSelect, OpV128Ternary, OpMemCopy, OpMemFill:
					c.Arg0 = mapV(c.Arg0)
					c.Arg1 = mapV(c.Arg1)
					c.Arg2 = mapV(c.Arg2)
				case OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128:
				case OpLoad:
					c.Arg0 = mapV(c.Arg0)
					if c.Sub&MemConstBaseFlag != 0 {
						c.Arg2 = mapV(c.Arg2)
					}
				case OpStore:
					c.Arg0 = mapV(c.Arg0)
					c.Arg1 = mapV(c.Arg1)
					if c.Sub&MemConstBaseFlag != 0 {
						c.Arg2 = mapV(c.Arg2)
					}
				default:
					c.Arg0 = mapV(c.Arg0)
					if c.Arg1 != NoVal && c.Op != OpCopy && c.Op != OpHostBase && c.Op != OpGlobalSet && c.Op != OpI32Eqz && c.Op != OpI64Eqz {
						c.Arg1 = mapV(c.Arg1)
					}
					// Fold chained constant IV updates: (x + C1) + C2 -> x + (C1 + C2)
					// so iter-0's dead IV increment is eliminated by runDCE!
					if c.Op == OpI32Add && f.Nodes[c.Arg1].Op == OpConstI32 && f.Nodes[c.Arg0].Op == OpI32Add && f.Nodes[f.Nodes[c.Arg0].Arg1].Op == OpConstI32 {
						sum := uint32(f.Nodes[f.Nodes[c.Arg0].Arg1].Imm64) + uint32(f.Nodes[c.Arg1].Imm64)
						cNew := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: uint64(sum), Block: hdrID,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
							})
						hdr.Nodes = SlabAppendOne(f.Slab,

							hdr.Nodes, cNew)
						c.Arg0 = f.Nodes[c.Arg0].Arg0
						c.Arg1 = cNew
					} else if c.Op == OpI64Add && f.Nodes[c.Arg1].Op == OpConstI64 && f.Nodes[c.Arg0].Op == OpI64Add && f.Nodes[f.Nodes[c.Arg0].Arg1].Op == OpConstI64 {
						sum := f.Nodes[f.Nodes[c.Arg0].Arg1].Imm64 + f.Nodes[c.Arg1].Imm64
						cNew := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI64, Typ: MtI64, Imm64: sum, Block: hdrID,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
							})
						hdr.Nodes = SlabAppendOne(f.Slab,

							hdr.Nodes, cNew)
						c.Arg0 = f.Nodes[c.Arg0].Arg0
						c.Arg1 = cNew
					}
				}
				// Fold 64-bit host-pointer offset adds directly into iter-1 loads/stores:
				// load([p + C1] + off) -> load([p] + (off + C1)) so iter-0 & iter-1 pair into LDP/STP!
				if (c.Op == OpLoad || c.Op == OpStore) && c.Sub&MemHostBaseFlag != 0 && c.Arg0 != NoVal {
					aNd := &f.Nodes[c.Arg0]
					if aNd.Op == OpI64Add && aNd.Arg1 != NoVal && f.Nodes[aNd.Arg1].Op == OpConstI64 {
						addC := int64(f.Nodes[aNd.Arg1].Imm64)
						if addC > 0 && addC <= 4095 {
							newOff := uint64(c.Imm32) + uint64(addC)
							if newOff <= 0xFFFF && f.target().OffEncodable(c.Sub&^MemFlagMask, uint32(newOff)) {
								c.Arg0 = aNd.Arg0
								c.Imm32 = uint32(newOff)
							}
						}
					}
				}
				newID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, c)
				hdr.Nodes = SlabAppendOne(f.Slab,

					hdr.Nodes, newID)
				cloneMap[nid] = newID
			}

			// Update hdr.TermCond to iteration-1's comparison and backedge Phi inputs to iter-1 nextVals.
			hdr.TermCond = mapV(hdr.TermCond)
			for _, up := range phis {
				p := &f.Phis[f.Nodes[up.phiID].Arg0]
				for k := uint16(0); k < p.InCount; k++ {
					inp := &f.PhiInputs[p.InStart+uint32(k)]
					if inp.Pred == hdrID {
						inp.Val = mapV(up.nextVal)
					}
				}
			}
		}

		// Rewrite any outside uses (in blocks != hdrID, or Phi inputs from pred == hdrID)
		// of hdr.Phis -> iter-0 nextVal and hdr.Nodes -> iter-1 cloneMap[nid].
		if !outUsesBuilt {
			outUses = f.buildOutUseIndex()
			outUsesBuilt = true
		}
		if len(useBlkEpoch) < len(f.Blocks) {
			useBlkEpoch = SlabMake[uint32](f.TmpSlab, len(f.Blocks)+32)
			curUseEp = 0
		}
		curUseEp++
		candBlks = candBlks[:0]
		for oldV := range cloneMap {
			outUses.forEachUseBlock(oldV, func(bid uint16) {
				if bid != hdrID && int(bid) < len(useBlkEpoch) && useBlkEpoch[bid] != curUseEp {
					useBlkEpoch[bid] = curUseEp
					candBlks = append(candBlks, bid)
				}
			})
		}
		subOut := func(v uint16) uint16 {
			if nv, ok := cloneMap[v]; ok {
				return nv
			}
			return v
		}
		for _, bid := range candBlks {
			b := &f.Blocks[bid]
			subAndTrack := func(v uint16) uint16 {
				if nv, ok := cloneMap[v]; ok {
					if nv != v {
						outUses.addExtra(nv, bid)
					}
					return nv
				}
				return v
			}
			_ = subOut
			if b.TermCond != NoVal {
				b.TermCond = subAndTrack(b.TermCond)
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				f.RemapNodeArgs(nd, subAndTrack)
			}
			for _, pnid := range b.Phis {
				if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
					continue
				}
				p := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < p.InCount; k++ {
					inp := &f.PhiInputs[p.InStart+uint32(k)]
					inp.Val = subAndTrack(inp.Val)
				}
			}
		}
		unrolledAny = true
	}
	return unrolledAny
}
func (f *zColdFunc) foldUnrolledConstants() bool {
	changed := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for ni := 0; ni < len(b.Nodes); ni++ {
			nid := b.Nodes[ni]
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			a0, a1 := nd.Arg0, nd.Arg1
			var c0, c1 uint64
			has0 := a0 != NoVal && int(a0) < len(f.Nodes) && (f.Nodes[a0].Op == OpConstI32 || f.Nodes[a0].Op == OpConstI64)
			if has0 {
				c0 = f.Nodes[a0].Imm64
			}
			has1 := a1 != NoVal && int(a1) < len(f.Nodes) && (f.Nodes[a1].Op == OpConstI32 || f.Nodes[a1].Op == OpConstI64)
			if has1 {
				c1 = f.Nodes[a1].Imm64
			}
			setConst32 := func(v uint32) {
				nd.Op = OpConstI32
				nd.Typ = MtI32
				nd.Imm64 = uint64(v)
				nd.Arg0 = NoVal
				nd.Arg1 = NoVal
				nd.Arg2 = NoVal
				nd.Remat = true
				changed = true
			}
			setConst64 := func(v uint64) {
				nd.Op = OpConstI64
				nd.Typ = MtI64
				nd.Imm64 = v
				nd.Arg0 = NoVal
				nd.Arg1 = NoVal
				nd.Arg2 = NoVal
				nd.Remat = true
				changed = true
			}
			setCopy := func(src uint16) {
				nd.Op = OpCopy
				nd.Arg0 = src
				nd.Arg1 = NoVal
				nd.Arg2 = NoVal
				changed = true
			}
			switch nd.Op {
			case OpCopy:
				if has0 {
					if f.Nodes[a0].Op == OpConstI32 {
						setConst32(uint32(c0))
					} else {
						setConst64(c0)
					}
				}
			case OpI64ExtendI32S:
				if has0 {
					setConst64(uint64(int64(int32(uint32(c0)))))
				}
			case OpI64ExtendI32U:
				if has0 {
					setConst64(uint64(uint32(c0)))
				}
			case OpI32WrapI64:
				if has0 {
					setConst32(uint32(c0))
				}
			case OpI32Eqz:
				if has0 {
					if uint32(c0) == 0 {
						setConst32(1)
					} else {
						setConst32(0)
					}
				}
			case OpI32Add:
				if has0 && has1 {
					setConst32(uint32(c0) + uint32(c1))
				} else if has1 && uint32(c1) == 0 {
					setCopy(a0)
				} else if has0 && uint32(c0) == 0 {
					setCopy(a1)
				} else if (has0 || has1) && len(f.Nodes) < MaxNodes-2 {
					x, k2 := a0, uint32(c1)
					if has0 {
						x, k2 = a1, uint32(c0)
					}
					xn := &f.Nodes[x]
					if !xn.Dead && xn.Op == OpI32Add && xn.Arg0 != NoVal && xn.Arg1 != NoVal {
						var base uint16 = NoVal
						var k1 uint32
						if f.Nodes[xn.Arg1].Op == OpConstI32 && !f.Nodes[xn.Arg0].Op.IsConst() {
							base, k1 = xn.Arg0, uint32(f.Nodes[xn.Arg1].Imm64)
						} else if f.Nodes[xn.Arg0].Op == OpConstI32 && !f.Nodes[xn.Arg1].Op.IsConst() {
							base, k1 = xn.Arg1, uint32(f.Nodes[xn.Arg0].Imm64)
						}
						if base != NoVal {
							sum := k1 + k2
							if sum == 0 {
								setCopy(base)
							} else {
								cID := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpConstI32, Typ: MtI32, Imm64: uint64(sum),
										Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
										Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
									})
								b.Nodes = SlabAppendOne(f.Slab,

									b.Nodes, 0)
								copy(b.Nodes[ni+1:], b.Nodes[ni:])
								b.Nodes[ni] = cID
								ni++
								nd = &f.Nodes[nid]
								nd.Arg0 = base
								nd.Arg1 = cID
								changed = true
							}
						}
					}
				}
			case OpI32Sub:
				if has0 && has1 {
					setConst32(uint32(c0) - uint32(c1))
				} else if has1 && uint32(c1) == 0 {
					setCopy(a0)
				}
			case OpI32Mul:
				if has0 && has1 {
					setConst32(uint32(c0) * uint32(c1))
				} else if (has1 && uint32(c1) == 0) || (has0 && uint32(c0) == 0) {
					setConst32(0)
				} else if has1 && uint32(c1) == 1 {
					setCopy(a0)
				} else if has0 && uint32(c0) == 1 {
					setCopy(a1)
				} else if (has0 || has1) && len(f.Nodes) < MaxNodes-4 {
					x, k2, k2ID := a0, uint32(c1), a1
					if has0 {
						x, k2, k2ID = a1, uint32(c0), a0
					}
					if k2 > 1 && (k2&(k2-1)) == 0 {
						cID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: uint64(bits.TrailingZeros32(k2)),
								Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
								Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
							})
						b.Nodes = SlabAppendOne(f.Slab,

							b.Nodes, 0)
						copy(b.Nodes[ni+1:], b.Nodes[ni:])
						b.Nodes[ni] = cID
						ni++
						nd = &f.Nodes[nid]
						nd.Op = OpI32Shl
						nd.Arg0 = x
						nd.Arg1 = cID
						changed = true
					} else {
						xn := &f.Nodes[x]
						if !xn.Dead && xn.Op == OpI32Add && xn.Arg0 != NoVal && xn.Arg1 != NoVal {
							var base uint16 = NoVal
							var k1 uint32
							if f.Nodes[xn.Arg1].Op == OpConstI32 && !f.Nodes[xn.Arg0].Op.IsConst() {
								base, k1 = xn.Arg0, uint32(f.Nodes[xn.Arg1].Imm64)
							} else if f.Nodes[xn.Arg0].Op == OpConstI32 && !f.Nodes[xn.Arg1].Op.IsConst() {
								base, k1 = xn.Arg1, uint32(f.Nodes[xn.Arg0].Imm64)
							}
							if base != NoVal {
								mulID := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI32Mul, Typ: MtI32,
										Arg0: base, Arg1: k2ID, Arg2: NoVal,
										Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
									})
								b.Nodes = SlabAppendOne(f.Slab,

									b.Nodes, 0)
								copy(b.Nodes[ni+1:], b.Nodes[ni:])
								b.Nodes[ni] = mulID
								ni++
								cID := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpConstI32, Typ: MtI32, Imm64: uint64(k1 * k2),
										Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
										Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
									})
								b.Nodes = SlabAppendOne(f.Slab,

									b.Nodes, 0)
								copy(b.Nodes[ni+1:], b.Nodes[ni:])
								b.Nodes[ni] = cID
								ni++
								nd = &f.Nodes[nid]
								nd.Op = OpI32Add
								nd.Arg0 = mulID
								nd.Arg1 = cID
								changed = true
							}
						}
					}
				}
			case OpI32Shl:
				if has0 && has1 {
					setConst32(uint32(c0) << (uint32(c1) & 31))
				} else if has1 && (uint32(c1)&31) == 0 {
					setCopy(a0)
				} else if has1 && !has0 && len(f.Nodes) < MaxNodes-4 {
					sh := uint32(c1) & 31
					xn := &f.Nodes[a0]
					if !xn.Dead && xn.Op == OpI32Shl && xn.Arg0 != NoVal && xn.Arg1 != NoVal && f.Nodes[xn.Arg1].Op == OpConstI32 {
						sh1 := uint32(f.Nodes[xn.Arg1].Imm64) & 31
						if sh1+sh >= 32 {
							setConst32(0)
						} else {
							cID := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpConstI32, Typ: MtI32, Imm64: uint64(sh1 + sh),
									Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
									Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
								})
							b.Nodes = SlabAppendOne(f.Slab,

								b.Nodes, 0)
							copy(b.Nodes[ni+1:], b.Nodes[ni:])
							b.Nodes[ni] = cID
							ni++
							nd = &f.Nodes[nid]
							nd.Arg0 = xn.Arg0
							nd.Arg1 = cID
							changed = true
						}
					} else if !xn.Dead && xn.Op == OpI32Add && xn.Arg0 != NoVal && xn.Arg1 != NoVal {
						var base uint16 = NoVal
						var k1 uint32
						if f.Nodes[xn.Arg1].Op == OpConstI32 && !f.Nodes[xn.Arg0].Op.IsConst() {
							base, k1 = xn.Arg0, uint32(f.Nodes[xn.Arg1].Imm64)
						} else if f.Nodes[xn.Arg0].Op == OpConstI32 && !f.Nodes[xn.Arg1].Op.IsConst() {
							base, k1 = xn.Arg1, uint32(f.Nodes[xn.Arg0].Imm64)
						}
						if base != NoVal {
							shlID := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpI32Shl, Typ: MtI32,
									Arg0: base, Arg1: a1, Arg2: NoVal,
									Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
								})
							b.Nodes = SlabAppendOne(f.Slab,

								b.Nodes, 0)
							copy(b.Nodes[ni+1:], b.Nodes[ni:])
							b.Nodes[ni] = shlID
							ni++
							cID := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpConstI32, Typ: MtI32, Imm64: uint64(k1 << sh),
									Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
									Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
								})
							b.Nodes = SlabAppendOne(f.Slab,

								b.Nodes, 0)
							copy(b.Nodes[ni+1:], b.Nodes[ni:])
							b.Nodes[ni] = cID
							ni++
							nd = &f.Nodes[nid]
							nd.Op = OpI32Add
							nd.Arg0 = shlID
							nd.Arg1 = cID
							changed = true
						}
					}
				}
			case OpI32ShrS:
				if has0 && has1 {
					setConst32(uint32(int32(uint32(c0)) >> (uint32(c1) & 31)))
				} else if has1 && (uint32(c1)&31) == 0 {
					setCopy(a0)
				}
			case OpI32ShrU:
				if has0 && has1 {
					setConst32(uint32(c0) >> (uint32(c1) & 31))
				} else if has1 && (uint32(c1)&31) == 0 {
					setCopy(a0)
				}
			case OpI32And:
				if has0 && has1 {
					setConst32(uint32(c0) & uint32(c1))
				} else if (has1 && uint32(c1) == 0) || (has0 && uint32(c0) == 0) {
					setConst32(0)
				} else if has1 && uint32(c1) == 0xFFFFFFFF {
					setCopy(a0)
				} else if has0 && uint32(c0) == 0xFFFFFFFF {
					setCopy(a1)
				} else if has1 && uint32(c1) == 1 && f.Nodes[a0].Op.IsCompare() {
					setCopy(a0)
				} else if has0 && uint32(c0) == 1 && f.Nodes[a1].Op.IsCompare() {
					setCopy(a1)
				}
			case OpI32Or:
				if has0 && has1 {
					setConst32(uint32(c0) | uint32(c1))
				} else if has1 && uint32(c1) == 0 {
					setCopy(a0)
				} else if has0 && uint32(c0) == 0 {
					setCopy(a1)
				}
			case OpI32Xor:
				if has0 && has1 {
					setConst32(uint32(c0) ^ uint32(c1))
				} else if has1 && uint32(c1) == 0 {
					setCopy(a0)
				} else if has0 && uint32(c0) == 0 {
					setCopy(a1)
				}
			case OpI32DivS:
				if has0 && has1 {
					d := int32(uint32(c1))
					n := int32(uint32(c0))
					if d != 0 && !(n == -0x80000000 && d == -1) {
						setConst32(uint32(n / d))
					}
				}
			case OpI32DivU:
				if has0 && has1 && uint32(c1) != 0 {
					setConst32(uint32(c0) / uint32(c1))
				}
			case OpI32RemS:
				if has0 && has1 {
					d := int32(uint32(c1))
					n := int32(uint32(c0))
					if d != 0 && !(n == -0x80000000 && d == -1) {
						setConst32(uint32(n % d))
					}
				}
			case OpI32RemU:
				if has0 && has1 && uint32(c1) != 0 {
					setConst32(uint32(c0) % uint32(c1))
				}
			case OpI64Add:
				if has0 && has1 {
					setConst64(c0 + c1)
				}
			case OpI64Sub:
				if has0 && has1 {
					setConst64(c0 - c1)
				}
			case OpI64Mul:
				if has0 && has1 {
					setConst64(c0 * c1)
				}
			case OpI32Umulh:
				if has0 && has1 && nd.Sub < 32 {
					setConst32(uint32((uint64(uint32(c0)) * uint64(uint32(c1))) >> (32 + uint(nd.Sub))))
				}
			case OpI32Smulh:
				if has0 && has1 && nd.Sub < 32 {
					setConst32(uint32(int32((int64(int32(c0)) * int64(int32(c1))) >> (32 + uint(nd.Sub)))))
				}
			case OpI64Umulh:
				if has0 && has1 && nd.Sub < 64 {
					hi, _ := bits.Mul64(c0, c1)
					setConst64(hi >> uint(nd.Sub))
				}
			case OpI64Smulh:
				if has0 && has1 && nd.Sub < 64 {
					hi, _ := bits.Mul64(c0, c1)
					if int64(c0) < 0 {
						hi -= c1
					}
					if int64(c1) < 0 {
						hi -= c0
					}
					setConst64(uint64(int64(hi) >> uint(nd.Sub)))
				}
			case OpI64ShrS:
				if has0 && has1 {
					setConst64(uint64(int64(c0) >> (c1 & 63)))
				}
			case OpI64ShrU:
				if has0 && has1 {
					setConst64(c0 >> (c1 & 63))
				}
			case OpI64Shl:
				if has0 && has1 {
					setConst64(c0 << (c1 & 63))
				}
			case OpI64And:
				if has0 && has1 {
					setConst64(c0 & c1)
				}
			case OpI32Eq, OpI32Ne, OpI32LtS, OpI32LeS, OpI32GtS, OpI32GeS, OpI32LtU, OpI32LeU, OpI32GtU, OpI32GeU:
				if has0 && has1 {
					u0, u1 := uint32(c0), uint32(c1)
					var res bool
					switch nd.Op {
					case OpI32Eq:
						res = u0 == u1
					case OpI32Ne:
						res = u0 != u1
					case OpI32LtS:
						res = int32(u0) < int32(u1)
					case OpI32LeS:
						res = int32(u0) <= int32(u1)
					case OpI32GtS:
						res = int32(u0) > int32(u1)
					case OpI32GeS:
						res = int32(u0) >= int32(u1)
					case OpI32LtU:
						res = u0 < u1
					case OpI32LeU:
						res = u0 <= u1
					case OpI32GtU:
						res = u0 > u1
					case OpI32GeU:
						res = u0 >= u1
					}
					if res {
						setConst32(1)
					} else {
						setConst32(0)
					}
				}
			}
		}
	}
	if changed {
		resolve := func(v uint16) uint16 {
			for steps := 0; steps < 8 && v != NoVal && int(v) < len(f.Nodes); steps++ {
				if f.Nodes[v].Op != OpCopy || f.Nodes[v].Arg0 == NoVal {
					break
				}
				v = f.Nodes[v].Arg0
			}
			return v
		}
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			for _, pnid := range b.Phis {
				if f.Nodes[pnid].Dead {
					continue
				}
				p := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < p.InCount; k++ {
					pIn := &f.PhiInputs[p.InStart+uint32(k)]
					pIn.Val = resolve(pIn.Val)
				}
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				switch nd.Op {
				case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
					nd.Arg0 = resolve(nd.Arg0)
					nd.Arg1 = resolve(nd.Arg1)
					nd.Arg2 = resolve(nd.Arg2)
				case OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpGCV6TypeHeader, OpGCV6RefFunc, OpGCV6StructAlloc:
				case OpLoad:
					nd.Arg0 = resolve(nd.Arg0)
					if nd.Sub&MemConstBaseFlag != 0 {
						nd.Arg2 = resolve(nd.Arg2)
					}
					if (nd.Sub&MemScaledIdxFlag != 0 || nd.MemScale() != 0) && nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Op == OpConstI32 && len(f.Nodes) < MaxNodes-2 {
						shift := uint(nd.MemScale())
						if shift == 0 && nd.Sub&MemScaledIdxFlag != 0 {
							switch MemSizeBytes(nd.Sub &^ MemFlagMask) {
							case 2:
								shift = 1
							case 4:
								shift = 2
							case 8:
								shift = 3
							}
						}
						scaled := uint32(f.Nodes[nd.Arg0].Imm64) << shift
						cID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: uint64(scaled),
								Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
								Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
							})
						nd = &f.Nodes[nid]
						nd.Arg0 = cID
						nd.Sub &^= MemScaledIdxFlag
						nd.SetMemScale(0)
					}
				case OpStore:
					nd.Arg0 = resolve(nd.Arg0)
					nd.Arg1 = resolve(nd.Arg1)
					if nd.Sub&MemConstBaseFlag != 0 {
						nd.Arg2 = resolve(nd.Arg2)
					}
					if (nd.Sub&MemScaledIdxFlag != 0 || nd.MemScale() != 0) && nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Op == OpConstI32 && len(f.Nodes) < MaxNodes-2 {
						shift := uint(nd.MemScale())
						if shift == 0 && nd.Sub&MemScaledIdxFlag != 0 {
							switch MemSizeBytes(nd.Sub &^ MemFlagMask) {
							case 2:
								shift = 1
							case 4:
								shift = 2
							case 8:
								shift = 3
							}
						}
						scaled := uint32(f.Nodes[nd.Arg0].Imm64) << shift
						cID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: uint64(scaled),
								Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
								Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
							})
						nd = &f.Nodes[nid]
						nd.Arg0 = cID
						nd.Sub &^= MemScaledIdxFlag
						nd.SetMemScale(0)
					}
				case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpReturn:
					for k := uint16(0); k < nd.Arg1; k++ {
						f.ExtraArgs[nd.Arg0+k] = resolve(f.ExtraArgs[nd.Arg0+k])
					}
					if nd.Op == OpCallIndirect && nd.Arg2 != NoVal {
						nd.Arg2 = resolve(nd.Arg2)
					}
				default:
					nd.Arg0 = resolve(nd.Arg0)
					if nd.Arg1 != NoVal && nd.Op != OpCopy && nd.Op != OpHostBase && nd.Op != OpGlobalSet && nd.Op != OpI32Eqz && nd.Op != OpI64Eqz {
						nd.Arg1 = resolve(nd.Arg1)
					}
				}
			}
			if b.TermCond != NoVal {
				b.TermCond = resolve(b.TermCond)
			}
		}
	}
	return changed
}

//go:noinline
func (f *zRareFunc) dupTinyLoopLatches() {
	if len(f.Blocks) < 4 || len(f.RPO) < 4 {
		return
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	nBlocks := len(f.Blocks)
	rpoIdx := SlabMakeNoZero[int](f.TmpSlab, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}
	var outUses irOutUseIndex
	outUsesBuilt := false
	useBlkEpoch := SlabMake[uint32](f.TmpSlab, nBlocks)
	var curUseEp uint32
	candBlks := SlabCap[uint16](f.TmpSlab, 16)

	changed := false
	for _, latchID := range f.RPO {
		latch := &f.Blocks[latchID]
		if latch.Term != TermBranch || latch.Succ0 == latch.Succ1 ||
			latch.Succ0 == NoBlock || latch.Succ1 == NoBlock ||
			len(latch.Preds) != 2 {
			continue
		}
		var hdrID, exitID uint16 = NoBlock, NoBlock
		if f.Blocks[latch.Succ0].IsLoopHdr && rpoIdx[latch.Succ0] >= 0 && rpoIdx[latch.Succ0] < rpoIdx[latchID] {
			hdrID, exitID = latch.Succ0, latch.Succ1
		} else if f.Blocks[latch.Succ1].IsLoopHdr && rpoIdx[latch.Succ1] >= 0 && rpoIdx[latch.Succ1] < rpoIdx[latchID] {
			hdrID, exitID = latch.Succ1, latch.Succ0
		} else {
			continue
		}
		if hdrID == latchID || exitID == latchID || exitID == hdrID {
			continue
		}
		if len(f.Blocks[hdrID].Preds) != 2 ||
			f.Blocks[hdrID].LoopDepth != latch.LoopDepth {
			continue
		}
		if len(f.Blocks[exitID].Preds) != 1 || f.Blocks[exitID].Preds[0] != latchID {
			continue
		}
		// Pick the non-fallthrough predecessor that jumps unconditionally to latchID.
		var predJ uint16 = NoBlock
		var predF uint16 = NoBlock
		p0, p1 := latch.Preds[0], latch.Preds[1]
		if f.Blocks[p0].Term == TermJump && f.Blocks[p0].Succ0 == latchID && rpoIdx[p0]+1 != rpoIdx[latchID] {
			predJ, predF = p0, p1
		} else if f.Blocks[p1].Term == TermJump && f.Blocks[p1].Succ0 == latchID && rpoIdx[p1]+1 != rpoIdx[latchID] {
			predJ, predF = p1, p0
		} else {
			continue
		}
		if predJ == hdrID || predJ == latchID || predJ == exitID || rpoIdx[predJ] < rpoIdx[hdrID] ||
			f.Blocks[predJ].LoopDepth != latch.LoopDepth || f.Blocks[predF].LoopDepth != latch.LoopDepth {
			continue
		}

		// Verify latch contains only <= 6 tiny pure nodes.
		liveCount := 0
		pureOK := true
		for _, nid := range latch.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op == OpPhi {
				continue
			}
			if !nd.Op.IsPure() || nd.Op == OpParam {
				pureOK = false
				break
			}
			liveCount++
		}
		if !pureOK || liveCount == 0 || liveCount > 6 {
			continue
		}
		if len(f.Nodes)+liveCount+len(latch.Phis)+8 >= int(NoVal) {
			continue
		}

		// Map each latch phi to its incoming value from predJ.
		type kvPair struct{ old, nw uint16 }
		var cloneBuf [32]kvPair
		clonePairs := cloneBuf[:0]
		var cloneBig map[uint16]uint16
		addClone := func(old, nw uint16) {
			if cloneBig != nil {
				cloneBig[old] = nw
				return
			}
			if len(clonePairs) < len(cloneBuf) {
				clonePairs = append(clonePairs, kvPair{old, nw})
				return
			}
			cloneBig = make(map[uint16]uint16, len(clonePairs)+8)
			for _, p := range clonePairs {
				cloneBig[p.old] = p.nw
			}
			cloneBig[old] = nw
		}
		lookupClone := func(v uint16) (uint16, bool) {
			if cloneBig != nil {
				nv, ok := cloneBig[v]
				return nv, ok
			}
			for _, p := range clonePairs {
				if p.old == v {
					return p.nw, true
				}
			}
			return v, false
		}
		phiOK := true
		for _, pVal := range latch.Phis {
			pNd := &f.Nodes[pVal]
			if pNd.Dead || pNd.Op != OpPhi {
				continue
			}
			pd := &f.Phis[pNd.Arg0]
			found := NoVal
			for k := uint16(0); k < pd.InCount; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred == predJ {
					found = inp.Val
					break
				}
			}
			if found == NoVal {
				phiOK = false
				break
			}
			addClone(pVal, found)
		}
		if !phiOK {
			continue
		}

		if !outUsesBuilt {
			outUses = f.buildOutUseIndex()
			outUsesBuilt = true
		}

		resolve := func(v uint16) uint16 {
			if nv, ok := lookupClone(v); ok {
				return nv
			}
			return v
		}

		// 1. Clone live latch nodes into predJ.
		pj := &f.Blocks[predJ]
		for _, nid := range latch.Nodes {
			nd := f.Nodes[nid]
			if nd.Dead || nd.Op == OpPhi {
				continue
			}
			nd.Block = predJ
			f.RemapNodeArgs(&nd, resolve)
			cloneID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, nd)
			pj.Nodes = SlabAppendOne(f.Slab,

				pj.Nodes, cloneID)
			addClone(nid, cloneID)
		}
		pj.Term = TermBranch
		pj.TermCond = resolve(latch.TermCond)
		pj.Succ0 = latch.Succ0
		pj.Succ1 = latch.Succ1
		outUses.recordBlockUses(f.Func, predJ)

		// 2. Update CFG predecessors.
		latch.Preds = latch.Preds[:1]
		latch.Preds[0] = predF
		f.Blocks[hdrID].Preds = SlabAppendOne(f.Slab,

			f.Blocks[hdrID].Preds, predJ)
		f.Blocks[exitID].Preds = SlabAppendOne(f.Slab,

			f.Blocks[exitID].Preds, predJ)

		// 3. Remove predJ from latch.Phis (leaving predF only).
		for _, pVal := range latch.Phis {
			pNd := &f.Nodes[pVal]
			if pNd.Dead || pNd.Op != OpPhi {
				continue
			}
			pd := &f.Phis[pNd.Arg0]
			w := uint16(0)
			for k := uint16(0); k < pd.InCount; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred != predJ {
					f.PhiInputs[pd.InStart+uint32(w)] = inp
					w++
				}
			}
			pd.InCount = w
		}

		// 4. Add predJ incoming edge to hdrID phis and existing exitID phis.
		for _, pVal := range f.Blocks[hdrID].Phis {
			pNd := &f.Nodes[pVal]
			if pNd.Dead || pNd.Op != OpPhi {
				continue
			}
			pd := &f.Phis[pNd.Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred == latchID {
					nv := resolve(inp.Val)
					f.AppendPhiInputAlloc(pNd.Arg0, predJ, nv)
					if nv != NoVal && f.Nodes[nv].Block != hdrID {
						outUses.addExtra(nv, hdrID)
					}
					break
				}
			}
		}
		for _, pVal := range f.Blocks[exitID].Phis {
			pNd := &f.Nodes[pVal]
			if pNd.Dead || pNd.Op != OpPhi {
				continue
			}
			pd := &f.Phis[pNd.Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred == latchID {
					nv := resolve(inp.Val)
					f.AppendPhiInputAlloc(pNd.Arg0, predJ, nv)
					if nv != NoVal && f.Nodes[nv].Block != exitID {
						outUses.addExtra(nv, exitID)
					}
					break
				}
			}
		}

		// 5. If any value defined in latch (phi or node) is used outside
		//    {latchID, predJ} (excluding hdrID.Phis and exitID.Phis), create a
		//    merge phi in exitID and rewrite only those candidate blocks.
		curUseEp++
		candBlks = candBlks[:0]
		collectFor := func(oldV uint16) {
			outUses.forEachUseBlock(oldV, func(bid uint16) {
				if bid == latchID || bid == predJ {
					return
				}
				if int(bid) < len(useBlkEpoch) && useBlkEpoch[bid] != curUseEp {
					useBlkEpoch[bid] = curUseEp
					candBlks = append(candBlks, bid)
				}
			})
		}
		if cloneBig != nil {
			for oldV := range cloneBig {
				collectFor(oldV)
			}
		} else {
			for _, p := range clonePairs {
				collectFor(p.old)
			}
		}
		if len(candBlks) > 0 {
			if len(candBlks) > 1 {
				sortU16(candBlks)
			}
			exitPhiFor := make(map[uint16]uint16, 4)
			var curBid uint16
			getExitPhi := func(v uint16) uint16 {
				if _, isLatchDef := lookupClone(v); !isLatchDef {
					return v
				}
				if ep, ok := exitPhiFor[v]; ok {
					outUses.addExtra(ep, curBid)
					return ep
				}
				phiIdx := uint16(len(f.Phis))
				inStart := uint32(len(f.PhiInputs))
				rv := resolve(v)
				f.PhiInputs = SlabAppend(f.Slab,

					f.PhiInputs,
					PhiInput{Pred: latchID, Val: v},
					PhiInput{Pred: predJ, Val: rv},
				)
				epVal := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op:      OpPhi,
						Typ:     f.Nodes[v].Typ,
						Arg0:    phiIdx,
						Arg1:    NoVal,
						Arg2:    NoVal,
						Block:   exitID,
						IsGCRef: f.Nodes[v].IsGCRef,
						RefKind: f.Nodes[v].RefKind,
					})
				f.Phis = SlabAppendOne(f.Slab,

					f.Phis, PhiDesc{
						ValID:   epVal,
						Local:   0xFFFF,
						Typ:     f.Nodes[v].Typ,
						Block:   exitID,
						InStart: inStart,
						InCount: 2,
						InCap:   2,
					})
				f.Blocks[exitID].Phis = SlabAppendOne(f.Slab,

					f.Blocks[exitID].Phis, epVal)
				exitPhiFor[v] = epVal
				outUses.addExtra(epVal, curBid)
				return epVal
			}
			for _, bid := range candBlks {
				curBid = bid
				if tc := f.Blocks[bid].TermCond; tc != NoVal {
					f.Blocks[bid].TermCond = getExitPhi(tc)
				}
				for _, nid := range f.Blocks[bid].Nodes {
					if f.Nodes[nid].Dead || f.Nodes[nid].Op == OpPhi {
						continue
					}
					tmp := f.Nodes[nid]
					f.RemapNodeArgs(&tmp, getExitPhi)
					f.Nodes[nid] = tmp
				}
				if bid != hdrID && bid != exitID {
					for _, pVal := range f.Blocks[bid].Phis {
						if f.Nodes[pVal].Dead || f.Nodes[pVal].Op != OpPhi {
							continue
						}
						phiIdx := f.Nodes[pVal].Arg0
						inStart := f.Phis[phiIdx].InStart
						inCount := f.Phis[phiIdx].InCount
						for k := uint16(0); k < inCount; k++ {
							oldV := f.PhiInputs[inStart+uint32(k)].Val
							if oldV != NoVal {
								newV := getExitPhi(oldV)
								f.PhiInputs[inStart+uint32(k)].Val = newV
							}
						}
					}
				}
			}
		}

		changed = true
	}
	if changed {
		f.ComputeRPO()
	}
}

// unrollDynamicCountedLoops unrolls single-block runtime-counted inner loops
// into a single 4x main loop block (one branch and one IV update per 4
// iterations) followed by the original 1x scalar remainder loop. Keeping all
// 4 iterations inside one basic block exposes consecutive load/store offset
// folding, ARM64 LDP/STP pair fusion, and SLP NEON/AVX2 auto-vectorization.
//
//go:noinline
func (f *zColdFunc) unrollDynamicCountedLoops(factor int, guardMode bool) bool {
	if (factor != 4 && factor != 2) || len(f.Blocks) < 2 || len(f.RPO) < 2 || len(f.Nodes) >= MaxNodes-256 || len(f.Blocks) >= MaxBlocks-8 {
		return false
	}
	changed := false
	origRPOMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(origRPOMark)
	origRPO := SlabMakeNoZero[uint16](f.TmpSlab, len(f.RPO))
	copy(origRPO, f.RPO)

	for _, hdrID := range origRPO {
		if len(f.Nodes) >= MaxNodes-256 || len(f.Blocks) >= MaxBlocks-8 {
			break
		}
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || hdr.Unrolled || hdr.Term != TermBranch || len(hdr.Preds) != 2 || hdr.TermCond == NoVal {
			continue
		}
		var condTrueLoops bool
		var exitID uint16
		if hdr.Succ0 == hdrID && hdr.Succ1 != hdrID && hdr.Succ1 != NoBlock {
			condTrueLoops = true
			exitID = hdr.Succ1
		} else if hdr.Succ1 == hdrID && hdr.Succ0 != hdrID && hdr.Succ0 != NoBlock {
			condTrueLoops = false
			exitID = hdr.Succ0
		} else {
			continue
		}
		var preID uint16 = NoBlock
		if hdr.Preds[0] == hdrID && hdr.Preds[1] != hdrID {
			preID = hdr.Preds[1]
		} else if hdr.Preds[1] == hdrID && hdr.Preds[0] != hdrID {
			preID = hdr.Preds[0]
		} else {
			continue
		}
		if preID == NoBlock {
			continue
		}
		preTerm := f.Blocks[preID].Term
		if preTerm == TermJump {
			if f.Blocks[preID].Succ0 != hdrID {
				continue
			}
		} else if preTerm == TermBranch {
			if f.Blocks[preID].Succ0 == f.Blocks[preID].Succ1 ||
				(f.Blocks[preID].Succ0 != hdrID && f.Blocks[preID].Succ1 != hdrID) ||
				len(f.Blocks) >= MaxBlocks-9 {
				continue
			}
		} else {
			continue
		}
		if f.IsVectorizableLoop(hdrID) {
			continue
		}

		// Collect live phis.
		type dPhi struct {
			id, initV, nextV uint16
		}
		var phis [14]dPhi
		maxPhis := 10
		if f.targetArch() == ArchARM64 && factor == 2 {
			maxPhis = 14
		} else if f.targetArch() == ArchAMD64 {
			if factor == 4 {
				maxPhis = 6
			} else {
				maxPhis = 7
			}
		}
		nPhis := 0
		okPhis := true
		for _, pnid := range hdr.Phis {
			pn := &f.Nodes[pnid]
			if pn.Dead {
				continue
			}
			if pn.Op != OpPhi || nPhis >= maxPhis {
				okPhis = false
				break
			}
			p := &f.Phis[pn.Arg0]
			var initV, nextV uint16 = NoVal, NoVal
			for k := uint16(0); k < p.InCount; k++ {
				inp := f.PhiInputs[p.InStart+uint32(k)]
				if inp.Pred == preID {
					initV = inp.Val
				} else if inp.Pred == hdrID {
					nextV = inp.Val
				}
			}
			if initV == NoVal || nextV == NoVal {
				okPhis = false
				break
			}
			phis[nPhis] = dPhi{id: pnid, initV: initV, nextV: nextV}
			nPhis++
		}
		if !okPhis || nPhis == 0 {
			continue
		}

		// Require compact, call-free body (<= 24 live non-const nodes for 4x,
		// <= 36 for 2x; ARM64's 26 GP + 28 FP regs sustain 32/44 cleanly).
		// Cap 4x unrolling on v128-heavy loops to avoid FP spill explosions.
		maxBody := 24
		maxNoMem := 16
		if factor == 2 {
			maxBody = 36
			maxNoMem = 24
			if f.targetArch() == ArchARM64 {
				maxBody = 44
				maxNoMem = 28
			} else if f.targetArch() == ArchAMD64 {
				maxBody = 28
				maxNoMem = 18
			}
		} else if f.targetArch() == ArchARM64 {
			maxBody = 32
			maxNoMem = 20
		} else if f.targetArch() == ArchAMD64 {
			maxBody = 18
			maxNoMem = 12
		}
		liveBody := 0
		v128Count := 0
		hasMem := false
		okBody := true
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Typ == MtV128 {
				v128Count++
				if factor >= 4 && v128Count >= 6 {
					okBody = false
					break
				}
			}
			switch nd.Op {
			case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpReturn,
				OpMemGrow, OpMemCopy, OpMemFill, OpUnreachable,
				OpSpillGap, OpReloadGap, OpParam, OpPhi,
				OpGCV6StructAlloc, OpGCV6ArrayAlloc, OpTableSet:
				okBody = false
			case OpLoad, OpStore, OpGCV6StructGet, OpGCV6StructSet, OpGCV6ArrayLoad:
				hasMem = true
			}
			if !okBody {
				break
			}
			if !nd.Op.IsConst() {
				liveBody++
				if liveBody > maxBody {
					okBody = false
					break
				}
			}
		}
		if !okBody || liveBody == 0 || (!hasMem && liveBody > maxNoMem) {
			continue
		}
		if len(f.Nodes)+factor*len(hdr.Nodes)+32 >= MaxNodes {
			continue
		}

		// Match a counted i32 or i64 IV in hdr.TermCond (unwrapping i32.eqz):
		//   kind 1: count-up unsigned  (ivNext <u limit),  step > 0
		//   kind 2: count-up signed    (ivNext <s limit),  step > 0
		//   kind 3: count-down to zero (ivNext != 0 or >u 0), step < 0 (absStep > 0)
		//   kind 4: count-up modular   (ivNext != limit), pow2 step > 0
		matchCondID := hdr.TermCond
		matchTrueLoops := condTrueLoops
		for depth := 0; depth < 3 && matchCondID != NoVal && int(matchCondID) < len(f.Nodes); depth++ {
			cn := &f.Nodes[matchCondID]
			if cn.Dead || cn.Op != OpI32Eqz || cn.Arg0 == NoVal || f.Nodes[cn.Arg0].Block != hdrID {
				break
			}
			// Keep single-eqz `i32.eqz(ivNext)` intact for countdown-to-zero matching below.
			if f.Nodes[cn.Arg0].Op == OpI32Sub || f.Nodes[cn.Arg0].Op == OpI32Add {
				break
			}
			matchCondID = cn.Arg0
			matchTrueLoops = !matchTrueLoops
		}
		condNd := &f.Nodes[matchCondID]
		if condNd.Dead || condNd.Block != hdrID {
			continue
		}
		isInv := func(v uint16) bool {
			return v != NoVal && int(v) < len(f.Nodes) && f.Nodes[v].Block != hdrID
		}
		var ivIdx = -1
		var ivKind int
		var ivStep uint32
		var ivLimit uint16 = NoVal
		var ivIs64 bool
		for pi := 0; pi < nPhis; pi++ {
			p := phis[pi]
			pTyp := f.Nodes[p.id].Typ
			if (pTyp != MtI32 && pTyp != MtI64) || !isInv(p.initV) {
				continue
			}
			is64 := pTyp == MtI64
			nn := &f.Nodes[p.nextV]
			if nn.Dead || nn.Block != hdrID {
				continue
			}
			var step int64
			okStep := false
			if !is64 {
				if nn.Op == OpI32Add {
					if nn.Arg0 == p.id && f.Nodes[nn.Arg1].Op == OpConstI32 {
						step, okStep = int64(int32(f.Nodes[nn.Arg1].Imm64)), true
					} else if nn.Arg1 == p.id && f.Nodes[nn.Arg0].Op == OpConstI32 {
						step, okStep = int64(int32(f.Nodes[nn.Arg0].Imm64)), true
					}
				} else if nn.Op == OpI32Sub && nn.Arg0 == p.id && f.Nodes[nn.Arg1].Op == OpConstI32 {
					step, okStep = -int64(int32(f.Nodes[nn.Arg1].Imm64)), true
				}
			} else {
				if nn.Op == OpI64Add {
					if nn.Arg0 == p.id && f.Nodes[nn.Arg1].Op == OpConstI64 {
						step, okStep = int64(f.Nodes[nn.Arg1].Imm64), true
					} else if nn.Arg1 == p.id && f.Nodes[nn.Arg0].Op == OpConstI64 {
						step, okStep = int64(f.Nodes[nn.Arg0].Imm64), true
					}
				} else if nn.Op == OpI64Sub && nn.Arg0 == p.id && f.Nodes[nn.Arg1].Op == OpConstI64 {
					step, okStep = -int64(f.Nodes[nn.Arg1].Imm64), true
				}
			}
			if !okStep || step == 0 {
				continue
			}
			opLtU, opGtU, opLtS, opGtS, opGeU, opLeU, opGeS, opLeS, opNe, opEq, opEqz :=
				OpI32LtU, OpI32GtU, OpI32LtS, OpI32GtS, OpI32GeU, OpI32LeU, OpI32GeS, OpI32LeS, OpI32Ne, OpI32Eq, OpI32Eqz
			if is64 {
				opLtU, opGtU, opLtS, opGtS, opGeU, opLeU, opGeS, opLeS, opNe, opEq, opEqz =
					OpI64LtU, OpI64GtU, OpI64LtS, OpI64GtS, OpI64GeU, OpI64LeU, OpI64GeS, OpI64LeS, OpI64Ne, OpI64Eq, OpI64Eqz
			}
			if step > 0 && step <= 128 {
				pow2Step := uint32(step)&(uint32(step)-1) == 0
				if matchTrueLoops {
					if condNd.Op == opLtU && condNd.Arg0 == p.nextV && isInv(condNd.Arg1) {
						ivIdx, ivKind, ivStep, ivLimit, ivIs64 = pi, 1, uint32(step), condNd.Arg1, is64
						break
					}
					if condNd.Op == opGtU && condNd.Arg1 == p.nextV && isInv(condNd.Arg0) {
						ivIdx, ivKind, ivStep, ivLimit, ivIs64 = pi, 1, uint32(step), condNd.Arg0, is64
						break
					}
					if condNd.Op == opLtS && condNd.Arg0 == p.nextV && isInv(condNd.Arg1) {
						ivIdx, ivKind, ivStep, ivLimit, ivIs64 = pi, 2, uint32(step), condNd.Arg1, is64
						break
					}
					if condNd.Op == opGtS && condNd.Arg1 == p.nextV && isInv(condNd.Arg0) {
						ivIdx, ivKind, ivStep, ivLimit, ivIs64 = pi, 2, uint32(step), condNd.Arg0, is64
						break
					}
					if pow2Step && condNd.Op == opNe {
						if condNd.Arg0 == p.nextV && isInv(condNd.Arg1) {
							ivIdx, ivKind, ivStep, ivLimit, ivIs64 = pi, 4, uint32(step), condNd.Arg1, is64
							break
						}
						if condNd.Arg1 == p.nextV && isInv(condNd.Arg0) {
							ivIdx, ivKind, ivStep, ivLimit, ivIs64 = pi, 4, uint32(step), condNd.Arg0, is64
							break
						}
					}
				} else {
					if condNd.Op == opGeU && condNd.Arg0 == p.nextV && isInv(condNd.Arg1) {
						ivIdx, ivKind, ivStep, ivLimit, ivIs64 = pi, 1, uint32(step), condNd.Arg1, is64
						break
					}
					if condNd.Op == opLeU && condNd.Arg1 == p.nextV && isInv(condNd.Arg0) {
						ivIdx, ivKind, ivStep, ivLimit, ivIs64 = pi, 1, uint32(step), condNd.Arg0, is64
						break
					}
					if condNd.Op == opGeS && condNd.Arg0 == p.nextV && isInv(condNd.Arg1) {
						ivIdx, ivKind, ivStep, ivLimit, ivIs64 = pi, 2, uint32(step), condNd.Arg1, is64
						break
					}
					if condNd.Op == opLeS && condNd.Arg1 == p.nextV && isInv(condNd.Arg0) {
						ivIdx, ivKind, ivStep, ivLimit, ivIs64 = pi, 2, uint32(step), condNd.Arg0, is64
						break
					}
					if pow2Step && condNd.Op == opEq {
						if condNd.Arg0 == p.nextV && isInv(condNd.Arg1) {
							ivIdx, ivKind, ivStep, ivLimit, ivIs64 = pi, 4, uint32(step), condNd.Arg1, is64
							break
						}
						if condNd.Arg1 == p.nextV && isInv(condNd.Arg0) {
							ivIdx, ivKind, ivStep, ivLimit, ivIs64 = pi, 4, uint32(step), condNd.Arg0, is64
							break
						}
					}
				}
			} else if step < 0 && -step <= 128 {
				absStep := uint32(-step)
				isZero := func(v uint16) bool {
					if v == NoVal || int(v) >= len(f.Nodes) {
						return false
					}
					if is64 {
						return f.Nodes[v].Op == OpConstI64 && f.Nodes[v].Imm64 == 0
					}
					return f.Nodes[v].Op == OpConstI32 && uint32(f.Nodes[v].Imm64) == 0
				}
				matched := false
				if matchTrueLoops {
					if !is64 && matchCondID == p.nextV {
						matched = true
					} else if condNd.Op == opNe && ((condNd.Arg0 == p.nextV && isZero(condNd.Arg1)) || (condNd.Arg1 == p.nextV && isZero(condNd.Arg0))) {
						matched = true
					} else if condNd.Op == opGtU && condNd.Arg0 == p.nextV && isZero(condNd.Arg1) {
						matched = true
					}
				} else {
					if condNd.Op == opEqz && condNd.Arg0 == p.nextV {
						matched = true
					} else if condNd.Op == opEq && ((condNd.Arg0 == p.nextV && isZero(condNd.Arg1)) || (condNd.Arg1 == p.nextV && isZero(condNd.Arg0))) {
						matched = true
					} else if condNd.Op == opLeU && condNd.Arg0 == p.nextV && isZero(condNd.Arg1) {
						matched = true
					}
				}
				if matched {
					ivIdx, ivKind, ivStep, ivIs64 = pi, 3, absStep, is64
					break
				}
			}
		}
		if ivIdx < 0 {
			continue
		}

		// Verify outside-hdr uses: only phi nextVals (and only when exitID is
		// single-pred from hdr, OR exitID has existing phis using only phi nextVals).
		isPhiNext := func(v uint16) int {
			for pi := 0; pi < nPhis; pi++ {
				if phis[pi].nextV == v {
					return pi
				}
			}
			return -1
		}
		exitSolePred := len(f.Blocks[exitID].Preds) == 1 && f.Blocks[exitID].Preds[0] == hdrID
		outsideOK := true
		hasDirectOutsideUse := false
		for _, bid := range f.RPO {
			if bid == hdrID {
				continue
			}
			b := &f.Blocks[bid]
			checkUse := func(v uint16, isExitPhiFromHdr bool) {
				if v == NoVal || int(v) >= len(f.Nodes) || f.Nodes[v].Block != hdrID {
					return
				}
				if isPhiNext(v) < 0 {
					outsideOK = false
					return
				}
				if !isExitPhiFromHdr {
					if !exitSolePred {
						outsideOK = false
						return
					}
					hasDirectOutsideUse = true
				}
			}
			if b.TermCond != NoVal {
				checkUse(b.TermCond, false)
			}
			for _, pnid := range b.Phis {
				pn := &f.Nodes[pnid]
				if pn.Dead {
					continue
				}
				pd := &f.Phis[pn.Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					inp := f.PhiInputs[pd.InStart+uint32(k)]
					checkUse(inp.Val, bid == exitID && inp.Pred == hdrID)
				}
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				f.VisitNodeArgs(nd, func(vp *uint16) {
					checkUse(*vp, false)
				})
			}
			if !outsideOK {
				break
			}
		}
		if !outsideOK {
			continue
		}

		// Build blocks:
		//   preID      -> guard ? mainHdr : hdrID
		// If preID ends in a conditional branch (e.g. guarded `if (n > 0) do { ... } while (...)`
		// produced by LLVM/Clang/Rust/Zig loop rotation), split the edge preID -> hdrID into a
		// dedicated empty preheader block so the entry guard only executes when the loop is entered.
		if f.Blocks[preID].Term == TermBranch {
			oldPreID := preID
			splitPreID := uint16(len(f.Blocks))
			f.AppendBlock(Block{
				ID:        splitPreID,
				LoopDepth: f.Blocks[oldPreID].LoopDepth,
				Preds:     SlabU16_1(f.Slab, oldPreID),
				Term:      TermJump,
				Succ0:     hdrID,
				Succ1:     NoBlock,
			})
			if f.Blocks[oldPreID].Succ0 == hdrID {
				f.Blocks[oldPreID].Succ0 = splitPreID
			} else {
				f.Blocks[oldPreID].Succ1 = splitPreID
			}
			hdr = &f.Blocks[hdrID]
			for pi := range hdr.Preds {
				if hdr.Preds[pi] == oldPreID {
					hdr.Preds[pi] = splitPreID
				}
			}
			for _, pnid := range hdr.Phis {
				pn := &f.Nodes[pnid]
				if pn.Dead || pn.Op != OpPhi {
					continue
				}
				p := &f.Phis[pn.Arg0]
				for k := uint16(0); k < p.InCount; k++ {
					if f.PhiInputs[p.InStart+uint32(k)].Pred == oldPreID {
						f.PhiInputs[p.InStart+uint32(k)].Pred = splitPreID
					}
				}
			}
			preID = splitPreID
		}

		//   mainHdr    -> (4x body) -> more4 ? mainHdr : epilCheck
		//   epilCheck  -> more1 ? hdrID : exitID
		mainID := uint16(len(f.Blocks))
		epilID := mainID + 1
		f.AppendBlock(Block{
			ID:        mainID,
			LoopDepth: hdr.LoopDepth,
			IsLoopHdr: true,
			Unrolled:  true,
			Preds:     SlabU16_2(f.Slab, preID, mainID),
			Term:      TermBranch,
			Succ0:     mainID,
			Succ1:     epilID,
		})
		f.AppendBlock(Block{
			ID:        epilID,
			LoopDepth: f.Blocks[preID].LoopDepth,
			Preds:     SlabU16_1(f.Slab, mainID),
			Term:      TermBranch,
			Succ0:     hdrID,
			Succ1:     exitID,
		})

		preBlk := &f.Blocks[preID]
		addPre := func(nd Node) uint16 {
			id := uint16(len(f.Nodes))
			nd.Block = preID
			nd.PhysReg = RegNone
			nd.HomeSlot = NoSlot
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, nd)
			preBlk.Nodes = SlabAppendOne(f.Slab,

				preBlk.Nodes, id)
			return id
		}
		mkPreConst := func(v uint32) uint16 {
			return addPre(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(v), Remat: true})
		}

		// Identify positive-stepped pointer Phis and indexed array bases so the
		// preheader guard can prove wrap-free 32-bit addressing for all 4 lanes
		// with ZERO per-iteration overhead inside mainHdr.
		type ptrPhiInfo struct {
			phiIdx int
			step   uint32
			rShift uint32
		}
		var ptrPhis [3]ptrPhiInfo
		nPtrPhis := 0
		var ptrPhiSafe [14]uint32
		if !ivIs64 && ivKind == 1 {
			ptrPhiSafe[ivIdx] = ivStep
		}
		isMemBaseInHdr := func(v uint16) bool {
			for _, nid := range hdr.Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && (nd.Op == OpLoad || nd.Op == OpStore) && nd.Sub&MemFlagMask == 0 && nd.Arg0 == v {
					return true
				}
			}
			return false
		}
		for pi := 0; !ivIs64 && pi < nPhis && nPtrPhis < len(ptrPhis); pi++ {
			if pi == ivIdx && (ivKind == 1 || ivKind == 3) {
				continue
			}
			p := phis[pi]
			if f.Nodes[p.id].Typ != MtI32 || !isInv(p.initV) {
				continue
			}
			nn := &f.Nodes[p.nextV]
			if nn.Dead || nn.Block != hdrID || nn.Op != OpI32Add {
				continue
			}
			var stepP int32
			if nn.Arg0 == p.id && f.Nodes[nn.Arg1].Op == OpConstI32 {
				stepP = int32(f.Nodes[nn.Arg1].Imm64)
			} else if nn.Arg1 == p.id && f.Nodes[nn.Arg0].Op == OpConstI32 {
				stepP = int32(f.Nodes[nn.Arg0].Imm64)
			}
			if stepP <= 0 || stepP > 64 {
				continue
			}
			uStep := uint32(stepP)
			rShift := uint32(0)
			matchedRatio := false
			for rs := uint32(0); rs <= 3; rs++ {
				if uStep == (ivStep << rs) {
					rShift = rs
					matchedRatio = true
					break
				}
			}
			if !matchedRatio || !isMemBaseInHdr(p.id) {
				continue
			}
			ptrPhis[nPtrPhis] = ptrPhiInfo{phiIdx: pi, step: uStep, rShift: rShift}
			nPtrPhis++
		}

		type idxBaseInfo struct {
			invBase uint16
			sh      uint32
		}
		var idxBases [6]idxBaseInfo
		nIdxBases := 0
		matchIdxBaseExpr := func(addrID uint16) (uint16, uint32, bool) {
			if addrID == NoVal || int(addrID) >= len(f.Nodes) {
				return NoVal, 0, false
			}
			an := &f.Nodes[addrID]
			if an.Dead || an.Block != hdrID || an.Op != OpI32Add || an.Arg0 == NoVal || an.Arg1 == NoVal {
				return NoVal, 0, false
			}
			checkPair := func(bV, idxV uint16) (uint16, uint32, bool) {
				if !isInv(bV) || f.Nodes[bV].Op.IsConst() {
					return NoVal, 0, false
				}
				if idxV == phis[ivIdx].id {
					return bV, 0, true
				}
				in := &f.Nodes[idxV]
				if !in.Dead && in.Block == hdrID && in.Op == OpI32Shl && in.Arg0 == phis[ivIdx].id &&
					in.Arg1 != NoVal && f.Nodes[in.Arg1].Op == OpConstI32 {
					sh := uint32(f.Nodes[in.Arg1].Imm64) & 31
					if sh >= 1 && sh <= 3 {
						return bV, sh, true
					}
				}
				return NoVal, 0, false
			}
			if bV, sh, ok := checkPair(an.Arg0, an.Arg1); ok {
				return bV, sh, true
			}
			return checkPair(an.Arg1, an.Arg0)
		}
		if !ivIs64 && (ivKind == 1 || ivKind == 2 || ivKind == 4) && ivStep == 1 {
			for _, nid := range hdr.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Sub&MemFlagMask != 0 {
					continue
				}
				bV, sh, ok := matchIdxBaseExpr(nd.Arg0)
				if !ok {
					continue
				}
				dup := false
				for bi := 0; bi < nIdxBases; bi++ {
					if idxBases[bi].invBase == bV && idxBases[bi].sh == sh {
						dup = true
						break
					}
				}
				if !dup && nIdxBases < len(idxBases) {
					idxBases[nIdxBases] = idxBaseInfo{invBase: bV, sh: sh}
					nIdxBases++
				}
			}
		}

		// Emit preheader 4x entry guard and main-loop bound.
		fourStep := uint32(factor) * ivStep
		mkPreIVConst := func(v uint64) uint16 {
			if ivIs64 {
				return addPre(Node{Op: OpConstI64, Typ: MtI64, Imm64: v, Remat: true})
			}
			return mkPreConst(uint32(v))
		}
		ivTyp := MtI32
		opIVSub, opIVAnd, opIVGeU, opIVLeU, opIVLtS, opIVLeS, opIVEqz, opIVLtU, opIVNe :=
			OpI32Sub, OpI32And, OpI32GeU, OpI32LeU, OpI32LtS, OpI32LeS, OpI32Eqz, OpI32LtU, OpI32Ne
		if ivIs64 {
			ivTyp = MtI64
			opIVSub, opIVAnd, opIVGeU, opIVLeU, opIVLtS, opIVLeS, opIVEqz, opIVLtU, opIVNe =
				OpI64Sub, OpI64And, OpI64GeU, OpI64LeU, OpI64LtS, OpI64LeS, OpI64Eqz, OpI64LtU, OpI64Ne
		}
		c4Step := mkPreIVConst(uint64(fourStep))
		ivStart := phis[ivIdx].initV
		var mainLimit uint16 = NoVal
		var entryGuard uint16
		var span uint16 = NoVal
		switch ivKind {
		case 1: // count-up unsigned: mainLimit = limit - 4*step; guard = (limit >=u 4*step) && (start <=u mainLimit)
			mainLimit = addPre(Node{Op: opIVSub, Typ: ivTyp, Arg0: ivLimit, Arg1: c4Step})
			noUnder := addPre(Node{Op: opIVGeU, Typ: MtI32, Arg0: ivLimit, Arg1: c4Step})
			fit4 := addPre(Node{Op: opIVLeU, Typ: MtI32, Arg0: ivStart, Arg1: mainLimit})
			entryGuard = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: noUnder, Arg1: fit4})
			if !ivIs64 && (nPtrPhis > 0 || nIdxBases > 0) {
				span = addPre(Node{Op: OpI32Sub, Typ: MtI32, Arg0: ivLimit, Arg1: ivStart})
			}
		case 2: // count-up signed: mainLimit = limit - 4*step; guard = (mainLimit <s limit) && (start <=s mainLimit)
			mainLimit = addPre(Node{Op: opIVSub, Typ: ivTyp, Arg0: ivLimit, Arg1: c4Step})
			noUnder := addPre(Node{Op: opIVLtS, Typ: MtI32, Arg0: mainLimit, Arg1: ivLimit})
			fit4 := addPre(Node{Op: opIVLeS, Typ: MtI32, Arg0: ivStart, Arg1: mainLimit})
			entryGuard = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: noUnder, Arg1: fit4})
			if !ivIs64 && (nPtrPhis > 0 || nIdxBases > 0) {
				span = addPre(Node{Op: OpI32Sub, Typ: MtI32, Arg0: ivLimit, Arg1: ivStart})
			}
		case 3: // count-down: guard = (start >=u factor*step)
			entryGuard = addPre(Node{Op: opIVGeU, Typ: MtI32, Arg0: ivStart, Arg1: c4Step})
			if !ivIs64 {
				span = ivStart
			}
		case 4: // count-up modular != limit (pow2 step): rem0 = limit - start; guard = (rem0 >=u factor*step) [&& (rem0 & (step-1)) == 0]
			rem0 := addPre(Node{Op: opIVSub, Typ: ivTyp, Arg0: ivLimit, Arg1: ivStart})
			if !ivIs64 {
				span = rem0
			}
			fit := addPre(Node{Op: opIVGeU, Typ: MtI32, Arg0: rem0, Arg1: c4Step})
			if ivStep == 1 {
				entryGuard = fit
			} else {
				cMask := mkPreIVConst(uint64(ivStep - 1))
				remMask := addPre(Node{Op: opIVAnd, Typ: ivTyp, Arg0: rem0, Arg1: cMask})
				aligned := addPre(Node{Op: opIVEqz, Typ: MtI32, Arg0: remMask})
				entryGuard = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: fit, Arg1: aligned})
			}
		}
		if ivKind == 1 && !ivIs64 && isMemBaseInHdr(phis[ivIdx].id) {
			// Unsigned count-up pointer IV (p <u limit): preheader guard already
			// proves start + factor*step <=u limit <= 0xFFFFFFFF (zero wraparound).
			ptrPhiSafe[ivIdx] = ivStep
		}
		if (nPtrPhis > 0 || nIdxBases > 0) && span != NoVal && len(f.Nodes) < MaxNodes-96 {
			cMaxU32 := mkPreConst(0xFFFFFFFF)
			for i := 0; i < nPtrPhis; i++ {
				pp := ptrPhis[i]
				avail := addPre(Node{Op: OpI32Sub, Typ: MtI32, Arg0: cMaxU32, Arg1: phis[pp.phiIdx].initV})
				if pp.rShift == 0 {
					okP := addPre(Node{Op: OpI32LeU, Typ: MtI32, Arg0: span, Arg1: avail})
					entryGuard = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: entryGuard, Arg1: okP})
				} else {
					cLim := mkPreConst(0xFFFFFFFF >> pp.rShift)
					okSp := addPre(Node{Op: OpI32LeU, Typ: MtI32, Arg0: span, Arg1: cLim})
					cSh := mkPreConst(pp.rShift)
					need := addPre(Node{Op: OpI32Shl, Typ: MtI32, Arg0: span, Arg1: cSh})
					okP := addPre(Node{Op: OpI32LeU, Typ: MtI32, Arg0: need, Arg1: avail})
					entryGuard = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: entryGuard, Arg1: okSp})
					entryGuard = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: entryGuard, Arg1: okP})
				}
				ptrPhiSafe[pp.phiIdx] = pp.step
			}
			for bi := 0; bi < nIdxBases; bi++ {
				ib := idxBases[bi]
				startOff := ivStart
				spanBytes := span
				if ib.sh > 0 {
					cLim := mkPreConst(0xFFFFFFFF >> ib.sh)
					okS0 := addPre(Node{Op: OpI32LeU, Typ: MtI32, Arg0: ivStart, Arg1: cLim})
					okSp := addPre(Node{Op: OpI32LeU, Typ: MtI32, Arg0: span, Arg1: cLim})
					cSh := mkPreConst(ib.sh)
					startOff = addPre(Node{Op: OpI32Shl, Typ: MtI32, Arg0: ivStart, Arg1: cSh})
					spanBytes = addPre(Node{Op: OpI32Shl, Typ: MtI32, Arg0: span, Arg1: cSh})
					entryGuard = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: entryGuard, Arg1: okS0})
					entryGuard = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: entryGuard, Arg1: okSp})
				}
				avail0 := addPre(Node{Op: OpI32Sub, Typ: MtI32, Arg0: cMaxU32, Arg1: ib.invBase})
				okA0 := addPre(Node{Op: OpI32LeU, Typ: MtI32, Arg0: startOff, Arg1: avail0})
				addrStart := addPre(Node{Op: OpI32Add, Typ: MtI32, Arg0: ib.invBase, Arg1: startOff})
				avail1 := addPre(Node{Op: OpI32Sub, Typ: MtI32, Arg0: cMaxU32, Arg1: addrStart})
				okA1 := addPre(Node{Op: OpI32LeU, Typ: MtI32, Arg0: spanBytes, Arg1: avail1})
				entryGuard = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: entryGuard, Arg1: okA0})
				entryGuard = addPre(Node{Op: OpI32And, Typ: MtI32, Arg0: entryGuard, Arg1: okA1})
			}
		} else {
			nIdxBases = 0
		}
		preBlk.Term = TermBranch
		preBlk.TermCond = entryGuard
		preBlk.Succ0 = mainID
		preBlk.Succ1 = hdrID

		// Promote safe pointer Phis (pi != ivIdx) in mainID to 64-bit host-pointer
		// Phis on targets without [base+reg+disp] (ARM64/RISCV64), eliminating all
		// UXTW/OpHostBase overhead inside the unrolled loop and unlocking LDP/STP & SLP.
		var hostProm [14]bool
		var hostInit [14]uint16
		var hostNextOf [14]uint16 // orig phis[pi].nextV when hostProm[pi]
		if guardMode && !f.MemAddr64 && !f.target().AddrModes.HasRegRegDisp {
			for pi := 0; pi < nPhis; pi++ {
				if pi == ivIdx || ptrPhiSafe[pi] == 0 {
					continue
				}
				pid := phis[pi].id
				nidNext := phis[pi].nextV
				okHost := true
				hasMemUse := false
				if hdr.TermCond == pid || hdr.TermCond == nidNext {
					okHost = false
				}
				for _, nid := range f.Blocks[hdrID].Nodes {
					if !okHost {
						break
					}
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					if nid == nidNext {
						continue
					}
					usesPid := false
					usesNext := false
					f.RemapNodeArgs(nd, func(a uint16) uint16 {
						if a == pid {
							usesPid = true
						}
						if a == nidNext {
							usesNext = true
						}
						return a
					})
					if usesNext {
						okHost = false
						break
					}
					if usesPid {
						if (nd.Op == OpLoad || nd.Op == OpStore) && nd.Sub&MemFlagMask == 0 && nd.Arg0 == pid && (nd.Op == OpLoad || nd.Arg1 != pid) {
							maxOff := uint64(nd.Imm32) + uint64(factor-1)*uint64(ptrPhiSafe[pi])
							if maxOff <= 0xFFFF && f.target().OffEncodable(nd.Sub, uint32(maxOff)) {
								hasMemUse = true
								continue
							}
						}
						okHost = false
						break
					}
				}
				if okHost && hasMemUse && len(f.Nodes) < MaxNodes-32 {
					hb := addPre(Node{Op: OpHostBase, Typ: MtI64, Arg0: phis[pi].initV, Arg1: NoVal})
					hostProm[pi] = true
					hostInit[pi] = hb
					hostNextOf[pi] = nidNext
				}
			}
		}

		// Create Phis in mainHdr mirroring hdr's Phis.
		var mainPhiIDs [14]uint16
		var mainPhiDescs [14]uint16
		for pi := 0; pi < nPhis; pi++ {
			origPhi := f.Nodes[phis[pi].id]
			phiTyp := origPhi.Typ
			initVal := phis[pi].initV
			if hostProm[pi] {
				phiTyp = MtI64
				initVal = hostInit[pi]
			}
			inStart := uint32(len(f.PhiInputs))
			f.PhiInputs = SlabAppend(f.Slab,

				f.PhiInputs,
				PhiInput{Pred: preID, Val: initVal},
				PhiInput{Pred: mainID, Val: NoVal}, // patched after cloning 4 iterations
			)
			phiIdx := uint16(len(f.Phis))
			valID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op:       OpPhi,
					Typ:      phiTyp,
					Arg0:     phiIdx,
					Arg1:     NoVal,
					Arg2:     NoVal,
					Block:    mainID,
					PhysReg:  RegNone,
					HomeSlot: NoSlot,
					IsGCRef:  origPhi.IsGCRef,
					RefKind:  origPhi.RefKind,
				})
			f.Phis = SlabAppendOne(f.Slab,

				f.Phis, PhiDesc{
					ValID:   valID,
					Local:   0xFFFF,
					Typ:     phiTyp,
					Block:   mainID,
					InStart: inStart,
					InCount: 2,
					InCap:   2,
				})
			f.Blocks[mainID].Phis = SlabAppendOne(f.Slab,

				f.Blocks[mainID].Phis, valID)
			mainPhiIDs[pi] = valID
			mainPhiDescs[pi] = phiIdx
		}

		// Detect pure associative/commutative integer reduction Phis (factor == 4)
		// so we can reassociate serial (((acc op d0) op d1) op d2) op d3 into a
		// bit-exact balanced tree: t01 = d0 op d1 (emitted after iter 1),
		// t23 = d2 op d3 (emitted after iter 3), acc4 = acc0 op (t01 op t23).
		// Cuts loop-carried dependency latency 4x -> 1x with zero extra instructions
		// and zero extra register pressure (and preserves MADD/shifted-ALU fusion).
		var redDeltaV [14]uint16 // NoVal if not a tree-reducible integer reduction
		var redOp [14]Op
		var redTyp [14]MachineType
		var redIterD [14][4]uint16
		var redT01 [14]uint16
		hasAnyRed := false
		if factor == 4 {
			isAssocIntRedOp := func(op Op) bool {
				switch op {
				case OpI32Add, OpI64Add, OpI32Xor, OpI64Xor, OpI32Or, OpI64Or, OpI32And, OpI64And, OpI32Mul, OpI64Mul,
					OpF32Min, OpF32Max, OpF64Min, OpF64Max:
					return true
				}
				return false
			}
			for pi := 0; pi < nPhis; pi++ {
				redDeltaV[pi] = NoVal
				if pi == ivIdx || hostProm[pi] {
					continue
				}
				pid := phis[pi].id
				nv := phis[pi].nextV
				if nv == NoVal || nv == pid || int(nv) >= len(f.Nodes) {
					continue
				}
				nn := &f.Nodes[nv]
				if nn.Dead || nn.Block != hdrID || nn.NeedOF() || !isAssocIntRedOp(nn.Op) {
					continue
				}
				var dv uint16 = NoVal
				if nn.Arg0 == pid && nn.Arg1 != NoVal && nn.Arg1 != pid {
					dv = nn.Arg1
				} else if nn.Arg1 == pid && nn.Arg0 != NoVal && nn.Arg0 != pid {
					dv = nn.Arg0
				} else {
					continue
				}
				if f.Nodes[dv].Op.IsConst() {
					// Let constant-step folding collapse (((acc + C) + C) + C) + C -> acc + 4*C.
					continue
				}
				// Verify neither pid nor nv is used by any other node in hdr, hdr.TermCond,
				// or any other phi's nextV.
				okRed := hdr.TermCond != pid && hdr.TermCond != nv
				for pj := 0; pj < nPhis && okRed; pj++ {
					if pj != pi && (phis[pj].nextV == pid || phis[pj].nextV == nv) {
						okRed = false
					}
				}
				for _, nid := range f.Blocks[hdrID].Nodes {
					if !okRed {
						break
					}
					if nid == nv {
						continue
					}
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					f.RemapNodeArgs(nd, func(a uint16) uint16 {
						if a == pid || a == nv {
							okRed = false
						}
						return a
					})
				}
				if okRed {
					redDeltaV[pi] = dv
					redOp[pi] = nn.Op
					redTyp[pi] = nn.Typ
					hasAnyRed = true
				}
			}
		}

		// Clone hdr.Nodes `factor` (4) times sequentially into mainHdr.
		origNodes := f.Blocks[hdrID].Nodes
		curPhiVals := mainPhiIDs
		var idxBaseIter0 [6]uint16
		for bi := range idxBaseIter0 {
			idxBaseIter0[bi] = NoVal
		}
		cloneMark := f.TmpSlab.Mark()
		cloneN := len(f.Nodes)
		cloneValArr := SlabMakeNoZero[uint16](f.TmpSlab, cloneN)
		cloneEpArr := SlabMake[uint32](f.TmpSlab, cloneN)
		var cloneEp uint32
		for iter := 0; iter < factor; iter++ {
			cloneEp++
			for pi := 0; pi < nPhis; pi++ {
				pid := phis[pi].id
				cloneValArr[pid] = curPhiVals[pi]
				cloneEpArr[pid] = cloneEp
			}
			mapV := func(v uint16) uint16 {
				if v != NoVal && int(v) < cloneN && cloneEpArr[v] == cloneEp {
					return cloneValArr[v]
				}
				return v
			}
			for _, nid := range origNodes {
				orig := f.Nodes[nid]
				if orig.Dead {
					continue
				}
				if hasAnyRed {
					redPi := -1
					for pi := 0; pi < nPhis; pi++ {
						if redDeltaV[pi] != NoVal && nid == phis[pi].nextV {
							redPi = pi
							break
						}
					}
					if redPi >= 0 {
						redIterD[redPi][iter] = mapV(redDeltaV[redPi])
						continue
					}
				}
				if orig.Op.IsConst() {
					// Clone const into mainHdr (remat) so block dominance stays valid.
					c := orig
					c.Block = mainID
					c.PhysReg = RegNone
					c.HomeSlot = NoSlot
					newID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, c)
					f.Blocks[mainID].Nodes = SlabAppendOne(f.Slab,

						f.Blocks[mainID].Nodes, newID)
					if int(nid) < cloneN {
						cloneValArr[nid] = newID
						cloneEpArr[nid] = cloneEp
					}
					continue
				}
				// Keep cloning the original exit compare node (runDCE removes it if unused
				// inside mainHdr, whereas another node in hdr.Nodes may legally use it!).
				// Emit 64-bit host-pointer increment for promoted pointer Phis.
				hostPi := -1
				for pi := 0; pi < nPhis; pi++ {
					if hostProm[pi] && nid == hostNextOf[pi] {
						hostPi = pi
						break
					}
				}
				if hostPi >= 0 {
					cStep64 := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpConstI64, Typ: MtI64, Imm64: uint64(ptrPhiSafe[hostPi]), Block: mainID,
							PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
					f.Blocks[mainID].Nodes = SlabAppendOne(f.Slab,

						f.Blocks[mainID].Nodes, cStep64)
					c := Node{
						Op: OpI64Add, Typ: MtI64, Arg0: curPhiVals[hostPi], Arg1: cStep64, Arg2: NoVal,
						Block: mainID, PhysReg: RegNone, HomeSlot: NoSlot,
					}
					if f.Nodes[c.Arg0].Op == OpI64Add && f.Nodes[f.Nodes[c.Arg0].Arg1].Op == OpConstI64 {
						sum := f.Nodes[f.Nodes[c.Arg0].Arg1].Imm64 + uint64(ptrPhiSafe[hostPi])
						cNew := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI64, Typ: MtI64, Imm64: sum, Block: mainID,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
							})
						f.Blocks[mainID].Nodes = SlabAppendOne(f.Slab,

							f.Blocks[mainID].Nodes, cNew)
						c.Arg0 = f.Nodes[c.Arg0].Arg0
						c.Arg1 = cNew
					}
					newID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, c)
					f.Blocks[mainID].Nodes = SlabAppendOne(f.Slab,

						f.Blocks[mainID].Nodes, newID)
					if int(nid) < cloneN {
						cloneValArr[nid] = newID
						cloneEpArr[nid] = cloneEp
					}
					continue
				}
				c := orig
				c.Block = mainID
				c.PhysReg = RegNone
				c.HomeSlot = NoSlot
				f.RemapNodeArgs(&c, mapV)
				if (c.Op == OpLoad || c.Op == OpStore) && c.Sub&MemFlagMask == 0 {
					for pi := 0; pi < nPhis; pi++ {
						if hostProm[pi] && orig.Arg0 == phis[pi].id {
							c.Sub |= MemHostBaseFlag
							break
						}
					}
				}
				// Fold chained constant IV updates: (x + C1) + C2 -> x + (C1 + C2)
				if c.Op == OpI32Add && f.Nodes[c.Arg1].Op == OpConstI32 && f.Nodes[c.Arg0].Op == OpI32Add && f.Nodes[f.Nodes[c.Arg0].Arg1].Op == OpConstI32 {
					sum := uint32(f.Nodes[f.Nodes[c.Arg0].Arg1].Imm64) + uint32(f.Nodes[c.Arg1].Imm64)
					cNew := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpConstI32, Typ: MtI32, Imm64: uint64(sum), Block: mainID,
							PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
					f.Blocks[mainID].Nodes = SlabAppendOne(f.Slab,

						f.Blocks[mainID].Nodes, cNew)
					c.Arg0 = f.Nodes[c.Arg0].Arg0
					c.Arg1 = cNew
				} else if c.Op == OpI32Sub && f.Nodes[c.Arg1].Op == OpConstI32 && f.Nodes[c.Arg0].Op == OpI32Sub && f.Nodes[f.Nodes[c.Arg0].Arg1].Op == OpConstI32 {
					sum := uint32(f.Nodes[f.Nodes[c.Arg0].Arg1].Imm64) + uint32(f.Nodes[c.Arg1].Imm64)
					cNew := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpConstI32, Typ: MtI32, Imm64: uint64(sum), Block: mainID,
							PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
					f.Blocks[mainID].Nodes = SlabAppendOne(f.Slab,

						f.Blocks[mainID].Nodes, cNew)
					c.Arg0 = f.Nodes[c.Arg0].Arg0
					c.Arg1 = cNew
				} else if c.Op == OpI64Add && f.Nodes[c.Arg1].Op == OpConstI64 && f.Nodes[c.Arg0].Op == OpI64Add && f.Nodes[f.Nodes[c.Arg0].Arg1].Op == OpConstI64 {
					sum := f.Nodes[f.Nodes[c.Arg0].Arg1].Imm64 + f.Nodes[c.Arg1].Imm64
					cNew := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpConstI64, Typ: MtI64, Imm64: sum, Block: mainID,
							PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
					f.Blocks[mainID].Nodes = SlabAppendOne(f.Slab,

						f.Blocks[mainID].Nodes, cNew)
					c.Arg0 = f.Nodes[c.Arg0].Arg0
					c.Arg1 = cNew
				}
				// Fold host-pointer offsets directly into loads/stores so SLP/LDP/STP fire.
				if (c.Op == OpLoad || c.Op == OpStore) && c.Sub&MemHostBaseFlag != 0 && c.Arg0 != NoVal {
					aNd := &f.Nodes[c.Arg0]
					if aNd.Op == OpI64Add && aNd.Arg1 != NoVal && f.Nodes[aNd.Arg1].Op == OpConstI64 {
						addC := int64(f.Nodes[aNd.Arg1].Imm64)
						if addC > 0 && addC <= 4095 {
							newOff := uint64(c.Imm32) + uint64(addC)
							if newOff <= 0xFFFF && f.target().OffEncodable(c.Sub&^MemFlagMask, uint32(newOff)) {
								c.Arg0 = aNd.Arg0
								c.Imm32 = uint32(newOff)
							}
						}
					}
				} else if (c.Op == OpLoad || c.Op == OpStore) && c.Sub&MemFlagMask == 0 && c.Arg0 != NoVal {
					folded := false
					// Preheader wrap-free guard proves any safe pointer Phi + k*step (k <= factor-1)
					// cannot wrap 32-bit unsigned. Fold directly into load/store offset for SLP & LDP/STP.
					aNd := &f.Nodes[c.Arg0]
					if aNd.Op == OpI32Add && aNd.Arg0 != NoVal && aNd.Arg1 != NoVal {
						var baseV uint16
						var addC uint32
						okAdd := false
						if f.Nodes[aNd.Arg1].Op == OpConstI32 {
							baseV, addC, okAdd = aNd.Arg0, uint32(f.Nodes[aNd.Arg1].Imm64), true
						} else if f.Nodes[aNd.Arg0].Op == OpConstI32 {
							baseV, addC, okAdd = aNd.Arg1, uint32(f.Nodes[aNd.Arg0].Imm64), true
						}
						if okAdd && addC > 0 {
							for pk := 0; pk < nPhis; pk++ {
								if ptrPhiSafe[pk] > 0 && baseV == mainPhiIDs[pk] && addC <= uint32(factor-1)*ptrPhiSafe[pk] {
									newOff := uint64(c.Imm32) + uint64(addC)
									if newOff <= 0xFFFFFFFF && f.target().OffEncodable(c.Sub, uint32(newOff)) {
										c.Arg0 = mainPhiIDs[pk]
										c.Imm32 = uint32(newOff)
										folded = true
									}
									break
								}
							}
						}
					}
					// Indexed array base: invBase + ((iv + iter) << sh) == addr0 + (iter << sh)
					// (proven non-wrapping by preheader guard).
					if !folded && iter > 0 && nIdxBases > 0 {
						if bV, sh, okIB := matchIdxBaseExpr(orig.Arg0); okIB {
							for bi := 0; bi < nIdxBases; bi++ {
								if idxBases[bi].invBase == bV && idxBases[bi].sh == sh && idxBaseIter0[bi] != NoVal {
									delta := uint32(iter) << sh
									newOff := uint64(c.Imm32) + uint64(delta)
									if newOff <= 0xFFFFFFFF && f.target().OffEncodable(c.Sub, uint32(newOff)) {
										c.Arg0 = idxBaseIter0[bi]
										c.Imm32 = uint32(newOff)
									}
									break
								}
							}
						}
					}
				}
				newID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, c)
				f.Blocks[mainID].Nodes = SlabAppendOne(f.Slab,

					f.Blocks[mainID].Nodes, newID)
				if int(nid) < cloneN {
					cloneValArr[nid] = newID
					cloneEpArr[nid] = cloneEp
				}
				if iter == 0 && nIdxBases > 0 && orig.Op == OpI32Add {
					if bV, sh, okIB := matchIdxBaseExpr(nid); okIB {
						for bi := 0; bi < nIdxBases; bi++ {
							if idxBases[bi].invBase == bV && idxBases[bi].sh == sh && idxBaseIter0[bi] == NoVal {
								idxBaseIter0[bi] = newID
								break
							}
						}
					}
				}
			}
			if hasAnyRed {
				emitMainRed := func(op Op, typ MachineType, a0, a1 uint16) uint16 {
					id := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: op, Typ: typ, Arg0: a0, Arg1: a1, Arg2: NoVal,
						Block: mainID, PhysReg: RegNone, HomeSlot: NoSlot,
					})
					f.Blocks[mainID].Nodes = SlabAppendOne(f.Slab, f.Blocks[mainID].Nodes, id)
					return id
				}
				if iter == 1 {
					for pi := 0; pi < nPhis; pi++ {
						if redDeltaV[pi] != NoVal {
							redT01[pi] = emitMainRed(redOp[pi], redTyp[pi], redIterD[pi][0], redIterD[pi][1])
						}
					}
				} else if iter == 3 {
					for pi := 0; pi < nPhis; pi++ {
						if redDeltaV[pi] != NoVal {
							t23 := emitMainRed(redOp[pi], redTyp[pi], redIterD[pi][2], redIterD[pi][3])
							t03 := emitMainRed(redOp[pi], redTyp[pi], redT01[pi], t23)
							curPhiVals[pi] = emitMainRed(redOp[pi], redTyp[pi], mainPhiIDs[pi], t03)
						}
					}
				}
			}
			for pi := 0; pi < nPhis; pi++ {
				if hasAnyRed && redDeltaV[pi] != NoVal {
					continue
				}
				curPhiVals[pi] = mapV(phis[pi].nextV)
			}
		}
		f.TmpSlab.Rewind(cloneMark)

		// Patch mainHdr backedge phi inputs and emit mainHdr's single exit compare.
		for pi := 0; pi < nPhis; pi++ {
			pd := &f.Phis[mainPhiDescs[pi]]
			f.PhiInputs[pd.InStart+1].Val = curPhiVals[pi]
		}
		ivMainNext := curPhiVals[ivIdx]
		var mainCond uint16
		addMain := func(nd Node) uint16 {
			id := uint16(len(f.Nodes))
			nd.Block = mainID
			nd.PhysReg = RegNone
			nd.HomeSlot = NoSlot
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, nd)
			f.Blocks[mainID].Nodes = SlabAppendOne(f.Slab,

				f.Blocks[mainID].Nodes, id)
			return id
		}
		switch ivKind {
		case 1:
			mainCond = addMain(Node{Op: opIVLeU, Typ: MtI32, Arg0: ivMainNext, Arg1: mainLimit})
		case 2:
			mainCond = addMain(Node{Op: opIVLeS, Typ: MtI32, Arg0: ivMainNext, Arg1: mainLimit})
		case 3:
			mainCond = addMain(Node{Op: opIVGeU, Typ: MtI32, Arg0: ivMainNext, Arg1: c4Step})
		case 4:
			rem := addMain(Node{Op: opIVSub, Typ: ivTyp, Arg0: ivLimit, Arg1: ivMainNext})
			mainCond = addMain(Node{Op: opIVGeU, Typ: MtI32, Arg0: rem, Arg1: c4Step})
		}
		f.Blocks[mainID].TermCond = mainCond

		// Emit epilCheck: test whether any remainder iterations remain for hdrID.
		addEpil := func(nd Node) uint16 {
			id := uint16(len(f.Nodes))
			nd.Block = epilID
			nd.PhysReg = RegNone
			nd.HomeSlot = NoSlot
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, nd)
			f.Blocks[epilID].Nodes = SlabAppendOne(f.Slab,

				f.Blocks[epilID].Nodes, id)
			return id
		}
		var epilCond uint16
		switch ivKind {
		case 1:
			epilCond = addEpil(Node{Op: opIVLtU, Typ: MtI32, Arg0: ivMainNext, Arg1: ivLimit})
		case 2:
			epilCond = addEpil(Node{Op: opIVLtS, Typ: MtI32, Arg0: ivMainNext, Arg1: ivLimit})
		case 3:
			c0Op := OpConstI32
			if ivIs64 {
				c0Op = OpConstI64
			}
			c0 := addEpil(Node{Op: c0Op, Typ: ivTyp, Imm64: 0, Remat: true})
			epilCond = addEpil(Node{Op: opIVNe, Typ: MtI32, Arg0: ivMainNext, Arg1: c0})
		case 4:
			epilCond = addEpil(Node{Op: opIVNe, Typ: MtI32, Arg0: ivMainNext, Arg1: ivLimit})
		}
		f.Blocks[epilID].TermCond = epilCond

		// Recover 32-bit Wasm pointers once on exit from mainID for any promoted
		// 64-bit host-pointer Phis: pExit = pInit + uint32(hostNext - hostInit).
		for pi := 0; pi < nPhis; pi++ {
			if !hostProm[pi] {
				continue
			}
			diff64 := addEpil(Node{Op: OpI64Sub, Typ: MtI64, Arg0: curPhiVals[pi], Arg1: hostInit[pi], Arg2: NoVal})
			diff32 := addEpil(Node{Op: OpI32WrapI64, Typ: MtI32, Arg0: diff64, Arg1: NoVal, Arg2: NoVal})
			curPhiVals[pi] = addEpil(Node{Op: OpI32Add, Typ: MtI32, Arg0: phis[pi].initV, Arg1: diff32, Arg2: NoVal})
		}

		// Wire epilID as an additional predecessor into hdrID and update hdrID's Phis.
		f.Blocks[hdrID].Unrolled = true
		f.Blocks[mainID].Unrolled = true
		f.Blocks[hdrID].Preds = SlabAppendOne(f.Slab, f.Blocks[hdrID].Preds, epilID)
		for pi := 0; pi < nPhis; pi++ {
			pd := &f.Phis[f.Nodes[phis[pi].id].Arg0]
			newStart := uint32(len(f.PhiInputs))
			for k := uint16(0); k < pd.InCount; k++ {
				f.PhiInputs = SlabAppendOne(f.Slab,

					f.PhiInputs, f.PhiInputs[pd.InStart+uint32(k)])
			}
			f.PhiInputs = SlabAppendOne(f.Slab,

				f.PhiInputs, PhiInput{Pred: epilID, Val: curPhiVals[pi]})
			pd.InStart = newStart
			pd.InCount++
			pd.InCap = pd.InCount
		}

		// Wire epilID into exitID: update existing exitID phis, and if outside
		// blocks directly used hdr phi nextVals, insert exit merge phis in exitID.
		f.Blocks[exitID].Preds = SlabAppendOne(f.Slab, f.Blocks[exitID].Preds, epilID)
		for _, pnid := range f.Blocks[exitID].Phis {
			pn := &f.Nodes[pnid]
			if pn.Dead || pn.Op != OpPhi {
				continue
			}
			pd := &f.Phis[pn.Arg0]
			var hdrVal uint16 = NoVal
			for k := uint16(0); k < pd.InCount; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred == hdrID {
					hdrVal = inp.Val
					break
				}
			}
			if hdrVal == NoVal {
				continue
			}
			epilVal := hdrVal
			if idx := isPhiNext(hdrVal); idx >= 0 {
				epilVal = curPhiVals[idx]
			}
			newStart := uint32(len(f.PhiInputs))
			for k := uint16(0); k < pd.InCount; k++ {
				f.PhiInputs = SlabAppendOne(f.Slab,

					f.PhiInputs, f.PhiInputs[pd.InStart+uint32(k)])
			}
			f.PhiInputs = SlabAppendOne(f.Slab,

				f.PhiInputs, PhiInput{Pred: epilID, Val: epilVal})
			pd.InStart = newStart
			pd.InCount++
			pd.InCap = pd.InCount
		}
		if hasDirectOutsideUse {
			var exitPhiFor [14]uint16
			for pi := range exitPhiFor {
				exitPhiFor[pi] = NoVal
			}
			getExitPhi := func(v uint16) uint16 {
				if v == NoVal || int(v) >= len(f.Nodes) || f.Nodes[v].Block != hdrID {
					return v
				}
				idx := isPhiNext(v)
				if idx < 0 {
					return v
				}
				if exitPhiFor[idx] != NoVal {
					return exitPhiFor[idx]
				}
				inStart := uint32(len(f.PhiInputs))
				f.PhiInputs = SlabAppend(f.Slab,

					f.PhiInputs,
					PhiInput{Pred: hdrID, Val: v},
					PhiInput{Pred: epilID, Val: curPhiVals[idx]},
				)
				phiIdx := uint16(len(f.Phis))
				epVal := uint16(len(f.Nodes))
				vn := f.Nodes[v]
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op:       OpPhi,
						Typ:      vn.Typ,
						Arg0:     phiIdx,
						Arg1:     NoVal,
						Arg2:     NoVal,
						Block:    exitID,
						PhysReg:  RegNone,
						HomeSlot: NoSlot,
						IsGCRef:  vn.IsGCRef,
						RefKind:  vn.RefKind,
					})
				f.Phis = SlabAppendOne(f.Slab,

					f.Phis, PhiDesc{
						ValID:   epVal,
						Local:   0xFFFF,
						Typ:     vn.Typ,
						Block:   exitID,
						InStart: inStart,
						InCount: 2,
						InCap:   2,
					})
				f.Blocks[exitID].Phis = SlabAppendOne(f.Slab,

					f.Blocks[exitID].Phis, epVal)
				exitPhiFor[idx] = epVal
				return epVal
			}
			for _, bid := range f.RPO {
				if bid == hdrID || bid == mainID || bid == epilID {
					continue
				}
				if tc := f.Blocks[bid].TermCond; tc != NoVal {
					f.Blocks[bid].TermCond = getExitPhi(tc)
				}
				for _, nid := range f.Blocks[bid].Nodes {
					if f.Nodes[nid].Dead || f.Nodes[nid].Op == OpPhi {
						continue
					}
					// Copy node by value before calling getExitPhi, which may
					// append to f.Nodes and reallocate the backing slice.
					tmp := f.Nodes[nid]
					f.RemapNodeArgs(&tmp, getExitPhi)
					f.Nodes[nid] = tmp
				}
				if bid != exitID {
					for _, pVal := range f.Blocks[bid].Phis {
						if f.Nodes[pVal].Dead || f.Nodes[pVal].Op != OpPhi {
							continue
						}
						phiIdx := f.Nodes[pVal].Arg0
						inStart := f.Phis[phiIdx].InStart
						inCount := f.Phis[phiIdx].InCount
						for k := uint16(0); k < inCount; k++ {
							oldV := f.PhiInputs[inStart+uint32(k)].Val
							if oldV != NoVal {
								newV := getExitPhi(oldV)
								f.PhiInputs[inStart+uint32(k)].Val = newV
							}
						}
					}
				}
			}
		}

		changed = true
	}
	if changed {
		f.ComputeRPO()
	}
	return changed
}

// reassociateUnrolledReductions rewrites serial 2..4-step integer reduction chains
// on single-block loop Phis (e.g. `((((acc + x0) + x1) + x2) + x3)`) into balanced
// trees (`acc + ((x0 + x1) + (x2 + x3))`). Bit-exact under Wasm modular integer
// arithmetic (add, xor, or, and, mul); cuts loop-carried critical-path latency by
// 2x-4x on wide OoO cores without adding any Phi registers or new SSA nodes.
//
//go:noinline
func (f *zColdFunc) reassociateUnrolledReductions() {
	if !f.HasAnyLoop || len(f.Nodes) == 0 {
		return
	}
	isAssocIntOp := func(op Op) bool {
		switch op {
		case OpI32Add, OpI64Add, OpI32Sub, OpI64Sub,
			OpI32Xor, OpI64Xor, OpI32Or, OpI64Or, OpI32And, OpI64And, OpI32Mul, OpI64Mul,
			OpF32Min, OpF32Max, OpF64Min, OpF64Max:
			return true
		default:
			return false
		}
	}
	findRedBody := func(hdrID uint16) uint16 {
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || hdr.Term != TermBranch || len(hdr.Phis) == 0 {
			return NoBlock
		}
		if (hdr.Succ0 == hdrID || hdr.Succ1 == hdrID) && len(hdr.Nodes) >= 4 {
			return hdrID
		}
		for _, succ := range [2]uint16{hdr.Succ0, hdr.Succ1} {
			if succ == NoBlock || succ == hdrID {
				continue
			}
			sb := &f.Blocks[succ]
			if sb.Term == TermJump && sb.Succ0 == hdrID && len(sb.Preds) == 1 && sb.Preds[0] == hdrID && len(sb.Phis) == 0 && len(sb.Nodes) >= 4 {
				return succ
			}
		}
		return NoBlock
	}
	hasCandLoop := false
	for _, bid := range f.RPO {
		if findRedBody(bid) != NoBlock {
			hasCandLoop = true
			break
		}
	}
	if !hasCandLoop {
		return
	}
	tmpMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(tmpMark)
	useCnt := SlabMake[uint16](f.TmpSlab, len(f.Nodes))
	bump := func(v uint16) {
		if v != NoVal && int(v) < len(useCnt) && useCnt[v] < 0xFFFF {
			useCnt[v]++
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			bump(b.TermCond)
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.forEachNodeUse(nd, bump)
		}
	}
	for pi := range f.Phis {
		p := &f.Phis[pi]
		if f.Nodes[p.ValID].Dead {
			continue
		}
		for k := uint16(0); k < p.InCount; k++ {
			bump(f.PhiInputs[p.InStart+uint32(k)].Val)
		}
	}
	for _, hdrID := range f.RPO {
		bodyID := findRedBody(hdrID)
		if bodyID == NoBlock {
			continue
		}
		hdr := &f.Blocks[hdrID]
		body := &f.Blocks[bodyID]
		for _, phiID := range hdr.Phis {
			pn := &f.Nodes[phiID]
			if pn.Dead || pn.Op != OpPhi || (pn.Typ != MtI32 && pn.Typ != MtI64 && pn.Typ != MtF32 && pn.Typ != MtF64) {
				continue
			}
			pd := &f.Phis[pn.Arg0]
			backVal := uint16(NoVal)
			for k := uint16(0); k < pd.InCount; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if inp.Pred == bodyID {
					backVal = inp.Val
					break
				}
			}
			if backVal == NoVal || int(backVal) >= len(f.Nodes) {
				continue
			}
			bn := &f.Nodes[backVal]
			if bn.Dead || bn.Block != bodyID || !isAssocIntOp(bn.Op) {
				continue
			}
			op := bn.Op
			isSub := op == OpI32Sub || op == OpI64Sub
			var revT [4]uint16
			var revX [4]uint16
			k := 0
			cur := backVal
			matched := false
			for k < 4 {
				cn := &f.Nodes[cur]
				if cn.Dead || cn.Block != bodyID || cn.Op != op {
					break
				}
				if k > 0 && useCnt[cur] != 1 {
					break
				}
				a0, a1 := cn.Arg0, cn.Arg1
				if a0 == NoVal || a1 == NoVal {
					break
				}
				if a0 == phiID {
					revT[k], revX[k] = cur, a1
					k++
					matched = true
					break
				}
				if !isSub && a1 == phiID {
					revT[k], revX[k] = cur, a0
					k++
					matched = true
					break
				}
				a0ok := int(a0) < len(f.Nodes) && !f.Nodes[a0].Dead && f.Nodes[a0].Block == bodyID && f.Nodes[a0].Op == op && useCnt[a0] == 1
				a1ok := !isSub && int(a1) < len(f.Nodes) && !f.Nodes[a1].Dead && f.Nodes[a1].Block == bodyID && f.Nodes[a1].Op == op && useCnt[a1] == 1
				if a0ok && !a1ok {
					revT[k], revX[k] = cur, a1
					k++
					cur = a0
				} else if a1ok && !a0ok {
					revT[k], revX[k] = cur, a0
					k++
					cur = a1
				} else {
					break
				}
			}
			if !matched || k < 2 {
				continue
			}
			var ts [4]uint16
			var xs [4]uint16
			allConst := true
			bad := false
			for i := 0; i < k; i++ {
				ts[i] = revT[k-1-i]
				xs[i] = revX[k-1-i]
				if xs[i] == phiID {
					bad = true
					break
				}
				if !f.Nodes[xs[i]].Op.IsConst() {
					allConst = false
				}
				for j := 0; j < k; j++ {
					if xs[i] == revT[j] {
						bad = true
						break
					}
				}
				if bad {
					break
				}
			}
			if bad || allConst {
				continue
			}
			// Verify ts[0..k-1] appear in strictly increasing order in body.Nodes.
			var pos [4]int
			for i := 0; i < k; i++ {
				pos[i] = -1
			}
			for idx, nid := range body.Nodes {
				for i := 0; i < k; i++ {
					if nid == ts[i] {
						pos[i] = idx
					}
				}
			}
			orderOK := pos[0] >= 0
			for i := 1; i < k; i++ {
				if pos[i] <= pos[i-1] {
					orderOK = false
					break
				}
			}
			if !orderOK {
				continue
			}
			// Rewrite in-place and rebuild body.Nodes preserving strict SSA order.
			// For OpI32Sub/OpI64Sub: (((acc - x0) - x1) ...) == acc - (x0 + x1 + ...),
			// so inner tree nodes become Add while the final node stays Sub(phiID, sum).
			if isSub {
				addOp := OpI32Add
				if op == OpI64Sub {
					addOp = OpI64Add
				}
				for i := 0; i < k-1; i++ {
					f.Nodes[ts[i]].Op = addOp
				}
			}
			out := SlabCap[uint16](f.TmpSlab, len(body.Nodes))
			switch k {
			case 2:
				f.Nodes[ts[0]].Arg0, f.Nodes[ts[0]].Arg1 = xs[0], xs[1]
				f.Nodes[ts[1]].Arg0, f.Nodes[ts[1]].Arg1 = phiID, ts[0]
				for idx, nid := range body.Nodes {
					if idx == pos[0] {
						continue
					}
					if idx == pos[1] {
						out = append(out, ts[0], ts[1])
						continue
					}
					out = append(out, nid)
				}
			case 3:
				f.Nodes[ts[0]].Arg0, f.Nodes[ts[0]].Arg1 = xs[0], xs[1]
				f.Nodes[ts[1]].Arg0, f.Nodes[ts[1]].Arg1 = ts[0], xs[2]
				f.Nodes[ts[2]].Arg0, f.Nodes[ts[2]].Arg1 = phiID, ts[1]
				for idx, nid := range body.Nodes {
					if idx == pos[0] || idx == pos[1] {
						continue
					}
					if idx == pos[2] {
						out = append(out, ts[0], ts[1], ts[2])
						continue
					}
					out = append(out, nid)
				}
			case 4:
				f.Nodes[ts[0]].Arg0, f.Nodes[ts[0]].Arg1 = xs[0], xs[1]
				f.Nodes[ts[1]].Arg0, f.Nodes[ts[1]].Arg1 = xs[2], xs[3]
				f.Nodes[ts[2]].Arg0, f.Nodes[ts[2]].Arg1 = ts[0], ts[1]
				f.Nodes[ts[3]].Arg0, f.Nodes[ts[3]].Arg1 = phiID, ts[2]
				for idx, nid := range body.Nodes {
					if idx == pos[0] || idx == pos[2] {
						continue
					}
					if idx == pos[1] {
						out = append(out, ts[0])
						continue
					}
					if idx == pos[3] {
						out = append(out, ts[1], ts[2], ts[3])
						continue
					}
					out = append(out, nid)
				}
			}
			copy(body.Nodes, out)
		}
	}
}

// foldFPMinMaxNum collapses the IEEE-754 minNum/maxNum 6/7-block CFG diamond
// emitted by Zig (@min/@max) and LLVM/Rust (f32::min/max, f64::min/max) into
// a single ARM64 FMINNM/FMAXNM SSA node (OpF32Min/Max / OpF64Min/Max with Sub=1).
//
// Pattern matched (for both f32 and f64, min and max):
//   B0: if (a != a) goto nanA else B4
//   B4: if (b == b) goto B5 else nanB          (or b != b)
//   B5: if ((bits(a) ^ bits(b)) >s -1) goto B7 else B8
//   B7: sel1 = select(a, b, a < b) -> goto B3/M (same sign)
//   B8: sel2 = select(a, b, bits(a) <s 0) -> goto M (opposite sign)
//   M:  phi([nanB: a], [B8: sel2], [B3: phi(B0:b, B7:sel1)])
//
//go:noinline
func (zc *zColdFunc) foldFPMinMaxNum() bool {
	f := zc.Func
	if len(f.RPO) < 6 || len(f.Nodes) >= MaxNodes-2 {
		return false
	}
	nInit := len(f.Nodes)
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	useCnt := SlabMake[uint16](f.TmpSlab, nInit)
	bump := func(v uint16) {
		if v != NoVal && int(v) < nInit && useCnt[v] < 0xFFFF {
			useCnt[v]++
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		bump(b.TermCond)
		for _, pnid := range b.Phis {
			if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
				continue
			}
			pd := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				bump(f.PhiInputs[pd.InStart+uint32(k)].Val)
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.forEachNodeUse(nd, bump)
		}
	}

	isConstZero := func(v uint16, is64 bool) bool {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return false
		}
		nd := &f.Nodes[v]
		return ((is64 && nd.Op == OpConstI64) || (!is64 && nd.Op == OpConstI32)) && nd.Imm64 == 0
	}
	isConstNeg1 := func(v uint16, is64 bool) bool {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return false
		}
		nd := &f.Nodes[v]
		if is64 {
			return nd.Op == OpConstI64 && nd.Imm64 == ^uint64(0)
		}
		return nd.Op == OpConstI32 && uint32(nd.Imm64) == 0xFFFFFFFF
	}
	hasOnlyPure := func(b *Block) bool {
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			if !nd.Op.IsPure() || nd.Op == OpParam || nd.Op == OpPhi || nd.Op == OpHostBase || nd.Op == OpHostConstBase {
				return false
			}
		}
		return true
	}
	isEmptyBlk := func(b *Block) bool {
		for _, nid := range b.Nodes {
			if !f.Nodes[nid].Dead {
				return false
			}
		}
		return true
	}
	livePhiCount := func(b *Block) (uint16, int) {
		var only uint16 = NoVal
		cnt := 0
		for _, pnid := range b.Phis {
			if !f.Nodes[pnid].Dead {
				only = pnid
				cnt++
			}
		}
		return only, cnt
	}
	matchNaNCheck := func(b *Block) (val uint16, isF64 bool, nanBlk, numBlk uint16, ok bool) {
		if b.Term != TermBranch || b.TermCond == NoVal || b.Succ0 == NoBlock || b.Succ1 == NoBlock || b.Succ0 == b.Succ1 {
			return 0, false, 0, 0, false
		}
		cn := &f.Nodes[b.TermCond]
		if cn.Dead || cn.Arg0 == NoVal || cn.Arg0 != cn.Arg1 {
			return 0, false, 0, 0, false
		}
		switch cn.Op {
		case OpF32Ne:
			return cn.Arg0, false, b.Succ0, b.Succ1, true
		case OpF32Eq:
			return cn.Arg0, false, b.Succ1, b.Succ0, true
		case OpF64Ne:
			return cn.Arg0, true, b.Succ0, b.Succ1, true
		case OpF64Eq:
			return cn.Arg0, true, b.Succ1, b.Succ0, true
		}
		return 0, false, 0, 0, false
	}

	changed := false
	deadBlk := SlabMake[bool](f.TmpSlab, len(f.Blocks))

	for _, b0ID := range f.RPO {
		if deadBlk[b0ID] || len(f.Nodes) >= MaxNodes-2 {
			continue
		}
		b0 := &f.Blocks[b0ID]
		a, isF64, nanABlk, b4ID, ok := matchNaNCheck(b0)
		if !ok || deadBlk[b4ID] || b4ID == b0ID {
			continue
		}
		b4 := &f.Blocks[b4ID]
		if len(b4.Preds) != 1 || b4.Preds[0] != b0ID || len(b4.Phis) != 0 || !hasOnlyPure(b4) {
			continue
		}
		b, isF64b, nanBBlk, b5ID, ok4 := matchNaNCheck(b4)
		if !ok4 || isF64b != isF64 || b == a || deadBlk[b5ID] || b5ID == b0ID || b5ID == b4ID {
			continue
		}
		b5 := &f.Blocks[b5ID]
		if len(b5.Preds) != 1 || b5.Preds[0] != b4ID || len(b5.Phis) != 0 || b5.Term != TermBranch || b5.TermCond == NoVal ||
			b5.Succ0 == NoBlock || b5.Succ1 == NoBlock || b5.Succ0 == b5.Succ1 || !hasOnlyPure(b5) {
			continue
		}

		// B5 must test (reinterpret(a) ^ reinterpret(b)) >=s 0 (same sign) vs <s 0 (opposite sign).
		c5 := &f.Nodes[b5.TermCond]
		if c5.Dead {
			continue
		}
		var xorID uint16 = NoVal
		var sameSignBlk, oppSignBlk uint16 = NoBlock, NoBlock
		if !isF64 {
			switch c5.Op {
			case OpI32GtS:
				if isConstNeg1(c5.Arg1, false) {
					xorID, sameSignBlk, oppSignBlk = c5.Arg0, b5.Succ0, b5.Succ1
				}
			case OpI32GeS:
				if isConstZero(c5.Arg1, false) {
					xorID, sameSignBlk, oppSignBlk = c5.Arg0, b5.Succ0, b5.Succ1
				}
			case OpI32LtS:
				if isConstZero(c5.Arg1, false) {
					xorID, sameSignBlk, oppSignBlk = c5.Arg0, b5.Succ1, b5.Succ0
				}
			case OpI32LeS:
				if isConstNeg1(c5.Arg1, false) {
					xorID, sameSignBlk, oppSignBlk = c5.Arg0, b5.Succ1, b5.Succ0
				}
			}
		} else {
			switch c5.Op {
			case OpI64GtS:
				if isConstNeg1(c5.Arg1, true) {
					xorID, sameSignBlk, oppSignBlk = c5.Arg0, b5.Succ0, b5.Succ1
				}
			case OpI64GeS:
				if isConstZero(c5.Arg1, true) {
					xorID, sameSignBlk, oppSignBlk = c5.Arg0, b5.Succ0, b5.Succ1
				}
			case OpI64LtS:
				if isConstZero(c5.Arg1, true) {
					xorID, sameSignBlk, oppSignBlk = c5.Arg0, b5.Succ1, b5.Succ0
				}
			case OpI64LeS:
				if isConstNeg1(c5.Arg1, true) {
					xorID, sameSignBlk, oppSignBlk = c5.Arg0, b5.Succ1, b5.Succ0
				}
			}
		}
		if xorID == NoVal || int(xorID) >= len(f.Nodes) {
			continue
		}
		xorNd := &f.Nodes[xorID]
		wantXorOp := OpI32Xor
		wantReintOp := OpI32ReinterpretF32
		if isF64 {
			wantXorOp = OpI64Xor
			wantReintOp = OpI64ReinterpretF64
		}
		if xorNd.Dead || xorNd.Op != wantXorOp {
			continue
		}
		r0, r1 := xorNd.Arg0, xorNd.Arg1
		if r0 == NoVal || r1 == NoVal || int(r0) >= len(f.Nodes) || int(r1) >= len(f.Nodes) {
			continue
		}
		rn0, rn1 := &f.Nodes[r0], &f.Nodes[r1]
		if rn0.Op != wantReintOp || rn1.Op != wantReintOp {
			continue
		}
		var bitsA, bitsB uint16 = NoVal, NoVal
		if rn0.Arg0 == a && rn1.Arg0 == b {
			bitsA, bitsB = r0, r1
		} else if rn0.Arg0 == b && rn1.Arg0 == a {
			bitsA, bitsB = r1, r0
		} else {
			continue
		}

		// B7 (sameSignBlk) and B8 (oppSignBlk).
		if deadBlk[sameSignBlk] || deadBlk[oppSignBlk] {
			continue
		}
		b7 := &f.Blocks[sameSignBlk]
		b8 := &f.Blocks[oppSignBlk]
		if len(b7.Preds) != 1 || b7.Preds[0] != b5ID || len(b7.Phis) != 0 || b7.Term != TermJump || b7.Succ0 == NoBlock || !hasOnlyPure(b7) {
			continue
		}
		if len(b8.Preds) != 1 || b8.Preds[0] != b5ID || len(b8.Phis) != 0 || b8.Term != TermJump || b8.Succ0 == NoBlock || !hasOnlyPure(b8) {
			continue
		}

		// Locate the select in B7 and verify it picks min(a,b) or max(a,b).
		var sel1ID uint16 = NoVal
		for i := len(b7.Nodes) - 1; i >= 0; i-- {
			nid := b7.Nodes[i]
			if !f.Nodes[nid].Dead && f.Nodes[nid].Op == OpSelect {
				sel1ID = nid
				break
			}
		}
		if sel1ID == NoVal {
			continue
		}
		sel1 := &f.Nodes[sel1ID]
		if sel1.Arg2 == NoVal || int(sel1.Arg2) >= len(f.Nodes) {
			continue
		}
		cmp1 := &f.Nodes[sel1.Arg2]
		if cmp1.Dead {
			continue
		}
		// Determine whether cmp1 tests "a < b" (cmpALtB = true) or "a > b" (cmpALtB = false).
		var cmpALtB, cmpOK bool
		if !isF64 {
			switch cmp1.Op {
			case OpF32Lt, OpF32Le:
				if cmp1.Arg0 == a && cmp1.Arg1 == b {
					cmpALtB, cmpOK = true, true
				} else if cmp1.Arg0 == b && cmp1.Arg1 == a {
					cmpALtB, cmpOK = false, true
				}
			case OpF32Gt, OpF32Ge:
				if cmp1.Arg0 == a && cmp1.Arg1 == b {
					cmpALtB, cmpOK = false, true
				} else if cmp1.Arg0 == b && cmp1.Arg1 == a {
					cmpALtB, cmpOK = true, true
				}
			}
		} else {
			switch cmp1.Op {
			case OpF64Lt, OpF64Le:
				if cmp1.Arg0 == a && cmp1.Arg1 == b {
					cmpALtB, cmpOK = true, true
				} else if cmp1.Arg0 == b && cmp1.Arg1 == a {
					cmpALtB, cmpOK = false, true
				}
			case OpF64Gt, OpF64Ge:
				if cmp1.Arg0 == a && cmp1.Arg1 == b {
					cmpALtB, cmpOK = false, true
				} else if cmp1.Arg0 == b && cmp1.Arg1 == a {
					cmpALtB, cmpOK = true, true
				}
			}
		}
		if !cmpOK {
			continue
		}
		var isMax bool
		if sel1.Arg0 == a && sel1.Arg1 == b {
			isMax = !cmpALtB
		} else if sel1.Arg0 == b && sel1.Arg1 == a {
			isMax = cmpALtB
		} else {
			continue
		}

		// Locate the select in B8 and verify it picks negative (min) or non-negative (max) when signs differ.
		var sel2ID uint16 = NoVal
		for i := len(b8.Nodes) - 1; i >= 0; i-- {
			nid := b8.Nodes[i]
			if !f.Nodes[nid].Dead && f.Nodes[nid].Op == OpSelect {
				sel2ID = nid
				break
			}
		}
		if sel2ID == NoVal {
			continue
		}
		sel2 := &f.Nodes[sel2ID]
		if sel2.Arg2 == NoVal || int(sel2.Arg2) >= len(f.Nodes) {
			continue
		}
		cmp2 := &f.Nodes[sel2.Arg2]
		if cmp2.Dead {
			continue
		}
		// Determine whether cmp2 is true when a is negative (condANeg = true) or when b is negative (condANeg = false).
		var condANeg, cmp2OK bool
		checkSignCmp := func(op Op, arg0, arg1 uint16, is64 bool) (bool, bool) {
			ltOp, leOp, gtOp, geOp := OpI32LtS, OpI32LeS, OpI32GtS, OpI32GeS
			if is64 {
				ltOp, leOp, gtOp, geOp = OpI64LtS, OpI64LeS, OpI64GtS, OpI64GeS
			}
			switch op {
			case ltOp:
				if isConstZero(arg1, is64) {
					if arg0 == bitsA {
						return true, true
					}
					if arg0 == bitsB {
						return false, true
					}
				}
			case leOp:
				if isConstNeg1(arg1, is64) {
					if arg0 == bitsA {
						return true, true
					}
					if arg0 == bitsB {
						return false, true
					}
				}
			case geOp:
				if isConstZero(arg1, is64) {
					if arg0 == bitsA {
						return false, true
					}
					if arg0 == bitsB {
						return true, true
					}
				}
			case gtOp:
				if isConstNeg1(arg1, is64) {
					if arg0 == bitsA {
						return false, true
					}
					if arg0 == bitsB {
						return true, true
					}
				}
			}
			return false, false
		}
		condANeg, cmp2OK = checkSignCmp(cmp2.Op, cmp2.Arg0, cmp2.Arg1, isF64)
		if !cmp2OK {
			continue
		}
		var oppIsMax bool
		if sel2.Arg0 == a && sel2.Arg1 == b {
			oppIsMax = !condANeg
		} else if sel2.Arg0 == b && sel2.Arg1 == a {
			oppIsMax = condANeg
		} else {
			continue
		}
		if oppIsMax != isMax {
			continue
		}

		// Verify merge structure: M = b8.Succ0.
		mID := b8.Succ0
		if deadBlk[mID] || mID == b0ID || mID == b4ID || mID == b5ID || mID == sameSignBlk || mID == oppSignBlk {
			continue
		}
		var b3ID, b6ID uint16 = NoBlock, NoBlock
		var p3ID uint16 = NoVal
		if b7.Succ0 == nanABlk && nanABlk != mID {
			b3ID = nanABlk
			b3 := &f.Blocks[b3ID]
			if len(b3.Preds) != 2 || b3.Term != TermJump || b3.Succ0 != mID || !isEmptyBlk(b3) {
				continue
			}
			if !((b3.Preds[0] == b0ID && b3.Preds[1] == sameSignBlk) || (b3.Preds[0] == sameSignBlk && b3.Preds[1] == b0ID)) {
				continue
			}
			p3, nP3 := livePhiCount(b3)
			if nP3 != 1 {
				continue
			}
			pd3 := &f.Phis[f.Nodes[p3].Arg0]
			var vFrom0, vFrom7 uint16 = NoVal, NoVal
			for k := uint16(0); k < pd3.InCount; k++ {
				in := f.PhiInputs[pd3.InStart+uint32(k)]
				if in.Pred == b0ID {
					vFrom0 = in.Val
				} else if in.Pred == sameSignBlk {
					vFrom7 = in.Val
				}
			}
			if vFrom0 != b || vFrom7 != sel1ID {
				continue
			}
			p3ID = p3
		} else if b7.Succ0 != mID || nanABlk != mID {
			continue
		}

		nanBEdgePred := b4ID
		if nanBBlk != mID {
			b6ID = nanBBlk
			b6 := &f.Blocks[b6ID]
			if len(b6.Preds) != 1 || b6.Preds[0] != b4ID || len(b6.Phis) != 0 || b6.Term != TermJump || b6.Succ0 != mID || !isEmptyBlk(b6) {
				continue
			}
			nanBEdgePred = b6ID
		}

		mBlk := &f.Blocks[mID]
		expectedPreds := 3
		if b3ID == NoBlock {
			expectedPreds = 4
		}
		if len(mBlk.Preds) != expectedPreds {
			continue
		}
		pM, nPM := livePhiCount(mBlk)
		if nPM != 1 {
			continue
		}
		pdM := &f.Phis[f.Nodes[pM].Arg0]
		matchedM := 0
		phiMOK := true
		for k := uint16(0); k < pdM.InCount; k++ {
			in := f.PhiInputs[pdM.InStart+uint32(k)]
			switch {
			case in.Pred == nanBEdgePred && in.Val == a:
				matchedM++
			case in.Pred == oppSignBlk && in.Val == sel2ID:
				matchedM++
			case b3ID != NoBlock && in.Pred == b3ID && in.Val == p3ID:
				matchedM++
			case b3ID == NoBlock && in.Pred == b0ID && in.Val == b:
				matchedM++
			case b3ID == NoBlock && in.Pred == sameSignBlk && in.Val == sel1ID:
				matchedM++
			default:
				phiMOK = false
			}
		}
		if !phiMOK || matchedM != expectedPreds {
			continue
		}

		// Verify no internal value is used outside this diamond.
		// Internal values used only within the diamond:
		// b4.TermCond (1), b5.TermCond (1), xorID (1), bitsA (1 or 2), bitsB (1 or 2),
		// cmp1 (1), sel1 (1), cmp2 (1), sel2 (1), p3 (1).
		intBlks := [6]uint16{b4ID, b5ID, sameSignBlk, oppSignBlk, b3ID, b6ID}
		inSub := func(bid uint16) bool {
			for _, ib := range intBlks {
				if ib != NoBlock && ib == bid {
					return true
				}
			}
			return false
		}
		// Count uses of each internal node INSIDE the diamond + pM.
		extUse := false
		for _, ib := range intBlks {
			if ib == NoBlock {
				continue
			}
			blk := &f.Blocks[ib]
			for _, nid := range blk.Nodes {
				if f.Nodes[nid].Dead || f.Nodes[nid].Op.IsConst() || int(nid) >= nInit {
					continue
				}
				// Re-count internal uses of nid across intBlks + pM.
				iu := uint16(0)
				for _, jb := range intBlks {
					if jb == NoBlock {
						continue
					}
					jbk := &f.Blocks[jb]
					if jbk.TermCond == nid {
						iu++
					}
					for _, pn := range jbk.Phis {
						if !f.Nodes[pn].Dead {
							pd := &f.Phis[f.Nodes[pn].Arg0]
							for k := uint16(0); k < pd.InCount; k++ {
								if f.PhiInputs[pd.InStart+uint32(k)].Val == nid {
									iu++
								}
							}
						}
					}
					for _, jn := range jbk.Nodes {
						if !f.Nodes[jn].Dead && !f.Nodes[jn].Op.IsConst() {
							f.forEachNodeUse(&f.Nodes[jn], func(v uint16) {
								if v == nid {
									iu++
								}
							})
						}
					}
				}
				for k := uint16(0); k < pdM.InCount; k++ {
					if f.PhiInputs[pdM.InStart+uint32(k)].Val == nid {
						iu++
					}
				}
				if useCnt[nid] > iu {
					extUse = true
					break
				}
			}
			if extUse {
				break
			}
		}
		if b3ID != NoBlock && int(p3ID) < nInit && useCnt[p3ID] > 1 {
			extUse = true
		}
		if extUse {
			continue
		}
		_ = inSub

		// Rewrite B0 -> OpF32Min/Max (Sub=1) -> Jump M!
		var newOp Op
		var newTyp MachineType
		if isF64 {
			newTyp = MtF64
			if isMax {
				newOp = OpF64Max
			} else {
				newOp = OpF64Min
			}
		} else {
			newTyp = MtF32
			if isMax {
				newOp = OpF32Max
			} else {
				newOp = OpF32Min
			}
		}
		newID := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op:       newOp,
			Typ:      newTyp,
			Sub:      1, // IEEE-754 minNum / maxNum (ARM64 FMINNM / FMAXNM)
			Arg0:     a,
			Arg1:     b,
			Arg2:     NoVal,
			Block:    b0ID,
			PhysReg:  RegNone,
			HomeSlot: NoSlot,
		})
		b0.Nodes = SlabAppendOne(f.Slab, b0.Nodes, newID)
		b0.Term = TermJump
		b0.TermCond = NoVal
		b0.Succ0 = mID
		b0.Succ1 = NoBlock

		// Collapse M's single Phi to a 1-input Phi from b0ID -> newID.
		f.PhiInputs[pdM.InStart] = PhiInput{Pred: b0ID, Val: newID}
		pdM.InCount = 1
		mBlk.Preds = SlabAppendOne(f.Slab, mBlk.Preds[:0], b0ID)

		for _, ib := range intBlks {
			if ib != NoBlock {
				deadBlk[ib] = true
				db := &f.Blocks[ib]
				db.Term = TermNone
				db.TermCond = NoVal
				db.Succ0 = NoBlock
				db.Succ1 = NoBlock
				db.Preds = nil
			}
		}
		changed = true
	}
	return changed
}
