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

type rDagAccOp uint8

const (
	rDagAccSum rDagAccOp = iota + 1
	rDagAccSumU64
	rDagAccSumS64
	rDagAccSumMulU64
	rDagAccXor
	rDagAccOr
	rDagAccAnd
	rDagAccMinS
	rDagAccMaxS
	rDagAccMinU
	rDagAccMaxU
)

type rDagOpKind uint8

const (
	rDagConst rDagOpKind = iota + 1
	rDagInv
	rDagIdx
	rDagLoad
	rDagAdd
	rDagSub
	rDagAbs
	rDagMul
	rDagAnd
	rDagOr
	rDagXor
	rDagShlImm
	rDagShrUImm
	rDagShrSImm
	rDagUmulh
	rDagSmulh
	rDagDivSPow2
	rDagRemSPow2
	rDagDivSConst
	rDagRemSConst
	rDagDivUConst
	rDagRemUConst
	rDagEq
	rDagNe
	rDagLtS
	rDagLeS
	rDagGtS
	rDagGeS
	rDagLtU
	rDagLeU
	rDagGtU
	rDagGeU
	rDagEqz
	rDagSelect
	rDagMaskToBool // converts 0xFFFFFFFF/0 mask -> 1/0 via vpsrld $31
	rDagBoolToMask // converts nonzero/0 i32 -> 0xFFFFFFFF/0 via vpcmpeqd 0 + vpxor allOnes
	rDagBit0ToMask // converts (x & 1) != 0 -> 0xFFFFFFFF/0 via vpslld $31 + vpsrad $31
)

type rDagAccSpec struct {
	phiID     uint16
	op        rDagAccOp
	exprRoot  uint16
	exprRoot2 uint16 // second i32 operand for rDagAccSumMulU64 (railIRNoVal otherwise)
	condRoot  uint16 // railIRNoVal if unconditional
	condTrue  bool   // true: update when cond!=0; false: update when cond==0
	condBit0  bool   // true: condRoot came from `and(cmp, guard)`, so test (guard & 1) != 0
}

type simdReduceDAGPlan struct {
	bodyID      uint16
	condBlk     uint16
	nLoopBlks   int
	loopBlks    [8]uint16
	twoBlock    bool
	preIncCond  bool // single-block loop testing pre-increment Phi (i_old < lim)
	idxPhiID    uint16
	ptrBPhiID   uint16 // optional 2nd stepping (+1/+2/+4) pointer Phi
	step        int64  // +1, +2, +4 (or preUnroll * unitStep)
	ptrBStep    int64  // +1, +2, +4 (or preUnroll * ptrBUnitStep) when ptrBPhiID != railIRNoVal
	preUnroll   int64  // 1, 2, or 4 (when source Wasm loop was pre-unrolled)
	cmpOp       irOp   // irI32LtU, irI32LtS, irI32Ne
	limNode     uint16
	nAcc        int
	accs        [4]rDagAccSpec
	nTrapGuards int
	trapGuards  [4]simdMapTrapGuard
}

func rDagLoadElemBytes(memKind uint8) (int64, bool) {
	switch memKind {
	case irMemI8U, irMemI8S:
		return 1, true
	case irMemI16U, irMemI16S:
		return 2, true
	case irMemI32:
		return 4, true
	}
	return 0, false
}

func (f *irFunc) matchSIMDReduceDAGLoop(hdrID uint16) (simdReduceDAGPlan, bool) {
	var plan simdReduceDAGPlan
	hdr := &f.blocks[hdrID]
	if !hdr.isLoopHdr || len(hdr.preds) != 2 {
		return plan, false
	}

	var bodyID uint16
	var condBlk uint16
	var twoBlock bool
	var backPred uint16
	var backFalse bool
	var loopBlks [8]uint16
	nLoopBlks := 0

	type rawTrapGuard struct {
		condID     uint16
		safeOnTrue bool
	}
	var rawGuards [4]rawTrapGuard
	nRawGuards := 0

	isColdTrapBlk := func(bid uint16) bool {
		for hops := 0; hops < 4; hops++ {
			if bid == railIRNoBlock || bid == hdrID {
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
				for _, nid := range hdr.nodes {
					nd := &f.nodes[nid]
					if nd.dead || nd.op.isConst() || nd.op == irNop {
						continue
					}
					if !nd.op.isPure() {
						return plan, false
					}
				}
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

	// Fallback: linear chain of 2..8 blocks with cold trap-exit bounds checks
	// (e.g. safe-language reduction loops `if (i >= len) unreachable`).
	if nLoopBlks == 0 {
		var startNext uint16 = railIRNoBlock
		if hdr.term == irTermJump && hdr.succ0 != railIRNoBlock && hdr.succ0 != hdrID {
			startNext = hdr.succ0
		} else if hdr.term == irTermBranch && hdr.termCond != railIRNoVal && hdr.succ0 != hdr.succ1 {
			if isColdTrapBlk(hdr.succ1) && hdr.succ0 != railIRNoBlock && hdr.succ0 != hdrID {
				rawGuards[0] = rawTrapGuard{condID: hdr.termCond, safeOnTrue: true}
				nRawGuards = 1
				startNext = hdr.succ0
			} else if isColdTrapBlk(hdr.succ0) && hdr.succ1 != railIRNoBlock && hdr.succ1 != hdrID {
				rawGuards[0] = rawTrapGuard{condID: hdr.termCond, safeOnTrue: false}
				nRawGuards = 1
				startNext = hdr.succ1
			} else {
				tryTopChain := func(first uint16, bf bool) bool {
					if first == railIRNoBlock || first == hdrID {
						return false
					}
					for _, nid := range hdr.nodes {
						nd := &f.nodes[nid]
						if !nd.dead && !nd.op.isConst() && nd.op != irNop && !nd.op.isPure() {
							return false
						}
					}
					loopBlks[0] = hdrID
					nLoopBlks = 1
					nRawGuards = 0
					prev := hdrID
					cur := first
					for nLoopBlks < len(loopBlks) {
						cb := &f.blocks[cur]
						if cb.isLoopHdr || len(cb.preds) != 1 || cb.preds[0] != prev || len(cb.phis) != 0 {
							return false
						}
						loopBlks[nLoopBlks] = cur
						nLoopBlks++
						if cb.term == irTermJump {
							if cb.succ0 == hdrID {
								bodyID = cur
								condBlk = hdrID
								twoBlock = true
								backPred = cur
								backFalse = bf
								return true
							}
							if cb.succ0 == railIRNoBlock || cb.succ0 == cur {
								return false
							}
							prev = cur
							cur = cb.succ0
						} else if cb.term == irTermBranch && cb.termCond != railIRNoVal && cb.succ0 != cb.succ1 {
							if nRawGuards >= len(rawGuards) {
								return false
							}
							if isColdTrapBlk(cb.succ1) && cb.succ0 != railIRNoBlock {
								rawGuards[nRawGuards] = rawTrapGuard{condID: cb.termCond, safeOnTrue: true}
								nRawGuards++
								if cb.succ0 == hdrID {
									bodyID = cur
									condBlk = hdrID
									twoBlock = true
									backPred = cur
									backFalse = bf
									return true
								}
								prev = cur
								cur = cb.succ0
							} else if isColdTrapBlk(cb.succ0) && cb.succ1 != railIRNoBlock {
								rawGuards[nRawGuards] = rawTrapGuard{condID: cb.termCond, safeOnTrue: false}
								nRawGuards++
								if cb.succ1 == hdrID {
									bodyID = cur
									condBlk = hdrID
									twoBlock = true
									backPred = cur
									backFalse = bf
									return true
								}
								prev = cur
								cur = cb.succ1
							} else {
								return false
							}
						} else {
							return false
						}
					}
					return false
				}
				if !tryTopChain(hdr.succ0, false) {
					nLoopBlks = 0
					nRawGuards = 0
					if !tryTopChain(hdr.succ1, true) {
						return plan, false
					}
				}
			}
		} else {
			return plan, false
		}
		if nLoopBlks == 0 && startNext != railIRNoBlock {
			loopBlks[0] = hdrID
			nLoopBlks = 1
			prev := hdrID
			cur := startNext
			okChain := false
			for nLoopBlks < len(loopBlks) {
				cb := &f.blocks[cur]
				if cb.isLoopHdr || len(cb.preds) != 1 || cb.preds[0] != prev || len(cb.phis) != 0 {
					break
				}
				loopBlks[nLoopBlks] = cur
				nLoopBlks++
				if cb.term == irTermBranch && cb.termCond != railIRNoVal && (cb.succ0 == hdrID) != (cb.succ1 == hdrID) {
					bodyID = cur
					condBlk = cur
					twoBlock = false
					backPred = cur
					backFalse = cb.succ1 == hdrID
					okChain = true
					break
				}
				if cb.term == irTermJump && cb.succ0 != railIRNoBlock && cb.succ0 != cur && cb.succ0 != hdrID {
					prev = cur
					cur = cb.succ0
					continue
				}
				if cb.term == irTermBranch && cb.termCond != railIRNoVal && cb.succ0 != cb.succ1 && nRawGuards < len(rawGuards) {
					if isColdTrapBlk(cb.succ1) && cb.succ0 != railIRNoBlock && cb.succ0 != hdrID {
						rawGuards[nRawGuards] = rawTrapGuard{condID: cb.termCond, safeOnTrue: true}
						nRawGuards++
						prev = cur
						cur = cb.succ0
						continue
					}
					if isColdTrapBlk(cb.succ0) && cb.succ1 != railIRNoBlock && cb.succ1 != hdrID {
						rawGuards[nRawGuards] = rawTrapGuard{condID: cb.termCond, safeOnTrue: false}
						nRawGuards++
						prev = cur
						cur = cb.succ1
						continue
					}
				}
				break
			}
			if !okChain {
				return plan, false
			}
		}
	}

	inLoop := func(bid uint16) bool {
		for i := 0; i < nLoopBlks; i++ {
			if loopBlks[i] == bid {
				return true
			}
		}
		return false
	}

	liveNodes := 0
	for i := 0; i < nLoopBlks; i++ {
		for _, nid := range f.blocks[loopBlks[i]].nodes {
			nd := &f.nodes[nid]
			if !nd.dead && !nd.op.isConst() && nd.op != irNop {
				liveNodes++
			}
		}
	}
	if liveNodes < 3 || liveNodes > 96 {
		return plan, false
	}

	// Body blocks must be store-free and call-free, with 0..4 i32/i16/i8 loads (plus optional guard loads).
	nLoads := 0
	for bi := 0; bi < nLoopBlks; bi++ {
		if twoBlock && bi == 0 {
			continue
		}
		for _, nid := range f.blocks[loopBlks[bi]].nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irNop {
				continue
			}
			if nd.op == irLoad {
				ldFl := nd.sub & irMemFlagMask
				if nd.typ != mtI32 || ((ldFl&^irMemScaleMask) != 0 && (ldFl&^irMemScaleMask) != irMemConstBaseFlag) {
					return plan, false
				}
				if _, ok := rDagLoadElemBytes(nd.sub &^ irMemFlagMask); !ok {
					return plan, false
				}
				nLoads++
				if nLoads > 8 {
					return plan, false
				}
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

	// Classify live non-self Phis into stepping Phis (+1 or +4) and accumulator Phis (1..4).
	type phiInfo struct {
		id     uint16
		backID uint16
		step   int64
	}
	var stepPhis [2]phiInfo
	nStep := 0
	var accPhis [4]phiInfo
	nAcc := 0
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
		if (pnd.typ != mtI32 && pnd.typ != mtI64) || bv == railIRNoVal || int(bv) >= len(f.nodes) {
			return plan, false
		}
		bn := &f.nodes[bv]
		if bn.dead || !inLoop(bn.block) {
			return plan, false
		}
		// Check if stepping Phi: i' = i + const(+1, +2, +4, +8, +16).
		step := int64(0)
		if pnd.typ == mtI32 && bn.op == irI32Add {
			if bn.arg0 == pnid && f.nodes[bn.arg1].op == irConstI32 {
				step = int64(int32(f.nodes[bn.arg1].imm64))
			} else if bn.arg1 == pnid && f.nodes[bn.arg0].op == irConstI32 {
				step = int64(int32(f.nodes[bn.arg0].imm64))
			}
		}
		if step == 1 || step == 2 || step == 4 || step == 8 || step == 16 {
			if nStep >= 2 {
				return plan, false
			}
			stepPhis[nStep] = phiInfo{id: pnid, backID: bv, step: step}
			nStep++
		} else {
			if nAcc >= 4 {
				return plan, false
			}
			accPhis[nAcc] = phiInfo{id: pnid, backID: bv}
			nAcc++
		}
	}
	if nStep == 0 || nAcc == 0 {
		return plan, false
	}

	// Match loop bound on condBlk.termCond against one of the stepping Phis.
	condTerm := f.blocks[condBlk].termCond
	condNd := &f.nodes[condTerm]
	if condNd.dead || !inLoop(condNd.block) {
		return plan, false
	}
	matchBound := func(sp phiInfo) (irOp, uint16, bool, bool) {
		tryVal := func(ivCmp uint16, allowZero bool) (irOp, uint16, bool) {
			if allowZero {
				// Count-to-zero loop: `br_if ivCmp` (ivCmp != 0) or `br_if eqz(ivCmp)` with backFalse.
				if condTerm == ivCmp && !backFalse {
					return irI32Ne, railIRNoVal, true
				}
				if condNd.op == irI32Eqz && condNd.arg0 == ivCmp && backFalse {
					return irI32Ne, railIRNoVal, true
				}
			}
			cmpOp := condNd.op
			if backFalse {
				cmpOp = invertIntCmpOp(cmpOp)
				if cmpOp == irNop {
					return irNop, railIRNoVal, false
				}
			}
			if condNd.arg0 == ivCmp {
				switch cmpOp {
				case irI32LtU, irI32LtS, irI32Ne:
					return cmpOp, condNd.arg1, true
				case irI32LeS, irI32LeU:
					if allowZero && sp.step == 1 {
						return cmpOp, condNd.arg1, true
					}
				}
			} else if condNd.arg1 == ivCmp {
				switch cmpOp {
				case irI32GtU:
					return irI32LtU, condNd.arg0, true
				case irI32GtS:
					return irI32LtS, condNd.arg0, true
				case irI32GeU:
					if allowZero && sp.step == 1 {
						return irI32LeU, condNd.arg0, true
					}
				case irI32GeS:
					if allowZero && sp.step == 1 {
						return irI32LeS, condNd.arg0, true
					}
				case irI32Ne:
					return irI32Ne, condNd.arg0, true
				}
			}
			return irNop, railIRNoVal, false
		}
		if twoBlock {
			op, ln, ok := tryVal(sp.id, true)
			return op, ln, false, ok
		}
		if op, ln, ok := tryVal(sp.backID, true); ok {
			return op, ln, false, true
		}
		if op, ln, ok := tryVal(sp.id, false); ok {
			return op, ln, true, true
		}
		return irNop, railIRNoVal, false, false
	}
	idxSlot := -1
	var limNode uint16
	var normCmp irOp
	var preIncCond bool
	for s := 0; s < nStep; s++ {
		if nc, ln, pi, ok := matchBound(stepPhis[s]); ok {
			idxSlot = s
			normCmp = nc
			limNode = ln
			preIncCond = pi
			break
		}
	}
	if idxSlot < 0 {
		return plan, false
	}
	idxPhi := stepPhis[idxSlot]
	ptrBPhiID := uint16(railIRNoVal)
	ptrBStep := int64(0)
	if nStep == 2 {
		other := stepPhis[1-idxSlot]
		ptrBPhiID = other.id
		ptrBStep = other.step
	}
	if limNode != railIRNoVal {
		if int(limNode) >= len(f.nodes) {
			return plan, false
		}
		limNd := &f.nodes[limNode]
		if limNd.dead || (!limNd.op.isConst() && !isSIMDLoopInv(f, limNode, hdrID, backPred, inLoop)) {
			return plan, false
		}
		// Reject loops whose known constant trip count is too small for even 1 AVX2
		// vector iteration so unrollCountedLoops() can fully unroll them instead.
		if limNd.op == irConstI32 {
			cPhi := &f.nodes[idxPhi.id]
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
				limC := uint32(limNd.imm64)
				step := idxPhi.step
				var diff int64
				minTrips := int64(8)
				switch normCmp {
				case irI32LtS:
					diff = int64(int32(limC)) - int64(int32(initC))
					if !twoBlock && !preIncCond {
						minTrips++
					}
				case irI32LeS:
					diff = int64(int32(limC)) - int64(int32(initC)) + 1
				case irI32LtU:
					if !twoBlock && !preIncCond {
						firstNext := initC + uint32(step)
						diff = int64(limC) - int64(firstNext)
					} else {
						diff = int64(limC) - int64(initC)
					}
				case irI32LeU:
					diff = int64(limC) - int64(initC) + 1
				case irI32Ne:
					diff = int64(limC - initC)
					if !twoBlock && !preIncCond {
						minTrips++
					}
				}
				if diff <= 0 || (diff+step-1)/step < minTrips {
					return plan, false
				}
			}
		}
	}

	// Validate cold trap-exit bounds checks (e.g. `if (idx >= len) unreachable`).
	var trapGuards [4]simdMapTrapGuard
	nTrapGuards := 0
	for gi := 0; gi < nRawGuards; gi++ {
		rg := rawGuards[gi]
		cid := rg.condID
		safeOnTrue := rg.safeOnTrue
		if cid == railIRNoVal || int(cid) >= len(f.nodes) || f.nodes[cid].dead {
			return plan, false
		}
		cn := &f.nodes[cid]
		if cn.op == irI32Eqz && cn.arg0 != railIRNoVal && int(cn.arg0) < len(f.nodes) && !f.nodes[cn.arg0].dead {
			cn = &f.nodes[cn.arg0]
			safeOnTrue = !safeOnTrue
		}
		gop := cn.op
		if !safeOnTrue {
			gop = invertIntCmpOp(gop)
		}
		ivIdx := int8(-1)
		boundID := uint16(railIRNoVal)
		matchGuardIV := func(v uint16) int8 {
			if v == idxPhi.id {
				return 0
			}
			if ptrBPhiID != railIRNoVal && v == ptrBPhiID {
				return 1
			}
			return -1
		}
		if k := matchGuardIV(cn.arg0); k >= 0 {
			ivIdx, boundID = k, cn.arg1
		} else if k := matchGuardIV(cn.arg1); k >= 0 {
			ivIdx, boundID = k, cn.arg0
			gop = swapIntCmpOp(gop)
		}
		if ivIdx < 0 || boundID == railIRNoVal || int(boundID) >= len(f.nodes) || f.nodes[boundID].dead {
			return plan, false
		}
		isSigned, isLe := false, false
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

	// Match each accumulator Phi's update pattern.
	matchAssocOp := func(op irOp) (rDagAccOp, bool) {
		switch op {
		case irI32Add:
			return rDagAccSum, true
		case irI32Xor:
			return rDagAccXor, true
		case irI32Or:
			return rDagAccOr, true
		case irI32And:
			return rDagAccAnd, true
		}
		return 0, false
	}
	var accSet [4]uint16
	for i := 0; i < nAcc; i++ {
		accSet[i] = accPhis[i].id
	}
	isAnyAcc := func(v uint16) bool {
		for i := 0; i < nAcc; i++ {
			if v == accSet[i] {
				return true
			}
		}
		return false
	}

	preUnroll := int64(1)
	matchLinearIdx := func(nid uint16) (bool, int64) {
		if nid == idxPhi.id {
			return true, 0
		}
		if nid == railIRNoVal || int(nid) >= len(f.nodes) {
			return false, 0
		}
		nd := &f.nodes[nid]
		if nd.dead {
			return false, 0
		}
		if nd.op == irI32Add {
			if nd.arg0 == idxPhi.id && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
				return true, int64(int32(f.nodes[nd.arg1].imm64))
			}
			if nd.arg1 == idxPhi.id && nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irConstI32 {
				return true, int64(int32(f.nodes[nd.arg0].imm64))
			}
		} else if nd.op == irI32Sub {
			if nd.arg0 == idxPhi.id && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
				return true, -int64(int32(f.nodes[nd.arg1].imm64))
			}
		}
		return false, 0
	}
	var matchShiftedDAG func(a, b uint16, pu, uStep, pbUStep, lane int64, depth int) bool
	matchShiftedDAG = func(a, b uint16, pu, uStep, pbUStep, lane int64, depth int) bool {
		if depth > 24 || a == railIRNoVal || b == railIRNoVal || int(a) >= len(f.nodes) || int(b) >= len(f.nodes) {
			return false
		}
		if okA, offA := matchLinearIdx(a); okA {
			if okB, offB := matchLinearIdx(b); okB {
				return offB-offA == lane*uStep
			}
			return false
		}
		if a == b {
			na := &f.nodes[a]
			return !na.dead && (na.op.isConst() || isSIMDLoopInv(f, a, hdrID, backPred, inLoop))
		}
		na, nb := &f.nodes[a], &f.nodes[b]
		if na.dead || nb.dead || na.op != nb.op || na.typ != nb.typ {
			return false
		}
		if na.op.isConst() {
			return na.imm64 == nb.imm64
		}
		if na.op == irLoad {
			if na.sub != nb.sub {
				return false
			}
			eb, okE := rDagLoadElemBytes(na.sub &^ irMemFlagMask)
			if !okE {
				return false
			}
			var rIVs [6]simdMapIV
			nRIVs := 0
			if eb >= uStep {
				rIVs[nRIVs] = simdMapIV{phiID: idxPhi.id, step: idxPhi.step}
				nRIVs++
			}
			if ptrBPhiID != railIRNoVal && eb >= pbUStep {
				rIVs[nRIVs] = simdMapIV{phiID: ptrBPhiID, step: ptrBStep}
				nRIVs++
			}
			if nRIVs == 0 {
				return false
			}
			ivA, bnA, acA, moA, okA := matchSIMDMapMemAddr(f, na, &rIVs, nRIVs, inLoop, eb, pu)
			ivB, bnB, acB, moB, okB := matchSIMDMapMemAddr(f, nb, &rIVs, nRIVs, inLoop, eb, pu)
			if !okA || !okB || ivA != ivB || bnA != bnB {
				return false
			}
			// Keep non-wrapping memarg.offset (mo) separate from 32-bit wrapping addC (ac).
			if moA == moB {
				return int64(int32(acB-acA)) == lane*eb
			}
			if acA == acB {
				return int64(moB)-int64(moA) == lane*eb
			}
			return false
		}
		if na.sub != nb.sub || na.imm64 != nb.imm64 {
			return false
		}
		switch na.op {
		case irI32Add, irI32Mul, irI32And, irI32Or, irI32Xor, irI32Eq, irI32Ne:
			if matchShiftedDAG(na.arg0, nb.arg0, pu, uStep, pbUStep, lane, depth+1) &&
				matchShiftedDAG(na.arg1, nb.arg1, pu, uStep, pbUStep, lane, depth+1) {
				return true
			}
			return matchShiftedDAG(na.arg0, nb.arg1, pu, uStep, pbUStep, lane, depth+1) &&
				matchShiftedDAG(na.arg1, nb.arg0, pu, uStep, pbUStep, lane, depth+1)
		}
		if (na.arg0 == railIRNoVal) != (nb.arg0 == railIRNoVal) ||
			(na.arg1 == railIRNoVal) != (nb.arg1 == railIRNoVal) ||
			(na.arg2 == railIRNoVal) != (nb.arg2 == railIRNoVal) {
			return false
		}
		if na.arg0 != railIRNoVal && !matchShiftedDAG(na.arg0, nb.arg0, pu, uStep, pbUStep, lane, depth+1) {
			return false
		}
		if na.arg1 != railIRNoVal && !matchShiftedDAG(na.arg1, nb.arg1, pu, uStep, pbUStep, lane, depth+1) {
			return false
		}
		if na.arg2 != railIRNoVal && !matchShiftedDAG(na.arg2, nb.arg2, pu, uStep, pbUStep, lane, depth+1) {
			return false
		}
		return true
	}

	var unrollExtraRoots [16]uint16
	nUnrollExtraRoots := 0
	for i := 0; i < nAcc; i++ {
		ap := accPhis[i]
		bn := &f.nodes[ap.backID]
		var spec rDagAccSpec
		spec.phiID = ap.id
		spec.exprRoot2 = railIRNoVal
		spec.condRoot = railIRNoVal
		if f.nodes[ap.id].typ == mtI64 {
			// Widening i64 accumulator: acc = i64.add(acc, ext(i32)) or acc = i64.add(acc, u64(a)*u64(b)).
			if preUnroll > 1 {
				return plan, false
			}
			updNode := bn
			if bn.op == irSelect {
				var updID uint16
				if bn.arg1 == ap.id && bn.arg0 != ap.id {
					updID = bn.arg0
					spec.condTrue = true
				} else if bn.arg0 == ap.id && bn.arg1 != ap.id {
					updID = bn.arg1
					spec.condTrue = false
				} else {
					return plan, false
				}
				if updID == railIRNoVal || int(updID) >= len(f.nodes) {
					return plan, false
				}
				updNode = &f.nodes[updID]
				if updNode.dead || !inLoop(updNode.block) {
					return plan, false
				}
				spec.condRoot = bn.arg2
			}
			if updNode.op != irI64Add {
				return plan, false
			}
			var rhs uint16
			if updNode.arg0 == ap.id {
				rhs = updNode.arg1
			} else if updNode.arg1 == ap.id {
				rhs = updNode.arg0
			} else {
				return plan, false
			}
			if rhs == railIRNoVal || int(rhs) >= len(f.nodes) || f.nodes[rhs].dead {
				return plan, false
			}
			rn := &f.nodes[rhs]
			if rn.typ == mtI32 {
				// elimRedundantZeroExt may strip irI64ExtendI32U, leaving mtI32 directly.
				spec.op = rDagAccSumU64
				spec.exprRoot = rhs
			} else {
				switch rn.op {
				case irI64ExtendI32U:
					spec.op = rDagAccSumU64
					spec.exprRoot = rn.arg0
				case irI64ExtendI32S:
					spec.op = rDagAccSumS64
					spec.exprRoot = rn.arg0
				case irI64Mul:
					if spec.condRoot != railIRNoVal || rn.arg0 == railIRNoVal || rn.arg1 == railIRNoVal {
						return plan, false
					}
					unwrapU32 := func(id uint16) (uint16, bool) {
						if id == railIRNoVal || int(id) >= len(f.nodes) || f.nodes[id].dead {
							return railIRNoVal, false
						}
						n := &f.nodes[id]
						if n.op == irI64ExtendI32U && n.arg0 != railIRNoVal {
							return n.arg0, true
						}
						if n.typ == mtI32 {
							return id, true
						}
						return railIRNoVal, false
					}
					a0, ok0 := unwrapU32(rn.arg0)
					a1, ok1 := unwrapU32(rn.arg1)
					if !ok0 || !ok1 {
						return plan, false
					}
					spec.op = rDagAccSumMulU64
					spec.exprRoot = a0
					spec.exprRoot2 = a1
				default:
					return plan, false
				}
			}
			if spec.exprRoot == railIRNoVal || int(spec.exprRoot) >= len(f.nodes) {
				return plan, false
			}
			plan.accs[i] = spec
			continue
		}
		if aop, ok := matchAssocOp(bn.op); ok {
			if bn.arg0 == ap.id {
				if preUnroll > 1 {
					return plan, false
				}
				spec.op = aop
				spec.exprRoot = bn.arg1
			} else if bn.arg1 == ap.id {
				if preUnroll > 1 {
					return plan, false
				}
				spec.op = aop
				spec.exprRoot = bn.arg0
			} else {
				// Match 2x or 4x pre-unrolled associative reduction chain:
				// acc_next = op(...op(acc, e0)..., e_{k-1}) with structurally identical shifted lanes.
				var terms [4]uint16
				nTerms := 0
				accHits := 0
				flatOK := true
				var flatten func(nid uint16, depth int)
				flatten = func(nid uint16, depth int) {
					if !flatOK || depth > 8 || nid == railIRNoVal || int(nid) >= len(f.nodes) {
						flatOK = false
						return
					}
					if nid == ap.id {
						accHits++
						return
					}
					nd := &f.nodes[nid]
					if !nd.dead && inLoop(nd.block) && nd.op == bn.op {
						flatten(nd.arg0, depth+1)
						flatten(nd.arg1, depth+1)
						return
					}
					if nTerms >= len(terms) {
						flatOK = false
						return
					}
					terms[nTerms] = nid
					nTerms++
				}
				flatten(ap.backID, 0)
				pu := int64(nTerms)
				if !flatOK || accHits != 1 || (pu != 2 && pu != 4) || (i > 0 && pu != preUnroll) || nTrapGuards > 0 {
					return plan, false
				}
				if idxPhi.step%pu != 0 {
					return plan, false
				}
				uStep := idxPhi.step / pu
				if uStep != 1 && uStep != 2 && uStep != 4 {
					return plan, false
				}
				pbUStep := int64(0)
				if ptrBPhiID != railIRNoVal {
					if ptrBStep%pu != 0 {
						return plan, false
					}
					pbUStep = ptrBStep / pu
					if pbUStep != 1 && pbUStep != 2 && pbUStep != 4 {
						return plan, false
					}
				}
				baseIdx := -1
				for cand := 0; cand < nTerms; cand++ {
					var used [4]bool
					used[cand] = true
					allMatched := true
					for lane := int64(1); lane < pu; lane++ {
						found := false
						for j := 0; j < nTerms; j++ {
							if !used[j] && matchShiftedDAG(terms[cand], terms[j], pu, uStep, pbUStep, lane, 0) {
								used[j] = true
								found = true
								break
							}
						}
						if !found {
							allMatched = false
							break
						}
					}
					if allMatched {
						baseIdx = cand
						break
					}
				}
				if baseIdx < 0 {
					return plan, false
				}
				preUnroll = pu
				spec.op = aop
				spec.exprRoot = terms[baseIdx]
				for j := 0; j < nTerms; j++ {
					if j != baseIdx && nUnrollExtraRoots < len(unrollExtraRoots) {
						unrollExtraRoots[nUnrollExtraRoots] = terms[j]
						nUnrollExtraRoots++
					}
				}
			}
		} else if bn.op == irSelect {
			// Helper: classify cmp(exprV, ap.id) as min/max reduction op when
			// accOnTrue indicates whether true-arm picks ap.id (false = picks exprV).
			classifyMinMaxCmp := func(cmpID, exprV uint16, accOnTrue bool) (rDagAccOp, bool) {
				if cmpID == railIRNoVal || int(cmpID) >= len(f.nodes) {
					return 0, false
				}
				cn := &f.nodes[cmpID]
				if cn.dead || !inLoop(cn.block) || cn.op < irI32LtS || cn.op > irI32GeU {
					return 0, false
				}
				if !((cn.arg0 == ap.id && cn.arg1 == exprV) || (cn.arg1 == ap.id && cn.arg0 == exprV)) {
					return 0, false
				}
				op := cn.op
				if cn.arg0 == ap.id {
					op = swapIntCmpOp(op)
				}
				if accOnTrue {
					op = invertIntCmpOp(op)
				}
				switch op {
				case irI32LtS, irI32LeS:
					return rDagAccMinS, true
				case irI32GtS, irI32GeS:
					return rDagAccMaxS, true
				case irI32LtU, irI32LeU:
					return rDagAccMinU, true
				case irI32GtU, irI32GeU:
					return rDagAccMaxU, true
				}
				return 0, false
			}
			// Check min/max reduction first:
			// 1) Unconditional: select(expr, acc, cmp(expr, acc)) or select(acc, expr, cmp(acc, expr)).
			// 2) Guarded conjunction: select(expr, acc, and(cmp(expr, acc), guard)).
			matchedMinMax := false
			if (bn.arg0 == ap.id || bn.arg1 == ap.id) && bn.arg0 != bn.arg1 && bn.arg2 != railIRNoVal && int(bn.arg2) < len(f.nodes) {
				exprV := bn.arg0
				accOnTrue := false
				if bn.arg0 == ap.id {
					exprV = bn.arg1
					accOnTrue = true
				}
				if mmOp, ok := classifyMinMaxCmp(bn.arg2, exprV, accOnTrue); ok {
					spec.op = mmOp
					spec.exprRoot = exprV
					matchedMinMax = true
				} else if !accOnTrue {
					cn := &f.nodes[bn.arg2]
					if !cn.dead && inLoop(cn.block) && cn.op == irI32And && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
						if mmOp, ok := classifyMinMaxCmp(cn.arg0, exprV, false); ok {
							spec.op = mmOp
							spec.exprRoot = exprV
							spec.condRoot = cn.arg1
							spec.condTrue = true
							spec.condBit0 = true
							matchedMinMax = true
						} else if mmOp, ok := classifyMinMaxCmp(cn.arg1, exprV, false); ok {
							spec.op = mmOp
							spec.exprRoot = exprV
							spec.condRoot = cn.arg0
							spec.condTrue = true
							spec.condBit0 = true
							matchedMinMax = true
						}
					} else if !cn.dead && inLoop(cn.block) && cn.op == irSelect && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal && cn.arg2 != railIRNoVal {
						// Guarded min/max via select: select(cmp(expr, acc), 0, guard),
						// select(cmp(expr, acc), guard, guard), or select(0, cmp(expr, acc), invGuard).
						if (f.nodes[cn.arg1].op == irConstI32 && f.nodes[cn.arg1].imm64 == 0) || cn.arg1 == cn.arg2 {
							if mmOp, ok := classifyMinMaxCmp(cn.arg0, exprV, false); ok {
								spec.op = mmOp
								spec.exprRoot = exprV
								spec.condRoot = cn.arg2
								spec.condTrue = true
								matchedMinMax = true
							}
						} else if f.nodes[cn.arg0].op == irConstI32 && f.nodes[cn.arg0].imm64 == 0 {
							if mmOp, ok := classifyMinMaxCmp(cn.arg1, exprV, false); ok {
								spec.op = mmOp
								spec.exprRoot = exprV
								spec.condRoot = cn.arg2
								spec.condTrue = false
								matchedMinMax = true
							}
						}
					}
				}
			}
			if !matchedMinMax {
				// Conditional accumulation: select(acc op expr, acc, cond) or select(acc, acc op expr, cond),
				// including nested conditional min/max: select(select(expr, acc, cmp), acc, guard).
				var updID uint16
				if bn.arg1 == ap.id && bn.arg0 != ap.id {
					updID = bn.arg0
					spec.condTrue = true
				} else if bn.arg0 == ap.id && bn.arg1 != ap.id {
					updID = bn.arg1
					spec.condTrue = false
				} else {
					return plan, false
				}
				if updID == railIRNoVal || int(updID) >= len(f.nodes) {
					return plan, false
				}
				un := &f.nodes[updID]
				if un.dead {
					return plan, false
				}
				// Sticky-zero reduction: select(0, acc, cond) or select(acc, 0, cond) -> rDagAccAnd with expr=0.
				if un.op == irConstI32 && un.imm64 == 0 {
					spec.op = rDagAccAnd
					spec.exprRoot = updID
					spec.condRoot = bn.arg2
				} else if un.block != bodyID {
					return plan, false
				} else if un.op == irSelect && (un.arg0 == ap.id || un.arg1 == ap.id) && un.arg0 != un.arg1 {
					exprV := un.arg0
					accOnTrue := false
					if un.arg0 == ap.id {
						exprV = un.arg1
						accOnTrue = true
					}
					if mmOp, ok := classifyMinMaxCmp(un.arg2, exprV, accOnTrue); ok {
						spec.op = mmOp
						spec.exprRoot = exprV
						spec.condRoot = bn.arg2
					} else {
						return plan, false
					}
				} else {
					aop, ok := matchAssocOp(un.op)
					if !ok {
						return plan, false
					}
					if un.arg0 == ap.id {
						spec.op = aop
						spec.exprRoot = un.arg1
					} else if un.arg1 == ap.id {
						spec.op = aop
						spec.exprRoot = un.arg0
					} else {
						return plan, false
					}
					spec.condRoot = bn.arg2
				}
			}
		} else {
			return plan, false
		}
		if spec.exprRoot == railIRNoVal || int(spec.exprRoot) >= len(f.nodes) {
			return plan, false
		}
		plan.accs[i] = spec
	}

	unitStep := idxPhi.step / preUnroll
	if idxPhi.step%preUnroll != 0 || (unitStep != 1 && unitStep != 2 && unitStep != 4) {
		return plan, false
	}
	ptrBUnitStep := int64(0)
	if ptrBPhiID != railIRNoVal {
		ptrBUnitStep = ptrBStep / preUnroll
		if ptrBStep%preUnroll != 0 || (ptrBUnitStep != 1 && ptrBUnitStep != 2 && ptrBUnitStep != 4) {
			return plan, false
		}
	}

	matchShiftedInvLoadAddr := func(nd *irNode, rIVs *[6]simdMapIV, nRIVs int, eb int64) (ivIdx int8, bn uint16, addC uint32, lmo uint32, bShift byte, ok bool) {
		if ivk, b0, ac0, mo0, ok0 := matchSIMDMapMemAddr(f, nd, rIVs, nRIVs, inLoop, eb, preUnroll); ok0 {
			return ivk, b0, ac0, mo0, 0, true
		}
		if preUnroll != 1 || nd.sub&irMemFlagMask != 0 || (eb != 2 && eb != 4) {
			return -1, railIRNoVal, 0, 0, 0, false
		}
		wantShift := uint32(1)
		if eb == 4 {
			wantShift = 2
		}
		cur := nd.arg0
		var extra uint32
		for depth := 0; depth < 3 && cur != railIRNoVal && int(cur) < len(f.nodes); depth++ {
			cn := &f.nodes[cur]
			if cn.dead {
				return -1, railIRNoVal, 0, 0, 0, false
			}
			if cn.op == irI32Add && inLoop(cn.block) {
				if f.nodes[cn.arg1].op == irConstI32 {
					extra += uint32(f.nodes[cn.arg1].imm64)
					cur = cn.arg0
					continue
				}
				if f.nodes[cn.arg0].op == irConstI32 {
					extra += uint32(f.nodes[cn.arg0].imm64)
					cur = cn.arg1
					continue
				}
			}
			var inner uint16 = railIRNoVal
			if cn.op == irI32Shl && cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op == irConstI32 && (uint32(f.nodes[cn.arg1].imm64)&31) == wantShift {
				inner = cn.arg0
			} else if cn.op == irI32Mul && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
				if f.nodes[cn.arg1].op == irConstI32 && int64(int32(f.nodes[cn.arg1].imm64)) == eb {
					inner = cn.arg0
				} else if f.nodes[cn.arg0].op == irConstI32 && int64(int32(f.nodes[cn.arg0].imm64)) == eb {
					inner = cn.arg1
				}
			}
			if inner == railIRNoVal || int(inner) >= len(f.nodes) {
				break
			}
			in := &f.nodes[inner]
			if in.dead || in.op != irI32Add || !inLoop(in.block) || in.arg0 == railIRNoVal || in.arg1 == railIRNoVal {
				break
			}
			for k := 0; k < nRIVs; k++ {
				if rIVs[k].step != 1 {
					continue
				}
				var other uint16 = railIRNoVal
				if in.arg0 == rIVs[k].phiID {
					other = in.arg1
				} else if in.arg1 == rIVs[k].phiID {
					other = in.arg0
				}
				if other != railIRNoVal && int(other) < len(f.nodes) && !f.nodes[other].dead && f.nodes[other].typ == mtI32 && !f.nodes[other].op.isConst() && isSIMDLoopInv(f, other, hdrID, backPred, inLoop) {
					return int8(k), other, extra, nd.imm32, byte(wantShift), true
				}
			}
			break
		}
		return -1, railIRNoVal, 0, 0, 0, false
	}

	// Quick DAG validation so isSIMDReduceDAGLoop never blocks unrolling on an
	// un-vectorizable body (e.g. non-linear load, index use, unsupported op, or
	// cross-accumulator dependency).
	var seen [64]uint16
	nSeen := 0
	usesIdx := false
	nConstInv := 0
	needScratch2 := false
	var checkDAG func(nid uint16) bool
	checkDAG = func(nid uint16) bool {
		if nid == railIRNoVal || int(nid) >= len(f.nodes) {
			return false
		}
		if isAnyAcc(nid) || nid == ptrBPhiID {
			return false
		}
		if nid == idxPhi.id {
			usesIdx = true
			return true
		}
		for i := 0; i < nSeen; i++ {
			if seen[i] == nid {
				return true
			}
		}
		nd := &f.nodes[nid]
		if nd.dead || nd.typ != mtI32 {
			return false
		}
		if nd.op.isConst() || isSIMDLoopInv(f, nid, hdrID, backPred, inLoop) {
			if nSeen >= len(seen) {
				return false
			}
			seen[nSeen] = nid
			nSeen++
			nConstInv++
			return true
		}
		if nd.op == irLoad {
			eb, okE := rDagLoadElemBytes(nd.sub &^ irMemFlagMask)
			if !okE {
				return false
			}
			var rIVs [6]simdMapIV
			nRIVs := 0
			if eb >= unitStep {
				rIVs[nRIVs] = simdMapIV{phiID: idxPhi.id, step: idxPhi.step}
				nRIVs++
			}
			if ptrBPhiID != railIRNoVal && eb >= ptrBUnitStep {
				rIVs[nRIVs] = simdMapIV{phiID: ptrBPhiID, step: ptrBStep}
				nRIVs++
			}
			if nRIVs == 0 {
				return false
			}
			if _, _, _, _, _, okL := matchShiftedInvLoadAddr(nd, &rIVs, nRIVs, eb); !okL {
				return false
			}
			if nSeen >= len(seen) {
				return false
			}
			seen[nSeen] = nid
			nSeen++
			return true
		}
		switch nd.op {
		case irI32Add, irI32Sub, irI32Mul, irI32And, irI32Or, irI32Xor,
			irI32Eq, irI32Ne, irI32LtS, irI32LeS, irI32GtS, irI32GeS,
			irI32LtU, irI32LeU, irI32GtU, irI32GeU:
			if !checkDAG(nd.arg0) || !checkDAG(nd.arg1) {
				return false
			}
		case irI32Shl, irI32ShrU, irI32ShrS:
			if nd.arg1 == railIRNoVal || f.nodes[nd.arg1].op != irConstI32 || !checkDAG(nd.arg0) {
				return false
			}
		case irI32Umulh, irI32Smulh:
			if nd.arg1 == railIRNoVal || f.nodes[nd.arg1].op != irConstI32 || nd.sub > 31 || !checkDAG(nd.arg0) {
				return false
			}
			needScratch2 = true
			nConstInv++
		case irI32DivS, irI32RemS:
			if nd.arg1 == railIRNoVal || f.nodes[nd.arg1].op != irConstI32 || int32(f.nodes[nd.arg1].imm64) < 2 || !checkDAG(nd.arg0) {
				return false
			}
			uc := uint32(int32(f.nodes[nd.arg1].imm64))
			if uc&(uc-1) != 0 {
				needScratch2 = true
				nConstInv += 2
			}
		case irI32DivU, irI32RemU:
			if nd.arg1 == railIRNoVal || f.nodes[nd.arg1].op != irConstI32 || uint32(f.nodes[nd.arg1].imm64) < 2 || !checkDAG(nd.arg0) {
				return false
			}
			uc := uint32(f.nodes[nd.arg1].imm64)
			if uc&(uc-1) != 0 {
				needScratch2 = true
				nConstInv += 2
			}
		case irI32Eqz:
			if !checkDAG(nd.arg0) {
				return false
			}
		case irSelect:
			if !checkDAG(nd.arg0) || !checkDAG(nd.arg1) || !checkDAG(nd.arg2) {
				return false
			}
		default:
			return false
		}
		if nSeen >= len(seen) {
			return false
		}
		seen[nSeen] = nid
		nSeen++
		return true
	}
	for i := 0; i < nAcc; i++ {
		if !checkDAG(plan.accs[i].exprRoot) {
			return plan, false
		}
		if plan.accs[i].exprRoot2 != railIRNoVal && !checkDAG(plan.accs[i].exprRoot2) {
			return plan, false
		}
		if plan.accs[i].condRoot != railIRNoVal && !checkDAG(plan.accs[i].condRoot) {
			return plan, false
		}
		if (plan.accs[i].op == rDagAccSumU64 || plan.accs[i].op == rDagAccSumS64) && plan.accs[i].condRoot != railIRNoVal {
			needScratch2 = true
		} else if plan.accs[i].op == rDagAccSumMulU64 && plan.accs[i].exprRoot != plan.accs[i].exprRoot2 {
			needScratch2 = true
		}
	}
	if nLoads == 0 && !usesIdx {
		return plan, false
	}
	// Verify every live irLoad in the loop body is covered by the reduction DAG
	// (including pre-unrolled sibling lanes) or a trap-guard load; otherwise an
	// unreached OOB load would have its trap dropped by the vector pre-loop.
	if nLoads > 0 {
		var coveredLoads [16]uint16
		nCoveredLoads := 0
		addCoveredLoad := func(id uint16) {
			for k := 0; k < nCoveredLoads; k++ {
				if coveredLoads[k] == id {
					return
				}
			}
			if nCoveredLoads < len(coveredLoads) {
				coveredLoads[nCoveredLoads] = id
				nCoveredLoads++
			}
		}
		for i := 0; i < nSeen; i++ {
			if f.nodes[seen[i]].op == irLoad {
				addCoveredLoad(seen[i])
			}
		}
		for gi := 0; gi < nTrapGuards; gi++ {
			if trapGuards[gi].fromLoad {
				addCoveredLoad(trapGuards[gi].loadNID)
			}
		}
		if nUnrollExtraRoots > 0 {
			var uVis [64]uint16
			nUVis := 0
			var collectLoads func(nid uint16, depth int)
			collectLoads = func(nid uint16, depth int) {
				if depth > 24 || nid == railIRNoVal || int(nid) >= len(f.nodes) {
					return
				}
				for k := 0; k < nUVis; k++ {
					if uVis[k] == nid {
						return
					}
				}
				if nUVis < len(uVis) {
					uVis[nUVis] = nid
					nUVis++
				}
				nd := &f.nodes[nid]
				if nd.dead || !inLoop(nd.block) {
					return
				}
				if nd.op == irLoad {
					addCoveredLoad(nid)
					return
				}
				args, nA, extra := f.nodeArgs(nd)
				for k := 0; k < nA; k++ {
					collectLoads(args[k], depth+1)
				}
				for _, v := range extra {
					collectLoads(v, depth+1)
				}
			}
			for ui := 0; ui < nUnrollExtraRoots; ui++ {
				collectLoads(unrollExtraRoots[ui], 0)
			}
		}
		for bi := 0; bi < nLoopBlks; bi++ {
			if twoBlock && bi == 0 {
				continue
			}
			for _, nid := range f.blocks[loopBlks[bi]].nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op != irLoad {
					continue
				}
				found := false
				for k := 0; k < nCoveredLoads; k++ {
					if coveredLoads[k] == nid {
						found = true
						break
					}
				}
				if !found {
					return plan, false
				}
			}
		}
	}
	// Conservative YMM budget check so isSIMDReduceDAGLoop never blocks unrolling when YMMs would overflow.
	// Excess const/inv broadcasts spill to stack slots in emitSIMDReduceDAGLoop, so cap their YMM contribution.
	cappedConstInv := nConstInv
	if cappedConstInv > 6 {
		cappedConstInv = 6
	}
	estYMM := nAcc + 1 + cappedConstInv + 2
	if needScratch2 {
		estYMM++
	}
	if usesIdx {
		estYMM += 2
	}
	if estYMM > 14 {
		return plan, false
	}

	plan.bodyID = bodyID
	plan.condBlk = condBlk
	plan.nLoopBlks = nLoopBlks
	plan.loopBlks = loopBlks
	plan.twoBlock = twoBlock
	plan.preIncCond = preIncCond
	plan.idxPhiID = idxPhi.id
	plan.ptrBPhiID = ptrBPhiID
	plan.step = idxPhi.step
	plan.ptrBStep = ptrBStep
	plan.preUnroll = preUnroll
	plan.cmpOp = normCmp
	plan.limNode = limNode
	plan.nAcc = nAcc
	plan.nTrapGuards = nTrapGuards
	plan.trapGuards = trapGuards
	if (normCmp == irI32LtS || normCmp == irI32LtU || normCmp == irI32Ne) &&
		isSIMDConstTripsTooSmall(f, idxPhi.id, backPred, unitStep, normCmp, limNode, twoBlock, 8) {
		return plan, false
	}
	return plan, true
}

func (f *irFunc) isSIMDReduceDAGLoop(hdrID uint16) bool {
	_, ok := f.matchSIMDReduceDAGLoop(hdrID)
	return ok
}

func (e *irEmitter) tryEmitSIMDReduceDAGPreLoop(hdrID uint16) int {
	if !e.f.guardMode || !e.f.cpuHas(shared.AMD64AVX2) {
		return -1
	}
	plan, ok := e.ir.matchSIMDReduceDAGLoop(hdrID)
	if !ok {
		return -1
	}

	hdr := &e.ir.blocks[hdrID]
	inLoop := func(bid uint16) bool {
		for i := 0; i < plan.nLoopBlks; i++ {
			if plan.loopBlks[i] == bid {
				return true
			}
		}
		return false
	}
	backPred := plan.loopBlks[plan.nLoopBlks-1]
	isBadGP := func(r Reg) bool {
		return r == regNone || r == RAX || r == RDX || r == RBX || r == RSP
	}
	idxReg := e.ir.nodes[plan.idxPhiID].physReg
	if isBadGP(idxReg) {
		return -1
	}
	ptrBReg := Reg(regNone)
	if plan.ptrBPhiID != railIRNoVal {
		ptrBReg = e.ir.nodes[plan.ptrBPhiID].physReg
		if isBadGP(ptrBReg) || ptrBReg == idxReg {
			return -1
		}
	}
	var accRegs [4]Reg
	for i := 0; i < plan.nAcc; i++ {
		r := e.ir.nodes[plan.accs[i].phiID].physReg
		if isBadGP(r) || r == idxReg || r == ptrBReg {
			return -1
		}
		for j := 0; j < i; j++ {
			if accRegs[j] == r {
				return -1
			}
		}
		accRegs[i] = r
	}

	limIsConst := true
	limConst := uint32(0)
	limReg := Reg(regNone)
	if plan.limNode != railIRNoVal {
		limNd := &e.ir.nodes[plan.limNode]
		limIsConst = limNd.op == irConstI32
		limConst = uint32(limNd.imm64)
		limReg = limNd.physReg
		if !limIsConst && isBadGP(limReg) {
			return -1
		}
	}

	// Build topological DAG + collect distinct array sources.
	type rDagSrc struct {
		usePtrB    bool
		baseNode   uint16
		baseShift  byte
		baseReg    Reg
		baseOff    int32 // spill offset when baseReg == regNone && hasBaseOff
		hasBaseOff bool
		addConst   uint32 // from Wasm i32.add (wraps mod 2^32 in Wasm)
		loadOff    uint32 // from irLoad.imm32 (must not carry when added to Wasm addr)
		baseConst  uint32 // addConst + loadOff (mod 2^32)
		elemBytes  int64  // 1, 2, or 4
		memKind    uint8  // irMemI32, irMemI32_8U, irMemI32_8S, irMemI32_16U, irMemI32_16S
		ptrReg     Reg
		relDisp    int32
		sharedIdx  int8 // >=0 if shares ptrReg with an earlier static-base src
	}
	var srcs [4]rDagSrc
	nSrcs := 0
	findOrAddSrc := func(usePtrB bool, bn uint16, bShift byte, addC, loadOff uint32, eb int64, mk uint8) (int8, bool) {
		bc := addC + loadOff
		for i := 0; i < nSrcs; i++ {
			if srcs[i].usePtrB == usePtrB && srcs[i].baseNode == bn && srcs[i].baseShift == bShift && srcs[i].addConst == addC && srcs[i].loadOff == loadOff && srcs[i].elemBytes == eb && srcs[i].memKind == mk {
				return int8(i), true
			}
		}
		if nSrcs >= len(srcs) {
			return -1, false
		}
		var br Reg = regNone
		var bo int32
		var hasBo bool
		if bn != railIRNoVal {
			br = e.ir.nodes[bn].physReg
			if br == regNone {
				if e.ir.nodes[bn].homeSlot == railIRNoSlot {
					return -1, false
				}
				bo = e.spillOff(e.ir.nodes[bn].homeSlot)
				hasBo = true
			} else if isBadGP(br) {
				return -1, false
			}
		}
		idx := nSrcs
		srcs[idx] = rDagSrc{usePtrB: usePtrB, baseNode: bn, baseShift: bShift, baseReg: br, baseOff: bo, hasBaseOff: hasBo, addConst: addC, loadOff: loadOff, baseConst: bc, elemBytes: eb, memKind: mk, ptrReg: regNone, sharedIdx: -1}
		nSrcs++
		return int8(idx), true
	}

	type rDagNode struct {
		kind   rDagOpKind
		nid    uint16
		arg0   int8
		arg1   int8
		arg2   int8
		shImm  byte
		srcIdx int8
		imm32  uint32
		invReg Reg
		invOff int32 // spill offset if invReg == regNone
		isMask bool  // true if holds 0xFFFFFFFF / 0x00000000 lane mask
		uses   int16
	}
	var nodes [64]rDagNode
	nNodes := 0
	dagOK := true
	needAllOnes := false
	needZero := false
	needScratch2 := false
	usesIdx := false
	idxNodeIdx := -1

	addOrFindConst := func(val uint32) int8 {
		for i := 0; i < nNodes; i++ {
			if nodes[i].kind == rDagConst && nodes[i].imm32 == val {
				return int8(i)
			}
		}
		if nNodes >= len(nodes) {
			dagOK = false
			return -1
		}
		idx := nNodes
		nodes[idx] = rDagNode{kind: rDagConst, nid: railIRNoVal, arg0: -1, arg1: -1, arg2: -1, imm32: val}
		nNodes++
		return int8(idx)
	}

	var buildVal func(nid uint16) int8
	var buildAsMask func(nid uint16) int8
	var buildAsInt func(nid uint16) int8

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
		nd := &e.ir.nodes[nid]
		if nd.dead || nd.typ != mtI32 {
			dagOK = false
			return -1
		}
		if nid == plan.idxPhiID {
			if nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			usesIdx = true
			idx := nNodes
			nodes[idx] = rDagNode{kind: rDagIdx, nid: nid, arg0: -1, arg1: -1, arg2: -1}
			idxNodeIdx = idx
			nNodes++
			return int8(idx)
		}
		if nd.op.isConst() {
			c := uint32(nd.imm64)
			for i := 0; i < nNodes; i++ {
				if nodes[i].kind == rDagConst && nodes[i].imm32 == c {
					return int8(i)
				}
			}
			if nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			idx := nNodes
			nodes[idx] = rDagNode{kind: rDagConst, nid: nid, arg0: -1, arg1: -1, arg2: -1, imm32: c}
			nNodes++
			return int8(idx)
		}
		if isSIMDLoopInv(e.ir, nid, hdrID, backPred, inLoop) {
			if nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			if nd.physReg != regNone {
				if isBadGP(nd.physReg) {
					dagOK = false
					return -1
				}
				idx := nNodes
				nodes[idx] = rDagNode{kind: rDagInv, nid: nid, arg0: -1, arg1: -1, arg2: -1, invReg: nd.physReg}
				nNodes++
				return int8(idx)
			}
			if nd.homeSlot != railIRNoSlot {
				idx := nNodes
				nodes[idx] = rDagNode{kind: rDagInv, nid: nid, arg0: -1, arg1: -1, arg2: -1, invReg: regNone, invOff: e.spillOff(nd.homeSlot)}
				nNodes++
				return int8(idx)
			}
			dagOK = false
			return -1
		}
		if nd.op == irLoad {
			mk := nd.sub &^ irMemFlagMask
			eb, okE := rDagLoadElemBytes(mk)
			if !okE {
				dagOK = false
				return -1
			}
			preUnroll := plan.preUnroll
			if preUnroll == 0 {
				preUnroll = 1
			}
			uStep := plan.step / preUnroll
			pbUStep := plan.ptrBStep / preUnroll
			var rIVs [6]simdMapIV
			var rUseB [6]bool
			nRIVs := 0
			if eb >= uStep {
				rIVs[nRIVs] = simdMapIV{phiID: plan.idxPhiID, step: plan.step}
				rUseB[nRIVs] = false
				nRIVs++
			}
			if plan.ptrBPhiID != railIRNoVal && eb >= pbUStep {
				rIVs[nRIVs] = simdMapIV{phiID: plan.ptrBPhiID, step: plan.ptrBStep}
				rUseB[nRIVs] = true
				nRIVs++
			}
			ivk, bn, addC, lmo, okL := matchSIMDMapMemAddr(e.ir, nd, &rIVs, nRIVs, inLoop, eb, preUnroll)
			var bShift byte
			if !okL && preUnroll == 1 && nd.sub&irMemFlagMask == 0 && (eb == 2 || eb == 4) {
				wantShift := uint32(1)
				if eb == 4 {
					wantShift = 2
				}
				cur := nd.arg0
				var extra uint32
				for depth := 0; depth < 3 && cur != railIRNoVal && int(cur) < len(e.ir.nodes); depth++ {
					cn := &e.ir.nodes[cur]
					if cn.dead {
						break
					}
					if cn.op == irI32Add && inLoop(cn.block) {
						if e.ir.nodes[cn.arg1].op == irConstI32 {
							extra += uint32(e.ir.nodes[cn.arg1].imm64)
							cur = cn.arg0
							continue
						}
						if e.ir.nodes[cn.arg0].op == irConstI32 {
							extra += uint32(e.ir.nodes[cn.arg0].imm64)
							cur = cn.arg1
							continue
						}
					}
					var inner uint16 = railIRNoVal
					if cn.op == irI32Shl && cn.arg1 != railIRNoVal && e.ir.nodes[cn.arg1].op == irConstI32 && (uint32(e.ir.nodes[cn.arg1].imm64)&31) == wantShift {
						inner = cn.arg0
					} else if cn.op == irI32Mul && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
						if e.ir.nodes[cn.arg1].op == irConstI32 && int64(int32(e.ir.nodes[cn.arg1].imm64)) == eb {
							inner = cn.arg0
						} else if e.ir.nodes[cn.arg0].op == irConstI32 && int64(int32(e.ir.nodes[cn.arg0].imm64)) == eb {
							inner = cn.arg1
						}
					}
					if inner == railIRNoVal || int(inner) >= len(e.ir.nodes) {
						break
					}
					in := &e.ir.nodes[inner]
					if in.dead || in.op != irI32Add || !inLoop(in.block) || in.arg0 == railIRNoVal || in.arg1 == railIRNoVal {
						break
					}
					for k := 0; k < nRIVs; k++ {
						if rIVs[k].step != 1 {
							continue
						}
						var other uint16 = railIRNoVal
						if in.arg0 == rIVs[k].phiID {
							other = in.arg1
						} else if in.arg1 == rIVs[k].phiID {
							other = in.arg0
						}
						if other != railIRNoVal && int(other) < len(e.ir.nodes) && !e.ir.nodes[other].dead && e.ir.nodes[other].typ == mtI32 && !e.ir.nodes[other].op.isConst() && !inLoop(e.ir.nodes[other].block) {
							ivk, bn, addC, lmo, bShift, okL = int8(k), other, extra, nd.imm32, byte(wantShift), true
							break
						}
					}
					break
				}
			}
			if !okL {
				dagOK = false
				return -1
			}
			sIdx, okS := findOrAddSrc(rUseB[ivk], bn, bShift, addC, lmo, eb, mk)
			if !okS {
				dagOK = false
				return -1
			}
			if nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			idx := nNodes
			nodes[idx] = rDagNode{kind: rDagLoad, nid: nid, arg0: -1, arg1: -1, arg2: -1, srcIdx: sIdx}
			nNodes++
			return int8(idx)
		}

		switch nd.op {
		case irI32Add, irI32Sub, irI32Mul:
			if nd.op == irI32Sub && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
				xorID, shID := nd.arg0, nd.arg1
				xNd, sNd := &e.ir.nodes[xorID], &e.ir.nodes[shID]
				if !xNd.dead && !sNd.dead && xNd.op == irI32Xor && sNd.op == irI32ShrS &&
					sNd.arg0 != railIRNoVal && sNd.arg1 != railIRNoVal &&
					e.ir.nodes[sNd.arg1].op == irConstI32 && (e.ir.nodes[sNd.arg1].imm64&31) == 31 &&
					((xNd.arg0 == sNd.arg0 && xNd.arg1 == shID) || (xNd.arg1 == sNd.arg0 && xNd.arg0 == shID)) {
					aX := buildAsInt(sNd.arg0)
					if !dagOK || nNodes >= len(nodes) {
						dagOK = false
						return -1
					}
					idx := nNodes
					nodes[idx] = rDagNode{kind: rDagAbs, nid: nid, arg0: aX, arg1: -1, arg2: -1}
					nNodes++
					return int8(idx)
				}
			}
			a0 := buildAsInt(nd.arg0)
			a1 := buildAsInt(nd.arg1)
			if !dagOK || nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			k := rDagAdd
			if nd.op == irI32Sub {
				k = rDagSub
			} else if nd.op == irI32Mul {
				k = rDagMul
			}
			idx := nNodes
			nodes[idx] = rDagNode{kind: k, nid: nid, arg0: a0, arg1: a1, arg2: -1}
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
			k := rDagAnd
			if nd.op == irI32Or {
				k = rDagOr
			} else if nd.op == irI32Xor {
				k = rDagXor
			}
			idx := nNodes
			nodes[idx] = rDagNode{kind: k, nid: nid, arg0: r0, arg1: r1, arg2: -1, isMask: isM}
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
			k := rDagShlImm
			if nd.op == irI32ShrU {
				k = rDagShrUImm
			} else if nd.op == irI32ShrS {
				k = rDagShrSImm
			}
			idx := nNodes
			nodes[idx] = rDagNode{kind: k, nid: nid, arg0: a0, arg1: -1, arg2: -1, shImm: byte(uint32(e.ir.nodes[nd.arg1].imm64) & 31)}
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
			needScratch2 = true
			k := rDagUmulh
			if nd.op == irI32Smulh {
				k = rDagSmulh
			}
			idx := nNodes
			nodes[idx] = rDagNode{kind: k, nid: nid, arg0: a0, arg1: a1, arg2: -1, shImm: nd.sub}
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
			if !dagOK {
				return -1
			}
			uc := uint32(c)
			if uc&(uc-1) == 0 {
				sh := byte(bits.TrailingZeros32(uc))
				if nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				k := rDagDivSPow2
				if nd.op == irI32RemS {
					k = rDagRemSPow2
				}
				idx := nNodes
				nodes[idx] = rDagNode{kind: k, nid: nid, arg0: a0, arg1: -1, arg2: -1, shImm: sh}
				nNodes++
				return int8(idx)
			}
			needScratch2 = true
			magic, shift, addN := railcore.MagicS(uint64(uint32(c)), 32)
			mIdx := addOrFindConst(uint32(magic))
			if !dagOK {
				return -1
			}
			cIdx := int8(-1)
			k := rDagDivSConst
			if nd.op == irI32RemS {
				k = rDagRemSConst
				cIdx = addOrFindConst(uint32(c))
				if !dagOK {
					return -1
				}
			}
			if nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			addFlag := uint32(0)
			if addN {
				addFlag = 1
			}
			idx := nNodes
			nodes[idx] = rDagNode{kind: k, nid: nid, arg0: a0, arg1: mIdx, arg2: cIdx, shImm: byte(shift), imm32: addFlag}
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
					nodes[idx] = rDagNode{kind: rDagShrUImm, nid: nid, arg0: a0, arg1: -1, arg2: -1, shImm: byte(bits.TrailingZeros32(c))}
					nNodes++
					return int8(idx)
				}
				mIdx := addOrFindConst(c - 1)
				if !dagOK || nNodes >= len(nodes) {
					dagOK = false
					return -1
				}
				idx := nNodes
				nodes[idx] = rDagNode{kind: rDagAnd, nid: nid, arg0: a0, arg1: mIdx, arg2: -1}
				nNodes++
				return int8(idx)
			}
			needScratch2 = true
			magic, shift, addN := railcore.MagicU(uint64(c), 32)
			mIdx := addOrFindConst(uint32(magic))
			if !dagOK {
				return -1
			}
			cIdx := int8(-1)
			k := rDagDivUConst
			if nd.op == irI32RemU {
				k = rDagRemUConst
				cIdx = addOrFindConst(c)
				if !dagOK {
					return -1
				}
			}
			if nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			addFlag := uint32(0)
			if addN {
				addFlag = 1
			}
			idx := nNodes
			nodes[idx] = rDagNode{kind: k, nid: nid, arg0: a0, arg1: mIdx, arg2: cIdx, shImm: byte(shift), imm32: addFlag}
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
			var k rDagOpKind
			switch nd.op {
			case irI32Eq:
				k = rDagEq
			case irI32Ne:
				k = rDagNe
				needAllOnes = true
			case irI32LtS:
				k = rDagLtS
			case irI32LeS:
				k = rDagLeS
				needAllOnes = true
			case irI32GtS:
				k = rDagGtS
			case irI32GeS:
				k = rDagGeS
				needAllOnes = true
			case irI32LtU:
				k = rDagLtU
				needAllOnes = true
			case irI32LeU:
				k = rDagLeU
			case irI32GtU:
				k = rDagGtU
				needAllOnes = true
			case irI32GeU:
				k = rDagGeU
			}
			idx := nNodes
			nodes[idx] = rDagNode{kind: k, nid: nid, arg0: a0, arg1: a1, arg2: -1, isMask: true}
			nNodes++
			return int8(idx)
		case irI32Eqz:
			r0 := buildVal(nd.arg0)
			if !dagOK || nNodes >= len(nodes) {
				dagOK = false
				return -1
			}
			if nodes[r0].isMask {
				// eqz(mask) == mask ^ allOnes!
				needAllOnes = true
				idx := nNodes
				nodes[idx] = rDagNode{kind: rDagEqz, nid: nid, arg0: r0, arg1: -1, arg2: -1, isMask: true}
				nNodes++
				return int8(idx)
			}
			needZero = true
			idx := nNodes
			nodes[idx] = rDagNode{kind: rDagEqz, nid: nid, arg0: r0, arg1: -1, arg2: -1, isMask: true}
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
			idx := nNodes
			nodes[idx] = rDagNode{kind: rDagSelect, nid: nid, arg0: a0, arg1: a1, arg2: a2}
			nNodes++
			return int8(idx)
		default:
			dagOK = false
			return -1
		}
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
		nodes[idx] = rDagNode{kind: rDagMaskToBool, nid: railIRNoVal, arg0: r, arg1: -1, arg2: -1}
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
		nodes[idx] = rDagNode{kind: rDagBoolToMask, nid: railIRNoVal, arg0: r, arg1: -1, arg2: -1, isMask: true}
		nNodes++
		return int8(idx)
	}

	buildAsBit0Mask := func(nid uint16) int8 {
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
		idx := nNodes
		nodes[idx] = rDagNode{kind: rDagBit0ToMask, nid: railIRNoVal, arg0: r, arg1: -1, arg2: -1, isMask: true}
		nNodes++
		return int8(idx)
	}

	var exprIdx [4]int8
	var expr2Idx [4]int8
	var condIdx [4]int8
	for i := 0; i < plan.nAcc; i++ {
		exprIdx[i] = buildAsInt(plan.accs[i].exprRoot)
		if plan.accs[i].exprRoot2 != railIRNoVal {
			expr2Idx[i] = buildAsInt(plan.accs[i].exprRoot2)
		} else {
			expr2Idx[i] = -1
		}
		if plan.accs[i].condRoot != railIRNoVal {
			if plan.accs[i].condBit0 {
				condIdx[i] = buildAsBit0Mask(plan.accs[i].condRoot)
			} else {
				condIdx[i] = buildAsMask(plan.accs[i].condRoot)
			}
		} else {
			condIdx[i] = -1
		}
		if (plan.accs[i].op == rDagAccSumU64 || plan.accs[i].op == rDagAccSumS64) && plan.accs[i].condRoot != railIRNoVal {
			needScratch2 = true
		} else if plan.accs[i].op == rDagAccSumMulU64 && plan.accs[i].exprRoot != plan.accs[i].exprRoot2 {
			needScratch2 = true
		}
	}
	if !dagOK || (nSrcs == 0 && !usesIdx) {
		return -1
	}

	// Count uses of each DAG node.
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
	for i := 0; i < plan.nAcc; i++ {
		if exprIdx[i] >= 0 {
			nodes[exprIdx[i]].uses++
		}
		if expr2Idx[i] >= 0 {
			nodes[expr2Idx[i]].uses++
		}
		if condIdx[i] >= 0 {
			nodes[condIdx[i]].uses++
		}
	}

	// Collect free YMM registers.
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

	// Reserve YMM registers for: accumulators, scratch temp (1), allOnes (opt), zero (opt), hoisted consts/invs.
	var accYMM [4]Reg
	for i := 0; i < plan.nAcc; i++ {
		r, okV := popV()
		if !okV {
			return -1
		}
		accYMM[i] = r
	}
	scratchYMM, okV := popV()
	if !okV {
		return -1
	}
	scratch1YMM := Reg(regNone)
	if needScratch2 {
		r, okV := popV()
		if !okV {
			return -1
		}
		scratch1YMM = r
	}
	nHoisted := 0
	for i := 0; i < nNodes; i++ {
		if nodes[i].kind == rDagConst || nodes[i].kind == rDagInv || nodes[i].kind == rDagIdx {
			nHoisted++
		}
	}
	// When YMM pressure is tight (len(pool) < nHoisted + 5), spill eligible rDagConst/rDagInv
	// nodes to 4-byte stack slots (broadcast on demand into scratchYMM via vpbroadcastd, or
	// vpxor for const 0) so complex DAGs always have >= 5 YMMs for transient values.
	var spilledConst [64]bool
	var constSlot [64]int32
	constFrameBytes := int32(0)
	isSpillSafeConsumer := func(k rDagOpKind) bool {
		switch k {
		case rDagAdd, rDagSub, rDagMul, rDagAnd, rDagOr, rDagXor,
			rDagEq, rDagNe, rDagLtS, rDagLeS, rDagGtS, rDagGeS:
			return true
		}
		return false
	}
	canSpillConstNode := func(ci int) bool {
		if nodes[ci].kind != rDagConst && nodes[ci].kind != rDagInv {
			return false
		}
		for ai := 0; ai < plan.nAcc; ai++ {
			if int(exprIdx[ai]) == ci || int(expr2Idx[ai]) == ci || int(condIdx[ai]) == ci {
				return false
			}
		}
		for ui := 0; ui < nNodes; ui++ {
			u := &nodes[ui]
			if int(u.arg0) == ci || int(u.arg1) == ci || int(u.arg2) == ci {
				if !isSpillSafeConsumer(u.kind) {
					return false
				}
				// Ensure no other operand of u is already spilled (only 1 scratchYMM).
				if u.arg0 >= 0 && int(u.arg0) != ci && spilledConst[u.arg0] {
					return false
				}
				if u.arg1 >= 0 && int(u.arg1) != ci && spilledConst[u.arg1] {
					return false
				}
			}
		}
		return true
	}
	nSpilledSlots := int32(0)
	for len(pool) < nHoisted+5 {
		best := -1
		bestScore := int32(1 << 30)
		for ci := 0; ci < nNodes; ci++ {
			if spilledConst[ci] || !canSpillConstNode(ci) {
				continue
			}
			// Prefer const 0 (zero stack slot, vpxor), then lowest use count.
			sc := int32(nodes[ci].uses) * 4
			if nodes[ci].kind == rDagConst && nodes[ci].imm32 == 0 {
				sc = 0
			}
			if sc < bestScore {
				bestScore = sc
				best = ci
			}
		}
		if best < 0 {
			break
		}
		spilledConst[best] = true
		nHoisted--
		if !(nodes[best].kind == rDagConst && nodes[best].imm32 == 0) {
			constSlot[best] = nSpilledSlots * 4
			nSpilledSlots++
		}
	}
	if nSpilledSlots > 0 {
		constFrameBytes = (nSpilledSlots*4 + 15) &^ 15
	}

	step8YMM := Reg(regNone)
	step8OnStack := false
	if usesIdx {
		if len(pool) >= nHoisted+5 {
			r, okV := popV()
			if !okV {
				return -1
			}
			step8YMM = r
		} else {
			step8OnStack = true
		}
	}
	allOnesYMM := Reg(regNone)
	if needAllOnes && len(pool) >= nHoisted+5 {
		r, okV := popV()
		if !okV {
			return -1
		}
		allOnesYMM = r
	}
	zeroYMM := Reg(regNone)
	if needZero && len(pool) >= nHoisted+5 {
		r, okV := popV()
		if !okV {
			return -1
		}
		zeroYMM = r
	}

	var nodeVReg [64]Reg
	for i := 0; i < nNodes; i++ {
		if (nodes[i].kind == rDagConst || nodes[i].kind == rDagInv || nodes[i].kind == rDagIdx) && !spilledConst[i] {
			r, okV := popV()
			if !okV {
				return -1
			}
			nodeVReg[i] = r
		}
	}

	// Simulate linear YMM allocation over the DAG (freeing non-hoisted temps when remUses hits 0).
	var remUses [64]int16
	for i := 0; i < nNodes; i++ {
		remUses[i] = nodes[i].uses
	}
	for i := 0; i < nNodes; i++ {
		k := nodes[i].kind
		if k == rDagConst || k == rDagInv || k == rDagIdx {
			continue
		}
		if k == rDagLoad {
			r, okV := popV()
			if !okV {
				return -1
			}
			nodeVReg[i] = r
			continue
		}
		a0, a1, a2 := nodes[i].arg0, nodes[i].arg1, nodes[i].arg2
		reused := Reg(regNone)
		var freed [2]Reg
		nFreed := 0
		release := func(arg int8) {
			if arg < 0 {
				return
			}
			remUses[arg]--
			if remUses[arg] == 0 && nodes[arg].kind != rDagConst && nodes[arg].kind != rDagInv && nodes[arg].kind != rDagIdx {
				r := nodeVReg[arg]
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
		// rDagSelect needs its destination distinct from inputs while evaluating (t & m) | (f & ~m)
		// unless it uses scratchYMM, so reusing a freed input is always safe with scratchYMM!
		release(a0)
		release(a1)
		release(a2)
		if reused != regNone {
			nodeVReg[i] = reused
		} else {
			r, okV := popV()
			if !okV {
				return -1
			}
			nodeVReg[i] = r
		}
		for fi := 0; fi < nFreed; fi++ {
			pushV(freed[fi])
		}
	}

	// Assign GP pointer registers to distinct sources.
	var savedRegs [8]Reg
	nSaved := 0
	if nSrcs > 0 {
		srcs[0].ptrReg = RDX
	}
	loopUsedGP := uint32(1 << uint(idxReg))
	if ptrBReg != regNone {
		loopUsedGP |= 1 << uint(ptrBReg)
	}
	if !limIsConst {
		loopUsedGP |= 1 << uint(limReg)
	}
	for i := 0; i < plan.nAcc; i++ {
		loopUsedGP |= 1 << uint(accRegs[i])
	}
	for s := 0; s < nSrcs; s++ {
		if srcs[s].baseReg != regNone {
			loopUsedGP |= 1 << uint(srcs[s].baseReg)
		}
	}
	for i := 0; i < nNodes; i++ {
		if nodes[i].kind == rDagInv && nodes[i].invReg != regNone {
			loopUsedGP |= 1 << uint(nodes[i].invReg)
		}
	}
	// Reserve trap-guard boundNode registers BEFORE allocating source ptrRegs so
	// Step 3 cannot overwrite a boundNode.physReg read in Step 3b!
	for gi := 0; gi < plan.nTrapGuards; gi++ {
		bn := plan.trapGuards[gi].boundNode
		if bn != railIRNoVal && !e.ir.nodes[bn].op.isConst() {
			r := e.ir.nodes[bn].physReg
			if r != regNone {
				if isBadGP(r) {
					return -1
				}
				loopUsedGP |= 1 << uint(r)
			} else if e.ir.nodes[bn].homeSlot == railIRNoSlot {
				return -1
			}
		}
	}
	usedGP := uint32(hdr.loopLiveGP) | loopUsedGP

	for s := 1; s < nSrcs; s++ {
		// Try sharing a pointer register with an earlier source that has the same (usePtrB, baseNode, elemBytes).
		shared := int8(-1)
		for prev := 0; prev < s; prev++ {
			if srcs[prev].sharedIdx >= 0 || srcs[prev].usePtrB != srcs[s].usePtrB || srcs[prev].baseNode != srcs[s].baseNode || srcs[prev].baseShift != srcs[s].baseShift || srcs[prev].elemBytes != srcs[s].elemBytes {
				continue
			}
			var diff int64
			if srcs[prev].loadOff == 0 && srcs[s].loadOff == 0 {
				diff = int64(srcs[s].addConst) - int64(srcs[prev].addConst)
			} else if srcs[prev].addConst == srcs[s].addConst {
				diff = int64(srcs[s].loadOff) - int64(srcs[prev].loadOff)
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
		for gi := 0; gi < plan.nTrapGuards; gi++ {
			bn := plan.trapGuards[gi].boundNode
			if bn != railIRNoVal && !e.ir.nodes[bn].op.isConst() {
				r := e.ir.nodes[bn].physReg
				if r != regNone {
					if isBadGP(r) {
						return -1
					}
					loopUsedGP |= 1 << uint(r)
					usedGP |= 1 << uint(r)
				} else if e.ir.nodes[bn].homeSlot == railIRNoSlot {
					return -1
				}
			}
		}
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

	// Mark all used YMM registers as clobbered by SIMD.
	for i := 0; i < plan.nAcc; i++ {
		e.ir.simdClobFP = e.ir.simdClobFP.add(accYMM[i])
	}
	e.ir.simdClobFP = e.ir.simdClobFP.add(scratchYMM)
	if scratch1YMM != regNone {
		e.ir.simdClobFP = e.ir.simdClobFP.add(scratch1YMM)
	}
	if step8YMM != regNone {
		e.ir.simdClobFP = e.ir.simdClobFP.add(step8YMM)
	}
	if allOnesYMM != regNone {
		e.ir.simdClobFP = e.ir.simdClobFP.add(allOnesYMM)
	}
	if zeroYMM != regNone {
		e.ir.simdClobFP = e.ir.simdClobFP.add(zeroYMM)
	}
	for i := 0; i < nNodes; i++ {
		if !spilledConst[i] {
			e.ir.simdClobFP = e.ir.simdClobFP.add(nodeVReg[i])
		}
	}

	a := e.f.a
	for i := 0; i < nSaved; i++ {
		a.Push(savedRegs[i])
	}
	var bailPatches [64]int
	nBail := 0
	addBail := func(j int) {
		bailPatches[nBail] = j
		nBail++
	}

	// Step 1: Remaining step-units - 1 in EAX.
	if limIsConst {
		if limConst == 0 {
			a.XorSelf32(RAX)
		} else {
			a.MovImm32(RAX, int32(limConst))
		}
	} else {
		a.MovRegReg32(RAX, limReg)
	}
	if plan.cmpOp == irI32LtS {
		a.TestSelf(idxReg, false)
		addBail(a.JccPlaceholder(condL))
		a.AluRR(0x39, RAX, idxReg, false)
		addBail(a.JccPlaceholder(condLE))
		a.AluRR(0x29, RAX, idxReg, false)
	} else if plan.cmpOp == irI32LeS {
		a.TestSelf(idxReg, false)
		addBail(a.JccPlaceholder(condL))
		a.AluRR(0x39, RAX, idxReg, false)
		addBail(a.JccPlaceholder(condL))
		a.AluRI(0, RAX, 1, false)
		a.TestSelf(RAX, false)
		addBail(a.JccPlaceholder(condL))
		a.AluRR(0x29, RAX, idxReg, false)
	} else if plan.cmpOp == irI32LeU {
		a.AluRR(0x39, RAX, idxReg, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRI(0, RAX, 1, false)
		addBail(a.JccPlaceholder(condE))
		a.AluRR(0x29, RAX, idxReg, false)
	} else if plan.cmpOp == irI32Ne {
		a.AluRR(0x29, RAX, idxReg, false)
		addBail(a.JccPlaceholder(condE))
	} else {
		a.AluRR(0x29, RAX, idxReg, false)
		addBail(a.JccPlaceholder(condBE))
	}
	if plan.step > 1 && plan.cmpOp == irI32Ne {
		a.TestImm(RAX, uint32(plan.step-1), false)
		addBail(a.JccPlaceholder(condNE))
	}
	exitBlk := uint16(railIRNoBlock)
	canSkipTail := false
	if !plan.twoBlock && !plan.preIncCond && plan.cmpOp != irI32LeS && plan.cmpOp != irI32LeU && (plan.step == 1 || plan.cmpOp == irI32Ne) {
		okPhis := make([]uint16, 0, 2+plan.nAcc)
		okPhis = append(okPhis, plan.idxPhiID, plan.ptrBPhiID)
		for i := 0; i < plan.nAcc; i++ {
			okPhis = append(okPhis, plan.accs[i].phiID)
		}
		if eb, okE := e.canSkipScalarTail(hdrID, plan.condBlk, plan.loopBlks[:plan.nLoopBlks], okPhis); okE {
			exitBlk, canSkipTail = eb, true
		}
	}
	preUnroll := plan.preUnroll
	if preUnroll == 0 {
		preUnroll = 1
	}
	unitStep := plan.step / preUnroll
	ptrBUnitStep := plan.ptrBStep / preUnroll
	if !plan.twoBlock && !plan.preIncCond && !canSkipTail {
		a.AluRI(5, RAX, int32(plan.step), false)
		addBail(a.JccPlaceholder(condB))
	}

	// Step 2: Convert EAX (remaining_units - step) to kIters (multiple of 8, >= 8).
	stepShift := byte(0)
	if unitStep == 2 {
		stepShift = 1
	} else if unitStep == 4 {
		stepShift = 2
	}
	minUnits := int32(8 << stepShift)
	a.AluRI(7, RAX, minUnits, false)
	addBail(a.JccPlaceholder(condB))
	a.AluRI(4, RAX, -minUnits, false)
	if stepShift > 0 {
		a.ShiftImm(5, RAX, stepShift, false)
	}
	// Check that kIters * maxElemBytes (and kIters * ptrBUnitStep) fits in uint32.
	maxMul := int64(1)
	for s := 0; s < nSrcs; s++ {
		if srcs[s].elemBytes > maxMul {
			maxMul = srcs[s].elemBytes
		}
	}
	if plan.ptrBPhiID != railIRNoVal && ptrBUnitStep > maxMul {
		maxMul = ptrBUnitStep
	}
	if maxMul == 4 {
		a.TestImm(RAX, 0xC000_0000, false)
		addBail(a.JccPlaceholder(condNE))
	} else if maxMul == 2 {
		a.TestImm(RAX, 0x8000_0000, false)
		addBail(a.JccPlaceholder(condNE))
	}

	// Step 3: Compute 32-bit Wasm linear addresses & check 32-bit no-wrap for every source.
	for s := 0; s < nSrcs; s++ {
		ebShift := byte(0)
		if srcs[s].elemBytes == 2 {
			ebShift = 1
		} else if srcs[s].elemBytes == 4 {
			ebShift = 2
		}
		if srcs[s].sharedIdx >= 0 {
			pr := srcs[s].ptrReg
			if ebShift > 0 {
				a.ShiftImm(4, RAX, ebShift, false)
			}
			if srcs[s].relDisp > 0 {
				a.AluRI(0, pr, srcs[s].relDisp, false)
				addBail(a.JccPlaceholder(condB))
				a.AluRR(0x01, pr, RAX, false)
				addBail(a.JccPlaceholder(condB))
				a.AluRR(0x29, pr, RAX, false)
				a.AluRI(5, pr, srcs[s].relDisp, false)
			} else if srcs[s].relDisp < 0 {
				a.AluRI(5, pr, -srcs[s].relDisp, false)
				addBail(a.JccPlaceholder(condB))
				a.AluRR(0x01, pr, RAX, false)
				addBail(a.JccPlaceholder(condB))
				a.AluRR(0x29, pr, RAX, false)
				a.AluRI(0, pr, -srcs[s].relDisp, false)
			}
			if ebShift > 0 {
				a.ShiftImm(5, RAX, ebShift, false)
			}
			continue
		}
		pr := srcs[s].ptrReg
		ivStep := unitStep
		if srcs[s].usePtrB {
			a.MovRegReg32(pr, ptrBReg)
			ivStep = ptrBUnitStep
		} else {
			a.MovRegReg32(pr, idxReg)
		}
		addrShift := byte(0)
		if srcs[s].elemBytes/ivStep == 2 {
			addrShift = 1
		} else if srcs[s].elemBytes/ivStep == 4 {
			addrShift = 2
		}
		if srcs[s].baseShift != 0 {
			// Compute ((idx + base) << baseShift) mod 2^32.
			if srcs[s].baseReg != regNone {
				a.AluRR(0x01, pr, srcs[s].baseReg, false)
			} else if srcs[s].hasBaseOff {
				a.AluRM(0x03, pr, RSP, srcs[s].baseOff+int32(8*nSaved), false)
			}
			a.ShiftImm(4, pr, srcs[s].baseShift, false)
		} else {
			if addrShift == 2 {
				a.TestImm(pr, 0xC000_0000, false)
				addBail(a.JccPlaceholder(condNE))
				a.ShiftImm(4, pr, 2, false)
			} else if addrShift == 1 {
				a.TestImm(pr, 0x8000_0000, false)
				addBail(a.JccPlaceholder(condNE))
				a.ShiftImm(4, pr, 1, false)
			}
			if srcs[s].baseReg != regNone {
				a.AluRR(0x01, pr, srcs[s].baseReg, false)
			} else if srcs[s].hasBaseOff {
				a.AluRM(0x03, pr, RSP, srcs[s].baseOff+int32(8*nSaved), false)
			}
		}
		if srcs[s].addConst != 0 {
			a.AluRI(0, pr, int32(srcs[s].addConst), false)
		}
		if srcs[s].loadOff != 0 {
			a.AluRI(0, pr, int32(srcs[s].loadOff), false)
			addBail(a.JccPlaceholder(condB))
		}
		if ebShift > 0 {
			a.ShiftImm(4, RAX, ebShift, false)
		}
		a.AluRR(0x01, pr, RAX, false)
		addBail(a.JccPlaceholder(condB))
		a.AluRR(0x29, pr, RAX, false)
		if ebShift > 0 {
			a.ShiftImm(5, RAX, ebShift, false)
		}
	}

	// Step 3b: Verify all cold trap-exit bounds checks over [firstIV, lastIV]
	// before entering the SIMD reduction loop (bailing to scalar if out of bounds).
	for gi := 0; gi < plan.nTrapGuards; gi++ {
		tg := plan.trapGuards[gi]
		if tg.fromLoad {
			if tg.boundNode == railIRNoVal {
				a.MovImm32(guardTmp0, int32(tg.addOff))
			} else {
				bn := &e.ir.nodes[tg.boundNode]
				if bn.physReg != regNone {
					a.MovRegReg32(guardTmp0, bn.physReg)
				} else {
					a.Load32(guardTmp0, RSP, e.spillOff(bn.homeSlot)+int32(8*nSaved))
				}
				if tg.addOff != 0 {
					a.AluRI(0, guardTmp0, int32(tg.addOff), false)
				}
			}
			if tg.memOff != 0 {
				a.AluRI(0, guardTmp0, int32(tg.memOff), false)
				addBail(a.JccPlaceholder(condB))
			}
			// Ensure [guardTmp0, guardTmp0+4) does not overflow 32-bit and is within Wasm memory.
			a.AluRI(7, guardTmp0, -4, false)
			addBail(a.JccPlaceholder(condA))
			a.LeaDisp(guardTmp1, guardTmp0, 4)
			a.AluRM(0x3B, guardTmp1, RBX, -int32(bdCurBytes), true)
			addBail(a.JccPlaceholder(condA))
			a.Add64(guardTmp0, RBX)
			a.Load32(guardTmp0, guardTmp0, 0)
			if tg.shrShift != 0 {
				a.ShiftImm(5, guardTmp0, tg.shrShift, false)
			}
			if tg.subConst != 0 {
				a.AluRI(5, guardTmp0, tg.subConst, false)
			}
		} else {
			bn := &e.ir.nodes[tg.boundNode]
			if bn.op.isConst() {
				a.MovImm32(guardTmp0, int32(uint32(bn.imm64)))
			} else if bn.physReg != regNone {
				a.MovRegReg32(guardTmp0, bn.physReg)
			} else {
				a.Load32(guardTmp0, RSP, e.spillOff(bn.homeSlot)+int32(8*nSaved))
			}
		}
		ivReg := idxReg
		ivStep := plan.step
		if tg.ivIdx == 1 {
			ivReg = ptrBReg
			ivStep = plan.ptrBStep
		}
		a.MovRegReg32(guardTmp1, RAX)
		a.AluRI(5, guardTmp1, 1, false)
		if ivStep == 2 {
			a.ShiftImm(4, guardTmp1, 1, false)
		} else if ivStep == 4 {
			a.ShiftImm(4, guardTmp1, 2, false)
		}
		a.AluRR(0x01, guardTmp1, ivReg, false)
		if tg.isSigned {
			a.AluRR(0x39, guardTmp1, ivReg, false)
			addBail(a.JccPlaceholder(condL))
			if tg.isLe {
				a.AluRR(0x39, guardTmp0, ivReg, false)
				addBail(a.JccPlaceholder(condL))
				a.AluRR(0x39, guardTmp0, guardTmp1, false)
				addBail(a.JccPlaceholder(condL))
			} else {
				a.AluRR(0x39, guardTmp0, ivReg, false)
				addBail(a.JccPlaceholder(condLE))
				a.AluRR(0x39, guardTmp0, guardTmp1, false)
				addBail(a.JccPlaceholder(condLE))
			}
		} else {
			addBail(a.JccPlaceholder(condB))
			if tg.isLe {
				a.AluRR(0x39, guardTmp0, ivReg, false)
				addBail(a.JccPlaceholder(condB))
				a.AluRR(0x39, guardTmp0, guardTmp1, false)
				addBail(a.JccPlaceholder(condB))
			} else {
				a.AluRR(0x39, guardTmp0, ivReg, false)
				addBail(a.JccPlaceholder(condBE))
				a.AluRR(0x39, guardTmp0, guardTmp1, false)
				addBail(a.JccPlaceholder(condBE))
			}
		}
	}

	// Step 4: Load all hoisted constants/invariants and min/max initial accumulators into
	// XMM low lanes FIRST (while upper YMM bits are clean to avoid AVX-SSE transition stalls),
	// then splat to 256-bit YMM and initialize accumulators/masks with pure VEX instructions.
	hasHoisted := false
	for i := 0; i < nNodes; i++ {
		if (nodes[i].kind == rDagConst || nodes[i].kind == rDagInv) && !spilledConst[i] {
			hasHoisted = true
			break
		}
	}
	for i := 0; i < plan.nAcc; i++ {
		if plan.accs[i].op >= rDagAccMinS {
			a.VMovGprToXmm(accYMM[i], accRegs[i], false)
		}
	}
	if usesIdx {
		a.VMovGprToXmm(nodeVReg[idxNodeIdx], idxReg, false)
	}
	if hasHoisted {
		a.Push(RAX)
		for i := 0; i < nNodes; i++ {
			if spilledConst[i] {
				continue
			}
			nd := &nodes[i]
			vr := nodeVReg[i]
			if nd.kind == rDagConst && nd.imm32 != 0 {
				a.MovImm32(RAX, int32(nd.imm32))
				a.VMovGprToXmm(vr, RAX, false)
			} else if nd.kind == rDagInv {
				if nd.invReg != regNone {
					a.VMovGprToXmm(vr, nd.invReg, false)
				} else {
					extraOff := int32(8 + 8*nSaved)
					a.Load32(RAX, RSP, nd.invOff+extraOff)
					a.VMovGprToXmm(vr, RAX, false)
				}
			}
		}
		a.Pop(RAX)
		for i := 0; i < nNodes; i++ {
			if spilledConst[i] {
				continue
			}
			nd := &nodes[i]
			vr := nodeVReg[i]
			if nd.kind == rDagConst {
				if nd.imm32 == 0 {
					a.YPxor(vr, vr, vr)
				} else {
					a.YPbroadcastd(vr, vr)
				}
			} else if nd.kind == rDagInv {
				a.YPbroadcastd(vr, vr)
			}
		}
	}
	if constFrameBytes > 0 {
		a.AluRI(5, RSP, constFrameBytes, true)
		a.Push(RAX)
		for i := 0; i < nNodes; i++ {
			if !spilledConst[i] || (nodes[i].kind == rDagConst && nodes[i].imm32 == 0) {
				continue
			}
			nd := &nodes[i]
			slot := constSlot[i] + 8
			if nd.kind == rDagConst {
				a.MovImm32(RAX, int32(nd.imm32))
				a.StoreRsp32(slot, RAX)
			} else if nd.kind == rDagInv {
				if nd.invReg != regNone {
					a.StoreRsp32(slot, nd.invReg)
				} else {
					extraOff := 8 + constFrameBytes + int32(8*nSaved)
					a.Load32(RAX, RSP, nd.invOff+extraOff)
					a.StoreRsp32(slot, RAX)
				}
			}
		}
		a.Pop(RAX)
	}
	if allOnesYMM != regNone {
		a.YPcmpeqd(allOnesYMM, allOnesYMM, allOnesYMM)
	}
	if zeroYMM != regNone {
		a.YPxor(zeroYMM, zeroYMM, zeroYMM)
	}
	if usesIdx {
		iv := nodeVReg[idxNodeIdx]
		a.YPbroadcastd(iv, iv)
		a.Push(RAX)
		switch unitStep {
		case 1, 2, 4, 8, -1:
			a.MovImm64(RAX, 0x0706050403020100)
			a.VMovGprToXmm(scratchYMM, RAX, true)
			a.YPmovzxbd(scratchYMM, scratchYMM)
			switch unitStep {
			case 2:
				a.YPslldImm(scratchYMM, scratchYMM, 1)
			case 4:
				a.YPslldImm(scratchYMM, scratchYMM, 2)
			case 8:
				a.YPslldImm(scratchYMM, scratchYMM, 3)
			}
			if unitStep == -1 {
				a.YPsubd(iv, iv, scratchYMM)
			} else {
				a.YPaddd(iv, iv, scratchYMM)
			}
		default:
			st32 := uint64(uint32(unitStep))
			a.AluRI(5, RSP, 32, true)
			for q := 0; q < 4; q++ {
				lo := uint64(2*q) * st32
				hi := uint64(2*q+1) * st32
				a.MovImm64(RAX, (lo&0xFFFF_FFFF)|(hi<<32))
				a.StoreRsp64(int32(q*8), RAX)
			}
			a.YMovdquLoadDisp(scratchYMM, RSP, 0)
			a.YPaddd(iv, iv, scratchYMM)
			a.AluRI(0, RSP, 32, true)
		}
		if !step8OnStack {
			a.MovImm32(RAX, int32(8*unitStep))
			a.VMovGprToXmm(step8YMM, RAX, false)
			a.YPbroadcastd(step8YMM, step8YMM)
		}
		a.Pop(RAX)
		if step8OnStack {
			a.Push(RAX)
			a.MovImm32(RAX, int32(8*unitStep))
			a.Push(RAX)
			a.Load64(RAX, RSP, 8)
		}
	}
	for i := 0; i < plan.nAcc; i++ {
		if plan.accs[i].op >= rDagAccMinS {
			a.YPbroadcastd(accYMM[i], accYMM[i])
		} else if plan.accs[i].op == rDagAccAnd {
			a.YPcmpeqd(accYMM[i], accYMM[i], accYMM[i])
		} else {
			a.YPxor(accYMM[i], accYMM[i], accYMM[i])
		}
	}

	// Step 5: Advance idxReg (and ptrBReg) by kIters*step, then run 8-elem/iter AVX2 loop.
	if stepShift > 0 {
		a.ShiftImm(4, RAX, stepShift, false)
		a.AluRR(0x01, idxReg, RAX, false)
		a.ShiftImm(5, RAX, stepShift, false)
	} else {
		a.AluRR(0x01, idxReg, RAX, false)
	}
	if ptrBReg != regNone {
		bShift := byte(0)
		if ptrBUnitStep == 2 {
			bShift = 1
		} else if ptrBUnitStep == 4 {
			bShift = 2
		}
		if bShift > 0 {
			a.ShiftImm(4, RAX, bShift, false)
			a.AluRR(0x01, ptrBReg, RAX, false)
			a.ShiftImm(5, RAX, bShift, false)
		} else {
			a.AluRR(0x01, ptrBReg, RAX, false)
		}
	}

	a.Align16()
	vecLoopTop := a.Len()

	step8StackBytes := int32(0)
	if step8OnStack {
		step8StackBytes = 16
	}
	loadOp := func(arg int8) Reg {
		if !spilledConst[arg] {
			return nodeVReg[arg]
		}
		if nodes[arg].kind == rDagConst && nodes[arg].imm32 == 0 {
			a.YPxor(scratchYMM, scratchYMM, scratchYMM)
			return scratchYMM
		}
		a.YBroadcastDLoadDisp(scratchYMM, RSP, constSlot[arg]+step8StackBytes)
		return scratchYMM
	}

	for i := 0; i < nNodes; i++ {
		nd := &nodes[i]
		dst := nodeVReg[i]
		switch nd.kind {
		case rDagConst, rDagInv, rDagIdx:
			continue
		case rDagLoad:
			s := &srcs[nd.srcIdx]
			switch s.memKind {
			case irMemI8U:
				a.YPmovzxbdLoadIdx(dst, RBX, s.ptrReg, s.relDisp)
			case irMemI8S:
				a.YPmovsxbdLoadIdx(dst, RBX, s.ptrReg, s.relDisp)
			case irMemI16U:
				a.YPmovzxwdLoadIdx(dst, RBX, s.ptrReg, s.relDisp)
			case irMemI16S:
				a.YPmovsxwdLoadIdx(dst, RBX, s.ptrReg, s.relDisp)
			default:
				a.YMovdquLoadIdx(dst, RBX, s.ptrReg, s.relDisp)
			}
		case rDagAdd:
			a.YPaddd(dst, loadOp(nd.arg0), loadOp(nd.arg1))
		case rDagSub:
			a.YPsubd(dst, loadOp(nd.arg0), loadOp(nd.arg1))
		case rDagAbs:
			a.YPabsd(dst, nodeVReg[nd.arg0])
		case rDagMul:
			a.YPmulld(dst, loadOp(nd.arg0), loadOp(nd.arg1))
		case rDagAnd:
			a.YPand(dst, loadOp(nd.arg0), loadOp(nd.arg1))
		case rDagOr:
			a.YPor(dst, loadOp(nd.arg0), loadOp(nd.arg1))
		case rDagXor:
			a.YPxor(dst, loadOp(nd.arg0), loadOp(nd.arg1))
		case rDagShlImm:
			a.YPslldImm(dst, nodeVReg[nd.arg0], nd.shImm)
		case rDagShrUImm:
			a.YPsrldImm(dst, nodeVReg[nd.arg0], nd.shImm)
		case rDagShrSImm:
			a.YPsradImm(dst, nodeVReg[nd.arg0], nd.shImm)
		case rDagUmulh:
			r0, r1 := nodeVReg[nd.arg0], nodeVReg[nd.arg1]
			a.YPmuludq(scratchYMM, r0, r1)
			a.YPsrlqImm(scratch1YMM, r0, 32)
			a.YPmuludq(scratch1YMM, scratch1YMM, r1)
			a.YPsrlqImm(scratchYMM, scratchYMM, 32)
			a.YPblendd(dst, scratchYMM, scratch1YMM, 0xAA)
			if nd.shImm > 0 {
				a.YPsrldImm(dst, dst, nd.shImm)
			}
		case rDagSmulh:
			r0, r1 := nodeVReg[nd.arg0], nodeVReg[nd.arg1]
			a.YPmuldq(scratchYMM, r0, r1)
			a.YPsrlqImm(scratch1YMM, r0, 32)
			a.YPmuldq(scratch1YMM, scratch1YMM, r1)
			a.YPsrlqImm(scratchYMM, scratchYMM, 32)
			a.YPblendd(dst, scratchYMM, scratch1YMM, 0xAA)
			if nd.shImm > 0 {
				a.YPsradImm(dst, dst, nd.shImm)
			}
		case rDagDivSPow2:
			r0 := nodeVReg[nd.arg0]
			a.YPsradImm(scratchYMM, r0, 31)
			a.YPsrldImm(scratchYMM, scratchYMM, 32-nd.shImm)
			a.YPaddd(dst, r0, scratchYMM)
			a.YPsradImm(dst, dst, nd.shImm)
		case rDagRemSPow2:
			r0 := nodeVReg[nd.arg0]
			a.YPsradImm(scratchYMM, r0, 31)
			a.YPsrldImm(scratchYMM, scratchYMM, 32-nd.shImm)
			a.YPaddd(scratchYMM, r0, scratchYMM)
			a.YPsradImm(scratchYMM, scratchYMM, nd.shImm)
			a.YPslldImm(scratchYMM, scratchYMM, nd.shImm)
			a.YPsubd(dst, r0, scratchYMM)
		case rDagDivSConst, rDagRemSConst:
			r0, rM := nodeVReg[nd.arg0], nodeVReg[nd.arg1]
			a.YPmuldq(scratchYMM, r0, rM)
			a.YPsrlqImm(scratch1YMM, r0, 32)
			a.YPmuldq(scratch1YMM, scratch1YMM, rM)
			a.YPsrlqImm(scratchYMM, scratchYMM, 32)
			a.YPblendd(scratchYMM, scratchYMM, scratch1YMM, 0xAA)
			if nd.imm32 != 0 {
				a.YPaddd(scratchYMM, scratchYMM, r0)
			}
			if nd.shImm > 0 {
				a.YPsradImm(scratchYMM, scratchYMM, nd.shImm)
			}
			a.YPsrldImm(scratch1YMM, r0, 31)
			if nd.kind == rDagDivSConst {
				a.YPaddd(dst, scratchYMM, scratch1YMM)
			} else {
				a.YPaddd(scratchYMM, scratchYMM, scratch1YMM)
				a.YPmulld(scratchYMM, scratchYMM, nodeVReg[nd.arg2])
				a.YPsubd(dst, r0, scratchYMM)
			}
		case rDagDivUConst, rDagRemUConst:
			r0, rM := nodeVReg[nd.arg0], nodeVReg[nd.arg1]
			a.YPmuludq(scratchYMM, r0, rM)
			a.YPsrlqImm(scratch1YMM, r0, 32)
			a.YPmuludq(scratch1YMM, scratch1YMM, rM)
			a.YPsrlqImm(scratchYMM, scratchYMM, 32)
			a.YPblendd(scratchYMM, scratchYMM, scratch1YMM, 0xAA)
			if nd.imm32 != 0 {
				a.YPsubd(scratch1YMM, r0, scratchYMM)
				a.YPsrldImm(scratch1YMM, scratch1YMM, 1)
				a.YPaddd(scratchYMM, scratch1YMM, scratchYMM)
			}
			if nd.kind == rDagDivUConst {
				if nd.shImm > 0 {
					a.YPsrldImm(dst, scratchYMM, nd.shImm)
				} else if dst != scratchYMM {
					a.YMovdqu(dst, scratchYMM)
				}
			} else {
				if nd.shImm > 0 {
					a.YPsrldImm(scratchYMM, scratchYMM, nd.shImm)
				}
				a.YPmulld(scratchYMM, scratchYMM, nodeVReg[nd.arg2])
				a.YPsubd(dst, r0, scratchYMM)
			}
		case rDagEq:
			a.YPcmpeqd(dst, loadOp(nd.arg0), loadOp(nd.arg1))
		case rDagNe:
			a.YPcmpeqd(dst, loadOp(nd.arg0), loadOp(nd.arg1))
			if allOnesYMM != regNone {
				a.YPxor(dst, dst, allOnesYMM)
			} else {
				a.YPcmpeqd(scratchYMM, scratchYMM, scratchYMM)
				a.YPxor(dst, dst, scratchYMM)
			}
		case rDagGtS:
			a.YPcmpgtd(dst, loadOp(nd.arg0), loadOp(nd.arg1))
		case rDagLtS:
			a.YPcmpgtd(dst, loadOp(nd.arg1), loadOp(nd.arg0))
		case rDagLeS:
			a.YPcmpgtd(dst, loadOp(nd.arg0), loadOp(nd.arg1))
			if allOnesYMM != regNone {
				a.YPxor(dst, dst, allOnesYMM)
			} else {
				a.YPcmpeqd(scratchYMM, scratchYMM, scratchYMM)
				a.YPxor(dst, dst, scratchYMM)
			}
		case rDagGeS:
			a.YPcmpgtd(dst, loadOp(nd.arg1), loadOp(nd.arg0))
			if allOnesYMM != regNone {
				a.YPxor(dst, dst, allOnesYMM)
			} else {
				a.YPcmpeqd(scratchYMM, scratchYMM, scratchYMM)
				a.YPxor(dst, dst, scratchYMM)
			}
		case rDagLtU:
			a.YPmaxud(scratchYMM, nodeVReg[nd.arg0], nodeVReg[nd.arg1])
			a.YPcmpeqd(dst, scratchYMM, nodeVReg[nd.arg0])
			if allOnesYMM != regNone {
				a.YPxor(dst, dst, allOnesYMM)
			} else {
				a.YPcmpeqd(scratchYMM, scratchYMM, scratchYMM)
				a.YPxor(dst, dst, scratchYMM)
			}
		case rDagLeU:
			a.YPminud(scratchYMM, nodeVReg[nd.arg0], nodeVReg[nd.arg1])
			a.YPcmpeqd(dst, scratchYMM, nodeVReg[nd.arg0])
		case rDagGtU:
			a.YPminud(scratchYMM, nodeVReg[nd.arg0], nodeVReg[nd.arg1])
			a.YPcmpeqd(dst, scratchYMM, nodeVReg[nd.arg0])
			if allOnesYMM != regNone {
				a.YPxor(dst, dst, allOnesYMM)
			} else {
				a.YPcmpeqd(scratchYMM, scratchYMM, scratchYMM)
				a.YPxor(dst, dst, scratchYMM)
			}
		case rDagGeU:
			a.YPmaxud(scratchYMM, nodeVReg[nd.arg0], nodeVReg[nd.arg1])
			a.YPcmpeqd(dst, scratchYMM, nodeVReg[nd.arg0])
		case rDagEqz:
			if nodes[nd.arg0].isMask {
				if allOnesYMM != regNone {
					a.YPxor(dst, nodeVReg[nd.arg0], allOnesYMM)
				} else {
					a.YPcmpeqd(scratchYMM, scratchYMM, scratchYMM)
					a.YPxor(dst, nodeVReg[nd.arg0], scratchYMM)
				}
			} else {
				if zeroYMM != regNone {
					a.YPcmpeqd(dst, nodeVReg[nd.arg0], zeroYMM)
				} else {
					a.YPxor(scratchYMM, scratchYMM, scratchYMM)
					a.YPcmpeqd(dst, nodeVReg[nd.arg0], scratchYMM)
				}
			}
		case rDagMaskToBool:
			a.YPsrldImm(dst, nodeVReg[nd.arg0], 31)
		case rDagBoolToMask:
			if zeroYMM != regNone {
				a.YPcmpeqd(dst, nodeVReg[nd.arg0], zeroYMM)
			} else {
				a.YPxor(scratchYMM, scratchYMM, scratchYMM)
				a.YPcmpeqd(dst, nodeVReg[nd.arg0], scratchYMM)
			}
			if allOnesYMM != regNone {
				a.YPxor(dst, dst, allOnesYMM)
			} else {
				a.YPcmpeqd(scratchYMM, scratchYMM, scratchYMM)
				a.YPxor(dst, dst, scratchYMM)
			}
		case rDagBit0ToMask:
			a.YPslldImm(dst, nodeVReg[nd.arg0], 31)
			a.YPsradImm(dst, dst, 31)
		case rDagSelect:
			rT := nodeVReg[nd.arg0]
			rF := nodeVReg[nd.arg1]
			rM := nodeVReg[nd.arg2]
			// dst = (rT & rM) | (rF & ~rM) using scratchYMM.
			a.YPandn(scratchYMM, rM, rF)
			a.YPand(dst, rT, rM)
			a.YPor(dst, dst, scratchYMM)
		}
	}

	// Update each vector accumulator.
	for i := 0; i < plan.nAcc; i++ {
		sp := &plan.accs[i]
		vrExpr := nodeVReg[exprIdx[i]]
		if condIdx[i] < 0 {
			switch sp.op {
			case rDagAccSum:
				a.YPaddd(accYMM[i], accYMM[i], vrExpr)
			case rDagAccSumU64:
				a.YPsrlqImm(scratchYMM, vrExpr, 32)
				a.YPaddq(accYMM[i], accYMM[i], scratchYMM)
				a.YPsllqImm(scratchYMM, vrExpr, 32)
				a.YPsrlqImm(scratchYMM, scratchYMM, 32)
				a.YPaddq(accYMM[i], accYMM[i], scratchYMM)
			case rDagAccSumS64:
				a.YPmovsxdq(scratchYMM, vrExpr)
				a.YPaddq(accYMM[i], accYMM[i], scratchYMM)
				a.YExtractI128(scratchYMM, vrExpr, 1)
				a.YPmovsxdq(scratchYMM, scratchYMM)
				a.YPaddq(accYMM[i], accYMM[i], scratchYMM)
			case rDagAccSumMulU64:
				vrB := nodeVReg[expr2Idx[i]]
				a.YPmuludq(scratchYMM, vrExpr, vrB)
				a.YPaddq(accYMM[i], accYMM[i], scratchYMM)
				a.YPsrlqImm(scratchYMM, vrExpr, 32)
				if vrB == vrExpr {
					a.YPmuludq(scratchYMM, scratchYMM, scratchYMM)
				} else {
					a.YPsrlqImm(scratch1YMM, vrB, 32)
					a.YPmuludq(scratchYMM, scratchYMM, scratch1YMM)
				}
				a.YPaddq(accYMM[i], accYMM[i], scratchYMM)
			case rDagAccXor:
				a.YPxor(accYMM[i], accYMM[i], vrExpr)
			case rDagAccOr:
				a.YPor(accYMM[i], accYMM[i], vrExpr)
			case rDagAccAnd:
				a.YPand(accYMM[i], accYMM[i], vrExpr)
			case rDagAccMinS:
				a.YPminsd(accYMM[i], accYMM[i], vrExpr)
			case rDagAccMaxS:
				a.YPmaxsd(accYMM[i], accYMM[i], vrExpr)
			case rDagAccMinU:
				a.YPminud(accYMM[i], accYMM[i], vrExpr)
			case rDagAccMaxU:
				a.YPmaxud(accYMM[i], accYMM[i], vrExpr)
			}
		} else {
			vrMask := nodeVReg[condIdx[i]]
			// Fast path: conditional count (+1 when condTrue) -> acc -= mask (since mask is -1 or 0!).
			if sp.op == rDagAccSum && sp.condTrue && nodes[exprIdx[i]].kind == rDagConst && nodes[exprIdx[i]].imm32 == 1 {
				a.YPsubd(accYMM[i], accYMM[i], vrMask)
				continue
			}
			if sp.op == rDagAccSumU64 || sp.op == rDagAccSumS64 {
				if sp.condTrue {
					a.YPand(scratch1YMM, vrExpr, vrMask)
				} else {
					a.YPandn(scratch1YMM, vrMask, vrExpr)
				}
				if sp.op == rDagAccSumU64 {
					a.YPsrlqImm(scratchYMM, scratch1YMM, 32)
					a.YPaddq(accYMM[i], accYMM[i], scratchYMM)
					a.YPsllqImm(scratch1YMM, scratch1YMM, 32)
					a.YPsrlqImm(scratch1YMM, scratch1YMM, 32)
					a.YPaddq(accYMM[i], accYMM[i], scratch1YMM)
				} else {
					a.YPmovsxdq(scratchYMM, scratch1YMM)
					a.YPaddq(accYMM[i], accYMM[i], scratchYMM)
					a.YExtractI128(scratchYMM, scratch1YMM, 1)
					a.YPmovsxdq(scratchYMM, scratchYMM)
					a.YPaddq(accYMM[i], accYMM[i], scratchYMM)
				}
				continue
			}
			if sp.op == rDagAccAnd {
				if nodes[exprIdx[i]].kind == rDagConst && nodes[exprIdx[i]].imm32 == 0 {
					if sp.condTrue {
						a.YPandn(accYMM[i], vrMask, accYMM[i])
					} else {
						a.YPand(accYMM[i], accYMM[i], vrMask)
					}
				} else if sp.condTrue {
					a.YPandn(scratchYMM, vrExpr, vrMask)
					a.YPandn(accYMM[i], scratchYMM, accYMM[i])
				} else {
					a.YPor(scratchYMM, vrExpr, vrMask)
					a.YPand(accYMM[i], accYMM[i], scratchYMM)
				}
				continue
			}
			if sp.op >= rDagAccMinS {
				switch sp.op {
				case rDagAccMinS:
					a.YPminsd(scratchYMM, accYMM[i], vrExpr)
				case rDagAccMaxS:
					a.YPmaxsd(scratchYMM, accYMM[i], vrExpr)
				case rDagAccMinU:
					a.YPminud(scratchYMM, accYMM[i], vrExpr)
				case rDagAccMaxU:
					a.YPmaxud(scratchYMM, accYMM[i], vrExpr)
				}
				if sp.condTrue {
					a.YPand(scratchYMM, scratchYMM, vrMask)
					a.YPandn(accYMM[i], vrMask, accYMM[i])
				} else {
					a.YPandn(scratchYMM, vrMask, scratchYMM)
					a.YPand(accYMM[i], accYMM[i], vrMask)
				}
				a.YPor(accYMM[i], accYMM[i], scratchYMM)
				continue
			}
			if sp.condTrue {
				a.YPand(scratchYMM, vrExpr, vrMask)
			} else {
				a.YPandn(scratchYMM, vrMask, vrExpr)
			}
			switch sp.op {
			case rDagAccSum:
				a.YPaddd(accYMM[i], accYMM[i], scratchYMM)
			case rDagAccXor:
				a.YPxor(accYMM[i], accYMM[i], scratchYMM)
			case rDagAccOr:
				a.YPor(accYMM[i], accYMM[i], scratchYMM)
			}
		}
	}

	if usesIdx {
		if step8OnStack {
			a.YBroadcastDLoadDisp(scratchYMM, RSP, 0)
			a.YPaddd(nodeVReg[idxNodeIdx], nodeVReg[idxNodeIdx], scratchYMM)
		} else {
			a.YPaddd(nodeVReg[idxNodeIdx], nodeVReg[idxNodeIdx], step8YMM)
		}
	}
	for s := 0; s < nSrcs; s++ {
		if srcs[s].sharedIdx < 0 {
			a.AluRI(0, srcs[s].ptrReg, int32(srcs[s].elemBytes*8), true)
		}
	}
	a.AluRI(5, RAX, 8, false)
	a.PatchRel32(a.JccPlaceholder(condNE), vecLoopTop)
	if step8OnStack {
		a.AluRI(0, RSP, 16, true)
	}
	if constFrameBytes > 0 {
		a.AluRI(0, RSP, constFrameBytes, true)
	}

	// Step 6: Horizontal reduce each accYMM[i] into XMM lane 0, VZeroUpper once,
	// then extract scalar results with MovXmmToGpr (zero AVX-SSE transition stalls!).
	for i := 0; i < plan.nAcc; i++ {
		v := accYMM[i]
		if plan.accs[i].op == rDagAccSumU64 || plan.accs[i].op == rDagAccSumS64 || plan.accs[i].op == rDagAccSumMulU64 {
			a.YExtractI128(scratchYMM, v, 1)
			a.YPaddq(v, v, scratchYMM)
			a.YPshufd(scratchYMM, v, 0x4E)
			a.YPaddq(v, v, scratchYMM)
			continue
		}
		emitComb := func() {
			switch plan.accs[i].op {
			case rDagAccSum:
				a.YPaddd(v, v, scratchYMM)
			case rDagAccXor:
				a.YPxor(v, v, scratchYMM)
			case rDagAccOr:
				a.YPor(v, v, scratchYMM)
			case rDagAccAnd:
				a.YPand(v, v, scratchYMM)
			case rDagAccMinS:
				a.YPminsd(v, v, scratchYMM)
			case rDagAccMaxS:
				a.YPmaxsd(v, v, scratchYMM)
			case rDagAccMinU:
				a.YPminud(v, v, scratchYMM)
			case rDagAccMaxU:
				a.YPmaxud(v, v, scratchYMM)
			}
		}
		a.YExtractI128(scratchYMM, v, 1)
		emitComb()
		a.YPshufd(scratchYMM, v, 0x4E)
		emitComb()
		a.YPshufd(scratchYMM, v, 0x01)
		emitComb()
	}
	a.VZeroUpper()
	for i := 0; i < plan.nAcc; i++ {
		if plan.accs[i].op == rDagAccSumU64 || plan.accs[i].op == rDagAccSumS64 || plan.accs[i].op == rDagAccSumMulU64 {
			a.MovXmmToGpr(RAX, accYMM[i], true)
			a.AluRR(0x01, accRegs[i], RAX, true)
			continue
		}
		if plan.accs[i].op >= rDagAccMinS {
			a.MovXmmToGpr(accRegs[i], accYMM[i], false)
			continue
		}
		a.MovXmmToGpr(RAX, accYMM[i], false)
		switch plan.accs[i].op {
		case rDagAccSum:
			a.AluRR(0x01, accRegs[i], RAX, false)
		case rDagAccXor:
			a.AluRR(0x31, accRegs[i], RAX, false)
		case rDagAccOr:
			a.AluRR(0x09, accRegs[i], RAX, false)
		case rDagAccAnd:
			a.AluRR(0x21, accRegs[i], RAX, false)
		}
	}
	if canSkipTail {
		for i := nSaved - 1; i >= 0; i-- {
			a.Pop(savedRegs[i])
		}
		if limIsConst {
			if limConst == 0 {
				a.TestSelf(idxReg, false)
			} else {
				a.AluRI(7, idxReg, int32(limConst), false)
			}
		} else {
			a.Cmp32(idxReg, limReg)
		}
		e.emitSkipScalarTailExit(plan.condBlk, exitBlk)
		jScalar := a.JmpPlaceholder()
		bailOff := a.Len()
		for i := 0; i < nBail; i++ {
			a.PatchRel32(bailPatches[i], bailOff)
		}
		for i := nSaved - 1; i >= 0; i-- {
			a.Pop(savedRegs[i])
		}
		a.PatchRel32(jScalar, a.Len())
		a.Align16()
		e.raxVal = railIRNoVal
		e.rdxVal = railIRNoVal
		return a.Len()
	}
	bailOff := a.Len()
	for i := 0; i < nBail; i++ {
		a.PatchRel32(bailPatches[i], bailOff)
	}
	for i := nSaved - 1; i >= 0; i-- {
		a.Pop(savedRegs[i])
	}
	a.Align16()
	e.raxVal = railIRNoVal
	e.rdxVal = railIRNoVal
	return a.Len()
}
