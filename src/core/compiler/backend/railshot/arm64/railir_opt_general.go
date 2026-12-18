// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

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
	rpoIdx := make([]int, len(f.blocks))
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
			// Dynamic upper bound: if step == 1 and guard is `v <s dynBound` (or `dynBound >s v`),
			// since preVal >= 0 and step == 1, v can never exceed 0x7FFFFFFF (always non-negative!).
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
			// Dynamic upper bound: if step == 1 and guard is `v <s dynBound` (or `dynBound >s v`),
			// since preVal >= 0 and step == 1, v can never exceed 0x7FFFFFFF (always non-negative!).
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
		case irI32LeS:
			if int32(c) < 0 {
				return 0, false
			}
			maxU = uint64(c)
		case irI32Ne:
			if uint64(c) <= preVal || (uint64(c)-preVal)%step != 0 {
				return 0, false
			}
			if v == backVal {
				maxU = uint64(c) - step
			} else {
				maxU = uint64(c)
			}
		default:
			return 0, false
		}
		if preVal > maxU || maxU+step > 0xFFFFFFFF {
			return 0, false
		}
		// If the guard checked `phi` (not `backVal`), `phi` is bounded by maxU on the guarded edge.
		// If the guard checked `backVal` on the backedge to hdr, `phi` is <= maxU (since preVal <= maxU and every backedge has backVal <= maxU).
		_ = v
		return maxU, true
	}

	if f.hasAnyLoop {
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
			}
		}
	}

	knownMaxVal := func(v uint16) (uint64, bool) {
		if lz := f.irKnownLZ32(v); lz > 0 {
			return uint64(0xFFFFFFFF) >> uint(lz), true
		}
		if ivMax != nil {
			if m, ok := ivMax[v]; ok {
				return m, true
			}
		}
		if v == railIRNoVal || int(v) >= nNodes {
			return 0, false
		}
		nd := &f.nodes[v]
		if nd.op == irI32Shl && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
			sh := uint32(f.nodes[nd.arg1].imm64) & 31
			if sh >= 1 && sh <= 3 {
				if m, ok := ivMax[nd.arg0]; ok && m <= (uint64(0xFFFFFFFF)>>sh) {
					return m << sh, true
				}
				if lz := f.irKnownLZ32(nd.arg0); lz > int(sh) {
					return (uint64(0xFFFFFFFF) >> uint(lz)) << sh, true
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

	foldedConstBranch := false
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			// Eliminate redundant signed-zero bounds checks on provably non-negative i32 values:
			//   (x <s 0) -> 0, (0 >s x) -> 0, (x >=s 0) -> 1, (0 <=s x) -> 1.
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
					if maxX, ok := knownMaxVal(x); ok && maxX <= 0x7FFFFFFF {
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
			maxIdx, ok := knownMaxVal(idx)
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
	blkModMem := make([]bool, len(f.blocks))
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if !nd.dead && (nd.op == irStore || isMemBarrier(nd.op)) {
				blkModMem[bid] = true
				break
			}
		}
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
			loadAddr := nd.arg0
			loadOff := nd.imm32
			loadTyp := nd.typ

			// Walk backward within b (from idx-1) then up to 4 single-pred ancestors.
			curBlk := bid
			startPos := idx - 1
			var matchID uint16 = railIRNoVal
			var matchSub uint8
			matchIsStore := false

			for hops := 0; hops < 5; hops++ {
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
						if (pn.sub&irMemFlagMask) == 0 && pn.arg0 == loadAddr && pn.imm32 == loadOff &&
							pn.arg1 != railIRNoVal && int(pn.arg1) < len(f.nodes) && f.nodes[pn.arg1].typ == loadTyp {
							stSub := pn.sub &^ irMemFlagMask
							if stSub == loadSub && (stSub == irMemI32 || stSub == irMemI64 || stSub == irMemF32 || stSub == irMemF64) {
								matchID = pn.arg1
								matchSub = stSub
								matchIsStore = true
							}
						}
						stopped = true
						break
					}
					if pn.op == irLoad && (pn.sub&irMemFlagMask) == 0 && pn.arg0 == loadAddr && pn.imm32 == loadOff {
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
				if stopped || matchID != railIRNoVal {
					break
				}
				if cb.isLoopHdr {
					break
				}
				if len(cb.preds) == 1 {
					if cb.preds[0] == curBlk {
						break
					}
					curBlk = cb.preds[0]
				} else if len(cb.preds) == 2 {
					p0, p1 := cb.preds[0], cb.preds[1]
					b0, b1 := &f.blocks[p0], &f.blocks[p1]
					if len(b0.preds) == 1 && len(b1.preds) == 1 && b0.preds[0] == b1.preds[0] && b0.preds[0] != curBlk && !blkModMem[p0] && !blkModMem[p1] {
						curBlk = b0.preds[0]
					} else if len(b0.preds) == 1 && b0.preds[0] == p1 && p1 != curBlk && !blkModMem[p0] {
						curBlk = p1
					} else if len(b1.preds) == 1 && b1.preds[0] == p0 && p0 != curBlk && !blkModMem[p1] {
						curBlk = p0
					} else {
						break
					}
				} else {
					break
				}
				startPos = len(f.blocks[curBlk].nodes) - 1
			}

			if matchID == railIRNoVal {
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
// 4-way shift+mask) into a single irI32Bswap instruction (REV w_d, w_s).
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
	type cseKey struct {
		op    irOp
		typ   machineType
		sub   uint8
		imm32 uint32
		a0    uint16
		a1    uint16
		a2    uint16
	}
	isCSEOp := func(op irOp) (ok, comm bool) {
		switch op {
		case irI32Add, irI32And, irI32Or, irI32Xor,
			irI64Add, irI64And, irI64Or, irI64Xor,
			irF32Add, irF32Mul, irF64Add, irF64Mul:
			return true, true
		case irI32Sub, irI32Rotl, irI32Rotr,
			irI64Sub, irI64Rotl, irI64Rotr,
			irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap,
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
	var remap map[uint16]uint16
	resolve := func(v uint16) uint16 {
		if remap == nil || v == railIRNoVal {
			return v
		}
		for {
			nv, ok := remap[v]
			if !ok {
				return v
			}
			v = nv
		}
	}
	seen := make(map[cseKey]uint16, 32)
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
				if sh := uint32(vn.arg1); sh < 32 {
					_ = sh
				}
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
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if len(b.nodes) < 2 {
			continue
		}
		clear(seen)
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irCall || nd.op == irCallIndirect || nd.op == irMemCopy || nd.op == irMemFill || nd.op == irMemGrow {
				clear(seen)
				continue
			}
			// Eliminate redundant bitmask `and(x, (1<<k)-1)` when x (or all inputs of phi x)
			// already fits within the mask (e.g. ldrb loop phi followed by `and #0xff`).
			if nd.op == irI32And && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
				var x uint16 = railIRNoVal
				var m uint32
				if f.nodes[nd.arg1].op == irConstI32 {
					x, m = resolve(nd.arg0), uint32(f.nodes[nd.arg1].imm64)
				} else if f.nodes[nd.arg0].op == irConstI32 {
					x, m = resolve(nd.arg1), uint32(f.nodes[nd.arg0].imm64)
				}
				if x != railIRNoVal && m != 0 && (m&(m+1)) == 0 && upperBound32(x, 2) <= m {
					if remap == nil {
						remap = make(map[uint16]uint16, 16)
					}
					remap[nid] = x
					nd.dead = true
					continue
				}
			}
			ok, comm := isCSEOp(nd.op)
			if !ok {
				continue
			}
			a0 := resolve(nd.arg0)
			a1 := resolve(nd.arg1)
			a2 := resolve(nd.arg2)
			if comm && a0 > a1 {
				a0, a1 = a1, a0
			}
			k := cseKey{op: nd.op, typ: nd.typ, sub: nd.sub, imm32: nd.imm32, a0: a0, a1: a1, a2: a2}
			if prev, hit := seen[k]; hit {
				if remap == nil {
					remap = make(map[uint16]uint16, 16)
				}
				remap[nid] = prev
				nd.dead = true
			} else {
				seen[k] = nid
			}
		}
	}
	if len(remap) == 0 {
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
			case irSelect, irMemCopy, irMemFill, irV128Ternary:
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
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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
// the same target T:
//
//	A: if (x <s 0) goto T else B
//	B: if (x >=s K) goto T else C    (constant K > 0)
//
// into a single unsigned check `A: if (x >=u K) goto T else C` (and symmetric
// `x >s K` -> `x >u K`, reversed order, and negated branch orientations).
// Zero speculation: 1 unsigned compare + 1 branch instead of 2 signed checks,
// and exposes `x <u K` directly to foldDominatedBranches.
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
			// B must contain only pure nodes (<= 2 non-const) so hoisting is zero-cost.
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
			// Verify live phis in T agree on incoming values from A and B.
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

			// Hoist B's nodes (constants/pure) into A.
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

			// Remove B from T.preds and T.phis.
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

			// Replace B with A in C.preds and C.phis.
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

			changed = true
			break
		}
	}
	if changed {
		f.computeRPO()
	}
	return changed
}

