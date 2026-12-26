// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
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
	dstIV     [4]int8
	dstBase    [4]uint16
	dstAddC    [4]uint32
	dstMemOff  [4]uint32
	nAccs       int
	accPhiIDs   [2]uint16 // optional fused mtI32 sum-reduction Phis
	accDeltaIDs [2]uint16 // delta expressions added to accPhiIDs each iteration
	nDelays     int
	delayPhiIDs [2]uint16 // optional 1-lane delay Phis: prev_next = cur
	delaySrcIDs [2]uint16 // feed-forward DAG expression producing cur
}

// matchWrap64MagicDivU matches lowerLoopConstDivRem's 64-bit magic unsigned
// division sequence: i32.wrap_i64(i64.umulh(i64.extend_i32_u(x), mag64)) == uint32(x) / d.
func matchWrap64MagicDivU(f *irFunc, nd *irNode) (uint16, uint32, bool) {
	if nd.op != irI32WrapI64 || nd.arg0 == railIRNoVal || int(nd.arg0) >= len(f.nodes) {
		return railIRNoVal, 0, false
	}
	um := &f.nodes[nd.arg0]
	if um.dead || um.op != irI64Umulh || um.sub != 0 || um.arg0 == railIRNoVal || um.arg1 == railIRNoVal {
		return railIRNoVal, 0, false
	}
	var extID uint16
	var mag64 uint64
	if f.nodes[um.arg0].op == irI64ExtendI32U && f.nodes[um.arg1].op == irConstI64 {
		extID, mag64 = um.arg0, f.nodes[um.arg1].imm64
	} else if f.nodes[um.arg1].op == irI64ExtendI32U && f.nodes[um.arg0].op == irConstI64 {
		extID, mag64 = um.arg1, f.nodes[um.arg0].imm64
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
	ext := &f.nodes[extID]
	if ext.dead || ext.arg0 == railIRNoVal {
		return railIRNoVal, 0, false
	}
	return ext.arg0, uint32(d64), true
}

// matchSIMDMapMemAddr matches an irLoad or irStore node's address against one of
// the loop's linear IVs, supporting both raw Wasm addresses (fl == 0) and
// foldScaledAddr / promoteLoopHostBases nodes (irMemConstBaseFlag + irMemScaleMask).
func isSIMDLoopInv(f *irFunc, nid, hdrID, backPred uint16, inLoop func(uint16) bool) bool {
	if nid == railIRNoVal || int(nid) >= len(f.nodes) {
		return false
	}
	nd := &f.nodes[nid]
	if !inLoop(nd.block) {
		return true
	}
	if nd.op == irPhi && nd.block == hdrID {
		pd := &f.phis[nd.arg0]
		for k := uint16(0); k < pd.inCount; k++ {
			inp := f.phiInputs[pd.inStart+uint32(k)]
			if inp.pred == backPred {
				return inp.val == nid
			}
		}
	}
	return false
}

func simdMapLoadElemSz(ldSub, wantMemSub uint8) (int64, bool) {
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

func matchSIMDMapMemAddr(
	f *irFunc,
	nd *irNode,
	ivs *[6]simdMapIV,
	nIVs int,
	inLoop func(uint16) bool,
	elemSz int64,
	preUnroll int64,
) (ivIdx int8, baseNode uint16, addC uint32, memOff uint32, ok bool) {
	fl := nd.sub & irMemFlagMask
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
			if bn, ac, okA := f.matchSIMDConstFillAddrPred(nd.arg0, ivs[k].phiID, inLoop, elemSz, st, 0); okA {
				return int8(k), bn, ac, nd.imm32, true
			}
		}
		return -1, railIRNoVal, 0, 0, false
	}
	if (fl &^ irMemScaleMask) == 0 {
		scale := (nd.sub & irMemScaleMask) >> irMemScaleShift
		for k := 0; k < nIVs; k++ {
			rawSt := ivs[k].step
			if rawSt <= 0 || rawSt%preUnroll != 0 {
				continue
			}
			st := rawSt / preUnroll
			if st*(int64(1)<<scale) == elemSz && nd.arg0 == ivs[k].phiID {
				return int8(k), railIRNoVal, 0, nd.imm32, true
			}
		}
		return -1, railIRNoVal, 0, 0, false
	}
	if (fl &^ irMemScaleMask) != irMemConstBaseFlag {
		return -1, railIRNoVal, 0, 0, false
	}
	if nd.arg2 == railIRNoVal || int(nd.arg2) >= len(f.nodes) {
		return -1, railIRNoVal, 0, 0, false
	}
	hb := &f.nodes[nd.arg2]
	if hb.dead || inLoop(hb.block) {
		return -1, railIRNoVal, 0, 0, false
	}
	scale := (nd.sub & irMemScaleMask) >> irMemScaleShift
	if hb.op == irHostBase {
		if hb.arg0 == railIRNoVal || int(hb.arg0) >= len(f.nodes) {
			return -1, railIRNoVal, 0, 0, false
		}
		bn := &f.nodes[hb.arg0]
		if bn.dead || inLoop(bn.block) || bn.typ != mtI32 {
			return -1, railIRNoVal, 0, 0, false
		}
		for k := 0; k < nIVs; k++ {
			rawSt := ivs[k].step
			if rawSt <= 0 || rawSt%preUnroll != 0 {
				continue
			}
			st := rawSt / preUnroll
			if st*(int64(1)<<scale) == elemSz && nd.arg0 == ivs[k].phiID {
				if bn.op == irConstI32 {
					return int8(k), railIRNoVal, uint32(bn.imm64), nd.imm32, true
				}
				return int8(k), hb.arg0, 0, nd.imm32, true
			}
		}
		return -1, railIRNoVal, 0, 0, false
	}
	if hb.op == irHostConstBase {
		totOff := uint64(hb.imm32) + uint64(nd.imm32)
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
				if bn, ac, okA := f.matchSIMDConstFillAddrPred(nd.arg0, ivs[k].phiID, inLoop, elemSz, st, 0); okA {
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
				if st*(int64(1)<<scale) == elemSz && nd.arg0 == ivs[k].phiID {
					return int8(k), railIRNoVal, 0, uint32(totOff), true
				}
			}
		}
	}
	return -1, railIRNoVal, 0, 0, false
}

func (f *irFunc) matchSIMDMapLoop(hdrID uint16) (simdMapPlan, bool) {
	var plan simdMapPlan
	hdr := &f.blocks[hdrID]
	if !hdr.isLoopHdr || len(hdr.preds) != 2 {
		return plan, false
	}

	var bodyID uint16
	var condBlk uint16
	var twoBlock bool
	var backPred uint16
	var backFalse bool
	var loopBlks [24]uint16
	nLoopBlks := 0

	if hdr.term == irTermBranch && hdr.termCond != railIRNoVal && (hdr.succ0 == hdrID) != (hdr.succ1 == hdrID) {
		bodyID = hdrID
		condBlk = hdrID
		twoBlock = false
		backPred = hdrID
		backFalse = hdr.succ1 == hdrID
		loopBlks[0] = hdrID
		nLoopBlks = 1
	} else if hdr.term == irTermBranch && hdr.termCond != railIRNoVal {
		cand := railIRNoBlock
		if hdr.succ0 != railIRNoBlock && hdr.succ0 != hdrID {
			b0 := &f.blocks[hdr.succ0]
			if b0.term == irTermJump && b0.succ0 == hdrID && len(b0.preds) == 1 && b0.preds[0] == hdrID && len(b0.phis) == 0 {
				cand = hdr.succ0
			}
		}
		if cand == railIRNoBlock && hdr.succ1 != railIRNoBlock && hdr.succ1 != hdrID {
			b1 := &f.blocks[hdr.succ1]
			if b1.term == irTermJump && b1.succ0 == hdrID && len(b1.preds) == 1 && b1.preds[0] == hdrID && len(b1.phis) == 0 {
				cand = hdr.succ1
				backFalse = true
			}
		}
		if cand != railIRNoBlock {
			candHasLive := false
			for _, nid := range f.blocks[cand].nodes {
				nd := &f.nodes[nid]
				if !nd.dead && !nd.op.isConst() && nd.op != irNop {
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
				for _, nid := range hdr.nodes {
					nd := &f.nodes[nid]
					if nd.dead || nd.op.isConst() || nd.op == irNop {
						continue
					}
					if !nd.op.isPure() {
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
		// O(1) RPO position lookup (reuse f.raRPOIdx if valid, else build once in tmpArena).
		var rpoIdx []int
		if len(f.raRPOIdx) == len(f.blocks) {
			ri := f.raRPOIdx[hdrID]
			if ri >= 0 && ri < len(f.rpo) && f.rpo[ri] == hdrID {
				rpoIdx = f.raRPOIdx
			}
		}
		if rpoIdx == nil {
			tmpMark := f.tmpArena.Mark()
			defer f.tmpArena.Rewind(tmpMark)
			rpoIdx = irArenaMakeNoZero[int](f.tmpArena, len(f.blocks))
			for i := range rpoIdx {
				rpoIdx[i] = -1
			}
			for i, b := range f.rpo {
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
			return plan, false
		}
		p0, p1 := hdr.preds[0], hdr.preds[1]
		r0, r1 := rpoOf(p0), rpoOf(p1)
		if r0 > hdrRPO && r1 < hdrRPO {
			backPred = p0
		} else if r1 > hdrRPO && r0 < hdrRPO {
			backPred = p1
		} else {
			return plan, false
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
			return plan, false
		}
		resolvePred := func(pr uint16) uint16 {
			for hops := 0; hops < 4 && pr != hdrID && rpoOf(pr) < 0 && len(f.blocks[pr].preds) == 1; hops++ {
				pr = f.blocks[pr].preds[0]
			}
			return pr
		}
		for q := 1; q < nLoopBlks; q++ {
			cur := loopBlks[q]
			for _, pr := range f.blocks[cur].preds {
				pr = resolvePred(pr)
				if pr == hdrID {
					continue
				}
				if !addBlk(pr) {
					return plan, false
				}
			}
		}
		if nLoopBlks < 2 {
			return plan, false
		}
		// Insertion-sort loopBlks by RPO index.
		var blkRPO [24]int
		for i := 0; i < nLoopBlks; i++ {
			blkRPO[i] = rpoOf(loopBlks[i])
			if blkRPO[i] < 0 {
				return plan, false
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
			return plan, false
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
			b := &f.blocks[loopBlks[i]]
			if len(b.preds) == 0 {
				return plan, false
			}
			for _, pr := range b.preds {
				pi := blkIdxOf(resolvePred(pr))
				if pi < 0 || pi >= i {
					return plan, false
				}
			}
		}
		isColdTrapBlk := func(bid uint16) bool {
			for hops := 0; hops < 4; hops++ {
				if bid == railIRNoBlock || blkIdxOf(bid) >= 0 {
					return false
				}
				tb := &f.blocks[bid]
				if tb.term == irTermTrap {
					return true
				}
				if tb.term == irTermJump && tb.succ0 != bid {
					bid = tb.succ0
					continue
				}
				return false
			}
			return false
		}
		// Classify top-tested vs bottom-tested.
		// Note: if hdr's outside successor is a cold trap block (bounds check),
		// hdr is NOT a top-tested loop exit — treat it as bottom-tested.
		bp := &f.blocks[backPred]
		if hdr.term == irTermBranch && hdr.termCond != railIRNoVal &&
			(blkIdxOf(hdr.succ0) >= 0) != (blkIdxOf(hdr.succ1) >= 0) &&
			!isColdTrapBlk(hdr.succ0) && !isColdTrapBlk(hdr.succ1) {
			twoBlock = true
			condBlk = hdrID
			if blkIdxOf(hdr.succ1) >= 0 {
				backFalse = true
			}
			if bp.term != irTermJump || bp.succ0 != hdrID {
				return plan, false
			}
			for i := 1; i < nLoopBlks-1; i++ {
				b := &f.blocks[loopBlks[i]]
				if b.term == irTermJump {
					if blkIdxOf(b.succ0) <= i {
						return plan, false
					}
				} else if b.term == irTermBranch && b.termCond != railIRNoVal {
					s0i, s1i := blkIdxOf(b.succ0), blkIdxOf(b.succ1)
					if s0i > i && s1i > i {
						continue
					}
					if s0i > i && isColdTrapBlk(b.succ1) && nRawGuards < len(rawGuards) {
						rawGuards[nRawGuards] = rawTrapGuard{condID: b.termCond, safeOnTrue: true}
						nRawGuards++
						continue
					}
					if s1i > i && isColdTrapBlk(b.succ0) && nRawGuards < len(rawGuards) {
						rawGuards[nRawGuards] = rawTrapGuard{condID: b.termCond, safeOnTrue: false}
						nRawGuards++
						continue
					}
					return plan, false
				} else {
					return plan, false
				}
			}
		} else {
			twoBlock = false
			condBlk = backPred
			if bp.term != irTermBranch || bp.termCond == railIRNoVal || (bp.succ0 == hdrID) == (bp.succ1 == hdrID) {
				return plan, false
			}
			backFalse = bp.succ1 == hdrID
			exitSucc := bp.succ1
			if backFalse {
				exitSucc = bp.succ0
			}
			if blkIdxOf(exitSucc) >= 0 {
				return plan, false
			}
			for i := 0; i < nLoopBlks-1; i++ {
				b := &f.blocks[loopBlks[i]]
				if b.term == irTermJump {
					if blkIdxOf(b.succ0) <= i {
						return plan, false
					}
				} else if b.term == irTermBranch && b.termCond != railIRNoVal {
					s0i, s1i := blkIdxOf(b.succ0), blkIdxOf(b.succ1)
					if s0i > i && s1i > i {
						continue
					}
					if s0i > i && isColdTrapBlk(b.succ1) && nRawGuards < len(rawGuards) {
						rawGuards[nRawGuards] = rawTrapGuard{condID: b.termCond, safeOnTrue: true}
						nRawGuards++
						continue
					}
					if s1i > i && isColdTrapBlk(b.succ0) && nRawGuards < len(rawGuards) {
						rawGuards[nRawGuards] = rawTrapGuard{condID: b.termCond, safeOnTrue: false}
						nRawGuards++
						continue
					}
					return plan, false
				} else {
					return plan, false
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
				ub := &f.blocks[loopBlks[u]]
				if ub.term == irTermJump {
					if blkIdxOf(ub.succ0) > bi {
						jumpedOver = true
					}
				} else if ub.term == irTermBranch && loopBlks[u] != condBlk {
					if blkIdxOf(ub.succ0) > bi || blkIdxOf(ub.succ1) > bi {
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
		for _, nid := range f.blocks[loopBlks[i]].nodes {
			nd := &f.nodes[nid]
			if !nd.dead && !nd.op.isConst() {
				totalLive++
			}
		}
	}
	if totalLive < 3 || totalLive > 320 {
		return plan, false
	}

	// Collect 1..6 linear stepping mtI32 Phis (phi_next = phi + constStep, step != 0),
	// plus up to 2 optional fused mtI32 sum-reduction Phis (acc_next = acc + delta)
	// and up to 2 optional 1-lane delay Phis (prev_next = cur).
	var ivs [6]simdMapIV
	nIVs := 0
	var candPhiIDs [4]uint16
	var candBackIDs [4]uint16
	nCands := 0
	for _, pnid := range hdr.phis {
		pnd := &f.nodes[pnid]
		if pnd.dead {
			continue
		}
		pd := &f.phis[pnd.arg0]
		if pd.inCount != 2 {
			return plan, false
		}
		bv := uint16(railIRNoVal)
		for k := uint16(0); k < pd.inCount; k++ {
			if f.phiInputs[pd.inStart+uint32(k)].pred == backPred {
				bv = f.phiInputs[pd.inStart+uint32(k)].val
			}
		}
		if bv == pnid {
			continue
		}
		if pnd.typ != mtI32 || bv == railIRNoVal || int(bv) >= len(f.nodes) {
			return plan, false
		}
		nextNd := &f.nodes[bv]
		if nextNd.dead || !inLoop(nextNd.block) {
			return plan, false
		}
		step := int64(0)
		if isUncondBlk(nextNd.block) && nextNd.op == irI32Add {
			if nextNd.arg0 == pnid && f.nodes[nextNd.arg1].op == irConstI32 {
				step = int64(int32(f.nodes[nextNd.arg1].imm64))
			} else if nextNd.arg1 == pnid && f.nodes[nextNd.arg0].op == irConstI32 {
				step = int64(int32(f.nodes[nextNd.arg0].imm64))
			}
		} else if isUncondBlk(nextNd.block) && nextNd.op == irI32Sub && nextNd.arg0 == pnid && f.nodes[nextNd.arg1].op == irConstI32 {
			step = -int64(int32(f.nodes[nextNd.arg1].imm64))
		}
		if step == 0 {
			if nCands < len(candPhiIDs) {
				candPhiIDs[nCands] = pnid
				candBackIDs[nCands] = bv
				nCands++
				continue
			}
			return plan, false
		}
		if nIVs >= len(ivs) || step < -(1<<20) || step > (1<<20) {
			return plan, false
		}
		ivs[nIVs] = simdMapIV{phiID: pnid, nextID: bv, step: step}
		nIVs++
	}
	if nIVs == 0 {
		return plan, false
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
			if depth > 24 || nid == railIRNoVal || int(nid) >= len(f.nodes) {
				return true
			}
			if isCandPhi(nid) {
				return true
			}
			if seen[nid] {
				return false
			}
			seen[nid] = true
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || isSIMDLoopInv(f, nid, hdrID, backPred, inLoop) {
				return false
			}
			for k := 0; k < nIVs; k++ {
				if ivs[k].phiID == nid {
					return false
				}
			}
			if nd.op == irPhi {
				if nd.block == hdrID {
					return true
				}
				pd := &f.phis[nd.arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					if reachesCandPhi(f.phiInputs[pd.inStart+uint32(k)].val, depth+1, seen) {
						return true
					}
				}
				return false
			}
			args, nA, extra := f.nodeArgs(nd)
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
					return plan, false
				}
				delayPhiIDs[nDelays] = candPhiIDs[ci]
				delaySrcIDs[nDelays] = candBackIDs[ci]
				nDelays++
			} else {
				if nAccs >= len(accPhiIDs) {
					return plan, false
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
			done    bool
			usesAcc bool
			ok      bool
		}
		memo := make(map[uint16]linMemo, 16)
		var checkAccLinear func(nid uint16, depth int) (bool, bool)
		checkAccLinear = func(nid uint16, depth int) (bool, bool) {
			if depth > 24 || nid == railIRNoVal || int(nid) >= len(f.nodes) {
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
			if m, hit := memo[nid]; hit && m.done {
				return m.usesAcc, m.ok
			}
			nd := &f.nodes[nid]
			if nd.dead {
				return false, false
			}
			if nd.op.isConst() || isSIMDLoopInv(f, nid, hdrID, backPred, inLoop) {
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
			if nd.op == irCopy && nd.arg0 != railIRNoVal {
				u, ok := checkAccLinear(nd.arg0, depth+1)
				memo[nid] = linMemo{done: true, usesAcc: u, ok: ok}
				return u, ok
			}
			if nd.op == irLoad {
				memo[nid] = linMemo{done: true, usesAcc: false, ok: true}
				return false, true
			}
			var u, ok bool
			switch nd.op {
			case irI32Add:
				u0, ok0 := checkAccLinear(nd.arg0, depth+1)
				u1, ok1 := checkAccLinear(nd.arg1, depth+1)
				ok = ok0 && ok1 && !(u0 && u1)
				u = u0 || u1
			case irI32Sub:
				u0, ok0 := checkAccLinear(nd.arg0, depth+1)
				u1, ok1 := checkAccLinear(nd.arg1, depth+1)
				ok = ok0 && ok1 && !u1
				u = u0
			case irSelect:
				u0, ok0 := checkAccLinear(nd.arg0, depth+1)
				u1, ok1 := checkAccLinear(nd.arg1, depth+1)
				u2, ok2 := checkAccLinear(nd.arg2, depth+1)
				ok = ok0 && ok1 && ok2 && !u2 && u0 == u1
				u = u0
			case irPhi:
				if nd.block == hdrID {
					ok = false
				} else {
					pd := &f.phis[nd.arg0]
					if pd.inCount == 0 {
						ok = false
					} else {
						u0, ok0 := checkAccLinear(f.phiInputs[pd.inStart].val, depth+1)
						ok = ok0
						u = u0
						for k := uint16(1); k < pd.inCount && ok; k++ {
							uk, okk := checkAccLinear(f.phiInputs[pd.inStart+uint32(k)].val, depth+1)
							if !okk || uk != u0 {
								ok = false
							}
						}
					}
				}
			default:
				ok = true
				u = false
				if nd.arg0 != railIRNoVal && nd.op != irHostConstBase {
					u0, ok0 := checkAccLinear(nd.arg0, depth+1)
					if !ok0 || u0 {
						ok = false
					}
				}
				if ok && nd.arg1 != railIRNoVal && nd.op != irI32Eqz && nd.op != irHostBase {
					u1, ok1 := checkAccLinear(nd.arg1, depth+1)
					if !ok1 || u1 {
						ok = false
					}
				}
			}
			memo[nid] = linMemo{done: true, usesAcc: u, ok: ok}
			return u, ok
		}
		if u, ok := checkAccLinear(accDeltaIDs[ai], 0); !ok || !u {
			return plan, false
		}
		if an := &f.nodes[accDeltaIDs[ai]]; an.op == irI32Add {
			if an.arg0 == accPhiID && an.arg1 != railIRNoVal && an.arg1 != accPhiID {
				if u1, ok1 := checkAccLinear(an.arg1, 0); ok1 && !u1 {
					accDeltaIDs[ai] = an.arg1
				}
			} else if an.arg1 == accPhiID && an.arg0 != railIRNoVal && an.arg0 != accPhiID {
				if u0, ok0 := checkAccLinear(an.arg0, 0); ok0 && !u0 {
					accDeltaIDs[ai] = an.arg0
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
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irNop {
				continue
			}
			if nd.op == irStore {
				if !isUncondBlk(bid) || nStores >= 4 {
					return plan, false
				}
				storeIDs[nStores] = nid
				nStores++
				continue
			}
			if nd.op == irLoad {
				if !isUncondBlk(bid) {
					hasCondLoad = true
				}
				nLoads++
				continue
			}
			if nd.op == irI32DivS || nd.op == irI32RemS {
				if nd.arg1 == railIRNoVal || f.nodes[nd.arg1].op != irConstI32 || int32(f.nodes[nd.arg1].imm64) < 2 {
					return plan, false
				}
				continue
			}
			if nd.op == irI32DivU || nd.op == irI32RemU {
				if nd.arg1 == railIRNoVal || f.nodes[nd.arg1].op != irConstI32 || uint32(f.nodes[nd.arg1].imm64) < 2 {
					return plan, false
				}
				continue
			}
			if !nd.op.isPure() {
				return plan, false
			}
		}
	}
	if nStores == 0 && nAccs == 0 {
		return plan, false
	}

	var elemTyp machineType
	var elemSz int64
	var wantMemSub uint8
	var storeMemSub [4]uint8
	var storeElemSz [4]int64
	hasNarrowStore := false
	if nStores == 0 {
		elemTyp, elemSz, wantMemSub = mtI32, 4, irMemI32
	}
	for si := 0; si < nStores; si++ {
		st := &f.nodes[storeIDs[si]]
		stFlags := st.sub & irMemFlagMask
		stSub := st.sub &^ irMemFlagMask
		if ((stFlags&^irMemScaleMask) != 0 && (stFlags&^irMemScaleMask) != irMemConstBaseFlag) || st.arg1 == railIRNoVal {
			return plan, false
		}
		var et machineType
		var es int64
		var wSub uint8
		switch stSub {
		case irMemI32:
			et, es, wSub = mtI32, 4, irMemI32
			storeMemSub[si], storeElemSz[si] = irMemI32, 4
		case irMemI8U:
			if f.nodes[st.arg1].typ != mtI32 {
				return plan, false
			}
			et, es, wSub = mtI32, 4, irMemI32
			storeMemSub[si], storeElemSz[si] = irMemI8U, 1
			hasNarrowStore = true
		case irMemI16U:
			if f.nodes[st.arg1].typ != mtI32 {
				return plan, false
			}
			et, es, wSub = mtI32, 4, irMemI32
			storeMemSub[si], storeElemSz[si] = irMemI16U, 2
			hasNarrowStore = true
		case irMemF32:
			et, es, wSub = mtF32, 4, irMemF32
			storeMemSub[si], storeElemSz[si] = irMemF32, 4
		case irMemF64:
			et, es, wSub = mtF64, 8, irMemF64
			storeMemSub[si], storeElemSz[si] = irMemF64, 8
		default:
			return plan, false
		}
		if si == 0 {
			elemTyp, elemSz, wantMemSub = et, es, wSub
		} else if et != elemTyp {
			return plan, false
		}
	}
	if hasCondLoad && elemTyp != mtI32 {
		return plan, false
	}
	hasCondBlk := false
	for bi := 0; bi < nLoopBlks; bi++ {
		if !uncondBlk[bi] {
			hasCondBlk = true
			break
		}
	}
	if hasCondBlk && elemTyp != mtI32 {
		return plan, false
	}
	if (nAccs > 0 || nDelays > 0) && elemTyp != mtI32 {
		return plan, false
	}
	// Match loop continue condition against any positive-step IV (including count-to-zero `br_if ivNext`).
	condTerm := f.blocks[condBlk].termCond
	condNd := &f.nodes[condTerm]
	if condNd.dead {
		return plan, false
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
				if condNd.op == irI32Eqz && condNd.arg0 == condTestVal && backFalse {
					return irI32Ne, railIRNoVal, true
				}
			}
			candOp := condNd.op
			if backFalse {
				candOp = invertIntCmpOp(candOp)
			}
			candLim := uint16(railIRNoVal)
			if condNd.arg0 == condTestVal {
				candLim = condNd.arg1
			} else if condNd.arg1 == condTestVal {
				candLim = condNd.arg0
				candOp = swapIntCmpOp(candOp)
			} else {
				return irNop, railIRNoVal, false
			}
			if candLim == railIRNoVal || int(candLim) >= len(f.nodes) {
				return irNop, railIRNoVal, false
			}
			ln := &f.nodes[candLim]
			if ln.dead || (!ln.op.isConst() && !isSIMDLoopInv(f, candLim, hdrID, backPred, inLoop)) {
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
		return plan, false
	}

	// Reject loops whose known constant trip count is too small for even 1 AVX2
	// vector iteration so unrollCountedLoops() can fully unroll them instead.
	if limNode != railIRNoVal && f.nodes[limNode].op == irConstI32 {
		cPhi := &f.nodes[ivs[condIV].phiID]
		cPd := &f.phis[cPhi.arg0]
		initID := uint16(railIRNoVal)
		for k := uint16(0); k < cPd.inCount; k++ {
			inp := f.phiInputs[cPd.inStart+uint32(k)]
			if inp.pred != backPred {
				initID = inp.val
				break
			}
		}
		if initID != railIRNoVal && int(initID) < len(f.nodes) && f.nodes[initID].op == irConstI32 {
			initC := uint32(f.nodes[initID].imm64)
			limC := uint32(f.nodes[limNode].imm64)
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
				return plan, false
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
		if cid == railIRNoVal || int(cid) >= len(f.nodes) || f.nodes[cid].dead {
			return plan, false
		}
		if f.nodes[cid].op == irI32Eqz && f.nodes[cid].arg0 != railIRNoVal && int(f.nodes[cid].arg0) < len(f.nodes) {
			cid = f.nodes[cid].arg0
			safeOnTrue = !safeOnTrue
		}
		cn := &f.nodes[cid]
		if cn.dead || cn.arg0 == railIRNoVal || cn.arg1 == railIRNoVal {
			return plan, false
		}
		gop := cn.op
		if !safeOnTrue {
			gop = invertIntCmpOp(gop)
		}
		lhs, rhs := cn.arg0, cn.arg1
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
		if ivIdx < 0 || boundID == railIRNoVal || int(boundID) >= len(f.nodes) || f.nodes[boundID].dead {
			return plan, false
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
			return plan, false
		}
		tg := simdMapTrapGuard{ivIdx: ivIdx, isSigned: isSigned, isLe: isLe}
		bn := &f.nodes[boundID]
		if bn.op == irConstI32 || isSIMDLoopInv(f, boundID, hdrID, backPred, inLoop) {
			tg.boundNode = boundID
		} else {
			// Match loop-invariant array-header length load, optionally followed
			// by unsigned right-shift (e.g. byteLen >> 2) and/or constant sub/add (e.g. len - 1).
			cur := boundID
			if f.nodes[cur].op == irI32Sub && f.nodes[cur].arg0 != railIRNoVal && f.nodes[cur].arg1 != railIRNoVal && f.nodes[f.nodes[cur].arg1].op == irConstI32 {
				tg.subConst = int32(uint32(f.nodes[f.nodes[cur].arg1].imm64))
				cur = f.nodes[cur].arg0
			} else if f.nodes[cur].op == irI32Add && f.nodes[cur].arg0 != railIRNoVal && f.nodes[cur].arg1 != railIRNoVal {
				if f.nodes[f.nodes[cur].arg1].op == irConstI32 {
					tg.subConst = -int32(uint32(f.nodes[f.nodes[cur].arg1].imm64))
					cur = f.nodes[cur].arg0
				} else if f.nodes[f.nodes[cur].arg0].op == irConstI32 {
					tg.subConst = -int32(uint32(f.nodes[f.nodes[cur].arg0].imm64))
					cur = f.nodes[cur].arg1
				}
			}
			if cur != railIRNoVal && int(cur) < len(f.nodes) && f.nodes[cur].op == irI32ShrU &&
				f.nodes[cur].arg0 != railIRNoVal && f.nodes[cur].arg1 != railIRNoVal && f.nodes[f.nodes[cur].arg1].op == irConstI32 {
				tg.shrShift = uint8(uint32(f.nodes[f.nodes[cur].arg1].imm64) & 31)
				cur = f.nodes[cur].arg0
			}
			if cur == railIRNoVal || int(cur) >= len(f.nodes) || f.nodes[cur].dead ||
				f.nodes[cur].op != irLoad || (f.nodes[cur].sub&irMemFlagMask) != 0 || (f.nodes[cur].sub&^irMemFlagMask) != irMemI32 {
				return plan, false
			}
			ld := &f.nodes[cur]
			if ld.arg0 == railIRNoVal || int(ld.arg0) >= len(f.nodes) || f.nodes[ld.arg0].dead {
				return plan, false
			}
			tg.fromLoad = true
			tg.loadNID = cur
			guardLoadNIDs[nTrapGuards] = cur
			tg.memOff = ld.imm32
			an := &f.nodes[ld.arg0]
			if an.op == irConstI32 {
				tg.boundNode = railIRNoVal
				tg.addOff = uint32(an.imm64)
			} else if isSIMDLoopInv(f, ld.arg0, hdrID, backPred, inLoop) {
				tg.boundNode = ld.arg0
			} else if an.op == irI32Add && an.arg0 != railIRNoVal && an.arg1 != railIRNoVal {
				if f.nodes[an.arg1].op == irConstI32 && isSIMDLoopInv(f, an.arg0, hdrID, backPred, inLoop) {
					tg.boundNode = an.arg0
					tg.addOff = uint32(f.nodes[an.arg1].imm64)
				} else if f.nodes[an.arg0].op == irConstI32 && isSIMDLoopInv(f, an.arg1, hdrID, backPred, inLoop) {
					tg.boundNode = an.arg1
					tg.addOff = uint32(f.nodes[an.arg0].imm64)
				} else {
					return plan, false
				}
			} else if an.op == irI32Sub && an.arg0 != railIRNoVal && an.arg1 != railIRNoVal &&
				f.nodes[an.arg1].op == irConstI32 && isSIMDLoopInv(f, an.arg0, hdrID, backPred, inLoop) {
				tg.boundNode = an.arg0
				tg.addOff = -uint32(f.nodes[an.arg1].imm64)
			} else {
				return plan, false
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
		st := &f.nodes[storeIDs[si]]
		div, db, dac, dmo, okD := matchSIMDMapMemAddr(f, st, &ivs, nIVs, inLoop, storeElemSz[si], 1)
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
			return plan, false
		}
		for si := 1; si < nStores; si++ {
			if storeMemSub[si] != storeMemSub[0] {
				return plan, false
			}
		}
		preUnroll = int64(nStores)
		for si := 0; si < nStores; si++ {
			st := &f.nodes[storeIDs[si]]
			div, db, dac, dmo, okD := matchSIMDMapMemAddr(f, st, &ivs, nIVs, inLoop, storeElemSz[si], preUnroll)
			if !okD {
				return plan, false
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
		var laneDAGMatch func(aID, bID uint16, laneIdx int64, depth int) bool
		laneDAGMatch = func(aID, bID uint16, laneIdx int64, depth int) bool {
			if depth > 24 || aID == railIRNoVal || bID == railIRNoVal || int(aID) >= len(f.nodes) || int(bID) >= len(f.nodes) {
				return false
			}
			na, nb := &f.nodes[aID], &f.nodes[bID]
			if na.dead || nb.dead {
				return false
			}
			if na.op == irCopy && na.arg0 != railIRNoVal {
				return laneDAGMatch(na.arg0, bID, laneIdx, depth+1)
			}
			if nb.op == irCopy && nb.arg0 != railIRNoVal {
				return laneDAGMatch(aID, nb.arg0, laneIdx, depth+1)
			}
			if na.op.isConst() && nb.op.isConst() {
				return na.op == nb.op && na.imm64 == nb.imm64
			}
			if isSIMDLoopInv(f, aID, hdrID, backPred, inLoop) {
				return aID == bID
			}
			if na.op != nb.op || na.typ != nb.typ {
				return false
			}
			if na.op == irLoad {
				ldSubA := na.sub &^ irMemFlagMask
				ldSubB := nb.sub &^ irMemFlagMask
				if ldSubA != ldSubB {
					return false
				}
				ldSz, okS := simdMapLoadElemSz(ldSubA, wantMemSub)
				if !okS {
					return false
				}
				ivA, bnA, acA, moA, okA := matchSIMDMapMemAddr(f, na, &ivs, nIVs, inLoop, ldSz, preUnroll)
				ivB, bnB, acB, moB, okB := matchSIMDMapMemAddr(f, nb, &ivs, nIVs, inLoop, ldSz, preUnroll)
				if !okA || !okB || ivA != ivB || bnA != bnB {
					return false
				}
				return int64(int32(acB))+int64(moB) == int64(int32(acA))+int64(moA)+laneIdx*ldSz
			}
			switch na.op {
			case irI32Add, irI32Mul, irI32And, irI32Or, irI32Xor, irI32Eq, irI32Ne,
				irF32Add, irF32Mul, irF32Min, irF32Max, irF32Eq, irF32Ne,
				irF64Add, irF64Mul, irF64Min, irF64Max, irF64Eq, irF64Ne:
				return (laneDAGMatch(na.arg0, nb.arg0, laneIdx, depth+1) && laneDAGMatch(na.arg1, nb.arg1, laneIdx, depth+1)) ||
					(laneDAGMatch(na.arg0, nb.arg1, laneIdx, depth+1) && laneDAGMatch(na.arg1, nb.arg0, laneIdx, depth+1))
			case irSelect:
				return laneDAGMatch(na.arg0, nb.arg0, laneIdx, depth+1) &&
					laneDAGMatch(na.arg1, nb.arg1, laneIdx, depth+1) &&
					laneDAGMatch(na.arg2, nb.arg2, laneIdx, depth+1)
			case irI32Eqz, irF32Abs, irF32Neg, irF32Sqrt, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest,
				irF64Abs, irF64Neg, irF64Sqrt, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest,
				irI32WrapI64, irI64ExtendI32U:
				return laneDAGMatch(na.arg0, nb.arg0, laneIdx, depth+1)
			default:
				if na.sub != nb.sub || na.imm32 != nb.imm32 || na.imm64 != nb.imm64 {
					return false
				}
				if na.arg0 != railIRNoVal && !laneDAGMatch(na.arg0, nb.arg0, laneIdx, depth+1) {
					return false
				}
				if na.arg1 != railIRNoVal && !laneDAGMatch(na.arg1, nb.arg1, laneIdx, depth+1) {
					return false
				}
				return true
			}
		}
		off0 := int64(int32(dstAddC[0])) + int64(dstMemOff[0])
		st0Val := f.nodes[storeIDs[0]].arg1
		for si := 1; si < nStores; si++ {
			if dstIV[si] != dstIV[0] || dstBase[si] != dstBase[0] ||
				int64(int32(dstAddC[si]))+int64(dstMemOff[si]) != off0+int64(si)*storeElemSz[0] ||
				!laneDAGMatch(st0Val, f.nodes[storeIDs[si]].arg1, int64(si), 0) {
				return plan, false
			}
		}
		// Collapse to lane 0; tryEmitSIMDMapPreLoop scales trip count by preUnroll.
		nStores = 1
	}

	// Validate the entire value DAG AND dry-run YMM register count here so
	// isSIMDMapLoop NEVER blocks loop unrolling on loops that exceed YMM budget!
	hasNonTrivialVal := false
	for si := 0; si < nStores; si++ {
		valNd := &f.nodes[f.nodes[storeIDs[si]].arg1]
		if valNd.dead {
			return plan, false
		}
		if !valNd.op.isConst() && valNd.op != irLoad && inLoop(valNd.block) {
			hasNonTrivialVal = true
		}
	}
	if !hasNonTrivialVal && nAccs == 0 {
		return plan, false
	}

	type dryNode struct {
		nid    uint16
		hoist  bool
		arg0   int8
		arg1   int8
		arg2   int8
		uses   int16
		isMask bool
	}
	var dry [124]dryNode
	nDry := 0
	var seenLoads [16]uint16
	nSeenLoads := 0
	rampMask := uint8(0)
	usesIdx := false
	needAllOnes := false
	needZero := false
	needScratch := 0 // 0, 1, or 2 (umulh needs 2 scratch YMMs)
	needNegMask := false

	findIVPhi := func(nid uint16) int {
		for k := 0; k < nIVs; k++ {
			if ivs[k].phiID == nid {
				return k
			}
		}
		return -1
	}

	var blkPred [24]int8
	var edgePred [24][2]int8
	for i := range blkPred {
		blkPred[i] = -2
		edgePred[i][0] = -2
		edgePred[i][1] = -2
	}
	var checkVal func(nid uint16, depth int) int8
	var checkFPMask func(nid uint16, depth int) int8
	checkFPMask = func(nid uint16, depth int) int8 {
		if depth > 24 || nid == railIRNoVal || int(nid) >= len(f.nodes) {
			return -1
		}
		for i := 0; i < nDry; i++ {
			if dry[i].nid == nid {
				if dry[i].isMask {
					return int8(i)
				}
				return -1
			}
		}
		nd := &f.nodes[nid]
		if nd.dead || nd.typ != mtI32 {
			return -1
		}
		switch nd.op {
		case irF32Eq, irF32Ne, irF32Lt, irF32Le, irF32Gt, irF32Ge:
			if elemTyp != mtF32 {
				return -1
			}
			a0 := checkVal(nd.arg0, depth+1)
			a1 := checkVal(nd.arg1, depth+1)
			if a0 < 0 || a1 < 0 || nDry >= len(dry) {
				return -1
			}
			id := int8(nDry)
			dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: a1, arg2: -1, isMask: true}
			nDry++
			return id
		case irF64Eq, irF64Ne, irF64Lt, irF64Le, irF64Gt, irF64Ge:
			if elemTyp != mtF64 {
				return -1
			}
			a0 := checkVal(nd.arg0, depth+1)
			a1 := checkVal(nd.arg1, depth+1)
			if a0 < 0 || a1 < 0 || nDry >= len(dry) {
				return -1
			}
			id := int8(nDry)
			dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: a1, arg2: -1, isMask: true}
			nDry++
			return id
		case irI32And, irI32Or, irI32Xor:
			a0 := checkFPMask(nd.arg0, depth+1)
			a1 := checkFPMask(nd.arg1, depth+1)
			if a0 < 0 || a1 < 0 || nDry >= len(dry) {
				return -1
			}
			id := int8(nDry)
			dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: a1, arg2: -1, isMask: true}
			nDry++
			return id
		case irI32Eqz:
			a0 := checkFPMask(nd.arg0, depth+1)
			if a0 < 0 || nDry >= len(dry) {
				return -1
			}
			needAllOnes = true
			id := int8(nDry)
			dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: -1, arg2: -1, isMask: true}
			nDry++
			return id
		}
		return -1
	}
	checkAsMask := func(nid uint16, depth int) int8 {
		r := checkVal(nid, depth)
		if r < 0 {
			return -1
		}
		if dry[r].isMask {
			return r
		}
		if nDry >= len(dry) {
			return -1
		}
		needZero = true
		needAllOnes = true
		id := int8(nDry)
		dry[nDry] = dryNode{nid: railIRNoVal, arg0: r, arg1: -1, arg2: -1, isMask: true}
		nDry++
		return id
	}
	var getDryBlkPred func(bi int) int8
	var getDryEdgePred func(predBid, dstBid uint16) int8
	getDryEdgePred = func(predBid, dstBid uint16) int8 {
		pi := blkIdxOf(predBid)
		if pi < 0 {
			return -1
		}
		pb := &f.blocks[predBid]
		otherSucc := pb.succ1
		if pb.succ0 != dstBid {
			otherSucc = pb.succ0
		}
		if pb.term == irTermJump || (pb.succ0 == dstBid && pb.succ1 == dstBid) || blkIdxOf(otherSucc) < 0 {
			return getDryBlkPred(pi)
		}
		which := 1
		if pb.succ0 == dstBid {
			which = 0
		}
		if edgePred[pi][which] != -2 {
			return edgePred[pi][which]
		}
		bp := getDryBlkPred(pi)
		if bp == -3 {
			return -3
		}
		cm := checkAsMask(pb.termCond, 0)
		if cm < 0 {
			return -3
		}
		if bp == -1 {
			if which == 0 {
				edgePred[pi][0] = cm
			} else {
				if nDry >= len(dry) {
					return -3
				}
				needAllOnes = true
				id := int8(nDry)
				dry[nDry] = dryNode{nid: railIRNoVal, arg0: cm, arg1: -1, arg2: -1, isMask: true}
				nDry++
				edgePred[pi][1] = id
			}
		} else {
			if nDry >= len(dry) {
				return -3
			}
			id := int8(nDry)
			dry[nDry] = dryNode{nid: railIRNoVal, arg0: bp, arg1: cm, arg2: -1, isMask: true}
			nDry++
			edgePred[pi][which] = id
		}
		return edgePred[pi][which]
	}
	getDryBlkPred = func(bi int) int8 {
		if blkPred[bi] != -2 {
			return blkPred[bi]
		}
		if uncondBlk[bi] {
			blkPred[bi] = -1
			return -1
		}
		bid := loopBlks[bi]
		acc := int8(-2)
		for u := 0; u < nLoopBlks; u++ {
			pr := loopBlks[u]
			pb := &f.blocks[pr]
			if !((pb.term == irTermJump && pb.succ0 == bid) || (pb.term == irTermBranch && (pb.succ0 == bid || pb.succ1 == bid))) {
				continue
			}
			ep := getDryEdgePred(pr, bid)
			if ep == -3 {
				return -3
			}
			if ep == -1 {
				acc = -1
				break
			}
			if acc == -2 {
				acc = ep
			} else {
				if nDry >= len(dry) {
					return -3
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: railIRNoVal, arg0: acc, arg1: ep, arg2: -1, isMask: true}
				nDry++
				acc = id
			}
		}
		blkPred[bi] = acc
		return acc
	}
	activeAccZero := uint16(railIRNoVal)
	checkVal = func(nid uint16, depth int) int8 {
		if depth > 24 || nid == railIRNoVal || int(nid) >= len(f.nodes) {
			return -1
		}
		for i := 0; i < nDry; i++ {
			if dry[i].nid == nid {
				return int8(i)
			}
		}
		if activeAccZero != railIRNoVal && nid == activeAccZero {
			if nDry >= len(dry) {
				return -1
			}
			id := int8(nDry)
			dry[nDry] = dryNode{nid: nid, hoist: true, arg0: -1, arg1: -1, arg2: -1}
			nDry++
			return id
		}
		for di := 0; di < nDelays; di++ {
			if nid == delayPhiIDs[di] {
				if preUnroll > 1 {
					return -1
				}
				sr := checkVal(delaySrcIDs[di], depth+1)
				if sr < 0 || nDry >= len(dry) {
					return -1
				}
				if needScratch < 1 {
					needScratch = 1
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: sr, arg1: -1, arg2: -1}
				nDry++
				return id
			}
		}
		nd := &f.nodes[nid]
		if nd.dead || nd.typ != elemTyp {
			return -1
		}
		if nd.op == irCopy && nd.arg0 != railIRNoVal {
			return checkVal(nd.arg0, depth+1)
		}
		if ivk := findIVPhi(nid); ivk >= 0 {
			if elemTyp != mtI32 || preUnroll > 1 {
				return -1
			}
			if (rampMask&(1<<uint(ivk))) == 0 && bits.OnesCount8(rampMask) >= 6 {
				return -1
			}
			rampMask |= 1 << uint(ivk)
			usesIdx = true
			if nDry >= len(dry) {
				return -1
			}
			id := int8(nDry)
			dry[nDry] = dryNode{nid: nid, hoist: true, arg0: -1, arg1: -1, arg2: -1}
			nDry++
			return id
		}
		if nd.op.isConst() || isSIMDLoopInv(f, nid, hdrID, backPred, inLoop) {
			if nDry >= len(dry) {
				return -1
			}
			id := int8(nDry)
			dry[nDry] = dryNode{nid: nid, hoist: true, arg0: -1, arg1: -1, arg2: -1}
			nDry++
			return id
		}
		if nd.op == irPhi {
			if !isMultiBlock || nd.block == hdrID {
				return -1
			}
			pd := &f.phis[nd.arg0]
			if pd.inCount == 0 {
				return -1
			}
			cur := int8(-1)
			var lastLive uint16 = railIRNoVal
			for k := uint16(0); k < pd.inCount; k++ {
				if blkIdxOf(f.phiInputs[pd.inStart+uint32(k)].pred) >= 0 {
					lastLive = k
				}
			}
			if lastLive == railIRNoVal {
				return -1
			}
			for k := uint16(0); k < pd.inCount; k++ {
				inp := f.phiInputs[pd.inStart+uint32(k)]
				if blkIdxOf(inp.pred) < 0 {
					continue
				}
				vj := checkVal(inp.val, depth+1)
				if vj < 0 {
					return -1
				}
				if cur < 0 {
					cur = vj
					continue
				}
				ep := getDryEdgePred(inp.pred, nd.block)
				if ep == -2 || ep == -3 {
					return -1
				}
				if ep == -1 {
					cur = vj
					continue
				}
				if nDry >= len(dry) {
					return -1
				}
				if needScratch < 1 {
					needScratch = 1
				}
				id := int8(nDry)
				recNid := uint16(railIRNoVal)
				if k == lastLive {
					recNid = nid
				}
				dry[nDry] = dryNode{nid: recNid, arg0: vj, arg1: cur, arg2: ep}
				nDry++
				cur = id
			}
			return cur
		}
		if nd.op == irLoad {
			ldFl := nd.sub & irMemFlagMask
			ldSub := nd.sub &^ irMemFlagMask
			ldElemSz, okSub := simdMapLoadElemSz(ldSub, wantMemSub)
			if ((ldFl&^irMemScaleMask) != 0 && (ldFl&^irMemScaleMask) != irMemConstBaseFlag) || !okSub {
				return -1
			}
			if ldElemSz < elemSz && !isUncondBlk(nd.block) {
				return -1
			}
			if _, _, _, _, okL := matchSIMDMapMemAddr(f, nd, &ivs, nIVs, inLoop, ldElemSz, preUnroll); !okL {
				return -1
			}
			foundL := false
			for i := 0; i < nSeenLoads; i++ {
				if seenLoads[i] == nid {
					foundL = true
					break
				}
			}
			if !foundL {
				if nSeenLoads >= len(seenLoads) {
					return -1
				}
				seenLoads[nSeenLoads] = nid
				nSeenLoads++
			}
			if nDry >= len(dry) {
				return -1
			}
			maskArg := int8(-1)
			if isMultiBlock {
				bi := blkIdxOf(nd.block)
				if bi < 0 {
					return -1
				}
				bp := getDryBlkPred(bi)
				if bp == -2 || bp == -3 {
					return -1
				}
				maskArg = bp
			}
			id := int8(nDry)
			dry[nDry] = dryNode{nid: nid, arg0: maskArg, arg1: -1, arg2: -1}
			nDry++
			return id
		}
		switch elemTyp {
		case mtI32:
			switch nd.op {
			case irI32Add, irI32Sub, irI32Mul, irI32And, irI32Or, irI32Xor:
				a0 := checkVal(nd.arg0, depth+1)
				a1 := checkVal(nd.arg1, depth+1)
				if a0 < 0 || a1 < 0 || nDry >= len(dry) {
					return -1
				}
				isM := (nd.op == irI32And || nd.op == irI32Or || nd.op == irI32Xor) && dry[a0].isMask && dry[a1].isMask
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: a1, arg2: -1, isMask: isM}
				nDry++
				return id
			case irI32Shl, irI32ShrU, irI32ShrS:
				if nd.arg1 == railIRNoVal || f.nodes[nd.arg1].op != irConstI32 {
					return -1
				}
				a0 := checkVal(nd.arg0, depth+1)
				if a0 < 0 || nDry >= len(dry) {
					return -1
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: -1, arg2: -1}
				nDry++
				return id
			case irI32WrapI64:
				xID, d, okW := matchWrap64MagicDivU(f, nd)
				if !okW {
					return -1
				}
				a0 := checkVal(xID, depth+1)
				if a0 < 0 || nDry+2 >= len(dry) {
					return -1
				}
				if d&(d-1) == 0 {
					id := int8(nDry)
					dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: -1, arg2: -1}
					nDry++
					return id
				}
				if needScratch < 2 {
					needScratch = 2
				}
				mIdx := int8(nDry)
				dry[nDry] = dryNode{nid: railIRNoVal, hoist: true, arg0: -1, arg1: -1, arg2: -1}
				nDry++
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: mIdx, arg2: -1}
				nDry++
				return id
			case irI32Umulh, irI32Smulh:
				if nd.arg1 == railIRNoVal || f.nodes[nd.arg1].op != irConstI32 || nd.sub > 31 {
					return -1
				}
				a0 := checkVal(nd.arg0, depth+1)
				a1 := checkVal(nd.arg1, depth+1)
				if a0 < 0 || a1 < 0 || nDry >= len(dry) {
					return -1
				}
				if needScratch < 2 {
					needScratch = 2
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: a1, arg2: -1}
				nDry++
				return id
			case irI32DivS, irI32RemS:
				if nd.arg1 == railIRNoVal || f.nodes[nd.arg1].op != irConstI32 {
					return -1
				}
				c := int32(f.nodes[nd.arg1].imm64)
				if c < 2 {
					return -1
				}
				a0 := checkVal(nd.arg0, depth+1)
				if a0 < 0 || nDry >= len(dry) {
					return -1
				}
				isPow2 := (uint32(c) & (uint32(c) - 1)) == 0
				if isPow2 {
					if needScratch < 1 {
						needScratch = 1
					}
					id := int8(nDry)
					dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: -1, arg2: -1}
					nDry++
					return id
				}
				if needScratch < 2 {
					needScratch = 2
				}
				// Non-pow2 needs hoisted magicVec (+ cVec for rem_s).
				if nDry+2 >= len(dry) {
					return -1
				}
				mIdx := int8(nDry)
				dry[nDry] = dryNode{nid: railIRNoVal, hoist: true, arg0: -1, arg1: -1, arg2: -1}
				nDry++
				cIdx := int8(-1)
				if nd.op == irI32RemS {
					cIdx = checkVal(nd.arg1, depth+1)
					if cIdx < 0 {
						return -1
					}
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: mIdx, arg2: cIdx}
				nDry++
				return id
			case irI32DivU, irI32RemU:
				if nd.arg1 == railIRNoVal || f.nodes[nd.arg1].op != irConstI32 {
					return -1
				}
				c := uint32(f.nodes[nd.arg1].imm64)
				if c < 2 {
					return -1
				}
				a0 := checkVal(nd.arg0, depth+1)
				if a0 < 0 || nDry+2 >= len(dry) {
					return -1
				}
				if c&(c-1) == 0 {
					cIdx := int8(-1)
					if nd.op == irI32RemU {
						cIdx = int8(nDry)
						dry[nDry] = dryNode{nid: railIRNoVal, hoist: true, arg0: -1, arg1: -1, arg2: -1}
						nDry++
					}
					id := int8(nDry)
					dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: cIdx, arg2: -1}
					nDry++
					return id
				}
				if needScratch < 2 {
					needScratch = 2
				}
				mIdx := int8(nDry)
				dry[nDry] = dryNode{nid: railIRNoVal, hoist: true, arg0: -1, arg1: -1, arg2: -1}
				nDry++
				cIdx := int8(-1)
				if nd.op == irI32RemU {
					cIdx = checkVal(nd.arg1, depth+1)
					if cIdx < 0 {
						return -1
					}
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: mIdx, arg2: cIdx}
				nDry++
				return id
			case irI32Eq, irI32Ne, irI32LtS, irI32LeS, irI32GtS, irI32GeS,
				irI32LtU, irI32LeU, irI32GtU, irI32GeU:
				a0 := checkVal(nd.arg0, depth+1)
				a1 := checkVal(nd.arg1, depth+1)
				if a0 < 0 || a1 < 0 || nDry >= len(dry) {
					return -1
				}
				if nd.op == irI32Ne || nd.op == irI32LeS || nd.op == irI32GeS || nd.op == irI32LtU || nd.op == irI32GtU {
					needAllOnes = true
				}
				if nd.op >= irI32LtU && nd.op <= irI32GeU && needScratch < 1 {
					needScratch = 1
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: a1, arg2: -1, isMask: true}
				nDry++
				return id
			case irI32Eqz:
				a0 := checkVal(nd.arg0, depth+1)
				if a0 < 0 || nDry >= len(dry) {
					return -1
				}
				if dry[a0].isMask {
					needAllOnes = true
				} else {
					needZero = true
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: -1, arg2: -1, isMask: true}
				nDry++
				return id
			case irSelect:
				a0 := checkVal(nd.arg0, depth+1)
				a1 := checkVal(nd.arg1, depth+1)
				a2 := checkVal(nd.arg2, depth+1)
				if a0 < 0 || a1 < 0 || a2 < 0 || nDry >= len(dry) {
					return -1
				}
				if !dry[a2].isMask {
					needZero = true
					needAllOnes = true
				}
				if needScratch < 1 {
					needScratch = 1
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: a1, arg2: a2}
				nDry++
				return id
			default:
				return -1
			}
		case mtF32:
			switch nd.op {
			case irF32Add, irF32Sub, irF32Mul, irF32Div:
				a0 := checkVal(nd.arg0, depth+1)
				a1 := checkVal(nd.arg1, depth+1)
				if a0 < 0 || a1 < 0 || nDry >= len(dry) {
					return -1
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: a1, arg2: -1}
				nDry++
				return id
			case irF32Neg, irF32Abs, irF32Sqrt, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest:
				a0 := checkVal(nd.arg0, depth+1)
				if a0 < 0 || nDry >= len(dry) {
					return -1
				}
				if nd.op == irF32Neg || nd.op == irF32Abs {
					needNegMask = true
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: -1, arg2: -1}
				nDry++
				return id
			case irF32ConvertI32S:
				ldID := nd.arg0
				if ldID == railIRNoVal || int(ldID) >= len(f.nodes) {
					return -1
				}
				ld := &f.nodes[ldID]
				if ld.dead || ld.op != irLoad || !isUncondBlk(ld.block) {
					return -1
				}
				ldFl := ld.sub & irMemFlagMask
				ldSub := ld.sub &^ irMemFlagMask
				if ldSub != irMemI32 || ((ldFl&^irMemScaleMask) != 0 && (ldFl&^irMemScaleMask) != irMemConstBaseFlag) {
					return -1
				}
				if _, _, _, _, okL := matchSIMDMapMemAddr(f, ld, &ivs, nIVs, inLoop, 4, preUnroll); !okL {
					return -1
				}
				foundL := false
				for i := 0; i < nSeenLoads; i++ {
					if seenLoads[i] == ldID {
						foundL = true
						break
					}
				}
				if !foundL {
					if nSeenLoads >= len(seenLoads) {
						return -1
					}
					seenLoads[nSeenLoads] = ldID
					nSeenLoads++
				}
				if nDry >= len(dry) {
					return -1
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: -1, arg1: -1, arg2: -1}
				nDry++
				return id
			case irSelect:
				a0 := checkVal(nd.arg0, depth+1)
				a1 := checkVal(nd.arg1, depth+1)
				a2 := checkFPMask(nd.arg2, depth+1)
				if a0 < 0 || a1 < 0 || a2 < 0 || nDry >= len(dry) {
					return -1
				}
				if needScratch < 1 {
					needScratch = 1
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: a1, arg2: a2}
				nDry++
				return id
			default:
				return -1
			}
		case mtF64:
			switch nd.op {
			case irF64ConvertI32S:
				ldID := nd.arg0
				if ldID == railIRNoVal || int(ldID) >= len(f.nodes) {
					return -1
				}
				ld := &f.nodes[ldID]
				if ld.dead || ld.op != irLoad || !isUncondBlk(ld.block) {
					return -1
				}
				ldFl := ld.sub & irMemFlagMask
				ldSub := ld.sub &^ irMemFlagMask
				if ldSub != irMemI32 || ((ldFl&^irMemScaleMask) != 0 && (ldFl&^irMemScaleMask) != irMemConstBaseFlag) {
					return -1
				}
				if _, _, _, _, okL := matchSIMDMapMemAddr(f, ld, &ivs, nIVs, inLoop, 4, preUnroll); !okL {
					return -1
				}
				foundL := false
				for i := 0; i < nSeenLoads; i++ {
					if seenLoads[i] == ldID {
						foundL = true
						break
					}
				}
				if !foundL {
					if nSeenLoads >= len(seenLoads) {
						return -1
					}
					seenLoads[nSeenLoads] = ldID
					nSeenLoads++
				}
				if nDry >= len(dry) {
					return -1
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: -1, arg1: -1, arg2: -1}
				nDry++
				return id
			case irF64Add, irF64Sub, irF64Mul, irF64Div:
				a0 := checkVal(nd.arg0, depth+1)
				a1 := checkVal(nd.arg1, depth+1)
				if a0 < 0 || a1 < 0 || nDry >= len(dry) {
					return -1
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: a1, arg2: -1}
				nDry++
				return id
			case irF64Neg, irF64Abs, irF64Sqrt, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest:
				a0 := checkVal(nd.arg0, depth+1)
				if a0 < 0 || nDry >= len(dry) {
					return -1
				}
				if nd.op == irF64Neg || nd.op == irF64Abs {
					needNegMask = true
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: -1, arg2: -1}
				nDry++
				return id
			case irSelect:
				a0 := checkVal(nd.arg0, depth+1)
				a1 := checkVal(nd.arg1, depth+1)
				a2 := checkFPMask(nd.arg2, depth+1)
				if a0 < 0 || a1 < 0 || a2 < 0 || nDry >= len(dry) {
					return -1
				}
				if needScratch < 1 {
					needScratch = 1
				}
				id := int8(nDry)
				dry[nDry] = dryNode{nid: nid, arg0: a0, arg1: a1, arg2: a2}
				nDry++
				return id
			default:
				return -1
			}
		}
		return -1
	}

	var dryRoots [4]int8
	for si := 0; si < nStores; si++ {
		r := checkVal(f.nodes[storeIDs[si]].arg1, 0)
		if r < 0 {
			return plan, false
		}
		dryRoots[si] = r
	}
	var dryAccs [2]int8
	for ai := 0; ai < nAccs; ai++ {
		activeAccZero = accPhiIDs[ai]
		r := checkVal(accDeltaIDs[ai], 0)
		activeAccZero = railIRNoVal
		if r < 0 {
			return plan, false
		}
		dryAccs[ai] = r
	}
	var dryDelays [2]int8
	for di := 0; di < nDelays; di++ {
		r := checkVal(delaySrcIDs[di], 0)
		if r < 0 {
			return plan, false
		}
		dryDelays[di] = r
	}
	nUnseenGuardLoads := 0
	for gi := 0; gi < nTrapGuards; gi++ {
		if !trapGuards[gi].fromLoad {
			continue
		}
		gnid := guardLoadNIDs[gi]
		dup := false
		for pj := 0; pj < gi; pj++ {
			if trapGuards[pj].fromLoad && guardLoadNIDs[pj] == gnid {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		seen := false
		for si := 0; si < nSeenLoads; si++ {
			if seenLoads[si] == gnid {
				seen = true
				break
			}
		}
		if !seen {
			nUnseenGuardLoads++
		}
	}
	if nSeenLoads*int(preUnroll)+nUnseenGuardLoads != nLoads || (nSeenLoads == 0 && !usesIdx) {
		return plan, false
	}

	// Dry-run YMM register budget (must fit in <= 14 YMMs; excess constants/invariants
	// spill to a 4B/8B broadcast stack pool using 2 on-demand load-scratch YMMs).
	for i := 0; i < nDry; i++ {
		if dry[i].arg0 >= 0 {
			dry[dry[i].arg0].uses++
		}
		if dry[i].arg1 >= 0 {
			dry[dry[i].arg1].uses++
		}
		if dry[i].arg2 >= 0 {
			dry[dry[i].arg2].uses++
		}
	}
	for si := 0; si < nStores; si++ {
		dry[dryRoots[si]].uses++
	}
	for ai := 0; ai < nAccs; ai++ {
		dry[dryAccs[ai]].uses++
	}
	for di := 0; di < nDelays; di++ {
		dry[dryDelays[di]].uses++
	}
	if hasNarrowStore && needScratch < 2 {
		needScratch = 2
	}
	baseYMM := needScratch + nAccs + nDelays
	if needNegMask {
		baseYMM++
	}
	if needAllOnes {
		baseYMM++
	}
	if needZero {
		baseYMM++
	}
	if usesIdx {
		nRamp := bits.OnesCount8(rampMask)
		baseYMM += nRamp
		if nRamp == 1 {
			baseYMM++ // step8YMM only kept in register for single ramp IV
		}
	}
	nHoistConst := 0
	for i := 0; i < nDry; i++ {
		if dry[i].hoist && findIVPhi(dry[i].nid) < 0 {
			nHoistConst++
		}
	}
	liveTemp := 0
	peakTemp := 0
	var rem [124]int16
	for i := 0; i < nDry; i++ {
		rem[i] = dry[i].uses
	}
	for i := 0; i < nDry; i++ {
		if dry[i].hoist || dry[i].uses == 0 {
			continue
		}
		freed := 0
		dec := func(a int8) {
			if a >= 0 {
				rem[a]--
				if rem[a] == 0 && !dry[a].hoist {
					freed++
				}
			}
		}
		dec(dry[i].arg0)
		dec(dry[i].arg1)
		dec(dry[i].arg2)
		if freed == 0 {
			liveTemp++
			if liveTemp > peakTemp {
				peakTemp = liveTemp
			}
		} else if freed > 1 {
			liveTemp -= freed - 1
		}
	}
	maxYMM := 14
	if elemTyp == mtI32 {
		maxYMM = 16
	}
	spillBase := baseYMM
	if needAllOnes {
		spillBase--
	}
	if needZero {
		spillBase--
	}
	if baseYMM+nHoistConst+peakTemp > maxYMM && !(elemTyp == mtI32 && spillBase+5 <= maxYMM) && spillBase+2+peakTemp > maxYMM {
		return plan, false
	}

	plan = simdMapPlan{
		bodyID:     bodyID,
		condBlk:    condBlk,
		nLoopBlks:  nLoopBlks,
		loopBlks:   loopBlks,
		twoBlock:   twoBlock,
		preIncCond: preIncCond,
		ivs:        ivs,
		nIVs:      nIVs,
		condIV:    condIV,
		rampMask:  rampMask,
		cmpOp:     op,
		limNode:   limNode,
		elemTyp:   elemTyp,
		elemSz:    elemSz,
		preUnroll: preUnroll,
		nStores:     nStores,
		storeIDs:    storeIDs,
		storeMemSub: storeMemSub,
		storeElemSz: storeElemSz,
		nTrapGuards: nTrapGuards,
		trapGuards:  trapGuards,
		dstIV:       dstIV,
		dstBase:    dstBase,
		dstAddC:    dstAddC,
		dstMemOff:  dstMemOff,
		nAccs:       nAccs,
		accPhiIDs:   accPhiIDs,
		accDeltaIDs: accDeltaIDs,
		nDelays:     nDelays,
		delayPhiIDs: delayPhiIDs,
		delaySrcIDs: delaySrcIDs,
	}
	return plan, true
}

func (f *irFunc) isSIMDMapLoop(hdrID uint16) bool {
	_, ok := f.matchSIMDMapLoop(hdrID)
	return ok
}

// tryEmitSIMDMapPreLoop emits a 256-bit AVX2 32B/iter elementwise map pre-loop
// (i32x8, f32x8, or f64x4) for a 1- or 2-store DAG. Leaves >= 1 scalar iteration.
func (e *irEmitter) tryEmitSIMDMapPreLoop(hdrID uint16) int {
	if !e.f.guardMode || !e.f.cpuHas(shared.AMD64AVX2) {
		return -1
	}
	plan, ok := e.ir.matchSIMDMapLoop(hdrID)
	if !ok {
		return -1
	}
	hdr := &e.ir.blocks[hdrID]
	isBadGP := func(r Reg) bool {
		return r == regNone || r == RAX || r == RDX || r == RSP || r == RBX
	}
	var ivRegs [6]Reg
	for k := 0; k < plan.nIVs; k++ {
		r := e.ir.nodes[plan.ivs[k].phiID].physReg
		if isBadGP(r) {
			return -1
		}
		ivRegs[k] = r
	}
	condReg := ivRegs[plan.condIV]
	var accRegs [2]Reg
	for ai := 0; ai < plan.nAccs; ai++ {
		r := e.ir.nodes[plan.accPhiIDs[ai]].physReg
		if isBadGP(r) {
			return -1
		}
		for k := 0; k < plan.nIVs; k++ {
			if ivRegs[k] == r {
				return -1
			}
		}
		for aj := 0; aj < ai; aj++ {
			if accRegs[aj] == r {
				return -1
			}
		}
		accRegs[ai] = r
	}
	var delayRegs [2]Reg
	for di := 0; di < plan.nDelays; di++ {
		r := e.ir.nodes[plan.delayPhiIDs[di]].physReg
		if isBadGP(r) {
			return -1
		}
		for k := 0; k < plan.nIVs; k++ {
			if ivRegs[k] == r {
				return -1
			}
		}
		for ai := 0; ai < plan.nAccs; ai++ {
			if accRegs[ai] == r {
				return -1
			}
		}
		for dj := 0; dj < di; dj++ {
			if delayRegs[dj] == r {
				return -1
			}
		}
		delayRegs[di] = r
	}
	limIsConst := true
	limConst := uint32(0)
	limReg := Reg(regNone)
	if plan.limNode != railIRNoVal {
		ln := &e.ir.nodes[plan.limNode]
		if ln.op.isConst() {
			limConst = uint32(ln.imm64)
		} else {
			if isBadGP(ln.physReg) || ln.physReg == condReg {
				return -1
			}
			limIsConst = false
			limReg = ln.physReg
		}
	}

	type srcSpec struct {
		ivIdx     int8
		baseNode  uint16
		baseReg   Reg
		addConst  uint32
		memOff    uint32
		memSub    uint8
		elemSz    int64
		ptrReg    Reg
		relDisp   int32
		sharedIdx int8 // >=0 if shares ptrReg with an earlier src (same ivIdx, baseNode, elemSz, memOff==0)
	}
	var srcs [16]srcSpec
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
		if bn != railIRNoVal {
			br = e.ir.nodes[bn].physReg
			if isBadGP(br) {
				return -1, false
			}
		}
		idx := nSrcs
		srcs[idx] = srcSpec{ivIdx: ivIdx, baseNode: bn, baseReg: br, addConst: addC, memOff: memOff, memSub: memSub, elemSz: srcElemSz, ptrReg: regNone, sharedIdx: -1}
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
			return -1
		}
		dstSrcIdx[si] = di
	}

	type mapNode struct {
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
	var nodes [124]mapNode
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
				ub := &e.ir.blocks[plan.loopBlks[u]]
				if ub.term == irTermJump {
					if blkIdxOf(ub.succ0) > bi {
						jumpedOver = true
					}
				} else if ub.term == irTermBranch && plan.loopBlks[u] != plan.condBlk {
					if blkIdxOf(ub.succ0) > bi || blkIdxOf(ub.succ1) > bi {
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
	var getEdgePred func(predBid, dstBid uint16) int8
	getEdgePred = func(predBid, dstBid uint16) int8 {
		pi := blkIdxOf(predBid)
		if pi < 0 {
			return -1
		}
		pb := &e.ir.blocks[predBid]
		otherSucc := pb.succ1
		if pb.succ0 != dstBid {
			otherSucc = pb.succ0
		}
		if pb.term == irTermJump || (pb.succ0 == dstBid && pb.succ1 == dstBid) || blkIdxOf(otherSucc) < 0 {
			return getBlkPred(pi)
		}
		which := 1
		if pb.succ0 == dstBid {
			which = 0
		}
		if edgePred[pi][which] != -2 {
			return edgePred[pi][which]
		}
		bp := getBlkPred(pi)
		if !dagOK {
			return -2
		}
		cm := buildAsMask(pb.termCond)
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
						nodes[idx] = mapNode{kind: posKind, nid: railIRNoVal, arg0: nodes[cm].arg0, arg1: nodes[cm].arg1, arg2: -1, isMask: true}
					} else {
						needAllOnes = true
						nodes[idx] = mapNode{kind: mapEqz, nid: railIRNoVal, arg0: cm, arg1: -1, arg2: -1, isMask: true}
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
			nodes[idx] = mapNode{kind: kind, nid: railIRNoVal, arg0: bp, arg1: cm, arg2: -1, isMask: true}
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
			pb := &e.ir.blocks[pr]
			if !((pb.term == irTermJump && pb.succ0 == bid) || (pb.term == irTermBranch && (pb.succ0 == bid || pb.succ1 == bid))) {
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
				nodes[idx] = mapNode{kind: mapOr, nid: railIRNoVal, arg0: acc, arg1: ep, arg2: -1, isMask: true}
				nNodes++
				acc = int8(idx)
			}
		}
		blkPred[bi] = acc
		return acc
	}

	activeAccZero := uint16(railIRNoVal)
	buildVal = func(nid uint16) int8 {
		if !dagOK || nid == railIRNoVal || int(nid) >= len(e.ir.nodes) {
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
			nodes[idx] = mapNode{kind: mapConst, nid: nid, arg0: -1, arg1: -1, arg2: -1, imm64: 0}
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
				nodes[idx] = mapNode{kind: mapDelayShift, nid: nid, arg0: sr, arg1: -1, arg2: -1, shiftImm: uint8(di)}
				nNodes++
				return int8(idx)
			}
		}
		nd := &e.ir.nodes[nid]
		if nd.dead || nd.typ != plan.elemTyp {
			dagOK = false
			return -1
		}
		if nd.op == irCopy && nd.arg0 != railIRNoVal {
			if inLoop(nd.block) || e.ir.nodes[nd.arg0].op.isConst() {
				return buildVal(nd.arg0)
			}
		}
		if plan.rampMask != 0 {
			for ivk := 0; ivk < plan.nIVs; ivk++ {
				if (plan.rampMask&(1<<uint(ivk))) != 0 && nid == plan.ivs[ivk].phiID {
					if plan.elemTyp != mtI32 || nNodes >= len(nodes) {
						dagOK = false
						return -1
					}
					usesIdx = true
					idx := nNodes
					nodes[idx] = mapNode{kind: mapIdx, nid: nid, arg0: -1, arg1: -1, arg2: -1, srcIdx: int8(ivk)}
					nNodes++
					return int8(idx)
				}
			}
		}
		if nd.op.isConst() {
			if nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			idx := nNodes
			nodes[idx] = mapNode{kind: mapConst, nid: nid, arg0: -1, arg1: -1, arg2: -1, imm64: nd.imm64}
			nNodes++
			return int8(idx)
		}
		if isSIMDLoopInv(e.ir, nid, hdrID, plan.loopBlks[plan.nLoopBlks-1], inLoop) {
			if nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			if nd.physReg != regNone {
				if !plan.elemTyp.isFloat() && isBadGP(nd.physReg) {
					dagOK = false
					return -1
				}
				idx := nNodes
				nodes[idx] = mapNode{kind: mapInv, nid: nid, arg0: -1, arg1: -1, arg2: -1, invReg: nd.physReg}
				nNodes++
				return int8(idx)
			}
			if nd.homeSlot != railIRNoSlot {
				idx := nNodes
				nodes[idx] = mapNode{kind: mapInv, nid: nid, arg0: -1, arg1: -1, arg2: -1, invReg: regNone, invOff: e.spillOff(nd.homeSlot)}
				nNodes++
				return int8(idx)
			}
			dagOK = false
			return -1
		}
		if nd.op == irPhi {
			if !isMultiBlock || nd.block == hdrID {
				dagOK = false
				return -1
			}
			pd := &e.ir.phis[nd.arg0]
			if pd.inCount == 0 {
				dagOK = false
				return -1
			}
			cur := int8(-1)
			var lastLive uint16 = railIRNoVal
			for k := uint16(0); k < pd.inCount; k++ {
				if blkIdxOf(e.ir.phiInputs[pd.inStart+uint32(k)].pred) >= 0 {
					lastLive = k
				}
			}
			if lastLive == railIRNoVal {
				dagOK = false
				return -1
			}
			for k := uint16(0); k < pd.inCount; k++ {
				inp := e.ir.phiInputs[pd.inStart+uint32(k)]
				if blkIdxOf(inp.pred) < 0 {
					continue
				}
				vj := buildAsInt(inp.val)
				if !dagOK {
					return -1
				}
				if cur < 0 {
					cur = vj
					continue
				}
				ep := getEdgePred(inp.pred, nd.block)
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
				nodes[idx] = mapNode{kind: mapSelect, nid: recNid, arg0: vj, arg1: cur, arg2: ep}
				nNodes++
				cur = int8(idx)
			}
			return cur
		}
		if nd.op == irLoad {
			fl := nd.sub & irMemFlagMask
			ldSub := nd.sub &^ irMemFlagMask
			ldElemSz, okSub := simdMapLoadElemSz(ldSub, wantMemSub)
			if ((fl&^irMemScaleMask) != 0 && (fl&^irMemScaleMask) != irMemConstBaseFlag) || !okSub {
				dagOK = false
				return -1
			}
			liv, bn, addC, lmo, okL := matchSIMDMapMemAddr(e.ir, nd, &plan.ivs, plan.nIVs, inLoop, ldElemSz, plan.preUnroll)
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
				bi := blkIdxOf(nd.block)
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
			nodes[idx] = mapNode{kind: kind, nid: nid, arg0: maskArg, arg1: -1, arg2: -1, srcIdx: sIdx}
			nNodes++
			return int8(idx)
		}

		switch plan.elemTyp {
		case mtI32:
			switch nd.op {
			case irI32Add, irI32Sub, irI32Mul:
				a0 := buildAsInt(nd.arg0)
				a1 := buildAsInt(nd.arg1)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				k := mapAdd
				if nd.op == irI32Sub {
					k = mapSub
				} else if nd.op == irI32Mul {
					k = mapMul
				}
				idx := nNodes
				nodes[idx] = mapNode{kind: k, nid: nid, arg0: a0, arg1: a1, arg2: -1}
				nNodes++
				return int8(idx)
			case irI32And, irI32Or, irI32Xor:
				r0 := buildVal(nd.arg0)
				r1 := buildVal(nd.arg1)
				if !dagOK {
					return -1
				}
				isM := false
				if nodes[r0].isMask && nodes[r1].isMask {
					isM = true
				} else {
					if nodes[r0].isMask {
						r0 = buildAsInt(nd.arg0)
					}
					if nodes[r1].isMask {
						r1 = buildAsInt(nd.arg1)
					}
				}
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				k := mapAnd
				if nd.op == irI32Or {
					k = mapOr
				} else if nd.op == irI32Xor {
					k = mapXor
				}
				idx := nNodes
				nodes[idx] = mapNode{kind: k, nid: nid, arg0: r0, arg1: r1, arg2: -1, isMask: isM}
				nNodes++
				return int8(idx)
			case irI32Shl, irI32ShrU, irI32ShrS:
				if nd.arg1 == railIRNoVal || e.ir.nodes[nd.arg1].op != irConstI32 {
					dagOK = false
					return -1
				}
				a0 := buildAsInt(nd.arg0)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				k := mapShlImm
				if nd.op == irI32ShrU {
					k = mapShrUImm
				} else if nd.op == irI32ShrS {
					k = mapShrSImm
				}
				idx := nNodes
				nodes[idx] = mapNode{kind: k, nid: nid, arg0: a0, arg1: -1, arg2: -1, shiftImm: byte(uint32(e.ir.nodes[nd.arg1].imm64) & 31)}
				nNodes++
				return int8(idx)
			case irI32Umulh, irI32Smulh:
				if nd.arg1 == railIRNoVal || e.ir.nodes[nd.arg1].op != irConstI32 || nd.sub > 31 {
					dagOK = false
					return -1
				}
				a0 := buildAsInt(nd.arg0)
				a1 := buildAsInt(nd.arg1)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				if needScratch < 2 {
					needScratch = 2
				}
				k := mapUmulh
				if nd.op == irI32Smulh {
					k = mapSmulh
				}
				idx := nNodes
				nodes[idx] = mapNode{kind: k, nid: nid, arg0: a0, arg1: a1, arg2: -1, shiftImm: nd.sub}
				nNodes++
				return int8(idx)
			case irI32WrapI64:
				xID, c, okW := matchWrap64MagicDivU(e.ir, nd)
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
					nodes[idx] = mapNode{kind: mapShrUImm, nid: nid, arg0: a0, arg1: -1, arg2: -1, shiftImm: byte(bits.TrailingZeros32(c))}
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
					nodes[nNodes] = mapNode{kind: mapConst, nid: railIRNoVal, arg0: -1, arg1: -1, arg2: -1, imm64: mU64}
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
				nodes[idx] = mapNode{kind: mapDivUConst, nid: nid, arg0: a0, arg1: mIdx, arg2: -1, shiftImm: shFlag}
				nNodes++
				return int8(idx)
			case irI32DivS, irI32RemS:
				if nd.arg1 == railIRNoVal || e.ir.nodes[nd.arg1].op != irConstI32 {
					dagOK = false
					return -1
				}
				c := int32(e.ir.nodes[nd.arg1].imm64)
				if c < 2 {
					dagOK = false
					return -1
				}
				a0 := buildAsInt(nd.arg0)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				if (uint32(c) & (uint32(c) - 1)) == 0 {
					if needScratch < 1 {
						needScratch = 1
					}
					k := mapDivSPow2
					if nd.op == irI32RemS {
						k = mapRemSPow2
					}
					idx := nNodes
					nodes[idx] = mapNode{kind: k, nid: nid, arg0: a0, arg1: -1, arg2: -1, shiftImm: byte(bits.TrailingZeros32(uint32(c)))}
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
					nodes[nNodes] = mapNode{kind: mapConst, nid: railIRNoVal, arg0: -1, arg1: -1, arg2: -1, imm64: mU64}
					nNodes++
				}
				cIdx := int8(-1)
				k := mapDivSConst
				if nd.op == irI32RemS {
					k = mapRemSConst
					cIdx = buildAsInt(nd.arg1)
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
				nodes[idx] = mapNode{kind: k, nid: nid, arg0: a0, arg1: mIdx, arg2: cIdx, shiftImm: shFlag}
				nNodes++
				return int8(idx)
			case irI32DivU, irI32RemU:
				if nd.arg1 == railIRNoVal || e.ir.nodes[nd.arg1].op != irConstI32 {
					dagOK = false
					return -1
				}
				c := uint32(e.ir.nodes[nd.arg1].imm64)
				if c < 2 {
					dagOK = false
					return -1
				}
				a0 := buildAsInt(nd.arg0)
				if !dagOK {
					return -1
				}
				if c&(c-1) == 0 {
					if nd.op == irI32DivU {
						if nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						idx := nNodes
						nodes[idx] = mapNode{kind: mapShrUImm, nid: nid, arg0: a0, arg1: -1, arg2: -1, shiftImm: byte(bits.TrailingZeros32(c))}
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
						nodes[nNodes] = mapNode{kind: mapConst, nid: railIRNoVal, arg0: -1, arg1: -1, arg2: -1, imm64: mU64}
						nNodes++
					}
					if nNodes >= len(nodes) {
						dagOK = false
						return -1
					}
					idx := nNodes
					nodes[idx] = mapNode{kind: mapAnd, nid: nid, arg0: a0, arg1: mIdx, arg2: -1}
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
					nodes[nNodes] = mapNode{kind: mapConst, nid: railIRNoVal, arg0: -1, arg1: -1, arg2: -1, imm64: mU64}
					nNodes++
				}
				cIdx := int8(-1)
				k := mapDivUConst
				if nd.op == irI32RemU {
					k = mapRemUConst
					cIdx = buildAsInt(nd.arg1)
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
				nodes[idx] = mapNode{kind: k, nid: nid, arg0: a0, arg1: mIdx, arg2: cIdx, shiftImm: shFlag}
				nNodes++
				return int8(idx)
			case irI32Eq, irI32Ne, irI32LtS, irI32LeS, irI32GtS, irI32GeS,
				irI32LtU, irI32LeU, irI32GtU, irI32GeU:
				a0 := buildAsInt(nd.arg0)
				a1 := buildAsInt(nd.arg1)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				var k mapOpKind
				switch nd.op {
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
				nodes[idx] = mapNode{kind: k, nid: nid, arg0: a0, arg1: a1, arg2: -1, isMask: true}
				nNodes++
				return int8(idx)
			case irI32Eqz:
				r0 := buildVal(nd.arg0)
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
				nodes[idx] = mapNode{kind: mapEqz, nid: nid, arg0: r0, arg1: -1, arg2: -1, isMask: true}
				nNodes++
				return int8(idx)
			case irSelect:
				a0 := buildAsInt(nd.arg0)
				a1 := buildAsInt(nd.arg1)
				a2 := buildAsMask(nd.arg2)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				if needScratch < 1 {
					needScratch = 1
				}
				idx := nNodes
				nodes[idx] = mapNode{kind: mapSelect, nid: nid, arg0: a0, arg1: a1, arg2: a2}
				nNodes++
				return int8(idx)
			default:
				dagOK = false
				return -1
			}
		case mtF32, mtF64:
			if (plan.elemTyp == mtF64 && nd.op == irF64ConvertI32S) || (plan.elemTyp == mtF32 && nd.op == irF32ConvertI32S) {
				ldID := nd.arg0
				if ldID == railIRNoVal || int(ldID) >= len(e.ir.nodes) {
					dagOK = false
					return -1
				}
				ld := &e.ir.nodes[ldID]
				ldFl := ld.sub & irMemFlagMask
				ldSub := ld.sub &^ irMemFlagMask
				if ld.dead || ld.op != irLoad || ldSub != irMemI32 ||
					((ldFl&^irMemScaleMask) != 0 && (ldFl&^irMemScaleMask) != irMemConstBaseFlag) {
					dagOK = false
					return -1
				}
				liv, bn, addC, lmo, okL := matchSIMDMapMemAddr(e.ir, ld, &plan.ivs, plan.nIVs, inLoop, 4, plan.preUnroll)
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
				nodes[idx] = mapNode{kind: mapLoad, nid: nid, arg0: -1, arg1: -1, arg2: -1, srcIdx: sIdx}
				nNodes++
				return int8(idx)
			}
			if nd.op == irSelect {
				var buildFPMask func(cid uint16) int8
				buildFPMask = func(cid uint16) int8 {
					if !dagOK || cid == railIRNoVal || int(cid) >= len(e.ir.nodes) {
						dagOK = false
						return -1
					}
					for i := 0; i < nNodes; i++ {
						if nodes[i].nid == cid {
							return int8(i)
						}
					}
					cn := &e.ir.nodes[cid]
					var pred byte
					isCmp := false
					switch cn.op {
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
						a0 := buildVal(cn.arg0)
						a1 := buildVal(cn.arg1)
						if !dagOK || nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						idx := nNodes
						nodes[idx] = mapNode{kind: mapFCmp, nid: cid, arg0: a0, arg1: a1, arg2: -1, shiftImm: pred, isMask: true}
						nNodes++
						return int8(idx)
					}
					switch cn.op {
					case irI32And, irI32Or, irI32Xor:
						a0 := buildFPMask(cn.arg0)
						a1 := buildFPMask(cn.arg1)
						if !dagOK || nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						k := mapAnd
						if cn.op == irI32Or {
							k = mapOr
						} else if cn.op == irI32Xor {
							k = mapXor
						}
						idx := nNodes
						nodes[idx] = mapNode{kind: k, nid: cid, arg0: a0, arg1: a1, arg2: -1, isMask: true}
						nNodes++
						return int8(idx)
					case irI32Eqz:
						a0 := buildFPMask(cn.arg0)
						if !dagOK || nNodes >= len(nodes) {
							dagOK = false
							return -1
						}
						needAllOnes = true
						idx := nNodes
						nodes[idx] = mapNode{kind: mapEqz, nid: cid, arg0: a0, arg1: -1, arg2: -1, isMask: true}
						nNodes++
						return int8(idx)
					}
					dagOK = false
					return -1
				}
				a0 := buildVal(nd.arg0)
				a1 := buildVal(nd.arg1)
				a2 := buildFPMask(nd.arg2)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				if needScratch < 1 {
					needScratch = 1
				}
				idx := nNodes
				nodes[idx] = mapNode{kind: mapSelect, nid: nid, arg0: a0, arg1: a1, arg2: a2}
				nNodes++
				return int8(idx)
			}
			var k mapOpKind
			var shImm byte
			unary := false
			switch nd.op {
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
			a0 := buildVal(nd.arg0)
			a1 := int8(-1)
			if !unary {
				a1 = buildVal(nd.arg1)
			}
			if !dagOK || nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			idx := nNodes
			nodes[idx] = mapNode{kind: k, nid: nid, arg0: a0, arg1: a1, arg2: -1, shiftImm: shImm}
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
		nodes[idx] = mapNode{kind: mapMaskToBool, nid: railIRNoVal, arg0: r, arg1: -1, arg2: -1}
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
		nodes[idx] = mapNode{kind: mapBoolToMask, nid: railIRNoVal, arg0: r, arg1: -1, arg2: -1, isMask: true}
		nNodes++
		return int8(idx)
	}

	var rootIdx [4]int8
	for si := 0; si < plan.nStores; si++ {
		if plan.elemTyp == mtI32 {
			rootIdx[si] = buildAsInt(e.ir.nodes[plan.storeIDs[si]].arg1)
		} else {
			rootIdx[si] = buildVal(e.ir.nodes[plan.storeIDs[si]].arg1)
		}
	}
	var accDeltaIdx [2]int8
	for ai := 0; ai < plan.nAccs; ai++ {
		activeAccZero = plan.accPhiIDs[ai]
		accDeltaIdx[ai] = buildAsInt(plan.accDeltaIDs[ai])
		activeAccZero = railIRNoVal
		if !dagOK || accDeltaIdx[ai] < 0 {
			return -1
		}
	}
	var delaySrcIdx [2]int8
	for di := 0; di < plan.nDelays; di++ {
		delaySrcIdx[di] = buildAsInt(plan.delaySrcIDs[di])
		if !dagOK || delaySrcIdx[di] < 0 {
			return -1
		}
	}
	if !dagOK {
		return -1
	}

	// Ensure every non-trap-guard irLoad in loopBlks was consumed by our DAG.
	bodyLoads := 0
	for bi := 0; bi < plan.nLoopBlks; bi++ {
		if bi == 0 && plan.twoBlock {
			continue
		}
		for _, nid := range e.ir.blocks[plan.loopBlks[bi]].nodes {
			nd := &e.ir.nodes[nid]
			if !nd.dead && nd.op == irLoad {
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
		return -1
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

	// Allocate YMM registers for DAG nodes from free XMM pool, borrowing live or
	// callee-saved XMMs via 128-bit VMovdqu save/restore outside the loop when needed.
	usedFP := uint32(hdr.loopLiveFP)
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
		if bn != railIRNoVal && !e.ir.nodes[bn].op.isConst() {
			r := e.ir.nodes[bn].physReg
			if r != regNone {
				if isBadGP(r) {
					return -1
				}
				guardBoundRegs[gi] = r
				loopUsedGP |= 1 << uint(r)
			} else if e.ir.nodes[bn].homeSlot < 0 {
				return -1
			} else {
				guardBoundRegs[gi] = regNone
			}
		} else {
			guardBoundRegs[gi] = regNone
		}
	}
	usedGP := uint32(hdr.loopLiveGP) | loopUsedGP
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
				e.ir.simdClobGP = e.ir.simdClobGP.add(extra)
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
					e.ir.simdClobGP = e.ir.simdClobGP.add(r)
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

	// Reject true intra-vector RAW dependence (-32 < signedDiff < 0) on any
	// shared pointer register BEFORE emitting any prologue/push instructions.
	for si := 0; si < plan.nStores; si++ {
		di := int(dstSrcIdx[si])
		for s := 0; s < nSrcs; s++ {
			if s == di {
				continue
			}
			isStore := false
			for sj := 0; sj < plan.nStores; sj++ {
				if int(dstSrcIdx[sj]) == s {
					isStore = true
					break
				}
			}
			if isStore {
				continue
			}
			if srcs[s].ptrReg == srcs[di].ptrReg {
				signedDiff := int64(srcs[s].relDisp) - int64(srcs[di].relDisp)
				if signedDiff < 0 && signedDiff > -32 {
					return -1
				}
			}
		}
	}

	// Mark all non-saved YMM registers as clobbered by SIMD.
	for i := 0; i < nNodes; i++ {
		if r := nodeVReg[i]; r != regNone && savedXMMIdx[r] < 0 {
			e.ir.simdClobFP = e.ir.simdClobFP.add(r)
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
	for _, r := range [...]Reg{scratch0, scratch1, cTmp0, cTmp1, negMaskReg, allOnesYMM, zeroYMM, step8YMM, stepTmp, accYMM[0], accYMM[1]} {
		if r != regNone && savedXMMIdx[r] < 0 {
			e.ir.simdClobFP = e.ir.simdClobFP.add(r)
		}
	}

	a := e.f.a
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
	checkWrapSrc := func(pr Reg, srcSh byte, masked bool) {
		checkMemBound := func(extraPopRAX bool) {
			if !masked {
				return
			}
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
		masked := srcMasked[s]
		if srcs[s].sharedIdx >= 0 {
			pr := srcs[s].ptrReg
			if srcs[s].relDisp > 0 {
				a.AluRI(0, pr, srcs[s].relDisp, false)
				addBail(a.JccPlaceholder(condB))
				checkWrapSrc(pr, srcSh, masked)
				a.AluRI(5, pr, srcs[s].relDisp, false)
			} else if srcs[s].relDisp < 0 {
				a.AluRI(5, pr, -srcs[s].relDisp, false)
				addBail(a.JccPlaceholder(condB))
				checkWrapSrc(pr, srcSh, masked)
				a.AluRI(0, pr, -srcs[s].relDisp, false)
			} else if masked {
				checkWrapSrc(pr, srcSh, true)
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
		checkWrapSrc(pr, srcSh, masked)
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
					if signedDiff >= 0 || signedDiff <= -vecBytes {
						continue
					}
					// True intra-vector RAW dependence (-vecBytes < signedDiff < 0): cannot vectorize.
					return -1
				}
				diff := signedDiff
				if diff < 0 {
					diff = -diff
				}
				if diff == 0 {
					// Two distinct stores (or a cross-store load) at the exact same address:
					// cannot safely reorder loads before stores.
					return -1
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
			if !bothStores && plan.nStores == 1 && srcs[s].elemSz == srcs[di].elemSz {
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
			if !bothStores && plan.nStores == 1 && srcs[s].elemSz == srcs[di].elemSz {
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
		} else if e.ir.nodes[tg.boundNode].op.isConst() {
			c := uint32(e.ir.nodes[tg.boundNode].imm64)
			if c == 0 {
				a.XorSelf32(guardTmp0)
			} else {
				a.MovImm32(guardTmp0, int32(c))
			}
		} else if guardBoundRegs[gi] != regNone {
			a.MovRegReg32(guardTmp0, guardBoundRegs[gi])
		} else {
			a.Load32(guardTmp0, RSP, e.spillOff(e.ir.nodes[tg.boundNode].homeSlot)+int32(8*nSaved))
		}
		if tg.fromLoad {
			if tg.boundNode != railIRNoVal && tg.addOff != 0 {
				a.AluRI(0, guardTmp0, int32(tg.addOff), false)
			}
			if tg.memOff != 0 {
				a.AluRI(0, guardTmp0, int32(tg.memOff), false)
				addBail(a.JccPlaceholder(condB))
			}
			// Ensure [guardTmp0, guardTmp0+4) does not overflow 32-bit.
			a.AluRI(7, guardTmp0, -4, false) // cmp guardTmp0, 0xFFFFFFFC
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
	if usesIdx {
		a.Push(RAX)
		needStackRamp := false
		for r := 0; r < nIdxNodes; r++ {
			st := plan.ivs[nodes[idxNodeIdxs[r]].srcIdx].step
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
			rampStep := plan.ivs[ivk].step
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
			a.MovImm32(RAX, int32(8*plan.ivs[ivk].step))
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
				a.MovImm32(RAX, int32(8*plan.ivs[ivk].step))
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
		hTmp := Reg(0)
		for hTmp == accYMM[0] || hTmp == accYMM[1] || hTmp == delayYMM[0] || hTmp == delayYMM[1] {
			hTmp++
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
