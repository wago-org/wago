// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import "math/bits"

// peepholeRangeChecks folds paired constant-bound comparisons on the same SSA
// value into a single unsigned range check:
//
//	(x >=u lo) & (x <=u hi)  ->  (x - lo) <=u (hi - lo)
//	(x >=s lo) & (x <=s hi)  ->  (x - lo) <=u uint(hi - lo)
//	(x <u  lo) | (x >u  hi)  ->  (x - lo) >u  (hi - lo)
//	(x <s  lo) | (x >s  hi)  ->  (x - lo) >u  uint(hi - lo)
//
// (plus strict < / > variants and reversed operand orders, for both i32 and i64).
func (f *irFunc) peepholeRangeChecks() {
	nNodes := len(f.nodes)
	if nNodes < 4 || nNodes >= railIRMaxNodes-16 {
		return
	}

	type cmpBound struct {
		x      uint16
		is64   bool
		signed bool
		isLo   bool // true: x >= bound (for AND) or x < bound (for OR); false: x <= bound (AND) or x > bound (OR)
		val    uint64
	}

	// parseBound extracts a normalized inclusive bound for AND (`wantLoHi=true`:
	// x >= lo or x <= hi) or exclusive outside bound for OR (`wantLoHi=false`:
	// x < lo or x > hi).
	parseBound := func(cid uint16, wantInside bool) (cmpBound, bool) {
		if cid == railIRNoVal || int(cid) >= len(f.nodes) {
			return cmpBound{}, false
		}
		cn := &f.nodes[cid]
		if cn.dead || cn.arg0 == railIRNoVal || cn.arg1 == railIRNoVal ||
			int(cn.arg0) >= len(f.nodes) || int(cn.arg1) >= len(f.nodes) {
			return cmpBound{}, false
		}
		op := cn.op
		var is64 bool
		switch op {
		case irI32LtU, irI32LeU, irI32GtU, irI32GeU, irI32LtS, irI32LeS, irI32GtS, irI32GeS:
			is64 = false
		case irI64LtU, irI64LeU, irI64GtU, irI64GeU, irI64LtS, irI64LeS, irI64GtS, irI64GeS:
			is64 = true
		default:
			return cmpBound{}, false
		}
		a0, a1 := &f.nodes[cn.arg0], &f.nodes[cn.arg1]
		var x uint16
		var c uint64
		swapped := false
		if !is64 && a1.op == irConstI32 && !a0.op.isConst() {
			x, c = cn.arg0, uint64(uint32(a1.imm64))
		} else if !is64 && a0.op == irConstI32 && !a1.op.isConst() {
			x, c, swapped = cn.arg1, uint64(uint32(a0.imm64)), true
		} else if is64 && a1.op == irConstI64 && !a0.op.isConst() {
			x, c = cn.arg0, a1.imm64
		} else if is64 && a0.op == irConstI64 && !a1.op.isConst() {
			x, c, swapped = cn.arg1, a0.imm64, true
		} else {
			return cmpBound{}, false
		}
		if swapped {
			switch op {
			case irI32LtU:
				op = irI32GtU
			case irI32LeU:
				op = irI32GeU
			case irI32GtU:
				op = irI32LtU
			case irI32GeU:
				op = irI32LeU
			case irI32LtS:
				op = irI32GtS
			case irI32LeS:
				op = irI32GeS
			case irI32GtS:
				op = irI32LtS
			case irI32GeS:
				op = irI32LeS
			case irI64LtU:
				op = irI64GtU
			case irI64LeU:
				op = irI64GeU
			case irI64GtU:
				op = irI64LtU
			case irI64GeU:
				op = irI64LeU
			case irI64LtS:
				op = irI64GtS
			case irI64LeS:
				op = irI64GeS
			case irI64GtS:
				op = irI64LtS
			case irI64GeS:
				op = irI64LeS
			}
		}
		if !is64 {
			switch op {
			case irI32GeU:
				if wantInside {
					return cmpBound{x: x, isLo: true, val: c}, true
				}
				if uint32(c) == 0 {
					return cmpBound{}, false
				}
				return cmpBound{x: x, isLo: false, val: uint64(uint32(c) - 1)}, true
			case irI32GtU:
				if wantInside {
					if uint32(c) == 0xFFFFFFFF {
						return cmpBound{}, false
					}
					return cmpBound{x: x, isLo: true, val: uint64(uint32(c) + 1)}, true
				}
				return cmpBound{x: x, isLo: false, val: c}, true
			case irI32LeU:
				if wantInside {
					return cmpBound{x: x, isLo: false, val: c}, true
				}
				if uint32(c) == 0xFFFFFFFF {
					return cmpBound{}, false
				}
				return cmpBound{x: x, isLo: true, val: uint64(uint32(c) + 1)}, true
			case irI32LtU:
				if wantInside {
					if uint32(c) == 0 {
						return cmpBound{}, false
					}
					return cmpBound{x: x, isLo: false, val: uint64(uint32(c) - 1)}, true
				}
				return cmpBound{x: x, isLo: true, val: c}, true
			case irI32GeS:
				if wantInside {
					return cmpBound{x: x, signed: true, isLo: true, val: uint64(uint32(c))}, true
				}
				if int32(c) == -0x80000000 {
					return cmpBound{}, false
				}
				return cmpBound{x: x, signed: true, isLo: false, val: uint64(uint32(int32(c) - 1))}, true
			case irI32GtS:
				if wantInside {
					if int32(c) == 0x7FFFFFFF {
						return cmpBound{}, false
					}
					return cmpBound{x: x, signed: true, isLo: true, val: uint64(uint32(int32(c) + 1))}, true
				}
				return cmpBound{x: x, signed: true, isLo: false, val: uint64(uint32(c))}, true
			case irI32LeS:
				if wantInside {
					return cmpBound{x: x, signed: true, isLo: false, val: uint64(uint32(c))}, true
				}
				if int32(c) == 0x7FFFFFFF {
					return cmpBound{}, false
				}
				return cmpBound{x: x, signed: true, isLo: true, val: uint64(uint32(int32(c) + 1))}, true
			case irI32LtS:
				if wantInside {
					if int32(c) == -0x80000000 {
						return cmpBound{}, false
					}
					return cmpBound{x: x, signed: true, isLo: false, val: uint64(uint32(int32(c) - 1))}, true
				}
				return cmpBound{x: x, signed: true, isLo: true, val: uint64(uint32(c))}, true
			}
			return cmpBound{}, false
		}
		// 64-bit
		switch op {
		case irI64GeU:
			if wantInside {
				return cmpBound{x: x, is64: true, isLo: true, val: c}, true
			}
			if c == 0 {
				return cmpBound{}, false
			}
			return cmpBound{x: x, is64: true, isLo: false, val: c - 1}, true
		case irI64GtU:
			if wantInside {
				if c == ^uint64(0) {
					return cmpBound{}, false
				}
				return cmpBound{x: x, is64: true, isLo: true, val: c + 1}, true
			}
			return cmpBound{x: x, is64: true, isLo: false, val: c}, true
		case irI64LeU:
			if wantInside {
				return cmpBound{x: x, is64: true, isLo: false, val: c}, true
			}
			if c == ^uint64(0) {
				return cmpBound{}, false
			}
			return cmpBound{x: x, is64: true, isLo: true, val: c + 1}, true
		case irI64LtU:
			if wantInside {
				if c == 0 {
					return cmpBound{}, false
				}
				return cmpBound{x: x, is64: true, isLo: false, val: c - 1}, true
			}
			return cmpBound{x: x, is64: true, isLo: true, val: c}, true
		case irI64GeS:
			if wantInside {
				return cmpBound{x: x, is64: true, signed: true, isLo: true, val: c}, true
			}
			if int64(c) == -0x8000000000000000 {
				return cmpBound{}, false
			}
			return cmpBound{x: x, is64: true, signed: true, isLo: false, val: uint64(int64(c) - 1)}, true
		case irI64GtS:
			if wantInside {
				if int64(c) == 0x7FFFFFFFFFFFFFFF {
					return cmpBound{}, false
				}
				return cmpBound{x: x, is64: true, signed: true, isLo: true, val: uint64(int64(c) + 1)}, true
			}
			return cmpBound{x: x, is64: true, signed: true, isLo: false, val: c}, true
		case irI64LeS:
			if wantInside {
				return cmpBound{x: x, is64: true, signed: true, isLo: false, val: c}, true
			}
			if int64(c) == 0x7FFFFFFFFFFFFFFF {
				return cmpBound{}, false
			}
			return cmpBound{x: x, is64: true, signed: true, isLo: true, val: uint64(int64(c) + 1)}, true
		case irI64LtS:
			if wantInside {
				if int64(c) == -0x8000000000000000 {
					return cmpBound{}, false
				}
				return cmpBound{x: x, is64: true, signed: true, isLo: false, val: uint64(int64(c) - 1)}, true
			}
			return cmpBound{x: x, is64: true, signed: true, isLo: true, val: c}, true
		}
		return cmpBound{}, false
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for idx := 0; idx < len(b.nodes); idx++ {
			if len(f.nodes) >= railIRMaxNodes-8 {
				return
			}
			nid := b.nodes[idx]
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irI32And && nd.op != irI32Or) {
				continue
			}
			wantInside := nd.op == irI32And
			b0, ok0 := parseBound(nd.arg0, wantInside)
			if !ok0 {
				continue
			}
			b1, ok1 := parseBound(nd.arg1, wantInside)
			if !ok1 || b0.x != b1.x || b0.is64 != b1.is64 || b0.signed != b1.signed || b0.isLo == b1.isLo {
				continue
			}
			lo, hi := b0.val, b1.val
			if !b0.isLo {
				lo, hi = b1.val, b0.val
			}
			var span uint64
			if !b0.is64 {
				if b0.signed {
					if int32(lo) > int32(hi) {
						continue
					}
					span = uint64(uint32(int32(hi) - int32(lo)))
				} else {
					if uint32(lo) > uint32(hi) {
						continue
					}
					span = uint64(uint32(hi) - uint32(lo))
				}
				if span == 0xFFFFFFFF {
					continue
				}
			} else {
				if b0.signed {
					if int64(lo) > int64(hi) {
						continue
					}
					span = uint64(int64(hi) - int64(lo))
				} else {
					if lo > hi {
						continue
					}
					span = hi - lo
				}
				if span == ^uint64(0) {
					continue
				}
			}

			// Emit `sub = x - lo` (omitted when lo == 0) and `spanConst`, then rewrite nd.
			var lhsID uint16
			var inserted [3]uint16
			nIns := 0
			if (!b0.is64 && uint32(lo) == 0) || (b0.is64 && lo == 0) {
				lhsID = b0.x
			} else {
				loConstID := uint16(len(f.nodes))
				if !b0.is64 {
					f.nodes = append(f.nodes, irNode{op: irConstI32, typ: mtI32, imm64: uint64(uint32(lo)), block: bid, physReg: regNone, homeSlot: railIRNoSlot})
				} else {
					f.nodes = append(f.nodes, irNode{op: irConstI64, typ: mtI64, imm64: lo, block: bid, physReg: regNone, homeSlot: railIRNoSlot})
				}
				subID := uint16(len(f.nodes))
				if !b0.is64 {
					f.nodes = append(f.nodes, irNode{op: irI32Sub, typ: mtI32, arg0: b0.x, arg1: loConstID, block: bid, physReg: regNone, homeSlot: railIRNoSlot})
				} else {
					f.nodes = append(f.nodes, irNode{op: irI64Sub, typ: mtI64, arg0: b0.x, arg1: loConstID, block: bid, physReg: regNone, homeSlot: railIRNoSlot})
				}
				inserted[nIns] = loConstID
				nIns++
				inserted[nIns] = subID
				nIns++
				lhsID = subID
			}
			spanConstID := uint16(len(f.nodes))
			if !b0.is64 {
				f.nodes = append(f.nodes, irNode{op: irConstI32, typ: mtI32, imm64: span, block: bid, physReg: regNone, homeSlot: railIRNoSlot})
			} else {
				f.nodes = append(f.nodes, irNode{op: irConstI64, typ: mtI64, imm64: span, block: bid, physReg: regNone, homeSlot: railIRNoSlot})
			}
			inserted[nIns] = spanConstID
			nIns++

			// Insert new nodes right before nd in b.nodes.
			oldLen := len(b.nodes)
			b.nodes = append(b.nodes, inserted[:nIns]...)
			copy(b.nodes[idx+nIns:], b.nodes[idx:oldLen])
			copy(b.nodes[idx:idx+nIns], inserted[:nIns])
			idx += nIns

			nd = &f.nodes[nid]
			if !b0.is64 {
				if wantInside {
					nd.op = irI32LeU
				} else {
					nd.op = irI32GtU
				}
			} else {
				if wantInside {
					nd.op = irI64LeU
				} else {
					nd.op = irI64GtU
				}
			}
			nd.arg0 = lhsID
			nd.arg1 = spanConstID
		}
	}
}

// foldKnownBoundOffsets folds `load/store(i32.add(idx, K), off)` into
// `load/store(idx, off+K)` when `idx` has a statically proved upper bound
// (from leading zeros of `and`/`shr_u`/`load8_u`/`load16_u`/`wrap_i64`, or
// from a counted loop induction variable guarded by a constant upper bound,
// including `i32.shl(iv, s)`) so `maxVal(idx) + K <= 0xFFFFFFFF` (cannot wrap
// 32-bit unsigned). Running before runLICM lets LICM hoist `irHostConstBase`
// and Rule E1 fuse scaled UXTW addressing out of loops.
func (f *irFunc) foldKnownBoundOffsets() {
	nNodes := len(f.nodes)
	if nNodes == 0 {
		return
	}
	kMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(kMark)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, len(f.blocks))
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}

	// Collect upper bounds for counted i32 loop induction phis:
	//   phi(pre: const >= 0, back: phi + step) with 1 <= step <= 4096
	// guarded by `phi/back <u/<=u/s boundConst` (with pre <= boundConst and
	// boundConst + step <= 0xFFFFFFFF).
	var ivMax map[uint16]uint64
	extractUpperBound := func(blkID, target, backVal uint16, preVal uint64, step uint64, wantTargetSucc uint16) (uint64, bool) {
		b := &f.blocks[blkID]
		if b.term != irTermBranch || b.termCond == railIRNoVal || int(b.termCond) >= nNodes {
			return 0, false
		}
		cn := &f.nodes[b.termCond]
		if cn.dead || cn.arg0 == railIRNoVal || cn.arg1 == railIRNoVal {
			return 0, false
		}
		var lhs, rhs uint16
		var op irOp
		if b.succ0 == wantTargetSucc {
			lhs, rhs, op = cn.arg0, cn.arg1, cn.op
		} else if b.succ1 == wantTargetSucc {
			// Inverted condition must hold on edge to wantTargetSucc.
			lhs, rhs = cn.arg0, cn.arg1
			switch cn.op {
			case irI32GeU:
				op = irI32LtU
			case irI32GtU:
				op = irI32LeU
			case irI32LeU:
				op = irI32GtU
			case irI32LtU:
				op = irI32GeU
			case irI32GeS:
				op = irI32LtS
			case irI32GtS:
				op = irI32LeS
			case irI32LeS:
				op = irI32GtS
			case irI32LtS:
				op = irI32GeS
			case irI32Eq:
				op = irI32Ne
			case irI32Ne:
				op = irI32Eq
			default:
				return 0, false
			}
		} else {
			if step == 1 && preVal <= 0x7FFFFFFE {
				if (lhs == target || lhs == backVal) && op == irI32LtS {
					return 0x7FFFFFFF, true
				}
				if (rhs == target || rhs == backVal) && op == irI32GtS {
					return 0x7FFFFFFF, true
				}
			}
			return 0, false
		}
		// Normalize so variable is on lhs and constant on rhs.
		var v uint16
		var c uint32
		if f.nodes[rhs].op == irConstI32 && (lhs == target || lhs == backVal) {
			v, c = lhs, uint32(f.nodes[rhs].imm64)
		} else if f.nodes[lhs].op == irConstI32 && (rhs == target || rhs == backVal) {
			v, c = rhs, uint32(f.nodes[lhs].imm64)
			switch op {
			case irI32LtU:
				op = irI32GtU
			case irI32LeU:
				op = irI32GeU
			case irI32GtU:
				op = irI32LtU
			case irI32GeU:
				op = irI32LeU
			case irI32LtS:
				op = irI32GtS
			case irI32LeS:
				op = irI32GeS
			case irI32GtS:
				op = irI32LtS
			case irI32GeS:
				op = irI32LeS
			}
		} else {
			if step == 1 && preVal <= 0x7FFFFFFE {
				if (lhs == target || lhs == backVal) && op == irI32LtS {
					return 0x7FFFFFFF, true
				}
				if (rhs == target || rhs == backVal) && op == irI32GtS {
					return 0x7FFFFFFF, true
				}
			}
			return 0, false
		}
		var maxU uint64
		signedGuard := false
		switch op {
		case irI32LtU:
			if c == 0 {
				return 0, false
			}
			maxU = uint64(c - 1)
		case irI32LeU:
			maxU = uint64(c)
		case irI32LtS:
			if int32(c) <= 0 {
				return 0, false
			}
			maxU = uint64(uint32(int32(c) - 1))
			signedGuard = true
		case irI32LeS:
			if int32(c) < 0 {
				return 0, false
			}
			maxU = uint64(c)
			signedGuard = true
		case irI32Ne:
			if uint64(c) <= preVal || (uint64(c)-preVal)%step != 0 {
				return 0, false
			}
			if v == backVal {
				return uint64(c) - step, true
			}
			return uint64(c), true
		default:
			return 0, false
		}
		limit := uint64(0xFFFFFFFF)
		if signedGuard {
			limit = 0x7FFFFFFF
		}
		if maxU+step > limit {
			return 0, false
		}
		if v == target {
			// Guard tested `phi` (not `backVal`), so taking the backedge feeds
			// `backVal = phi + step` (up to maxU + step) into the next iteration.
			maxU += step
		}
		if preVal > maxU {
			return 0, false
		}
		return maxU, true
	}

	if f.hasAnyLoop {
		type linIV struct {
			phiID   uint16
			hdrBlk  uint16
			backBlk uint16
			preU    uint64
			step    uint64
		}
		var candIVs []linIV
		var hdrMaxIters map[uint16]uint64
		var hdrBackBlk map[uint16]uint16
		for pi := range f.phis {
			pd := &f.phis[pi]
			if pd.typ != mtI32 || f.nodes[pd.valID].dead || pd.inCount != 2 {
				continue
			}
			hdr := &f.blocks[pd.block]
			if !hdr.isLoopHdr {
				continue
			}
			in0 := f.phiInputs[pd.inStart]
			in1 := f.phiInputs[pd.inStart+1]
			var preVal, backVal, backBlk uint16
			if rpoIdx[in0.pred] >= 0 && rpoIdx[in1.pred] >= 0 {
				if rpoIdx[in0.pred] < rpoIdx[pd.block] && rpoIdx[in1.pred] >= rpoIdx[pd.block] {
					preVal, backVal, backBlk = in0.val, in1.val, in1.pred
				} else if rpoIdx[in1.pred] < rpoIdx[pd.block] && rpoIdx[in0.pred] >= rpoIdx[pd.block] {
					preVal, backVal, backBlk = in1.val, in0.val, in0.pred
				} else {
					continue
				}
			} else {
				continue
			}
			if preVal == railIRNoVal || backVal == railIRNoVal || int(preVal) >= nNodes || int(backVal) >= nNodes {
				continue
			}
			if f.nodes[preVal].op != irConstI32 || int32(f.nodes[preVal].imm64) < 0 {
				continue
			}
			preU := uint64(uint32(f.nodes[preVal].imm64))
			bn := &f.nodes[backVal]
			if bn.op != irI32Add || bn.arg0 == railIRNoVal || bn.arg1 == railIRNoVal {
				continue
			}
			var step uint64
			if bn.arg0 == pd.valID && f.nodes[bn.arg1].op == irConstI32 {
				step = uint64(uint32(f.nodes[bn.arg1].imm64))
			} else if bn.arg1 == pd.valID && f.nodes[bn.arg0].op == irConstI32 {
				step = uint64(uint32(f.nodes[bn.arg0].imm64))
			} else {
				continue
			}
			if step == 0 || step > 4096 {
				continue
			}
			if maxU, ok := extractUpperBound(backBlk, pd.valID, backVal, preU, step, pd.block); ok {
				if ivMax == nil {
					ivMax = make(map[uint16]uint64, 8)
				}
				ivMax[pd.valID] = maxU
				iters := (maxU - preU) / step
				if hdrMaxIters == nil {
					hdrMaxIters = make(map[uint16]uint64, 4)
					hdrBackBlk = make(map[uint16]uint16, 4)
				}
				if prev, okH := hdrMaxIters[pd.block]; !okH || iters < prev {
					hdrMaxIters[pd.block] = iters
					hdrBackBlk[pd.block] = backBlk
				}
			} else if hdr.term == irTermBranch && hdr.succ0 != hdr.succ1 &&
				hdr.succ0 != railIRNoBlock && hdr.succ1 != railIRNoBlock &&
				backBlk != pd.block {
				// Top-tested loop: check if exactly one successor of hdr can reach
				// backBlk without re-entering hdr; if so, that edge's branch condition
				// holds on every iteration reaching backBlk.
				vis := map[uint16]bool{backBlk: true}
				queue := []uint16{backBlk}
				tooBig := false
				for qi := 0; qi < len(queue); qi++ {
					cur := queue[qi]
					for _, p := range f.blocks[cur].preds {
						if p == pd.block || vis[p] {
							continue
						}
						if len(vis) >= 64 {
							tooBig = true
							break
						}
						vis[p] = true
						queue = append(queue, p)
					}
					if tooBig {
						break
					}
				}
				var bodySucc uint16 = railIRNoBlock
				if !tooBig {
					in0 := vis[hdr.succ0]
					in1 := vis[hdr.succ1]
					if in0 && !in1 {
						bodySucc = hdr.succ0
					} else if in1 && !in0 {
						bodySucc = hdr.succ1
					}
				}
				if bodySucc != railIRNoBlock {
					if maxU, ok := extractUpperBound(pd.block, pd.valID, backVal, preU, step, bodySucc); ok {
						if ivMax == nil {
							ivMax = make(map[uint16]uint64, 8)
						}
						ivMax[pd.valID] = maxU
						iters := (maxU - preU) / step
						if hdrMaxIters == nil {
							hdrMaxIters = make(map[uint16]uint64, 4)
							hdrBackBlk = make(map[uint16]uint16, 4)
						}
						if prev, okH := hdrMaxIters[pd.block]; !okH || iters < prev {
							hdrMaxIters[pd.block] = iters
							hdrBackBlk[pd.block] = backBlk
						}
						continue
					}
				}
				candIVs = append(candIVs, linIV{
					phiID: pd.valID, hdrBlk: pd.block, backBlk: backBlk, preU: preU, step: step,
				})
			} else {
				candIVs = append(candIVs, linIV{
					phiID: pd.valID, hdrBlk: pd.block, backBlk: backBlk, preU: preU, step: step,
				})
			}
		}
		// Propagate proven loop trip counts to secondary linear IVs of the same
		// loop header (e.g. byte-strided pointer IV alongside an element counter IV).
		for _, iv := range candIVs {
			iters, okH := hdrMaxIters[iv.hdrBlk]
			if !okH || hdrBackBlk[iv.hdrBlk] != iv.backBlk {
				continue
			}
			if iters <= (uint64(0xFFFFFFFF)-iv.preU)/iv.step {
				ivMax[iv.phiID] = iv.preU + iters*iv.step
			}
		}
	}

	var knownMaxVal func(v uint16, depth int) (uint64, bool)
	knownMaxVal = func(v uint16, depth int) (uint64, bool) {
		if depth > 5 || v == railIRNoVal || int(v) >= nNodes {
			return 0, false
		}
		if lz := f.irKnownLZ32(v); lz > 0 {
			return uint64(0xFFFFFFFF) >> uint(lz), true
		}
		if ivMax != nil {
			if m, ok := ivMax[v]; ok {
				return m, true
			}
		}
		nd := &f.nodes[v]
		if nd.op == irConstI32 {
			return uint64(uint32(nd.imm64)), true
		}
		if nd.op == irI32Shl && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
			sh := uint32(f.nodes[nd.arg1].imm64) & 31
			if sh >= 1 && sh <= 12 {
				if m, ok := knownMaxVal(nd.arg0, depth+1); ok && m <= (uint64(0xFFFFFFFF)>>sh) {
					return m << sh, true
				}
			}
		}
		if nd.op == irI32Mul && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
			if f.nodes[nd.arg1].op == irConstI32 {
				c := uint64(uint32(f.nodes[nd.arg1].imm64))
				if c > 0 && c <= 65536 {
					if m, ok := knownMaxVal(nd.arg0, depth+1); ok && m <= uint64(0xFFFFFFFF)/c {
						return m * c, true
					}
				}
			} else if f.nodes[nd.arg0].op == irConstI32 {
				c := uint64(uint32(f.nodes[nd.arg0].imm64))
				if c > 0 && c <= 65536 {
					if m, ok := knownMaxVal(nd.arg1, depth+1); ok && m <= uint64(0xFFFFFFFF)/c {
						return m * c, true
					}
				}
			}
		}
		if nd.op == irI32Add && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
			if m0, ok0 := knownMaxVal(nd.arg0, depth+1); ok0 {
				if m1, ok1 := knownMaxVal(nd.arg1, depth+1); ok1 && m0 <= uint64(0xFFFFFFFF)-m1 {
					return m0 + m1, true
				}
			}
		}
		if nd.op == irI32RemU && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
			c := uint64(uint32(f.nodes[nd.arg1].imm64))
			if c > 0 {
				return c - 1, true
			}
		}
		if nd.op == irI32DivU && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
			c := uint64(uint32(f.nodes[nd.arg1].imm64))
			if c > 1 {
				if m0, ok0 := knownMaxVal(nd.arg0, depth+1); ok0 {
					return m0 / c, true
				}
				return uint64(0xFFFFFFFF) / c, true
			}
		}
		if nd.op == irI32RemS && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
			d := int32(f.nodes[nd.arg1].imm64)
			if d >= 2 {
				if m0, ok0 := knownMaxVal(nd.arg0, depth+1); ok0 && m0 <= 0x7FFFFFFF {
					res := uint64(d - 1)
					if m0 < res {
						res = m0
					}
					return res, true
				}
			}
		}
		if nd.op == irI32DivS && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
			d := int32(f.nodes[nd.arg1].imm64)
			if d >= 2 {
				if m0, ok0 := knownMaxVal(nd.arg0, depth+1); ok0 && m0 <= 0x7FFFFFFF {
					return m0 / uint64(d), true
				}
			}
		}
		if nd.op == irI32ShrS && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
			sh := uint32(f.nodes[nd.arg1].imm64) & 31
			if m0, ok0 := knownMaxVal(nd.arg0, depth+1); ok0 && m0 <= 0x7FFFFFFF {
				return m0 >> sh, true
			}
		}
		if nd.op == irSelect && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
			if m0, ok0 := knownMaxVal(nd.arg0, depth+1); ok0 {
				if m1, ok1 := knownMaxVal(nd.arg1, depth+1); ok1 {
					if m1 > m0 {
						m0 = m1
					}
					return m0, true
				}
			}
		}
		if nd.op == irI32WrapI64 && nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes {
			src := &f.nodes[nd.arg0]
			switch src.op {
			case irI64ShrU:
				if src.arg1 != railIRNoVal && f.nodes[src.arg1].op == irConstI64 {
					sh := int(f.nodes[src.arg1].imm64 & 63)
					if sh >= 33 {
						return uint64(0xFFFFFFFF) >> uint(sh-32), true
					}
				}
			case irI64And:
				if src.arg1 != railIRNoVal && f.nodes[src.arg1].op == irConstI64 {
					if lz := bits.LeadingZeros32(uint32(f.nodes[src.arg1].imm64)); lz > 0 {
						return uint64(0xFFFFFFFF) >> uint(lz), true
					}
				}
				if src.arg0 != railIRNoVal && f.nodes[src.arg0].op == irConstI64 {
					if lz := bits.LeadingZeros32(uint32(f.nodes[src.arg0].imm64)); lz > 0 {
						return uint64(0xFFFFFFFF) >> uint(lz), true
					}
				}
			}
		}
		return 0, false
	}

	// Second pass over loop-header Phis: monotonically shrinking/non-increasing
	// non-negative i32 Phis (e.g. x = x / 2, x = x >> 1, x = x & mask) retain
	// [0, max(init)] on every iteration.
	if f.hasAnyLoop {
		for pi := range f.phis {
			pd := &f.phis[pi]
			if pd.typ != mtI32 || f.nodes[pd.valID].dead || pd.inCount != 2 {
				continue
			}
			if ivMax != nil {
				if _, exists := ivMax[pd.valID]; exists {
					continue
				}
			}
			if !f.blocks[pd.block].isLoopHdr {
				continue
			}
			in0 := f.phiInputs[pd.inStart]
			in1 := f.phiInputs[pd.inStart+1]
			var preVal, backVal uint16
			if rpoIdx[in0.pred] >= 0 && rpoIdx[in1.pred] >= 0 {
				if rpoIdx[in0.pred] < rpoIdx[pd.block] && rpoIdx[in1.pred] >= rpoIdx[pd.block] {
					preVal, backVal = in0.val, in1.val
				} else if rpoIdx[in1.pred] < rpoIdx[pd.block] && rpoIdx[in0.pred] >= rpoIdx[pd.block] {
					preVal, backVal = in1.val, in0.val
				} else {
					continue
				}
			} else {
				continue
			}
			if preVal == railIRNoVal || backVal == railIRNoVal || int(preVal) >= nNodes || int(backVal) >= nNodes {
				continue
			}
			bn := &f.nodes[backVal]
			shrinking := false
			switch bn.op {
			case irI32DivS:
				if bn.arg0 == pd.valID && bn.arg1 != railIRNoVal && f.nodes[bn.arg1].op == irConstI32 && int32(f.nodes[bn.arg1].imm64) >= 2 {
					shrinking = true
				}
			case irI32DivU:
				if bn.arg0 == pd.valID && bn.arg1 != railIRNoVal && f.nodes[bn.arg1].op == irConstI32 && uint32(f.nodes[bn.arg1].imm64) >= 2 {
					shrinking = true
				}
			case irI32ShrS, irI32ShrU:
				if bn.arg0 == pd.valID && bn.arg1 != railIRNoVal && f.nodes[bn.arg1].op == irConstI32 && (uint32(f.nodes[bn.arg1].imm64)&31) >= 1 {
					shrinking = true
				}
			case irI32And:
				if (bn.arg0 == pd.valID && bn.arg1 != railIRNoVal && f.nodes[bn.arg1].op == irConstI32 && int32(f.nodes[bn.arg1].imm64) >= 0) ||
					(bn.arg1 == pd.valID && bn.arg0 != railIRNoVal && f.nodes[bn.arg0].op == irConstI32 && int32(f.nodes[bn.arg0].imm64) >= 0) {
					shrinking = true
				}
			}
			if !shrinking {
				continue
			}
			if preMax, ok := knownMaxVal(preVal, 0); ok && preMax <= 0x7FFFFFFF {
				if ivMax == nil {
					ivMax = make(map[uint16]uint64, 4)
				}
				ivMax[pd.valID] = preMax
			}
		}
	}

	foldedConstBranch := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for ni := 0; ni < len(b.nodes); ni++ {
			nid := b.nodes[ni]
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if (nd.op == irI32LtS || nd.op == irI32GeS || nd.op == irI32GtS || nd.op == irI32LeS) &&
				nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal &&
				int(nd.arg0) < nNodes && int(nd.arg1) < nNodes {
				var x uint16 = railIRNoVal
				var constRes uint64
				if (nd.op == irI32LtS || nd.op == irI32GeS) && f.nodes[nd.arg1].op == irConstI32 && uint32(f.nodes[nd.arg1].imm64) == 0 {
					x = nd.arg0
					if nd.op == irI32GeS {
						constRes = 1
					}
				} else if (nd.op == irI32GtS || nd.op == irI32LeS) && f.nodes[nd.arg0].op == irConstI32 && uint32(f.nodes[nd.arg0].imm64) == 0 {
					x = nd.arg1
					if nd.op == irI32LeS {
						constRes = 1
					}
				}
				if x != railIRNoVal {
					if maxX, ok := knownMaxVal(x, 0); ok && maxX <= 0x7FFFFFFF {
						nd.op = irConstI32
						nd.imm64 = constRes
						nd.arg0 = railIRNoVal
						nd.arg1 = railIRNoVal
						nd.remat = true
						foldedConstBranch = true
						continue
					}
				}
			}
			// Strength-reduce signed div/rem by positive power-of-2 constant on proven
			// non-negative i32: shr_u/and (5-7 insns -> 1). Keep non-pow2 div_s/rem_s
			// as-is because unsigned a=1 magic-mul uses mul rcx (clobbering RAX/RDX)
			// instead of 3-operand imul r64, r64, imm32.
			if (nd.op == irI32DivS || nd.op == irI32RemS) &&
				nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal &&
				int(nd.arg0) < nNodes && int(nd.arg1) < nNodes &&
				f.nodes[nd.arg1].op == irConstI32 {
				d := int32(f.nodes[nd.arg1].imm64)
				if d >= 2 && d&(d-1) == 0 && len(f.nodes) < railIRMaxNodes-1 {
					if maxX, ok := knownMaxVal(nd.arg0, 0); ok && maxX <= 0x7FFFFFFF {
						cVal := uint64(bits.TrailingZeros32(uint32(d)))
						newOp := irI32ShrU
						if nd.op == irI32RemS {
							cVal = uint64(uint32(d - 1))
							newOp = irI32And
						}
						cID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: cVal,
							arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
							block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
						})
						b.nodes = append(b.nodes, 0)
						copy(b.nodes[ni+1:], b.nodes[ni:])
						b.nodes[ni] = cID
						ni++
						nd = &f.nodes[nid]
						nd.op = newOp
						nd.arg1 = cID
						continue
					}
				}
			}
			if (nd.op != irLoad && nd.op != irStore) || (nd.sub&irMemFlagMask) != 0 ||
				nd.arg0 == railIRNoVal || int(nd.arg0) >= nNodes {
				continue
			}
			an := &f.nodes[nd.arg0]
			if an.dead || an.op != irI32Add || an.arg0 == railIRNoVal || an.arg1 == railIRNoVal {
				continue
			}
			var idx uint16
			var k uint64
			if f.nodes[an.arg1].op == irConstI32 && !f.nodes[an.arg0].op.isConst() {
				idx, k = an.arg0, uint64(uint32(f.nodes[an.arg1].imm64))
			} else if f.nodes[an.arg0].op == irConstI32 && !f.nodes[an.arg1].op.isConst() {
				idx, k = an.arg1, uint64(uint32(f.nodes[an.arg0].imm64))
			} else {
				continue
			}
			if k == 0 {
				continue
			}
			maxIdx, ok := knownMaxVal(idx, 0)
			if !ok || maxIdx+k > 0xFFFFFFFF {
				continue
			}
			comb := k + uint64(nd.imm32)
			if comb > 0xFFFFFFFF {
				continue
			}
			nd.arg0 = idx
			nd.imm32 = uint32(comb)
		}
	}
	if foldedConstBranch {
		f.computeRPO()
	}
}

// forwardDominatedLoads eliminates redundant loads and forwards exact-match
// stores or wider loads across store-free single-predecessor block chains
// (up to 4 ancestor blocks). Because any matching dominating load/store of
// width >= narrowWidth already proved the address is in-bounds, forwarding is
// trap-preserving and requires zero alias analysis.
func (f *irFunc) forwardDominatedLoads() {
	if len(f.nodes) < 4 || len(f.nodes) >= railIRMaxNodes-16 {
		return
	}
	isMemBarrier := func(op irOp) bool {
		switch op {
		case irCall, irCallIndirect, irMemCopy, irMemFill, irMemGrow:
			return true
		}
		return false
	}
	// Decompose addr into (base, addConst) for `base + const` / `base - const` / `const`.
	// Returns (railIRNoVal, constVal, true) for pure constant addresses.
	decompAddr := func(v uint16) (base uint16, addC uint32, isConst bool) {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return v, 0, false
		}
		vn := &f.nodes[v]
		if vn.op == irConstI32 {
			return railIRNoVal, uint32(vn.imm64), true
		}
		if vn.op == irI32Add {
			if vn.arg1 != railIRNoVal && f.nodes[vn.arg1].op == irConstI32 {
				return vn.arg0, uint32(f.nodes[vn.arg1].imm64), false
			}
			if vn.arg0 != railIRNoVal && f.nodes[vn.arg0].op == irConstI32 {
				return vn.arg1, uint32(f.nodes[vn.arg0].imm64), false
			}
		} else if vn.op == irI32Sub && vn.arg1 != railIRNoVal && f.nodes[vn.arg1].op == irConstI32 {
			return vn.arg0, uint32(-int32(f.nodes[vn.arg1].imm64)), false
		}
		return v, 0, false
	}
	var writtenGlobals uint64
	if !f.hasAnyCall {
		for i := range f.nodes {
			nd := &f.nodes[i]
			if !nd.dead && nd.op == irGlobalSet && nd.imm32 < 64 {
				writtenGlobals |= 1 << nd.imm32
			}
		}
	}
	var sameExpr func(a, b uint16, depth int) bool
	sameExpr = func(a, b uint16, depth int) bool {
		if a == b {
			return true
		}
		if depth <= 0 || a == railIRNoVal || b == railIRNoVal || int(a) >= len(f.nodes) || int(b) >= len(f.nodes) {
			return false
		}
		na, nb := &f.nodes[a], &f.nodes[b]
		if na.dead || nb.dead || na.op != nb.op {
			return false
		}
		switch na.op {
		case irConstI32:
			return uint32(na.imm64) == uint32(nb.imm64)
		case irConstI64:
			return na.imm64 == nb.imm64
		case irGlobalGet:
			if na.imm32 != nb.imm32 {
				return false
			}
			if na.sub != 0 && nb.sub != 0 {
				return true
			}
			return !f.hasAnyCall && na.imm32 < 64 && (writtenGlobals&(1<<na.imm32)) == 0
		case irCopy:
			return sameExpr(na.arg0, nb.arg0, depth-1)
		case irI32Add, irI32Mul, irI32And, irI32Or, irI32Xor:
			return (sameExpr(na.arg0, nb.arg0, depth-1) && sameExpr(na.arg1, nb.arg1, depth-1)) ||
				(sameExpr(na.arg0, nb.arg1, depth-1) && sameExpr(na.arg1, nb.arg0, depth-1))
		case irI32Sub, irI32Shl, irI32ShrU, irI32ShrS:
			return sameExpr(na.arg0, nb.arg0, depth-1) && sameExpr(na.arg1, nb.arg1, depth-1)
		}
		return false
	}
	sameAddr := func(a uint16, offA uint32, b uint16, offB uint32) bool {
		if a == b && offA == offB {
			return true
		}
		ba, ca, isCA := decompAddr(a)
		bb, cb, isCB := decompAddr(b)
		if isCA && isCB {
			return uint64(ca)+uint64(offA) == uint64(cb)+uint64(offB)
		}
		if !isCA && !isCB && ca == cb && offA == offB && sameExpr(ba, bb, 5) {
			return true
		}
		return false
	}
	// disjointAddr reports whether two accesses (a, offA, szA) and (b, offB, szB)
	// are mathematically disjoint in 32-bit modular Wasm memory (either both constant
	// addresses with disjoint 64-bit ranges, or same base with disjoint offsets when
	// imm32 offsets are 0 and modular distance is at least max(szA, szB)).
	disjointAddr := func(a uint16, offA, szA uint32, b uint16, offB, szB uint32) bool {
		if a == b {
			sA, eA := uint64(offA), uint64(offA)+uint64(szA)
			sB, eB := uint64(offB), uint64(offB)+uint64(szB)
			return eA <= sB || eB <= sA
		}
		ba, ca, isCA := decompAddr(a)
		bb, cb, isCB := decompAddr(b)
		if isCA && isCB {
			sA, eA := uint64(ca)+uint64(offA), uint64(ca)+uint64(offA)+uint64(szA)
			sB, eB := uint64(cb)+uint64(offB), uint64(cb)+uint64(offB)+uint64(szB)
			return eA <= sB || eB <= sA
		}
		if !isCA && !isCB && (ba == bb || sameExpr(ba, bb, 3)) && offA == 0 && offB == 0 {
			// Exact 32-bit modular disjointness: [base+ca, +szA) vs [base+cb, +szB) mod 2^32.
			dAB := cb - ca // uint32 wrap distance from A to B
			dBA := ca - cb // uint32 wrap distance from B to A
			return dAB >= szA && dBA >= szB
		}
		return false
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for idx := 0; idx < len(b.nodes); idx++ {
			if len(f.nodes) >= railIRMaxNodes-8 {
				return
			}
			nid := b.nodes[idx]
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irLoad || (nd.sub&irMemFlagMask) != 0 || nd.arg0 == railIRNoVal {
				continue
			}
			loadSub := nd.sub &^ irMemFlagMask
			loadSz := uint32(irMemSizeBytes(loadSub))
			loadAddr := nd.arg0
			loadOff := nd.imm32
			loadTyp := nd.typ

			// Walk backward within b (from idx-1) then up to 4 single-pred ancestors.
			curBlk := bid
			startPos := idx - 1
			var matchID uint16 = railIRNoVal
			var matchSub uint8
			matchIsStore := false

			blockPreservesAddr := func(blk uint16) bool {
				if blk == railIRNoBlock || int(blk) >= len(f.blocks) {
					return false
				}
				for _, pid := range f.blocks[blk].nodes {
					pn := &f.nodes[pid]
					if pn.dead {
						continue
					}
					if isMemBarrier(pn.op) {
						return false
					}
					if pn.op == irStore {
						if (pn.sub & irMemFlagMask) != 0 {
							return false
						}
						stSz := uint32(irMemSizeBytes(pn.sub &^ irMemFlagMask))
						if !disjointAddr(pn.arg0, pn.imm32, stSz, loadAddr, loadOff, loadSz) {
							return false
						}
					}
				}
				return true
			}

			for hops := 0; hops < 8; hops++ {
				cb := &f.blocks[curBlk]
				stopped := false
				for j := startPos; j >= 0; j-- {
					pid := cb.nodes[j]
					pn := &f.nodes[pid]
					if pn.dead {
						continue
					}
					if isMemBarrier(pn.op) {
						stopped = true
						break
					}
					if pn.op == irStore {
						// Exact-width store-to-load forwarding (no extension needed).
						if (pn.sub & irMemFlagMask) == 0 {
							stSub := pn.sub &^ irMemFlagMask
							stSz := uint32(irMemSizeBytes(stSub))
							if sameAddr(pn.arg0, pn.imm32, loadAddr, loadOff) {
								if pn.arg1 != railIRNoVal && int(pn.arg1) < len(f.nodes) && f.nodes[pn.arg1].typ == loadTyp {
									if stSub == loadSub && (stSub == irMemI32 || stSub == irMemI64 || stSub == irMemF32 || stSub == irMemF64) {
										matchID = pn.arg1
										matchSub = stSub
										matchIsStore = true
									} else if loadTyp == mtI32 && ((stSub == irMemI8U && loadSub == irMemI8U) || (stSub == irMemI16U && loadSub == irMemI16U)) {
										matchID = pn.arg1
										matchSub = irMemI32
										matchIsStore = false
									}
								}
								stopped = true
								break
							}
							if disjointAddr(pn.arg0, pn.imm32, stSz, loadAddr, loadOff, loadSz) {
								continue
							}
						}
						stopped = true
						break
					}
					if pn.op == irLoad && (pn.sub&irMemFlagMask) == 0 && sameAddr(pn.arg0, pn.imm32, loadAddr, loadOff) {
						pSub := pn.sub &^ irMemFlagMask
						if pSub == loadSub && pn.typ == loadTyp {
							matchID = pid
							matchSub = pSub
							stopped = true
							break
						}
						// Wider integer load -> narrower unsigned/wrapping integer load at offset 0.
						if pSub == irMemI64 && (loadSub == irMemI32 || loadSub == irMemI16U || loadSub == irMemI8U) && loadTyp == mtI32 {
							matchID = pid
							matchSub = pSub
							stopped = true
							break
						}
						if pSub == irMemI32 && (loadSub == irMemI16U || loadSub == irMemI8U) && loadTyp == mtI32 {
							matchID = pid
							matchSub = pSub
							stopped = true
							break
						}
					}
				}
				if stopped || matchID != railIRNoVal || cb.isLoopHdr {
					break
				}
				if len(cb.preds) == 1 && cb.preds[0] != curBlk {
					curBlk = cb.preds[0]
					startPos = len(f.blocks[curBlk].nodes) - 1
				} else if len(cb.preds) == 2 {
					p0, p1 := cb.preds[0], cb.preds[1]
					if p0 != curBlk && p1 != curBlk {
						b0, b1 := &f.blocks[p0], &f.blocks[p1]
						if len(b1.preds) == 1 && b1.preds[0] == p0 && !b1.isLoopHdr && blockPreservesAddr(p1) {
							curBlk = p0
							startPos = len(b0.nodes) - 1
						} else if len(b0.preds) == 1 && b0.preds[0] == p1 && !b0.isLoopHdr && blockPreservesAddr(p0) {
							curBlk = p1
							startPos = len(b1.nodes) - 1
						} else if len(b0.preds) == 1 && len(b1.preds) == 1 && b0.preds[0] == b1.preds[0] &&
							b0.preds[0] != curBlk && !b0.isLoopHdr && !b1.isLoopHdr &&
							blockPreservesAddr(p0) && blockPreservesAddr(p1) {
							curBlk = b0.preds[0]
							startPos = len(f.blocks[curBlk].nodes) - 1
						} else {
							break
						}
					} else {
						break
					}
				} else {
					break
				}
			}

			if matchID == railIRNoVal {
				// Forward speculative select-guarded loads produced by ifConvertDiamonds:
				// load2 = load(select(tAddr, fAddr, cond)) used exclusively as arg0 of
				// select(load2, _, cond), when an earlier load1 in the same block already
				// loaded tAddr under a condition implied by cond (and fAddr was also loaded).
				if int(loadAddr) < len(f.nodes) && f.nodes[loadAddr].op == irSelect {
					selA := &f.nodes[loadAddr]
					cond := selA.arg2
					tAddr, fAddr := selA.arg0, selA.arg1
					if cond != railIRNoVal && tAddr != railIRNoVal && fAddr != railIRNoVal {
						condImplies := func(c, req uint16) bool {
							if c == req {
								return true
							}
							if int(c) < len(f.nodes) && f.nodes[c].op == irI32And {
								return f.nodes[c].arg0 == req || f.nodes[c].arg1 == req
							}
							return false
						}
						var candLoad1 uint16 = railIRNoVal
						fAddrSafe := false
						for j := idx - 1; j >= 0; j-- {
							pid := b.nodes[j]
							pn := &f.nodes[pid]
							if pn.dead {
								continue
							}
							if isMemBarrier(pn.op) || pn.op == irStore {
								break
							}
							if pn.op == irLoad && (pn.sub&irMemFlagMask) == 0 && pn.arg0 != railIRNoVal {
								pSub := pn.sub &^ irMemFlagMask
								pSz := uint32(irMemSizeBytes(pSub))
								if !fAddrSafe && pSz >= loadSz && sameAddr(pn.arg0, pn.imm32, fAddr, loadOff) {
									fAddrSafe = true
								}
								if candLoad1 == railIRNoVal && pSub == loadSub && pn.typ == loadTyp {
									if sameAddr(pn.arg0, pn.imm32, tAddr, loadOff) {
										candLoad1 = pid
									} else if int(pn.arg0) < len(f.nodes) && f.nodes[pn.arg0].op == irSelect {
										s1 := &f.nodes[pn.arg0]
										if s1.arg2 != railIRNoVal {
											if condImplies(cond, s1.arg2) && sameAddr(s1.arg0, pn.imm32, tAddr, loadOff) {
												candLoad1 = pid
												if cond == s1.arg2 && sameAddr(s1.arg1, pn.imm32, fAddr, loadOff) {
													fAddrSafe = true
												}
											} else if int(s1.arg2) < len(f.nodes) && f.nodes[s1.arg2].op == irI32Eqz &&
												condImplies(cond, f.nodes[s1.arg2].arg0) && sameAddr(s1.arg1, pn.imm32, tAddr, loadOff) {
												candLoad1 = pid
												if cond == f.nodes[s1.arg2].arg0 && sameAddr(s1.arg0, pn.imm32, fAddr, loadOff) {
													fAddrSafe = true
												}
											}
										}
									}
								}
							}
						}
						if candLoad1 != railIRNoVal && fAddrSafe {
							onlyCondSel := true
							var selUses [4]uint16
							nSelUses := 0
							for _, ubid := range f.rpo {
								ub := &f.blocks[ubid]
								if ub.termCond == nid {
									onlyCondSel = false
									break
								}
								for _, upid := range ub.phis {
									if f.nodes[upid].dead {
										continue
									}
									up := &f.phis[f.nodes[upid].arg0]
									for k := uint16(0); k < up.inCount; k++ {
										if f.phiInputs[up.inStart+uint32(k)].val == nid {
											onlyCondSel = false
											break
										}
									}
									if !onlyCondSel {
										break
									}
								}
								if !onlyCondSel {
									break
								}
								for _, unid := range ub.nodes {
									un := &f.nodes[unid]
									if un.dead || un.op.isConst() || un.op == irPhi {
										continue
									}
									usesNid := false
									switch un.op {
									case irCall, irCallIndirect:
										for k := uint16(0); k < un.arg1; k++ {
											if f.extraArgs[un.arg0+k] == nid {
												usesNid = true
												break
											}
										}
										if un.op == irCallIndirect && un.arg2 == nid {
											usesNid = true
										}
									case irSelect, irMemCopy, irMemFill:
										usesNid = un.arg0 == nid || un.arg1 == nid || un.arg2 == nid
									case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
									case irLoad:
										usesNid = un.arg0 == nid || (un.sub&irMemConstBaseFlag != 0 && un.arg2 == nid)
									case irStore:
										usesNid = un.arg0 == nid || un.arg1 == nid || (un.sub&irMemConstBaseFlag != 0 && un.arg2 == nid)
									default:
										usesNid = un.arg0 == nid || (un.arg1 == nid && un.op != irCopy && un.op != irHostBase && un.op != irGlobalSet && un.op != irSpillGap && un.op != irI32Eqz && un.op != irI64Eqz)
									}
									if !usesNid {
										continue
									}
									if ubid == bid && un.op == irSelect && un.arg0 == nid && un.arg1 != nid && un.arg2 == cond && nSelUses < len(selUses) {
										selUses[nSelUses] = unid
										nSelUses++
									} else {
										onlyCondSel = false
										break
									}
								}
								if !onlyCondSel {
									break
								}
							}
							if onlyCondSel && nSelUses > 0 {
								for k := 0; k < nSelUses; k++ {
									f.nodes[selUses[k]].arg0 = candLoad1
								}
								f.nodes[nid].dead = true
							}
						}
					}
				}
				continue
			}
			// Exact match (load CSE or store-to-load forwarding).
			if matchIsStore || matchSub == loadSub {
				nd = &f.nodes[nid]
				nd.op = irCopy
				nd.sub = 0
				nd.imm32 = 0
				nd.arg0 = matchID
				nd.arg1 = railIRNoVal
				nd.arg2 = railIRNoVal
				continue
			}
			// Narrow-from-wider load forwarding at offset 0.
			if matchSub == irMemI64 && loadSub == irMemI32 {
				nd = &f.nodes[nid]
				nd.op = irI32WrapI64
				nd.sub = 0
				nd.imm32 = 0
				nd.arg0 = matchID
				nd.arg1 = railIRNoVal
				nd.arg2 = railIRNoVal
				continue
			}
			var mask uint64 = 0xFF
			if loadSub == irMemI16U {
				mask = 0xFFFF
			}
			var inserted [2]uint16
			nIns := 0
			src32 := matchID
			if matchSub == irMemI64 {
				wrapID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irI32WrapI64, typ: mtI32, arg0: matchID, block: bid,
					physReg: regNone, homeSlot: railIRNoSlot,
				})
				inserted[nIns] = wrapID
				nIns++
				src32 = wrapID
			}
			cID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irConstI32, typ: mtI32, imm64: mask, block: bid,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			inserted[nIns] = cID
			nIns++
			oldLen := len(b.nodes)
			b.nodes = append(b.nodes, inserted[:nIns]...)
			copy(b.nodes[idx+nIns:], b.nodes[idx:oldLen])
			copy(b.nodes[idx:idx+nIns], inserted[:nIns])
			idx += nIns
			nd = &f.nodes[nid]
			nd.op = irI32And
			nd.sub = 0
			nd.imm32 = 0
			nd.arg0 = src32
			nd.arg1 = cID
			nd.arg2 = railIRNoVal
		}
	}
}

// peepholeBswap32 folds canonical 32-bit byte-swap idioms (rotate+mask or
// 4-way shift+mask) into a single irI32Bswap instruction (BSWAP r32).
func (f *irFunc) peepholeBswap32() {
	nNodes := len(f.nodes)
	if nNodes < 5 {
		return
	}
	const32 := func(id uint16) (uint32, bool) {
		if id == railIRNoVal || int(id) >= nNodes {
			return 0, false
		}
		nd := &f.nodes[id]
		if nd.op == irConstI32 {
			return uint32(nd.imm64), true
		}
		return 0, false
	}
	matchAndMask := func(id uint16) (uint16, uint32, bool) {
		if id == railIRNoVal || int(id) >= nNodes {
			return 0, 0, false
		}
		nd := &f.nodes[id]
		if nd.dead || nd.op != irI32And {
			return 0, 0, false
		}
		if c, ok := const32(nd.arg1); ok {
			return nd.arg0, c, true
		}
		if c, ok := const32(nd.arg0); ok {
			return nd.arg1, c, true
		}
		return 0, 0, false
	}
	// matchRotRight normalizes rotl(x, k) -> rotr(x, (32-k)&31) and rotr(x, k) -> rotr(x, k&31).
	matchRotRight := func(id uint16) (uint16, uint32, bool) {
		if id == railIRNoVal || int(id) >= nNodes {
			return 0, 0, false
		}
		nd := &f.nodes[id]
		if nd.dead || (nd.op != irI32Rotr && nd.op != irI32Rotl) {
			return 0, 0, false
		}
		k, ok := const32(nd.arg1)
		if !ok {
			return 0, 0, false
		}
		k &= 31
		if nd.op == irI32Rotl {
			k = (32 - k) & 31
		}
		return nd.arg0, k, true
	}
	// matchBswapHalf returns (x, halfKind) where:
	//   halfKind == 1: [B0, 0, B2, 0] = rotr(x & 0x00ff00ff, 8) or rotr(x, 8) & 0xff00ff00
	//   halfKind == 2: [0, B1, 0, B3] = rotr(x & 0xff00ff00, 24) or rotr(x, 24) & 0x00ff00ff
	matchBswapHalf := func(id uint16) (uint16, uint8) {
		if rArg, k, ok := matchRotRight(id); ok {
			if x, m, ok2 := matchAndMask(rArg); ok2 {
				if k == 8 && m == 0x00ff00ff {
					return x, 1
				}
				if k == 24 && m == 0xff00ff00 {
					return x, 2
				}
			}
		}
		if aArg, m, ok := matchAndMask(id); ok {
			if x, k, ok2 := matchRotRight(aArg); ok2 {
				if k == 8 && m == 0xff00ff00 {
					return x, 1
				}
				if k == 24 && m == 0x00ff00ff {
					return x, 2
				}
			}
		}
		return railIRNoVal, 0
	}
	// matchShiftByte returns (x, byteBit) where byteBit is bitmask 1<<dstByte:
	//   dstByte 3 (bit 8): shl(x, 24)
	//   dstByte 2 (bit 4): shl(x & 0xff00, 8) or (shl(x, 8) & 0xff0000)
	//   dstByte 1 (bit 2): (shr_u(x, 8) & 0xff00) or shr_u(x & 0xff0000, 8)
	//   dstByte 0 (bit 1): shr_u(x, 24)
	matchShiftByte := func(id uint16) (uint16, uint8) {
		if id == railIRNoVal || int(id) >= nNodes {
			return railIRNoVal, 0
		}
		nd := &f.nodes[id]
		if nd.dead {
			return railIRNoVal, 0
		}
		switch nd.op {
		case irI32Shl:
			if k, ok := const32(nd.arg1); ok {
				k &= 31
				if k == 24 {
					return nd.arg0, 8
				}
				if k == 8 {
					if x, m, ok2 := matchAndMask(nd.arg0); ok2 && m == 0x0000ff00 {
						return x, 4
					}
				}
			}
		case irI32ShrU:
			if k, ok := const32(nd.arg1); ok {
				k &= 31
				if k == 24 {
					return nd.arg0, 1
				}
				if k == 8 {
					if x, m, ok2 := matchAndMask(nd.arg0); ok2 && m == 0x00ff0000 {
						return x, 2
					}
				}
			}
		case irI32And:
			if aArg, m, ok := matchAndMask(id); ok && int(aArg) < nNodes {
				an := &f.nodes[aArg]
				if !an.dead {
					if m == 0x00ff0000 && an.op == irI32Shl {
						if k, ok2 := const32(an.arg1); ok2 && (k&31) == 8 {
							return an.arg0, 4
						}
					} else if m == 0x0000ff00 && an.op == irI32ShrU {
						if k, ok2 := const32(an.arg1); ok2 && (k&31) == 8 {
							return an.arg0, 2
						}
					}
				}
			}
		}
		return railIRNoVal, 0
	}

	var collectOrBytes func(id uint16, depth int) (uint16, uint8, bool)
	collectOrBytes = func(id uint16, depth int) (uint16, uint8, bool) {
		if depth > 4 || id == railIRNoVal || int(id) >= nNodes {
			return railIRNoVal, 0, false
		}
		if x, bm := matchShiftByte(id); bm != 0 {
			return x, bm, true
		}
		nd := &f.nodes[id]
		if nd.dead || nd.op != irI32Or {
			return railIRNoVal, 0, false
		}
		x0, m0, ok0 := collectOrBytes(nd.arg0, depth+1)
		if !ok0 {
			return railIRNoVal, 0, false
		}
		x1, m1, ok1 := collectOrBytes(nd.arg1, depth+1)
		if !ok1 || x0 != x1 || (m0&m1) != 0 {
			return railIRNoVal, 0, false
		}
		return x0, m0 | m1, true
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irI32Or {
				continue
			}
			// Idiom 1: rotate + mask (2 halves).
			x0, h0 := matchBswapHalf(nd.arg0)
			if h0 != 0 {
				x1, h1 := matchBswapHalf(nd.arg1)
				if h1 != 0 && x0 == x1 && (h0|h1) == 3 {
					nd.op = irI32Bswap
					nd.arg0 = x0
					nd.arg1 = railIRNoVal
					nd.arg2 = railIRNoVal
					continue
				}
			}
			// Idiom 2: 4-way shift + mask tree.
			if x, mask, ok := collectOrBytes(nid, 0); ok && mask == 0xF {
				nd.op = irI32Bswap
				nd.arg0 = x
				nd.arg1 = railIRNoVal
				nd.arg2 = railIRNoVal
			}
		}
	}
}

// runLocalCSE eliminates duplicate pure expressions within each basic block
// (resetting across calls so live ranges are never extended across call sites).
func (f *irFunc) runLocalCSE() bool {
	nNodes := len(f.nodes)
	if nNodes < 4 {
		return false
	}
	cseMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(cseMark)
	type cseKey struct {
		op    irOp
		typ   machineType
		sub   uint8
		imm32 uint32
		a0    uint16
		a1    uint16
		a2    uint16
	}
	var remap []uint16
	hasRemap := false
	setRemap := func(oldV, newV uint16) {
		if remap == nil {
			remap = irArenaMakeNoZero[uint16](f.tmpArena, len(f.nodes)+64)
			for i := range remap {
				remap[i] = railIRNoVal
			}
		} else if int(oldV) >= len(remap) {
			oldLen := len(remap)
			next := irArenaMakeNoZero[uint16](f.tmpArena, len(f.nodes)+64)
			copy(next, remap)
			for i := oldLen; i < len(next); i++ {
				next[i] = railIRNoVal
			}
			remap = next
		}
		remap[oldV] = newV
		hasRemap = true
	}
	resolve := func(v uint16) uint16 {
		if !hasRemap || v == railIRNoVal {
			return v
		}
		for int(v) < len(remap) {
			nv := remap[v]
			if nv == railIRNoVal {
				return v
			}
			v = nv
		}
		return v
	}
	type cseSlot struct {
		key   cseKey
		val   uint16
		epoch uint32
	}
	type constCanonKey struct {
		op   irOp
		bits uint64
	}
	type constCanonEntry struct {
		key  constCanonKey
		val  uint16
		used bool
	}
	var constStack [64]constCanonEntry
	constCount := 0
	var constCanon map[constCanonKey]uint16
	canonArg := func(v uint16) uint16 {
		v = resolve(v)
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return v
		}
		if vn := &f.nodes[v]; vn.op.isConst() {
			ck := constCanonKey{op: vn.op, bits: vn.imm64}
			if constCanon == nil {
				h := (ck.bits*0x9e3779b97f4a7c15 ^ uint64(ck.op)*0xbf58476d1ce4e5b9) & 63
				for probe := uint64(0); probe < 64; probe++ {
					slot := &constStack[(h+probe)&63]
					if !slot.used {
						if constCount < 48 {
							slot.key = ck
							slot.val = v
							slot.used = true
							constCount++
							return v
						}
						constCanon = make(map[constCanonKey]uint16, 64)
						for i := range constStack {
							if constStack[i].used {
								constCanon[constStack[i].key] = constStack[i].val
							}
						}
						constCanon[ck] = v
						return v
					}
					if slot.key == ck {
						return slot.val
					}
				}
			}
			if c, ok := constCanon[ck]; ok {
				return c
			}
			constCanon[ck] = v
		}
		return v
	}
	var seenStack [128]cseSlot
	seenTbl := seenStack[:]
	var seenEpoch uint32
	var upperBound32 func(v uint16, depth int) uint32
	upperBound32 = func(v uint16, depth int) uint32 {
		if depth <= 0 || v == railIRNoVal || int(v) >= nNodes {
			return 0xFFFFFFFF
		}
		vn := &f.nodes[v]
		if vn.dead {
			return 0xFFFFFFFF
		}
		switch vn.op {
		case irConstI32:
			return uint32(vn.imm64)
		case irLoad:
			switch vn.sub &^ irMemFlagMask {
			case irMemI8U:
				return 0xFF
			case irMemI16U:
				return 0xFFFF
			}
		case irI32And:
			if vn.arg1 != railIRNoVal && f.nodes[vn.arg1].op == irConstI32 {
				return uint32(f.nodes[vn.arg1].imm64)
			}
			if vn.arg0 != railIRNoVal && f.nodes[vn.arg0].op == irConstI32 {
				return uint32(f.nodes[vn.arg0].imm64)
			}
		case irI32ShrU:
			if vn.arg1 != railIRNoVal && f.nodes[vn.arg1].op == irConstI32 {
				sh := uint32(f.nodes[vn.arg1].imm64) & 31
				return 0xFFFFFFFF >> sh
			}
		case irI32Eqz, irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU,
			irI64Eqz, irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU:
			return 1
		case irPhi:
			p := &f.phis[vn.arg0]
			if p.inCount == 0 {
				return 0xFFFFFFFF
			}
			var maxB uint32
			for k := uint16(0); k < p.inCount; k++ {
				inV := f.phiInputs[p.inStart+uint32(k)].val
				if inV == v {
					continue
				}
				b := upperBound32(inV, depth-1)
				if b > maxB {
					maxB = b
				}
				if maxB == 0xFFFFFFFF {
					return 0xFFFFFFFF
				}
			}
			return maxB
		}
		return 0xFFFFFFFF
	}
	hashCSE := func(k cseKey) uint32 {
		h := uint32(k.op)*0x9e3779b1 ^ uint32(k.sub)*0x85ebca6b ^ uint32(k.typ)*0xc2b2ae35
		h ^= k.imm32 * 0x27d4eb2d
		h ^= (uint32(k.a0) | uint32(k.a1)<<16) * 0x165667b1
		h ^= uint32(k.a2) * 0x9e3779b9
		h ^= h >> 16
		return h
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if len(b.nodes) < 2 {
			continue
		}
		needCap := len(b.nodes) * 2
		if needCap > len(seenTbl) {
			sz := 256
			for sz < needCap {
				sz <<= 1
			}
			seenTbl = irArenaMake[cseSlot](f.tmpArena, sz)
			seenEpoch = 0
		}
		seenMask := uint32(len(seenTbl) - 1)
		seenEpoch++
		if seenEpoch == 0 {
			clear(seenTbl)
			seenEpoch = 1
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irCall || nd.op == irCallIndirect || nd.op == irMemCopy || nd.op == irMemFill || nd.op == irMemGrow {
				seenEpoch++
				if seenEpoch == 0 {
					clear(seenTbl)
					seenEpoch = 1
				}
				continue
			}
			// Rewrite `a - (a / b) * b` into `rem(a, b)` (with noDivZero|noOvf) when
			// `a / b` is a non-constant division in the same block, so amd64 reuses
			// the RDX remainder produced by IDIV/DIV instead of emitting IMUL + SUB.
			if (nd.op == irI32Sub || nd.op == irI64Sub) && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
				aVal := resolve(nd.arg0)
				mulID := resolve(nd.arg1)
				mulNd := &f.nodes[mulID]
				wantMul := irI32Mul
				if nd.op == irI64Sub {
					wantMul = irI64Mul
				}
				if !mulNd.dead && mulNd.op == wantMul && mulNd.arg0 != railIRNoVal && mulNd.arg1 != railIRNoVal {
					m0, m1 := resolve(mulNd.arg0), resolve(mulNd.arg1)
					tryDiv := func(qID, bID uint16) bool {
						qNd := &f.nodes[qID]
						if qNd.dead || qNd.block != bid || f.nodes[bID].op.isConst() {
							return false
						}
						if resolve(qNd.arg0) != aVal || resolve(qNd.arg1) != bID {
							return false
						}
						var remOp irOp
						if nd.op == irI32Sub {
							if qNd.op == irI32DivS {
								remOp = irI32RemS
							} else if qNd.op == irI32DivU {
								remOp = irI32RemU
							}
						} else {
							if qNd.op == irI64DivS {
								remOp = irI64RemS
							} else if qNd.op == irI64DivU {
								remOp = irI64RemU
							}
						}
						if remOp == 0 {
							return false
						}
						nd.op = remOp
						nd.arg0 = qNd.arg0
						nd.arg1 = qNd.arg1
						nd.sub = 3 // noDivZero | noOvf (guaranteed by dominating qNd)
						return true
					}
					if !tryDiv(m0, m1) {
						tryDiv(m1, m0)
					}
				}
			}
			if nd.op == irI32And && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
				var x uint16 = railIRNoVal
				var m uint32
				if f.nodes[nd.arg1].op == irConstI32 {
					x, m = resolve(nd.arg0), uint32(f.nodes[nd.arg1].imm64)
				} else if f.nodes[nd.arg0].op == irConstI32 {
					x, m = resolve(nd.arg1), uint32(f.nodes[nd.arg0].imm64)
				}
				if x != railIRNoVal && m != 0 && (m&(m+1)) == 0 && upperBound32(x, 2) <= m {
					setRemap(nid, x)
					nd.dead = true
					continue
				}
			}
			cseKind := irCSEOpKind[nd.op]
			if cseKind == 0 {
				continue
			}
			a0 := canonArg(nd.arg0)
			a1 := canonArg(nd.arg1)
			a2 := canonArg(nd.arg2)
			if cseKind == 2 && a0 > a1 {
				a0, a1 = a1, a0
			}
			k := cseKey{op: nd.op, typ: nd.typ, sub: nd.sub, imm32: nd.imm32, a0: a0, a1: a1, a2: a2}
			idx := hashCSE(k) & seenMask
			hit := false
			var prev uint16
			for {
				s := &seenTbl[idx]
				if s.epoch != seenEpoch {
					s.key = k
					s.val = nid
					s.epoch = seenEpoch
					break
				}
				if s.key == k {
					prev = s.val
					hit = true
					break
				}
				idx = (idx + 1) & seenMask
			}
			if hit {
				setRemap(nid, prev)
				nd.dead = true
			}
		}
	}
	if !hasRemap {
		return false
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			b.termCond = resolve(b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					f.extraArgs[nd.arg0+k] = resolve(f.extraArgs[nd.arg0+k])
				}
			case irSelect, irMemCopy, irMemFill:
				nd.arg0 = resolve(nd.arg0)
				nd.arg1 = resolve(nd.arg1)
				nd.arg2 = resolve(nd.arg2)
			case irLoad:
				nd.arg0 = resolve(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = resolve(nd.arg2)
				}
			case irStore:
				nd.arg0 = resolve(nd.arg0)
				nd.arg1 = resolve(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = resolve(nd.arg2)
				}
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
			default:
				nd.arg0 = resolve(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					nd.arg1 = resolve(nd.arg1)
				}
			}
		}
	}
	for pi := range f.phis {
		p := &f.phis[pi]
		if f.nodes[p.valID].dead {
			continue
		}
		for k := uint16(0); k < p.inCount; k++ {
			inp := &f.phiInputs[p.inStart+uint32(k)]
			inp.val = resolve(inp.val)
		}
	}
	return true
}

// runDomGVN eliminates redundant pure ALU/address/FP expressions across
// dominated blocks at the same loop depth without crossing calls or stretching
// live ranges past a small dominator-tree distance.
func (f *irFunc) runDomGVN() bool {
	nBlocks := len(f.blocks)
	nNodes := len(f.nodes)
	if len(f.rpo) < 3 || nBlocks > 4096 || nNodes < 16 {
		return false
	}
	tmpMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(tmpMark)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}
	idom := irArenaMakeNoZero[int](f.tmpArena, nBlocks)
	for i := range idom {
		idom[i] = -1
	}
	idom[f.rpo[0]] = int(f.rpo[0])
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
		for ri := 1; ri < len(f.rpo); ri++ {
			bid := f.rpo[ri]
			newIDom := -1
			for _, p := range f.blocks[bid].preds {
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
	domHead := irArenaMakeNoZero[int32](f.tmpArena, nBlocks)
	domNext := irArenaMakeNoZero[int32](f.tmpArena, nBlocks)
	for i := range domHead {
		domHead[i] = -1
		domNext[i] = -1
	}
	for ri := len(f.rpo) - 1; ri >= 1; ri-- {
		bid := f.rpo[ri]
		p := idom[bid]
		if p >= 0 && p != int(bid) {
			domNext[bid] = domHead[p]
			domHead[p] = int32(bid)
		}
	}

	type gvnKey struct {
		op    irOp
		typ   machineType
		sub   uint8
		imm32 uint32
		a0    uint16
		a1    uint16
		a2    uint16
	}
	type gvnVal struct {
		nid       uint16
		domDepth  uint16
		loopDepth uint8
		callEpoch uint32
	}
	type undoEntry struct {
		slot uint32
		prev gvnVal
		had  bool
	}
	type gvnSlot struct {
		key gvnKey
		val gvnVal
		occ bool
	}
	isGVNOp := func(op irOp) (ok, comm bool) {
		switch op {
		case irI32Add, irI32Mul, irI32And, irI32Or, irI32Xor,
			irI64Add, irI64Mul, irI64And, irI64Or, irI64Xor,
			irF32Add, irF32Mul, irF64Add, irF64Mul:
			return true, true
		case irI32Sub, irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr,
			irI64Sub, irI64Shl, irI64ShrS, irI64ShrU, irI64Rotl, irI64Rotr,
			irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap,
			irI32Umulh, irI32Smulh, irI64Umulh, irI64Smulh,
			irI64Clz, irI64Ctz, irI64Popcnt,
			irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
			irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
			irF32Sub, irF32Div, irF64Sub, irF64Div,
			irF32Abs, irF32Neg, irF32Sqrt, irF64Abs, irF64Neg, irF64Sqrt,
			irHostBase, irHostConstBase, irSelect:
			return true, false
		}
		return false, false
	}

	var remap []uint16
	hasRemap := false
	setRemap := func(oldV, newV uint16) {
		if remap == nil {
			remap = irArenaMakeNoZero[uint16](f.tmpArena, len(f.nodes)+64)
			for i := range remap {
				remap[i] = railIRNoVal
			}
		} else if int(oldV) >= len(remap) {
			oldLen := len(remap)
			next := irArenaMakeNoZero[uint16](f.tmpArena, len(f.nodes)+64)
			copy(next, remap)
			for i := oldLen; i < len(next); i++ {
				next[i] = railIRNoVal
			}
			remap = next
		}
		remap[oldV] = newV
		hasRemap = true
	}
	resolve := func(v uint16) uint16 {
		if !hasRemap || v == railIRNoVal {
			return v
		}
		for int(v) < len(remap) {
			nv := remap[v]
			if nv == railIRNoVal {
				return v
			}
			v = nv
		}
		return v
	}

	tblSz := 64
	for tblSz < nNodes*2 {
		tblSz <<= 1
	}
	seenTbl := irArenaMake[gvnSlot](f.tmpArena, tblSz)
	seenMask := uint32(tblSz - 1)
	hashGVN := func(k gvnKey) uint32 {
		h := uint32(k.op)*0x9e3779b1 ^ uint32(k.sub)*0x85ebca6b ^ uint32(k.typ)*0xc2b2ae35
		h ^= k.imm32 * 0x27d4eb2d
		h ^= (uint32(k.a0) | uint32(k.a1)<<16) * 0x165667b1
		h ^= uint32(k.a2) * 0x9e3779b9
		h ^= h >> 16
		return h
	}
	type constCanonKey struct {
		op   irOp
		bits uint64
	}
	type constCanonEntry struct {
		key  constCanonKey
		val  uint16
		used bool
	}
	var constStack [64]constCanonEntry
	constCount := 0
	var constCanon map[constCanonKey]uint16
	canonArg := func(v uint16) uint16 {
		v = resolve(v)
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return v
		}
		if vn := &f.nodes[v]; vn.op.isConst() {
			ck := constCanonKey{op: vn.op, bits: vn.imm64}
			if constCanon == nil {
				h := (ck.bits*0x9e3779b97f4a7c15 ^ uint64(ck.op)*0xbf58476d1ce4e5b9) & 63
				for probe := uint64(0); probe < 64; probe++ {
					slot := &constStack[(h+probe)&63]
					if !slot.used {
						if constCount < 48 {
							slot.key = ck
							slot.val = v
							slot.used = true
							constCount++
							return v
						}
						constCanon = make(map[constCanonKey]uint16, 64)
						for i := range constStack {
							if constStack[i].used {
								constCanon[constStack[i].key] = constStack[i].val
							}
						}
						constCanon[ck] = v
						return v
					}
					if slot.key == ck {
						return slot.val
					}
				}
			}
			if c, ok := constCanon[ck]; ok {
				return c
			}
			constCanon[ck] = v
		}
		return v
	}
	undo := irArenaCap[undoEntry](f.tmpArena, min(nNodes, 1024))
	var callEpoch uint32

	var dfs func(bid uint16, domDepth uint16, epoch uint32)
	dfs = func(bid uint16, domDepth uint16, epoch uint32) {
		b := &f.blocks[bid]
		mark := len(undo)
		curEpoch := epoch
		if b.isLoopHdr {
			callEpoch++
			curEpoch = callEpoch
		} else {
			for _, p := range b.preds {
				if f.blocks[p].loopDepth > b.loopDepth {
					callEpoch++
					curEpoch = callEpoch
					break
				}
			}
		}
		if f.hasAnyCall && len(b.preds) > 1 {
			// A merge block in a function with calls might have a call on a side path
			// between an ancestor dominator and this block.
			callEpoch++
			curEpoch = callEpoch
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irCall || nd.op == irCallIndirect || nd.op == irMemCopy || nd.op == irMemFill || nd.op == irMemGrow {
				callEpoch++
				curEpoch = callEpoch
				continue
			}
			ok, comm := isGVNOp(nd.op)
			if !ok {
				continue
			}
			a0 := canonArg(nd.arg0)
			a1 := canonArg(nd.arg1)
			a2 := canonArg(nd.arg2)
			if comm && a0 > a1 {
				a0, a1 = a1, a0
			}
			k := gvnKey{op: nd.op, typ: nd.typ, sub: nd.sub, imm32: nd.imm32, a0: a0, a1: a1, a2: a2}
			slot := hashGVN(k) & seenMask
			var prev gvnVal
			hit := false
			for {
				s := &seenTbl[slot]
				if !s.occ {
					break
				}
				if s.key == k {
					prev = s.val
					hit = true
					break
				}
				slot = (slot + 1) & seenMask
			}
			if hit &&
				prev.callEpoch == curEpoch &&
				prev.loopDepth == b.loopDepth &&
				domDepth-prev.domDepth <= 4 {
				setRemap(nid, prev.nid)
				nd.dead = true
			} else {
				undo = append(undo, undoEntry{slot: slot, prev: prev, had: hit})
				seenTbl[slot] = gvnSlot{
					key: k,
					val: gvnVal{nid: nid, domDepth: domDepth, loopDepth: b.loopDepth, callEpoch: curEpoch},
					occ: true,
				}
			}
		}
		for c := domHead[bid]; c >= 0; c = domNext[c] {
			dfs(uint16(c), domDepth+1, curEpoch)
		}
		for i := len(undo) - 1; i >= mark; i-- {
			u := undo[i]
			if u.had {
				seenTbl[u.slot].val = u.prev
			} else {
				seenTbl[u.slot].occ = false
			}
		}
		undo = undo[:mark]
	}
	dfs(f.rpo[0], 0, 0)

	if !hasRemap {
		return false
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			b.termCond = resolve(b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					f.extraArgs[nd.arg0+k] = resolve(f.extraArgs[nd.arg0+k])
				}
			case irSelect, irMemCopy, irMemFill:
				nd.arg0 = resolve(nd.arg0)
				nd.arg1 = resolve(nd.arg1)
				nd.arg2 = resolve(nd.arg2)
			case irLoad:
				nd.arg0 = resolve(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = resolve(nd.arg2)
				}
			case irStore:
				nd.arg0 = resolve(nd.arg0)
				nd.arg1 = resolve(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = resolve(nd.arg2)
				}
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
			default:
				nd.arg0 = resolve(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					nd.arg1 = resolve(nd.arg1)
				}
			}
		}
	}
	for pi := range f.phis {
		p := &f.phis[pi]
		if f.nodes[p.valID].dead {
			continue
		}
		for k := uint16(0); k < p.inCount; k++ {
			inp := &f.phiInputs[p.inStart+uint32(k)]
			inp.val = resolve(inp.val)
		}
	}
	return true
}

// foldRangeCheckBranches collapses consecutive signed bounds-check branches to
// the same target T (`x <s 0 || x >=s K` -> `x >=u K` for constant K > 0).
func (f *irFunc) foldRangeCheckBranches() bool {
	if len(f.blocks) < 3 || len(f.rpo) < 3 {
		return false
	}
	isConstVal := func(v uint16) (int32, bool) {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return 0, false
		}
		nd := &f.nodes[v]
		if nd.op == irConstI32 {
			return int32(nd.imm64), true
		}
		return 0, false
	}
	matchLtZero := func(condID uint16, jumpOnTrue bool) (uint16, bool) {
		if condID == railIRNoVal || int(condID) >= len(f.nodes) {
			return 0, false
		}
		cn := &f.nodes[condID]
		if cn.dead {
			return 0, false
		}
		c0, ok0 := isConstVal(cn.arg0)
		c1, ok1 := isConstVal(cn.arg1)
		if jumpOnTrue {
			switch cn.op {
			case irI32LtS:
				if ok1 && c1 == 0 {
					return cn.arg0, true
				}
			case irI32LeS:
				if ok1 && c1 == -1 {
					return cn.arg0, true
				}
			case irI32GtS:
				if ok0 && c0 == 0 {
					return cn.arg1, true
				}
			case irI32GeS:
				if ok0 && c0 == -1 {
					return cn.arg1, true
				}
			}
		} else {
			switch cn.op {
			case irI32GeS:
				if ok1 && c1 == 0 {
					return cn.arg0, true
				}
			case irI32GtS:
				if ok1 && c1 == -1 {
					return cn.arg0, true
				}
			case irI32LeS:
				if ok0 && c0 == 0 {
					return cn.arg1, true
				}
			case irI32LtS:
				if ok0 && c0 == -1 {
					return cn.arg1, true
				}
			}
		}
		return 0, false
	}
	matchUpper := func(condID uint16, jumpOnTrue bool) (x uint16, kID uint16, strictGt bool, ok bool) {
		if condID == railIRNoVal || int(condID) >= len(f.nodes) {
			return 0, 0, false, false
		}
		cn := &f.nodes[condID]
		if cn.dead {
			return 0, 0, false, false
		}
		c0, ok0 := isConstVal(cn.arg0)
		c1, ok1 := isConstVal(cn.arg1)
		if jumpOnTrue {
			switch cn.op {
			case irI32GeS:
				if ok1 && c1 > 0 {
					return cn.arg0, cn.arg1, false, true
				}
			case irI32GtS:
				if ok1 && c1 >= 0 {
					return cn.arg0, cn.arg1, true, true
				}
			case irI32LeS:
				if ok0 && c0 > 0 {
					return cn.arg1, cn.arg0, false, true
				}
			case irI32LtS:
				if ok0 && c0 >= 0 {
					return cn.arg1, cn.arg0, true, true
				}
			}
		} else {
			switch cn.op {
			case irI32LtS:
				if ok1 && c1 > 0 {
					return cn.arg0, cn.arg1, false, true
				}
			case irI32LeS:
				if ok1 && c1 >= 0 {
					return cn.arg0, cn.arg1, true, true
				}
			case irI32GtS:
				if ok0 && c0 > 0 {
					return cn.arg1, cn.arg0, false, true
				}
			case irI32GeS:
				if ok0 && c0 >= 0 {
					return cn.arg1, cn.arg0, true, true
				}
			}
		}
		return 0, 0, false, false
	}
	hasLivePhi := func(blk *irBlock) bool {
		for _, pnid := range blk.phis {
			if !f.nodes[pnid].dead {
				return true
			}
		}
		return false
	}
	hasPred := func(blk *irBlock, predID uint16) bool {
		for _, p := range blk.preds {
			if p == predID {
				return true
			}
		}
		return false
	}
	changed := false
	for _, aID := range f.rpo {
		if len(f.nodes) >= railIRMaxNodes-2 {
			break
		}
		a := &f.blocks[aID]
		if a.term != irTermBranch || a.termCond == railIRNoVal ||
			a.succ0 == railIRNoBlock || a.succ1 == railIRNoBlock ||
			a.succ0 == a.succ1 || a.succ0 == aID || a.succ1 == aID {
			continue
		}
		for dir := 0; dir < 2; dir++ {
			var tID, bID uint16
			aJumpOnTrue := dir == 0
			if aJumpOnTrue {
				tID, bID = a.succ0, a.succ1
			} else {
				tID, bID = a.succ1, a.succ0
			}
			if bID == 0 {
				continue
			}
			b := &f.blocks[bID]
			if b.isLoopHdr || b.loopDepth != a.loopDepth || len(b.preds) != 1 || b.preds[0] != aID || hasLivePhi(b) {
				continue
			}
			if b.term != irTermBranch || b.termCond == railIRNoVal ||
				b.succ0 == railIRNoBlock || b.succ1 == railIRNoBlock ||
				b.succ0 == b.succ1 || b.succ0 == bID || b.succ1 == bID ||
				b.succ0 == aID || b.succ1 == aID {
				continue
			}
			var cID uint16
			var bJumpOnTrue bool
			if b.succ0 == tID {
				cID = b.succ1
				bJumpOnTrue = true
			} else if b.succ1 == tID {
				cID = b.succ0
				bJumpOnTrue = false
			} else {
				continue
			}
			if cID == tID || cID == aID || cID == bID || hasPred(&f.blocks[cID], aID) {
				continue
			}
			nonConst := 0
			okB := true
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				if !nd.op.isPure() || nd.op == irParam || nd.op == irPhi || nd.op == irNop || nd.op == irHostBase || nd.op == irHostConstBase {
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
			if x1, ok1 := matchLtZero(a.termCond, aJumpOnTrue); ok1 {
				if x2, k2, sg, ok2 := matchUpper(b.termCond, bJumpOnTrue); ok2 && x1 == x2 {
					xID, kID, strictGt = x1, k2, sg
				} else {
					continue
				}
			} else if x1, k1, sg, ok1 := matchUpper(a.termCond, aJumpOnTrue); ok1 {
				if x2, ok2 := matchLtZero(b.termCond, bJumpOnTrue); ok2 && x1 == x2 {
					xID, kID, strictGt = x1, k1, sg
				} else {
					continue
				}
			} else {
				continue
			}
			tBlk := &f.blocks[tID]
			phiOK := true
			for _, pnid := range tBlk.phis {
				if f.nodes[pnid].dead {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				var vA, vB uint16 = railIRNoVal, railIRNoVal
				for k := uint16(0); k < p.inCount; k++ {
					inp := f.phiInputs[p.inStart+uint32(k)]
					if inp.pred == aID {
						vA = inp.val
					} else if inp.pred == bID {
						vB = inp.val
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

			for _, nid := range b.nodes {
				f.nodes[nid].block = aID
				a.nodes = append(a.nodes, nid)
			}
			b.nodes = nil
			b.preds = nil
			b.term = irTermNone
			b.termCond = railIRNoVal
			b.succ0 = railIRNoBlock
			b.succ1 = railIRNoBlock

			newOp := irI32GeU
			if strictGt {
				newOp = irI32GtU
			}
			cmpID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op:       newOp,
				typ:      mtI32,
				arg0:     xID,
				arg1:     kID,
				arg2:     railIRNoVal,
				block:    aID,
				physReg:  regNone,
				homeSlot: -1,
			})
			a.nodes = append(a.nodes, cmpID)
			a.termCond = cmpID
			a.succ0 = tID
			a.succ1 = cID

			newPreds := tBlk.preds[:0]
			for _, p := range tBlk.preds {
				if p != bID {
					newPreds = append(newPreds, p)
				}
			}
			tBlk.preds = newPreds
			for _, pnid := range tBlk.phis {
				if f.nodes[pnid].dead {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				w := uint16(0)
				for k := uint16(0); k < p.inCount; k++ {
					inp := f.phiInputs[p.inStart+uint32(k)]
					if inp.pred != bID {
						f.phiInputs[p.inStart+uint32(w)] = inp
						w++
					}
				}
				p.inCount = w
			}

			cBlk := &f.blocks[cID]
			for pi := range cBlk.preds {
				if cBlk.preds[pi] == bID {
					cBlk.preds[pi] = aID
				}
			}
			for _, pnid := range cBlk.phis {
				if f.nodes[pnid].dead {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					if f.phiInputs[p.inStart+uint32(k)].pred == bID {
						f.phiInputs[p.inStart+uint32(k)].pred = aID
					}
				}
			}

			for bi := range f.blocks {
				if f.blocks[bi].loopEndBlk == bID {
					f.blocks[bi].loopEndBlk = aID
				}
			}

			changed = true
			break
		}
	}
	if changed {
		f.computeRPO()
	}
	return changed
}

// splitColdTrapOrBranches splits cold trap-guarded OR-branches
// `if (a | b) goto trapBlk else contBlk` (where trapBlk always traps, has no
// phis, and at least one operand is a compare or boolean OR/AND) into
// consecutive macro-fused compare-and-branch checks:
//
//	origBlk: if (a) goto trapBlk else midBlk
//	midBlk:  if (b) goto trapBlk else contBlk
//
// Because bitwise OR of two i32 values is non-zero iff at least one operand is
// non-zero, this is exact for all i32 operands. Sinking pure single-use
// operands of `b` into midBlk eliminates setcc/movzbl/or/test chains on amd64
// and exposes individual checks to foldRangeCheckBranches, foldDominatedBranches,
// and hoistPureLoopBoundsChecks.
func (f *irFunc) splitColdTrapOrBranches() bool {
	if len(f.blocks) < 2 || len(f.rpo) < 2 || len(f.blocks) >= railIRMaxBlocks-16 {
		return false
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)

	alwaysTraps := irArenaMake[bool](f.tmpArena, len(f.blocks))
	hasAnyTrap := false
	for ri := len(f.rpo) - 1; ri >= 0; ri-- {
		bid := f.rpo[ri]
		b := &f.blocks[bid]
		switch b.term {
		case irTermTrap:
			alwaysTraps[bid] = true
			hasAnyTrap = true
		case irTermJump:
			if b.succ0 != railIRNoBlock && alwaysTraps[b.succ0] {
				alwaysTraps[bid] = true
			}
		case irTermBranch:
			if b.succ0 != railIRNoBlock && b.succ1 != railIRNoBlock && alwaysTraps[b.succ0] && alwaysTraps[b.succ1] {
				alwaysTraps[bid] = true
			}
		}
	}
	if !hasAnyTrap {
		return false
	}

	isBoolOrCmp := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return false
		}
		op := f.nodes[v].op
		return op.isCompare() || op == irI32Or || op == irI32And
	}

	hasLivePhi := func(bid uint16) bool {
		for _, pnid := range f.blocks[bid].phis {
			if !f.nodes[pnid].dead {
				return true
			}
		}
		return false
	}

	hasCand := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.term != irTermBranch || b.termCond == railIRNoVal || b.succ0 == b.succ1 {
			continue
		}
		if b.succ0 == railIRNoBlock || b.succ1 == railIRNoBlock {
			continue
		}
		if !alwaysTraps[b.succ0] || alwaysTraps[b.succ1] || hasLivePhi(b.succ0) {
			continue
		}
		cn := &f.nodes[b.termCond]
		if !cn.dead && cn.op == irI32Or && cn.block == bid && cn.arg0 != cn.arg1 &&
			(isBoolOrCmp(cn.arg0) || isBoolOrCmp(cn.arg1)) {
			hasCand = true
			break
		}
	}
	if !hasCand {
		return false
	}

	nNodes := len(f.nodes)
	uses := irArenaMake[int32](f.tmpArena, nNodes)
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal && int(b.termCond) < nNodes {
			uses[b.termCond]++
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op == irPhi {
				continue
			}
			args, nA, extra := f.nodeArgs(nd)
			for i := 0; i < nA; i++ {
				if args[i] != railIRNoVal && int(args[i]) < nNodes {
					uses[args[i]]++
				}
			}
			for _, arg := range extra {
				if arg != railIRNoVal && int(arg) < nNodes {
					uses[arg]++
				}
			}
		}
		for _, pid := range b.phis {
			pnd := &f.nodes[pid]
			if pnd.dead || pnd.op != irPhi {
				continue
			}
			pd := &f.phis[pnd.arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				v := f.phiInputs[pd.inStart+uint32(k)].val
				if v != railIRNoVal && int(v) < nNodes {
					uses[v]++
				}
			}
		}
	}

	sunk := irArenaMake[bool](f.tmpArena, nNodes)
	changed := false
	work := make([]uint16, 0, len(f.rpo))
	work = append(work, f.rpo...)
	for wi := 0; wi < len(work) && len(f.blocks) < railIRMaxBlocks-16; wi++ {
		bid := work[wi]
		b := &f.blocks[bid]
		if b.term != irTermBranch || b.termCond == railIRNoVal || b.succ0 == b.succ1 {
			continue
		}
		trapID, contID := b.succ0, b.succ1
		if trapID == railIRNoBlock || contID == railIRNoBlock || int(trapID) >= len(alwaysTraps) {
			continue
		}
		contIsTrap := int(contID) < len(alwaysTraps) && alwaysTraps[contID]
		if !alwaysTraps[trapID] || contIsTrap || hasLivePhi(trapID) {
			continue
		}
		orID := b.termCond
		if int(orID) >= nNodes || uses[orID] != 1 {
			continue
		}
		orn := &f.nodes[orID]
		if orn.dead || orn.op != irI32Or || orn.block != bid || orn.arg0 == railIRNoVal || orn.arg1 == railIRNoVal || orn.arg0 == orn.arg1 {
			continue
		}
		aID, bID := orn.arg0, orn.arg1
		if !isBoolOrCmp(aID) && !isBoolOrCmp(bID) {
			continue
		}

		var sunkList [16]uint16
		nSunk := 0
		if int(bID) < nNodes {
			bn := &f.nodes[bID]
			if !bn.dead && bn.block == bid && bn.op.isPure() && bn.op != irPhi && bn.op != irParam && !bn.op.isConst() && uses[bID] == 1 {
				sunk[bID] = true
				sunkList[nSunk] = bID
				nSunk++
			}
		}
		if nSunk > 0 {
			for i := len(b.nodes) - 1; i >= 0 && nSunk < len(sunkList); i-- {
				nid := b.nodes[i]
				if nid == orID || nid == aID || int(nid) >= nNodes || sunk[nid] {
					continue
				}
				nd := &f.nodes[nid]
				if nd.dead || !nd.op.isPure() || nd.op == irPhi || nd.op == irParam || nd.op.isConst() {
					continue
				}
				sunkUses := int32(0)
				for si := 0; si < nSunk; si++ {
					sn := &f.nodes[sunkList[si]]
					args, nA, extra := f.nodeArgs(sn)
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

		midID := uint16(len(f.blocks))
		midNodes := irArenaCap[uint16](f.arena, nSunk)
		kept := b.nodes[:0]
		for _, nid := range b.nodes {
			if nid == orID {
				continue
			}
			if int(nid) < nNodes && sunk[nid] {
				f.nodes[nid].block = midID
				midNodes = append(midNodes, nid)
				continue
			}
			kept = append(kept, nid)
		}
		b.nodes = kept
		for si := 0; si < nSunk; si++ {
			sunk[sunkList[si]] = false
		}
		orn.dead = true
		uses[orID] = 0

		f.blocks = append(f.blocks, irBlock{
			id:         midID,
			preds:      []uint16{bid},
			nodes:      midNodes,
			term:       irTermBranch,
			termCond:   bID,
			succ0:      trapID,
			succ1:      contID,
			loopDepth:  b.loopDepth,
			loopEndBlk: railIRNoBlock,
		})
		b = &f.blocks[bid]
		b.termCond = aID
		b.succ1 = midID

		f.blocks[trapID].preds = append(f.blocks[trapID].preds, midID)
		cBlk := &f.blocks[contID]
		for pi := range cBlk.preds {
			if cBlk.preds[pi] == bid {
				cBlk.preds[pi] = midID
				break
			}
		}
		for _, pnid := range cBlk.phis {
			if f.nodes[pnid].dead {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				if f.phiInputs[p.inStart+uint32(k)].pred == bid {
					f.phiInputs[p.inStart+uint32(k)].pred = midID
				}
			}
		}
		for bi := range f.blocks {
			if f.blocks[bi].loopEndBlk == bid {
				f.blocks[bi].loopEndBlk = midID
			}
		}

		changed = true
		if int(aID) < nNodes && f.nodes[aID].op == irI32Or {
			work = append(work, bid)
		}
		if int(bID) < nNodes && f.nodes[bID].op == irI32Or {
			work = append(work, midID)
		}
	}
	if changed {
		f.computeRPO()
	}
	return changed
}

// combineAdjacentByteLoads fuses same-block pairs of adjacent i32.load8_u loads
// combined via `(load8_u(p) << 8) | load8_u(p+1)` (big-endian) or
// `(load8_u(p+1) << 8) | load8_u(p)` (little-endian) into a single i32.load16_u
// (with byte-swap for big-endian). Only fires when both loads share the exact
// same base SSA node and differ by +1 in static imm32 offset (100% trap-equivalent)
// with no intervening memory writes.
func (f *irFunc) combineAdjacentByteLoads() bool {
	if len(f.nodes) > railIRMaxNodes-64 {
		return false
	}
	nNodes := len(f.nodes)
	// Quick pre-scan: only compute use counts if the function has any i32.load8_u.
	hasByteLoad, hasOr := false, false
	for i := 0; i < nNodes; i++ {
		nd := &f.nodes[i]
		if nd.dead {
			continue
		}
		if nd.op == irLoad && nd.typ == mtI32 && nd.sub == irMemI8U {
			hasByteLoad = true
		} else if nd.op == irI32Or {
			hasOr = true
		}
		if hasByteLoad && hasOr {
			break
		}
	}
	if !hasByteLoad || !hasOr {
		return false
	}
	cMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(cMark)
	useCnt := irArenaMake[uint16](f.tmpArena, nNodes)
	incUse := func(v uint16) {
		if v != railIRNoVal && int(v) < nNodes && useCnt[v] < 0xFFFF {
			useCnt[v]++
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		incUse(b.termCond)
		for _, pnid := range b.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.op != irPhi {
				continue
			}
			pd := &f.phis[pnd.arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				incUse(f.phiInputs[pd.inStart+uint32(k)].val)
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			args, nA, extra := f.nodeArgs(nd)
			for i := 0; i < nA; i++ {
				incUse(args[i])
			}
			for _, v := range extra {
				incUse(v)
			}
		}
	}
	loadEpoch := irArenaMake[int32](f.tmpArena, nNodes)
	var epoch int32
	changed := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if len(b.nodes) < 4 {
			continue
		}
		epoch++
		var newNodes []uint16
		for i, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			if nd.op == irLoad {
				if nd.typ == mtI32 && nd.sub == irMemI8U && nd.arg0 != railIRNoVal {
					loadEpoch[nid] = epoch
				}
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			if !nd.op.isPure() {
				epoch++
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			if (nd.op == irI32Or || nd.op == irI32Add) && nd.typ == mtI32 &&
				nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && len(f.nodes) < railIRMaxNodes-16 {
				var shlID, otherID uint16
				if int(nd.arg0) < nNodes && f.nodes[nd.arg0].op == irI32Shl && f.nodes[nd.arg0].block == bid {
					shlID, otherID = nd.arg0, nd.arg1
				} else if int(nd.arg1) < nNodes && f.nodes[nd.arg1].op == irI32Shl && f.nodes[nd.arg1].block == bid {
					shlID, otherID = nd.arg1, nd.arg0
				}
				if shlID != 0 && int(otherID) < nNodes {
					shlNd := &f.nodes[shlID]
					if shlNd.arg0 != railIRNoVal && int(shlNd.arg0) < nNodes &&
						shlNd.arg1 != railIRNoVal && f.nodes[shlNd.arg1].op == irConstI32 &&
						(uint32(f.nodes[shlNd.arg1].imm64)&31) == 8 {
						ldHiShift := shlNd.arg0
						ldLoByte := otherID
						if loadEpoch[ldHiShift] == epoch && loadEpoch[ldLoByte] == epoch {
							nHi := &f.nodes[ldHiShift]
							nLo := &f.nodes[ldLoByte]
							if nHi.arg0 == nLo.arg0 {
								if nHi.imm32 == nLo.imm32+1 && nLo.imm32 < 0xFFFFFFFF {
									// Little-endian: (load8_u(p+1) << 8) | load8_u(p) -> load16_u(p)
									nd.op = irLoad
									nd.sub = irMemI16U
									nd.arg0 = nLo.arg0
									nd.arg1 = railIRNoVal
									nd.arg2 = railIRNoVal
									nd.imm32 = nLo.imm32
									if useCnt[shlID] == 1 && useCnt[ldHiShift] == 1 {
										f.nodes[shlID].dead = true
										f.nodes[ldHiShift].dead = true
									}
									if useCnt[ldLoByte] == 1 {
										f.nodes[ldLoByte].dead = true
									}
									if newNodes != nil {
										newNodes = append(newNodes, nid)
									}
									changed = true
									continue
								} else if nLo.imm32 == nHi.imm32+1 && nHi.imm32 < 0xFFFFFFFF {
									// Big-endian: (load8_u(p) << 8) | load8_u(p+1) -> ((w & 0xff) << 8) | (w >> 8)
									wID := uint16(len(f.nodes))
									f.nodes = append(f.nodes, irNode{
										op: irLoad, typ: mtI32, sub: irMemI16U,
										arg0: nHi.arg0, arg1: railIRNoVal, arg2: railIRNoVal,
										imm32: nHi.imm32, block: bid, physReg: regNone, homeSlot: railIRNoSlot,
									})
									cFF := uint16(len(f.nodes))
									f.nodes = append(f.nodes, irNode{
										op: irConstI32, typ: mtI32, imm64: 0xFF, block: bid,
										physReg: regNone, homeSlot: railIRNoSlot, remat: true,
									})
									c8 := uint16(len(f.nodes))
									f.nodes = append(f.nodes, irNode{
										op: irConstI32, typ: mtI32, imm64: 8, block: bid,
										physReg: regNone, homeSlot: railIRNoSlot, remat: true,
									})
									loID := uint16(len(f.nodes))
									f.nodes = append(f.nodes, irNode{
										op: irI32And, typ: mtI32, arg0: wID, arg1: cFF, arg2: railIRNoVal,
										block: bid, physReg: regNone, homeSlot: railIRNoSlot,
									})
									hiID := uint16(len(f.nodes))
									f.nodes = append(f.nodes, irNode{
										op: irI32Shl, typ: mtI32, arg0: loID, arg1: c8, arg2: railIRNoVal,
										block: bid, physReg: regNone, homeSlot: railIRNoSlot,
									})
									shrID := uint16(len(f.nodes))
									f.nodes = append(f.nodes, irNode{
										op: irI32ShrU, typ: mtI32, arg0: wID, arg1: c8, arg2: railIRNoVal,
										block: bid, physReg: regNone, homeSlot: railIRNoSlot,
									})
									nd = &f.nodes[nid]
									nd.op = irI32Or
									nd.arg0 = hiID
									nd.arg1 = shrID
									nd.arg2 = railIRNoVal
									if useCnt[shlID] == 1 && useCnt[ldHiShift] == 1 {
										f.nodes[shlID].dead = true
										f.nodes[ldHiShift].dead = true
									}
									if useCnt[ldLoByte] == 1 {
										f.nodes[ldLoByte].dead = true
									}
									if newNodes == nil {
										newNodes = make([]uint16, 0, len(b.nodes)+8)
										newNodes = append(newNodes, b.nodes[:i]...)
									}
									newNodes = append(newNodes, wID, cFF, c8, loID, hiID, shrID, nid)
									changed = true
									continue
								}
							}
						}
					}
				}
			}
			if newNodes != nil {
				newNodes = append(newNodes, nid)
			}
		}
		if newNodes != nil {
			b.nodes = newNodes
		}
	}
	return changed
}

// peepholeKnownBits performs an O(N) optimistic fixed-point known-bits analysis
// over sealed i32 SSA values (including loop Phis, e.g., odd tagged ints
// `phi(1, phi + 2)` or aligned pointers `phi(0, phi + 8)`). Once a true fixed
// point is reached, it folds provably constant bitwise/compare/eqz/select ops
// and constant branch conditions.
func (f *irFunc) peepholeKnownBits() bool {
	nNodes := len(f.nodes)
	if nNodes < 4 || len(f.phis) == 0 || len(f.rpo) > 512 || f.opFlags&(irFlagBitwise|irFlagShift) == 0 || nNodes >= railIRMaxNodes-32 {
		return false
	}
	hasI32Phi := false
	for i := range f.phis {
		p := &f.phis[i]
		if p.typ == mtI32 && p.valID != railIRNoVal && int(p.valID) < nNodes && !f.nodes[p.valID].dead {
			hasI32Phi = true
			break
		}
	}
	if !hasI32Phi {
		return false
	}

	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	ones := irArenaMake[uint32](f.tmpArena, nNodes)
	zeros := irArenaMake[uint32](f.tmpArena, nNodes)
	vis := irArenaMake[uint8](f.tmpArena, nNodes)

	for i := 0; i < nNodes; i++ {
		nd := &f.nodes[i]
		if !nd.dead && nd.op == irConstI32 {
			c := uint32(nd.imm64)
			ones[i] = c
			zeros[i] = ^c
			vis[i] = 1
		} else if !nd.dead && nd.typ != mtI32 {
			// Non-i32 nodes (e.g. i64 values consumed directly by i32 ops after
			// wrap elision) are treated as conservatively unknown i32 bit patterns
			// so they never leave downstream i32 nodes unvisited (vis==0).
			vis[i] = 1
		}
	}

	maxPasses := 1
	if f.hasAnyLoop {
		maxPasses = 6
	}
	converged := false
	for pass := 0; pass < maxPasses; pass++ {
		changed := false
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			for _, pnid := range b.phis {
				nd := &f.nodes[pnid]
				if nd.dead || nd.typ != mtI32 {
					continue
				}
				p := &f.phis[nd.arg0]
				if p.inCount == 0 {
					continue
				}
				o := ^uint32(0)
				z := ^uint32(0)
				hasVis := false
				for k := uint16(0); k < p.inCount; k++ {
					iv := f.phiInputs[p.inStart+uint32(k)].val
					if iv == pnid {
						continue
					}
					if iv == railIRNoVal || int(iv) >= nNodes {
						o, z = 0, 0
						hasVis = true
						break
					}
					if vis[iv] == 0 {
						continue
					}
					o &= ones[iv]
					z &= zeros[iv]
					hasVis = true
				}
				if hasVis && (vis[pnid] == 0 || ones[pnid] != o || zeros[pnid] != z) {
					vis[pnid] = 1
					ones[pnid] = o
					zeros[pnid] = z
					changed = true
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.typ != mtI32 {
					continue
				}
				var o, z uint32
				ready := true
				switch nd.op {
				case irConstI32:
					c := uint32(nd.imm64)
					o, z = c, ^c
				case irCopy:
					if nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes {
						if vis[nd.arg0] == 0 {
							ready = false
						} else {
							o, z = ones[nd.arg0], zeros[nd.arg0]
						}
					}
				case irLoad:
					switch nd.sub &^ irMemFlagMask {
					case irMemI8U:
						z = 0xFFFFFF00
					case irMemI16U:
						z = 0xFFFF0000
					}
				case irI32Or:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
						if vis[nd.arg0] == 0 || vis[nd.arg1] == 0 {
							ready = false
						} else {
							o = ones[nd.arg0] | ones[nd.arg1]
							z = zeros[nd.arg0] & zeros[nd.arg1]
						}
					}
				case irI32And:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
						if vis[nd.arg0] == 0 || vis[nd.arg1] == 0 {
							ready = false
						} else {
							o = ones[nd.arg0] & ones[nd.arg1]
							z = zeros[nd.arg0] | zeros[nd.arg1]
						}
					}
				case irI32Xor:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
						if vis[nd.arg0] == 0 || vis[nd.arg1] == 0 {
							ready = false
						} else {
							o0, z0 := ones[nd.arg0], zeros[nd.arg0]
							o1, z1 := ones[nd.arg1], zeros[nd.arg1]
							o = (o0 & z1) | (z0 & o1)
							z = (o0 & o1) | (z0 & z1)
						}
					}
				case irI32Shl:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
						if vis[nd.arg0] == 0 {
							ready = false
						} else {
							k := uint32(f.nodes[nd.arg1].imm64) & 31
							o = ones[nd.arg0] << k
							z = (zeros[nd.arg0] << k) | ((uint32(1) << k) - 1)
						}
					}
				case irI32ShrU:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
						if vis[nd.arg0] == 0 {
							ready = false
						} else {
							k := uint32(f.nodes[nd.arg1].imm64) & 31
							o = ones[nd.arg0] >> k
							z = (zeros[nd.arg0] >> k) | ^(^uint32(0) >> k)
						}
					}
				case irI32ShrS:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
						if vis[nd.arg0] == 0 {
							ready = false
						} else {
							k := uint32(f.nodes[nd.arg1].imm64) & 31
							o0, z0 := ones[nd.arg0], zeros[nd.arg0]
							topMask := ^(^uint32(0) >> k)
							o = o0 >> k
							if o0&(1<<31) != 0 {
								o |= topMask
							}
							z = z0 >> k
							if z0&(1<<31) != 0 {
								z |= topMask
							}
						}
					}
				case irI32Add:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
						if vis[nd.arg0] == 0 || vis[nd.arg1] == 0 {
							ready = false
						} else {
							o0, z0 := ones[nd.arg0], zeros[nd.arg0]
							o1, z1 := ones[nd.arg1], zeros[nd.arg1]
							k := bits.TrailingZeros32((^z0) & (^z1))
							var mask uint32
							if k >= 31 {
								mask = 0xFFFFFFFF
							} else {
								mask = (uint32(2) << uint(k)) - 1
							}
							o = ((o0 & z1) | (z0 & o1)) & mask
							z = ((o0 & o1) | (z0 & z1)) & mask
						}
					}
				case irI32Sub:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
						if vis[nd.arg0] == 0 || vis[nd.arg1] == 0 {
							ready = false
						} else {
							o0, z0 := ones[nd.arg0], zeros[nd.arg0]
							o1, z1 := ones[nd.arg1], zeros[nd.arg1]
							k := bits.TrailingZeros32((^o0) & (^z1))
							var mask uint32
							if k >= 31 {
								mask = 0xFFFFFFFF
							} else {
								mask = (uint32(2) << uint(k)) - 1
							}
							o = ((o0 & z1) | (z0 & o1)) & mask
							z = ((o0 & o1) | (z0 & z1)) & mask
						}
					}
				case irI32Mul:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
						if vis[nd.arg0] == 0 || vis[nd.arg1] == 0 {
							ready = false
						} else {
							o0, z0 := ones[nd.arg0], zeros[nd.arg0]
							o1, z1 := ones[nd.arg1], zeros[nd.arg1]
							if o0&o1&1 != 0 {
								o = 1
							}
							tz := bits.TrailingZeros32(^z0) + bits.TrailingZeros32(^z1)
							if tz >= 32 {
								z = 0xFFFFFFFF
							} else if tz > 0 {
								z = (uint32(1) << uint(tz)) - 1
							}
						}
					}
				case irSelect:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
						if vis[nd.arg0] == 0 || vis[nd.arg1] == 0 {
							ready = false
						} else if nd.arg2 != railIRNoVal && vis[nd.arg2] != 0 && ones[nd.arg2] != 0 {
							o, z = ones[nd.arg0], zeros[nd.arg0]
						} else if nd.arg2 != railIRNoVal && vis[nd.arg2] != 0 && zeros[nd.arg2] == 0xFFFFFFFF {
							o, z = ones[nd.arg1], zeros[nd.arg1]
						} else {
							o = ones[nd.arg0] & ones[nd.arg1]
							z = zeros[nd.arg0] & zeros[nd.arg1]
						}
					}
				case irI32Eqz:
					if nd.arg0 != railIRNoVal && vis[nd.arg0] != 0 {
						if ones[nd.arg0] != 0 {
							o, z = 0, 0xFFFFFFFF
						} else if zeros[nd.arg0] == 0xFFFFFFFF {
							o, z = 1, 0xFFFFFFFE
						} else {
							o, z = 0, 0xFFFFFFFE
						}
					} else {
						o, z = 0, 0xFFFFFFFE
					}
				case irI32Eq:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && vis[nd.arg0] != 0 && vis[nd.arg1] != 0 {
						o0, z0 := ones[nd.arg0], zeros[nd.arg0]
						o1, z1 := ones[nd.arg1], zeros[nd.arg1]
						if (o0&z1)|(z0&o1) != 0 {
							o, z = 0, 0xFFFFFFFF
						} else if o0 == o1 && z0 == z1 && (o0|z0) == 0xFFFFFFFF {
							o, z = 1, 0xFFFFFFFE
						} else {
							o, z = 0, 0xFFFFFFFE
						}
					} else {
						o, z = 0, 0xFFFFFFFE
					}
				case irI32Ne:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && vis[nd.arg0] != 0 && vis[nd.arg1] != 0 {
						o0, z0 := ones[nd.arg0], zeros[nd.arg0]
						o1, z1 := ones[nd.arg1], zeros[nd.arg1]
						if (o0&z1)|(z0&o1) != 0 {
							o, z = 1, 0xFFFFFFFE
						} else if o0 == o1 && z0 == z1 && (o0|z0) == 0xFFFFFFFF {
							o, z = 0, 0xFFFFFFFF
						} else {
							o, z = 0, 0xFFFFFFFE
						}
					} else {
						o, z = 0, 0xFFFFFFFE
					}
				case irI32Clz, irI32Ctz, irI32Popcnt:
					z = 0xFFFFFFC0
				default:
					if nd.op == irI64Eqz || (nd.op >= irI32Eq && nd.op <= irI64GeU) || (nd.op >= irF32Eq && nd.op <= irF64Ge) {
						z = 0xFFFFFFFE
					}
				}
				if ready && (vis[nid] == 0 || ones[nid] != o || zeros[nid] != z) {
					vis[nid] = 1
					ones[nid] = o
					zeros[nid] = z
					changed = true
				}
			}
		}
		if !changed || !f.hasAnyLoop {
			converged = true
			break
		}
	}
	if !converged {
		return false
	}
	// Soundness barrier: never fold if any live i32 Phi still has an unvisited
	// non-self input (which would have been optimistically skipped above).
	for _, bid := range f.rpo {
		for _, pnid := range f.blocks[bid].phis {
			nd := &f.nodes[pnid]
			if nd.dead || nd.typ != mtI32 {
				continue
			}
			p := &f.phis[nd.arg0]
			for k := uint16(0); k < p.inCount; k++ {
				iv := f.phiInputs[p.inStart+uint32(k)].val
				if iv == pnid || iv == railIRNoVal || int(iv) >= nNodes {
					continue
				}
				if vis[iv] == 0 {
					return false
				}
			}
		}
	}

	folded := false
	setConst := func(nd *irNode, c uint32) {
		nd.op = irConstI32
		nd.imm64 = uint64(c)
		nd.arg0 = railIRNoVal
		nd.arg1 = railIRNoVal
		nd.arg2 = railIRNoVal
		nd.sub = 0
		folded = true
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op == irConstI32 {
				continue
			}
			if nd.typ == mtI32 && vis[nid] != 0 && (ones[nid]&zeros[nid]) == 0 && (ones[nid]|zeros[nid]) == 0xFFFFFFFF && nd.op.isPure() {
				setConst(nd, ones[nid])
				continue
			}
			switch nd.op {
			case irI32Eqz:
				if nd.arg0 != railIRNoVal && vis[nd.arg0] != 0 && (ones[nd.arg0]&zeros[nd.arg0]) == 0 {
					if ones[nd.arg0] != 0 {
						setConst(nd, 0)
					} else if zeros[nd.arg0] == 0xFFFFFFFF {
						setConst(nd, 1)
					}
				}
			case irI32Eq, irI32Ne:
				if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && vis[nd.arg0] != 0 && vis[nd.arg1] != 0 &&
					(ones[nd.arg0]&zeros[nd.arg0]) == 0 && (ones[nd.arg1]&zeros[nd.arg1]) == 0 {
					o0, z0 := ones[nd.arg0], zeros[nd.arg0]
					o1, z1 := ones[nd.arg1], zeros[nd.arg1]
					if (o0&z1)|(z0&o1) != 0 {
						if nd.op == irI32Eq {
							setConst(nd, 0)
						} else {
							setConst(nd, 1)
						}
					} else if o0 == o1 && z0 == z1 && (o0|z0) == 0xFFFFFFFF {
						if nd.op == irI32Eq {
							setConst(nd, 1)
						} else {
							setConst(nd, 0)
						}
					}
				}
			case irSelect:
				if nd.arg2 != railIRNoVal && vis[nd.arg2] != 0 && (ones[nd.arg2]&zeros[nd.arg2]) == 0 {
					if ones[nd.arg2] != 0 {
						nd.op = irCopy
						nd.arg1 = railIRNoVal
						nd.arg2 = railIRNoVal
						folded = true
					} else if zeros[nd.arg2] == 0xFFFFFFFF {
						nd.op = irCopy
						nd.arg0 = nd.arg1
						nd.arg1 = railIRNoVal
						nd.arg2 = railIRNoVal
						folded = true
					}
				}
			case irI32And:
				if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
					var other uint16 = railIRNoVal
					var c uint32
					if f.nodes[nd.arg1].op == irConstI32 && vis[nd.arg0] != 0 {
						other, c = nd.arg0, uint32(f.nodes[nd.arg1].imm64)
					} else if f.nodes[nd.arg0].op == irConstI32 && vis[nd.arg1] != 0 {
						other, c = nd.arg1, uint32(f.nodes[nd.arg0].imm64)
					}
					if other != railIRNoVal && (ones[other]&zeros[other]) == 0 && ((^c)&^zeros[other]) == 0 {
						nd.op = irCopy
						nd.arg0 = other
						nd.arg1 = railIRNoVal
						folded = true
					}
				}
			case irI32Or:
				if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
					var other uint16 = railIRNoVal
					var c uint32
					if f.nodes[nd.arg1].op == irConstI32 && vis[nd.arg0] != 0 {
						other, c = nd.arg0, uint32(f.nodes[nd.arg1].imm64)
					} else if f.nodes[nd.arg0].op == irConstI32 && vis[nd.arg1] != 0 {
						other, c = nd.arg1, uint32(f.nodes[nd.arg0].imm64)
					}
					if other != railIRNoVal && (ones[other]&zeros[other]) == 0 && (c&^ones[other]) == 0 {
						nd.op = irCopy
						nd.arg0 = other
						nd.arg1 = railIRNoVal
						folded = true
					}
				}
			}
		}
		if b.term == irTermBranch && b.termCond != railIRNoVal && int(b.termCond) < nNodes &&
			f.nodes[b.termCond].op != irConstI32 && vis[b.termCond] != 0 && (ones[b.termCond]&zeros[b.termCond]) == 0 &&
			len(f.nodes) < railIRMaxNodes {
			if ones[b.termCond] != 0 || zeros[b.termCond] == 0xFFFFFFFF {
				var cv uint64
				if ones[b.termCond] != 0 {
					cv = 1
				}
				cid := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irConstI32, typ: mtI32, imm64: cv,
					arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
					block: bid, physReg: regNone, homeSlot: railIRNoSlot,
				})
				b.nodes = append(b.nodes, cid)
				b.termCond = cid
				folded = true
			}
		}
	}
	return folded
}
func (f *irFunc) appendPhiInputAlloc(phiIdx uint16, pred, val uint16) {
	pd := &f.phis[phiIdx]
	if pd.inCount < pd.inCap {
		f.phiInputs[pd.inStart+uint32(pd.inCount)] = irPhiInput{pred: pred, val: val}
		pd.inCount++
		return
	}
	newCap := pd.inCap * 2
	if newCap < 4 {
		newCap = 4
	}
	newStart := uint32(len(f.phiInputs))
	for k := uint16(0); k < pd.inCount; k++ {
		f.phiInputs = append(f.phiInputs, f.phiInputs[pd.inStart+uint32(k)])
	}
	f.phiInputs = append(f.phiInputs, irPhiInput{pred: pred, val: val})
	for k := pd.inCount + 1; k < newCap; k++ {
		f.phiInputs = append(f.phiInputs, irPhiInput{})
	}
	pd.inStart = newStart
	pd.inCount++
	pd.inCap = newCap
}

// reassociateLoopAdds folds chained constant additions inside loops:
//
//	add(add(x, c1), c2) -> add(x, c1 + c2)   (exact mod 2^32)
//
// This breaks serial dependency chains and exposes combined offsets to load/store
// addressing without increasing register pressure.
func (f *irFunc) reassociateLoopAdds() bool {
	if !f.hasAnyLoop || len(f.nodes) == 0 {
		return false
	}
	rMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(rMark)
	nBlks := len(f.blocks)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, nBlks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for ri, bid := range f.rpo {
		rpoIdx[bid] = ri
	}
	preOfBlk := irArenaMakeNoZero[uint16](f.tmpArena, nBlks)
	preDepth := irArenaMake[uint8](f.tmpArena, nBlks)
	for i := range preOfBlk {
		preOfBlk[i] = railIRNoBlock
	}
	natQ := irArenaCap[uint16](f.tmpArena, nBlks)
	inNat := irArenaMake[uint32](f.tmpArena, nBlks)
	var natEpoch uint32
	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || hdr.loopDepth == 0 || len(hdr.preds) != 2 {
			continue
		}
		p0, p1 := hdr.preds[0], hdr.preds[1]
		r0, r1 := rpoIdx[p0], rpoIdx[p1]
		hr := rpoIdx[hdrID]
		var preID, backID uint16 = railIRNoBlock, railIRNoBlock
		if r0 >= 0 && r0 < hr && r1 >= hr {
			preID, backID = p0, p1
		} else if r1 >= 0 && r1 < hr && r0 >= hr {
			preID, backID = p1, p0
		}
		if preID == railIRNoBlock || f.blocks[preID].term != irTermJump {
			continue
		}
		natEpoch++
		inNat[hdrID] = natEpoch
		preOfBlk[hdrID] = preID
		preDepth[hdrID] = hdr.loopDepth
		if backID != hdrID {
			inNat[backID] = natEpoch
			preOfBlk[backID] = preID
			preDepth[backID] = hdr.loopDepth
			natQ = append(natQ[:0], backID)
			for q := 0; q < len(natQ); q++ {
				cur := natQ[q]
				for _, pr := range f.blocks[cur].preds {
					if int(pr) < nBlks && rpoIdx[pr] >= 0 && inNat[pr] != natEpoch {
						inNat[pr] = natEpoch
						preOfBlk[pr] = preID
						preDepth[pr] = hdr.loopDepth
						natQ = append(natQ, pr)
					}
				}
			}
		}
	}
	type invAddKey struct {
		pre uint16
		a   uint16
		b   uint16
	}
	type invConstKey struct {
		pre uint16
		a   uint16
		c   uint32
	}
	var hoistedInvAdd map[invAddKey]uint16
	var hoistedInvConst map[invConstKey]uint16
	hoistInvPlusConst := func(preID, inv uint16, c uint32) uint16 {
		key := invConstKey{pre: preID, a: inv, c: c}
		if sumID, ok := hoistedInvConst[key]; ok {
			return sumID
		}
		cID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op: irConstI32, typ: mtI32, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
			imm64: uint64(c), block: preID, physReg: regNone, homeSlot: railIRNoSlot,
		})
		f.blocks[preID].nodes = append(f.blocks[preID].nodes, cID)
		sumID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op: irI32Add, typ: mtI32, arg0: inv, arg1: cID, arg2: railIRNoVal, block: preID,
			physReg: regNone, homeSlot: railIRNoSlot,
		})
		f.blocks[preID].nodes = append(f.blocks[preID].nodes, sumID)
		if hoistedInvConst == nil {
			hoistedInvConst = make(map[invConstKey]uint16, 8)
		}
		hoistedInvConst[key] = sumID
		return sumID
	}
	var idom []int
	dominates := func(a, b uint16) bool {
		if a == b || a == f.rpo[0] {
			return true
		}
		if rpoIdx[a] < 0 || rpoIdx[b] < 0 || rpoIdx[a] > rpoIdx[b] {
			return false
		}
		if idom == nil {
			idom = irArenaMakeNoZero[int](f.tmpArena, nBlks)
			for i := range idom {
				idom[i] = -1
			}
			idom[f.rpo[0]] = 0
			intersect := func(b1, b2 int) int {
				for b1 != b2 {
					for b1 > b2 {
						b1 = idom[f.rpo[b1]]
					}
					for b2 > b1 {
						b2 = idom[f.rpo[b2]]
					}
				}
				return b1
			}
			for ch := true; ch; {
				ch = false
				for i := 1; i < len(f.rpo); i++ {
					b0 := f.rpo[i]
					newIdom := -1
					for _, p := range f.blocks[b0].preds {
						if int(p) < nBlks && rpoIdx[p] >= 0 && idom[p] >= 0 {
							if newIdom < 0 {
								newIdom = rpoIdx[p]
							} else {
								newIdom = intersect(rpoIdx[p], newIdom)
							}
						}
					}
					if newIdom >= 0 && idom[b0] != newIdom {
						idom[b0] = newIdom
						ch = true
					}
				}
			}
		}
		aRPO := rpoIdx[a]
		cur := b
		for steps := 0; steps <= len(f.rpo); steps++ {
			pr := idom[cur]
			if pr < 0 || pr < aRPO {
				return false
			}
			if pr == aRPO {
				return true
			}
			next := f.rpo[pr]
			if next == cur {
				return false
			}
			cur = next
		}
		return false
	}
	changed := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		preID := preOfBlk[bid]
		bDepth := preDepth[bid]
		isInvNonConst := func(v uint16) bool {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return false
			}
			vn := &f.nodes[v]
			if vn.dead || vn.op.isConst() {
				return false
			}
			vb := vn.block
			return int(vb) < nBlks && rpoIdx[vb] >= 0 && rpoIdx[vb] <= rpoIdx[preID] && f.blocks[vb].loopDepth < bDepth && dominates(vb, preID)
		}
		var newNodes []uint16
		for idx, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irI32Add && nd.op != irI32Sub) || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			// Reassociate (v + inv1) + inv2 -> v + hoist(inv1 + inv2) and
			// (inv1 - v) + inv2 -> hoist(inv1 + inv2) - v into preID.
			if preID != railIRNoBlock && nd.op == irI32Add && len(f.nodes) < railIRMaxNodes-16 {
				var inv2, inner uint16 = railIRNoVal, railIRNoVal
				if isInvNonConst(nd.arg1) && !f.nodes[nd.arg0].op.isConst() {
					inv2, inner = nd.arg1, nd.arg0
				} else if isInvNonConst(nd.arg0) && !f.nodes[nd.arg1].op.isConst() {
					inv2, inner = nd.arg0, nd.arg1
				}
				if inv2 != railIRNoVal && int(inner) < len(f.nodes) {
					inNd := &f.nodes[inner]
					if !inNd.dead && (inNd.op == irI32Add || inNd.op == irI32Sub) && inNd.arg0 != railIRNoVal && inNd.arg1 != railIRNoVal {
						var inv1, varID uint16 = railIRNoVal, railIRNoVal
						isSubVar := false
						if inNd.op == irI32Add {
							if isInvNonConst(inNd.arg1) && f.blocks[f.nodes[inNd.arg0].block].loopDepth >= bDepth {
								inv1, varID = inNd.arg1, inNd.arg0
							} else if isInvNonConst(inNd.arg0) && f.blocks[f.nodes[inNd.arg1].block].loopDepth >= bDepth {
								inv1, varID = inNd.arg0, inNd.arg1
							}
						} else if isInvNonConst(inNd.arg0) && f.blocks[f.nodes[inNd.arg1].block].loopDepth >= bDepth {
							inv1, varID, isSubVar = inNd.arg0, inNd.arg1, true
						}
						if inv1 != railIRNoVal {
							ka, kb := inv1, inv2
							if ka > kb {
								ka, kb = kb, ka
							}
							key := invAddKey{pre: preID, a: ka, b: kb}
							sumID, okH := hoistedInvAdd[key]
							if !okH {
								sumID = uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI32Add, typ: mtI32, arg0: ka, arg1: kb, arg2: railIRNoVal, block: preID,
									physReg: regNone, homeSlot: railIRNoSlot,
								})
								f.blocks[preID].nodes = append(f.blocks[preID].nodes, sumID)
								if hoistedInvAdd == nil {
									hoistedInvAdd = make(map[invAddKey]uint16, 8)
								}
								hoistedInvAdd[key] = sumID
								nd = &f.nodes[nid]
							}
							if isSubVar {
								nd.op = irI32Sub
								nd.arg0 = sumID
								nd.arg1 = varID
							} else {
								nd.arg0 = varID
								nd.arg1 = sumID
							}
							if newNodes != nil {
								newNodes = append(newNodes, nid)
							}
							changed = true
							continue
						}
					}
				}
			}
			var innerID uint16 = railIRNoVal
			var c2 uint32
			if nd.op == irI32Add {
				if f.nodes[nd.arg1].op == irConstI32 && !f.nodes[nd.arg0].op.isConst() {
					innerID = nd.arg0
					c2 = uint32(f.nodes[nd.arg1].imm64)
				} else if f.nodes[nd.arg0].op == irConstI32 && !f.nodes[nd.arg1].op.isConst() {
					innerID = nd.arg1
					c2 = uint32(f.nodes[nd.arg0].imm64)
				}
			} else {
				// irI32Sub: (inner - C2)
				if f.nodes[nd.arg1].op == irConstI32 && !f.nodes[nd.arg0].op.isConst() {
					innerID = nd.arg0
					c2 = -uint32(f.nodes[nd.arg1].imm64)
				}
			}
			if innerID == railIRNoVal || int(innerID) >= len(f.nodes) {
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			inNd := &f.nodes[innerID]
			if inNd.dead || (inNd.op != irI32Add && inNd.op != irI32Sub) || inNd.arg0 == railIRNoVal || inNd.arg1 == railIRNoVal {
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			// Reassociate (inv - var) + C -> (inv + C) - var, hoisting (inv + C) into preID.
			// (Do not hoist (inv + var) + C, which competes with [base + disp] folding.)
			if preID != railIRNoBlock && c2 != 0 && inNd.op == irI32Sub && len(f.nodes) < railIRMaxNodes-16 {
				if isInvNonConst(inNd.arg0) && f.blocks[f.nodes[inNd.arg1].block].loopDepth >= bDepth {
					inv1, varID := inNd.arg0, inNd.arg1
					sumID := hoistInvPlusConst(preID, inv1, c2)
					nd = &f.nodes[nid]
					nd.op = irI32Sub
					nd.arg0 = sumID
					nd.arg1 = varID
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					changed = true
					continue
				}
			}
			var xID uint16 = railIRNoVal
			var c1 uint32
			if inNd.op == irI32Add {
				if f.nodes[inNd.arg1].op == irConstI32 && !f.nodes[inNd.arg0].op.isConst() {
					xID = inNd.arg0
					c1 = uint32(f.nodes[inNd.arg1].imm64)
				} else if f.nodes[inNd.arg0].op == irConstI32 && !f.nodes[inNd.arg1].op.isConst() {
					xID = inNd.arg1
					c1 = uint32(f.nodes[inNd.arg0].imm64)
				}
			} else {
				// irI32Sub: (x - C1)
				if f.nodes[inNd.arg1].op == irConstI32 && !f.nodes[inNd.arg0].op.isConst() {
					xID = inNd.arg0
					c1 = -uint32(f.nodes[inNd.arg1].imm64)
				}
			}
			if xID != railIRNoVal {
				net := c1 + c2
				if net == 0 {
					nd.op = irCopy
					nd.arg0 = xID
					nd.arg1 = railIRNoVal
					nd.arg2 = railIRNoVal
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					changed = true
					continue
				}
				if newNodes == nil {
					newNodes = make([]uint16, 0, len(b.nodes)+4)
					newNodes = append(newNodes, b.nodes[:idx]...)
				}
				cSumID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irConstI32, typ: mtI32, imm64: uint64(net), block: bid,
					physReg: regNone, homeSlot: railIRNoSlot, remat: true,
				})
				newNodes = append(newNodes, cSumID, nid)
				nd = &f.nodes[nid]
				nd.op = irI32Add
				nd.arg0 = xID
				nd.arg1 = cSumID
				changed = true
				continue
			}
			if newNodes != nil {
				newNodes = append(newNodes, nid)
			}
		}
		if newNodes != nil {
			b.nodes = newNodes
		}
	}
	return changed
}

// lowerTwoTargetBrTables lowers any irTermBrTable with <= 2 distinct targets
// (default + at most 1 alternate target, tableCount <= 32) into a direct
// irTermJump or branchless compare/bitmask irTermBranch. This eliminates
// indirect jump tables for small 2-outcome switches and unlocks downstream
// if-conversion (ifConvertDiamonds) and predicated AVX2 vectorization.
func (f *irFunc) lowerTwoTargetBrTables() bool {
	changed := false
	dedupPredInSucc := func(predBlk, succBlk uint16) {
		sb := &f.blocks[succBlk]
		seen := false
		w := 0
		for _, p := range sb.preds {
			if p == predBlk {
				if seen {
					continue
				}
				seen = true
			}
			sb.preds[w] = p
			w++
		}
		sb.preds = sb.preds[:w]
		for _, pnid := range sb.phis {
			phi := &f.phis[f.nodes[pnid].arg0]
			seenPhi := false
			pw := uint16(0)
			for k := uint16(0); k < phi.inCount; k++ {
				in := f.phiInputs[phi.inStart+uint32(k)]
				if in.pred == predBlk {
					if seenPhi {
						continue
					}
					seenPhi = true
				}
				f.phiInputs[phi.inStart+uint32(pw)] = in
				pw++
			}
			phi.inCount = pw
		}
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.term != irTermBrTable || b.termCond == railIRNoVal || b.succ0 == railIRNoBlock {
			continue
		}
		idxID := b.termCond
		if int(idxID) >= len(f.nodes) || f.nodes[idxID].typ != mtI32 {
			continue
		}
		def := b.succ0
		cnt := b.tableCount
		alt := railIRNoBlock
		multi := false
		for k := uint32(0); k < cnt; k++ {
			t := f.tableTargets[b.tableStart+k]
			if t != def {
				if alt == railIRNoBlock {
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
		if alt == railIRNoBlock {
			b.term = irTermJump
			b.succ0 = def
			b.succ1 = railIRNoBlock
			b.termCond = railIRNoVal
			b.tableCount = 0
			dedupPredInSucc(bid, def)
			changed = true
			continue
		}
		if cnt > 32 || len(f.nodes)+8 >= int(railIRNoVal) {
			continue
		}
		var mask uint32
		firstBit, lastBit, bitCount := -1, -1, 0
		b0, b1 := -1, -1
		for k := uint32(0); k < cnt; k++ {
			if f.tableTargets[b.tableStart+k] == alt {
				mask |= uint32(1) << k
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
			id := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irConstI32, typ: mtI32, imm64: uint64(v), block: bid,
				physReg: regNone, homeSlot: railIRNoSlot, remat: true,
			})
			b.nodes = append(b.nodes, id)
			return id
		}
		emitBin := func(op irOp, a0, a1 uint16) uint16 {
			id := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: op, typ: mtI32, arg0: a0, arg1: a1, block: bid,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			b.nodes = append(b.nodes, id)
			return id
		}

		var condID uint16
		switch {
		case bitCount == 1:
			condID = emitBin(irI32Eq, idxID, emitConst(uint32(b0)))
		case lastBit-firstBit+1 == bitCount:
			if firstBit == 0 {
				condID = emitBin(irI32LeU, idxID, emitConst(uint32(lastBit)))
			} else {
				sub := emitBin(irI32Sub, idxID, emitConst(uint32(firstBit)))
				condID = emitBin(irI32LeU, sub, emitConst(uint32(lastBit-firstBit)))
			}
		case bitCount == 2:
			eq0 := emitBin(irI32Eq, idxID, emitConst(uint32(b0)))
			eq1 := emitBin(irI32Eq, idxID, emitConst(uint32(b1)))
			condID = emitBin(irI32Or, eq0, eq1)
		default:
			// Avoid variable-shift bitmask (irI32ShrU) because it requires RCX
			// on AMD64 and would disable the 12th allocatable GP register across
			// the entire function.
			continue
		}

		b.term = irTermBranch
		b.termCond = condID
		b.succ0 = alt
		b.succ1 = def
		b.tableCount = 0
		dedupPredInSucc(bid, alt)
		dedupPredInSucc(bid, def)
		changed = true
	}
	if changed {
		f.computeRPO()
	}
	return changed
}

// markNonTrappingDivs sets nd.sub = 1 on variable integer div/rem nodes when
// a dominating branch proves the divisor cannot trap (signed: d > 0 or d >= 1;
// unsigned: d != 0 or d > 0), allowing emitDivRem to elide the divide-by-zero
// and INT_MIN/-1 overflow guards.
func (f *irFunc) markNonTrappingDivs() {
	provesSafe := func(condID, divArg uint16, condTrue, signed, is64 bool) bool {
		if condID == railIRNoVal || int(condID) >= len(f.nodes) {
			return false
		}
		cn := &f.nodes[condID]
		if cn.dead {
			return false
		}
		if !is64 {
			if !signed {
				if condID == divArg && condTrue {
					return true
				}
				if cn.op == irI32Eqz && cn.arg0 == divArg && !condTrue {
					return true
				}
				if cn.arg0 == railIRNoVal || cn.arg1 == railIRNoVal {
					return false
				}
				op := cn.op
				lhs, rhs := cn.arg0, cn.arg1
				if rhs == divArg && f.nodes[lhs].op == irConstI32 {
					lhs, rhs = rhs, lhs
					switch op {
					case irI32LtU:
						op = irI32GtU
					case irI32LeU:
						op = irI32GeU
					case irI32GtU:
						op = irI32LtU
					case irI32GeU:
						op = irI32LeU
					case irI32LtS:
						op = irI32GtS
					case irI32LeS:
						op = irI32GeS
					case irI32GtS:
						op = irI32LtS
					case irI32GeS:
						op = irI32LeS
					}
				}
				if lhs != divArg || f.nodes[rhs].op != irConstI32 {
					return false
				}
				c := uint32(f.nodes[rhs].imm64)
				sc := int32(c)
				if condTrue {
					switch op {
					case irI32Ne:
						return c == 0
					case irI32GtU:
						return true
					case irI32GeU:
						return c >= 1
					case irI32GtS:
						return sc >= 0
					case irI32GeS:
						return sc >= 1
					}
				} else {
					switch op {
					case irI32Eq:
						return c == 0
					case irI32LeU:
						return true
					case irI32LtU:
						return c >= 1
					case irI32LeS:
						return sc >= 0
					case irI32LtS:
						return sc >= 1
					}
				}
				return false
			}
			// Signed i32: safe iff divisor > 0 (cannot be 0 or -1).
			if cn.arg0 == railIRNoVal || cn.arg1 == railIRNoVal {
				return false
			}
			op := cn.op
			lhs, rhs := cn.arg0, cn.arg1
			if rhs == divArg && f.nodes[lhs].op == irConstI32 {
				lhs, rhs = rhs, lhs
				switch op {
				case irI32LtS:
					op = irI32GtS
				case irI32LeS:
					op = irI32GeS
				case irI32GtS:
					op = irI32LtS
				case irI32GeS:
					op = irI32LeS
				}
			}
			if lhs != divArg || f.nodes[rhs].op != irConstI32 {
				return false
			}
			sc := int32(f.nodes[rhs].imm64)
			if condTrue {
				return (op == irI32GtS && sc >= 0) || (op == irI32GeS && sc >= 1)
			}
			return (op == irI32LeS && sc >= 0) || (op == irI32LtS && sc >= 1)
		}
		if !signed && ((condID == divArg && condTrue) || (cn.op == irI64Eqz && cn.arg0 == divArg && !condTrue)) {
			return true
		}
		if cn.arg0 == railIRNoVal || cn.arg1 == railIRNoVal {
			return false
		}
		op := cn.op
		lhs, rhs := cn.arg0, cn.arg1
		if rhs == divArg && f.nodes[lhs].op == irConstI64 {
			lhs, rhs = rhs, lhs
			switch op {
			case irI64LtU:
				op = irI64GtU
			case irI64LeU:
				op = irI64GeU
			case irI64GtU:
				op = irI64LtU
			case irI64GeU:
				op = irI64LeU
			case irI64LtS:
				op = irI64GtS
			case irI64LeS:
				op = irI64GeS
			case irI64GtS:
				op = irI64LtS
			case irI64GeS:
				op = irI64LeS
			}
		}
		if lhs != divArg || f.nodes[rhs].op != irConstI64 {
			return false
		}
		c := f.nodes[rhs].imm64
		sc := int64(c)
		if !signed {
			if condTrue {
				return (op == irI64Ne && c == 0) || op == irI64GtU || (op == irI64GeU && c >= 1) ||
					(op == irI64GtS && sc >= 0) || (op == irI64GeS && sc >= 1)
			}
			return (op == irI64Eq && c == 0) || op == irI64LeU || (op == irI64LtU && c >= 1) ||
				(op == irI64LeS && sc >= 0) || (op == irI64LtS && sc >= 1)
		}
		if condTrue {
			return (op == irI64GtS && sc >= 0) || (op == irI64GeS && sc >= 1)
		}
		return (op == irI64LeS && sc >= 0) || (op == irI64LtS && sc >= 1)
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.arg1 == railIRNoVal {
				continue
			}
			var signed, is64 bool
			switch nd.op {
			case irI32DivS, irI32RemS:
				if f.nodes[nd.arg1].op == irConstI32 {
					continue
				}
				signed, is64 = true, false
			case irI32DivU, irI32RemU:
				if f.nodes[nd.arg1].op == irConstI32 {
					continue
				}
				signed, is64 = false, false
			case irI64DivS, irI64RemS:
				if f.nodes[nd.arg1].op == irConstI64 {
					continue
				}
				signed, is64 = true, true
			case irI64DivU, irI64RemU:
				if f.nodes[nd.arg1].op == irConstI64 {
					continue
				}
				signed, is64 = false, true
			default:
				continue
			}
			walkDomProves := func(target uint16, reqSigned, targetIs64 bool) bool {
				cur := bid
				for hop := 0; hop < 8; hop++ {
					cb := &f.blocks[cur]
					if len(cb.preds) == 1 {
						p := cb.preds[0]
						if p == cur {
							break
						}
						pb := &f.blocks[p]
						if pb.term == irTermBranch && pb.succ0 != pb.succ1 {
							if pb.succ0 == cur && provesSafe(pb.termCond, target, true, reqSigned, targetIs64) {
								return true
							}
							if pb.succ1 == cur && provesSafe(pb.termCond, target, false, reqSigned, targetIs64) {
								return true
							}
						}
						cur = p
					} else if len(cb.preds) == 2 {
						p0, p1 := cb.preds[0], cb.preds[1]
						if p0 != cur && p1 != cur &&
							len(f.blocks[p0].preds) == 1 && len(f.blocks[p1].preds) == 1 &&
							f.blocks[p0].preds[0] == f.blocks[p1].preds[0] {
							cur = f.blocks[p0].preds[0]
							continue
						}
						break
					} else {
						break
					}
				}
				return false
			}
			if walkDomProves(nd.arg1, signed, is64) {
				nd.sub = 1
			}
			if nd.sub == 0 {
				dn := &f.nodes[nd.arg1]
				if is64 && dn.op == irI64ExtendI32U && dn.arg0 != railIRNoVal {
					// Zero-extended i32 is in [0, 0xFFFFFFFF]: never -1 as i64.
					if walkDomProves(dn.arg0, false, false) {
						nd.sub = 1
					} else if signed {
						nd.sub = 2
					}
				} else if is64 && dn.op == irI64ExtendI32S && dn.arg0 != railIRNoVal {
					if walkDomProves(dn.arg0, signed, false) {
						nd.sub = 1
					}
				} else if signed && dn.op == irSelect && dn.arg0 != railIRNoVal && dn.arg1 != railIRNoVal && dn.arg2 != railIRNoVal {
					// Recognize `-1`-guard idiom: select(C, val, x == -1) or select(val, C, x != -1)
					// where C != -1 and val is x or extend(x). Proves result != -1 (noOvf),
					// and if C != 0 and a dominating branch proves x != 0, proves both!
					checkGuard := func(cID, vID, condID uint16, wantEq bool) {
						cn := &f.nodes[cID]
						if is64 {
							if cn.op != irConstI64 || int64(cn.imm64) == -1 {
								return
							}
						} else {
							if cn.op != irConstI32 || int32(cn.imm64) == -1 {
								return
							}
						}
						cond := &f.nodes[condID]
						if cond.dead || cond.arg0 == railIRNoVal || cond.arg1 == railIRNoVal {
							return
						}
						var xID uint16 = railIRNoVal
						var xIs64 bool
						if (wantEq && cond.op == irI32Eq) || (!wantEq && cond.op == irI32Ne) {
							if f.nodes[cond.arg1].op == irConstI32 && int32(f.nodes[cond.arg1].imm64) == -1 {
								xID = cond.arg0
							} else if f.nodes[cond.arg0].op == irConstI32 && int32(f.nodes[cond.arg0].imm64) == -1 {
								xID = cond.arg1
							}
						} else if (wantEq && cond.op == irI64Eq) || (!wantEq && cond.op == irI64Ne) {
							xIs64 = true
							if f.nodes[cond.arg1].op == irConstI64 && int64(f.nodes[cond.arg1].imm64) == -1 {
								xID = cond.arg0
							} else if f.nodes[cond.arg0].op == irConstI64 && int64(f.nodes[cond.arg0].imm64) == -1 {
								xID = cond.arg1
							}
						}
						if xID == railIRNoVal {
							return
						}
						matchesVal := vID == xID
						if !matchesVal && is64 && !xIs64 {
							vn := &f.nodes[vID]
							matchesVal = (vn.op == irI64ExtendI32S || vn.op == irI64ExtendI32U) && vn.arg0 == xID
						}
						if !matchesVal {
							return
						}
						cNonZero := cn.imm64 != 0
						if !is64 {
							cNonZero = uint32(cn.imm64) != 0
						}
						if cNonZero && walkDomProves(xID, false, xIs64) {
							nd.sub = 1
						} else {
							nd.sub = 2
						}
					}
					checkGuard(dn.arg0, dn.arg1, dn.arg2, true)
					if nd.sub == 0 {
						checkGuard(dn.arg1, dn.arg0, dn.arg2, false)
					}
				}
			}
			if nd.sub == 0 && signed {
				dn := &f.nodes[nd.arg1]
				if !is64 {
					if f.irKnownTZ32(nd.arg1, 0) >= 1 {
						nd.sub = 2
					}
					if nd.sub == 0 {
						switch dn.op {
						case irI32Shl, irI32ShrU:
							if dn.arg1 != railIRNoVal && f.nodes[dn.arg1].op == irConstI32 && (uint32(f.nodes[dn.arg1].imm64)&31) != 0 {
								nd.sub = 2
							}
						case irI32And:
							if (dn.arg1 != railIRNoVal && f.nodes[dn.arg1].op == irConstI32 && uint32(f.nodes[dn.arg1].imm64) != 0xFFFFFFFF) ||
								(dn.arg0 != railIRNoVal && f.nodes[dn.arg0].op == irConstI32 && uint32(f.nodes[dn.arg0].imm64) != 0xFFFFFFFF) {
								nd.sub = 2
							}
						}
					}
				} else {
					switch dn.op {
					case irI64Add:
						if dn.arg0 == dn.arg1 {
							nd.sub = 2
						}
					case irI64Shl, irI64ShrU:
						if dn.arg1 != railIRNoVal && f.nodes[dn.arg1].op == irConstI64 && (f.nodes[dn.arg1].imm64&63) != 0 {
							nd.sub = 2
						}
					case irI64And:
						if (dn.arg1 != railIRNoVal && f.nodes[dn.arg1].op == irConstI64 && f.nodes[dn.arg1].imm64 != ^uint64(0)) ||
							(dn.arg0 != railIRNoVal && f.nodes[dn.arg0].op == irConstI64 && f.nodes[dn.arg0].imm64 != ^uint64(0)) {
							nd.sub = 2
						}
					}
				}
				if nd.sub == 2 && walkDomProves(nd.arg1, false, is64) {
					nd.sub = 1
				}
			}
		}
	}
}
