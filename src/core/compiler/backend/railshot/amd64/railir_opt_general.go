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
						if (pn.sub&irMemFlagMask) == 0 {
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
												if sameAddr(s1.arg1, pn.imm32, fAddr, loadOff) {
													fAddrSafe = true
												}
											} else if int(s1.arg2) < len(f.nodes) && f.nodes[s1.arg2].op == irI32Eqz &&
												condImplies(cond, f.nodes[s1.arg2].arg0) && sameAddr(s1.arg1, pn.imm32, tAddr, loadOff) {
												candLoad1 = pid
												if sameAddr(s1.arg0, pn.imm32, fAddr, loadOff) {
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

// promotePartialRedundantLoads performs 100%-sound Load PRE across 2-pred merge
// blocks and loop headers inside loops. When a scalar load at the top of a 2-pred
// block has a known value along one predecessor (e.g. a shadow-stack counter stored
// before a cold conditional array store) and the other predecessor unconditionally
// jumps to the block, the reload is sunk into the cold predecessor and merged via
// an SSA Phi — eliminating the 4-10 cycle store-to-load forwarding stall on the fast
// path with zero aliasing assumptions and exact trap semantics.
func (f *irFunc) promotePartialRedundantLoads(idomValid bool) bool {
	if !f.hasAnyLoop || len(f.blocks) < 3 || len(f.nodes) >= railIRMaxNodes-32 || len(f.phis) >= 4000 {
		return false
	}
	isScalarMem := func(sub uint8) bool {
		switch sub {
		case irMemI32, irMemI64, irMemF32, irMemF64:
			return true
		}
		return false
	}
	isMemBarrier := func(op irOp) bool {
		switch op {
		case irCall, irCallIndirect, irMemCopy, irMemFill, irMemGrow:
			return true
		}
		return false
	}
	hasCand := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.loopDepth == 0 || len(b.preds) != 2 || b.preds[0] == b.preds[1] || b.preds[0] == bid || b.preds[1] == bid {
			continue
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irNop || nd.op == irCopy {
				continue
			}
			if nd.op == irLoad && (nd.sub&irMemFlagMask) == 0 && nd.arg0 != railIRNoVal && isScalarMem(nd.sub) {
				hasCand = true
				break
			}
			if !nd.op.isPure() {
				break
			}
		}
		if hasCand {
			break
		}
	}
	if !hasCand {
		return false
	}

	nBlocks := len(f.blocks)
	if cap(f.raRPOIdx) < nBlocks {
		f.raRPOIdx = make([]int, nBlocks)
	} else {
		f.raRPOIdx = f.raRPOIdx[:nBlocks]
	}
	rpoIdx := f.raRPOIdx
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}
	if !idomValid || len(f.raIdom) != nBlocks {
		if cap(f.raIdom) < nBlocks {
			f.raIdom = make([]int, nBlocks)
		} else {
			f.raIdom = f.raIdom[:nBlocks]
		}
		idom := f.raIdom
		for i := range idom {
			idom[i] = -1
		}
		if len(f.rpo) > 0 {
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
		}
	}
	idom := f.raIdom
	dominates := func(a, b uint16) bool {
		ra, rb := rpoIdx[a], rpoIdx[b]
		if ra < 0 || rb < ra {
			return false
		}
		cur := int(b)
		for cur >= 0 {
			if cur == int(a) {
				return true
			}
			nxt := idom[cur]
			if nxt == cur || rpoIdx[nxt] < ra {
				break
			}
			cur = nxt
		}
		return false
	}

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
		if !isCA && !isCB && ba == bb && offA == 0 && offB == 0 {
			dAB := cb - ca
			dBA := ca - cb
			return dAB >= szA && dBA >= szB
		}
		return false
	}

	type slotKey struct {
		blk  uint16
		addr uint16
		off  uint32
		sub  uint8
	}
	promoted := make(map[slotKey]uint16, 16)

	findKnownAtEnd := func(startBlk, addr uint16, off uint32, sub uint8, typ machineType) (uint16, bool) {
		sz := uint32(irMemSizeBytes(sub))
		cur := startBlk
		for hops := 0; hops < 4; hops++ {
			cb := &f.blocks[cur]
			for j := len(cb.nodes) - 1; j >= 0; j-- {
				pid := cb.nodes[j]
				pn := &f.nodes[pid]
				if pn.dead {
					continue
				}
				if isMemBarrier(pn.op) {
					return railIRNoVal, false
				}
				if pn.op == irStore {
					if (pn.sub & irMemFlagMask) != 0 {
						return railIRNoVal, false
					}
					stSub := pn.sub &^ irMemFlagMask
					if pn.arg0 == addr && pn.imm32 == off && stSub == sub && pn.arg1 != railIRNoVal && f.nodes[pn.arg1].typ == typ {
						return pn.arg1, true
					}
					stSz := uint32(irMemSizeBytes(stSub))
					if disjointAddr(pn.arg0, pn.imm32, stSz, addr, off, sz) {
						continue
					}
					return railIRNoVal, false
				}
				if pn.op == irLoad && (pn.sub&irMemFlagMask) == 0 && pn.arg0 == addr && pn.imm32 == off && pn.sub == sub && pn.typ == typ {
					return pid, true
				}
			}
			if v, ok := promoted[slotKey{blk: cur, addr: addr, off: off, sub: sub}]; ok {
				return v, true
			}
			if len(cb.preds) == 1 && cb.preds[0] != cur && rpoIdx[cb.preds[0]] >= 0 {
				cur = cb.preds[0]
				continue
			}
			break
		}
		return railIRNoVal, false
	}

	anyChanged := false
	for pass := 0; pass < 2; pass++ {
		wantHdr := pass == 1
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.loopDepth == 0 || b.isLoopHdr != wantHdr || len(b.preds) != 2 {
				continue
			}
			p0, p1 := b.preds[0], b.preds[1]
			if p0 == p1 || p0 == bid || p1 == bid || rpoIdx[p0] < 0 || rpoIdx[p1] < 0 {
				continue
			}
			for _, nid := range b.nodes {
				if len(f.nodes) >= railIRMaxNodes-16 || len(f.phis) >= 4000 {
					return anyChanged
				}
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() || nd.op == irNop || nd.op == irCopy {
					continue
				}
				if nd.op != irLoad {
					if !nd.op.isPure() {
						break
					}
					continue
				}
				if (nd.sub&irMemFlagMask) != 0 || nd.arg0 == railIRNoVal || !isScalarMem(nd.sub) {
					break
				}
				addr, off, sub, typ := nd.arg0, nd.imm32, nd.sub, nd.typ
				addrBlk := f.nodes[addr].block
				if addrBlk == bid || !dominates(addrBlk, p0) || !dominates(addrBlk, p1) {
					break
				}
				v0, ok0 := findKnownAtEnd(p0, addr, off, sub, typ)
				v1, ok1 := findKnownAtEnd(p1, addr, off, sub, typ)
				if !ok0 && !ok1 {
					break
				}
				if ok0 && !ok1 {
					pb1 := &f.blocks[p1]
					if pb1.term != irTermJump || pb1.succ0 != bid || (wantHdr && rpoIdx[p1] > rpoIdx[bid]) {
						break
					}
					relID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irLoad, typ: typ, sub: sub, imm32: off,
						arg0: addr, arg1: railIRNoVal, arg2: railIRNoVal,
						block: p1, physReg: regNone, homeSlot: railIRNoSlot,
					})
					pb1.nodes = append(pb1.nodes, relID)
					v1, ok1 = relID, true
				} else if ok1 && !ok0 {
					pb0 := &f.blocks[p0]
					if pb0.term != irTermJump || pb0.succ0 != bid || (wantHdr && rpoIdx[p0] > rpoIdx[bid]) {
						break
					}
					relID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irLoad, typ: typ, sub: sub, imm32: off,
						arg0: addr, arg1: railIRNoVal, arg2: railIRNoVal,
						block: p0, physReg: regNone, homeSlot: railIRNoSlot,
					})
					pb0.nodes = append(pb0.nodes, relID)
					v0, ok0 = relID, true
				}
				var replID uint16
				if v0 == v1 {
					replID = v0
				} else {
					phiIdx := uint16(len(f.phis))
					inStart := uint32(len(f.phiInputs))
					f.phiInputs = append(f.phiInputs,
						irPhiInput{pred: p0, val: v0},
						irPhiInput{pred: p1, val: v1},
					)
					replID = uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irPhi, typ: typ, arg0: phiIdx, arg1: railIRNoVal, arg2: railIRNoVal,
						block: bid, physReg: regNone, homeSlot: railIRNoSlot,
					})
					f.phis = append(f.phis, irPhiDesc{
						valID: replID, block: bid, inStart: inStart, inCount: 2,
					})
					f.blocks[bid].phis = append(f.blocks[bid].phis, replID)
				}
				nd = &f.nodes[nid]
				nd.op = irCopy
				nd.sub = 0
				nd.imm32 = 0
				nd.arg0 = replID
				nd.arg1 = railIRNoVal
				nd.arg2 = railIRNoVal
				promoted[slotKey{blk: bid, addr: addr, off: off, sub: sub}] = replID
				anyChanged = true
			}
		}
	}
	return anyChanged
}

// forwardLoopPhiArrayLoads eliminates loop-carried L1 reloads of the form
// `best = phi(init, select(cond, cand, best)); ... a[best] ... a[cand] ...`
// in pure read-only 1-block loops (such as argmax/argmin scans) by introducing
// a register-carried shadow phi `bestVal = phi(a[init], select(cond, a[cand], bestVal))`.
func (f *irFunc) forwardLoopPhiArrayLoads(memMinBytes uint64) bool {
	if len(f.nodes)+16 >= railIRMaxNodes {
		return false
	}
	memElemBytes := func(mk uint8) uint64 {
		switch mk {
		case irMemI8U, irMemI8S:
			return 1
		case irMemI16U, irMemI16S:
			return 2
		case irMemI32, irMemF32, irMemI32U, irMemI32S:
			return 4
		case irMemI64, irMemF64:
			return 8
		}
		return 0
	}
	type scaledLoad struct {
		nid      uint16
		pos      int
		typ      machineType
		memKind  uint8
		idx      uint16
		shift    uint8
		base     uint16
		addOff   uint32
		immOff   uint32
		totalOff uint64
	}
	parseLoad := func(nid uint16, pos int) (scaledLoad, bool) {
		nd := &f.nodes[nid]
		if nd.dead || nd.op != irLoad || nd.arg0 == railIRNoVal || nd.sub&irMemConstBaseFlag != 0 {
			return scaledLoad{}, false
		}
		mk := nd.sub &^ irMemFlagMask
		if memElemBytes(mk) == 0 {
			return scaledLoad{}, false
		}
		unwrapScale := func(v uint16) (uint16, uint8) {
			if v == railIRNoVal || int(v) >= len(f.nodes) || f.nodes[v].dead {
				return v, 0
			}
			vn := &f.nodes[v]
			if vn.op == irI32Shl && vn.arg0 != railIRNoVal && vn.arg1 != railIRNoVal && f.nodes[vn.arg1].op == irConstI32 {
				sh := uint32(f.nodes[vn.arg1].imm64) & 31
				if sh >= 1 && sh <= 3 {
					return vn.arg0, uint8(sh)
				}
			}
			return v, 0
		}
		cur := nd.arg0
		var addOff uint32
		var base uint16 = railIRNoVal
		if cur != railIRNoVal && int(cur) < len(f.nodes) && !f.nodes[cur].dead && f.nodes[cur].op == irI32Add {
			an := &f.nodes[cur]
			if an.arg0 != railIRNoVal && an.arg1 != railIRNoVal {
				if f.nodes[an.arg1].op == irConstI32 {
					addOff = uint32(f.nodes[an.arg1].imm64)
					cur = an.arg0
				} else if f.nodes[an.arg0].op == irConstI32 {
					addOff = uint32(f.nodes[an.arg0].imm64)
					cur = an.arg1
				}
			}
		}
		idx, sh := unwrapScale(cur)
		if sh == 0 && cur != railIRNoVal && int(cur) < len(f.nodes) && !f.nodes[cur].dead && f.nodes[cur].op == irI32Add {
			an := &f.nodes[cur]
			if an.arg0 != railIRNoVal && an.arg1 != railIRNoVal {
				if i0, s0 := unwrapScale(an.arg0); s0 != 0 {
					idx, sh, base = i0, s0, an.arg1
				} else if i1, s1 := unwrapScale(an.arg1); s1 != 0 {
					idx, sh, base = i1, s1, an.arg0
				}
			}
		}
		return scaledLoad{
			nid:      nid,
			pos:      pos,
			typ:      nd.typ,
			memKind:  mk,
			idx:      idx,
			shift:    sh,
			base:     base,
			addOff:   addOff,
			immOff:   nd.imm32,
			totalOff: uint64(addOff) + uint64(nd.imm32),
		}, true
	}

	anyChanged := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.term != irTermBranch || (b.succ0 != bid && b.succ1 != bid) || len(b.preds) != 2 || len(b.phis) < 2 {
			continue
		}
		preID := b.preds[0]
		if preID == bid {
			preID = b.preds[1]
		}
		if preID == bid || preID == railIRNoBlock {
			continue
		}
		// Require a pure read-only loop body (no stores, calls, memory.grow, atomics).
		readOnly := true
		firstTrapPos := len(b.nodes)
		var loads []scaledLoad
		for pos, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irStore, irMemCopy, irMemFill, irMemVecAddI32, irMemGrow, irCall, irCallIndirect:
				readOnly = false
			case irLoad:
				if sl, ok := parseLoad(nid, pos); ok {
					loads = append(loads, sl)
				}
			case irGlobalSet, irI32DivS, irI32DivU, irI32RemS, irI32RemU,
				irI64DivS, irI64DivU, irI64RemS, irI64RemU,
				irUnreachable, irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
				irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U:
				if pos < firstTrapPos {
					firstTrapPos = pos
				}
			}
			if !readOnly {
				break
			}
		}
		if !readOnly || len(loads) < 2 {
			continue
		}
		pb := &f.blocks[preID]
		preDedicated := pb.term == irTermJump && pb.succ0 == bid

		// Match phis updated via `select(cond, cand, phi)` or `select(cond, phi, cand)`.
		nPhis := len(b.phis)
		for pi := 0; pi < nPhis; pi++ {
			if len(f.nodes)+8 >= railIRMaxNodes {
				return anyChanged
			}
			pid := b.phis[pi]
			pnd := &f.nodes[pid]
			if pnd.dead || pnd.op != irPhi || pnd.typ != mtI32 {
				continue
			}
			pd := &f.phis[pnd.arg0]
			if pd.inCount != 2 {
				continue
			}
			in0, in1 := f.phiInputs[pd.inStart], f.phiInputs[pd.inStart+1]
			var initVal, backVal uint16
			if in0.pred == preID && in1.pred == bid {
				initVal, backVal = in0.val, in1.val
			} else if in1.pred == preID && in0.pred == bid {
				initVal, backVal = in1.val, in0.val
			} else {
				continue
			}
			if initVal == railIRNoVal || backVal == railIRNoVal || int(backVal) >= len(f.nodes) {
				continue
			}
			sel := &f.nodes[backVal]
			if sel.dead || sel.op != irSelect || sel.block != bid || sel.arg0 == railIRNoVal || sel.arg1 == railIRNoVal || sel.arg2 == railIRNoVal {
				continue
			}
			var cand uint16
			candOnTrue := false
			if sel.arg1 == pid && sel.arg0 != pid {
				cand = sel.arg0
				candOnTrue = true
			} else if sel.arg0 == pid && sel.arg1 != pid {
				cand = sel.arg1
				candOnTrue = false
			} else {
				continue
			}
			selCond := sel.arg2

			// Find a load L1 indexed by pid and matching load L2 indexed by cand.
			for i := range loads {
				l1 := loads[i]
				if l1.idx != pid || f.nodes[l1.nid].dead || f.nodes[l1.nid].op != irLoad {
					continue
				}
				if l1.base != railIRNoVal && f.nodes[l1.base].block == bid {
					continue
				}
				var l2 *scaledLoad
				for j := range loads {
					if i == j {
						continue
					}
					c := &loads[j]
					if c.idx != cand || c.typ != l1.typ || c.memKind != l1.memKind || c.shift != l1.shift || c.base != l1.base {
						continue
					}
					if f.nodes[c.nid].dead || f.nodes[c.nid].op != irLoad {
						continue
					}
					if l1.base == railIRNoVal {
						if l1.totalOff != c.totalOff || l1.totalOff >= (1<<32) {
							continue
						}
					} else {
						if l1.addOff != c.addOff || l1.immOff != c.immOff {
							continue
						}
					}
					l2 = c
					break
				}
				if l2 == nil {
					continue
				}
				// Verify trap-safety of hoisting L1(initVal) into preheader P.
				provablySafe := false
				if l1.base == railIRNoVal && f.nodes[initVal].op == irConstI32 {
					elem := memElemBytes(l1.memKind)
					initIdx := uint32(f.nodes[initVal].imm64)
					scaled := initIdx << l1.shift
					addr32 := scaled + l1.addOff
					if uint64(addr32)+uint64(l1.immOff)+elem <= memMinBytes {
						provablySafe = true
					}
				}
				if !provablySafe && (!preDedicated || l1.pos > firstTrapPos) {
					continue
				}

				// Emit init address + initLoad at the end of preheader P.
				var initAddr uint16
				if l1.base == railIRNoVal && f.nodes[initVal].op == irConstI32 {
					initIdx := uint32(f.nodes[initVal].imm64)
					addr32 := (initIdx << l1.shift) + l1.addOff
					initAddr = uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irConstI32, typ: mtI32, imm64: uint64(addr32), remat: true,
						arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
						block: preID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					pb.nodes = append(pb.nodes, initAddr)
				} else {
					curA := initVal
					if l1.shift != 0 {
						cSh := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: uint64(l1.shift), remat: true,
							arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
							block: preID, physReg: regNone, homeSlot: railIRNoSlot,
						})
						pb.nodes = append(pb.nodes, cSh)
						shN := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32Shl, typ: mtI32, arg0: curA, arg1: cSh, arg2: railIRNoVal,
							block: preID, physReg: regNone, homeSlot: railIRNoSlot,
						})
						pb.nodes = append(pb.nodes, shN)
						curA = shN
					}
					if l1.base != railIRNoVal {
						addB := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32Add, typ: mtI32, arg0: l1.base, arg1: curA, arg2: railIRNoVal,
							block: preID, physReg: regNone, homeSlot: railIRNoSlot,
						})
						pb.nodes = append(pb.nodes, addB)
						curA = addB
					}
					if l1.addOff != 0 {
						cOff := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: uint64(l1.addOff), remat: true,
							arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
							block: preID, physReg: regNone, homeSlot: railIRNoSlot,
						})
						pb.nodes = append(pb.nodes, cOff)
						addO := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32Add, typ: mtI32, arg0: curA, arg1: cOff, arg2: railIRNoVal,
							block: preID, physReg: regNone, homeSlot: railIRNoSlot,
						})
						pb.nodes = append(pb.nodes, addO)
						curA = addO
					}
					initAddr = curA
				}
				initLoad := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irLoad, typ: l1.typ, sub: l1.memKind, imm32: l1.immOff,
					arg0: initAddr, arg1: railIRNoVal, arg2: railIRNoVal,
					block: preID, physReg: regNone, homeSlot: railIRNoSlot,
				})
				pb.nodes = append(pb.nodes, initLoad)

				// Create shadow phi `valPhi` and backedge select `valSel` in H.
				valPhi := uint16(len(f.nodes))
				valSel := valPhi + 1
				phiIdx := uint16(len(f.phis))
				inStart := uint32(len(f.phiInputs))
				f.phiInputs = append(f.phiInputs,
					irPhiInput{pred: preID, val: initLoad},
					irPhiInput{pred: bid, val: valSel},
				)
				f.nodes = append(f.nodes, irNode{
					op: irPhi, typ: l1.typ, arg0: phiIdx, arg1: railIRNoVal, arg2: railIRNoVal,
					block: bid, physReg: regNone, homeSlot: railIRNoSlot,
				})
				f.phis = append(f.phis, irPhiDesc{
					valID: valPhi, block: bid, inStart: inStart, inCount: 2,
				})
				b.phis = append(b.phis, valPhi)

				selArg0, selArg1 := valPhi, l2.nid
				if candOnTrue {
					selArg0, selArg1 = l2.nid, valPhi
				}
				f.nodes = append(f.nodes, irNode{
					op: irSelect, typ: l1.typ, arg0: selArg0, arg1: selArg1, arg2: selCond,
					block: bid, physReg: regNone, homeSlot: railIRNoSlot,
				})
				b.nodes = append(b.nodes, valSel)

				// Replace L1 with valPhi directly inside the loop body (and keep an
				// irCopy fallback for any uses outside the loop; DCE deletes it if unused).
				remapL1 := func(v uint16) uint16 {
					if v == l1.nid {
						return valPhi
					}
					return v
				}
				for _, bnid := range b.nodes {
					if bnid == l1.nid {
						continue
					}
					bnd := &f.nodes[bnid]
					if !bnd.dead && !bnd.op.isConst() {
						f.remapNodeArgs(bnd, remapL1)
					}
				}
				if b.termCond == l1.nid {
					b.termCond = valPhi
				}
				l1nd := &f.nodes[l1.nid]
				l1nd.op = irCopy
				l1nd.sub = 0
				l1nd.imm32 = 0
				l1nd.arg0 = valPhi
				l1nd.arg1 = railIRNoVal
				l1nd.arg2 = railIRNoVal
				f.opFlags |= irFlagSelect
				anyChanged = true
				break
			}
		}
	}
	return anyChanged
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

// foldFPNaNOrCompares folds IEEE-754 ordered-compare + NaN-check disjunctions
// like `i32.or(f64.le(x, c), f64.ne(x, x))` (for non-NaN constant c) into
// `i32.eqz(f64.gt(x, c))`, which fuses into a single FP compare + branch.
func (f *irFunc) foldFPNaNOrCompares() bool {
	if len(f.nodes) >= railIRMaxNodes-8 {
		return false
	}
	isNonNaNConst := func(v uint16, is64 bool) bool {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return false
		}
		nd := &f.nodes[v]
		if is64 {
			if nd.op != irConstF64 {
				return false
			}
			return (nd.imm64&0x7FF0000000000000) != 0x7FF0000000000000 || (nd.imm64&0x000FFFFFFFFFFFFF) == 0
		}
		if nd.op != irConstF32 {
			return false
		}
		b := uint32(nd.imm64)
		return (b&0x7F800000) != 0x7F800000 || (b&0x007FFFFF) == 0
	}
	matchNaN := func(v uint16) (x uint16, is64 bool, ok bool) {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return 0, false, false
		}
		nd := &f.nodes[v]
		if !nd.dead && nd.arg0 != railIRNoVal && nd.arg0 == nd.arg1 {
			if nd.op == irF64Ne {
				return nd.arg0, true, true
			}
			if nd.op == irF32Ne {
				return nd.arg0, false, true
			}
		}
		return 0, false, false
	}
	matchCmp := func(v, x uint16, is64 bool) (invOp irOp, c uint16, ok bool) {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return 0, 0, false
		}
		nd := &f.nodes[v]
		if nd.dead || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
			return 0, 0, false
		}
		var lhsX bool
		if nd.arg0 == x && isNonNaNConst(nd.arg1, is64) {
			lhsX, c = true, nd.arg1
		} else if nd.arg1 == x && isNonNaNConst(nd.arg0, is64) {
			lhsX, c = false, nd.arg0
		} else {
			return 0, 0, false
		}
		if is64 {
			switch nd.op {
			case irF64Lt:
				if lhsX {
					return irF64Ge, c, true
				}
				return irF64Le, c, true
			case irF64Le:
				if lhsX {
					return irF64Gt, c, true
				}
				return irF64Lt, c, true
			case irF64Gt:
				if lhsX {
					return irF64Le, c, true
				}
				return irF64Ge, c, true
			case irF64Ge:
				if lhsX {
					return irF64Lt, c, true
				}
				return irF64Gt, c, true
			}
		} else {
			switch nd.op {
			case irF32Lt:
				if lhsX {
					return irF32Ge, c, true
				}
				return irF32Le, c, true
			case irF32Le:
				if lhsX {
					return irF32Gt, c, true
				}
				return irF32Lt, c, true
			case irF32Gt:
				if lhsX {
					return irF32Le, c, true
				}
				return irF32Ge, c, true
			case irF32Ge:
				if lhsX {
					return irF32Lt, c, true
				}
				return irF32Gt, c, true
			}
		}
		return 0, 0, false
	}

	changed := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		var ins [][2]uint16
		for _, nid := range b.nodes {
			if len(f.nodes) >= railIRMaxNodes-2 {
				break
			}
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irI32Or || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
				continue
			}
			var x, c uint16
			var invOp irOp
			var ok bool
			if nx, is64, nok := matchNaN(nd.arg1); nok {
				if op, cc, cok := matchCmp(nd.arg0, nx, is64); cok {
					x, c, invOp, ok = nx, cc, op, true
				}
			}
			if !ok {
				if nx, is64, nok := matchNaN(nd.arg0); nok {
					if op, cc, cok := matchCmp(nd.arg1, nx, is64); cok {
						x, c, invOp, ok = nx, cc, op, true
					}
				}
			}
			if !ok {
				continue
			}
			cmpID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op:        invOp,
				typ:       mtI32,
				block:     bid,
				arg0:      x,
				arg1:      c,
				arg2:      railIRNoVal,
				physReg:  regNone,
				homeSlot: railIRNoSlot,
			})
			nd.op = irI32Eqz
			nd.arg0 = cmpID
			nd.arg1 = railIRNoVal
			ins = append(ins, [2]uint16{nid, cmpID})
			changed = true
		}
		if len(ins) > 0 {
			newNodes := make([]uint16, 0, len(b.nodes)+len(ins))
			ii := 0
			for _, nid := range b.nodes {
				if ii < len(ins) && ins[ii][0] == nid {
					newNodes = append(newNodes, ins[ii][1])
					ii++
				}
				newNodes = append(newNodes, nid)
			}
			b.nodes = newNodes
		}
	}
	return changed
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
	changed := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if len(b.nodes) < 4 {
			continue
		}
		var epoch int32 = 1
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

// peepholeKnownNonNeg proves non-negativity (bit 31 == 0) for i32 SSA values
// and strength-reduces signed operations on known non-negative operands:
//   - div_s(x, 2^k)  -> shr_u(x, k)
//   - rem_s(x, 2^k)  -> and(x, 2^k - 1)
//   - div_s(x, c>0)  -> div_u(x, c)
//   - rem_s(x, c>0)  -> rem_u(x, c)
//   - shr_s(x, k)    -> shr_u(x, k)
//   - extend_i32_s(x)-> extend_i32_u(x)
func (f *irFunc) peepholeKnownNonNeg() bool {
	nNodes := len(f.nodes)
	if nNodes < 2 || nNodes >= railIRMaxNodes-32 {
		return false
	}
	hasTarget := false
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irI32DivS, irI32RemS, irI32ShrS, irI64ExtendI32S:
				hasTarget = true
			}
		}
		if hasTarget {
			break
		}
	}
	if !hasTarget {
		return false
	}

	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	nonNeg := irArenaMake[uint8](f.tmpArena, nNodes)

	isCmpOp := func(op irOp) bool {
		return op == irI32Eqz || op == irI64Eqz ||
			(op >= irI32Eq && op <= irI64GeU) ||
			(op >= irF32Eq && op <= irF64Ge)
	}

	// Non-negative Value Range Propagation: ub[v] >= 0 proves v in [0, ub[v]] (<= 0x7fffffff).
	ub := irArenaMake[int64](f.tmpArena, nNodes)
	for i := range ub {
		ub[i] = -1
	}

	// countedLoopPhiUB checks whether a 2-input loop header Phi `phiID` starts
	// non-negative, increments by a positive constant step, and has a guard
	// preventing signed 32-bit overflow. Returns (upperBound, true) if proven.
	countedLoopPhiUB := func(bid, phiID uint16) (int64, bool) {
		b := &f.blocks[bid]
		if !b.isLoopHdr {
			return -1, false
		}
		p := &f.phis[f.nodes[phiID].arg0]
		if p.inCount != 2 {
			return -1, false
		}
		in0 := f.phiInputs[p.inStart]
		in1 := f.phiInputs[p.inStart+1]
		var initVal, nextVal, backPred uint16
		var step int64
		var getPosStep func(v uint16, depth int) int64
		getPosStep = func(v uint16, depth int) int64 {
			if depth > 4 || v == railIRNoVal || int(v) >= nNodes {
				return 0
			}
			sn := &f.nodes[v]
			if sn.op == irSelect {
				if sn.arg0 == phiID {
					return getPosStep(sn.arg1, depth+1)
				}
				if sn.arg1 == phiID {
					return getPosStep(sn.arg0, depth+1)
				}
				// Chained select(x+c, x, cond) where x itself has a positive step from phiID.
				if s0 := getPosStep(sn.arg0, depth+1); s0 > 0 {
					if s1 := getPosStep(sn.arg1, depth+1); s1 > 0 {
						if s0 > s1 {
							return s0
						}
						return s1
					}
				}
				return 0
			}
			if sn.op != irI32Add {
				return 0
			}
			if sn.arg1 != railIRNoVal && f.nodes[sn.arg1].op == irConstI32 {
				c := int32(f.nodes[sn.arg1].imm64)
				if c >= 1 && c <= 1024 {
					if sn.arg0 == phiID {
						return int64(c)
					}
					if prev := getPosStep(sn.arg0, depth+1); prev > 0 && prev+int64(c) <= 1024 {
						return prev + int64(c)
					}
				}
			}
			if sn.arg0 != railIRNoVal && f.nodes[sn.arg0].op == irConstI32 {
				c := int32(f.nodes[sn.arg0].imm64)
				if c >= 1 && c <= 1024 {
					if sn.arg1 == phiID {
						return int64(c)
					}
					if prev := getPosStep(sn.arg1, depth+1); prev > 0 && prev+int64(c) <= 1024 {
						return prev + int64(c)
					}
				}
			}
			return 0
		}
		if st := getPosStep(in1.val, 0); st > 0 {
			initVal, nextVal, backPred, step = in0.val, in1.val, in1.pred, st
		} else if st := getPosStep(in0.val, 0); st > 0 {
			initVal, nextVal, backPred, step = in1.val, in0.val, in0.pred, st
		} else {
			// Also recognize shrinking non-negative loop Phis:
			// phi(nonNegInit, div_s(phi, +c) | rem_s(phi, +c) | shr_s(phi, any) | shr_u(phi, any) | and(phi, any))
			// preserves [0, ub[init]] across all iterations!
			resolveCopy := func(v uint16) uint16 {
				for steps := 0; steps < 6 && v != railIRNoVal && int(v) < nNodes; steps++ {
					vn := &f.nodes[v]
					if vn.op == irCopy && vn.arg0 != railIRNoVal {
						v = vn.arg0
					} else if vn.op == irSelect && vn.arg0 != railIRNoVal && vn.arg0 == vn.arg1 {
						v = vn.arg0
					} else if vn.op == irPhi {
						pd := &f.phis[vn.arg0]
						same := uint16(railIRNoVal)
						ok := pd.inCount > 0
						for k := uint16(0); k < pd.inCount; k++ {
							iv := f.phiInputs[pd.inStart+uint32(k)].val
							if iv == v {
								continue
							}
							if same == railIRNoVal {
								same = iv
							} else if same != iv {
								ok = false
								break
							}
						}
						if ok && same != railIRNoVal {
							v = same
						} else {
							break
						}
					} else {
						break
					}
				}
				return v
			}
			isNonNegShrink := func(v uint16) bool {
				v = resolveCopy(v)
				if v == railIRNoVal || int(v) >= nNodes {
					return false
				}
				sn := &f.nodes[v]
				if sn.dead || resolveCopy(sn.arg0) != phiID {
					return false
				}
				switch sn.op {
				case irI32DivS, irI32RemS:
					return sn.arg1 != railIRNoVal && f.nodes[sn.arg1].op == irConstI32 && int32(f.nodes[sn.arg1].imm64) > 0
				case irI32ShrS, irI32ShrU, irI32And:
					return true
				}
				return false
			}
			edgeProvesNonNeg := func(predID, targetVal uint16) bool {
				targetVal = resolveCopy(targetVal)
				if predID == railIRNoBlock || int(predID) >= len(f.blocks) || targetVal == railIRNoVal {
					return false
				}
				childID := bid
				pb := &f.blocks[predID]
				if pb.term == irTermJump && len(pb.preds) == 1 && pb.preds[0] != predID {
					childID = predID
					predID = pb.preds[0]
					pb = &f.blocks[predID]
				}
				if pb.term != irTermBranch || pb.termCond == railIRNoVal || pb.succ0 == pb.succ1 || (pb.succ0 != childID && pb.succ1 != childID) {
					return false
				}
				var check func(cid uint16, wantTrue bool, depth int) bool
				check = func(cid uint16, wantTrue bool, depth int) bool {
					cid = resolveCopy(cid)
					if depth > 4 || cid == railIRNoVal || int(cid) >= nNodes {
						return false
					}
					cn := &f.nodes[cid]
					if cn.dead {
						return false
					}
					if wantTrue && cn.op == irI32And {
						return check(cn.arg0, true, depth+1) || check(cn.arg1, true, depth+1)
					}
					if !wantTrue && cn.op == irI32Or {
						return check(cn.arg0, false, depth+1) || check(cn.arg1, false, depth+1)
					}
					if cn.op == irI32Eqz {
						return check(cn.arg0, !wantTrue, depth+1)
					}
					if cn.op == irI32Ne && cn.arg1 != railIRNoVal && int(cn.arg1) < nNodes && f.nodes[cn.arg1].op == irConstI32 && f.nodes[cn.arg1].imm64 == 0 {
						return check(cn.arg0, wantTrue, depth+1)
					}
					if cn.op == irI32Eq && cn.arg1 != railIRNoVal && int(cn.arg1) < nNodes && f.nodes[cn.arg1].op == irConstI32 && f.nodes[cn.arg1].imm64 == 0 {
						return check(cn.arg0, !wantTrue, depth+1)
					}
					op := cn.op
					if !wantTrue {
						op = invertIntCmpOp(op)
					}
					if cn.arg0 == railIRNoVal || cn.arg1 == railIRNoVal {
						return false
					}
					a0, a1 := resolveCopy(cn.arg0), resolveCopy(cn.arg1)
					var rhs uint16
					if a0 == targetVal {
						rhs = a1
					} else if a1 == targetVal {
						rhs = a0
						op = swapIntCmpOp(op)
					} else {
						return false
					}
					if int(rhs) >= nNodes || f.nodes[rhs].op != irConstI32 {
						return false
					}
					c := int32(f.nodes[rhs].imm64)
					return (op == irI32GtS && c >= -1) || (op == irI32GeS && c >= 0)
				}
				return check(pb.termCond, pb.succ0 == childID, 0)
			}
			in0v, in1v := resolveCopy(in0.val), resolveCopy(in1.val)
			if isNonNegShrink(in1v) && in0v != railIRNoVal && int(in0v) < nNodes {
				if ub[in0v] >= 0 {
					return ub[in0v], true
				}
				if edgeProvesNonNeg(in0.pred, in0v) {
					return 0x7fffffff, true
				}
			}
			if isNonNegShrink(in0v) && in1v != railIRNoVal && int(in1v) < nNodes {
				if ub[in1v] >= 0 {
					return ub[in1v], true
				}
				if edgeProvesNonNeg(in1.pred, in1v) {
					return 0x7fffffff, true
				}
			}
			return -1, false
		}
		if initVal == railIRNoVal || int(initVal) >= nNodes || ub[initVal] < 0 {
			return -1, false
		}
		initUB := ub[initVal]

		// Helper: extract (limNode, inclusive, isNe, isSigned, ok) from a loop-continue condition on targetVal.
		var extractGuard func(cn *irNode, targetVal uint16, contOnTrue bool, depth int) (limNode uint16, inclusive bool, isNe bool, isSigned bool, ok bool)
		extractGuard = func(cn *irNode, targetVal uint16, contOnTrue bool, depth int) (limNode uint16, inclusive bool, isNe bool, isSigned bool, ok bool) {
			if depth > 4 {
				return railIRNoVal, false, false, false, false
			}
			if contOnTrue && cn.op == irI32And {
				if cn.arg0 != railIRNoVal && int(cn.arg0) < nNodes {
					if l, i, ne, sg, ok := extractGuard(&f.nodes[cn.arg0], targetVal, true, depth+1); ok {
						return l, i, ne, sg, true
					}
				}
				if cn.arg1 != railIRNoVal && int(cn.arg1) < nNodes {
					if l, i, ne, sg, ok := extractGuard(&f.nodes[cn.arg1], targetVal, true, depth+1); ok {
						return l, i, ne, sg, true
					}
				}
				return railIRNoVal, false, false, false, false
			}
			if !contOnTrue && cn.op == irI32Or {
				if cn.arg0 != railIRNoVal && int(cn.arg0) < nNodes {
					if l, i, ne, sg, ok := extractGuard(&f.nodes[cn.arg0], targetVal, false, depth+1); ok {
						return l, i, ne, sg, true
					}
				}
				if cn.arg1 != railIRNoVal && int(cn.arg1) < nNodes {
					if l, i, ne, sg, ok := extractGuard(&f.nodes[cn.arg1], targetVal, false, depth+1); ok {
						return l, i, ne, sg, true
					}
				}
				return railIRNoVal, false, false, false, false
			}
			if cn.op == irI32Eqz && cn.arg0 != railIRNoVal && int(cn.arg0) < nNodes {
				return extractGuard(&f.nodes[cn.arg0], targetVal, !contOnTrue, depth+1)
			}
			op := cn.op
			if !contOnTrue {
				op = invertIntCmpOp(op)
			}
			var rhs uint16
			if cn.arg0 == targetVal {
				rhs = cn.arg1
			} else if cn.arg1 == targetVal {
				rhs = cn.arg0
				op = swapIntCmpOp(op)
			} else {
				return railIRNoVal, false, false, false, false
			}
			if rhs == railIRNoVal || int(rhs) >= nNodes {
				return railIRNoVal, false, false, false, false
			}
			switch op {
			case irI32LtS:
				return rhs, false, false, true, true
			case irI32LtU:
				return rhs, false, false, false, true
			case irI32LeS:
				return rhs, true, false, true, true
			case irI32LeU:
				return rhs, true, false, false, true
			case irI32Ne:
				return rhs, false, true, false, true
			}
			return railIRNoVal, false, false, false, false
		}

		// Case 1: bottom-tested loop backedge `backPred` (or a chain of up to 3
		// single-predecessor guard blocks dominating `backPred`) guards `nextVal < lim` or `nextVal != lim`.
		if backPred != railIRNoBlock && initUB+step <= 0x7fffffff {
			cur := backPred
			targetSucc := bid
			for hops := 0; hops < 3 && cur != railIRNoBlock; hops++ {
				bp := &f.blocks[cur]
				if bp.term == irTermBranch && bp.termCond != railIRNoVal && (bp.succ0 == targetSucc || bp.succ1 == targetSucc) {
					cn := &f.nodes[bp.termCond]
					if lim, incl, isNe, isSigned, ok := extractGuard(cn, nextVal, bp.succ0 == targetSucc, 0); ok {
						if isNe {
							if f.nodes[initVal].op == irConstI32 && f.nodes[lim].op == irConstI32 {
								initC := int64(int32(f.nodes[initVal].imm64))
								limC := int64(int32(f.nodes[lim].imm64))
								if initC >= 0 && limC > initC && (limC-initC)%step == 0 {
									return limC - step, true
								}
							}
						} else if ub[lim] >= 0 {
							limMax := ub[lim]
							if !incl && limMax > 0 {
								limMax--
							}
							if limMax+step <= 0x7fffffff {
								res := initUB
								if limMax > res {
									res = limMax
								}
								return res, true
							}
						} else if step == 1 && !incl && isSigned {
							return 0x7fffffff, true
						}
					}
				}
				if cur == bid || len(bp.preds) != 1 {
					break
				}
				targetSucc = cur
				cur = bp.preds[0]
			}
		}
		// Case 2: top-tested loop header `bid` branches into loop body on `phiID < lim` or `phiID != lim`.
		if b.term == irTermBranch && b.termCond != railIRNoVal && backPred != railIRNoBlock {
			cn := &f.nodes[b.termCond]
			reachesBackPred := func(start uint16) (bool, bool) {
				if start == railIRNoBlock || start == bid {
					return false, true
				}
				if start == backPred {
					return true, true
				}
				var vis [256]uint64
				if len(f.blocks) > len(vis)*64 {
					return false, false
				}
				var stack [64]uint16
				sp := 0
				stack[sp] = start
				sp++
				vis[start>>6] |= 1 << (start & 63)
				steps := 0
				complete := true
				for sp > 0 {
					if steps >= 256 {
						complete = false
						break
					}
					sp--
					u := stack[sp]
					steps++
					ublk := &f.blocks[u]
					push := func(v uint16) bool {
						if v == railIRNoBlock || v == bid {
							return false
						}
						if v == backPred {
							return true
						}
						if (vis[v>>6] & (1 << (v & 63))) == 0 {
							if sp >= len(stack) {
								complete = false
								return false
							}
							vis[v>>6] |= 1 << (v & 63)
							stack[sp] = v
							sp++
						}
						return false
					}
					if ublk.term == irTermJump {
						if push(ublk.succ0) {
							return true, true
						}
					} else if ublk.term == irTermBranch {
						if push(ublk.succ0) || push(ublk.succ1) {
							return true, true
						}
					} else if ublk.term == irTermBrTable {
						for k := uint32(0); k < uint32(ublk.tableCount); k++ {
							if push(f.tableTargets[ublk.tableStart+k]) {
								return true, true
							}
						}
						if push(ublk.succ0) {
							return true, true
						}
					}
				}
				return false, complete
			}
			r0, c0 := reachesBackPred(b.succ0)
			r1, c1 := reachesBackPred(b.succ1)
			contTrue := r0 && !r1 && c1
			contFalse := r1 && !r0 && c0
			if contTrue || contFalse {
				if lim, incl, isNe, isSigned, ok := extractGuard(cn, phiID, contTrue, 0); ok {
					if isNe {
						if f.nodes[initVal].op == irConstI32 && f.nodes[lim].op == irConstI32 {
							initC := int64(int32(f.nodes[initVal].imm64))
							limC := int64(int32(f.nodes[lim].imm64))
							if initC >= 0 && limC >= initC && (limC-initC)%step == 0 {
								return limC, true
							}
						}
					} else if ub[lim] >= 0 {
						bodyMax := ub[lim]
						if !incl && bodyMax > 0 {
							bodyMax--
						}
						// At header, phi can be init or bodyMax + step.
						hdrMax := bodyMax + step
						if hdrMax <= 0x7fffffff {
							if initUB > hdrMax {
								hdrMax = initUB
							}
							return hdrMax, true
						}
					} else if step == 1 && !incl && isSigned {
						return 0x7fffffff, true
					}
				}
			}
		}
		return -1, false
	}

	// Pre-populate upper bounds for all non-negative i32 constants so loop
	// headers see exact constant bounds on pass 0.
	for i := 0; i < nNodes; i++ {
		nd := &f.nodes[i]
		if !nd.dead && nd.op == irConstI32 {
			if c := int32(nd.imm64); c >= 0 {
				ub[i] = int64(c)
			}
		}
	}

	// Fixed-point RPO propagation of [0, ub[v]] ranges (up to 6 passes, early exit).
	for pass := 0; pass < 6; pass++ {
		changed := false
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			for _, pnid := range b.phis {
				nd := &f.nodes[pnid]
				if nd.dead || nd.typ != mtI32 {
					continue
				}
				p := &f.phis[nd.arg0]
				allKnown := p.inCount > 0
				maxIn := int64(0)
				for k := uint16(0); k < p.inCount; k++ {
					v := f.phiInputs[p.inStart+uint32(k)].val
					if v == pnid {
						continue
					}
					if v == railIRNoVal || int(v) >= nNodes || ub[v] < 0 {
						allKnown = false
						break
					}
					if ub[v] > maxIn {
						maxIn = ub[v]
					}
				}
				cand := int64(-1)
				if allKnown {
					cand = maxIn
				} else if lub, ok := countedLoopPhiUB(bid, pnid); ok {
					cand = lub
				}
				if cand >= 0 && (ub[pnid] < 0 || cand < ub[pnid]) {
					ub[pnid] = cand
					changed = true
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.typ != mtI32 {
					continue
				}
				cand := int64(-1)
				switch nd.op {
				case irConstI32:
					if c := int32(nd.imm64); c >= 0 {
						cand = int64(c)
					}
				case irLoad:
					switch nd.sub &^ irMemFlagMask {
					case irMemI8U:
						cand = 255
					case irMemI16U:
						cand = 65535
					}
				case irI32And:
					u0, u1 := int64(-1), int64(-1)
					if nd.arg0 != railIRNoVal {
						u0 = ub[nd.arg0]
					}
					if nd.arg1 != railIRNoVal {
						u1 = ub[nd.arg1]
					}
					if u0 >= 0 && u1 >= 0 {
						cand = min(u0, u1)
					} else if u0 >= 0 {
						cand = u0
					} else if u1 >= 0 {
						cand = u1
					}
				case irI32Or, irI32Xor:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && ub[nd.arg0] >= 0 && ub[nd.arg1] >= 0 {
						// Bitwise OR/XOR of two values <= m is <= nextPow2(m+1)-1 (still <= 0x7fffffff).
						m := uint32(max(ub[nd.arg0], ub[nd.arg1]))
						if m == 0 {
							cand = 0
						} else {
							cand = int64((uint32(1) << bits.Len32(m)) - 1)
						}
					}
				case irI32Add:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && ub[nd.arg0] >= 0 && ub[nd.arg1] >= 0 {
						if sum := ub[nd.arg0] + ub[nd.arg1]; sum <= 0x7fffffff {
							cand = sum
						}
					}
				case irI32Sub:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && ub[nd.arg0] >= 0 {
						a := nd.arg0
						sub := &f.nodes[nd.arg1]
						if sub.op == irI32Mul && sub.arg0 != railIRNoVal && sub.arg1 != railIRNoVal {
							qID, cID := sub.arg0, sub.arg1
							if f.nodes[qID].op == irConstI32 {
								qID, cID = cID, qID
							}
							if f.nodes[cID].op == irConstI32 {
								c := int32(f.nodes[cID].imm64)
								qn := &f.nodes[qID]
								if c > 0 && (qn.op == irI32DivS || qn.op == irI32DivU) &&
									qn.arg0 == a && qn.arg1 != railIRNoVal &&
									f.nodes[qn.arg1].op == irConstI32 && int32(f.nodes[qn.arg1].imm64) == c {
									cand = min(ub[a], int64(c)-1)
								}
							}
						} else if sub.op == irI32Shl && sub.arg0 != railIRNoVal && sub.arg1 != railIRNoVal && f.nodes[sub.arg1].op == irConstI32 {
							k := uint32(f.nodes[sub.arg1].imm64) & 31
							qn := &f.nodes[sub.arg0]
							if k >= 1 && k <= 30 && qn.arg0 == a && qn.arg1 != railIRNoVal && f.nodes[qn.arg1].op == irConstI32 {
								if (qn.op == irI32ShrU || qn.op == irI32ShrS) && (uint32(f.nodes[qn.arg1].imm64)&31) == k {
									cand = min(ub[a], (int64(1)<<k)-1)
								} else if (qn.op == irI32DivS || qn.op == irI32DivU) && int32(f.nodes[qn.arg1].imm64) == (int32(1)<<k) {
									cand = min(ub[a], (int64(1)<<k)-1)
								}
							}
						} else if ub[nd.arg1] >= 0 {
							an := &f.nodes[a]
							if an.op == irConstI32 && ub[nd.arg1] <= int64(int32(an.imm64)) {
								cand = int64(int32(an.imm64))
							} else if an.op == irI32Add && an.arg0 != railIRNoVal && an.arg1 != railIRNoVal {
								xID, cID := an.arg0, an.arg1
								if f.nodes[xID].op == irConstI32 {
									xID, cID = cID, xID
								}
								if f.nodes[cID].op == irConstI32 && ub[xID] >= 0 {
									c := int64(int32(f.nodes[cID].imm64))
									if c >= ub[nd.arg1] && ub[xID]+c <= 0x7fffffff {
										cand = ub[xID] + c
									}
								}
							}
						}
					}
				case irI32Mul:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && ub[nd.arg0] >= 0 && ub[nd.arg1] >= 0 {
						u0, u1 := ub[nd.arg0], ub[nd.arg1]
						if u0 == 0 || u1 == 0 {
							cand = 0
						} else if u0 <= 0x7fffffff/u1 {
							cand = u0 * u1
						}
					}
				case irI32ShrU:
					u0 := int64(-1)
					if nd.arg0 != railIRNoVal {
						u0 = ub[nd.arg0]
					}
					if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
						sh := uint32(f.nodes[nd.arg1].imm64) & 31
						if sh >= 1 {
							c := int64(uint32(0xffffffff) >> sh)
							if u0 >= 0 && (u0>>sh) < c {
								c = u0 >> sh
							}
							cand = c
						} else if u0 >= 0 {
							cand = u0
						}
					} else if u0 >= 0 {
						cand = u0
					}
				case irI32ShrS:
					if nd.arg0 != railIRNoVal && ub[nd.arg0] >= 0 {
						if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
							cand = ub[nd.arg0] >> (uint32(f.nodes[nd.arg1].imm64) & 31)
						} else {
							cand = ub[nd.arg0]
						}
					}
				case irI32Shl:
					if nd.arg0 != railIRNoVal && ub[nd.arg0] >= 0 && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
						sh := uint32(f.nodes[nd.arg1].imm64) & 31
						if sh < 31 && ub[nd.arg0] <= (0x7fffffff>>sh) {
							cand = ub[nd.arg0] << sh
						}
					}
				case irI32DivU:
					if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
						c := uint32(f.nodes[nd.arg1].imm64)
						if c >= 2 {
							lim := int64(uint32(0xffffffff) / c)
							if nd.arg0 != railIRNoVal && ub[nd.arg0] >= 0 && ub[nd.arg0]/int64(c) < lim {
								lim = ub[nd.arg0] / int64(c)
							}
							cand = lim
						}
					}
				case irI32RemU:
					if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
						c := uint32(f.nodes[nd.arg1].imm64)
						if c >= 1 && c <= 0x80000000 {
							lim := int64(c) - 1
							if nd.arg0 != railIRNoVal && ub[nd.arg0] >= 0 && ub[nd.arg0] < lim {
								lim = ub[nd.arg0]
							}
							cand = lim
						}
					}
				case irI32DivS:
					if nd.arg0 != railIRNoVal && ub[nd.arg0] >= 0 && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
						if c := int32(f.nodes[nd.arg1].imm64); c > 0 {
							cand = ub[nd.arg0] / int64(c)
						}
					}
				case irI32RemS:
					if nd.arg0 != railIRNoVal && ub[nd.arg0] >= 0 && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
						if c := int32(f.nodes[nd.arg1].imm64); c > 0 {
							cand = min(ub[nd.arg0], int64(c)-1)
						}
					}
				case irI32Clz, irI32Ctz, irI32Popcnt:
					cand = 32
				case irSelect:
					if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && ub[nd.arg0] >= 0 && ub[nd.arg1] >= 0 {
						cand = max(ub[nd.arg0], ub[nd.arg1])
					}
				case irCopy:
					if nd.arg0 != railIRNoVal && ub[nd.arg0] >= 0 {
						cand = ub[nd.arg0]
					}
				default:
					if isCmpOp(nd.op) {
						cand = 1
					}
				}
				if cand >= 0 && (ub[nid] < 0 || cand < ub[nid]) {
					ub[nid] = cand
					changed = true
				}
			}
		}
		if !changed {
			break
		}
	}
	for i := 0; i < nNodes; i++ {
		if ub[i] >= 0 {
			nonNeg[i] = 1
		}
	}

	isI32BinConstOp := func(op irOp) bool {
		switch op {
		case irI32Add, irI32Sub, irI32And, irI32Or, irI32Xor,
			irI32Shl, irI32ShrU, irI32ShrS,
			irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU,
			irI32LeS, irI32LeU, irI32GeS, irI32GeU:
			return true
		}
		return false
	}
	evalI32BinConst := func(op irOp, lhs, rhs uint32) (uint32, bool) {
		switch op {
		case irI32Add:
			return lhs + rhs, true
		case irI32Sub:
			return lhs - rhs, true
		case irI32And:
			return lhs & rhs, true
		case irI32Or:
			return lhs | rhs, true
		case irI32Xor:
			return lhs ^ rhs, true
		case irI32Shl:
			return lhs << (rhs & 31), true
		case irI32ShrU:
			return lhs >> (rhs & 31), true
		case irI32ShrS:
			return uint32(int32(lhs) >> (rhs & 31)), true
		case irI32Eq:
			if lhs == rhs {
				return 1, true
			}
			return 0, true
		case irI32Ne:
			if lhs != rhs {
				return 1, true
			}
			return 0, true
		case irI32LtS:
			if int32(lhs) < int32(rhs) {
				return 1, true
			}
			return 0, true
		case irI32LtU:
			if lhs < rhs {
				return 1, true
			}
			return 0, true
		case irI32GtS:
			if int32(lhs) > int32(rhs) {
				return 1, true
			}
			return 0, true
		case irI32GtU:
			if lhs > rhs {
				return 1, true
			}
			return 0, true
		case irI32LeS:
			if int32(lhs) <= int32(rhs) {
				return 1, true
			}
			return 0, true
		case irI32LeU:
			if lhs <= rhs {
				return 1, true
			}
			return 0, true
		case irI32GeS:
			if int32(lhs) >= int32(rhs) {
				return 1, true
			}
			return 0, true
		case irI32GeU:
			if lhs >= rhs {
				return 1, true
			}
			return 0, true
		}
		return 0, false
	}

	// Fold boolean select(a, 0, b) -> and(a, b) and select(1, a, b) -> or(a, b)
	// when a and b are 0/1 booleans (ub <= 1), and distribute constant-operand
	// binary ops over select(c0, c1, cond).
	foldedBoolSel := false
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.typ != mtI32 {
				continue
			}
			// Fold sign-bit XOR compares: (x ^ C) < 0 -> x < 0 (C >= 0) or x >= 0 (C < 0),
			// and (x ^ C) >= 0 -> x >= 0 (C >= 0) or x < 0 (C < 0). Common in IEEE-754
			// sign-bit checks such as C99 fminf/fmaxf after constant reinterpret folding.
			if (nd.op == irI32LtS || nd.op == irI32GeS) && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal &&
				f.nodes[nd.arg1].op == irConstI32 && f.nodes[nd.arg1].imm64 == 0 {
				if xn := &f.nodes[nd.arg0]; !xn.dead && xn.op == irI32Xor && xn.arg0 != railIRNoVal && xn.arg1 != railIRNoVal {
					var xID uint16 = railIRNoVal
					var cVal int32
					if f.nodes[xn.arg1].op == irConstI32 {
						xID, cVal = xn.arg0, int32(f.nodes[xn.arg1].imm64)
					} else if f.nodes[xn.arg0].op == irConstI32 {
						xID, cVal = xn.arg1, int32(f.nodes[xn.arg0].imm64)
					}
					if xID != railIRNoVal {
						nd.arg0 = xID
						if cVal < 0 {
							if nd.op == irI32LtS {
								nd.op = irI32GeS
							} else {
								nd.op = irI32LtS
							}
						}
						foldedBoolSel = true
						continue
					}
				}
			}
			// Fold double-negation eqz(eqz(b)) -> b for 0/1 booleans.
			if nd.op == irI32Eqz && nd.arg0 != railIRNoVal {
				if inner := &f.nodes[nd.arg0]; !inner.dead && inner.op == irI32Eqz && inner.arg0 != railIRNoVal &&
					ub[inner.arg0] >= 0 && ub[inner.arg0] <= 1 {
					nd.op = irCopy
					nd.arg0 = inner.arg0
					ub[nid] = 1
					nonNeg[nid] = 1
					foldedBoolSel = true
					continue
				}
			}
			// Fold comparisons/bitwise ops between a 0/1 boolean (ub <= 1) and a constant:
			// e.g. gt_s(b, 0) -> b, le_s(b, 0) -> eqz(b), ne(b, 0) -> b, eq(b, 0) -> eqz(b).
			if isI32BinConstOp(nd.op) && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
				a0, a1 := nd.arg0, nd.arg1
				var bID uint16 = railIRNoVal
				var k uint32
				var boolOnLeft bool
				if !f.nodes[a0].op.isConst() && ub[a0] >= 0 && ub[a0] <= 1 && f.nodes[a1].op == irConstI32 {
					bID, k, boolOnLeft = a0, uint32(f.nodes[a1].imm64), true
				} else if !f.nodes[a1].op.isConst() && ub[a1] >= 0 && ub[a1] <= 1 && f.nodes[a0].op == irConstI32 {
					bID, k, boolOnLeft = a1, uint32(f.nodes[a0].imm64), false
				}
				if bID != railIRNoVal {
					var r0, r1 uint32
					var ok0, ok1 bool
					if boolOnLeft {
						r0, ok0 = evalI32BinConst(nd.op, 0, k)
						r1, ok1 = evalI32BinConst(nd.op, 1, k)
					} else {
						r0, ok0 = evalI32BinConst(nd.op, k, 0)
						r1, ok1 = evalI32BinConst(nd.op, k, 1)
					}
					if ok0 && ok1 {
						if r0 == r1 {
							nd.op = irConstI32
							nd.arg0 = railIRNoVal
							nd.arg1 = railIRNoVal
							nd.arg2 = railIRNoVal
							nd.imm64 = uint64(r0)
							if int32(r0) >= 0 {
								ub[nid] = int64(int32(r0))
								nonNeg[nid] = 1
							}
							foldedBoolSel = true
							continue
						} else if r0 == 0 && r1 == 1 {
							nd.op = irCopy
							nd.arg0 = bID
							nd.arg1 = railIRNoVal
							nd.arg2 = railIRNoVal
							ub[nid] = 1
							nonNeg[nid] = 1
							foldedBoolSel = true
							continue
						} else if r0 == 1 && r1 == 0 {
							if bn := &f.nodes[bID]; !bn.dead && bn.op == irI32Eqz && bn.arg0 != railIRNoVal &&
								ub[bn.arg0] >= 0 && ub[bn.arg0] <= 1 {
								nd.op = irCopy
								nd.arg0 = bn.arg0
							} else {
								nd.op = irI32Eqz
								nd.arg0 = bID
							}
							nd.arg1 = railIRNoVal
							nd.arg2 = railIRNoVal
							ub[nid] = 1
							nonNeg[nid] = 1
							foldedBoolSel = true
							continue
						}
					}
				}
			}
			if isI32BinConstOp(nd.op) && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
				a0, a1 := nd.arg0, nd.arg1
				var selID uint16 = railIRNoVal
				var k uint32
				var selOnLeft bool
				if f.nodes[a0].op == irSelect && f.nodes[a1].op == irConstI32 {
					selID, k, selOnLeft = a0, uint32(f.nodes[a1].imm64), true
				} else if f.nodes[a1].op == irSelect && f.nodes[a0].op == irConstI32 {
					selID, k, selOnLeft = a1, uint32(f.nodes[a0].imm64), false
				}
				if selID != railIRNoVal {
					sn := &f.nodes[selID]
					if !sn.dead && sn.arg0 != railIRNoVal && sn.arg1 != railIRNoVal && sn.arg2 != railIRNoVal &&
						f.nodes[sn.arg0].op == irConstI32 && f.nodes[sn.arg1].op == irConstI32 {
						c0 := uint32(f.nodes[sn.arg0].imm64)
						c1 := uint32(f.nodes[sn.arg1].imm64)
						var r0, r1 uint32
						var ok0, ok1 bool
						if selOnLeft {
							r0, ok0 = evalI32BinConst(nd.op, c0, k)
							r1, ok1 = evalI32BinConst(nd.op, c1, k)
						} else {
							r0, ok0 = evalI32BinConst(nd.op, k, c0)
							r1, ok1 = evalI32BinConst(nd.op, k, c1)
						}
						if ok0 && ok1 {
							cond := sn.arg2
							if r0 == r1 {
								nd.op = irConstI32
								nd.arg0 = railIRNoVal
								nd.arg1 = railIRNoVal
								nd.arg2 = railIRNoVal
								nd.imm64 = uint64(r0)
								if int32(r0) >= 0 {
									ub[nid] = int64(int32(r0))
									nonNeg[nid] = 1
								}
								foldedBoolSel = true
								continue
							} else if r0 == 1 && r1 == 0 && ub[cond] >= 0 && ub[cond] <= 1 {
								nd.op = irCopy
								nd.arg0 = cond
								nd.arg1 = railIRNoVal
								nd.arg2 = railIRNoVal
								ub[nid] = 1
								nonNeg[nid] = 1
								foldedBoolSel = true
								continue
							} else if r0 == 0 && r1 == 1 {
								nd.op = irI32Eqz
								nd.arg0 = cond
								nd.arg1 = railIRNoVal
								nd.arg2 = railIRNoVal
								ub[nid] = 1
								nonNeg[nid] = 1
								foldedBoolSel = true
								continue
							}
						}
					}
				}
			}
			if nd.op != irSelect {
				continue
			}
			a0, a1, cond := nd.arg0, nd.arg1, nd.arg2
			if a0 == railIRNoVal || a1 == railIRNoVal || cond == railIRNoVal {
				continue
			}
			if f.nodes[a0].op == irConstI32 && f.nodes[a1].op == irConstI32 {
				c0, c1 := int32(f.nodes[a0].imm64), int32(f.nodes[a1].imm64)
				if c0 == c1 {
					nd.op = irConstI32
					nd.arg0 = railIRNoVal
					nd.arg1 = railIRNoVal
					nd.arg2 = railIRNoVal
					nd.imm64 = uint64(uint32(c0))
					if c0 >= 0 {
						ub[nid] = int64(c0)
						nonNeg[nid] = 1
					}
					foldedBoolSel = true
					continue
				} else if c0 == 1 && c1 == 0 && ub[cond] >= 0 && ub[cond] <= 1 {
					nd.op = irCopy
					nd.arg0 = cond
					nd.arg1 = railIRNoVal
					nd.arg2 = railIRNoVal
					ub[nid] = 1
					nonNeg[nid] = 1
					foldedBoolSel = true
					continue
				} else if c0 == 0 && c1 == 1 {
					nd.op = irI32Eqz
					nd.arg0 = cond
					nd.arg1 = railIRNoVal
					nd.arg2 = railIRNoVal
					ub[nid] = 1
					nonNeg[nid] = 1
					foldedBoolSel = true
					continue
				}
			}
			if ub[cond] >= 0 && ub[cond] <= 1 {
				if ((f.nodes[a1].op == irConstI32 && f.nodes[a1].imm64 == 0) || a1 == cond) && ub[a0] >= 0 && ub[a0] <= 1 {
					nd.op = irI32And
					nd.arg0 = a0
					nd.arg1 = cond
					nd.arg2 = railIRNoVal
					foldedBoolSel = true
				} else if ((f.nodes[a0].op == irConstI32 && f.nodes[a0].imm64 == 1) || a0 == cond) && ub[a1] >= 0 && ub[a1] <= 1 {
					nd.op = irI32Or
					nd.arg0 = a1
					nd.arg1 = cond
					nd.arg2 = railIRNoVal
					foldedBoolSel = true
				} else if ub[a0] >= 0 && ub[a0] <= 1 && ub[a1] >= 0 && ub[a1] <= 1 {
					// select(g, c, !g) == c & g; select(c, g, !g) == c | g
					isNegOf := func(c, x uint16) bool {
						cn, xn := &f.nodes[c], &f.nodes[x]
						if (cn.op == irI32Eqz && cn.arg0 == x) || (xn.op == irI32Eqz && xn.arg0 == c) {
							return true
						}
						if inv := invertIntCmpOp(xn.op); inv != irNop && cn.op == inv && cn.arg0 == xn.arg0 && cn.arg1 == xn.arg1 {
							return true
						}
						return false
					}
					if isNegOf(cond, a0) {
						nd.op = irI32And
						nd.arg0 = a1
						nd.arg1 = a0
						nd.arg2 = railIRNoVal
						foldedBoolSel = true
					} else if isNegOf(cond, a1) {
						nd.op = irI32Or
						nd.arg0 = a0
						nd.arg1 = a1
						nd.arg2 = railIRNoVal
						foldedBoolSel = true
					}
				}
			}
		}
	}

	// Simplify nested guarded selects:
	//   select(select(a, b, g), b, c1) -> select(a, b, and(c0, g))
	// where g is 0/1 and c0 is c1 simplified under g == 1.
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for ni := 0; ni < len(b.nodes); ni++ {
			if len(f.nodes) >= railIRMaxNodes-8 {
				break
			}
			nid := b.nodes[ni]
			if int(nid) >= nNodes {
				continue
			}
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irSelect || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal || nd.arg2 == railIRNoVal {
				continue
			}
			if int(nd.arg0) >= nNodes || int(nd.arg2) >= nNodes {
				continue
			}
			v1 := &f.nodes[nd.arg0]
			if v1.dead || v1.op != irSelect || v1.arg1 != nd.arg1 || v1.arg0 == railIRNoVal || v1.arg2 == railIRNoVal {
				continue
			}
			g := v1.arg2
			if int(g) >= nNodes || ub[g] < 0 || ub[g] > 1 {
				continue
			}
			c1 := nd.arg2
			c0 := c1
			if cn := &f.nodes[c1]; !cn.dead && cn.op == irSelect && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal && cn.arg2 != railIRNoVal {
				if cn.arg2 == g {
					c0 = cn.arg0
				} else if int(cn.arg2) < nNodes {
					cgn, gn := &f.nodes[cn.arg2], &f.nodes[g]
					if (cgn.op == irI32Eqz && cgn.arg0 == g) || (gn.op == irI32Eqz && gn.arg0 == cn.arg2) ||
						(invertIntCmpOp(gn.op) != irNop && cgn.op == invertIntCmpOp(gn.op) && cgn.arg0 == gn.arg0 && cgn.arg1 == gn.arg1) {
						c0 = cn.arg1
					}
				}
			}
			if int(c0) >= nNodes || ub[c0] < 0 || ub[c0] > 1 {
				continue
			}
			andID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op:       irI32And,
				typ:      mtI32,
				block:    bid,
				arg0:     c0,
				arg1:     g,
				arg2:     railIRNoVal,
				physReg:  regNone,
				homeSlot: railIRNoSlot,
			})
			b.nodes = append(b.nodes, 0)
			copy(b.nodes[ni+1:], b.nodes[ni:])
			b.nodes[ni] = andID
			ni++
			nd = &f.nodes[nid]
			nd.arg0 = f.nodes[nd.arg0].arg0
			nd.arg2 = andID
			foldedBoolSel = true
		}
	}

	// Fold select(0, b, cmp) -> and(b, !cmp) and select(b, 1, cmp) -> or(b, !cmp)
	// when b is 0/1 and cmp is an invertible integer comparison (runs after nested
	// guarded select simplification so it never interferes with ub[]/nNodes checks).
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for ni := 0; ni < len(b.nodes); ni++ {
			if len(f.nodes) >= railIRMaxNodes-8 {
				break
			}
			nid := b.nodes[ni]
			if int(nid) >= nNodes {
				continue
			}
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irSelect || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal || nd.arg2 == railIRNoVal {
				continue
			}
			if int(nd.arg0) >= nNodes || int(nd.arg1) >= nNodes || int(nd.arg2) >= nNodes {
				continue
			}
			a0, a1, cond := nd.arg0, nd.arg1, nd.arg2
			if inv := invertIntCmpOp(f.nodes[cond].op); inv != irNop && ub[cond] >= 0 && ub[cond] <= 1 {
				if f.nodes[a0].op == irConstI32 && f.nodes[a0].imm64 == 0 && ub[a1] >= 0 && ub[a1] <= 1 {
					cn := f.nodes[cond]
					invID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: inv, typ: mtI32, arg0: cn.arg0, arg1: cn.arg1, arg2: railIRNoVal,
						block: bid, physReg: regNone, homeSlot: railIRNoSlot,
					})
					b.nodes = append(b.nodes, 0)
					copy(b.nodes[ni+1:], b.nodes[ni:])
					b.nodes[ni] = invID
					ni++
					nd = &f.nodes[nid]
					nd.op = irI32And
					nd.arg0 = a1
					nd.arg1 = invID
					nd.arg2 = railIRNoVal
					foldedBoolSel = true
				} else if f.nodes[a1].op == irConstI32 && f.nodes[a1].imm64 == 1 && ub[a0] >= 0 && ub[a0] <= 1 {
					cn := f.nodes[cond]
					invID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: inv, typ: mtI32, arg0: cn.arg0, arg1: cn.arg1, arg2: railIRNoVal,
						block: bid, physReg: regNone, homeSlot: railIRNoSlot,
					})
					b.nodes = append(b.nodes, 0)
					copy(b.nodes[ni+1:], b.nodes[ni:])
					b.nodes[ni] = invID
					ni++
					nd = &f.nodes[nid]
					nd.op = irI32Or
					nd.arg0 = a0
					nd.arg1 = invID
					nd.arg2 = railIRNoVal
					foldedBoolSel = true
				}
			}
		}
	}

	// Branch-refined non-negativity: if a single-pred block `s` is only entered
	// when `x >=s 0` (e.g. `if (x > 0)` / `while (x > 0 && y > 0)`), then `x` is
	// known non-negative in `s` and every block dominated by `s`!
	type blkFact struct {
		blk uint16
		val uint16
	}
	var facts [32]blkFact
	nFacts := 0
	var collectNonNeg func(blk, condID uint16, takeTrue bool, depth int)
	collectNonNeg = func(blk, condID uint16, takeTrue bool, depth int) {
		if depth > 4 || nFacts >= len(facts) || condID == railIRNoVal || int(condID) >= nNodes {
			return
		}
		cn := &f.nodes[condID]
		if cn.dead {
			return
		}
		if cn.op == irI32Eqz {
			collectNonNeg(blk, cn.arg0, !takeTrue, depth+1)
			return
		}
		if takeTrue && cn.op == irI32And {
			collectNonNeg(blk, cn.arg0, true, depth+1)
			collectNonNeg(blk, cn.arg1, true, depth+1)
			return
		}
		op := cn.op
		if !takeTrue {
			op = invertIntCmpOp(op)
		}
		var x, cID uint16 = railIRNoVal, railIRNoVal
		if cn.arg1 != railIRNoVal && int(cn.arg1) < nNodes && f.nodes[cn.arg1].op == irConstI32 {
			x, cID = cn.arg0, cn.arg1
		} else if cn.arg0 != railIRNoVal && int(cn.arg0) < nNodes && f.nodes[cn.arg0].op == irConstI32 {
			x, cID = cn.arg1, cn.arg0
			op = swapIntCmpOp(op)
		} else {
			return
		}
		if x == railIRNoVal || int(x) >= nNodes || f.nodes[x].typ != mtI32 || nonNeg[x] != 0 {
			return
		}
		sc := int32(f.nodes[cID].imm64)
		uc := uint32(f.nodes[cID].imm64)
		ok := false
		switch op {
		case irI32GtS:
			ok = sc >= -1
		case irI32GeS:
			ok = sc >= 0
		case irI32LtU:
			ok = uc <= 0x80000000
		case irI32LeU:
			ok = uc <= 0x7fffffff
		}
		if ok && nFacts < len(facts) {
			facts[nFacts] = blkFact{blk: blk, val: x}
			nFacts++
		}
	}
	for _, pid := range f.rpo {
		pb := &f.blocks[pid]
		if pb.term != irTermBranch || pb.termCond == railIRNoVal || pb.succ0 == pb.succ1 {
			continue
		}
		if pb.succ0 != railIRNoBlock && len(f.blocks[pb.succ0].preds) == 1 && nFacts < len(facts) {
			collectNonNeg(pb.succ0, pb.termCond, true, 0)
		}
		if pb.succ1 != railIRNoBlock && len(f.blocks[pb.succ1].preds) == 1 && nFacts < len(facts) {
			collectNonNeg(pb.succ1, pb.termCond, false, 0)
		}
	}

	var idom []int
	var rpoIdx []int
	if nFacts > 0 {
		nBlocks := len(f.blocks)
		rpoIdx = irArenaMakeNoZero[int](f.tmpArena, nBlocks)
		idom = irArenaMakeNoZero[int](f.tmpArena, nBlocks)
		for i := 0; i < nBlocks; i++ {
			rpoIdx[i] = -1
			idom[i] = -1
		}
		for i, bid := range f.rpo {
			rpoIdx[bid] = i
		}
		idom[f.rpo[0]] = int(f.rpo[0])
		intersect := func(a, b int) int {
			for a != b {
				for rpoIdx[a] > rpoIdx[b] {
					a = idom[a]
				}
				for rpoIdx[b] > rpoIdx[a] {
					b = idom[b]
				}
			}
			return a
		}
		for ch := true; ch; {
			ch = false
			for ri := 1; ri < len(f.rpo); ri++ {
				bid := f.rpo[ri]
				newIdom := -1
				for _, p := range f.blocks[bid].preds {
					if rpoIdx[p] < 0 || idom[p] < 0 {
						continue
					}
					if newIdom < 0 {
						newIdom = int(p)
					} else {
						newIdom = intersect(int(p), newIdom)
					}
				}
				if newIdom >= 0 && idom[bid] != newIdom {
					idom[bid] = newIdom
					ch = true
				}
			}
		}
	}
	isNonNegInBlk := func(v, bid uint16) bool {
		if nonNeg[v] != 0 {
			return true
		}
		if nFacts == 0 {
			return false
		}
		for fi := 0; fi < nFacts; fi++ {
			if facts[fi].val != v {
				continue
			}
			domBlk := int(facts[fi].blk)
			cur := int(bid)
			for cur >= 0 {
				if cur == domBlk {
					return true
				}
				if idom[cur] == cur {
					break
				}
				cur = idom[cur]
			}
		}
		return false
	}

	changed := foldedBoolSel
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if len(b.nodes) == 0 {
			continue
		}
		var newNodes []uint16
		for i, nid := range b.nodes {
			nd := &f.nodes[nid]
			if !nd.dead && (nd.op == irI32Eq || nd.op == irI32Ne) &&
				nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal &&
				int(nd.arg0) < nNodes && int(nd.arg1) < nNodes {
				var xID, cID uint16 = railIRNoVal, railIRNoVal
				if f.nodes[nd.arg1].op == irConstI32 && f.nodes[nd.arg0].op != irConstI32 {
					xID, cID = nd.arg0, nd.arg1
				} else if f.nodes[nd.arg0].op == irConstI32 && f.nodes[nd.arg1].op != irConstI32 {
					xID, cID = nd.arg1, nd.arg0
				}
				if xID != railIRNoVal {
					uc := uint32(f.nodes[cID].imm64)
					tz := f.irKnownTZ32(xID, 0)
					if (tz >= 32 && uc != 0) || (tz > 0 && tz < 32 && (uc&((uint32(1)<<uint(tz))-1)) != 0) {
						res := uint64(0)
						if nd.op == irI32Ne {
							res = 1
						}
						nd.op = irConstI32
						nd.typ = mtI32
						nd.imm64 = res
						nd.arg0, nd.arg1 = railIRNoVal, railIRNoVal
						nd.remat = true
						changed = true
						if newNodes != nil {
							newNodes = append(newNodes, nid)
						}
						continue
					}
				}
			}
			if nd.dead || nd.arg0 == railIRNoVal || int(nd.arg0) >= nNodes || !isNonNegInBlk(nd.arg0, bid) {
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			switch nd.op {
			case irI32DivS:
				if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
					c := int32(f.nodes[nd.arg1].imm64)
					if c >= 2 {
						uc := uint32(c)
						if uc&(uc-1) == 0 && len(f.nodes) < railIRMaxNodes-8 {
							sh := uint64(bits.TrailingZeros32(uc))
							cID := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irConstI32, typ: mtI32, imm64: sh, block: bid,
								physReg: regNone, homeSlot: railIRNoSlot, remat: true,
							})
							nd = &f.nodes[nid]
							nd.op = irI32ShrU
							nd.arg1 = cID
							if newNodes == nil {
								newNodes = make([]uint16, 0, len(b.nodes)+4)
								newNodes = append(newNodes, b.nodes[:i]...)
							}
							newNodes = append(newNodes, cID, nid)
							changed = true
							continue
						}
						nd.op = irI32DivU
						changed = true
					}
				}
			case irI32RemS:
				if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
					c := int32(f.nodes[nd.arg1].imm64)
					if c >= 2 {
						uc := uint32(c)
						if uc&(uc-1) == 0 && len(f.nodes) < railIRMaxNodes-8 {
							mask := uint64(uc - 1)
							cID := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irConstI32, typ: mtI32, imm64: mask, block: bid,
								physReg: regNone, homeSlot: railIRNoSlot, remat: true,
							})
							nd = &f.nodes[nid]
							nd.op = irI32And
							nd.arg1 = cID
							if newNodes == nil {
								newNodes = make([]uint16, 0, len(b.nodes)+4)
								newNodes = append(newNodes, b.nodes[:i]...)
							}
							newNodes = append(newNodes, cID, nid)
							changed = true
							continue
						}
						nd.op = irI32RemU
						changed = true
					}
				}
			case irI32Sub:
				if nd.arg1 != railIRNoVal && len(f.nodes) < railIRMaxNodes-8 {
					sub := &f.nodes[nd.arg1]
					if sub.op == irI32Shl && sub.arg0 != railIRNoVal && sub.arg1 != railIRNoVal && f.nodes[sub.arg1].op == irConstI32 {
						k := uint32(f.nodes[sub.arg1].imm64) & 31
						qn := &f.nodes[sub.arg0]
						if k >= 1 && k <= 30 && qn.op == irI32ShrU && qn.arg0 == nd.arg0 && qn.arg1 != railIRNoVal &&
							f.nodes[qn.arg1].op == irConstI32 && (uint32(f.nodes[qn.arg1].imm64)&31) == k {
							mask := uint64((uint32(1) << k) - 1)
							cID := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irConstI32, typ: mtI32, imm64: mask, block: bid,
								physReg: regNone, homeSlot: railIRNoSlot, remat: true,
							})
							nd = &f.nodes[nid]
							nd.op = irI32And
							nd.arg1 = cID
							if newNodes == nil {
								newNodes = make([]uint16, 0, len(b.nodes)+4)
								newNodes = append(newNodes, b.nodes[:i]...)
							}
							newNodes = append(newNodes, cID, nid)
							changed = true
							continue
						}
					} else if sub.op == irI32Mul && sub.arg0 != railIRNoVal && sub.arg1 != railIRNoVal {
						qID, cID := sub.arg0, sub.arg1
						if f.nodes[qID].op == irConstI32 {
							qID, cID = cID, qID
						}
						if f.nodes[cID].op == irConstI32 {
							c := int32(f.nodes[cID].imm64)
							qn := &f.nodes[qID]
							if c >= 2 && (qn.op == irI32DivU || qn.op == irI32DivS) &&
								qn.arg0 == nd.arg0 && qn.arg1 != railIRNoVal &&
								f.nodes[qn.arg1].op == irConstI32 && int32(f.nodes[qn.arg1].imm64) == c {
								nd.op = irI32RemU
								nd.arg1 = cID
								changed = true
							}
						}
					}
				}
			case irI32ShrS:
				nd.op = irI32ShrU
				changed = true
			case irI64ExtendI32S:
				nd.op = irI64ExtendI32U
				changed = true
			case irI32LtS, irI32LeS, irI32GtS, irI32GeS, irI32LtU, irI32LeU, irI32GtU, irI32GeU, irI32Eq, irI32Ne:
				if nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes && f.nodes[nd.arg1].op == irConstI32 {
					sc := int32(f.nodes[nd.arg1].imm64)
					uc := uint32(f.nodes[nd.arg1].imm64)
					u0 := ub[nd.arg0] // -1 if only branch-refined non-negative (so x in [0, 0x7fffffff])
					res := int8(-1)
					switch nd.op {
					case irI32LtS:
						if sc <= 0 {
							res = 0
						} else if u0 >= 0 && u0 < int64(sc) {
							res = 1
						}
					case irI32LeS:
						if sc < 0 {
							res = 0
						} else if u0 >= 0 && u0 <= int64(sc) {
							res = 1
						}
					case irI32GtS:
						if sc < 0 {
							res = 1
						} else if u0 >= 0 && u0 <= int64(sc) {
							res = 0
						}
					case irI32GeS:
						if sc <= 0 {
							res = 1
						} else if u0 >= 0 && u0 < int64(sc) {
							res = 0
						}
					case irI32LtU:
						if uc > 0x7fffffff || (u0 >= 0 && u0 < int64(uc)) {
							res = 1
						}
					case irI32LeU:
						if uc >= 0x7fffffff || (u0 >= 0 && u0 <= int64(uc)) {
							res = 1
						}
					case irI32GtU:
						if uc >= 0x7fffffff || (u0 >= 0 && u0 <= int64(uc)) {
							res = 0
						}
					case irI32GeU:
						if uc > 0x7fffffff || (u0 >= 0 && u0 < int64(uc)) {
							res = 0
						}
					case irI32Eq:
						if sc < 0 || (u0 >= 0 && int64(sc) > u0) {
							res = 0
						}
					case irI32Ne:
						if sc < 0 || (u0 >= 0 && int64(sc) > u0) {
							res = 1
						}
					}
					if res >= 0 {
						nd.op = irConstI32
						nd.arg0 = railIRNoVal
						nd.arg1 = railIRNoVal
						nd.imm64 = uint64(res)
						nd.remat = true
						changed = true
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

// foldPostIfConvertSelectShr31 pushes i32.shr_u(..., 31) through irSelect trees
// created by ifConvertDiamonds (e.g. tagged-boolean `select(-2, 0x7ffffffe, c)`
// short-circuit chains), collapsing `select(select(-2,0x7ffffffe,c1), select(-2,0x7ffffffe,c2), c1) >>> 31`
// directly to `c1 | c2` (and `select(a, c, c) -> a & c`, `select(1, 0, c) -> c`).
func (f *irFunc) foldPostIfConvertSelectShr31() bool {
	nNodes := len(f.nodes)
	if nNodes < 4 || nNodes >= railIRMaxNodes-64 {
		return false
	}
	hasCand := false
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if !nd.dead && nd.op == irI32ShrU && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
				if f.nodes[nd.arg1].op == irConstI32 && (uint32(f.nodes[nd.arg1].imm64)&31) == 31 {
					if int(nd.arg0) < nNodes && f.nodes[nd.arg0].op == irSelect {
						hasCand = true
						break
					}
				}
			}
		}
		if hasCand {
			break
		}
	}
	if !hasCand {
		return false
	}
	isBoolVal := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return false
		}
		op := f.nodes[v].op
		return op.isCompare() || (op == irConstI32 && f.nodes[v].imm64 <= 1)
	}
	changed := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		var extra []uint16
		var extractBit31 func(v uint16, depth int) (uint16, bool)
		extractBit31 = func(v uint16, depth int) (uint16, bool) {
			if depth <= 0 || v == railIRNoVal || int(v) >= len(f.nodes) {
				return railIRNoVal, false
			}
			vn := &f.nodes[v]
			if vn.dead {
				return railIRNoVal, false
			}
			if vn.op == irCopy && vn.arg0 != railIRNoVal {
				return extractBit31(vn.arg0, depth-1)
			}
			if vn.op == irConstI32 {
				bit := uint64(uint32(vn.imm64) >> 31)
				cid := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irConstI32, typ: mtI32, imm64: bit, block: bid,
					physReg: regNone, homeSlot: railIRNoSlot, remat: true,
				})
				extra = append(extra, cid)
				return cid, true
			}
			if vn.op == irSelect && vn.arg0 != railIRNoVal && vn.arg1 != railIRNoVal && vn.arg2 != railIRNoVal {
				r0, ok0 := extractBit31(vn.arg0, depth-1)
				if !ok0 {
					return railIRNoVal, false
				}
				r1, ok1 := extractBit31(vn.arg1, depth-1)
				if !ok1 {
					return railIRNoVal, false
				}
				if r0 == r1 {
					return r0, true
				}
				cond := vn.arg2
				for hops := 0; hops < 4 && f.nodes[cond].op == irCopy && f.nodes[cond].arg0 != railIRNoVal; hops++ {
					cond = f.nodes[cond].arg0
				}
				n0, n1 := &f.nodes[r0], &f.nodes[r1]
				if n0.op == irConstI32 && n1.op == irConstI32 {
					b0, b1 := uint32(n0.imm64), uint32(n1.imm64)
					if b0 == b1 {
						return r0, true
					}
					if b0 == 1 && b1 == 0 {
						if isBoolVal(cond) {
							return cond, true
						}
						zID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: 0, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot, remat: true,
						})
						neID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32Ne, typ: mtI32, arg0: cond, arg1: zID, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						extra = append(extra, zID, neID)
						return neID, true
					}
					if b0 == 0 && b1 == 1 {
						eqzID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32Eqz, typ: mtI32, arg0: cond, arg1: railIRNoVal, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						extra = append(extra, eqzID)
						return eqzID, true
					}
				}
				if r0 == cond {
					if f.nodes[r1].op == irConstI32 {
						if uint32(f.nodes[r1].imm64) != 0 {
							return r1, true
						}
						return cond, true
					}
					orID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irI32Or, typ: mtI32, arg0: cond, arg1: r1, block: bid,
						physReg: regNone, homeSlot: railIRNoSlot,
					})
					extra = append(extra, orID)
					return orID, true
				}
				if r1 == cond {
					if f.nodes[r0].op == irConstI32 {
						if uint32(f.nodes[r0].imm64) == 0 {
							return r0, true
						}
						return cond, true
					}
					andID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irI32And, typ: mtI32, arg0: r0, arg1: cond, block: bid,
						physReg: regNone, homeSlot: railIRNoSlot,
					})
					extra = append(extra, andID)
					return andID, true
				}
				selID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irSelect, typ: mtI32, arg0: r0, arg1: r1, arg2: cond, block: bid,
					physReg: regNone, homeSlot: railIRNoSlot,
				})
				extra = append(extra, selID)
				return selID, true
			}
			return railIRNoVal, false
		}
		var out []uint16
		modifiedBlk := false
		for idx, nid := range b.nodes {
			nd := &f.nodes[nid]
			if !nd.dead && nd.op == irI32ShrU && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal &&
				f.nodes[nd.arg1].op == irConstI32 && (uint32(f.nodes[nd.arg1].imm64)&31) == 31 &&
				int(nd.arg0) < len(f.nodes) && f.nodes[nd.arg0].op == irSelect &&
				len(f.nodes) < railIRMaxNodes-32 {
				savedLen := len(f.nodes)
				extra = extra[:0]
				if res, ok := extractBit31(nd.arg0, 4); ok {
					if !modifiedBlk {
						out = make([]uint16, 0, len(b.nodes)+len(extra)+4)
						out = append(out, b.nodes[:idx]...)
						modifiedBlk = true
					}
					out = append(out, extra...)
					nd = &f.nodes[nid]
					nd.op = irCopy
					nd.arg0 = res
					nd.arg1 = railIRNoVal
					nd.arg2 = railIRNoVal
					nd.sub = 0
					out = append(out, nid)
					changed = true
					continue
				}
				f.nodes = f.nodes[:savedLen]
			}
			if modifiedBlk {
				out = append(out, nid)
			}
		}
		if modifiedBlk {
			b.nodes = out
		}
	}
	return changed
}

// peepholePow2RemZeroTest rewrites zero/non-zero tests of signed remainder by a
// positive power of two (`rem_s(x, 2^k) == 0`, `!= 0`, `eqz`, `select` cond, or
// `irTermBranch` cond) into `(x & (2^k - 1))`, which is bit-exact for ALL signed
// integers (positive, negative, and INT_MIN) and eliminates 4-6 shift/add/sub insns.
func (f *irFunc) peepholePow2RemZeroTest() bool {
	nNodes := len(f.nodes)
	if nNodes < 4 || nNodes >= railIRMaxNodes-64 {
		return false
	}
	pow2RemMask := func(v uint16) (x uint16, mask uint64, is64 bool, ok bool) {
		for hops := 0; hops < 4 && v != railIRNoVal && int(v) < len(f.nodes); hops++ {
			nd := &f.nodes[v]
			if nd.dead {
				return 0, 0, false, false
			}
			if nd.op == irCopy && nd.arg0 != railIRNoVal {
				v = nd.arg0
				continue
			}
			if nd.op == irI32RemS && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
				d := int32(f.nodes[nd.arg1].imm64)
				if d >= 2 && (d&(d-1)) == 0 {
					return nd.arg0, uint64(uint32(d - 1)), false, true
				}
			} else if nd.op == irI64RemS && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI64 {
				d := int64(f.nodes[nd.arg1].imm64)
				if d >= 2 && (d&(d-1)) == 0 {
					return nd.arg0, uint64(d - 1), true, true
				}
			}
			return 0, 0, false, false
		}
		return 0, 0, false, false
	}
	isZeroConst := func(v uint16, is64 bool) bool {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return false
		}
		nd := &f.nodes[v]
		if is64 {
			return nd.op == irConstI64 && nd.imm64 == 0
		}
		return nd.op == irConstI32 && uint32(nd.imm64) == 0
	}

	changed := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		var out []uint16
		modifiedBlk := false
		emitMask := func(idx int, x uint16, mask uint64, is64 bool) uint16 {
			if !modifiedBlk {
				out = make([]uint16, 0, len(b.nodes)+8)
				out = append(out, b.nodes[:idx]...)
				modifiedBlk = true
			}
			cOp, andOp, typ := irConstI32, irI32And, mtI32
			if is64 {
				cOp, andOp, typ = irConstI64, irI64And, mtI64
			}
			cID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: cOp, typ: typ, imm64: mask, block: bid,
				physReg: regNone, homeSlot: railIRNoSlot, remat: true,
			})
			aID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: andOp, typ: typ, arg0: x, arg1: cID, block: bid,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			out = append(out, cID, aID)
			changed = true
			return aID
		}
		for idx, nid := range b.nodes {
			nd := &f.nodes[nid]
			if !nd.dead && len(f.nodes) < railIRMaxNodes-8 {
				switch nd.op {
				case irI32Eqz, irI64Eqz:
					if x, mask, is64, ok := pow2RemMask(nd.arg0); ok && is64 == (nd.op == irI64Eqz) {
						aID := emitMask(idx, x, mask, is64)
						f.nodes[nid].arg0 = aID
					}
				case irI32Eq, irI32Ne, irI64Eq, irI64Ne:
					want64 := nd.op == irI64Eq || nd.op == irI64Ne
					if isZeroConst(nd.arg1, want64) {
						if x, mask, is64, ok := pow2RemMask(nd.arg0); ok && is64 == want64 {
							aID := emitMask(idx, x, mask, is64)
							f.nodes[nid].arg0 = aID
						}
					} else if isZeroConst(nd.arg0, want64) {
						if x, mask, is64, ok := pow2RemMask(nd.arg1); ok && is64 == want64 {
							aID := emitMask(idx, x, mask, is64)
							f.nodes[nid].arg1 = aID
						}
					} else {
						// Exact signed power-of-2 remainder equality for positive c in [1, 2^k - 1]:
						//   (x %s 2^k) == c  <==>  (x & (signBit | (2^k - 1))) == c
						// Holds for all signed integers including negative values and INT_MIN.
						tryPosRemEq := func(remArg, constArg uint16) (uint16, bool) {
							if constArg == railIRNoVal || int(constArg) >= len(f.nodes) {
								return 0, false
							}
							cn := &f.nodes[constArg]
							var cVal uint64
							if want64 {
								if cn.op != irConstI64 || int64(cn.imm64) <= 0 {
									return 0, false
								}
								cVal = cn.imm64
							} else {
								if cn.op != irConstI32 || int32(cn.imm64) <= 0 {
									return 0, false
								}
								cVal = uint64(uint32(cn.imm64))
							}
							if x, mask, is64, ok := pow2RemMask(remArg); ok && is64 == want64 && cVal <= mask {
								signMask := mask | (uint64(1) << 31)
								if is64 {
									signMask = mask | (uint64(1) << 63)
								}
								return emitMask(idx, x, signMask, is64), true
							}
							return 0, false
						}
						if aID, ok := tryPosRemEq(nd.arg0, nd.arg1); ok {
							f.nodes[nid].arg0 = aID
						} else if aID, ok := tryPosRemEq(nd.arg1, nd.arg0); ok {
							f.nodes[nid].arg1 = aID
						}
					}
				case irSelect:
					if x, mask, is64, ok := pow2RemMask(nd.arg2); ok && !is64 {
						aID := emitMask(idx, x, mask, false)
						f.nodes[nid].arg2 = aID
					}
				}
			}
			if modifiedBlk {
				out = append(out, nid)
			}
		}
		if b.term == irTermBranch && b.termCond != railIRNoVal && len(f.nodes) < railIRMaxNodes-8 {
			if x, mask, is64, ok := pow2RemMask(b.termCond); ok && !is64 {
				aID := emitMask(len(b.nodes), x, mask, false)
				b.termCond = aID
			}
		}
		if modifiedBlk {
			b.nodes = out
		}
	}
	return changed
}

// peepholeSignedMulOverflowCheck rewrites the standard signed multiply-overflow
// check idiom:
//   p = mul(a, b); q = div_s(p, a); eq/ne(q, b)
// (where q has sole use in the comparison) into irI64MulDivCheck / irI32MulDivCheck
// placed in-situ at q's exact program point, preserving exact Wasm trap semantics
// (divide-by-zero on a==0, integer overflow on a==-1 && b==INT_MIN) while replacing
// the 35-50 cycle hardware IDIV with a 3-cycle 1-op IMUL OF check.
func (f *irFunc) peepholeSignedMulOverflowCheck() bool {
	nNodes := len(f.nodes)
	if nNodes < 4 {
		return false
	}
	resolveCopy := func(v uint16) uint16 {
		for hops := 0; hops < 8 && v != railIRNoVal && int(v) < nNodes; hops++ {
			nd := &f.nodes[v]
			if nd.op != irCopy || nd.arg0 == railIRNoVal {
				break
			}
			v = nd.arg0
		}
		return v
	}
	hasCand := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irI64DivS && nd.op != irI32DivS) || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
				continue
			}
			mID := resolveCopy(nd.arg0)
			if mID == railIRNoVal || int(mID) >= nNodes {
				continue
			}
			wantMul := irI64Mul
			if nd.op == irI32DivS {
				wantMul = irI32Mul
			}
			if f.nodes[mID].op == wantMul {
				hasCand = true
				break
			}
		}
		if hasCand {
			break
		}
	}
	if !hasCand {
		return false
	}

	useCount := make([]uint16, nNodes)
	soleUser := make([]uint16, nNodes)
	for i := range soleUser {
		soleUser[i] = railIRNoVal
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, pid := range b.phis {
			if f.nodes[pid].dead {
				continue
			}
			p := &f.phis[f.nodes[pid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				v := f.phiInputs[p.inStart+uint32(k)].val
				if v != railIRNoVal && int(v) < nNodes {
					useCount[v]++
					soleUser[v] = railIRNoVal
				}
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			args, n, extra := f.nodeArgs(nd)
			for i := 0; i < n; i++ {
				v := args[i]
				if v != railIRNoVal && int(v) < nNodes {
					if useCount[v] == 0 {
						soleUser[v] = nid
					} else {
						soleUser[v] = railIRNoVal
					}
					useCount[v]++
				}
			}
			for _, v := range extra {
				if v != railIRNoVal && int(v) < nNodes {
					useCount[v]++
					soleUser[v] = railIRNoVal
				}
			}
		}
		if b.termCond != railIRNoVal && int(b.termCond) < nNodes {
			useCount[b.termCond]++
			soleUser[b.termCond] = railIRNoVal
		}
	}

	isNonZeroGuarded := func(blkID uint16, divisor uint16, is64 bool) bool {
		dn := &f.nodes[divisor]
		if is64 && dn.op == irConstI64 {
			return dn.imm64 != 0
		}
		if !is64 && dn.op == irConstI32 {
			return uint32(dn.imm64) != 0
		}
		blk := &f.blocks[blkID]
		if len(blk.preds) != 1 {
			return false
		}
		pb := &f.blocks[blk.preds[0]]
		if pb.term != irTermBranch || pb.termCond == railIRNoVal || pb.succ0 == pb.succ1 {
			return false
		}
		cid := resolveCopy(pb.termCond)
		if cid == railIRNoVal || int(cid) >= nNodes {
			return false
		}
		cnd := &f.nodes[cid]
		isZeroConst := func(v uint16) bool {
			v = resolveCopy(v)
			if v == railIRNoVal || int(v) >= nNodes {
				return false
			}
			vn := &f.nodes[v]
			if is64 {
				return vn.op == irConstI64 && vn.imm64 == 0
			}
			return vn.op == irConstI32 && uint32(vn.imm64) == 0
		}
		if pb.succ0 == blkID {
			if !is64 && cid == divisor {
				return true
			}
			if (is64 && cnd.op == irI64Ne) || (!is64 && cnd.op == irI32Ne) {
				if (resolveCopy(cnd.arg0) == divisor && isZeroConst(cnd.arg1)) ||
					(resolveCopy(cnd.arg1) == divisor && isZeroConst(cnd.arg0)) {
					return true
				}
			}
		} else if pb.succ1 == blkID {
			if ((is64 && cnd.op == irI64Eqz) || (!is64 && cnd.op == irI32Eqz)) && resolveCopy(cnd.arg0) == divisor {
				return true
			}
			if (is64 && cnd.op == irI64Eq) || (!is64 && cnd.op == irI32Eq) {
				if (resolveCopy(cnd.arg0) == divisor && isZeroConst(cnd.arg1)) ||
					(resolveCopy(cnd.arg1) == divisor && isZeroConst(cnd.arg0)) {
					return true
				}
			}
		}
		return false
	}

	var remaps [][2]uint16
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irI64DivS && nd.op != irI32DivS) {
				continue
			}
			if useCount[nid] != 1 {
				continue
			}
			cmpID := soleUser[nid]
			if cmpID == railIRNoVal || int(cmpID) >= nNodes {
				continue
			}
			cmpNd := &f.nodes[cmpID]
			if cmpNd.dead {
				continue
			}
			is64 := nd.op == irI64DivS
			var inv uint8
			if is64 {
				if cmpNd.op == irI64Eq {
					inv = 0
				} else if cmpNd.op == irI64Ne {
					inv = 1
				} else {
					continue
				}
			} else {
				if cmpNd.op == irI32Eq {
					inv = 0
				} else if cmpNd.op == irI32Ne {
					inv = 1
				} else {
					continue
				}
			}
			mulID := resolveCopy(nd.arg0)
			divisor := resolveCopy(nd.arg1)
			if mulID == railIRNoVal || divisor == railIRNoVal || int(mulID) >= nNodes || int(divisor) >= nNodes {
				continue
			}
			mulNd := &f.nodes[mulID]
			if (is64 && mulNd.op != irI64Mul) || (!is64 && mulNd.op != irI32Mul) {
				continue
			}
			m0 := resolveCopy(mulNd.arg0)
			m1 := resolveCopy(mulNd.arg1)
			var other uint16
			if m0 == divisor {
				other = m1
			} else if m1 == divisor {
				other = m0
			} else {
				continue
			}
			if other == railIRNoVal || int(other) >= nNodes {
				continue
			}
			var cmpOther uint16
			if cmpNd.arg0 == nid {
				cmpOther = resolveCopy(cmpNd.arg1)
			} else if cmpNd.arg1 == nid {
				cmpOther = resolveCopy(cmpNd.arg0)
			} else {
				continue
			}
			sameOther := cmpOther == other
			if !sameOther && cmpOther != railIRNoVal && int(cmpOther) < nNodes {
				on, cn := &f.nodes[other], &f.nodes[cmpOther]
				if is64 && on.op == irConstI64 && cn.op == irConstI64 && on.imm64 == cn.imm64 {
					sameOther = true
				} else if !is64 && on.op == irConstI32 && cn.op == irConstI32 && uint32(on.imm64) == uint32(cn.imm64) {
					sameOther = true
				}
			}
			if !sameOther {
				continue
			}
			nonZero := (nd.sub&1 != 0) || isNonZeroGuarded(bid, divisor, is64)
			if is64 && nonZero && f.nodes[divisor].op == irI64ExtendI32S && f.nodes[other].op == irI64ExtendI32S {
				nd.op = irConstI32
				nd.typ = mtI32
				nd.arg0 = railIRNoVal
				nd.arg1 = railIRNoVal
				nd.arg2 = railIRNoVal
				nd.sub = 0
				nd.imm64 = uint64(1 ^ inv)
				nd.remat = true
			} else {
				if is64 {
					nd.op = irI64MulDivCheck
				} else {
					nd.op = irI32MulDivCheck
				}
				nd.typ = mtI32
				nd.arg0 = divisor
				nd.arg1 = other
				nd.arg2 = railIRNoVal
				nd.sub = inv
				if nonZero {
					nd.sub |= 2
				}
			}
			cmpNd.dead = true
			remaps = append(remaps, [2]uint16{cmpID, nid})
		}
	}
	if len(remaps) == 0 {
		return false
	}
	remapVal := func(v uint16) uint16 {
		for _, pair := range remaps {
			if v == pair[0] {
				return pair[1]
			}
		}
		return v
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, pid := range b.phis {
			if f.nodes[pid].dead {
				continue
			}
			p := &f.phis[f.nodes[pid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				in := &f.phiInputs[p.inStart+uint32(k)]
				in.val = remapVal(in.val)
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			f.remapNodeArgs(nd, remapVal)
		}
		if b.termCond != railIRNoVal {
			b.termCond = remapVal(b.termCond)
		}
	}
	return true
}

// foldDivRemPairs deduplicates constant div+rem pairs sharing the same dividend
// and constant divisor within a basic block, rewriting `rem(x, c)` to
// `x - (q << k)` (for positive power-of-2 c) or `x - q * c` using the
// already-computed quotient `q = div(x, c)`.
func (f *irFunc) foldDivRemPairs() bool {
	if len(f.nodes) < 4 || len(f.nodes) >= railIRMaxNodes-32 {
		return false
	}
	type pairKey struct {
		group   uint8 // 0=i32S, 1=i32U, 2=i64S, 3=i64U
		isConst bool
		x       uint16
		c       uint64
	}
	classify := func(nd *irNode) (key pairKey, isRem bool, is64 bool, ok bool) {
		if nd.dead || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
			return pairKey{}, false, false, false
		}
		switch nd.op {
		case irI32DivS, irI32RemS:
			cNd := &f.nodes[nd.arg1]
			if cNd.op != irConstI32 {
				return pairKey{0, false, nd.arg0, uint64(nd.arg1)}, nd.op == irI32RemS, false, true
			}
			sc := int32(cNd.imm64)
			if sc == 0 || sc == 1 || sc == -1 || sc == -0x80000000 {
				return pairKey{}, false, false, false
			}
			return pairKey{0, true, nd.arg0, uint64(uint32(sc))}, nd.op == irI32RemS, false, true
		case irI32DivU, irI32RemU:
			cNd := &f.nodes[nd.arg1]
			if cNd.op != irConstI32 {
				return pairKey{1, false, nd.arg0, uint64(nd.arg1)}, nd.op == irI32RemU, false, true
			}
			uc := uint32(cNd.imm64)
			if uc < 2 {
				return pairKey{}, false, false, false
			}
			return pairKey{1, true, nd.arg0, uint64(uc)}, nd.op == irI32RemU, false, true
		case irI64DivS, irI64RemS:
			cNd := &f.nodes[nd.arg1]
			if cNd.op != irConstI64 {
				return pairKey{2, false, nd.arg0, uint64(nd.arg1)}, nd.op == irI64RemS, true, true
			}
			sc := int64(cNd.imm64)
			if sc == 0 || sc == 1 || sc == -1 || sc == -0x8000000000000000 {
				return pairKey{}, false, false, false
			}
			return pairKey{2, true, nd.arg0, uint64(sc)}, nd.op == irI64RemS, true, true
		case irI64DivU, irI64RemU:
			cNd := &f.nodes[nd.arg1]
			if cNd.op != irConstI64 {
				return pairKey{3, false, nd.arg0, uint64(nd.arg1)}, nd.op == irI64RemU, true, true
			}
			if cNd.imm64 < 2 {
				return pairKey{}, false, false, false
			}
			return pairKey{3, true, nd.arg0, cNd.imm64}, nd.op == irI64RemU, true, true
		default:
			return pairKey{}, false, false, false
		}
	}

	rewriteRem := func(bid uint16, nid uint16, qID uint16, key pairKey, is64 bool, out []uint16) []uint16 {
		nd := &f.nodes[nid]
		x := nd.arg0
		cArg := nd.arg1
		var prodID uint16
		// Positive power-of-2 divisor: use shift instead of IMUL.
		isPosPow2 := false
		var sh uint64
		if key.isConst && !is64 {
			if key.group == 1 || int32(key.c) > 0 {
				uc := uint32(key.c)
				if uc&(uc-1) == 0 {
					isPosPow2 = true
					sh = uint64(bits.TrailingZeros32(uc))
				}
			}
		} else if key.isConst {
			if key.group == 3 || int64(key.c) > 0 {
				if key.c&(key.c-1) == 0 {
					isPosPow2 = true
					sh = uint64(bits.TrailingZeros64(key.c))
				}
			}
		}
		if isPosPow2 {
			shConst := uint16(len(f.nodes))
			cop, typ, shOp := irConstI32, mtI32, irI32Shl
			if is64 {
				cop, typ, shOp = irConstI64, mtI64, irI64Shl
			}
			f.nodes = append(f.nodes, irNode{
				op: cop, typ: typ, imm64: sh, block: bid,
				physReg: regNone, homeSlot: railIRNoSlot, remat: true,
			})
			prodID = uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: shOp, typ: typ, arg0: qID, arg1: shConst, block: bid,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			out = append(out, shConst, prodID)
		} else {
			typ, mulOp := mtI32, irI32Mul
			if is64 {
				typ, mulOp = mtI64, irI64Mul
			}
			prodID = uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: mulOp, typ: typ, arg0: qID, arg1: cArg, block: bid,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			out = append(out, prodID)
		}
		nd = &f.nodes[nid]
		if is64 {
			nd.op = irI64Sub
		} else {
			nd.op = irI32Sub
		}
		nd.arg0 = x
		nd.arg1 = prodID
		return append(out, nid)
	}

	changed := false
	hasAnyDiv := false
	hasAnyUnfoldedRem := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if len(b.nodes) == 0 {
			continue
		}
		divRemCount := 0
		for _, nid := range b.nodes {
			if _, isRem, _, ok := classify(&f.nodes[nid]); ok {
				if isRem {
					hasAnyUnfoldedRem = true
				} else {
					hasAnyDiv = true
				}
				divRemCount++
			}
		}
		if divRemCount < 2 {
			continue
		}
		divOf := make(map[pairKey]uint16, 4)
		for _, nid := range b.nodes {
			if key, isRem, _, ok := classify(&f.nodes[nid]); ok && !isRem {
				if _, exists := divOf[key]; !exists {
					divOf[key] = nid
				}
			}
		}
		if len(divOf) == 0 {
			continue
		}
		qMap := make(map[pairKey]uint16, 4)
		var hoistedDiv map[uint16]bool
		var newNodes []uint16
		for i, nid := range b.nodes {
			if hoistedDiv != nil && hoistedDiv[nid] {
				continue
			}
			nd := &f.nodes[nid]
			key, isRem, is64, ok := classify(nd)
			if !ok {
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			if !isRem {
				if _, exists := qMap[key]; !exists {
					qMap[key] = nid
				}
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			qID, haveQ := qMap[key]
			if !haveQ {
				if divID, ok := divOf[key]; ok && (key.isConst || key.group == 1 || key.group == 3) && len(f.nodes) < railIRMaxNodes-16 {
					if newNodes == nil {
						newNodes = make([]uint16, 0, len(b.nodes)+8)
						newNodes = append(newNodes, b.nodes[:i]...)
					}
					if key.isConst {
						f.nodes[divID].arg1 = nd.arg1
					}
					newNodes = append(newNodes, divID)
					qMap[key] = divID
					if hoistedDiv == nil {
						hoistedDiv = make(map[uint16]bool, 4)
					}
					hoistedDiv[divID] = true
					qID, haveQ = divID, true
				}
			}
			if !haveQ || len(f.nodes) >= railIRMaxNodes-16 {
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			if newNodes == nil {
				newNodes = make([]uint16, 0, len(b.nodes)+8)
				newNodes = append(newNodes, b.nodes[:i]...)
			}
			newNodes = rewriteRem(bid, nid, qID, key, is64, newNodes)
			changed = true
		}
		if newNodes != nil {
			b.nodes = newNodes
		}
	}

	// Cross-block dominated div+rem folding: if q = div(x, y) dominates rem(x, y),
	// rewrite rem(x, y) -> sub(x, mul(q, y)).
	if hasAnyDiv && hasAnyUnfoldedRem && len(f.rpo) > 1 && len(f.nodes) < railIRMaxNodes-16 {
		nBlks := len(f.blocks)
		rpoIdx := make([]int, nBlks)
		for i := range rpoIdx {
			rpoIdx[i] = -1
		}
		for ri, bid := range f.rpo {
			rpoIdx[bid] = ri
		}
		idom := make([]int, nBlks)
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
		domChanged := true
		for domChanged {
			domChanged = false
			for ri := 1; ri < len(f.rpo); ri++ {
				bid := f.rpo[ri]
				newIdom := -1
				for _, p := range f.blocks[bid].preds {
					pri := rpoIdx[p]
					if pri < 0 || idom[p] < 0 {
						continue
					}
					if newIdom < 0 {
						newIdom = pri
					} else {
						newIdom = intersect(pri, newIdom)
					}
				}
				if newIdom >= 0 && idom[bid] != newIdom {
					idom[bid] = newIdom
					domChanged = true
				}
			}
		}
		domChildren := make([][]uint16, nBlks)
		for ri := 1; ri < len(f.rpo); ri++ {
			bid := f.rpo[ri]
			if idom[bid] >= 0 {
				parent := f.rpo[idom[bid]]
				domChildren[parent] = append(domChildren[parent], bid)
			}
		}
		domDiv := make(map[pairKey]uint16, 8)
		var dfs func(bid uint16)
		dfs = func(bid uint16) {
			b := &f.blocks[bid]
			var added []pairKey
			// Recognize -1-guarded signed division merge Phis:
			// `q = Phi(div_s(x, y) [when y != -1], 0 - x [when y == -1])`.
			// On all paths y != 0 and x - q*y == x % y (even for INT_MIN % -1 == 0).
			if len(b.phis) > 0 && len(b.preds) == 2 {
				p0, p1 := b.preds[0], b.preds[1]
				if len(f.blocks[p0].preds) == 1 && len(f.blocks[p1].preds) == 1 && f.blocks[p0].preds[0] == f.blocks[p1].preds[0] {
					brBlk := &f.blocks[f.blocks[p0].preds[0]]
					if brBlk.term == irTermBranch && brBlk.termCond != railIRNoVal && int(brBlk.termCond) < len(f.nodes) {
						cn := &f.nodes[brBlk.termCond]
						var cmpY uint16 = railIRNoVal
						var eqPred uint16 = railIRNoBlock
						var cmpIs64 bool
						if !cn.dead && (cn.op == irI32Eq || cn.op == irI32Ne || cn.op == irI64Eq || cn.op == irI64Ne) &&
							cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
							is64 := cn.op == irI64Eq || cn.op == irI64Ne
							isEq := cn.op == irI32Eq || cn.op == irI64Eq
							isNeg1 := func(id uint16) bool {
								n := &f.nodes[id]
								if is64 {
									return n.op == irConstI64 && int64(n.imm64) == -1
								}
								return n.op == irConstI32 && int32(n.imm64) == -1
							}
							if isNeg1(cn.arg1) {
								cmpY, cmpIs64 = cn.arg0, is64
							} else if isNeg1(cn.arg0) {
								cmpY, cmpIs64 = cn.arg1, is64
							}
							if cmpY != railIRNoVal {
								if isEq {
									eqPred = brBlk.succ0
								} else {
									eqPred = brBlk.succ1
								}
							}
						}
						if cmpY != railIRNoVal && (eqPred == p0 || eqPred == p1) {
							for _, pnid := range b.phis {
								pnd := &f.nodes[pnid]
								if pnd.dead || pnd.op != irPhi {
									continue
								}
								pd := &f.phis[pnd.arg0]
								if pd.inCount != 2 {
									continue
								}
								var eqVal, neVal uint16 = railIRNoVal, railIRNoVal
								for k := uint16(0); k < 2; k++ {
									inp := f.phiInputs[pd.inStart+uint32(k)]
									if inp.pred == eqPred {
										eqVal = inp.val
									} else {
										neVal = inp.val
									}
								}
								if eqVal == railIRNoVal || neVal == railIRNoVal || int(eqVal) >= len(f.nodes) || int(neVal) >= len(f.nodes) {
									continue
								}
								dNd := &f.nodes[neVal]
								negNd := &f.nodes[eqVal]
								wantDivOp, wantSubOp, wantConstOp, grp := irI32DivS, irI32Sub, irConstI32, uint8(0)
								if cmpIs64 {
									wantDivOp, wantSubOp, wantConstOp, grp = irI64DivS, irI64Sub, irConstI64, 2
								}
								if !dNd.dead && dNd.op == wantDivOp && dNd.arg1 == cmpY &&
									!negNd.dead && negNd.op == wantSubOp && negNd.arg1 == dNd.arg0 &&
									negNd.arg0 != railIRNoVal && f.nodes[negNd.arg0].op == wantConstOp && f.nodes[negNd.arg0].imm64 == 0 {
									key := pairKey{grp, false, dNd.arg0, uint64(cmpY)}
									if _, exists := domDiv[key]; !exists {
										domDiv[key] = pnid
										added = append(added, key)
									}
								}
							}
						}
					}
				}
			}
			var newNodes []uint16
			for i, nid := range b.nodes {
				nd := &f.nodes[nid]
				key, isRem, is64, ok := classify(nd)
				if !ok {
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					continue
				}
				if !isRem {
					if _, exists := domDiv[key]; !exists {
						domDiv[key] = nid
						added = append(added, key)
					}
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					continue
				}
				if qID, haveQ := domDiv[key]; haveQ && len(f.nodes) < railIRMaxNodes-16 {
					if newNodes == nil {
						newNodes = make([]uint16, 0, len(b.nodes)+8)
						newNodes = append(newNodes, b.nodes[:i]...)
					}
					newNodes = rewriteRem(bid, nid, qID, key, is64, newNodes)
					changed = true
				} else if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
			}
			if newNodes != nil {
				b.nodes = newNodes
			}
			for _, child := range domChildren[bid] {
				dfs(child)
			}
			for _, k := range added {
				delete(domDiv, k)
			}
		}
		dfs(f.rpo[0])
	}
	return changed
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

// dupTinyLoopLatches duplicates a tiny pure loop latch block (e.g., i++; br_if hdr)
// into a jumping predecessor inside the loop, eliminating an unconditional jump per
// iteration on hot paths of loops with an internal if/else diamond.
func (f *irFunc) dupTinyLoopLatches() {
	if len(f.blocks) < 4 || len(f.rpo) < 4 {
		return
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	nBlocks := len(f.blocks)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}
	var outUses irOutUseIndex
	outUsesBuilt := false
	useBlkEpoch := irArenaMake[uint32](f.tmpArena, nBlocks)
	var curUseEp uint32
	candBlks := irArenaCap[uint16](f.tmpArena, 16)

	changed := false
	for _, latchID := range f.rpo {
		latch := &f.blocks[latchID]
		if latch.term != irTermBranch || latch.succ0 == latch.succ1 ||
			latch.succ0 == railIRNoBlock || latch.succ1 == railIRNoBlock ||
			len(latch.preds) != 2 {
			continue
		}
		var hdrID, exitID uint16 = railIRNoBlock, railIRNoBlock
		if f.blocks[latch.succ0].isLoopHdr && rpoIdx[latch.succ0] >= 0 && rpoIdx[latch.succ0] < rpoIdx[latchID] {
			hdrID, exitID = latch.succ0, latch.succ1
		} else if f.blocks[latch.succ1].isLoopHdr && rpoIdx[latch.succ1] >= 0 && rpoIdx[latch.succ1] < rpoIdx[latchID] {
			hdrID, exitID = latch.succ1, latch.succ0
		} else {
			continue
		}
		if hdrID == latchID || exitID == latchID || exitID == hdrID {
			continue
		}
		if len(f.blocks[hdrID].preds) != 2 || f.blocks[hdrID].loopDepth != latch.loopDepth {
			continue
		}
		if len(f.blocks[exitID].preds) != 1 || f.blocks[exitID].preds[0] != latchID {
			continue
		}
		var predJ uint16 = railIRNoBlock
		var predF uint16 = railIRNoBlock
		p0, p1 := latch.preds[0], latch.preds[1]
		if f.blocks[p0].term == irTermJump && f.blocks[p0].succ0 == latchID && rpoIdx[p0]+1 != rpoIdx[latchID] {
			predJ, predF = p0, p1
		} else if f.blocks[p1].term == irTermJump && f.blocks[p1].succ0 == latchID && rpoIdx[p1]+1 != rpoIdx[latchID] {
			predJ, predF = p1, p0
		} else {
			continue
		}
		if predJ == hdrID || predJ == latchID || predJ == exitID || rpoIdx[predJ] < rpoIdx[hdrID] ||
			f.blocks[predJ].loopDepth != latch.loopDepth || f.blocks[predF].loopDepth != latch.loopDepth {
			continue
		}

		liveCount := 0
		pureOK := true
		for _, nid := range latch.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op == irPhi {
				continue
			}
			if !nd.op.isPure() || nd.op == irParam {
				pureOK = false
				break
			}
			liveCount++
		}
		if !pureOK || liveCount == 0 || liveCount > 6 {
			continue
		}
		if len(f.nodes)+liveCount+len(latch.phis)+8 >= int(railIRNoVal) {
			continue
		}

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
		for _, pVal := range latch.phis {
			pNd := &f.nodes[pVal]
			if pNd.dead || pNd.op != irPhi {
				continue
			}
			pd := &f.phis[pNd.arg0]
			found := railIRNoVal
			for k := uint16(0); k < pd.inCount; k++ {
				inp := f.phiInputs[pd.inStart+uint32(k)]
				if inp.pred == predJ {
					found = inp.val
					break
				}
			}
			if found == railIRNoVal {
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

		pj := &f.blocks[predJ]
		for _, nid := range latch.nodes {
			nd := f.nodes[nid]
			if nd.dead || nd.op == irPhi {
				continue
			}
			nd.block = predJ
			f.remapNodeArgs(&nd, resolve)
			cloneID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, nd)
			pj.nodes = append(pj.nodes, cloneID)
			addClone(nid, cloneID)
		}
		pj.term = irTermBranch
		pj.termCond = resolve(latch.termCond)
		pj.succ0 = latch.succ0
		pj.succ1 = latch.succ1
		outUses.recordBlockUses(f, predJ)

		latch.preds = latch.preds[:1]
		latch.preds[0] = predF
		f.blocks[hdrID].preds = append(f.blocks[hdrID].preds, predJ)
		f.blocks[exitID].preds = append(f.blocks[exitID].preds, predJ)

		for _, pVal := range latch.phis {
			pNd := &f.nodes[pVal]
			if pNd.dead || pNd.op != irPhi {
				continue
			}
			pd := &f.phis[pNd.arg0]
			w := uint16(0)
			for k := uint16(0); k < pd.inCount; k++ {
				inp := f.phiInputs[pd.inStart+uint32(k)]
				if inp.pred != predJ {
					f.phiInputs[pd.inStart+uint32(w)] = inp
					w++
				}
			}
			pd.inCount = w
		}

		for _, pVal := range f.blocks[hdrID].phis {
			pNd := &f.nodes[pVal]
			if pNd.dead || pNd.op != irPhi {
				continue
			}
			pd := &f.phis[pNd.arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				inp := f.phiInputs[pd.inStart+uint32(k)]
				if inp.pred == latchID {
					nv := resolve(inp.val)
					f.appendPhiInputAlloc(pNd.arg0, predJ, nv)
					if nv != railIRNoVal && f.nodes[nv].block != hdrID {
						outUses.addExtra(nv, hdrID)
					}
					break
				}
			}
		}
		for _, pVal := range f.blocks[exitID].phis {
			pNd := &f.nodes[pVal]
			if pNd.dead || pNd.op != irPhi {
				continue
			}
			pd := &f.phis[pNd.arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				inp := f.phiInputs[pd.inStart+uint32(k)]
				if inp.pred == latchID {
					nv := resolve(inp.val)
					f.appendPhiInputAlloc(pNd.arg0, predJ, nv)
					if nv != railIRNoVal && f.nodes[nv].block != exitID {
						outUses.addExtra(nv, exitID)
					}
					break
				}
			}
		}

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
			for i := 1; i < len(candBlks); i++ {
				v := candBlks[i]
				j := i - 1
				for j >= 0 && candBlks[j] > v {
					candBlks[j+1] = candBlks[j]
					j--
				}
				candBlks[j+1] = v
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
				phiIdx := uint16(len(f.phis))
				inStart := uint32(len(f.phiInputs))
				f.phiInputs = append(f.phiInputs,
					irPhiInput{pred: latchID, val: v},
					irPhiInput{pred: predJ, val: resolve(v)},
				)
				epVal := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op:       irPhi,
					typ:      f.nodes[v].typ,
					arg0:     phiIdx,
					arg1:     railIRNoVal,
					arg2:     railIRNoVal,
					block:    exitID,
					physReg:  regNone,
					homeSlot: railIRNoSlot,
				})
				f.phis = append(f.phis, irPhiDesc{
					valID:   epVal,
					local:   0xFFFF,
					typ:     f.nodes[v].typ,
					block:   exitID,
					inStart: inStart,
					inCount: 2,
					inCap:   2,
				})
				f.blocks[exitID].phis = append(f.blocks[exitID].phis, epVal)
				exitPhiFor[v] = epVal
				outUses.addExtra(epVal, curBid)
				return epVal
			}
			for _, bid := range candBlks {
				curBid = bid
				b := &f.blocks[bid]
				if b.termCond != railIRNoVal {
					b.termCond = getExitPhi(b.termCond)
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if !nd.dead && nd.op != irPhi {
						f.remapNodeArgs(nd, getExitPhi)
					}
				}
				if bid != hdrID && bid != exitID {
					for _, pVal := range b.phis {
						pNd := &f.nodes[pVal]
						if pNd.dead || pNd.op != irPhi {
							continue
						}
						pd := &f.phis[pNd.arg0]
						for k := uint16(0); k < pd.inCount; k++ {
							inp := &f.phiInputs[pd.inStart+uint32(k)]
							if inp.val != railIRNoVal {
								inp.val = getExitPhi(inp.val)
							}
						}
					}
				}
			}
		}

		changed = true
	}
	if changed {
		f.computeRPO()
	}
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

// foldCompoundLoopBounds simplifies loop-bound conjunctions/disjunctions on the
// same value against two loop-invariant bounds by hoisting a single min/max
// bound to the loop preheader:
//
//	and(x <=s inv1, x <=s inv2) -> x <=s min_s(inv1, inv2)
//	and(x <s  inv1, x <s  inv2) -> x <s  min_s(inv1, inv2)
//	or (x >s  inv1, x >s  inv2) -> x >s  min_s(inv1, inv2)
//
// (and >=, >, unsigned variants, plus mixed </<= when one bound is constant).
// Bit-exact for all i32 inputs with zero overflow edge cases; turns 7-insn
// compound loop-exit checks into a single CMP+Jcc and unlocks BCE/unroll/SIMD.
func (f *irFunc) foldCompoundLoopBounds() bool {
	if !f.hasAnyLoop || len(f.nodes) == 0 || len(f.nodes) >= railIRMaxNodes-32 {
		return false
	}
	cMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(cMark)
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

	appendToPre := func(preID, nid uint16) {
		pb := &f.blocks[preID]
		if pb.term == irTermBranch && pb.termCond != railIRNoVal && len(pb.nodes) > 0 && pb.nodes[len(pb.nodes)-1] == pb.termCond {
			nd := &f.nodes[nid]
			if nd.arg0 != pb.termCond && nd.arg1 != pb.termCond && nd.arg2 != pb.termCond {
				last := pb.nodes[len(pb.nodes)-1]
				pb.nodes[len(pb.nodes)-1] = nid
				pb.nodes = append(pb.nodes, last)
				return
			}
		}
		pb.nodes = append(pb.nodes, nid)
	}

	type hoistKey struct {
		pre uint16
		op  irOp
		a   uint16
		b   uint16
	}
	var hoisted map[hoistKey]uint16
	changed := false

	for _, bid := range f.rpo {
		preID := preOfBlk[bid]
		if preID == railIRNoBlock || f.blocks[preID].term != irTermJump {
			continue
		}
		bDepth := preDepth[bid]
		preRPO := rpoIdx[preID]
		isInv := func(v uint16) bool {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return false
			}
			vn := &f.nodes[v]
			if vn.dead {
				return false
			}
			if vn.op == irConstI32 {
				return true
			}
			vb := vn.block
			return int(vb) < nBlks && rpoIdx[vb] >= 0 && rpoIdx[vb] <= preRPO && f.blocks[vb].loopDepth < bDepth
		}
		extractCmp := func(cid uint16) (x uint16, op irOp, bnd uint16, ok bool) {
			if cid == railIRNoVal || int(cid) >= len(f.nodes) {
				return 0, irNop, 0, false
			}
			cn := &f.nodes[cid]
			if cn.dead || cn.arg0 == railIRNoVal || cn.arg1 == railIRNoVal {
				return 0, irNop, 0, false
			}
			switch cn.op {
			case irI32LtS, irI32LeS, irI32GtS, irI32GeS, irI32LtU, irI32LeU, irI32GtU, irI32GeU:
			default:
				return 0, irNop, 0, false
			}
			inv0, inv1 := isInv(cn.arg0), isInv(cn.arg1)
			if inv1 && !inv0 {
				return cn.arg0, cn.op, cn.arg1, true
			}
			if inv0 && !inv1 {
				return cn.arg1, swapIntCmpOp(cn.op), cn.arg0, true
			}
			return 0, irNop, 0, false
		}
		cloneConstInPre := func(v uint16) uint16 {
			vn := &f.nodes[v]
			if vn.op != irConstI32 || (int(vn.block) < nBlks && rpoIdx[vn.block] >= 0 && rpoIdx[vn.block] <= preRPO) {
				return v
			}
			cid := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irConstI32, typ: mtI32, imm64: vn.imm64,
				arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
				block: preID, physReg: regNone, homeSlot: railIRNoSlot, remat: true,
			})
			appendToPre(preID, cid)
			return cid
		}
		b := &f.blocks[bid]
		for _, nid := range b.nodes {
			if len(f.nodes) >= railIRMaxNodes-16 {
				break
			}
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			var c0, c1 uint16 = railIRNoVal, railIRNoVal
			isAnd := false
			if nd.op == irI32And && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
				c0, c1, isAnd = nd.arg0, nd.arg1, true
			} else if nd.op == irI32Or && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
				c0, c1, isAnd = nd.arg0, nd.arg1, false
			} else if nd.op == irSelect && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && nd.arg2 != railIRNoVal &&
				f.nodes[nd.arg1].op == irConstI32 && uint32(f.nodes[nd.arg1].imm64) == 0 {
				c0, c1, isAnd = nd.arg0, nd.arg2, true
			} else {
				continue
			}
			x0, op0, b0, ok0 := extractCmp(c0)
			if !ok0 {
				continue
			}
			x1, op1, b1, ok1 := extractCmp(c1)
			if !ok1 || x0 != x1 {
				continue
			}
			// Normalize mixed </<= or >/>= when one bound is a non-extreme constant.
			adjConst := func(op irOp, bnd uint16, targetOp irOp) (uint16, bool) {
				bn := &f.nodes[bnd]
				if bn.op != irConstI32 {
					return railIRNoVal, false
				}
				sc := int32(bn.imm64)
				uc := uint32(bn.imm64)
				var newVal uint64
				switch {
				case op == irI32LeS && targetOp == irI32LtS && sc < 0x7fffffff:
					newVal = uint64(uint32(sc + 1))
				case op == irI32LtS && targetOp == irI32LeS && sc > -0x80000000:
					newVal = uint64(uint32(sc - 1))
				case op == irI32GeS && targetOp == irI32GtS && sc > -0x80000000:
					newVal = uint64(uint32(sc - 1))
				case op == irI32GtS && targetOp == irI32GeS && sc < 0x7fffffff:
					newVal = uint64(uint32(sc + 1))
				case op == irI32LeU && targetOp == irI32LtU && uc < 0xffffffff:
					newVal = uint64(uc + 1)
				case op == irI32LtU && targetOp == irI32LeU && uc > 0:
					newVal = uint64(uc - 1)
				case op == irI32GeU && targetOp == irI32GtU && uc > 0:
					newVal = uint64(uc - 1)
				case op == irI32GtU && targetOp == irI32GeU && uc < 0xffffffff:
					newVal = uint64(uc + 1)
				default:
					return railIRNoVal, false
				}
				cid := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irConstI32, typ: mtI32, imm64: newVal,
					arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
					block: preID, physReg: regNone, homeSlot: railIRNoSlot, remat: true,
				})
				appendToPre(preID, cid)
				return cid, true
			}
			if op0 != op1 {
				if nb0, okA := adjConst(op0, b0, op1); okA {
					op0, b0 = op1, nb0
				} else if nb1, okA := adjConst(op1, b1, op0); okA {
					op1, b1 = op0, nb1
				} else {
					continue
				}
			}
			// Determine whether combined bound is min or max (signed or unsigned).
			var selCmpOp irOp
			wantMin := false
			switch op0 {
			case irI32LtS, irI32LeS:
				wantMin = isAnd
				if wantMin {
					selCmpOp = irI32LtS
				} else {
					selCmpOp = irI32GtS
				}
			case irI32GtS, irI32GeS:
				wantMin = !isAnd
				if wantMin {
					selCmpOp = irI32LtS
				} else {
					selCmpOp = irI32GtS
				}
			case irI32LtU, irI32LeU:
				wantMin = isAnd
				if wantMin {
					selCmpOp = irI32LtU
				} else {
					selCmpOp = irI32GtU
				}
			case irI32GtU, irI32GeU:
				wantMin = !isAnd
				if wantMin {
					selCmpOp = irI32LtU
				} else {
					selCmpOp = irI32GtU
				}
			default:
				continue
			}
			b0 = cloneConstInPre(b0)
			b1 = cloneConstInPre(b1)
			var limID uint16
			if b0 == b1 {
				limID = b0
			} else if f.nodes[b0].op == irConstI32 && f.nodes[b1].op == irConstI32 {
				u0, u1 := uint32(f.nodes[b0].imm64), uint32(f.nodes[b1].imm64)
				pick0 := false
				switch selCmpOp {
				case irI32LtS:
					pick0 = int32(u0) < int32(u1)
				case irI32GtS:
					pick0 = int32(u0) > int32(u1)
				case irI32LtU:
					pick0 = u0 < u1
				case irI32GtU:
					pick0 = u0 > u1
				}
				if pick0 {
					limID = b0
				} else {
					limID = b1
				}
			} else {
				ka, kb := b0, b1
				if ka > kb {
					ka, kb = kb, ka
				}
				key := hoistKey{pre: preID, op: selCmpOp, a: ka, b: kb}
				var okH bool
				limID, okH = hoisted[key]
				if !okH {
					cmpID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: selCmpOp, typ: mtI32, arg0: ka, arg1: kb, arg2: railIRNoVal,
						block: preID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					appendToPre(preID, cmpID)
					limID = uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irSelect, typ: mtI32, arg0: ka, arg1: kb, arg2: cmpID,
						block: preID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					appendToPre(preID, limID)
					if hoisted == nil {
						hoisted = make(map[hoistKey]uint16, 4)
					}
					hoisted[key] = limID
				}
			}
			nd = &f.nodes[nid]
			nd.op = op0
			nd.arg0 = x0
			nd.arg1 = limID
			nd.arg2 = railIRNoVal
			changed = true
		}
	}
	return changed
}

// distributeLoopAddrShifts distributes constant shifts/power-of-two multiplies
// over additions/subtractions inside loops:
//
//	((inv + var) << k)  ->  (inv << k) + (var << k)   (k in 1..3)
//	((const + var) << k) -> (const << k) + (var << k)
//
// In Wasm 32-bit wrap-around arithmetic, (a +/- b) << k == (a << k) +/- (b << k)
// identically for all uint32 a, b. Hoisting (inv << k) into inv's defining block
// exposes scaled induction variables (var << k) to SIB addressing and AVX2 SIMD
// loop vectorization across all source languages.
func (f *irFunc) distributeLoopAddrShifts() bool {
	if !f.hasAnyLoop || len(f.nodes) == 0 {
		return false
	}
	type hoistKey struct {
		invID uint16
		shift uint32
	}
	hoisted := make(map[hoistKey]uint16, 8)
	anyChanged := false
	for pass := 0; pass < 3; pass++ {
		nNodes := len(f.nodes)
		uses := irArenaMake[int32](f.tmpArena, nNodes)
		addrUse := irArenaMake[bool](f.tmpArena, nNodes)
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
				isAddrOp := nd.op == irLoad || nd.op == irStore || nd.op == irI32Add || nd.op == irI32Sub
				args, nA, extra := f.nodeArgs(nd)
				for i := 0; i < nA; i++ {
					if args[i] != railIRNoVal && int(args[i]) < nNodes {
						uses[args[i]]++
						if isAddrOp && (nd.op != irStore || i == 0) {
							addrUse[args[i]] = true
						}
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

		passChanged := false
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			hdrOf := uint16(railIRNoBlock)
			if b.isLoopHdr {
				hdrOf = bid
			} else if b.succ0 != railIRNoBlock && f.blocks[b.succ0].isLoopHdr {
				hdrOf = b.succ0
			} else if b.succ1 != railIRNoBlock && f.blocks[b.succ1].isLoopHdr {
				hdrOf = b.succ1
			}
			if hdrOf == railIRNoBlock {
				continue
			}

			var newNodes []uint16
			var localShl map[hoistKey]uint16
			for idx, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.typ != mtI32 || !addrUse[nid] {
					if !nd.dead && nd.op == irI32Shl && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
						sh := uint32(f.nodes[nd.arg1].imm64) & 31
						if sh >= 1 && sh <= 3 {
							if localShl == nil {
								localShl = make(map[hoistKey]uint16, 4)
							}
							if _, exists := localShl[hoistKey{nd.arg0, sh}]; !exists {
								localShl[hoistKey{nd.arg0, sh}] = nid
							}
						}
					}
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					continue
				}
				var shift uint32
				var innerID uint16 = railIRNoVal
				if nd.op == irI32Shl && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
					sh := uint32(f.nodes[nd.arg1].imm64) & 31
					if sh >= 1 && sh <= 3 {
						shift = sh
						innerID = nd.arg0
					}
				} else if nd.op == irI32Mul && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
					if f.nodes[nd.arg1].op == irConstI32 {
						c := uint32(f.nodes[nd.arg1].imm64)
						if c == 2 || c == 4 || c == 8 {
							shift = uint32(bits.TrailingZeros32(c))
							innerID = nd.arg0
						}
					} else if f.nodes[nd.arg0].op == irConstI32 {
						c := uint32(f.nodes[nd.arg0].imm64)
						if c == 2 || c == 4 || c == 8 {
							shift = uint32(bits.TrailingZeros32(c))
							innerID = nd.arg1
						}
					}
				}
				if innerID == railIRNoVal || int(innerID) >= nNodes || uses[innerID] != 1 {
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					continue
				}
				inNd := &f.nodes[innerID]
				if inNd.dead || inNd.block != bid || (inNd.op != irI32Add && inNd.op != irI32Sub) {
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					continue
				}
				a0, a1 := inNd.arg0, inNd.arg1
				if a0 == railIRNoVal || a1 == railIRNoVal || int(a0) >= nNodes || int(a1) >= nNodes {
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					continue
				}
				n0, n1 := &f.nodes[a0], &f.nodes[a1]
				if n0.dead || n1.dead {
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					continue
				}
				inv0 := n0.op == irConstI32 || (n0.block != bid && n0.block != hdrOf)
				inv1 := n1.op == irConstI32 || (n1.block != bid && n1.block != hdrOf)
				// Distribute when one operand is const/loop-invariant and the other is in the loop.
				var invID, varID uint16
				subVarFirst := true
				if inv0 && !inv1 && inNd.op == irI32Add {
					invID, varID = a0, a1
				} else if inv1 && !inv0 {
					invID, varID = a1, a0
					subVarFirst = true
				} else {
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					continue
				}

				if newNodes == nil {
					newNodes = make([]uint16, 0, len(b.nodes)+6)
					newNodes = append(newNodes, b.nodes[:idx]...)
				}

				// 1. Emit or reuse varShl = varID << shift in bid.
				var varShlID uint16
				if localShl != nil {
					varShlID = localShl[hoistKey{varID, shift}]
				}
				if varShlID == 0 {
					shConstID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irConstI32, typ: mtI32, imm64: uint64(shift), block: bid,
						physReg: regNone, homeSlot: railIRNoSlot, remat: true,
					})
					varShlID = uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irI32Shl, typ: mtI32, arg0: varID, arg1: shConstID, block: bid,
						physReg: regNone, homeSlot: railIRNoSlot,
					})
					newNodes = append(newNodes, shConstID, varShlID)
					if localShl == nil {
						localShl = make(map[hoistKey]uint16, 4)
					}
					localShl[hoistKey{varID, shift}] = varShlID
				}

				// 2. Emit invShl = invID << shift (constant-folded or hoisted to invID's block, deduplicated).
				var invShlID uint16
				if f.nodes[invID].op == irConstI32 {
					cShifted := uint32(f.nodes[invID].imm64) << shift
					invShlID = uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irConstI32, typ: mtI32, imm64: uint64(cShifted), block: bid,
						physReg: regNone, homeSlot: railIRNoSlot, remat: true,
					})
					newNodes = append(newNodes, invShlID)
				} else if prev, ok := hoisted[hoistKey{invID, shift}]; ok {
					invShlID = prev
				} else {
					invBlk := f.nodes[invID].block
					invShConst := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irConstI32, typ: mtI32, imm64: uint64(shift), block: invBlk,
						physReg: regNone, homeSlot: railIRNoSlot, remat: true,
					})
					invShlID = uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irI32Shl, typ: mtI32, arg0: invID, arg1: invShConst, block: invBlk,
						physReg: regNone, homeSlot: railIRNoSlot,
					})
					f.blocks[invBlk].nodes = append(f.blocks[invBlk].nodes, invShConst, invShlID)
					hoisted[hoistKey{invID, shift}] = invShlID
				}

				// 3. Rewrite nd in place to varShl +/- invShl, kill single-use inner add/sub.
				nd = &f.nodes[nid]
				if inNd.op == irI32Sub && subVarFirst {
					nd.op = irI32Sub
					nd.arg0 = varShlID
					nd.arg1 = invShlID
				} else {
					nd.op = irI32Add
					nd.arg0 = varShlID
					nd.arg1 = invShlID
				}
				f.nodes[innerID].dead = true
				newNodes = append(newNodes, nid)
				passChanged = true
				anyChanged = true
			}
			if newNodes != nil {
				b.nodes = newNodes
			}
		}
		if !passChanged {
			break
		}
	}
	return anyChanged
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

// foldConstantBoolLoopPhis proves by induction that a loop-carried running/flag
// Phi initialized to a non-zero constant C (e.g. `running = 1`) whose backedge
// value can only be 0 or phi (via `select(0, phi, c)` or `and(phi, bool)`) and
// whose backedge is only taken when backVal != 0 must equal C on every iteration.
func (f *irFunc) foldConstantBoolLoopPhis() bool {
	if !f.hasAnyLoop || len(f.rpo) < 2 {
		return false
	}
	bMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(bMark)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, len(f.blocks))
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}
	isConstZero := func(v uint16) bool {
		return v != railIRNoVal && int(v) < len(f.nodes) && f.nodes[v].op == irConstI32 && uint32(f.nodes[v].imm64) == 0
	}
	isBool01 := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return false
		}
		nd := &f.nodes[v]
		if nd.op == irConstI32 && (nd.imm64 == 0 || nd.imm64 == 1) {
			return true
		}
		return nd.op.isCompare() || nd.op == irI32Eqz || nd.op == irI64Eqz
	}
	var impliesNonZero func(expr, target uint16, wantTrue bool, cVal int32, depth int) bool
	impliesNonZero = func(expr, target uint16, wantTrue bool, cVal int32, depth int) bool {
		if depth > 6 || expr == railIRNoVal || int(expr) >= len(f.nodes) {
			return false
		}
		if expr == target {
			return wantTrue
		}
		nd := &f.nodes[expr]
		if nd.dead {
			return false
		}
		switch nd.op {
		case irCopy:
			return impliesNonZero(nd.arg0, target, wantTrue, cVal, depth+1)
		case irI32Eqz:
			return impliesNonZero(nd.arg0, target, !wantTrue, cVal, depth+1)
		case irI32Ne:
			if wantTrue && ((nd.arg0 == target && isConstZero(nd.arg1)) || (nd.arg1 == target && isConstZero(nd.arg0))) {
				return true
			}
		case irI32Eq:
			if !wantTrue && ((nd.arg0 == target && isConstZero(nd.arg1)) || (nd.arg1 == target && isConstZero(nd.arg0))) {
				return true
			}
		case irI32GtS:
			if wantTrue && cVal > 0 && nd.arg0 == target && isConstZero(nd.arg1) {
				return true
			}
		case irI32LeS:
			if !wantTrue && cVal > 0 && nd.arg0 == target && isConstZero(nd.arg1) {
				return true
			}
		case irI32LtS:
			if wantTrue && cVal > 0 && nd.arg1 == target && isConstZero(nd.arg0) {
				return true
			}
		case irI32GeS:
			if !wantTrue && cVal > 0 && nd.arg1 == target && isConstZero(nd.arg0) {
				return true
			}
		case irI32And:
			if wantTrue {
				return impliesNonZero(nd.arg0, target, true, cVal, depth+1) ||
					impliesNonZero(nd.arg1, target, true, cVal, depth+1)
			}
		}
		return false
	}

	var rewrites map[uint16]uint16
	// First, collapse any trivial constant Phi across all blocks (regardless of pred count
	// or latch terminator): if every non-self input is an i32/i64 constant with the same value,
	// replace the Phi with that constant.
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, pnid := range b.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.op != irPhi || (pnd.typ != mtI32 && pnd.typ != mtI64) {
				continue
			}
			pd := &f.phis[pnd.arg0]
			if pd.inCount == 0 {
				continue
			}
			var firstC uint16 = railIRNoVal
			var wantOp irOp = irConstI32
			if pnd.typ == mtI64 {
				wantOp = irConstI64
			}
			allSame := true
			for k := uint16(0); k < pd.inCount; k++ {
				v := f.phiInputs[pd.inStart+uint32(k)].val
				if v == pnid {
					continue
				}
				if v == railIRNoVal || int(v) >= len(f.nodes) || f.nodes[v].op != wantOp {
					allSame = false
					break
				}
				if firstC == railIRNoVal {
					firstC = v
				} else if f.nodes[v].imm64 != f.nodes[firstC].imm64 {
					allSame = false
					break
				}
			}
			if allSame && firstC != railIRNoVal {
				if rewrites == nil {
					rewrites = make(map[uint16]uint16, 4)
				}
				rewrites[pnid] = firstC
				pnd.dead = true
			}
		}
	}
	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || len(hdr.preds) != 2 || len(hdr.phis) == 0 {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		var preID, latchID uint16 = railIRNoBlock, railIRNoBlock
		for _, p := range hdr.preds {
			pr := rpoIdx[p]
			if pr < 0 {
				continue
			}
			if pr < hdrRPO {
				preID = p
			} else {
				latchID = p
			}
		}
		if preID == railIRNoBlock || latchID == railIRNoBlock {
			continue
		}
		lb := &f.blocks[latchID]
		if lb.term != irTermBranch || lb.termCond == railIRNoVal || (lb.succ0 == hdrID) == (lb.succ1 == hdrID) {
			continue
		}
		backOnTrue := lb.succ0 == hdrID

		for _, pnid := range hdr.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.op != irPhi || pnd.typ != mtI32 {
				continue
			}
			pd := &f.phis[pnd.arg0]
			if pd.inCount != 2 {
				continue
			}
			var initV, backV uint16 = railIRNoVal, railIRNoVal
			for k := uint16(0); k < pd.inCount; k++ {
				inp := f.phiInputs[pd.inStart+uint32(k)]
				if inp.pred == preID {
					initV = inp.val
				} else if inp.pred == latchID {
					backV = inp.val
				}
			}
			if initV == railIRNoVal || backV == railIRNoVal || int(initV) >= len(f.nodes) || int(backV) >= len(f.nodes) {
				continue
			}
			if f.nodes[initV].op != irConstI32 {
				continue
			}
			bn := &f.nodes[backV]
			if bn.dead {
				continue
			}
			if backV == pnid || backV == initV || (bn.op == irConstI32 && uint32(bn.imm64) == uint32(f.nodes[initV].imm64)) {
				if rewrites == nil {
					rewrites = make(map[uint16]uint16, 4)
				}
				rewrites[pnid] = initV
				pnd.dead = true
				continue
			}
			cVal := int32(f.nodes[initV].imm64)
			if cVal == 0 {
				continue
			}
			isZeroOrPhi := false
			switch bn.op {
			case irSelect:
				if (bn.arg0 == pnid && isConstZero(bn.arg1)) || (bn.arg1 == pnid && isConstZero(bn.arg0)) {
					isZeroOrPhi = true
				}
			case irI32And:
				if cVal == 1 && ((bn.arg0 == pnid && isBool01(bn.arg1)) || (bn.arg1 == pnid && isBool01(bn.arg0))) {
					isZeroOrPhi = true
				}
			}
			if !isZeroOrPhi {
				continue
			}
			if !impliesNonZero(lb.termCond, backV, backOnTrue, cVal, 0) {
				continue
			}
			if rewrites == nil {
				rewrites = make(map[uint16]uint16, 4)
			}
			rewrites[pnid] = initV
			pnd.dead = true
		}
	}
	if len(rewrites) == 0 {
		return false
	}
	remap := func(v uint16) uint16 {
		if nv, ok := rewrites[v]; ok {
			return nv
		}
		return v
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			b.termCond = remap(b.termCond)
		}
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			pd := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				inp := &f.phiInputs[pd.inStart+uint32(k)]
				inp.val = remap(inp.val)
			}
		}
		for _, nid := range b.nodes {
			if f.nodes[nid].dead {
				continue
			}
			f.remapNodeArgs(&f.nodes[nid], remap)
		}
	}
	return true
}

// recognizePopcountLoops replaces Brian Kernighan bit-counting loops
// (`while (x != 0) { x &= x - 1; c++; }` and bottom-tested variants including
// optional signed-overflow trap checks `c <= c+1`) with a single irI32Popcnt /
// irI64Popcnt instruction.
func (f *irFunc) recognizePopcountLoops() bool {
	if !f.hasAnyLoop || len(f.rpo) < 2 || len(f.nodes) >= railIRMaxNodes-32 {
		return false
	}
	rMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(rMark)
	nBlocks := len(f.blocks)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for ri, bid := range f.rpo {
		rpoIdx[bid] = ri
	}

	var fitsInMask func(v uint16, mask uint32, depth int) bool
	fitsInMask = func(v uint16, mask uint32, depth int) bool {
		if mask == 0xFFFFFFFF {
			return true
		}
		if depth > 4 || v == railIRNoVal || int(v) >= len(f.nodes) {
			return false
		}
		nd := &f.nodes[v]
		if nd.dead {
			return false
		}
		switch nd.op {
		case irConstI32:
			return (uint32(nd.imm64) &^ mask) == 0
		case irCopy:
			return fitsInMask(nd.arg0, mask, depth+1)
		case irI32And:
			return fitsInMask(nd.arg0, mask, depth+1) || fitsInMask(nd.arg1, mask, depth+1)
		case irI32Or, irI32Xor:
			return fitsInMask(nd.arg0, mask, depth+1) && fitsInMask(nd.arg1, mask, depth+1)
		case irI32ShrU:
			if fitsInMask(nd.arg0, mask, depth+1) {
				return true
			}
			if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
				sh := uint32(f.nodes[nd.arg1].imm64) & 31
				return ((uint32(0xFFFFFFFF) >> sh) &^ mask) == 0
			}
		case irLoad:
			mk := nd.sub &^ irMemFlagMask
			if mk == irMemI8U {
				return (0xFF &^ mask) == 0
			}
			if mk == irMemI16U {
				return (0xFFFF &^ mask) == 0
			}
		case irPhi:
			pd := &f.phis[nd.arg0]
			if pd.inCount == 0 || pd.inCount > 4 {
				return false
			}
			for k := uint16(0); k < pd.inCount; k++ {
				iv := f.phiInputs[pd.inStart+uint32(k)].val
				if iv == v {
					continue
				}
				if !fitsInMask(iv, mask, depth+1) {
					return false
				}
			}
			return true
		}
		return false
	}

	preGuaranteesNonZero := func(x0, preID, hdrID uint16, is64 bool) bool {
		unwrapMask := func(v uint16) uint16 {
			if !is64 && v != railIRNoVal && int(v) < len(f.nodes) && f.nodes[v].op == irI32And {
				nd := &f.nodes[v]
				if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 && fitsInMask(nd.arg0, uint32(f.nodes[nd.arg1].imm64), 0) {
					return nd.arg0
				}
			}
			return v
		}
		cur := preID
		child := hdrID
		for hops := 0; hops < 2 && cur != railIRNoBlock && int(cur) < nBlocks; hops++ {
			cb := &f.blocks[cur]
			if cb.term == irTermBranch && cb.termCond != railIRNoVal && (cb.succ0 == child) != (cb.succ1 == child) {
				taken := cb.succ0 == child
				cn := &f.nodes[cb.termCond]
				if !cn.dead {
					if cb.termCond == x0 && taken {
						return true
					}
					if cn.op == irI32Eqz && cn.arg0 == x0 && !taken {
						return true
					}
					if cn.op == irI64Eqz && cn.arg0 == x0 && !taken {
						return true
					}
					op := cn.op
					if !taken {
						op = invertIntCmpOp(op)
					}
					if !is64 && op == irI32Ne {
						if (cn.arg0 == x0 && cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op == irConstI32 && uint32(f.nodes[cn.arg1].imm64) == 0) ||
							(cn.arg1 == x0 && cn.arg0 != railIRNoVal && f.nodes[cn.arg0].op == irConstI32 && uint32(f.nodes[cn.arg0].imm64) == 0) {
							return true
						}
					}
					if is64 && op == irI64Ne {
						if (cn.arg0 == x0 && cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op == irConstI64 && f.nodes[cn.arg1].imm64 == 0) ||
							(cn.arg1 == x0 && cn.arg0 != railIRNoVal && f.nodes[cn.arg0].op == irConstI64 && f.nodes[cn.arg0].imm64 == 0) {
							return true
						}
					}
					x0n := &f.nodes[x0]
					if (!is64 && op == irI32Ne && (x0n.op == irI32Xor || x0n.op == irI32Sub)) ||
						(is64 && op == irI64Ne && (x0n.op == irI64Xor || x0n.op == irI64Sub)) {
						ca0, ca1 := unwrapMask(cn.arg0), unwrapMask(cn.arg1)
						xa0, xa1 := unwrapMask(x0n.arg0), unwrapMask(x0n.arg1)
						if (ca0 == xa0 && ca1 == xa1) || (ca0 == xa1 && ca1 == xa0) {
							return true
						}
					}
				}
			}
			if len(cb.preds) != 1 {
				break
			}
			child = cur
			cur = cb.preds[0]
		}
		return false
	}

	matchClearLowestBit := func(v, xPhi uint16, is64 bool) (mask uint32, ok bool) {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return 0, false
		}
		mask = 0xFFFFFFFF
		cur := v
		nd := &f.nodes[cur]
		if !is64 && !nd.dead && nd.op == irI32And {
			if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
				mask = uint32(f.nodes[nd.arg1].imm64)
				cur = nd.arg0
			} else if nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irConstI32 {
				mask = uint32(f.nodes[nd.arg0].imm64)
				cur = nd.arg1
			}
		}
		if cur == railIRNoVal || int(cur) >= len(f.nodes) {
			return 0, false
		}
		nd = &f.nodes[cur]
		wantAnd := irI32And
		if is64 {
			wantAnd = irI64And
		}
		if nd.dead || nd.op != wantAnd || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
			return 0, false
		}
		var other uint16
		if nd.arg0 == xPhi {
			other = nd.arg1
		} else if nd.arg1 == xPhi {
			other = nd.arg0
		} else {
			return 0, false
		}
		on := &f.nodes[other]
		if on.dead || on.arg0 != xPhi || on.arg1 == railIRNoVal {
			return 0, false
		}
		rn := &f.nodes[on.arg1]
		if !is64 {
			if (on.op == irI32Sub && rn.op == irConstI32 && uint32(rn.imm64) == 1) ||
				(on.op == irI32Add && rn.op == irConstI32 && uint32(rn.imm64) == 0xFFFFFFFF) {
				return mask, true
			}
		} else {
			if (on.op == irI64Sub && rn.op == irConstI64 && rn.imm64 == 1) ||
				(on.op == irI64Add && rn.op == irConstI64 && rn.imm64 == 0xFFFFFFFFFFFFFFFF) {
				return mask, true
			}
		}
		return 0, false
	}

	matchInc1 := func(v, cPhi uint16, is64 bool) bool {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return false
		}
		nd := &f.nodes[v]
		if nd.dead {
			return false
		}
		if !is64 {
			if nd.op != irI32Add {
				return false
			}
			return (nd.arg0 == cPhi && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 && uint32(f.nodes[nd.arg1].imm64) == 1) ||
				(nd.arg1 == cPhi && nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irConstI32 && uint32(f.nodes[nd.arg0].imm64) == 1)
		}
		if nd.op != irI64Add {
			return false
		}
		return (nd.arg0 == cPhi && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI64 && f.nodes[nd.arg1].imm64 == 1) ||
			(nd.arg1 == cPhi && nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irConstI64 && f.nodes[nd.arg0].imm64 == 1)
	}

	matchZeroTest := func(cond, val uint16, is64 bool) (eqZero bool, testMask uint32, ok bool) {
		testMask = 0xFFFFFFFF
		if cond == railIRNoVal || int(cond) >= len(f.nodes) {
			return false, 0, false
		}
		if cond == val {
			return false, testMask, true
		}
		matchValOrMasked := func(v uint16) (uint32, bool) {
			if v == val {
				return 0xFFFFFFFF, true
			}
			if !is64 && v != railIRNoVal && int(v) < len(f.nodes) {
				vn := &f.nodes[v]
				if !vn.dead && vn.op == irI32And {
					if vn.arg0 == val && vn.arg1 != railIRNoVal && f.nodes[vn.arg1].op == irConstI32 {
						return uint32(f.nodes[vn.arg1].imm64), true
					}
					if vn.arg1 == val && vn.arg0 != railIRNoVal && f.nodes[vn.arg0].op == irConstI32 {
						return uint32(f.nodes[vn.arg0].imm64), true
					}
				}
			}
			return 0, false
		}
		cn := &f.nodes[cond]
		if cn.dead {
			return false, 0, false
		}
		if !is64 {
			if cn.op == irI32Eqz {
				if m, okM := matchValOrMasked(cn.arg0); okM {
					return true, m, true
				}
			}
			if cn.op == irI32Eq || cn.op == irI32Ne {
				if cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op == irConstI32 && uint32(f.nodes[cn.arg1].imm64) == 0 {
					if m, okM := matchValOrMasked(cn.arg0); okM {
						return cn.op == irI32Eq, m, true
					}
				}
				if cn.arg0 != railIRNoVal && f.nodes[cn.arg0].op == irConstI32 && uint32(f.nodes[cn.arg0].imm64) == 0 {
					if m, okM := matchValOrMasked(cn.arg1); okM {
						return cn.op == irI32Eq, m, true
					}
				}
			}
		} else {
			if cn.op == irI64Eqz && cn.arg0 == val {
				return true, testMask, true
			}
			if (cn.op == irI64Eq || cn.op == irI64Ne) &&
				((cn.arg0 == val && cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op == irConstI64 && f.nodes[cn.arg1].imm64 == 0) ||
					(cn.arg1 == val && cn.arg0 != railIRNoVal && f.nodes[cn.arg0].op == irConstI64 && f.nodes[cn.arg0].imm64 == 0)) {
				return cn.op == irI64Eq, testMask, true
			}
		}
		return false, 0, false
	}

	isPureBlock := func(bid uint16) bool {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if !nd.dead && !nd.op.isPure() {
				return false
			}
		}
		return true
	}

	changed := false
	rewrites := make(map[uint16]uint16)

	for _, hdrID := range f.rpo {
		if len(f.nodes) >= railIRMaxNodes-16 {
			break
		}
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || len(hdr.preds) != 2 || hdr.term != irTermBranch || hdr.termCond == railIRNoVal {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		var preID, latchID uint16 = railIRNoBlock, railIRNoBlock
		for _, p := range hdr.preds {
			if int(p) < nBlocks && rpoIdx[p] >= 0 && rpoIdx[p] < hdrRPO {
				preID = p
			} else if int(p) < nBlocks && rpoIdx[p] >= hdrRPO {
				latchID = p
			}
		}
		if preID == railIRNoBlock || latchID == railIRNoBlock {
			continue
		}
		var livePhis [2]uint16
		nLivePhis := 0
		tooMany := false
		for _, pnid := range hdr.phis {
			if f.nodes[pnid].dead {
				continue
			}
			if nLivePhis >= 2 {
				tooMany = true
				break
			}
			livePhis[nLivePhis] = pnid
			nLivePhis++
		}
		if tooMany || nLivePhis != 2 {
			continue
		}
		getPhiInputs := func(pnid uint16) (initV, backV uint16, ok bool) {
			pd := &f.phis[f.nodes[pnid].arg0]
			if pd.inCount != 2 {
				return railIRNoVal, railIRNoVal, false
			}
			for k := uint16(0); k < 2; k++ {
				inp := f.phiInputs[pd.inStart+uint32(k)]
				if inp.pred == preID {
					initV = inp.val
				} else if inp.pred == latchID {
					backV = inp.val
				}
			}
			return initV, backV, initV != railIRNoVal && backV != railIRNoVal
		}
		p0Init, p0Back, ok0 := getPhiInputs(livePhis[0])
		p1Init, p1Back, ok1 := getPhiInputs(livePhis[1])
		if !ok0 || !ok1 {
			continue
		}

		var xPhi, xInit, xNext, cPhi, cInit, cNext uint16
		var is64X bool
		var mask uint32
		foundPair := false
		for swap := 0; swap < 2; swap++ {
			candX, candXInit, candXBack := livePhis[0], p0Init, p0Back
			candC, candCInit, candCBack := livePhis[1], p1Init, p1Back
			if swap == 1 {
				candX, candXInit, candXBack = livePhis[1], p1Init, p1Back
				candC, candCInit, candCBack = livePhis[0], p0Init, p0Back
			}
			xt := f.nodes[candX].typ
			ct := f.nodes[candC].typ
			if (xt != mtI32 && xt != mtI64) || xt != ct {
				continue
			}
			i64 := xt == mtI64
			if m, okM := matchClearLowestBit(candXBack, candX, i64); okM && matchInc1(candCBack, candC, i64) {
				xPhi, xInit, xNext = candX, candXInit, candXBack
				cPhi, cInit, cNext = candC, candCInit, candCBack
				is64X, mask = i64, m
				foundPair = true
				break
			}
		}
		if !foundPair || !isPureBlock(hdrID) {
			continue
		}

		var shape int
		var exitID uint16 = railIRNoBlock
		testMask := uint32(0xFFFFFFFF)
		if latchID == hdrID {
			if eqZ, tm, okZ := matchZeroTest(hdr.termCond, xNext, is64X); okZ {
				testMask = tm
				if eqZ && hdr.succ1 == hdrID {
					exitID = hdr.succ0
					shape = 2
				} else if !eqZ && hdr.succ0 == hdrID {
					exitID = hdr.succ1
					shape = 2
				}
			}
		} else {
			latch := &f.blocks[latchID]
			if len(latch.preds) != 1 || latch.preds[0] != hdrID || !isPureBlock(latchID) {
				continue
			}
			if latch.term == irTermJump && latch.succ0 == hdrID {
				if eqZ, tm, okZ := matchZeroTest(hdr.termCond, xPhi, is64X); okZ {
					testMask = tm
					if eqZ && hdr.succ1 == latchID {
						exitID = hdr.succ0
						shape = 1
					} else if !eqZ && hdr.succ0 == latchID {
						exitID = hdr.succ1
						shape = 1
					}
				}
			} else if latch.term == irTermBranch && latch.termCond != railIRNoVal && (latch.succ0 == hdrID) != (latch.succ1 == hdrID) {
				if eqZ, tm, okZ := matchZeroTest(hdr.termCond, xNext, is64X); okZ {
					testMask = tm
					if eqZ && hdr.succ1 == latchID {
						exitID = hdr.succ0
					} else if !eqZ && hdr.succ0 == latchID {
						exitID = hdr.succ1
					}
				}
				if exitID != railIRNoBlock {
					lcn := &f.nodes[latch.termCond]
					lop := lcn.op
					if latch.succ1 == hdrID {
						lop = invertIntCmpOp(lop)
					}
					ovOK := false
					if !is64X {
						ovOK = (lop == irI32LeS && lcn.arg0 == cPhi && lcn.arg1 == cNext) ||
							(lop == irI32GeS && lcn.arg0 == cNext && lcn.arg1 == cPhi)
					} else {
						ovOK = (lop == irI64LeS && lcn.arg0 == cPhi && lcn.arg1 == cNext) ||
							(lop == irI64GeS && lcn.arg0 == cNext && lcn.arg1 == cPhi)
					}
					cInitNd := &f.nodes[cInit]
					if ovOK && ((!is64X && cInitNd.op == irConstI32 && int32(cInitNd.imm64) >= 0 && int32(cInitNd.imm64) <= 0x7FFF_FF00) ||
						(is64X && cInitNd.op == irConstI64 && int64(cInitNd.imm64) >= 0 && int64(cInitNd.imm64) <= 0x7FFF_FFFF_FFFF_FF00)) {
						shape = 3
					}
				}
			}
		}
		if shape == 0 || exitID == railIRNoBlock || exitID == hdrID || exitID == latchID {
			continue
		}
		if shape == 2 || shape == 3 {
			if !preGuaranteesNonZero(xInit, preID, hdrID, is64X) {
				continue
			}
		}
		effMask := mask & testMask
		if !is64X && effMask != 0xFFFFFFFF && !fitsInMask(xInit, effMask, 0) {
			continue
		}

		inThisLoop := func(bid uint16) bool {
			return bid == hdrID || (latchID != hdrID && bid == latchID)
		}
		usedOutside := func(v uint16) bool {
			return v == cPhi || v == cNext || v == xPhi || v == xNext
		}
		escapeBad := false
		for _, bid := range f.rpo {
			if inThisLoop(bid) {
				continue
			}
			b := &f.blocks[bid]
			checkUse := func(u uint16) {
				if u != railIRNoVal && int(u) < len(f.nodes) && inThisLoop(f.nodes[u].block) && !usedOutside(u) {
					escapeBad = true
				}
			}
			checkUse(b.termCond)
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					checkUse(f.phiInputs[pd.inStart+uint32(k)].val)
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irCall || nd.op == irCallIndirect {
					for k := uint16(0); k < nd.arg1; k++ {
						checkUse(f.extraArgs[nd.arg0+k])
					}
					if nd.op == irCallIndirect {
						checkUse(nd.arg2)
					}
				} else {
					checkUse(nd.arg0)
					checkUse(nd.arg1)
					checkUse(nd.arg2)
				}
			}
			if escapeBad {
				break
			}
		}
		if escapeBad {
			continue
		}

		popOp, addOp, subOp, constOp, typ := irI32Popcnt, irI32Add, irI32Sub, irConstI32, mtI32
		if is64X {
			popOp, addOp, subOp, constOp, typ = irI64Popcnt, irI64Add, irI64Sub, irConstI64, mtI64
		}
		for _, pnid := range hdr.phis {
			f.nodes[pnid].dead = true
		}
		hdr.phis = hdr.phis[:0]
		for _, nid := range hdr.nodes {
			f.nodes[nid].dead = true
		}
		hdr.nodes = hdr.nodes[:0]
		if latchID != hdrID {
			for _, nid := range f.blocks[latchID].nodes {
				f.nodes[nid].dead = true
			}
			f.blocks[latchID].nodes = f.blocks[latchID].nodes[:0]
		}

		popID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op: popOp, typ: typ, block: hdrID, arg0: xInit, arg1: railIRNoVal, arg2: railIRNoVal,
			physReg: regNone, homeSlot: railIRNoSlot,
		})
		hdr.nodes = append(hdr.nodes, popID)

		cInitIsZero := (f.nodes[cInit].op == constOp && f.nodes[cInit].imm64 == 0)
		cInitIsOne := (f.nodes[cInit].op == constOp && f.nodes[cInit].imm64 == 1)

		var cPlusPop uint16
		if cInitIsZero {
			cPlusPop = popID
		} else {
			cPlusPop = uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: addOp, typ: typ, block: hdrID, arg0: cInit, arg1: popID, arg2: railIRNoVal,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			hdr.nodes = append(hdr.nodes, cPlusPop)
		}

		var cPhiRes, cNextRes uint16
		if shape == 1 {
			cPhiRes = cPlusPop
			cNextRes = cPlusPop
		} else {
			cNextRes = cPlusPop
			if cInitIsOne {
				cPhiRes = popID
			} else {
				oneID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: constOp, typ: typ, block: hdrID, imm64: 1, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
					physReg: regNone, homeSlot: railIRNoSlot, remat: true,
				})
				hdr.nodes = append(hdr.nodes, oneID)
				cPhiRes = uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: subOp, typ: typ, block: hdrID, arg0: cPlusPop, arg1: oneID, arg2: railIRNoVal,
					physReg: regNone, homeSlot: railIRNoSlot,
				})
				hdr.nodes = append(hdr.nodes, cPhiRes)
			}
		}

		zeroID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op: constOp, typ: typ, block: hdrID, imm64: 0, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
			physReg: regNone, homeSlot: railIRNoSlot, remat: true,
		})
		hdr.nodes = append(hdr.nodes, zeroID)

		rewrites[cPhi] = cPhiRes
		rewrites[cNext] = cNextRes
		rewrites[xPhi] = zeroID
		rewrites[xNext] = zeroID

		hdr.isLoopHdr = false
		hdr.preds = []uint16{preID}
		hdr.term = irTermJump
		hdr.termCond = railIRNoVal
		hdr.succ0 = exitID
		hdr.succ1 = railIRNoBlock
		changed = true
	}

	if !changed {
		return false
	}
	remap := func(v uint16) uint16 {
		if nv, ok := rewrites[v]; ok {
			return nv
		}
		return v
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			b.termCond = remap(b.termCond)
		}
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			pd := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				inp := &f.phiInputs[pd.inStart+uint32(k)]
				inp.val = remap(inp.val)
			}
		}
		for _, nid := range b.nodes {
			if f.nodes[nid].dead {
				continue
			}
			f.remapNodeArgs(&f.nodes[nid], remap)
		}
	}
	return true
}

// recognizeBitParityLoops replaces pure 1- or 2-operand right-shift-by-1
// bit-parity / popcount loops:
//
//	while (a > 0 && b > 0) { if ((a & 1) & (b & 1)) s = -s; a >>= 1; b >>= 1; }
//	while (a > 0)          { if (a & 1) s = -s (or s += 1 / s ^= 1); a >>= 1; }
//
// with exact irI32Popcnt(a & b) (guarded on a > 0 && b > 0), turning O(bits)
// Walsh-Hadamard / binary inner-product loops into O(1) popcnt.
func (f *irFunc) recognizeBitParityLoops() bool {
	if !f.hasAnyLoop || len(f.rpo) < 2 || len(f.nodes) >= railIRMaxNodes-32 {
		return false
	}
	rMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(rMark)
	nBlocks := len(f.blocks)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for ri, bid := range f.rpo {
		rpoIdx[bid] = ri
	}

	isConstI32Val := func(v uint16, want uint32) bool {
		return v != railIRNoVal && int(v) < len(f.nodes) && !f.nodes[v].dead &&
			f.nodes[v].op == irConstI32 && uint32(f.nodes[v].imm64) == want
	}
	unwrapCopy := func(v uint16) uint16 {
		for hops := 0; hops < 4 && v != railIRNoVal && int(v) < len(f.nodes) && f.nodes[v].op == irCopy && f.nodes[v].arg0 != railIRNoVal; hops++ {
			v = f.nodes[v].arg0
		}
		return v
	}
	matchShiftRight1 := func(v, phi uint16) (isShrU bool, ok bool) {
		v = unwrapCopy(v)
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return false, false
		}
		nd := &f.nodes[v]
		if nd.dead || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
			return false, false
		}
		a0 := unwrapCopy(nd.arg0)
		if a0 != phi {
			return false, false
		}
		if nd.op == irI32ShrU && isConstI32Val(nd.arg1, 1) {
			return true, true
		}
		if nd.op == irI32DivS && isConstI32Val(nd.arg1, 2) {
			return false, true
		}
		return false, false
	}
	matchNonZeroTest := func(condID uint16, wantTrue bool, target uint16) bool {
		condID = unwrapCopy(condID)
		for hops := 0; hops < 4 && condID != railIRNoVal && int(condID) < len(f.nodes); hops++ {
			if condID == target {
				return wantTrue
			}
			cn := &f.nodes[condID]
			if cn.op == irI32Eqz && cn.arg0 != railIRNoVal {
				condID = unwrapCopy(cn.arg0)
				wantTrue = !wantTrue
				continue
			}
			if cn.op == irI32Eq && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
				if isConstI32Val(cn.arg1, 0) {
					condID = unwrapCopy(cn.arg0)
					wantTrue = !wantTrue
					continue
				}
				if isConstI32Val(cn.arg0, 0) {
					condID = unwrapCopy(cn.arg1)
					wantTrue = !wantTrue
					continue
				}
			}
			if cn.op == irI32Ne && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
				if isConstI32Val(cn.arg1, 0) {
					condID = unwrapCopy(cn.arg0)
					continue
				}
				if isConstI32Val(cn.arg0, 0) {
					condID = unwrapCopy(cn.arg1)
					continue
				}
			}
			break
		}
		return false
	}
	matchGt0 := func(v, phi uint16) bool {
		v = unwrapCopy(v)
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return false
		}
		nd := &f.nodes[v]
		if nd.dead || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
			return false
		}
		a0, a1 := unwrapCopy(nd.arg0), unwrapCopy(nd.arg1)
		if nd.op == irI32GtS && a0 == phi && isConstI32Val(a1, 0) {
			return true
		}
		if nd.op == irI32LtS && isConstI32Val(a0, 0) && a1 == phi {
			return true
		}
		if nd.op == irI32GeS && a0 == phi && isConstI32Val(a1, 1) {
			return true
		}
		if nd.op == irI32LeS && isConstI32Val(a0, 1) && a1 == phi {
			return true
		}
		return false
	}
	matchBit0 := func(v, phi uint16) bool {
		v = unwrapCopy(v)
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return false
		}
		nd := &f.nodes[v]
		if nd.dead {
			return false
		}
		// Unwrap `expr == 1` or `expr != 0`.
		if nd.op == irI32Eq && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
			if isConstI32Val(nd.arg1, 1) {
				v = unwrapCopy(nd.arg0)
			} else if isConstI32Val(nd.arg0, 1) {
				v = unwrapCopy(nd.arg1)
			}
			nd = &f.nodes[v]
		} else if nd.op == irI32Ne && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
			if isConstI32Val(nd.arg1, 0) {
				v = unwrapCopy(nd.arg0)
			} else if isConstI32Val(nd.arg0, 0) {
				v = unwrapCopy(nd.arg1)
			}
			nd = &f.nodes[v]
		}
		if nd.dead || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
			return false
		}
		a0, a1 := unwrapCopy(nd.arg0), unwrapCopy(nd.arg1)
		if nd.op == irI32And && ((a0 == phi && isConstI32Val(a1, 1)) || (a1 == phi && isConstI32Val(a0, 1))) {
			return true
		}
		if (nd.op == irI32RemS || nd.op == irI32RemU) && a0 == phi && isConstI32Val(a1, 2) {
			return true
		}
		return false
	}
	splitBoolAnd := func(v uint16) (uint16, uint16, bool) {
		v = unwrapCopy(v)
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return railIRNoVal, railIRNoVal, false
		}
		nd := &f.nodes[v]
		if nd.dead {
			return railIRNoVal, railIRNoVal, false
		}
		if nd.op == irI32And && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
			return nd.arg0, nd.arg1, true
		}
		if nd.op == irSelect && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && nd.arg2 != railIRNoVal && isConstI32Val(nd.arg1, 0) {
			return nd.arg0, nd.arg2, true
		}
		return railIRNoVal, railIRNoVal, false
	}
	isPureBlock := func(bid uint16) bool {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irNop {
				continue
			}
			if nd.op == irI32DivS || nd.op == irI32RemS || nd.op == irI32RemU {
				if isConstI32Val(nd.arg1, 2) {
					continue
				}
				return false
			}
			if !nd.op.isPure() {
				return false
			}
		}
		return true
	}

	resolveEmptyJump := func(bid uint16) uint16 {
		for hops := 0; hops < 4 && bid != railIRNoBlock && int(bid) < nBlocks; hops++ {
			b := &f.blocks[bid]
			if b.term == irTermJump && len(b.phis) == 0 && b.succ0 != bid && b.succ0 != railIRNoBlock {
				empty := true
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if !nd.dead && !nd.op.isConst() && nd.op != irNop {
						empty = false
						break
					}
				}
				if empty {
					bid = b.succ0
					continue
				}
			}
			break
		}
		return bid
	}

	rewrites := make(map[uint16]uint16, 4)
	changed := false

	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || len(hdr.preds) != 2 || hdr.term != irTermBranch || hdr.termCond == railIRNoVal {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		if hdrRPO < 0 {
			continue
		}
		p0, p1 := hdr.preds[0], hdr.preds[1]
		r0, r1 := rpoIdx[p0], rpoIdx[p1]
		var preID, latchID uint16 = railIRNoBlock, railIRNoBlock
		if r0 >= 0 && r0 < hdrRPO && r1 >= hdrRPO {
			preID, latchID = p0, p1
		} else if r1 >= 0 && r1 < hdrRPO && r0 >= hdrRPO {
			preID, latchID = p1, p0
		}
		if preID == railIRNoBlock || latchID == railIRNoBlock {
			continue
		}

		// Recognize 3 clean shapes:
		//  shape 1 (top-tested 2-blk): hdr branches (cont->latch, exit->exitID), latch jumps -> hdr
		//  shape 2 (bottom-tested 2-blk short-circuit): hdr branches (cont->latch, exit->exitID), latch branches (cont->hdr, exit->exitID)
		//  shape 3 (bottom-tested 1-blk): hdr == latch, hdr branches (cont->hdr, exit->exitID)
		shape := 0
		var exitID uint16 = railIRNoBlock
		contTrueHdr := false
		contTrueLatch := false
		if latchID == hdrID {
			if (hdr.succ0 == hdrID) != (hdr.succ1 == hdrID) {
				contTrueHdr = hdr.succ0 == hdrID
				exitID = hdr.succ1
				if !contTrueHdr {
					exitID = hdr.succ0
				}
				shape = 3
			}
		} else {
			latch := &f.blocks[latchID]
			if len(latch.preds) == 1 && latch.preds[0] == hdrID && len(latch.phis) == 0 &&
				(hdr.succ0 == latchID) != (hdr.succ1 == latchID) {
				contTrueHdr = hdr.succ0 == latchID
				exitID = hdr.succ1
				if !contTrueHdr {
					exitID = hdr.succ0
				}
				if latch.term == irTermJump && latch.succ0 == hdrID {
					shape = 1
				} else if latch.term == irTermBranch && latch.termCond != railIRNoVal &&
					((latch.succ0 == hdrID && resolveEmptyJump(latch.succ1) == resolveEmptyJump(exitID)) ||
						(latch.succ1 == hdrID && resolveEmptyJump(latch.succ0) == resolveEmptyJump(exitID))) {
					contTrueLatch = latch.succ0 == hdrID
					shape = 2
				}
			}
		}
		if shape == 0 || exitID == railIRNoBlock || exitID == hdrID || exitID == latchID {
			continue
		}
		if !isPureBlock(hdrID) || (latchID != hdrID && !isPureBlock(latchID)) {
			continue
		}

		// Classify live header Phis: 1 or 2 shift-right-1 Phis + 1 accumulator Phi.
		var shiftPhis [2]uint16
		var shiftInits [2]uint16
		var shiftNexts [2]uint16
		var shiftIsShrU [2]bool
		nShift := 0
		var sPhi, sInit, sNext uint16 = railIRNoVal, railIRNoVal, railIRNoVal
		badPhi := false
		for _, pnid := range hdr.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.op != irPhi {
				continue
			}
			pd := &f.phis[pnd.arg0]
			if pd.inCount != 2 {
				badPhi = true
				break
			}
			var iv, bv uint16 = railIRNoVal, railIRNoVal
			for k := uint16(0); k < 2; k++ {
				inp := f.phiInputs[pd.inStart+uint32(k)]
				if inp.pred == preID {
					iv = inp.val
				} else if inp.pred == latchID {
					bv = inp.val
				}
			}
			if iv == railIRNoVal || bv == railIRNoVal {
				badPhi = true
				break
			}
			if bv == pnid {
				continue
			}
			if pnd.typ != mtI32 {
				badPhi = true
				break
			}
			if isShrU, okS := matchShiftRight1(bv, pnid); okS {
				if nShift >= 2 {
					badPhi = true
					break
				}
				shiftPhis[nShift] = pnid
				shiftInits[nShift] = iv
				shiftNexts[nShift] = unwrapCopy(bv)
				shiftIsShrU[nShift] = isShrU
				nShift++
			} else if sPhi == railIRNoVal {
				sPhi, sInit, sNext = pnid, iv, bv
			} else {
				badPhi = true
				break
			}
		}
		if badPhi || nShift == 0 || sPhi == railIRNoVal {
			continue
		}

		// Validate loop continue condition according to shape.
		needGt0Guard := false
		if shape == 1 {
			condID := unwrapCopy(hdr.termCond)
			wantTrue := contTrueHdr
			for hops := 0; hops < 4 && condID != railIRNoVal && int(condID) < len(f.nodes); hops++ {
				cn := &f.nodes[condID]
				if cn.op == irI32Eqz && cn.arg0 != railIRNoVal {
					condID = unwrapCopy(cn.arg0)
					wantTrue = !wantTrue
					continue
				}
				if cn.op == irI32Eq && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
					if isConstI32Val(cn.arg1, 0) {
						condID = unwrapCopy(cn.arg0)
						wantTrue = !wantTrue
						continue
					}
					if isConstI32Val(cn.arg0, 0) {
						condID = unwrapCopy(cn.arg1)
						wantTrue = !wantTrue
						continue
					}
				}
				if cn.op == irI32Ne && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
					if isConstI32Val(cn.arg1, 0) {
						condID = unwrapCopy(cn.arg0)
						continue
					}
					if isConstI32Val(cn.arg0, 0) {
						condID = unwrapCopy(cn.arg1)
						continue
					}
				}
				break
			}
			if !wantTrue {
				continue
			}
			if nShift == 1 {
				if matchGt0(condID, shiftPhis[0]) {
					needGt0Guard = true
				} else if !(shiftIsShrU[0] && matchNonZeroTest(hdr.termCond, contTrueHdr, shiftPhis[0])) {
					continue
				}
			} else {
				c0, c1, okA := splitBoolAnd(condID)
				if !okA {
					continue
				}
				if (matchGt0(c0, shiftPhis[0]) && matchGt0(c1, shiftPhis[1])) ||
					(matchGt0(c0, shiftPhis[1]) && matchGt0(c1, shiftPhis[0])) {
					needGt0Guard = true
				} else if !(shiftIsShrU[0] && shiftIsShrU[1] &&
					((matchNonZeroTest(c0, true, shiftPhis[0]) && matchNonZeroTest(c1, true, shiftPhis[1])) ||
						(matchNonZeroTest(c0, true, shiftPhis[1]) && matchNonZeroTest(c1, true, shiftPhis[0])))) {
					continue
				}
			}
		} else if shape == 2 {
			// Bottom-tested 2-block short-circuit: requires 2 unsigned ShrU Phis
			// where hdr tests shiftNexts[k] != 0 and latch tests shiftNexts[1-k] != 0,
			// and sNext is computed in hdr (so it is valid on both exits).
			if nShift != 2 || !shiftIsShrU[0] || !shiftIsShrU[1] || f.nodes[unwrapCopy(sNext)].block != hdrID {
				continue
			}
			latch := &f.blocks[latchID]
			okCond := (matchNonZeroTest(hdr.termCond, contTrueHdr, shiftNexts[0]) && matchNonZeroTest(latch.termCond, contTrueLatch, shiftNexts[1])) ||
				(matchNonZeroTest(hdr.termCond, contTrueHdr, shiftNexts[1]) && matchNonZeroTest(latch.termCond, contTrueLatch, shiftNexts[0]))
			if !okCond {
				continue
			}
		} else {
			// shape 3: bottom-tested 1-block loop with unsigned ShrU Phis testing next != 0.
			if nShift == 1 {
				if !shiftIsShrU[0] || !matchNonZeroTest(hdr.termCond, contTrueHdr, shiftNexts[0]) {
					continue
				}
			} else {
				if !shiftIsShrU[0] || !shiftIsShrU[1] {
					continue
				}
				condID := unwrapCopy(hdr.termCond)
				wantTrue := contTrueHdr
				if f.nodes[condID].op == irI32Eqz && f.nodes[condID].arg0 != railIRNoVal {
					condID = unwrapCopy(f.nodes[condID].arg0)
					wantTrue = !wantTrue
				}
				if !wantTrue {
					continue
				}
				c0, c1, okA := splitBoolAnd(condID)
				if !okA {
					continue
				}
				okCond := (matchNonZeroTest(c0, true, shiftNexts[0]) && matchNonZeroTest(c1, true, shiftNexts[1])) ||
					(matchNonZeroTest(c0, true, shiftNexts[1]) && matchNonZeroTest(c1, true, shiftNexts[0]))
				if !okCond {
					continue
				}
			}
		}

		// Match accumulator recurrence on bitCond = (a&1) [&& (b&1)].
		matchBitCond := func(bc uint16) bool {
			if nShift == 1 {
				return matchBit0(bc, shiftPhis[0])
			}
			b0, b1, okB := splitBoolAnd(bc)
			if !okB {
				bc = unwrapCopy(bc)
				if bc != railIRNoVal && int(bc) < len(f.nodes) {
					bn := &f.nodes[bc]
					if bn.op == irI32And && (isConstI32Val(bn.arg1, 1) || isConstI32Val(bn.arg0, 1)) {
						inner := bn.arg0
						if isConstI32Val(bn.arg0, 1) {
							inner = bn.arg1
						}
						inner = unwrapCopy(inner)
						if inner != railIRNoVal && int(inner) < len(f.nodes) && f.nodes[inner].op == irI32And {
							a0, a1 := unwrapCopy(f.nodes[inner].arg0), unwrapCopy(f.nodes[inner].arg1)
							return (a0 == shiftPhis[0] && a1 == shiftPhis[1]) || (a0 == shiftPhis[1] && a1 == shiftPhis[0])
						}
					}
				}
				return false
			}
			return (matchBit0(b0, shiftPhis[0]) && matchBit0(b1, shiftPhis[1])) ||
				(matchBit0(b0, shiftPhis[1]) && matchBit0(b1, shiftPhis[0]))
		}
		const (
			accSignFlip = 1
			accAdd      = 2
			accXor      = 3
		)
		accKind := 0
		snID := unwrapCopy(sNext)
		sn := &f.nodes[snID]
		if sn.dead {
			continue
		}
		isNegS := func(v uint16) bool {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return false
			}
			n := &f.nodes[v]
			return !n.dead && n.op == irI32Sub && isConstI32Val(n.arg0, 0) && unwrapCopy(n.arg1) == sPhi
		}
		if sn.op == irSelect && sn.arg0 != railIRNoVal && sn.arg1 != railIRNoVal && sn.arg2 != railIRNoVal {
			a0, a1, sc := unwrapCopy(sn.arg0), unwrapCopy(sn.arg1), unwrapCopy(sn.arg2)
			if isNegS(a0) && a1 == sPhi && matchBitCond(sc) {
				accKind = accSignFlip
			} else if a0 == sPhi && isNegS(a1) && f.nodes[sc].op == irI32Eqz && matchBitCond(f.nodes[sc].arg0) {
				accKind = accSignFlip
			} else if nShift == 2 && a1 == sPhi {
				// Nested LLVM select: select(select(0 - s, s, a&1), s, b&1)
				inSel := &f.nodes[a0]
				if !inSel.dead && inSel.op == irSelect && inSel.arg0 != railIRNoVal && inSel.arg1 != railIRNoVal && inSel.arg2 != railIRNoVal {
					ia0, ia1, isc := unwrapCopy(inSel.arg0), unwrapCopy(inSel.arg1), unwrapCopy(inSel.arg2)
					if isNegS(ia0) && ia1 == sPhi &&
						((matchBit0(isc, shiftPhis[0]) && matchBit0(sc, shiftPhis[1])) ||
							(matchBit0(isc, shiftPhis[1]) && matchBit0(sc, shiftPhis[0]))) {
						accKind = accSignFlip
					}
				}
			}
		} else if sn.op == irI32Add && sn.arg0 != railIRNoVal && sn.arg1 != railIRNoVal {
			if unwrapCopy(sn.arg0) == sPhi && matchBitCond(sn.arg1) {
				accKind = accAdd
			} else if unwrapCopy(sn.arg1) == sPhi && matchBitCond(sn.arg0) {
				accKind = accAdd
			}
		} else if sn.op == irI32Xor && sn.arg0 != railIRNoVal && sn.arg1 != railIRNoVal {
			if unwrapCopy(sn.arg0) == sPhi && matchBitCond(sn.arg1) {
				accKind = accXor
			} else if unwrapCopy(sn.arg1) == sPhi && matchBitCond(sn.arg0) {
				accKind = accXor
			}
		}
		if accKind == 0 {
			continue
		}

		// Verify only live-out accumulator (sPhi for shape 1, sNext for shape 2/3) escapes the loop.
		allowedEscape := sPhi
		if shape != 1 {
			allowedEscape = sNext
		}
		escapeBad := false
		for _, bid := range f.rpo {
			if bid == hdrID || bid == latchID {
				continue
			}
			b := &f.blocks[bid]
			checkU := func(u uint16) {
				if u != railIRNoVal && int(u) < len(f.nodes) {
					ub := f.nodes[u].block
					if (ub == hdrID || ub == latchID) && u != allowedEscape && u != snID {
						escapeBad = true
					}
				}
			}
			checkU(b.termCond)
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					checkU(f.phiInputs[pd.inStart+uint32(k)].val)
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irCall || nd.op == irCallIndirect {
					for k := uint16(0); k < nd.arg1; k++ {
						checkU(f.extraArgs[nd.arg0+k])
					}
					if nd.op == irCallIndirect {
						checkU(nd.arg2)
					}
				} else {
					checkU(nd.arg0)
					checkU(nd.arg1)
					checkU(nd.arg2)
				}
			}
			if escapeBad {
				break
			}
		}
		if escapeBad || len(f.nodes)+16 >= railIRMaxNodes {
			continue
		}

		// Rewrite loop into O(1) popcnt in hdrID.
		for _, pnid := range hdr.phis {
			f.nodes[pnid].dead = true
		}
		hdr.phis = hdr.phis[:0]
		for _, nid := range hdr.nodes {
			f.nodes[nid].dead = true
		}
		hdr.nodes = hdr.nodes[:0]
		if latchID != hdrID {
			latch := &f.blocks[latchID]
			for _, nid := range latch.nodes {
				f.nodes[nid].dead = true
			}
			latch.nodes = latch.nodes[:0]
		}

		emit := func(nd irNode) uint16 {
			id := uint16(len(f.nodes))
			nd.block = hdrID
			nd.physReg = regNone
			nd.homeSlot = railIRNoSlot
			f.nodes = append(f.nodes, nd)
			hdr.nodes = append(hdr.nodes, id)
			return id
		}
		zeroID := emit(irNode{op: irConstI32, typ: mtI32, imm64: 0, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, remat: true})
		var xMasked uint16
		if nShift == 1 {
			if needGt0Guard {
				gt0 := emit(irNode{op: irI32GtS, typ: mtI32, arg0: shiftInits[0], arg1: zeroID, arg2: railIRNoVal})
				xMasked = emit(irNode{op: irSelect, typ: mtI32, arg0: shiftInits[0], arg1: zeroID, arg2: gt0})
			} else {
				xMasked = shiftInits[0]
			}
		} else {
			andAB := emit(irNode{op: irI32And, typ: mtI32, arg0: shiftInits[0], arg1: shiftInits[1], arg2: railIRNoVal})
			if needGt0Guard {
				gt0 := emit(irNode{op: irI32GtS, typ: mtI32, arg0: shiftInits[0], arg1: zeroID, arg2: railIRNoVal})
				gt1 := emit(irNode{op: irI32GtS, typ: mtI32, arg0: shiftInits[1], arg1: zeroID, arg2: railIRNoVal})
				both := emit(irNode{op: irI32And, typ: mtI32, arg0: gt0, arg1: gt1, arg2: railIRNoVal})
				xMasked = emit(irNode{op: irSelect, typ: mtI32, arg0: andAB, arg1: zeroID, arg2: both})
			} else {
				xMasked = andAB
			}
		}
		popID := emit(irNode{op: irI32Popcnt, typ: mtI32, arg0: xMasked, arg1: railIRNoVal, arg2: railIRNoVal})
		var resID uint16
		switch accKind {
		case accAdd:
			resID = emit(irNode{op: irI32Add, typ: mtI32, arg0: sInit, arg1: popID, arg2: railIRNoVal})
		case accXor:
			oneID := emit(irNode{op: irConstI32, typ: mtI32, imm64: 1, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, remat: true})
			parID := emit(irNode{op: irI32And, typ: mtI32, arg0: popID, arg1: oneID, arg2: railIRNoVal})
			resID = emit(irNode{op: irI32Xor, typ: mtI32, arg0: sInit, arg1: parID, arg2: railIRNoVal})
		case accSignFlip:
			oneID := emit(irNode{op: irConstI32, typ: mtI32, imm64: 1, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, remat: true})
			parID := emit(irNode{op: irI32And, typ: mtI32, arg0: popID, arg1: oneID, arg2: railIRNoVal})
			negS := emit(irNode{op: irI32Sub, typ: mtI32, arg0: zeroID, arg1: sInit, arg2: railIRNoVal})
			resID = emit(irNode{op: irSelect, typ: mtI32, arg0: negS, arg1: sInit, arg2: parID})
		}
		rewrites[allowedEscape] = resID
		if snID != allowedEscape {
			rewrites[snID] = resID
		}
		hdr.isLoopHdr = false
		hdr.preds = []uint16{preID}
		hdr.term = irTermJump
		hdr.termCond = railIRNoVal
		hdr.succ0 = exitID
		hdr.succ1 = railIRNoBlock
		changed = true
	}

	if !changed {
		return false
	}
	remap := func(v uint16) uint16 {
		if nv, ok := rewrites[v]; ok {
			return nv
		}
		return v
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			b.termCond = remap(b.termCond)
		}
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			pd := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				inp := &f.phiInputs[pd.inStart+uint32(k)]
				inp.val = remap(inp.val)
			}
		}
		for _, nid := range b.nodes {
			if f.nodes[nid].dead {
				continue
			}
			f.remapNodeArgs(&f.nodes[nid], remap)
		}
	}
	return true
}

// recognizeLowbitLoops detects loops that compute the lowest set bit (x & -x)
// by doubling a power-of-two variable p from 1 until ((x / p) & 1) != 0 or
// (x & p) != 0 (common in portable Fenwick-tree / BIT implementations).
// Guards with (x >s 0) so x <= 0 executes the original loop with exact trap semantics.
func (f *irFunc) recognizeLowbitLoops() bool {
	if !f.hasAnyLoop || len(f.rpo) < 2 || len(f.nodes) >= railIRMaxNodes-32 {
		return false
	}
	rMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(rMark)
	nBlocks := len(f.blocks)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for ri, bid := range f.rpo {
		rpoIdx[bid] = ri
	}

	isDoubleOf := func(v, p uint16) bool {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return false
		}
		nd := &f.nodes[v]
		if nd.dead {
			return false
		}
		switch nd.op {
		case irI32Shl:
			return nd.arg0 == p && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 && (uint32(f.nodes[nd.arg1].imm64)&31) == 1
		case irI32Add:
			return nd.arg0 == p && nd.arg1 == p
		case irI32Mul:
			return (nd.arg0 == p && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 && uint32(f.nodes[nd.arg1].imm64) == 2) ||
				(nd.arg1 == p && nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irConstI32 && uint32(f.nodes[nd.arg0].imm64) == 2)
		}
		return false
	}

	matchLowbitContCond := func(condID uint16, wantTrue bool, pPhi, altQ, altX uint16) (uint16, bool) {
		if condID == railIRNoVal || int(condID) >= len(f.nodes) {
			return railIRNoVal, false
		}
		cn := &f.nodes[condID]
		if cn.dead {
			return railIRNoVal, false
		}
		// Unwrap copy / eqz / == 0 / != 0 (including double-negation eqz(eqz(e))) to find the bit-test expression.
		for unwrap := 0; unwrap < 6 && condID != railIRNoVal && int(condID) < len(f.nodes); unwrap++ {
			cn = &f.nodes[condID]
			if cn.dead {
				return railIRNoVal, false
			}
			if cn.op == irCopy && cn.arg0 != railIRNoVal {
				condID = cn.arg0
				continue
			}
			if cn.op == irI32Eqz && cn.arg0 != railIRNoVal {
				condID = cn.arg0
				wantTrue = !wantTrue
				continue
			}
			if cn.op == irI32Eq && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
				if f.nodes[cn.arg1].op == irConstI32 && uint32(f.nodes[cn.arg1].imm64) == 0 {
					condID = cn.arg0
					wantTrue = !wantTrue
					continue
				}
				if f.nodes[cn.arg0].op == irConstI32 && uint32(f.nodes[cn.arg0].imm64) == 0 {
					condID = cn.arg1
					wantTrue = !wantTrue
					continue
				}
			}
			if cn.op == irI32Ne && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
				if f.nodes[cn.arg1].op == irConstI32 && uint32(f.nodes[cn.arg1].imm64) == 0 {
					condID = cn.arg0
					continue
				}
				if f.nodes[cn.arg0].op == irConstI32 && uint32(f.nodes[cn.arg0].imm64) == 0 {
					condID = cn.arg1
					continue
				}
			}
			break
		}
		if wantTrue {
			return railIRNoVal, false
		}
		bitExpr := condID
		if bitExpr == railIRNoVal || int(bitExpr) >= len(f.nodes) {
			return railIRNoVal, false
		}
		bn := &f.nodes[bitExpr]
		if bn.dead {
			return railIRNoVal, false
		}
		if bn.op == irI32And && bn.arg0 != railIRNoVal && bn.arg1 != railIRNoVal {
			if bn.arg0 == pPhi && bn.arg1 != pPhi {
				return bn.arg1, true
			}
			if bn.arg1 == pPhi && bn.arg0 != pPhi {
				return bn.arg0, true
			}
		}
		var qID uint16 = railIRNoVal
		if bn.op == irI32And && bn.arg0 != railIRNoVal && bn.arg1 != railIRNoVal {
			if f.nodes[bn.arg1].op == irConstI32 && uint32(f.nodes[bn.arg1].imm64) == 1 {
				qID = bn.arg0
			} else if f.nodes[bn.arg0].op == irConstI32 && uint32(f.nodes[bn.arg0].imm64) == 1 {
				qID = bn.arg1
			}
		} else if (bn.op == irI32RemS || bn.op == irI32RemU) && bn.arg0 != railIRNoVal && bn.arg1 != railIRNoVal {
			if f.nodes[bn.arg1].op == irConstI32 && uint32(f.nodes[bn.arg1].imm64) == 2 {
				qID = bn.arg0
			}
		}
		for hops := 0; hops < 4 && qID != railIRNoVal && int(qID) < len(f.nodes) && f.nodes[qID].op == irCopy; hops++ {
			qID = f.nodes[qID].arg0
		}
		if qID == railIRNoVal || int(qID) >= len(f.nodes) {
			return railIRNoVal, false
		}
		if altQ != railIRNoVal && qID == altQ {
			return altX, true
		}
		qn := &f.nodes[qID]
		if !qn.dead && (qn.op == irI32DivS || qn.op == irI32DivU) && qn.arg1 == pPhi && qn.arg0 != railIRNoVal && qn.arg0 != pPhi {
			return qn.arg0, true
		}
		return railIRNoVal, false
	}

	changed := false
	for _, hdrID := range f.rpo {
		if len(f.nodes) >= railIRMaxNodes-24 {
			break
		}
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 || hdr.termCond == railIRNoVal {
			continue
		}
		var preID, backPred uint16 = railIRNoBlock, railIRNoBlock
		for _, p := range hdr.preds {
			if rpoIdx[p] >= 0 && rpoIdx[p] < rpoIdx[hdrID] {
				preID = p
			} else {
				backPred = p
			}
		}
		if preID == railIRNoBlock || backPred == railIRNoBlock {
			continue
		}
		var pPhi, pNext uint16 = railIRNoVal, railIRNoVal
		badPhi := false
		for _, pnid := range hdr.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead {
				continue
			}
			pd := &f.phis[pnd.arg0]
			if pd.inCount != 2 {
				badPhi = true
				break
			}
			var initV, backV uint16 = railIRNoVal, railIRNoVal
			for k := uint16(0); k < pd.inCount; k++ {
				inp := f.phiInputs[pd.inStart+uint32(k)]
				if inp.pred == preID {
					initV = inp.val
				} else if inp.pred == backPred {
					backV = inp.val
				}
			}
			if backV == pnid {
				continue
			}
			if pPhi != railIRNoVal || pnd.typ != mtI32 || initV == railIRNoVal || backV == railIRNoVal {
				badPhi = true
				break
			}
			if f.nodes[initV].op != irConstI32 || uint32(f.nodes[initV].imm64) != 1 || !isDoubleOf(backV, pnid) {
				badPhi = true
				break
			}
			pPhi, pNext = pnid, backV
		}
		if badPhi || pPhi == railIRNoVal {
			continue
		}

		var loopBlks [5]uint16
		nLoopBlks := 0
		var exitID, origExitPred uint16 = railIRNoBlock, railIRNoBlock
		var xVal uint16 = railIRNoVal

		if (hdr.succ0 == hdrID) != (hdr.succ1 == hdrID) && backPred == hdrID {
			wantTrue := hdr.succ0 == hdrID
			if wantTrue {
				exitID = hdr.succ1
			} else {
				exitID = hdr.succ0
			}
			origExitPred = hdrID
			loopBlks[0] = hdrID
			nLoopBlks = 1
			if xv, ok := matchLowbitContCond(hdr.termCond, wantTrue, pPhi, railIRNoVal, railIRNoVal); ok {
				xVal = xv
			}
		} else if backPred != hdrID && f.blocks[backPred].term == irTermJump && f.blocks[backPred].succ0 == hdrID &&
			len(f.blocks[backPred].preds) == 1 && len(f.blocks[backPred].phis) == 0 {
			if f.blocks[backPred].preds[0] == hdrID && (hdr.succ0 == backPred || hdr.succ1 == backPred) {
				wantTrue := hdr.succ0 == backPred
				if wantTrue {
					exitID = hdr.succ1
				} else {
					exitID = hdr.succ0
				}
				origExitPred = hdrID
				loopBlks[0], loopBlks[1] = hdrID, backPred
				nLoopBlks = 2
				if xv, ok := matchLowbitContCond(hdr.termCond, wantTrue, pPhi, railIRNoVal, railIRNoVal); ok {
					xVal = xv
				}
			} else {
				mID := f.blocks[backPred].preds[0]
				mb := &f.blocks[mID]
				if mb.term == irTermBranch && mb.termCond != railIRNoVal && len(mb.preds) == 2 &&
					(mb.succ0 == backPred || mb.succ1 == backPred) {
					s0, s1 := hdr.succ0, hdr.succ1
					if s0 != railIRNoBlock && s1 != railIRNoBlock && s0 != s1 &&
						f.blocks[s0].term == irTermJump && f.blocks[s0].succ0 == mID && len(f.blocks[s0].preds) == 1 && f.blocks[s0].preds[0] == hdrID &&
						f.blocks[s1].term == irTermJump && f.blocks[s1].succ0 == mID && len(f.blocks[s1].preds) == 1 && f.blocks[s1].preds[0] == hdrID {
						hcn := &f.nodes[hdr.termCond]
						var divBlk uint16 = railIRNoBlock
						if !hcn.dead && (hcn.op == irI32Eq || hcn.op == irI32Ne) &&
							((hcn.arg0 == pPhi && hcn.arg1 != railIRNoVal && f.nodes[hcn.arg1].op == irConstI32 && int32(f.nodes[hcn.arg1].imm64) == -1) ||
								(hcn.arg1 == pPhi && hcn.arg0 != railIRNoVal && f.nodes[hcn.arg0].op == irConstI32 && int32(f.nodes[hcn.arg0].imm64) == -1)) {
							if hcn.op == irI32Eq {
								divBlk = s1
							} else {
								divBlk = s0
							}
						}
						if divBlk != railIRNoBlock {
							var altQ, altX uint16 = railIRNoVal, railIRNoVal
							for _, mpid := range mb.phis {
								mpn := &f.nodes[mpid]
								if mpn.dead {
									continue
								}
								mpd := &f.phis[mpn.arg0]
								for k := uint16(0); k < mpd.inCount; k++ {
									inp := f.phiInputs[mpd.inStart+uint32(k)]
									if inp.pred == divBlk && inp.val != railIRNoVal && int(inp.val) < len(f.nodes) {
										dn := &f.nodes[inp.val]
										if !dn.dead && dn.op == irI32DivS && dn.arg1 == pPhi && dn.arg0 != railIRNoVal && dn.arg0 != pPhi {
											altQ, altX = mpid, dn.arg0
										}
									}
								}
							}
							if altQ != railIRNoVal {
								wantTrue := mb.succ0 == backPred
								if wantTrue {
									exitID = mb.succ1
								} else {
									exitID = mb.succ0
								}
								origExitPred = mID
								loopBlks[0], loopBlks[1], loopBlks[2], loopBlks[3], loopBlks[4] = hdrID, s0, s1, mID, backPred
								nLoopBlks = 5
								if xv, ok := matchLowbitContCond(mb.termCond, wantTrue, pPhi, altQ, altX); ok {
									xVal = xv
								}
							}
						}
					}
				}
			}
		}
		if xVal == railIRNoVal || exitID == railIRNoBlock || exitID == hdrID || int(xVal) >= len(f.nodes) {
			continue
		}
		if f.nodes[xVal].typ != mtI32 || f.nodes[xVal].dead {
			continue
		}
		if len(f.blocks[exitID].preds) != 1 || f.blocks[exitID].preds[0] != origExitPred {
			continue
		}
		inLoopBlk := func(bid uint16) bool {
			for i := 0; i < nLoopBlks; i++ {
				if loopBlks[i] == bid {
					return true
				}
			}
			return false
		}
		if inLoopBlk(f.nodes[xVal].block) || rpoIdx[f.nodes[xVal].block] < 0 || rpoIdx[f.nodes[xVal].block] >= rpoIdx[hdrID] {
			continue
		}
		sideEffect := false
		for i := 0; i < nLoopBlks && !sideEffect; i++ {
			for _, nid := range f.blocks[loopBlks[i]].nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isPure() {
					continue
				}
				switch nd.op {
				case irI32DivS, irI32DivU, irI32RemS, irI32RemU:
				default:
					sideEffect = true
				}
			}
		}
		if sideEffect {
			continue
		}
		badExtUse := false
		for _, bid := range f.rpo {
			if inLoopBlk(bid) {
				continue
			}
			b := &f.blocks[bid]
			checkVal := func(v uint16) {
				if v != railIRNoVal && v != pPhi && int(v) < len(f.nodes) && inLoopBlk(f.nodes[v].block) {
					badExtUse = true
				}
			}
			checkVal(b.termCond)
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					checkVal(f.phiInputs[pd.inStart+uint32(k)].val)
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() || nd.op == irPhi {
					continue
				}
				f.remapNodeArgs(nd, func(a uint16) uint16 {
					checkVal(a)
					return a
				})
			}
			if badExtUse {
				break
			}
		}
		if badExtUse || pNext == railIRNoVal || (f.blocks[preID].term != irTermJump && f.blocks[preID].term != irTermBranch) {
			continue
		}

		guardID := uint16(len(f.blocks))
		fastID := guardID + 1
		f.blocks = append(f.blocks,
			irBlock{id: guardID, loopDepth: f.blocks[preID].loopDepth, preds: []uint16{preID}, term: irTermBranch, succ0: fastID, succ1: hdrID},
			irBlock{id: fastID, loopDepth: f.blocks[preID].loopDepth, preds: []uint16{guardID}, term: irTermJump, succ0: exitID},
		)
		pb := &f.blocks[preID]
		if pb.succ0 == hdrID {
			pb.succ0 = guardID
		}
		if pb.succ1 == hdrID {
			pb.succ1 = guardID
		}
		hdr = &f.blocks[hdrID]
		for i := range hdr.preds {
			if hdr.preds[i] == preID {
				hdr.preds[i] = guardID
			}
		}
		for _, pnid := range hdr.phis {
			if f.nodes[pnid].dead {
				continue
			}
			pd := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				if f.phiInputs[pd.inStart+uint32(k)].pred == preID {
					f.phiInputs[pd.inStart+uint32(k)].pred = guardID
				}
			}
		}

		zeroID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{op: irConstI32, typ: mtI32, imm64: 0, block: guardID, remat: true, physReg: regNone, homeSlot: railIRNoSlot})
		cmpID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{op: irI32GtS, typ: mtI32, arg0: xVal, arg1: zeroID, arg2: railIRNoVal, block: guardID, physReg: regNone, homeSlot: railIRNoSlot})
		f.blocks[guardID].nodes = []uint16{zeroID, cmpID}
		f.blocks[guardID].termCond = cmpID

		negID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{op: irI32Sub, typ: mtI32, arg0: zeroID, arg1: xVal, arg2: railIRNoVal, block: fastID, physReg: regNone, homeSlot: railIRNoSlot})
		lbID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{op: irI32And, typ: mtI32, arg0: xVal, arg1: negID, arg2: railIRNoVal, block: fastID, physReg: regNone, homeSlot: railIRNoSlot})
		f.blocks[fastID].nodes = []uint16{negID, lbID}

		eb := &f.blocks[exitID]
		eb.preds = append(eb.preds, fastID)
		for _, epid := range eb.phis {
			if f.nodes[epid].dead {
				continue
			}
			epd := &f.phis[f.nodes[epid].arg0]
			origVal := f.phiInputs[epd.inStart].val
			fastVal := origVal
			if origVal == pPhi {
				fastVal = lbID
			}
			inStart := uint32(len(f.phiInputs))
			for k := uint16(0); k < epd.inCount; k++ {
				f.phiInputs = append(f.phiInputs, f.phiInputs[epd.inStart+uint32(k)])
			}
			f.phiInputs = append(f.phiInputs, irPhiInput{pred: fastID, val: fastVal})
			epd.inStart = inStart
			epd.inCount++
		}
		inStart := uint32(len(f.phiInputs))
		f.phiInputs = append(f.phiInputs,
			irPhiInput{pred: origExitPred, val: pPhi},
			irPhiInput{pred: fastID, val: lbID},
		)
		resPhiIdx := uint16(len(f.phis))
		f.phis = append(f.phis, irPhiDesc{inStart: inStart, inCount: 2})
		resPhiID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{op: irPhi, typ: mtI32, arg0: resPhiIdx, arg1: railIRNoVal, arg2: railIRNoVal, block: exitID, physReg: regNone, homeSlot: railIRNoSlot})
		eb.phis = append(eb.phis, resPhiID)

		for _, bid := range f.rpo {
			if inLoopBlk(bid) {
				continue
			}
			b := &f.blocks[bid]
			if b.termCond == pPhi {
				b.termCond = resPhiID
			}
			for _, pnid := range b.phis {
				if pnid == resPhiID || f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					if f.phiInputs[pd.inStart+uint32(k)].val == pPhi {
						f.phiInputs[pd.inStart+uint32(k)].val = resPhiID
					}
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() || nd.op == irPhi {
					continue
				}
				f.remapNodeArgs(nd, func(a uint16) uint16 {
					if a == pPhi {
						return resPhiID
					}
					return a
				})
			}
		}
		changed = true
	}
	if changed {
		f.computeRPO()
	}
	return changed
}

// hoistLoopMemRoundTrips eliminates redundant memory traffic in single-block
// bottom-tested loops where:
//   - Kind A (loop-invariant store): a leading prefix store writes a
//     loop-invariant value to [base + off] and every other store in the loop
//     is proven disjoint from [base + off, base + off + width).
//   - Kind B (loop-carried memory round-trip): a leading prefix store writes a
//     single-use header Phi p = phi(pre: initV, hdr: loadV) to [base + off],
//     and loadV = load [base + off] (same width) occurs after the last store in
//     hdr with no other uses inside hdr.
//
// In both cases, hoisting the initial store(s) to pre (in exact program order)
// and sinking any externally-used loadV to the unique loop exit preserves exact
// Wasm memory and trap semantics while eliminating all redundant per-iteration
// stores, loads, and round-trip Phis.
func (f *irFunc) hoistLoopMemRoundTrips() bool {
	if !f.hasAnyLoop || len(f.rpo) < 2 {
		return false
	}
	nNodes := len(f.nodes)
	if nNodes < 8 {
		return false
	}

	// Quick pre-scan: only build use counts if at least one single-block
	// bottom-tested loop has a leading store prefix.
	hasCandidate := false
	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 {
			continue
		}
		if hdr.succ0 != hdrID && hdr.succ1 != hdrID {
			continue
		}
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irStore && nd.sub&irMemFlagMask == 0 {
				hasCandidate = true
			}
			break
		}
		if hasCandidate {
			break
		}
	}
	if !hasCandidate {
		return false
	}

	// Compute total uses for each value across all live blocks.
	useCount := irArenaMake[uint32](f.tmpArena, nNodes)
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, pnid := range b.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead {
				continue
			}
			pd := &f.phis[pnd.arg0]
			for _, inp := range f.phiInputs[pd.inStart : pd.inStart+uint32(pd.inCount)] {
				if inp.val != railIRNoVal && int(inp.val) < nNodes {
					useCount[inp.val]++
				}
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			f.remapNodeArgs(nd, func(a uint16) uint16 {
				if a != railIRNoVal && int(a) < nNodes {
					useCount[a]++
				}
				return a
			})
		}
		if b.termCond != railIRNoVal && int(b.termCond) < nNodes {
			useCount[b.termCond]++
		}
	}

	// Check whether a store address sAddr+sOff (width sW) is proven disjoint
	// from [base + off, base + off + w) modulo 2^32.
	storeDisjoint := func(base uint16, off uint32, w uint32, sAddr uint16, sOff uint32, sW uint32) bool {
		if sAddr == base {
			// Disjoint modulo 2^32 iff (off - sOff) >= sW && (sOff - off) >= w.
			return uint32(off-sOff) >= sW && uint32(sOff-off) >= w
		}
		// Match sAddr = irI32Or(irI32Add(base, c), irI32And(_, m)) (commuted)
		// where m <= 255. For all uint32 x and y <= m: x <= (x | y) <= x + m
		// with no carry past bit 7, so effective address is strictly in
		// [base + c + sOff, base + c + sOff + m + sW - 1] mod 2^32.
		if sAddr == railIRNoVal || int(sAddr) >= nNodes {
			return false
		}
		an := &f.nodes[sAddr]
		if an.op != irI32Or || an.arg0 == railIRNoVal || an.arg1 == railIRNoVal {
			return false
		}
		matchAddAnd := func(addID, andID uint16) (uint32, uint32, bool) {
			addNd := &f.nodes[addID]
			andNd := &f.nodes[andID]
			if addNd.op != irI32Add || andNd.op != irI32And {
				return 0, 0, false
			}
			var c uint32
			if addNd.arg0 == base && addNd.arg1 != railIRNoVal && f.nodes[addNd.arg1].op == irConstI32 {
				c = uint32(f.nodes[addNd.arg1].imm64)
			} else if addNd.arg1 == base && addNd.arg0 != railIRNoVal && f.nodes[addNd.arg0].op == irConstI32 {
				c = uint32(f.nodes[addNd.arg0].imm64)
			} else {
				return 0, 0, false
			}
			var m uint32
			if andNd.arg1 != railIRNoVal && f.nodes[andNd.arg1].op == irConstI32 {
				m = uint32(f.nodes[andNd.arg1].imm64)
			} else if andNd.arg0 != railIRNoVal && f.nodes[andNd.arg0].op == irConstI32 {
				m = uint32(f.nodes[andNd.arg0].imm64)
			} else {
				return 0, 0, false
			}
			if m > 255 {
				return 0, 0, false
			}
			return c, m, true
		}
		c, m, ok := matchAddAnd(an.arg0, an.arg1)
		if !ok {
			c, m, ok = matchAddAnd(an.arg1, an.arg0)
		}
		if !ok {
			return false
		}
		lo := c + sOff
		span := m + sW
		return uint32(off-lo) >= span && uint32(lo-off) >= w
	}

	isRoundTripSub := func(sub uint8) bool {
		switch sub {
		case irMemI8U, irMemI16U, irMemI32, irMemI64, irMemF32, irMemF64:
			return true
		}
		return false
	}

	changed := false
	inHdr := irArenaMake[bool](f.tmpArena, nNodes)
	hdrPhiSet := irArenaMake[bool](f.tmpArena, nNodes)
	usedInHdr := irArenaMake[bool](f.tmpArena, nNodes)

	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 {
			continue
		}
		var exitID uint16 = railIRNoBlock
		if hdr.succ0 == hdrID && hdr.succ1 != hdrID && hdr.succ1 != railIRNoBlock {
			exitID = hdr.succ1
		} else if hdr.succ1 == hdrID && hdr.succ0 != hdrID && hdr.succ0 != railIRNoBlock {
			exitID = hdr.succ0
		} else {
			continue
		}
		var preID uint16 = railIRNoBlock
		if hdr.preds[0] == hdrID && hdr.preds[1] != hdrID {
			preID = hdr.preds[1]
		} else if hdr.preds[1] == hdrID && hdr.preds[0] != hdrID {
			preID = hdr.preds[0]
		} else {
			continue
		}
		pre := &f.blocks[preID]
		if pre.term != irTermJump || pre.succ0 != hdrID {
			continue
		}

		// Verify no calls/bulk-mem/unreachable in hdr and find last store index.
		hasBadOp := false
		lastStoreIdx := -1
		for idx, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect, irMemGrow, irMemCopy, irMemFill, irUnreachable:
				hasBadOp = true
			case irStore:
				lastStoreIdx = idx
			}
			if hasBadOp {
				break
			}
		}
		if hasBadOp || lastStoreIdx < 0 {
			continue
		}

		// Mark nodes defined in hdr (including hdr Phis).
		for _, pnid := range hdr.phis {
			if !f.nodes[pnid].dead {
				inHdr[pnid] = true
				hdrPhiSet[pnid] = true
			}
		}
		for _, nid := range hdr.nodes {
			if !f.nodes[nid].dead {
				inHdr[nid] = true
			}
		}

		// Scan leading prefix of stores to loop-invariant bases (before any
		// load, trapping op, or non-invariant-base store).
		type prefStore struct {
			idx   int
			nid   uint16
			base  uint16
			off   uint32
			sub   uint8
			w     uint32
			val   uint16
			kind  uint8  // 1=inv, 2=roundtrip
			initV uint16 // for kind 2
			loadV uint16 // for kind 2
		}
		var prefix []prefStore
		for idx, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irStore {
				if nd.sub&irMemFlagMask != 0 || nd.arg0 == railIRNoVal || inHdr[nd.arg0] || !isRoundTripSub(nd.sub) {
					break
				}
				w := uint32(irMemSubWidth(nd.sub))
				// Require pairwise disjointness with earlier prefix stores on same base,
				// and same base (or conservatively stop on different base).
				overlap := false
				for _, ps := range prefix {
					if ps.base != nd.arg0 || !storeDisjoint(ps.base, ps.off, ps.w, nd.arg0, nd.imm32, w) {
						overlap = true
						break
					}
				}
				if overlap {
					break
				}
				prefix = append(prefix, prefStore{
					idx: idx, nid: nid, base: nd.arg0, off: nd.imm32, sub: nd.sub, w: w, val: nd.arg1,
				})
				continue
			}
			if nd.op.isConst() || nd.op == irCopy {
				continue
			}
			// Stop at the first non-store, non-const op.
			break
		}

		if len(prefix) > 0 {
			// Record all non-Phi uses inside hdr (nodes + termCond) and other-Phi uses.
			for _, nid := range hdr.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				f.remapNodeArgs(nd, func(a uint16) uint16 {
					if a != railIRNoVal && int(a) < nNodes {
						usedInHdr[a] = true
					}
					return a
				})
			}
			if hdr.termCond != railIRNoVal && int(hdr.termCond) < nNodes {
				usedInHdr[hdr.termCond] = true
			}

			// Collect non-prefix stores in hdr.
			prefixEndIdx := prefix[len(prefix)-1].idx
			var otherStores []uint16
			for idx := prefixEndIdx + 1; idx < len(hdr.nodes); idx++ {
				nid := hdr.nodes[idx]
				nd := &f.nodes[nid]
				if !nd.dead && nd.op == irStore {
					otherStores = append(otherStores, nid)
				}
			}

			// Collect trailing loads after lastStoreIdx.
			type loadKey struct {
				base uint16
				off  uint32
				sub  uint8
			}
			var trailingLoads map[loadKey]uint16
			for idx := lastStoreIdx + 1; idx < len(hdr.nodes); idx++ {
				nid := hdr.nodes[idx]
				nd := &f.nodes[nid]
				if !nd.dead && nd.op == irLoad && nd.sub&irMemFlagMask == 0 {
					if trailingLoads == nil {
						trailingLoads = make(map[loadKey]uint16, 16)
					}
					trailingLoads[loadKey{base: nd.arg0, off: nd.imm32, sub: nd.sub}] = nid
				}
			}

			exitUnique := len(f.blocks[exitID].preds) == 1 && f.blocks[exitID].preds[0] == hdrID

			// Count how many hdr Phis use each node as their backedge input.
			phiBackUses := make(map[uint16]int, len(hdr.phis))
			for _, pnid := range hdr.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead {
					continue
				}
				pd := &f.phis[pnd.arg0]
				for _, inp := range f.phiInputs[pd.inStart : pd.inStart+uint32(pd.inCount)] {
					if inp.pred == hdrID && inp.val != railIRNoVal {
						phiBackUses[inp.val]++
					}
				}
			}

			// Classify a contiguous hoistable prefix.
			hoistCount := 0
			for i := range prefix {
				ps := &prefix[i]
				if ps.val != railIRNoVal && !inHdr[ps.val] {
					// Kind A: loop-invariant store. Verify disjoint from all non-prefix stores.
					disjoint := true
					for _, osID := range otherStores {
						osNd := &f.nodes[osID]
						if !storeDisjoint(ps.base, ps.off, ps.w, osNd.arg0, osNd.imm32, uint32(irMemSubWidth(osNd.sub))) {
							disjoint = false
							break
						}
					}
					if !disjoint {
						break
					}
					ps.kind = 1
					hoistCount++
				} else if ps.val != railIRNoVal && hdrPhiSet[ps.val] && useCount[ps.val] == 1 && trailingLoads != nil {
					// Kind B: round-trip Phi store.
					pnd := &f.nodes[ps.val]
					pd := &f.phis[pnd.arg0]
					var initV, backV uint16 = railIRNoVal, railIRNoVal
					for _, inp := range f.phiInputs[pd.inStart : pd.inStart+uint32(pd.inCount)] {
						if inp.pred == preID {
							initV = inp.val
						} else if inp.pred == hdrID {
							backV = inp.val
						}
					}
					if initV == railIRNoVal || backV == railIRNoVal {
						break
					}
					wantLoad, ok := trailingLoads[loadKey{base: ps.base, off: ps.off, sub: ps.sub}]
					if !ok || wantLoad != backV {
						break
					}
					// backV must have no uses inside hdr other than this single Phi backedge.
					if usedInHdr[backV] || phiBackUses[backV] != 1 {
						break
					}
					// If backV is used outside hdr, we need exitUnique to sink it.
					if useCount[backV] > 1 && !exitUnique {
						break
					}
					ps.kind = 2
					ps.initV = initV
					ps.loadV = backV
					hoistCount++
				} else {
					break
				}
			}

			if hoistCount > 0 {
				removed := make(map[uint16]bool, hoistCount*2)
				var sinkLoads []uint16
				for i := 0; i < hoistCount; i++ {
					ps := &prefix[i]
					removed[ps.nid] = true
					if ps.kind == 2 {
						f.nodes[ps.nid].arg1 = ps.initV
						f.nodes[ps.val].dead = true
						removed[ps.loadV] = true
						if useCount[ps.loadV] > 1 {
							sinkLoads = append(sinkLoads, ps.loadV)
						} else {
							f.nodes[ps.loadV].dead = true
						}
					}
					pre.nodes = append(pre.nodes, ps.nid)
				}
				// Filter removed stores/loads out of hdr.nodes.
				out := hdr.nodes[:0]
				for _, nid := range hdr.nodes {
					if !removed[nid] {
						out = append(out, nid)
					}
				}
				hdr.nodes = out
				// Prepend sunk loads to exit block.
				if len(sinkLoads) > 0 {
					ex := &f.blocks[exitID]
					newEx := make([]uint16, 0, len(sinkLoads)+len(ex.nodes))
					newEx = append(newEx, sinkLoads...)
					newEx = append(newEx, ex.nodes...)
					ex.nodes = newEx
				}
				changed = true
			}

			// Clear usedInHdr.
			for _, nid := range hdr.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				f.remapNodeArgs(nd, func(a uint16) uint16 {
					if a != railIRNoVal && int(a) < nNodes {
						usedInHdr[a] = false
					}
					return a
				})
			}
			if hdr.termCond != railIRNoVal && int(hdr.termCond) < nNodes {
				usedInHdr[hdr.termCond] = false
			}
			for _, ps := range prefix {
				if ps.loadV != railIRNoVal && int(ps.loadV) < nNodes {
					usedInHdr[ps.loadV] = false
				}
			}
		}

		// Clear inHdr / hdrPhiSet.
		for _, pnid := range hdr.phis {
			inHdr[pnid] = false
			hdrPhiSet[pnid] = false
		}
		for _, nid := range hdr.nodes {
			inHdr[nid] = false
		}
		for _, ps := range prefix {
			inHdr[ps.nid] = false
			if ps.loadV != railIRNoVal {
				inHdr[ps.loadV] = false
			}
		}
	}

	return changed
}
