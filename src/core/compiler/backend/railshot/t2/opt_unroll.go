// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"math/bits"
	"slices"
)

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

func (f *Func) buildRPOIndex() ([]int, []uint16) {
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
func (f *Func) matchSmallInnerLoop(hdrID uint16, maxPhis int, rpoIdx []int) (smallInnerLoop, bool) {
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

func (f *Func) collectLoopHeaderPhis(hdrID, latchID uint16) ([]loopUnrollPhi, bool) {
	hdr := &f.Blocks[hdrID]
	phis := make([]loopUnrollPhi, 0, len(hdr.Phis))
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

func (f *Func) collectLoopDirectUses(lp smallInnerLoop, isInLoopDef func(uint16) bool) map[uint16]map[uint16]bool {
	return f.collectLoopDirectUsesInBlks(lp, isInLoopDef, f.RPO)
}

func (f *Func) collectLoopDirectUsesInBlks(lp smallInnerLoop, isInLoopDef func(uint16) bool, blks []uint16) map[uint16]map[uint16]bool {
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
	return directUseBlks
}

func (f *Func) collectLoopExistPhiPatches(lp smallInnerLoop) []loopExistPhiPatch {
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
					patches = append(patches, loopExistPhiPatch{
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

func (f *Func) finalizeUnrolledLoop(
	lp smallInnerLoop,
	lastLatch uint16,
	phis []loopUnrollPhi,
	curOf func(uint16) uint16,
	existPatches []loopExistPhiPatch,
	replaceOldE1 bool,
	newExitPhis []loopExitPhiPlan,
	clonedBlks map[uint16]bool,
) {
	f.finalizeUnrolledLoopInBlks(lp, lastLatch, phis, curOf, existPatches, replaceOldE1, newExitPhis, clonedBlks, f.RPO, nil)
}

func (f *Func) finalizeUnrolledLoopInBlks(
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
			f.PhiInputs = append(f.PhiInputs, inp)
		}
		f.PhiInputs = append(f.PhiInputs, ep.inputs...)
		p.InStart = newStart
		p.InCount = uint16(uint32(len(f.PhiInputs)) - newStart)
	}
	if len(newExitPhis) == 0 {
		return
	}
	rewriteMap := make(map[uint16]uint16, len(newExitPhis))
	for pi := range newExitPhis {
		np := &newExitPhis[pi]
		inStart := uint32(len(f.PhiInputs))
		f.PhiInputs = append(f.PhiInputs, np.inputs...)
		phiIdx := uint16(len(f.Phis))
		phiNID := uint16(len(f.Nodes))
		f.Phis = append(f.Phis, PhiDesc{
			ValID:   phiNID,
			Local:   0xFFFF,
			Typ:     f.Nodes[np.origVal].Typ,
			Block:   np.exitBlk,
			InStart: inStart,
			InCount: uint16(len(np.inputs)),
			InCap:   uint16(len(np.inputs)),
		})
		f.Nodes = append(f.Nodes, Node{
			Op: OpPhi, Typ: f.Nodes[np.origVal].Typ, Arg0: phiIdx, Block: np.exitBlk,
			PhysReg: RegNone, HomeSlot: NoSlot,
		})
		f.Blocks[np.exitBlk].Phis = append(f.Blocks[np.exitBlk].Phis, phiNID)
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
				if lp.contains(inp.Pred) || clonedBlks[inp.Pred] {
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
func (f *Func) unrollPredicatedBitScanLoops(groupSizes []int) bool {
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
			switch nd.Op {
			case OpStore, OpCall, OpCallIndirect, OpMemGrow, OpMemCopy, OpMemFill, OpUnreachable, OpSpillGap, OpReloadGap, OpParam, OpPhi, OpGlobalSet, OpGCV6StructAlloc, OpGCV6ArrayAlloc, OpGCV6BoundsCheck:
				okBody = false
			case OpLoad:
				loadCount++
				ldNID = nid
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
		for v, ublks := range directUseBlks {
			if lp.e0ID != NoBlock && len(f.Blocks[lp.e0ID].Preds) == 1 && len(ublks) == 1 && ublks[lp.e0ID] {
				newExitPhis = append(newExitPhis, loopExitPhiPlan{
					origVal: v, exitBlk: lp.e0ID, origPred: hdrID,
					inputs: []PhiInput{{Pred: hdrID, Val: v}},
				})
			} else if len(f.Blocks[lp.e1ID].Preds) == 1 && len(ublks) == 1 && ublks[lp.e1ID] {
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
			f.Nodes = append(f.Nodes, Node{
				Op: op, Typ: typ, Imm64: val, Block: hdrID,
				PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
			})
			f.Blocks[hdrID].Nodes = append(f.Blocks[hdrID].Nodes, cid)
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
		clonedBlks := make(map[uint16]bool, totalBits+groups)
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
				f.Blocks = append(f.Blocks, Block{
					ID: hbID, LoopDepth: f.Blocks[hdrID].LoopDepth,
					LoopEndBlk: NoBlock, Succ0: NoBlock, Succ1: NoBlock,
					TermCond: NoVal, Preds: []uint16{prevBlk},
				})
				clonedBlks[hbID] = true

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
					f.Nodes = append(f.Nodes, c)
					f.Blocks[hbID].Nodes = append(f.Blocks[hbID].Nodes, newID)
					cloneMap[nid] = newID

					if predicated && nid == ctzNID {
						andID := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
							Op: OpI32And, Typ: MtI32, Arg0: newID, Arg1: cClamp, Block: hbID,
							PhysReg: RegNone, HomeSlot: NoSlot,
						})
						f.Blocks[hbID].Nodes = append(f.Blocks[hbID].Nodes, andID)
						idxMasked = andID
					}
					if predicated && nid == ldNID {
						nzID := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
							Op: maskNeOp, Typ: MtI32, Arg0: curMask, Arg1: c0Mask, Block: hbID,
							PhysReg: RegNone, HomeSlot: NoSlot,
						})
						selID := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
							Op: OpSelect, Typ: ldTyp, Arg0: newID, Arg1: c0Ld, Arg2: nzID, Block: hbID,
							PhysReg: RegNone, HomeSlot: NoSlot,
						})
						f.Blocks[hbID].Nodes = append(f.Blocks[hbID].Nodes, nzID, selID)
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
					f.Blocks[lp.e0ID].Preds = append(f.Blocks[lp.e0ID].Preds, hbID)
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
			f.Blocks = append(f.Blocks, Block{
				ID: lgID, LoopDepth: f.Blocks[hdrID].LoopDepth,
				LoopEndBlk: NoBlock, Succ0: hdrID, Succ1: lp.e1ID,
				Term: TermBranch, TermCond: NoVal, Preds: []uint16{prevBlk},
			})
			clonedBlks[lgID] = true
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
			f.Nodes = append(f.Nodes, Node{
				Op: maskNeOp, Typ: MtI32, Arg0: curOf(maskNextID), Arg1: c0Mask, Block: lgID,
				PhysReg: RegNone, HomeSlot: NoSlot,
			})
			f.Blocks[lgID].Nodes = append(f.Blocks[lgID].Nodes, neID)
			f.Blocks[lgID].TermCond = neID
			f.Blocks[lp.e1ID].Preds = append(f.Blocks[lp.e1ID].Preds, lgID)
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
func (f *Func) unrollSmallInnerLoops(factor int) bool {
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
	var clonedDomProxy map[uint16]uint16
	lazyBuilt := false
	origNBlocks := len(f.Blocks)
	var useBlkEpoch []uint32
	var curUseEp uint32
	candBlks := SlabCap[uint16](f.TmpSlab, 16)
	unrolledAny := false

	for _, hdrID := range rpoSnap {
		if !f.Blocks[hdrID].IsLoopHdr {
			continue
		}
		lp, ok := f.matchSmallInnerLoop(hdrID, 6, rpoIdx)
		if !ok {
			continue
		}
		hdr := &f.Blocks[hdrID]
		loopBlks := make([]uint16, 0, 2)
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
				case OpCall, OpCallIndirect, OpMemGrow, OpMemCopy, OpMemFill, OpUnreachable, OpSpillGap, OpReloadGap, OpParam, OpPhi, OpGCV6StructAlloc, OpGCV6ArrayAlloc, OpGCV6BoundsCheck:
					okBody = false
				case OpLoad, OpStore:
					hasMemOp = true
				}
				if !okBody {
					break
				}
				if !nd.Op.IsConst() {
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

		domByExit := func(exitBlk uint16, useBlks map[uint16]bool) bool {
			if len(f.Blocks[exitBlk].Preds) != 1 {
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
			vMark := f.TmpSlab.Mark()
			vis := SlabMake[bool](f.TmpSlab, len(f.Blocks))
			q := SlabCap[uint16](f.TmpSlab, len(f.Blocks))
			defer f.TmpSlab.Rewind(vMark)
			q = append(q, 0)
			vis[0] = true
			for len(q) > 0 {
				cur := q[0]
				q = q[1:]
				if useBlks[cur] {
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
		okEscape := true
		for v, ublks := range directUseBlks {
			var chosenExit, chosenPred uint16 = NoBlock, NoBlock
			if lp.e0ID != NoBlock && domByExit(lp.e0ID, ublks) {
				chosenExit, chosenPred = lp.e0ID, hdrID
			} else if domByExit(lp.e1ID, ublks) {
				chosenExit, chosenPred = lp.e1ID, lp.latchID
			} else {
				okEscape = false
				break
			}
			newExitPhis = append(newExitPhis, loopExitPhiPlan{
				origVal: v, exitBlk: chosenExit, origPred: chosenPred,
				inputs: []PhiInput{{Pred: chosenPred, Val: v}},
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
		splitByPhi := make(map[uint16]int)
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
			// Count in-loop uses of each node in hdrID.
			useCnt := make(map[uint16]int, len(origHNodes)+len(phis))
			bumpUse := func(v uint16) {
				if v != NoVal {
					useCnt[v]++
				}
			}
			if f.Blocks[hdrID].TermCond != NoVal {
				bumpUse(f.Blocks[hdrID].TermCond)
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
				f.Nodes = append(f.Nodes, Node{
					Op: idOp, Typ: bn.Typ, Imm64: idVal,
					Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
					Block: preHdrID, PhysReg: RegNone, HomeSlot: NoSlot,
				})
				f.Blocks[preHdrID].Nodes = append(f.Blocks[preHdrID].Nodes, idNID)

				phiBIdx := uint16(len(f.Phis))
				phiBNID := uint16(len(f.Nodes))
				inStart := uint32(len(f.PhiInputs))
				f.PhiInputs = append(f.PhiInputs,
					PhiInput{Pred: preHdrID, Val: idNID},
					PhiInput{Pred: lp.latchID, Val: phiBNID},
				)
				f.Phis = append(f.Phis, PhiDesc{
					ValID: phiBNID, Block: hdrID, InStart: inStart, InCount: 2,
				})
				f.Nodes = append(f.Nodes, Node{
					Op: OpPhi, Typ: bn.Typ, Arg0: phiBIdx, Arg1: NoVal, Arg2: NoVal,
					Block: hdrID, PhysReg: RegNone, HomeSlot: NoSlot,
				})
				f.Blocks[hdrID].Phis = append(f.Blocks[hdrID].Phis, phiBNID)

				saIdx := len(splitAccs)
				splitByPhi[up.phiID] = saIdx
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
					exitInputsA: []PhiInput{{Pred: hdrID, Val: up.backVal}},
					exitInputsB: []PhiInput{{Pred: hdrID, Val: phiBNID}},
				})
			}
		}

		origN := len(f.Nodes)
		uMapMark := f.TmpSlab.Mark()
		curValArr := SlabMakeNoZero[uint16](f.TmpSlab, origN)
		curValEpoch := SlabMake[uint32](f.TmpSlab, origN)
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
		cloneValArr := SlabMakeNoZero[uint16](f.TmpSlab, origN)
		cloneEpoch := SlabMake[uint32](f.TmpSlab, origN)
		var curCloneEp uint32
		prevLatch := lp.latchID
		clonedBlks := make(map[uint16]bool, (effFactor-1)*len(loopBlks))

		for k := 1; k < effFactor; k++ {
			hkID := uint16(len(f.Blocks))
			hkPreds := SlabCap[uint16](f.Slab, 2)
			hkPreds = append(hkPreds, prevLatch)
			hkNodes := SlabCap[uint16](f.Slab, max(8, len(origHNodes)))
			f.Blocks = append(f.Blocks, Block{
				ID: hkID, LoopDepth: f.Blocks[hdrID].LoopDepth,
				LoopEndBlk: NoBlock, Succ0: NoBlock, Succ1: NoBlock,
				TermCond: NoVal, Preds: hkPreds, Nodes: hkNodes,
			})
			clonedBlks[hkID] = true

			b1kID := NoBlock
			if lp.b1ID != NoBlock {
				b1kID = uint16(len(f.Blocks))
				b1Preds := SlabCap[uint16](f.Slab, 2)
				b1Preds = append(b1Preds, hkID)
				b1Nodes := SlabCap[uint16](f.Slab, max(8, len(origB1Nodes)))
				f.Blocks = append(f.Blocks, Block{
					ID: b1kID, LoopDepth: f.Blocks[hdrID].LoopDepth,
					LoopEndBlk: NoBlock, Succ0: NoBlock, Succ1: NoBlock,
					TermCond: NoVal, Preds: b1Preds, Nodes: b1Nodes,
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
					f.Nodes = append(f.Nodes, c)
					f.RemapNodeArgs(&f.Nodes[newID], mapV)
					f.Blocks[dstBlk].Nodes = append(f.Blocks[dstBlk].Nodes, newID)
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
				f.Blocks[lp.e1ID].Preds = append(f.Blocks[lp.e1ID].Preds, hkID)
			} else {
				latchK = b1kID
				if lp.hSuccIsB1 {
					hk.Succ0, hk.Succ1 = b1kID, lp.e0ID
				} else {
					hk.Succ0, hk.Succ1 = lp.e0ID, b1kID
				}
				f.Blocks[lp.e0ID].Preds = append(f.Blocks[lp.e0ID].Preds, hkID)

				cloneNodesInto(origB1Nodes, b1kID, true)
				b1k := &f.Blocks[b1kID]
				b1k.Term, b1k.TermCond = TermBranch, mapV(f.Blocks[lp.b1ID].TermCond)
				if lp.latchSucc0Back {
					b1k.Succ0, b1k.Succ1 = hdrID, lp.e1ID
				} else {
					b1k.Succ0, b1k.Succ1 = lp.e1ID, hdrID
				}
				f.Blocks[lp.e1ID].Preds = append(f.Blocks[lp.e1ID].Preds, b1kID)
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
					newEPreds := SlabCap[uint16](f.Slab, len(eb.Preds))
					for _, p := range eb.Preds {
						if p == hdrID || clonedBlks[p] {
							continue
						}
						newEPreds = append(newEPreds, p)
					}
					newEPreds = append(newEPreds, mergeBlkID)
					eb.Preds = newEPreds

					f.Blocks = append(f.Blocks, Block{
						ID: mergeBlkID, LoopDepth: f.Blocks[lp.e1ID].LoopDepth,
						LoopEndBlk: NoBlock, Term: TermJump,
						Succ0: lp.e1ID, Succ1: NoBlock, TermCond: NoVal,
						Preds: mPreds,
					})
					// Emit exitPhiA, exitPhiB, and mergeID = op(exitPhiA, exitPhiB) in mergeBlk.
					inStartA := uint32(len(f.PhiInputs))
					f.PhiInputs = append(f.PhiInputs, sa.exitInputsA...)
					paIdx := uint16(len(f.Phis))
					exitPhiA := uint16(len(f.Nodes))
					f.Phis = append(f.Phis, PhiDesc{
						ValID: exitPhiA, Block: mergeBlkID, InStart: inStartA, InCount: uint16(len(sa.exitInputsA)),
					})
					f.Nodes = append(f.Nodes, Node{
						Op: OpPhi, Typ: sa.typ, Arg0: paIdx, Arg1: NoVal, Arg2: NoVal,
						Block: mergeBlkID, PhysReg: RegNone, HomeSlot: NoSlot,
					})
					inStartB := uint32(len(f.PhiInputs))
					f.PhiInputs = append(f.PhiInputs, sa.exitInputsB...)
					pbIdx := uint16(len(f.Phis))
					exitPhiB := uint16(len(f.Nodes))
					f.Phis = append(f.Phis, PhiDesc{
						ValID: exitPhiB, Block: mergeBlkID, InStart: inStartB, InCount: uint16(len(sa.exitInputsB)),
					})
					f.Nodes = append(f.Nodes, Node{
						Op: OpPhi, Typ: sa.typ, Arg0: pbIdx, Arg1: NoVal, Arg2: NoVal,
						Block: mergeBlkID, PhysReg: RegNone, HomeSlot: NoSlot,
					})
					f.Blocks[mergeBlkID].Phis = append(f.Blocks[mergeBlkID].Phis, exitPhiA, exitPhiB)

					mergeID := uint16(len(f.Nodes))
					f.Nodes = append(f.Nodes, Node{
						Op: sa.op, Typ: sa.typ, Arg0: exitPhiA, Arg1: exitPhiB, Arg2: NoVal,
						Block: mergeBlkID, PhysReg: RegNone, HomeSlot: NoSlot,
					})
					f.Blocks[mergeBlkID].Nodes = append(f.Blocks[mergeBlkID].Nodes, mergeID)

					// Patch existPhiNID in lp.e1ID: replace (pred: hdrID, val: up.backVal) with (pred: mergeBlkID, val: mergeID).
					ep := &f.Phis[f.Nodes[sa.existPhiNID].Arg0]
					for k := uint16(0); k < ep.InCount; k++ {
						if f.PhiInputs[ep.InStart+uint32(k)].Pred == hdrID {
							f.PhiInputs[ep.InStart+uint32(k)].Pred = mergeBlkID
							f.PhiInputs[ep.InStart+uint32(k)].Val = mergeID
						}
					}
					clonedDomProxy[mergeBlkID] = hdrID
					outUses.recordBlockUses(f, mergeBlkID)
					outUses.addExtra(mergeID, lp.e1ID)
					continue
				}
				if sa.exitPhiIdx >= 0 {
					// Find exitPhiA created by finalizeUnrolledLoop in lp.e1ID.
					exitPhiA := f.Blocks[lp.e1ID].Phis[prevExitPhiCount+sa.exitPhiIdx]
					inStart := uint32(len(f.PhiInputs))
					f.PhiInputs = append(f.PhiInputs, sa.exitInputsB...)
					pbIdx := uint16(len(f.Phis))
					exitPhiB := uint16(len(f.Nodes))
					f.Phis = append(f.Phis, PhiDesc{
						ValID: exitPhiB, Block: lp.e1ID, InStart: inStart, InCount: uint16(len(sa.exitInputsB)),
					})
					f.Nodes = append(f.Nodes, Node{
						Op: OpPhi, Typ: sa.typ, Arg0: pbIdx, Arg1: NoVal, Arg2: NoVal,
						Block: lp.e1ID, PhysReg: RegNone, HomeSlot: NoSlot,
					})
					f.Blocks[lp.e1ID].Phis = append(f.Blocks[lp.e1ID].Phis, exitPhiB)

					mergeID := uint16(len(f.Nodes))
					f.Nodes = append(f.Nodes, Node{
						Op: sa.op, Typ: sa.typ, Arg0: exitPhiA, Arg1: exitPhiB, Arg2: NoVal,
						Block: lp.e1ID, PhysReg: RegNone, HomeSlot: NoSlot,
					})
					eb := &f.Blocks[lp.e1ID]
					eb.Nodes = append(eb.Nodes, 0)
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
		f.TmpSlab.Rewind(uMapMark)
		for len(rpoIdx) < len(f.Blocks) {
			rpoIdx = append(rpoIdx, rpoIdx[hdrID])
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

func (f *Func) unrollCountedLoops() bool {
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
	candBlks := make([]uint16, 0, 16)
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
		phis := make([]uPhi, 0, len(hdr.Phis))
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

		origNodes := make([]uint16, len(hdr.Nodes))
		copy(origNodes, hdr.Nodes)
		var cloneMap map[uint16]uint16
		if fullUnroll {
			origSnap := make([]Node, len(origNodes))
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
					f.Nodes = append(f.Nodes, c)
					hdr.Nodes = append(hdr.Nodes, newID)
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
						f.Nodes = append(f.Nodes, Node{
							Op: OpConstI32, Typ: MtI32, Imm64: uint64(sum), Block: hdrID,
							PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
						hdr.Nodes = append(hdr.Nodes, cNew)
						c.Arg0 = f.Nodes[c.Arg0].Arg0
						c.Arg1 = cNew
					} else if c.Op == OpI64Add && f.Nodes[c.Arg1].Op == OpConstI64 && f.Nodes[c.Arg0].Op == OpI64Add && f.Nodes[f.Nodes[c.Arg0].Arg1].Op == OpConstI64 {
						sum := f.Nodes[f.Nodes[c.Arg0].Arg1].Imm64 + f.Nodes[c.Arg1].Imm64
						cNew := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
							Op: OpConstI64, Typ: MtI64, Imm64: sum, Block: hdrID,
							PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
						hdr.Nodes = append(hdr.Nodes, cNew)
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
				f.Nodes = append(f.Nodes, c)
				hdr.Nodes = append(hdr.Nodes, newID)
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
				switch nd.Op {
				case OpCall, OpCallIndirect:
					for k := uint16(0); k < nd.Arg1; k++ {
						f.ExtraArgs[nd.Arg0+k] = subAndTrack(f.ExtraArgs[nd.Arg0+k])
					}
					if nd.Op == OpCallIndirect {
						nd.Arg2 = subAndTrack(nd.Arg2)
					}
				case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
					nd.Arg0 = subAndTrack(nd.Arg0)
					nd.Arg1 = subAndTrack(nd.Arg1)
					nd.Arg2 = subAndTrack(nd.Arg2)
				case OpParam, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop, OpPhi:
				case OpLoad:
					nd.Arg0 = subAndTrack(nd.Arg0)
					if nd.Sub&MemConstBaseFlag != 0 {
						nd.Arg2 = subAndTrack(nd.Arg2)
					}
				case OpStore:
					nd.Arg0 = subAndTrack(nd.Arg0)
					nd.Arg1 = subAndTrack(nd.Arg1)
					if nd.Sub&MemConstBaseFlag != 0 {
						nd.Arg2 = subAndTrack(nd.Arg2)
					}
				default:
					nd.Arg0 = subAndTrack(nd.Arg0)
					if nd.Arg1 != NoVal && nd.Op != OpCopy && nd.Op != OpHostBase && nd.Op != OpGlobalSet && nd.Op != OpSpillGap && nd.Op != OpI32Eqz && nd.Op != OpI64Eqz {
						nd.Arg1 = subAndTrack(nd.Arg1)
					}
				}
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
func (f *Func) foldUnrolledConstants() bool {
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
								f.Nodes = append(f.Nodes, Node{
									Op: OpConstI32, Typ: MtI32, Imm64: uint64(sum),
									Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
									Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
								})
								b.Nodes = append(b.Nodes, 0)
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
						f.Nodes = append(f.Nodes, Node{
							Op: OpConstI32, Typ: MtI32, Imm64: uint64(bits.TrailingZeros32(k2)),
							Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
							Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
						})
						b.Nodes = append(b.Nodes, 0)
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
								f.Nodes = append(f.Nodes, Node{
									Op: OpI32Mul, Typ: MtI32,
									Arg0: base, Arg1: k2ID, Arg2: NoVal,
									Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
								})
								b.Nodes = append(b.Nodes, 0)
								copy(b.Nodes[ni+1:], b.Nodes[ni:])
								b.Nodes[ni] = mulID
								ni++
								cID := uint16(len(f.Nodes))
								f.Nodes = append(f.Nodes, Node{
									Op: OpConstI32, Typ: MtI32, Imm64: uint64(k1 * k2),
									Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
									Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
								})
								b.Nodes = append(b.Nodes, 0)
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
							f.Nodes = append(f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: uint64(sh1 + sh),
								Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
								Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
							})
							b.Nodes = append(b.Nodes, 0)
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
							f.Nodes = append(f.Nodes, Node{
								Op: OpI32Shl, Typ: MtI32,
								Arg0: base, Arg1: a1, Arg2: NoVal,
								Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
							})
							b.Nodes = append(b.Nodes, 0)
							copy(b.Nodes[ni+1:], b.Nodes[ni:])
							b.Nodes[ni] = shlID
							ni++
							cID := uint16(len(f.Nodes))
							f.Nodes = append(f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: uint64(k1 << sh),
								Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
								Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
							})
							b.Nodes = append(b.Nodes, 0)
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
						if nd.Sub&MemScaledIdxFlag != 0 {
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
						f.Nodes = append(f.Nodes, Node{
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
						if nd.Sub&MemScaledIdxFlag != 0 {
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
						f.Nodes = append(f.Nodes, Node{
							Op: OpConstI32, Typ: MtI32, Imm64: uint64(scaled),
							Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
							Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
						})
						nd = &f.Nodes[nid]
						nd.Arg0 = cID
						nd.Sub &^= MemScaledIdxFlag
						nd.SetMemScale(0)
					}
				case OpCall, OpCallIndirect:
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

func (f *Func) dupTinyLoopLatches() {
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
			f.Nodes = append(f.Nodes, nd)
			pj.Nodes = append(pj.Nodes, cloneID)
			addClone(nid, cloneID)
		}
		pj.Term = TermBranch
		pj.TermCond = resolve(latch.TermCond)
		pj.Succ0 = latch.Succ0
		pj.Succ1 = latch.Succ1
		outUses.recordBlockUses(f, predJ)

		// 2. Update CFG predecessors.
		latch.Preds = latch.Preds[:1]
		latch.Preds[0] = predF
		f.Blocks[hdrID].Preds = append(f.Blocks[hdrID].Preds, predJ)
		f.Blocks[exitID].Preds = append(f.Blocks[exitID].Preds, predJ)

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
				slices.Sort(candBlks)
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
				f.PhiInputs = append(f.PhiInputs,
					PhiInput{Pred: latchID, Val: v},
					PhiInput{Pred: predJ, Val: rv},
				)
				epVal := uint16(len(f.Nodes))
				f.Nodes = append(f.Nodes, Node{
					Op:      OpPhi,
					Typ:     f.Nodes[v].Typ,
					Arg0:    phiIdx,
					Arg1:    NoVal,
					Arg2:    NoVal,
					Block:   exitID,
					IsGCRef: f.Nodes[v].IsGCRef,
					RefKind: f.Nodes[v].RefKind,
				})
				f.Phis = append(f.Phis, PhiDesc{
					ValID:   epVal,
					Local:   0xFFFF,
					Typ:     f.Nodes[v].Typ,
					Block:   exitID,
					InStart: inStart,
					InCount: 2,
					InCap:   2,
				})
				f.Blocks[exitID].Phis = append(f.Blocks[exitID].Phis, epVal)
				exitPhiFor[v] = epVal
				outUses.addExtra(epVal, curBid)
				return epVal
			}
			for _, bid := range candBlks {
				curBid = bid
				b := &f.Blocks[bid]
				if b.TermCond != NoVal {
					b.TermCond = getExitPhi(b.TermCond)
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if !nd.Dead && nd.Op != OpPhi {
						f.RemapNodeArgs(nd, getExitPhi)
					}
				}
				if bid != hdrID && bid != exitID {
					for _, pVal := range b.Phis {
						pNd := &f.Nodes[pVal]
						if pNd.Dead || pNd.Op != OpPhi {
							continue
						}
						pd := &f.Phis[pNd.Arg0]
						for k := uint16(0); k < pd.InCount; k++ {
							inp := &f.PhiInputs[pd.InStart+uint32(k)]
							if inp.Val != NoVal {
								inp.Val = getExitPhi(inp.Val)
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
