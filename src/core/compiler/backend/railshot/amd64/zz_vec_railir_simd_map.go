// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"math/bits"

	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

type mapOpKind uint8

const (
	mapConst mapOpKind = iota
	mapInv
	mapIdx
	mapLoad
	mapLoadMasked
	mapAdd
	mapSub
	mapMul
	mapDiv
	mapNeg
	mapAbs
	mapSqrt
	mapRound
	mapFCmp
	mapAnd
	mapAndNot
	mapOr
	mapXor
	mapShlImm
	mapShrUImm
	mapShrSImm
	mapUmulh
	mapSmulh
	mapDivSPow2
	mapRemSPow2
	mapDivSConst
	mapRemSConst
	mapDivUConst
	mapRemUConst
	mapEq
	mapNe
	mapLtS
	mapLeS
	mapGtS
	mapGeS
	mapLtU
	mapLeU
	mapGtU
	mapGeU
	mapEqz
	mapSelect
	mapMaskToBool
	mapBoolToMask
	mapDelayShift
)

// simdMapPlan describes a recognized 1-block bottom-tested or 2-block
// top-tested elementwise array map loop over i32x8, f32x8, or f64x4:
//
//	dst0[i] = F0(i, src0[i], src1[i], invScalars, consts)
//	(optional) dst1[i] = F1(...)
//
// eligible for a 256-bit AVX2 32B/iter pre-loop.
type simdMapIV struct {
	phiID  uint16
	nextID uint16
	step   int64 // non-zero constant step per scalar iteration
}

type simdMapTrapGuard struct {
	ivIdx     int8   // index in plan.ivs (step > 0)
	isSigned  bool   // true for <s / <=s, false for <u / <=u
	isLe      bool   // true for <= (iv <= bound), false for < (iv < bound)
	fromLoad  bool   // true if bound is loaded from loop-invariant memory (e.g. array header len)
	loadNID   uint16 // if fromLoad: irLoad node ID (excluded from bodyLoads check)
	boundNode uint16 // invariant mtI32 value (or base node if fromLoad; railIRNoVal if const addr)
	addOff    uint32 // if fromLoad: Wasm i32.add offset (mod 2^32)
	memOff    uint32 // if fromLoad: irLoad.imm32 effective offset
	shrShift  uint8  // if fromLoad: optional unsigned right shift (e.g. byteLen >> 2)
	subConst  int32  // if fromLoad: optional subtract constant (e.g. len - 1)
}

type simdMapPlan struct {
	bodyID      uint16
	condBlk     uint16 // block holding loop-exit branch (hdrID for top-tested, backPred for bottom-tested)
	nLoopBlks   int
	loopBlks    [24]uint16 // RPO-ordered blocks in loop body (loopBlks[0] == hdrID, loopBlks[nLoopBlks-1] == backPred)
	twoBlock    bool
	preIncCond  bool // single-block loop testing pre-increment Phi (i_old < lim)
	ivs         [6]simdMapIV
	nIVs        int
	condIV      int   // index in ivs tested by condBlk.termCond
	rampMask    uint8 // bitmask of ivs[k] used as mapIdx values (up to 6)
	cmpOp       irOp  // irI32LtU, irI32LtS, irI32Ne
	limNode     uint16
	elemTyp     machineType // mtI32, mtF32, mtF64
	elemSz      int64       // 4 or 8
	preUnroll   int64       // 1, 2, or 4 (when source Wasm loop was pre-unrolled)
	nStores     int
	storeIDs    [4]uint16
	storeMemSub [4]uint8
	storeElemSz [4]int64
	nTrapGuards int
	trapGuards  [4]simdMapTrapGuard
	dstIV       [4]int8
	dstBase     [4]uint16
	dstAddC     [4]uint32
	dstMemOff   [4]uint32
	nAccs       int
	accPhiIDs   [2]uint16 // optional fused mtI32 sum-reduction Phis
	accDeltaIDs [2]uint16 // delta expressions added to accPhiIDs each iteration
	nDelays     int
	delayPhiIDs [2]uint16 // optional 1-lane delay Phis: prev_next = cur
	delaySrcIDs [2]uint16 // feed-forward DAG expression producing cur
}

// matchWrap64MagicDivU matches lowerLoopConstDivRem's 64-bit magic unsigned
// division sequence: i32.wrap_i64(i64.umulh(i64.extend_i32_u(x), mag64)) == uint32(x) / d.
func (zs zColdSIMD) matchWrap64MagicDivU(f *irFunc, nd *irNode) (uint16, uint32, bool) {
	if nd.Op != irI32WrapI64 || nd.Arg0 == railIRNoVal || int(nd.Arg0) >= len(f.Nodes) {
		return railIRNoVal, 0, false
	}
	um := &f.Nodes[nd.Arg0]
	if um.Dead || um.Op != irI64Umulh || um.Sub != 0 || um.Arg0 == railIRNoVal || um.Arg1 == railIRNoVal {
		return railIRNoVal, 0, false
	}
	var extID uint16
	var mag64 uint64
	if f.Nodes[um.Arg0].Op == irI64ExtendI32U && f.Nodes[um.Arg1].Op == irConstI64 {
		extID, mag64 = um.Arg0, f.Nodes[um.Arg1].Imm64
	} else if f.Nodes[um.Arg1].Op == irI64ExtendI32U && f.Nodes[um.Arg0].Op == irConstI64 {
		extID, mag64 = um.Arg1, f.Nodes[um.Arg0].Imm64
	} else {
		return railIRNoVal, 0, false
	}
	if mag64 <= 2 {
		return railIRNoVal, 0, false
	}
	d64 := (^uint64(0)) / (mag64 - 1)
	if d64 < 2 || d64 > 0xFFFFFFFF || (^uint64(0))/d64+1 != mag64 {
		return railIRNoVal, 0, false
	}
	ext := &f.Nodes[extID]
	if ext.Dead || ext.Arg0 == railIRNoVal {
		return railIRNoVal, 0, false
	}
	return ext.Arg0, uint32(d64), true
}

// matchSIMDMapMemAddr matches an irLoad or irStore node's address against one of
// the loop's linear IVs, supporting both raw Wasm addresses (fl == 0) and
// foldScaledAddr / promoteLoopHostBases nodes (irMemConstBaseFlag + irMemScaleMask).
func (zs zColdSIMD) isSIMDLoopInv(f *irFunc, nid, hdrID, backPred uint16, inLoop func(uint16) bool) bool {
	if nid == railIRNoVal || int(nid) >= len(f.Nodes) {
		return false
	}
	nd := &f.Nodes[nid]
	if !inLoop(nd.Block) {
		return true
	}
	if nd.Op == irPhi && nd.Block == hdrID {
		pd := &f.Phis[nd.Arg0]
		for k := uint16(0); k < pd.InCount; k++ {
			inp := f.PhiInputs[pd.InStart+uint32(k)]
			if inp.Pred == backPred {
				return inp.Val == nid
			}
		}
	}
	return false
}

func (zs zColdSIMD) simdMapLoadElemSz(ldSub, wantMemSub uint8) (int64, bool) {
	if ldSub == wantMemSub {
		if wantMemSub == irMemF64 {
			return 8, true
		}
		return 4, true
	}
	if wantMemSub == irMemI32 {
		switch ldSub {
		case irMemI8U, irMemI8S:
			return 1, true
		case irMemI16U, irMemI16S:
			return 2, true
		}
	}
	return 0, false
}

func (zs zColdSIMD) matchSIMDMapMemAddr(
	f *irFunc,
	nd *irNode,
	ivs *[6]simdMapIV,
	nIVs int,
	inLoop func(uint16) bool,
	elemSz int64,
	preUnroll int64,
) (ivIdx int8, baseNode uint16, addC uint32, memOff uint32, ok bool) {
	fl := nd.Sub & irMemFlagMask
	if fl == 0 {
		for k := 0; k < nIVs; k++ {
			rawSt := ivs[k].step
			if rawSt <= 0 || rawSt%preUnroll != 0 {
				continue
			}
			st := rawSt / preUnroll
			if st != 1 && st != elemSz {
				continue
			}
			if bn, ac, okA := (zColdSIMD{}).matchSIMDConstFillAddrPred(f, nd.Arg0, ivs[k].phiID, inLoop, elemSz, st, 0); okA {
				return int8(k), bn, ac, nd.Imm32, true
			}
		}
		return -1, railIRNoVal, 0, 0, false
	}
	if fl == irMemScaledIdxFlag {
		scale := nd.MemScale()
		for k := 0; k < nIVs; k++ {
			rawSt := ivs[k].step
			if rawSt <= 0 || rawSt%preUnroll != 0 {
				continue
			}
			st := rawSt / preUnroll
			if st*(int64(1)<<scale) == elemSz && nd.Arg0 == ivs[k].phiID {
				return int8(k), railIRNoVal, 0, nd.Imm32, true
			}
		}
		return -1, railIRNoVal, 0, 0, false
	}
	if fl&^irMemScaledIdxFlag != irMemConstBaseFlag {
		return -1, railIRNoVal, 0, 0, false
	}
	if nd.Arg2 == railIRNoVal || int(nd.Arg2) >= len(f.Nodes) {
		return -1, railIRNoVal, 0, 0, false
	}
	hb := &f.Nodes[nd.Arg2]
	if hb.Dead || inLoop(hb.Block) {
		return -1, railIRNoVal, 0, 0, false
	}
	scale := nd.MemScale()
	if hb.Op == irHostBase {
		if hb.Arg0 == railIRNoVal || int(hb.Arg0) >= len(f.Nodes) {
			return -1, railIRNoVal, 0, 0, false
		}
		bn := &f.Nodes[hb.Arg0]
		if bn.Dead || inLoop(bn.Block) || bn.Typ != t2.MtI32 {
			return -1, railIRNoVal, 0, 0, false
		}
		for k := 0; k < nIVs; k++ {
			rawSt := ivs[k].step
			if rawSt <= 0 || rawSt%preUnroll != 0 {
				continue
			}
			st := rawSt / preUnroll
			if st*(int64(1)<<scale) == elemSz && nd.Arg0 == ivs[k].phiID {
				if bn.Op == irConstI32 {
					return int8(k), railIRNoVal, uint32(bn.Imm64), nd.Imm32, true
				}
				return int8(k), hb.Arg0, 0, nd.Imm32, true
			}
		}
		return -1, railIRNoVal, 0, 0, false
	}
	if hb.Op == irHostConstBase {
		totOff := uint64(hb.Imm32) + uint64(nd.Imm32)
		if totOff > 0xFFFFFFFF {
			return -1, railIRNoVal, 0, 0, false
		}
		if scale == 0 {
			for k := 0; k < nIVs; k++ {
				rawSt := ivs[k].step
				if rawSt <= 0 || rawSt%preUnroll != 0 {
					continue
				}
				st := rawSt / preUnroll
				if st != 1 && st != elemSz {
					continue
				}
				if bn, ac, okA := (zColdSIMD{}).matchSIMDConstFillAddrPred(f, nd.Arg0, ivs[k].phiID, inLoop, elemSz, st, 0); okA {
					return int8(k), bn, ac, uint32(totOff), true
				}
			}
		} else {
			for k := 0; k < nIVs; k++ {
				rawSt := ivs[k].step
				if rawSt <= 0 || rawSt%preUnroll != 0 {
					continue
				}
				st := rawSt / preUnroll
				if st*(int64(1)<<scale) == elemSz && nd.Arg0 == ivs[k].phiID {
					return int8(k), railIRNoVal, 0, uint32(totOff), true
				}
			}
		}
	}
	return -1, railIRNoVal, 0, 0, false
}

func (zs zColdSIMD) matchSIMDMapLoop(f *irFunc, hdrID uint16, plan *simdMapPlan) bool {
	hdr := &f.Blocks[hdrID]
	if !hdr.IsLoopHdr || len(hdr.Preds) != 2 {
		return false
	}

	var bodyID uint16
	var condBlk uint16
	var twoBlock bool
	var backPred uint16
	var backFalse bool
	var loopBlks [24]uint16
	nLoopBlks := 0

	if hdr.Term == irTermBranch && hdr.TermCond != railIRNoVal && (hdr.Succ0 == hdrID) != (hdr.Succ1 == hdrID) {
		bodyID = hdrID
		condBlk = hdrID
		twoBlock = false
		backPred = hdrID
		backFalse = hdr.Succ1 == hdrID
		loopBlks[0] = hdrID
		nLoopBlks = 1
	} else if hdr.Term == irTermBranch && hdr.TermCond != railIRNoVal {
		cand := railIRNoBlock
		if hdr.Succ0 != railIRNoBlock && hdr.Succ0 != hdrID {
			b0 := &f.Blocks[hdr.Succ0]
			if b0.Term == irTermJump && b0.Succ0 == hdrID && len(b0.Preds) == 1 && b0.Preds[0] == hdrID && len(b0.Phis) == 0 {
				cand = hdr.Succ0
			}
		}
		if cand == railIRNoBlock && hdr.Succ1 != railIRNoBlock && hdr.Succ1 != hdrID {
			b1 := &f.Blocks[hdr.Succ1]
			if b1.Term == irTermJump && b1.Succ0 == hdrID && len(b1.Preds) == 1 && b1.Preds[0] == hdrID && len(b1.Phis) == 0 {
				cand = hdr.Succ1
				backFalse = true
			}
		}
		if cand != railIRNoBlock {
			candHasLive := false
			for _, nid := range f.Blocks[cand].Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && !nd.Op.IsConst() && nd.Op != irNop {
					candHasLive = true
					break
				}
			}
			if !candHasLive {
				bodyID = hdrID
				condBlk = hdrID
				twoBlock = false
				backPred = cand
				loopBlks[0] = hdrID
				nLoopBlks = 1
			} else {
				hdrPure := true
				for _, nid := range hdr.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead || nd.Op.IsConst() || nd.Op == irNop {
						continue
					}
					if !nd.Op.IsPure() {
						hdrPure = false
						break
					}
				}
				if hdrPure {
					bodyID = cand
					condBlk = hdrID
					twoBlock = true
					backPred = bodyID
					loopBlks[0] = hdrID
					loopBlks[1] = bodyID
					nLoopBlks = 2
				}
			}
		}
	}

	type rawTrapGuard struct {
		condID     uint16
		safeOnTrue bool
	}
	var rawGuards [4]rawTrapGuard
	nRawGuards := 0

	// General acyclic multi-block loop discovery (2..16 blocks, single-entry, single-exit).
	if nLoopBlks == 0 {
		// O(1) RPO position lookup (reuse f.RARPOIdx if valid, else build once in tmpArena).
		var rpoIdx []int
		if len(f.RARPOIdx) == len(f.Blocks) {
			ri := f.RARPOIdx[hdrID]
			if ri >= 0 && ri < len(f.RPO) && f.RPO[ri] == hdrID {
				rpoIdx = f.RARPOIdx
			}
		}
		if rpoIdx == nil {
			tmpMark := f.TmpSlab.Mark()
			defer f.TmpSlab.Rewind(tmpMark)
			rpoIdx = irArenaMakeNoZero[int](f.TmpSlab, len(f.Blocks))
			for i := range rpoIdx {
				rpoIdx[i] = -1
			}
			for i, b := range f.RPO {
				rpoIdx[b] = i
			}
		}
		rpoOf := func(bid uint16) int {
			if int(bid) < len(rpoIdx) {
				return rpoIdx[bid]
			}
			return -1
		}
		hdrRPO := rpoOf(hdrID)
		if hdrRPO < 0 {
			return false
		}
		p0, p1 := hdr.Preds[0], hdr.Preds[1]
		r0, r1 := rpoOf(p0), rpoOf(p1)
		if r0 > hdrRPO && r1 < hdrRPO {
			backPred = p0
		} else if r1 > hdrRPO && r0 < hdrRPO {
			backPred = p1
		} else {
			return false
		}
		// Backward BFS from backPred stopping at hdrID.
		loopBlks[0] = hdrID
		nLoopBlks = 1
		addBlk := func(bid uint16) bool {
			for i := 0; i < nLoopBlks; i++ {
				if loopBlks[i] == bid {
					return true
				}
			}
			if nLoopBlks >= len(loopBlks) {
				return false
			}
			loopBlks[nLoopBlks] = bid
			nLoopBlks++
			return true
		}
		if !addBlk(backPred) {
			return false
		}
		resolvePred := func(pr uint16) uint16 {
			for hops := 0; hops < 4 && pr != hdrID && rpoOf(pr) < 0 && len(f.Blocks[pr].Preds) == 1; hops++ {
				pr = f.Blocks[pr].Preds[0]
			}
			return pr
		}
		for q := 1; q < nLoopBlks; q++ {
			cur := loopBlks[q]
			for _, pr := range f.Blocks[cur].Preds {
				pr = resolvePred(pr)
				if pr == hdrID {
					continue
				}
				if !addBlk(pr) {
					return false
				}
			}
		}
		if nLoopBlks < 2 {
			return false
		}
		// Insertion-sort loopBlks by RPO index.
		var blkRPO [24]int
		for i := 0; i < nLoopBlks; i++ {
			blkRPO[i] = rpoOf(loopBlks[i])
			if blkRPO[i] < 0 {
				return false
			}
		}
		for i := 1; i < nLoopBlks; i++ {
			kb, kr := loopBlks[i], blkRPO[i]
			j := i - 1
			for j >= 0 && blkRPO[j] > kr {
				loopBlks[j+1], blkRPO[j+1] = loopBlks[j], blkRPO[j]
				j--
			}
			loopBlks[j+1], blkRPO[j+1] = kb, kr
		}
		if loopBlks[0] != hdrID || loopBlks[nLoopBlks-1] != backPred {
			return false
		}
		blkIdxOf := func(bid uint16) int {
			for i := 0; i < nLoopBlks; i++ {
				if loopBlks[i] == bid {
					return i
				}
			}
			return -1
		}
		// Verify single-entry & acyclic (all preds of loopBlks[i>0] are in loopBlks[0..i-1]).
		for i := 1; i < nLoopBlks; i++ {
			b := &f.Blocks[loopBlks[i]]
			if len(b.Preds) == 0 {
				return false
			}
			for _, pr := range b.Preds {
				pi := blkIdxOf(resolvePred(pr))
				if pi < 0 || pi >= i {
					return false
				}
			}
		}
		isColdTrapBlk := func(bid uint16) bool {
			for hops := 0; hops < 4; hops++ {
				if bid == railIRNoBlock || blkIdxOf(bid) >= 0 {
					return false
				}
				tb := &f.Blocks[bid]
				if tb.Term == irTermTrap {
					return true
				}
				if tb.Term == irTermJump && tb.Succ0 != bid {
					bid = tb.Succ0
					continue
				}
				return false
			}
			return false
		}
		// Classify top-tested vs bottom-tested.
		// Note: if hdr's outside successor is a cold trap block (bounds check),
		// hdr is NOT a top-tested loop exit — treat it as bottom-tested.
		bp := &f.Blocks[backPred]
		if hdr.Term == irTermBranch && hdr.TermCond != railIRNoVal &&
			(blkIdxOf(hdr.Succ0) >= 0) != (blkIdxOf(hdr.Succ1) >= 0) &&
			!isColdTrapBlk(hdr.Succ0) && !isColdTrapBlk(hdr.Succ1) {
			for _, nid := range hdr.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() || nd.Op == irNop {
					continue
				}
				if !nd.Op.IsPure() {
					return false
				}
			}
			twoBlock = true
			condBlk = hdrID
			if blkIdxOf(hdr.Succ1) >= 0 {
				backFalse = true
			}
			if bp.Term != irTermJump || bp.Succ0 != hdrID {
				return false
			}
			for i := 1; i < nLoopBlks-1; i++ {
				b := &f.Blocks[loopBlks[i]]
				if b.Term == irTermJump {
					if blkIdxOf(b.Succ0) <= i {
						return false
					}
				} else if b.Term == irTermBranch && b.TermCond != railIRNoVal {
					s0i, s1i := blkIdxOf(b.Succ0), blkIdxOf(b.Succ1)
					if s0i > i && s1i > i {
						continue
					}
					if s0i > i && isColdTrapBlk(b.Succ1) && nRawGuards < len(rawGuards) {
						rawGuards[nRawGuards] = rawTrapGuard{condID: b.TermCond, safeOnTrue: true}
						nRawGuards++
						continue
					}
					if s1i > i && isColdTrapBlk(b.Succ0) && nRawGuards < len(rawGuards) {
						rawGuards[nRawGuards] = rawTrapGuard{condID: b.TermCond, safeOnTrue: false}
						nRawGuards++
						continue
					}
					return false
				} else {
					return false
				}
			}
		} else {
			twoBlock = false
			condBlk = backPred
			if bp.Term != irTermBranch || bp.TermCond == railIRNoVal || (bp.Succ0 == hdrID) == (bp.Succ1 == hdrID) {
				return false
			}
			backFalse = bp.Succ1 == hdrID
			exitSucc := bp.Succ1
			if backFalse {
				exitSucc = bp.Succ0
			}
			if blkIdxOf(exitSucc) >= 0 {
				return false
			}
			for i := 0; i < nLoopBlks-1; i++ {
				b := &f.Blocks[loopBlks[i]]
				if b.Term == irTermJump {
					if blkIdxOf(b.Succ0) <= i {
						return false
					}
				} else if b.Term == irTermBranch && b.TermCond != railIRNoVal {
					s0i, s1i := blkIdxOf(b.Succ0), blkIdxOf(b.Succ1)
					if s0i > i && s1i > i {
						continue
					}
					if s0i > i && isColdTrapBlk(b.Succ1) && nRawGuards < len(rawGuards) {
						rawGuards[nRawGuards] = rawTrapGuard{condID: b.TermCond, safeOnTrue: true}
						nRawGuards++
						continue
					}
					if s1i > i && isColdTrapBlk(b.Succ0) && nRawGuards < len(rawGuards) {
						rawGuards[nRawGuards] = rawTrapGuard{condID: b.TermCond, safeOnTrue: false}
						nRawGuards++
						continue
					}
					return false
				} else {
					return false
				}
			}
		}
		bodyID = backPred
	}

	isMultiBlock := nLoopBlks > 2 || (nLoopBlks == 2 && !twoBlock)
	inLoop := func(bid uint16) bool {
		for i := 0; i < nLoopBlks; i++ {
			if loopBlks[i] == bid {
				return true
			}
		}
		return false
	}
	blkIdxOf := func(bid uint16) int {
		for i := 0; i < nLoopBlks; i++ {
			if loopBlks[i] == bid {
				return i
			}
		}
		return -1
	}
	var uncondBlk [24]bool
	if !isMultiBlock {
		for i := 0; i < nLoopBlks; i++ {
			uncondBlk[i] = true
		}
	} else {
		// In an RPO-ordered single-entry single-exit DAG, loopBlks[bi] lies on
		// EVERY path from entry to backPred iff no internal edge (u -> v) jumps
		// over bi (u < bi < v).
		startBi := 0
		if twoBlock {
			startBi = 1
		}
		for bi := 0; bi < nLoopBlks; bi++ {
			if bi <= startBi || bi == nLoopBlks-1 {
				uncondBlk[bi] = true
				continue
			}
			jumpedOver := false
			for u := startBi; u < bi && !jumpedOver; u++ {
				ub := &f.Blocks[loopBlks[u]]
				if ub.Term == irTermJump {
					if blkIdxOf(ub.Succ0) > bi {
						jumpedOver = true
					}
				} else if ub.Term == irTermBranch && loopBlks[u] != condBlk {
					if blkIdxOf(ub.Succ0) > bi || blkIdxOf(ub.Succ1) > bi {
						jumpedOver = true
					}
				}
			}
			uncondBlk[bi] = !jumpedOver
		}
	}
	isUncondBlk := func(bid uint16) bool {
		bi := blkIdxOf(bid)
		return bi >= 0 && uncondBlk[bi]
	}

	totalLive := 0
	for i := 0; i < nLoopBlks; i++ {
		for _, nid := range f.Blocks[loopBlks[i]].Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && !nd.Op.IsConst() {
				totalLive++
			}
		}
	}
	if totalLive < 3 || totalLive > 320 {
		return false
	}

	// Collect 1..6 linear stepping mtI32 Phis (phi_next = phi + constStep, step != 0),
	// plus up to 2 optional fused mtI32 sum-reduction Phis (acc_next = acc + delta)
	// and up to 2 optional 1-lane delay Phis (prev_next = cur).
	var ivs [6]simdMapIV
	nIVs := 0
	var candPhiIDs [4]uint16
	var candBackIDs [4]uint16
	nCands := 0
	for _, pnid := range hdr.Phis {
		pnd := &f.Nodes[pnid]
		if pnd.Dead {
			continue
		}
		pd := &f.Phis[pnd.Arg0]
		if pd.InCount != 2 {
			return false
		}
		bv := uint16(railIRNoVal)
		for k := uint16(0); k < pd.InCount; k++ {
			if f.PhiInputs[pd.InStart+uint32(k)].Pred == backPred {
				bv = f.PhiInputs[pd.InStart+uint32(k)].Val
			}
		}
		if bv == pnid {
			continue
		}
		if pnd.Typ != t2.MtI32 || bv == railIRNoVal || int(bv) >= len(f.Nodes) {
			return false
		}
		nextNd := &f.Nodes[bv]
		if nextNd.Dead || !inLoop(nextNd.Block) {
			return false
		}
		step := int64(0)
		if isUncondBlk(nextNd.Block) && nextNd.Op == irI32Add {
			if nextNd.Arg0 == pnid && f.Nodes[nextNd.Arg1].Op == irConstI32 {
				step = int64(int32(f.Nodes[nextNd.Arg1].Imm64))
			} else if nextNd.Arg1 == pnid && f.Nodes[nextNd.Arg0].Op == irConstI32 {
				step = int64(int32(f.Nodes[nextNd.Arg0].Imm64))
			}
		} else if isUncondBlk(nextNd.Block) && nextNd.Op == irI32Sub && nextNd.Arg0 == pnid && f.Nodes[nextNd.Arg1].Op == irConstI32 {
			step = -int64(int32(f.Nodes[nextNd.Arg1].Imm64))
		}
		if step == 0 {
			if nCands < len(candPhiIDs) {
				candPhiIDs[nCands] = pnid
				candBackIDs[nCands] = bv
				nCands++
				continue
			}
			return false
		}
		if nIVs >= len(ivs) || step < -(1<<20) || step > (1<<20) {
			return false
		}
		ivs[nIVs] = simdMapIV{phiID: pnid, nextID: bv, step: step}
		nIVs++
	}
	if nIVs == 0 {
		return false
	}

	// Helper: walk all controlling diamond branch termConds inside loopBlks that
	// determine whether execution reaches block bid (for internal merge Phis).
	visitBlkConds := func(bid uint16, fn func(condID uint16) bool) bool {
		var vis [24]bool
		var walk func(cur uint16) bool
		walk = func(cur uint16) bool {
			ci := blkIdxOf(cur)
			if ci < 0 || vis[ci] {
				return false
			}
			vis[ci] = true
			if uncondBlk[ci] {
				return false
			}
			for u := 0; u < nLoopBlks; u++ {
				pr := loopBlks[u]
				pb := &f.Blocks[pr]
				if pb.Term == irTermJump {
					if pb.Succ0 == cur && walk(pr) {
						return true
					}
				} else if pb.Term == irTermBranch && (pb.Succ0 == cur || pb.Succ1 == cur) {
					other := pb.Succ1
					if pb.Succ0 != cur {
						other = pb.Succ0
					}
					if pb.Succ0 != pb.Succ1 && blkIdxOf(other) >= 0 && pb.TermCond != railIRNoVal {
						if fn(pb.TermCond) {
							return true
						}
					}
					if walk(pr) {
						return true
					}
				}
			}
			return false
		}
		return walk(bid)
	}
	visitPhiConds := func(phiBlk uint16, pd *irPhiDesc, fn func(condID uint16) bool) bool {
		for k := uint16(0); k < pd.InCount; k++ {
			pr := f.PhiInputs[pd.InStart+uint32(k)].Pred
			if blkIdxOf(pr) < 0 {
				continue
			}
			pb := &f.Blocks[pr]
			if pb.Term == irTermBranch && pb.Succ0 != pb.Succ1 && pb.TermCond != railIRNoVal {
				other := pb.Succ1
				if pb.Succ0 != phiBlk {
					other = pb.Succ0
				}
				if blkIdxOf(other) >= 0 && fn(pb.TermCond) {
					return true
				}
			}
			if visitBlkConds(pr, fn) {
				return true
			}
		}
		return false
	}

	// Partition non-IV header Phis into pure feed-forward 1-lane delay Phis
	// (backedge expr does not depend on any non-IV header Phi) and additive
	// sum-reduction accumulator Phis (acc_next = acc + delta).
	var accPhiIDs [2]uint16
	var accDeltaIDs [2]uint16
	nAccs := 0
	var delayPhiIDs [2]uint16
	var delaySrcIDs [2]uint16
	nDelays := 0
	if nCands > 0 {
		isCandPhi := func(nid uint16) bool {
			for ci := 0; ci < nCands; ci++ {
				if candPhiIDs[ci] == nid {
					return true
				}
			}
			return false
		}
		var reachesCandPhi func(nid uint16, depth int, seen map[uint16]bool) bool
		reachesCandPhi = func(nid uint16, depth int, seen map[uint16]bool) bool {
			if depth > 24 || nid == railIRNoVal || int(nid) >= len(f.Nodes) {
				return true
			}
			if isCandPhi(nid) {
				return true
			}
			if seen[nid] {
				return false
			}
			seen[nid] = true
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() || (zColdSIMD{}).isSIMDLoopInv(f, nid, hdrID, backPred, inLoop) {
				return false
			}
			for k := 0; k < nIVs; k++ {
				if ivs[k].phiID == nid {
					return false
				}
			}
			if nd.Op == irPhi {
				if nd.Block == hdrID {
					return true
				}
				pd := &f.Phis[nd.Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					if reachesCandPhi(f.PhiInputs[pd.InStart+uint32(k)].Val, depth+1, seen) {
						return true
					}
				}
				if visitPhiConds(nd.Block, pd, func(condID uint16) bool {
					return reachesCandPhi(condID, depth+1, seen)
				}) {
					return true
				}
				return false
			}
			args, nA, extra := f.NodeArgs(nd)
			for i := 0; i < nA; i++ {
				if reachesCandPhi(args[i], depth+1, seen) {
					return true
				}
			}
			for _, v := range extra {
				if reachesCandPhi(v, depth+1, seen) {
					return true
				}
			}
			return false
		}
		for ci := 0; ci < nCands; ci++ {
			seen := make(map[uint16]bool, 16)
			if !reachesCandPhi(candBackIDs[ci], 0, seen) {
				if nDelays >= len(delayPhiIDs) {
					return false
				}
				delayPhiIDs[nDelays] = candPhiIDs[ci]
				delaySrcIDs[nDelays] = candBackIDs[ci]
				nDelays++
			} else {
				if nAccs >= len(accPhiIDs) {
					return false
				}
				accPhiIDs[nAccs] = candPhiIDs[ci]
				accDeltaIDs[nAccs] = candBackIDs[ci]
				nAccs++
			}
		}
	}

	// Verify each accPhiID's backedge value is an exact additive recurrence
	// `acc_next = acc + f(0)` (mod 2^32) over acyclic {add, sub, select, phi}
	// and does not depend on any other accumulator Phi.
	for ai := 0; ai < nAccs; ai++ {
		accPhiID := accPhiIDs[ai]
		type linMemo struct {
			inProgress bool
			done       bool
			usesAcc    bool
			ok         bool
		}
		memo := make(map[uint16]linMemo, 16)
		var checkAccLinear func(nid uint16, depth int) (bool, bool)
		checkAccLinear = func(nid uint16, depth int) (bool, bool) {
			if depth > 24 || nid == railIRNoVal || int(nid) >= len(f.Nodes) {
				return false, false
			}
			if nid == accPhiID {
				return true, true
			}
			for aj := 0; aj < nAccs; aj++ {
				if aj != ai && nid == accPhiIDs[aj] {
					return false, false
				}
			}
			if m, hit := memo[nid]; hit {
				if m.done {
					return m.usesAcc, m.ok
				}
				if m.inProgress {
					return false, false
				}
			}
			memo[nid] = linMemo{inProgress: true}
			nd := &f.Nodes[nid]
			if nd.Dead {
				return false, false
			}
			if nd.Op.IsConst() || (zColdSIMD{}).isSIMDLoopInv(f, nid, hdrID, backPred, inLoop) {
				memo[nid] = linMemo{done: true, usesAcc: false, ok: true}
				return false, true
			}
			for k := 0; k < nIVs; k++ {
				if ivs[k].phiID == nid {
					memo[nid] = linMemo{done: true, usesAcc: false, ok: true}
					return false, true
				}
			}
			for di := 0; di < nDelays; di++ {
				if delayPhiIDs[di] == nid {
					memo[nid] = linMemo{done: true, usesAcc: false, ok: true}
					return false, true
				}
			}
			if nd.Op == irCopy && nd.Arg0 != railIRNoVal {
				u, ok := checkAccLinear(nd.Arg0, depth+1)
				memo[nid] = linMemo{done: true, usesAcc: u, ok: ok}
				return u, ok
			}
			if nd.Op == irLoad {
				memo[nid] = linMemo{done: true, usesAcc: false, ok: true}
				return false, true
			}
			var u, ok bool
			switch nd.Op {
			case irI32Add:
				u0, ok0 := checkAccLinear(nd.Arg0, depth+1)
				u1, ok1 := checkAccLinear(nd.Arg1, depth+1)
				ok = ok0 && ok1 && !(u0 && u1)
				u = u0 || u1
			case irI32Sub:
				u0, ok0 := checkAccLinear(nd.Arg0, depth+1)
				u1, ok1 := checkAccLinear(nd.Arg1, depth+1)
				ok = ok0 && ok1 && !u1
				u = u0
			case irSelect:
				u0, ok0 := checkAccLinear(nd.Arg0, depth+1)
				u1, ok1 := checkAccLinear(nd.Arg1, depth+1)
				u2, ok2 := checkAccLinear(nd.Arg2, depth+1)
				ok = ok0 && ok1 && ok2 && !u2 && u0 == u1
				u = u0
			case irPhi:
				if nd.Block == hdrID {
					ok = false
				} else {
					pd := &f.Phis[nd.Arg0]
					if pd.InCount == 0 {
						ok = false
					} else {
						u0, ok0 := checkAccLinear(f.PhiInputs[pd.InStart].Val, depth+1)
						ok = ok0
						u = u0
						for k := uint16(1); k < pd.InCount && ok; k++ {
							uk, okk := checkAccLinear(f.PhiInputs[pd.InStart+uint32(k)].Val, depth+1)
							if !okk || uk != u0 {
								ok = false
							}
						}
						if ok && visitPhiConds(nd.Block, pd, func(condID uint16) bool {
							uc, okc := checkAccLinear(condID, depth+1)
							return !okc || uc
						}) {
							ok = false
						}
					}
				}
			default:
				ok = true
				u = false
				if nd.Arg0 != railIRNoVal && nd.Op != irHostConstBase {
					u0, ok0 := checkAccLinear(nd.Arg0, depth+1)
					if !ok0 || u0 {
						ok = false
					}
				}
				if ok && nd.Arg1 != railIRNoVal && nd.Op != irI32Eqz && nd.Op != irHostBase {
					u1, ok1 := checkAccLinear(nd.Arg1, depth+1)
					if !ok1 || u1 {
						ok = false
					}
				}
			}
			memo[nid] = linMemo{done: true, usesAcc: u, ok: ok}
			return u, ok
		}
		if u, ok := checkAccLinear(accDeltaIDs[ai], 0); !ok || !u {
			return false
		}
		if an := &f.Nodes[accDeltaIDs[ai]]; an.Op == irI32Add {
			if an.Arg0 == accPhiID && an.Arg1 != railIRNoVal && an.Arg1 != accPhiID {
				if u1, ok1 := checkAccLinear(an.Arg1, 0); ok1 && !u1 {
					accDeltaIDs[ai] = an.Arg1
				}
			} else if an.Arg1 == accPhiID && an.Arg0 != railIRNoVal && an.Arg0 != accPhiID {
				if u0, ok0 := checkAccLinear(an.Arg0, 0); ok0 && !u0 {
					accDeltaIDs[ai] = an.Arg0
				}
			}
		}
	}

	// Scan all blocks in loopBlks: require 1..4 unconditional irStores of the same i32/f32/f64 type, no other side effects.
	var storeIDs [4]uint16
	nStores := 0
	nLoads := 0
	hasCondLoad := false
	for bi := 0; bi < nLoopBlks; bi++ {
		bid := loopBlks[bi]
		if bi == 0 && twoBlock {
			continue
		}
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() || nd.Op == irNop {
				continue
			}
			if nd.Op == irStore {
				if !isUncondBlk(bid) || nStores >= 4 {
					return false
				}
				storeIDs[nStores] = nid
				nStores++
				continue
			}
			if nd.Op == irLoad {
				if !isUncondBlk(bid) {
					hasCondLoad = true
				}
				nLoads++
				continue
			}
			if nd.Op == irI32DivS || nd.Op == irI32RemS {
				if nd.Arg1 == railIRNoVal || f.Nodes[nd.Arg1].Op != irConstI32 || int32(f.Nodes[nd.Arg1].Imm64) < 2 {
					return false
				}
				continue
			}
			if nd.Op == irI32DivU || nd.Op == irI32RemU {
				if nd.Arg1 == railIRNoVal || f.Nodes[nd.Arg1].Op != irConstI32 || uint32(f.Nodes[nd.Arg1].Imm64) < 2 {
					return false
				}
				continue
			}
			if !nd.Op.IsPure() {
				return false
			}
		}
	}
	if nStores == 0 && nAccs == 0 {
		return false
	}

	var elemTyp machineType
	var elemSz int64
	var wantMemSub uint8
	var storeMemSub [4]uint8
	var storeElemSz [4]int64
	if nStores == 0 {
		elemTyp, elemSz, wantMemSub = mtI32, 4, irMemI32
	}
	for si := 0; si < nStores; si++ {
		st := &f.Nodes[storeIDs[si]]
		stFlags := (st.Sub & irMemFlagMask) &^ irMemScaledIdxFlag
		stSub := st.Sub &^ irMemFlagMask
		if (stFlags != 0 && stFlags != irMemConstBaseFlag) || st.Arg1 == railIRNoVal {
			return false
		}
		var et machineType
		var es int64
		var wSub uint8
		switch stSub {
		case irMemI32:
			et, es, wSub = mtI32, 4, irMemI32
			storeMemSub[si], storeElemSz[si] = irMemI32, 4
		case irMemI8U:
			if f.Nodes[st.Arg1].Typ != t2.MtI32 {
				return false
			}
			et, es, wSub = mtI32, 4, irMemI32
			storeMemSub[si], storeElemSz[si] = irMemI8U, 1
		case irMemI16U:
			if f.Nodes[st.Arg1].Typ != t2.MtI32 {
				return false
			}
			et, es, wSub = mtI32, 4, irMemI32
			storeMemSub[si], storeElemSz[si] = irMemI16U, 2
		case irMemF32:
			et, es, wSub = mtF32, 4, irMemF32
			storeMemSub[si], storeElemSz[si] = irMemF32, 4
		case irMemF64:
			et, es, wSub = mtF64, 8, irMemF64
			storeMemSub[si], storeElemSz[si] = irMemF64, 8
		default:
			return false
		}
		if si == 0 {
			elemTyp, elemSz, wantMemSub = et, es, wSub
		} else if et != elemTyp {
			return false
		}
	}
	if hasCondLoad && elemTyp != mtI32 {
		return false
	}
	hasCondBlk := false
	for bi := 0; bi < nLoopBlks; bi++ {
		if !uncondBlk[bi] {
			hasCondBlk = true
			break
		}
	}
	if hasCondBlk && elemTyp != mtI32 {
		return false
	}
	if (nAccs > 0 || nDelays > 0) && elemTyp != mtI32 {
		return false
	}
	// Match loop continue condition against any positive-step IV (including count-to-zero `br_if ivNext`).
	condTerm := f.Blocks[condBlk].TermCond
	condNd := &f.Nodes[condTerm]
	if condNd.Dead {
		return false
	}
	condIV := -1
	var op irOp
	var limNode uint16 = railIRNoVal
	var preIncCond bool
	for k := 0; k < nIVs; k++ {
		if ivs[k].step == 0 {
			continue
		}
		isDown := ivs[k].step < 0
		tryMatchCond := func(condTestVal uint16, allowZero bool) (irOp, uint16, bool) {
			if allowZero {
				if condTerm == condTestVal && !backFalse {
					return irI32Ne, railIRNoVal, true
				}
				if condNd.Op == irI32Eqz && condNd.Arg0 == condTestVal && backFalse {
					return irI32Ne, railIRNoVal, true
				}
			}
			candOp := condNd.Op
			if backFalse {
				candOp = invertIntCmpOp(candOp)
			}
			candLim := uint16(railIRNoVal)
			if condNd.Arg0 == condTestVal {
				candLim = condNd.Arg1
			} else if condNd.Arg1 == condTestVal {
				candLim = condNd.Arg0
				candOp = swapIntCmpOp(candOp)
			} else {
				return irNop, railIRNoVal, false
			}
			if candLim == railIRNoVal || int(candLim) >= len(f.Nodes) {
				return irNop, railIRNoVal, false
			}
			ln := &f.Nodes[candLim]
			if ln.Dead || (!ln.Op.IsConst() && !(zColdSIMD{}).isSIMDLoopInv(f, candLim, hdrID, backPred, inLoop)) {
				return irNop, railIRNoVal, false
			}
			if isDown {
				if candOp == irI32GtU || candOp == irI32GtS || candOp == irI32Ne {
					return candOp, candLim, true
				}
			} else if candOp == irI32LtU || candOp == irI32LtS || candOp == irI32Ne {
				return candOp, candLim, true
			}
			return irNop, railIRNoVal, false
		}
		if twoBlock {
			if co, cl, ok := tryMatchCond(ivs[k].phiID, true); ok {
				condIV, op, limNode, preIncCond = k, co, cl, false
				break
			}
		} else {
			if co, cl, ok := tryMatchCond(ivs[k].nextID, true); ok {
				condIV, op, limNode, preIncCond = k, co, cl, false
				break
			}
			if co, cl, ok := tryMatchCond(ivs[k].phiID, false); ok {
				condIV, op, limNode, preIncCond = k, co, cl, true
				break
			}
		}
	}
	if condIV < 0 {
		return false
	}

	// Reject loops whose known constant trip count is too small for even 1 AVX2
	// vector iteration so unrollCountedLoops() can fully unroll them instead.
	if limNode != railIRNoVal && f.Nodes[limNode].Op == irConstI32 {
		cPhi := &f.Nodes[ivs[condIV].phiID]
		cPd := &f.Phis[cPhi.Arg0]
		initID := uint16(railIRNoVal)
		for k := uint16(0); k < cPd.InCount; k++ {
			inp := f.PhiInputs[cPd.InStart+uint32(k)]
			if inp.Pred != backPred {
				initID = inp.Val
				break
			}
		}
		if initID != railIRNoVal && int(initID) < len(f.Nodes) && f.Nodes[initID].Op == irConstI32 {
			initC := uint32(f.Nodes[initID].Imm64)
			limC := uint32(f.Nodes[limNode].Imm64)
			step := ivs[condIV].step
			absStep := step
			if absStep < 0 {
				absStep = -absStep
			}
			var diff int64
			minTrips := int64(32 / elemSz)
			if (nStores == 2 || nStores == 4) && (32/elemSz)%int64(nStores) == 0 && absStep >= int64(nStores) {
				minTrips /= int64(nStores)
			}
			switch op {
			case irI32LtS:
				diff = int64(int32(limC)) - int64(int32(initC))
				if !twoBlock && !preIncCond {
					minTrips++
				}
			case irI32LtU:
				if !twoBlock && !preIncCond {
					firstNext := initC + uint32(step)
					diff = int64(limC) - int64(firstNext)
				} else {
					diff = int64(limC) - int64(initC)
				}
			case irI32GtS:
				diff = int64(int32(initC)) - int64(int32(limC))
				if !twoBlock && !preIncCond {
					minTrips++
				}
			case irI32GtU:
				diff = int64(initC) - int64(limC)
				if !twoBlock && !preIncCond {
					minTrips++
				}
			case irI32Ne:
				if step > 0 {
					diff = int64(limC - initC)
				} else {
					diff = int64(initC - limC)
				}
				if !twoBlock && !preIncCond {
					minTrips++
				}
			}
			if diff <= 0 || (diff+absStep-1)/absStep < minTrips {
				return false
			}
		}
	}

	// Validate any cold trap-exit bounds checks (e.g. safe-language array bounds
	// checks `if (idx >= len) unreachable`) so they can be checked once in the
	// SIMD prologue, bailing to the exact scalar loop if out of bounds.
	var trapGuards [4]simdMapTrapGuard
	var guardLoadNIDs [4]uint16
	nTrapGuards := 0
	for gi := 0; gi < nRawGuards; gi++ {
		rg := rawGuards[gi]
		cid := rg.condID
		safeOnTrue := rg.safeOnTrue
		if cid == railIRNoVal || int(cid) >= len(f.Nodes) || f.Nodes[cid].Dead {
			return false
		}
		if f.Nodes[cid].Op == irI32Eqz && f.Nodes[cid].Arg0 != railIRNoVal && int(f.Nodes[cid].Arg0) < len(f.Nodes) {
			cid = f.Nodes[cid].Arg0
			safeOnTrue = !safeOnTrue
		}
		cn := &f.Nodes[cid]
		if cn.Dead || cn.Arg0 == railIRNoVal || cn.Arg1 == railIRNoVal {
			return false
		}
		gop := cn.Op
		if !safeOnTrue {
			gop = invertIntCmpOp(gop)
		}
		lhs, rhs := cn.Arg0, cn.Arg1
		ivIdx := int8(-1)
		var boundID uint16 = railIRNoVal
		for k := 0; k < nIVs; k++ {
			if ivs[k].step <= 0 {
				continue
			}
			if lhs == ivs[k].phiID {
				ivIdx, boundID = int8(k), rhs
				break
			}
			if rhs == ivs[k].phiID {
				ivIdx, boundID = int8(k), lhs
				switch gop {
				case irI32LtU:
					gop = irI32GtU
				case irI32LeU:
					gop = irI32GeU
				case irI32GtU:
					gop = irI32LtU
				case irI32GeU:
					gop = irI32LeU
				case irI32LtS:
					gop = irI32GtS
				case irI32LeS:
					gop = irI32GeS
				case irI32GtS:
					gop = irI32LtS
				case irI32GeS:
					gop = irI32LeS
				}
				break
			}
		}
		if ivIdx < 0 || boundID == railIRNoVal || int(boundID) >= len(f.Nodes) || f.Nodes[boundID].Dead {
			return false
		}
		var isSigned, isLe bool
		switch gop {
		case irI32LtU:
		case irI32LeU:
			isLe = true
		case irI32LtS:
			isSigned = true
		case irI32LeS:
			isSigned, isLe = true, true
		default:
			return false
		}
		tg := simdMapTrapGuard{ivIdx: ivIdx, isSigned: isSigned, isLe: isLe}
		bn := &f.Nodes[boundID]
		if bn.Op == irConstI32 || (zColdSIMD{}).isSIMDLoopInv(f, boundID, hdrID, backPred, inLoop) {
			tg.boundNode = boundID
		} else {
			// Match loop-invariant array-header length load, optionally followed
			// by unsigned right-shift (e.g. byteLen >> 2) and/or constant sub/add (e.g. len - 1).
			cur := boundID
			if f.Nodes[cur].Op == irI32Sub && f.Nodes[cur].Arg0 != railIRNoVal && f.Nodes[cur].Arg1 != railIRNoVal && f.Nodes[f.Nodes[cur].Arg1].Op == irConstI32 {
				tg.subConst = int32(uint32(f.Nodes[f.Nodes[cur].Arg1].Imm64))
				cur = f.Nodes[cur].Arg0
			} else if f.Nodes[cur].Op == irI32Add && f.Nodes[cur].Arg0 != railIRNoVal && f.Nodes[cur].Arg1 != railIRNoVal {
				if f.Nodes[f.Nodes[cur].Arg1].Op == irConstI32 {
					tg.subConst = -int32(uint32(f.Nodes[f.Nodes[cur].Arg1].Imm64))
					cur = f.Nodes[cur].Arg0
				} else if f.Nodes[f.Nodes[cur].Arg0].Op == irConstI32 {
					tg.subConst = -int32(uint32(f.Nodes[f.Nodes[cur].Arg0].Imm64))
					cur = f.Nodes[cur].Arg1
				}
			}
			if cur != railIRNoVal && int(cur) < len(f.Nodes) && f.Nodes[cur].Op == irI32ShrU &&
				f.Nodes[cur].Arg0 != railIRNoVal && f.Nodes[cur].Arg1 != railIRNoVal && f.Nodes[f.Nodes[cur].Arg1].Op == irConstI32 {
				tg.shrShift = uint8(uint32(f.Nodes[f.Nodes[cur].Arg1].Imm64) & 31)
				cur = f.Nodes[cur].Arg0
			}
			if cur == railIRNoVal || int(cur) >= len(f.Nodes) || f.Nodes[cur].Dead ||
				f.Nodes[cur].Op != irLoad || (f.Nodes[cur].Sub&irMemFlagMask) != 0 || (f.Nodes[cur].Sub&^irMemFlagMask) != irMemI32 {
				return false
			}
			ld := &f.Nodes[cur]
			if ld.Arg0 == railIRNoVal || int(ld.Arg0) >= len(f.Nodes) || f.Nodes[ld.Arg0].Dead {
				return false
			}
			tg.fromLoad = true
			tg.loadNID = cur
			guardLoadNIDs[nTrapGuards] = cur
			tg.memOff = ld.Imm32
			an := &f.Nodes[ld.Arg0]
			if an.Op == irConstI32 {
				tg.boundNode = railIRNoVal
				tg.addOff = uint32(an.Imm64)
			} else if (zColdSIMD{}).isSIMDLoopInv(f, ld.Arg0, hdrID, backPred, inLoop) {
				tg.boundNode = ld.Arg0
			} else if an.Op == irI32Add && an.Arg0 != railIRNoVal && an.Arg1 != railIRNoVal {
				if f.Nodes[an.Arg1].Op == irConstI32 && (zColdSIMD{}).isSIMDLoopInv(f, an.Arg0, hdrID, backPred, inLoop) {
					tg.boundNode = an.Arg0
					tg.addOff = uint32(f.Nodes[an.Arg1].Imm64)
				} else if f.Nodes[an.Arg0].Op == irConstI32 && (zColdSIMD{}).isSIMDLoopInv(f, an.Arg1, hdrID, backPred, inLoop) {
					tg.boundNode = an.Arg1
					tg.addOff = uint32(f.Nodes[an.Arg0].Imm64)
				} else {
					return false
				}
			} else if an.Op == irI32Sub && an.Arg0 != railIRNoVal && an.Arg1 != railIRNoVal &&
				f.Nodes[an.Arg1].Op == irConstI32 && (zColdSIMD{}).isSIMDLoopInv(f, an.Arg0, hdrID, backPred, inLoop) {
				tg.boundNode = an.Arg0
				tg.addOff = -uint32(f.Nodes[an.Arg1].Imm64)
			} else {
				return false
			}
		}
		trapGuards[nTrapGuards] = tg
		nTrapGuards++
	}

	// Match destination store addresses (split Wasm i32.add const vs irStore.imm32).
	// Also recognize 2x/4x pre-unrolled elementwise map loops (step == U*elemSz or U,
	// U consecutive stores with structurally identical lane DAGs shifted by si*elemSz).
	preUnroll := int64(1)
	var dstIV [4]int8
	var dstBase [4]uint16
	var dstAddC [4]uint32
	var dstMemOff [4]uint32
	allMatched := true
	for si := 0; si < nStores; si++ {
		st := &f.Nodes[storeIDs[si]]
		div, db, dac, dmo, okD := (zColdSIMD{}).matchSIMDMapMemAddr(f, st, &ivs, nIVs, inLoop, storeElemSz[si], 1)
		if !okD {
			allMatched = false
			break
		}
		dstIV[si] = div
		dstBase[si] = db
		dstAddC[si] = dac
		dstMemOff[si] = dmo
	}
	if !allMatched {
		if !((nStores == 2 || nStores == 4) && nAccs == 0 && nDelays == 0 && !isMultiBlock && (32/elemSz)%int64(nStores) == 0) {
			return false
		}
		for si := 1; si < nStores; si++ {
			if storeMemSub[si] != storeMemSub[0] {
				return false
			}
		}
		preUnroll = int64(nStores)
		for si := 0; si < nStores; si++ {
			st := &f.Nodes[storeIDs[si]]
			div, db, dac, dmo, okD := (zColdSIMD{}).matchSIMDMapMemAddr(f, st, &ivs, nIVs, inLoop, storeElemSz[si], preUnroll)
			if !okD {
				return false
			}
			dstIV[si] = div
			dstBase[si] = db
			dstAddC[si] = dac
			dstMemOff[si] = dmo
		}
		// Sort stores by ascending effective offset (addC + memOff).
		for i := 1; i < nStores; i++ {
			sid, iv, b, ac, mo := storeIDs[i], dstIV[i], dstBase[i], dstAddC[i], dstMemOff[i]
			offI := int64(int32(ac)) + int64(mo)
			j := i - 1
			for j >= 0 && int64(int32(dstAddC[j]))+int64(dstMemOff[j]) > offI {
				storeIDs[j+1], dstIV[j+1], dstBase[j+1], dstAddC[j+1], dstMemOff[j+1] =
					storeIDs[j], dstIV[j], dstBase[j], dstAddC[j], dstMemOff[j]
				j--
			}
			storeIDs[j+1], dstIV[j+1], dstBase[j+1], dstAddC[j+1], dstMemOff[j+1] = sid, iv, b, ac, mo
		}
		matchLinearIV := func(nid uint16) (int, int64, bool) {
			for k := 0; k < nIVs; k++ {
				if nid == ivs[k].phiID {
					return k, 0, true
				}
			}
			if nid == railIRNoVal || int(nid) >= len(f.Nodes) {
				return -1, 0, false
			}
			nd := &f.Nodes[nid]
			if nd.Dead {
				return -1, 0, false
			}
			if nd.Op == irI32Add && nd.Arg0 != railIRNoVal && nd.Arg1 != railIRNoVal {
				for k := 0; k < nIVs; k++ {
					if nd.Arg0 == ivs[k].phiID && f.Nodes[nd.Arg1].Op == irConstI32 {
						return k, int64(int32(f.Nodes[nd.Arg1].Imm64)), true
					}
					if nd.Arg1 == ivs[k].phiID && f.Nodes[nd.Arg0].Op == irConstI32 {
						return k, int64(int32(f.Nodes[nd.Arg0].Imm64)), true
					}
				}
			} else if nd.Op == irI32Sub && nd.Arg0 != railIRNoVal && nd.Arg1 != railIRNoVal && f.Nodes[nd.Arg1].Op == irConstI32 {
				for k := 0; k < nIVs; k++ {
					if nd.Arg0 == ivs[k].phiID {
						return k, -int64(int32(f.Nodes[nd.Arg1].Imm64)), true
					}
				}
			}
			return -1, 0, false
		}
		var laneDAGMatch func(aID, bID uint16, laneIdx int64, depth int) bool
		laneDAGMatch = func(aID, bID uint16, laneIdx int64, depth int) bool {
			if depth > 24 || aID == railIRNoVal || bID == railIRNoVal || int(aID) >= len(f.Nodes) || int(bID) >= len(f.Nodes) {
				return false
			}
			na, nb := &f.Nodes[aID], &f.Nodes[bID]
			if na.Dead || nb.Dead {
				return false
			}
			if na.Op == irCopy && na.Arg0 != railIRNoVal {
				return laneDAGMatch(na.Arg0, bID, laneIdx, depth+1)
			}
			if nb.Op == irCopy && nb.Arg0 != railIRNoVal {
				return laneDAGMatch(aID, nb.Arg0, laneIdx, depth+1)
			}
			if ivA, offA, okA := matchLinearIV(aID); okA {
				if ivB, offB, okB := matchLinearIV(bID); okB {
					return ivA == ivB && ivs[ivA].step%preUnroll == 0 && offB-offA == laneIdx*(ivs[ivA].step/preUnroll)
				}
				return false
			}
			if na.Op.IsConst() && nb.Op.IsConst() {
				return na.Op == nb.Op && na.Imm64 == nb.Imm64
			}
			if (zColdSIMD{}).isSIMDLoopInv(f, aID, hdrID, backPred, inLoop) {
				return aID == bID
			}
			if na.Op != nb.Op || na.Typ != nb.Typ {
				return false
			}
			if na.Op == irPhi || na.Op == irParam || na.Op == irCall || na.Op == irCallIndirect {
				return false
			}
			if na.Op == irLoad {
				ldSubA := na.Sub &^ irMemFlagMask
				ldSubB := nb.Sub &^ irMemFlagMask
				if ldSubA != ldSubB {
					return false
				}
				ldSz, okS := (zColdSIMD{}).simdMapLoadElemSz(ldSubA, wantMemSub)
				if !okS {
					return false
				}
				ivA, bnA, acA, moA, okA := (zColdSIMD{}).matchSIMDMapMemAddr(f, na, &ivs, nIVs, inLoop, ldSz, preUnroll)
				ivB, bnB, acB, moB, okB := (zColdSIMD{}).matchSIMDMapMemAddr(f, nb, &ivs, nIVs, inLoop, ldSz, preUnroll)
				if !okA || !okB || ivA != ivB || bnA != bnB {
					return false
				}
				if moA == moB {
					return int64(int32(acB-acA)) == laneIdx*ldSz
				}
				if acA == acB {
					return int64(moB)-int64(moA) == laneIdx*ldSz
				}
				return false
			}
			switch na.Op {
			case irI32Add, irI32Mul, irI32And, irI32Or, irI32Xor, irI32Eq, irI32Ne,
				irF32Add, irF32Mul, irF32Min, irF32Max, irF32Eq, irF32Ne,
				irF64Add, irF64Mul, irF64Min, irF64Max, irF64Eq, irF64Ne:
				return (laneDAGMatch(na.Arg0, nb.Arg0, laneIdx, depth+1) && laneDAGMatch(na.Arg1, nb.Arg1, laneIdx, depth+1)) ||
					(laneDAGMatch(na.Arg0, nb.Arg1, laneIdx, depth+1) && laneDAGMatch(na.Arg1, nb.Arg0, laneIdx, depth+1))
			case irSelect:
				return laneDAGMatch(na.Arg0, nb.Arg0, laneIdx, depth+1) &&
					laneDAGMatch(na.Arg1, nb.Arg1, laneIdx, depth+1) &&
					laneDAGMatch(na.Arg2, nb.Arg2, laneIdx, depth+1)
			case irI32Eqz, irF32Abs, irF32Neg, irF32Sqrt, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest,
				irF64Abs, irF64Neg, irF64Sqrt, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest,
				irI32WrapI64, irI64ExtendI32U:
				return laneDAGMatch(na.Arg0, nb.Arg0, laneIdx, depth+1)
			default:
				if na.Sub != nb.Sub || na.Imm32 != nb.Imm32 || na.Imm64 != nb.Imm64 {
					return false
				}
				if (na.Arg0 == railIRNoVal) != (nb.Arg0 == railIRNoVal) ||
					(na.Arg1 == railIRNoVal) != (nb.Arg1 == railIRNoVal) ||
					(na.Arg2 == railIRNoVal) != (nb.Arg2 == railIRNoVal) {
					return false
				}
				if na.Arg0 != railIRNoVal && !laneDAGMatch(na.Arg0, nb.Arg0, laneIdx, depth+1) {
					return false
				}
				if na.Arg1 != railIRNoVal && !laneDAGMatch(na.Arg1, nb.Arg1, laneIdx, depth+1) {
					return false
				}
				if na.Arg2 != railIRNoVal && !laneDAGMatch(na.Arg2, nb.Arg2, laneIdx, depth+1) {
					return false
				}
				return true
			}
		}
		st0Val := f.Nodes[storeIDs[0]].Arg1
		for si := 1; si < nStores; si++ {
			if dstIV[si] != dstIV[0] || dstBase[si] != dstBase[0] {
				return false
			}
			var offOK bool
			if dstMemOff[si] == dstMemOff[0] {
				offOK = int64(int32(dstAddC[si]-dstAddC[0])) == int64(si)*storeElemSz[0]
			} else if dstAddC[si] == dstAddC[0] {
				offOK = int64(dstMemOff[si])-int64(dstMemOff[0]) == int64(si)*storeElemSz[0]
			}
			if !offOK || !laneDAGMatch(st0Val, f.Nodes[storeIDs[si]].Arg1, int64(si), 0) {
				return false
			}
		}
		// Collapse to lane 0; tryEmitSIMDMapPreLoop scales trip count by preUnroll.
		nStores = 1
	}

	// Validate the entire value DAG AND dry-run YMM register count here so
	// isSIMDMapLoop NEVER blocks loop unrolling on loops that exceed YMM budget!
	hasNonTrivialVal := false
	for si := 0; si < nStores; si++ {
		valNd := &f.Nodes[f.Nodes[storeIDs[si]].Arg1]
		if valNd.Dead {
			return false
		}
		if !valNd.Op.IsConst() && valNd.Op != irLoad && inLoop(valNd.Block) {
			hasNonTrivialVal = true
		}
	}
	if !hasNonTrivialVal && nAccs == 0 {
		return false
	}

	*plan = simdMapPlan{
		bodyID:      bodyID,
		condBlk:     condBlk,
		nLoopBlks:   nLoopBlks,
		loopBlks:    loopBlks,
		twoBlock:    twoBlock,
		preIncCond:  preIncCond,
		ivs:         ivs,
		nIVs:        nIVs,
		condIV:      condIV,
		cmpOp:       op,
		limNode:     limNode,
		elemTyp:     elemTyp,
		elemSz:      elemSz,
		preUnroll:   preUnroll,
		nStores:     nStores,
		storeIDs:    storeIDs,
		storeMemSub: storeMemSub,
		storeElemSz: storeElemSz,
		nTrapGuards: nTrapGuards,
		trapGuards:  trapGuards,
		dstIV:       dstIV,
		dstBase:     dstBase,
		dstAddC:     dstAddC,
		dstMemOff:   dstMemOff,
		nAccs:       nAccs,
		accPhiIDs:   accPhiIDs,
		accDeltaIDs: accDeltaIDs,
		nDelays:     nDelays,
		delayPhiIDs: delayPhiIDs,
		delaySrcIDs: delaySrcIDs,
	}
	dagMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(dagMark)
	dag := &irArenaMake[simdMapDAG](f.TmpSlab, 1)[0]
	if !(zColdSIMD{}).buildSIMDMapDAG(f, nil, hdrID, plan, dag) {
		return false
	}
	maxYMM := 14
	if elemTyp == mtI32 {
		maxYMM = 16
	}
	spillBase := dag.baseYMMNeed
	baseYMM := dag.baseYMMNeed + dag.extraMasks
	if baseYMM+dag.nConstInv+dag.peakTemp > maxYMM && !(elemTyp == mtI32 && spillBase+5 <= maxYMM) && spillBase+2+dag.peakTemp > maxYMM {
		return false
	}
	return true
}

type simdMapSrcSpec struct {
	ivIdx     int8
	baseNode  uint16
	baseReg   Reg
	addConst  uint32
	memOff    uint32
	memSub    uint8
	elemSz    int64
	ptrReg    Reg
	relDisp   int32
	sharedIdx int8
}

type simdMapNode struct {
	kind     mapOpKind
	nid      uint16
	arg0     int8
	arg1     int8
	arg2     int8
	srcIdx   int8
	imm64    uint64
	invReg   Reg
	invOff   int32
	shiftImm byte
	isMask   bool
	uses     int16
}

type simdMapDAG struct {
	srcs           [16]simdMapSrcSpec
	nSrcs          int
	dstSrcIdx      [4]int8
	nodes          [124]simdMapNode
	nNodes         int
	rootIdx        [4]int8
	accDeltaIdx    [2]int8
	delaySrcIdx    [2]int8
	wantMemSub     uint8
	hasNarrowStore bool
	hasNeg         bool
	usesIdx        bool
	needAllOnes    bool
	needZero       bool
	needScratch    int
	peakTemp       int
	nConstInv      int
	nIdxCount      int
	baseYMMNeed    int
	extraMasks     int
	wantYMM        int
}

func (zs zColdSIMD) buildSIMDMapDAG(f *irFunc, e *irEmitter, hdrID uint16, plan *simdMapPlan, dag *simdMapDAG) bool {
	*dag = simdMapDAG{}
	isBadGP := func(r Reg) bool {
		return r == regNone || r == RAX || r == RDX || r == RSP || r == RBX
	}

	srcs := dag.srcs[:]
	nSrcs := 0
	findOrAddSrc := func(ivIdx int8, bn uint16, addC, memOff uint32, memSub uint8, srcElemSz int64) (int8, bool) {
		for i := 0; i < nSrcs; i++ {
			if srcs[i].ivIdx == ivIdx && srcs[i].baseNode == bn && srcs[i].addConst == addC && srcs[i].memOff == memOff && srcs[i].memSub == memSub && srcs[i].elemSz == srcElemSz {
				return int8(i), true
			}
		}
		if nSrcs >= len(srcs) {
			return -1, false
		}
		var br Reg = regNone
		if e != nil && bn != railIRNoVal {
			br = Reg(f.Nodes[bn].PhysReg)
			if isBadGP(br) {
				return -1, false
			}
		}
		idx := nSrcs
		srcs[idx] = simdMapSrcSpec{ivIdx: ivIdx, baseNode: bn, baseReg: br, addConst: addC, memOff: memOff, memSub: memSub, elemSz: srcElemSz, ptrReg: regNone, sharedIdx: -1}
		nSrcs++
		return int8(idx), true
	}

	wantMemSub := irMemI32
	if plan.elemTyp == mtF32 {
		wantMemSub = irMemF32
	} else if plan.elemTyp == mtF64 {
		wantMemSub = irMemF64
	}

	var dstSrcIdx [4]int8
	hasNarrowStore := false
	for si := 0; si < plan.nStores; si++ {
		stSub := plan.storeMemSub[si]
		stSz := plan.storeElemSz[si]
		if stSz == 0 {
			stSub, stSz = wantMemSub, plan.elemSz
		}
		if stSz < 4 {
			hasNarrowStore = true
		}
		di, okD := findOrAddSrc(plan.dstIV[si], plan.dstBase[si], plan.dstAddC[si], plan.dstMemOff[si], stSub, stSz)
		if !okD {
			return false
		}
		dstSrcIdx[si] = di
	}

	nodes := dag.nodes[:]
	nNodes := 0
	dagOK := true
	hasNeg := false
	usesIdx := false
	needAllOnes := false
	needZero := false
	needScratch := 0

	isMultiBlock := plan.nLoopBlks > 2 || (plan.nLoopBlks == 2 && !plan.twoBlock)
	inLoop := func(bid uint16) bool {
		for i := 0; i < plan.nLoopBlks; i++ {
			if plan.loopBlks[i] == bid {
				return true
			}
		}
		return false
	}
	blkIdxOf := func(bid uint16) int {
		for i := 0; i < plan.nLoopBlks; i++ {
			if plan.loopBlks[i] == bid {
				return i
			}
		}
		return -1
	}
	var uncondBlk [24]bool
	if !isMultiBlock {
		for i := 0; i < plan.nLoopBlks; i++ {
			uncondBlk[i] = true
		}
	} else {
		startBi := 0
		if plan.twoBlock {
			startBi = 1
		}
		for bi := 0; bi < plan.nLoopBlks; bi++ {
			if bi <= startBi || bi == plan.nLoopBlks-1 {
				uncondBlk[bi] = true
				continue
			}
			jumpedOver := false
			for u := startBi; u < bi && !jumpedOver; u++ {
				ub := &f.Blocks[plan.loopBlks[u]]
				if ub.Term == irTermJump {
					if blkIdxOf(ub.Succ0) > bi {
						jumpedOver = true
					}
				} else if ub.Term == irTermBranch && plan.loopBlks[u] != plan.condBlk {
					if blkIdxOf(ub.Succ0) > bi || blkIdxOf(ub.Succ1) > bi {
						jumpedOver = true
					}
				}
			}
			uncondBlk[bi] = !jumpedOver
		}
	}

	var blkPred [24]int8
	var edgePred [24][2]int8
	for i := range blkPred {
		blkPred[i] = -2
		edgePred[i][0] = -2
		edgePred[i][1] = -2
	}

	var buildVal func(nid uint16) int8
	var buildAsInt func(nid uint16) int8
	var buildAsMask func(nid uint16) int8
	var getBlkPred func(bi int) int8
	getEdgePred := func(predBid, dstBid uint16) int8 {
		pi := blkIdxOf(predBid)
		if pi < 0 {
			return -1
		}
		pb := &f.Blocks[predBid]
		otherSucc := pb.Succ1
		if pb.Succ0 != dstBid {
			otherSucc = pb.Succ0
		}
		if pb.Term == irTermJump || (pb.Succ0 == dstBid && pb.Succ1 == dstBid) || blkIdxOf(otherSucc) < 0 {
			return getBlkPred(pi)
		}
		which := 1
		if pb.Succ0 == dstBid {
			which = 0
		}
		if edgePred[pi][which] != -2 {
			return edgePred[pi][which]
		}
		bp := getBlkPred(pi)
		if !dagOK {
			return -2
		}
		cm := buildAsMask(pb.TermCond)
		if !dagOK {
			return -2
		}
		if bp == -1 {
			if which == 0 {
				edgePred[pi][0] = cm
			} else {
				// Avoid double-negation when cm is already a negated mask or compare!
				if nodes[cm].kind == mapEqz && nodes[cm].arg0 >= 0 && nodes[nodes[cm].arg0].isMask {
					edgePred[pi][1] = nodes[cm].arg0
				} else {
					var posKind mapOpKind
					switch nodes[cm].kind {
					case mapLeS:
						posKind = mapGtS
					case mapGeS:
						posKind = mapLtS
					case mapLtU:
						posKind = mapGeU
					case mapGtU:
						posKind = mapLeU
					case mapNe:
						posKind = mapEq
					}
					if nNodes >= len(nodes) {
						dagOK = false
						return -2
					}
					idx := nNodes
					if posKind != 0 {
						nodes[idx] = simdMapNode{kind: posKind, nid: railIRNoVal, arg0: nodes[cm].arg0, arg1: nodes[cm].arg1, arg2: -1, isMask: true}
					} else {
						needAllOnes = true
						nodes[idx] = simdMapNode{kind: mapEqz, nid: railIRNoVal, arg0: cm, arg1: -1, arg2: -1, isMask: true}
					}
					nNodes++
					edgePred[pi][1] = int8(idx)
				}
			}
		} else {
			if nNodes >= len(nodes) {
				dagOK = false
				return -2
			}
			kind := mapAnd
			if which == 1 {
				kind = mapAndNot
			}
			idx := nNodes
			nodes[idx] = simdMapNode{kind: kind, nid: railIRNoVal, arg0: bp, arg1: cm, arg2: -1, isMask: true}
			nNodes++
			edgePred[pi][which] = int8(idx)
		}
		return edgePred[pi][which]
	}
	getBlkPred = func(bi int) int8 {
		if blkPred[bi] != -2 {
			return blkPred[bi]
		}
		if uncondBlk[bi] {
			blkPred[bi] = -1
			return -1
		}
		bid := plan.loopBlks[bi]
		acc := int8(-2)
		for u := 0; u < plan.nLoopBlks; u++ {
			pr := plan.loopBlks[u]
			pb := &f.Blocks[pr]
			if !((pb.Term == irTermJump && pb.Succ0 == bid) || (pb.Term == irTermBranch && (pb.Succ0 == bid || pb.Succ1 == bid))) {
				continue
			}
			ep := getEdgePred(pr, bid)
			if !dagOK || ep == -2 {
				dagOK = false
				return -2
			}
			if ep == -1 {
				acc = -1
				break
			}
			if acc == -2 {
				acc = ep
			} else {
				if nNodes >= len(nodes) {
					dagOK = false
					return -2
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: mapOr, nid: railIRNoVal, arg0: acc, arg1: ep, arg2: -1, isMask: true}
				nNodes++
				acc = int8(idx)
			}
		}
		blkPred[bi] = acc
		return acc
	}

	activeAccZero := uint16(railIRNoVal)
	buildVal = func(nid uint16) int8 {
		if !dagOK || nid == railIRNoVal || int(nid) >= len(f.Nodes) {
			dagOK = false
			return -1
		}
		for i := 0; i < nNodes; i++ {
			if nodes[i].nid == nid {
				return int8(i)
			}
		}
		if activeAccZero != railIRNoVal && nid == activeAccZero {
			if nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			idx := nNodes
			nodes[idx] = simdMapNode{kind: mapConst, nid: nid, arg0: -1, arg1: -1, arg2: -1, imm64: 0}
			nNodes++
			return int8(idx)
		}
		for di := 0; di < plan.nDelays; di++ {
			if nid == plan.delayPhiIDs[di] {
				sr := buildAsInt(plan.delaySrcIDs[di])
				if !dagOK || sr < 0 || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				if needScratch < 1 {
					needScratch = 1
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: mapDelayShift, nid: nid, arg0: sr, arg1: -1, arg2: -1, shiftImm: uint8(di)}
				nNodes++
				return int8(idx)
			}
		}
		nd := &f.Nodes[nid]
		if nd.Dead || machineType(nd.Typ) != plan.elemTyp {
			dagOK = false
			return -1
		}
		if nd.Op == irCopy && nd.Arg0 != railIRNoVal {
			if inLoop(nd.Block) || f.Nodes[nd.Arg0].Op.IsConst() {
				return buildVal(nd.Arg0)
			}
		}
		for ivk := 0; ivk < plan.nIVs; ivk++ {
			if nid == plan.ivs[ivk].phiID {
				if plan.elemTyp != mtI32 || nNodes >= len(nodes) || (plan.preUnroll > 1 && plan.ivs[ivk].step%plan.preUnroll != 0) {
					dagOK = false
					return -1
				}
				plan.rampMask |= 1 << uint(ivk)
				usesIdx = true
				idx := nNodes
				nodes[idx] = simdMapNode{kind: mapIdx, nid: nid, arg0: -1, arg1: -1, arg2: -1, srcIdx: int8(ivk)}
				nNodes++
				return int8(idx)
			}
		}
		if nd.Op.IsConst() {
			if nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			idx := nNodes
			nodes[idx] = simdMapNode{kind: mapConst, nid: nid, arg0: -1, arg1: -1, arg2: -1, imm64: nd.Imm64}
			nNodes++
			return int8(idx)
		}
		if (zColdSIMD{}).isSIMDLoopInv(f, nid, hdrID, plan.loopBlks[plan.nLoopBlks-1], inLoop) {
			if nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			if e == nil {
				idx := nNodes
				nodes[idx] = simdMapNode{kind: mapInv, nid: nid, arg0: -1, arg1: -1, arg2: -1, invReg: regNone}
				nNodes++
				return int8(idx)
			}
			if nd.PhysReg != t2.RegNone {
				if !plan.elemTyp.isFloat() && isBadGP(Reg(nd.PhysReg)) {
					dagOK = false
					return -1
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: mapInv, nid: nid, arg0: -1, arg1: -1, arg2: -1, invReg: Reg(nd.PhysReg)}
				nNodes++
				return int8(idx)
			}
			if nd.HomeSlot != railIRNoSlot {
				idx := nNodes
				nodes[idx] = simdMapNode{kind: mapInv, nid: nid, arg0: -1, arg1: -1, arg2: -1, invReg: regNone, invOff: e.spillOff(nd.HomeSlot)}
				nNodes++
				return int8(idx)
			}
			dagOK = false
			return -1
		}
		if nd.Op == irPhi {
			if !isMultiBlock || nd.Block == hdrID {
				dagOK = false
				return -1
			}
			pd := &f.Phis[nd.Arg0]
			if pd.InCount == 0 {
				dagOK = false
				return -1
			}
			cur := int8(-1)
			var lastLive uint16 = railIRNoVal
			for k := uint16(0); k < pd.InCount; k++ {
				if blkIdxOf(f.PhiInputs[pd.InStart+uint32(k)].Pred) >= 0 {
					lastLive = k
				}
			}
			if lastLive == railIRNoVal {
				dagOK = false
				return -1
			}
			for k := uint16(0); k < pd.InCount; k++ {
				inp := f.PhiInputs[pd.InStart+uint32(k)]
				if blkIdxOf(inp.Pred) < 0 {
					continue
				}
				vj := buildAsInt(inp.Val)
				if !dagOK {
					return -1
				}
				if cur < 0 {
					cur = vj
					continue
				}
				ep := getEdgePred(inp.Pred, nd.Block)
				if !dagOK || ep == -2 {
					dagOK = false
					return -1
				}
				if ep == -1 {
					cur = vj
					continue
				}
				if vj == cur {
					continue
				}
				if nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				if needScratch < 1 {
					needScratch = 1
				}
				recNid := uint16(railIRNoVal)
				if k == lastLive {
					recNid = nid
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: mapSelect, nid: recNid, arg0: vj, arg1: cur, arg2: ep}
				nNodes++
				cur = int8(idx)
			}
			return cur
		}
		if nd.Op == irLoad {
			fl := (nd.Sub & irMemFlagMask) &^ irMemScaledIdxFlag
			ldSub := nd.Sub &^ irMemFlagMask
			ldElemSz, okSub := (zColdSIMD{}).simdMapLoadElemSz(ldSub, wantMemSub)
			if (fl != 0 && fl != irMemConstBaseFlag) || !okSub {
				dagOK = false
				return -1
			}
			liv, bn, addC, lmo, okL := (zColdSIMD{}).matchSIMDMapMemAddr(f, nd, &plan.ivs, plan.nIVs, inLoop, ldElemSz, plan.preUnroll)
			if !okL {
				dagOK = false
				return -1
			}
			sIdx, okS := findOrAddSrc(liv, bn, addC, lmo, ldSub, ldElemSz)
			if !okS || nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			maskArg := int8(-1)
			kind := mapLoad
			if isMultiBlock {
				bi := blkIdxOf(nd.Block)
				if bi < 0 {
					dagOK = false
					return -1
				}
				bp := getBlkPred(bi)
				if !dagOK || bp == -2 {
					dagOK = false
					return -1
				}
				if bp >= 0 {
					if ldElemSz < plan.elemSz {
						dagOK = false
						return -1
					}
					maskArg = bp
					kind = mapLoadMasked
				}
			}
			idx := nNodes
			nodes[idx] = simdMapNode{kind: kind, nid: nid, arg0: maskArg, arg1: -1, arg2: -1, srcIdx: sIdx}
			nNodes++
			return int8(idx)
		}

		switch plan.elemTyp {
		case mtI32:
			switch nd.Op {
			case irI32Add, irI32Sub, irI32Mul:
				a0 := buildAsInt(nd.Arg0)
				a1 := buildAsInt(nd.Arg1)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				k := mapAdd
				if nd.Op == irI32Sub {
					k = mapSub
				} else if nd.Op == irI32Mul {
					k = mapMul
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: k, nid: nid, arg0: a0, arg1: a1, arg2: -1}
				nNodes++
				return int8(idx)
			case irI32And, irI32Or, irI32Xor:
				r0 := buildVal(nd.Arg0)
				r1 := buildVal(nd.Arg1)
				if !dagOK {
					return -1
				}
				isM := false
				if nodes[r0].isMask && nodes[r1].isMask {
					isM = true
				} else {
					if nodes[r0].isMask {
						r0 = buildAsInt(nd.Arg0)
					}
					if nodes[r1].isMask {
						r1 = buildAsInt(nd.Arg1)
					}
				}
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				k := mapAnd
				if nd.Op == irI32Or {
					k = mapOr
				} else if nd.Op == irI32Xor {
					k = mapXor
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: k, nid: nid, arg0: r0, arg1: r1, arg2: -1, isMask: isM}
				nNodes++
				return int8(idx)
			case irI32Shl, irI32ShrU, irI32ShrS:
				if nd.Arg1 == railIRNoVal || f.Nodes[nd.Arg1].Op != irConstI32 {
					dagOK = false
					return -1
				}
				a0 := buildAsInt(nd.Arg0)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				k := mapShlImm
				if nd.Op == irI32ShrU {
					k = mapShrUImm
				} else if nd.Op == irI32ShrS {
					k = mapShrSImm
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: k, nid: nid, arg0: a0, arg1: -1, arg2: -1, shiftImm: byte(uint32(f.Nodes[nd.Arg1].Imm64) & 31)}
				nNodes++
				return int8(idx)
			case irI32Umulh, irI32Smulh:
				if nd.Arg1 == railIRNoVal || f.Nodes[nd.Arg1].Op != irConstI32 || nd.Sub > 31 {
					dagOK = false
					return -1
				}
				a0 := buildAsInt(nd.Arg0)
				a1 := buildAsInt(nd.Arg1)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				if needScratch < 2 {
					needScratch = 2
				}
				k := mapUmulh
				if nd.Op == irI32Smulh {
					k = mapSmulh
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: k, nid: nid, arg0: a0, arg1: a1, arg2: -1, shiftImm: nd.Sub}
				nNodes++
				return int8(idx)
			case irI32WrapI64:
				xID, c, okW := (zColdSIMD{}).matchWrap64MagicDivU(f, nd)
				if !okW {
					dagOK = false
					return -1
				}
				a0 := buildAsInt(xID)
				if !dagOK {
					return -1
				}
				if c&(c-1) == 0 {
					if nNodes >= len(nodes) {
						dagOK = false
						return -1
					}
					idx := nNodes
					nodes[idx] = simdMapNode{kind: mapShrUImm, nid: nid, arg0: a0, arg1: -1, arg2: -1, shiftImm: byte(bits.TrailingZeros32(c))}
					nNodes++
					return int8(idx)
				}
				if needScratch < 2 {
					needScratch = 2
				}
				magic, shift, addN := railcore.MagicU(uint64(c), 32)
				mIdx := int8(-1)
				mU64 := uint64(uint32(magic))
				for i := 0; i < nNodes; i++ {
					if nodes[i].kind == mapConst && uint32(nodes[i].imm64) == uint32(magic) {
						mIdx = int8(i)
						break
					}
				}
				if mIdx < 0 {
					if nNodes >= len(nodes) {
						dagOK = false
						return -1
					}
					mIdx = int8(nNodes)
					nodes[nNodes] = simdMapNode{kind: mapConst, nid: railIRNoVal, arg0: -1, arg1: -1, arg2: -1, imm64: mU64}
					nNodes++
				}
				if nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				shFlag := byte(shift)
				if addN {
					shFlag |= 0x80
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: mapDivUConst, nid: nid, arg0: a0, arg1: mIdx, arg2: -1, shiftImm: shFlag}
				nNodes++
				return int8(idx)
			case irI32DivS, irI32RemS:
				if nd.Arg1 == railIRNoVal || f.Nodes[nd.Arg1].Op != irConstI32 {
					dagOK = false
					return -1
				}
				c := int32(f.Nodes[nd.Arg1].Imm64)
				if c < 2 {
					dagOK = false
					return -1
				}
				a0 := buildAsInt(nd.Arg0)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				if (uint32(c) & (uint32(c) - 1)) == 0 {
					if needScratch < 1 {
						needScratch = 1
					}
					k := mapDivSPow2
					if nd.Op == irI32RemS {
						k = mapRemSPow2
					}
					idx := nNodes
					nodes[idx] = simdMapNode{kind: k, nid: nid, arg0: a0, arg1: -1, arg2: -1, shiftImm: byte(bits.TrailingZeros32(uint32(c)))}
					nNodes++
					return int8(idx)
				}
				if needScratch < 2 {
					needScratch = 2
				}
				magic, shift, addN := railcore.MagicS(uint64(c), 32)
				// Deduplicate or add hoisted magicVec constant.
				mIdx := int8(-1)
				mU64 := uint64(uint32(magic))
				for i := 0; i < nNodes; i++ {
					if nodes[i].kind == mapConst && uint32(nodes[i].imm64) == uint32(magic) {
						mIdx = int8(i)
						break
					}
				}
				if mIdx < 0 {
					if nNodes >= len(nodes) {
						dagOK = false
						return -1
					}
					mIdx = int8(nNodes)
					nodes[nNodes] = simdMapNode{kind: mapConst, nid: railIRNoVal, arg0: -1, arg1: -1, arg2: -1, imm64: mU64}
					nNodes++
				}
				cIdx := int8(-1)
				k := mapDivSConst
				if nd.Op == irI32RemS {
					k = mapRemSConst
					cIdx = buildAsInt(nd.Arg1)
					if !dagOK {
						return -1
					}
				}
				if nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				shFlag := byte(shift)
				if addN {
					shFlag |= 0x80
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: k, nid: nid, arg0: a0, arg1: mIdx, arg2: cIdx, shiftImm: shFlag}
				nNodes++
				return int8(idx)
			case irI32DivU, irI32RemU:
				if nd.Arg1 == railIRNoVal || f.Nodes[nd.Arg1].Op != irConstI32 {
					dagOK = false
					return -1
				}
				c := uint32(f.Nodes[nd.Arg1].Imm64)
				if c < 2 {
					dagOK = false
					return -1
				}
				a0 := buildAsInt(nd.Arg0)
				if !dagOK {
					return -1
				}
				if c&(c-1) == 0 {
					if nd.Op == irI32DivU {
						if nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						idx := nNodes
						nodes[idx] = simdMapNode{kind: mapShrUImm, nid: nid, arg0: a0, arg1: -1, arg2: -1, shiftImm: byte(bits.TrailingZeros32(c))}
						nNodes++
						return int8(idx)
					}
					mU64 := uint64(c - 1)
					mIdx := int8(-1)
					for i := 0; i < nNodes; i++ {
						if nodes[i].kind == mapConst && uint32(nodes[i].imm64) == c-1 {
							mIdx = int8(i)
							break
						}
					}
					if mIdx < 0 {
						if nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						mIdx = int8(nNodes)
						nodes[nNodes] = simdMapNode{kind: mapConst, nid: railIRNoVal, arg0: -1, arg1: -1, arg2: -1, imm64: mU64}
						nNodes++
					}
					if nNodes >= len(nodes) {
						dagOK = false
						return -1
					}
					idx := nNodes
					nodes[idx] = simdMapNode{kind: mapAnd, nid: nid, arg0: a0, arg1: mIdx, arg2: -1}
					nNodes++
					return int8(idx)
				}
				if needScratch < 2 {
					needScratch = 2
				}
				magic, shift, addN := railcore.MagicU(uint64(c), 32)
				mIdx := int8(-1)
				mU64 := uint64(uint32(magic))
				for i := 0; i < nNodes; i++ {
					if nodes[i].kind == mapConst && uint32(nodes[i].imm64) == uint32(magic) {
						mIdx = int8(i)
						break
					}
				}
				if mIdx < 0 {
					if nNodes >= len(nodes) {
						dagOK = false
						return -1
					}
					mIdx = int8(nNodes)
					nodes[nNodes] = simdMapNode{kind: mapConst, nid: railIRNoVal, arg0: -1, arg1: -1, arg2: -1, imm64: mU64}
					nNodes++
				}
				cIdx := int8(-1)
				k := mapDivUConst
				if nd.Op == irI32RemU {
					k = mapRemUConst
					cIdx = buildAsInt(nd.Arg1)
					if !dagOK {
						return -1
					}
				}
				if nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				shFlag := byte(shift)
				if addN {
					shFlag |= 0x80
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: k, nid: nid, arg0: a0, arg1: mIdx, arg2: cIdx, shiftImm: shFlag}
				nNodes++
				return int8(idx)
			case irI32Eq, irI32Ne, irI32LtS, irI32LeS, irI32GtS, irI32GeS,
				irI32LtU, irI32LeU, irI32GtU, irI32GeU:
				a0 := buildAsInt(nd.Arg0)
				a1 := buildAsInt(nd.Arg1)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				var k mapOpKind
				switch nd.Op {
				case irI32Eq:
					k = mapEq
				case irI32Ne:
					k = mapNe
					needAllOnes = true
				case irI32LtS:
					k = mapLtS
				case irI32LeS:
					k = mapLeS
					needAllOnes = true
				case irI32GtS:
					k = mapGtS
				case irI32GeS:
					k = mapGeS
					needAllOnes = true
				case irI32LtU:
					k = mapLtU
					needAllOnes = true
					if needScratch < 1 {
						needScratch = 1
					}
				case irI32LeU:
					k = mapLeU
					if needScratch < 1 {
						needScratch = 1
					}
				case irI32GtU:
					k = mapGtU
					needAllOnes = true
					if needScratch < 1 {
						needScratch = 1
					}
				case irI32GeU:
					k = mapGeU
					if needScratch < 1 {
						needScratch = 1
					}
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: k, nid: nid, arg0: a0, arg1: a1, arg2: -1, isMask: true}
				nNodes++
				return int8(idx)
			case irI32Eqz:
				r0 := buildVal(nd.Arg0)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				if nodes[r0].isMask {
					needAllOnes = true
				} else {
					needZero = true
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: mapEqz, nid: nid, arg0: r0, arg1: -1, arg2: -1, isMask: true}
				nNodes++
				return int8(idx)
			case irSelect:
				a0 := buildAsInt(nd.Arg0)
				a1 := buildAsInt(nd.Arg1)
				a2 := buildAsMask(nd.Arg2)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				if needScratch < 1 {
					needScratch = 1
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: mapSelect, nid: nid, arg0: a0, arg1: a1, arg2: a2}
				nNodes++
				return int8(idx)
			default:
				dagOK = false
				return -1
			}
		case mtF32, mtF64:
			if (plan.elemTyp == mtF64 && nd.Op == irF64ConvertI32S) || (plan.elemTyp == mtF32 && nd.Op == irF32ConvertI32S) {
				ldID := nd.Arg0
				if ldID == railIRNoVal || int(ldID) >= len(f.Nodes) {
					dagOK = false
					return -1
				}
				ld := &f.Nodes[ldID]
				ldFl := (ld.Sub & irMemFlagMask) &^ irMemScaledIdxFlag
				ldSub := ld.Sub &^ irMemFlagMask
				if ld.Dead || ld.Op != irLoad || ldSub != irMemI32 ||
					(ldFl != 0 && ldFl != irMemConstBaseFlag) {
					dagOK = false
					return -1
				}
				liv, bn, addC, lmo, okL := (zColdSIMD{}).matchSIMDMapMemAddr(f, ld, &plan.ivs, plan.nIVs, inLoop, 4, plan.preUnroll)
				if !okL {
					dagOK = false
					return -1
				}
				sIdx, okS := findOrAddSrc(liv, bn, addC, lmo, irMemI32, 4)
				if !okS || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: mapLoad, nid: nid, arg0: -1, arg1: -1, arg2: -1, srcIdx: sIdx}
				nNodes++
				return int8(idx)
			}
			if nd.Op == irSelect {
				var buildFPMask func(cid uint16) int8
				buildFPMask = func(cid uint16) int8 {
					if !dagOK || cid == railIRNoVal || int(cid) >= len(f.Nodes) {
						dagOK = false
						return -1
					}
					for i := 0; i < nNodes; i++ {
						if nodes[i].nid == cid {
							return int8(i)
						}
					}
					cn := &f.Nodes[cid]
					var pred byte
					isCmp := false
					switch cn.Op {
					case irF32Eq, irF64Eq:
						pred, isCmp = 0, true
					case irF32Lt, irF64Lt:
						pred, isCmp = 1, true
					case irF32Le, irF64Le:
						pred, isCmp = 2, true
					case irF32Ne, irF64Ne:
						pred, isCmp = 4, true
					case irF32Ge, irF64Ge:
						pred, isCmp = 13, true
					case irF32Gt, irF64Gt:
						pred, isCmp = 14, true
					}
					if isCmp {
						a0 := buildVal(cn.Arg0)
						a1 := buildVal(cn.Arg1)
						if !dagOK || nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						idx := nNodes
						nodes[idx] = simdMapNode{kind: mapFCmp, nid: cid, arg0: a0, arg1: a1, arg2: -1, shiftImm: pred, isMask: true}
						nNodes++
						return int8(idx)
					}
					switch cn.Op {
					case irI32And, irI32Or, irI32Xor:
						a0 := buildFPMask(cn.Arg0)
						a1 := buildFPMask(cn.Arg1)
						if !dagOK || nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						k := mapAnd
						if cn.Op == irI32Or {
							k = mapOr
						} else if cn.Op == irI32Xor {
							k = mapXor
						}
						idx := nNodes
						nodes[idx] = simdMapNode{kind: k, nid: cid, arg0: a0, arg1: a1, arg2: -1, isMask: true}
						nNodes++
						return int8(idx)
					case irI32Eqz:
						a0 := buildFPMask(cn.Arg0)
						if !dagOK || nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						needAllOnes = true
						idx := nNodes
						nodes[idx] = simdMapNode{kind: mapEqz, nid: cid, arg0: a0, arg1: -1, arg2: -1, isMask: true}
						nNodes++
						return int8(idx)
					}
					dagOK = false
					return -1
				}
				a0 := buildVal(nd.Arg0)
				a1 := buildVal(nd.Arg1)
				a2 := buildFPMask(nd.Arg2)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				if needScratch < 1 {
					needScratch = 1
				}
				idx := nNodes
				nodes[idx] = simdMapNode{kind: mapSelect, nid: nid, arg0: a0, arg1: a1, arg2: a2}
				nNodes++
				return int8(idx)
			}
			var k mapOpKind
			var shImm byte
			unary := false
			switch nd.Op {
			case irF32Add, irF64Add:
				k = mapAdd
			case irF32Sub, irF64Sub:
				k = mapSub
			case irF32Mul, irF64Mul:
				k = mapMul
			case irF32Div, irF64Div:
				k = mapDiv
			case irF32Neg, irF64Neg:
				k, unary, hasNeg = mapNeg, true, true
			case irF32Abs, irF64Abs:
				k, unary, hasNeg = mapAbs, true, true
			case irF32Sqrt, irF64Sqrt:
				k, unary = mapSqrt, true
			case irF32Nearest, irF64Nearest:
				k, unary, shImm = mapRound, true, 0x08
			case irF32Floor, irF64Floor:
				k, unary, shImm = mapRound, true, 0x09
			case irF32Ceil, irF64Ceil:
				k, unary, shImm = mapRound, true, 0x0A
			case irF32Trunc, irF64Trunc:
				k, unary, shImm = mapRound, true, 0x0B
			default:
				dagOK = false
				return -1
			}
			a0 := buildVal(nd.Arg0)
			a1 := int8(-1)
			if !unary {
				a1 = buildVal(nd.Arg1)
			}
			if !dagOK || nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			idx := nNodes
			nodes[idx] = simdMapNode{kind: k, nid: nid, arg0: a0, arg1: a1, arg2: -1, shiftImm: shImm}
			nNodes++
			return int8(idx)
		}
		dagOK = false
		return -1
	}

	buildAsInt = func(nid uint16) int8 {
		r := buildVal(nid)
		if !dagOK || r < 0 {
			return -1
		}
		if !nodes[r].isMask {
			return r
		}
		if nNodes >= len(nodes) {
			dagOK = false
			return -1
		}
		idx := nNodes
		nodes[idx] = simdMapNode{kind: mapMaskToBool, nid: railIRNoVal, arg0: r, arg1: -1, arg2: -1}
		nNodes++
		return int8(idx)
	}

	buildAsMask = func(nid uint16) int8 {
		r := buildVal(nid)
		if !dagOK || r < 0 {
			return -1
		}
		if nodes[r].isMask {
			return r
		}
		if nNodes >= len(nodes) {
			dagOK = false
			return -1
		}
		needZero = true
		needAllOnes = true
		idx := nNodes
		nodes[idx] = simdMapNode{kind: mapBoolToMask, nid: railIRNoVal, arg0: r, arg1: -1, arg2: -1, isMask: true}
		nNodes++
		return int8(idx)
	}

	var rootIdx [4]int8
	for si := 0; si < plan.nStores; si++ {
		if plan.elemTyp == mtI32 {
			rootIdx[si] = buildAsInt(f.Nodes[plan.storeIDs[si]].Arg1)
		} else {
			rootIdx[si] = buildVal(f.Nodes[plan.storeIDs[si]].Arg1)
		}
	}
	var accDeltaIdx [2]int8
	for ai := 0; ai < plan.nAccs; ai++ {
		activeAccZero = plan.accPhiIDs[ai]
		accDeltaIdx[ai] = buildAsInt(plan.accDeltaIDs[ai])
		activeAccZero = railIRNoVal
		if !dagOK || accDeltaIdx[ai] < 0 {
			return false
		}
	}
	var delaySrcIdx [2]int8
	for di := 0; di < plan.nDelays; di++ {
		delaySrcIdx[di] = buildAsInt(plan.delaySrcIDs[di])
		if !dagOK || delaySrcIdx[di] < 0 {
			return false
		}
	}
	if !dagOK {
		return false
	}

	// Ensure every non-trap-guard irLoad in loopBlks was consumed by our DAG.
	bodyLoads := 0
	for bi := 0; bi < plan.nLoopBlks; bi++ {
		if bi == 0 && plan.twoBlock {
			continue
		}
		for _, nid := range f.Blocks[plan.loopBlks[bi]].Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && nd.Op == irLoad {
				isGuardLd := false
				for gi := 0; gi < plan.nTrapGuards; gi++ {
					if plan.trapGuards[gi].fromLoad && plan.trapGuards[gi].loadNID == nid {
						isGuardLd = true
						break
					}
				}
				if !isGuardLd {
					bodyLoads++
				}
			}
		}
	}
	matchedLoads := 0
	for i := 0; i < nNodes; i++ {
		if nodes[i].kind == mapLoad || nodes[i].kind == mapLoadMasked {
			matchedLoads++
		}
	}
	if matchedLoads != bodyLoads {
		return false
	}

	// Compact out dead DAG nodes (e.g. negated compares bypassed by direct positive
	// edge predicates or identity selects) before computing uses, masks, and regs.
	var live [124]bool
	for si := 0; si < plan.nStores; si++ {
		live[rootIdx[si]] = true
	}
	for ai := 0; ai < plan.nAccs; ai++ {
		live[accDeltaIdx[ai]] = true
	}
	for di := 0; di < plan.nDelays; di++ {
		live[delaySrcIdx[di]] = true
	}
	for i := nNodes - 1; i >= 0; i-- {
		if !live[i] {
			continue
		}
		if nodes[i].arg0 >= 0 {
			live[nodes[i].arg0] = true
		}
		if nodes[i].arg1 >= 0 {
			live[nodes[i].arg1] = true
		}
		if nodes[i].arg2 >= 0 {
			live[nodes[i].arg2] = true
		}
	}
	hasDead := false
	for i := 0; i < nNodes; i++ {
		if !live[i] {
			hasDead = true
			break
		}
	}
	if hasDead {
		var remap [124]int8
		newN := 0
		for i := 0; i < nNodes; i++ {
			if !live[i] {
				remap[i] = -1
				continue
			}
			nd := nodes[i]
			if nd.arg0 >= 0 {
				nd.arg0 = remap[nd.arg0]
			}
			if nd.arg1 >= 0 {
				nd.arg1 = remap[nd.arg1]
			}
			if nd.arg2 >= 0 {
				nd.arg2 = remap[nd.arg2]
			}
			remap[i] = int8(newN)
			nodes[newN] = nd
			newN++
		}
		for si := 0; si < plan.nStores; si++ {
			rootIdx[si] = remap[rootIdx[si]]
		}
		for ai := 0; ai < plan.nAccs; ai++ {
			accDeltaIdx[ai] = remap[accDeltaIdx[ai]]
		}
		for di := 0; di < plan.nDelays; di++ {
			delaySrcIdx[di] = remap[delaySrcIdx[di]]
		}
		nNodes = newN
		// Recompute needAllOnes / needZero / usesIdx from compacted live DAG.
		needAllOnes, needZero, usesIdx = false, false, false
		for i := 0; i < nNodes; i++ {
			switch nodes[i].kind {
			case mapIdx:
				usesIdx = true
			case mapNe, mapLeS, mapGeS, mapLtU, mapGtU:
				needAllOnes = true
			case mapEqz:
				if nodes[i].arg0 >= 0 && nodes[nodes[i].arg0].isMask {
					needAllOnes = true
				} else {
					needZero = true
				}
			case mapBoolToMask:
				needAllOnes = true
				needZero = true
			}
		}
	}

	// Precompute DAG node uses and peak temp YMM demand before assembling the
	// YMM pool so we can borrow & save/restore live XMMs only when needed.
	for i := 0; i < nNodes; i++ {
		if nodes[i].arg0 >= 0 {
			nodes[nodes[i].arg0].uses++
		}
		if nodes[i].arg1 >= 0 {
			nodes[nodes[i].arg1].uses++
		}
		if nodes[i].arg2 >= 0 {
			nodes[nodes[i].arg2].uses++
		}
	}
	for si := 0; si < plan.nStores; si++ {
		nodes[rootIdx[si]].uses++
	}
	for ai := 0; ai < plan.nAccs; ai++ {
		nodes[accDeltaIdx[ai]].uses++
	}
	for di := 0; di < plan.nDelays; di++ {
		nodes[delaySrcIdx[di]].uses++
	}
	if hasNarrowStore && needScratch < 2 {
		needScratch = 2
	}
	isHoisted := func(k mapOpKind) bool {
		return k == mapConst || k == mapInv || k == mapIdx
	}
	var tmpRem [124]int16
	for i := 0; i < nNodes; i++ {
		tmpRem[i] = nodes[i].uses
	}
	liveTemp, peakTemp := 0, 0
	nConstInv := 0
	nIdxCount := 0
	for i := 0; i < nNodes; i++ {
		k := nodes[i].kind
		if k == mapConst || k == mapInv {
			nConstInv++
			continue
		}
		if k == mapIdx {
			nIdxCount++
			continue
		}
		freed := 0
		dec := func(arg int8) {
			if arg >= 0 {
				tmpRem[arg]--
				if tmpRem[arg] == 0 && !isHoisted(nodes[arg].kind) {
					freed++
				}
			}
		}
		dec(nodes[i].arg0)
		dec(nodes[i].arg1)
		dec(nodes[i].arg2)
		if freed == 0 {
			liveTemp++
			if liveTemp > peakTemp {
				peakTemp = liveTemp
			}
		} else if freed > 1 {
			liveTemp -= freed - 1
		}
	}
	extraMasks := 0
	if needAllOnes {
		extraMasks++
	}
	if needZero {
		extraMasks++
	}
	baseYMMNeed := needScratch + plan.nAccs + plan.nDelays + nIdxCount
	if hasNeg {
		baseYMMNeed++
	}
	if usesIdx && nIdxCount == 1 {
		baseYMMNeed++
	}
	wantYMM := baseYMMNeed + peakTemp + nConstInv + extraMasks
	if wantYMM > 16 {
		wantYMM = 16
	}

	dag.nSrcs = nSrcs
	dag.dstSrcIdx = dstSrcIdx
	dag.nNodes = nNodes
	dag.rootIdx = rootIdx
	dag.accDeltaIdx = accDeltaIdx
	dag.delaySrcIdx = delaySrcIdx
	dag.wantMemSub = wantMemSub
	dag.hasNarrowStore = hasNarrowStore
	dag.hasNeg = hasNeg
	dag.usesIdx = usesIdx
	dag.needAllOnes = needAllOnes
	dag.needZero = needZero
	dag.needScratch = needScratch
	dag.peakTemp = peakTemp
	dag.nConstInv = nConstInv
	dag.nIdxCount = nIdxCount
	dag.baseYMMNeed = baseYMMNeed
	dag.extraMasks = extraMasks
	dag.wantYMM = wantYMM
	return true
}

func (zs zColdSIMD) isSIMDMapLoop(f *irFunc, hdrID uint16) bool {
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	plan := &irArenaMake[simdMapPlan](f.TmpSlab, 1)[0]
	return (zColdSIMD{}).matchSIMDMapLoop(f, hdrID, plan)
}

// tryEmitSIMDMapPreLoop emits a 256-bit AVX2 32B/iter elementwise map pre-loop
// (i32x8, f32x8, or f64x4) for a 1- or 2-store DAG. Leaves >= 1 scalar iteration.
type zColdVecEmit struct{ *zColdEmitter }

func (e *zColdVecEmit) tryEmitSIMDMapPreLoop(hdrID uint16) int {
	if !e.f.guardMode || !e.f.cpuHas(shared.AMD64AVX2) {
		return -1
	}
	mark := e.ir.TmpSlab.Mark()
	defer e.ir.TmpSlab.Rewind(mark)
	plan := &irArenaMake[simdMapPlan](e.ir.TmpSlab, 1)[0]
	if !(zColdSIMD{}).matchSIMDMapLoop(e.ir, hdrID, plan) {
		return -1
	}
	hdr := &e.ir.Blocks[hdrID]
	isBadGP := func(r Reg) bool {
		return r == regNone || r == RAX || r == RDX || r == RSP || r == RBX
	}
	var ivRegs [6]Reg
	for k := 0; k < plan.nIVs; k++ {
		r := e.ir.Nodes[plan.ivs[k].phiID].PhysReg
		if isBadGP(Reg(r)) {
			return -1
		}
		ivRegs[k] = Reg(r)
	}
	condReg := ivRegs[plan.condIV]
	var accRegs [2]Reg
	for ai := 0; ai < plan.nAccs; ai++ {
		r := e.ir.Nodes[plan.accPhiIDs[ai]].PhysReg
		if isBadGP(Reg(r)) {
			return -1
		}
		for k := 0; k < plan.nIVs; k++ {
			if ivRegs[k] == Reg(r) {
				return -1
			}
		}
		for aj := 0; aj < ai; aj++ {
			if accRegs[aj] == Reg(r) {
				return -1
			}
		}
		accRegs[ai] = Reg(r)
	}
	var delayRegs [2]Reg
	for di := 0; di < plan.nDelays; di++ {
		r := e.ir.Nodes[plan.delayPhiIDs[di]].PhysReg
		if isBadGP(Reg(r)) {
			return -1
		}
		for k := 0; k < plan.nIVs; k++ {
			if ivRegs[k] == Reg(r) {
				return -1
			}
		}
		for ai := 0; ai < plan.nAccs; ai++ {
			if accRegs[ai] == Reg(r) {
				return -1
			}
		}
		for dj := 0; dj < di; dj++ {
			if delayRegs[dj] == Reg(r) {
				return -1
			}
		}
		delayRegs[di] = Reg(r)
	}
	limIsConst := true
	limConst := uint32(0)
	limReg := Reg(regNone)
	if plan.limNode != railIRNoVal {
		ln := &e.ir.Nodes[plan.limNode]
		if ln.Op.IsConst() {
			limConst = uint32(ln.Imm64)
		} else {
			if isBadGP(Reg(ln.PhysReg)) || Reg(ln.PhysReg) == condReg {
				return -1
			}
			limIsConst = false
			limReg = Reg(ln.PhysReg)
		}
	}

	dag := &irArenaMake[simdMapDAG](e.ir.TmpSlab, 1)[0]
	if !(zColdSIMD{}).buildSIMDMapDAG(e.ir, e.irEmitter, hdrID, plan, dag) {
		return -1
	}
	srcs, nSrcs, dstSrcIdx := dag.srcs[:], dag.nSrcs, dag.dstSrcIdx
	nodes, nNodes, rootIdx := dag.nodes[:], dag.nNodes, dag.rootIdx
	accDeltaIdx, delaySrcIdx := dag.accDeltaIdx, dag.delaySrcIdx
	wantMemSub, hasNarrowStore := dag.wantMemSub, dag.hasNarrowStore
	hasNeg, usesIdx, needAllOnes, needZero := dag.hasNeg, dag.usesIdx, dag.needAllOnes, dag.needZero
	needScratch, peakTemp, nConstInv, nIdxCount := dag.needScratch, dag.peakTemp, dag.nConstInv, dag.nIdxCount
	baseYMMNeed, extraMasks, wantYMM := dag.baseYMMNeed, dag.extraMasks, dag.wantYMM
	_, _, _, _, _ = wantMemSub, hasNarrowStore, nIdxCount, baseYMMNeed, extraMasks
	isHoisted := func(k mapOpKind) bool {
		return k == mapConst || k == mapInv || k == mapIdx
	}

	// Allocate YMM registers for DAG nodes from free XMM pool, borrowing live or
	// callee-saved XMMs via 128-bit VMovdqu save/restore outside the loop when needed.
	usedFP := uint32(hdr.LoopLiveFP)
	var freeYMM [16]Reg
	nFreeYMM := 0
	freeYMM[nFreeYMM] = 0
	nFreeYMM++
	freeYMM[nFreeYMM] = 1
	nFreeYMM++
	for r := Reg(2); r <= 15; r++ {
		if !e.f.calleeSavedFPMask.has(r) && (usedFP&(1<<uint(r))) == 0 {
			freeYMM[nFreeYMM] = r
			nFreeYMM++
		}
	}
	var savedXMMs [16]Reg
	var savedXMMIdx [16]int8
	for i := range savedXMMIdx {
		savedXMMIdx[i] = -1
	}
	nSavedXMM := 0
	if nFreeYMM < wantYMM {
		for r := Reg(2); r <= 15 && nFreeYMM < wantYMM; r++ {
			if !e.f.calleeSavedFPMask.has(r) && (usedFP&(1<<uint(r))) != 0 {
				savedXMMIdx[r] = int8(nSavedXMM)
				savedXMMs[nSavedXMM] = r
				nSavedXMM++
				freeYMM[nFreeYMM] = r
				nFreeYMM++
			}
		}
		for r := Reg(2); r <= 15 && nFreeYMM < wantYMM; r++ {
			if e.f.calleeSavedFPMask.has(r) {
				savedXMMIdx[r] = int8(nSavedXMM)
				savedXMMs[nSavedXMM] = r
				nSavedXMM++
				freeYMM[nFreeYMM] = r
				nFreeYMM++
			}
		}
	}

	pool := freeYMM[:nFreeYMM]
	popV := func() (Reg, bool) {
		if len(pool) == 0 {
			return regNone, false
		}
		r := pool[len(pool)-1]
		pool = pool[:len(pool)-1]
		return r, true
	}
	pushV := func(r Reg) { pool = append(pool, r) }

	var scratch0, scratch1 Reg = regNone, regNone
	if needScratch >= 1 {
		r, okV := popV()
		if !okV {
			return -1
		}
		scratch0 = r
	}
	if needScratch >= 2 {
		r, okV := popV()
		if !okV {
			return -1
		}
		scratch1 = r
	}
	var negMaskReg, allOnesYMM, zeroYMM, step8YMM Reg = regNone, regNone, regNone, regNone
	var accYMM [2]Reg = [2]Reg{regNone, regNone}
	for ai := 0; ai < plan.nAccs; ai++ {
		r, okV := popV()
		if !okV {
			return -1
		}
		accYMM[ai] = r
	}
	var delayYMM [2]Reg = [2]Reg{regNone, regNone}
	for di := 0; di < plan.nDelays; di++ {
		r, okV := popV()
		if !okV {
			return -1
		}
		delayYMM[di] = r
	}
	if hasNeg {
		r, okV := popV()
		if !okV {
			return -1
		}
		negMaskReg = r
	}

	var nodeVReg [124]Reg
	var spillSlot [124]int16
	for i := 0; i < nNodes; i++ {
		nodeVReg[i] = regNone
		spillSlot[i] = -1
	}
	var idxNodeIdxs [6]int
	nIdxNodes := 0
	for i := 0; i < nNodes; i++ {
		if nodes[i].kind == mapIdx {
			r, okV := popV()
			if !okV || nIdxNodes >= len(idxNodeIdxs) {
				return -1
			}
			nodeVReg[i] = r
			idxNodeIdxs[nIdxNodes] = i
			nIdxNodes++
		}
	}
	if usesIdx && nIdxNodes == 1 {
		r, okV := popV()
		if !okV {
			return -1
		}
		step8YMM = r
	}
	var cTmp0, cTmp1 Reg = regNone, regNone
	nSpilled := 0
	if nConstInv+extraMasks <= len(pool)-peakTemp {
		if needAllOnes {
			r, okV := popV()
			if !okV {
				return -1
			}
			allOnesYMM = r
		}
		if needZero {
			r, okV := popV()
			if !okV {
				return -1
			}
			zeroYMM = r
		}
		for i := 0; i < nNodes; i++ {
			if nodes[i].kind == mapConst || nodes[i].kind == mapInv {
				r, okV := popV()
				if !okV {
					return -1
				}
				nodeVReg[i] = r
			}
		}
	} else {
		// Spill excess constants/invariants to a 4B/8B broadcast stack pool using cTmp0/cTmp1.
		// When registers are tight, allOnesYMM/zeroYMM are materialized on-the-fly into cTmp1.
		r0, ok0 := popV()
		r1, ok1 := popV()
		minPool := peakTemp
		if plan.elemTyp == mtI32 && minPool > 3 {
			minPool = 3
		}
		if !ok0 || !ok1 || len(pool) < minPool {
			return -1
		}
		cTmp0, cTmp1 = r0, r1
		regBudget := len(pool) - peakTemp
		if regBudget < 0 {
			regBudget = 0
		}
		if needAllOnes && regBudget > 0 {
			r, okV := popV()
			if !okV {
				return -1
			}
			allOnesYMM = r
			regBudget--
		}
		if needZero && regBudget > 0 {
			r, okV := popV()
			if !okV {
				return -1
			}
			zeroYMM = r
			regBudget--
		}
		// Prefer keeping multi-use constants/invariants in YMM registers.
		for pass := 0; pass < 2; pass++ {
			for i := 0; i < nNodes; i++ {
				if nodes[i].kind != mapConst && nodes[i].kind != mapInv {
					continue
				}
				if nodeVReg[i] != regNone || spillSlot[i] >= 0 {
					continue
				}
				if pass == 0 && nodes[i].uses < 2 {
					continue
				}
				if regBudget > 0 {
					r, okV := popV()
					if !okV {
						return -1
					}
					nodeVReg[i] = r
					regBudget--
				} else {
					spillSlot[i] = int16(nSpilled)
					nSpilled++
				}
			}
		}
	}
	var rampStepOff [6]int32
	nPoolEntries := nSpilled
	if nIdxNodes > 1 {
		for r := 0; r < nIdxNodes; r++ {
			rampStepOff[r] = int32(nPoolEntries) * 8
			nPoolEntries++
		}
	}

	var emitDstReg [124]Reg
	copy(emitDstReg[:nNodes], nodeVReg[:nNodes])
	var vecSpillSlot [124]int16
	var spillAt [124]int8
	for i := 0; i < nNodes; i++ {
		vecSpillSlot[i] = -1
		spillAt[i] = -1
	}
	nVecSpills := 0

	var remUses [124]int16
	for i := 0; i < nNodes; i++ {
		remUses[i] = nodes[i].uses
	}
	popOrSpill := func(cur int) (Reg, bool) {
		if r, okV := popV(); okV {
			return r, true
		}
		if plan.elemTyp != mtI32 || cTmp0 == regNone || cTmp1 == regNone {
			return regNone, false
		}
		// Pick live non-hoisted node (not an operand of cur) with furthest next use.
		a0, a1, a2 := nodes[cur].arg0, nodes[cur].arg1, nodes[cur].arg2
		bestV := -1
		bestDist := -1
		for v := 0; v < cur; v++ {
			if isHoisted(nodes[v].kind) || remUses[v] <= 0 || nodeVReg[v] == regNone {
				continue
			}
			if int8(v) == a0 || int8(v) == a1 || int8(v) == a2 {
				continue
			}
			dist := nNodes
			for j := cur + 1; j < nNodes; j++ {
				if nodes[j].arg0 == int8(v) || nodes[j].arg1 == int8(v) || nodes[j].arg2 == int8(v) {
					dist = j
					break
				}
			}
			if dist > bestDist {
				bestDist = dist
				bestV = v
			}
		}
		if bestV < 0 {
			return regNone, false
		}
		r := nodeVReg[bestV]
		nodeVReg[bestV] = regNone
		vecSpillSlot[bestV] = int16(nVecSpills)
		nVecSpills++
		spillAt[cur] = int8(bestV)
		return r, true
	}
	for i := 0; i < nNodes; i++ {
		k := nodes[i].kind
		if isHoisted(k) {
			continue
		}
		if k == mapLoad {
			r, okV := popOrSpill(i)
			if !okV {
				return -1
			}
			nodeVReg[i] = r
			emitDstReg[i] = r
			continue
		}
		reused := Reg(regNone)
		var freed [2]Reg
		nFreed := 0
		release := func(arg int8) {
			if arg < 0 {
				return
			}
			remUses[arg]--
			if remUses[arg] == 0 && !isHoisted(nodes[arg].kind) {
				r := nodeVReg[arg]
				if r == regNone {
					return
				}
				if reused == regNone {
					reused = r
				} else if r != reused {
					dup := false
					for fi := 0; fi < nFreed; fi++ {
						if freed[fi] == r {
							dup = true
						}
					}
					if !dup {
						freed[nFreed] = r
						nFreed++
					}
				}
			}
		}
		release(nodes[i].arg0)
		release(nodes[i].arg1)
		release(nodes[i].arg2)
		if reused != regNone {
			nodeVReg[i] = reused
			emitDstReg[i] = reused
		} else {
			r, okV := popOrSpill(i)
			if !okV {
				return -1
			}
			nodeVReg[i] = r
			emitDstReg[i] = r
		}
		for fi := 0; fi < nFreed; fi++ {
			pushV(freed[fi])
		}
	}
	vecSpillBase := int32((nPoolEntries*8 + 31) &^ 31)
	var poolBytes int32
	if nVecSpills > 0 {
		poolBytes = vecSpillBase + int32(nVecSpills)*32
	} else {
		poolBytes = int32((nPoolEntries*8 + 15) &^ 15)
	}

	// Assign GP pointer registers to srcs[0..nSrcs-1], sharing ptrReg via relDisp
	// whenever ivIdx and baseNode match and memOff == 0.
	if nSrcs > 0 {
		srcs[0].ptrReg = RDX
	}
	var savedRegs [8]Reg
	nSaved := 0
	var loopUsedGP uint32
	for k := 0; k < plan.nIVs; k++ {
		loopUsedGP |= 1 << uint(ivRegs[k])
	}
	if !limIsConst {
		loopUsedGP |= 1 << uint(limReg)
	}
	for ai := 0; ai < plan.nAccs; ai++ {
		loopUsedGP |= 1 << uint(accRegs[ai])
	}
	for di := 0; di < plan.nDelays; di++ {
		loopUsedGP |= 1 << uint(delayRegs[di])
	}
	for s := 0; s < nSrcs; s++ {
		if srcs[s].baseReg != regNone {
			loopUsedGP |= 1 << uint(srcs[s].baseReg)
		}
	}
	for i := 0; i < nNodes; i++ {
		if nodes[i].kind == mapInv && !plan.elemTyp.isFloat() && nodes[i].invReg != regNone {
			loopUsedGP |= 1 << uint(nodes[i].invReg)
		}
	}
	var guardBoundRegs [4]Reg
	for gi := 0; gi < plan.nTrapGuards; gi++ {
		bn := plan.trapGuards[gi].boundNode
		if bn != railIRNoVal && !e.ir.Nodes[bn].Op.IsConst() {
			r := e.ir.Nodes[bn].PhysReg
			if Reg(r) != regNone {
				if isBadGP(Reg(r)) {
					return -1
				}
				guardBoundRegs[gi] = Reg(r)
				loopUsedGP |= 1 << uint(r)
			} else if e.ir.Nodes[bn].HomeSlot < 0 {
				return -1
			} else {
				guardBoundRegs[gi] = regNone
			}
		} else {
			guardBoundRegs[gi] = regNone
		}
	}
	usedGP := uint32(hdr.LoopLiveGP) | loopUsedGP
	for s := 1; s < nSrcs; s++ {
		shared := int8(-1)
		for prev := 0; prev < s; prev++ {
			if srcs[prev].sharedIdx >= 0 || srcs[prev].ivIdx != srcs[s].ivIdx || srcs[prev].baseNode != srcs[s].baseNode || srcs[prev].elemSz != srcs[s].elemSz {
				continue
			}
			var diff int64
			if srcs[prev].memOff == 0 && srcs[s].memOff == 0 {
				diff = int64(srcs[s].addConst) - int64(srcs[prev].addConst)
			} else if srcs[prev].addConst == srcs[s].addConst {
				diff = int64(srcs[s].memOff) - int64(srcs[prev].memOff)
			} else {
				continue
			}
			if diff >= -0x7FFF_FFFF && diff <= 0x7FFF_FFFF {
				shared = int8(prev)
				srcs[s].ptrReg = srcs[prev].ptrReg
				srcs[s].relDisp = int32(diff)
				srcs[s].sharedIdx = shared
				break
			}
		}
		if shared >= 0 {
			continue
		}
		extra := Reg(regNone)
		if (loopUsedGP&(1<<uint(RCX))) == 0 && (usedGP&(1<<uint(RCX))) == 0 && nSaved < len(savedRegs) {
			extra = RCX
			usedGP |= 1 << uint(RCX)
			loopUsedGP |= 1 << uint(RCX)
			savedRegs[nSaved] = RCX
			nSaved++
			srcs[s].ptrReg = RCX
			continue
		}
		for _, r := range [...]Reg{R8, R9, R10, R11, RDI, RSI} {
			if !e.f.calleeSavedGPMask.has(r) && (usedGP&(1<<uint(r))) == 0 {
				extra = r
				usedGP |= 1 << uint(r)
				loopUsedGP |= 1 << uint(r)
				e.ir.SIMDClobGP = e.ir.SIMDClobGP.Add(t2.Reg(extra))
				break
			}
		}
		if extra == regNone && nSaved < len(savedRegs) {
			// Borrow any GP register not used inside the SIMD loop itself,
			// saving and restoring it around the vectorized loop + bail path.
			for _, r := range [...]Reg{RCX, R8, R9, R10, R11, RDI, RSI, RBP, R12, R13, R15} {
				if (loopUsedGP & (1 << uint(r))) == 0 {
					extra = r
					loopUsedGP |= 1 << uint(r)
					usedGP |= 1 << uint(r)
					savedRegs[nSaved] = r
					nSaved++
					break
				}
			}
		}
		if extra == regNone {
			return -1
		}
		srcs[s].ptrReg = extra
	}

	var guardTmp0, guardTmp1 Reg = regNone, regNone
	if plan.nTrapGuards > 0 {
		allocGuardTmp := func() Reg {
			for _, r := range [...]Reg{R8, R9, R10, R11, RDI, RSI} {
				if !e.f.calleeSavedGPMask.has(r) && (usedGP&(1<<uint(r))) == 0 {
					usedGP |= 1 << uint(r)
					loopUsedGP |= 1 << uint(r)
					e.ir.SIMDClobGP = e.ir.SIMDClobGP.Add(t2.Reg(r))
					return r
				}
			}
			if nSaved < len(savedRegs) {
				for _, r := range [...]Reg{RCX, R8, R9, R10, R11, RDI, RSI, RBP, R12, R13, R15} {
					if (loopUsedGP & (1 << uint(r))) == 0 {
						loopUsedGP |= 1 << uint(r)
						usedGP |= 1 << uint(r)
						savedRegs[nSaved] = r
						nSaved++
						return r
					}
				}
			}
			return regNone
		}
		guardTmp0 = allocGuardTmp()
		guardTmp1 = allocGuardTmp()
		if guardTmp0 == regNone || guardTmp1 == regNone {
			return -1
		}
	}

	// Compute post-store load relations and reject all static intra-vector RAW
	// / post-store-load dependences on shared pointer registers BEFORE emitting
	// any instructions into a.B!
	blkIdxOfEmit := func(bid uint16) int {
		for bi := 0; bi < plan.nLoopBlks; bi++ {
			if plan.loopBlks[bi] == bid {
				return bi
			}
		}
		return -1
	}
	nodeAfterStore := func(loadNID, storeNID uint16) bool {
		if loadNID == railIRNoVal || storeNID == railIRNoVal {
			return false
		}
		lb := e.ir.Nodes[loadNID].Block
		sb := e.ir.Nodes[storeNID].Block
		lbi := blkIdxOfEmit(lb)
		sbi := blkIdxOfEmit(sb)
		if lbi != sbi {
			return lbi > sbi
		}
		bn := e.ir.Blocks[lb].Nodes
		lPos, sPos := -1, -1
		for idx, nid := range bn {
			if nid == loadNID {
				lPos = idx
			}
			if nid == storeNID {
				sPos = idx
			}
		}
		return lPos > sPos
	}
	var hasPostStoreLoad [4][16]bool
	for si := 0; si < plan.nStores; si++ {
		stNID := plan.storeIDs[si]
		for ni := 0; ni < nNodes; ni++ {
			if (nodes[ni].kind == mapLoad || nodes[ni].kind == mapLoadMasked) &&
				nodes[ni].srcIdx >= 0 && int(nodes[ni].srcIdx) < len(hasPostStoreLoad[si]) {
				if nodeAfterStore(nodes[ni].nid, stNID) {
					hasPostStoreLoad[si][nodes[ni].srcIdx] = true
				}
			}
		}
	}
	elemShiftPre := byte(2)
	if plan.elemSz == 8 {
		elemShiftPre = 3
	}
	srcElemShiftPre := func(sz int64) byte {
		switch sz {
		case 1:
			return 0
		case 2:
			return 1
		case 8:
			return 3
		default:
			return 2
		}
	}
	for si := 0; si < plan.nStores; si++ {
		di := int(dstSrcIdx[si])
		if hasPostStoreLoad[si][di] {
			// A load from the exact same stream occurs AFTER store si in the loop:
			// hoisting loads before stores would read stale pre-store values!
			return -1
		}
		for s := 0; s < nSrcs; s++ {
			if s == di {
				continue
			}
			bothStores := false
			for sj := 0; sj < plan.nStores; sj++ {
				if int(dstSrcIdx[sj]) == s {
					bothStores = true
					break
				}
			}
			if srcs[s].ptrReg == srcs[di].ptrReg {
				signedDiff := int64(srcs[s].relDisp) - int64(srcs[di].relDisp)
				vecBytes := int64(32) >> (elemShiftPre - srcElemShiftPre(srcs[di].elemSz))
				if !bothStores && plan.nStores == 1 {
					if hasPostStoreLoad[si][s] {
						if !(signedDiff >= srcs[di].elemSz || signedDiff <= -vecBytes) {
							return -1
						}
					} else {
						if !(signedDiff >= 0 || signedDiff <= -vecBytes) {
							return -1
						}
					}
				} else if signedDiff == 0 {
					return -1
				}
			}
		}
	}

	// Mark all non-saved YMM registers as clobbered by SIMD.
	for i := 0; i < nNodes; i++ {
		if r := nodeVReg[i]; r != regNone && savedXMMIdx[r] < 0 {
			e.ir.SIMDClobFP = e.ir.SIMDClobFP.Add(t2.Reg(r))
		}
	}
	stepTmp := step8YMM
	if usesIdx && stepTmp == regNone {
		if cTmp0 != regNone {
			stepTmp = cTmp0
		} else if len(pool) > 0 {
			stepTmp = pool[0]
		} else {
			return -1
		}
	}

	origClobGP := e.ir.SIMDClobGP
	origClobFP := e.ir.SIMDClobFP
	// Mark all non-saved YMM registers as clobbered by SIMD.
	for i := 0; i < nNodes; i++ {
		if r := nodeVReg[i]; r != regNone && savedXMMIdx[r] < 0 {
			e.ir.SIMDClobFP = e.ir.SIMDClobFP.Add(t2.Reg(r))
		}
	}
	for _, r := range [...]Reg{0, scratch0, scratch1, cTmp0, cTmp1, negMaskReg, allOnesYMM, zeroYMM, step8YMM, stepTmp, accYMM[0], accYMM[1], delayYMM[0], delayYMM[1]} {
		if r != regNone && savedXMMIdx[r] < 0 {
			e.ir.SIMDClobFP = e.ir.SIMDClobFP.Add(t2.Reg(r))
		}
	}

	a := e.f.a
	savedAsmLen := a.Len()
	abortEmit := func() int {
		a.B = a.B[:savedAsmLen]
		e.ir.SIMDClobGP = origClobGP
		e.ir.SIMDClobFP = origClobFP
		return -1
	}
	var earlyBailPatches [16]int
	nEarlyBail := 0
	addEarlyBail := func(j int) {
		earlyBailPatches[nEarlyBail] = j
		nEarlyBail++
	}
	var bailPatches [96]int
	nBail := 0
	addBail := func(j int) {
		bailPatches[nBail] = j
		nBail++
	}

	// Step 1: Compute maxVecIters = remIters - 1 in EAX (leaves >= 1 scalar iter).
	// Emitted BEFORE Push(savedRegs) so small runtime trip counts bail directly
	// to the scalar loop with zero push/pop overhead.
	condStep := plan.ivs[plan.condIV].step
	absCondStep := condStep
	if absCondStep < 0 {
		absCondStep = -absCondStep
	}
	if limIsConst {
		if limConst == 0 {
			a.XorSelf32(RAX)
		} else {
			a.MovImm32(RAX, int32(limConst))
		}
	} else {
		a.MovRegReg32(RAX, limReg)
	}
	exitBlk := uint16(railIRNoBlock)
	canSkipTail := false
	if !plan.twoBlock && !plan.preIncCond && (absCondStep == 1 || plan.cmpOp == irI32Ne) {
		okPhis := make([]uint16, 0, plan.nIVs+plan.nAccs+plan.nDelays)
		for k := 0; k < plan.nIVs; k++ {
			okPhis = append(okPhis, plan.ivs[k].phiID)
		}
		for ai := 0; ai < plan.nAccs; ai++ {
			okPhis = append(okPhis, plan.accPhiIDs[ai])
		}
		for di := 0; di < plan.nDelays; di++ {
			okPhis = append(okPhis, plan.delayPhiIDs[di])
		}
		if eb, okE := e.canSkipScalarTail(hdrID, plan.condBlk, plan.loopBlks[:plan.nLoopBlks], okPhis); okE {
			exitBlk, canSkipTail = eb, true
		}
	}
	leaveOne := !plan.twoBlock && !plan.preIncCond && !canSkipTail
	if condStep < 0 {
		a.MovRegReg32(RDX, RAX)
		a.MovRegReg32(RAX, condReg)
		if plan.cmpOp == irI32GtS {
			a.AluRR(0x39, RAX, RDX, false)
			addEarlyBail(a.JccPlaceholder(condLE))
			a.AluRR(0x29, RAX, RDX, false)
		} else if plan.cmpOp == irI32Ne {
			a.AluRR(0x29, RAX, RDX, false)
			addEarlyBail(a.JccPlaceholder(condE))
		} else {
			a.AluRR(0x29, RAX, RDX, false)
			addEarlyBail(a.JccPlaceholder(condBE))
		}
	} else if plan.cmpOp == irI32LtS {
		a.AluRR(0x39, RAX, condReg, false)
		addEarlyBail(a.JccPlaceholder(condLE))
		a.AluRR(0x29, RAX, condReg, false)
	} else if plan.cmpOp == irI32Ne {
		a.AluRR(0x29, RAX, condReg, false)
		addEarlyBail(a.JccPlaceholder(condE))
	} else if !plan.twoBlock && !plan.preIncCond {
		// Bottom-tested unsigned `ivNext <u lim` where ivNext = iv + condStep:
		// compute firstNext = condReg + condStep (32-bit wrap), so loops starting
		// at condReg = -1 (e.g. Nim's pre-incremented counter) work without bailing.
		// lim - firstNext is remIters - 1 (already leaves >= 1 scalar iteration);
		// when canSkipTail is true (condStep == 1), add 1 (bailing on u32 overflow)
		// to get exact remIters.
		a.MovRegReg32(RDX, condReg)
		a.AluRI(0, RDX, int32(condStep), false)
		a.AluRR(0x29, RAX, RDX, false)
		addEarlyBail(a.JccPlaceholder(condBE))
		if canSkipTail && condStep == 1 {
			a.AluRI(0, RAX, 1, false)
			addEarlyBail(a.JccPlaceholder(condB))
		}
		leaveOne = false
	} else {
		a.AluRR(0x29, RAX, condReg, false)
		addEarlyBail(a.JccPlaceholder(condBE))
	}
	if absCondStep == 1 {
		if leaveOne {
			a.AluRI(5, RAX, 1, false)
			addEarlyBail(a.JccPlaceholder(condB))
		}
	} else if absCondStep&(absCondStep-1) == 0 {
		if plan.cmpOp == irI32Ne {
			a.TestImm(RAX, uint32(absCondStep-1), false)
			addEarlyBail(a.JccPlaceholder(condNE))
		}
		if leaveOne {
			a.AluRI(5, RAX, 1, false)
			addEarlyBail(a.JccPlaceholder(condB))
		}
		a.ShiftImm(5, RAX, byte(bits.TrailingZeros64(uint64(absCondStep))), false)
	} else {
		if plan.cmpOp == irI32Ne {
			a.Push(RCX)
			a.MovImm32(RCX, int32(absCondStep))
			a.XorSelf32(RDX)
			a.Div(RCX, false)
			a.Pop(RCX)
			a.TestSelf(RDX, false)
			addEarlyBail(a.JccPlaceholder(condNE))
			if leaveOne {
				a.AluRI(5, RAX, 1, false)
				addEarlyBail(a.JccPlaceholder(condB))
			}
		} else {
			if leaveOne {
				a.AluRI(5, RAX, 1, false)
				addEarlyBail(a.JccPlaceholder(condB))
			}
			a.Push(RCX)
			a.MovImm32(RCX, int32(absCondStep))
			a.XorSelf32(RDX)
			a.Div(RCX, false)
			a.Pop(RCX)
		}
	}

	// Step 2: Convert EAX (maxVecIters) to kBytes (multiple of 32, >= 32).
	elemShift := byte(2)
	if plan.elemSz == 8 {
		elemShift = 3
	}
	preUnrollShift := byte(0)
	if plan.preUnroll == 2 {
		preUnrollShift = 1
	} else if plan.preUnroll == 4 {
		preUnrollShift = 2
	}
	bytesShift := elemShift + preUnrollShift
	scalarItersPer32 := int32(32) >> bytesShift
	ovfMask := ^uint32(0) << (32 - bytesShift)
	a.AluRI(7, RAX, scalarItersPer32, false)
	addEarlyBail(a.JccPlaceholder(condB))
	if scalarItersPer32 > 1 {
		a.AluRI(4, RAX, -scalarItersPer32, false)
	}
	a.TestImm(RAX, ovfMask, false)
	addEarlyBail(a.JccPlaceholder(condNE))
	a.ShiftImm(4, RAX, bytesShift, false)

	for i := 0; i < nSaved; i++ {
		a.Push(savedRegs[i])
	}

	// Step 3: Compute 32-bit Wasm linear addresses & check 32-bit no-wrap for every src/dst.
	srcElemShift := func(sz int64) byte {
		switch sz {
		case 1:
			return 0
		case 2:
			return 1
		case 8:
			return 3
		default:
			return 2
		}
	}
	var srcMasked [32]bool
	for i := 0; i < nNodes; i++ {
		if nodes[i].kind == mapLoadMasked && nodes[i].srcIdx >= 0 && int(nodes[i].srcIdx) < len(srcMasked) {
			srcMasked[nodes[i].srcIdx] = true
		}
	}
	checkWrapSrc := func(pr Reg, srcSh byte) {
		checkMemBound := func(extraPopRAX bool) {
			tmp := RDX
			if pr == RDX {
				tmp = RCX
			}
			a.Push(tmp)
			a.Load64(tmp, RBX, -int32(bdCurBytes))
			a.Cmp64(pr, tmp)
			jOOB := a.JccPlaceholder(condA)
			a.Pop(tmp)
			jInBounds := a.JmpPlaceholder()
			a.PatchRel32(jOOB, a.Len())
			a.Pop(tmp)
			if extraPopRAX {
				a.Pop(RAX)
			}
			addBail(a.JmpPlaceholder())
			a.PatchRel32(jInBounds, a.Len())
		}
		if srcSh == elemShift {
			a.AluRR(0x01, pr, RAX, false)
			addBail(a.JccPlaceholder(condB))
			checkMemBound(false)
			a.AluRR(0x29, pr, RAX, false)
		} else {
			a.Push(RAX)
			a.ShiftImm(5, RAX, elemShift-srcSh, false)
			a.AluRR(0x01, pr, RAX, false)
			jWrap := a.JccPlaceholder(condB)
			checkMemBound(true)
			a.AluRR(0x29, pr, RAX, false)
			a.Pop(RAX)
			jDone := a.JmpPlaceholder()
			a.PatchRel32(jWrap, a.Len())
			a.Pop(RAX)
			addBail(a.JmpPlaceholder())
			a.PatchRel32(jDone, a.Len())
		}
	}
	for s := 0; s < nSrcs; s++ {
		srcSh := srcElemShift(srcs[s].elemSz)
		if srcs[s].sharedIdx >= 0 {
			pr := srcs[s].ptrReg
			if srcs[s].relDisp > 0 {
				a.AluRI(0, pr, srcs[s].relDisp, false)
				addBail(a.JccPlaceholder(condB))
				checkWrapSrc(pr, srcSh)
				a.AluRI(5, pr, srcs[s].relDisp, false)
			} else if srcs[s].relDisp < 0 {
				a.AluRI(5, pr, -srcs[s].relDisp, false)
				addBail(a.JccPlaceholder(condB))
				checkWrapSrc(pr, srcSh)
				a.AluRI(0, pr, -srcs[s].relDisp, false)
			} else if srcMasked[s] {
				checkWrapSrc(pr, srcSh)
			}
			continue
		}
		pr := srcs[s].ptrReg
		sIV := plan.ivs[srcs[s].ivIdx]
		a.MovRegReg32(pr, ivRegs[srcs[s].ivIdx])
		if sIV.step == plan.preUnroll && srcSh > 0 {
			ovfMaskSrc := ^uint32(0) << (32 - srcSh)
			a.TestImm(pr, ovfMaskSrc, false)
			addBail(a.JccPlaceholder(condNE))
			a.ShiftImm(4, pr, srcSh, false)
		}
		if srcs[s].baseReg != regNone {
			a.AluRR(0x01, pr, srcs[s].baseReg, false)
		}
		if srcs[s].addConst != 0 {
			a.AluRI(0, pr, int32(srcs[s].addConst), false)
		}
		if srcs[s].memOff != 0 {
			a.AluRI(0, pr, int32(srcs[s].memOff), false)
			addBail(a.JccPlaceholder(condB))
		}
		checkWrapSrc(pr, srcSh)
	}

	// Step 4: Vector dependence check between each dst store and every other src/dst:
	// - Store vs Store (different stores): require full disjointness |addrA - addrB| >= kBytes.
	// - Store vs Load (all loads execute before stores in each 32B/iter forward vector):
	//   safe iff addrLoad >= addrStore (WAR: never overwritten by earlier iters)
	//   OR addrStore - addrLoad >= 32 (RAW: dependence distance >= 1 vector width).
	isStoreSrc := func(s int) bool {
		for sj := 0; sj < plan.nStores; sj++ {
			if int(dstSrcIdx[sj]) == s {
				return true
			}
		}
		return false
	}
	for si := 0; si < plan.nStores; si++ {
		di := int(dstSrcIdx[si])
		for s := 0; s < nSrcs; s++ {
			if s == di {
				continue
			}
			bothStores := isStoreSrc(s)
			if srcs[s].ptrReg == srcs[di].ptrReg {
				// Shared pointer register: signed distance = relDisp_s - relDisp_di.
				signedDiff := int64(srcs[s].relDisp) - int64(srcs[di].relDisp)
				vecBytes := int64(32) >> (elemShift - srcElemShift(srcs[di].elemSz))
				if !bothStores && plan.nStores == 1 {
					if hasPostStoreLoad[si][s] {
						if signedDiff >= srcs[di].elemSz || signedDiff <= -vecBytes {
							continue
						}
						return abortEmit()
					}
					if signedDiff >= 0 || signedDiff <= -vecBytes {
						continue
					}
					// True intra-vector RAW dependence (-vecBytes < signedDiff < 0): cannot vectorize.
					return abortEmit()
				}
				diff := signedDiff
				if diff < 0 {
					diff = -diff
				}
				if diff == 0 {
					// Two distinct stores (or a cross-store load) at the exact same address:
					// cannot safely reorder loads before stores.
					return abortEmit()
				}
				if diff < 0x7FFF_FFFF {
					a.AluRI(7, RAX, int32(diff), false)
					addBail(a.JccPlaceholder(condA))
				}
				continue
			}
			// Different pointer registers (32-bit zero-extended in 64-bit regs).
			sr, dr := srcs[s].ptrReg, srcs[di].ptrReg
			sDisp, dDisp := srcs[s].relDisp, srcs[di].relDisp
			if sDisp != 0 {
				a.AluRI(0, sr, sDisp, true)
			}
			if dDisp != 0 {
				a.AluRI(0, dr, dDisp, true)
			}
			if !bothStores && plan.nStores == 1 && srcs[s].elemSz == srcs[di].elemSz && !hasPostStoreLoad[si][s] {
				// Safe iff sr >= dr (WAR) OR dr - sr >= vecBytes (RAW distance >= 1 vector).
				vecBytes := int32(32) >> (elemShift - srcElemShift(srcs[di].elemSz))
				a.Cmp64(sr, dr)
				okGE := a.JccPlaceholder(condAE)
				a.Push(RAX)
				a.MovReg64(RAX, dr)
				a.AluRR(0x29, RAX, sr, true)
				a.AluRI(7, RAX, vecBytes, true)
				a.Pop(RAX)
				okDist := a.JccPlaceholder(condAE)
				if sDisp != 0 {
					a.AluRI(5, sr, sDisp, true)
				}
				if dDisp != 0 {
					a.AluRI(5, dr, dDisp, true)
				}
				addBail(a.JmpPlaceholder())
				a.PatchRel32(okGE, a.Len())
				a.PatchRel32(okDist, a.Len())
				if sDisp != 0 {
					a.AluRI(5, sr, sDisp, true)
				}
				if dDisp != 0 {
					a.AluRI(5, dr, dDisp, true)
				}
				continue
			}
			okEq := -1
			if !bothStores && plan.nStores == 1 && srcs[s].elemSz == srcs[di].elemSz && !hasPostStoreLoad[si][s] {
				a.Cmp64(sr, dr)
				okEq = a.JccPlaceholder(condE)
			}
			a.Push(RAX)
			a.Add64(RAX, sr)
			a.Cmp64(RAX, dr)
			a.Pop(RAX)
			ok1 := a.JccPlaceholder(condBE)
			a.Push(RAX)
			a.Add64(RAX, dr)
			a.Cmp64(RAX, sr)
			a.Pop(RAX)
			ok2 := a.JccPlaceholder(condBE)
			if sDisp != 0 {
				a.AluRI(5, sr, sDisp, true)
			}
			if dDisp != 0 {
				a.AluRI(5, dr, dDisp, true)
			}
			addBail(a.JmpPlaceholder())
			doneS := a.Len()
			if okEq >= 0 {
				a.PatchRel32(okEq, doneS)
			}
			a.PatchRel32(ok1, doneS)
			a.PatchRel32(ok2, doneS)
			if sDisp != 0 {
				a.AluRI(5, sr, sDisp, true)
			}
			if dDisp != 0 {
				a.AluRI(5, dr, dDisp, true)
			}
		}
	}

	// Step 4b: Verify all cold trap-exit bounds checks hold across the entire
	// vectorized range [iv_0 .. iv_0 + (maxVecIters-1)*step]. On any failure or
	// potential alias between a loaded length header and a store stream, bail to
	// the exact scalar loop.
	for gi := 0; gi < plan.nTrapGuards; gi++ {
		tg := plan.trapGuards[gi]
		ivReg := ivRegs[tg.ivIdx]
		step := plan.ivs[tg.ivIdx].step
		// Compute bound in guardTmp0.
		if tg.boundNode == railIRNoVal {
			if tg.addOff == 0 {
				a.XorSelf32(guardTmp0)
			} else {
				a.MovImm32(guardTmp0, int32(tg.addOff))
			}
		} else if e.ir.Nodes[tg.boundNode].Op.IsConst() {
			c := uint32(e.ir.Nodes[tg.boundNode].Imm64)
			if c == 0 {
				a.XorSelf32(guardTmp0)
			} else {
				a.MovImm32(guardTmp0, int32(c))
			}
		} else if guardBoundRegs[gi] != regNone {
			a.MovRegReg32(guardTmp0, guardBoundRegs[gi])
		} else {
			a.Load32(guardTmp0, RSP, e.spillOff(e.ir.Nodes[tg.boundNode].HomeSlot)+int32(8*nSaved))
		}
		if tg.fromLoad {
			if tg.boundNode != railIRNoVal && tg.addOff != 0 {
				a.AluRI(0, guardTmp0, int32(tg.addOff), false)
			}
			if tg.memOff != 0 {
				a.AluRI(0, guardTmp0, int32(tg.memOff), false)
				addBail(a.JccPlaceholder(condB))
			}
			// Ensure [guardTmp0, guardTmp0+4) does not overflow 32-bit and is within Wasm memory.
			a.AluRI(7, guardTmp0, -4, false) // cmp guardTmp0, 0xFFFFFFFC
			addBail(a.JccPlaceholder(condA))
			a.LeaDisp(guardTmp1, guardTmp0, 4)
			a.AluRM(0x3B, guardTmp1, RBX, -int32(bdCurBytes), true)
			addBail(a.JccPlaceholder(condA))
			// Check disjointness from every store stream [dr, dr+RAX).
			for si := 0; si < plan.nStores; si++ {
				di := int(dstSrcIdx[si])
				dr := srcs[di].ptrReg
				dDisp := srcs[di].relDisp
				if dDisp != 0 {
					a.AluRI(0, dr, dDisp, true)
				}
				a.Cmp64(guardTmp0, dr)
				geLbl := a.JccPlaceholder(condAE)
				// guardTmp0 < dr: disjoint iff guardTmp0 + 4 <= dr.
				a.AluRI(0, guardTmp0, 4, true)
				a.Cmp64(guardTmp0, dr)
				okBefore := a.JccPlaceholder(condBE)
				if dDisp != 0 {
					a.AluRI(5, dr, dDisp, true)
				}
				addBail(a.JmpPlaceholder())
				a.PatchRel32(okBefore, a.Len())
				a.AluRI(5, guardTmp0, 4, true)
				doneBefore := a.JmpPlaceholder()
				a.PatchRel32(geLbl, a.Len())
				// guardTmp0 >= dr: disjoint iff guardTmp0 - dr >= RAX.
				a.AluRR(0x29, guardTmp0, dr, true)
				a.Cmp64(guardTmp0, RAX)
				okAfter := a.JccPlaceholder(condAE)
				if dDisp != 0 {
					a.AluRI(5, dr, dDisp, true)
				}
				addBail(a.JmpPlaceholder())
				a.PatchRel32(okAfter, a.Len())
				a.Add64(guardTmp0, dr)
				a.PatchRel32(doneBefore, a.Len())
				if dDisp != 0 {
					a.AluRI(5, dr, dDisp, true)
				}
			}
			// Load array length header: guardTmp0 = *(uint32*)(RBX + guardTmp0).
			a.Add64(guardTmp0, RBX)
			a.Load32(guardTmp0, guardTmp0, 0)
			if tg.shrShift != 0 {
				a.ShiftImm(5, guardTmp0, tg.shrShift, false)
			}
			if tg.subConst != 0 {
				a.AluRI(5, guardTmp0, tg.subConst, false)
			}
		}
		// Compute lastIV = ivReg + (maxVecIters - 1) * step in guardTmp1.
		a.MovRegReg32(guardTmp1, RAX)
		a.ShiftImm(5, guardTmp1, bytesShift, false) // maxVecIters
		a.AluRI(5, guardTmp1, 1, false)             // maxVecIters - 1
		if step != 1 {
			maxSpan := uint32(0x7FFFFFFF / uint64(step))
			a.AluRI(7, guardTmp1, int32(maxSpan), false)
			addBail(a.JccPlaceholder(condA))
			a.ImulRRI(guardTmp1, guardTmp1, int32(step), false)
		} else {
			// Ensure span <= 0x7FFFFFFF for signed monotonicity check.
			a.TestImm(guardTmp1, 0x80000000, false)
			addBail(a.JccPlaceholder(condNE))
		}
		a.AluRR(0x01, guardTmp1, ivReg, false) // lastIV = ivReg + span
		if tg.isSigned {
			// Since 0 <= span <= 0x7FFFFFFF, no signed wrap iff lastIV >=s ivReg.
			a.AluRR(0x39, guardTmp1, ivReg, false)
			addBail(a.JccPlaceholder(condL))
			a.AluRR(0x39, guardTmp1, guardTmp0, false)
			if tg.isLe {
				addBail(a.JccPlaceholder(condG))
			} else {
				addBail(a.JccPlaceholder(condGE))
			}
		} else {
			// No unsigned wrap iff lastIV >=u ivReg.
			a.AluRR(0x39, guardTmp1, ivReg, false)
			addBail(a.JccPlaceholder(condB))
			a.AluRR(0x39, guardTmp1, guardTmp0, false)
			if tg.isLe {
				addBail(a.JccPlaceholder(condA))
			} else {
				addBail(a.JccPlaceholder(condAE))
			}
		}
	}

	// Step 5: Save any borrowed XMM registers (all bail checks have passed!), then
	// load scalar constants/invariants into XMM low lanes FIRST (clean upper YMMs -> zero AVX-SSE stalls!),
	// then splat to 256-bit YMM and initialize masks/idxVec with pure VEX instructions.
	savedXMMBytes := int32(nSavedXMM * 16)
	if savedXMMBytes > 0 {
		a.AluRI(5, RSP, savedXMMBytes, true)
		for i := 0; i < nSavedXMM; i++ {
			a.VMovdquStoreDisp(RSP, int32(i*16), savedXMMs[i])
		}
	}
	a.Push(RAX)
	if hasNeg {
		if plan.elemTyp == mtF32 {
			a.MovImm32(RAX, -0x8000_0000)
			a.VMovGprToXmm(negMaskReg, RAX, false)
		} else {
			a.MovImm64(RAX, 0x8000_0000_0000_0000)
			a.VMovGprToXmm(negMaskReg, RAX, true)
		}
	}
	if usesIdx {
		for r := 0; r < nIdxNodes; r++ {
			ivk := int(nodes[idxNodeIdxs[r]].srcIdx)
			a.VMovGprToXmm(nodeVReg[idxNodeIdxs[r]], ivRegs[ivk], false)
		}
	}
	for i := 0; i < nNodes; i++ {
		vd := nodeVReg[i]
		if vd == regNone {
			continue
		}
		if nodes[i].kind == mapConst {
			if plan.elemSz == 4 {
				if uint32(nodes[i].imm64) != 0 {
					a.MovImm32(RAX, int32(uint32(nodes[i].imm64)))
					a.VMovGprToXmm(vd, RAX, false)
				}
			} else if nodes[i].imm64 != 0 {
				a.MovImm64(RAX, nodes[i].imm64)
				a.VMovGprToXmm(vd, RAX, true)
			}
		} else if nodes[i].kind == mapInv {
			if !plan.elemTyp.isFloat() {
				if nodes[i].invReg != regNone {
					a.VMovGprToXmm(vd, nodes[i].invReg, false)
				} else {
					extraOff := int32(8+8*nSaved) + savedXMMBytes
					a.Load32(RAX, RSP, nodes[i].invOff+extraOff)
					a.VMovGprToXmm(vd, RAX, false)
				}
			} else if nodes[i].invReg == regNone {
				extraOff := int32(8+8*nSaved) + savedXMMBytes
				if plan.elemSz == 4 {
					a.Load32(RAX, RSP, nodes[i].invOff+extraOff)
					a.VMovGprToXmm(vd, RAX, false)
				} else {
					a.Load64(RAX, RSP, nodes[i].invOff+extraOff)
					a.VMovGprToXmm(vd, RAX, true)
				}
			} else if si := savedXMMIdx[nodes[i].invReg]; si >= 0 {
				// Read original scalar invariant from saved XMM slot so overwrite order cannot clobber it.
				savedOff := int32(8) + int32(si)*16
				if plan.elemSz == 4 {
					a.Load32(RAX, RSP, savedOff)
					a.VMovGprToXmm(vd, RAX, false)
				} else {
					a.Load64(RAX, RSP, savedOff)
					a.VMovGprToXmm(vd, RAX, true)
				}
			}
		}
	}
	a.Pop(RAX)

	// Now splat all hoisted values to 256-bit YMM using pure VEX instructions!
	if hasNeg {
		if plan.elemTyp == mtF32 {
			a.YPbroadcastd(negMaskReg, negMaskReg)
		} else {
			a.YPbroadcastq(negMaskReg, negMaskReg)
		}
	}
	if allOnesYMM != regNone {
		a.YPcmpeqd(allOnesYMM, allOnesYMM, allOnesYMM)
	}
	if zeroYMM != regNone {
		a.YPxor(zeroYMM, zeroYMM, zeroYMM)
	}
	for i := 0; i < nNodes; i++ {
		vd := nodeVReg[i]
		if vd == regNone {
			continue
		}
		if nodes[i].kind == mapConst {
			if (plan.elemSz == 4 && uint32(nodes[i].imm64) == 0) || (plan.elemSz == 8 && nodes[i].imm64 == 0) {
				a.YPxor(vd, vd, vd)
			} else if plan.elemSz == 4 {
				a.YPbroadcastd(vd, vd)
			} else {
				a.YPbroadcastq(vd, vd)
			}
		} else if nodes[i].kind == mapInv {
			src := vd
			if plan.elemTyp.isFloat() && nodes[i].invReg != regNone && savedXMMIdx[nodes[i].invReg] < 0 {
				src = nodes[i].invReg
			}
			if plan.elemTyp == mtI32 || plan.elemTyp == mtF32 {
				a.YPbroadcastd(vd, src)
			} else {
				a.YPbroadcastq(vd, src)
			}
		}
	}
	rampStepOf := func(ivk int) int64 {
		st := plan.ivs[ivk].step
		if plan.preUnroll > 1 {
			st /= plan.preUnroll
		}
		return st
	}
	if usesIdx {
		a.Push(RAX)
		needStackRamp := false
		for r := 0; r < nIdxNodes; r++ {
			st := rampStepOf(int(nodes[idxNodeIdxs[r]].srcIdx))
			if st != 1 && st != 2 && st != 4 && st != 8 && st != -1 {
				needStackRamp = true
				break
			}
		}
		if needStackRamp {
			a.AluRI(5, RSP, 32, true)
		}
		for r := 0; r < nIdxNodes; r++ {
			ivk := int(nodes[idxNodeIdxs[r]].srcIdx)
			rampStep := rampStepOf(ivk)
			iv := nodeVReg[idxNodeIdxs[r]]
			a.YPbroadcastd(iv, iv)
			switch rampStep {
			case 1, 2, 4, 8, -1:
				a.MovImm64(RAX, 0x0706050403020100)
				a.VMovGprToXmm(stepTmp, RAX, true)
				a.YPmovzxbd(stepTmp, stepTmp)
				switch rampStep {
				case 2:
					a.YPslldImm(stepTmp, stepTmp, 1)
				case 4:
					a.YPslldImm(stepTmp, stepTmp, 2)
				case 8:
					a.YPslldImm(stepTmp, stepTmp, 3)
				}
				if rampStep == -1 {
					a.YPsubd(iv, iv, stepTmp)
				} else {
					a.YPaddd(iv, iv, stepTmp)
				}
			default:
				st32 := uint64(uint32(rampStep))
				for q := 0; q < 4; q++ {
					lo := uint64(2*q) * st32
					hi := uint64(2*q+1) * st32
					a.MovImm64(RAX, (lo&0xFFFF_FFFF)|(hi<<32))
					a.StoreRsp64(int32(q*8), RAX)
				}
				a.YMovdquLoadDisp(stepTmp, RSP, 0)
				a.YPaddd(iv, iv, stepTmp)
			}
		}
		if nIdxNodes == 1 {
			ivk := int(nodes[idxNodeIdxs[0]].srcIdx)
			a.MovImm32(RAX, int32(8*rampStepOf(ivk)))
			a.VMovGprToXmm(step8YMM, RAX, false)
			a.YPbroadcastd(step8YMM, step8YMM)
		}
		if needStackRamp {
			a.AluRI(0, RSP, 32, true)
		}
		a.Pop(RAX)
	}

	// Step 5b: Materialize spilled constant/invariant broadcast pool on stack (4B/8B per entry).
	if poolBytes > 0 {
		a.Push(RAX)
		a.AluRI(5, RSP, poolBytes, true)
		if nIdxNodes > 1 {
			for r := 0; r < nIdxNodes; r++ {
				ivk := int(nodes[idxNodeIdxs[r]].srcIdx)
				a.MovImm32(RAX, int32(8*rampStepOf(ivk)))
				a.Store32(RSP, rampStepOff[r], RAX)
			}
		}
		for i := 0; i < nNodes; i++ {
			if spillSlot[i] < 0 {
				continue
			}
			off := int32(spillSlot[i]) * 8
			if nodes[i].kind == mapConst {
				if plan.elemSz == 4 {
					a.MovImm32(RAX, int32(uint32(nodes[i].imm64)))
					a.Store32(RSP, off, RAX)
				} else {
					a.MovImm64(RAX, nodes[i].imm64)
					a.StoreRsp64(off, RAX)
				}
			} else if nodes[i].kind == mapInv {
				if !plan.elemTyp.isFloat() {
					if nodes[i].invReg != regNone {
						a.Store32(RSP, off, nodes[i].invReg)
					} else {
						extraOff := poolBytes + int32(8+8*nSaved) + savedXMMBytes
						a.Load32(RAX, RSP, nodes[i].invOff+extraOff)
						a.Store32(RSP, off, RAX)
					}
				} else if nodes[i].invReg != regNone {
					if si := savedXMMIdx[nodes[i].invReg]; si >= 0 {
						savedOff := poolBytes + int32(8) + int32(si)*16
						if plan.elemTyp == mtF64 {
							a.LoadRsp64(RAX, savedOff)
							a.StoreRsp64(off, RAX)
						} else {
							a.Load32(RAX, RSP, savedOff)
							a.Store32(RSP, off, RAX)
						}
					} else {
						a.FStoreDisp(RSP, off, nodes[i].invReg, plan.elemTyp == mtF64)
					}
				} else {
					extraOff := poolBytes + int32(8+8*nSaved) + savedXMMBytes
					if plan.elemTyp == mtF64 {
						a.LoadRsp64(RAX, nodes[i].invOff+extraOff)
						a.StoreRsp64(off, RAX)
					} else {
						a.Load32(RAX, RSP, nodes[i].invOff+extraOff)
						a.Store32(RSP, off, RAX)
					}
				}
			}
		}
		a.LoadRsp64(RAX, poolBytes)
	}

	// Step 6: Advance all induction Phis past kIters (= kBytes >> bytesShift).
	needIterStep := false
	for k := 0; k < plan.nIVs; k++ {
		if plan.ivs[k].step == plan.elemSz*plan.preUnroll {
			a.AluRR(0x01, ivRegs[k], RAX, false)
		} else {
			needIterStep = true
		}
	}
	if needIterStep {
		a.ShiftImm(5, RAX, bytesShift, false)
		for k := 0; k < plan.nIVs; k++ {
			st := plan.ivs[k].step
			if st == plan.elemSz*plan.preUnroll {
				continue
			}
			if st == 1 {
				a.AluRR(0x01, ivRegs[k], RAX, false)
			} else {
				a.Push(RAX)
				a.ImulRRI(RAX, RAX, int32(st), false)
				a.AluRR(0x01, ivRegs[k], RAX, false)
				a.Pop(RAX)
			}
		}
		a.ShiftImm(4, RAX, bytesShift, false)
	}

	// Step 7: 32B/iter 256-bit AVX2 elementwise DAG loop!
	var isSpilledNow [124]bool
	getArg := func(arg int8, tmp Reg) Reg {
		if isSpilledNow[arg] {
			a.YMovdquLoadDisp(tmp, RSP, vecSpillBase+int32(vecSpillSlot[arg])*32)
			return tmp
		}
		if r := emitDstReg[arg]; r != regNone {
			return r
		}
		off := int32(spillSlot[arg]) * 8
		if plan.elemSz == 4 {
			a.YBroadcastDLoadDisp(tmp, RSP, off)
		} else {
			a.YBroadcastSDLoadDisp(tmp, RSP, off)
		}
		return tmp
	}
	isF64 := plan.elemTyp == mtF64
	for ai := 0; ai < plan.nAccs; ai++ {
		a.YPxor(accYMM[ai], accYMM[ai], accYMM[ai])
	}
	for di := 0; di < plan.nDelays; di++ {
		a.VMovGprToXmm(delayYMM[di], delayRegs[di], false)
		a.YPbroadcastd(delayYMM[di], delayYMM[di])
	}
	a.Align16()
	innerOff := a.Len()
	for i := 0; i < nNodes; i++ {
		if v := spillAt[i]; v >= 0 {
			a.YMovdquStoreDisp(RSP, vecSpillBase+int32(vecSpillSlot[v])*32, emitDstReg[v])
			isSpilledNow[v] = true
		}
		n := &nodes[i]
		vd := emitDstReg[i]
		switch n.kind {
		case mapConst, mapInv, mapIdx:
			continue
		case mapDelayShift:
			rCur := getArg(n.arg0, cTmp0)
			dY := delayYMM[n.shiftImm]
			a.YPerm2I128(scratch0, dY, rCur, 0x21)
			a.YPAlignr(vd, rCur, scratch0, 12)
		case mapLoad:
			s := &srcs[n.srcIdx]
			switch s.memSub {
			case irMemI8U:
				a.YPmovzxbdLoadIdx(vd, RBX, s.ptrReg, s.relDisp)
			case irMemI8S:
				a.YPmovsxbdLoadIdx(vd, RBX, s.ptrReg, s.relDisp)
			case irMemI16U:
				a.YPmovzxwdLoadIdx(vd, RBX, s.ptrReg, s.relDisp)
			case irMemI16S:
				a.YPmovsxwdLoadIdx(vd, RBX, s.ptrReg, s.relDisp)
			case irMemI32:
				if plan.elemTyp == mtF64 {
					a.YCvtdq2pdLoadIdx(vd, RBX, s.ptrReg, s.relDisp)
				} else if plan.elemTyp == mtF32 {
					a.YCvtdq2psLoadIdx(vd, RBX, s.ptrReg, s.relDisp)
				} else {
					a.YMovdquLoadIdx(vd, RBX, s.ptrReg, s.relDisp)
				}
			default:
				a.YMovdquLoadIdx(vd, RBX, s.ptrReg, s.relDisp)
			}
		case mapLoadMasked:
			s := &srcs[n.srcIdx]
			rm := getArg(n.arg0, cTmp0)
			if rm == vd {
				loadTmp := cTmp1
				if loadTmp == regNone || loadTmp == rm {
					loadTmp = scratch0
				}
				if loadTmp != regNone && loadTmp != rm {
					a.YMovdquLoadIdx(loadTmp, RBX, s.ptrReg, s.relDisp)
					a.YPand(vd, loadTmp, rm)
				} else {
					a.YPMaskMovDLoadIdx(vd, rm, RBX, s.ptrReg, s.relDisp)
				}
			} else {
				a.YMovdquLoadIdx(vd, RBX, s.ptrReg, s.relDisp)
				a.YPand(vd, vd, rm)
			}
		case mapAdd:
			r0, r1 := getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1)
			if plan.elemTyp == mtI32 {
				a.YPaddd(vd, r0, r1)
			} else {
				a.YFPackedAdd(vd, r0, r1, isF64)
			}
		case mapSub:
			r0, r1 := getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1)
			if plan.elemTyp == mtI32 {
				a.YPsubd(vd, r0, r1)
			} else {
				a.YFPackedSub(vd, r0, r1, isF64)
			}
		case mapMul:
			r0, r1 := getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1)
			if plan.elemTyp == mtI32 {
				a.YPmulld(vd, r0, r1)
			} else {
				a.YFPackedMul(vd, r0, r1, isF64)
			}
		case mapDiv:
			a.YFPackedDiv(vd, getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1), isF64)
		case mapNeg:
			a.YPxor(vd, getArg(n.arg0, cTmp0), negMaskReg)
		case mapAbs:
			a.YPandn(vd, negMaskReg, getArg(n.arg0, cTmp0))
		case mapSqrt:
			a.YFPackedSqrt(vd, getArg(n.arg0, cTmp0), isF64)
		case mapRound:
			a.YFRoundPacked(vd, getArg(n.arg0, cTmp0), isF64, n.shiftImm)
		case mapFCmp:
			a.YFCmpPacked(vd, getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1), isF64, n.shiftImm)
		case mapAnd:
			a.YPand(vd, getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1))
		case mapAndNot:
			a.YPandn(vd, getArg(n.arg1, cTmp1), getArg(n.arg0, cTmp0))
		case mapOr:
			a.YPor(vd, getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1))
		case mapXor:
			a.YPxor(vd, getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1))
		case mapShlImm:
			a.YPslldImm(vd, getArg(n.arg0, cTmp0), n.shiftImm)
		case mapShrUImm:
			a.YPsrldImm(vd, getArg(n.arg0, cTmp0), n.shiftImm)
		case mapShrSImm:
			a.YPsradImm(vd, getArg(n.arg0, cTmp0), n.shiftImm)
		case mapUmulh:
			r0, r1 := getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1)
			a.YPmuludq(scratch0, r0, r1)
			a.YPsrlqImm(scratch0, scratch0, 32)
			a.YPsrlqImm(scratch1, r0, 32)
			a.YPmuludq(scratch1, scratch1, r1)
			a.YPblendd(vd, scratch0, scratch1, 0xAA)
			if n.shiftImm > 0 {
				a.YPsrldImm(vd, vd, n.shiftImm)
			}
		case mapSmulh:
			r0, r1 := getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1)
			a.YPmuldq(scratch0, r0, r1)
			a.YPsrlqImm(scratch0, scratch0, 32)
			a.YPsrlqImm(scratch1, r0, 32)
			a.YPmuldq(scratch1, scratch1, r1)
			a.YPblendd(vd, scratch0, scratch1, 0xAA)
			if n.shiftImm > 0 {
				a.YPsradImm(vd, vd, n.shiftImm)
			}
		case mapDivSPow2:
			r0 := getArg(n.arg0, cTmp0)
			sh := n.shiftImm
			a.YPsradImm(scratch0, r0, 31)
			a.YPsrldImm(scratch0, scratch0, 32-sh)
			a.YPaddd(scratch0, r0, scratch0)
			a.YPsradImm(vd, scratch0, sh)
		case mapRemSPow2:
			r0 := getArg(n.arg0, cTmp0)
			sh := n.shiftImm
			a.YPsradImm(scratch0, r0, 31)
			a.YPsrldImm(scratch0, scratch0, 32-sh)
			a.YPaddd(scratch0, r0, scratch0)
			a.YPsradImm(scratch0, scratch0, sh)
			a.YPslldImm(scratch0, scratch0, sh)
			a.YPsubd(vd, r0, scratch0)
		case mapDivSConst, mapRemSConst:
			r0, rMag := getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1)
			sh := n.shiftImm & 0x7F
			addN := (n.shiftImm & 0x80) != 0
			a.YPmuldq(scratch0, r0, rMag)
			a.YPsrlqImm(scratch0, scratch0, 32)
			a.YPsrlqImm(scratch1, r0, 32)
			a.YPmuldq(scratch1, scratch1, rMag)
			a.YPblendd(scratch0, scratch0, scratch1, 0xAA)
			if addN {
				a.YPaddd(scratch0, scratch0, r0)
			}
			if sh > 0 {
				a.YPsradImm(scratch0, scratch0, sh)
			}
			a.YPsrldImm(scratch1, scratch0, 31)
			if n.kind == mapDivSConst {
				a.YPaddd(vd, scratch0, scratch1)
			} else {
				a.YPaddd(scratch0, scratch0, scratch1)
				a.YPmulld(scratch1, scratch0, getArg(n.arg2, cTmp1))
				a.YPsubd(vd, r0, scratch1)
			}
		case mapDivUConst, mapRemUConst:
			r0, rMag := getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1)
			sh := n.shiftImm & 0x7F
			addN := (n.shiftImm & 0x80) != 0
			a.YPmuludq(scratch0, r0, rMag)
			a.YPsrlqImm(scratch0, scratch0, 32)
			a.YPsrlqImm(scratch1, r0, 32)
			a.YPmuludq(scratch1, scratch1, rMag)
			a.YPblendd(scratch0, scratch0, scratch1, 0xAA)
			if addN {
				a.YPsubd(scratch1, r0, scratch0)
				a.YPsrldImm(scratch1, scratch1, 1)
				a.YPaddd(scratch0, scratch0, scratch1)
			}
			if n.kind == mapDivUConst {
				if sh > 0 {
					a.YPsrldImm(vd, scratch0, sh)
				} else {
					a.YMovdqu(vd, scratch0)
				}
			} else {
				if sh > 0 {
					a.YPsrldImm(scratch0, scratch0, sh)
				}
				a.YPmulld(scratch1, scratch0, getArg(n.arg2, cTmp1))
				a.YPsubd(vd, r0, scratch1)
			}
		case mapEq:
			a.YPcmpeqd(vd, getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1))
		case mapNe:
			a.YPcmpeqd(vd, getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1))
			if allOnesYMM != regNone {
				a.YPxor(vd, vd, allOnesYMM)
			} else {
				a.YPcmpeqd(cTmp1, cTmp1, cTmp1)
				a.YPxor(vd, vd, cTmp1)
			}
		case mapGtS:
			a.YPcmpgtd(vd, getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1))
		case mapLtS:
			a.YPcmpgtd(vd, getArg(n.arg1, cTmp1), getArg(n.arg0, cTmp0))
		case mapLeS:
			a.YPcmpgtd(vd, getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1))
			if allOnesYMM != regNone {
				a.YPxor(vd, vd, allOnesYMM)
			} else {
				a.YPcmpeqd(cTmp1, cTmp1, cTmp1)
				a.YPxor(vd, vd, cTmp1)
			}
		case mapGeS:
			a.YPcmpgtd(vd, getArg(n.arg1, cTmp1), getArg(n.arg0, cTmp0))
			if allOnesYMM != regNone {
				a.YPxor(vd, vd, allOnesYMM)
			} else {
				a.YPcmpeqd(cTmp1, cTmp1, cTmp1)
				a.YPxor(vd, vd, cTmp1)
			}
		case mapLtU:
			r0, r1 := getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1)
			a.YPmaxud(scratch0, r0, r1)
			a.YPcmpeqd(vd, scratch0, r0)
			if allOnesYMM != regNone {
				a.YPxor(vd, vd, allOnesYMM)
			} else {
				a.YPcmpeqd(cTmp1, cTmp1, cTmp1)
				a.YPxor(vd, vd, cTmp1)
			}
		case mapLeU:
			r0, r1 := getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1)
			a.YPminud(scratch0, r0, r1)
			a.YPcmpeqd(vd, scratch0, r0)
		case mapGtU:
			r0, r1 := getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1)
			a.YPminud(scratch0, r0, r1)
			a.YPcmpeqd(vd, scratch0, r0)
			if allOnesYMM != regNone {
				a.YPxor(vd, vd, allOnesYMM)
			} else {
				a.YPcmpeqd(cTmp1, cTmp1, cTmp1)
				a.YPxor(vd, vd, cTmp1)
			}
		case mapGeU:
			r0, r1 := getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1)
			a.YPmaxud(scratch0, r0, r1)
			a.YPcmpeqd(vd, scratch0, r0)
		case mapEqz:
			r0 := getArg(n.arg0, cTmp0)
			if nodes[n.arg0].isMask {
				if allOnesYMM != regNone {
					a.YPxor(vd, r0, allOnesYMM)
				} else {
					a.YPcmpeqd(cTmp1, cTmp1, cTmp1)
					a.YPxor(vd, r0, cTmp1)
				}
			} else {
				if zeroYMM != regNone {
					a.YPcmpeqd(vd, r0, zeroYMM)
				} else {
					a.YPxor(cTmp1, cTmp1, cTmp1)
					a.YPcmpeqd(vd, r0, cTmp1)
				}
			}
		case mapMaskToBool:
			a.YPsrldImm(vd, getArg(n.arg0, cTmp0), 31)
		case mapBoolToMask:
			r0 := getArg(n.arg0, cTmp0)
			if zeroYMM != regNone {
				a.YPcmpeqd(vd, r0, zeroYMM)
			} else {
				a.YPxor(cTmp1, cTmp1, cTmp1)
				a.YPcmpeqd(vd, r0, cTmp1)
			}
			if allOnesYMM != regNone {
				a.YPxor(vd, vd, allOnesYMM)
			} else {
				a.YPcmpeqd(cTmp1, cTmp1, cTmp1)
				a.YPxor(vd, vd, cTmp1)
			}
		case mapSelect:
			if !isSpilledNow[n.arg1] && emitDstReg[n.arg1] != regNone {
				rF := emitDstReg[n.arg1]
				rT, rM := getArg(n.arg0, cTmp0), getArg(n.arg2, cTmp1)
				a.YPblendvb(vd, rF, rT, rM)
			} else if !isSpilledNow[n.arg2] && emitDstReg[n.arg2] != regNone {
				rM := emitDstReg[n.arg2]
				rT, rF := getArg(n.arg0, cTmp0), getArg(n.arg1, cTmp1)
				a.YPblendvb(vd, rF, rT, rM)
			} else {
				rM := getArg(n.arg2, cTmp1)
				rT := getArg(n.arg0, cTmp0)
				rF := getArg(n.arg1, scratch0)
				a.YPblendvb(vd, rF, rT, rM)
			}
		}
	}
	for si := 0; si < plan.nStores; si++ {
		ds := &srcs[dstSrcIdx[si]]
		v := getArg(rootIdx[si], cTmp0)
		switch ds.memSub {
		case irMemI8U:
			a.YPslldImm(scratch0, v, 24)
			a.YPsrldImm(scratch0, scratch0, 24)
			a.YExtractI128(scratch1, scratch0, 1)
			a.VPackusdw(scratch0, scratch0, scratch1)
			a.VPackuswb(scratch0, scratch0, scratch0)
			a.VMovqStoreIdx(RBX, ds.ptrReg, scratch0, ds.relDisp)
		case irMemI16U:
			a.YPslldImm(scratch0, v, 16)
			a.YPsrldImm(scratch0, scratch0, 16)
			a.YExtractI128(scratch1, scratch0, 1)
			a.VPackusdw(scratch0, scratch0, scratch1)
			a.VMovdquStoreIdx(RBX, ds.ptrReg, scratch0, ds.relDisp)
		default:
			a.YMovdquStoreIdx(RBX, ds.ptrReg, v, ds.relDisp)
		}
	}
	for ai := 0; ai < plan.nAccs; ai++ {
		a.YPaddd(accYMM[ai], accYMM[ai], getArg(accDeltaIdx[ai], cTmp0))
	}
	for di := 0; di < plan.nDelays; di++ {
		a.YMovdqu(delayYMM[di], getArg(delaySrcIdx[di], cTmp0))
	}
	if usesIdx {
		if nIdxNodes == 1 {
			a.YPaddd(nodeVReg[idxNodeIdxs[0]], nodeVReg[idxNodeIdxs[0]], step8YMM)
		} else {
			for r := 0; r < nIdxNodes; r++ {
				a.YBroadcastDLoadDisp(stepTmp, RSP, rampStepOff[r])
				a.YPaddd(nodeVReg[idxNodeIdxs[r]], nodeVReg[idxNodeIdxs[r]], stepTmp)
			}
		}
	}
	for s := 0; s < nSrcs; s++ {
		if srcs[s].sharedIdx < 0 {
			adv := int32(32) >> (elemShift - srcElemShift(srcs[s].elemSz))
			a.AluRI(0, srcs[s].ptrReg, adv, true)
		}
	}
	a.AluRI(5, RAX, 32, false)
	a.PatchRel32(a.JccPlaceholder(condNE), innerOff)
	for ai := 0; ai < plan.nAccs; ai++ {
		hTmp := Reg(regNone)
		for _, cand := range [...]Reg{scratch0, scratch1, cTmp0, cTmp1} {
			if cand != regNone && cand != accYMM[0] && cand != accYMM[1] && cand != delayYMM[0] && cand != delayYMM[1] {
				hTmp = cand
				break
			}
		}
		if hTmp == regNone {
			for r := Reg(0); r < 16; r++ {
				if r == accYMM[0] || r == accYMM[1] || r == delayYMM[0] || r == delayYMM[1] {
					continue
				}
				if r <= 1 || savedXMMIdx[r] >= 0 || (!e.f.calleeSavedFPMask.has(r) && (usedFP&(1<<uint(r))) == 0) {
					hTmp = r
					break
				}
			}
		}
		if savedXMMIdx[hTmp] < 0 {
			e.ir.SIMDClobFP = e.ir.SIMDClobFP.Add(t2.Reg(hTmp))
		}
		a.YExtractI128(hTmp, accYMM[ai], 1)
		a.YPaddd(accYMM[ai], accYMM[ai], hTmp)
		a.YPshufd(hTmp, accYMM[ai], 0x4E)
		a.YPaddd(accYMM[ai], accYMM[ai], hTmp)
		a.YPshufd(hTmp, accYMM[ai], 0x01)
		a.YPaddd(accYMM[ai], accYMM[ai], hTmp)
	}
	for di := 0; di < plan.nDelays; di++ {
		a.YExtractI128(delayYMM[di], delayYMM[di], 1)
	}
	a.VZeroUpper()
	for ai := 0; ai < plan.nAccs; ai++ {
		a.MovXmmToGpr(RAX, accYMM[ai], false)
		a.AluRR(0x01, accRegs[ai], RAX, false)
	}
	for di := 0; di < plan.nDelays; di++ {
		a.Pextrd(delayRegs[di], delayYMM[di], 3)
	}
	if poolBytes > 0 {
		a.AluRI(0, RSP, poolBytes+8, true) // pop pool + saved RAX slot
	}
	if savedXMMBytes > 0 {
		for i := 0; i < nSavedXMM; i++ {
			a.VMovdquLoadDisp(savedXMMs[i], RSP, int32(i*16))
		}
		a.AluRI(0, RSP, savedXMMBytes, true)
	}
	if canSkipTail {
		for i := nSaved - 1; i >= 0; i-- {
			a.Pop(savedRegs[i])
		}
		if limIsConst {
			if limConst == 0 {
				a.TestSelf(condReg, false)
			} else {
				a.AluRI(7, condReg, int32(limConst), false)
			}
		} else {
			a.Cmp32(condReg, limReg)
		}
		e.emitSkipScalarTailExit(plan.condBlk, exitBlk)
		jScalar := a.JmpPlaceholder()
		bailTarget := a.Len()
		for i := 0; i < nBail; i++ {
			a.PatchRel32(bailPatches[i], bailTarget)
		}
		for i := nSaved - 1; i >= 0; i-- {
			a.Pop(savedRegs[i])
		}
		a.PatchRel32(jScalar, a.Len())
		a.Align16()
		scalarOff := a.Len()
		for i := 0; i < nEarlyBail; i++ {
			a.PatchRel32(earlyBailPatches[i], scalarOff)
		}
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		return scalarOff
	}

	bailTarget := a.Len()
	for i := 0; i < nBail; i++ {
		a.PatchRel32(bailPatches[i], bailTarget)
	}
	for i := nSaved - 1; i >= 0; i-- {
		a.Pop(savedRegs[i])
	}
	a.Align16()
	scalarOff := a.Len()
	for i := 0; i < nEarlyBail; i++ {
		a.PatchRel32(earlyBailPatches[i], scalarOff)
	}
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	return scalarOff
}
