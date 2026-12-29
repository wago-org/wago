// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !(tinygo && wago_lean)

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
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
	stepPhis    [6]neonMapStepPhi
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
	id      uint16
	nextID  uint16
	step    uint32
	scaled  bool
	negStep bool
	is64    bool
	reg     Reg
}

type neonMapAccPhi struct {
	id          uint16
	nextID      uint16
	deltaID     uint16
	deltaOp     int
	reg         Reg
	typ         machineType
	isSub       bool
	nTerms      int
	extraDeltas [3]uint16
	extraOps    [3]int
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
	nmOpScvtfI32
	nmOpUcvtfI32
	nmOpScvtfI64
	nmOpUcvtfI64
	nmOpFcvtzs
	nmOpFcvtzu
	nmOpFloor
	nmOpCeil
	nmOpTrunc
	nmOpNearest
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
func (zColdNeon) isNeonMapLoop(f *irFunc, hdrID uint16) bool {
	_, ok := (zColdNeon{}).matchNeonMapLoop(f, hdrID)
	return ok
}

func (zColdNeon) matchNeonMapLoop(f *irFunc, hdrID uint16) (neonMapPlan, bool) {
	var plan neonMapPlan
	hdr := &f.Blocks[hdrID]
	if !hdr.IsLoopHdr || len(hdr.Preds) != 2 {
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

	if hdr.Term == irTermBranch && hdr.TermCond != railIRNoVal && (hdr.Succ0 == hdrID) != (hdr.Succ1 == hdrID) {
		condBlk = hdrID
		backPred = hdrID
		twoBlock = false
		backTrue = hdr.Succ0 == hdrID
		loopBlks[0] = hdrID
		nLoopBlks = 1
	} else if hdr.Term == irTermBranch && hdr.TermCond != railIRNoVal && hdr.Succ0 != railIRNoBlock && hdr.Succ0 != hdrID && hdr.Succ1 != railIRNoBlock && hdr.Succ1 != hdrID {
		cand := railIRNoBlock
		b0 := &f.Blocks[hdr.Succ0]
		if b0.Term == irTermJump && b0.Succ0 == hdrID && len(b0.Preds) == 1 && b0.Preds[0] == hdrID && len(b0.Phis) == 0 {
			cand = hdr.Succ0
			backTrue = true
		} else {
			b1 := &f.Blocks[hdr.Succ1]
			if b1.Term == irTermJump && b1.Succ0 == hdrID && len(b1.Preds) == 1 && b1.Preds[0] == hdrID && len(b1.Phis) == 0 {
				cand = hdr.Succ1
				backTrue = false
			}
		}
		if cand != railIRNoBlock {
			for _, nid := range hdr.Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && !nd.Op.IsConst() && nd.Op != irNop && !nd.Op.IsPure() {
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
		if hdr.Term == irTermJump && hdr.Succ0 != railIRNoBlock && hdr.Succ0 != hdrID {
			startNext = hdr.Succ0
		} else if hdr.Term == irTermBranch && hdr.TermCond != railIRNoVal && hdr.Succ0 != hdr.Succ1 {
			if isColdTrapBlk(hdr.Succ1) && hdr.Succ0 != railIRNoBlock && hdr.Succ0 != hdrID {
				rawGuards[0] = rawTrapGuard{condID: hdr.TermCond, safeOnTrue: true}
				nRawGuards = 1
				startNext = hdr.Succ0
			} else if isColdTrapBlk(hdr.Succ0) && hdr.Succ1 != railIRNoBlock && hdr.Succ1 != hdrID {
				rawGuards[0] = rawTrapGuard{condID: hdr.TermCond, safeOnTrue: false}
				nRawGuards = 1
				startNext = hdr.Succ1
			} else {
				tryTopChain := func(first uint16, bt bool) bool {
					if first == railIRNoBlock || first == hdrID {
						return false
					}
					for _, nid := range hdr.Nodes {
						nd := &f.Nodes[nid]
						if !nd.Dead && !nd.Op.IsConst() && nd.Op != irNop && !nd.Op.IsPure() {
							return false
						}
					}
					loopBlks[0] = hdrID
					nLoopBlks = 1
					nRawGuards = 0
					prev := hdrID
					cur := first
					for nLoopBlks < len(loopBlks) {
						cb := &f.Blocks[cur]
						if cb.IsLoopHdr || len(cb.Preds) != 1 || cb.Preds[0] != prev || len(cb.Phis) != 0 {
							return false
						}
						loopBlks[nLoopBlks] = cur
						nLoopBlks++
						if cb.Term == irTermJump {
							if cb.Succ0 == hdrID {
								condBlk, backPred, twoBlock, backTrue = hdrID, cur, true, bt
								return true
							}
							if cb.Succ0 == railIRNoBlock || cb.Succ0 == cur {
								return false
							}
							prev = cur
							cur = cb.Succ0
						} else if cb.Term == irTermBranch && cb.TermCond != railIRNoVal && cb.Succ0 != cb.Succ1 && nRawGuards < len(rawGuards) {
							if isColdTrapBlk(cb.Succ1) && cb.Succ0 != railIRNoBlock {
								rawGuards[nRawGuards] = rawTrapGuard{condID: cb.TermCond, safeOnTrue: true}
								nRawGuards++
								if cb.Succ0 == hdrID {
									condBlk, backPred, twoBlock, backTrue = hdrID, cur, true, bt
									return true
								}
								prev = cur
								cur = cb.Succ0
							} else if isColdTrapBlk(cb.Succ0) && cb.Succ1 != railIRNoBlock {
								rawGuards[nRawGuards] = rawTrapGuard{condID: cb.TermCond, safeOnTrue: false}
								nRawGuards++
								if cb.Succ1 == hdrID {
									condBlk, backPred, twoBlock, backTrue = hdrID, cur, true, bt
									return true
								}
								prev = cur
								cur = cb.Succ1
							} else {
								return false
							}
						} else {
							return false
						}
					}
					return false
				}
				if !tryTopChain(hdr.Succ0, true) {
					nLoopBlks = 0
					nRawGuards = 0
					if !tryTopChain(hdr.Succ1, false) {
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
				cb := &f.Blocks[cur]
				if cb.IsLoopHdr || len(cb.Preds) != 1 || cb.Preds[0] != prev || len(cb.Phis) != 0 {
					break
				}
				loopBlks[nLoopBlks] = cur
				nLoopBlks++
				if cb.Term == irTermBranch && cb.TermCond != railIRNoVal && (cb.Succ0 == hdrID) != (cb.Succ1 == hdrID) {
					condBlk, backPred, twoBlock, backTrue = cur, cur, false, cb.Succ0 == hdrID
					okChain = true
					break
				}
				if cb.Term == irTermJump && cb.Succ0 != railIRNoBlock && cb.Succ0 != cur && cb.Succ0 != hdrID {
					prev = cur
					cur = cb.Succ0
					continue
				}
				if cb.Term == irTermBranch && cb.TermCond != railIRNoVal && cb.Succ0 != cb.Succ1 && nRawGuards < len(rawGuards) {
					if isColdTrapBlk(cb.Succ1) && cb.Succ0 != railIRNoBlock && cb.Succ0 != hdrID {
						rawGuards[nRawGuards] = rawTrapGuard{condID: cb.TermCond, safeOnTrue: true}
						nRawGuards++
						prev = cur
						cur = cb.Succ0
						continue
					}
					if isColdTrapBlk(cb.Succ0) && cb.Succ1 != railIRNoBlock && cb.Succ1 != hdrID {
						rawGuards[nRawGuards] = rawTrapGuard{condID: cb.TermCond, safeOnTrue: false}
						nRawGuards++
						prev = cur
						cur = cb.Succ1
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
		totalNodes += len(f.Blocks[loopBlks[i]].Nodes)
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
	for _, pnid := range hdr.Phis {
		pnd := &f.Nodes[pnid]
		if pnd.Dead || pnd.Op != irPhi {
			continue
		}
		pd := &f.Phis[pnd.Arg0]
		if pd.InCount != 2 {
			return plan, false
		}
		var bv uint16 = railIRNoVal
		for k := uint16(0); k < pd.InCount; k++ {
			if f.PhiInputs[pd.InStart+uint32(k)].Pred == backPred {
				bv = f.PhiInputs[pd.InStart+uint32(k)].Val
			}
		}
		if bv == pnid {
			continue
		}
		if (pnd.Typ != t2.MtI32 && pnd.Typ != t2.MtI64 && pnd.Typ != t2.MtF32 && pnd.Typ != t2.MtF64) || bv == railIRNoVal || int(bv) >= len(f.Nodes) {
			return plan, false
		}
		bn := &f.Nodes[bv]
		if bn.Dead || !inLoop(bn.Block) {
			return plan, false
		}
		var st uint32
		var negStep bool
		is64Step := false
		if pnd.Typ == t2.MtI32 && bn.Op == irI32Add {
			if bn.Arg0 == pnid && f.Nodes[bn.Arg1].Op == irConstI32 {
				c := int32(f.Nodes[bn.Arg1].Imm64)
				if c > 0 {
					st = uint32(c)
				} else if c < 0 && -c <= 64 {
					st = uint32(-c)
					negStep = true
				}
			} else if bn.Arg1 == pnid && f.Nodes[bn.Arg0].Op == irConstI32 {
				c := int32(f.Nodes[bn.Arg0].Imm64)
				if c > 0 {
					st = uint32(c)
				} else if c < 0 && -c <= 64 {
					st = uint32(-c)
					negStep = true
				}
			}
		} else if pnd.Typ == t2.MtI32 && bn.Op == irI32Sub && bn.Arg0 == pnid && f.Nodes[bn.Arg1].Op == irConstI32 {
			c := int32(f.Nodes[bn.Arg1].Imm64)
			if c > 0 && c <= 64 {
				st = uint32(c)
				negStep = true
			}
		} else if pnd.Typ == t2.MtI64 && bn.Op == irI64Add {
			if bn.Arg0 == pnid && f.Nodes[bn.Arg1].Op == irConstI64 {
				c := int64(f.Nodes[bn.Arg1].Imm64)
				if c > 0 && c <= 64 {
					st, is64Step = uint32(c), true
				} else if c < 0 && -c <= 64 {
					st, negStep, is64Step = uint32(-c), true, true
				}
			} else if bn.Arg1 == pnid && f.Nodes[bn.Arg0].Op == irConstI64 {
				c := int64(f.Nodes[bn.Arg0].Imm64)
				if c > 0 && c <= 64 {
					st, is64Step = uint32(c), true
				} else if c < 0 && -c <= 64 {
					st, negStep, is64Step = uint32(-c), true, true
				}
			}
		} else if pnd.Typ == t2.MtI64 && bn.Op == irI64Sub && bn.Arg0 == pnid && f.Nodes[bn.Arg1].Op == irConstI64 {
			c := int64(f.Nodes[bn.Arg1].Imm64)
			if c > 0 && c <= 64 {
				st, negStep, is64Step = uint32(c), true, true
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
		if plan.nStep >= len(plan.stepPhis) {
			return plan, false
		}
		plan.stepPhis[plan.nStep] = neonMapStepPhi{id: pnid, nextID: bv, step: st, negStep: negStep, is64: is64Step, reg: Reg(pnd.PhysReg)}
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
			if depth > 24 || nid == railIRNoVal || int(nid) >= len(f.Nodes) {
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
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() || !inLoop(nd.Block) || isStepPhiID(nid) {
				return false
			}
			if nd.Op == irPhi {
				return true
			}
			args, nA, extra := f.NodeArgs(nd)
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
			cTyp := f.Nodes[candPhiIDs[ci]].Typ
			nSeen = 0
			if !cTyp.IsFloat() && !reachesCandPhi(candBackIDs[ci], 0) {
				if plan.nDelays >= len(plan.delayPhis) {
					return plan, false
				}
				plan.delayPhis[plan.nDelays] = neonMapDelayPhi{
					id:    candPhiIDs[ci],
					srcID: candBackIDs[ci],
					srcOp: -1,
					reg:   Reg(f.Nodes[candPhiIDs[ci]].PhysReg),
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
					reg:     Reg(f.Nodes[candPhiIDs[ci]].PhysReg),
					typ:     machineType(cTyp),
					nTerms:  1,
				}
				plan.nAccs++
			}
		}
		// Validate each accumulator Phi is an exact additive recurrence `acc + delta`
		// (mod 2^32 for i32, or exact left-to-right IEEE-754 chain for f32/f64).
		for ai := 0; ai < plan.nAccs; ai++ {
			accID := plan.accPhis[ai].id
			accTyp := plan.accPhis[ai].typ
			if accTyp.isFloat() {
				addOp, subOp := irF32Add, irF32Sub
				if accTyp == mtF64 {
					addOp, subOp = irF64Add, irF64Sub
				}
				var termsRev [4]uint16
				nTerms := 0
				cur := plan.accPhis[ai].nextID
				var chainSub bool
				for nTerms < 4 && cur != accID {
					if cur == railIRNoVal || int(cur) >= len(f.Nodes) {
						return plan, false
					}
					cn := &f.Nodes[cur]
					if cn.Dead || !inLoop(cn.Block) {
						return plan, false
					}
					if cn.Op == irCopy && cn.Arg0 != railIRNoVal {
						cur = cn.Arg0
						continue
					}
					if cn.Op != addOp && cn.Op != subOp {
						return plan, false
					}
					isSub := cn.Op == subOp
					if nTerms == 0 {
						chainSub = isSub
					} else if chainSub != isSub {
						return plan, false
					}
					nSeen = 0
					r0 := reachesCandPhi(cn.Arg0, 0)
					nSeen = 0
					r1 := reachesCandPhi(cn.Arg1, 0)
					if isSub {
						if !r0 || r1 {
							return plan, false
						}
						termsRev[nTerms] = cn.Arg1
						cur = cn.Arg0
					} else if r0 && !r1 {
						termsRev[nTerms] = cn.Arg1
						cur = cn.Arg0
					} else if r1 && !r0 {
						termsRev[nTerms] = cn.Arg0
						cur = cn.Arg1
					} else {
						return plan, false
					}
					nTerms++
				}
				if cur != accID || (nTerms != 1 && nTerms != 2 && nTerms != 4) {
					return plan, false
				}
				plan.accPhis[ai].isSub = chainSub
				plan.accPhis[ai].nTerms = nTerms
				plan.accPhis[ai].deltaID = termsRev[nTerms-1]
				for k := 1; k < nTerms; k++ {
					plan.accPhis[ai].extraDeltas[k-1] = termsRev[nTerms-1-k]
				}
				continue
			}
			var checkAccLinear func(nid uint16, depth int) (usesAcc bool, ok bool)
			checkAccLinear = func(nid uint16, depth int) (bool, bool) {
				if depth > 24 || nid == railIRNoVal || int(nid) >= len(f.Nodes) {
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
				nd := &f.Nodes[nid]
				if nd.Dead {
					return false, false
				}
				if nd.Op.IsConst() || !inLoop(nd.Block) || isStepPhiID(nid) {
					return false, true
				}
				for di := 0; di < plan.nDelays; di++ {
					if nid == plan.delayPhis[di].id {
						return false, true
					}
				}
				if nd.Op == irCopy && nd.Arg0 != railIRNoVal {
					return checkAccLinear(nd.Arg0, depth+1)
				}
				if nd.Op == irLoad {
					return false, true
				}
				switch nd.Op {
				case irI32Add:
					if accTyp != mtI32 {
						return false, false
					}
					u0, ok0 := checkAccLinear(nd.Arg0, depth+1)
					u1, ok1 := checkAccLinear(nd.Arg1, depth+1)
					return u0 || u1, ok0 && ok1 && !(u0 && u1)
				case irI32Sub:
					if accTyp != mtI32 {
						return false, false
					}
					u0, ok0 := checkAccLinear(nd.Arg0, depth+1)
					u1, ok1 := checkAccLinear(nd.Arg1, depth+1)
					return u0, ok0 && ok1 && !u1
				case irI64Add:
					if accTyp != mtI64 {
						return false, false
					}
					u0, ok0 := checkAccLinear(nd.Arg0, depth+1)
					u1, ok1 := checkAccLinear(nd.Arg1, depth+1)
					return u0 || u1, ok0 && ok1 && !(u0 && u1)
				case irI64Sub:
					if accTyp != mtI64 {
						return false, false
					}
					u0, ok0 := checkAccLinear(nd.Arg0, depth+1)
					u1, ok1 := checkAccLinear(nd.Arg1, depth+1)
					return u0, ok0 && ok1 && !u1
				case irSelect:
					u0, ok0 := checkAccLinear(nd.Arg0, depth+1)
					u1, ok1 := checkAccLinear(nd.Arg1, depth+1)
					u2, ok2 := checkAccLinear(nd.Arg2, depth+1)
					return u0, ok0 && ok1 && ok2 && !u2 && u0 == u1
				case irPhi:
					return false, false
				default:
					args, nA, extra := f.NodeArgs(nd)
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
			if an := &f.Nodes[plan.accPhis[ai].deltaID]; (accTyp == mtI32 && an.Op == irI32Add) || (accTyp == mtI64 && an.Op == irI64Add) {
				if an.Arg0 == accID && an.Arg1 != railIRNoVal && an.Arg1 != accID {
					if u1, ok1 := checkAccLinear(an.Arg1, 0); ok1 && !u1 {
						plan.accPhis[ai].deltaID = an.Arg1
					}
				} else if an.Arg1 == accID && an.Arg0 != railIRNoVal && an.Arg0 != accID {
					if u0, ok0 := checkAccLinear(an.Arg0, 0); ok0 && !u0 {
						plan.accPhis[ai].deltaID = an.Arg0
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
		return v != railIRNoVal && int(v) < len(f.Nodes) && (f.Nodes[v].Op.IsConst() || !inLoop(f.Nodes[v].Block))
	}
	condBlkPtr := &f.Blocks[condBlk]
	condNd := &f.Nodes[condBlkPtr.TermCond]
	if condNd.Dead {
		return plan, false
	}
	plan.condPhi = -1
	plan.limNode = railIRNoVal
	normCmpOp := func(op irOp) (irOp, bool) {
		switch op {
		case irI32Ne, irI64Ne:
			return irI32Ne, op == irI64Ne
		case irI32Eq, irI64Eq:
			return irI32Eq, op == irI64Eq
		case irI32Eqz, irI64Eqz:
			return irI32Eqz, op == irI64Eqz
		case irI32LtU, irI64LtU:
			return irI32LtU, op == irI64LtU
		case irI32LtS, irI64LtS:
			return irI32LtS, op == irI64LtS
		case irI32GtU, irI64GtU:
			return irI32GtU, op == irI64GtU
		case irI32GtS, irI64GtS:
			return irI32GtS, op == irI64GtS
		case irI32GeU, irI64GeU:
			return irI32GeU, op == irI64GeU
		case irI32GeS, irI64GeS:
			return irI32GeS, op == irI64GeS
		case irI32LeU, irI64LeU:
			return irI32LeU, op == irI64LeU
		case irI32LeS, irI64LeS:
			return irI32LeS, op == irI64LeS
		}
		return 0, false
	}
	normOp, cmpIs64 := normCmpOp(condNd.Op)
	if backTrue {
		if idx := findStepByTest(condBlkPtr.TermCond); idx >= 0 && !plan.stepPhis[idx].is64 {
			plan.condPhi = idx
			plan.cmpOp = irI32Ne
			plan.limNode = railIRNoVal // != 0
		} else if normOp == irI32Ne {
			if idx := findStepByTest(condNd.Arg0); idx >= 0 && plan.stepPhis[idx].is64 == cmpIs64 && isLimInv(condNd.Arg1) {
				plan.condPhi = idx
				plan.cmpOp = irI32Ne
				plan.limNode = condNd.Arg1
			} else if idx := findStepByTest(condNd.Arg1); idx >= 0 && plan.stepPhis[idx].is64 == cmpIs64 && isLimInv(condNd.Arg0) {
				plan.condPhi = idx
				plan.cmpOp = irI32Ne
				plan.limNode = condNd.Arg0
			}
		} else if normOp == irI32LtU || normOp == irI32LtS {
			if idx := findStepByTest(condNd.Arg0); idx >= 0 && plan.stepPhis[idx].is64 == cmpIs64 && !plan.stepPhis[idx].negStep && isLimInv(condNd.Arg1) {
				plan.condPhi = idx
				plan.cmpOp = normOp
				plan.limNode = condNd.Arg1
			} else if idx := findStepByTest(condNd.Arg1); idx >= 0 && plan.stepPhis[idx].is64 == cmpIs64 && plan.stepPhis[idx].negStep && isLimInv(condNd.Arg0) {
				plan.condPhi = idx
				if normOp == irI32LtU {
					plan.cmpOp = irI32GtU
				} else {
					plan.cmpOp = irI32GtS
				}
				plan.limNode = condNd.Arg0
			}
		} else if normOp == irI32GtU || normOp == irI32GtS {
			if idx := findStepByTest(condNd.Arg1); idx >= 0 && plan.stepPhis[idx].is64 == cmpIs64 && !plan.stepPhis[idx].negStep && isLimInv(condNd.Arg0) {
				plan.condPhi = idx
				if normOp == irI32GtU {
					plan.cmpOp = irI32LtU
				} else {
					plan.cmpOp = irI32LtS
				}
				plan.limNode = condNd.Arg0
			} else if idx := findStepByTest(condNd.Arg0); idx >= 0 && plan.stepPhis[idx].is64 == cmpIs64 && plan.stepPhis[idx].negStep && isLimInv(condNd.Arg1) {
				plan.condPhi = idx
				plan.cmpOp = normOp
				plan.limNode = condNd.Arg1
			}
		}
	} else {
		if normOp == irI32Eqz {
			if idx := findStepByTest(condNd.Arg0); idx >= 0 && plan.stepPhis[idx].is64 == cmpIs64 {
				plan.condPhi = idx
				plan.cmpOp = irI32Ne
				plan.limNode = railIRNoVal
			}
		} else if normOp == irI32Eq {
			if idx := findStepByTest(condNd.Arg0); idx >= 0 && plan.stepPhis[idx].is64 == cmpIs64 && isLimInv(condNd.Arg1) {
				plan.condPhi = idx
				plan.cmpOp = irI32Ne
				plan.limNode = condNd.Arg1
			} else if idx := findStepByTest(condNd.Arg1); idx >= 0 && plan.stepPhis[idx].is64 == cmpIs64 && isLimInv(condNd.Arg0) {
				plan.condPhi = idx
				plan.cmpOp = irI32Ne
				plan.limNode = condNd.Arg0
			}
		} else if normOp == irI32GeU || normOp == irI32GeS {
			if idx := findStepByTest(condNd.Arg0); idx >= 0 && plan.stepPhis[idx].is64 == cmpIs64 && !plan.stepPhis[idx].negStep && isLimInv(condNd.Arg1) {
				plan.condPhi = idx
				if normOp == irI32GeU {
					plan.cmpOp = irI32LtU
				} else {
					plan.cmpOp = irI32LtS
				}
				plan.limNode = condNd.Arg1
			} else if idx := findStepByTest(condNd.Arg1); idx >= 0 && plan.stepPhis[idx].is64 == cmpIs64 && plan.stepPhis[idx].negStep && isLimInv(condNd.Arg0) {
				plan.condPhi = idx
				if normOp == irI32GeU {
					plan.cmpOp = irI32GtU
				} else {
					plan.cmpOp = irI32GtS
				}
				plan.limNode = condNd.Arg0
			}
		} else if normOp == irI32LeU || normOp == irI32LeS {
			if idx := findStepByTest(condNd.Arg0); idx >= 0 && plan.stepPhis[idx].is64 == cmpIs64 && plan.stepPhis[idx].negStep && isLimInv(condNd.Arg1) {
				plan.condPhi = idx
				if normOp == irI32LeU {
					plan.cmpOp = irI32GtU
				} else {
					plan.cmpOp = irI32GtS
				}
				plan.limNode = condNd.Arg1
			}
		}
	}
	if plan.condPhi < 0 {
		return plan, false
	}
	isPow2Step := func(st uint32) bool {
		return st == 1 || st == 2 || st == 4 || st == 8 || st == 16 || st == 32
	}
	if !isPow2Step(plan.stepPhis[plan.condPhi].step) {
		return plan, false
	}

	// Validate cold trap-exit bounds checks (if any).
	if f.MemAddr64 && nRawGuards > 0 {
		return plan, false
	}
	for gi := 0; gi < nRawGuards; gi++ {
		tg, okG := (zColdNeon{}).matchNeonTrapGuard(f, rawGuards[gi].condID, rawGuards[gi].safeOnTrue, func(v uint16) int8 {
			for si := 0; si < plan.nStep; si++ {
				if v == plan.stepPhis[si].id && !plan.stepPhis[si].negStep && !plan.stepPhis[si].is64 {
					return int8(si)
				}
			}
			return -1
		}, inLoop)
		if !okG || !isPow2Step(plan.stepPhis[tg.ivIdx].step) {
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
		for _, nid := range f.Blocks[loopBlks[bi]].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			seqCur++
			if nd.Op == irStore {
				if nodeSeq == nil {
					nodeSeq = make(map[uint16]int, 16)
				}
				nodeSeq[nid] = seqCur
				if nStores >= len(storeNodes) {
					return plan, false
				}
				sk := nd.Sub &^ irMemFlagMask
				var et machineType
				var es uint32
				switch sk {
				case irMemF64:
					et, es = mtF64, 8
				case irMemI64:
					et, es = mtI64, 8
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
			if nd.Op == irLoad {
				if nodeSeq == nil {
					nodeSeq = make(map[uint16]int, 16)
				}
				nodeSeq[nid] = seqCur
				continue
			}
			if !nd.Op.IsPure() {
				return plan, false
			}
		}
	}
	if nStores == 0 {
		if plan.nAccs == 0 {
			return plan, false
		}
		accTyp := plan.accPhis[0].typ
		for ai := 1; ai < plan.nAccs; ai++ {
			if plan.accPhis[ai].typ != accTyp || plan.accPhis[ai].nTerms != plan.accPhis[0].nTerms {
				return plan, false
			}
		}
		plan.elemTyp = accTyp
		if accTyp == mtF64 || accTyp == mtI64 {
			plan.elemSz = 8
			plan.lanes = 2
		} else {
			plan.elemSz = 4
			plan.lanes = 4
		}
	}
	if plan.nDelays > 0 && (plan.elemTyp != mtI32 || plan.elemSz != 4) {
		return plan, false
	}
	for ai := 0; ai < plan.nAccs; ai++ {
		if plan.accPhis[ai].typ != plan.elemTyp || (plan.elemTyp == mtI32 && plan.elemSz != 4) {
			return plan, false
		}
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
	if (nStores == 2 || nStores == 4) && plan.nAccs == 0 && plan.nDelays == 0 &&
		(plan.lanes%uint32(nStores) == 0 || (plan.elemTyp == mtF64 && nStores == 4)) && matchStepSet(uint32(nStores)) {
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
	} else if nStores == 0 && plan.nAccs > 0 && plan.nDelays == 0 && plan.accPhis[0].nTerms > 1 {
		u := uint32(plan.accPhis[0].nTerms)
		if (plan.lanes%u == 0 || (plan.elemTyp == mtF64 && u == 4)) && matchStepSet(u) {
			plan.preUnroll = u
		} else {
			return plan, false
		}
	} else if plan.nAccs > 0 && plan.accPhis[0].nTerms > 1 {
		return plan, false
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
			if plan.stepPhis[i].id == v && !plan.stepPhis[i].negStep {
				return i
			}
		}
		return -1
	}
	var matchAddrExpr func(v uint16, depth int) (stepIdx int, invNode uint16, constOff int64, ok bool)
	matchAddrExpr = func(v uint16, depth int) (int, uint16, int64, bool) {
		if depth > 6 || v == railIRNoVal || int(v) >= len(f.Nodes) {
			return -1, railIRNoVal, 0, false
		}
		nd := &f.Nodes[v]
		if nd.Dead {
			return -1, railIRNoVal, 0, false
		}
		if nd.Op == irHostBase {
			return matchAddrExpr(nd.Arg0, depth+1)
		}
		if nd.Op == irCopy {
			if inLoop(nd.Block) || (nd.Arg0 != railIRNoVal && f.Nodes[nd.Arg0].Op.IsConst()) {
				return matchAddrExpr(nd.Arg0, depth+1)
			}
			return -1, v, 0, true
		}
		if f.MemAddr64 {
			if nd.Op == irI64ExtendI32U && nd.Arg0 != railIRNoVal {
				if si := findStepPhi(nd.Arg0); si >= 0 && !plan.stepPhis[si].is64 && !plan.stepPhis[si].scaled {
					return si, railIRNoVal, 0, true
				}
			}
			if si := findStepPhi(v); si >= 0 && plan.stepPhis[si].is64 && !plan.stepPhis[si].scaled {
				return si, railIRNoVal, 0, true
			}
			if nd.Op == irI64Shl && nd.Arg1 != railIRNoVal && f.Nodes[nd.Arg1].Op == irConstI64 && (uint32(f.Nodes[nd.Arg1].Imm64)&63) == wantShift {
				a0 := nd.Arg0
				if a0 != railIRNoVal && f.Nodes[a0].Op == irI64ExtendI32U {
					a0 = f.Nodes[a0].Arg0
				}
				if si := findStepPhi(a0); si >= 0 && plan.stepPhis[si].scaled {
					return si, railIRNoVal, 0, true
				}
			}
			if nd.Op == irI64Add && nd.Arg0 != railIRNoVal && nd.Arg1 != railIRNoVal {
				if f.Nodes[nd.Arg1].Op == irConstI64 {
					c := int64(f.Nodes[nd.Arg1].Imm64)
					if c >= -0x40000000 && c <= 0x40000000 {
						if si, inv, off, ok := matchAddrExpr(nd.Arg0, depth+1); ok {
							return si, inv, off + c, true
						}
					}
				}
				if f.Nodes[nd.Arg0].Op == irConstI64 {
					c := int64(f.Nodes[nd.Arg0].Imm64)
					if c >= -0x40000000 && c <= 0x40000000 {
						if si, inv, off, ok := matchAddrExpr(nd.Arg1, depth+1); ok {
							return si, inv, off + c, true
						}
					}
				}
				if !inLoop(f.Nodes[nd.Arg1].Block) && !f.Nodes[nd.Arg1].Op.IsConst() && f.Nodes[nd.Arg1].Typ == t2.MtI64 {
					if si, inv, off, ok := matchAddrExpr(nd.Arg0, depth+1); ok && inv == railIRNoVal {
						return si, nd.Arg1, off, true
					}
				}
				if !inLoop(f.Nodes[nd.Arg0].Block) && !f.Nodes[nd.Arg0].Op.IsConst() && f.Nodes[nd.Arg0].Typ == t2.MtI64 {
					if si, inv, off, ok := matchAddrExpr(nd.Arg1, depth+1); ok && inv == railIRNoVal {
						return si, nd.Arg0, off, true
					}
				}
			}
			if nd.Op == irI64Sub && nd.Arg0 != railIRNoVal && nd.Arg1 != railIRNoVal && f.Nodes[nd.Arg1].Op == irConstI64 {
				c := int64(f.Nodes[nd.Arg1].Imm64)
				if c >= -0x40000000 && c <= 0x40000000 {
					if si, inv, off, ok := matchAddrExpr(nd.Arg0, depth+1); ok {
						return si, inv, off - c, true
					}
				}
			}
			return -1, railIRNoVal, 0, false
		}
		if si := findStepPhi(v); si >= 0 && !plan.stepPhis[si].is64 && !plan.stepPhis[si].scaled {
			return si, railIRNoVal, 0, true
		}
		if nd.Op == irI32Shl && nd.Arg1 != railIRNoVal && f.Nodes[nd.Arg1].Op == irConstI32 && (uint32(f.Nodes[nd.Arg1].Imm64)&31) == wantShift {
			if si := findStepPhi(nd.Arg0); si >= 0 && !plan.stepPhis[si].is64 && plan.stepPhis[si].scaled {
				return si, railIRNoVal, 0, true
			}
		}
		if nd.Op == irI32Add && nd.Arg0 != railIRNoVal && nd.Arg1 != railIRNoVal {
			if f.Nodes[nd.Arg1].Op == irConstI32 {
				si, inv, off, ok := matchAddrExpr(nd.Arg0, depth+1)
				if ok {
					return si, inv, off + int64(int32(f.Nodes[nd.Arg1].Imm64)), true
				}
			}
			if f.Nodes[nd.Arg0].Op == irConstI32 {
				si, inv, off, ok := matchAddrExpr(nd.Arg1, depth+1)
				if ok {
					return si, inv, off + int64(int32(f.Nodes[nd.Arg0].Imm64)), true
				}
			}
			if !inLoop(f.Nodes[nd.Arg1].Block) && !f.Nodes[nd.Arg1].Op.IsConst() {
				si, inv, off, ok := matchAddrExpr(nd.Arg0, depth+1)
				if ok && inv == railIRNoVal {
					return si, nd.Arg1, off, true
				}
			}
			if !inLoop(f.Nodes[nd.Arg0].Block) && !f.Nodes[nd.Arg0].Op.IsConst() {
				si, inv, off, ok := matchAddrExpr(nd.Arg1, depth+1)
				if ok && inv == railIRNoVal {
					return si, nd.Arg0, off, true
				}
			}
		}
		if nd.Op == irI32Sub && nd.Arg0 != railIRNoVal && nd.Arg1 != railIRNoVal {
			if f.Nodes[nd.Arg1].Op == irConstI32 {
				si, inv, off, ok := matchAddrExpr(nd.Arg0, depth+1)
				if ok {
					return si, inv, off - int64(int32(f.Nodes[nd.Arg1].Imm64)), true
				}
			}
		}
		return -1, railIRNoVal, 0, false
	}

	getOrAddBase := func(stepIdx int, invNode uint16, off int64) (int, bool) {
		for i := 0; i < plan.nBases; i++ {
			if plan.bases[i].stepIdx == stepIdx && plan.bases[i].invNode == invNode {
				newMin := plan.bases[i].minOff
				if off < newMin {
					newMin = off
				}
				newMax := plan.bases[i].maxOff
				if off > newMax {
					newMax = off
				}
				// Only share a base pointer if all offsets stay within ARM64's 12-bit scaled Q-load/store displacement (<= 65520B).
				if newMax-newMin <= 65520 {
					plan.bases[i].minOff = newMin
					plan.bases[i].maxOff = newMax
					return i, true
				}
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
		isScaled := nd.Sub&irMemScaledIdxFlag != 0
		extraOff := int64(nd.Imm32)
		invFromArg2 := uint16(railIRNoVal)
		if nd.Sub&irMemConstBaseFlag != 0 {
			if nd.Arg2 == railIRNoVal || int(nd.Arg2) >= len(f.Nodes) {
				return -1, 0, false
			}
			a2 := &f.Nodes[nd.Arg2]
			if a2.Op == irHostConstBase {
				// irHostConstBase already folds the constant offset; nd.imm32 is unused.
				extraOff = int64(a2.Imm32)
			} else if a2.Op == irHostBase && !inLoop(a2.Block) {
				invFromArg2 = nd.Arg2
			} else {
				return -1, 0, false
			}
		}
		var si int
		var inv uint16
		var off int64
		if isScaled {
			if uint32(irMemSizeBytes(nd.Sub&^irMemFlagMask)) != plan.elemSz {
				return -1, 0, false
			}
			cur := nd.Arg0
			for hops := 0; hops < 4 && cur != railIRNoVal && f.Nodes[cur].Op == irCopy; hops++ {
				cur = f.Nodes[cur].Arg0
			}
			si = findStepPhi(cur)
			if si < 0 || !plan.stepPhis[si].scaled {
				return -1, 0, false
			}
			inv = invFromArg2
		} else {
			var okExpr bool
			si, inv, off, okExpr = matchAddrExpr(nd.Arg0, 0)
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

	var nodeToOpKeys [96]uint16
	var nodeToOpVals [96]int
	nodeToOpN := 0
	var nodeToOpOverflow map[uint16]int
	lookupNodeOp := func(k uint16) (int, bool) {
		for i := 0; i < nodeToOpN; i++ {
			if nodeToOpKeys[i] == k {
				return nodeToOpVals[i], true
			}
		}
		if nodeToOpOverflow != nil {
			v, ok := nodeToOpOverflow[k]
			return v, ok
		}
		return 0, false
	}
	setNodeOp := func(k uint16, v int) {
		for i := 0; i < nodeToOpN; i++ {
			if nodeToOpKeys[i] == k {
				nodeToOpVals[i] = v
				return
			}
		}
		if nodeToOpN < len(nodeToOpKeys) {
			nodeToOpKeys[nodeToOpN] = k
			nodeToOpVals[nodeToOpN] = v
			nodeToOpN++
			return
		}
		if nodeToOpOverflow == nil {
			nodeToOpOverflow = make(map[uint16]int, 16)
		}
		nodeToOpOverflow[k] = v
	}
	activeAccZero := uint16(railIRNoVal)
	var buildDAG func(v uint16, depth int) (int, bool)
	buildDAG = func(v uint16, depth int) (int, bool) {
		if v == railIRNoVal || int(v) >= len(f.Nodes) || depth > 24 {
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
		if idx, exists := lookupNodeOp(v); exists {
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
				setNodeOp(v, idx)
				return idx, true
			}
		}
		nd := &f.Nodes[v]
		if nd.Dead || machineType(nd.Typ) != plan.elemTyp {
			return -1, false
		}
		if nd.Op == irCopy {
			if inLoop(nd.Block) || (nd.Arg0 != railIRNoVal && f.Nodes[nd.Arg0].Op.IsConst()) {
				return buildDAG(nd.Arg0, depth+1)
			}
		}
		if activeAccZero != railIRNoVal && (nd.Op == irI32Add || nd.Op == irI64Add) {
			if nd.Arg0 == activeAccZero {
				return buildDAG(nd.Arg1, depth+1)
			}
			if nd.Arg1 == activeAccZero {
				return buildDAG(nd.Arg0, depth+1)
			}
		}
		if nd.Op.IsConst() {
			for i, op := range plan.ops {
				if op.kind == nmOpConst && op.imm64 == nd.Imm64 {
					setNodeOp(v, i)
					return i, true
				}
			}
			idx := len(plan.ops)
			plan.ops = append(plan.ops, neonMapOp{kind: nmOpConst, nodeID: v, imm64: nd.Imm64, arg0: -1, arg1: -1, arg2: -1})
			setNodeOp(v, idx)
			return idx, true
		}
		if plan.elemTyp == mtI32 && plan.preUnroll == 1 {
			if si := findStepPhi(v); si >= 0 && !plan.stepPhis[si].is64 {
				idx := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: nmOpRamp, nodeID: v, imm64: uint64(si), arg0: -1, arg1: -1, arg2: -1})
				setNodeOp(v, idx)
				return idx, true
			}
		}
		if !inLoop(nd.Block) {
			idx := len(plan.ops)
			plan.ops = append(plan.ops, neonMapOp{kind: nmOpInv, nodeID: v, arg0: -1, arg1: -1, arg2: -1})
			setNodeOp(v, idx)
			return idx, true
		}
		if nd.Op == irLoad {
			sk := nd.Sub &^ irMemFlagMask
			okLoad := false
			switch plan.elemSz {
			case 8:
				okLoad = (plan.elemTyp == mtF64 && sk == irMemF64) || (plan.elemTyp == mtI64 && sk == irMemI64)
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
			setNodeOp(v, idx)
			return idx, true
		}

		var kind neonMapOpKind
		var isUnary bool
		var imm uint64
		switch plan.elemTyp {
		case mtF64:
			switch nd.Op {
			case irF64Add:
				kind = nmOpAdd
			case irF64Sub:
				kind = nmOpSub
			case irF64Mul:
				kind = nmOpMul
			case irF64Div:
				kind = nmOpDiv
			case irF64Min:
				kind = nmOpMinS
			case irF64Max:
				kind = nmOpMaxS
			case irF64Neg:
				kind, isUnary = nmOpNeg, true
			case irF64Abs:
				kind, isUnary = nmOpAbs, true
			case irF64Sqrt:
				kind, isUnary = nmOpSqrt, true
			case irF64Floor:
				kind, isUnary = nmOpFloor, true
			case irF64Ceil:
				kind, isUnary = nmOpCeil, true
			case irF64Trunc:
				kind, isUnary = nmOpTrunc, true
			case irF64Nearest:
				kind, isUnary = nmOpNearest, true
			case irF64ConvertI32S, irF64ConvertI32U:
				if plan.preUnroll != 1 || nd.Arg0 == railIRNoVal || len(plan.ops) >= 79 {
					return -1, false
				}
				src := nd.Arg0
				for hops := 0; hops < 4 && src != railIRNoVal && f.Nodes[src].Op == irCopy && inLoop(f.Nodes[src].Block); hops++ {
					src = f.Nodes[src].Arg0
				}
				si := findStepPhi(src)
				if si < 0 || plan.stepPhis[si].is64 {
					return -1, false
				}
				rampOp, okR := lookupNodeOp(src)
				if !okR {
					rampOp = len(plan.ops)
					plan.ops = append(plan.ops, neonMapOp{kind: nmOpRamp, nodeID: src, imm64: uint64(si), arg0: -1, arg1: -1, arg2: -1})
					setNodeOp(src, rampOp)
				}
				ck := nmOpScvtfI32
				if nd.Op == irF64ConvertI32U {
					ck = nmOpUcvtfI32
				}
				idx := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: ck, nodeID: v, arg0: rampOp, arg1: -1, arg2: -1})
				setNodeOp(v, idx)
				return idx, true
			case irF64ConvertI64S, irF64ConvertI64U:
				if nd.Arg0 == railIRNoVal || len(plan.ops) >= 79 {
					return -1, false
				}
				src := nd.Arg0
				for hops := 0; hops < 4 && src != railIRNoVal && f.Nodes[src].Op == irCopy && inLoop(f.Nodes[src].Block); hops++ {
					src = f.Nodes[src].Arg0
				}
				sn := &f.Nodes[src]
				if sn.Dead || sn.Op != irLoad || !inLoop(sn.Block) || (sn.Sub&^irMemFlagMask) != irMemI64 {
					return -1, false
				}
				ldOp, okL := lookupNodeOp(src)
				if !okL {
					bi, off, ok := decomposeMemNode(sn)
					if !ok {
						return -1, false
					}
					ldOp = len(plan.ops)
					plan.ops = append(plan.ops, neonMapOp{kind: nmOpLoad, memKind: irMemI64, nodeID: src, baseIdx: bi, off: off, arg0: -1, arg1: -1, arg2: -1})
					setNodeOp(src, ldOp)
				}
				ck := nmOpScvtfI64
				if nd.Op == irF64ConvertI64U {
					ck = nmOpUcvtfI64
				}
				idx := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: ck, nodeID: v, arg0: ldOp, arg1: -1, arg2: -1})
				setNodeOp(v, idx)
				return idx, true
			case irSelect:
				if nd.Arg0 == railIRNoVal || nd.Arg1 == railIRNoVal || nd.Arg2 == railIRNoVal {
					return -1, false
				}
				cn := &f.Nodes[nd.Arg2]
				if cn.Dead || !inLoop(cn.Block) {
					return -1, false
				}
				var ck neonMapOpKind
				swapTF, swapCmp := false, false
				switch cn.Op {
				case irF64Eq:
					ck = nmOpCmpEq
				case irF64Ne:
					ck, swapTF = nmOpCmpEq, true
				case irF64Gt:
					ck = nmOpCmpGtS
				case irF64Ge:
					ck = nmOpCmpGeS
				case irF64Lt:
					ck, swapCmp = nmOpCmpGtS, true
				case irF64Le:
					ck, swapCmp = nmOpCmpGeS, true
				default:
					return -1, false
				}
				tOp, okT := buildDAG(nd.Arg0, depth+1)
				if !okT {
					return -1, false
				}
				fOp, okF := buildDAG(nd.Arg1, depth+1)
				if !okF {
					return -1, false
				}
				lhs, okL := buildDAG(cn.Arg0, depth+1)
				if !okL {
					return -1, false
				}
				rhs, okR := buildDAG(cn.Arg1, depth+1)
				if !okR || len(plan.ops) >= 79 {
					return -1, false
				}
				if swapCmp {
					lhs, rhs = rhs, lhs
				}
				maskOp := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: ck, nodeID: nd.Arg2, arg0: lhs, arg1: rhs, arg2: -1})
				if swapTF {
					tOp, fOp = fOp, tOp
				}
				idx := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: nmOpSelect, nodeID: v, arg0: tOp, arg1: fOp, arg2: maskOp})
				setNodeOp(v, idx)
				return idx, true
			default:
				return -1, false
			}
		case mtF32:
			switch nd.Op {
			case irF32Add:
				kind = nmOpAdd
			case irF32Sub:
				kind = nmOpSub
			case irF32Mul:
				kind = nmOpMul
			case irF32Div:
				kind = nmOpDiv
			case irF32Min:
				kind = nmOpMinS
			case irF32Max:
				kind = nmOpMaxS
			case irF32Neg:
				kind, isUnary = nmOpNeg, true
			case irF32Abs:
				kind, isUnary = nmOpAbs, true
			case irF32Sqrt:
				kind, isUnary = nmOpSqrt, true
			case irF32Floor:
				kind, isUnary = nmOpFloor, true
			case irF32Ceil:
				kind, isUnary = nmOpCeil, true
			case irF32Trunc:
				kind, isUnary = nmOpTrunc, true
			case irF32Nearest:
				kind, isUnary = nmOpNearest, true
			case irF32ConvertI32S, irF32ConvertI32U:
				if nd.Arg0 == railIRNoVal || len(plan.ops) >= 79 {
					return -1, false
				}
				src := nd.Arg0
				for hops := 0; hops < 4 && src != railIRNoVal && f.Nodes[src].Op == irCopy && inLoop(f.Nodes[src].Block); hops++ {
					src = f.Nodes[src].Arg0
				}
				var srcOp int
				if existing, okE := lookupNodeOp(src); okE {
					srcOp = existing
				} else if si := findStepPhi(src); si >= 0 && !plan.stepPhis[si].is64 && plan.preUnroll == 1 {
					srcOp = len(plan.ops)
					plan.ops = append(plan.ops, neonMapOp{kind: nmOpRamp, nodeID: src, imm64: uint64(si), arg0: -1, arg1: -1, arg2: -1})
					setNodeOp(src, srcOp)
				} else if sn := &f.Nodes[src]; !sn.Dead && sn.Op == irLoad && inLoop(sn.Block) && (sn.Sub&^irMemFlagMask) == irMemI32 {
					bi, off, ok := decomposeMemNode(sn)
					if !ok {
						return -1, false
					}
					srcOp = len(plan.ops)
					plan.ops = append(plan.ops, neonMapOp{kind: nmOpLoad, memKind: irMemI32, nodeID: src, baseIdx: bi, off: off, arg0: -1, arg1: -1, arg2: -1})
					setNodeOp(src, srcOp)
				} else {
					return -1, false
				}
				ck := nmOpScvtfI32
				if nd.Op == irF32ConvertI32U {
					ck = nmOpUcvtfI32
				}
				idx := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: ck, nodeID: v, arg0: srcOp, arg1: -1, arg2: -1})
				setNodeOp(v, idx)
				return idx, true
			case irSelect:
				if nd.Arg0 == railIRNoVal || nd.Arg1 == railIRNoVal || nd.Arg2 == railIRNoVal {
					return -1, false
				}
				cn := &f.Nodes[nd.Arg2]
				if cn.Dead || !inLoop(cn.Block) {
					return -1, false
				}
				var ck neonMapOpKind
				swapTF, swapCmp := false, false
				switch cn.Op {
				case irF32Eq:
					ck = nmOpCmpEq
				case irF32Ne:
					ck, swapTF = nmOpCmpEq, true
				case irF32Gt:
					ck = nmOpCmpGtS
				case irF32Ge:
					ck = nmOpCmpGeS
				case irF32Lt:
					ck, swapCmp = nmOpCmpGtS, true
				case irF32Le:
					ck, swapCmp = nmOpCmpGeS, true
				default:
					return -1, false
				}
				tOp, okT := buildDAG(nd.Arg0, depth+1)
				if !okT {
					return -1, false
				}
				fOp, okF := buildDAG(nd.Arg1, depth+1)
				if !okF {
					return -1, false
				}
				lhs, okL := buildDAG(cn.Arg0, depth+1)
				if !okL {
					return -1, false
				}
				rhs, okR := buildDAG(cn.Arg1, depth+1)
				if !okR || len(plan.ops) >= 79 {
					return -1, false
				}
				if swapCmp {
					lhs, rhs = rhs, lhs
				}
				maskOp := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: ck, nodeID: nd.Arg2, arg0: lhs, arg1: rhs, arg2: -1})
				if swapTF {
					tOp, fOp = fOp, tOp
				}
				idx := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: nmOpSelect, nodeID: v, arg0: tOp, arg1: fOp, arg2: maskOp})
				setNodeOp(v, idx)
				return idx, true
			default:
				return -1, false
			}
		case mtI64:
			switch nd.Op {
			case irI64Add:
				kind = nmOpAdd
			case irI64Sub:
				kind = nmOpSub
			case irI64And:
				kind = nmOpAnd
			case irI64Or:
				kind = nmOpOr
			case irI64Xor:
				kind = nmOpXor
			case irI64Shl:
				if nd.Arg1 == railIRNoVal || f.Nodes[nd.Arg1].Op != irConstI64 {
					return -1, false
				}
				kind, isUnary, imm = nmOpShlImm, true, f.Nodes[nd.Arg1].Imm64&63
			case irI64ShrU:
				if nd.Arg1 == railIRNoVal || f.Nodes[nd.Arg1].Op != irConstI64 {
					return -1, false
				}
				kind, isUnary, imm = nmOpShrUImm, true, f.Nodes[nd.Arg1].Imm64&63
			case irI64ShrS:
				if nd.Arg1 == railIRNoVal || f.Nodes[nd.Arg1].Op != irConstI64 {
					return -1, false
				}
				kind, isUnary, imm = nmOpShrSImm, true, f.Nodes[nd.Arg1].Imm64&63
			case irSelect:
				if nd.Arg0 == railIRNoVal || nd.Arg1 == railIRNoVal || nd.Arg2 == railIRNoVal {
					return -1, false
				}
				cn := &f.Nodes[nd.Arg2]
				if cn.Dead || !inLoop(cn.Block) {
					return -1, false
				}
				var ck neonMapOpKind
				swapTF, swapCmp := false, false
				switch cn.Op {
				case irI64Eq:
					ck = nmOpCmpEq
				case irI64Ne:
					ck, swapTF = nmOpCmpEq, true
				case irI64GtS:
					ck = nmOpCmpGtS
				case irI64GeS:
					ck = nmOpCmpGeS
				case irI64LtS:
					ck, swapCmp = nmOpCmpGtS, true
				case irI64LeS:
					ck, swapCmp = nmOpCmpGeS, true
				default:
					return -1, false
				}
				tOp, okT := buildDAG(nd.Arg0, depth+1)
				if !okT {
					return -1, false
				}
				fOp, okF := buildDAG(nd.Arg1, depth+1)
				if !okF {
					return -1, false
				}
				lhs, okL := buildDAG(cn.Arg0, depth+1)
				if !okL {
					return -1, false
				}
				rhs, okR := buildDAG(cn.Arg1, depth+1)
				if !okR || len(plan.ops) >= 79 {
					return -1, false
				}
				if swapCmp {
					lhs, rhs = rhs, lhs
				}
				maskOp := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: ck, nodeID: nd.Arg2, arg0: lhs, arg1: rhs, arg2: -1})
				if swapTF {
					tOp, fOp = fOp, tOp
				}
				idx := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: nmOpSelect, nodeID: v, arg0: tOp, arg1: fOp, arg2: maskOp})
				setNodeOp(v, idx)
				return idx, true
			default:
				return -1, false
			}
		case mtI32:
			switch nd.Op {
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
				if nd.Arg1 == railIRNoVal || f.Nodes[nd.Arg1].Op != irConstI32 {
					return -1, false
				}
				kind, isUnary, imm = nmOpShlImm, true, f.Nodes[nd.Arg1].Imm64&31
			case irI32ShrU:
				if nd.Arg1 == railIRNoVal || f.Nodes[nd.Arg1].Op != irConstI32 {
					return -1, false
				}
				kind, isUnary, imm = nmOpShrUImm, true, f.Nodes[nd.Arg1].Imm64&31
			case irI32ShrS:
				if nd.Arg1 == railIRNoVal || f.Nodes[nd.Arg1].Op != irConstI32 {
					return -1, false
				}
				kind, isUnary, imm = nmOpShrSImm, true, f.Nodes[nd.Arg1].Imm64&31
			case irI32Umulh:
				if nd.Sub >= 32 {
					return -1, false
				}
				kind, imm = nmOpUmulh, uint64(nd.Sub)
			case irI32Smulh:
				if nd.Sub >= 32 {
					return -1, false
				}
				kind, imm = nmOpSmulh, uint64(nd.Sub)
			case irI32TruncSatF32S, irI32TruncSatF32U:
				if plan.elemSz != 4 || nd.Arg0 == railIRNoVal || len(plan.ops) >= 79 {
					return -1, false
				}
				src := nd.Arg0
				for hops := 0; hops < 4 && src != railIRNoVal && f.Nodes[src].Op == irCopy && inLoop(f.Nodes[src].Block); hops++ {
					src = f.Nodes[src].Arg0
				}
				sn := &f.Nodes[src]
				if sn.Dead || sn.Op != irLoad || !inLoop(sn.Block) || (sn.Sub&^irMemFlagMask) != irMemF32 {
					return -1, false
				}
				ldOp, okL := lookupNodeOp(src)
				if !okL {
					bi, off, ok := decomposeMemNode(sn)
					if !ok {
						return -1, false
					}
					ldOp = len(plan.ops)
					plan.ops = append(plan.ops, neonMapOp{kind: nmOpLoad, memKind: irMemF32, nodeID: src, baseIdx: bi, off: off, arg0: -1, arg1: -1, arg2: -1})
					setNodeOp(src, ldOp)
				}
				ck := nmOpFcvtzs
				if nd.Op == irI32TruncSatF32U {
					ck = nmOpFcvtzu
				}
				idx := len(plan.ops)
				plan.ops = append(plan.ops, neonMapOp{kind: ck, nodeID: v, arg0: ldOp, arg1: -1, arg2: -1})
				setNodeOp(v, idx)
				return idx, true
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
				a0, ok0 := buildDAG(nd.Arg1, depth+1)
				if !ok0 {
					return -1, false
				}
				a1, ok1 := buildDAG(nd.Arg0, depth+1)
				if !ok1 || len(plan.ops) >= 80 {
					return -1, false
				}
				var bk neonMapOpKind
				switch nd.Op {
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
				setNodeOp(v, idx)
				return idx, true
			case irSelect:
				if nd.Arg0 == railIRNoVal || nd.Arg1 == railIRNoVal || nd.Arg2 == railIRNoVal {
					return -1, false
				}
				cn := &f.Nodes[nd.Arg2]
				if cn.Dead {
					return -1, false
				}
				if inLoop(cn.Block) && cn.Arg0 != railIRNoVal && cn.Arg1 != railIRNoVal {
					var mmKind neonMapOpKind
					if cn.Arg0 == nd.Arg0 && cn.Arg1 == nd.Arg1 {
						switch cn.Op {
						case irI32LtS, irI32LeS:
							mmKind = nmOpMinS
						case irI32GtS, irI32GeS:
							mmKind = nmOpMaxS
						case irI32LtU, irI32LeU:
							mmKind = nmOpMinU
						case irI32GtU, irI32GeU:
							mmKind = nmOpMaxU
						}
					} else if cn.Arg0 == nd.Arg1 && cn.Arg1 == nd.Arg0 {
						switch cn.Op {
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
				tOp, okT := buildDAG(nd.Arg0, depth+1)
				if !okT {
					return -1, false
				}
				fOp, okF := buildDAG(nd.Arg1, depth+1)
				if !okF {
					return -1, false
				}
				var maskOp int
				swapTF := false
				if inLoop(cn.Block) {
					switch cn.Op {
					case irI32Eq, irI32Ne, irI32GtS, irI32GeS, irI32LtS, irI32LeS, irI32GtU, irI32GeU, irI32LtU, irI32LeU:
						lhs, okL := buildDAG(cn.Arg0, depth+1)
						if !okL {
							return -1, false
						}
						rhs, okR := buildDAG(cn.Arg1, depth+1)
						if !okR {
							return -1, false
						}
						var ck neonMapOpKind
						switch cn.Op {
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
						plan.ops = append(plan.ops, neonMapOp{kind: ck, nodeID: nd.Arg2, arg0: lhs, arg1: rhs, arg2: -1})
					case irI32Eqz:
						c0, okC := buildDAG(cn.Arg0, depth+1)
						if !okC || len(plan.ops) >= 79 {
							return -1, false
						}
						maskOp = len(plan.ops)
						plan.ops = append(plan.ops, neonMapOp{kind: nmOpCmpEqz, nodeID: nd.Arg2, arg0: c0, arg1: -1, arg2: -1})
					default:
						c0, okC := buildDAG(nd.Arg2, depth+1)
						if !okC || len(plan.ops) >= 79 {
							return -1, false
						}
						maskOp = len(plan.ops)
						plan.ops = append(plan.ops, neonMapOp{kind: nmOpCmpEqz, nodeID: nd.Arg2, arg0: c0, arg1: -1, arg2: -1})
						swapTF = true
					}
				} else {
					c0, okC := buildDAG(nd.Arg2, depth+1)
					if !okC || len(plan.ops) >= 79 {
						return -1, false
					}
					maskOp = len(plan.ops)
					plan.ops = append(plan.ops, neonMapOp{kind: nmOpCmpEqz, nodeID: nd.Arg2, arg0: c0, arg1: -1, arg2: -1})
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
				setNodeOp(v, idx)
				return idx, true
			default:
				return -1, false
			}
		}

		a0, ok0 := buildDAG(nd.Arg0, depth+1)
		if !ok0 {
			return -1, false
		}
		a1 := -1
		if !isUnary {
			var ok1 bool
			a1, ok1 = buildDAG(nd.Arg1, depth+1)
			if !ok1 {
				return -1, false
			}
		}
		if len(plan.ops) >= 80 {
			return -1, false
		}
		idx := len(plan.ops)
		plan.ops = append(plan.ops, neonMapOp{kind: kind, nodeID: v, imm64: imm, arg0: a0, arg1: a1, arg2: -1})
		setNodeOp(v, idx)
		return idx, true
	}

	for i := 0; i < nStores; i++ {
		sn := &f.Nodes[storeNodes[i]]
		bi, off, ok := decomposeMemNode(sn)
		if !ok {
			return plan, false
		}
		valOp, okV := buildDAG(sn.Arg1, 0)
		if !okV {
			return plan, false
		}
		plan.stores[i] = neonMapStore{nodeID: storeNodes[i], baseIdx: bi, off: off, valOp: valOp}
	}
	plan.nStores = nStores
	for ai := 0; ai < plan.nAccs; ai++ {
		if !plan.accPhis[ai].typ.isFloat() {
			activeAccZero = plan.accPhis[ai].id
		}
		dOp, okD := buildDAG(plan.accPhis[ai].deltaID, 0)
		activeAccZero = railIRNoVal
		if !okD {
			return plan, false
		}
		plan.accPhis[ai].deltaOp = dOp
		for k := 1; k < plan.accPhis[ai].nTerms; k++ {
			eOp, okE := buildDAG(plan.accPhis[ai].extraDeltas[k-1], 0)
			if !okE {
				return plan, false
			}
			plan.accPhis[ai].extraOps[k-1] = eOp
		}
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
		for _, nid := range f.Blocks[loopBlks[bi]].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op != irLoad {
				continue
			}
			if _, used := lookupNodeOp(nid); used {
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
		if invJ == railIRNoVal || int(invJ) >= len(f.Nodes) {
			continue
		}
		jn := &f.Nodes[invJ]
		if jn.Dead || (jn.Op != irI32Add && jn.Op != irI32Sub) {
			continue
		}
		var baseInv uint16 = railIRNoVal
		var delta int64
		if jn.Op == irI32Add {
			if jn.Arg1 != railIRNoVal && f.Nodes[jn.Arg1].Op == irConstI32 {
				baseInv, delta = jn.Arg0, int64(int32(f.Nodes[jn.Arg1].Imm64))
			} else if jn.Arg0 != railIRNoVal && f.Nodes[jn.Arg0].Op == irConstI32 {
				baseInv, delta = jn.Arg1, int64(int32(f.Nodes[jn.Arg0].Imm64))
			}
		} else if jn.Arg1 != railIRNoVal && f.Nodes[jn.Arg1].Op == irConstI32 {
			baseInv, delta = jn.Arg0, -int64(int32(f.Nodes[jn.Arg1].Imm64))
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
		if nStores > 0 {
			st0 := plan.stores[0]
			for si := 1; si < nStores; si++ {
				stK := plan.stores[si]
				delta := int64(si) * int64(plan.elemSz)
				if stK.baseIdx != st0.baseIdx || stK.off != st0.off+delta || !opsMatchLane(st0.valOp, stK.valOp, delta) {
					return plan, false
				}
			}
		}
		for ai := 0; ai < plan.nAccs; ai++ {
			for k := 1; k < plan.accPhis[ai].nTerms; k++ {
				delta := int64(k) * int64(plan.elemSz)
				if !opsMatchLane(plan.accPhis[ai].deltaOp, plan.accPhis[ai].extraOps[k-1], delta) {
					return plan, false
				}
			}
		}
		// Compact plan.ops to lane 0's reachable subgraph and reset minOff/maxOff per base.
		remap := make([]int, len(plan.ops))
		for i := range remap {
			remap[i] = -1
		}
		newOps := make([]neonMapOp, 0, len(plan.ops)/int(plan.preUnroll)+2)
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
		if nStores > 0 {
			plan.stores[0].valOp = copyOp(plan.stores[0].valOp)
			plan.nStores = 1
		}
		for ai := 0; ai < plan.nAccs; ai++ {
			plan.accPhis[ai].deltaOp = copyOp(plan.accPhis[ai].deltaOp)
		}
		plan.ops = newOps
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
		if plan.nStores > 0 {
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
func (e *zColdEmitter) liveRegsAtLoopEntry(bid uint16) (usedGP, usedFP regMask) {
	b := &e.ir.Blocks[bid]
	bStart := b.StartPos
	usedGP = regMask(e.ir.UsedCSGP)
	usedFP = regMask(e.ir.UsedCSFP)
	for _, mg := range e.modGlobals {
		usedGP |= 1 << mg.reg
	}
	// For GP registers (and alt-home GP/FP registers), mark EVERY reg assigned
	// to any live node outside bid (or Phi of bid) as used — 100% immune to
	// outer-loop, remat, or alt-home liveness subtleties. When multi-base loops
	// need extra GP pointer regs, savedGPs below safely borrows and saves/restores
	// them around the NEON body.
	for i := range e.ir.Nodes {
		nd := &e.ir.Nodes[i]
		if nd.Dead {
			continue
		}
		if nd.Block != bid || nd.Op == irPhi {
			if nd.PhysReg != t2.RegNone && !irIsFPBank(nd.Typ) {
				usedGP |= 1 << nd.PhysReg
			}
			if ah := e.ir.AltHomeOf(uint16(i)); ah.Kind != irAltNone {
				if ah.Kind == irAltHi32 {
					usedGP |= 1 << ah.Reg
				} else {
					usedFP |= 1 << ah.Reg
				}
			}
		}
	}
	// Mark any live node's reg (and remat base reg / alt-home) cleanly.
	var markVal func(v uint16, depth int)
	markVal = func(v uint16, depth int) {
		if depth > 4 || v == railIRNoVal || int(v) >= len(e.ir.Nodes) {
			return
		}
		nd := &e.ir.Nodes[v]
		if nd.Dead {
			return
		}
		if nd.PhysReg != t2.RegNone {
			if irIsFPBank(nd.Typ) {
				usedFP |= 1 << nd.PhysReg
			} else {
				usedGP |= 1 << nd.PhysReg
			}
		} else if ah := e.ir.AltHomeOf(v); ah.Kind != irAltNone {
			if ah.Kind == irAltHi32 {
				usedGP |= 1 << ah.Reg
			} else {
				usedFP |= 1 << ah.Reg
			}
		} else if nd.Remat && nd.Arg0 != railIRNoVal {
			markVal(nd.Arg0, depth+1)
		}
	}
	// 1. All live Phis of bid itself and all live intervals overlapping bid.
	for _, pnid := range b.Phis {
		markVal(pnid, 0)
	}
	for idx := range e.ir.Intervals {
		iv := &e.ir.Intervals[idx]
		if iv.Start <= b.EndPos && iv.End >= bStart {
			markVal(iv.Val, 0)
		}
	}
	// 2. Find the outermost enclosing loop span [outerMinStart, outerMaxEnd]
	//    containing bid so values live across an enclosing outer loop backedge
	//    are always preserved.
	outerMinStart := bStart
	outerMaxEnd := b.EndPos
	if b.LoopDepth > 1 {
		for _, hid := range e.ir.RPO {
			hb := &e.ir.Blocks[hid]
			if !hb.IsLoopHdr || hb.LoopDepth >= b.LoopDepth || hb.StartPos >= bStart {
				continue
			}
			encloses := false
			maxBack := hb.EndPos
			for _, p := range hb.Preds {
				if int(p) < len(e.ir.Blocks) && e.ir.Blocks[p].EndPos >= bStart {
					encloses = true
					if e.ir.Blocks[p].EndPos > maxBack {
						maxBack = e.ir.Blocks[p].EndPos
					}
				}
			}
			if encloses {
				if hb.StartPos < outerMinStart {
					outerMinStart = hb.StartPos
				}
				if maxBack > outerMaxEnd {
					outerMaxEnd = maxBack
				}
			}
		}
	}
	checkUse := func(v uint16, usePos int32) {
		if v == railIRNoVal || int(v) >= len(e.ir.Nodes) {
			return
		}
		nd := &e.ir.Nodes[v]
		if nd.Dead || nd.PhysReg == t2.RegNone || nd.Block == bid {
			return
		}
		if (nd.Pos < bStart && usePos >= bStart) ||
			(nd.Pos >= bStart && usePos < bStart) ||
			(usePos >= outerMinStart && usePos <= outerMaxEnd) {
			markVal(v, 0)
		}
	}
	for _, obid := range e.ir.RPO {
		ob := &e.ir.Blocks[obid]
		if ob.TermCond != railIRNoVal {
			checkUse(ob.TermCond, ob.EndPos)
		}
		for _, pnid := range ob.Phis {
			pnd := &e.ir.Nodes[pnid]
			if pnd.Dead || pnd.Op != irPhi {
				continue
			}
			pd := &e.ir.Phis[pnd.Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				in := e.ir.PhiInputs[pd.InStart+uint32(k)]
				if int(in.Pred) < len(e.ir.Blocks) {
					checkUse(in.Val, e.ir.Blocks[in.Pred].EndPos)
				}
			}
		}
		for _, nid := range ob.Nodes {
			nd := &e.ir.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			args, nA, extra := e.ir.NodeArgs(nd)
			for i := 0; i < nA; i++ {
				checkUse(args[i], nd.Pos)
			}
			for _, av := range extra {
				checkUse(av, nd.Pos)
			}
		}
	}
	return usedGP, usedFP
}

// tryEmitNeonMapPreLoop emits a 128-bit NEON vector pre-loop (2x unrolled when
// enough free NEON Q registers are available, else 1x) for general elementwise
// f64/f32/i32 map/stencil loops. Always leaves >= 1 iteration for the scalar loop.
type zColdVecEmit struct{ *zColdEmitter }

func (e *zColdVecEmit) tryEmitNeonMapPreLoop(bid uint16) int {
	plan, ok := (zColdNeon{}).matchNeonMapLoop(e.ir, bid)
	if !ok {
		return -1
	}
	if (!e.f.guardMode || e.ir.MemAddr64) && plan.nTrapGuards > 0 {
		return -1
	}

	isBadGP := func(r Reg) bool {
		return r == regNone || r == X1 || r == X16 || r == X17 || r == linMemReg || r == SP || (e.f.memSizeReg != regNone && r == e.f.memSizeReg)
	}
	for i := 0; i < plan.nStep; i++ {
		r := e.ir.Nodes[plan.stepPhis[i].id].PhysReg
		if isBadGP(Reg(r)) {
			return -1
		}
		plan.stepPhis[i].reg = Reg(r)
	}
	for ai := 0; ai < plan.nAccs; ai++ {
		r := e.ir.Nodes[plan.accPhis[ai].id].PhysReg
		if plan.accPhis[ai].typ.isFloat() {
			if Reg(r) == regNone || r == 1 || r == 15 || r == 31 {
				return -1
			}
		} else if isBadGP(Reg(r)) {
			return -1
		}
		plan.accPhis[ai].reg = Reg(r)
	}
	for di := 0; di < plan.nDelays; di++ {
		r := e.ir.Nodes[plan.delayPhis[di].id].PhysReg
		if isBadGP(Reg(r)) {
			return -1
		}
		plan.delayPhis[di].reg = Reg(r)
	}
	var limReg Reg = regNone
	var limConst uint64
	limIsConst := false
	if plan.limNode == railIRNoVal {
		limIsConst = true
		limConst = 0
	} else {
		ln := &e.ir.Nodes[plan.limNode]
		if ln.Op == irConstI32 {
			limIsConst = true
			limConst = uint64(uint32(ln.Imm64))
		} else if ln.Op == irConstI64 {
			limIsConst = true
			limConst = ln.Imm64
		} else if !isBadGP(Reg(ln.PhysReg)) {
			limReg = Reg(ln.PhysReg)
		} else {
			return -1
		}
	}
	for i := 0; i < plan.nBases; i++ {
		if plan.bases[i].invNode != railIRNoVal {
			r := e.ir.Nodes[plan.bases[i].invNode].PhysReg
			if isBadGP(Reg(r)) {
				return -1
			}
		}
	}
	for gi := 0; gi < plan.nTrapGuards; gi++ {
		bn := plan.trapGuards[gi].boundNode
		if bn != railIRNoVal && !e.ir.Nodes[bn].Op.IsConst() {
			if isBadGP(Reg(e.ir.Nodes[bn].PhysReg)) {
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
		if e.ir.UsedCSGP.Has(t2.Reg(r)) && usedGP&(1<<r) == 0 {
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
			for _, mg := range e.modGlobals {
				loopReadGP |= 1 << mg.reg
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
					loopReadGP |= 1 << e.ir.Nodes[plan.bases[i].invNode].PhysReg
				}
			}
			for _, op := range plan.ops {
				if op.kind == nmOpInv {
					nd := &e.ir.Nodes[op.nodeID]
					if !irIsFPBank(nd.Typ) && nd.PhysReg != t2.RegNone {
						loopReadGP |= 1 << nd.PhysReg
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
				if r >= X19 && !e.ir.UsedCSGP.Has(t2.Reg(r)) {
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
	var rampRegs [6]Reg
	var rampStepRegs [6]Reg
	var rampStepVals [6]uint32
	for i := range rampRegs {
		rampRegs[i] = regNone
		rampStepRegs[i] = regNone
	}
	hasRamp := false
	nSplatNeed := 0
	for i, op := range plan.ops {
		if op.kind == nmOpConst {
			nSplatNeed++
		} else if op.kind == nmOpInv {
			nd := &e.ir.Nodes[op.nodeID]
			if nd.PhysReg == t2.RegNone {
				return -1
			}
			if plan.elemTyp == mtF64 {
				opReg[i] = Reg(nd.PhysReg)
			} else {
				nSplatNeed++
			}
		} else if op.kind == nmOpRamp {
			si := int(op.imm64)
			if plan.stepPhis[si].step%plan.preUnroll != 0 {
				return -1
			}
			st := plan.stepPhis[si].step / plan.preUnroll
			if rampRegs[si] == regNone {
				r, okA := allocFP()
				if !okA {
					return -1
				}
				rampRegs[si] = r
				rampStepVals[si] = st
				// Share step-increment vector register across ramps with identical step.
				sharedStep := regNone
				for sj := 0; sj < plan.nStep; sj++ {
					if rampStepRegs[sj] != regNone && rampStepVals[sj] == st {
						sharedStep = rampStepRegs[sj]
						break
					}
				}
				if sharedStep == regNone {
					var okS bool
					sharedStep, okS = allocFP()
					if !okS {
						return -1
					}
				}
				rampStepRegs[si] = sharedStep
			}
			opReg[i] = rampRegs[si]
			hasRamp = true
		}
	}
	var accRegs [2]Reg
	for ai := 0; ai < plan.nAccs; ai++ {
		if plan.accPhis[ai].typ.isFloat() {
			accRegs[ai] = plan.accPhis[ai].reg
			continue
		}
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
	needsTmp := plan.elemSz < 4 || hasRamp || (plan.nAccs > 0 && plan.elemTyp.isFloat())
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
	if chunkLanes < plan.preUnroll {
		return -1
	}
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
	condNeg := plan.stepPhis[plan.condPhi].negStep
	cond64 := plan.stepPhis[plan.condPhi].is64
	if cond64 {
		if condNeg {
			if limIsConst {
				if limConst == 0 {
					a.MovReg64(X17, condReg)
				} else {
					a.MovImm64(X16, limConst)
					a.Sub64(X17, condReg, X16)
				}
			} else {
				a.Sub64(X17, condReg, limReg)
			}
			switch plan.cmpOp {
			case irI32GtS:
				if limIsConst {
					a.MovImm64(X16, limConst)
					a.CmpReg64(condReg, X16)
				} else {
					a.CmpReg64(condReg, limReg)
				}
				addBail(a.Bcond(a64.CondLE))
			case irI32GtU:
				if limIsConst {
					a.MovImm64(X16, limConst)
					a.CmpReg64(condReg, X16)
				} else {
					a.CmpReg64(condReg, limReg)
				}
				addBail(a.Bcond(a64.CondLS))
			case irI32Ne:
				if plan.step > 1 {
					a.TstImm32(X17, plan.step-1)
					addBail(a.Bcond(a64.CondNE))
				}
			}
		} else {
			if limIsConst {
				if limConst == 0 {
					a.Sub64(X17, a64.XZR, condReg)
				} else {
					a.MovImm64(X16, limConst)
					a.Sub64(X17, X16, condReg)
				}
			} else {
				a.Sub64(X17, limReg, condReg)
			}
			switch plan.cmpOp {
			case irI32LtS:
				if limIsConst {
					a.MovImm64(X16, limConst)
					a.CmpReg64(condReg, X16)
				} else {
					a.CmpReg64(condReg, limReg)
				}
				addBail(a.Bcond(a64.CondGE))
			case irI32LtU:
				if limIsConst {
					a.MovImm64(X16, limConst)
					a.CmpReg64(condReg, X16)
				} else {
					a.CmpReg64(condReg, limReg)
				}
				addBail(a.Bcond(a64.CondCS))
			case irI32Ne:
				if plan.step > 1 {
					a.TstImm32(X17, plan.step-1)
					addBail(a.Bcond(a64.CondNE))
				}
			}
		}
		a.CmpImm64(X17, chunkStep+plan.step)
		addBail(a.Bcond(a64.CondCC))
		a.SubImm64(X17, X17, plan.step)
		totalShift := uint8(0)
		for s := chunkStep; s > 1; s >>= 1 {
			totalShift++
		}
		a.LsrImm(X17, X17, totalShift, false)
	} else {
		if condNeg {
			if limIsConst {
				if limConst == 0 {
					a.MovReg32(X17, condReg)
				} else {
					a.MovImm32(X16, int32(limConst))
					a.Sub32(X17, condReg, X16)
				}
			} else {
				a.Sub32(X17, condReg, limReg)
			}
			switch plan.cmpOp {
			case irI32GtS:
				if limIsConst {
					a.MovImm32(X16, int32(limConst))
					a.CmpReg32(condReg, X16)
				} else {
					a.CmpReg32(condReg, limReg)
				}
				addBail(a.Bcond(a64.CondLE))
			case irI32GtU:
				if limIsConst {
					a.MovImm32(X16, int32(limConst))
					a.CmpReg32(condReg, X16)
				} else {
					a.CmpReg32(condReg, limReg)
				}
				addBail(a.Bcond(a64.CondLS))
			case irI32Ne:
				if plan.step > 1 {
					a.TstImm32(X17, plan.step-1)
					addBail(a.Bcond(a64.CondNE))
				}
			}
		} else {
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
		}

		a.CmpImm32(X17, chunkStep+plan.step)
		addBail(a.Bcond(a64.CondCC))
		a.SubImm32(X17, X17, plan.step)
		totalShift := uint8(0)
		for s := chunkStep; s > 1; s >>= 1 {
			totalShift++
		}
		a.LsrImm32(X17, X17, totalShift)
	}

	// 2. Guard against address wraparound (and explicit memSize bounds when
	// !guardMode or MemAddr64) for every base stream.
	shB := uint8(0)
	for s := chunkBytes; s > 1; s >>= 1 {
		shB++
	}
	mem64 := e.ir.MemAddr64
	if mem64 && shB > 0 {
		// Ensure X17 << shB cannot overflow 64 bits.
		a.LsrImm(X1, X17, 64-shB, false)
		addBail(a.Cbnz64(X1))
	}
	emitBaseStart := func(dst Reg, bi int, checkOverflow bool) {
		bs := plan.bases[bi]
		sp := plan.stepPhis[bs.stepIdx]
		sr := sp.reg
		if mem64 {
			if sp.scaled {
				sh := uint8(2)
				if plan.elemSz == 8 {
					sh = 3
				} else if plan.elemSz == 2 {
					sh = 1
				}
				if sp.is64 {
					if checkOverflow {
						a.LsrImm(dst, sr, 64-sh, false)
						addBail(a.Cbnz64(dst))
					}
					a.LslImm64(dst, sr, sh)
				} else {
					a.MovReg32(dst, sr)
					a.LslImm64(dst, dst, sh)
				}
			} else if sp.is64 {
				a.MovReg64(dst, sr)
			} else {
				a.MovReg32(dst, sr)
			}
			if bs.invNode != railIRNoVal {
				invNd := &e.ir.Nodes[bs.invNode]
				if checkOverflow {
					a.Adds64(dst, dst, Reg(invNd.PhysReg))
					addBail(a.Bcond(a64.CondCS))
				} else {
					a.Add64(dst, dst, Reg(invNd.PhysReg))
				}
			}
			return
		}
		if sp.scaled {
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
			invNd := &e.ir.Nodes[bs.invNode]
			if invNd.Op == irHostBase {
				a.Add64(dst, dst, Reg(invNd.PhysReg))
				a.Sub64(dst, dst, linMemReg)
				a.MovReg32(dst, dst)
			} else {
				a.Add32(dst, dst, Reg(invNd.PhysReg))
			}
		}
	}
	emitBaseStart32 := func(dst Reg, bi int) { emitBaseStart(dst, bi, false) }
	for bi := 0; bi < plan.nBases; bi++ {
		bs := plan.bases[bi]
		emitBaseStart(X16, bi, mem64)
		if bs.minOff < 0 {
			a.MovImm64(X1, uint64(-bs.minOff))
			a.CmpReg64(X16, X1)
			addBail(a.Bcond(a64.CondCC))
			a.Sub64(X16, X16, X1)
		} else if bs.minOff > 0 {
			a.MovImm64(X1, uint64(bs.minOff))
			if mem64 {
				a.Adds64(X16, X16, X1)
				addBail(a.Bcond(a64.CondCS))
			} else {
				a.Add64(X16, X16, X1)
			}
		}
		spanOff := uint64(bs.maxOff - bs.minOff)
		a.LslImm64(X1, X17, shB)
		if mem64 {
			a.Adds64(X16, X16, X1)
			addBail(a.Bcond(a64.CondCS))
			if spanOff > 0 {
				a.MovImm64(X1, spanOff)
				a.Adds64(X16, X16, X1)
				addBail(a.Bcond(a64.CondCS))
			}
			if e.f.memSizeReg != regNone {
				a.CmpReg64(X16, e.f.memSizeReg)
			} else {
				e.f.ld64(X1, linMemReg, -int32(bdCurBytes))
				a.CmpReg64(X16, X1)
			}
			addBail(a.Bcond(a64.CondHI))
		} else {
			a.Add64(X16, X16, X1)
			if spanOff > 0 {
				a.MovImm64(X1, spanOff)
				a.Add64(X16, X16, X1)
			}
			if e.f.memSizeReg != regNone {
				a.CmpReg64(X16, e.f.memSizeReg)
			} else {
				e.f.ld64(X1, linMemReg, -int32(bdCurBytes))
				a.CmpReg64(X16, X1)
			}
			addBail(a.Bcond(a64.CondHI))
		}
	}

	// 3. Runtime non-overlap guards when nBases >= 2.
	if plan.nBases >= 2 {
		checkPair := func(bA int, offA int64, bB int, offB int64) {
			if bA == bB {
				return
			}
			emitBaseStart32(X1, bA)
			emitBaseStart32(X16, bB)
			if mem64 {
				a.Sub64(X16, X1, X16)
				cOff := (offA - offB) + int64(chunkBytes) - 1
				if cOff != 0 {
					a.MovImm64(X1, uint64(cOff))
					a.Add64(X16, X16, X1)
				}
				a.CmpImm64(X16, 2*chunkBytes-1)
				addBail(a.Bcond(a64.CondCC))
				return
			}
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
					bn := &e.ir.Nodes[tg.boundNode]
					if bn.Op.IsConst() {
						a.MovImm32(X16, int32(uint32(bn.Imm64)))
					} else {
						a.MovReg32(X16, Reg(bn.PhysReg))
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
				bn := &e.ir.Nodes[tg.boundNode]
				if bn.Op.IsConst() {
					a.MovImm32(X1, int32(uint32(bn.Imm64)))
				} else {
					a.MovReg32(X1, Reg(bn.PhysReg))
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
			if mem64 {
				a.MovImm64(baseRegs[bi], uint64(bs.minOff))
				a.Add64(X16, X16, baseRegs[bi])
			} else {
				a.MovImm32(baseRegs[bi], int32(bs.minOff))
				a.Add32(X16, X16, baseRegs[bi])
			}
		}
		a.Add64(baseRegs[bi], linMemReg, X16)
	}

	// 5. Splat constants and loop-invariant scalars.
	emitSplat := func(op neonMapOp, r Reg) {
		if op.kind == nmOpConst {
			switch plan.elemTyp {
			case mtF64, mtI64:
				a.MovImm64(X16, op.imm64)
				a.NeonDupGprD(r, X16)
			case mtF32, mtI32:
				a.MovImm32(X16, int32(uint32(op.imm64)))
				a.NeonDupGprS(r, X16)
			}
		} else if op.kind == nmOpInv {
			srcR := e.ir.Nodes[op.nodeID].PhysReg
			switch plan.elemTyp {
			case mtF64:
				a.NeonDupLaneD(r, Reg(srcR), 0)
			case mtF32:
				a.NeonDupLaneS(r, Reg(srcR), 0)
			case mtI64:
				a.NeonDupGprD(r, Reg(srcR))
			case mtI32:
				a.NeonDupGprS(r, Reg(srcR))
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
		var initedStep [6]bool
		for si := 0; si < plan.nStep; si++ {
			if rampRegs[si] == regNone {
				continue
			}
			s := rampStepVals[si]
			a.NeonDupGprS(vTmp, a64.ZR)
			a.MovImm32(X16, int32(s))
			a.NeonInsS(vTmp, X16, 1)
			a.MovImm32(X16, int32(2*s))
			a.NeonInsS(vTmp, X16, 2)
			a.MovImm32(X16, int32(3*s))
			a.NeonInsS(vTmp, X16, 3)
			a.NeonDupGprS(rampRegs[si], plan.stepPhis[si].reg)
			a.NeonAddS(rampRegs[si], rampRegs[si], vTmp)
			dupDone := false
			for sj := 0; sj < si; sj++ {
				if initedStep[sj] && rampStepRegs[sj] == rampStepRegs[si] {
					dupDone = true
					break
				}
			}
			if !dupDone {
				a.MovImm32(X16, int32(s*plan.lanes))
				a.NeonDupGprS(rampStepRegs[si], X16)
				initedStep[si] = true
			}
		}
	}
	for ai := 0; ai < plan.nAccs; ai++ {
		if plan.accPhis[ai].typ == mtI64 {
			a.NeonDupGprD(accRegs[ai], a64.ZR)
		} else if !plan.accPhis[ai].typ.isFloat() {
			a.NeonDupGprS(accRegs[ai], a64.ZR)
		}
	}
	for di := 0; di < plan.nDelays; di++ {
		a.NeonDupGprS(delayRegs[di], plan.delayPhis[di].reg)
	}
	for si := 0; si < plan.nStep; si++ {
		siChunkStep := (plan.stepPhis[si].step / plan.preUnroll) * chunkLanes
		w32 := !plan.stepPhis[si].is64
		if siChunkStep != 0 && (siChunkStep&(siChunkStep-1)) == 0 {
			sh := uint8(0)
			for s := siChunkStep; s > 1; s >>= 1 {
				sh++
			}
			if plan.stepPhis[si].negStep {
				a.SubShiftedReg(plan.stepPhis[si].reg, plan.stepPhis[si].reg, X17, a64.RegShiftLSL, sh, w32)
			} else {
				a.AddShiftedReg(plan.stepPhis[si].reg, plan.stepPhis[si].reg, X17, a64.RegShiftLSL, sh, w32)
			}
		} else if w32 {
			a.MovImm32(X16, int32(siChunkStep))
			if plan.stepPhis[si].negStep {
				a.Msub32(plan.stepPhis[si].reg, X17, X16, plan.stepPhis[si].reg)
			} else {
				a.Madd32(plan.stepPhis[si].reg, X17, X16, plan.stepPhis[si].reg)
			}
		} else {
			a.MovImm64(X16, uint64(siChunkStep))
			if plan.stepPhis[si].negStep {
				a.Msub64(plan.stepPhis[si].reg, X17, X16, plan.stepPhis[si].reg)
			} else {
				a.Madd64(plan.stepPhis[si].reg, X17, X16, plan.stepPhis[si].reg)
			}
		}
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
			} else if plan.elemTyp == mtI64 {
				a.NeonAddD(dst, r0, r1)
			} else {
				a.NeonFadd(dst, r0, r1, plan.elemTyp == mtF64)
			}
		case nmOpSub:
			if plan.elemTyp == mtI32 {
				a.NeonSubS(dst, r0, r1)
			} else if plan.elemTyp == mtI64 {
				a.NeonSubD(dst, r0, r1)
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
			} else if plan.elemTyp == mtI64 {
				a.NeonShlD(dst, r0, uint8(op.imm64))
			} else {
				a.NeonShlS(dst, r0, uint8(op.imm64))
			}
		case nmOpShrUImm:
			if op.imm64 == 0 {
				a.NeonOrr16b(dst, r0, r0)
			} else if plan.elemTyp == mtI64 {
				a.NeonUshrD(dst, r0, uint8(op.imm64))
			} else {
				a.NeonUshrS(dst, r0, uint8(op.imm64))
			}
		case nmOpShrSImm:
			if op.imm64 == 0 {
				a.NeonOrr16b(dst, r0, r0)
			} else if plan.elemTyp == mtI64 {
				a.NeonSshrD(dst, r0, uint8(op.imm64))
			} else {
				a.NeonSshrS(dst, r0, uint8(op.imm64))
			}
		case nmOpUmulh:
			a.NeonUmullDfromS(vTmp, r0, r1)
			a.NeonUmull2DfromS(dst, r0, r1)
			a.NeonUzp2S(dst, vTmp, dst)
			if op.imm64 != 0 {
				a.NeonUshrS(dst, dst, uint8(op.imm64))
			}
		case nmOpSmulh:
			a.NeonSmullDfromS(vTmp, r0, r1)
			a.NeonSmull2DfromS(dst, r0, r1)
			a.NeonUzp2S(dst, vTmp, dst)
			if op.imm64 != 0 {
				a.NeonSshrS(dst, dst, uint8(op.imm64))
			}
		case nmOpMinS:
			if plan.elemTyp == mtI32 {
				a.NeonSminS(dst, r0, r1)
			} else {
				a.NeonFmin(dst, r0, r1, plan.elemTyp == mtF64)
			}
		case nmOpMaxS:
			if plan.elemTyp == mtI32 {
				a.NeonSmaxS(dst, r0, r1)
			} else {
				a.NeonFmax(dst, r0, r1, plan.elemTyp == mtF64)
			}
		case nmOpMinU:
			a.NeonUminS(dst, r0, r1)
		case nmOpMaxU:
			a.NeonUmaxS(dst, r0, r1)
		case nmOpCmpEq:
			if plan.elemTyp == mtI32 {
				a.NeonCmeqS(dst, r0, r1)
			} else if plan.elemTyp == mtI64 {
				a.NeonCmeqD(dst, r0, r1)
			} else {
				a.NeonFcmp(dst, r0, r1, plan.elemTyp == mtF64, 0x00)
			}
		case nmOpCmpEqz:
			a.NeonCmeqZero(dst, r0, 4)
		case nmOpCmpGtS:
			if plan.elemTyp == mtI32 {
				a.NeonCmgtS(dst, r0, r1)
			} else if plan.elemTyp == mtI64 {
				a.NeonCmgtD(dst, r0, r1)
			} else {
				a.NeonFcmp(dst, r0, r1, plan.elemTyp == mtF64, 0x1e)
			}
		case nmOpCmpGeS:
			if plan.elemTyp == mtI32 {
				a.NeonCmgeS(dst, r0, r1)
			} else if plan.elemTyp == mtI64 {
				a.NeonCmgeD(dst, r0, r1)
			} else {
				a.NeonFcmp(dst, r0, r1, plan.elemTyp == mtF64, 0x1d)
			}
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
				a.NeonAddS(dst, rampRegs[op.imm64], rampStepRegs[op.imm64])
			}
		case nmOpDelayShift:
			if dispAdd == 0 {
				a.NeonExt16b(dst, delayRegs[op.imm64], r0, 12)
			} else {
				a.NeonExt16b(dst, regs0[op.arg0], r0, 12)
			}
		case nmOpScvtfI32:
			if plan.elemTyp == mtF64 {
				a.NeonSxtlDfromS(dst, r0)
				a.NeonScvtfDfromD(dst, dst)
			} else {
				a.NeonScvtfSfromS(dst, r0)
			}
		case nmOpUcvtfI32:
			if plan.elemTyp == mtF64 {
				a.NeonUxtlDfromS(dst, r0)
				a.NeonUcvtfDfromD(dst, dst)
			} else {
				a.NeonUcvtfSfromS(dst, r0)
			}
		case nmOpScvtfI64:
			a.NeonScvtfDfromD(dst, r0)
		case nmOpUcvtfI64:
			a.NeonUcvtfDfromD(dst, r0)
		case nmOpFcvtzs:
			a.NeonFcvtzsSfromS(dst, r0)
		case nmOpFcvtzu:
			a.NeonFcvtzuSfromS(dst, r0)
		case nmOpFloor:
			a.NeonFrint(dst, r0, plan.elemTyp == mtF64, 'm')
		case nmOpCeil:
			a.NeonFrint(dst, r0, plan.elemTyp == mtF64, 'p')
		case nmOpTrunc:
			a.NeonFrint(dst, r0, plan.elemTyp == mtF64, 'z')
		case nmOpNearest:
			a.NeonFrint(dst, r0, plan.elemTyp == mtF64, 'n')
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
		d1 := d0
		if unroll == 2 {
			if r1 := regs1[dOp]; r1 != regNone {
				d1 = r1
			}
		}
		if plan.accPhis[ai].typ.isFloat() {
			accR := plan.accPhis[ai].reg
			is64 := plan.elemTyp == mtF64
			isSub := plan.accPhis[ai].isSub
			emitFPAcc := func(vReg Reg) {
				if isSub {
					a.Fsub(accR, accR, vReg, is64)
				} else {
					a.Fadd(accR, accR, vReg, is64)
				}
				if is64 {
					a.NeonDupLaneD(vTmp, vReg, 1)
					if isSub {
						a.Fsub(accR, accR, vTmp, true)
					} else {
						a.Fadd(accR, accR, vTmp, true)
					}
				} else {
					for lane := byte(1); lane < 4; lane++ {
						a.NeonDupLaneS(vTmp, vReg, lane)
						if isSub {
							a.Fsub(accR, accR, vTmp, false)
						} else {
							a.Fadd(accR, accR, vTmp, false)
						}
					}
				}
			}
			emitFPAcc(d0)
			if unroll == 2 {
				emitFPAcc(d1)
			}
			continue
		}
		if plan.accPhis[ai].typ == mtI64 {
			a.NeonAddD(accRegs[ai], accRegs[ai], d0)
			if unroll == 2 {
				a.NeonAddD(accRegs[ai], accRegs[ai], d1)
			}
		} else {
			a.NeonAddS(accRegs[ai], accRegs[ai], d0)
			if unroll == 2 {
				a.NeonAddS(accRegs[ai], accRegs[ai], d1)
			}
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
			a.NeonAddS(rampRegs[si], rampRegs[si], rampStepRegs[si])
			if unroll == 2 {
				a.NeonAddS(rampRegs[si], rampRegs[si], rampStepRegs[si])
			}
		}
	}
	a.SubImm64(X17, X17, 1)
	cbnzAt := a.Cbnz64(X17)
	a.PatchBranch19(cbnzAt, vecLoopOff)

	for ai := 0; ai < plan.nAccs; ai++ {
		if plan.accPhis[ai].typ.isFloat() {
			continue
		}
		if plan.accPhis[ai].typ == mtI64 {
			a.NeonUmovD(X16, accRegs[ai], 0)
			a.Add64(plan.accPhis[ai].reg, plan.accPhis[ai].reg, X16)
			a.NeonUmovD(X16, accRegs[ai], 1)
			a.Add64(plan.accPhis[ai].reg, plan.accPhis[ai].reg, X16)
			continue
		}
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
