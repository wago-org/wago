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

// General 128-bit NEON i32x4 reduction DAG pre-loop vectorizer for arm64.
// Matches 1-block pure counted i32 loops (`step = +1` or `+4` byte-pointer)
// with 1..4 accumulators (Sum, Xor, Or, And, SMin, SMax, UMin, UMax),
// supporting both unconditional and predicated (`irSelect`) updates, and
// arbitrary pure i32 expression DAGs over contiguous i8u/i8s/i16u/i16s/i32
// loads, constants, loop-invariant values, and the induction variable.

type neonRedAccOp uint8

const (
	neonRedSum neonRedAccOp = iota + 1
	neonRedSumU64
	neonRedSumS64
	neonRedSumMulU64
	neonRedXor
	neonRedOr
	neonRedAnd
	neonRedMinS
	neonRedMaxS
	neonRedMinU
	neonRedMaxU
)

type neonRedAccSpec struct {
	phiID     uint16
	op        neonRedAccOp
	exprRoot  uint16 // RHS value combined into accumulator (or const 1 for count)
	exprRoot2 uint16 // second i32 operand for neonRedSumMulU64 (railIRNoVal otherwise)
	condRoot  uint16 // railIRNoVal if unconditional
	condTrue  bool   // true: update when cond != 0; false: update when cond == 0
	condBit0  bool   // true: test (cond & 1) != 0 instead of cond != 0 (from and(cmp, guard))
}

type neonRedLoadSpec struct {
	nodeID    uint16
	memKind   uint8  // irMemI8U, irMemI8S, irMemI16U, irMemI16S, irMemI32
	elemSz    int64  // 1, 2, or 4
	usePtrB   bool   // true if indexed by ptrBPhiID instead of idxPhiID
	baseShift uint8  // optional left shift applied to baseNode: (base + idx) << baseShift
	baseNode  uint16 // railIRNoVal if pure const base
	hostBase  uint16 // railIRNoVal unless irMemConstBaseFlag
	off       int64  // 32-bit wrapping constant byte offset from i32.add/sub
	memOff    uint32 // non-wrapping Wasm memarg.offset (or irHostConstBase.imm32)
}

type neonTrapGuard struct {
	ivIdx     int8   // index of guarded stepping IV (0 = idxPhi/stepPhi[0], 1..3 = ptrB/stepPhi[k])
	isSigned  bool   // signed (<s / <=s) vs unsigned (<u / <=u)
	isLe      bool   // true if safe iff iv+ivAdd <= bound, false if < bound
	fromLoad  bool   // true if bound is loaded from linear memory array length header
	loadNID   uint16 // irLoad node ID inside loop (excluded from pure/data load handling)
	boundNode uint16 // loop-invariant bound or base-addr node (railIRNoVal if const addOff)
	addOff    uint32 // constant Wasm offset added to boundNode before load
	memOff    uint32 // irLoad.imm32 offset
	shrShift  uint8  // optional >>u shift on loaded length
	subConst  int32  // optional constant subtracted from bound (negative for +c)
	ivAdd     int32  // optional constant added to IV before compare (e.g. `i + 32 <u len`)
}

// matchNeonTrapGuard validates a cold trap-exit bounds check condition
// (`if !(iv + ivAdd op bound) trap`) for NEON pre-loop prologue hoisting.
func (zColdNeon) matchNeonTrapGuard(f *irFunc,
	condID uint16, safeOnTrue bool,
	matchIV func(v uint16) int8,
	inLoop func(bid uint16) bool,
) (neonTrapGuard, bool) {
	var tg neonTrapGuard
	if condID == railIRNoVal || int(condID) >= len(f.Nodes) || f.Nodes[condID].Dead {
		return tg, false
	}
	cn := &f.Nodes[condID]
	if cn.Op == irI32Eqz && cn.Arg0 != railIRNoVal && int(cn.Arg0) < len(f.Nodes) && !f.Nodes[cn.Arg0].Dead {
		cn = &f.Nodes[cn.Arg0]
		safeOnTrue = !safeOnTrue
	}
	if cn.Arg0 == railIRNoVal || cn.Arg1 == railIRNoVal {
		return tg, false
	}
	gop := cn.Op
	if !safeOnTrue {
		gop = invertIntCmpOp(gop)
	}
	matchIVExpr := func(v uint16) (int8, int32) {
		if k := matchIV(v); k >= 0 {
			return k, 0
		}
		if v == railIRNoVal || int(v) >= len(f.Nodes) || f.Nodes[v].Dead {
			return -1, 0
		}
		vn := &f.Nodes[v]
		if vn.Op == irI32Add && vn.Arg0 != railIRNoVal && vn.Arg1 != railIRNoVal {
			if k := matchIV(vn.Arg0); k >= 0 && f.Nodes[vn.Arg1].Op == irConstI32 {
				return k, int32(uint32(f.Nodes[vn.Arg1].Imm64))
			}
			if k := matchIV(vn.Arg1); k >= 0 && f.Nodes[vn.Arg0].Op == irConstI32 {
				return k, int32(uint32(f.Nodes[vn.Arg0].Imm64))
			}
		} else if vn.Op == irI32Sub && vn.Arg0 != railIRNoVal && vn.Arg1 != railIRNoVal {
			if k := matchIV(vn.Arg0); k >= 0 && f.Nodes[vn.Arg1].Op == irConstI32 {
				return k, -int32(uint32(f.Nodes[vn.Arg1].Imm64))
			}
		}
		return -1, 0
	}
	ivIdx := int8(-1)
	ivAdd := int32(0)
	boundID := uint16(railIRNoVal)
	if k, addC := matchIVExpr(cn.Arg0); k >= 0 {
		ivIdx, ivAdd, boundID = k, addC, cn.Arg1
	} else if k, addC := matchIVExpr(cn.Arg1); k >= 0 {
		ivIdx, ivAdd, boundID = k, addC, cn.Arg0
		gop = swapIntCmpOp(gop)
	}
	if ivIdx < 0 || boundID == railIRNoVal || int(boundID) >= len(f.Nodes) || f.Nodes[boundID].Dead {
		return tg, false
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
		return tg, false
	}
	tg = neonTrapGuard{ivIdx: ivIdx, isSigned: isSigned, isLe: isLe, ivAdd: ivAdd}
	bn := &f.Nodes[boundID]
	if bn.Op == irConstI32 || !inLoop(bn.Block) {
		tg.boundNode = boundID
		return tg, true
	}
	// Match loop-invariant array-header length load, optionally followed by >>u and -/+ const.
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
		return tg, false
	}
	ld := &f.Nodes[cur]
	if ld.Arg0 == railIRNoVal || int(ld.Arg0) >= len(f.Nodes) || f.Nodes[ld.Arg0].Dead {
		return tg, false
	}
	tg.fromLoad = true
	tg.loadNID = cur
	tg.memOff = ld.Imm32
	an := &f.Nodes[ld.Arg0]
	if an.Op == irConstI32 {
		tg.boundNode = railIRNoVal
		tg.addOff = uint32(an.Imm64)
	} else if !inLoop(an.Block) {
		tg.boundNode = ld.Arg0
	} else if an.Op == irI32Add && an.Arg0 != railIRNoVal && an.Arg1 != railIRNoVal {
		if f.Nodes[an.Arg1].Op == irConstI32 && !inLoop(f.Nodes[an.Arg0].Block) {
			tg.boundNode = an.Arg0
			tg.addOff = uint32(f.Nodes[an.Arg1].Imm64)
		} else if f.Nodes[an.Arg0].Op == irConstI32 && !inLoop(f.Nodes[an.Arg1].Block) {
			tg.boundNode = an.Arg1
			tg.addOff = uint32(f.Nodes[an.Arg0].Imm64)
		} else {
			return tg, false
		}
	} else if an.Op == irI32Sub && an.Arg0 != railIRNoVal && an.Arg1 != railIRNoVal &&
		f.Nodes[an.Arg1].Op == irConstI32 && !inLoop(f.Nodes[an.Arg0].Block) {
		tg.boundNode = an.Arg0
		tg.addOff = -uint32(f.Nodes[an.Arg1].Imm64)
	} else {
		return tg, false
	}
	return tg, true
}

type neonRedDAGPlan struct {
	hdrID       uint16
	bodyID      uint16
	twoBlock    bool
	is64        bool // Memory64 i64 induction/pointer Phis
	negStep     bool // countdown counter idxPhi -= 1 (paired with forward ptrB)
	loopBlks    [8]uint16
	nLoopBlks   int
	idxPhiID    uint16
	idxNextID   uint16
	ptrBPhiID   uint16 // optional 2nd stepping (+1 or +4) pointer Phi (railIRNoVal if none)
	step        int64  // +1 (element index), +4 (byte pointer for i32), or -1 (countdown)
	ptrBStep    int64  // +1 or +4 when ptrBPhiID != railIRNoVal
	cmpOp       irOp   // normalized continue condition (LtS, LtU, LeS, LeU, Ne, GtS, GtU)
	limNode     uint16
	nAcc        int
	accs        [4]neonRedAccSpec
	nTrapGuards int
	trapGuards  [4]neonTrapGuard
	loads       []neonRedLoadSpec
	dagOrder    []uint16 // topologically ordered DAG nodes to evaluate per vector iter
}

func (p *neonRedDAGPlan) inLoop(blk uint16) bool {
	for i := 0; i < p.nLoopBlks; i++ {
		if p.loopBlks[i] == blk {
			return true
		}
	}
	return false
}

func (zColdNeon) neonRedElemBytes(memKind uint8) (int64, bool) {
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

func (zColdNeon) isNeonReduceDAGLoop(f *irFunc, hdrID uint16) bool {
	_, ok := (zColdNeon{}).matchNeonReduceDAGLoop(f, hdrID)
	return ok
}

func (zColdNeon) matchNeonReduceDAGLoop(f *irFunc, hdrID uint16) (neonRedDAGPlan, bool) {
	var plan neonRedDAGPlan
	if int(hdrID) >= len(f.Blocks) {
		return plan, false
	}
	hdr := &f.Blocks[hdrID]
	if !hdr.IsLoopHdr || len(hdr.Preds) != 2 {
		return plan, false
	}
	var bodyID uint16
	var condBlk uint16
	var backPred uint16
	var twoBlock bool
	var condTrueLoops bool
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

	if hdr.Term == irTermBranch && hdr.TermCond != railIRNoVal && hdr.Succ0 == hdrID && hdr.Succ1 != hdrID && hdr.Succ1 != railIRNoBlock {
		bodyID, condBlk, backPred, twoBlock, condTrueLoops = hdrID, hdrID, hdrID, false, true
		loopBlks[0] = hdrID
		nLoopBlks = 1
	} else if hdr.Term == irTermBranch && hdr.TermCond != railIRNoVal && hdr.Succ1 == hdrID && hdr.Succ0 != hdrID && hdr.Succ0 != railIRNoBlock {
		bodyID, condBlk, backPred, twoBlock, condTrueLoops = hdrID, hdrID, hdrID, false, false
		loopBlks[0] = hdrID
		nLoopBlks = 1
	} else if hdr.Term == irTermBranch && hdr.TermCond != railIRNoVal && hdr.Succ0 != railIRNoBlock && hdr.Succ0 != hdrID && hdr.Succ1 != railIRNoBlock && hdr.Succ1 != hdrID {
		cand := railIRNoBlock
		b0 := &f.Blocks[hdr.Succ0]
		if b0.Term == irTermJump && b0.Succ0 == hdrID && len(b0.Preds) == 1 && b0.Preds[0] == hdrID && len(b0.Phis) == 0 {
			cand = hdr.Succ0
			condTrueLoops = true
		} else {
			b1 := &f.Blocks[hdr.Succ1]
			if b1.Term == irTermJump && b1.Succ0 == hdrID && len(b1.Preds) == 1 && b1.Preds[0] == hdrID && len(b1.Phis) == 0 {
				cand = hdr.Succ1
				condTrueLoops = false
			}
		}
		if cand != railIRNoBlock {
			if len(hdr.Nodes) > 16 {
				return plan, false
			}
			for _, nid := range hdr.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() || nd.Op == irNop {
					continue
				}
				if !nd.Op.IsPure() {
					return plan, false
				}
			}
			bodyID, condBlk, backPred, twoBlock = cand, hdrID, cand, true
			loopBlks[0] = hdrID
			loopBlks[1] = cand
			nLoopBlks = 2
		}
	}

	// Fallback: linear chain of 2..8 blocks with cold trap-exit bounds checks
	// (e.g. safe-language reduction loops `if (i >= len) unreachable`).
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
				tryTopChain := func(first uint16, ct bool) bool {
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
								bodyID, condBlk, backPred, twoBlock, condTrueLoops = cur, hdrID, cur, true, ct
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
									bodyID, condBlk, backPred, twoBlock, condTrueLoops = cur, hdrID, cur, true, ct
									return true
								}
								prev = cur
								cur = cb.Succ0
							} else if isColdTrapBlk(cb.Succ0) && cb.Succ1 != railIRNoBlock {
								rawGuards[nRawGuards] = rawTrapGuard{condID: cb.TermCond, safeOnTrue: false}
								nRawGuards++
								if cb.Succ1 == hdrID {
									bodyID, condBlk, backPred, twoBlock, condTrueLoops = cur, hdrID, cur, true, ct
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
					bodyID, condBlk, backPred, twoBlock, condTrueLoops = cur, cur, cur, false, cb.Succ0 == hdrID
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
	var preID uint16 = railIRNoBlock
	if hdr.Preds[0] == backPred && hdr.Preds[1] != backPred {
		preID = hdr.Preds[1]
	} else if hdr.Preds[1] == backPred && hdr.Preds[0] != backPred {
		preID = hdr.Preds[0]
	} else {
		return plan, false
	}
	if len(hdr.Phis) < 2 {
		return plan, false
	}

	// Ensure pure loop body across all loop blocks (no stores, calls, traps, global writes, div/rem).
	liveNodes := 0
	for bi := 0; bi < nLoopBlks; bi++ {
		if twoBlock && loopBlks[bi] == hdrID {
			continue
		}
		for _, nid := range f.Blocks[loopBlks[bi]].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() || nd.Op == irNop {
				continue
			}
			liveNodes++
			if liveNodes > 96 {
				return plan, false
			}
			if nd.Op == irLoad {
				continue
			}
			if !nd.Op.IsPure() {
				return plan, false
			}
		}
	}
	if liveNodes < 3 {
		return plan, false
	}

	// Collect live header Phis (all must be mtI32).
	type phiInfo struct {
		id    uint16
		initV uint16
		nextV uint16
	}
	var phis []phiInfo
	for _, pnid := range hdr.Phis {
		pnd := &f.Nodes[pnid]
		if pnd.Dead || pnd.Op != irPhi {
			continue
		}
		p := &f.Phis[pnd.Arg0]
		var initV, nextV uint16 = railIRNoVal, railIRNoVal
		for k := uint16(0); k < p.InCount; k++ {
			inp := f.PhiInputs[p.InStart+uint32(k)]
			if inp.Pred == preID {
				initV = inp.Val
			} else if inp.Pred == backPred {
				nextV = inp.Val
			}
		}
		if nextV == pnid {
			continue
		}
		if pnd.Typ != t2.MtI32 && pnd.Typ != t2.MtI64 {
			return plan, false
		}
		if initV == railIRNoVal || nextV == railIRNoVal {
			return plan, false
		}
		phis = append(phis, phiInfo{id: pnid, initV: initV, nextV: nextV})
	}
	if len(phis) < 2 || len(phis) > 6 {
		return plan, false
	}

	// Identify the induction variable Phi tested by condBlk.termCond.
	is64 := f.MemAddr64
	if is64 && nRawGuards > 0 {
		return plan, false
	}
	ivTyp := t2.MtI32
	addOp, subOp, constOp, eqzOp := irI32Add, irI32Sub, irConstI32, irI32Eqz
	ltSOp, leSOp, ltUOp, leUOp, gtSOp, geSOp, gtUOp, geUOp, neOp := irI32LtS, irI32LeS, irI32LtU, irI32LeU, irI32GtS, irI32GeS, irI32GtU, irI32GeU, irI32Ne
	if is64 {
		ivTyp = t2.MtI64
		addOp, subOp, constOp, eqzOp = irI64Add, irI64Sub, irConstI64, irI64Eqz
		ltSOp, leSOp, ltUOp, leUOp, gtSOp, geSOp, gtUOp, geUOp, neOp = irI64LtS, irI64LeS, irI64LtU, irI64LeU, irI64GtS, irI64GeS, irI64GtU, irI64GeU, irI64Ne
	}
	constSignedVal := func(nd *irNode) int64 {
		if is64 {
			return int64(nd.Imm64)
		}
		return int64(int32(nd.Imm64))
	}
	condBlkPtr := &f.Blocks[condBlk]
	condNd := &f.Nodes[condBlkPtr.TermCond]
	if condNd.Dead || !inLoop(condNd.Block) {
		return plan, false
	}
	idxSlot := -1
	var step int64
	var cmpOp irOp
	var limNode uint16 = railIRNoVal
	var negStep bool
	for pi, ph := range phis {
		if f.Nodes[ph.id].Typ != ivTyp {
			continue
		}
		nn := &f.Nodes[ph.nextV]
		if nn.Dead || !inLoop(nn.Block) {
			continue
		}
		var st int64
		if nn.Op == addOp {
			if nn.Arg0 == ph.id && f.Nodes[nn.Arg1].Op == constOp {
				st = constSignedVal(&f.Nodes[nn.Arg1])
			} else if nn.Arg1 == ph.id && f.Nodes[nn.Arg0].Op == constOp {
				st = constSignedVal(&f.Nodes[nn.Arg0])
			} else {
				continue
			}
		} else if nn.Op == subOp && nn.Arg0 == ph.id && f.Nodes[nn.Arg1].Op == constOp {
			st = -constSignedVal(&f.Nodes[nn.Arg1])
		} else {
			continue
		}
		if st != 1 && st != 4 && st != -1 {
			continue
		}
		condTestVal := ph.nextV
		if twoBlock {
			condTestVal = ph.id
		}
		var op irOp
		var lim uint16 = railIRNoVal
		implicitZero := false
		if !is64 && condBlkPtr.TermCond == condTestVal && condTrueLoops {
			op = neOp
			implicitZero = true
		} else if condNd.Op == eqzOp && condNd.Arg0 == condTestVal && !condTrueLoops {
			op = neOp
			implicitZero = true
		} else if condNd.Arg0 == condTestVal && condNd.Arg1 != railIRNoVal {
			op = condNd.Op
			if !condTrueLoops {
				op = invertIntCmpOp(op)
			}
			lim = condNd.Arg1
		} else if condNd.Arg1 == condTestVal && condNd.Arg0 != railIRNoVal {
			op = condNd.Op
			if !condTrueLoops {
				op = invertIntCmpOp(op)
			}
			switch op {
			case gtSOp:
				op = ltSOp
			case geSOp:
				op = leSOp
			case gtUOp:
				op = ltUOp
			case geUOp:
				op = leUOp
			case ltSOp:
				op = gtSOp
			case leSOp:
				op = geSOp
			case ltUOp:
				op = gtUOp
			case leUOp:
				op = geUOp
			case neOp:
				op = neOp
			default:
				op = irNop
			}
			lim = condNd.Arg0
		}
		if st == -1 {
			// Countdown loop: cnt -= 1 while cnt != 0, cnt >s 0, or cnt >u 0.
			if nRawGuards > 0 {
				continue
			}
			isZeroLim := implicitZero || (lim != railIRNoVal && f.Nodes[lim].Op == constOp && f.Nodes[lim].Imm64 == 0)
			if !isZeroLim || (op != neOp && op != gtSOp && op != gtUOp) {
				continue
			}
			idxSlot = pi
			step = -1
			cmpOp = op
			limNode = railIRNoVal
			negStep = true
			break
		}
		isValidCmp := op == ltSOp || op == ltUOp || op == neOp || (st == 1 && (op == leSOp || op == leUOp))
		if (!implicitZero && lim == railIRNoVal) || !isValidCmp {
			continue
		}
		// lim must be loop-invariant.
		if !implicitZero {
			ln := &f.Nodes[lim]
			if !ln.Op.IsConst() && inLoop(ln.Block) {
				continue
			}
		}
		idxSlot = pi
		step = st
		cmpOp = op
		limNode = lim
		negStep = false
		break
	}
	if idxSlot < 0 {
		return plan, false
	}

	idxPhi := phis[idxSlot].id
	idxNext := phis[idxSlot].nextV
	isAccPhi := make(map[uint16]bool, len(phis))
	for pi, ph := range phis {
		if pi != idxSlot {
			isAccPhi[ph.id] = true
		}
	}

	// Helper: match `acc op expr` for a given accumulator phiID.
	matchAccUpdate := func(phiID, v uint16) (neonRedAccOp, uint16, uint16, bool) {
		if v == railIRNoVal || int(v) >= len(f.Nodes) {
			return 0, railIRNoVal, railIRNoVal, false
		}
		nd := &f.Nodes[v]
		if nd.Dead || !inLoop(nd.Block) {
			return 0, railIRNoVal, railIRNoVal, false
		}
		if f.Nodes[phiID].Typ == t2.MtI64 {
			if nd.Op != irI64Add {
				return 0, railIRNoVal, railIRNoVal, false
			}
			var rhs uint16 = railIRNoVal
			if nd.Arg0 == phiID && nd.Arg1 != phiID {
				rhs = nd.Arg1
			} else if nd.Arg1 == phiID && nd.Arg0 != phiID {
				rhs = nd.Arg0
			} else {
				return 0, railIRNoVal, railIRNoVal, false
			}
			rn := &f.Nodes[rhs]
			if rn.Dead {
				return 0, railIRNoVal, railIRNoVal, false
			}
			if rn.Typ == t2.MtI32 {
				return neonRedSumU64, rhs, railIRNoVal, true
			}
			switch rn.Op {
			case irI64ExtendI32U:
				if rn.Arg0 != railIRNoVal {
					return neonRedSumU64, rn.Arg0, railIRNoVal, true
				}
			case irI64ExtendI32S:
				if rn.Arg0 != railIRNoVal {
					return neonRedSumS64, rn.Arg0, railIRNoVal, true
				}
			case irI64Mul:
				if rn.Arg0 != railIRNoVal && rn.Arg1 != railIRNoVal {
					unwrapU32 := func(id uint16) (uint16, bool) {
						n := &f.Nodes[id]
						if n.Dead {
							return railIRNoVal, false
						}
						if n.Op == irI64ExtendI32U && n.Arg0 != railIRNoVal {
							return n.Arg0, true
						}
						if n.Typ == t2.MtI32 {
							return id, true
						}
						return railIRNoVal, false
					}
					if u0, ok0 := unwrapU32(rn.Arg0); ok0 {
						if u1, ok1 := unwrapU32(rn.Arg1); ok1 {
							return neonRedSumMulU64, u0, u1, true
						}
					}
				}
			}
			return 0, railIRNoVal, railIRNoVal, false
		}
		switch nd.Op {
		case irI32Add:
			if nd.Arg0 == phiID && nd.Arg1 != phiID {
				return neonRedSum, nd.Arg1, railIRNoVal, true
			}
			if nd.Arg1 == phiID && nd.Arg0 != phiID {
				return neonRedSum, nd.Arg0, railIRNoVal, true
			}
		case irI32Xor:
			if nd.Arg0 == phiID && nd.Arg1 != phiID {
				return neonRedXor, nd.Arg1, railIRNoVal, true
			}
			if nd.Arg1 == phiID && nd.Arg0 != phiID {
				return neonRedXor, nd.Arg0, railIRNoVal, true
			}
		case irI32Or:
			if nd.Arg0 == phiID && nd.Arg1 != phiID {
				return neonRedOr, nd.Arg1, railIRNoVal, true
			}
			if nd.Arg1 == phiID && nd.Arg0 != phiID {
				return neonRedOr, nd.Arg0, railIRNoVal, true
			}
		case irI32And:
			if nd.Arg0 == phiID && nd.Arg1 != phiID {
				return neonRedAnd, nd.Arg1, railIRNoVal, true
			}
			if nd.Arg1 == phiID && nd.Arg0 != phiID {
				return neonRedAnd, nd.Arg0, railIRNoVal, true
			}
		case irSelect:
			// Match min/max select: select(expr, phi, expr < phi) etc.
			cn := &f.Nodes[nd.Arg2]
			if cn.Dead || !inLoop(cn.Block) {
				return 0, railIRNoVal, railIRNoVal, false
			}
			var expr uint16 = railIRNoVal
			var exprOnTrue bool
			if nd.Arg1 == phiID && nd.Arg0 != phiID {
				expr, exprOnTrue = nd.Arg0, true
			} else if nd.Arg0 == phiID && nd.Arg1 != phiID {
				expr, exprOnTrue = nd.Arg1, false
			} else {
				return 0, railIRNoVal, railIRNoVal, false
			}
			op := cn.Op
			if !exprOnTrue {
				op = invertIntCmpOp(op)
			}
			if cn.Arg0 == expr && cn.Arg1 == phiID {
				switch op {
				case irI32LtS, irI32LeS:
					return neonRedMinS, expr, railIRNoVal, true
				case irI32GtS, irI32GeS:
					return neonRedMaxS, expr, railIRNoVal, true
				case irI32LtU, irI32LeU:
					return neonRedMinU, expr, railIRNoVal, true
				case irI32GtU, irI32GeU:
					return neonRedMaxU, expr, railIRNoVal, true
				}
			} else if cn.Arg0 == phiID && cn.Arg1 == expr {
				switch op {
				case irI32GtS, irI32GeS:
					return neonRedMinS, expr, railIRNoVal, true
				case irI32LtS, irI32LeS:
					return neonRedMaxS, expr, railIRNoVal, true
				case irI32GtU, irI32GeU:
					return neonRedMinU, expr, railIRNoVal, true
				case irI32LtU, irI32LeU:
					return neonRedMaxU, expr, railIRNoVal, true
				}
			}
		}
		return 0, railIRNoVal, railIRNoVal, false
	}

	// Identify optional 2nd stepping Phi (ptrB += 1 or 4) and match remaining Phis as accumulators.
	ptrBSlot := -1
	ptrBPhiID := uint16(railIRNoVal)
	ptrBStep := int64(0)
	for pi, ph := range phis {
		if pi == idxSlot {
			continue
		}
		if ptrBSlot < 0 && f.Nodes[ph.id].Typ == ivTyp {
			nn := &f.Nodes[ph.nextV]
			if !nn.Dead && inLoop(nn.Block) && nn.Op == addOp {
				var st int64
				if nn.Arg0 == ph.id && f.Nodes[nn.Arg1].Op == constOp {
					st = constSignedVal(&f.Nodes[nn.Arg1])
				} else if nn.Arg1 == ph.id && f.Nodes[nn.Arg0].Op == constOp {
					st = constSignedVal(&f.Nodes[nn.Arg0])
				}
				if st == 1 || st == 4 {
					ptrBSlot = pi
					ptrBPhiID = ph.id
					ptrBStep = st
					continue
				}
			}
		}
		if plan.nAcc >= len(plan.accs) {
			return plan, false
		}
		// Try direct update first.
		if op, expr, expr2, ok := matchAccUpdate(ph.id, ph.nextV); ok {
			plan.accs[plan.nAcc] = neonRedAccSpec{
				phiID: ph.id, op: op, exprRoot: expr, exprRoot2: expr2, condRoot: railIRNoVal, condTrue: true,
			}
			plan.nAcc++
			continue
		}
		// Try predicated update: select(acc op expr, acc, cond) or select(acc, acc op expr, cond),
		// and guarded min/max conjunction: select(expr, acc, and(cmp(expr, acc), guard)).
		nn := &f.Nodes[ph.nextV]
		if !nn.Dead && inLoop(nn.Block) && nn.Op == irSelect {
			if nn.Arg1 == ph.id {
				if op, expr, expr2, ok := matchAccUpdate(ph.id, nn.Arg0); ok {
					plan.accs[plan.nAcc] = neonRedAccSpec{
						phiID: ph.id, op: op, exprRoot: expr, exprRoot2: expr2, condRoot: nn.Arg2, condTrue: true,
					}
					plan.nAcc++
					continue
				}
				// Sticky-zero reduction: select(0, acc, cond) -> acc &= 0 when cond != 0.
				if nn.Arg0 != railIRNoVal && f.Nodes[nn.Arg0].Op == irConstI32 && f.Nodes[nn.Arg0].Imm64 == 0 && nn.Arg2 != railIRNoVal {
					plan.accs[plan.nAcc] = neonRedAccSpec{
						phiID: ph.id, op: neonRedAnd, exprRoot: nn.Arg0, exprRoot2: railIRNoVal, condRoot: nn.Arg2, condTrue: true,
					}
					plan.nAcc++
					continue
				}
				// Guarded min/max conjunction:
				//   select(expr, phi, and(cmp(expr, phi), guard))
				//   select(expr, phi, select(cmp(expr, phi), 0, guard))
				//   select(expr, phi, select(0, cmp(expr, phi), invGuard))
				if nn.Arg0 != ph.id && nn.Arg2 != railIRNoVal {
					cn := &f.Nodes[nn.Arg2]
					matchMinMaxCmp := func(cmpID, expr uint16) (neonRedAccOp, bool) {
						c := &f.Nodes[cmpID]
						if c.Dead || !inLoop(c.Block) {
							return 0, false
						}
						if c.Arg0 == expr && c.Arg1 == ph.id {
							switch c.Op {
							case irI32LtS, irI32LeS:
								return neonRedMinS, true
							case irI32GtS, irI32GeS:
								return neonRedMaxS, true
							case irI32LtU, irI32LeU:
								return neonRedMinU, true
							case irI32GtU, irI32GeU:
								return neonRedMaxU, true
							}
						} else if c.Arg0 == ph.id && c.Arg1 == expr {
							switch c.Op {
							case irI32GtS, irI32GeS:
								return neonRedMinS, true
							case irI32LtS, irI32LeS:
								return neonRedMaxS, true
							case irI32GtU, irI32GeU:
								return neonRedMinU, true
							case irI32LtU, irI32LeU:
								return neonRedMaxU, true
							}
						}
						return 0, false
					}
					if !cn.Dead && inLoop(cn.Block) && cn.Op == irI32And && cn.Arg0 != railIRNoVal && cn.Arg1 != railIRNoVal {
						if op, ok := matchMinMaxCmp(cn.Arg0, nn.Arg0); ok {
							plan.accs[plan.nAcc] = neonRedAccSpec{
								phiID: ph.id, op: op, exprRoot: nn.Arg0, exprRoot2: railIRNoVal, condRoot: cn.Arg1, condTrue: true, condBit0: true,
							}
							plan.nAcc++
							continue
						}
						if op, ok := matchMinMaxCmp(cn.Arg1, nn.Arg0); ok {
							plan.accs[plan.nAcc] = neonRedAccSpec{
								phiID: ph.id, op: op, exprRoot: nn.Arg0, exprRoot2: railIRNoVal, condRoot: cn.Arg0, condTrue: true, condBit0: true,
							}
							plan.nAcc++
							continue
						}
					} else if !cn.Dead && inLoop(cn.Block) && cn.Op == irSelect && cn.Arg0 != railIRNoVal && cn.Arg1 != railIRNoVal && cn.Arg2 != railIRNoVal {
						if (f.Nodes[cn.Arg1].Op == irConstI32 && f.Nodes[cn.Arg1].Imm64 == 0) || cn.Arg1 == cn.Arg2 {
							if op, ok := matchMinMaxCmp(cn.Arg0, nn.Arg0); ok {
								plan.accs[plan.nAcc] = neonRedAccSpec{
									phiID: ph.id, op: op, exprRoot: nn.Arg0, exprRoot2: railIRNoVal, condRoot: cn.Arg2, condTrue: true,
								}
								plan.nAcc++
								continue
							}
						} else if f.Nodes[cn.Arg0].Op == irConstI32 && f.Nodes[cn.Arg0].Imm64 == 0 {
							if op, ok := matchMinMaxCmp(cn.Arg1, nn.Arg0); ok {
								plan.accs[plan.nAcc] = neonRedAccSpec{
									phiID: ph.id, op: op, exprRoot: nn.Arg0, exprRoot2: railIRNoVal, condRoot: cn.Arg2, condTrue: false,
								}
								plan.nAcc++
								continue
							}
						}
					}
				}
			} else if nn.Arg0 == ph.id {
				if op, expr, expr2, ok := matchAccUpdate(ph.id, nn.Arg1); ok {
					plan.accs[plan.nAcc] = neonRedAccSpec{
						phiID: ph.id, op: op, exprRoot: expr, exprRoot2: expr2, condRoot: nn.Arg2, condTrue: false,
					}
					plan.nAcc++
					continue
				}
				// Sticky-zero reduction: select(acc, 0, cond) -> acc &= 0 when cond == 0.
				if nn.Arg1 != railIRNoVal && f.Nodes[nn.Arg1].Op == irConstI32 && f.Nodes[nn.Arg1].Imm64 == 0 && nn.Arg2 != railIRNoVal {
					plan.accs[plan.nAcc] = neonRedAccSpec{
						phiID: ph.id, op: neonRedAnd, exprRoot: nn.Arg1, exprRoot2: railIRNoVal, condRoot: nn.Arg2, condTrue: false,
					}
					plan.nAcc++
					continue
				}
			}
		}
		return plan, false
	}
	if plan.nAcc == 0 {
		return plan, false
	}
	if negStep && ptrBPhiID == railIRNoVal {
		return plan, false
	}
	plan.ptrBPhiID = ptrBPhiID
	plan.ptrBStep = ptrBStep

	shlOp, mulOp := irI32Shl, irI32Mul
	if is64 {
		shlOp, mulOp = irI64Shl, irI64Mul
	}

	// Match a contiguous load address: linear function of idxPhi with stride == elemSz * step.
	matchLoadAddr := func(ldID uint16) (neonRedLoadSpec, bool) {
		var sp neonRedLoadSpec
		ld := &f.Nodes[ldID]
		memKind := ld.Sub &^ irMemFlagMask
		elemSz, ok := (zColdNeon{}).neonRedElemBytes(memKind)
		if !ok {
			return sp, false
		}
		flags := ld.Sub & irMemFlagMask
		if flags&^(irMemConstBaseFlag|irMemScaledIdxFlag) != 0 {
			return sp, false
		}
		sp.nodeID = ldID
		sp.memKind = memKind
		sp.elemSz = elemSz
		sp.baseNode = railIRNoVal
		sp.hostBase = railIRNoVal
		var initBase uint16 = railIRNoVal
		if flags&irMemConstBaseFlag != 0 {
			if ld.Arg2 == railIRNoVal || int(ld.Arg2) >= len(f.Nodes) {
				return sp, false
			}
			hb := &f.Nodes[ld.Arg2]
			if inLoop(hb.Block) {
				return sp, false
			}
			sp.hostBase = ld.Arg2
			if hb.Op == irHostConstBase {
				sp.memOff = hb.Imm32
			} else if hb.Op == irHostBase {
				initBase = ld.Arg2
				sp.memOff = 0
			} else {
				return sp, false
			}
		} else {
			sp.memOff = ld.Imm32
		}

		// Match against either idxPhi (usePtrB=false) or ptrBPhi (usePtrB=true).
		tryMatchIV := func(ivPhi uint16, ivStep int64, usePtrB bool) (neonRedLoadSpec, bool) {
			cand := sp
			cand.usePtrB = usePtrB
			wantScale := elemSz
			if ivStep == 4 {
				if elemSz != 4 {
					return cand, false
				}
				wantScale = 1
			}

			// Peel additions of loop-invariant bases/constants around the scaled index.
			var cur uint16 = ld.Arg0
			var foundIdx bool
			var base uint16 = initBase
			if flags&irMemScaledIdxFlag != 0 {
				// arg0 is already shifted by log2(elemSz) implicitly!
				if cur == ivPhi && ivStep == 1 {
					foundIdx = true
				} else {
					return cand, false
				}
			}
			for steps := 0; !foundIdx && steps < 4; steps++ {
				cn := &f.Nodes[cur]
				if cn.Dead {
					return cand, false
				}
				if cur == ivPhi {
					if wantScale != 1 {
						return cand, false
					}
					foundIdx = true
					break
				}
				matchScaledInner := func(inner uint16, sh uint32) bool {
					if inner == ivPhi {
						return true
					}
					if inner == railIRNoVal || int(inner) >= len(f.Nodes) {
						return false
					}
					in := &f.Nodes[inner]
					if in.Dead || in.Op != addOp || !inLoop(in.Block) || in.Arg0 == railIRNoVal || in.Arg1 == railIRNoVal {
						return false
					}
					var other uint16 = railIRNoVal
					if in.Arg0 == ivPhi {
						other = in.Arg1
					} else if in.Arg1 == ivPhi {
						other = in.Arg0
					} else {
						return false
					}
					on := &f.Nodes[other]
					if on.Dead {
						return false
					}
					if on.Op == constOp {
						if is64 {
							cand.off += int64(on.Imm64 << sh)
						} else {
							cand.off += int64(int32(uint32(on.Imm64) << sh))
						}
						return true
					}
					if !inLoop(on.Block) && base == railIRNoVal && on.Typ == ivTyp {
						base = other
						cand.baseShift = uint8(sh)
						return true
					}
					return false
				}
				if cn.Op == shlOp && f.Nodes[cn.Arg1].Op == constOp {
					shMask := uint32(31)
					if is64 {
						shMask = 63
					}
					sh := uint32(f.Nodes[cn.Arg1].Imm64) & shMask
					if int64(1)<<sh == wantScale && matchScaledInner(cn.Arg0, sh) {
						foundIdx = true
						break
					}
					return cand, false
				}
				if cn.Op == mulOp {
					var sh uint32
					switch wantScale {
					case 2:
						sh = 1
					case 4:
						sh = 2
					}
					if sh > 0 {
						if f.Nodes[cn.Arg1].Op == constOp && constSignedVal(&f.Nodes[cn.Arg1]) == wantScale && matchScaledInner(cn.Arg0, sh) {
							foundIdx = true
							break
						}
						if f.Nodes[cn.Arg0].Op == constOp && constSignedVal(&f.Nodes[cn.Arg0]) == wantScale && matchScaledInner(cn.Arg1, sh) {
							foundIdx = true
							break
						}
					}
				}
				if cn.Op == addOp && inLoop(cn.Block) {
					a0, a1 := &f.Nodes[cn.Arg0], &f.Nodes[cn.Arg1]
					if a1.Op == constOp {
						cand.off += constSignedVal(a1)
						cur = cn.Arg0
						continue
					}
					if a0.Op == constOp {
						cand.off += constSignedVal(a0)
						cur = cn.Arg1
						continue
					}
					// One side loop-invariant base, other side index expression.
					if !inLoop(a0.Block) && base == railIRNoVal {
						base = cn.Arg0
						cur = cn.Arg1
						continue
					}
					if !inLoop(a1.Block) && base == railIRNoVal {
						base = cn.Arg1
						cur = cn.Arg0
						continue
					}
				}
				return cand, false
			}
			if !foundIdx {
				return cand, false
			}
			if cand.off < 0 || cand.off > 0x7FFF_0000 {
				return cand, false
			}
			cand.baseNode = base
			return cand, true
		}
		if !negStep {
			if res, ok := tryMatchIV(idxPhi, step, false); ok {
				return res, true
			}
		}
		if ptrBPhiID != railIRNoVal {
			if res, ok := tryMatchIV(ptrBPhiID, ptrBStep, true); ok {
				return res, true
			}
		}
		return sp, false
	}

	// Recursively validate and topologically order the DAG for all accumulator exprs and conds.
	vMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(vMark)
	visited := t2.SlabMake[bool](f.TmpSlab, len(f.Nodes))
	var visit func(v uint16) bool
	visit = func(v uint16) bool {
		if v == railIRNoVal || int(v) >= len(f.Nodes) {
			return false
		}
		if isAccPhi[v] || (ptrBPhiID != railIRNoVal && v == ptrBPhiID) {
			// Accumulator / secondary pointer IV cannot feed directly into expression DAG.
			return false
		}
		if visited[v] {
			return true
		}
		nd := &f.Nodes[v]
		if nd.Dead {
			return false
		}
		if nd.Typ != t2.MtI32 {
			return false
		}
		if v == idxPhi && (negStep || is64) {
			return false
		}
		if v == idxPhi || nd.Op.IsConst() || !inLoop(nd.Block) {
			visited[v] = true
			plan.dagOrder = append(plan.dagOrder, v)
			return true
		}
		switch nd.Op {
		case irLoad:
			sp, ok := matchLoadAddr(v)
			if !ok || len(plan.loads) >= 4 {
				return false
			}
			plan.loads = append(plan.loads, sp)
			visited[v] = true
			plan.dagOrder = append(plan.dagOrder, v)
			return true
		case irCopy:
			if !visit(nd.Arg0) {
				return false
			}
		case irI32Eqz:
			if !visit(nd.Arg0) {
				return false
			}
		case irI32Add, irI32Sub, irI32Mul, irI32And, irI32Or, irI32Xor,
			irI32Eq, irI32Ne, irI32LtS, irI32LeS, irI32GtS, irI32GeS,
			irI32LtU, irI32LeU, irI32GtU, irI32GeU:
			if !visit(nd.Arg0) || !visit(nd.Arg1) {
				return false
			}
		case irI32Umulh, irI32Smulh:
			if nd.Sub >= 32 || !visit(nd.Arg0) || !visit(nd.Arg1) {
				return false
			}
		case irI32Shl, irI32ShrS, irI32ShrU:
			if f.Nodes[nd.Arg1].Op != irConstI32 {
				return false
			}
			if !visit(nd.Arg0) {
				return false
			}
		case irSelect:
			if !visit(nd.Arg0) || !visit(nd.Arg1) || !visit(nd.Arg2) {
				return false
			}
		default:
			return false
		}
		visited[v] = true
		plan.dagOrder = append(plan.dagOrder, v)
		return true
	}

	for i := 0; i < plan.nAcc; i++ {
		if !visit(plan.accs[i].exprRoot) {
			return plan, false
		}
		if plan.accs[i].exprRoot2 != railIRNoVal {
			if !visit(plan.accs[i].exprRoot2) {
				return plan, false
			}
		}
		if plan.accs[i].condRoot != railIRNoVal {
			if !visit(plan.accs[i].condRoot) {
				return plan, false
			}
		}
	}
	// Require at least 1 contiguous load (otherwise scalar/closed-form is already optimal).
	if len(plan.loads) == 0 || len(plan.dagOrder) > 72 {
		return plan, false
	}

	// Validate any cold trap-exit bounds checks so they can be checked once in the prologue.
	var trapGuards [4]neonTrapGuard
	nTrapGuards := 0
	for gi := 0; gi < nRawGuards; gi++ {
		tg, okG := (zColdNeon{}).matchNeonTrapGuard(f, rawGuards[gi].condID, rawGuards[gi].safeOnTrue, func(v uint16) int8 {
			if v == idxPhi {
				return 0
			}
			if ptrBPhiID != railIRNoVal && v == ptrBPhiID {
				return 1
			}
			return -1
		}, inLoop)
		if !okG {
			return plan, false
		}
		trapGuards[nTrapGuards] = tg
		nTrapGuards++
	}

	// Ensure every live irLoad in loopBlks is consumed by the DAG or a trap guard;
	// an unused/dropped irLoad can still trap OOB on skipped vector iterations.
	for bi := 0; bi < nLoopBlks; bi++ {
		for _, nid := range f.Blocks[loopBlks[bi]].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op != irLoad {
				continue
			}
			if visited[nid] {
				continue
			}
			isGuard := false
			for gi := 0; gi < nTrapGuards; gi++ {
				if trapGuards[gi].fromLoad && trapGuards[gi].loadNID == nid {
					isGuard = true
					break
				}
			}
			if !isGuard {
				return plan, false
			}
		}
	}

	plan.hdrID = hdrID
	plan.bodyID = bodyID
	plan.twoBlock = twoBlock
	plan.is64 = is64
	plan.negStep = negStep
	plan.loopBlks = loopBlks
	plan.nLoopBlks = nLoopBlks
	plan.idxPhiID = idxPhi
	plan.idxNextID = idxNext
	plan.step = step
	plan.cmpOp = cmpOp
	plan.limNode = limNode
	plan.nTrapGuards = nTrapGuards
	plan.trapGuards = trapGuards
	return plan, true
}

// tryEmitNeonReduceDAGPreLoop emits a 128-bit NEON i32x4 pre-loop for a
// matched reduction DAG loop. Returns the scalar-loop entry offset on success,
// or -1 if the loop does not match or lacks free registers.
func (e *zColdVecEmit) tryEmitNeonReduceDAGPreLoop(bid uint16) int {
	if (!e.f.guardMode || e.ir.MemAddr64) && e.f.memSizeReg == regNone {
		return -1
	}
	plan, ok := (zColdNeon{}).matchNeonReduceDAGLoop(e.ir, bid)
	if !ok {
		return -1
	}
	if (!e.f.guardMode || e.ir.MemAddr64) && plan.nTrapGuards > 0 {
		return -1
	}
	a := e.f.a
	f := e.ir

	// Require idxPhi, ptrBPhi (if any), all accPhis, limNode (if non-const), and all load bases in GP registers.
	idxReg := f.Nodes[plan.idxPhiID].PhysReg
	if Reg(idxReg) == regNone {
		return -1
	}
	var ptrBReg a64.Reg = regNone
	if plan.ptrBPhiID != railIRNoVal {
		ptrBReg = Reg(f.Nodes[plan.ptrBPhiID].PhysReg)
		if ptrBReg == regNone {
			return -1
		}
	}
	var accRegs [4]a64.Reg
	for i := 0; i < plan.nAcc; i++ {
		r := f.Nodes[plan.accs[i].phiID].PhysReg
		if Reg(r) == regNone {
			return -1
		}
		accRegs[i] = Reg(r)
	}
	var limIsConst bool
	var limConstVal int64
	var limReg a64.Reg = regNone
	if plan.limNode == railIRNoVal {
		limIsConst = true
		limConstVal = 0
	} else {
		limNd := &f.Nodes[plan.limNode]
		if plan.is64 {
			limIsConst = limNd.Op == irConstI64
			if limIsConst {
				limConstVal = int64(limNd.Imm64)
			}
		} else {
			limIsConst = limNd.Op == irConstI32
			if limIsConst {
				limConstVal = int64(int32(limNd.Imm64))
			}
		}
		if !limIsConst {
			limReg = Reg(limNd.PhysReg)
			if limReg == regNone {
				return -1
			}
		}
	}
	for _, ld := range plan.loads {
		if ld.baseNode != railIRNoVal && f.Nodes[ld.baseNode].PhysReg == t2.RegNone {
			return -1
		}
		if ld.hostBase != railIRNoVal && f.Nodes[ld.hostBase].PhysReg == t2.RegNone {
			return -1
		}
	}
	for _, nid := range plan.dagOrder {
		nd := &f.Nodes[nid]
		if nid != plan.idxPhiID && !nd.Op.IsConst() && !plan.inLoop(nd.Block) {
			if nd.PhysReg == t2.RegNone {
				return -1
			}
		}
	}
	for gi := 0; gi < plan.nTrapGuards; gi++ {
		bn := plan.trapGuards[gi].boundNode
		if bn != railIRNoVal && !f.Nodes[bn].Op.IsConst() && f.Nodes[bn].PhysReg == t2.RegNone {
			return -1
		}
	}

	// Reserve free GP scratch regs (cntGP for loop counter, tmpGP for address/imm)
	// and free FP/NEON registers not live at loop entry (via persistent liveRegsAtLoopEntry!).
	liveGP, liveFP := e.liveRegsAtLoopEntry(bid)
	// Also mark idxReg, ptrBReg, limReg, accRegs, load bases, and DAG invariants as live GP.
	liveGP |= 1 << uint(idxReg)
	if ptrBReg != regNone {
		liveGP |= 1 << uint(ptrBReg)
	}
	if !limIsConst {
		liveGP |= 1 << uint(limReg)
	}
	for i := 0; i < plan.nAcc; i++ {
		liveGP |= 1 << uint(accRegs[i])
	}
	for _, ld := range plan.loads {
		if ld.baseNode != railIRNoVal {
			liveGP |= 1 << uint(f.Nodes[ld.baseNode].PhysReg)
		}
		if ld.hostBase != railIRNoVal {
			liveGP |= 1 << uint(f.Nodes[ld.hostBase].PhysReg)
		}
	}
	for _, nid := range plan.dagOrder {
		nd := &f.Nodes[nid]
		if nid != plan.idxPhiID && !nd.Op.IsConst() && !plan.inLoop(nd.Block) {
			liveGP |= 1 << uint(nd.PhysReg)
		}
	}
	for gi := 0; gi < plan.nTrapGuards; gi++ {
		bn := plan.trapGuards[gi].boundNode
		if bn != railIRNoVal && !f.Nodes[bn].Op.IsConst() {
			liveGP |= 1 << uint(f.Nodes[bn].PhysReg)
		}
	}
	var gpPool []a64.Reg
	for _, gr := range []a64.Reg{
		a64.X0, a64.X1, a64.X2, a64.X3, a64.X4, a64.X5, a64.X6, a64.X7,
		a64.X8, a64.X9, a64.X10, a64.X11, a64.X12, a64.X13, a64.X14, a64.X15,
	} {
		if liveGP&(1<<uint(gr)) == 0 {
			gpPool = append(gpPool, gr)
		}
	}
	for _, gr := range []a64.Reg{
		a64.X19, a64.X20, a64.X21, a64.X22, a64.X23, a64.X24, a64.X25,
	} {
		if e.f.calleeSaveGP.has(gr) && liveGP&(1<<uint(gr)) == 0 {
			gpPool = append(gpPool, gr)
		}
	}
	if len(gpPool) == 0 {
		return -1
	}
	cntGP := gpPool[0]
	gpPool = gpPool[1:]
	liveGP |= 1 << uint(cntGP)
	loadPtrReg := make(map[uint16]a64.Reg, len(plan.loads))
	for _, ld := range plan.loads {
		if len(gpPool) == 0 {
			break
		}
		gr := gpPool[0]
		gpPool = gpPool[1:]
		loadPtrReg[ld.nodeID] = gr
		liveGP |= 1 << uint(gr)
	}
	if plan.is64 && len(loadPtrReg) < len(plan.loads) {
		return -1
	}
	var freeV []a64.Reg
	for _, vr := range []a64.Reg{
		a64.Reg(0), a64.Reg(1), a64.Reg(2), a64.Reg(3), a64.Reg(4), a64.Reg(5), a64.Reg(6), a64.Reg(7),
		a64.Reg(16), a64.Reg(17), a64.Reg(18), a64.Reg(19), a64.Reg(20), a64.Reg(21), a64.Reg(22), a64.Reg(23),
		a64.Reg(24), a64.Reg(25), a64.Reg(26), a64.Reg(27), a64.Reg(28), a64.Reg(29), a64.Reg(30), a64.Reg(31),
	} {
		if liveFP&(1<<uint(vr)) == 0 {
			freeV = append(freeV, vr)
		}
	}

	// Allocate vector registers cleanly from freeV using last-use liveness recycling
	// for transient DAG nodes (so large DAGs with 25-60 ops only need ~5-10 temp regs!).
	isPersistentDAG := func(nid uint16) bool {
		if nid == plan.idxPhiID {
			return true
		}
		nd := &f.Nodes[nid]
		return nd.Op.IsConst() || !plan.inLoop(nd.Block)
	}
	idxInDAG := false
	nPersistent := 0
	for _, nid := range plan.dagOrder {
		if nid == plan.idxPhiID {
			idxInDAG = true
		}
		if isPersistentDAG(nid) {
			nPersistent++
		}
	}
	// Detect signed abs(x) idioms: m = x >>s 31; (x ^ m) - m -> single NeonAbsS(x).
	// Also detect comparison nodes used solely as unconditional neonRedSum inputs
	// so we can omit ushr #31 and accumulate with NeonSubS (acc - (-1) == acc + 1).
	absSrc := make(map[uint16]uint16)
	skipDAG := make(map[uint16]bool)
	dagUseCnt := make(map[uint16]int, len(plan.dagOrder))
	inDAGSet := make(map[uint16]bool, len(plan.dagOrder))
	for _, nid := range plan.dagOrder {
		inDAGSet[nid] = true
	}
	for _, nid := range plan.dagOrder {
		if isPersistentDAG(nid) {
			continue
		}
		nd := &f.Nodes[nid]
		if nd.Op == irLoad {
			continue
		}
		if nd.Arg0 != railIRNoVal {
			dagUseCnt[nd.Arg0]++
		}
		if nd.Arg1 != railIRNoVal {
			dagUseCnt[nd.Arg1]++
		}
		if nd.Arg2 != railIRNoVal {
			dagUseCnt[nd.Arg2]++
		}
	}
	for i := 0; i < plan.nAcc; i++ {
		dagUseCnt[plan.accs[i].exprRoot]++
		if plan.accs[i].exprRoot2 != railIRNoVal {
			dagUseCnt[plan.accs[i].exprRoot2]++
		}
		if plan.accs[i].condRoot != railIRNoVal {
			dagUseCnt[plan.accs[i].condRoot]++
		}
	}
	for _, nid := range plan.dagOrder {
		if isPersistentDAG(nid) {
			continue
		}
		nd := &f.Nodes[nid]
		if nd.Op != irI32Sub || nd.Arg0 == railIRNoVal || nd.Arg1 == railIRNoVal {
			continue
		}
		xorID, shID := nd.Arg0, nd.Arg1
		if !inDAGSet[xorID] || !inDAGSet[shID] || isPersistentDAG(xorID) || isPersistentDAG(shID) {
			continue
		}
		xNd, sNd := &f.Nodes[xorID], &f.Nodes[shID]
		if xNd.Op != irI32Xor || sNd.Op != irI32ShrS || sNd.Arg1 == railIRNoVal || f.Nodes[sNd.Arg1].Op != irConstI32 || (f.Nodes[sNd.Arg1].Imm64&31) != 31 {
			continue
		}
		srcX := sNd.Arg0
		if (xNd.Arg0 == srcX && xNd.Arg1 == shID) || (xNd.Arg1 == srcX && xNd.Arg0 == shID) {
			absSrc[nid] = srcX
			if dagUseCnt[xorID] == 1 {
				skipDAG[xorID] = true
				if dagUseCnt[shID] == 2 {
					skipDAG[shID] = true
				}
			}
		}
	}
	rawMaskCmp := make(map[uint16]bool)
	for _, nid := range plan.dagOrder {
		if isPersistentDAG(nid) || skipDAG[nid] {
			continue
		}
		nd := &f.Nodes[nid]
		switch nd.Op {
		case irI32Eqz, irI32Eq, irI32Ne, irI32GtS, irI32GeS, irI32LtS, irI32LeS, irI32GtU, irI32GeU, irI32LtU, irI32LeU:
			onlyUncondSum := false
			ok := true
			for _, oid := range plan.dagOrder {
				if isPersistentDAG(oid) || skipDAG[oid] {
					continue
				}
				ond := &f.Nodes[oid]
				if ond.Op == irLoad {
					continue
				}
				if ond.Arg0 == nid || ond.Arg1 == nid || ond.Arg2 == nid {
					ok = false
					break
				}
			}
			if ok {
				for i := 0; i < plan.nAcc; i++ {
					acc := plan.accs[i]
					if acc.exprRoot2 == nid || acc.condRoot == nid {
						ok = false
						break
					}
					if acc.exprRoot == nid {
						if acc.op == neonRedSum && acc.condRoot == railIRNoVal {
							onlyUncondSum = true
						} else {
							ok = false
							break
						}
					}
				}
			}
			if ok && onlyUncondSum {
				rawMaskCmp[nid] = true
			}
		}
	}

	// Also detect unconditional neonRedSum of a single-use irI32Mul(a, b) so we
	// fuse `mul + add` into a single NEON `mla vAcc.4s, vA.4s, vB.4s` instruction!
	fusedMlaAcc := make(map[int]uint16)
	for i := 0; i < plan.nAcc; i++ {
		acc := plan.accs[i]
		if acc.op != neonRedSum || acc.condRoot != railIRNoVal {
			continue
		}
		eid := acc.exprRoot
		if !inDAGSet[eid] || isPersistentDAG(eid) || skipDAG[eid] || dagUseCnt[eid] != 1 {
			continue
		}
		end := &f.Nodes[eid]
		if end.Op == irI32Mul && end.Arg0 != railIRNoVal && end.Arg1 != railIRNoVal {
			fusedMlaAcc[i] = eid
			skipDAG[eid] = true
		}
	}

	// Compute last-use step index for every transient DAG node.
	lastUse := make(map[uint16]int, len(plan.dagOrder))
	for stepIdx, nid := range plan.dagOrder {
		if isPersistentDAG(nid) || skipDAG[nid] {
			continue
		}
		if srcX, ok := absSrc[nid]; ok {
			if !isPersistentDAG(srcX) {
				lastUse[srcX] = stepIdx
			}
			continue
		}
		nd := &f.Nodes[nid]
		if nd.Op == irLoad {
			continue
		}
		if nd.Arg0 != railIRNoVal && !isPersistentDAG(nd.Arg0) {
			lastUse[nd.Arg0] = stepIdx
		}
		if nd.Arg1 != railIRNoVal && !isPersistentDAG(nd.Arg1) {
			lastUse[nd.Arg1] = stepIdx
		}
		if nd.Arg2 != railIRNoVal && !isPersistentDAG(nd.Arg2) {
			lastUse[nd.Arg2] = stepIdx
		}
	}
	accUseStep := len(plan.dagOrder)
	for i := 0; i < plan.nAcc; i++ {
		if mid, ok := fusedMlaAcc[i]; ok {
			mnd := &f.Nodes[mid]
			if !isPersistentDAG(mnd.Arg0) {
				lastUse[mnd.Arg0] = accUseStep
			}
			if !isPersistentDAG(mnd.Arg1) {
				lastUse[mnd.Arg1] = accUseStep
			}
		} else if !isPersistentDAG(plan.accs[i].exprRoot) {
			lastUse[plan.accs[i].exprRoot] = accUseStep
		}
		if plan.accs[i].exprRoot2 != railIRNoVal && !isPersistentDAG(plan.accs[i].exprRoot2) {
			lastUse[plan.accs[i].exprRoot2] = accUseStep
		}
		if plan.accs[i].condRoot != railIRNoVal && !isPersistentDAG(plan.accs[i].condRoot) {
			lastUse[plan.accs[i].condRoot] = accUseStep
		}
	}

	tryAllocDAGRegs := func(try2x bool) ([4]a64.Reg, [4]a64.Reg, a64.Reg, a64.Reg, map[uint16]a64.Reg, bool) {
		var va, vb [4]a64.Reg
		needFixed := plan.nAcc + 2 + nPersistent
		if try2x {
			needFixed += plan.nAcc
		}
		if needFixed > len(freeV) {
			return va, vb, regNone, regNone, nil, false
		}
		vCursor := 0
		allocV := func() a64.Reg {
			r := freeV[vCursor]
			vCursor++
			return r
		}
		for i := 0; i < plan.nAcc; i++ {
			va[i] = allocV()
			if try2x {
				vb[i] = allocV()
			}
		}
		t0 := allocV()
		t1 := allocV()
		dReg := make(map[uint16]a64.Reg, len(plan.dagOrder))
		for _, nid := range plan.dagOrder {
			if isPersistentDAG(nid) {
				dReg[nid] = allocV()
			}
		}
		pool := make([]a64.Reg, len(freeV)-vCursor)
		copy(pool, freeV[vCursor:])
		for stepIdx, nid := range plan.dagOrder {
			if isPersistentDAG(nid) || skipDAG[nid] {
				continue
			}
			if len(pool) == 0 {
				return va, vb, regNone, regNone, nil, false
			}
			r := pool[len(pool)-1]
			pool = pool[:len(pool)-1]
			dReg[nid] = r
			// Release any transient operands whose last use is this step.
			if srcX, ok := absSrc[nid]; ok {
				if !isPersistentDAG(srcX) && srcX != nid && lastUse[srcX] == stepIdx {
					pool = append(pool, dReg[srcX])
				}
				continue
			}
			nd := &f.Nodes[nid]
			if nd.Op != irLoad {
				releaseOp := func(opID uint16) {
					if opID == railIRNoVal || isPersistentDAG(opID) || opID == nid {
						return
					}
					opReg, inDAG := dReg[opID]
					if !inDAG {
						return
					}
					if lu, ok := lastUse[opID]; ok && lu == stepIdx {
						pool = append(pool, opReg)
						delete(lastUse, opID) // avoid double-free if opID appears twice in same node
					}
				}
				releaseOp(nd.Arg0)
				releaseOp(nd.Arg1)
				releaseOp(nd.Arg2)
			}
			// Also release dead transient nodes (unused anywhere).
			if _, ok := lastUse[nid]; !ok {
				pool = append(pool, r)
			}
		}
		return va, vb, t0, t1, dReg, true
	}

	// Copy lastUse before trying 2x so fallback to 1x has fresh map.
	lastUseSaved := make(map[uint16]int, len(lastUse))
	for k, v := range lastUse {
		lastUseSaved[k] = v
	}
	unroll2x := !idxInDAG
	var vAcc, vAccB [4]a64.Reg
	var vTmp0, vTmp1 a64.Reg
	var dagReg map[uint16]a64.Reg
	var allocOK bool
	if unroll2x {
		vAcc, vAccB, vTmp0, vTmp1, dagReg, allocOK = tryAllocDAGRegs(true)
	}
	if !allocOK {
		unroll2x = false
		lastUse = lastUseSaved
		vAcc, vAccB, vTmp0, vTmp1, dagReg, allocOK = tryAllocDAGRegs(false)
		if !allocOK {
			return -1
		}
	}

	// Emit guard: check remaining iterations >= minCount and no address wraparound / OOB.
	// Use X16, X17, X1 as scratch GP regs (all caller-saved / reserved scratch on arm64).
	var skipBranches []int
	if plan.negStep {
		if plan.is64 {
			if plan.cmpOp == irI64GtS {
				a.CmpImm64(Reg(idxReg), 0)
				skipBranches = append(skipBranches, a.Bcond(a64.CondLE))
			} else {
				skipBranches = append(skipBranches, a.Cbz64(Reg(idxReg)))
			}
			a.MovReg64(a64.X17, Reg(idxReg))
			// Cap trip count to 32-bit range so downstream 32-bit shift/loop checks stay exact.
			a.LsrImm(a64.X16, a64.X17, 32, false)
			skipBranches = append(skipBranches, a.Cbnz64(a64.X16))
		} else {
			if plan.cmpOp == irI32GtS {
				a.CmpImm32(Reg(idxReg), 0)
				skipBranches = append(skipBranches, a.Bcond(a64.CondLE))
			} else {
				skipBranches = append(skipBranches, a.Cbz32(Reg(idxReg)))
			}
			a.MovReg32(a64.X17, Reg(idxReg))
		}
	} else if plan.is64 {
		if limIsConst {
			a.MovImm64(a64.X16, uint64(limConstVal))
		} else {
			a.MovReg64(a64.X16, limReg)
		}
		a.CmpReg64(Reg(idxReg), a64.X16)
		switch plan.cmpOp {
		case irI64LtS:
			skipBranches = append(skipBranches, a.Bcond(a64.CondGE))
			a.CmpImm64(Reg(idxReg), 0)
			skipBranches = append(skipBranches, a.Bcond(a64.CondLT))
		case irI64LeS:
			skipBranches = append(skipBranches, a.Bcond(a64.CondGT))
			a.CmpImm64(Reg(idxReg), 0)
			skipBranches = append(skipBranches, a.Bcond(a64.CondLT))
			a.AddImm64(a64.X16, a64.X16, 1)
			a.CmpImm64(a64.X16, 0)
			skipBranches = append(skipBranches, a.Bcond(a64.CondLT))
		case irI64LeU:
			skipBranches = append(skipBranches, a.Bcond(a64.CondHI))
			a.AddImm64(a64.X16, a64.X16, 1)
			skipBranches = append(skipBranches, a.Cbz64(a64.X16))
		case irI64Ne:
			skipBranches = append(skipBranches, a.Bcond(a64.CondEQ))
		default:
			skipBranches = append(skipBranches, a.Bcond(a64.CondCS))
		}
		a.Sub64(a64.X17, a64.X16, Reg(idxReg))
		if plan.step == 4 {
			if plan.cmpOp == irI64Ne {
				a.TstImm64(a64.X17, 3)
				skipBranches = append(skipBranches, a.Bcond(a64.CondNE))
			}
			a.LsrImm(a64.X17, a64.X17, 2, false)
		}
		a.LsrImm(a64.X16, a64.X17, 32, false)
		skipBranches = append(skipBranches, a.Cbnz64(a64.X16))
	} else {
		if limIsConst {
			a.MovImm32(a64.X16, int32(limConstVal))
		} else {
			a.MovReg32(a64.X16, limReg)
		}
		a.CmpReg32(Reg(idxReg), a64.X16)
		switch plan.cmpOp {
		case irI32LtS:
			skipBranches = append(skipBranches, a.Bcond(a64.CondGE))
			a.CmpImm32(Reg(idxReg), 0)
			skipBranches = append(skipBranches, a.Bcond(a64.CondLT))
		case irI32LeS:
			skipBranches = append(skipBranches, a.Bcond(a64.CondGT))
			a.CmpImm32(Reg(idxReg), 0)
			skipBranches = append(skipBranches, a.Bcond(a64.CondLT))
			a.AddImm32(a64.X16, a64.X16, 1)
			a.CmpImm32(a64.X16, 0)
			skipBranches = append(skipBranches, a.Bcond(a64.CondLT))
		case irI32LeU:
			skipBranches = append(skipBranches, a.Bcond(a64.CondHI))
			a.AddImm32(a64.X16, a64.X16, 1)
			a.CmpImm32(a64.X16, 0)
			skipBranches = append(skipBranches, a.Bcond(a64.CondEQ))
		case irI32Ne:
			skipBranches = append(skipBranches, a.Bcond(a64.CondEQ))
		default:
			skipBranches = append(skipBranches, a.Bcond(a64.CondCS))
		}
		// Compute count = (lim - idx) / step.
		a.Sub32(a64.X17, a64.X16, Reg(idxReg))
		if plan.step == 4 {
			// For irI32Ne with step == 4, require (lim - idx) divisible by 4.
			if plan.cmpOp == irI32Ne {
				a.TstImm32(a64.X17, 3)
				skipBranches = append(skipBranches, a.Bcond(a64.CondNE))
			}
			a.LsrImm(a64.X17, a64.X17, 2, true) // 32-bit LSR by 2
		}
	}
	// Check if a 1-block bottom-tested loop can skip the scalar tail completely
	// when idxReg reaches lim (zero remaining iterations), jumping straight to exitBlk.
	var exitBlk uint16 = railIRNoBlock
	canSkipTail := false
	if !plan.twoBlock && plan.nLoopBlks == 1 && plan.nTrapGuards == 0 && plan.cmpOp != irI32LeS && plan.cmpOp != irI32LeU && plan.cmpOp != irI64LeS && plan.cmpOp != irI64LeU {
		hb := &f.Blocks[bid]
		eb := hb.Succ1
		if eb == bid {
			eb = hb.Succ0
		}
		if eb != railIRNoBlock && eb != bid {
			okAll := f.Nodes[plan.idxPhiID].HomeSlot == railIRNoSlot
			allowedNext := make([]uint16, 0, 5)
			checkPhiCoalesced := func(phiID uint16) bool {
				pnd := &f.Nodes[phiID]
				if pnd.Op != irPhi || pnd.PhysReg == t2.RegNone || pnd.HomeSlot != railIRNoSlot {
					return false
				}
				pd := &f.Phis[pnd.Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					inp := f.PhiInputs[pd.InStart+uint32(k)]
					if inp.Pred == bid && inp.Val != railIRNoVal && int(inp.Val) < len(f.Nodes) {
						nn := &f.Nodes[inp.Val]
						if nn.PhysReg == pnd.PhysReg && nn.HomeSlot == railIRNoSlot {
							allowedNext = append(allowedNext, inp.Val)
							return true
						}
					}
				}
				return false
			}
			if okAll {
				_ = checkPhiCoalesced(plan.idxPhiID)
				if plan.ptrBPhiID != railIRNoVal {
					if f.Nodes[plan.ptrBPhiID].HomeSlot != railIRNoSlot {
						okAll = false
					} else {
						_ = checkPhiCoalesced(plan.ptrBPhiID)
					}
				}
				for i := 0; i < plan.nAcc && okAll; i++ {
					if f.Nodes[plan.accs[i].phiID].HomeSlot != railIRNoSlot {
						okAll = false
						break
					}
					_ = checkPhiCoalesced(plan.accs[i].phiID)
				}
			}
			isForbidden := func(v uint16) bool {
				if v == railIRNoVal || int(v) >= len(f.Nodes) {
					return false
				}
				vn := &f.Nodes[v]
				if vn.Dead || vn.Op.IsConst() || vn.Block != bid {
					return false
				}
				for _, okV := range allowedNext {
					if v == okV {
						return false
					}
				}
				return true
			}
			if okAll {
				for _, obid := range f.RPO {
					if obid == bid {
						continue
					}
					ob := &f.Blocks[obid]
					if isForbidden(ob.TermCond) {
						okAll = false
						break
					}
					for _, pnid := range ob.Phis {
						if f.Nodes[pnid].Dead {
							continue
						}
						pd := &f.Phis[f.Nodes[pnid].Arg0]
						for k := uint16(0); k < pd.InCount; k++ {
							if isForbidden(f.PhiInputs[pd.InStart+uint32(k)].Val) {
								okAll = false
								break
							}
						}
						if !okAll {
							break
						}
					}
					if !okAll {
						break
					}
					for _, nid := range ob.Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead || nd.Op.IsConst() {
							continue
						}
						args, nA, extra := f.NodeArgs(nd)
						for i := 0; i < nA; i++ {
							if isForbidden(args[i]) {
								okAll = false
								break
							}
						}
						for _, av := range extra {
							if isForbidden(av) {
								okAll = false
								break
							}
						}
						if !okAll {
							break
						}
					}
					if !okAll {
						break
					}
				}
			}
			if okAll {
				exitBlk = eb
				canSkipTail = true
			}
		}
	}

	// In 1-block bottom-tested mode without tail-skip, require count >= VL+1 so >= 1
	// scalar tail iter handles exact exit registers, phis, and edge moves. In 2-block
	// top-tested mode or with tail-skip, count >= VL (e.g. exact 8-element tiles)
	// runs completely in NEON with zero scalar tail iterations!
	minCount := uint32(5)
	if unroll2x {
		minCount = 9
	}
	if plan.twoBlock || canSkipTail {
		minCount--
	}
	a.CmpImm32(a64.X17, minCount)
	skipBranches = append(skipBranches, a.Bcond(a64.CondCC))

	// Verify all cold trap-exit bounds checks over [firstIV .. lastIV] before
	// entering the NEON reduction loop (bailing to scalar if out of bounds).
	for gi := 0; gi < plan.nTrapGuards; gi++ {
		tg := plan.trapGuards[gi]
		if tg.fromLoad {
			if tg.boundNode == railIRNoVal {
				a.MovImm32(cntGP, int32(tg.addOff))
			} else {
				bn := &f.Nodes[tg.boundNode]
				if bn.Op.IsConst() {
					a.MovImm32(cntGP, int32(uint32(bn.Imm64)))
				} else {
					a.MovReg32(cntGP, Reg(bn.PhysReg))
				}
				if tg.addOff != 0 {
					if tg.addOff <= 4095 {
						a.AddImm32(cntGP, cntGP, tg.addOff)
					} else {
						a.MovImm32(a64.X16, int32(tg.addOff))
						a.Add32(cntGP, cntGP, a64.X16)
					}
				}
			}
			if tg.memOff != 0 {
				a.MovImm64(a64.X16, uint64(tg.memOff))
				a.Add64(cntGP, cntGP, a64.X16)
			}
			// Verify [cntGP, cntGP+4) is in bounds of current Wasm memory before loading.
			e.f.ld64(a64.X16, a64.X26, -int32(bdCurBytes))
			a.SubsImm64(a64.X16, a64.X16, 4)
			skipBranches = append(skipBranches, a.Bcond(a64.CondCC))
			a.CmpReg64(cntGP, a64.X16)
			skipBranches = append(skipBranches, a.Bcond(a64.CondHI))
			a.Add64(a64.X16, a64.X26, cntGP)
			a.Load32(cntGP, a64.X16, 0)
			if tg.shrShift != 0 {
				a.LsrImm(cntGP, cntGP, tg.shrShift, true)
			}
			if tg.subConst != 0 {
				if tg.subConst > 0 && tg.subConst <= 4095 {
					a.SubImm32(cntGP, cntGP, uint32(tg.subConst))
				} else if tg.subConst < 0 && tg.subConst >= -4095 {
					a.AddImm32(cntGP, cntGP, uint32(-tg.subConst))
				} else {
					a.MovImm32(a64.X16, tg.subConst)
					a.Sub32(cntGP, cntGP, a64.X16)
				}
			}
		} else {
			bn := &f.Nodes[tg.boundNode]
			if bn.Op.IsConst() {
				a.MovImm32(cntGP, int32(uint32(bn.Imm64)))
			} else {
				a.MovReg32(cntGP, Reg(bn.PhysReg))
			}
		}
		ivReg := idxReg
		ivStep := plan.step
		if tg.ivIdx == 1 {
			ivReg = t2.Reg(ptrBReg)
			ivStep = plan.ptrBStep
		}
		if tg.ivAdd == 0 {
			a.MovReg32(a64.X16, Reg(ivReg))
		} else if tg.ivAdd > 0 && tg.ivAdd <= 4095 {
			a.AddImm32(a64.X16, Reg(ivReg), uint32(tg.ivAdd))
		} else if tg.ivAdd < 0 && tg.ivAdd >= -4095 {
			a.SubImm32(a64.X16, Reg(ivReg), uint32(-tg.ivAdd))
		} else {
			a.MovImm32(a64.X16, tg.ivAdd)
			a.Add32(a64.X16, Reg(ivReg), a64.X16)
		}
		if tg.isSigned {
			a.Sxtw(a64.X16, a64.X16)
			a.Sxtw(cntGP, cntGP)
		}
		a.SubImm64(a64.X17, a64.X17, 1)
		if ivStep == 1 {
			a.Add64(a64.X16, a64.X16, a64.X17)
		} else if ivStep == 2 {
			a.AddShiftedReg(a64.X16, a64.X16, a64.X17, a64.RegShiftLSL, 1, false)
		} else {
			a.AddShiftedReg(a64.X16, a64.X16, a64.X17, a64.RegShiftLSL, 2, false)
		}
		a.AddImm64(a64.X17, a64.X17, 1)
		a.CmpReg64(a64.X16, cntGP)
		if tg.isSigned {
			if tg.isLe {
				skipBranches = append(skipBranches, a.Bcond(a64.CondGT))
			} else {
				skipBranches = append(skipBranches, a.Bcond(a64.CondGE))
			}
		} else {
			if tg.isLe {
				skipBranches = append(skipBranches, a.Bcond(a64.CondHI))
			} else {
				skipBranches = append(skipBranches, a.Bcond(a64.CondCS))
			}
		}
	}

	// Check unsigned address wraparound (and explicit memory bounds when !guardMode || MemAddr64)
	// over the exact accessed range.
	// For loads with a dedicated loadPtrReg, store startAddr directly into ptrR
	// and convert to host pointer in-place so the prologue never computes base+idx twice.
	mem64 := plan.is64
	explicitBounds := !e.f.guardMode || mem64
	for _, ld := range plan.loads {
		ldIdxReg := idxReg
		ldStep := plan.step
		if ld.usePtrB {
			ldIdxReg = t2.Reg(ptrBReg)
			ldStep = plan.ptrBStep
		}
		scale := ld.elemSz
		if ldStep == 4 {
			scale = 1
		}
		addrDst := cntGP
		ptrR, hasPtrR := loadPtrReg[ld.nodeID]
		if hasPtrR {
			addrDst = ptrR
		}
		if mem64 {
			if ld.baseNode != railIRNoVal {
				bn := &f.Nodes[ld.baseNode]
				if bn.Op == irHostBase {
					a.Sub64(addrDst, Reg(bn.PhysReg), a64.X26)
				} else if ld.baseShift != 0 {
					a.LslImm(addrDst, Reg(bn.PhysReg), ld.baseShift, false)
				} else {
					a.MovReg64(addrDst, Reg(bn.PhysReg))
				}
				if scale == 1 {
					a.Add64(addrDst, addrDst, Reg(ldIdxReg))
				} else if scale == 2 {
					a.AddShiftedReg(addrDst, addrDst, Reg(ldIdxReg), a64.RegShiftLSL, 1, false)
				} else {
					a.AddShiftedReg(addrDst, addrDst, Reg(ldIdxReg), a64.RegShiftLSL, 2, false)
				}
			} else if scale == 1 {
				a.MovReg64(addrDst, Reg(ldIdxReg))
			} else if scale == 2 {
				a.LslImm(addrDst, Reg(ldIdxReg), 1, false)
			} else {
				a.LslImm(addrDst, Reg(ldIdxReg), 2, false)
			}
			if ld.off != 0 {
				if ld.off > 0 && ld.off <= 4095 {
					a.AddImm64(addrDst, addrDst, uint32(ld.off))
				} else {
					a.MovImm64(a64.X16, uint64(ld.off))
					a.Add64(addrDst, addrDst, a64.X16)
				}
			}
			// byteSpan = count * elemSz; require startAddr + byteSpan does not overflow 64-bit and <= memSizeReg.
			if ld.elemSz == 1 {
				a.MovReg64(a64.X16, a64.X17)
			} else if ld.elemSz == 2 {
				a.LslImm(a64.X16, a64.X17, 1, false)
			} else {
				a.LslImm(a64.X16, a64.X17, 2, false)
			}
			a.Adds64(a64.X16, addrDst, a64.X16)
			skipBranches = append(skipBranches, a.Bcond(a64.CondCS))
			a.CmpReg64(a64.X16, e.f.memSizeReg)
			skipBranches = append(skipBranches, a.Bcond(a64.CondHI))
			if hasPtrR {
				a.Add64(ptrR, a64.X26, ptrR)
			}
			continue
		}
		if ld.baseNode != railIRNoVal {
			bn := &f.Nodes[ld.baseNode]
			if bn.Op == irHostBase {
				a.Sub64(addrDst, Reg(bn.PhysReg), a64.X26)
			} else if ld.baseShift != 0 {
				a.LslImm(addrDst, Reg(bn.PhysReg), ld.baseShift, true)
			} else {
				a.MovReg32(addrDst, Reg(bn.PhysReg))
			}
			if scale == 1 {
				a.Add32(addrDst, addrDst, Reg(ldIdxReg))
			} else if scale == 2 {
				a.AddShiftedReg(addrDst, addrDst, Reg(ldIdxReg), a64.RegShiftLSL, 1, true)
			} else {
				a.AddShiftedReg(addrDst, addrDst, Reg(ldIdxReg), a64.RegShiftLSL, 2, true)
			}
		} else if scale == 1 {
			a.MovReg32(addrDst, Reg(ldIdxReg))
		} else if scale == 2 {
			a.LslImm(addrDst, Reg(ldIdxReg), 1, true)
		} else {
			a.LslImm(addrDst, Reg(ldIdxReg), 2, true)
		}
		if ld.off != 0 {
			if ld.off > 0 && ld.off <= 4095 {
				a.AddImm32(addrDst, addrDst, uint32(ld.off))
			} else if ld.off < 0 && ld.off >= -4095 {
				a.SubImm32(addrDst, addrDst, uint32(-ld.off))
			} else {
				a.MovImm32(a64.X16, int32(ld.off))
				a.Add32(addrDst, addrDst, a64.X16)
			}
		}
		// Check 32-bit wraparound of the 32-bit index expression across [0 .. count-1].
		a.SubImm32(a64.X16, a64.X17, 1)
		if ld.elemSz == 1 {
			a.Add64(a64.X16, addrDst, a64.X16)
		} else if ld.elemSz == 2 {
			a.AddShiftedReg(a64.X16, addrDst, a64.X16, a64.RegShiftLSL, 1, false)
			a.AddImm64(a64.X16, a64.X16, 1)
		} else {
			a.AddShiftedReg(a64.X16, addrDst, a64.X16, a64.RegShiftLSL, 2, false)
			a.AddImm64(a64.X16, a64.X16, 3)
		}
		a.LsrImm(a64.X16, a64.X16, 32, false)
		skipBranches = append(skipBranches, a.Cbnz64(a64.X16))
		// Apply non-wrapping memarg.offset in 64-bit and verify exact Wasm memory bounds.
		if ld.memOff != 0 {
			a.MovImm32(a64.X16, int32(ld.memOff))
			a.Add64(addrDst, addrDst, a64.X16)
		}
		if ld.elemSz == 1 {
			a.Add64(addrDst, addrDst, a64.X17)
		} else if ld.elemSz == 2 {
			a.AddShiftedReg(addrDst, addrDst, a64.X17, a64.RegShiftLSL, 1, false)
		} else {
			a.AddShiftedReg(addrDst, addrDst, a64.X17, a64.RegShiftLSL, 2, false)
		}
		if explicitBounds && e.f.memSizeReg != regNone {
			a.CmpReg64(addrDst, e.f.memSizeReg)
		} else {
			e.f.ld64(a64.X16, a64.X26, -int32(bdCurBytes))
			a.CmpReg64(addrDst, a64.X16)
		}
		skipBranches = append(skipBranches, a.Bcond(a64.CondHI))
		if hasPtrR {
			if ld.elemSz == 1 {
				a.Sub64(ptrR, ptrR, a64.X17)
			} else if ld.elemSz == 2 {
				a.SubShiftedReg(ptrR, ptrR, a64.X17, a64.RegShiftLSL, 1, false)
			} else {
				a.SubShiftedReg(ptrR, ptrR, a64.X17, a64.RegShiftLSL, 2, false)
			}
			a.Add64(ptrR, a64.X26, ptrR)
		}
	}

	// Compute vecIters directly from X17 (already holding (lim - idx) / step)!
	// In 1-block bottom-tested mode without tail-skip, subtract 1 to leave 1..VL scalar tail iters.
	vecShift := uint8(2)
	if unroll2x {
		vecShift = 3
	}
	if !plan.twoBlock && !canSkipTail {
		a.SubImm32(cntGP, a64.X17, 1)
		a.LsrImm(cntGP, cntGP, vecShift, true)
	} else {
		a.LsrImm(cntGP, a64.X17, vecShift, true)
	}

	// Pre-broadcast loop-invariant values and constants into their assigned vector registers.
	loadMap := make(map[uint16]neonRedLoadSpec, len(plan.loads))
	for _, ld := range plan.loads {
		loadMap[ld.nodeID] = ld
	}
	for _, nid := range plan.dagOrder {
		nd := &f.Nodes[nid]
		vr := dagReg[nid]
		if nid == plan.idxPhiID {
			a.NeonDupGprS(vr, Reg(idxReg))
			for lane := byte(1); lane < 4; lane++ {
				a.AddImm32(a64.X16, Reg(idxReg), uint32(int64(lane)*plan.step))
				a.NeonInsS(vr, a64.X16, lane)
			}
		} else if nd.Op.IsConst() {
			c := int32(nd.Imm64)
			if c == 0 {
				a.Eor16b(vr, vr, vr)
			} else {
				a.MovImm32(a64.X16, c)
				a.NeonDupGprS(vr, a64.X16)
			}
		} else if !plan.inLoop(nd.Block) {
			a.NeonDupGprS(vr, Reg(nd.PhysReg))
		}
	}

	// Initialize vector accumulators to neutral identity elements!
	initVecAcc := func(va a64.Reg, op neonRedAccOp, ar a64.Reg) {
		switch op {
		case neonRedSum, neonRedSumU64, neonRedSumS64, neonRedSumMulU64, neonRedXor, neonRedOr:
			a.Eor16b(va, va, va) // 0
		case neonRedAnd:
			a.MovImm32(a64.X16, -1)
			a.NeonDupGprS(va, a64.X16)
		case neonRedMinS, neonRedMaxS, neonRedMinU, neonRedMaxU:
			a.NeonDupGprS(va, ar)
		}
	}
	for i := 0; i < plan.nAcc; i++ {
		initVecAcc(vAcc[i], plan.accs[i].op, accRegs[i])
		if unroll2x {
			initVecAcc(vAccB[i], plan.accs[i].op, accRegs[i])
		}
	}

	// If there is exactly one un-pinned load and idxPhi is not in the DAG (so the
	// vector loop body and latch never touch X16), pin that load's 64-bit host pointer
	// in X16 to avoid recomputing base+idx*scale+off inside the loop body!
	var unpinnedLoadID uint16 = railIRNoVal
	unpinnedCount := 0
	for _, ld := range plan.loads {
		if _, ok := loadPtrReg[ld.nodeID]; !ok {
			unpinnedLoadID = ld.nodeID
			unpinnedCount++
		}
	}
	if unpinnedCount == 1 && !idxInDAG {
		ld := loadMap[unpinnedLoadID]
		ldIdxReg := idxReg
		ldStep := plan.step
		if ld.usePtrB {
			ldIdxReg = t2.Reg(ptrBReg)
			ldStep = plan.ptrBStep
		}
		scale := ld.elemSz
		if ldStep == 4 {
			scale = 1
		}
		if ld.baseNode != railIRNoVal {
			bn := &f.Nodes[ld.baseNode]
			if bn.Op == irHostBase {
				a.Sub64(a64.X17, Reg(bn.PhysReg), a64.X26)
			} else if ld.baseShift != 0 {
				a.LslImm(a64.X17, Reg(bn.PhysReg), ld.baseShift, true)
			} else {
				a.MovReg32(a64.X17, Reg(bn.PhysReg))
			}
			if scale == 1 {
				a.Add32(a64.X17, a64.X17, Reg(ldIdxReg))
			} else if scale == 2 {
				a.AddShiftedReg(a64.X17, a64.X17, Reg(ldIdxReg), a64.RegShiftLSL, 1, true)
			} else {
				a.AddShiftedReg(a64.X17, a64.X17, Reg(ldIdxReg), a64.RegShiftLSL, 2, true)
			}
		} else if scale == 1 {
			a.MovReg32(a64.X17, Reg(ldIdxReg))
		} else if scale == 2 {
			a.LslImm(a64.X17, Reg(ldIdxReg), 1, true)
		} else {
			a.LslImm(a64.X17, Reg(ldIdxReg), 2, true)
		}
		if ld.off != 0 {
			if ld.off > 0 && ld.off <= 4095 {
				a.AddImm32(a64.X17, a64.X17, uint32(ld.off))
			} else if ld.off < 0 && ld.off >= -4095 {
				a.SubImm32(a64.X17, a64.X17, uint32(-ld.off))
			} else {
				a.MovImm32(a64.X16, int32(ld.off))
				a.Add32(a64.X17, a64.X17, a64.X16)
			}
		}
		if ld.memOff != 0 {
			a.MovImm32(a64.X16, int32(ld.memOff))
			a.Add64(a64.X17, a64.X17, a64.X16)
		}
		a.Add64(a64.X16, a64.X26, a64.X17)
		loadPtrReg[unpinnedLoadID] = a64.X16
	}

	emitDAGChunk := func(laneByteOff int64, curAcc *[4]a64.Reg) {
		for _, nid := range plan.dagOrder {
			nd := &f.Nodes[nid]
			vr := dagReg[nid]
			if nid == plan.idxPhiID || nd.Op.IsConst() || !plan.inLoop(nd.Block) || skipDAG[nid] {
				continue
			}
			if srcX, ok := absSrc[nid]; ok {
				a.NeonAbsS(vr, dagReg[srcX])
				continue
			}
			switch nd.Op {
			case irLoad:
				ld := loadMap[nid]
				ldIdxReg := idxReg
				ldStep := plan.step
				if ld.usePtrB {
					ldIdxReg = t2.Reg(ptrBReg)
					ldStep = plan.ptrBStep
				}
				scale := ld.elemSz
				if ldStep == 4 {
					scale = 1
				}
				effMem := int64(ld.memOff) + laneByteOff*ld.elemSz
				basePtr := a64.X16
				disp := int32(0)
				if ptrR, ok := loadPtrReg[nid]; ok {
					basePtr = ptrR
					disp = int32(laneByteOff * ld.elemSz)
				} else if plan.cmpOp != irI32Ne && ld.baseNode == railIRNoVal && ld.off == 0 && effMem >= 0 && effMem <= 4095 && (effMem%16 == 0 || (ld.memKind != irMemI32 && effMem%8 == 0)) {
					if scale == 1 {
						a.AddExtUXTW(a64.X16, a64.X26, Reg(ldIdxReg))
					} else if scale == 2 {
						a.LslImm(a64.X17, Reg(ldIdxReg), 1, true)
						a.AddExtUXTW(a64.X16, a64.X26, a64.X17)
					} else {
						a.LslImm(a64.X17, Reg(ldIdxReg), 2, true)
						a.AddExtUXTW(a64.X16, a64.X26, a64.X17)
					}
					disp = int32(effMem)
				} else {
					if ld.baseNode != railIRNoVal {
						bn := &f.Nodes[ld.baseNode]
						if bn.Op == irHostBase {
							a.Sub64(a64.X17, Reg(bn.PhysReg), a64.X26)
						} else if ld.baseShift != 0 {
							a.LslImm(a64.X17, Reg(bn.PhysReg), ld.baseShift, true)
						} else {
							a.MovReg32(a64.X17, Reg(bn.PhysReg))
						}
						if scale == 1 {
							a.Add32(a64.X17, a64.X17, Reg(ldIdxReg))
						} else if scale == 2 {
							a.AddShiftedReg(a64.X17, a64.X17, Reg(ldIdxReg), a64.RegShiftLSL, 1, true)
						} else {
							a.AddShiftedReg(a64.X17, a64.X17, Reg(ldIdxReg), a64.RegShiftLSL, 2, true)
						}
					} else {
						if scale == 1 {
							a.MovReg32(a64.X17, Reg(ldIdxReg))
						} else if scale == 2 {
							a.LslImm(a64.X17, Reg(ldIdxReg), 1, true)
						} else {
							a.LslImm(a64.X17, Reg(ldIdxReg), 2, true)
						}
					}
					if ld.off != 0 {
						if ld.off > 0 && ld.off <= 4095 {
							a.AddImm32(a64.X17, a64.X17, uint32(ld.off))
						} else if ld.off < 0 && ld.off >= -4095 {
							a.SubImm32(a64.X17, a64.X17, uint32(-ld.off))
						} else {
							a.MovImm32(a64.X16, int32(ld.off))
							a.Add32(a64.X17, a64.X17, a64.X16)
						}
					}
					if effMem != 0 {
						if effMem > 0 && effMem <= 4095 {
							a.AddImm64(a64.X17, a64.X17, uint32(effMem))
						} else {
							a.MovImm64(a64.X16, uint64(effMem))
							a.Add64(a64.X17, a64.X17, a64.X16)
						}
					}
					a.Add64(a64.X16, a64.X26, a64.X17)
				}
				switch ld.memKind {
				case irMemI32:
					a.LdrQ(vr, basePtr, disp)
				case irMemI16U:
					a.LdrD(vr, basePtr, disp)
					a.NeonUxtlSfromH(vr, vr)
				case irMemI16S:
					a.LdrD(vr, basePtr, disp)
					a.NeonSxtlSfromH(vr, vr)
				case irMemI8U:
					a.LdrS(vr, basePtr, disp)
					a.NeonUxtlHfromB(vr, vr)
					a.NeonUxtlSfromH(vr, vr)
				case irMemI8S:
					a.LdrS(vr, basePtr, disp)
					a.NeonSxtlHfromB(vr, vr)
					a.NeonSxtlSfromH(vr, vr)
				}
			case irCopy:
				src := dagReg[nd.Arg0]
				if vr != src {
					a.Orr16b(vr, src, src)
				}
			case irI32Add:
				a.NeonAddS(vr, dagReg[nd.Arg0], dagReg[nd.Arg1])
			case irI32Sub:
				a.NeonSubS(vr, dagReg[nd.Arg0], dagReg[nd.Arg1])
			case irI32Mul:
				a.NeonMulS(vr, dagReg[nd.Arg0], dagReg[nd.Arg1])
			case irI32Umulh:
				r0, r1 := dagReg[nd.Arg0], dagReg[nd.Arg1]
				a.NeonUmullDfromS(vTmp0, r0, r1)
				a.NeonUmull2DfromS(vTmp1, r0, r1)
				a.NeonUzp2S(vr, vTmp0, vTmp1)
				if nd.Sub != 0 {
					a.NeonUshrS(vr, vr, nd.Sub)
				}
			case irI32Smulh:
				r0, r1 := dagReg[nd.Arg0], dagReg[nd.Arg1]
				a.NeonSmullDfromS(vTmp0, r0, r1)
				a.NeonSmull2DfromS(vTmp1, r0, r1)
				a.NeonUzp2S(vr, vTmp0, vTmp1)
				if nd.Sub != 0 {
					a.NeonSshrS(vr, vr, nd.Sub)
				}
			case irI32And:
				a.NeonAnd16b(vr, dagReg[nd.Arg0], dagReg[nd.Arg1])
			case irI32Or:
				a.NeonOrr16b(vr, dagReg[nd.Arg0], dagReg[nd.Arg1])
			case irI32Xor:
				a.NeonEor16b(vr, dagReg[nd.Arg0], dagReg[nd.Arg1])
			case irI32Shl:
				sh := uint8(f.Nodes[nd.Arg1].Imm64 & 31)
				if sh == 0 {
					a.Orr16b(vr, dagReg[nd.Arg0], dagReg[nd.Arg0])
				} else {
					a.NeonShlS(vr, dagReg[nd.Arg0], sh)
				}
			case irI32ShrS:
				sh := uint8(f.Nodes[nd.Arg1].Imm64 & 31)
				if sh == 0 {
					a.Orr16b(vr, dagReg[nd.Arg0], dagReg[nd.Arg0])
				} else {
					a.NeonSshrS(vr, dagReg[nd.Arg0], sh)
				}
			case irI32ShrU:
				sh := uint8(f.Nodes[nd.Arg1].Imm64 & 31)
				if sh == 0 {
					a.Orr16b(vr, dagReg[nd.Arg0], dagReg[nd.Arg0])
				} else {
					a.NeonUshrS(vr, dagReg[nd.Arg0], sh)
				}
			case irI32Eqz:
				a.NeonCmeqZero(vr, dagReg[nd.Arg0], 4)
				if !rawMaskCmp[nid] {
					a.NeonUshrS(vr, vr, 31)
				}
			case irI32Eq:
				a.NeonCmeqS(vr, dagReg[nd.Arg0], dagReg[nd.Arg1])
				if !rawMaskCmp[nid] {
					a.NeonUshrS(vr, vr, 31)
				}
			case irI32Ne:
				a.NeonCmeqS(vr, dagReg[nd.Arg0], dagReg[nd.Arg1])
				a.NeonNot16b(vr, vr)
				if !rawMaskCmp[nid] {
					a.NeonUshrS(vr, vr, 31)
				}
			case irI32GtS:
				a.NeonCmgtS(vr, dagReg[nd.Arg0], dagReg[nd.Arg1])
				if !rawMaskCmp[nid] {
					a.NeonUshrS(vr, vr, 31)
				}
			case irI32GeS:
				a.NeonCmgeS(vr, dagReg[nd.Arg0], dagReg[nd.Arg1])
				if !rawMaskCmp[nid] {
					a.NeonUshrS(vr, vr, 31)
				}
			case irI32LtS:
				a.NeonCmgtS(vr, dagReg[nd.Arg1], dagReg[nd.Arg0])
				if !rawMaskCmp[nid] {
					a.NeonUshrS(vr, vr, 31)
				}
			case irI32LeS:
				a.NeonCmgeS(vr, dagReg[nd.Arg1], dagReg[nd.Arg0])
				if !rawMaskCmp[nid] {
					a.NeonUshrS(vr, vr, 31)
				}
			case irI32GtU:
				a.NeonCmhiS(vr, dagReg[nd.Arg0], dagReg[nd.Arg1])
				if !rawMaskCmp[nid] {
					a.NeonUshrS(vr, vr, 31)
				}
			case irI32GeU:
				a.NeonCmhsS(vr, dagReg[nd.Arg0], dagReg[nd.Arg1])
				if !rawMaskCmp[nid] {
					a.NeonUshrS(vr, vr, 31)
				}
			case irI32LtU:
				a.NeonCmhiS(vr, dagReg[nd.Arg1], dagReg[nd.Arg0])
				if !rawMaskCmp[nid] {
					a.NeonUshrS(vr, vr, 31)
				}
			case irI32LeU:
				a.NeonCmhsS(vr, dagReg[nd.Arg1], dagReg[nd.Arg0])
				if !rawMaskCmp[nid] {
					a.NeonUshrS(vr, vr, 31)
				}
			case irSelect:
				a.NeonCmeqZero(vTmp0, dagReg[nd.Arg2], 4)
				a.NeonNot16b(vTmp0, vTmp0)
				if vr != vTmp0 {
					a.Orr16b(vr, vTmp0, vTmp0)
				}
				a.NeonBsl16b(vr, dagReg[nd.Arg0], dagReg[nd.Arg1])
			}
		}

		// Accumulate each lane into curAcc[i]!
		var lastMaskCond uint16 = railIRNoVal
		var lastMaskTrue bool
		var lastMaskBit0 bool
		for i := 0; i < plan.nAcc; i++ {
			acc := plan.accs[i]
			va := curAcc[i]
			ve := dagReg[acc.exprRoot]
			if acc.condRoot == railIRNoVal {
				switch acc.op {
				case neonRedSum:
					if mid, ok := fusedMlaAcc[i]; ok {
						mnd := &f.Nodes[mid]
						a.NeonMlaS(va, dagReg[mnd.Arg0], dagReg[mnd.Arg1])
					} else if rawMaskCmp[acc.exprRoot] {
						a.NeonSubS(va, va, ve)
					} else {
						a.NeonAddS(va, va, ve)
					}
				case neonRedSumU64:
					a.NeonUadalpDfromS(va, ve)
				case neonRedSumS64:
					a.NeonSadalpDfromS(va, ve)
				case neonRedSumMulU64:
					ve2 := dagReg[acc.exprRoot2]
					a.NeonUmlalDfromS(va, ve, ve2)
					a.NeonUmlal2DfromS(va, ve, ve2)
				case neonRedXor:
					a.NeonEor16b(va, va, ve)
				case neonRedOr:
					a.NeonOrr16b(va, va, ve)
				case neonRedAnd:
					a.NeonAnd16b(va, va, ve)
				case neonRedMinS:
					a.NeonSminS(va, va, ve)
				case neonRedMaxS:
					a.NeonSmaxS(va, va, ve)
				case neonRedMinU:
					a.NeonUminS(va, va, ve)
				case neonRedMaxU:
					a.NeonUmaxS(va, va, ve)
				}
			} else {
				if acc.condRoot != lastMaskCond || acc.condTrue != lastMaskTrue || acc.condBit0 != lastMaskBit0 {
					if acc.condBit0 {
						// Test (cond & 1) != 0: (cond << 31) >>s 31 yields 0xFFFFFFFF iff bit 0 is set.
						a.NeonShlS(vTmp0, dagReg[acc.condRoot], 31)
						a.NeonSshrS(vTmp0, vTmp0, 31)
						if !acc.condTrue {
							a.NeonNot16b(vTmp0, vTmp0)
						}
					} else {
						a.NeonCmeqZero(vTmp0, dagReg[acc.condRoot], 4)
						if acc.condTrue {
							a.NeonNot16b(vTmp0, vTmp0)
						}
					}
					lastMaskCond = acc.condRoot
					lastMaskTrue = acc.condTrue
					lastMaskBit0 = acc.condBit0
				}
				switch acc.op {
				case neonRedSum:
					a.NeonAnd16b(vTmp1, ve, vTmp0)
					a.NeonAddS(va, va, vTmp1)
				case neonRedSumU64:
					a.NeonAnd16b(vTmp1, ve, vTmp0)
					a.NeonUadalpDfromS(va, vTmp1)
				case neonRedSumS64:
					a.NeonAnd16b(vTmp1, ve, vTmp0)
					a.NeonSadalpDfromS(va, vTmp1)
				case neonRedSumMulU64:
					ve2 := dagReg[acc.exprRoot2]
					a.NeonAnd16b(vTmp1, ve, vTmp0)
					a.NeonUmlalDfromS(va, vTmp1, ve2)
					a.NeonUmlal2DfromS(va, vTmp1, ve2)
				case neonRedXor:
					a.NeonAnd16b(vTmp1, ve, vTmp0)
					a.NeonEor16b(va, va, vTmp1)
				case neonRedOr:
					a.NeonAnd16b(vTmp1, ve, vTmp0)
					a.NeonOrr16b(va, va, vTmp1)
				case neonRedAnd:
					a.NeonNot16b(vTmp1, vTmp0)
					a.NeonOrr16b(vTmp1, ve, vTmp1)
					a.NeonAnd16b(va, va, vTmp1)
				case neonRedMinS:
					a.NeonSminS(vTmp1, va, ve)
					a.NeonBsl16b(vTmp0, vTmp1, va)
					a.Orr16b(va, vTmp0, vTmp0)
					lastMaskCond = railIRNoVal
				case neonRedMaxS:
					a.NeonSmaxS(vTmp1, va, ve)
					a.NeonBsl16b(vTmp0, vTmp1, va)
					a.Orr16b(va, vTmp0, vTmp0)
					lastMaskCond = railIRNoVal
				case neonRedMinU:
					a.NeonUminS(vTmp1, va, ve)
					a.NeonBsl16b(vTmp0, vTmp1, va)
					a.Orr16b(va, vTmp0, vTmp0)
					lastMaskCond = railIRNoVal
				case neonRedMaxU:
					a.NeonUmaxS(vTmp1, va, ve)
					a.NeonBsl16b(vTmp0, vTmp1, va)
					a.Orr16b(va, vTmp0, vTmp0)
					lastMaskCond = railIRNoVal
				}
			}
		}
	}

	// Vector loop body!
	loopStart := a.Len()
	emitDAGChunk(0, &vAcc)
	if unroll2x {
		emitDAGChunk(4, &vAccB)
	}

	// Advance idxReg (and ptrBReg) by 4*step (1x) or 8*step (2x) (and vIdx if idxPhi is in dagReg).
	vl := int64(4)
	if unroll2x {
		vl = 8
	}
	if plan.negStep {
		if plan.is64 {
			a.SubImm64(Reg(idxReg), Reg(idxReg), uint32(vl))
		} else {
			a.SubImm32(Reg(idxReg), Reg(idxReg), uint32(vl))
		}
	} else {
		adv := uint32(vl * plan.step)
		if plan.is64 {
			a.AddImm64(Reg(idxReg), Reg(idxReg), adv)
		} else {
			a.AddImm32(Reg(idxReg), Reg(idxReg), adv)
		}
		if vIdx, ok := dagReg[plan.idxPhiID]; ok {
			a.MovImm32(a64.X16, int32(adv))
			a.NeonDupGprS(vTmp0, a64.X16)
			a.NeonAddS(vIdx, vIdx, vTmp0)
		}
	}
	if ptrBReg != regNone {
		if plan.is64 {
			a.AddImm64(ptrBReg, ptrBReg, uint32(vl*plan.ptrBStep))
		} else {
			a.AddImm32(ptrBReg, ptrBReg, uint32(vl*plan.ptrBStep))
		}
	}
	for _, ld := range plan.loads {
		if ptrR, ok := loadPtrReg[ld.nodeID]; ok {
			a.AddImm64(ptrR, ptrR, uint32(vl*ld.elemSz))
		}
	}
	a.SubImm64(cntGP, cntGP, 1)
	cbnzAt := a.Cbnz64(cntGP)
	a.PatchBranch19(cbnzAt, loopStart)

	// Merge vAccB into vAcc if 2x unrolled.
	if unroll2x {
		for i := 0; i < plan.nAcc; i++ {
			va, vb := vAcc[i], vAccB[i]
			switch plan.accs[i].op {
			case neonRedSum:
				a.NeonAddS(va, va, vb)
			case neonRedSumU64, neonRedSumS64, neonRedSumMulU64:
				a.NeonAddD(va, va, vb)
			case neonRedXor:
				a.NeonEor16b(va, va, vb)
			case neonRedOr:
				a.NeonOrr16b(va, va, vb)
			case neonRedAnd:
				a.NeonAnd16b(va, va, vb)
			case neonRedMinS:
				a.NeonSminS(va, va, vb)
			case neonRedMaxS:
				a.NeonSmaxS(va, va, vb)
			case neonRedMinU:
				a.NeonUminS(va, va, vb)
			case neonRedMaxU:
				a.NeonUmaxS(va, va, vb)
			}
		}
	}

	// Horizontal reduction of vAcc[i] into scalar accRegs[i]!
	for i := 0; i < plan.nAcc; i++ {
		va := vAcc[i]
		ar := accRegs[i]
		switch plan.accs[i].op {
		case neonRedSum:
			a.NeonAddvS(vTmp0, va)
			a.FmovToGpr(a64.X16, vTmp0, false)
			a.Add32(ar, ar, a64.X16)
		case neonRedSumU64, neonRedSumS64, neonRedSumMulU64:
			a.NeonUmovD(a64.X16, va, 0)
			a.NeonUmovD(a64.X17, va, 1)
			a.Add64(ar, ar, a64.X16)
			a.Add64(ar, ar, a64.X17)
		case neonRedXor:
			for lane := byte(0); lane < 4; lane++ {
				a.NeonUmovS(a64.X16, va, lane)
				a.Eor32(ar, ar, a64.X16)
			}
		case neonRedOr:
			for lane := byte(0); lane < 4; lane++ {
				a.NeonUmovS(a64.X16, va, lane)
				a.Orr32(ar, ar, a64.X16)
			}
		case neonRedAnd:
			for lane := byte(0); lane < 4; lane++ {
				a.NeonUmovS(a64.X16, va, lane)
				a.And32(ar, ar, a64.X16)
			}
		case neonRedMinS, neonRedMaxS, neonRedMinU, neonRedMaxU:
			var cc a64.Cond
			switch plan.accs[i].op {
			case neonRedMinS:
				cc = a64.CondLT
			case neonRedMaxS:
				cc = a64.CondGT
			case neonRedMinU:
				cc = a64.CondCC
			case neonRedMaxU:
				cc = a64.CondHI
			}
			for lane := byte(0); lane < 4; lane++ {
				a.NeonUmovS(a64.X16, va, lane)
				a.CmpReg32(a64.X16, ar)
				a.Csel32(ar, a64.X16, ar, cc)
			}
		}
	}

	if canSkipTail {
		if plan.is64 {
			if limIsConst {
				a.MovImm64(a64.X16, uint64(limConstVal))
				a.CmpReg64(Reg(idxReg), a64.X16)
			} else {
				a.CmpReg64(Reg(idxReg), limReg)
			}
		} else {
			if limIsConst {
				a.MovImm32(a64.X16, int32(limConstVal))
				a.CmpReg32(Reg(idxReg), a64.X16)
			} else {
				a.CmpReg32(Reg(idxReg), limReg)
			}
		}
		gpM, fpM := e.collectEdgeMoves(bid, exitBlk)
		if len(gpM) == 0 && len(fpM) == 0 {
			bEq := a.Bcond(a64.CondEQ)
			e.branchPatches = append(e.branchPatches, irBranchPatch{
				at:      bEq,
				target:  exitBlk,
				isB19:   true,
				stubIdx: -1,
			})
		} else {
			bNe := a.Bcond(a64.CondNE)
			e.emitEdgeMoves(bid, exitBlk)
			bExit := a.Branch()
			e.branchPatches = append(e.branchPatches, irBranchPatch{
				at:      bExit,
				target:  exitBlk,
				isB19:   false,
				stubIdx: -1,
			})
			a.PatchBranch19(bNe, a.Len())
		}
	}

	scalarOff := a.Len()
	for _, br := range skipBranches {
		a.PatchBranch19(br, scalarOff)
	}
	return scalarOff
}
