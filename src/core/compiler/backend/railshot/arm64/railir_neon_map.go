// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// neonMapPlan describes a general 1-block bottom-tested elementwise map/stencil
// loop (1..4 contiguous f64/f32/i32 stores fed by a pure DAG of loads,
// invariants, constants, and arithmetic) eligible for a 128-bit NEON pre-loop.
type neonMapPlan struct {
	elemTyp     machineType // mtF64, mtF32, mtI32
	elemSz      uint32      // 8, 4, 4
	lanes       uint32      // 2, 4, 4
	step        uint32      // step of stepping Phis (elemSz, preUnroll*elemSz, or 1 if scaled)
	preUnroll   uint32      // 1, 2, or 4 (when source Wasm loop was pre-unrolled)
	scaled      bool        // true if step==1 and addresses use phi<<log2(elemSz)
	twoBlock    bool        // true if top-tested loop (hdr tests pre-increment Phi)
	loopBlks    [8]uint16
	nLoopBlks   int
	condPhi     int    // index into stepPhis
	cmpOp       irOp   // normalized continue cond: irI32Ne, irI32LtU, irI32LtS
	limNode     uint16 // limit node or railIRNoVal (for != 0)
	stepPhis    [4]neonMapStepPhi
	nStep       int
	accPhis     [2]neonMapAccPhi
	nAccs       int
	delayPhis   [2]neonMapDelayPhi
	nDelays     int
	bases       [4]neonMapBase
	nBases      int
	stores      [4]neonMapStore
	nStores     int
	nTrapGuards int
	trapGuards  [4]neonTrapGuard
	ops         []neonMapOp // topological order of DAG ops
}
type neonMapStepPhi struct {
	id     uint16
	nextID uint16
	step   uint32
	scaled bool
	reg    Reg
}

type neonMapAccPhi struct {
	id      uint16
	nextID  uint16
	deltaID uint16
	deltaOp int
	reg     Reg
}

type neonMapDelayPhi struct {
	id    uint16
	srcID uint16
	srcOp int
	reg   Reg
}

type neonMapBase struct {
	stepIdx int    // index into stepPhis
	invNode uint16 // optional loop-invariant base node (railIRNoVal if none)
	minOff  int64
	maxOff  int64
}

type neonMapStore struct {
	nodeID  uint16
	baseIdx int
	off     int64
	valOp   int // index into plan.ops
}

type neonMapOpKind uint8

const (
	nmOpLoad neonMapOpKind = iota + 1
	nmOpConst
	nmOpInv
	nmOpAdd
	nmOpSub
	nmOpMul
	nmOpDiv
	nmOpNeg
	nmOpAbs
	nmOpSqrt
	nmOpAnd
	nmOpOr
	nmOpXor
	nmOpShlImm
	nmOpShrUImm
	nmOpShrSImm
	nmOpUmulh
	nmOpSmulh
	nmOpMinS
	nmOpMaxS
	nmOpMinU
	nmOpMaxU
	nmOpCmpEq
	nmOpCmpEqz
	nmOpCmpGtS
	nmOpCmpGeS
	nmOpCmpGtU
	nmOpCmpGeU
	nmOpBoolEq
	nmOpBoolNe
	nmOpBoolEqz
	nmOpBoolGtS
	nmOpBoolGeS
	nmOpBoolGtU
	nmOpBoolGeU
	nmOpSelect
	nmOpRamp
	nmOpDelayShift
)

type neonMapOp struct {
	kind    neonMapOpKind
	memKind uint8
	nodeID  uint16
	baseIdx int
	off     int64
	imm64   uint64 // for const / shift amount / umulh extra shift / ramp stepIdx
	arg0    int
	arg1    int
	arg2    int
}

// isNeonMapLoop reports whether 1-block self-loop hdrID matches the general
// NEON elementwise map/stencil pattern (used to inhibit scalar unrolling and
// host-ptr IV rewriting that would obscure the 32-bit stepping Phi).
func (f *irFunc) isNeonMapLoop(hdrID uint16) bool {
	_, ok := f.matchNeonMapLoop(hdrID)
	return ok
}

func (f *irFunc) matchNeonMapLoop(hdrID uint16) (neonMapPlan, bool) {
	var plan neonMapPlan
	hdr := &f.blocks[hdrID]
	if !hdr.isLoopHdr || len(hdr.preds) != 2 {
		return plan, false
	}

	var condBlk uint16
	var backPred uint16
	var twoBlock bool
	var backTrue bool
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
		condBlk = hdrID
		backPred = hdrID
		twoBlock = false
		backTrue = hdr.succ0 == hdrID
		loopBlks[0] = hdrID
		nLoopBlks = 1
	} else if hdr.term == irTermBranch && hdr.termCond != railIRNoVal && hdr.succ0 != railIRNoBlock && hdr.succ0 != hdrID && hdr.succ1 != railIRNoBlock && hdr.succ1 != hdrID {
		cand := railIRNoBlock
		b0 := &f.blocks[hdr.succ0]
		if b0.term == irTermJump && b0.succ0 == hdrID && len(b0.preds) == 1 && b0.preds[0] == hdrID && len(b0.phis) == 0 {
			cand = hdr.succ0
			backTrue = true
		} else {
			b1 := &f.blocks[hdr.succ1]
			if b1.term == irTermJump && b1.succ0 == hdrID && len(b1.preds) == 1 && b1.preds[0] == hdrID && len(b1.phis) == 0 {
				cand = hdr.succ1
				backTrue = false
			}
		}
		if cand != railIRNoBlock {
			for _, nid := range hdr.nodes {
				nd := &f.nodes[nid]
				if !nd.dead && !nd.op.isConst() && nd.op != irNop && !nd.op.isPure() {
					return plan, false
				}
			}
			condBlk = hdrID
			backPred = cand
			twoBlock = true
			loopBlks[0] = hdrID
			loopBlks[1] = cand
			nLoopBlks = 2
		}
	}

	// Fallback: linear chain of 2..8 blocks with cold trap-exit bounds checks.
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
				tryTopChain := func(first uint16, bt bool) bool {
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
								condBlk, backPred, twoBlock, backTrue = hdrID, cur, true, bt
								return true
							}
							if cb.succ0 == railIRNoBlock || cb.succ0 == cur {
								return false
							}
							prev = cur
							cur = cb.succ0
						} else if cb.term == irTermBranch && cb.termCond != railIRNoVal && cb.succ0 != cb.succ1 && nRawGuards < len(rawGuards) {
							if isColdTrapBlk(cb.succ1) && cb.succ0 != railIRNoBlock {
								rawGuards[nRawGuards] = rawTrapGuard{condID: cb.termCond, safeOnTrue: true}
								nRawGuards++
								if cb.succ0 == hdrID {
									condBlk, backPred, twoBlock, backTrue = hdrID, cur, true, bt
									return true
								}
								prev = cur
								cur = cb.succ0
							} else if isColdTrapBlk(cb.succ0) && cb.succ1 != railIRNoBlock {
								rawGuards[nRawGuards] = rawTrapGuard{condID: cb.termCond, safeOnTrue: false}
								nRawGuards++
								if cb.succ1 == hdrID {
									condBlk, backPred, twoBlock, backTrue = hdrID, cur, true, bt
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
				if !tryTopChain(hdr.succ0, true) {
					nLoopBlks = 0
					nRawGuards = 0
					if !tryTopChain(hdr.succ1, false) {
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
					condBlk, backPred, twoBlock, backTrue = cur, cur, false, cb.succ0 == hdrID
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

	inLoop := func(blk uint16) bool {
		for i := 0; i < nLoopBlks; i++ {
			if loopBlks[i] == blk {
				return true
			}
		}
		return false
	}
	totalNodes := 0
	for i := 0; i < nLoopBlks; i++ {
		totalNodes += len(f.blocks[loopBlks[i]].nodes)
	}
	if totalNodes < 4 || totalNodes > 192 {
		return plan, false
	}
	plan.twoBlock = twoBlock
	plan.loopBlks = loopBlks
	plan.nLoopBlks = nLoopBlks

	// Collect all live stepping mtI32 Phis (all must share the same positive constant step),
	// plus optional non-stepping mtI32 candidate Phis (1-lane delay or additive sum-reduction).
	var candPhiIDs [4]uint16
	var candBackIDs [4]uint16
	nCands := 0
	for _, pnid := range hdr.phis {
		pnd := &f.nodes[pnid]
		if pnd.dead || pnd.op != irPhi {
			continue
		}
		pd := &f.phis[pnd.arg0]
		if pd.inCount != 2 {
			return plan, false
		}
		var bv uint16 = railIRNoVal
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
		bn := &f.nodes[bv]
		if bn.dead || !inLoop(bn.block) {
			return plan, false
		}
		var st uint32
		if bn.op == irI32Add {
			if bn.arg0 == pnid && f.nodes[bn.arg1].op == irConstI32 {
				st = uint32(f.nodes[bn.arg1].imm64)
			} else if bn.arg1 == pnid && f.nodes[bn.arg0].op == irConstI32 {
				st = uint32(f.nodes[bn.arg0].imm64)
			}
		}
		if st == 0 {
			if nCands >= len(candPhiIDs) {
				return plan, false
			}
			candPhiIDs[nCands] = pnid
			candBackIDs[nCands] = bv
			nCands++
			continue
		}
		if plan.nStep >= len(plan.stepPhis) || (st != 1 && st != 2 && st != 4 && st != 8 && st != 16) {
			return plan, false
		}
		plan.stepPhis[plan.nStep] = neonMapStepPhi{id: pnid, nextID: bv, step: st, reg: pnd.physReg}
		plan.nStep++
	}
	if plan.nStep == 0 {
		return plan, false
	}

	// Partition non-stepping header Phis into 1-lane delay Phis (prev_next = cur,
	// pure feed-forward expression) and additive sum-reduction Phis (acc_next = acc + delta).
	if nCands > 0 {
		isCandPhi := func(nid uint16) bool {
			for ci := 0; ci < nCands; ci++ {
				if candPhiIDs[ci] == nid {
					return true
				}
			}
			return false
		}
		isStepPhiID := func(nid uint16) bool {
			for i := 0; i < plan.nStep; i++ {
				if plan.stepPhis[i].id == nid {
					return true
				}
			}
			return false
		}
		var seenBuf [48]uint16
		nSeen := 0
		var reachesCandPhi func(nid uint16, depth int) bool
		reachesCandPhi = func(nid uint16, depth int) bool {
			if depth > 24 || nid == railIRNoVal || int(nid) >= len(f.nodes) {
				return true
			}
			if isCandPhi(nid) {
				return true
			}
			for i := 0; i < nSeen; i++ {
				if seenBuf[i] == nid {
					return false
				}
			}
			if nSeen >= len(seenBuf) {
				return true
			}
			seenBuf[nSeen] = nid
			nSeen++
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || !inLoop(nd.block) || isStepPhiID(nid) {
				return false
			}
			if nd.op == irPhi {
				return true
			}
			args, nA, extra := f.nodeArgs(nd)
			for i := 0; i < nA; i++ {
				if reachesCandPhi(args[i], depth+1) {
					return true
				}
			}
			for _, av := range extra {
				if reachesCandPhi(av, depth+1) {
					return true
				}
			}
			return false
		}
		for ci := 0; ci < nCands; ci++ {
			nSeen = 0
			if !reachesCandPhi(candBackIDs[ci], 0) {
				if plan.nDelays >= len(plan.delayPhis) {
					return plan, false
				}
				plan.delayPhis[plan.nDelays] = neonMapDelayPhi{
					id:    candPhiIDs[ci],
					srcID: candBackIDs[ci],
					srcOp: -1,
					reg:   f.nodes[candPhiIDs[ci]].physReg,
				}
				plan.nDelays++
			} else {
				if plan.nAccs >= len(plan.accPhis) {
					return plan, false
				}
				plan.accPhis[plan.nAccs] = neonMapAccPhi{
					id:      candPhiIDs[ci],
					nextID:  candBackIDs[ci],
					deltaID: candBackIDs[ci],
					deltaOp: -1,
					reg:     f.nodes[candPhiIDs[ci]].physReg,
				}
				plan.nAccs++
			}
		}
		// Validate each accumulator Phi is an exact additive recurrence `acc + delta` (mod 2^32).
		for ai := 0; ai < plan.nAccs; ai++ {
			accID := plan.accPhis[ai].id
			var checkAccLinear func(nid uint16, depth int) (usesAcc bool, ok bool)
			checkAccLinear = func(nid uint16, depth int) (bool, bool) {
				if depth > 24 || nid == railIRNoVal || int(nid) >= len(f.nodes) {
					return false, false
				}
				if nid == accID {
					return true, true
				}
				for aj := 0; aj < plan.nAccs; aj++ {
					if aj != ai && nid == plan.accPhis[aj].id {
						return false, false
					}
				}
				nd := &f.nodes[nid]
				if nd.dead {
					return false, false
				}
				if nd.op.isConst() || !inLoop(nd.block) || isStepPhiID(nid) {
					return false, true
				}
				for di := 0; di < plan.nDelays; di++ {
					if nid == plan.delayPhis[di].id {
						return false, true
					}
				}
				if nd.op == irCopy && nd.arg0 != railIRNoVal {
					return checkAccLinear(nd.arg0, depth+1)
				}
				if nd.op == irLoad {
					return false, true
				}
				switch nd.op {
				case irI32Add:
					u0, ok0 := checkAccLinear(nd.arg0, depth+1)
					u1, ok1 := checkAccLinear(nd.arg1, depth+1)
					return u0 || u1, ok0 && ok1 && !(u0 && u1)
				case irI32Sub:
					u0, ok0 := checkAccLinear(nd.arg0, depth+1)
					u1, ok1 := checkAccLinear(nd.arg1, depth+1)
					return u0, ok0 && ok1 && !u1
				case irSelect:
					u0, ok0 := checkAccLinear(nd.arg0, depth+1)
					u1, ok1 := checkAccLinear(nd.arg1, depth+1)
					u2, ok2 := checkAccLinear(nd.arg2, depth+1)
					return u0, ok0 && ok1 && ok2 && !u2 && u0 == u1
				case irPhi:
					return false, false
				default:
					args, nA, extra := f.nodeArgs(nd)
					for i := 0; i < nA; i++ {
						u, ok := checkAccLinear(args[i], depth+1)
						if !ok || u {
							return false, false
						}
					}
					for _, av := range extra {
						u, ok := checkAccLinear(av, depth+1)
						if !ok || u {
							return false, false
						}
					}
					return false, true
				}
			}
			if u, ok := checkAccLinear(plan.accPhis[ai].deltaID, 0); !ok || !u {
				return plan, false
			}
			if an := &f.nodes[plan.accPhis[ai].deltaID]; an.op == irI32Add {
				if an.arg0 == accID && an.arg1 != railIRNoVal && an.arg1 != accID {
					if u1, ok1 := checkAccLinear(an.arg1, 0); ok1 && !u1 {
						plan.accPhis[ai].deltaID = an.arg1
					}
				} else if an.arg1 == accID && an.arg0 != railIRNoVal && an.arg0 != accID {
					if u0, ok0 := checkAccLinear(an.arg0, 0); ok0 && !u0 {
						plan.accPhis[ai].deltaID = an.arg0
					}
				}
			}
		}
	}

	// Match exit condition on one of the stepping Phis:
	//   jTest != 0, jTest != lim, jTest <u lim, jTest <s lim.
	findStepByTest := func(nid uint16) int {
		for i := 0; i < plan.nStep; i++ {
			if twoBlock {
				if plan.stepPhis[i].id == nid {
					return i
				}
			} else if plan.stepPhis[i].nextID == nid {
				return i
			}
		}
		return -1
	}
	isLimInv := func(v uint16) bool {
		return v != railIRNoVal && int(v) < len(f.nodes) && (f.nodes[v].op.isConst() || !inLoop(f.nodes[v].block))
	}
	condBlkPtr := &f.blocks[condBlk]
	condNd := &f.nodes[condBlkPtr.termCond]
	if condNd.dead {
		return plan, false
	}
	plan.condPhi = -1
	plan.limNode = railIRNoVal
	if backTrue {
		if idx := findStepByTest(condBlkPtr.termCond); idx >= 0 {
			plan.condPhi = idx
			plan.cmpOp = irI32Ne
			plan.limNode = railIRNoVal // != 0
		} else if condNd.op == irI32Ne || condNd.op == irI32LtU || condNd.op == irI32LtS {
			if idx := findStepByTest(condNd.arg0); idx >= 0 && isLimInv(condNd.arg1) {
				plan.condPhi = idx
				plan.cmpOp = condNd.op
				plan.limNode = condNd.arg1
			} else if condNd.op == irI32Ne {
				if idx := findStepByTest(condNd.arg1); idx >= 0 && isLimInv(condNd.arg0) {
					plan.condPhi = idx
					plan.cmpOp = irI32Ne
					plan.limNode = condNd.arg0
				}
			}
		} else if condNd.op == irI32GtU || condNd.op == irI32GtS {
			if idx := findStepByTest(condNd.arg1); idx >= 0 && isLimInv(condNd.arg0) {
				plan.condPhi = idx
				if condNd.op == irI32GtU {
					plan.cmpOp = irI32LtU
				} else {
					plan.cmpOp = irI32LtS
				}
				plan.limNode = condNd.arg0
			}
		}
	} else {
		if condNd.op == irI32Eqz {
			if idx := findStepByTest(condNd.arg0); idx >= 0 {
				plan.condPhi = idx
				plan.cmpOp = irI32Ne
				plan.limNode = railIRNoVal
			}
		} else if condNd.op == irI32Eq {
			if idx := findStepByTest(condNd.arg0); idx >= 0 && isLimInv(condNd.arg1) {
				plan.condPhi = idx
				plan.cmpOp = irI32Ne
				plan.limNode = condNd.arg1
			} else if idx := findStepByTest(condNd.arg1); idx >= 0 && isLimInv(condNd.arg0) {
				plan.condPhi = idx
				plan.cmpOp = irI32Ne
				plan.limNode = condNd.arg0
			}
		} else if condNd.op == irI32GeU || condNd.op == irI32GeS {
			if idx := findStepByTest(condNd.arg0); idx >= 0 && isLimInv(condNd.arg1) {
				plan.condPhi = idx
				if condNd.op == irI32GeU {
					plan.cmpOp = irI32LtU
				} else {
					plan.cmpOp = irI32LtS
				}
				plan.limNode = condNd.arg1
			}
		}
	}
	if plan.condPhi < 0 {
		return plan, false
	}

	// Validate cold trap-exit bounds checks (if any).
	for gi := 0; gi < nRawGuards; gi++ {
		tg, okG := f.matchNeonTrapGuard(rawGuards[gi].condID, rawGuards[gi].safeOnTrue, func(v uint16) int8 {
			for si := 0; si < plan.nStep; si++ {
				if v == plan.stepPhis[si].id {
					return int8(si)
				}
			}
			return -1
		}, inLoop)
		if !okG {
			return plan, false
		}
		plan.trapGuards[plan.nTrapGuards] = tg
		plan.nTrapGuards++
	}

	// Note: tryEmitNeonMapPreLoop always leaves >= 1 full scalar iteration
	// remaining before falling into hdrID, so any non-Phi value defined in hdrID
	// (and any updated step/acc/delay Phi) is recomputed fresh by the final
	// scalar iteration before loop exit.

	// Collect stores and verify no calls/traps/other side effects in loop.
	var storeNodes [4]uint16
	nStores := 0
	var nodeSeq map[uint16]int
	seqCur := 0
	for bi := 0; bi < nLoopBlks; bi++ {
		for _, nid := range f.blocks[loopBlks[bi]].nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			seqCur++
			if nd.op == irStore {
				if nodeSeq == nil {
					nodeSeq = make(map[uint16]int, 16)
				}
				nodeSeq[nid] = seqCur
				if nStores >= len(storeNodes) {
					return plan, false
				}
				sk := nd.sub &^ irMemFlagMask
				var et machineType
				var es uint32
				switch sk {
				case irMemF64:
					et, es = mtF64, 8
				case irMemF32:
					et, es = mtF32, 4
				case irMemI32:
					et, es = mtI32, 4
				case irMemI16U:
					et, es = mtI32, 2
				case irMemI8U:
					et, es = mtI32, 1
				default:
					return plan, false
				}
				if nStores == 0 {
					plan.elemTyp = et
					plan.elemSz = es
					if es >= 4 {
						plan.lanes = 16 / es
					} else {
						plan.lanes = 4
					}
				} else if plan.elemTyp != et || plan.elemSz != es {
					return plan, false
				}
				storeNodes[nStores] = nid
				nStores++
				continue
			}
			if nd.op == irLoad {
				if nodeSeq == nil {
					nodeSeq = make(map[uint16]int, 16)
				}
				nodeSeq[nid] = seqCur
				continue
			}
			if !nd.op.isPure() {
				return plan, false
			}
		}
	}
	if nStores == 0 {
		if plan.nAccs == 0 {
			return plan, false
		}
		plan.elemTyp = mtI32
		plan.elemSz = 4
		plan.lanes = 4
	}
	if (plan.nAccs > 0 || plan.nDelays > 0) && (plan.elemTyp != mtI32 || plan.elemSz != 4) {
		return plan, false
	}
	plan.preUnroll = 1
	matchStepSet := func(u uint32) bool {
		for i := 0; i < plan.nStep; i++ {
			st := plan.stepPhis[i].step
			if st != u*plan.elemSz && st != u {
				return false
			}
		}
		return true
	}
	if (nStores == 2 || nStores == 4) && plan.nAccs == 0 && plan.nDelays == 0 && plan.lanes%uint32(nStores) == 0 && matchStepSet(uint32(nStores)) {
		hasUnrolledStep := false
		for i := 0; i < plan.nStep; i++ {
			if plan.stepPhis[i].step == uint32(nStores)*plan.elemSz {
				hasUnrolledStep = true
				break
			}
		}
		if hasUnrolledStep {
			plan.preUnroll = uint32(nStores)
		}
	}
	if plan.preUnroll == 1 && !matchStepSet(1) {
		return plan, false
	}
	for i := 0; i < plan.nStep; i++ {
		plan.stepPhis[i].scaled = (plan.stepPhis[i].step == plan.preUnroll) && (plan.elemSz != 1)
	}
	plan.step = plan.stepPhis[plan.condPhi].step
	plan.scaled = plan.stepPhis[plan.condPhi].scaled

	wantShift := uint32(2)
	if plan.elemSz == 8 {
		wantShift = 3
	} else if plan.elemSz == 2 {
		wantShift = 1
	}
	findStepPhi := func(v uint16) int {
		for i := 0; i < plan.nStep; i++ {
			if plan.stepPhis[i].id == v {
				return i
			}
		}
		return -1
	}
	var matchAddrExpr func(v uint16, depth int) (stepIdx int, invNode uint16, constOff int64, ok bool)
	matchAddrExpr = func(v uint16, depth int) (int, uint16, int64, bool) {
		if depth > 6 || v == railIRNoVal || int(v) >= len(f.nodes) {
			return -1, railIRNoVal, 0, false
		}
		nd := &f.nodes[v]
		if nd.dead {
			return -1, railIRNoVal, 0, false
		}
		if nd.op == irHostBase {
			return matchAddrExpr(nd.arg0, depth+1)
		}
		if nd.op == irCopy {
			if inLoop(nd.block) || (nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op.isConst()) {
				return matchAddrExpr(nd.arg0, depth+1)
			}
			return -1, v, 0, true
		}
		if si := findStepPhi(v); si >= 0 && !plan.stepPhis[si].scaled {
			return si, railIRNoVal, 0, true
		}
		if nd.op == irI32Shl && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 && (uint32(f.nodes[nd.arg1].imm64)&31) == wantShift {
			if si := findStepPhi(nd.arg0); si >= 0 && plan.stepPhis[si].scaled {
				return si, railIRNoVal, 0, true
			}
		}
		if nd.op == irI32Add && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
			if f.nodes[nd.arg1].op == irConstI32 {
				si, inv, off, ok := matchAddrExpr(nd.arg0, depth+1)
				if ok {
					return si, inv, off + int64(int32(f.nodes[nd.arg1].imm64)), true
				}
			}
			if f.nodes[nd.arg0].op == irConstI32 {
				si, inv, off, ok := matchAddrExpr(nd.arg1, depth+1)
				if ok {
					return si, inv, off + int64(int32(f.nodes[nd.arg0].imm64)), true
				}
			}
			if !inLoop(f.nodes[nd.arg1].block) && !f.nodes[nd.arg1].op.isConst() {
				si, inv, off, ok := matchAddrExpr(nd.arg0, depth+1)
				if ok && inv == railIRNoVal {
					return si, nd.arg1, off, true
				}
			}
			if !inLoop(f.nodes[nd.arg0].block) && !f.nodes[nd.arg0].op.isConst() {
				si, inv, off, ok := matchAddrExpr(nd.arg1, depth+1)
				if ok && inv == railIRNoVal {
					return si, nd.arg0, off, true
				}
			}
		}
		if nd.op == irI32Sub && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
			if f.nodes[nd.arg1].op == irConstI32 {
				si, inv, off, ok := matchAddrExpr(nd.arg0, depth+1)
				if ok {
					return si, inv, off - int64(int32(f.nodes[nd.arg1].imm64)), true
				}
			}
		}
		return -1, railIRNoVal, 0, false
	}

	getOrAddBase := func(stepIdx int, invNode uint16, off int64) (int, bool) {
		for i := 0; i < plan.nBases; i++ {
			if plan.bases[i].stepIdx == stepIdx && plan.bases[i].invNode == invNode {
				if off < plan.bases[i].minOff {
					plan.bases[i].minOff = off
				}
				if off > plan.bases[i].maxOff {
					plan.bases[i].maxOff = off
				}
				return i, true
			}
		}
		if plan.nBases >= len(plan.bases) {
			return -1, false
		}
		idx := plan.nBases
		plan.bases[idx] = neonMapBase{stepIdx: stepIdx, invNode: invNode, minOff: off, maxOff: off}
		plan.nBases++
		return idx, true
	}

	decomposeMemNode := func(nd *irNode) (baseIdx int, totalOff int64, ok bool) {
		isScaled := nd.sub&irMemScaledIdxFlag != 0
		extraOff := int64(nd.imm32)
		invFromArg2 := uint16(railIRNoVal)
		if nd.sub&irMemConstBaseFlag != 0 {
			if nd.arg2 == railIRNoVal || int(nd.arg2) >= len(f.nodes) {
				return -1, 0, false
			}
			a2 := &f.nodes[nd.arg2]
			if a2.op == irHostConstBase {
				// irHostConstBase already folds the constant offset; nd.imm32 is unused.
				extraOff = int64(a2.imm32)
			} else if a2.op == irHostBase && !inLoop(a2.block) {
				invFromArg2 = nd.arg2
			} else {
				return -1, 0, false
			}
		}
		var si int
		var inv uint16
		var off int64
		if isScaled {
			if uint32(irMemSizeBytes(nd.sub&^irMemFlagMask)) != plan.elemSz {
				return -1, 0, false
			}
			cur := nd.arg0
			for hops := 0; hops < 4 && cur != railIRNoVal && f.nodes[cur].op == irCopy; hops++ {
				cur = f.nodes[cur].arg0
			}
			si = findStepPhi(cur)
			if si < 0 || !plan.stepPhis[si].scaled {
				return -1, 0, false
			}
			inv = invFromArg2
		} else {
			var okExpr bool
			si, inv, off, okExpr = matchAddrExpr(nd.arg0, 0)
			if !okExpr {
				return -1, 0, false
			}
			if invFromArg2 != railIRNoVal {
				if inv != railIRNoVal {
					return -1, 0, false
				}
				inv = invFromArg2
			}
		}
		if off != 0 && extraOff != 0 {
			return -1, 0, false
		}
		total := off + extraOff
		if total < -0x40000000 || total > 0x7FFFFFFF {
			return -1, 0, false
		}
		bi, okB := getOrAddBase(si, inv, total)
		return bi, total, okB
	}

	nodeToOp := make(map[uint16]int, 32)
	activeAccZero := uint16(railIRNoVal)
	var buildDAG func(v uint16, depth int) (int, bool)
	buildDAG = func(v uint16, depth int) (int, bool) {
		if v == railIRNoVal || int(v) >= len(f.nodes) || depth > 24 {
			return -1, false
		}
		if activeAccZero != railIRNoVal && v == activeAccZero {
			for i, op := range plan.ops {
				if op.kind == nmOpConst && op.imm64 == 0 {
					return i, true
				}
			}
			if len(plan.ops) >= 80 {
				return -1, false
			}
			idx := len(plan.ops)
			plan.ops = append(plan.ops, neonMapOp{kind: nmOpConst, nodeID: railIRNoVal, imm64: 0, arg0: -1, arg1: -1, arg2: -1})
			return idx, true
		}
		if idx, exists := nodeToOp[v]; exists {
			return idx, true
		}
		for di := 0; di < plan.nDelays; di++ {
			if v == plan.delayPhis[di].id {
				sr, okS := buildDAG(plan.delayPhis[di].srcID, depth+1)
				if !okS || len(plan.ops) >= 80 {
					return -1, false
				}
				idx := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: nmOpDelayShift, nodeID: v, imm64: uint64(di), arg0: sr, arg1: -1, arg2: -1})
				nodeToOp[v] = idx
				return idx, true
			}
		}
		nd := &f.nodes[v]
		if nd.dead || nd.typ != plan.elemTyp {
			return -1, false
		}
		if nd.op == irCopy {
			if inLoop(nd.block) || (nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op.isConst()) {
				return buildDAG(nd.arg0, depth+1)
			}
		}
		if activeAccZero != railIRNoVal && nd.op == irI32Add {
			if nd.arg0 == activeAccZero {
				return buildDAG(nd.arg1, depth+1)
			}
			if nd.arg1 == activeAccZero {
				return buildDAG(nd.arg0, depth+1)
			}
		}
		if nd.op.isConst() {
			for i, op := range plan.ops {
				if op.kind == nmOpConst && op.imm64 == nd.imm64 {
					nodeToOp[v] = i
					return i, true
				}
			}
			idx := len(plan.ops)
			plan.ops = append(plan.ops, neonMapOp{kind: nmOpConst, nodeID: v, imm64: nd.imm64, arg0: -1, arg1: -1, arg2: -1})
			nodeToOp[v] = idx
			return idx, true
		}
		if plan.elemTyp == mtI32 && plan.preUnroll == 1 {
			if si := findStepPhi(v); si >= 0 {
				idx := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: nmOpRamp, nodeID: v, imm64: uint64(si), arg0: -1, arg1: -1, arg2: -1})
				nodeToOp[v] = idx
				return idx, true
			}
		}
		if !inLoop(nd.block) {
			idx := len(plan.ops)
			plan.ops = append(plan.ops, neonMapOp{kind: nmOpInv, nodeID: v, arg0: -1, arg1: -1, arg2: -1})
			nodeToOp[v] = idx
			return idx, true
		}
		if nd.op == irLoad {
			sk := nd.sub &^ irMemFlagMask
			okLoad := false
			switch plan.elemSz {
			case 8:
				okLoad = plan.elemTyp == mtF64 && sk == irMemF64
			case 4:
				okLoad = (plan.elemTyp == mtF32 && sk == irMemF32) || (plan.elemTyp == mtI32 && sk == irMemI32)
			case 2:
				okLoad = plan.elemTyp == mtI32 && (sk == irMemI16U || sk == irMemI16S)
			case 1:
				okLoad = plan.elemTyp == mtI32 && (sk == irMemI8U || sk == irMemI8S)
			}
			if !okLoad {
				return -1, false
			}
			bi, off, ok := decomposeMemNode(nd)
			if !ok {
				return -1, false
			}
			idx := len(plan.ops)
			plan.ops = append(plan.ops, neonMapOp{kind: nmOpLoad, memKind: sk, nodeID: v, baseIdx: bi, off: off, arg0: -1, arg1: -1, arg2: -1})
			nodeToOp[v] = idx
			return idx, true
		}

		var kind neonMapOpKind
		var isUnary bool
		var imm uint64
		switch plan.elemTyp {
		case mtF64:
			switch nd.op {
			case irF64Add:
				kind = nmOpAdd
			case irF64Sub:
				kind = nmOpSub
			case irF64Mul:
				kind = nmOpMul
			case irF64Div:
				kind = nmOpDiv
			case irF64Neg:
				kind, isUnary = nmOpNeg, true
			case irF64Abs:
				kind, isUnary = nmOpAbs, true
			case irF64Sqrt:
				kind, isUnary = nmOpSqrt, true
			default:
				return -1, false
			}
		case mtF32:
			switch nd.op {
			case irF32Add:
				kind = nmOpAdd
			case irF32Sub:
				kind = nmOpSub
			case irF32Mul:
				kind = nmOpMul
			case irF32Div:
				kind = nmOpDiv
			case irF32Neg:
				kind, isUnary = nmOpNeg, true
			case irF32Abs:
				kind, isUnary = nmOpAbs, true
			case irF32Sqrt:
				kind, isUnary = nmOpSqrt, true
			default:
				return -1, false
			}
		case mtI32:
			switch nd.op {
			case irI32Add:
				kind = nmOpAdd
			case irI32Sub:
				kind = nmOpSub
			case irI32Mul:
				kind = nmOpMul
			case irI32And:
				kind = nmOpAnd
			case irI32Or:
				kind = nmOpOr
			case irI32Xor:
				kind = nmOpXor
			case irI32Shl:
				if nd.arg1 == railIRNoVal || f.nodes[nd.arg1].op != irConstI32 {
					return -1, false
				}
				kind, isUnary, imm = nmOpShlImm, true, f.nodes[nd.arg1].imm64&31
			case irI32ShrU:
				if nd.arg1 == railIRNoVal || f.nodes[nd.arg1].op != irConstI32 {
					return -1, false
				}
				kind, isUnary, imm = nmOpShrUImm, true, f.nodes[nd.arg1].imm64&31
			case irI32ShrS:
				if nd.arg1 == railIRNoVal || f.nodes[nd.arg1].op != irConstI32 {
					return -1, false
				}
				kind, isUnary, imm = nmOpShrSImm, true, f.nodes[nd.arg1].imm64&31
			case irI32Umulh:
				if nd.sub >= 32 {
					return -1, false
				}
				kind, imm = nmOpUmulh, uint64(nd.sub)
			case irI32Smulh:
				if nd.sub >= 32 {
					return -1, false
				}
				kind, imm = nmOpSmulh, uint64(nd.sub)
			case irI32Eq:
				kind = nmOpBoolEq
			case irI32Ne:
				kind = nmOpBoolNe
			case irI32Eqz:
				kind, isUnary = nmOpBoolEqz, true
			case irI32GtS:
				kind = nmOpBoolGtS
			case irI32GeS:
				kind = nmOpBoolGeS
			case irI32GtU:
				kind = nmOpBoolGtU
			case irI32GeU:
				kind = nmOpBoolGeU
			case irI32LtS, irI32LeS, irI32LtU, irI32LeU:
				a0, ok0 := buildDAG(nd.arg1, depth+1)
				if !ok0 {
					return -1, false
				}
				a1, ok1 := buildDAG(nd.arg0, depth+1)
				if !ok1 || len(plan.ops) >= 80 {
					return -1, false
				}
				var bk neonMapOpKind
				switch nd.op {
				case irI32LtS:
					bk = nmOpBoolGtS
				case irI32LeS:
					bk = nmOpBoolGeS
				case irI32LtU:
					bk = nmOpBoolGtU
				case irI32LeU:
					bk = nmOpBoolGeU
				}
				idx := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: bk, nodeID: v, arg0: a0, arg1: a1, arg2: -1})
				nodeToOp[v] = idx
				return idx, true
			case irSelect:
				if nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal || nd.arg2 == railIRNoVal {
					return -1, false
				}
				cn := &f.nodes[nd.arg2]
				if cn.dead {
					return -1, false
				}
				if inLoop(cn.block) && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
					var mmKind neonMapOpKind
					if cn.arg0 == nd.arg0 && cn.arg1 == nd.arg1 {
						switch cn.op {
						case irI32LtS, irI32LeS:
							mmKind = nmOpMinS
						case irI32GtS, irI32GeS:
							mmKind = nmOpMaxS
						case irI32LtU, irI32LeU:
							mmKind = nmOpMinU
						case irI32GtU, irI32GeU:
							mmKind = nmOpMaxU
						}
					} else if cn.arg0 == nd.arg1 && cn.arg1 == nd.arg0 {
						switch cn.op {
						case irI32GtS, irI32GeS:
							mmKind = nmOpMinS
						case irI32LtS, irI32LeS:
							mmKind = nmOpMaxS
						case irI32GtU, irI32GeU:
							mmKind = nmOpMinU
						case irI32LtU, irI32LeU:
							mmKind = nmOpMaxU
						}
					}
					if mmKind != 0 {
						kind = mmKind
						break
					}
				}
				// General select(t, f, cond): emit a NEON mask op + nmOpSelect.
				tOp, okT := buildDAG(nd.arg0, depth+1)
				if !okT {
					return -1, false
				}
				fOp, okF := buildDAG(nd.arg1, depth+1)
				if !okF {
					return -1, false
				}
				var maskOp int
				swapTF := false
				if inLoop(cn.block) {
					switch cn.op {
					case irI32Eq, irI32Ne, irI32GtS, irI32GeS, irI32LtS, irI32LeS, irI32GtU, irI32GeU, irI32LtU, irI32LeU:
						lhs, okL := buildDAG(cn.arg0, depth+1)
						if !okL {
							return -1, false
						}
						rhs, okR := buildDAG(cn.arg1, depth+1)
						if !okR {
							return -1, false
						}
						var ck neonMapOpKind
						switch cn.op {
						case irI32Eq:
							ck = nmOpCmpEq
						case irI32Ne:
							ck, swapTF = nmOpCmpEq, true
						case irI32GtS:
							ck = nmOpCmpGtS
						case irI32GeS:
							ck = nmOpCmpGeS
						case irI32LtS:
							ck, lhs, rhs = nmOpCmpGtS, rhs, lhs
						case irI32LeS:
							ck, lhs, rhs = nmOpCmpGeS, rhs, lhs
						case irI32GtU:
							ck = nmOpCmpGtU
						case irI32GeU:
							ck = nmOpCmpGeU
						case irI32LtU:
							ck, lhs, rhs = nmOpCmpGtU, rhs, lhs
						case irI32LeU:
							ck, lhs, rhs = nmOpCmpGeU, rhs, lhs
						}
						if len(plan.ops) >= 79 {
							return -1, false
						}
						maskOp = len(plan.ops)
						plan.ops = append(plan.ops, neonMapOp{kind: ck, nodeID: nd.arg2, arg0: lhs, arg1: rhs, arg2: -1})
					case irI32Eqz:
						c0, okC := buildDAG(cn.arg0, depth+1)
						if !okC || len(plan.ops) >= 79 {
							return -1, false
						}
						maskOp = len(plan.ops)
						plan.ops = append(plan.ops, neonMapOp{kind: nmOpCmpEqz, nodeID: nd.arg2, arg0: c0, arg1: -1, arg2: -1})
					default:
						c0, okC := buildDAG(nd.arg2, depth+1)
						if !okC || len(plan.ops) >= 79 {
							return -1, false
						}
						maskOp = len(plan.ops)
						plan.ops = append(plan.ops, neonMapOp{kind: nmOpCmpEqz, nodeID: nd.arg2, arg0: c0, arg1: -1, arg2: -1})
						swapTF = true
					}
				} else {
					c0, okC := buildDAG(nd.arg2, depth+1)
					if !okC || len(plan.ops) >= 79 {
						return -1, false
					}
					maskOp = len(plan.ops)
					plan.ops = append(plan.ops, neonMapOp{kind: nmOpCmpEqz, nodeID: nd.arg2, arg0: c0, arg1: -1, arg2: -1})
					swapTF = true
				}
				if swapTF {
					tOp, fOp = fOp, tOp
				}
				if len(plan.ops) >= 80 {
					return -1, false
				}
				idx := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: nmOpSelect, nodeID: v, arg0: tOp, arg1: fOp, arg2: maskOp})
				nodeToOp[v] = idx
				return idx, true
			default:
				return -1, false
			}
		}

		a0, ok0 := buildDAG(nd.arg0, depth+1)
		if !ok0 {
			return -1, false
		}
		a1 := -1
		if !isUnary {
			var ok1 bool
			a1, ok1 = buildDAG(nd.arg1, depth+1)
			if !ok1 {
				return -1, false
			}
		}
		if len(plan.ops) >= 80 {
			return -1, false
		}
		idx := len(plan.ops)
		plan.ops = append(plan.ops, neonMapOp{kind: kind, nodeID: v, imm64: imm, arg0: a0, arg1: a1, arg2: -1})
		nodeToOp[v] = idx
		return idx, true
	}

	for i := 0; i < nStores; i++ {
		sn := &f.nodes[storeNodes[i]]
		bi, off, ok := decomposeMemNode(sn)
		if !ok {
			return plan, false
		}
		valOp, okV := buildDAG(sn.arg1, 0)
		if !okV {
			return plan, false
		}
		plan.stores[i] = neonMapStore{nodeID: storeNodes[i], baseIdx: bi, off: off, valOp: valOp}
	}
	plan.nStores = nStores
	for ai := 0; ai < plan.nAccs; ai++ {
		activeAccZero = plan.accPhis[ai].id
		dOp, okD := buildDAG(plan.accPhis[ai].deltaID, 0)
		activeAccZero = railIRNoVal
		if !okD {
			return plan, false
		}
		plan.accPhis[ai].deltaOp = dOp
	}
	for di := 0; di < plan.nDelays; di++ {
		sOp, okS := buildDAG(plan.delayPhis[di].srcID, 0)
		if !okS {
			return plan, false
		}
		plan.delayPhis[di].srcOp = sOp
	}

	// Ensure every live irLoad in loopBlks was consumed by the DAG or a trap guard;
	// an unused/dropped irLoad can still trap OOB before a store executes.
	for bi := 0; bi < nLoopBlks; bi++ {
		for _, nid := range f.blocks[loopBlks[bi]].nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irLoad {
				continue
			}
			if _, used := nodeToOp[nid]; used {
				continue
			}
			isGuard := false
			for gi := 0; gi < plan.nTrapGuards; gi++ {
				if plan.trapGuards[gi].fromLoad && plan.trapGuards[gi].loadNID == nid {
					isGuard = true
					break
				}
			}
			if !isGuard {
				return plan, false
			}
		}
	}

	// Merge any base[j] whose invNode is outer-block (base[i].invNode +/- const)
	// with the same stepIdx. Since base[i].invNode is directly used in hdrID, its
	// physReg is guaranteed live at loop entry.
	for j := plan.nBases - 1; j >= 0; j-- {
		invJ := plan.bases[j].invNode
		if invJ == railIRNoVal || int(invJ) >= len(f.nodes) {
			continue
		}
		jn := &f.nodes[invJ]
		if jn.dead || (jn.op != irI32Add && jn.op != irI32Sub) {
			continue
		}
		var baseInv uint16 = railIRNoVal
		var delta int64
		if jn.op == irI32Add {
			if jn.arg1 != railIRNoVal && f.nodes[jn.arg1].op == irConstI32 {
				baseInv, delta = jn.arg0, int64(int32(f.nodes[jn.arg1].imm64))
			} else if jn.arg0 != railIRNoVal && f.nodes[jn.arg0].op == irConstI32 {
				baseInv, delta = jn.arg1, int64(int32(f.nodes[jn.arg0].imm64))
			}
		} else if jn.arg1 != railIRNoVal && f.nodes[jn.arg1].op == irConstI32 {
			baseInv, delta = jn.arg0, -int64(int32(f.nodes[jn.arg1].imm64))
		}
		if baseInv == railIRNoVal {
			continue
		}
		targetI := -1
		for i := 0; i < plan.nBases; i++ {
			if i != j && plan.bases[i].stepIdx == plan.bases[j].stepIdx && plan.bases[i].invNode == baseInv {
				targetI = i
				break
			}
		}
		if targetI < 0 {
			continue
		}
		// Redirect all ops and stores from j -> newTargetI, adding delta to off,
		// and compact base indices > j down by 1.
		newTargetI := targetI
		if targetI > j {
			newTargetI = targetI - 1
		}
		for oi := range plan.ops {
			if plan.ops[oi].kind == nmOpLoad {
				if plan.ops[oi].baseIdx == j {
					plan.ops[oi].baseIdx = newTargetI
					plan.ops[oi].off += delta
				} else if plan.ops[oi].baseIdx > j {
					plan.ops[oi].baseIdx--
				}
			}
		}
		for si := 0; si < plan.nStores; si++ {
			if plan.stores[si].baseIdx == j {
				plan.stores[si].baseIdx = newTargetI
				plan.stores[si].off += delta
			} else if plan.stores[si].baseIdx > j {
				plan.stores[si].baseIdx--
			}
		}
		if plan.bases[j].minOff+delta < plan.bases[targetI].minOff {
			plan.bases[targetI].minOff = plan.bases[j].minOff + delta
		}
		if plan.bases[j].maxOff+delta > plan.bases[targetI].maxOff {
			plan.bases[targetI].maxOff = plan.bases[j].maxOff + delta
		}
		for k := j; k+1 < plan.nBases; k++ {
			plan.bases[k] = plan.bases[k+1]
		}
		plan.nBases--
	}
	// Reject post-store same-address loads (RAW dependence: store(a[i]) followed by
	// load(a[i])) BEFORE preUnroll compaction, because NEON emits all loads before stores.
	for si := 0; si < plan.nStores; si++ {
		st := plan.stores[si]
		stSeq := nodeSeq[st.nodeID]
		for _, op := range plan.ops {
			if op.kind == nmOpLoad && op.baseIdx == st.baseIdx && op.off == st.off {
				if nodeSeq[op.nodeID] > stSeq {
					return plan, false
				}
			}
		}
	}
	if plan.preUnroll > 1 {
		// Sort stores by ascending offset and verify all preUnroll lanes have
		// consecutive offsets and structurally identical expression DAGs shifted by si*elemSz.
		for i := 1; i < nStores; i++ {
			cur := plan.stores[i]
			j := i - 1
			for j >= 0 && plan.stores[j].off > cur.off {
				plan.stores[j+1] = plan.stores[j]
				j--
			}
			plan.stores[j+1] = cur
		}
		var opsMatchLane func(o0, oK int, delta int64) bool
		opsMatchLane = func(o0, oK int, delta int64) bool {
			if o0 < 0 || oK < 0 {
				return o0 == oK
			}
			a, b := plan.ops[o0], plan.ops[oK]
			if a.kind != b.kind {
				return false
			}
			switch a.kind {
			case nmOpConst:
				return a.imm64 == b.imm64
			case nmOpInv:
				return a.nodeID == b.nodeID
			case nmOpLoad:
				return a.baseIdx == b.baseIdx && a.memKind == b.memKind && b.off == a.off+delta
			case nmOpAdd, nmOpMul, nmOpAnd, nmOpOr, nmOpXor, nmOpMinS, nmOpMaxS, nmOpMinU, nmOpMaxU, nmOpCmpEq:
				return (opsMatchLane(a.arg0, b.arg0, delta) && opsMatchLane(a.arg1, b.arg1, delta)) ||
					(opsMatchLane(a.arg0, b.arg1, delta) && opsMatchLane(a.arg1, b.arg0, delta))
			default:
				return a.imm64 == b.imm64 && opsMatchLane(a.arg0, b.arg0, delta) && opsMatchLane(a.arg1, b.arg1, delta) && opsMatchLane(a.arg2, b.arg2, delta)
			}
		}
		st0 := plan.stores[0]
		for si := 1; si < nStores; si++ {
			stK := plan.stores[si]
			delta := int64(si) * int64(plan.elemSz)
			if stK.baseIdx != st0.baseIdx || stK.off != st0.off+delta || !opsMatchLane(st0.valOp, stK.valOp, delta) {
				return plan, false
			}
		}
		// Compact plan.ops to lane 0's reachable subgraph and reset minOff/maxOff per base.
		remap := make([]int, len(plan.ops))
		for i := range remap {
			remap[i] = -1
		}
		newOps := make([]neonMapOp, 0, len(plan.ops)/nStores+2)
		var copyOp func(oi int) int
		copyOp = func(oi int) int {
			if oi < 0 {
				return -1
			}
			if remap[oi] >= 0 {
				return remap[oi]
			}
			op := plan.ops[oi]
			op.arg0 = copyOp(op.arg0)
			op.arg1 = copyOp(op.arg1)
			op.arg2 = copyOp(op.arg2)
			ni := len(newOps)
			newOps = append(newOps, op)
			remap[oi] = ni
			return ni
		}
		plan.stores[0].valOp = copyOp(st0.valOp)
		plan.ops = newOps
		plan.nStores = 1
		var seenBase [4]bool
		for _, op := range plan.ops {
			if op.kind == nmOpLoad {
				bi := op.baseIdx
				if !seenBase[bi] {
					plan.bases[bi].minOff = op.off
					plan.bases[bi].maxOff = op.off
					seenBase[bi] = true
				} else {
					if op.off < plan.bases[bi].minOff {
						plan.bases[bi].minOff = op.off
					}
					if op.off > plan.bases[bi].maxOff {
						plan.bases[bi].maxOff = op.off
					}
				}
			}
		}
		{
			bi := plan.stores[0].baseIdx
			off := plan.stores[0].off
			if !seenBase[bi] {
				plan.bases[bi].minOff = off
				plan.bases[bi].maxOff = off
				seenBase[bi] = true
			} else {
				if off < plan.bases[bi].minOff {
					plan.bases[bi].minOff = off
				}
				if off > plan.bases[bi].maxOff {
					plan.bases[bi].maxOff = off
				}
			}
		}
	}

	hasLoadOrRamp := false
	for _, op := range plan.ops {
		if op.kind == nmOpLoad || op.kind == nmOpRamp {
			hasLoadOrRamp = true
			break
		}
	}
	if !hasLoadOrRamp || plan.nBases > 3 {
		return plan, false
	}

	minChunkBytes := int64(2 * plan.lanes * plan.elemSz)
	for si := 0; si < plan.nStores; si++ {
		st := plan.stores[si]
		for sj := si + 1; sj < plan.nStores; sj++ {
			st2 := plan.stores[sj]
			if st.baseIdx == st2.baseIdx {
				diff := st.off - st2.off
				if diff < 0 {
					diff = -diff
				}
				if diff < minChunkBytes {
					return plan, false
				}
			}
		}
		for _, op := range plan.ops {
			if op.kind != nmOpLoad || op.baseIdx != st.baseIdx {
				continue
			}
			if op.off == st.off {
				if plan.nStores != 1 {
					return plan, false
				}
				continue
			}
			diff := st.off - op.off
			if diff < 0 {
				diff = -diff
			}
			if diff < minChunkBytes {
				return plan, false
			}
		}
	}

	return plan, true
}

// liveRegsAtLoopEntry computes the conservative set of GP and FP registers
// that must be preserved across a pre-loop emitted at the entry of loop header
// bid, using only persistent f.nodes / f.blocks (never tmpArena scratch).
func (e *irEmitter) liveRegsAtLoopEntry(bid uint16) (usedGP, usedFP regMask) {
	b := &e.ir.blocks[bid]
	bStart := b.startPos
	usedGP = e.ir.usedCSGP
	usedFP = e.ir.usedCSFP
	for _, r := range e.modGlobalReg {
		usedGP |= 1 << r
	}
	// For GP registers (and alt-home GP/FP registers), mark EVERY reg assigned
	// to any live node outside bid (or Phi of bid) as used — 100% immune to
	// outer-loop, remat, or alt-home liveness subtleties.
	for i := range e.ir.nodes {
		nd := &e.ir.nodes[i]
		if nd.dead {
			continue
		}
		if nd.block != bid || nd.op == irPhi {
			if nd.physReg != regNone && !irIsFPBank(nd.typ) {
				usedGP |= 1 << nd.physReg
			}
			if ah := e.ir.altHomeOf(uint16(i)); ah.kind != irAltNone {
				if ah.kind == irAltHi32 {
					usedGP |= 1 << ah.reg
				} else {
					usedFP |= 1 << ah.reg
				}
			}
		}
	}
	// Mark any live node's reg (and remat base reg / alt-home) cleanly.
	var markVal func(v uint16, depth int)
	markVal = func(v uint16, depth int) {
		if depth > 4 || v == railIRNoVal || int(v) >= len(e.ir.nodes) {
			return
		}
		nd := &e.ir.nodes[v]
		if nd.dead {
			return
		}
		if nd.physReg != regNone {
			if irIsFPBank(nd.typ) {
				usedFP |= 1 << nd.physReg
			} else {
				usedGP |= 1 << nd.physReg
			}
		} else if ah := e.ir.altHomeOf(v); ah.kind != irAltNone {
			if ah.kind == irAltHi32 {
				usedGP |= 1 << ah.reg
			} else {
				usedFP |= 1 << ah.reg
			}
		} else if nd.remat && nd.arg0 != railIRNoVal {
			markVal(nd.arg0, depth+1)
		}
	}
	// 1. All live Phis of bid itself.
	for _, pnid := range b.phis {
		markVal(pnid, 0)
	}
	// 2. Find the outermost enclosing loop span [outerMinStart, outerMaxEnd]
	//    containing bid so values live across an enclosing outer loop backedge
	//    are always preserved.
	outerMinStart := bStart
	outerMaxEnd := b.endPos
	if b.loopDepth > 1 {
		for _, hid := range e.ir.rpo {
			hb := &e.ir.blocks[hid]
			if !hb.isLoopHdr || hb.loopDepth >= b.loopDepth || hb.startPos >= bStart {
				continue
			}
			encloses := false
			maxBack := hb.endPos
			for _, p := range hb.preds {
				if int(p) < len(e.ir.blocks) && e.ir.blocks[p].endPos >= bStart {
					encloses = true
					if e.ir.blocks[p].endPos > maxBack {
						maxBack = e.ir.blocks[p].endPos
					}
				}
			}
			if encloses {
				if hb.startPos < outerMinStart {
					outerMinStart = hb.startPos
				}
				if maxBack > outerMaxEnd {
					outerMaxEnd = maxBack
				}
			}
		}
	}
	checkUse := func(v uint16, usePos int32) {
		if v == railIRNoVal || int(v) >= len(e.ir.nodes) {
			return
		}
		nd := &e.ir.nodes[v]
		if nd.dead || nd.physReg == regNone || nd.block == bid {
			return
		}
		if (nd.pos < bStart && usePos >= bStart) ||
			(nd.pos >= bStart && usePos < bStart) ||
			(usePos >= outerMinStart && usePos <= outerMaxEnd) {
			markVal(v, 0)
		}
	}
	for _, obid := range e.ir.rpo {
		ob := &e.ir.blocks[obid]
		if ob.termCond != railIRNoVal {
			checkUse(ob.termCond, ob.endPos)
		}
		for _, pnid := range ob.phis {
			pnd := &e.ir.nodes[pnid]
			if pnd.dead || pnd.op != irPhi {
				continue
			}
			pd := &e.ir.phis[pnd.arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				in := e.ir.phiInputs[pd.inStart+uint32(k)]
				if int(in.pred) < len(e.ir.blocks) {
					checkUse(in.val, e.ir.blocks[in.pred].endPos)
				}
			}
		}
		for _, nid := range ob.nodes {
			nd := &e.ir.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			args, nA, extra := e.ir.nodeArgs(nd)
			for i := 0; i < nA; i++ {
				checkUse(args[i], nd.pos)
			}
			for _, av := range extra {
				checkUse(av, nd.pos)
			}
		}
	}
	return usedGP, usedFP
}

// tryEmitNeonMapPreLoop emits a 128-bit NEON vector pre-loop (2x unrolled when
// enough free NEON Q registers are available, else 1x) for general elementwise
// f64/f32/i32 map/stencil loops. Always leaves >= 1 iteration for the scalar loop.
func (e *irEmitter) tryEmitNeonMapPreLoop(bid uint16) int {
	if !e.f.guardMode || e.ir.hasV128 {
		return -1
	}
	plan, ok := e.ir.matchNeonMapLoop(bid)
	if !ok {
		return -1
	}

	isBadGP := func(r Reg) bool {
		return r == regNone || r == X1 || r == X16 || r == X17 || r == linMemReg || r == SP
	}
	for i := 0; i < plan.nStep; i++ {
		r := e.ir.nodes[plan.stepPhis[i].id].physReg
		if isBadGP(r) {
			return -1
		}
		plan.stepPhis[i].reg = r
	}
	for ai := 0; ai < plan.nAccs; ai++ {
		r := e.ir.nodes[plan.accPhis[ai].id].physReg
		if isBadGP(r) {
			return -1
		}
		plan.accPhis[ai].reg = r
	}
	for di := 0; di < plan.nDelays; di++ {
		r := e.ir.nodes[plan.delayPhis[di].id].physReg
		if isBadGP(r) {
			return -1
		}
		plan.delayPhis[di].reg = r
	}
	var limReg Reg = regNone
	var limConst uint32
	limIsConst := false
	if plan.limNode == railIRNoVal {
		limIsConst = true
		limConst = 0
	} else {
		ln := &e.ir.nodes[plan.limNode]
		if ln.op == irConstI32 {
			limIsConst = true
			limConst = uint32(ln.imm64)
		} else if !isBadGP(ln.physReg) {
			limReg = ln.physReg
		} else {
			return -1
		}
	}
	for i := 0; i < plan.nBases; i++ {
		if plan.bases[i].invNode != railIRNoVal {
			r := e.ir.nodes[plan.bases[i].invNode].physReg
			if isBadGP(r) {
				return -1
			}
		}
	}
	for gi := 0; gi < plan.nTrapGuards; gi++ {
		bn := plan.trapGuards[gi].boundNode
		if bn != railIRNoVal && !e.ir.nodes[bn].op.isConst() {
			if isBadGP(e.ir.nodes[bn].physReg) {
				return -1
			}
		}
	}

	usedGP, usedFP := e.liveRegsAtLoopEntry(bid)
	var freeGPs [24]Reg
	nFreeGP := 0
	for r := Reg(0); r <= 15; r++ {
		if r == X1 {
			continue
		}
		if usedGP&(1<<r) == 0 {
			freeGPs[nFreeGP] = r
			nFreeGP++
		}
	}
	// Also reuse any already-saved callee-saved GP reg that is dead across bid.
	for r := Reg(19); r <= 25; r++ {
		if e.ir.usedCSGP.has(r) && usedGP&(1<<r) == 0 {
			freeGPs[nFreeGP] = r
			nFreeGP++
		}
	}
	// If still short of free GP regs for multi-base pointers, borrow up to 3
	// GP regs not read by the NEON loop and save/restore them around the NEON body.
	var savedGPs [4]Reg
	nSavedGP := 0
	var baseRegs [4]Reg
	baseRegs[0] = X1
	if plan.nBases > 1 {
		need := plan.nBases - 1
		if nFreeGP < need {
			var loopReadGP regMask
			for _, r := range e.modGlobalReg {
				loopReadGP |= 1 << r
			}
			for i := 0; i < plan.nStep; i++ {
				loopReadGP |= 1 << plan.stepPhis[i].reg
			}
			for ai := 0; ai < plan.nAccs; ai++ {
				loopReadGP |= 1 << plan.accPhis[ai].reg
			}
			for di := 0; di < plan.nDelays; di++ {
				loopReadGP |= 1 << plan.delayPhis[di].reg
			}
			if !limIsConst && limReg != regNone {
				loopReadGP |= 1 << limReg
			}
			for i := 0; i < plan.nBases; i++ {
				if plan.bases[i].invNode != railIRNoVal {
					loopReadGP |= 1 << e.ir.nodes[plan.bases[i].invNode].physReg
				}
			}
			for _, op := range plan.ops {
				if op.kind == nmOpInv {
					nd := &e.ir.nodes[op.nodeID]
					if !irIsFPBank(nd.typ) && nd.physReg != regNone {
						loopReadGP |= 1 << nd.physReg
					}
				}
			}
			for bi := 0; bi < nFreeGP; bi++ {
				loopReadGP |= 1 << freeGPs[bi]
			}
			for _, r := range [...]Reg{X0, X2, X3, X4, X5, X6, X7, X8, X9, X10, X11, X12, X13, X14, X15, X19, X20, X21, X22, X23, X24, X25} {
				if nFreeGP >= need {
					break
				}
				if loopReadGP&(1<<r) != 0 {
					continue
				}
				if r >= X19 && !e.ir.usedCSGP.has(r) {
					continue
				}
				freeGPs[nFreeGP] = r
				nFreeGP++
				savedGPs[nSavedGP] = r
				nSavedGP++
			}
		}
		if nFreeGP < need {
			return -1
		}
		for bi := 1; bi < plan.nBases; bi++ {
			baseRegs[bi] = freeGPs[bi-1]
		}
	}

	var freeFPs [24]Reg
	nFreeFP := 0
	for r := Reg(0); r <= 7; r++ {
		if usedFP&(1<<r) == 0 {
			freeFPs[nFreeFP] = r
			nFreeFP++
		}
	}
	for r := Reg(16); r <= 31; r++ {
		if usedFP&(1<<r) == 0 {
			freeFPs[nFreeFP] = r
			nFreeFP++
		}
	}

	nOps := len(plan.ops)
	opReg := make([]Reg, nOps)
	for i := range opReg {
		opReg[i] = regNone
	}
	nextFP := 0
	allocFP := func() (Reg, bool) {
		if nextFP >= nFreeFP {
			return regNone, false
		}
		r := freeFPs[nextFP]
		nextFP++
		return r, true
	}
	var rampRegs [4]Reg
	for i := range rampRegs {
		rampRegs[i] = regNone
	}
	hasRamp := false
	rampStepVal := uint32(0)
	rampStepReg := regNone
	nSplatNeed := 0
	for i, op := range plan.ops {
		if op.kind == nmOpConst {
			nSplatNeed++
		} else if op.kind == nmOpInv {
			nd := &e.ir.nodes[op.nodeID]
			if nd.physReg == regNone {
				return -1
			}
			if plan.elemTyp == mtF64 {
				opReg[i] = nd.physReg
			} else {
				nSplatNeed++
			}
		} else if op.kind == nmOpRamp {
			si := int(op.imm64)
			st := plan.stepPhis[si].step / plan.preUnroll
			if rampStepVal == 0 {
				rampStepVal = st
			} else if rampStepVal != st {
				return -1
			}
			if rampRegs[si] == regNone {
				r, okA := allocFP()
				if !okA {
					return -1
				}
				rampRegs[si] = r
			}
			opReg[i] = rampRegs[si]
			hasRamp = true
		}
	}
	if hasRamp {
		var okS bool
		rampStepReg, okS = allocFP()
		if !okS {
			return -1
		}
	}
	var accRegs [2]Reg
	for ai := 0; ai < plan.nAccs; ai++ {
		r, okA := allocFP()
		if !okA {
			return -1
		}
		accRegs[ai] = r
	}
	var delayRegs [2]Reg
	for di := 0; di < plan.nDelays; di++ {
		r, okD := allocFP()
		if !okD {
			return -1
		}
		delayRegs[di] = r
	}

	lastUse := make([]int, nOps)
	useCnt := make([]int, nOps)
	for i := range lastUse {
		lastUse[i] = -1
	}
	for i, op := range plan.ops {
		if op.arg0 >= 0 {
			lastUse[op.arg0] = i
			useCnt[op.arg0]++
		}
		if op.arg1 >= 0 {
			lastUse[op.arg1] = i
			useCnt[op.arg1]++
		}
		if op.arg2 >= 0 {
			lastUse[op.arg2] = i
			useCnt[op.arg2]++
		}
	}
	for si := 0; si < plan.nStores; si++ {
		lastUse[plan.stores[si].valOp] = nOps + si
		useCnt[plan.stores[si].valOp]++
	}
	for ai := 0; ai < plan.nAccs; ai++ {
		lastUse[plan.accPhis[ai].deltaOp] = nOps + plan.nStores + ai
		useCnt[plan.accPhis[ai].deltaOp]++
	}
	for di := 0; di < plan.nDelays; di++ {
		lastUse[plan.delayPhis[di].srcOp] = nOps + plan.nStores + plan.nAccs + di
		useCnt[plan.delayPhis[di].srcOp]++
	}

	vTmp := regNone
	needsTmp := plan.elemSz < 4 || hasRamp
	if !needsTmp {
		for _, op := range plan.ops {
			if op.kind == nmOpUmulh || op.kind == nmOpSmulh {
				needsTmp = true
				break
			}
		}
	}
	if needsTmp {
		var okT bool
		vTmp, okT = allocFP()
		if !okT {
			return -1
		}
	}

	// Pin constants and invariants in dedicated NEON registers when they fit
	// comfortably alongside working temporaries; otherwise reserve 2 remat
	// scratch registers and pin only the highest-use splats so large map
	// loops (e.g. 15+ constants/invariants) still vectorize cleanly.
	vRemat0, vRemat1 := regNone, regNone
	if nSplatNeed <= nFreeFP-nextFP-6 {
		for i, op := range plan.ops {
			if op.kind == nmOpConst || (op.kind == nmOpInv && opReg[i] == regNone) {
				r, okA := allocFP()
				if !okA {
					return -1
				}
				opReg[i] = r
			}
		}
	} else {
		var okR0, okR1 bool
		vRemat0, okR0 = allocFP()
		vRemat1, okR1 = allocFP()
		if !okR0 || !okR1 {
			return -1
		}
		pinBudget := nFreeFP - nextFP - 6
		if pinBudget > 0 {
			// Pin highest-use-count splats first; prefer constants over GP invariants
			// on ties since GP dup is 1 insn vs 1-2 insns for MovImm32+dup.
			for pinned := 0; pinned < pinBudget; pinned++ {
				bestIdx, bestScore := -1, -1
				for i, op := range plan.ops {
					if opReg[i] != regNone {
						continue
					}
					if op.kind != nmOpConst && op.kind != nmOpInv {
						continue
					}
					sc := useCnt[i] * 2
					if op.kind == nmOpConst {
						sc++
					}
					if sc > bestScore {
						bestScore = sc
						bestIdx = i
					}
				}
				if bestIdx < 0 {
					break
				}
				r, okA := allocFP()
				if !okA {
					break
				}
				opReg[bestIdx] = r
			}
		}
	}

	poolBase := nextFP
	assignChunkRegs := func(startPool int, isChunk1 bool) ([]Reg, int, bool) {
		regs := make([]Reg, nOps)
		copy(regs, opReg)
		avail := make([]Reg, 0, nFreeFP-startPool)
		for k := startPool; k < nFreeFP; k++ {
			avail = append(avail, freeFPs[k])
		}
		usedMax := startPool
		pop := func() (Reg, bool) {
			if len(avail) == 0 {
				return regNone, false
			}
			r := avail[0]
			avail = avail[1:]
			for k := startPool; k < nFreeFP; k++ {
				if freeFPs[k] == r && k+1 > usedMax {
					usedMax = k + 1
				}
			}
			return r, true
		}
		isPersistent := func(oi int) bool {
			k := plan.ops[oi].kind
			return k == nmOpConst || k == nmOpInv || (!isChunk1 && k == nmOpRamp)
		}
		for i, op := range plan.ops {
			if isPersistent(i) {
				continue
			}
			r, okP := pop()
			if !okP {
				return nil, 0, false
			}
			regs[i] = r
			if op.arg0 >= 0 && lastUse[op.arg0] == i && !isPersistent(op.arg0) {
				avail = append(avail, regs[op.arg0])
			}
			if op.arg1 >= 0 && op.arg1 != op.arg0 && lastUse[op.arg1] == i && !isPersistent(op.arg1) {
				avail = append(avail, regs[op.arg1])
			}
			if op.arg2 >= 0 && op.arg2 != op.arg0 && op.arg2 != op.arg1 && lastUse[op.arg2] == i && !isPersistent(op.arg2) {
				avail = append(avail, regs[op.arg2])
			}
		}
		return regs, usedMax, true
	}

	regs0, usedEnd0, ok0 := assignChunkRegs(poolBase, false)
	if !ok0 {
		return -1
	}

	vecBytes := int32(plan.lanes * plan.elemSz)
	min2xDist := int64(vecBytes) * 2
	unroll := uint32(1)
	var regs1 []Reg
	if usedEnd0 < nFreeFP {
		can2x := true
		for si := 0; si < plan.nStores && can2x; si++ {
			st := plan.stores[si]
			for sj := si + 1; sj < plan.nStores; sj++ {
				st2 := plan.stores[sj]
				if st.baseIdx == st2.baseIdx {
					diff := st.off - st2.off
					if st2.off > st.off {
						diff = st2.off - st.off
					}
					if diff < min2xDist {
						can2x = false
						break
					}
				}
			}
			for _, op := range plan.ops {
				if op.kind != nmOpLoad || op.baseIdx != st.baseIdx {
					continue
				}
				if op.off == st.off {
					continue
				}
				diff := st.off - op.off
				if op.off > st.off {
					diff = op.off - st.off
				}
				if diff < min2xDist {
					can2x = false
					break
				}
			}
		}
		if can2x {
			if r1, _, ok1 := assignChunkRegs(usedEnd0, true); ok1 {
				unroll = 2
				regs1 = r1
			}
		}
	}

	chunkLanes := plan.lanes * unroll
	chunkBytes := uint32(vecBytes) * unroll
	chunkStep := (plan.step / plan.preUnroll) * chunkLanes

	a := e.f.a
	e.clobberX16()
	var bailPatches [64]int
	nBail := 0
	addBail := func(at int) {
		bailPatches[nBail] = at
		nBail++
	}

	// 1. Compute remaining iterations in X17 (always leave >= 1 iter for scalar tail).
	condReg := plan.stepPhis[plan.condPhi].reg
	if limIsConst {
		if limConst == 0 {
			a.Sub32(X17, a64.ZR, condReg)
		} else {
			a.MovImm32(X16, int32(limConst))
			a.Sub32(X17, X16, condReg)
		}
	} else {
		a.Sub32(X17, limReg, condReg)
	}
	switch plan.cmpOp {
	case irI32LtS:
		if limIsConst {
			a.MovImm32(X16, int32(limConst))
			a.CmpReg32(condReg, X16)
		} else {
			a.CmpReg32(condReg, limReg)
		}
		addBail(a.Bcond(a64.CondGE))
	case irI32LtU:
		if limIsConst {
			a.MovImm32(X16, int32(limConst))
			a.CmpReg32(condReg, X16)
		} else {
			a.CmpReg32(condReg, limReg)
		}
		addBail(a.Bcond(a64.CondCS))
	case irI32Ne:
		if plan.step > 1 {
			a.TstImm32(X17, plan.step-1)
			addBail(a.Bcond(a64.CondNE))
		}
	}

	a.CmpImm32(X17, chunkStep+plan.step)
	addBail(a.Bcond(a64.CondCC))
	a.SubImm32(X17, X17, plan.step)
	totalShift := uint8(0)
	for s := chunkStep; s > 1; s >>= 1 {
		totalShift++
	}
	a.LsrImm32(X17, X17, totalShift)

	// 2. Guard against 32-bit address wraparound for every base.
	shB := uint8(0)
	for s := chunkBytes; s > 1; s >>= 1 {
		shB++
	}
	emitBaseStart32 := func(dst Reg, bi int) {
		bs := plan.bases[bi]
		sr := plan.stepPhis[bs.stepIdx].reg
		if plan.stepPhis[bs.stepIdx].scaled {
			sh := uint8(2)
			if plan.elemSz == 8 {
				sh = 3
			} else if plan.elemSz == 2 {
				sh = 1
			}
			a.LslImm(dst, sr, sh, true)
		} else {
			a.MovReg32(dst, sr)
		}
		if bs.invNode != railIRNoVal {
			invNd := &e.ir.nodes[bs.invNode]
			if invNd.op == irHostBase {
				a.Add64(dst, dst, invNd.physReg)
				a.Sub64(dst, dst, linMemReg)
				a.MovReg32(dst, dst)
			} else {
				a.Add32(dst, dst, invNd.physReg)
			}
		}
	}
	for bi := 0; bi < plan.nBases; bi++ {
		bs := plan.bases[bi]
		emitBaseStart32(X16, bi)
		if bs.minOff < 0 {
			a.MovImm64(X1, uint64(-bs.minOff))
			a.CmpReg64(X16, X1)
			addBail(a.Bcond(a64.CondCC))
			a.Sub64(X16, X16, X1)
		} else if bs.minOff > 0 {
			a.MovImm64(X1, uint64(bs.minOff))
			a.Add64(X16, X16, X1)
		}
		spanOff := uint64(bs.maxOff - bs.minOff)
		a.LslImm64(X1, X17, shB)
		a.Add64(X16, X16, X1)
		if spanOff > 0 {
			a.MovImm64(X1, spanOff)
			a.Add64(X16, X16, X1)
		}
		e.f.ld64(X1, linMemReg, -int32(bdCurBytes))
		a.CmpReg64(X16, X1)
		addBail(a.Bcond(a64.CondHI))
	}

	// 3. Runtime non-overlap guards when nBases >= 2.
	if plan.nBases >= 2 {
		checkPair := func(bA int, offA int64, bB int, offB int64) {
			if bA == bB {
				return
			}
			emitBaseStart32(X1, bA)
			emitBaseStart32(X16, bB)
			a.Sub32(X16, X1, X16)
			cOff := int32(int64(offA)-int64(offB)) + int32(chunkBytes) - 1
			if cOff != 0 {
				a.MovImm32(X1, cOff)
				a.Add32(X16, X16, X1)
			}
			a.CmpImm32(X16, 2*chunkBytes-1)
			addBail(a.Bcond(a64.CondCC))
		}
		for si := 0; si < plan.nStores; si++ {
			st := plan.stores[si]
			for sj := si + 1; sj < plan.nStores; sj++ {
				checkPair(st.baseIdx, st.off, plan.stores[sj].baseIdx, plan.stores[sj].off)
			}
			for _, op := range plan.ops {
				if op.kind == nmOpLoad {
					checkPair(st.baseIdx, st.off, op.baseIdx, op.off)
				}
			}
		}
	}

	// 3b. Verify all cold trap-exit bounds checks over [firstIV .. lastIV]
	// (and disjointness of any loaded array-length header from all store streams).
	if plan.nTrapGuards > 0 {
		stepShift := uint8(0)
		for s := plan.step; s > 1; s >>= 1 {
			stepShift++
		}
		for gi := 0; gi < plan.nTrapGuards; gi++ {
			tg := plan.trapGuards[gi]
			if tg.fromLoad {
				if tg.boundNode == railIRNoVal {
					a.MovImm32(X16, int32(tg.addOff))
				} else {
					bn := &e.ir.nodes[tg.boundNode]
					if bn.op.isConst() {
						a.MovImm32(X16, int32(uint32(bn.imm64)))
					} else {
						a.MovReg32(X16, bn.physReg)
					}
					if tg.addOff != 0 {
						if tg.addOff <= 4095 {
							a.AddImm32(X16, X16, tg.addOff)
						} else {
							a.MovImm32(X1, int32(tg.addOff))
							a.Add32(X16, X16, X1)
						}
					}
				}
				if tg.memOff != 0 {
					a.MovImm64(X1, uint64(tg.memOff))
					a.Add64(X16, X16, X1)
				}
				// Verify [X16, X16+4) is in bounds of current Wasm memory before loading.
				e.f.ld64(X1, linMemReg, -int32(bdCurBytes))
				a.SubsImm64(X1, X1, 4)
				addBail(a.Bcond(a64.CondCC))
				a.CmpReg64(X16, X1)
				addBail(a.Bcond(a64.CondHI))
				// Check [X16, X16+4) is disjoint from every store stream [storeStart, storeStart + (X17<<shB)).
				for si := 0; si < plan.nStores; si++ {
					st := plan.stores[si]
					emitBaseStart32(X1, st.baseIdx)
					if st.off != 0 {
						if st.off > 0 && st.off <= 4095 {
							a.AddImm32(X1, X1, uint32(st.off))
						} else if st.off < 0 && st.off >= -4095 {
							a.SubImm32(X1, X1, uint32(-st.off))
						} else {
							// Store off > 4095: load into X1 without clobbering X16 by using Add64? Need X1 intact.
							// Save/add via AddImm32LSL12 + lo12 for positive offsets up to 16MiB.
							uoff := uint32(st.off)
							if hi := (uoff >> 12) & 0xFFF; hi != 0 {
								a.AddImm32LSL12(X1, X1, hi<<12)
							}
							if lo := uoff & 0xFFF; lo != 0 {
								a.AddImm32(X1, X1, lo)
							}
							if uoff >= (1 << 24) {
								// Fallback: bail if huge constant store offset with fromLoad guard.
								addBail(a.Bcond(a64.CondAL))
							}
						}
					}
					a.Sub64(X1, X16, X1)
					a.AddImm64(X1, X1, 3)
					a.CmpImm64(X1, 3)
					addBail(a.Bcond(a64.CondCC))
					a.SubImm64(X1, X1, 3)
					a.CmpShiftedReg(X1, X17, a64.RegShiftLSL, shB, false)
					addBail(a.Bcond(a64.CondCC))
				}
				a.Add64(X16, linMemReg, X16)
				a.Load32(X1, X16, 0)
				if tg.shrShift != 0 {
					a.LsrImm(X1, X1, tg.shrShift, true)
				}
				if tg.subConst != 0 {
					if tg.subConst > 0 && tg.subConst <= 4095 {
						a.SubImm32(X1, X1, uint32(tg.subConst))
					} else if tg.subConst < 0 && tg.subConst >= -4095 {
						a.AddImm32(X1, X1, uint32(-tg.subConst))
					} else {
						a.MovImm32(X16, tg.subConst)
						a.Sub32(X1, X1, X16)
					}
				}
			} else {
				bn := &e.ir.nodes[tg.boundNode]
				if bn.op.isConst() {
					a.MovImm32(X1, int32(uint32(bn.imm64)))
				} else {
					a.MovReg32(X1, bn.physReg)
				}
			}
			// X1 holds 32-bit bound (zero-extended). Compute first = uint32(iv + ivAdd) in X16.
			ivReg := plan.stepPhis[tg.ivIdx].reg
			if tg.ivAdd == 0 {
				a.MovReg32(X16, ivReg)
			} else if tg.ivAdd > 0 && tg.ivAdd <= 4095 {
				a.AddImm32(X16, ivReg, uint32(tg.ivAdd))
			} else if tg.ivAdd < 0 && tg.ivAdd >= -4095 {
				a.SubImm32(X16, ivReg, uint32(-tg.ivAdd))
			} else {
				a.MovImm32(X16, tg.ivAdd)
				a.Add32(X16, ivReg, X16)
			}
			if tg.isSigned {
				a.Sxtw(X16, X16)
				a.Sxtw(X1, X1)
			}
			// last = first + X17 * tgChunkStep - tgStep (all executed vector iterations).
			tgStep := plan.stepPhis[tg.ivIdx].step
			tgChunkStep := (tgStep / plan.preUnroll) * chunkLanes
			tgShift := uint8(0)
			for s := tgChunkStep; s > 1; s >>= 1 {
				tgShift++
			}
			a.AddShiftedReg(X16, X16, X17, a64.RegShiftLSL, tgShift, false)
			a.SubImm64(X16, X16, tgStep)
			a.CmpReg64(X16, X1)
			if tg.isSigned {
				if tg.isLe {
					addBail(a.Bcond(a64.CondGT))
				} else {
					addBail(a.Bcond(a64.CondGE))
				}
			} else {
				if tg.isLe {
					addBail(a.Bcond(a64.CondHI))
				} else {
					addBail(a.Bcond(a64.CondCS))
				}
			}
			_ = stepShift
		}
	}

	// 4. Save any borrowed GP base pointer regs (after all bailouts pass), then materialize host base pointers.
	if nSavedGP > 0 {
		for si := 0; si < nSavedGP; si += 2 {
			if si+1 < nSavedGP {
				a.StpPre(savedGPs[si], savedGPs[si+1], SP, -16)
			} else {
				a.SubImm64(SP, SP, 16)
				a.Store64(savedGPs[si], SP, 0)
			}
		}
	}
	for bi := plan.nBases - 1; bi >= 0; bi-- {
		bs := plan.bases[bi]
		emitBaseStart32(X16, bi)
		if bs.minOff != 0 {
			a.MovImm32(baseRegs[bi], int32(bs.minOff))
			a.Add32(X16, X16, baseRegs[bi])
		}
		a.Add64(baseRegs[bi], linMemReg, X16)
	}

	// 5. Splat constants and loop-invariant scalars.
	emitSplat := func(op neonMapOp, r Reg) {
		if op.kind == nmOpConst {
			switch plan.elemTyp {
			case mtF64:
				a.MovImm64(X16, op.imm64)
				a.NeonDupGprD(r, X16)
			case mtF32, mtI32:
				a.MovImm32(X16, int32(uint32(op.imm64)))
				a.NeonDupGprS(r, X16)
			}
		} else if op.kind == nmOpInv {
			srcR := e.ir.nodes[op.nodeID].physReg
			switch plan.elemTyp {
			case mtF64:
				a.NeonDupLaneD(r, srcR, 0)
			case mtF32:
				a.NeonDupLaneS(r, srcR, 0)
			case mtI32:
				a.NeonDupGprS(r, srcR)
			}
		}
	}
	for i, op := range plan.ops {
		r := opReg[i]
		if r == regNone {
			continue
		}
		if op.kind == nmOpConst || op.kind == nmOpInv {
			emitSplat(op, r)
		}
	}
	if hasRamp {
		s := rampStepVal
		a.NeonDupGprS(vTmp, a64.ZR)
		a.MovImm32(X16, int32(s))
		a.NeonInsS(vTmp, X16, 1)
		a.MovImm32(X16, int32(2*s))
		a.NeonInsS(vTmp, X16, 2)
		a.MovImm32(X16, int32(3*s))
		a.NeonInsS(vTmp, X16, 3)
		for si := 0; si < plan.nStep; si++ {
			if rampRegs[si] != regNone {
				a.NeonDupGprS(rampRegs[si], plan.stepPhis[si].reg)
				a.NeonAddS(rampRegs[si], rampRegs[si], vTmp)
			}
		}
		a.MovImm32(X16, int32(s*plan.lanes))
		a.NeonDupGprS(rampStepReg, X16)
	}
	for ai := 0; ai < plan.nAccs; ai++ {
		a.NeonDupGprS(accRegs[ai], a64.ZR)
	}
	for di := 0; di < plan.nDelays; di++ {
		a.NeonDupGprS(delayRegs[di], plan.delayPhis[di].reg)
	}
	for si := 0; si < plan.nStep; si++ {
		siChunkStep := (plan.stepPhis[si].step / plan.preUnroll) * chunkLanes
		sh := uint8(0)
		for s := siChunkStep; s > 1; s >>= 1 {
			sh++
		}
		a.AddShiftedReg(plan.stepPhis[si].reg, plan.stepPhis[si].reg, X17, a64.RegShiftLSL, sh, true)
	}

	// 6. Emit the 128-bit NEON vector loop (1x or 2x unrolled).
	vecAddr := func(baseR Reg, disp int32, align int32) (Reg, int32) {
		if disp >= 0 && disp%align == 0 && disp/align < 4096 {
			return baseR, disp
		}
		if disp >= 0 && disp < 4096 {
			a.AddImm64(X16, baseR, uint32(disp))
		} else {
			a.MovImm64(X16, uint64(int64(disp)))
			a.Add64(X16, baseR, X16)
		}
		return X16, 0
	}
	emitOp := func(op neonMapOp, dst, r0, r1, r2 Reg, dispAdd int32) {
		switch op.kind {
		case nmOpLoad:
			bs := plan.bases[op.baseIdx]
			disp := int32(op.off-bs.minOff) + dispAdd
			switch plan.elemSz {
			case 1:
				br, d := vecAddr(baseRegs[op.baseIdx], disp, 4)
				a.LdrS(dst, br, d)
				if op.memKind == irMemI8S {
					a.NeonSxtlHfromB(dst, dst)
					a.NeonSxtlSfromH(dst, dst)
				} else {
					a.NeonUxtlHfromB(dst, dst)
					a.NeonUxtlSfromH(dst, dst)
				}
			case 2:
				br, d := vecAddr(baseRegs[op.baseIdx], disp, 8)
				a.LdrD(dst, br, d)
				if op.memKind == irMemI16S {
					a.NeonSxtlSfromH(dst, dst)
				} else {
					a.NeonUxtlSfromH(dst, dst)
				}
			default:
				br, d := vecAddr(baseRegs[op.baseIdx], disp, 16)
				a.LdrQ(dst, br, d)
			}
		case nmOpAdd:
			if plan.elemTyp == mtI32 {
				a.NeonAddS(dst, r0, r1)
			} else {
				a.NeonFadd(dst, r0, r1, plan.elemTyp == mtF64)
			}
		case nmOpSub:
			if plan.elemTyp == mtI32 {
				a.NeonSubS(dst, r0, r1)
			} else {
				a.NeonFsub(dst, r0, r1, plan.elemTyp == mtF64)
			}
		case nmOpMul:
			if plan.elemTyp == mtI32 {
				a.NeonMulS(dst, r0, r1)
			} else {
				a.NeonFmul(dst, r0, r1, plan.elemTyp == mtF64)
			}
		case nmOpDiv:
			a.NeonFdiv(dst, r0, r1, plan.elemTyp == mtF64)
		case nmOpNeg:
			a.NeonFneg(dst, r0, plan.elemTyp == mtF64)
		case nmOpAbs:
			a.NeonFabs(dst, r0, plan.elemTyp == mtF64)
		case nmOpSqrt:
			a.NeonFsqrt(dst, r0, plan.elemTyp == mtF64)
		case nmOpAnd:
			a.NeonAnd16b(dst, r0, r1)
		case nmOpOr:
			a.NeonOrr16b(dst, r0, r1)
		case nmOpXor:
			a.NeonEor16b(dst, r0, r1)
		case nmOpShlImm:
			if op.imm64 == 0 {
				a.NeonOrr16b(dst, r0, r0)
			} else {
				a.NeonShlS(dst, r0, uint8(op.imm64))
			}
		case nmOpShrUImm:
			if op.imm64 == 0 {
				a.NeonOrr16b(dst, r0, r0)
			} else {
				a.NeonUshrS(dst, r0, uint8(op.imm64))
			}
		case nmOpShrSImm:
			if op.imm64 == 0 {
				a.NeonOrr16b(dst, r0, r0)
			} else {
				a.NeonSshrS(dst, r0, uint8(op.imm64))
			}
		case nmOpUmulh:
			sh := uint8(32 + op.imm64)
			a.NeonUmullDfromS(vTmp, r0, r1)
			a.NeonUmull2DfromS(dst, r0, r1)
			a.NeonUshrD(vTmp, vTmp, sh)
			a.NeonUshrD(dst, dst, sh)
			a.NeonXtnSfromD(vTmp, vTmp)
			a.NeonXtn2SfromD(vTmp, dst)
			a.NeonOrr16b(dst, vTmp, vTmp)
		case nmOpSmulh:
			sh := uint8(32 + op.imm64)
			a.NeonSmullDfromS(vTmp, r0, r1)
			a.NeonSmull2DfromS(dst, r0, r1)
			a.NeonSshrD(vTmp, vTmp, sh)
			a.NeonSshrD(dst, dst, sh)
			a.NeonXtnSfromD(vTmp, vTmp)
			a.NeonXtn2SfromD(vTmp, dst)
			a.NeonOrr16b(dst, vTmp, vTmp)
		case nmOpMinS:
			a.NeonSminS(dst, r0, r1)
		case nmOpMaxS:
			a.NeonSmaxS(dst, r0, r1)
		case nmOpMinU:
			a.NeonUminS(dst, r0, r1)
		case nmOpMaxU:
			a.NeonUmaxS(dst, r0, r1)
		case nmOpCmpEq:
			a.NeonCmeqS(dst, r0, r1)
		case nmOpCmpEqz:
			a.NeonCmeqZero(dst, r0, 4)
		case nmOpCmpGtS:
			a.NeonCmgtS(dst, r0, r1)
		case nmOpCmpGeS:
			a.NeonCmgeS(dst, r0, r1)
		case nmOpCmpGtU:
			a.NeonCmhiS(dst, r0, r1)
		case nmOpCmpGeU:
			a.NeonCmhsS(dst, r0, r1)
		case nmOpBoolEq:
			a.NeonCmeqS(dst, r0, r1)
			a.NeonUshrS(dst, dst, 31)
		case nmOpBoolNe:
			a.NeonCmeqS(dst, r0, r1)
			a.NeonNot16b(dst, dst)
			a.NeonUshrS(dst, dst, 31)
		case nmOpBoolEqz:
			a.NeonCmeqZero(dst, r0, 4)
			a.NeonUshrS(dst, dst, 31)
		case nmOpBoolGtS:
			a.NeonCmgtS(dst, r0, r1)
			a.NeonUshrS(dst, dst, 31)
		case nmOpBoolGeS:
			a.NeonCmgeS(dst, r0, r1)
			a.NeonUshrS(dst, dst, 31)
		case nmOpBoolGtU:
			a.NeonCmhiS(dst, r0, r1)
			a.NeonUshrS(dst, dst, 31)
		case nmOpBoolGeU:
			a.NeonCmhsS(dst, r0, r1)
			a.NeonUshrS(dst, dst, 31)
		case nmOpSelect:
			a.NeonOrr16b(dst, r2, r2)
			a.NeonBsl16b(dst, r0, r1)
		case nmOpRamp:
			if dispAdd != 0 {
				a.NeonAddS(dst, rampRegs[op.imm64], rampStepReg)
			}
		case nmOpDelayShift:
			if dispAdd == 0 {
				a.NeonExt16b(dst, delayRegs[op.imm64], r0, 12)
			} else {
				a.NeonExt16b(dst, regs0[op.arg0], r0, 12)
			}
		}
	}

	emitStore := func(baseR Reg, disp int32, src Reg) {
		switch plan.elemSz {
		case 1:
			a.NeonXtnHfromS(vTmp, src)
			a.NeonXtnBfromH(vTmp, vTmp)
			br, d := vecAddr(baseR, disp, 4)
			a.StrS(br, d, vTmp)
		case 2:
			a.NeonXtnHfromS(vTmp, src)
			br, d := vecAddr(baseR, disp, 8)
			a.StrD(br, d, vTmp)
		default:
			br, d := vecAddr(baseR, disp, 16)
			a.StrQ(br, d, src)
		}
	}

	vecLoopOff := a.Len()
	for i, op := range plan.ops {
		if op.kind == nmOpConst || op.kind == nmOpInv {
			continue
		}
		if op.kind != nmOpRamp {
			var r0, r1, r2 Reg
			if op.arg0 >= 0 {
				r0 = regs0[op.arg0]
				if r0 == regNone {
					emitSplat(plan.ops[op.arg0], vRemat0)
					r0 = vRemat0
				}
			}
			if op.arg1 >= 0 {
				r1 = regs0[op.arg1]
				if r1 == regNone {
					if op.arg1 == op.arg0 {
						r1 = r0
					} else {
						emitSplat(plan.ops[op.arg1], vRemat1)
						r1 = vRemat1
					}
				}
			}
			if op.arg2 >= 0 {
				r2 = regs0[op.arg2]
			}
			emitOp(op, regs0[i], r0, r1, r2, 0)
		}
		if unroll == 2 {
			var r0b, r1b, r2b Reg
			if op.arg0 >= 0 {
				r0b = regs1[op.arg0]
				if r0b == regNone {
					emitSplat(plan.ops[op.arg0], vRemat0)
					r0b = vRemat0
				}
			}
			if op.arg1 >= 0 {
				r1b = regs1[op.arg1]
				if r1b == regNone {
					if op.arg1 == op.arg0 {
						r1b = r0b
					} else {
						emitSplat(plan.ops[op.arg1], vRemat1)
						r1b = vRemat1
					}
				}
			}
			if op.arg2 >= 0 {
				r2b = regs1[op.arg2]
			}
			emitOp(op, regs1[i], r0b, r1b, r2b, vecBytes)
		}
	}
	for si := 0; si < plan.nStores; si++ {
		st := plan.stores[si]
		bs := plan.bases[st.baseIdx]
		disp := int32(st.off - bs.minOff)
		s0 := regs0[st.valOp]
		if s0 == regNone {
			emitSplat(plan.ops[st.valOp], vRemat0)
			s0 = vRemat0
		}
		if unroll == 2 && (plan.elemSz == 1 || plan.elemSz == 2) {
			s1 := regs1[st.valOp]
			if s1 == regNone {
				s1 = s0
			}
			// Pack both 4-lane chunks into a single 8-lane vector store (STR D for 8B, STR Q for 16B).
			a.NeonXtnHfromS(vTmp, s0)
			a.NeonXtn2HfromS(vTmp, s1)
			if plan.elemSz == 1 {
				a.NeonXtnBfromH(vTmp, vTmp)
				br, d := vecAddr(baseRegs[st.baseIdx], disp, 8)
				a.StrD(br, d, vTmp)
			} else {
				br, d := vecAddr(baseRegs[st.baseIdx], disp, 16)
				a.StrQ(br, d, vTmp)
			}
		} else {
			emitStore(baseRegs[st.baseIdx], disp, s0)
			if unroll == 2 {
				s1 := regs1[st.valOp]
				if s1 == regNone {
					s1 = s0
				}
				emitStore(baseRegs[st.baseIdx], disp+vecBytes, s1)
			}
		}
	}

	for ai := 0; ai < plan.nAccs; ai++ {
		dOp := plan.accPhis[ai].deltaOp
		d0 := regs0[dOp]
		if d0 == regNone {
			emitSplat(plan.ops[dOp], vRemat0)
			d0 = vRemat0
		}
		a.NeonAddS(accRegs[ai], accRegs[ai], d0)
		if unroll == 2 {
			d1 := regs1[dOp]
			if d1 == regNone {
				d1 = d0
			}
			a.NeonAddS(accRegs[ai], accRegs[ai], d1)
		}
	}
	for di := 0; di < plan.nDelays; di++ {
		sOp := plan.delayPhis[di].srcOp
		var sr Reg
		if unroll == 2 {
			sr = regs1[sOp]
		} else {
			sr = regs0[sOp]
		}
		if sr == regNone {
			emitSplat(plan.ops[sOp], vRemat0)
			sr = vRemat0
		}
		a.NeonMov16b(delayRegs[di], sr)
	}

	for bi := 0; bi < plan.nBases; bi++ {
		a.AddImm64(baseRegs[bi], baseRegs[bi], chunkBytes)
	}
	for si := 0; si < plan.nStep; si++ {
		if rampRegs[si] != regNone {
			a.NeonAddS(rampRegs[si], rampRegs[si], rampStepReg)
			if unroll == 2 {
				a.NeonAddS(rampRegs[si], rampRegs[si], rampStepReg)
			}
		}
	}
	a.SubImm64(X17, X17, 1)
	cbnzAt := a.Cbnz64(X17)
	a.PatchBranch19(cbnzAt, vecLoopOff)

	for ai := 0; ai < plan.nAccs; ai++ {
		a.NeonAddvS(accRegs[ai], accRegs[ai])
		a.NeonUmovS(X16, accRegs[ai], 0)
		a.Add32(plan.accPhis[ai].reg, plan.accPhis[ai].reg, X16)
	}
	for di := 0; di < plan.nDelays; di++ {
		a.NeonUmovS(plan.delayPhis[di].reg, delayRegs[di], 3)
	}

	if nSavedGP > 0 {
		for si := ((nSavedGP - 1) / 2) * 2; si >= 0; si -= 2 {
			if si+1 < nSavedGP {
				a.LdpPost(savedGPs[si], savedGPs[si+1], SP, 16)
			} else {
				a.Load64(savedGPs[si], SP, 0)
				a.AddImm64(SP, SP, 16)
			}
		}
	}

	scalarOff := a.Len()
	for i := 0; i < nBail; i++ {
		a.PatchBranch19(bailPatches[i], scalarOff)
	}
	return scalarOff
}
