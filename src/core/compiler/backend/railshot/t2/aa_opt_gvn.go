// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"math"
	"math/bits"
)

func (f *Func) runDCE() {
	n := len(f.Nodes)
	tmpMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(tmpMark)
	live := SlabMake[bool](f.TmpSlab, n)
	work := SlabCap[uint16](f.TmpSlab, max(16, n))
	mark := func(v uint16) {
		if v == NoVal || int(v) >= n || live[v] {
			return
		}
		live[v] = true
		work = append(work, v)
	}

	// Mark all roots in reachable blocks.
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			mark(b.TermCond)
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			// Earlier CFG transforms can remove dead nodes from block lists.
			// Do not revive one as a trap or side-effect root.
			if nd.Dead {
				continue
			}
			if !nd.Op.IsPure() && nd.Op != OpLoad && nd.Op != OpGlobalGet && nd.Op != OpMemSize {
				// Integer div/rem with a non-trapping constant divisor never traps and can be DCE'd.
				neverTraps := false
				if nd.Arg1 != NoVal && int(nd.Arg1) < n {
					dNd := &f.Nodes[nd.Arg1]
					switch nd.Op {
					case OpI32DivU, OpI32RemU, OpI32RemS:
						neverTraps = dNd.Op == OpConstI32 && uint32(dNd.Imm64) != 0
					case OpI32DivS:
						if dNd.Op == OpConstI32 {
							d := int32(dNd.Imm64)
							neverTraps = d != 0 && d != -1
						}
					case OpI64DivU, OpI64RemU, OpI64RemS:
						neverTraps = dNd.Op == OpConstI64 && dNd.Imm64 != 0
					case OpI64DivS:
						if dNd.Op == OpConstI64 {
							d := int64(dNd.Imm64)
							neverTraps = d != 0 && d != -1
						}
					}
				}
				if !neverTraps {
					mark(nid)
				}
			} else if nd.Op == OpLoad {
				// Linear-memory loads may trap OOB; keep them live unless provably in-bounds
				// (constant guest address + load size <= memMinBytes).
				neverTraps := false
				if f.MemMinBytes > 0 && (nd.Sub&MemFlagMask) == 0 && nd.Arg0 != NoVal && int(nd.Arg0) < n {
					aNd := &f.Nodes[nd.Arg0]
					if aNd.Op == OpConstI32 {
						effAddr := uint64(uint32(aNd.Imm64)) + uint64(nd.Imm32)
						sz := uint64(MemSizeBytes(nd.Sub &^ MemFlagMask))
						if sz > 0 && effAddr+sz <= f.MemMinBytes {
							neverTraps = true
						}
					}
				}
				if !neverTraps {
					mark(nid)
				}
			}
		}
	}

	for len(work) > 0 {
		v := work[len(work)-1]
		work = work[:len(work)-1]
		nd := &f.Nodes[v]
		switch nd.Op {
		case OpPhi:
			p := &f.Phis[nd.Arg0]
			for i := uint16(0); i < p.InCount; i++ {
				mark(f.PhiInputs[p.InStart+uint32(i)].Val)
			}
		case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpReturn:
			for i := uint16(0); i < nd.Arg1; i++ {
				mark(f.ExtraArgs[nd.Arg0+i])
			}
		case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
			mark(nd.Arg0)
			mark(nd.Arg1)
			mark(nd.Arg2)
		case OpParam, OpConstI32, OpConstI64, OpConstF32, OpConstF64, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop:
		case OpLoad:
			mark(nd.Arg0)
			if nd.Sub&MemConstBaseFlag != 0 {
				mark(nd.Arg2)
			}
		case OpStore:
			mark(nd.Arg0)
			mark(nd.Arg1)
			if nd.Sub&MemConstBaseFlag != 0 {
				mark(nd.Arg2)
			}
		case OpCopy, OpHostBase, OpGlobalSet, OpSpillGap, OpI32Eqz, OpI64Eqz, OpI32Clz, OpI32Ctz, OpI32Popcnt, OpI32Bswap, OpI64Bswap,
			OpI64Clz, OpI64Ctz, OpI64Popcnt, OpPrefixXor,
			OpF32Abs, OpF32Neg, OpF32Ceil, OpF32Floor, OpF32Trunc, OpF32Nearest, OpF32Sqrt,
			OpF64Abs, OpF64Neg, OpF64Ceil, OpF64Floor, OpF64Trunc, OpF64Nearest, OpF64Sqrt,
			OpI32WrapI64, OpI64ExtendI32S, OpI64ExtendI32U,
			OpI32Extend8S, OpI32Extend16S, OpI64Extend8S, OpI64Extend16S, OpI64Extend32S,
			OpI32TruncF32S, OpI32TruncF32U, OpI32TruncF64S, OpI32TruncF64U,
			OpI64TruncF32S, OpI64TruncF32U, OpI64TruncF64S, OpI64TruncF64U,
			OpI32TruncSatF32S, OpI32TruncSatF32U, OpI32TruncSatF64S, OpI32TruncSatF64U,
			OpI64TruncSatF32S, OpI64TruncSatF32U, OpI64TruncSatF64S, OpI64TruncSatF64U,
			OpF32ConvertI32S, OpF32ConvertI32U, OpF32ConvertI64S, OpF32ConvertI64U,
			OpF32DemoteF64, OpF64ConvertI32S, OpF64ConvertI32U, OpF64ConvertI64S, OpF64ConvertI64U,
			OpF64PromoteF32, OpI32ReinterpretF32, OpI64ReinterpretF64, OpF32ReinterpretI32, OpF64ReinterpretI64, OpV128Unary:
			mark(nd.Arg0)
		default:
			mark(nd.Arg0)
			mark(nd.Arg1)
		}
	}

	for i := range f.Nodes {
		f.Nodes[i].Dead = !live[i]
	}
}

// markConstRemat classifies live constants as rematerializable (remat=true) vs
// register-allocatable (remat=false) so LICM and regalloc hoist/keep expensive
// multi-instruction or FP constants used inside loops or >= 2 times.
func (f *Func) markConstRemat() {
	n := len(f.Nodes)
	hasCand := false
	hasLoop := f.HasAnyLoop
	arch := f.targetArch()
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if !nd.Op.IsConst() {
			continue
		}
		nd.Remat = true
		if nd.Dead || hasCand {
			continue
		}
		switch nd.Op {
		case OpConstI32:
			if arch != ArchAMD64 {
				v := uint32(nd.Imm64)
				if arch == ArchARM64 {
					fitsImm12 := v <= 0xFFF || (v <= 0xFFF000 && (v&0xFFF) == 0)
					neg := uint32(-int32(v))
					fitsNegImm12 := neg <= 0xFFF || (neg <= 0xFFF000 && (neg&0xFFF) == 0)
					if (hasLoop && (v >= 3 || !fitsImm12 && !fitsNegImm12 && !arm64LogicalImm32(v))) ||
						(v > 0xFFFF && ^v > 0xFFFF && !arm64LogicalImm32(v)) {
						hasCand = true
					}
				} else if hasLoop {
					sv := int32(v)
					if sv < -2048 || sv > 2047 {
						hasCand = true
					}
				}
			}
		case OpConstI64:
			v := nd.Imm64
			if arch == ArchAMD64 {
				sv := int64(v)
				if sv < -0x80000000 || sv > 0x7FFFFFFF {
					hasCand = true
				}
			} else if arch == ArchARM64 {
				if v > 0xFFFF && ^v > 0xFFFF && !arm64LogicalImm64(v) {
					hasCand = true
				}
			} else {
				sv := int64(v)
				if sv < -2048 || sv > 2047 {
					hasCand = true
				}
			}
		case OpConstF32:
			if (nd.Imm64 & 0x7FFFFFFF) != 0 {
				hasCand = true
			}
		case OpConstF64:
			if (nd.Imm64 & 0x7FFFFFFFFFFFFFFF) != 0 {
				hasCand = true
			}
		}
	}
	if !hasCand {
		return
	}
	tmpMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(tmpMark)
	constUses := SlabMake[uint16](f.TmpSlab, n)
	constInLoop := SlabMake[bool](f.TmpSlab, n)
	constNeedsRegInLoop := SlabMake[bool](f.TmpSlab, n)
	constMulInLoop := SlabMake[uint16](f.TmpSlab, n)
	countUse := func(v uint16, inLoop bool) {
		if v == NoVal || int(v) >= n || !f.Nodes[v].Op.IsConst() {
			return
		}
		constUses[v]++
		if inLoop {
			constInLoop[v] = true
		}
	}
	markRegUse := func(v uint16, inLoop bool) {
		if !inLoop || v == NoVal || int(v) >= n {
			return
		}
		cn := &f.Nodes[v]
		if cn.Op == OpConstI32 {
			u := uint32(cn.Imm64)
			constMulInLoop[v]++
			if (u > 0xFFFF && ^u > 0xFFFF) || (u >= 3 && constMulInLoop[v] >= 2) {
				constNeedsRegInLoop[v] = true
			}
		} else if cn.Op == OpConstI64 {
			u := cn.Imm64
			constMulInLoop[v]++
			if (u > 0xFFFF && ^u > 0xFFFF) || (u >= 3 && constMulInLoop[v] >= 2) {
				constNeedsRegInLoop[v] = true
			}
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		inLoop := b.LoopDepth > 0
		if b.TermCond != NoVal {
			countUse(b.TermCond, inLoop)
		}
		for _, nid := range b.Phis {
			if f.Nodes[nid].Dead {
				continue
			}
			p := &f.Phis[f.Nodes[nid].Arg0]
			for i := uint16(0); i < p.InCount; i++ {
				inp := f.PhiInputs[p.InStart+uint32(i)]
				if inp.Pred != NoBlock {
					countUse(inp.Val, f.Blocks[inp.Pred].LoopDepth > 0)
				}
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			switch nd.Op {
			case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpReturn:
				for i := uint16(0); i < nd.Arg1; i++ {
					countUse(f.ExtraArgs[nd.Arg0+i], inLoop)
				}
			case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
				countUse(nd.Arg0, inLoop)
				countUse(nd.Arg1, inLoop)
				countUse(nd.Arg2, inLoop)
			case OpParam, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop:
			default:
				countUse(nd.Arg0, inLoop)
				if nd.Arg1 != NoVal && nd.Op != OpLoad && nd.Op != OpGlobalSet && nd.Op != OpSpillGap {
					countUse(nd.Arg1, inLoop)
				}
				if (nd.Op == OpLoad || nd.Op == OpStore) && nd.Sub&MemConstBaseFlag != 0 {
					countUse(nd.Arg2, inLoop)
				}
				if inLoop && arch == ArchARM64 {
					switch nd.Op {
					case OpI32Mul, OpI64Mul, OpI32Umulh, OpI64Umulh, OpI32Smulh, OpI64Smulh:
						markRegUse(nd.Arg0, true)
						markRegUse(nd.Arg1, true)
					}
				}
			}
		}
	}
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead || !nd.Op.IsConst() {
			continue
		}
		if !constInLoop[i] && constUses[i] < 2 {
			continue
		}
		switch nd.Op {
		case OpConstI32:
			if arch != ArchAMD64 {
				v := uint32(nd.Imm64)
				if arch == ArchARM64 {
					if constInLoop[i] {
						fitsImm12 := v <= 0xFFF || (v <= 0xFFF000 && (v&0xFFF) == 0)
						neg := uint32(-int32(v))
						fitsNegImm12 := neg <= 0xFFF || (neg <= 0xFFF000 && (neg&0xFFF) == 0)
						if constNeedsRegInLoop[i] || (!fitsImm12 && !fitsNegImm12 && !arm64LogicalImm32(v)) {
							nd.Remat = false
						}
					} else if constUses[i] >= 3 && v > 0xFFFF && ^v > 0xFFFF && !arm64LogicalImm32(v) {
						nd.Remat = false
					}
				} else if constInLoop[i] {
					sv := int32(v)
					if sv < -2048 || sv > 2047 {
						nd.Remat = false
					}
				}
			}
		case OpConstI64:
			v := nd.Imm64
			if arch == ArchAMD64 {
				sv := int64(v)
				if sv < -0x80000000 || sv > 0x7FFFFFFF {
					nd.Remat = false
				}
			} else if arch == ArchARM64 {
				if constNeedsRegInLoop[i] || (v > 0xFFFF && ^v > 0xFFFF && !arm64LogicalImm64(v)) {
					nd.Remat = false
				}
			} else {
				sv := int64(v)
				if sv < -2048 || sv > 2047 {
					nd.Remat = false
				}
			}
		case OpConstF32:
			if (nd.Imm64 & 0x7FFFFFFF) != 0 {
				nd.Remat = false
			}
		case OpConstF64:
			if (nd.Imm64 & 0x7FFFFFFFFFFFFFFF) != 0 {
				nd.Remat = false
			}
		}
	}
	// Hoist any non-remat constant sitting directly in a single-preheader loop
	// header out into its preheader so post-LICM passes (unrolling, divrem, dedup)
	// never emit `mov reg, #K` inside hot inner loops.
	if hasLoop && len(f.RPO) > 1 {
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if !b.IsLoopHdr || len(b.Preds) != 2 || len(b.Phis) > 8 {
				continue
			}
			var preID uint16 = NoBlock
			preCnt := 0
			for _, p := range b.Preds {
				if p != bid && int(p) < len(f.Blocks) && f.Blocks[p].LoopDepth < b.LoopDepth {
					preCnt++
					if f.Blocks[p].Term == TermJump && f.Blocks[p].Succ0 == bid {
						preID = p
					}
				}
			}
			if preCnt != 1 || preID == NoBlock {
				continue
			}
			hasHoist := false
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && nd.Op.IsConst() && !nd.Remat {
					hasHoist = true
					break
				}
			}
			if !hasHoist {
				continue
			}
			pre := &f.Blocks[preID]
			kept := b.Nodes[:0]
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && nd.Op.IsConst() && !nd.Remat {
					nd.Block = preID
					pre.Nodes = SlabAppendOne(f.Slab, pre.Nodes, nid)
					continue
				}
				kept = append(kept, nid)
			}
			b.Nodes = kept
		}
	}
}

// irKnownLZ32 returns a conservative lower bound on leading zero bits of a 32-bit
// unsigned SSA value (used for Rule E1 scaled UXTW #s addressing legality).

func (f *Func) elimRedundantZeroExt() {
	nNodes := len(f.Nodes)
	if nNodes == 0 {
		return
	}
	isZeroExt32 := func(nd *Node) bool {
		if nd.Dead || nd.Typ != MtI32 {
			return false
		}
		switch nd.Op {
		case OpLoad, OpMemSize,
			OpI32Add, OpI32Sub, OpI32Mul,
			OpI32And, OpI32Or, OpI32Xor,
			OpI32Shl, OpI32ShrS, OpI32ShrU, OpI32Rotl, OpI32Rotr,
			OpI32Clz, OpI32Ctz, OpI32Popcnt, OpI32Bswap,
			OpI32WrapI64, OpI32Extend8S, OpI32Extend16S,
			OpI32Eqz, OpI32Eq, OpI32Ne, OpI32LtS, OpI32LtU, OpI32GtS, OpI32GtU, OpI32LeS, OpI32LeU, OpI32GeS, OpI32GeU,
			OpI64Eqz, OpI64Eq, OpI64Ne, OpI64LtS, OpI64LtU, OpI64GtS, OpI64GtU, OpI64LeS, OpI64LeU, OpI64GeS, OpI64GeU,
			OpF32Eq, OpF32Ne, OpF32Lt, OpF32Gt, OpF32Le, OpF32Ge,
			OpF64Eq, OpF64Ne, OpF64Lt, OpF64Gt, OpF64Le, OpF64Ge,
			OpI32TruncF32S, OpI32TruncF32U, OpI32TruncF64S, OpI32TruncF64U,
			OpI32TruncSatF32S, OpI32TruncSatF32U, OpI32TruncSatF64S, OpI32TruncSatF64U,
			OpI32ReinterpretF32, OpV128Unary, OpV128Binary:
			return true
		}
		return false
	}
	// isNonNegZeroExt32 reports whether an MtI32 node is guaranteed both zero-extended
	// in bits 32..63 AND non-negative (bit 31 == 0), making i64.extend_i32_s a no-op.
	isNonNegZeroExt32 := func(nd *Node) bool {
		if nd.Dead || nd.Typ != MtI32 {
			return false
		}
		switch nd.Op {
		case OpLoad, OpGCV6StructGet, OpGCV6ArrayLoad:
			sub := nd.Sub &^ MemFlagMask
			return sub == MemI8U || sub == MemI16U
		case OpGCV6ArrayLen:
			return true
		case OpI32Clz, OpI32Ctz, OpI32Popcnt,
			OpI32Eqz, OpI32Eq, OpI32Ne, OpI32LtS, OpI32LtU, OpI32GtS, OpI32GtU, OpI32LeS, OpI32LeU, OpI32GeS, OpI32GeU,
			OpI64Eqz, OpI64Eq, OpI64Ne, OpI64LtS, OpI64LtU, OpI64GtS, OpI64GtU, OpI64LeS, OpI64LeU, OpI64GeS, OpI64GeU,
			OpF32Eq, OpF32Ne, OpF32Lt, OpF32Gt, OpF32Le, OpF32Ge,
			OpF64Eq, OpF64Ne, OpF64Lt, OpF64Gt, OpF64Le, OpF64Ge:
			return true
		case OpI32And:
			if nd.Arg1 != NoVal && int(nd.Arg1) < nNodes {
				c := &f.Nodes[nd.Arg1]
				if c.Op == OpConstI32 && (uint32(c.Imm64)&0x80000000) == 0 {
					return true
				}
			}
			if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
				c := &f.Nodes[nd.Arg0]
				if c.Op == OpConstI32 && (uint32(c.Imm64)&0x80000000) == 0 {
					return true
				}
			}
		case OpI32ShrU:
			if nd.Arg1 != NoVal && int(nd.Arg1) < nNodes {
				c := &f.Nodes[nd.Arg1]
				return c.Op == OpConstI32 && (c.Imm64&31) >= 1
			}
		case OpI32DivU:
			if nd.Arg1 != NoVal && int(nd.Arg1) < nNodes {
				c := &f.Nodes[nd.Arg1]
				return c.Op == OpConstI32 && uint32(c.Imm64) >= 2
			}
		case OpI32RemU:
			if nd.Arg1 != NoVal && int(nd.Arg1) < nNodes {
				c := &f.Nodes[nd.Arg1]
				d := uint32(c.Imm64)
				return c.Op == OpConstI32 && d > 0 && d <= 0x80000000
			}
		case OpV128Unary:
			return nd.Imm32 == 22 || nd.Imm32 == 25 || nd.Imm32 == 83 || nd.Imm32 == 99 || nd.Imm32 == 131 || nd.Imm32 == 163 || nd.Imm32 == 195 || nd.Imm32 == 196
		case OpV128Binary:
			return nd.Imm32 == 100 || nd.Imm32 == 132 || nd.Imm32 == 164
		}
		return false
	}
	// isZeroExt64To32 reports whether an MtI64 node is guaranteed to have bits 32..63
	// all zero, making i32.wrap_i64 a no-op on ARM64.
	isZeroExt64To32 := func(nd *Node) bool {
		if nd.Dead || nd.Typ != MtI64 {
			return false
		}
		switch nd.Op {
		case OpI64Clz, OpI64Ctz, OpI64Popcnt, OpI64ExtendI32U:
			return true
		case OpI64ShrU:
			if nd.Arg1 != NoVal && int(nd.Arg1) < nNodes {
				c := &f.Nodes[nd.Arg1]
				return c.Op == OpConstI64 && (c.Imm64&63) >= 32
			}
		case OpI64And:
			if nd.Arg1 != NoVal && int(nd.Arg1) < nNodes {
				c := &f.Nodes[nd.Arg1]
				if c.Op == OpConstI64 && c.Imm64 <= 0xFFFFFFFF {
					return true
				}
			}
			if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
				c := &f.Nodes[nd.Arg0]
				if c.Op == OpConstI64 && c.Imm64 <= 0xFFFFFFFF {
					return true
				}
			}
		case OpI64DivU:
			if nd.Arg1 != NoVal && int(nd.Arg1) < nNodes {
				c := &f.Nodes[nd.Arg1]
				return c.Op == OpConstI64 && c.Imm64 >= 0x1_0000_0000
			}
		case OpI64RemU:
			if nd.Arg1 != NoVal && int(nd.Arg1) < nNodes {
				c := &f.Nodes[nd.Arg1]
				return c.Op == OpConstI64 && c.Imm64 > 0 && c.Imm64 <= 0x1_0000_0000
			}
		case OpLoad, OpGCV6StructGet, OpGCV6ArrayLoad:
			sub := nd.Sub &^ MemFlagMask
			return sub == MemI8U || sub == MemI16U || sub == MemI32U
		}
		return false
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	var remap []uint16
	var wrapRemap []bool
	nRemap := 0
	nWrap := 0
	setRemap := func(nid uint16, dst uint16) {
		if remap == nil {
			remap = SlabMakeNoZero[uint16](f.TmpSlab, nNodes)
			for i := range remap {
				remap[i] = NoVal
			}
		}
		if remap[nid] == NoVal {
			nRemap++
		}
		remap[nid] = dst
	}
	clearRemap := func(nid uint16) {
		if int(nid) < len(remap) && remap[nid] != NoVal {
			remap[nid] = NoVal
			nRemap--
		}
	}
	for nid := 0; nid < nNodes; nid++ {
		nd := &f.Nodes[nid]
		if nd.Dead || nd.Arg0 == NoVal || int(nd.Arg0) >= nNodes {
			continue
		}
		if nd.Op == OpI64ExtendI32U && isZeroExt32(&f.Nodes[nd.Arg0]) {
			setRemap(uint16(nid), nd.Arg0)
		} else if nd.Op == OpI64ExtendI32S && isNonNegZeroExt32(&f.Nodes[nd.Arg0]) {
			setRemap(uint16(nid), nd.Arg0)
		} else if nd.Op == OpI32WrapI64 {
			src := &f.Nodes[nd.Arg0]
			// Narrow i32.wrap_i64(i64.shl(x, C)) -> i32.shl(x, C) for 1 <= C <= 31 so
			// ARM64 can emit a single 32-bit shift or fuse into ADD/SUB shifted operand.
			if !src.Dead && src.Op == OpI64Shl && src.Arg0 != NoVal && src.Arg1 != NoVal &&
				int(src.Arg0) < nNodes && int(src.Arg1) < nNodes &&
				!f.Nodes[src.Arg0].Op.IsConst() && f.Nodes[src.Arg1].Op == OpConstI64 &&
				len(f.Nodes)+1 < int(NoVal) {
				sh := f.Nodes[src.Arg1].Imm64 & 63
				if sh >= 1 && sh <= 31 {
					cID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpConstI32, Typ: MtI32, Imm64: sh, Remat: true,
							Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Block: nd.Block,
						})
					nd = &f.Nodes[nid]
					nd.Op = OpI32Shl
					nd.Arg0 = src.Arg0
					nd.Arg1 = cID
					continue
				}
			}
			if isZeroExt64To32(src) {
				setRemap(uint16(nid), nd.Arg0)
				if wrapRemap == nil {
					wrapRemap = SlabMake[bool](f.TmpSlab, nNodes)
				}
				if !wrapRemap[nid] {
					wrapRemap[nid] = true
					nWrap++
				}
			}
		}
	}
	if nRemap == 0 {
		return
	}
	// OpGlobalSet inspects arg0.typ to pick st64 vs st32; keep any remapped node
	// consumed by OpGlobalSet untouched. For i32.wrap_i64 -> MtI64 remaps, also
	// keep nodes consumed by termCond/call/return untouched so their MtI32 type
	// remains intact for downstream passes.
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if nWrap > 0 && b.TermCond != NoVal && int(b.TermCond) < nNodes && wrapRemap[b.TermCond] {
			clearRemap(b.TermCond)
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpGlobalSet {
				clearRemap(nd.Arg0)
			} else if nWrap > 0 && (nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpTailCall || nd.Op == OpThrow || nd.Op == OpReturn) {
				for k := uint16(0); k < nd.Arg1; k++ {
					v := f.ExtraArgs[nd.Arg0+k]
					if int(v) < nNodes && wrapRemap[v] {
						clearRemap(v)
					}
				}
			}
		}
	}
	if nRemap == 0 {
		return
	}
	sub := func(v uint16) uint16 {
		for int(v) < nNodes {
			nv := remap[v]
			if nv == NoVal {
				return v
			}
			v = nv
		}
		return v
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			b.TermCond = sub(b.TermCond)
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.RemapNodeArgs(nd, sub)
		}
	}
	for pi := range f.Phis {
		p := &f.Phis[pi]
		if f.Nodes[p.ValID].Dead {
			continue
		}
		for k := uint16(0); k < p.InCount; k++ {
			inp := &f.PhiInputs[p.InStart+uint32(k)]
			inp.Val = sub(inp.Val)
		}
	}
	for nid := 0; nid < nNodes; nid++ {
		if remap[nid] != NoVal {
			f.Nodes[nid].Dead = true
		}
	}
}

// peepholeUmulh recognizes LLVM's standard 16-instruction software 64x64->128-bit
// unsigned multiply idiom (a_hi*b_hi + (a_hi*b_lo)>>32 + (a_lo*b_hi)>>32 + carry>>32)
// and rewrites the high 64-bit result to a single OpI64Umulh(a, b) (and matching
// low 64-bit reconstruction to OpI64Mul(a, b)). Subsequent runDCE deletes all 14
// intermediate half-product nodes.

func (f *Func) dedupConstants() bool {
	if len(f.Blocks) == 0 || len(f.Nodes) == 0 {
		return false
	}
	type constEntry struct {
		bits   uint64
		bitsHi uint64
		nid    uint16
		op     Op
		used   bool
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	nNodes := len(f.Nodes)
	var remap []uint16
	hasRemap := false
	setRemap := func(oldV, newV uint16) {
		if remap == nil {
			remap = SlabMakeNoZero[uint16](f.TmpSlab, nNodes)
			for i := range remap {
				remap[i] = NoVal
			}
		}
		remap[oldV] = newV
		hasRemap = true
	}
	allocTable := func(n int) []constEntry {
		sz := 16
		for sz < n*2 {
			sz <<= 1
		}
		return SlabMake[constEntry](f.TmpSlab, sz)
	}
	lookupTable := func(tbl []constEntry, op Op, bits, bitsHi uint64) (uint16, bool) {
		mask := uint64(len(tbl) - 1)
		h := (bits ^ (bits >> 33) ^ (bitsHi * 0x517cc1b727220a95) ^ uint64(op)*0x9e3779b97f4a7c15) & mask
		for range len(tbl) {
			e := &tbl[h]
			if !e.used {
				return NoVal, false
			}
			if e.op == op && e.bits == bits && e.bitsHi == bitsHi {
				return e.nid, true
			}
			h = (h + 1) & mask
		}
		return NoVal, false
	}
	insertTable := func(tbl []constEntry, op Op, bits, bitsHi uint64, nid uint16) (uint16, bool) {
		mask := uint64(len(tbl) - 1)
		h := (bits ^ (bits >> 33) ^ (bitsHi * 0x517cc1b727220a95) ^ uint64(op)*0x9e3779b97f4a7c15) & mask
		for range len(tbl) {
			e := &tbl[h]
			if !e.used {
				*e = constEntry{bits: bits, bitsHi: bitsHi, nid: nid, op: op, used: true}
				return NoVal, false
			}
			if e.op == op && e.bits == bits && e.bitsHi == bitsHi {
				return e.nid, true
			}
			h = (h + 1) & mask
		}
		return NoVal, false
	}
	var entryTbl []constEntry
	var blkTbl []constEntry
	scanBlock := func(bid uint16, isEntry bool) {
		b := &f.Blocks[bid]
		nNonRemat := 0
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && !nd.Remat && (nd.Op.IsConst() || nd.Op == OpConstV128) {
				nNonRemat++
			}
		}
		if nNonRemat == 0 {
			return
		}
		var curBlkTbl []constEntry
		if isEntry {
			entryTbl = allocTable(nNonRemat)
		} else if nNonRemat >= 2 {
			if len(blkTbl) < nNonRemat*2 {
				blkTbl = allocTable(nNonRemat)
			} else {
				clear(blkTbl)
			}
			curBlkTbl = blkTbl
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Remat || (!nd.Op.IsConst() && nd.Op != OpConstV128) {
				continue
			}
			lo, hi := nd.Imm64, uint64(0)
			if nd.Op == OpConstV128 {
				if int(nd.Imm32) >= len(f.V128Consts) {
					continue
				}
				c := f.V128Consts[nd.Imm32]
				lo, hi = c[0], c[1]
			}
			if !isEntry && entryTbl != nil {
				if prev, ok := lookupTable(entryTbl, nd.Op, lo, hi); ok {
					setRemap(nid, prev)
					nd.Dead = true
					continue
				}
			}
			tbl := curBlkTbl
			if isEntry {
				tbl = entryTbl
			}
			if tbl != nil {
				if prev, ok := insertTable(tbl, nd.Op, lo, hi, nid); ok {
					setRemap(nid, prev)
					nd.Dead = true
				}
			}
		}
	}
	scanBlock(0, true)
	for _, bid := range f.RPO {
		if bid != 0 {
			scanBlock(bid, false)
		}
	}
	if !hasRemap {
		return false
	}
	sub := func(v uint16) uint16 {
		for int(v) < nNodes {
			nv := remap[v]
			if nv == NoVal {
				return v
			}
			v = nv
		}
		return v
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			b.TermCond = sub(b.TermCond)
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() || nd.Op == OpParam || nd.Op == OpPhi || nd.Op == OpNop {
				continue
			}
			f.RemapNodeArgs(nd, sub)
		}
	}
	for pi := range f.Phis {
		p := &f.Phis[pi]
		if f.Nodes[p.ValID].Dead {
			continue
		}
		for k := uint16(0); k < p.InCount; k++ {
			inp := &f.PhiInputs[p.InStart+uint32(k)]
			inp.Val = sub(inp.Val)
		}
	}
	return true
}

// promoteLoopGlobals promotes read-modify-write Wasm globals inside an innermost
// call-free loop (including multi-block loops with if/else diamonds) into register
// Phis, eliminating 3-load pointer-chasing OpGlobalGet chains while keeping
// OpGlobalSet write-through for exact trap semantics.
func (f *Func) promoteLoopGlobals(
	hdrID, preID uint16,
	hdrRPO int,
	natBlks []uint16,
	rpoIdx []int,
	dominates func(a, b uint16) bool,
	calleeClobbers []CalleeClobber,
) {
	hdr := &f.Blocks[hdrID]
	pre := &f.Blocks[preID]
	if len(natBlks) == 0 || len(natBlks) > 96 || len(f.Nodes) >= MaxNodes-64 || len(f.Phis) >= 65500 {
		return
	}
	// Build a local membership set and verify acyclic innermost loop body
	// (no nested sub-loops and every non-header pred is strictly earlier in RPO).
	var bodyBuf [96]uint16
	bodyRPO := append(bodyBuf[:0], natBlks...)
	sortInPlace(len(bodyRPO), func(i, j int) bool { return rpoIdx[bodyRPO[i]] < rpoIdx[bodyRPO[j]] }, func(i, j int) { bodyRPO[i], bodyRPO[j] = bodyRPO[j], bodyRPO[i] })
	if bodyRPO[0] != hdrID {
		return
	}
	posInBody := func(bid uint16) int {
		for i, b := range bodyRPO {
			if b == bid {
				return i
			}
		}
		return -1
	}
	for i := 1; i < len(bodyRPO); i++ {
		bid := bodyRPO[i]
		b := &f.Blocks[bid]
		if b.IsLoopHdr {
			return
		}
		for _, p := range b.Preds {
			if rpoIdx[p] < 0 {
				continue
			}
			pi := posInBody(p)
			if pi < 0 || pi >= i {
				return
			}
		}
	}
	var backPredsBuf [4]uint16
	backPreds := backPredsBuf[:0]
	hasPre := false
	for _, p := range hdr.Preds {
		if rpoIdx[p] < 0 {
			continue
		}
		if p == preID {
			hasPre = true
		} else if posInBody(p) >= 0 {
			backPreds = append(backPreds, p)
		} else {
			return
		}
	}
	if !hasPre || len(backPreds) == 0 {
		return
	}

	type gStat struct {
		g    uint32
		gets int
		sets int
		typ  MachineType
	}
	var stats []gStat
	for _, bid := range bodyRPO {
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpGlobalGet && nd.Op != OpGlobalSet) {
				continue
			}
			g := nd.Imm32
			idx := -1
			for k := range stats {
				if stats[k].g == g {
					idx = k
					break
				}
			}
			if idx < 0 {
				typ := nd.Typ
				if nd.Op == OpGlobalSet {
					typ = f.Nodes[nd.Arg0].Typ
				}
				idx = len(stats)
				stats = append(stats, gStat{g: g, typ: typ})
			}
			if nd.Op == OpGlobalGet {
				stats[idx].gets++
			} else {
				stats[idx].sets++
			}
		}
	}
	if len(stats) == 0 {
		return
	}
	sortInPlace(len(stats), func(i, j int) bool {
		ci, cj := stats[i].gets+stats[i].sets, stats[j].gets+stats[j].sets
		if ci != cj {
			return ci > cj
		}
		return stats[i].g < stats[j].g
	}, func(i, j int) { stats[i], stats[j] = stats[j], stats[i] })

	type gRemapPair struct{ old, new uint16 }
	var remap []gRemapPair
	lookupRemap := func(v uint16) uint16 {
		for steps := 0; steps < len(remap); steps++ {
			progressed := false
			for _, p := range remap {
				if p.old == v && p.new != v {
					v = p.new
					progressed = true
					break
				}
			}
			if !progressed {
				break
			}
		}
		return v
	}

	callMayWriteGlobal := func(nd *Node, g uint32) bool {
		if nd.Op == OpCall {
			tgt := int(nd.Imm32)
			if tgt >= 0 && tgt < len(calleeClobbers) && calleeClobbers[tgt].GlobalsValid {
				if g < 64 {
					return (calleeClobbers[tgt].WrittenGlobals & (1 << g)) != 0
				}
				return calleeClobbers[tgt].WritesHighGlobal
			}
		}
		return true
	}

	totalCalls := 0
	for _, bid := range bodyRPO {
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpCall || nd.Op == OpCallIndirect {
				totalCalls++
			}
		}
	}
	if totalCalls > 16 {
		return
	}

	gpPromoted, fpPromoted := 0, 0
	var blkOut [96]uint16
	for _, st := range stats {
		if st.gets == 0 || st.sets == 0 {
			continue
		}
		// Skip promoting a global if the loop header itself unconditionally calls a
		// function that may overwrite it on every iteration.
		hdrClobbersG := false
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && (nd.Op == OpCall || nd.Op == OpCallIndirect) && callMayWriteGlobal(nd, st.g) {
				hdrClobbersG = true
				break
			}
		}
		if hdrClobbersG {
			continue
		}
		if (st.typ).IsFPBank() {
			if fpPromoted >= 6 {
				continue
			}
		} else {
			if gpPromoted >= 6 {
				continue
			}
		}
		if len(f.Nodes)+len(bodyRPO)+totalCalls+4 >= MaxNodes || len(f.Phis)+len(bodyRPO)+2 >= 65530 {
			break
		}
		g := st.g
		// 1. Hoist initial global.get to preheader and create header Phi.
		initID := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{
				Op: OpGlobalGet, Typ: st.typ, Imm32: g, Block: preID,
				PhysReg: RegNone, HomeSlot: NoSlot,
			})
		pre.Nodes = SlabAppendOne(f.Slab,

			pre.Nodes, initID)

		pIdx := len(f.Phis)
		inStart := uint32(len(f.PhiInputs))
		f.PhiInputs = SlabAppendOne(f.Slab,

			f.PhiInputs, PhiInput{Pred: preID, Val: initID})
		for _, bp := range backPreds {
			f.PhiInputs = SlabAppendOne(f.Slab,

				f.PhiInputs, PhiInput{Pred: bp, Val: NoVal})
		}
		inCnt := uint16(1 + len(backPreds))
		phiID := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{
				Op: OpPhi, Typ: st.typ, Arg0: uint16(pIdx), Block: hdrID,
				PhysReg: RegNone, HomeSlot: NoSlot,
			})
		hdr.Phis = SlabAppendOne(f.Slab,

			hdr.Phis, phiID)
		f.Phis = SlabAppendOne(f.Slab,

			f.Phis, PhiDesc{
				ValID: phiID, Local: 0xFFFF, Typ: st.typ, Block: hdrID,
				InStart: inStart, InCount: inCnt, InCap: inCnt,
			})

		// 2. Walk loop blocks in RPO order, inserting merge Phis at multi-pred joins.
		for bi, bid := range bodyRPO {
			b := &f.Blocks[bid]
			var curVal uint16
			if bi == 0 {
				curVal = phiID
			} else {
				firstVal := NoVal
				allSame := true
				var inPredsBuf [8]PhiInput
				inPreds := inPredsBuf[:0]
				for _, p := range b.Preds {
					if rpoIdx[p] < 0 {
						continue
					}
					pi := posInBody(p)
					pv := blkOut[pi]
					inPreds = append(inPreds, PhiInput{Pred: p, Val: pv})
					if firstVal == NoVal {
						firstVal = pv
					} else if pv != firstVal {
						allSame = false
					}
				}
				if allSame || len(inPreds) <= 1 {
					curVal = firstVal
				} else {
					mpIdx := len(f.Phis)
					mStart := uint32(len(f.PhiInputs))
					f.PhiInputs = SlabAppendSlice(f.Slab,

						f.PhiInputs, inPreds)
					mCnt := uint16(len(inPreds))
					mPhiID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpPhi, Typ: st.typ, Arg0: uint16(mpIdx), Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot,
						})
					b.Phis = SlabAppendOne(f.Slab,

						b.Phis, mPhiID)
					f.Phis = SlabAppendOne(f.Slab,

						f.Phis, PhiDesc{
							ValID: mPhiID, Local: 0xFFFF, Typ: st.typ, Block: bid,
							InStart: mStart, InCount: mCnt, InCap: mCnt,
						})
					curVal = mPhiID
				}
			}
			for ni := 0; ni < len(b.Nodes); ni++ {
				nid := b.Nodes[ni]
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				if nd.Op == OpCall || nd.Op == OpCallIndirect {
					if callMayWriteGlobal(nd, g) {
						reID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpGlobalGet, Typ: st.typ, Imm32: g, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						b.Nodes = SlabAppendOne(f.Slab,

							b.Nodes, 0)
						copy(b.Nodes[ni+2:], b.Nodes[ni+1:len(b.Nodes)-1])
						b.Nodes[ni+1] = reID
						ni++
						curVal = reID
					}
					continue
				}
				if nd.Imm32 != g {
					continue
				}
				if nd.Op == OpGlobalGet {
					remap = append(remap, gRemapPair{old: nid, new: curVal})
					nd.Dead = true
				} else if nd.Op == OpGlobalSet {
					v := lookupRemap(nd.Arg0)
					nd.Arg0 = v
					curVal = v
				}
			}
			blkOut[bi] = curVal
		}
		for k, bp := range backPreds {
			f.PhiInputs[inStart+1+uint32(k)].Val = blkOut[posInBody(bp)]
		}
		if (st.typ).IsFPBank() {
			fpPromoted++
		} else {
			gpPromoted++
		}
	}
	if len(remap) == 0 {
		return
	}
	for _, bid := range f.RPO[hdrRPO:] {
		if !dominates(hdrID, bid) {
			continue
		}
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			b.TermCond = lookupRemap(b.TermCond)
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() || nd.Op == OpParam || nd.Op == OpPhi || nd.Op == OpNop {
				continue
			}
			f.RemapNodeArgs(nd, lookupRemap)
		}
	}
	for pi := range f.Phis {
		p := &f.Phis[pi]
		if f.Nodes[p.ValID].Dead {
			continue
		}
		for k := uint16(0); k < p.InCount; k++ {
			inp := &f.PhiInputs[p.InStart+uint32(k)]
			inp.Val = lookupRemap(inp.Val)
		}
	}
}

// lowerLoopConstDivRem lowers in-loop unsigned division/remainder by non-power-of-2
// constants into explicit SSA magic multiplications (OpI32Umulh / OpI64Umulh +
// hoisted magic/divisor constants + MSUB). Enables runLICM to hoist magic constants
// out of loops and shares the quotient when a loop computes both x/d and x%d.

type sparseMemEntry struct {
	addr    uint16
	base    uint16
	valID   uint16
	addC    uint32
	off     uint32
	sz      uint32
	flags   uint8
	sub     uint8
	typ     MachineType
	isConst bool
	isStore bool
}

type sparseMemStore struct {
	addr    uint16
	base    uint16
	addC    uint32
	off     uint32
	sz      uint32
	flags   uint8
	isConst bool
}

type sparseBlkSnap struct {
	outStart   uint32
	storeStart uint32
	outCount   uint16
	storeCount uint16
	hasBarrier bool
	visited    bool
}

func (f *Func) forwardDominatedLoads() {
	if len(f.Nodes) < 4 || len(f.Nodes) >= MaxNodes-16 {
		return
	}
	if f.OpFlags != 0 && f.OpFlags&FlagMem == 0 {
		return
	}
	isMemBarrier := func(nd *Node) bool {
		switch nd.Op {
		case OpCall:
			tgt := int(nd.Imm32)
			if tgt >= 0 && tgt < len(f.CalleeClobbers) && f.CalleeClobbers[tgt].NoMemWrite {
				return false
			}
			return true
		case OpCallIndirect, OpMemCopy, OpMemFill, OpMemGrow:
			return true
		}
		return false
	}
	decompAddr := func(v uint16) (base uint16, addC uint32, isConst bool) {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return v, 0, false
		}
		vn := &f.Nodes[v]
		if vn.Op == OpConstI32 {
			return NoVal, uint32(vn.Imm64), true
		}
		if f.MemAddr64 {
			if vn.Op == OpConstI64 && vn.Imm64 <= 0x7FFF_FFFF {
				return NoVal, uint32(vn.Imm64), true
			}
			if vn.Op == OpI64Add {
				if vn.Arg1 != NoVal && f.Nodes[vn.Arg1].Op == OpConstI64 && f.Nodes[vn.Arg1].Imm64 <= 0x7FFF_FFFF {
					return vn.Arg0, uint32(f.Nodes[vn.Arg1].Imm64), false
				}
				if vn.Arg0 != NoVal && f.Nodes[vn.Arg0].Op == OpConstI64 && f.Nodes[vn.Arg0].Imm64 <= 0x7FFF_FFFF {
					return vn.Arg1, uint32(f.Nodes[vn.Arg0].Imm64), false
				}
			}
			return v, 0, false
		}
		if vn.Op == OpI32Add {
			if vn.Arg1 != NoVal && f.Nodes[vn.Arg1].Op == OpConstI32 {
				return vn.Arg0, uint32(f.Nodes[vn.Arg1].Imm64), false
			}
			if vn.Arg0 != NoVal && f.Nodes[vn.Arg0].Op == OpConstI32 {
				return vn.Arg1, uint32(f.Nodes[vn.Arg0].Imm64), false
			}
		} else if vn.Op == OpI32Sub && vn.Arg1 != NoVal && f.Nodes[vn.Arg1].Op == OpConstI32 {
			return vn.Arg0, uint32(-int32(f.Nodes[vn.Arg1].Imm64)), false
		}
		return v, 0, false
	}
	var writtenGlobals uint64
	if !f.HasAnyCall {
		for i := range f.Nodes {
			nd := &f.Nodes[i]
			if !nd.Dead && nd.Op == OpGlobalSet && nd.Imm32 < 64 {
				writtenGlobals |= 1 << nd.Imm32
			}
		}
	}
	var sameExpr func(a, b uint16, depth int) bool
	sameExpr = func(a, b uint16, depth int) bool {
		if a == b {
			return true
		}
		if depth <= 0 || a == NoVal || b == NoVal || int(a) >= len(f.Nodes) || int(b) >= len(f.Nodes) {
			return false
		}
		na, nb := &f.Nodes[a], &f.Nodes[b]
		if na.Dead || nb.Dead || na.Op != nb.Op {
			return false
		}
		switch na.Op {
		case OpConstI32:
			return uint32(na.Imm64) == uint32(nb.Imm64)
		case OpConstI64:
			return na.Imm64 == nb.Imm64
		case OpGlobalGet:
			if na.Imm32 != nb.Imm32 {
				return false
			}
			if na.Sub != 0 && nb.Sub != 0 {
				return true
			}
			return !f.HasAnyCall && na.Imm32 < 64 && (writtenGlobals&(1<<na.Imm32)) == 0
		case OpCopy:
			return sameExpr(na.Arg0, nb.Arg0, depth-1)
		case OpI32Add, OpI32Mul, OpI32And, OpI32Or, OpI32Xor,
			OpI64Add, OpI64Mul, OpI64And, OpI64Or, OpI64Xor:
			return (sameExpr(na.Arg0, nb.Arg0, depth-1) && sameExpr(na.Arg1, nb.Arg1, depth-1)) ||
				(sameExpr(na.Arg0, nb.Arg1, depth-1) && sameExpr(na.Arg1, nb.Arg0, depth-1))
		case OpI32Sub, OpI32Shl, OpI32ShrU, OpI32ShrS,
			OpI64Sub, OpI64Shl, OpI64ShrU, OpI64ShrS:
			return sameExpr(na.Arg0, nb.Arg0, depth-1) && sameExpr(na.Arg1, nb.Arg1, depth-1)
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
	sameDecomp := func(addrA, ba uint16, ca uint32, isCA bool, offA uint32, addrB, bb uint16, cb uint32, isCB bool, offB uint32) bool {
		if addrA == addrB && offA == offB {
			return true
		}
		if isCA && isCB {
			return uint64(ca)+uint64(offA) == uint64(cb)+uint64(offB)
		}
		if !isCA && !isCB && ca == cb && offA == offB && sameExpr(ba, bb, 5) {
			return true
		}
		return false
	}
	disjointDecomp := func(addrA, ba uint16, ca uint32, isCA bool, offA, szA uint32, addrB, bb uint16, cb uint32, isCB bool, offB, szB uint32) bool {
		if addrA == addrB {
			sA, eA := uint64(offA), uint64(offA)+uint64(szA)
			sB, eB := uint64(offB), uint64(offB)+uint64(szB)
			return eA <= sB || eB <= sA
		}
		if isCA && isCB {
			sA, eA := uint64(ca)+uint64(offA), uint64(ca)+uint64(offA)+uint64(szA)
			sB, eB := uint64(cb)+uint64(offB), uint64(cb)+uint64(offB)+uint64(szB)
			return eA <= sB || eB <= sA
		}
		if !isCA && !isCB && (ba == bb || sameExpr(ba, bb, 3)) {
			if f.MemAddr64 {
				sA := uint64(ca) + uint64(offA)
				eA := sA + uint64(szA)
				sB := uint64(cb) + uint64(offB)
				eB := sB + uint64(szB)
				return eA <= sB || eB <= sA
			}
			// Guard against 32-bit wrap: when offA == 0 && offB == 0, modular distance
			// handles any base + const; when imm offsets are present, require no 32-bit
			// addition overflow on ca+offA and cb+offB (all small struct/stack offsets).
			if offA == 0 && offB == 0 {
				dAB := cb - ca
				dBA := ca - cb
				return dAB >= szA && dBA >= szB
			}
			tA := uint64(ca) + uint64(offA)
			tB := uint64(cb) + uint64(offB)
			if tA < 0x100000000 && tB < 0x100000000 && tA+uint64(szA) < 0x100000000 && tB+uint64(szB) < 0x100000000 {
				dAB := uint32(tB) - uint32(tA)
				dBA := uint32(tA) - uint32(tB)
				return dAB >= szA && dBA >= szB
			}
		}
		return false
	}

	const maxCurEntries = 32
	multiBlock := len(f.RPO) > 1
	var snaps []sparseBlkSnap
	var outPool []sparseMemEntry
	var storePool []sparseMemStore
	if multiBlock {
		if f.TmpSlab != nil {
			tmpMark := f.TmpSlab.Mark()
			defer f.TmpSlab.Rewind(tmpMark)
		}
		snaps = SlabMake[sparseBlkSnap](f.TmpSlab, len(f.Blocks))
		outPool = SlabMake[sparseMemEntry](f.TmpSlab, 0)
		storePool = SlabMake[sparseMemStore](f.TmpSlab, 0)
	}

	var cur [maxCurEntries]sparseMemEntry
	filterByStores := func(curLen int, stores []sparseMemStore) int {
		if curLen == 0 || len(stores) == 0 {
			return curLen
		}
		w := 0
		for i := 0; i < curLen; i++ {
			e := &cur[i]
			keep := true
			for j := range stores {
				st := &stores[j]
				if st.flags != e.flags || !disjointDecomp(st.addr, st.base, st.addC, st.isConst, st.off, st.sz, e.addr, e.base, e.addC, e.isConst, e.off, e.sz) {
					keep = false
					break
				}
			}
			if keep {
				if w != i {
					cur[w] = *e
				}
				w++
			}
		}
		return w
	}

	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		curLen := 0
		if multiBlock && !b.IsLoopHdr {
			if len(b.Preds) == 1 {
				p := b.Preds[0]
				if p != bid && int(p) < len(snaps) && snaps[p].visited {
					ps := &snaps[p]
					if ps.outCount > 0 {
						n := int(ps.outCount)
						if n > maxCurEntries {
							n = maxCurEntries
						}
						copy(cur[:n], outPool[ps.outStart:ps.outStart+uint32(n)])
						curLen = n
					}
				}
			} else if len(b.Preds) == 2 {
				p0, p1 := b.Preds[0], b.Preds[1]
				if p0 != bid && p1 != bid && int(p0) < len(snaps) && int(p1) < len(snaps) && snaps[p0].visited && snaps[p1].visited {
					b0, b1 := &f.Blocks[p0], &f.Blocks[p1]
					s0, s1 := &snaps[p0], &snaps[p1]
					if len(b1.Preds) == 1 && b1.Preds[0] == p0 && !b1.IsLoopHdr && !s1.hasBarrier {
						if s0.outCount > 0 {
							n := int(s0.outCount)
							copy(cur[:n], outPool[s0.outStart:s0.outStart+uint32(n)])
							curLen = filterByStores(n, storePool[s1.storeStart:s1.storeStart+uint32(s1.storeCount)])
						}
					} else if len(b0.Preds) == 1 && b0.Preds[0] == p1 && !b0.IsLoopHdr && !s0.hasBarrier {
						if s1.outCount > 0 {
							n := int(s1.outCount)
							copy(cur[:n], outPool[s1.outStart:s1.outStart+uint32(n)])
							curLen = filterByStores(n, storePool[s0.storeStart:s0.storeStart+uint32(s0.storeCount)])
						}
					} else if len(b0.Preds) == 1 && len(b1.Preds) == 1 && b0.Preds[0] == b1.Preds[0] &&
						b0.Preds[0] != bid && !b0.IsLoopHdr && !b1.IsLoopHdr && !s0.hasBarrier && !s1.hasBarrier {
						d := b0.Preds[0]
						if int(d) < len(snaps) && snaps[d].visited && snaps[d].outCount > 0 {
							sd := &snaps[d]
							n := int(sd.outCount)
							copy(cur[:n], outPool[sd.outStart:sd.outStart+uint32(n)])
							curLen = filterByStores(n, storePool[s0.storeStart:s0.storeStart+uint32(s0.storeCount)])
							curLen = filterByStores(curLen, storePool[s1.storeStart:s1.storeStart+uint32(s1.storeCount)])
						}
					}
				}
			}
		}

		hasBarrier := false
		storeStart := uint32(len(storePool))
		for idx := 0; idx < len(b.Nodes); idx++ {
			if len(f.Nodes) >= MaxNodes-8 {
				return
			}
			nid := b.Nodes[idx]
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if isMemBarrier(nd) {
				curLen = 0
				hasBarrier = true
				continue
			}
			if nd.Op == OpStore {
				stFlags := nd.Sub & MemFlagMask
				stSub := nd.Sub &^ MemFlagMask
				stSz := uint32(MemSizeBytes(stSub))
				stAddr := nd.Arg0
				stOff := nd.Imm32
				stBase, stAddC, stIsConst := decompAddr(stAddr)
				if multiBlock && !hasBarrier {
					storePool = SlabAppendOne(f.TmpSlab, storePool, sparseMemStore{
						addr: stAddr, base: stBase, addC: stAddC, off: stOff, sz: stSz, flags: stFlags, isConst: stIsConst,
					})
				}
				w := 0
				for i := 0; i < curLen; i++ {
					e := &cur[i]
					if e.flags == stFlags && disjointDecomp(stAddr, stBase, stAddC, stIsConst, stOff, stSz, e.addr, e.base, e.addC, e.isConst, e.off, e.sz) {
						if w != i {
							cur[w] = *e
						}
						w++
					}
				}
				curLen = w
				if (stFlags == 0 || stFlags == MemHostBaseFlag) && nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) {
					entry := sparseMemEntry{
						addr:    stAddr,
						base:    stBase,
						valID:   nd.Arg1,
						addC:    stAddC,
						off:     stOff,
						sz:      stSz,
						flags:   stFlags,
						sub:     stSub,
						typ:     f.Nodes[nd.Arg1].Typ,
						isConst: stIsConst,
						isStore: true,
					}
					if curLen == maxCurEntries {
						copy(cur[:maxCurEntries-1], cur[1:maxCurEntries])
						cur[maxCurEntries-1] = entry
					} else {
						cur[curLen] = entry
						curLen++
					}
				}
				continue
			}
			if nd.Op != OpLoad || nd.Arg0 == NoVal {
				continue
			}
			loadFlags := nd.Sub & MemFlagMask
			if loadFlags != 0 && loadFlags != MemHostBaseFlag {
				continue
			}
			loadSub := nd.Sub &^ MemFlagMask
			loadSz := uint32(MemSizeBytes(loadSub))
			loadAddr := nd.Arg0
			loadOff := nd.Imm32
			loadTyp := nd.Typ
			ldBase, ldAddC, ldIsConst := decompAddr(loadAddr)

			var matchID uint16 = NoVal
			var matchSub uint8
			matchIsStore := false
			for i := curLen - 1; i >= 0; i-- {
				e := &cur[i]
				if e.flags != loadFlags {
					continue
				}
				if !sameDecomp(e.addr, e.base, e.addC, e.isConst, e.off, loadAddr, ldBase, ldAddC, ldIsConst, loadOff) {
					continue
				}
				if e.isStore {
					if e.typ == loadTyp {
						if e.sub == loadSub && (e.sub == MemI32 || e.sub == MemI64 || e.sub == MemF32 || e.sub == MemF64 || e.sub == MemV128) {
							matchID = e.valID
							matchSub = e.sub
							matchIsStore = true
						} else if loadTyp == MtI32 && (((e.sub == MemI8U || e.sub == MemI8S) && (loadSub == MemI8U || loadSub == MemI8S)) ||
							((e.sub == MemI16U || e.sub == MemI16S) && (loadSub == MemI16U || loadSub == MemI16S))) {
							matchID = e.valID
							matchSub = MemI32
							matchIsStore = false
						}
					}
					break
				}
				if e.sub == loadSub && e.typ == loadTyp {
					matchID = e.valID
					matchSub = e.sub
					break
				}
				if e.sub == MemI64 && (loadSub == MemI32 || loadSub == MemI16U || loadSub == MemI8U || loadSub == MemI16S || loadSub == MemI8S) && loadTyp == MtI32 {
					matchID = e.valID
					matchSub = e.sub
					break
				}
				if e.sub == MemI32 && (loadSub == MemI16U || loadSub == MemI8U || loadSub == MemI16S || loadSub == MemI8S) && loadTyp == MtI32 {
					matchID = e.valID
					matchSub = e.sub
					break
				}
			}

			if matchID == NoVal {
				// Forward speculative select-guarded loads produced by ifConvertDiamonds:
				// load2 = load(select(tAddr, fAddr, cond)) used exclusively as arg0 of
				// select(load2, _, cond), when an earlier load1 in the same block already
				// loaded tAddr under a condition implied by cond (and fAddr was also loaded).
				if int(loadAddr) < len(f.Nodes) && f.Nodes[loadAddr].Op == OpSelect {
					selA := &f.Nodes[loadAddr]
					cond := selA.Arg2
					tAddr, fAddr := selA.Arg0, selA.Arg1
					if cond != NoVal && tAddr != NoVal && fAddr != NoVal {
						condImplies := func(c, req uint16) bool {
							if c == req {
								return true
							}
							if int(c) < len(f.Nodes) && f.Nodes[c].Op == OpI32And {
								return f.Nodes[c].Arg0 == req || f.Nodes[c].Arg1 == req
							}
							return false
						}
						var candLoad1 uint16 = NoVal
						fAddrSafe := false
						for j := idx - 1; j >= 0; j-- {
							pid := b.Nodes[j]
							pn := &f.Nodes[pid]
							if pn.Dead {
								continue
							}
							if isMemBarrier(pn) || pn.Op == OpStore {
								break
							}
							if pn.Op == OpLoad && (pn.Sub&MemFlagMask) == 0 && pn.Arg0 != NoVal {
								pSub := pn.Sub &^ MemFlagMask
								pSz := uint32(MemSizeBytes(pSub))
								if !fAddrSafe && pSz >= loadSz && sameAddr(pn.Arg0, pn.Imm32, fAddr, loadOff) {
									fAddrSafe = true
								}
								if candLoad1 == NoVal && pSub == loadSub && pn.Typ == loadTyp {
									if sameAddr(pn.Arg0, pn.Imm32, tAddr, loadOff) {
										candLoad1 = pid
									} else if int(pn.Arg0) < len(f.Nodes) && f.Nodes[pn.Arg0].Op == OpSelect {
										s1 := &f.Nodes[pn.Arg0]
										if s1.Arg2 != NoVal {
											if condImplies(cond, s1.Arg2) && sameAddr(s1.Arg0, pn.Imm32, tAddr, loadOff) {
												candLoad1 = pid
												if cond == s1.Arg2 && sameAddr(s1.Arg1, pn.Imm32, fAddr, loadOff) {
													fAddrSafe = true
												}
											} else if int(s1.Arg2) < len(f.Nodes) && f.Nodes[s1.Arg2].Op == OpI32Eqz &&
												condImplies(cond, f.Nodes[s1.Arg2].Arg0) && sameAddr(s1.Arg1, pn.Imm32, tAddr, loadOff) {
												candLoad1 = pid
												if cond == f.Nodes[s1.Arg2].Arg0 && sameAddr(s1.Arg0, pn.Imm32, fAddr, loadOff) {
													fAddrSafe = true
												}
											}
										}
									}
								}
							}
						}
						if candLoad1 != NoVal && fAddrSafe {
							onlyCondSel := true
							var selUses [4]uint16
							nSelUses := 0
							for _, ubid := range f.RPO {
								ub := &f.Blocks[ubid]
								if ub.TermCond == nid {
									onlyCondSel = false
									break
								}
								for _, upid := range ub.Phis {
									if f.Nodes[upid].Dead {
										continue
									}
									up := &f.Phis[f.Nodes[upid].Arg0]
									for k := uint16(0); k < up.InCount; k++ {
										if f.PhiInputs[up.InStart+uint32(k)].Val == nid {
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
								for _, unid := range ub.Nodes {
									un := &f.Nodes[unid]
									if un.Dead || un.Op.IsConst() || un.Op == OpPhi {
										continue
									}
									usesNid := false
									f.VisitNodeArgs(un, func(arg *uint16) {
										if *arg == nid {
											usesNid = true
										}
									})
									if !usesNid {
										continue
									}
									if ubid == bid && un.Op == OpSelect && un.Arg0 == nid && un.Arg1 != nid && un.Arg2 == cond && nSelUses < len(selUses) {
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
									f.Nodes[selUses[k]].Arg0 = candLoad1
								}
								f.Nodes[nid].Dead = true
								continue
							}
						}
					}
				}
				entry := sparseMemEntry{
					addr:    loadAddr,
					base:    ldBase,
					valID:   nid,
					addC:    ldAddC,
					off:     loadOff,
					sz:      loadSz,
					flags:   loadFlags,
					sub:     loadSub,
					typ:     loadTyp,
					isConst: ldIsConst,
					isStore: false,
				}
				if curLen == maxCurEntries {
					copy(cur[:maxCurEntries-1], cur[1:maxCurEntries])
					cur[maxCurEntries-1] = entry
				} else {
					cur[curLen] = entry
					curLen++
				}
				continue
			}
			// Exact match (load CSE or store-to-load forwarding).
			if matchIsStore || matchSub == loadSub {
				nd = &f.Nodes[nid]
				nd.Op = OpCopy
				nd.Sub = 0
				nd.Imm32 = 0
				nd.Arg0 = matchID
				nd.Arg1 = NoVal
				nd.Arg2 = NoVal
				continue
			}
			// Narrow-from-wider load forwarding at offset 0.
			if matchSub == MemI64 && loadSub == MemI32 {
				nd = &f.Nodes[nid]
				nd.Op = OpI32WrapI64
				nd.Sub = 0
				nd.Imm32 = 0
				nd.Arg0 = matchID
				nd.Arg1 = NoVal
				nd.Arg2 = NoVal
				continue
			}
			if loadSub == MemI8S || loadSub == MemI16S {
				src32 := matchID
				if matchSub == MemI64 {
					wrapID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpI32WrapI64, Typ: MtI32, Arg0: matchID, Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot,
						})
					oldLen := len(b.Nodes)
					b.Nodes = SlabAppendOne(f.Slab, b.Nodes, wrapID)
					copy(b.Nodes[idx+1:], b.Nodes[idx:oldLen])
					b.Nodes[idx] = wrapID
					idx++
					src32 = wrapID
				}
				nd = &f.Nodes[nid]
				if loadSub == MemI8S {
					nd.Op = OpI32Extend8S
				} else {
					nd.Op = OpI32Extend16S
				}
				nd.Sub = 0
				nd.Imm32 = 0
				nd.Arg0 = src32
				nd.Arg1 = NoVal
				nd.Arg2 = NoVal
				continue
			}
			var mask uint64 = 0xFF
			if loadSub == MemI16U {
				mask = 0xFFFF
			}
			var inserted [2]uint16
			nIns := 0
			src32 := matchID
			if matchSub == MemI64 {
				wrapID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: OpI32WrapI64, Typ: MtI32, Arg0: matchID, Block: bid,
						PhysReg: RegNone, HomeSlot: NoSlot,
					})
				inserted[nIns] = wrapID
				nIns++
				src32 = wrapID
			}
			cID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: OpConstI32, Typ: MtI32, Imm64: mask, Block: bid,
					PhysReg: RegNone, HomeSlot: NoSlot,
				})
			inserted[nIns] = cID
			nIns++
			oldLen := len(b.Nodes)
			b.Nodes = SlabAppendSlice(f.Slab,

				b.Nodes, inserted[:nIns])
			copy(b.Nodes[idx+nIns:], b.Nodes[idx:oldLen])
			copy(b.Nodes[idx:idx+nIns], inserted[:nIns])
			idx += nIns
			nd = &f.Nodes[nid]
			nd.Op = OpI32And
			nd.Sub = 0
			nd.Imm32 = 0
			nd.Arg0 = src32
			nd.Arg1 = cID
			nd.Arg2 = NoVal
		}
		if multiBlock {
			outStart := uint32(len(outPool))
			if curLen > 0 {
				outPool = SlabAppendSlice(f.TmpSlab, outPool, cur[:curLen])
			}
			snaps[bid] = sparseBlkSnap{
				outStart:   outStart,
				storeStart: storeStart,
				outCount:   uint16(curLen),
				storeCount: uint16(len(storePool) - int(storeStart)),
				hasBarrier: hasBarrier,
				visited:    true,
			}
		}
	}
}

// peepholeBswap32 folds canonical 32-bit byte-swap idioms (rotate+mask or
// 4-way shift+mask) into a single OpI32Bswap instruction (REV w_d, w_s).

func isBool01Op(op Op) bool {
	return op == OpI32Eqz || op == OpI64Eqz ||
		(op >= OpI32Eq && op <= OpI64GeU) ||
		(op >= OpF32Eq && op <= OpF64Ge)
}

func (f *Func) isBool01Node(id uint16, depth int) bool {
	return f.isBool01NodeCycle(id, depth, NoVal)
}

func (f *Func) isBool01NodeCycle(id uint16, depth int, cyclePhi uint16) bool {
	if id == NoVal || int(id) >= len(f.Nodes) {
		return false
	}
	if id == cyclePhi {
		return true
	}
	nd := &f.Nodes[id]
	if nd.Dead {
		return false
	}
	if isBool01Op(nd.Op) {
		return true
	}
	if nd.Op == OpConstI32 {
		return uint32(nd.Imm64) <= 1
	}
	if depth <= 0 {
		return false
	}
	switch nd.Op {
	case OpI32And:
		return f.isBool01NodeCycle(nd.Arg0, depth-1, cyclePhi) || f.isBool01NodeCycle(nd.Arg1, depth-1, cyclePhi)
	case OpI32Or, OpI32Xor:
		return f.isBool01NodeCycle(nd.Arg0, depth-1, cyclePhi) && f.isBool01NodeCycle(nd.Arg1, depth-1, cyclePhi)
	case OpSelect:
		return nd.Typ == MtI32 && !nd.IsGCRef &&
			f.isBool01NodeCycle(nd.Arg0, depth-1, cyclePhi) && f.isBool01NodeCycle(nd.Arg1, depth-1, cyclePhi)
	case OpPhi:
		if nd.Typ != MtI32 || nd.IsGCRef || int(nd.Arg0) >= len(f.Phis) {
			return false
		}
		p := &f.Phis[nd.Arg0]
		if p.InCount == 0 {
			return false
		}
		nextCycle := cyclePhi
		if nextCycle == NoVal {
			nextCycle = id
		}
		for k := uint16(0); k < p.InCount; k++ {
			iv := f.PhiInputs[p.InStart+uint32(k)].Val
			if iv == id || iv == nextCycle {
				continue
			}
			if !f.isBool01NodeCycle(iv, depth-1, nextCycle) {
				return false
			}
		}
		return true
	}
	return false
}

// foldAlgebraicIdentity folds zero-allocation algebraic identities on node nid
// in-place (either remapping/killing nid, turning it into a constant, or
// rewriting add(x, 0-y) <-> sub(x, y)). Returns (skipCSE, changed).
func (f *Func) foldAlgebraicIdentity(nid uint16, resolve func(uint16) uint16, setRemap func(uint16, uint16)) (bool, bool) {
	nd := &f.Nodes[nid]
	remapTo := func(target uint16) (bool, bool) {
		if target != NoVal && target != nid && !f.Nodes[target].Dead &&
			f.Nodes[target].Typ == nd.Typ && f.Nodes[target].IsGCRef == nd.IsGCRef {
			setRemap(nid, target)
			nd.Dead = true
			return true, true
		}
		return false, false
	}
	foldConst32 := func(c uint64) (bool, bool) {
		nd.Op, nd.Typ, nd.Arg0, nd.Arg1, nd.Arg2, nd.Imm64, nd.Remat = OpConstI32, MtI32, NoVal, NoVal, NoVal, c, true
		return true, true
	}
	foldConst64 := func(c uint64) (bool, bool) {
		nd.Op, nd.Typ, nd.Arg0, nd.Arg1, nd.Arg2, nd.Imm64, nd.Remat = OpConstI64, MtI64, NoVal, NoVal, NoVal, c, true
		return true, true
	}
	foldConstF32 := func(b uint32) (bool, bool) {
		nd.Op, nd.Typ, nd.Arg0, nd.Arg1, nd.Arg2, nd.Imm64, nd.Remat = OpConstF32, MtF32, NoVal, NoVal, NoVal, uint64(b), true
		return true, true
	}
	foldConstF64 := func(b uint64) (bool, bool) {
		nd.Op, nd.Typ, nd.Arg0, nd.Arg1, nd.Arg2, nd.Imm64, nd.Remat = OpConstF64, MtF64, NoVal, NoVal, NoVal, b, true
		return true, true
	}
	mkConst32 := func(c uint64) uint16 {
		if len(f.Nodes) >= MaxNodes-16 || len(f.RPO) == 0 {
			return NoVal
		}
		entry := f.RPO[0]
		cid := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op: OpConstI32, Typ: MtI32, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
			Imm64: c & 0xFFFFFFFF, Block: entry, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
		})
		f.Blocks[entry].Nodes = SlabAppendOne(f.Slab, f.Blocks[entry].Nodes, cid)
		nd = &f.Nodes[nid]
		return cid
	}
	mkConst64 := func(c uint64) uint16 {
		if len(f.Nodes) >= MaxNodes-16 || len(f.RPO) == 0 {
			return NoVal
		}
		entry := f.RPO[0]
		cid := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op: OpConstI64, Typ: MtI64, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
			Imm64: c, Block: entry, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
		})
		f.Blocks[entry].Nodes = SlabAppendOne(f.Slab, f.Blocks[entry].Nodes, cid)
		nd = &f.Nodes[nid]
		return cid
	}
	mkConstF32 := func(bits32 uint32) uint16 {
		if len(f.Nodes) >= MaxNodes-16 || len(f.RPO) == 0 {
			return NoVal
		}
		entry := f.RPO[0]
		cid := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op: OpConstF32, Typ: MtF32, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
			Imm64: uint64(bits32), Block: entry, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
		})
		f.Blocks[entry].Nodes = SlabAppendOne(f.Slab, f.Blocks[entry].Nodes, cid)
		nd = &f.Nodes[nid]
		return cid
	}
	mkConstF64 := func(bits64 uint64) uint16 {
		if len(f.Nodes) >= MaxNodes-16 || len(f.RPO) == 0 {
			return NoVal
		}
		entry := f.RPO[0]
		cid := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op: OpConstF64, Typ: MtF64, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
			Imm64: bits64, Block: entry, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
		})
		f.Blocks[entry].Nodes = SlabAppendOne(f.Slab, f.Blocks[entry].Nodes, cid)
		nd = &f.Nodes[nid]
		return cid
	}
	switch nd.Op {
	case OpF32Neg, OpF64Neg, OpI32Bswap, OpI64Bswap:
		if nd.Arg0 != NoVal {
			a0 := resolve(nd.Arg0)
			n0 := &f.Nodes[a0]
			if !n0.Dead {
				if nd.Op == OpF32Neg && n0.Op == OpConstF32 {
					return foldConstF32(uint32(n0.Imm64) ^ (1 << 31))
				}
				if nd.Op == OpF64Neg && n0.Op == OpConstF64 {
					return foldConstF64(n0.Imm64 ^ (1 << 63))
				}
				if n0.Op == nd.Op && n0.Arg0 != NoVal {
					return remapTo(resolve(n0.Arg0))
				}
			}
		}
	case OpF32Abs, OpF64Abs:
		if nd.Arg0 != NoVal {
			a0 := resolve(nd.Arg0)
			n0 := &f.Nodes[a0]
			if !n0.Dead {
				if nd.Op == OpF32Abs && n0.Op == OpConstF32 {
					return foldConstF32(uint32(n0.Imm64) &^ (1 << 31))
				}
				if nd.Op == OpF64Abs && n0.Op == OpConstF64 {
					return foldConstF64(n0.Imm64 &^ (1 << 63))
				}
				if n0.Op == nd.Op {
					return remapTo(a0)
				}
				negOp := OpF32Neg
				csOp := OpF32Copysign
				if nd.Op == OpF64Abs {
					negOp = OpF64Neg
					csOp = OpF64Copysign
				}
				if (n0.Op == negOp || n0.Op == csOp) && n0.Arg0 != NoVal {
					nd.Arg0 = resolve(n0.Arg0)
					return false, true
				}
			}
		}
	case OpF32Copysign:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			if a0 == a1 {
				return remapTo(a0)
			}
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n0.Op == OpConstF32 && n1.Op == OpConstF32 {
				b := (uint32(n0.Imm64) &^ (1 << 31)) | (uint32(n1.Imm64) & (1 << 31))
				return foldConstF32(b)
			}
			if n1.Op == OpConstF32 && (uint32(n1.Imm64)&(1<<31)) == 0 {
				nd.Op, nd.Arg0, nd.Arg1 = OpF32Abs, a0, NoVal
				return false, true
			}
			if !n0.Dead && (n0.Op == OpF32Abs || n0.Op == OpF32Neg) && n0.Arg0 != NoVal {
				nd.Arg0 = resolve(n0.Arg0)
				return false, true
			}
		}
	case OpF64Copysign:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			if a0 == a1 {
				return remapTo(a0)
			}
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n0.Op == OpConstF64 && n1.Op == OpConstF64 {
				b := (n0.Imm64 &^ (1 << 63)) | (n1.Imm64 & (1 << 63))
				return foldConstF64(b)
			}
			if n1.Op == OpConstF64 && (n1.Imm64&(1<<63)) == 0 {
				nd.Op, nd.Arg0, nd.Arg1 = OpF64Abs, a0, NoVal
				return false, true
			}
			if !n0.Dead && (n0.Op == OpF64Abs || n0.Op == OpF64Neg) && n0.Arg0 != NoVal {
				nd.Arg0 = resolve(n0.Arg0)
				return false, true
			}
		}
	case OpF32Add, OpF32Sub, OpF32Mul, OpF32Div:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n0.Op == OpConstF32 && n1.Op == OpConstF32 {
				x, y := math.Float32frombits(uint32(n0.Imm64)), math.Float32frombits(uint32(n1.Imm64))
				if !math.IsNaN(float64(x)) && !math.IsNaN(float64(y)) {
					var r float32
					switch nd.Op {
					case OpF32Add:
						r = x + y
					case OpF32Sub:
						r = x - y
					case OpF32Mul:
						r = x * y
					case OpF32Div:
						r = x / y
					}
					if !math.IsNaN(float64(r)) {
						return foldConstF32(math.Float32bits(r))
					}
				}
			}
			if nd.Op == OpF32Add {
				if !n1.Dead && n1.Op == OpF32Neg && n1.Arg0 != NoVal {
					nd.Op, nd.Arg0, nd.Arg1 = OpF32Sub, a0, resolve(n1.Arg0)
					return false, true
				}
				if !n0.Dead && n0.Op == OpF32Neg && n0.Arg0 != NoVal {
					nd.Op, nd.Arg0, nd.Arg1 = OpF32Sub, a1, resolve(n0.Arg0)
					return false, true
				}
			} else if nd.Op == OpF32Sub {
				if !n1.Dead && n1.Op == OpF32Neg && n1.Arg0 != NoVal {
					nd.Op, nd.Arg0, nd.Arg1 = OpF32Add, a0, resolve(n1.Arg0)
					return false, true
				}
			} else if nd.Op == OpF32Mul || nd.Op == OpF32Div {
				// (-a) * (-b) == a * b and (-a) / (-b) == a / b (100% strict IEEE-754).
				if !n0.Dead && !n1.Dead && n0.Op == OpF32Neg && n1.Op == OpF32Neg && n0.Arg0 != NoVal && n1.Arg0 != NoVal {
					nd.Arg0, nd.Arg1 = resolve(n0.Arg0), resolve(n1.Arg0)
					return false, true
				}
				// (-a) */÷ C == a */÷ (-C) and C */÷ (-b) == (-C) */÷ b for non-NaN C (100% strict IEEE-754).
				if !n0.Dead && n0.Op == OpF32Neg && n0.Arg0 != NoVal && n1.Op == OpConstF32 && !math.IsNaN(float64(math.Float32frombits(uint32(n1.Imm64)))) {
					innerA := resolve(n0.Arg0)
					if cid := mkConstF32(uint32(n1.Imm64) ^ (1 << 31)); cid != NoVal {
						nd.Arg0, nd.Arg1 = innerA, cid
						return false, true
					}
				}
				if !n1.Dead && n1.Op == OpF32Neg && n1.Arg0 != NoVal && n0.Op == OpConstF32 && !math.IsNaN(float64(math.Float32frombits(uint32(n0.Imm64)))) {
					innerB := resolve(n1.Arg0)
					if cid := mkConstF32(uint32(n0.Imm64) ^ (1 << 31)); cid != NoVal {
						nd.Arg0, nd.Arg1 = cid, innerB
						return false, true
					}
				}
				if nd.Op == OpF32Mul {
					// x * 2.0 == x + x (100% IEEE-754 bit-exact, avoids FP constant load & 1 cycle shorter).
					if n1.Op == OpConstF32 && uint32(n1.Imm64) == 0x40000000 {
						nd.Op, nd.Arg0, nd.Arg1 = OpF32Add, a0, a0
						return false, true
					}
					if n0.Op == OpConstF32 && uint32(n0.Imm64) == 0x40000000 {
						nd.Op, nd.Arg0, nd.Arg1 = OpF32Add, a1, a1
						return false, true
					}
				} else if nd.Op == OpF32Div && n1.Op == OpConstF32 {
					// x / (±2^k) == x * (±2^-k) when both ±2^k and ±2^-k are normal powers of 2 (100% IEEE-754 bit-exact).
					bits := uint32(n1.Imm64)
					exp := (bits >> 23) & 0xFF
					mant := bits & 0x7FFFFF
					if mant == 0 && exp >= 2 && exp <= 253 {
						invBits := (bits & 0x80000000) | ((254 - exp) << 23)
						if invBits == 0x40000000 { // x / 0.5 == x + x
							nd.Op, nd.Arg0, nd.Arg1 = OpF32Add, a0, a0
							return false, true
						}
						if cid := mkConstF32(invBits); cid != NoVal {
							nd.Op, nd.Arg0, nd.Arg1 = OpF32Mul, a0, cid
							return false, true
						}
					}
				}
			}
		}
	case OpF64Add, OpF64Sub, OpF64Mul, OpF64Div:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n0.Op == OpConstF64 && n1.Op == OpConstF64 {
				x, y := math.Float64frombits(n0.Imm64), math.Float64frombits(n1.Imm64)
				if !math.IsNaN(x) && !math.IsNaN(y) {
					var r float64
					switch nd.Op {
					case OpF64Add:
						r = x + y
					case OpF64Sub:
						r = x - y
					case OpF64Mul:
						r = x * y
					case OpF64Div:
						r = x / y
					}
					if !math.IsNaN(r) {
						return foldConstF64(math.Float64bits(r))
					}
				}
			}
			if nd.Op == OpF64Add {
				if !n1.Dead && n1.Op == OpF64Neg && n1.Arg0 != NoVal {
					nd.Op, nd.Arg0, nd.Arg1 = OpF64Sub, a0, resolve(n1.Arg0)
					return false, true
				}
				if !n0.Dead && n0.Op == OpF64Neg && n0.Arg0 != NoVal {
					nd.Op, nd.Arg0, nd.Arg1 = OpF64Sub, a1, resolve(n0.Arg0)
					return false, true
				}
			} else if nd.Op == OpF64Sub {
				if !n1.Dead && n1.Op == OpF64Neg && n1.Arg0 != NoVal {
					nd.Op, nd.Arg0, nd.Arg1 = OpF64Add, a0, resolve(n1.Arg0)
					return false, true
				}
			} else if nd.Op == OpF64Mul || nd.Op == OpF64Div {
				// (-a) * (-b) == a * b and (-a) / (-b) == a / b (100% strict IEEE-754).
				if !n0.Dead && !n1.Dead && n0.Op == OpF64Neg && n1.Op == OpF64Neg && n0.Arg0 != NoVal && n1.Arg0 != NoVal {
					nd.Arg0, nd.Arg1 = resolve(n0.Arg0), resolve(n1.Arg0)
					return false, true
				}
				// (-a) */÷ C == a */÷ (-C) and C */÷ (-b) == (-C) */÷ b for non-NaN C (100% strict IEEE-754).
				if !n0.Dead && n0.Op == OpF64Neg && n0.Arg0 != NoVal && n1.Op == OpConstF64 && !math.IsNaN(math.Float64frombits(n1.Imm64)) {
					innerA := resolve(n0.Arg0)
					if cid := mkConstF64(n1.Imm64 ^ (1 << 63)); cid != NoVal {
						nd.Arg0, nd.Arg1 = innerA, cid
						return false, true
					}
				}
				if !n1.Dead && n1.Op == OpF64Neg && n1.Arg0 != NoVal && n0.Op == OpConstF64 && !math.IsNaN(math.Float64frombits(n0.Imm64)) {
					innerB := resolve(n1.Arg0)
					if cid := mkConstF64(n0.Imm64 ^ (1 << 63)); cid != NoVal {
						nd.Arg0, nd.Arg1 = cid, innerB
						return false, true
					}
				}
				if nd.Op == OpF64Mul {
					// x * 2.0 == x + x (100% IEEE-754 bit-exact, avoids FP constant load & 1 cycle shorter).
					if n1.Op == OpConstF64 && n1.Imm64 == 0x4000000000000000 {
						nd.Op, nd.Arg0, nd.Arg1 = OpF64Add, a0, a0
						return false, true
					}
					if n0.Op == OpConstF64 && n0.Imm64 == 0x4000000000000000 {
						nd.Op, nd.Arg0, nd.Arg1 = OpF64Add, a1, a1
						return false, true
					}
				} else if nd.Op == OpF64Div && n1.Op == OpConstF64 {
					// x / (±2^k) == x * (±2^-k) when both ±2^k and ±2^-k are normal powers of 2 (100% IEEE-754 bit-exact).
					bits := n1.Imm64
					exp := (bits >> 52) & 0x7FF
					mant := bits & 0xFFFFFFFFFFFFF
					if mant == 0 && exp >= 2 && exp <= 2045 {
						invBits := (bits & (1 << 63)) | ((2046 - exp) << 52)
						if invBits == 0x4000000000000000 { // x / 0.5 == x + x
							nd.Op, nd.Arg0, nd.Arg1 = OpF64Add, a0, a0
							return false, true
						}
						if cid := mkConstF64(invBits); cid != NoVal {
							nd.Op, nd.Arg0, nd.Arg1 = OpF64Mul, a0, cid
							return false, true
						}
					}
				}
			}
		}
	case OpF32Sqrt, OpF32Ceil, OpF32Floor, OpF32Trunc, OpF32Nearest:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstF32 {
				x := math.Float32frombits(uint32(n0.Imm64))
				if !math.IsNaN(float64(x)) {
					var r float32
					switch nd.Op {
					case OpF32Sqrt:
						r = float32(math.Sqrt(float64(x)))
					case OpF32Ceil:
						r = float32(math.Ceil(float64(x)))
					case OpF32Floor:
						r = float32(math.Floor(float64(x)))
					case OpF32Trunc:
						r = float32(math.Trunc(float64(x)))
					case OpF32Nearest:
						r = float32(math.RoundToEven(float64(x)))
					}
					if !math.IsNaN(float64(r)) {
						return foldConstF32(math.Float32bits(r))
					}
				}
			}
		}
	case OpF64Sqrt, OpF64Ceil, OpF64Floor, OpF64Trunc, OpF64Nearest:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstF64 {
				x := math.Float64frombits(n0.Imm64)
				if !math.IsNaN(x) {
					var r float64
					switch nd.Op {
					case OpF64Sqrt:
						r = math.Sqrt(x)
					case OpF64Ceil:
						r = math.Ceil(x)
					case OpF64Floor:
						r = math.Floor(x)
					case OpF64Trunc:
						r = math.Trunc(x)
					case OpF64Nearest:
						r = math.RoundToEven(x)
					}
					if !math.IsNaN(r) {
						return foldConstF64(math.Float64bits(r))
					}
				}
			}
		}
	case OpF32ConvertI32S:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstI32 {
				return foldConstF32(math.Float32bits(float32(int32(n0.Imm64))))
			}
		}
	case OpF32ConvertI32U:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstI32 {
				return foldConstF32(math.Float32bits(float32(uint32(n0.Imm64))))
			}
		}
	case OpF64ConvertI32S:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstI32 {
				return foldConstF64(math.Float64bits(float64(int32(n0.Imm64))))
			}
		}
	case OpF64ConvertI32U:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstI32 {
				return foldConstF64(math.Float64bits(float64(uint32(n0.Imm64))))
			}
		}
	case OpF64PromoteF32:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstF32 {
				x := math.Float32frombits(uint32(n0.Imm64))
				if !math.IsNaN(float64(x)) {
					return foldConstF64(math.Float64bits(float64(x)))
				}
			}
		}
	case OpF32DemoteF64:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstF64 {
				x := math.Float64frombits(n0.Imm64)
				if !math.IsNaN(x) {
					return foldConstF32(math.Float32bits(float32(x)))
				}
			}
		}
	case OpF32ConvertI64S:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstI64 {
				return foldConstF32(math.Float32bits(float32(int64(n0.Imm64))))
			}
		}
	case OpF32ConvertI64U:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstI64 {
				return foldConstF32(math.Float32bits(float32(n0.Imm64)))
			}
		}
	case OpF64ConvertI64S:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstI64 {
				return foldConstF64(math.Float64bits(float64(int64(n0.Imm64))))
			}
		}
	case OpF64ConvertI64U:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstI64 {
				return foldConstF64(math.Float64bits(float64(n0.Imm64)))
			}
		}
	case OpI32ReinterpretF32:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; !n0.Dead {
				if n0.Op == OpConstF32 {
					return foldConst32(uint64(uint32(n0.Imm64)))
				}
				if n0.Op == OpF32ReinterpretI32 && n0.Arg0 != NoVal {
					return remapTo(resolve(n0.Arg0))
				}
			}
		}
	case OpF32ReinterpretI32:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; !n0.Dead {
				if n0.Op == OpConstI32 {
					return foldConstF32(uint32(n0.Imm64))
				}
				if n0.Op == OpI32ReinterpretF32 && n0.Arg0 != NoVal {
					return remapTo(resolve(n0.Arg0))
				}
			}
		}
	case OpI64ReinterpretF64:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; !n0.Dead {
				if n0.Op == OpConstF64 {
					return foldConst64(n0.Imm64)
				}
				if n0.Op == OpF64ReinterpretI64 && n0.Arg0 != NoVal {
					return remapTo(resolve(n0.Arg0))
				}
			}
		}
	case OpF64ReinterpretI64:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; !n0.Dead {
				if n0.Op == OpConstI64 {
					return foldConstF64(n0.Imm64)
				}
				if n0.Op == OpI64ReinterpretF64 && n0.Arg0 != NoVal {
					return remapTo(resolve(n0.Arg0))
				}
			}
		}
	case OpF32Eq, OpF32Ne, OpF32Lt, OpF32Gt, OpF32Le, OpF32Ge:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n0.Op == OpConstF32 && n1.Op == OpConstF32 {
				x, y := math.Float32frombits(uint32(n0.Imm64)), math.Float32frombits(uint32(n1.Imm64))
				var res bool
				switch nd.Op {
				case OpF32Eq:
					res = x == y
				case OpF32Ne:
					res = x != y
				case OpF32Lt:
					res = x < y
				case OpF32Gt:
					res = x > y
				case OpF32Le:
					res = x <= y
				case OpF32Ge:
					res = x >= y
				}
				if res {
					return foldConst32(1)
				}
				return foldConst32(0)
			}
			// (-a) cmp (-b) == b cmp a (100% strict IEEE-754 for all values including NaN, ±0, ±Inf).
			if !n0.Dead && !n1.Dead && n0.Op == OpF32Neg && n1.Op == OpF32Neg && n0.Arg0 != NoVal && n1.Arg0 != NoVal {
				ia, ib := resolve(n0.Arg0), resolve(n1.Arg0)
				if nd.Op == OpF32Eq || nd.Op == OpF32Ne {
					nd.Arg0, nd.Arg1 = ia, ib
				} else {
					nd.Arg0, nd.Arg1 = ib, ia
				}
				return false, true
			}
		}
	case OpF64Eq, OpF64Ne, OpF64Lt, OpF64Gt, OpF64Le, OpF64Ge:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n0.Op == OpConstF64 && n1.Op == OpConstF64 {
				x, y := math.Float64frombits(n0.Imm64), math.Float64frombits(n1.Imm64)
				var res bool
				switch nd.Op {
				case OpF64Eq:
					res = x == y
				case OpF64Ne:
					res = x != y
				case OpF64Lt:
					res = x < y
				case OpF64Gt:
					res = x > y
				case OpF64Le:
					res = x <= y
				case OpF64Ge:
					res = x >= y
				}
				if res {
					return foldConst32(1)
				}
				return foldConst32(0)
			}
			// (-a) cmp (-b) == b cmp a (100% strict IEEE-754).
			if !n0.Dead && !n1.Dead && n0.Op == OpF64Neg && n1.Op == OpF64Neg && n0.Arg0 != NoVal && n1.Arg0 != NoVal {
				ia, ib := resolve(n0.Arg0), resolve(n1.Arg0)
				if nd.Op == OpF64Eq || nd.Op == OpF64Ne {
					nd.Arg0, nd.Arg1 = ia, ib
				} else {
					nd.Arg0, nd.Arg1 = ib, ia
				}
				return false, true
			}
		}
	case OpI32Eqz:
		if nd.Arg0 != NoVal {
			a0 := resolve(nd.Arg0)
			n0 := &f.Nodes[a0]
			if !n0.Dead {
				if n0.Op == OpConstI32 {
					if uint32(n0.Imm64) == 0 {
						return foldConst32(1)
					}
					return foldConst32(0)
				}
				if n0.Op == OpI32Eqz && n0.Arg0 != NoVal {
					x := resolve(n0.Arg0)
					if !f.Nodes[x].Dead && isBool01Op(f.Nodes[x].Op) {
						return remapTo(x)
					}
				}
				if (n0.Op == OpI32Sub || n0.Op == OpI32Xor) && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
					ia0, ia1 := resolve(n0.Arg0), resolve(n0.Arg1)
					if n0.Op == OpI32Xor || (f.Nodes[ia0].Op != OpPhi && f.Nodes[ia1].Op != OpPhi) {
						nd.Op, nd.Arg0, nd.Arg1 = OpI32Eq, ia0, ia1
						return false, true
					}
				}
			}
		}
	case OpI64Eqz:
		if nd.Arg0 != NoVal {
			a0 := resolve(nd.Arg0)
			n0 := &f.Nodes[a0]
			if !n0.Dead {
				if n0.Op == OpConstI64 {
					if n0.Imm64 == 0 {
						return foldConst32(1)
					}
					return foldConst32(0)
				}
				if (n0.Op == OpI64Sub || n0.Op == OpI64Xor) && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
					ia0, ia1 := resolve(n0.Arg0), resolve(n0.Arg1)
					if n0.Op == OpI64Xor || (f.Nodes[ia0].Op != OpPhi && f.Nodes[ia1].Op != OpPhi) {
						nd.Op, nd.Arg0, nd.Arg1 = OpI64Eq, ia0, ia1
						return false, true
					}
				}
			}
		}
	case OpSelect:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal && nd.Arg2 != NoVal {
			a0, a1, a2 := resolve(nd.Arg0), resolve(nd.Arg1), resolve(nd.Arg2)
			if a0 == a1 {
				return remapTo(a0)
			}
			n2 := &f.Nodes[a2]
			if n2.Op == OpConstI32 {
				if uint32(n2.Imm64) != 0 {
					return remapTo(a0)
				}
				return remapTo(a1)
			}
			if !n2.Dead && n2.Op == OpI32Eqz && n2.Arg0 != NoVal {
				c := resolve(n2.Arg0)
				if !f.Nodes[c].Dead {
					nd.Arg0, nd.Arg1, nd.Arg2 = a1, a0, c
					return false, true
				}
			}
			if nd.Typ == MtI32 && !nd.IsGCRef && !n2.Dead && f.isBool01Node(a2, 4) {
				n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
				if n0.Op == OpConstI32 && uint32(n0.Imm64) == 1 && n1.Op == OpConstI32 && uint32(n1.Imm64) == 0 {
					return remapTo(a2)
				}
				if n0.Op == OpConstI32 && uint32(n0.Imm64) == 0 && n1.Op == OpConstI32 && uint32(n1.Imm64) == 1 {
					nd.Op, nd.Arg0, nd.Arg1, nd.Arg2 = OpI32Eqz, a2, NoVal, NoVal
					return false, true
				}
				if a0 == a2 && n1.Op == OpConstI32 && uint32(n1.Imm64) == 1 {
					return foldConst32(1)
				}
				if n0.Op == OpConstI32 && uint32(n0.Imm64) == 1 && !n1.Dead && f.isBool01Node(a1, 2) {
					nd.Op, nd.Arg0, nd.Arg1, nd.Arg2 = OpI32Or, a2, a1, NoVal
					return false, true
				}
				if n1.Op == OpConstI32 && uint32(n1.Imm64) == 0 && !n0.Dead && f.isBool01Node(a0, 2) {
					nd.Op, nd.Arg0, nd.Arg1, nd.Arg2 = OpI32And, a2, a0, NoVal
					return false, true
				}
			}
			// Redundant select on equality/inequality or self-zero:
			//   select(x, y, x == y) -> y, select(x, y, x != y) -> x
			//   select(x, 0, x) -> x, select(0, x, x) -> 0
			if !n2.Dead {
				if (n2.Op == OpI32Eq || n2.Op == OpI64Eq) && n2.Arg0 != NoVal && n2.Arg1 != NoVal {
					c0, c1 := resolve(n2.Arg0), resolve(n2.Arg1)
					if (a0 == c0 && a1 == c1) || (a0 == c1 && a1 == c0) {
						return remapTo(a1)
					}
				} else if (n2.Op == OpI32Ne || n2.Op == OpI64Ne) && n2.Arg0 != NoVal && n2.Arg1 != NoVal {
					c0, c1 := resolve(n2.Arg0), resolve(n2.Arg1)
					if (a0 == c0 && a1 == c1) || (a0 == c1 && a1 == c0) {
						return remapTo(a0)
					}
				} else if nd.Typ == MtI32 && !nd.IsGCRef {
					if a0 == a2 && f.Nodes[a1].Op == OpConstI32 && uint32(f.Nodes[a1].Imm64) == 0 {
						return remapTo(a0)
					}
					if a1 == a2 && f.Nodes[a0].Op == OpConstI32 && uint32(f.Nodes[a0].Imm64) == 0 {
						return foldConst32(0)
					}
				}
			}
		}
	case OpI32Add, OpI32Or, OpI32Xor:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if !nd.NeedOF() && n0.Op == OpConstI32 && n1.Op == OpConstI32 {
				u0, u1 := uint32(n0.Imm64), uint32(n1.Imm64)
				switch nd.Op {
				case OpI32Add:
					return foldConst32(uint64(u0 + u1))
				case OpI32Or:
					return foldConst32(uint64(u0 | u1))
				case OpI32Xor:
					return foldConst32(uint64(u0 ^ u1))
				}
			}
			if a0 == a1 && !n0.Dead {
				if nd.Op == OpI32Or {
					return remapTo(a0)
				}
				if nd.Op == OpI32Xor {
					return foldConst32(0)
				}
			}
			if nd.Op == OpI32Or && ((n1.Op == OpConstI32 && uint32(n1.Imm64) == 0xFFFFFFFF) || (n0.Op == OpConstI32 && uint32(n0.Imm64) == 0xFFFFFFFF)) {
				return foldConst32(0xFFFFFFFF)
			}
			if n1.Op == OpConstI32 && uint32(n1.Imm64) == 0 {
				return remapTo(a0)
			}
			if n0.Op == OpConstI32 && uint32(n0.Imm64) == 0 {
				return remapTo(a1)
			}
			// Reassociate chained constants: (x op c1) op c2 -> x op (c1 op c2).
			if !nd.NeedOF() {
				var xID uint16 = NoVal
				var c2 uint32
				if n1.Op == OpConstI32 {
					xID, c2 = a0, uint32(n1.Imm64)
				} else if n0.Op == OpConstI32 {
					xID, c2 = a1, uint32(n0.Imm64)
				}
				if xID != NoVal && !f.Nodes[xID].Dead && f.Nodes[xID].Op == nd.Op && f.Nodes[xID].Arg0 != NoVal && f.Nodes[xID].Arg1 != NoVal {
					xn := &f.Nodes[xID]
					var innerX uint16 = NoVal
					var c1 uint32
					if f.Nodes[resolve(xn.Arg1)].Op == OpConstI32 {
						innerX, c1 = resolve(xn.Arg0), uint32(f.Nodes[resolve(xn.Arg1)].Imm64)
					} else if f.Nodes[resolve(xn.Arg0)].Op == OpConstI32 {
						innerX, c1 = resolve(xn.Arg1), uint32(f.Nodes[resolve(xn.Arg0)].Imm64)
					}
					if innerX != NoVal {
						var combined uint32
						switch nd.Op {
						case OpI32Add:
							combined = c1 + c2
						case OpI32Or:
							combined = c1 | c2
						case OpI32Xor:
							combined = c1 ^ c2
						}
						if combined == 0 {
							return remapTo(innerX)
						}
						if nd.Op == OpI32Or && combined == 0xFFFFFFFF {
							return foldConst32(0xFFFFFFFF)
						}
						if cid := mkConst32(uint64(combined)); cid != NoVal {
							nd.Arg0, nd.Arg1 = innerX, cid
							return false, true
						}
					}
				}
			}
			// Rotate recognition: (x << k) |/^/+ (x >>u (32 - k)) -> rotl(x, k).
			if !nd.NeedOF() && !n0.Dead && !n1.Dead && n0.Arg0 != NoVal && n0.Arg1 != NoVal && n1.Arg0 != NoVal && n1.Arg1 != NoVal {
				var shlN, shrN *Node
				if n0.Op == OpI32Shl && n1.Op == OpI32ShrU {
					shlN, shrN = n0, n1
				} else if n1.Op == OpI32Shl && n0.Op == OpI32ShrU {
					shlN, shrN = n1, n0
				}
				if shlN != nil {
					x0, x1 := resolve(shlN.Arg0), resolve(shrN.Arg0)
					if x0 == x1 {
						c1ID, c2ID := resolve(shlN.Arg1), resolve(shrN.Arg1)
						if f.Nodes[c1ID].Op == OpConstI32 && f.Nodes[c2ID].Op == OpConstI32 {
							k1 := uint32(f.Nodes[c1ID].Imm64) & 31
							k2 := uint32(f.Nodes[c2ID].Imm64) & 31
							if k1 > 0 && k2 > 0 && k1+k2 == 32 {
								nd.Op, nd.Arg0, nd.Arg1 = OpI32Rotl, x0, c1ID
								return false, true
							}
						}
					}
				}
			}
			switch nd.Op {
			case OpI32Add:
				if !nd.NeedOF() {
					// add(sub(x, y), y) -> x
					if !n0.Dead && n0.Op == OpI32Sub && n0.Arg0 != NoVal && n0.Arg1 != NoVal && resolve(n0.Arg1) == a1 {
						return remapTo(resolve(n0.Arg0))
					}
					if !n1.Dead && n1.Op == OpI32Sub && n1.Arg0 != NoVal && n1.Arg1 != NoVal && resolve(n1.Arg1) == a0 {
						return remapTo(resolve(n1.Arg0))
					}
					// add(x, 0-y) -> sub(x, y)
					if !n1.Dead && n1.Op == OpI32Sub && n1.Arg0 != NoVal && n1.Arg1 != NoVal &&
						f.Nodes[resolve(n1.Arg0)].Op == OpConstI32 && uint32(f.Nodes[resolve(n1.Arg0)].Imm64) == 0 {
						nd.Op, nd.Arg0, nd.Arg1 = OpI32Sub, a0, resolve(n1.Arg1)
						return false, true
					}
					if !n0.Dead && n0.Op == OpI32Sub && n0.Arg0 != NoVal && n0.Arg1 != NoVal &&
						f.Nodes[resolve(n0.Arg0)].Op == OpConstI32 && uint32(f.Nodes[resolve(n0.Arg0)].Imm64) == 0 {
						nd.Op, nd.Arg0, nd.Arg1 = OpI32Sub, a1, resolve(n0.Arg1)
						return false, true
					}
					// (x - c1) + c2 -> x + (c2 - c1)
					if n1.Op == OpConstI32 && !n0.Dead && n0.Op == OpI32Sub && n0.Arg0 != NoVal && n0.Arg1 != NoVal && f.Nodes[resolve(n0.Arg1)].Op == OpConstI32 {
						innerX := resolve(n0.Arg0)
						diff := uint32(n1.Imm64) - uint32(f.Nodes[resolve(n0.Arg1)].Imm64)
						if diff == 0 {
							return remapTo(innerX)
						}
						if cid := mkConst32(uint64(diff)); cid != NoVal {
							nd.Arg0, nd.Arg1 = innerX, cid
							return false, true
						}
					}
					if n0.Op == OpConstI32 && !n1.Dead && n1.Op == OpI32Sub && n1.Arg0 != NoVal && n1.Arg1 != NoVal && f.Nodes[resolve(n1.Arg1)].Op == OpConstI32 {
						innerX := resolve(n1.Arg0)
						diff := uint32(n0.Imm64) - uint32(f.Nodes[resolve(n1.Arg1)].Imm64)
						if diff == 0 {
							return remapTo(innerX)
						}
						if cid := mkConst32(uint64(diff)); cid != NoVal {
							nd.Arg0, nd.Arg1 = innerX, cid
							return false, true
						}
					}
				}
			case OpI32Xor:
				if !n0.Dead && n0.Op == OpI32Xor && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
					if resolve(n0.Arg1) == a1 {
						return remapTo(resolve(n0.Arg0))
					}
					if resolve(n0.Arg0) == a1 {
						return remapTo(resolve(n0.Arg1))
					}
				}
				if !n1.Dead && n1.Op == OpI32Xor && n1.Arg0 != NoVal && n1.Arg1 != NoVal {
					if resolve(n1.Arg1) == a0 {
						return remapTo(resolve(n1.Arg0))
					}
					if resolve(n1.Arg0) == a0 {
						return remapTo(resolve(n1.Arg1))
					}
				}
				// (x | c) ^ c -> x & ^c
				{
					var orN *Node
					var c uint32
					if n1.Op == OpConstI32 && !n0.Dead && n0.Op == OpI32Or && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
						orN, c = n0, uint32(n1.Imm64)
					} else if n0.Op == OpConstI32 && !n1.Dead && n1.Op == OpI32Or && n1.Arg0 != NoVal && n1.Arg1 != NoVal {
						orN, c = n1, uint32(n0.Imm64)
					}
					if orN != nil {
						var innerX uint16 = NoVal
						if c1n := &f.Nodes[resolve(orN.Arg1)]; c1n.Op == OpConstI32 && uint32(c1n.Imm64) == c {
							innerX = resolve(orN.Arg0)
						} else if c1n := &f.Nodes[resolve(orN.Arg0)]; c1n.Op == OpConstI32 && uint32(c1n.Imm64) == c {
							innerX = resolve(orN.Arg1)
						}
						if innerX != NoVal {
							if cid := mkConst32(uint64(^c)); cid != NoVal {
								nd.Op, nd.Arg0, nd.Arg1 = OpI32And, innerX, cid
								return false, true
							}
						}
					}
				}
			case OpI32Or:
				// Signed range check -> single unsigned range check:
				//   (x <s 0) | (x >=s C) -> x >=u C  (when int32(C) >= 0)
				//   (x <s 0) | (x >s C)  -> x >u C   (when int32(C) >= 0)
				if !n0.Dead && !n1.Dead {
					matchRangeOr := func(ltN, hiN *Node) (uint16, uint16, Op, bool) {
						var x uint16 = NoVal
						if ltN.Op == OpI32LtS && ltN.Arg0 != NoVal && ltN.Arg1 != NoVal {
							if c := &f.Nodes[resolve(ltN.Arg1)]; c.Op == OpConstI32 && uint32(c.Imm64) == 0 {
								x = resolve(ltN.Arg0)
							}
						} else if ltN.Op == OpI32GtS && ltN.Arg0 != NoVal && ltN.Arg1 != NoVal {
							if c := &f.Nodes[resolve(ltN.Arg0)]; c.Op == OpConstI32 && uint32(c.Imm64) == 0 {
								x = resolve(ltN.Arg1)
							}
						}
						if x == NoVal || hiN.Arg0 == NoVal || hiN.Arg1 == NoVal {
							return NoVal, NoVal, 0, false
						}
						ha0, ha1 := resolve(hiN.Arg0), resolve(hiN.Arg1)
						var lim uint16 = NoVal
						var newOp Op
						switch hiN.Op {
						case OpI32GeS:
							if ha0 == x {
								lim, newOp = ha1, OpI32GeU
							}
						case OpI32LeS:
							if ha1 == x {
								lim, newOp = ha0, OpI32GeU
							}
						case OpI32GtS:
							if ha0 == x {
								lim, newOp = ha1, OpI32GtU
							}
						case OpI32LtS:
							if ha1 == x {
								lim, newOp = ha0, OpI32GtU
							}
						}
						if lim == NoVal {
							return NoVal, NoVal, 0, false
						}
						ln := &f.Nodes[lim]
						if (ln.Op == OpConstI32 && int32(ln.Imm64) >= 0) || f.irKnownLZ32(lim) >= 1 {
							return x, lim, newOp, true
						}
						return NoVal, NoVal, 0, false
					}
					if x, lim, newOp, ok := matchRangeOr(n0, n1); ok {
						nd.Op, nd.Arg0, nd.Arg1 = newOp, x, lim
						return false, true
					}
					if x, lim, newOp, ok := matchRangeOr(n1, n0); ok {
						nd.Op, nd.Arg0, nd.Arg1 = newOp, x, lim
						return false, true
					}
				}
				// (x & c1) | c2 -> x | c2 when (c1 | c2) == 0xFFFFFFFF
				{
					var andN *Node
					var c2 uint32
					c2OnRight := false
					if n1.Op == OpConstI32 && !n0.Dead && n0.Op == OpI32And && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
						andN, c2, c2OnRight = n0, uint32(n1.Imm64), true
					} else if n0.Op == OpConstI32 && !n1.Dead && n1.Op == OpI32And && n1.Arg0 != NoVal && n1.Arg1 != NoVal {
						andN, c2 = n1, uint32(n0.Imm64)
					}
					if andN != nil {
						var innerX uint16 = NoVal
						var c1 uint32
						if c1n := &f.Nodes[resolve(andN.Arg1)]; c1n.Op == OpConstI32 {
							innerX, c1 = resolve(andN.Arg0), uint32(c1n.Imm64)
						} else if c1n := &f.Nodes[resolve(andN.Arg0)]; c1n.Op == OpConstI32 {
							innerX, c1 = resolve(andN.Arg1), uint32(c1n.Imm64)
						}
						if innerX != NoVal && (c1|c2) == 0xFFFFFFFF {
							if c2OnRight {
								nd.Arg0 = innerX
							} else {
								nd.Arg1 = innerX
							}
							return false, true
						}
					}
				}
				if !n1.Dead && n1.Op == OpI32And && n1.Arg0 != NoVal && n1.Arg1 != NoVal &&
					(resolve(n1.Arg0) == a0 || resolve(n1.Arg1) == a0) {
					return remapTo(a0)
				}
				if !n0.Dead && n0.Op == OpI32And && n0.Arg0 != NoVal && n0.Arg1 != NoVal &&
					(resolve(n0.Arg0) == a1 || resolve(n0.Arg1) == a1) {
					return remapTo(a1)
				}
				// (x & c1) | (x & ~c1) -> x
				if !n0.Dead && !n1.Dead && n0.Op == OpI32And && n1.Op == OpI32And &&
					n0.Arg0 != NoVal && n0.Arg1 != NoVal && n1.Arg0 != NoVal && n1.Arg1 != NoVal {
					x0, c0, ok0 := uint16(NoVal), uint32(0), false
					if f.Nodes[resolve(n0.Arg1)].Op == OpConstI32 {
						x0, c0, ok0 = resolve(n0.Arg0), uint32(f.Nodes[resolve(n0.Arg1)].Imm64), true
					} else if f.Nodes[resolve(n0.Arg0)].Op == OpConstI32 {
						x0, c0, ok0 = resolve(n0.Arg1), uint32(f.Nodes[resolve(n0.Arg0)].Imm64), true
					}
					if ok0 {
						x1, c1, ok1 := uint16(NoVal), uint32(0), false
						if f.Nodes[resolve(n1.Arg1)].Op == OpConstI32 {
							x1, c1, ok1 = resolve(n1.Arg0), uint32(f.Nodes[resolve(n1.Arg1)].Imm64), true
						} else if f.Nodes[resolve(n1.Arg0)].Op == OpConstI32 {
							x1, c1, ok1 = resolve(n1.Arg1), uint32(f.Nodes[resolve(n1.Arg0)].Imm64), true
						}
						if ok1 && x0 == x1 {
							comb := c0 | c1
							if comb == 0xFFFFFFFF {
								return remapTo(x0)
							}
							if cid := mkConst32(uint64(comb)); cid != NoVal {
								nd.Op, nd.Arg0, nd.Arg1 = OpI32And, x0, cid
								return false, true
							}
						}
					}
				}
			}
		}
	case OpI64Add, OpI64Or, OpI64Xor:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if !nd.NeedOF() && n0.Op == OpConstI64 && n1.Op == OpConstI64 {
				u0, u1 := n0.Imm64, n1.Imm64
				switch nd.Op {
				case OpI64Add:
					return foldConst64(u0 + u1)
				case OpI64Or:
					return foldConst64(u0 | u1)
				case OpI64Xor:
					return foldConst64(u0 ^ u1)
				}
			}
			if a0 == a1 && !n0.Dead {
				if nd.Op == OpI64Or {
					return remapTo(a0)
				}
				if nd.Op == OpI64Xor {
					return foldConst64(0)
				}
			}
			if nd.Op == OpI64Or && ((n1.Op == OpConstI64 && n1.Imm64 == ^uint64(0)) || (n0.Op == OpConstI64 && n0.Imm64 == ^uint64(0))) {
				return foldConst64(^uint64(0))
			}
			if n1.Op == OpConstI64 && n1.Imm64 == 0 {
				return remapTo(a0)
			}
			if n0.Op == OpConstI64 && n0.Imm64 == 0 {
				return remapTo(a1)
			}
			// Reassociate chained constants: (x op c1) op c2 -> x op (c1 op c2).
			if !nd.NeedOF() {
				var xID uint16 = NoVal
				var c2 uint64
				if n1.Op == OpConstI64 {
					xID, c2 = a0, n1.Imm64
				} else if n0.Op == OpConstI64 {
					xID, c2 = a1, n0.Imm64
				}
				if xID != NoVal && !f.Nodes[xID].Dead && f.Nodes[xID].Op == nd.Op && f.Nodes[xID].Arg0 != NoVal && f.Nodes[xID].Arg1 != NoVal {
					xn := &f.Nodes[xID]
					var innerX uint16 = NoVal
					var c1 uint64
					if f.Nodes[resolve(xn.Arg1)].Op == OpConstI64 {
						innerX, c1 = resolve(xn.Arg0), f.Nodes[resolve(xn.Arg1)].Imm64
					} else if f.Nodes[resolve(xn.Arg0)].Op == OpConstI64 {
						innerX, c1 = resolve(xn.Arg1), f.Nodes[resolve(xn.Arg0)].Imm64
					}
					if innerX != NoVal {
						var combined uint64
						switch nd.Op {
						case OpI64Add:
							combined = c1 + c2
						case OpI64Or:
							combined = c1 | c2
						case OpI64Xor:
							combined = c1 ^ c2
						}
						if combined == 0 {
							return remapTo(innerX)
						}
						if nd.Op == OpI64Or && combined == ^uint64(0) {
							return foldConst64(^uint64(0))
						}
						if cid := mkConst64(combined); cid != NoVal {
							nd.Arg0, nd.Arg1 = innerX, cid
							return false, true
						}
					}
				}
			}
			// Rotate recognition: (x << k) |/^/+ (x >>u (64 - k)) -> rotl(x, k).
			if !nd.NeedOF() && !n0.Dead && !n1.Dead && n0.Arg0 != NoVal && n0.Arg1 != NoVal && n1.Arg0 != NoVal && n1.Arg1 != NoVal {
				var shlN, shrN *Node
				if n0.Op == OpI64Shl && n1.Op == OpI64ShrU {
					shlN, shrN = n0, n1
				} else if n1.Op == OpI64Shl && n0.Op == OpI64ShrU {
					shlN, shrN = n1, n0
				}
				if shlN != nil {
					x0, x1 := resolve(shlN.Arg0), resolve(shrN.Arg0)
					if x0 == x1 {
						c1ID, c2ID := resolve(shlN.Arg1), resolve(shrN.Arg1)
						if f.Nodes[c1ID].Op == OpConstI64 && f.Nodes[c2ID].Op == OpConstI64 {
							k1 := f.Nodes[c1ID].Imm64 & 63
							k2 := f.Nodes[c2ID].Imm64 & 63
							if k1 > 0 && k2 > 0 && k1+k2 == 64 {
								nd.Op, nd.Arg0, nd.Arg1 = OpI64Rotl, x0, c1ID
								return false, true
							}
						}
					}
				}
			}
			switch nd.Op {
			case OpI64Add:
				if !nd.NeedOF() {
					if !n0.Dead && n0.Op == OpI64Sub && n0.Arg0 != NoVal && n0.Arg1 != NoVal && resolve(n0.Arg1) == a1 {
						return remapTo(resolve(n0.Arg0))
					}
					if !n1.Dead && n1.Op == OpI64Sub && n1.Arg0 != NoVal && n1.Arg1 != NoVal && resolve(n1.Arg1) == a0 {
						return remapTo(resolve(n1.Arg0))
					}
					if !n1.Dead && n1.Op == OpI64Sub && n1.Arg0 != NoVal && n1.Arg1 != NoVal &&
						f.Nodes[resolve(n1.Arg0)].Op == OpConstI64 && f.Nodes[resolve(n1.Arg0)].Imm64 == 0 {
						nd.Op, nd.Arg0, nd.Arg1 = OpI64Sub, a0, resolve(n1.Arg1)
						return false, true
					}
					if !n0.Dead && n0.Op == OpI64Sub && n0.Arg0 != NoVal && n0.Arg1 != NoVal &&
						f.Nodes[resolve(n0.Arg0)].Op == OpConstI64 && f.Nodes[resolve(n0.Arg0)].Imm64 == 0 {
						nd.Op, nd.Arg0, nd.Arg1 = OpI64Sub, a1, resolve(n0.Arg1)
						return false, true
					}
					// (x - c1) + c2 -> x + (c2 - c1)
					if n1.Op == OpConstI64 && !n0.Dead && n0.Op == OpI64Sub && n0.Arg0 != NoVal && n0.Arg1 != NoVal && f.Nodes[resolve(n0.Arg1)].Op == OpConstI64 {
						innerX := resolve(n0.Arg0)
						diff := n1.Imm64 - f.Nodes[resolve(n0.Arg1)].Imm64
						if diff == 0 {
							return remapTo(innerX)
						}
						if cid := mkConst64(diff); cid != NoVal {
							nd.Arg0, nd.Arg1 = innerX, cid
							return false, true
						}
					}
					if n0.Op == OpConstI64 && !n1.Dead && n1.Op == OpI64Sub && n1.Arg0 != NoVal && n1.Arg1 != NoVal && f.Nodes[resolve(n1.Arg1)].Op == OpConstI64 {
						innerX := resolve(n1.Arg0)
						diff := n0.Imm64 - f.Nodes[resolve(n1.Arg1)].Imm64
						if diff == 0 {
							return remapTo(innerX)
						}
						if cid := mkConst64(diff); cid != NoVal {
							nd.Arg0, nd.Arg1 = innerX, cid
							return false, true
						}
					}
				}
			case OpI64Xor:
				if !n0.Dead && n0.Op == OpI64Xor && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
					if resolve(n0.Arg1) == a1 {
						return remapTo(resolve(n0.Arg0))
					}
					if resolve(n0.Arg0) == a1 {
						return remapTo(resolve(n0.Arg1))
					}
				}
				if !n1.Dead && n1.Op == OpI64Xor && n1.Arg0 != NoVal && n1.Arg1 != NoVal {
					if resolve(n1.Arg1) == a0 {
						return remapTo(resolve(n1.Arg0))
					}
					if resolve(n1.Arg0) == a0 {
						return remapTo(resolve(n1.Arg1))
					}
				}
				// (x | c) ^ c -> x & ^c
				{
					var orN *Node
					var c uint64
					if n1.Op == OpConstI64 && !n0.Dead && n0.Op == OpI64Or && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
						orN, c = n0, n1.Imm64
					} else if n0.Op == OpConstI64 && !n1.Dead && n1.Op == OpI64Or && n1.Arg0 != NoVal && n1.Arg1 != NoVal {
						orN, c = n1, n0.Imm64
					}
					if orN != nil {
						var innerX uint16 = NoVal
						if c1n := &f.Nodes[resolve(orN.Arg1)]; c1n.Op == OpConstI64 && c1n.Imm64 == c {
							innerX = resolve(orN.Arg0)
						} else if c1n := &f.Nodes[resolve(orN.Arg0)]; c1n.Op == OpConstI64 && c1n.Imm64 == c {
							innerX = resolve(orN.Arg1)
						}
						if innerX != NoVal {
							if cid := mkConst64(^c); cid != NoVal {
								nd.Op, nd.Arg0, nd.Arg1 = OpI64And, innerX, cid
								return false, true
							}
						}
					}
				}
			case OpI64Or:
				// (x & c1) | c2 -> x | c2 when (c1 | c2) == ^uint64(0)
				{
					var andN *Node
					var c2 uint64
					c2OnRight := false
					if n1.Op == OpConstI64 && !n0.Dead && n0.Op == OpI64And && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
						andN, c2, c2OnRight = n0, n1.Imm64, true
					} else if n0.Op == OpConstI64 && !n1.Dead && n1.Op == OpI64And && n1.Arg0 != NoVal && n1.Arg1 != NoVal {
						andN, c2 = n1, n0.Imm64
					}
					if andN != nil {
						var innerX uint16 = NoVal
						var c1 uint64
						if c1n := &f.Nodes[resolve(andN.Arg1)]; c1n.Op == OpConstI64 {
							innerX, c1 = resolve(andN.Arg0), c1n.Imm64
						} else if c1n := &f.Nodes[resolve(andN.Arg0)]; c1n.Op == OpConstI64 {
							innerX, c1 = resolve(andN.Arg1), c1n.Imm64
						}
						if innerX != NoVal && (c1|c2) == ^uint64(0) {
							if c2OnRight {
								nd.Arg0 = innerX
							} else {
								nd.Arg1 = innerX
							}
							return false, true
						}
					}
				}
				if !n1.Dead && n1.Op == OpI64And && n1.Arg0 != NoVal && n1.Arg1 != NoVal &&
					(resolve(n1.Arg0) == a0 || resolve(n1.Arg1) == a0) {
					return remapTo(a0)
				}
				if !n0.Dead && n0.Op == OpI64And && n0.Arg0 != NoVal && n0.Arg1 != NoVal &&
					(resolve(n0.Arg0) == a1 || resolve(n0.Arg1) == a1) {
					return remapTo(a1)
				}
				// (x & c1) | (x & c2) -> x & (c1 | c2) (or x if all-ones)
				if !n0.Dead && !n1.Dead && n0.Op == OpI64And && n1.Op == OpI64And &&
					n0.Arg0 != NoVal && n0.Arg1 != NoVal && n1.Arg0 != NoVal && n1.Arg1 != NoVal {
					x0, c0, ok0 := uint16(NoVal), uint64(0), false
					if f.Nodes[resolve(n0.Arg1)].Op == OpConstI64 {
						x0, c0, ok0 = resolve(n0.Arg0), f.Nodes[resolve(n0.Arg1)].Imm64, true
					} else if f.Nodes[resolve(n0.Arg0)].Op == OpConstI64 {
						x0, c0, ok0 = resolve(n0.Arg1), f.Nodes[resolve(n0.Arg0)].Imm64, true
					}
					if ok0 {
						x1, c1, ok1 := uint16(NoVal), uint64(0), false
						if f.Nodes[resolve(n1.Arg1)].Op == OpConstI64 {
							x1, c1, ok1 = resolve(n1.Arg0), f.Nodes[resolve(n1.Arg1)].Imm64, true
						} else if f.Nodes[resolve(n1.Arg0)].Op == OpConstI64 {
							x1, c1, ok1 = resolve(n1.Arg1), f.Nodes[resolve(n1.Arg0)].Imm64, true
						}
						if ok1 && x0 == x1 {
							comb := c0 | c1
							if comb == ^uint64(0) {
								return remapTo(x0)
							}
							if cid := mkConst64(comb); cid != NoVal {
								nd.Op, nd.Arg0, nd.Arg1 = OpI64And, x0, cid
								return false, true
							}
						}
					}
				}
			}
		}
	case OpI32And:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n0.Op == OpConstI32 && n1.Op == OpConstI32 {
				return foldConst32(uint64(uint32(n0.Imm64) & uint32(n1.Imm64)))
			}
			if a0 == a1 {
				return remapTo(a0)
			}
			if (n1.Op == OpConstI32 && uint32(n1.Imm64) == 0) || (n0.Op == OpConstI32 && uint32(n0.Imm64) == 0) {
				return foldConst32(0)
			}
			if n1.Op == OpConstI32 && uint32(n1.Imm64) == 0xFFFFFFFF {
				return remapTo(a0)
			}
			if n0.Op == OpConstI32 && uint32(n0.Imm64) == 0xFFFFFFFF {
				return remapTo(a1)
			}
			if !n1.Dead && n1.Op == OpI32Or && n1.Arg0 != NoVal && n1.Arg1 != NoVal &&
				(resolve(n1.Arg0) == a0 || resolve(n1.Arg1) == a0) {
				return remapTo(a0)
			}
			if !n0.Dead && n0.Op == OpI32Or && n0.Arg0 != NoVal && n0.Arg1 != NoVal &&
				(resolve(n0.Arg0) == a1 || resolve(n0.Arg1) == a1) {
				return remapTo(a1)
			}
			// Redundant mask elimination when x's high bits are already proven zero.
			var xID uint16 = NoVal
			var mask uint32
			if n1.Op == OpConstI32 {
				xID, mask = a0, uint32(n1.Imm64)
			} else if n0.Op == OpConstI32 {
				xID, mask = a1, uint32(n0.Imm64)
			}
			if xID != NoVal {
				xn := &f.Nodes[xID]
				if !xn.Dead {
					switch xn.Op {
					case OpLoad, OpGCV6StructGet, OpGCV6ArrayLoad:
						sub := xn.Sub &^ MemFlagMask
						if (sub == MemI8U && (mask&0xFF) == 0xFF) || (sub == MemI16U && (mask&0xFFFF) == 0xFFFF) {
							return remapTo(xID)
						}
					case OpI32ShrU:
						if xn.Arg1 != NoVal {
							if kn := &f.Nodes[resolve(xn.Arg1)]; kn.Op == OpConstI32 {
								live := uint32(0xFFFFFFFF) >> (uint32(kn.Imm64) & 31)
								if (mask & live) == live {
									return remapTo(xID)
								}
							}
						}
					case OpI32Or, OpI32Xor:
						// (x | c1) & mask -> x & mask and (x ^ c1) & mask -> x & mask when c1 & mask == 0.
						if xn.Arg0 != NoVal && xn.Arg1 != NoVal {
							var innerX uint16 = NoVal
							var c1 uint32
							if c1n := &f.Nodes[resolve(xn.Arg1)]; c1n.Op == OpConstI32 {
								innerX, c1 = resolve(xn.Arg0), uint32(c1n.Imm64)
							} else if c1n := &f.Nodes[resolve(xn.Arg0)]; c1n.Op == OpConstI32 {
								innerX, c1 = resolve(xn.Arg1), uint32(c1n.Imm64)
							}
							if innerX != NoVal && (c1&mask) == 0 {
								if n1.Op == OpConstI32 {
									nd.Arg0 = innerX
								} else {
									nd.Arg1 = innerX
								}
								return false, true
							}
						}
					case OpI32Add:
						// (x + c1) & ((1<<k)-1) -> x & ((1<<k)-1) when (c1 & ((1<<k)-1)) == 0.
						if (mask&(mask+1)) == 0 && xn.Arg0 != NoVal && xn.Arg1 != NoVal {
							var innerX uint16 = NoVal
							var c1 uint32
							if c1n := &f.Nodes[resolve(xn.Arg1)]; c1n.Op == OpConstI32 {
								innerX, c1 = resolve(xn.Arg0), uint32(c1n.Imm64)
							} else if c1n := &f.Nodes[resolve(xn.Arg0)]; c1n.Op == OpConstI32 {
								innerX, c1 = resolve(xn.Arg1), uint32(c1n.Imm64)
							}
							if innerX != NoVal && (c1&mask) == 0 {
								if n1.Op == OpConstI32 {
									nd.Arg0 = innerX
								} else {
									nd.Arg1 = innerX
								}
								return false, true
							}
						}
					case OpI32And:
						if xn.Arg0 != NoVal && xn.Arg1 != NoVal {
							var innerX uint16 = NoVal
							var c1 uint32
							if c1n := &f.Nodes[resolve(xn.Arg1)]; c1n.Op == OpConstI32 {
								innerX, c1 = resolve(xn.Arg0), uint32(c1n.Imm64)
							} else if c1n := &f.Nodes[resolve(xn.Arg0)]; c1n.Op == OpConstI32 {
								innerX, c1 = resolve(xn.Arg1), uint32(c1n.Imm64)
							}
							if innerX != NoVal {
								combined := mask & c1
								if combined == c1 {
									return remapTo(xID)
								}
								if combined == 0 {
									return foldConst32(0)
								}
								if cid := mkConst32(uint64(combined)); cid != NoVal {
									nd.Arg0, nd.Arg1 = innerX, cid
									return false, true
								}
							}
						}
					default:
						if isBool01Op(xn.Op) && (mask&1) == 1 {
							return remapTo(xID)
						}
					}
				}
			}
			// Signed range check -> single unsigned range check:
			//   (x >=s 0) & (x <s C)  -> x <u C   (when int32(C) >= 0)
			//   (x >=s 0) & (x <=s C) -> x <=u C  (when int32(C) >= 0)
			if !n0.Dead && !n1.Dead {
				matchRangeAnd := func(geN, hiN *Node) (uint16, uint16, Op, bool) {
					var x uint16 = NoVal
					if geN.Op == OpI32GeS && geN.Arg0 != NoVal && geN.Arg1 != NoVal {
						if c := &f.Nodes[resolve(geN.Arg1)]; c.Op == OpConstI32 && uint32(c.Imm64) == 0 {
							x = resolve(geN.Arg0)
						}
					} else if geN.Op == OpI32LeS && geN.Arg0 != NoVal && geN.Arg1 != NoVal {
						if c := &f.Nodes[resolve(geN.Arg0)]; c.Op == OpConstI32 && uint32(c.Imm64) == 0 {
							x = resolve(geN.Arg1)
						}
					}
					if x == NoVal || hiN.Arg0 == NoVal || hiN.Arg1 == NoVal {
						return NoVal, NoVal, 0, false
					}
					ha0, ha1 := resolve(hiN.Arg0), resolve(hiN.Arg1)
					var lim uint16 = NoVal
					var newOp Op
					switch hiN.Op {
					case OpI32LtS:
						if ha0 == x {
							lim, newOp = ha1, OpI32LtU
						}
					case OpI32GtS:
						if ha1 == x {
							lim, newOp = ha0, OpI32LtU
						}
					case OpI32LeS:
						if ha0 == x {
							lim, newOp = ha1, OpI32LeU
						}
					case OpI32GeS:
						if ha1 == x {
							lim, newOp = ha0, OpI32LeU
						}
					}
					if lim == NoVal {
						return NoVal, NoVal, 0, false
					}
					ln := &f.Nodes[lim]
					if (ln.Op == OpConstI32 && int32(ln.Imm64) >= 0) || f.irKnownLZ32(lim) >= 1 {
						return x, lim, newOp, true
					}
					return NoVal, NoVal, 0, false
				}
				if x, lim, newOp, ok := matchRangeAnd(n0, n1); ok {
					nd.Op, nd.Arg0, nd.Arg1 = newOp, x, lim
					return false, true
				}
				if x, lim, newOp, ok := matchRangeAnd(n1, n0); ok {
					nd.Op, nd.Arg0, nd.Arg1 = newOp, x, lim
					return false, true
				}
			}
		}
	case OpI64And:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n0.Op == OpConstI64 && n1.Op == OpConstI64 {
				return foldConst64(n0.Imm64 & n1.Imm64)
			}
			if a0 == a1 {
				return remapTo(a0)
			}
			if (n1.Op == OpConstI64 && n1.Imm64 == 0) || (n0.Op == OpConstI64 && n0.Imm64 == 0) {
				return foldConst64(0)
			}
			if n1.Op == OpConstI64 && n1.Imm64 == ^uint64(0) {
				return remapTo(a0)
			}
			if n0.Op == OpConstI64 && n0.Imm64 == ^uint64(0) {
				return remapTo(a1)
			}
			if !n1.Dead && n1.Op == OpI64Or && n1.Arg0 != NoVal && n1.Arg1 != NoVal &&
				(resolve(n1.Arg0) == a0 || resolve(n1.Arg1) == a0) {
				return remapTo(a0)
			}
			if !n0.Dead && n0.Op == OpI64Or && n0.Arg0 != NoVal && n0.Arg1 != NoVal &&
				(resolve(n0.Arg0) == a1 || resolve(n0.Arg1) == a1) {
				return remapTo(a1)
			}
			// Redundant mask elimination when x's high bits are already proven zero.
			var xID uint16 = NoVal
			var mask uint64
			if n1.Op == OpConstI64 {
				xID, mask = a0, n1.Imm64
			} else if n0.Op == OpConstI64 {
				xID, mask = a1, n0.Imm64
			}
			if xID != NoVal {
				xn := &f.Nodes[xID]
				if !xn.Dead {
					switch xn.Op {
					case OpI64ExtendI32U:
						if (mask & 0xFFFFFFFF) == 0xFFFFFFFF {
							return remapTo(xID)
						}
					case OpLoad, OpGCV6StructGet, OpGCV6ArrayLoad:
						sub := xn.Sub &^ MemFlagMask
						if (sub == MemI8U && (mask&0xFF) == 0xFF) ||
							(sub == MemI16U && (mask&0xFFFF) == 0xFFFF) ||
							(sub == MemI32U && (mask&0xFFFFFFFF) == 0xFFFFFFFF) {
							return remapTo(xID)
						}
					case OpI64ShrU:
						if xn.Arg1 != NoVal {
							if kn := &f.Nodes[resolve(xn.Arg1)]; kn.Op == OpConstI64 {
								live := ^uint64(0) >> (kn.Imm64 & 63)
								if (mask & live) == live {
									return remapTo(xID)
								}
							}
						}
					case OpI64Or, OpI64Xor:
						// (x | c1) & mask -> x & mask and (x ^ c1) & mask -> x & mask when c1 & mask == 0.
						if xn.Arg0 != NoVal && xn.Arg1 != NoVal {
							var innerX uint16 = NoVal
							var c1 uint64
							if c1n := &f.Nodes[resolve(xn.Arg1)]; c1n.Op == OpConstI64 {
								innerX, c1 = resolve(xn.Arg0), c1n.Imm64
							} else if c1n := &f.Nodes[resolve(xn.Arg0)]; c1n.Op == OpConstI64 {
								innerX, c1 = resolve(xn.Arg1), c1n.Imm64
							}
							if innerX != NoVal && (c1&mask) == 0 {
								if n1.Op == OpConstI64 {
									nd.Arg0 = innerX
								} else {
									nd.Arg1 = innerX
								}
								return false, true
							}
						}
					case OpI64Add:
						// (x + c1) & ((1<<k)-1) -> x & ((1<<k)-1) when (c1 & ((1<<k)-1)) == 0.
						if (mask&(mask+1)) == 0 && xn.Arg0 != NoVal && xn.Arg1 != NoVal {
							var innerX uint16 = NoVal
							var c1 uint64
							if c1n := &f.Nodes[resolve(xn.Arg1)]; c1n.Op == OpConstI64 {
								innerX, c1 = resolve(xn.Arg0), c1n.Imm64
							} else if c1n := &f.Nodes[resolve(xn.Arg0)]; c1n.Op == OpConstI64 {
								innerX, c1 = resolve(xn.Arg1), c1n.Imm64
							}
							if innerX != NoVal && (c1&mask) == 0 {
								if n1.Op == OpConstI64 {
									nd.Arg0 = innerX
								} else {
									nd.Arg1 = innerX
								}
								return false, true
							}
						}
					case OpI64And:
						if xn.Arg0 != NoVal && xn.Arg1 != NoVal {
							var innerX uint16 = NoVal
							var c1 uint64
							if c1n := &f.Nodes[resolve(xn.Arg1)]; c1n.Op == OpConstI64 {
								innerX, c1 = resolve(xn.Arg0), c1n.Imm64
							} else if c1n := &f.Nodes[resolve(xn.Arg0)]; c1n.Op == OpConstI64 {
								innerX, c1 = resolve(xn.Arg1), c1n.Imm64
							}
							if innerX != NoVal {
								combined := mask & c1
								if combined == c1 {
									return remapTo(xID)
								}
								if combined == 0 {
									return foldConst64(0)
								}
								if cid := mkConst64(combined); cid != NoVal {
									nd.Arg0, nd.Arg1 = innerX, cid
									return false, true
								}
							}
						}
					}
				}
			}
		}
	case OpI32Sub:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			if a0 == a1 {
				return foldConst32(0)
			}
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if !nd.NeedOF() && n0.Op == OpConstI32 && n1.Op == OpConstI32 {
				return foldConst32(uint64(uint32(n0.Imm64) - uint32(n1.Imm64)))
			}
			if n1.Op == OpConstI32 && uint32(n1.Imm64) == 0 {
				return remapTo(a0)
			}
			if !nd.NeedOF() {
				if !n0.Dead && n0.Op == OpI32Add && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
					if resolve(n0.Arg1) == a1 {
						return remapTo(resolve(n0.Arg0))
					}
					if resolve(n0.Arg0) == a1 {
						return remapTo(resolve(n0.Arg1))
					}
					// (x + c1) - c2 -> x + (c1 - c2)
					if n1.Op == OpConstI32 {
						var innerX uint16 = NoVal
						var c1 uint32
						if c1n := &f.Nodes[resolve(n0.Arg1)]; c1n.Op == OpConstI32 {
							innerX, c1 = resolve(n0.Arg0), uint32(c1n.Imm64)
						} else if c1n := &f.Nodes[resolve(n0.Arg0)]; c1n.Op == OpConstI32 {
							innerX, c1 = resolve(n0.Arg1), uint32(c1n.Imm64)
						}
						if innerX != NoVal {
							diff := c1 - uint32(n1.Imm64)
							if diff == 0 {
								return remapTo(innerX)
							}
							if cid := mkConst32(uint64(diff)); cid != NoVal {
								nd.Op, nd.Arg0, nd.Arg1 = OpI32Add, innerX, cid
								return false, true
							}
						}
					}
				}
				// (x - c1) - c2 -> x - (c1 + c2)
				if n1.Op == OpConstI32 && !n0.Dead && n0.Op == OpI32Sub && n0.Arg0 != NoVal && n0.Arg1 != NoVal && f.Nodes[resolve(n0.Arg1)].Op == OpConstI32 {
					innerX := resolve(n0.Arg0)
					sum := uint32(f.Nodes[resolve(n0.Arg1)].Imm64) + uint32(n1.Imm64)
					if sum == 0 {
						return remapTo(innerX)
					}
					if cid := mkConst32(uint64(sum)); cid != NoVal {
						nd.Arg0, nd.Arg1 = innerX, cid
						return false, true
					}
				}
				// x - (x & c) -> x & ^c
				if !n1.Dead && n1.Op == OpI32And && n1.Arg0 != NoVal && n1.Arg1 != NoVal {
					var c uint32
					matched := false
					if resolve(n1.Arg0) == a0 && f.Nodes[resolve(n1.Arg1)].Op == OpConstI32 {
						c, matched = uint32(f.Nodes[resolve(n1.Arg1)].Imm64), true
					} else if resolve(n1.Arg1) == a0 && f.Nodes[resolve(n1.Arg0)].Op == OpConstI32 {
						c, matched = uint32(f.Nodes[resolve(n1.Arg0)].Imm64), true
					}
					if matched {
						if cid := mkConst32(uint64(^c)); cid != NoVal {
							nd.Op, nd.Arg0, nd.Arg1 = OpI32And, a0, cid
							return false, true
						}
					}
				}
				if !n1.Dead && n1.Op == OpI32Sub && n1.Arg0 != NoVal && n1.Arg1 != NoVal {
					ia0, ia1 := resolve(n1.Arg0), resolve(n1.Arg1)
					if ia0 == a0 {
						// x - (x - y) -> y
						return remapTo(ia1)
					}
					if n0.Op == OpConstI32 && uint32(n0.Imm64) == 0 {
						if f.Nodes[ia0].Op == OpConstI32 && uint32(f.Nodes[ia0].Imm64) == 0 {
							return remapTo(ia1)
						}
						// 0 - (a - b) -> b - a
						nd.Arg0, nd.Arg1 = ia1, ia0
						return false, true
					}
					if f.Nodes[ia0].Op == OpConstI32 && uint32(f.Nodes[ia0].Imm64) == 0 {
						nd.Op, nd.Arg0, nd.Arg1 = OpI32Add, a0, ia1
						return false, true
					}
				}
			}
		}
	case OpI64Sub:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			if a0 == a1 {
				return foldConst64(0)
			}
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if !nd.NeedOF() && n0.Op == OpConstI64 && n1.Op == OpConstI64 {
				return foldConst64(n0.Imm64 - n1.Imm64)
			}
			if n1.Op == OpConstI64 && n1.Imm64 == 0 {
				return remapTo(a0)
			}
			if !nd.NeedOF() {
				if !n0.Dead && n0.Op == OpI64Add && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
					if resolve(n0.Arg1) == a1 {
						return remapTo(resolve(n0.Arg0))
					}
					if resolve(n0.Arg0) == a1 {
						return remapTo(resolve(n0.Arg1))
					}
					// (x + c1) - c2 -> x + (c1 - c2)
					if n1.Op == OpConstI64 {
						var innerX uint16 = NoVal
						var c1 uint64
						if c1n := &f.Nodes[resolve(n0.Arg1)]; c1n.Op == OpConstI64 {
							innerX, c1 = resolve(n0.Arg0), c1n.Imm64
						} else if c1n := &f.Nodes[resolve(n0.Arg0)]; c1n.Op == OpConstI64 {
							innerX, c1 = resolve(n0.Arg1), c1n.Imm64
						}
						if innerX != NoVal {
							diff := c1 - n1.Imm64
							if diff == 0 {
								return remapTo(innerX)
							}
							if cid := mkConst64(diff); cid != NoVal {
								nd.Op, nd.Arg0, nd.Arg1 = OpI64Add, innerX, cid
								return false, true
							}
						}
					}
				}
				// (x - c1) - c2 -> x - (c1 + c2)
				if n1.Op == OpConstI64 && !n0.Dead && n0.Op == OpI64Sub && n0.Arg0 != NoVal && n0.Arg1 != NoVal && f.Nodes[resolve(n0.Arg1)].Op == OpConstI64 {
					innerX := resolve(n0.Arg0)
					sum := f.Nodes[resolve(n0.Arg1)].Imm64 + n1.Imm64
					if sum == 0 {
						return remapTo(innerX)
					}
					if cid := mkConst64(sum); cid != NoVal {
						nd.Arg0, nd.Arg1 = innerX, cid
						return false, true
					}
				}
				// x - (x & c) -> x & ^c
				if !n1.Dead && n1.Op == OpI64And && n1.Arg0 != NoVal && n1.Arg1 != NoVal {
					var c uint64
					matched := false
					if resolve(n1.Arg0) == a0 && f.Nodes[resolve(n1.Arg1)].Op == OpConstI64 {
						c, matched = f.Nodes[resolve(n1.Arg1)].Imm64, true
					} else if resolve(n1.Arg1) == a0 && f.Nodes[resolve(n1.Arg0)].Op == OpConstI64 {
						c, matched = f.Nodes[resolve(n1.Arg0)].Imm64, true
					}
					if matched {
						if cid := mkConst64(^c); cid != NoVal {
							nd.Op, nd.Arg0, nd.Arg1 = OpI64And, a0, cid
							return false, true
						}
					}
				}
				if !n1.Dead && n1.Op == OpI64Sub && n1.Arg0 != NoVal && n1.Arg1 != NoVal {
					ia0, ia1 := resolve(n1.Arg0), resolve(n1.Arg1)
					if ia0 == a0 {
						// x - (x - y) -> y
						return remapTo(ia1)
					}
					if n0.Op == OpConstI64 && n0.Imm64 == 0 {
						if f.Nodes[ia0].Op == OpConstI64 && f.Nodes[ia0].Imm64 == 0 {
							return remapTo(ia1)
						}
						// 0 - (a - b) -> b - a
						nd.Arg0, nd.Arg1 = ia1, ia0
						return false, true
					}
					if f.Nodes[ia0].Op == OpConstI64 && f.Nodes[ia0].Imm64 == 0 {
						nd.Op, nd.Arg0, nd.Arg1 = OpI64Add, a0, ia1
						return false, true
					}
				}
			}
		}
	case OpI32DivS, OpI32DivU:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n1.Op == OpConstI32 {
				d := uint32(n1.Imm64)
				if d == 1 {
					return remapTo(a0)
				}
				if d != 0 && n0.Op == OpConstI32 {
					if nd.Op == OpI32DivU {
						return foldConst32(uint64(uint32(n0.Imm64) / d))
					}
					s0, s1 := int32(n0.Imm64), int32(d)
					if !(s0 == -0x80000000 && s1 == -1) {
						return foldConst32(uint64(uint32(s0 / s1)))
					}
				}
				if nd.Op == OpI32DivU && d > 1 && (d&(d-1)) == 0 {
					if cid := mkConst32(uint64(bits.TrailingZeros32(d))); cid != NoVal {
						nd.Op, nd.Arg0, nd.Arg1 = OpI32ShrU, a0, cid
						return false, true
					}
				}
			}
		}
	case OpI32RemS, OpI32RemU:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n1.Op == OpConstI32 {
				d := uint32(n1.Imm64)
				if d == 1 || (nd.Op == OpI32RemS && int32(d) == -1) {
					return foldConst32(0)
				}
				if d != 0 && n0.Op == OpConstI32 {
					if nd.Op == OpI32RemU {
						return foldConst32(uint64(uint32(n0.Imm64) % d))
					}
					return foldConst32(uint64(uint32(int32(n0.Imm64) % int32(d))))
				}
				if nd.Op == OpI32RemU && d > 1 && (d&(d-1)) == 0 {
					if cid := mkConst32(uint64(d - 1)); cid != NoVal {
						nd.Op, nd.Arg0, nd.Arg1 = OpI32And, a0, cid
						return false, true
					}
				}
			}
		}
	case OpI64DivS, OpI64DivU:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n1.Op == OpConstI64 {
				d := n1.Imm64
				if d == 1 {
					return remapTo(a0)
				}
				if d != 0 && n0.Op == OpConstI64 {
					if nd.Op == OpI64DivU {
						return foldConst64(n0.Imm64 / d)
					}
					s0, s1 := int64(n0.Imm64), int64(d)
					if !(s0 == -0x8000000000000000 && s1 == -1) {
						return foldConst64(uint64(s0 / s1))
					}
				}
				if nd.Op == OpI64DivU && d > 1 && (d&(d-1)) == 0 {
					if cid := mkConst64(uint64(bits.TrailingZeros64(d))); cid != NoVal {
						nd.Op, nd.Arg0, nd.Arg1 = OpI64ShrU, a0, cid
						return false, true
					}
				}
			}
		}
	case OpI64RemS, OpI64RemU:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n1.Op == OpConstI64 {
				d := n1.Imm64
				if d == 1 || (nd.Op == OpI64RemS && int64(d) == -1) {
					return foldConst64(0)
				}
				if d != 0 && n0.Op == OpConstI64 {
					if nd.Op == OpI64RemU {
						return foldConst64(n0.Imm64 % d)
					}
					return foldConst64(uint64(int64(n0.Imm64) % int64(d)))
				}
				if nd.Op == OpI64RemU && d > 1 && (d&(d-1)) == 0 {
					if cid := mkConst64(d - 1); cid != NoVal {
						nd.Op, nd.Arg0, nd.Arg1 = OpI64And, a0, cid
						return false, true
					}
				}
			}
		}
	case OpI32Mul:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if !nd.NeedOF() && n0.Op == OpConstI32 && n1.Op == OpConstI32 {
				return foldConst32(uint64(uint32(n0.Imm64) * uint32(n1.Imm64)))
			}
			if (n1.Op == OpConstI32 && uint32(n1.Imm64) == 0) || (n0.Op == OpConstI32 && uint32(n0.Imm64) == 0) {
				return foldConst32(0)
			}
			if n1.Op == OpConstI32 && uint32(n1.Imm64) == 1 {
				return remapTo(a0)
			}
			if n0.Op == OpConstI32 && uint32(n0.Imm64) == 1 {
				return remapTo(a1)
			}
			// (x * c1) * c2 -> x * (c1 * c2)
			if !nd.NeedOF() {
				var xID uint16 = NoVal
				var c2 uint32
				if n1.Op == OpConstI32 {
					xID, c2 = a0, uint32(n1.Imm64)
				} else if n0.Op == OpConstI32 {
					xID, c2 = a1, uint32(n0.Imm64)
				}
				if xID != NoVal && !f.Nodes[xID].Dead && f.Nodes[xID].Op == OpI32Mul && f.Nodes[xID].Arg0 != NoVal && f.Nodes[xID].Arg1 != NoVal {
					xn := &f.Nodes[xID]
					var innerX uint16 = NoVal
					var c1 uint32
					if f.Nodes[resolve(xn.Arg1)].Op == OpConstI32 {
						innerX, c1 = resolve(xn.Arg0), uint32(f.Nodes[resolve(xn.Arg1)].Imm64)
					} else if f.Nodes[resolve(xn.Arg0)].Op == OpConstI32 {
						innerX, c1 = resolve(xn.Arg1), uint32(f.Nodes[resolve(xn.Arg0)].Imm64)
					}
					if innerX != NoVal {
						prod := c1 * c2
						if prod == 0 {
							return foldConst32(0)
						}
						if prod == 1 {
							return remapTo(innerX)
						}
						if cid := mkConst32(uint64(prod)); cid != NoVal {
							nd.Arg0, nd.Arg1 = innerX, cid
							return false, true
						}
					}
				}
				// (0 - x) * c -> x * (-c)
				if xID != NoVal && !f.Nodes[xID].Dead && f.Nodes[xID].Op == OpI32Sub && f.Nodes[xID].Arg0 != NoVal && f.Nodes[xID].Arg1 != NoVal &&
					f.Nodes[resolve(f.Nodes[xID].Arg0)].Op == OpConstI32 && uint32(f.Nodes[resolve(f.Nodes[xID].Arg0)].Imm64) == 0 {
					innerX := resolve(f.Nodes[xID].Arg1)
					negC := uint32(-int32(c2))
					if negC == 1 {
						return remapTo(innerX)
					}
					if cid := mkConst32(uint64(negC)); cid != NoVal {
						nd.Arg0, nd.Arg1 = innerX, cid
						return false, true
					}
				}
				// x * 2^k -> x << k (unlocks LEA, ARM64 shifted-operand fusion, UBFX, known-bits).
				if xID != NoVal && c2 > 1 && (c2&(c2-1)) == 0 {
					if cid := mkConst32(uint64(bits.TrailingZeros32(c2))); cid != NoVal {
						nd.Op, nd.Arg0, nd.Arg1 = OpI32Shl, xID, cid
						return false, true
					}
				}
			}
		}
	case OpI64Mul:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if !nd.NeedOF() && n0.Op == OpConstI64 && n1.Op == OpConstI64 {
				return foldConst64(n0.Imm64 * n1.Imm64)
			}
			if (n1.Op == OpConstI64 && n1.Imm64 == 0) || (n0.Op == OpConstI64 && n0.Imm64 == 0) {
				return foldConst64(0)
			}
			if n1.Op == OpConstI64 && n1.Imm64 == 1 {
				return remapTo(a0)
			}
			if n0.Op == OpConstI64 && n0.Imm64 == 1 {
				return remapTo(a1)
			}
			// (x * c1) * c2 -> x * (c1 * c2)
			if !nd.NeedOF() {
				var xID uint16 = NoVal
				var c2 uint64
				if n1.Op == OpConstI64 {
					xID, c2 = a0, n1.Imm64
				} else if n0.Op == OpConstI64 {
					xID, c2 = a1, n0.Imm64
				}
				if xID != NoVal && !f.Nodes[xID].Dead && f.Nodes[xID].Op == OpI64Mul && f.Nodes[xID].Arg0 != NoVal && f.Nodes[xID].Arg1 != NoVal {
					xn := &f.Nodes[xID]
					var innerX uint16 = NoVal
					var c1 uint64
					if f.Nodes[resolve(xn.Arg1)].Op == OpConstI64 {
						innerX, c1 = resolve(xn.Arg0), f.Nodes[resolve(xn.Arg1)].Imm64
					} else if f.Nodes[resolve(xn.Arg0)].Op == OpConstI64 {
						innerX, c1 = resolve(xn.Arg1), f.Nodes[resolve(xn.Arg0)].Imm64
					}
					if innerX != NoVal {
						prod := c1 * c2
						if prod == 0 {
							return foldConst64(0)
						}
						if prod == 1 {
							return remapTo(innerX)
						}
						if cid := mkConst64(prod); cid != NoVal {
							nd.Arg0, nd.Arg1 = innerX, cid
							return false, true
						}
					}
				}
				// (0 - x) * c -> x * (-c)
				if xID != NoVal && !f.Nodes[xID].Dead && f.Nodes[xID].Op == OpI64Sub && f.Nodes[xID].Arg0 != NoVal && f.Nodes[xID].Arg1 != NoVal &&
					f.Nodes[resolve(f.Nodes[xID].Arg0)].Op == OpConstI64 && f.Nodes[resolve(f.Nodes[xID].Arg0)].Imm64 == 0 {
					innerX := resolve(f.Nodes[xID].Arg1)
					negC := uint64(-int64(c2))
					if negC == 1 {
						return remapTo(innerX)
					}
					if cid := mkConst64(negC); cid != NoVal {
						nd.Arg0, nd.Arg1 = innerX, cid
						return false, true
					}
				}
				// x * 2^k -> x << k.
				if xID != NoVal && c2 > 1 && (c2&(c2-1)) == 0 {
					if cid := mkConst64(uint64(bits.TrailingZeros64(c2))); cid != NoVal {
						nd.Op, nd.Arg0, nd.Arg1 = OpI64Shl, xID, cid
						return false, true
					}
				}
			}
		}
	case OpI32Shl, OpI32ShrU, OpI32ShrS, OpI32Rotl, OpI32Rotr:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n0.Op == OpConstI32 && n1.Op == OpConstI32 {
				u0 := uint32(n0.Imm64)
				sh := uint(uint32(n1.Imm64) & 31)
				switch nd.Op {
				case OpI32Shl:
					return foldConst32(uint64(u0 << sh))
				case OpI32ShrU:
					return foldConst32(uint64(u0 >> sh))
				case OpI32ShrS:
					return foldConst32(uint64(uint32(int32(u0) >> sh)))
				case OpI32Rotl:
					return foldConst32(uint64(bits.RotateLeft32(u0, int(sh))))
				case OpI32Rotr:
					return foldConst32(uint64(bits.RotateLeft32(u0, -int(sh))))
				}
			}
			if n1.Op == OpConstI32 && (uint32(n1.Imm64)&31) == 0 {
				return remapTo(a0)
			}
			if n0.Op == OpConstI32 && uint32(n0.Imm64) == 0 {
				return foldConst32(0)
			}
			if !n0.Dead && n1.Op == OpConstI32 {
				sh2 := uint32(n1.Imm64) & 31
				if nd.Op == OpI32Shl && sh2 > 0 {
					// (x & mask) << k -> x << k when mask preserves all low (32-k) bits.
					if n0.Op == OpI32And && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
						need := uint32(0xFFFFFFFF) >> sh2
						if c1 := &f.Nodes[resolve(n0.Arg1)]; c1.Op == OpConstI32 && (uint32(c1.Imm64)&need) == need {
							nd.Arg0 = resolve(n0.Arg0)
							return false, true
						}
						if c1 := &f.Nodes[resolve(n0.Arg0)]; c1.Op == OpConstI32 && (uint32(c1.Imm64)&need) == need {
							nd.Arg0 = resolve(n0.Arg1)
							return false, true
						}
					} else if ((n0.Op == OpI32Extend8S && sh2 >= 24) || (n0.Op == OpI32Extend16S && sh2 >= 16)) && n0.Arg0 != NoVal {
						nd.Arg0 = resolve(n0.Arg0)
						return false, true
					} else if (n0.Op == OpI32ShrU || n0.Op == OpI32ShrS) && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
						// (x >>{u,s} k) << k -> x & ^((1<<k)-1)
						if c1 := &f.Nodes[resolve(n0.Arg1)]; c1.Op == OpConstI32 && (uint32(c1.Imm64)&31) == sh2 {
							innerX := resolve(n0.Arg0)
							mask := ^((uint32(1) << sh2) - 1)
							if cid := mkConst32(uint64(mask)); cid != NoVal {
								nd.Op, nd.Arg0, nd.Arg1 = OpI32And, innerX, cid
								return false, true
							}
						}
					}
				} else if nd.Op == OpI32ShrU && sh2 > 0 && n0.Op == OpI32Shl && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
					// (x << k) >>u k -> x & ((1<<(32-k))-1)
					if c1 := &f.Nodes[resolve(n0.Arg1)]; c1.Op == OpConstI32 && (uint32(c1.Imm64)&31) == sh2 {
						innerX := resolve(n0.Arg0)
						mask := uint32(0xFFFFFFFF) >> sh2
						if cid := mkConst32(uint64(mask)); cid != NoVal {
							nd.Op, nd.Arg0, nd.Arg1 = OpI32And, innerX, cid
							return false, true
						}
					}
				}
				if n0.Arg0 != NoVal && n0.Arg1 != NoVal {
					if n0.Op == nd.Op && (nd.Op == OpI32Shl || nd.Op == OpI32ShrU || nd.Op == OpI32ShrS) {
						if c1 := &f.Nodes[resolve(n0.Arg1)]; c1.Op == OpConstI32 {
							innerX := resolve(n0.Arg0)
							tot := (uint32(c1.Imm64) & 31) + sh2
							if nd.Op == OpI32ShrS {
								if tot > 31 {
									tot = 31
								}
								if cid := mkConst32(uint64(tot)); cid != NoVal {
									nd.Arg0, nd.Arg1 = innerX, cid
									return false, true
								}
							} else if tot >= 32 {
								return foldConst32(0)
							} else if cid := mkConst32(uint64(tot)); cid != NoVal {
								nd.Arg0, nd.Arg1 = innerX, cid
								return false, true
							}
						}
					} else if nd.Op == OpI32ShrS && n0.Op == OpI32Shl && (sh2 == 24 || sh2 == 16) {
						if c1 := &f.Nodes[resolve(n0.Arg1)]; c1.Op == OpConstI32 && (uint32(c1.Imm64)&31) == sh2 {
							if sh2 == 24 {
								nd.Op = OpI32Extend8S
							} else {
								nd.Op = OpI32Extend16S
							}
							nd.Arg0, nd.Arg1 = resolve(n0.Arg0), NoVal
							return false, true
						}
					} else if (nd.Op == OpI32Rotl && n0.Op == OpI32Rotr) || (nd.Op == OpI32Rotr && n0.Op == OpI32Rotl) {
						if c1 := &f.Nodes[resolve(n0.Arg1)]; c1.Op == OpConstI32 && (uint32(c1.Imm64)&31) == sh2 {
							return remapTo(resolve(n0.Arg0))
						}
					}
				}
			}
		}
	case OpI64Shl, OpI64ShrU, OpI64ShrS, OpI64Rotl, OpI64Rotr:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n0.Op == OpConstI64 && n1.Op == OpConstI64 {
				u0 := n0.Imm64
				sh := uint(n1.Imm64 & 63)
				switch nd.Op {
				case OpI64Shl:
					return foldConst64(u0 << sh)
				case OpI64ShrU:
					return foldConst64(u0 >> sh)
				case OpI64ShrS:
					return foldConst64(uint64(int64(u0) >> sh))
				case OpI64Rotl:
					return foldConst64(bits.RotateLeft64(u0, int(sh)))
				case OpI64Rotr:
					return foldConst64(bits.RotateLeft64(u0, -int(sh)))
				}
			}
			if n1.Op == OpConstI64 && (n1.Imm64&63) == 0 {
				return remapTo(a0)
			}
			if n0.Op == OpConstI64 && n0.Imm64 == 0 {
				return foldConst64(0)
			}
			if !n0.Dead && n1.Op == OpConstI64 {
				sh2 := n1.Imm64 & 63
				if nd.Op == OpI64Shl && sh2 > 0 {
					// (x & mask) << k -> x << k when mask preserves all low (64-k) bits.
					if n0.Op == OpI64And && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
						need := ^uint64(0) >> sh2
						if c1 := &f.Nodes[resolve(n0.Arg1)]; c1.Op == OpConstI64 && (c1.Imm64&need) == need {
							nd.Arg0 = resolve(n0.Arg0)
							return false, true
						}
						if c1 := &f.Nodes[resolve(n0.Arg0)]; c1.Op == OpConstI64 && (c1.Imm64&need) == need {
							nd.Arg0 = resolve(n0.Arg1)
							return false, true
						}
					} else if ((n0.Op == OpI64Extend8S && sh2 >= 56) || (n0.Op == OpI64Extend16S && sh2 >= 48) || (n0.Op == OpI64Extend32S && sh2 >= 32)) && n0.Arg0 != NoVal {
						nd.Arg0 = resolve(n0.Arg0)
						return false, true
					} else if sh2 <= 31 && (n0.Op == OpI64ShrU || n0.Op == OpI64ShrS) && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
						// (x >>{u,s} k) << k -> x & ^((1<<k)-1) (signed 32-bit imm on AMD64 & logical imm on ARM64)
						if c1 := &f.Nodes[resolve(n0.Arg1)]; c1.Op == OpConstI64 && (c1.Imm64&63) == sh2 {
							innerX := resolve(n0.Arg0)
							mask := ^((uint64(1) << sh2) - 1)
							if cid := mkConst64(mask); cid != NoVal {
								nd.Op, nd.Arg0, nd.Arg1 = OpI64And, innerX, cid
								return false, true
							}
						}
					}
				} else if nd.Op == OpI64ShrU && sh2 >= 33 && n0.Op == OpI64Shl && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
					// (x << k) >>u k -> x & ((1<<(64-k))-1) (compact 32-bit imm on AMD64 & logical imm on ARM64)
					if c1 := &f.Nodes[resolve(n0.Arg1)]; c1.Op == OpConstI64 && (c1.Imm64&63) == sh2 {
						innerX := resolve(n0.Arg0)
						mask := ^uint64(0) >> sh2
						if cid := mkConst64(mask); cid != NoVal {
							nd.Op, nd.Arg0, nd.Arg1 = OpI64And, innerX, cid
							return false, true
						}
					}
				}
				if n0.Arg0 != NoVal && n0.Arg1 != NoVal {
					if n0.Op == nd.Op && (nd.Op == OpI64Shl || nd.Op == OpI64ShrU || nd.Op == OpI64ShrS) {
						if c1 := &f.Nodes[resolve(n0.Arg1)]; c1.Op == OpConstI64 {
							innerX := resolve(n0.Arg0)
							tot := (c1.Imm64 & 63) + sh2
							if nd.Op == OpI64ShrS {
								if tot > 63 {
									tot = 63
								}
								if cid := mkConst64(tot); cid != NoVal {
									nd.Arg0, nd.Arg1 = innerX, cid
									return false, true
								}
							} else if tot >= 64 {
								return foldConst64(0)
							} else if cid := mkConst64(tot); cid != NoVal {
								nd.Arg0, nd.Arg1 = innerX, cid
								return false, true
							}
						}
					} else if nd.Op == OpI64ShrS && n0.Op == OpI64Shl && (sh2 == 56 || sh2 == 48 || sh2 == 32) {
						if c1 := &f.Nodes[resolve(n0.Arg1)]; c1.Op == OpConstI64 && (c1.Imm64&63) == sh2 {
							switch sh2 {
							case 56:
								nd.Op = OpI64Extend8S
							case 48:
								nd.Op = OpI64Extend16S
							default:
								nd.Op = OpI64Extend32S
							}
							nd.Arg0, nd.Arg1 = resolve(n0.Arg0), NoVal
							return false, true
						}
					} else if (nd.Op == OpI64Rotl && n0.Op == OpI64Rotr) || (nd.Op == OpI64Rotr && n0.Op == OpI64Rotl) {
						if c1 := &f.Nodes[resolve(n0.Arg1)]; c1.Op == OpConstI64 && (c1.Imm64&63) == sh2 {
							return remapTo(resolve(n0.Arg0))
						}
					}
				}
			}
		}
	case OpI32WrapI64:
		if nd.Arg0 != NoVal {
			a0 := resolve(nd.Arg0)
			n0 := &f.Nodes[a0]
			if n0.Op == OpConstI64 {
				return foldConst32(uint64(uint32(n0.Imm64)))
			}
			if !n0.Dead && (n0.Op == OpI64ExtendI32U || n0.Op == OpI64ExtendI32S) && n0.Arg0 != NoVal {
				return remapTo(resolve(n0.Arg0))
			}
		}
	case OpI32Extend8S:
		if nd.Arg0 != NoVal {
			a0 := resolve(nd.Arg0)
			n0 := &f.Nodes[a0]
			if n0.Op == OpConstI32 {
				return foldConst32(uint64(uint32(int32(int8(n0.Imm64)))))
			}
			if !n0.Dead && n0.Op == OpI32Extend8S {
				return remapTo(a0)
			}
		}
	case OpI32Extend16S:
		if nd.Arg0 != NoVal {
			a0 := resolve(nd.Arg0)
			n0 := &f.Nodes[a0]
			if n0.Op == OpConstI32 {
				return foldConst32(uint64(uint32(int32(int16(n0.Imm64)))))
			}
			if !n0.Dead && (n0.Op == OpI32Extend16S || n0.Op == OpI32Extend8S) {
				return remapTo(a0)
			}
		}
	case OpI64Extend8S:
		if nd.Arg0 != NoVal {
			a0 := resolve(nd.Arg0)
			n0 := &f.Nodes[a0]
			if n0.Op == OpConstI64 {
				return foldConst64(uint64(int64(int8(n0.Imm64))))
			}
			if !n0.Dead && n0.Op == OpI64Extend8S {
				return remapTo(a0)
			}
		}
	case OpI64Extend16S:
		if nd.Arg0 != NoVal {
			a0 := resolve(nd.Arg0)
			n0 := &f.Nodes[a0]
			if n0.Op == OpConstI64 {
				return foldConst64(uint64(int64(int16(n0.Imm64))))
			}
			if !n0.Dead && (n0.Op == OpI64Extend16S || n0.Op == OpI64Extend8S) {
				return remapTo(a0)
			}
		}
	case OpI64Extend32S:
		if nd.Arg0 != NoVal {
			a0 := resolve(nd.Arg0)
			n0 := &f.Nodes[a0]
			if n0.Op == OpConstI64 {
				return foldConst64(uint64(int64(int32(n0.Imm64))))
			}
			if !n0.Dead && (n0.Op == OpI64Extend32S || n0.Op == OpI64Extend16S || n0.Op == OpI64Extend8S) {
				return remapTo(a0)
			}
		}
	case OpI64ExtendI32U:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstI32 {
				return foldConst64(uint64(uint32(n0.Imm64)))
			}
		}
	case OpI64ExtendI32S:
		if nd.Arg0 != NoVal {
			a0 := resolve(nd.Arg0)
			n0 := &f.Nodes[a0]
			if n0.Op == OpConstI32 {
				return foldConst64(uint64(int64(int32(n0.Imm64))))
			}
			// When bit 31 of the i32 operand is guaranteed 0, signed extend == unsigned extend
			// (often 0 machine instructions instead of MOVSXD / SXTW).
			if !n0.Dead {
				nonNeg := isBool01Op(n0.Op) || n0.Op == OpI32Clz || n0.Op == OpI32Ctz || n0.Op == OpI32Popcnt ||
					(n0.Op == OpLoad && ((n0.Sub&^MemFlagMask) == MemI8U || (n0.Sub&^MemFlagMask) == MemI16U))
				if !nonNeg && n0.Op == OpI32And && n0.Arg0 != NoVal && n0.Arg1 != NoVal {
					if c := &f.Nodes[resolve(n0.Arg1)]; c.Op == OpConstI32 && (uint32(c.Imm64)&0x80000000) == 0 {
						nonNeg = true
					} else if c := &f.Nodes[resolve(n0.Arg0)]; c.Op == OpConstI32 && (uint32(c.Imm64)&0x80000000) == 0 {
						nonNeg = true
					}
				}
				if !nonNeg && n0.Op == OpI32ShrU && n0.Arg1 != NoVal {
					if c := &f.Nodes[resolve(n0.Arg1)]; c.Op == OpConstI32 && (uint32(c.Imm64)&31) >= 1 {
						nonNeg = true
					}
				}
				if nonNeg {
					nd.Op = OpI64ExtendI32U
					return false, true
				}
			}
		}
	case OpGCV6BoundsCheck:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			n0, n1 := &f.Nodes[resolve(nd.Arg0)], &f.Nodes[resolve(nd.Arg1)]
			if n0.Op == OpConstI32 && n1.Op == OpConstI32 && uint32(n0.Imm64) < uint32(n1.Imm64) {
				nd.Dead = true
				return true, true
			}
		}
	case OpGCV6ArrayLen:
		if nd.Arg0 != NoVal {
			dec := &f.Nodes[resolve(nd.Arg0)]
			if !dec.Dead && dec.Op == OpGCV6Decode && dec.Arg0 != NoVal {
				ref := resolve(dec.Arg0)
				if rn := &f.Nodes[ref]; !rn.Dead && rn.Op == OpGCV6AsNonNull && rn.Arg0 != NoVal {
					ref = resolve(rn.Arg0)
				}
				if rn := &f.Nodes[ref]; !rn.Dead && rn.Op == OpGCV6ArrayAlloc && rn.Arg0 != NoVal {
					return remapTo(resolve(rn.Arg0))
				}
			}
		}
	case OpGCV6ArrayLoad:
		// Fold constant-index array.get(payload = decode+8, C) -> OpGCV6StructGet(decode, 8+C*elemSz, FlagGCArrayAccess)
		// to eliminate the payload add and unlock SRA, forwarding, and loop promotion after unrolling/inlining.
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			idxN := &f.Nodes[resolve(nd.Arg1)]
			if idxN.Op == OpConstI32 {
				pay := &f.Nodes[resolve(nd.Arg0)]
				if !pay.Dead && pay.Op == OpI64Add && pay.Arg0 != NoVal && pay.Arg1 != NoVal {
					var addrID uint16 = NoVal
					p0, p1 := resolve(pay.Arg0), resolve(pay.Arg1)
					if f.Nodes[p1].Op == OpConstI64 && f.Nodes[p1].Imm64 == 8 && !f.Nodes[p0].Dead && f.Nodes[p0].Op == OpGCV6Decode {
						addrID = p0
					} else if f.Nodes[p0].Op == OpConstI64 && f.Nodes[p0].Imm64 == 8 && !f.Nodes[p1].Dead && f.Nodes[p1].Op == OpGCV6Decode {
						addrID = p1
					}
					if addrID != NoVal {
						elemSize := uint64(MemSizeBytes(nd.Sub &^ MemFlagMask))
						off := 8 + uint64(uint32(idxN.Imm64))*elemSize
						if elemSize > 0 && off+elemSize <= 65536 {
							nd.Op = OpGCV6StructGet
							nd.Arg0 = addrID
							nd.Arg1 = NoVal
							nd.Imm32 = uint32(off)
							nd.Flags |= FlagGCArrayAccess
							return false, true
						}
					}
				}
			}
		}
	case OpGCV6StructSet:
		// Fold constant-index array.set(elemAddr(payload = decode+8, C), val) -> OpGCV6StructSet(decode, val, 8+(C<<shift)).
		if nd.Flags&FlagGCArrayAccess != 0 && nd.Imm32 == 0 && nd.Arg0 != NoVal {
			ea := &f.Nodes[resolve(nd.Arg0)]
			if !ea.Dead && ea.Op == OpGCV6ElemAddr && ea.Arg0 != NoVal && ea.Arg1 != NoVal {
				idxN := &f.Nodes[resolve(ea.Arg1)]
				if idxN.Op == OpConstI32 {
					pay := &f.Nodes[resolve(ea.Arg0)]
					if !pay.Dead && pay.Op == OpI64Add && pay.Arg0 != NoVal && pay.Arg1 != NoVal {
						var addrID uint16 = NoVal
						p0, p1 := resolve(pay.Arg0), resolve(pay.Arg1)
						if f.Nodes[p1].Op == OpConstI64 && f.Nodes[p1].Imm64 == 8 && !f.Nodes[p0].Dead && f.Nodes[p0].Op == OpGCV6Decode {
							addrID = p0
						} else if f.Nodes[p0].Op == OpConstI64 && f.Nodes[p0].Imm64 == 8 && !f.Nodes[p1].Dead && f.Nodes[p1].Op == OpGCV6Decode {
							addrID = p1
						}
						if addrID != NoVal {
							elemSize := uint64(MemSizeBytes(nd.Sub &^ MemFlagMask))
							off := 8 + (uint64(uint32(idxN.Imm64)) << ea.Sub)
							if elemSize > 0 && off+elemSize <= 65536 {
								nd.Arg0 = addrID
								nd.Imm32 = uint32(off)
								return false, true
							}
						}
					}
				}
			}
		}
	case OpI32Clz, OpI32Ctz, OpI32Popcnt:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstI32 {
				u0 := uint32(n0.Imm64)
				switch nd.Op {
				case OpI32Clz:
					return foldConst32(uint64(bits.LeadingZeros32(u0)))
				case OpI32Ctz:
					return foldConst32(uint64(bits.TrailingZeros32(u0)))
				case OpI32Popcnt:
					return foldConst32(uint64(bits.OnesCount32(u0)))
				}
			}
		}
	case OpI64Clz, OpI64Ctz, OpI64Popcnt:
		if nd.Arg0 != NoVal {
			if n0 := &f.Nodes[resolve(nd.Arg0)]; n0.Op == OpConstI64 {
				u0 := n0.Imm64
				switch nd.Op {
				case OpI64Clz:
					return foldConst64(uint64(bits.LeadingZeros64(u0)))
				case OpI64Ctz:
					return foldConst64(uint64(bits.TrailingZeros64(u0)))
				case OpI64Popcnt:
					return foldConst64(uint64(bits.OnesCount64(u0)))
				}
			}
		}
	case OpI32Eq, OpI32Ne, OpI32LtS, OpI32LtU, OpI32GtS, OpI32GtU, OpI32LeS, OpI32LeU, OpI32GeS, OpI32GeU,
		OpI64Eq, OpI64Ne, OpI64LtS, OpI64LtU, OpI64GtS, OpI64GtU, OpI64LeS, OpI64LeU, OpI64GeS, OpI64GeU:
		if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
			if a0 == a1 {
				var res uint64
				switch nd.Op {
				case OpI32Eq, OpI32LeS, OpI32LeU, OpI32GeS, OpI32GeU,
					OpI64Eq, OpI64LeS, OpI64LeU, OpI64GeS, OpI64GeU:
					res = 1
				}
				return foldConst32(res)
			}
			n0, n1 := &f.Nodes[a0], &f.Nodes[a1]
			if n0.Op == OpConstI32 && n1.Op == OpConstI32 {
				if evalI32CmpConst(nd.Op, uint32(n0.Imm64), uint32(n1.Imm64)) {
					return foldConst32(1)
				}
				return foldConst32(0)
			}
			if n0.Op == OpConstI64 && n1.Op == OpConstI64 {
				if evalI64CmpConst(nd.Op, n0.Imm64, n1.Imm64) {
					return foldConst32(1)
				}
				return foldConst32(0)
			}
			// (a - b) ==/!= 0 and (a ^ b) ==/!= 0 -> a ==/!= b;
			// (x + c1) ==/!= c2 -> x ==/!= (c2 - c1), (x - c1) ==/!= c2 -> x ==/!= (c2 + c1),
			// (c1 - x) ==/!= c2 -> x ==/!= (c1 - c2), (x ^ c1) ==/!= c2 -> x ==/!= (c2 ^ c1).
			if nd.Op == OpI32Eq || nd.Op == OpI32Ne {
				var expr *Node
				var c2 uint32
				hasC2 := false
				if n1.Op == OpConstI32 && !n0.Dead {
					expr, c2, hasC2 = n0, uint32(n1.Imm64), true
				} else if n0.Op == OpConstI32 && !n1.Dead {
					expr, c2, hasC2 = n1, uint32(n0.Imm64), true
				}
				if hasC2 && expr.Arg0 != NoVal && expr.Arg1 != NoVal {
					if c2 == 0 && (expr.Op == OpI32Sub || expr.Op == OpI32Xor) {
						ia0, ia1 := resolve(expr.Arg0), resolve(expr.Arg1)
						if expr.Op == OpI32Xor || (f.Nodes[ia0].Op != OpPhi && f.Nodes[ia1].Op != OpPhi) {
							nd.Arg0, nd.Arg1 = ia0, ia1
							return false, true
						}
					}
					if expr.Op == OpI32Add || expr.Op == OpI32Xor {
						var innerX uint16 = NoVal
						var c1 uint32
						if c1n := &f.Nodes[resolve(expr.Arg1)]; c1n.Op == OpConstI32 {
							innerX, c1 = resolve(expr.Arg0), uint32(c1n.Imm64)
						} else if c1n := &f.Nodes[resolve(expr.Arg0)]; c1n.Op == OpConstI32 {
							innerX, c1 = resolve(expr.Arg1), uint32(c1n.Imm64)
						}
						if innerX != NoVal && (expr.Op == OpI32Xor || f.Nodes[innerX].Op != OpPhi) {
							rhs := c2 ^ c1
							if expr.Op == OpI32Add {
								rhs = c2 - c1
							}
							if cid := mkConst32(uint64(rhs)); cid != NoVal {
								nd.Arg0, nd.Arg1 = innerX, cid
								return false, true
							}
						}
					} else if expr.Op == OpI32Sub {
						if c1n := &f.Nodes[resolve(expr.Arg1)]; c1n.Op == OpConstI32 {
							innerX := resolve(expr.Arg0)
							if f.Nodes[innerX].Op != OpPhi {
								if cid := mkConst32(uint64(c2 + uint32(c1n.Imm64))); cid != NoVal {
									nd.Arg0, nd.Arg1 = innerX, cid
									return false, true
								}
							}
						} else if c1n := &f.Nodes[resolve(expr.Arg0)]; c1n.Op == OpConstI32 {
							innerX := resolve(expr.Arg1)
							if f.Nodes[innerX].Op != OpPhi {
								if cid := mkConst32(uint64(uint32(c1n.Imm64) - c2)); cid != NoVal {
									nd.Arg0, nd.Arg1 = innerX, cid
									return false, true
								}
							}
						}
					}
				}
			} else if nd.Op == OpI64Eq || nd.Op == OpI64Ne {
				var expr *Node
				var c2 uint64
				hasC2 := false
				if n1.Op == OpConstI64 && !n0.Dead {
					expr, c2, hasC2 = n0, n1.Imm64, true
				} else if n0.Op == OpConstI64 && !n1.Dead {
					expr, c2, hasC2 = n1, n0.Imm64, true
				}
				if hasC2 && expr.Arg0 != NoVal && expr.Arg1 != NoVal {
					if c2 == 0 && (expr.Op == OpI64Sub || expr.Op == OpI64Xor) {
						ia0, ia1 := resolve(expr.Arg0), resolve(expr.Arg1)
						if expr.Op == OpI64Xor || (f.Nodes[ia0].Op != OpPhi && f.Nodes[ia1].Op != OpPhi) {
							nd.Arg0, nd.Arg1 = ia0, ia1
							return false, true
						}
					}
					if expr.Op == OpI64Add || expr.Op == OpI64Xor {
						var innerX uint16 = NoVal
						var c1 uint64
						if c1n := &f.Nodes[resolve(expr.Arg1)]; c1n.Op == OpConstI64 {
							innerX, c1 = resolve(expr.Arg0), c1n.Imm64
						} else if c1n := &f.Nodes[resolve(expr.Arg0)]; c1n.Op == OpConstI64 {
							innerX, c1 = resolve(expr.Arg1), c1n.Imm64
						}
						if innerX != NoVal && (expr.Op == OpI64Xor || f.Nodes[innerX].Op != OpPhi) {
							rhs := c2 ^ c1
							if expr.Op == OpI64Add {
								rhs = c2 - c1
							}
							if cid := mkConst64(rhs); cid != NoVal {
								nd.Arg0, nd.Arg1 = innerX, cid
								return false, true
							}
						}
					} else if expr.Op == OpI64Sub {
						if c1n := &f.Nodes[resolve(expr.Arg1)]; c1n.Op == OpConstI64 {
							innerX := resolve(expr.Arg0)
							if f.Nodes[innerX].Op != OpPhi {
								if cid := mkConst64(c2 + c1n.Imm64); cid != NoVal {
									nd.Arg0, nd.Arg1 = innerX, cid
									return false, true
								}
							}
						} else if c1n := &f.Nodes[resolve(expr.Arg0)]; c1n.Op == OpConstI64 {
							innerX := resolve(expr.Arg1)
							if f.Nodes[innerX].Op != OpPhi {
								if cid := mkConst64(c1n.Imm64 - c2); cid != NoVal {
									nd.Arg0, nd.Arg1 = innerX, cid
									return false, true
								}
							}
						}
					}
				}
			} else if n1.Op == OpConstI32 {
				c := uint32(n1.Imm64)
				switch nd.Op {
				case OpI32LtU:
					if c == 0 {
						return foldConst32(0)
					}
					if c == 1 {
						nd.Op, nd.Arg0, nd.Arg1 = OpI32Eqz, a0, NoVal
						return false, true
					}
				case OpI32GeU:
					if c == 0 {
						return foldConst32(1)
					}
				case OpI32LeU:
					if c == 0xFFFFFFFF {
						return foldConst32(1)
					}
					if c == 0 {
						nd.Op, nd.Arg0, nd.Arg1 = OpI32Eqz, a0, NoVal
						return false, true
					}
				case OpI32GtU:
					if c == 0xFFFFFFFF {
						return foldConst32(0)
					}
				case OpI32LtS:
					if c == 0x80000000 {
						return foldConst32(0)
					}
				case OpI32GeS:
					if c == 0x80000000 {
						return foldConst32(1)
					}
				case OpI32LeS:
					if c == 0x7FFFFFFF {
						return foldConst32(1)
					}
				case OpI32GtS:
					if c == 0x7FFFFFFF {
						return foldConst32(0)
					}
				}
			} else if n1.Op == OpConstI64 {
				c := n1.Imm64
				switch nd.Op {
				case OpI64LtU:
					if c == 0 {
						return foldConst32(0)
					}
					if c == 1 {
						nd.Op, nd.Arg0, nd.Arg1 = OpI64Eqz, a0, NoVal
						return false, true
					}
				case OpI64GeU:
					if c == 0 {
						return foldConst32(1)
					}
				case OpI64LeU:
					if c == ^uint64(0) {
						return foldConst32(1)
					}
					if c == 0 {
						nd.Op, nd.Arg0, nd.Arg1 = OpI64Eqz, a0, NoVal
						return false, true
					}
				case OpI64GtU:
					if c == ^uint64(0) {
						return foldConst32(0)
					}
				case OpI64LtS:
					if c == 0x8000000000000000 {
						return foldConst32(0)
					}
				case OpI64GeS:
					if c == 0x8000000000000000 {
						return foldConst32(1)
					}
				case OpI64LeS:
					if c == 0x7FFFFFFFFFFFFFFF {
						return foldConst32(1)
					}
				case OpI64GtS:
					if c == 0x7FFFFFFFFFFFFFFF {
						return foldConst32(0)
					}
				}
			}
		}
	}
	return false, false
}

func (f *Func) runLocalCSE() bool {
	nNodes := len(f.Nodes)
	if nNodes < 4 {
		return false
	}
	cseMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(cseMark)
	type cseKey struct {
		op    Op
		typ   MachineType
		sub   uint8
		scale uint8
		imm32 uint32
		a0    uint16
		a1    uint16
		a2    uint16
	}
	var remap []uint16 // stores newV+1 (0 == unmapped) so SlabMake zero-init replaces O(N) NoVal fill
	hasRemap := false
	setRemap := func(oldV, newV uint16) {
		if remap == nil {
			remap = SlabMake[uint16](f.TmpSlab, len(f.Nodes)+64)
		} else if int(oldV) >= len(remap) {
			next := SlabMake[uint16](f.TmpSlab, len(f.Nodes)+64)
			copy(next, remap)
			remap = next
		}
		remap[oldV] = newV + 1
		hasRemap = true
	}
	resolve := func(v uint16) uint16 {
		if !hasRemap || v == NoVal {
			return v
		}
		for int(v) < len(remap) {
			nv := remap[v]
			if nv == 0 {
				return v
			}
			v = nv - 1
		}
		return v
	}
	type cseSlot struct {
		key   cseKey
		val   uint16
		epoch uint32
	}
	var constStack [64]constCanonEntry
	var constDyn []constCanonEntry
	constCount := 0
	canonArg := func(v uint16) uint16 {
		v = resolve(v)
		if v == NoVal || int(v) >= len(f.Nodes) {
			return v
		}
		if vn := &f.Nodes[v]; vn.Op.IsConst() {
			return internConstCanon(f.TmpSlab, &constStack, &constDyn, &constCount, vn.Op, vn.Imm64, v)
		}
		return v
	}
	var seenStack [128]cseSlot
	seenTbl := seenStack[:]
	var seenEpoch uint32
	var upperBound32 func(v uint16, depth int) uint32
	upperBound32 = func(v uint16, depth int) uint32 {
		if depth <= 0 || v == NoVal || int(v) >= nNodes {
			return 0xFFFFFFFF
		}
		vn := &f.Nodes[v]
		if vn.Dead {
			return 0xFFFFFFFF
		}
		switch vn.Op {
		case OpConstI32:
			return uint32(vn.Imm64)
		case OpLoad:
			switch vn.Sub &^ MemFlagMask {
			case MemI8U:
				return 0xFF
			case MemI16U:
				return 0xFFFF
			}
		case OpI32And:
			if vn.Arg1 != NoVal && f.Nodes[vn.Arg1].Op == OpConstI32 {
				return uint32(f.Nodes[vn.Arg1].Imm64)
			}
			if vn.Arg0 != NoVal && f.Nodes[vn.Arg0].Op == OpConstI32 {
				return uint32(f.Nodes[vn.Arg0].Imm64)
			}
		case OpI32ShrU:
			if vn.Arg1 != NoVal && f.Nodes[vn.Arg1].Op == OpConstI32 {
				if sh := uint32(vn.Arg1); sh < 32 {
					_ = sh
				}
				sh := uint32(f.Nodes[vn.Arg1].Imm64) & 31
				return 0xFFFFFFFF >> sh
			}
		case OpI32Eqz, OpI32Eq, OpI32Ne, OpI32LtS, OpI32LtU, OpI32GtS, OpI32GtU, OpI32LeS, OpI32LeU, OpI32GeS, OpI32GeU,
			OpI64Eqz, OpI64Eq, OpI64Ne, OpI64LtS, OpI64LtU, OpI64GtS, OpI64GtU, OpI64LeS, OpI64LeU, OpI64GeS, OpI64GeU:
			return 1
		case OpPhi:
			p := &f.Phis[vn.Arg0]
			if p.InCount == 0 {
				return 0xFFFFFFFF
			}
			var maxB uint32
			for k := uint16(0); k < p.InCount; k++ {
				inV := f.PhiInputs[p.InStart+uint32(k)].Val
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
		h := uint32(k.op)*0x9e3779b1 ^ uint32(k.sub)*0x85ebca6b ^ uint32(k.typ)*0xc2b2ae35 ^ uint32(k.scale)*0x517cc1b7
		h ^= k.imm32 * 0x27d4eb2d
		h ^= (uint32(k.a0) | uint32(k.a1)<<16) * 0x165667b1
		h ^= uint32(k.a2) * 0x9e3779b9
		h ^= h >> 16
		return h
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if len(b.Nodes) < 2 {
			continue
		}
		needCap := len(b.Nodes) * 2
		if needCap > len(seenTbl) {
			sz := 256
			for sz < needCap {
				sz <<= 1
			}
			seenTbl = SlabMake[cseSlot](f.TmpSlab, sz)
			seenEpoch = 0
		}
		seenMask := uint32(len(seenTbl) - 1)
		seenEpoch++
		if seenEpoch == 0 {
			clear(seenTbl)
			seenEpoch = 1
		}
		type divRec struct {
			op Op
			a0 uint16
			a1 uint16
			id uint16
		}
		var blockDivs []divRec
		var insertBefore [][2]uint16 // (beforeNid, newMulNid)
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpCopy && nd.Arg0 != NoVal && int(nd.Arg0) < len(f.Nodes) {
				src := resolve(nd.Arg0)
				if src != nid && !f.Nodes[src].Dead && f.Nodes[src].Typ == nd.Typ && f.Nodes[src].IsGCRef == nd.IsGCRef {
					setRemap(nid, src)
					nd.Dead = true
					continue
				}
			}
			if skip, chg := f.foldAlgebraicIdentity(nid, resolve, setRemap); chg {
				nd = &f.Nodes[nid]
				hasRemap = true
				if skip {
					continue
				}
			}
			switch nd.Op {
			case OpI32Eq, OpI32Ne, OpI32LtS, OpI32LtU, OpI32GtS, OpI32GtU, OpI32LeS, OpI32LeU, OpI32GeS, OpI32GeU,
				OpI64Eq, OpI64Ne, OpI64LtS, OpI64LtU, OpI64GtS, OpI64GtU, OpI64LeS, OpI64LeU, OpI64GeS, OpI64GeU:
				if (nd.Op == OpI32Ne || nd.Op == OpI32Eq) && nd.Arg0 != NoVal && nd.Arg1 != NoVal && len(f.Nodes) < MaxNodes-4 {
					// 32-bit sign-extension overflow check (Swift/Rust/Zig checked_mul):
					//   i32.wrap(x >>u 32) != (i32.wrap(x) >>s 31)
					// <=> x != i64.extend_i32_s(i32.wrap_i64(x)) -> single CMP X, W, SXTW on ARM64!
					a0, a1 := resolve(nd.Arg0), resolve(nd.Arg1)
					matchSignExtOvf := func(hiID, signID uint16) (xID, wrapID uint16, ok bool) {
						hn, sn := &f.Nodes[hiID], &f.Nodes[signID]
						if hn.Dead || sn.Dead || sn.Op != OpI32ShrS || sn.Arg0 == NoVal || sn.Arg1 == NoVal {
							return NoVal, NoVal, false
						}
						sc := &f.Nodes[resolve(sn.Arg1)]
						if sc.Op != OpConstI32 || (uint32(sc.Imm64)&31) != 31 {
							return NoVal, NoVal, false
						}
						wID := resolve(sn.Arg0)
						wn := &f.Nodes[wID]
						if wn.Dead || wn.Op != OpI32WrapI64 || wn.Arg0 == NoVal {
							return NoVal, NoVal, false
						}
						x := resolve(wn.Arg0)
						if hn.Op == OpI32WrapI64 && hn.Arg0 != NoVal {
							shn := &f.Nodes[resolve(hn.Arg0)]
							if !shn.Dead && (shn.Op == OpI64ShrU || shn.Op == OpI64ShrS) && shn.Arg0 != NoVal && resolve(shn.Arg0) == x && shn.Arg1 != NoVal {
								hc := &f.Nodes[resolve(shn.Arg1)]
								if hc.Op == OpConstI64 && (hc.Imm64&63) == 32 {
									return x, wID, true
								}
							}
						}
						return NoVal, NoVal, false
					}
					xID, wID, okOvf := matchSignExtOvf(a0, a1)
					if !okOvf {
						xID, wID, okOvf = matchSignExtOvf(a1, a0)
					}
					if okOvf {
						extID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpI64ExtendI32S, Typ: MtI64, Arg0: wID, Arg1: NoVal,
								Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
							})
						insertBefore = append(insertBefore, [2]uint16{nid, extID})
						nd = &f.Nodes[nid]
						if nd.Op == OpI32Ne {
							nd.Op = OpI64Ne
						} else {
							nd.Op = OpI64Eq
						}
						nd.Arg0 = xID
						nd.Arg1 = extID
					}
				}
			}
			if nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpMemCopy || nd.Op == OpMemFill || nd.Op == OpMemGrow {
				seenEpoch++
				if seenEpoch == 0 {
					clear(seenTbl)
					seenEpoch = 1
				}
				continue
			}
			if f.targetArch() == ArchAMD64 {
				// On x86-64, rewrite `a - (a / b) * b` into `rem(a, b)` when `a / b`
				// is a non-constant division in the same block so IDIV/DIV's RDX
				// remainder is reused instead of emitting IMUL + SUB.
				if (nd.Op == OpI32Sub || nd.Op == OpI64Sub) && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
					aVal := resolve(nd.Arg0)
					mulID := resolve(nd.Arg1)
					mulNd := &f.Nodes[mulID]
					wantMul := OpI32Mul
					if nd.Op == OpI64Sub {
						wantMul = OpI64Mul
					}
					if !mulNd.Dead && mulNd.Op == wantMul && mulNd.Arg0 != NoVal && mulNd.Arg1 != NoVal {
						m0, m1 := resolve(mulNd.Arg0), resolve(mulNd.Arg1)
						tryDiv := func(qID, bID uint16) bool {
							qNd := &f.Nodes[qID]
							if qNd.Dead || qNd.Block != bid || f.Nodes[bID].Op.IsConst() {
								return false
							}
							if resolve(qNd.Arg0) != aVal || resolve(qNd.Arg1) != bID {
								return false
							}
							var remOp Op
							if nd.Op == OpI32Sub {
								if qNd.Op == OpI32DivS {
									remOp = OpI32RemS
								} else if qNd.Op == OpI32DivU {
									remOp = OpI32RemU
								}
							} else {
								if qNd.Op == OpI64DivS {
									remOp = OpI64RemS
								} else if qNd.Op == OpI64DivU {
									remOp = OpI64RemU
								}
							}
							if remOp == 0 {
								return false
							}
							nd.Op = remOp
							nd.Arg0 = aVal
							nd.Arg1 = bID
							nd.Sub = 1
							return true
						}
						if tryDiv(m0, m1) || tryDiv(m1, m0) {
							continue
						}
					}
				}
			} else {
				// Share non-constant div/rem in the same block: rewrite `rem(a, b)` after
				// `q = div(a, b)` into `a - q * b` (fuses to MSUB on arm64 / MUL+SUB on rv64,
				// eliminating the redundant SDIV/UDIV).
				switch nd.Op {
				case OpI32DivS, OpI32DivU, OpI64DivS, OpI64DivU:
					if nd.Arg0 != NoVal && nd.Arg1 != NoVal && !f.Nodes[nd.Arg1].Op.IsConst() {
						blockDivs = append(blockDivs, divRec{op: nd.Op, a0: resolve(nd.Arg0), a1: resolve(nd.Arg1), id: nid})
					}
				case OpI32RemS, OpI32RemU, OpI64RemS, OpI64RemU:
					if len(blockDivs) > 0 && len(f.Nodes)+2 < MaxNodes && nd.Arg0 != NoVal && nd.Arg1 != NoVal && !f.Nodes[nd.Arg1].Op.IsConst() {
						var wantDiv, mulOp, subOp Op
						switch nd.Op {
						case OpI32RemS:
							wantDiv, mulOp, subOp = OpI32DivS, OpI32Mul, OpI32Sub
						case OpI32RemU:
							wantDiv, mulOp, subOp = OpI32DivU, OpI32Mul, OpI32Sub
						case OpI64RemS:
							wantDiv, mulOp, subOp = OpI64DivS, OpI64Mul, OpI64Sub
						case OpI64RemU:
							wantDiv, mulOp, subOp = OpI64DivU, OpI64Mul, OpI64Sub
						}
						ra0, ra1 := resolve(nd.Arg0), resolve(nd.Arg1)
						for _, dr := range blockDivs {
							if dr.op == wantDiv && dr.a0 == ra0 && dr.a1 == ra1 {
								mulID := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: mulOp, Typ: nd.Typ, Arg0: dr.id, Arg1: ra1, Arg2: NoVal,
										Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
									})
								nd = &f.Nodes[nid]
								nd.Op = subOp
								nd.Arg0 = ra0
								nd.Arg1 = mulID
								nd.Sub = 0
								insertBefore = append(insertBefore, [2]uint16{nid, mulID})
								break
							}
						}
					}
				}
			}
			// Eliminate redundant bitmask `and(x, (1<<k)-1)` when x (or all inputs of phi x)
			// already fits within the mask (e.g. ldrb loop phi followed by `and #0xff`).
			if nd.Op == OpI32And && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
				var x uint16 = NoVal
				var m uint32
				if f.Nodes[nd.Arg1].Op == OpConstI32 {
					x, m = resolve(nd.Arg0), uint32(f.Nodes[nd.Arg1].Imm64)
				} else if f.Nodes[nd.Arg0].Op == OpConstI32 {
					x, m = resolve(nd.Arg1), uint32(f.Nodes[nd.Arg0].Imm64)
				}
				if x != NoVal && m != 0 && (m&(m+1)) == 0 && upperBound32(x, 2) <= m {
					setRemap(nid, x)
					nd.Dead = true
					continue
				}
			}
			cseKind := CSEOpKind[nd.Op]
			if cseKind == 0 {
				continue
			}
			a0 := canonArg(nd.Arg0)
			a1 := canonArg(nd.Arg1)
			a2 := canonArg(nd.Arg2)
			if cseKind == 2 && a0 > a1 {
				a0, a1 = a1, a0
			}
			k := cseKey{op: nd.Op, typ: nd.Typ, sub: nd.Sub, scale: nd.MemScale(), imm32: nd.Imm32, a0: a0, a1: a1, a2: a2}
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
				nd.Dead = true
			}
		}
		if len(insertBefore) > 0 {
			newNodes := SlabCap[uint16](f.Slab, len(b.Nodes)+len(insertBefore))
			insIdx := 0
			for _, nid := range b.Nodes {
				if insIdx < len(insertBefore) && insertBefore[insIdx][0] == nid {
					newNodes = SlabAppendOne(f.Slab, newNodes, insertBefore[insIdx][1])
					insIdx++
				}
				newNodes = SlabAppendOne(f.Slab, newNodes, nid)
			}
			b.Nodes = newNodes
		}
	}
	if !hasRemap {
		return false
	}
	if remap == nil {
		return true
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			b.TermCond = resolve(b.TermCond)
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.RemapNodeArgs(nd, resolve)
		}
	}
	for pi := range f.Phis {
		p := &f.Phis[pi]
		if f.Nodes[p.ValID].Dead {
			continue
		}
		for k := uint16(0); k < p.InCount; k++ {
			inp := &f.PhiInputs[p.InStart+uint32(k)]
			inp.Val = resolve(inp.Val)
		}
	}
	return true
}

// runDomGVN eliminates redundant pure ALU/address/FP expressions across
// dominated blocks at the same loop depth without crossing calls or stretching
// live ranges past a small dominator-tree distance.
func (f *Func) runDomGVN() bool {
	nBlocks := len(f.Blocks)
	nNodes := len(f.Nodes)
	if len(f.RPO) < 3 || nBlocks > 4096 || nNodes < 16 {
		return false
	}
	tmpMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(tmpMark)
	rpoIdx := SlabMakeNoZero[int](f.TmpSlab, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}
	idom := SlabMakeNoZero[int](f.TmpSlab, nBlocks)
	for i := range idom {
		idom[i] = -1
	}
	idom[f.RPO[0]] = int(f.RPO[0])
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
		for ri := 1; ri < len(f.RPO); ri++ {
			bid := f.RPO[ri]
			newIDom := -1
			for _, p := range f.Blocks[bid].Preds {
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
	domHead := SlabMakeNoZero[int32](f.TmpSlab, nBlocks)
	domNext := SlabMakeNoZero[int32](f.TmpSlab, nBlocks)
	for i := range domHead {
		domHead[i] = -1
		domNext[i] = -1
	}
	for ri := len(f.RPO) - 1; ri >= 1; ri-- {
		bid := f.RPO[ri]
		p := idom[bid]
		if p >= 0 && p != int(bid) {
			domNext[bid] = domHead[p]
			domHead[p] = int32(bid)
		}
	}

	type gvnKey struct {
		op    Op
		typ   MachineType
		sub   uint8
		scale uint8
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
		memEpoch  uint32
		globEpoch uint32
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
	hasMemGrow := false
	blkWritesMem := SlabMake[bool](f.TmpSlab, nBlocks)
	blkWritesGlob := SlabMake[bool](f.TmpSlab, nBlocks)
	for _, bid := range f.RPO {
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			switch nd.Op {
			case OpMemGrow:
				hasMemGrow = true
				blkWritesMem[bid] = true
			case OpCall, OpCallIndirect:
				blkWritesMem[bid] = true
				blkWritesGlob[bid] = true
			case OpStore, OpMemCopy, OpMemFill, OpGCV6StructSet, OpGCV6StructAlloc, OpGCV6ArrayAlloc:
				blkWritesMem[bid] = true
			case OpGlobalSet:
				blkWritesGlob[bid] = true
			}
		}
	}
	memSizePure := !f.HasAnyCall && !hasMemGrow
	isGVNOp := func(op Op) (ok, comm bool) {
		switch op {
		case OpI32Add, OpI32Mul, OpI32And, OpI32Or, OpI32Xor,
			OpI64Add, OpI64Mul, OpI64And, OpI64Or, OpI64Xor,
			OpF32Add, OpF32Mul, OpF64Add, OpF64Mul:
			return true, true
		case OpI32Sub, OpI32Shl, OpI32ShrS, OpI32ShrU, OpI32Rotl, OpI32Rotr,
			OpI64Sub, OpI64Shl, OpI64ShrS, OpI64ShrU, OpI64Rotl, OpI64Rotr,
			OpI32Clz, OpI32Ctz, OpI32Popcnt, OpI32Bswap, OpI64Bswap,
			OpI32Umulh, OpI32Smulh, OpI64Umulh, OpI64Smulh,
			OpI64Clz, OpI64Ctz, OpI64Popcnt,
			OpI32WrapI64, OpI64ExtendI32S, OpI64ExtendI32U,
			OpI32Extend8S, OpI32Extend16S, OpI64Extend8S, OpI64Extend16S, OpI64Extend32S,
			OpF32Sub, OpF32Div, OpF64Sub, OpF64Div,
			OpF32Abs, OpF32Neg, OpF32Sqrt, OpF64Abs, OpF64Neg, OpF64Sqrt,
			OpHostBase, OpHostConstBase, OpSelect, OpGCV6ArrayLen, OpGCV6ElemAddr:
			return true, false
		case OpMemSize:
			return memSizePure, false
		}
		return false, false
	}

	var remap []uint16 // stores newV+1 (0 == unmapped) so SlabMake zero-init replaces O(N) NoVal fill
	hasRemap := false
	setRemap := func(oldV, newV uint16) {
		if remap == nil {
			remap = SlabMake[uint16](f.TmpSlab, len(f.Nodes)+64)
		} else if int(oldV) >= len(remap) {
			next := SlabMake[uint16](f.TmpSlab, len(f.Nodes)+64)
			copy(next, remap)
			remap = next
		}
		remap[oldV] = newV + 1
		hasRemap = true
	}
	resolve := func(v uint16) uint16 {
		if !hasRemap || v == NoVal {
			return v
		}
		for int(v) < len(remap) {
			nv := remap[v]
			if nv == 0 {
				return v
			}
			v = nv - 1
		}
		return v
	}

	tblSz := 64
	for tblSz < nNodes+nNodes/4 && tblSz < 2048 {
		tblSz <<= 1
	}
	seenTbl := SlabMake[gvnSlot](f.TmpSlab, tblSz)
	seenMask := uint32(tblSz - 1)
	seenCap := (tblSz * 3) / 4
	seenOcc := 0
	hashGVN := func(k gvnKey) uint32 {
		h := uint32(k.op)*0x9e3779b1 ^ uint32(k.sub)*0x85ebca6b ^ uint32(k.typ)*0xc2b2ae35 ^ uint32(k.scale)*0x517cc1b7
		h ^= k.imm32 * 0x27d4eb2d
		h ^= (uint32(k.a0) | uint32(k.a1)<<16) * 0x165667b1
		h ^= uint32(k.a2) * 0x9e3779b9
		h ^= h >> 16
		return h
	}
	var constStack [64]constCanonEntry
	var constDyn []constCanonEntry
	constCount := 0
	canonArg := func(v uint16) uint16 {
		v = resolve(v)
		if v == NoVal || int(v) >= len(f.Nodes) {
			return v
		}
		if vn := &f.Nodes[v]; vn.Op.IsConst() {
			return internConstCanon(f.TmpSlab, &constStack, &constDyn, &constCount, vn.Op, vn.Imm64, v)
		}
		return v
	}
	undo := SlabCap[undoEntry](f.TmpSlab, max(nNodes, 1024))
	var callEpoch, memEpochGen, globEpochGen uint32

	cleanEdge := func(bid uint16, parent int, writes []bool) bool {
		b := &f.Blocks[bid]
		if len(b.Preds) == 1 && int(b.Preds[0]) == parent {
			return true
		}
		if len(b.Preds) == 2 && !b.IsLoopHdr {
			for _, p := range b.Preds {
				if int(p) == parent {
					continue
				}
				pb := &f.Blocks[p]
				if len(pb.Preds) != 1 || int(pb.Preds[0]) != parent || writes[p] {
					return false
				}
			}
			return true
		}
		return false
	}

	var dfs func(bid uint16, domDepth uint16, epoch, mEpoch, gEpoch uint32)
	dfs = func(bid uint16, domDepth uint16, epoch, mEpoch, gEpoch uint32) {
		b := &f.Blocks[bid]
		mark := len(undo)
		curEpoch := epoch
		curMemEpoch := mEpoch
		curGlobEpoch := gEpoch
		if bid != f.RPO[0] {
			parent := idom[bid]
			if !cleanEdge(bid, parent, blkWritesMem) {
				memEpochGen++
				curMemEpoch = memEpochGen
			}
			if !cleanEdge(bid, parent, blkWritesGlob) {
				globEpochGen++
				curGlobEpoch = globEpochGen
			}
		}
		if b.IsLoopHdr {
			callEpoch++
			curEpoch = callEpoch
			memEpochGen++
			curMemEpoch = memEpochGen
			globEpochGen++
			curGlobEpoch = globEpochGen
		} else {
			for _, p := range b.Preds {
				if f.Blocks[p].LoopDepth > b.LoopDepth {
					callEpoch++
					curEpoch = callEpoch
					break
				}
			}
		}
		if f.HasAnyCall && len(b.Preds) > 1 {
			callEpoch++
			curEpoch = callEpoch
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpCopy && nd.Arg0 != NoVal && int(nd.Arg0) < len(f.Nodes) {
				src := resolve(nd.Arg0)
				if src != nid && !f.Nodes[src].Dead && f.Nodes[src].Typ == nd.Typ && f.Nodes[src].IsGCRef == nd.IsGCRef {
					setRemap(nid, src)
					nd.Dead = true
					continue
				}
			}
			if skip, chg := f.foldAlgebraicIdentity(nid, resolve, setRemap); chg {
				nd = &f.Nodes[nid]
				hasRemap = true
				if skip {
					continue
				}
			}
			if nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpMemCopy || nd.Op == OpMemFill || nd.Op == OpMemGrow {
				callEpoch++
				curEpoch = callEpoch
				memEpochGen++
				curMemEpoch = memEpochGen
				if nd.Op == OpCall || nd.Op == OpCallIndirect {
					globEpochGen++
					curGlobEpoch = globEpochGen
				}
				continue
			}
			if nd.Op == OpGCV6StructSet || nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc {
				memEpochGen++
				curMemEpoch = memEpochGen
				continue
			}
			if nd.Op == OpGlobalSet {
				globEpochGen++
				curGlobEpoch = globEpochGen
				if nd.Arg0 != NoVal && int(nd.Arg0) < len(f.Nodes) {
					sv := resolve(nd.Arg0)
					if sv != NoVal && !f.Nodes[sv].Dead && !f.Nodes[sv].IsGCRef {
						k := gvnKey{op: OpGlobalGet, typ: f.Nodes[sv].Typ, imm32: nd.Imm32, a0: NoVal, a1: NoVal, a2: NoVal}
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
						if hit || seenOcc < seenCap {
							undo = append(undo, undoEntry{slot: slot, prev: prev, had: hit})
							if !hit {
								seenOcc++
							}
							seenTbl[slot] = gvnSlot{
								key: k,
								val: gvnVal{nid: sv, domDepth: domDepth, loopDepth: b.LoopDepth, callEpoch: curEpoch, memEpoch: curMemEpoch, globEpoch: curGlobEpoch},
								occ: true,
							}
						}
					}
				}
				continue
			}
			if nd.Op == OpStore {
				memEpochGen++
				curMemEpoch = memEpochGen
				sk := nd.Sub &^ MemFlagMask
				if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) &&
					(sk == MemI32 || sk == MemI64 || sk == MemF32 || sk == MemF64 || sk == MemV128) {
					sv := resolve(nd.Arg1)
					if sv != NoVal && !f.Nodes[sv].Dead && !f.Nodes[sv].IsGCRef {
						sTyp := f.Nodes[sv].Typ
						if (sk == MemI32 && sTyp == MtI32) || (sk == MemI64 && sTyp == MtI64) ||
							(sk == MemF32 && sTyp == MtF32) || (sk == MemF64 && sTyp == MtF64) ||
							(sk == MemV128 && sTyp == MtV128) {
							k := gvnKey{op: OpLoad, typ: sTyp, sub: nd.Sub, scale: nd.MemScale(), imm32: nd.Imm32, a0: canonArg(nd.Arg0), a1: NoVal, a2: canonArg(nd.Arg2)}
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
							if hit || seenOcc < seenCap {
								undo = append(undo, undoEntry{slot: slot, prev: prev, had: hit})
								if !hit {
									seenOcc++
								}
								seenTbl[slot] = gvnSlot{
									key: k,
									val: gvnVal{nid: sv, domDepth: domDepth, loopDepth: b.LoopDepth, callEpoch: curEpoch, memEpoch: curMemEpoch, globEpoch: curGlobEpoch},
									occ: true,
								}
							}
						}
					}
				}
				continue
			}
			if nd.Op == OpGlobalGet && !nd.IsGCRef {
				k := gvnKey{op: OpGlobalGet, typ: nd.Typ, imm32: nd.Imm32, a0: NoVal, a1: NoVal, a2: NoVal}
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
				if hit && prev.globEpoch == curGlobEpoch && prev.callEpoch == curEpoch &&
					prev.loopDepth == b.LoopDepth && domDepth-prev.domDepth <= 4 &&
					f.Nodes[prev.nid].Typ == nd.Typ && f.Nodes[prev.nid].IsGCRef == nd.IsGCRef {
					setRemap(nid, prev.nid)
					nd.Dead = true
				} else if hit || seenOcc < seenCap {
					undo = append(undo, undoEntry{slot: slot, prev: prev, had: hit})
					if !hit {
						seenOcc++
					}
					seenTbl[slot] = gvnSlot{
						key: k,
						val: gvnVal{nid: nid, domDepth: domDepth, loopDepth: b.LoopDepth, callEpoch: curEpoch, memEpoch: curMemEpoch, globEpoch: curGlobEpoch},
						occ: true,
					}
				}
				continue
			}
			if (nd.Op == OpLoad || nd.Op == OpGCV6StructGet || nd.Op == OpGCV6ArrayLoad) && nd.Typ != MtNone {
				a0 := canonArg(nd.Arg0)
				a1 := NoVal
				if nd.Op == OpGCV6ArrayLoad {
					a1 = canonArg(nd.Arg1)
				}
				a2 := NoVal
				if nd.Op == OpLoad && nd.Sub&MemConstBaseFlag != 0 {
					a2 = canonArg(nd.Arg2)
				}
				k := gvnKey{op: nd.Op, typ: nd.Typ, sub: nd.Sub, scale: nd.MemScale(), imm32: nd.Imm32, a0: a0, a1: a1, a2: a2}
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
				isImmutGC := (nd.Op == OpGCV6StructGet || nd.Op == OpGCV6ArrayLoad) && nd.Sub&MemConstBaseFlag != 0
				if hit && (isImmutGC || prev.memEpoch == curMemEpoch) && prev.callEpoch == curEpoch &&
					prev.loopDepth == b.LoopDepth && domDepth-prev.domDepth <= 4 &&
					f.Nodes[prev.nid].Typ == nd.Typ && f.Nodes[prev.nid].IsGCRef == nd.IsGCRef {
					setRemap(nid, prev.nid)
					nd.Dead = true
				} else if hit || seenOcc < seenCap {
					undo = append(undo, undoEntry{slot: slot, prev: prev, had: hit})
					if !hit {
						seenOcc++
					}
					seenTbl[slot] = gvnSlot{
						key: k,
						val: gvnVal{nid: nid, domDepth: domDepth, loopDepth: b.LoopDepth, callEpoch: curEpoch, memEpoch: curMemEpoch, globEpoch: curGlobEpoch},
						occ: true,
					}
				}
				continue
			}
			ok, comm := isGVNOp(nd.Op)
			if !ok {
				continue
			}
			a0 := canonArg(nd.Arg0)
			a1 := canonArg(nd.Arg1)
			a2 := canonArg(nd.Arg2)
			if comm && a0 > a1 {
				a0, a1 = a1, a0
			}
			k := gvnKey{op: nd.Op, typ: nd.Typ, sub: nd.Sub, scale: nd.MemScale(), imm32: nd.Imm32, a0: a0, a1: a1, a2: a2}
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
				prev.loopDepth == b.LoopDepth &&
				domDepth-prev.domDepth <= 4 {
				setRemap(nid, prev.nid)
				nd.Dead = true
			} else if hit || seenOcc < seenCap {
				undo = append(undo, undoEntry{slot: slot, prev: prev, had: hit})
				if !hit {
					seenOcc++
				}
				seenTbl[slot] = gvnSlot{
					key: k,
					val: gvnVal{nid: nid, domDepth: domDepth, loopDepth: b.LoopDepth, callEpoch: curEpoch, memEpoch: curMemEpoch, globEpoch: curGlobEpoch},
					occ: true,
				}
			}
		}
		for c := domHead[bid]; c >= 0; c = domNext[c] {
			dfs(uint16(c), domDepth+1, curEpoch, curMemEpoch, curGlobEpoch)
		}
		for i := len(undo) - 1; i >= mark; i-- {
			u := undo[i]
			if u.had {
				seenTbl[u.slot].val = u.prev
			} else {
				seenTbl[u.slot].occ = false
				seenOcc--
			}
		}
		undo = undo[:mark]
	}
	dfs(f.RPO[0], 0, 0, 0, 0)

	if !hasRemap {
		return false
	}
	if remap == nil {
		return true
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			b.TermCond = resolve(b.TermCond)
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.RemapNodeArgs(nd, resolve)
		}
	}
	for pi := range f.Phis {
		p := &f.Phis[pi]
		if f.Nodes[p.ValID].Dead {
			continue
		}
		for k := uint16(0); k < p.InCount; k++ {
			inp := &f.PhiInputs[p.InStart+uint32(k)]
			inp.Val = resolve(inp.Val)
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

//go:noinline
func (zr *zColdFunc) promotePrivateGlobals(funcIdx int, privateGlobalOwner []int32, modGlobals []ModuleGlobalPin) bool {
	f := zr.Func
	if f.HasAnyCall || len(privateGlobalOwner) == 0 || funcIdx < 0 || len(f.RPO) == 0 {
		return false
	}
	isPinned := func(g uint32) bool {
		for _, mg := range modGlobals {
			if mg.Global == g {
				return true
			}
		}
		return false
	}
	var cands []uint32
	var candTyps []MachineType
	seen := make(map[uint32]int, 8)
	for _, bid := range f.RPO {
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpGlobalGet && nd.Op != OpGlobalSet) {
				continue
			}
			g := nd.Imm32
			if int(g) >= len(privateGlobalOwner) || privateGlobalOwner[g] != int32(funcIdx) || isPinned(g) {
				continue
			}
			var t MachineType
			if nd.Op == OpGlobalGet {
				t = nd.Typ
			} else if nd.Arg0 != NoVal && int(nd.Arg0) < len(f.Nodes) {
				t = f.Nodes[nd.Arg0].Typ
			} else {
				continue
			}
			if idx, ok := seen[g]; ok {
				if candTyps[idx] != t {
					candTyps[idx] = MtNone
				}
			} else if len(cands) < 16 {
				seen[g] = len(cands)
				cands = append(cands, g)
				candTyps = append(candTyps, t)
			}
		}
	}
	if len(cands) == 0 {
		return false
	}
	nBlks := len(f.Blocks)
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	inRPO := SlabMake[bool](f.TmpSlab, nBlks)
	for _, bid := range f.RPO {
		inRPO[bid] = true
	}
	hasSet := SlabMake[bool](f.TmpSlab, nBlks)
	defIn := SlabMake[bool](f.TmpSlab, nBlks)
	defOut := SlabMake[bool](f.TmpSlab, nBlks)
	lastDef := SlabMake[uint16](f.TmpSlab, nBlks)
	inVal := SlabMake[uint16](f.TmpSlab, nBlks)
	usedRec := SlabMake[bool](f.TmpSlab, nBlks)
	var remap map[uint16]uint16
	promoted := false

	for ci, g := range cands {
		gTyp := candTyps[ci]
		if gTyp != MtI32 && gTyp != MtI64 && gTyp != MtF32 && gTyp != MtF64 {
			continue
		}
		if len(f.Nodes)+nBlks >= int(NoVal) || len(f.Phis)+nBlks >= 65500 {
			break
		}
		clear(hasSet)
		clear(defIn)
		clear(defOut)
		anySet := false
		for _, bid := range f.RPO {
			for _, nid := range f.Blocks[bid].Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && nd.Op == OpGlobalSet && nd.Imm32 == g {
					hasSet[bid] = true
					anySet = true
				}
			}
		}
		if !anySet {
			continue
		}
		// Forward must-def fixed point: defIn[b] is true iff every path from
		// entry (block 0) to b writes global g before entering b.
		for _, bid := range f.RPO {
			if bid != 0 {
				defIn[bid] = true
				defOut[bid] = true
			} else {
				defIn[bid] = false
				defOut[bid] = hasSet[bid]
			}
		}
		for changed := true; changed; {
			changed = false
			for _, bid := range f.RPO {
				if bid == 0 {
					continue
				}
				b := &f.Blocks[bid]
				allDef := true
				reachPreds := 0
				for _, p := range b.Preds {
					if !inRPO[p] {
						continue
					}
					reachPreds++
					if !defOut[p] {
						allDef = false
						break
					}
				}
				if reachPreds == 0 {
					allDef = false
				}
				out := allDef || hasSet[bid]
				if defIn[bid] != allDef || defOut[bid] != out {
					defIn[bid] = allDef
					defOut[bid] = out
					changed = true
				}
			}
		}
		// Verify g is dead-on-entry: every OpGlobalGet(g) must be preceded by a
		// write on all paths from entry.
		deadOnEntry := true
		for _, bid := range f.RPO {
			defined := defIn[bid]
			for _, nid := range f.Blocks[bid].Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				if nd.Op == OpGlobalGet && nd.Imm32 == g {
					if !defined {
						deadOnEntry = false
						break
					}
				} else if nd.Op == OpGlobalSet && nd.Imm32 == g {
					defined = true
				}
			}
			if !deadOnEntry {
				break
			}
		}
		if !deadOnEntry {
			continue
		}

		baseNodes := len(f.Nodes)
		basePhis := len(f.Phis)
		basePhiInputs := len(f.PhiInputs)
		var addedPhiBlks []uint16
		// Record last definition per block and construct minimal SSA Phis lazily.
		for i := range lastDef {
			lastDef[i] = NoVal
			inVal[i] = NoVal
			usedRec[i] = false
		}
		for _, bid := range f.RPO {
			cur := uint16(NoVal)
			for _, nid := range f.Blocks[bid].Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && nd.Op == OpGlobalSet && nd.Imm32 == g {
					cur = nd.Arg0
				}
			}
			lastDef[bid] = cur
		}
		var readBefore func(bid uint16) uint16
		readAtEnd := func(bid uint16) uint16 {
			if lastDef[bid] != NoVal {
				return lastDef[bid]
			}
			return readBefore(bid)
		}
		readBefore = func(bid uint16) uint16 {
			if inVal[bid] != NoVal {
				usedRec[bid] = true
				return inVal[bid]
			}
			b := &f.Blocks[bid]
			var rpreds [8]uint16
			rp := rpreds[:0]
			for _, p := range b.Preds {
				if inRPO[p] {
					rp = append(rp, p)
				}
			}
			if len(rp) == 1 {
				v := readAtEnd(rp[0])
				inVal[bid] = v
				return v
			}
			if len(rp) == 0 || len(f.Nodes)+1 >= int(NoVal) || len(f.Phis)+1 >= 65500 {
				return NoVal
			}
			phiIdx := uint16(len(f.Phis))
			phiNodeID := uint16(len(f.Nodes))
			f.Phis = SlabAppendOne(f.Slab,

				f.Phis, PhiDesc{ValID: phiNodeID, Local: 0xFFFF, Typ: gTyp, Block: bid})
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op: OpPhi, Typ: gTyp, Arg0: phiIdx, Arg1: NoVal, Arg2: NoVal, Block: bid,
					PhysReg: RegNone, HomeSlot: NoSlot,
				})
			inVal[bid] = phiNodeID
			inputs := make([]PhiInput, len(rp))
			same := uint16(NoVal)
			allSame := true
			for i, p := range rp {
				v := readAtEnd(p)
				if v == NoVal {
					f.Nodes[phiNodeID].Dead = true
					return NoVal
				}
				inputs[i] = PhiInput{Pred: p, Val: v}
				if v == phiNodeID {
					continue
				}
				if same == NoVal {
					same = v
				} else if same != v {
					allSame = false
				}
			}
			if allSame && same != NoVal && !usedRec[bid] {
				f.Nodes[phiNodeID].Dead = true
				inVal[bid] = same
				return same
			}
			start := uint32(len(f.PhiInputs))
			f.PhiInputs = SlabAppendSlice(f.Slab,

				f.PhiInputs, inputs)
			f.Phis[phiIdx].InStart = start
			f.Phis[phiIdx].InCount = uint16(len(inputs))
			f.Phis[phiIdx].InCap = uint16(len(inputs))
			f.Blocks[bid].Phis = SlabAppendOne(f.Slab,

				f.Blocks[bid].Phis, phiNodeID)
			addedPhiBlks = append(addedPhiBlks, bid)
			return phiNodeID
		}

		// Collect get -> SSA value remappings; abort this global only if capacity hit.
		var gRemap []struct{ from, to uint16 }
		okG := true
		for _, bid := range f.RPO {
			cur := uint16(NoVal)
			for _, nid := range f.Blocks[bid].Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				if nd.Op == OpGlobalSet && nd.Imm32 == g {
					cur = nd.Arg0
				} else if nd.Op == OpGlobalGet && nd.Imm32 == g {
					if cur == NoVal {
						cur = readBefore(bid)
					}
					if cur == NoVal {
						okG = false
						break
					}
					gRemap = append(gRemap, struct{ from, to uint16 }{nid, cur})
				}
			}
			if !okG {
				break
			}
		}
		if !okG {
			for i := len(addedPhiBlks) - 1; i >= 0; i-- {
				pb := &f.Blocks[addedPhiBlks[i]]
				if len(pb.Phis) > 0 {
					pb.Phis = pb.Phis[:len(pb.Phis)-1]
				}
			}
			f.Nodes = f.Nodes[:baseNodes]
			f.Phis = f.Phis[:basePhis]
			f.PhiInputs = f.PhiInputs[:basePhiInputs]
			continue
		}
		for _, bid := range f.RPO {
			for _, nid := range f.Blocks[bid].Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && nd.Op == OpGlobalSet && nd.Imm32 == g {
					nd.Op = OpNop
					nd.Arg0 = NoVal
					nd.Arg1 = NoVal
					nd.Arg2 = NoVal
					nd.Imm32 = 0
					nd.Dead = true
				}
			}
		}
		for _, pair := range gRemap {
			if remap == nil {
				remap = make(map[uint16]uint16, 16)
			}
			remap[pair.from] = pair.to
			f.Nodes[pair.from].Dead = true
		}
		promoted = true
	}

	if len(remap) > 0 {
		sub := func(v uint16) uint16 {
			for {
				nv, ok := remap[v]
				if !ok {
					return v
				}
				v = nv
			}
		}
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if b.TermCond != NoVal {
				b.TermCond = sub(b.TermCond)
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				f.RemapNodeArgs(nd, sub)
			}
		}
		for pi := range f.Phis {
			p := &f.Phis[pi]
			if f.Nodes[p.ValID].Dead {
				continue
			}
			for k := uint16(0); k < p.InCount; k++ {
				inp := &f.PhiInputs[p.InStart+uint32(k)]
				inp.Val = sub(inp.Val)
			}
		}
	}
	return promoted
}

// forwardLocalGlobals eliminates same-block redundant OpGlobalGet instructions
// that follow an OpGlobalSet or earlier OpGlobalGet of the same global with no
// intervening write to that global (using exact calleeClobbers.WrittenGlobals
// across direct calls), and propagates function-invariant entry globals.
//
//go:noinline
func (zr *zColdFunc) forwardLocalGlobals(calleeClobbers []CalleeClobber) {
	f := zr.Func
	var funcWritten uint64
	funcWritesHigh := false
	for _, bid := range f.RPO {
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			switch nd.Op {
			case OpGlobalSet:
				if nd.Imm32 < 64 {
					funcWritten |= 1 << nd.Imm32
				} else {
					funcWritesHigh = true
				}
			case OpCall:
				tgt := int(nd.Imm32)
				if tgt >= 0 && tgt < len(calleeClobbers) && calleeClobbers[tgt].GlobalsValid {
					funcWritten |= calleeClobbers[tgt].WrittenGlobals
					if calleeClobbers[tgt].WritesHighGlobal {
						funcWritesHigh = true
					}
				} else {
					funcWritten = ^uint64(0)
					funcWritesHigh = true
				}
			case OpCallIndirect:
				funcWritten = ^uint64(0)
				funcWritesHigh = true
			}
		}
	}
	isFuncInvariantGlobal := func(g uint32) bool {
		if g < 64 {
			return (funcWritten & (1 << g)) == 0
		}
		return !funcWritesHigh
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	nNodes := len(f.Nodes)
	var remap []uint16
	remappedAny := false
	setRemap := func(nid, dst uint16) {
		if remap == nil {
			remap = SlabMakeNoZero[uint16](f.TmpSlab, nNodes)
			for i := range remap {
				remap[i] = NoVal
			}
		}
		remap[nid] = dst
		remappedAny = true
	}
	// Stack-resident fast tables for globals 0..63 (zero Go heap allocations);
	// lazy maps only if a function actually touches global indices >= 64.
	var knownLo, entryImmLo, lastSetLo [64]uint16
	var knownMask, entryImmMask, lastSetMask uint64
	var knownHi, entryImmHi, lastSetHi map[uint32]uint16
	getKnown := func(g uint32) (uint16, bool) {
		if g < 64 {
			if (knownMask & (uint64(1) << g)) != 0 {
				return knownLo[g], true
			}
			return NoVal, false
		}
		if knownHi != nil {
			v, ok := knownHi[g]
			return v, ok
		}
		return NoVal, false
	}
	setKnown := func(g uint32, v uint16) {
		if g < 64 {
			knownLo[g] = v
			knownMask |= uint64(1) << g
			return
		}
		if knownHi == nil {
			knownHi = make(map[uint32]uint16, 4)
		}
		knownHi[g] = v
	}
	getLastSet := func(g uint32) (uint16, bool) {
		if g < 64 {
			if (lastSetMask & (uint64(1) << g)) != 0 {
				return lastSetLo[g], true
			}
			return NoVal, false
		}
		if lastSetHi != nil {
			v, ok := lastSetHi[g]
			return v, ok
		}
		return NoVal, false
	}
	setLastSet := func(g uint32, v uint16) {
		if g < 64 {
			lastSetLo[g] = v
			lastSetMask |= uint64(1) << g
			return
		}
		if lastSetHi == nil {
			lastSetHi = make(map[uint32]uint16, 4)
		}
		lastSetHi[g] = v
	}
	delLastSet := func(g uint32) {
		if g < 64 {
			lastSetMask &^= uint64(1) << g
			return
		}
		if lastSetHi != nil {
			delete(lastSetHi, g)
		}
	}
	entryMutCount := 0
	entryBid := uint16(NoBlock)
	if len(f.RPO) > 0 {
		entryBid = f.RPO[0]
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		knownMask = entryImmMask
		if entryImmMask != 0 {
			for m := entryImmMask; m != 0; m &= m - 1 {
				g := bits.TrailingZeros64(m)
				knownLo[g] = entryImmLo[g]
			}
		}
		if len(knownHi) > 0 {
			clear(knownHi)
		}
		for g, v := range entryImmHi {
			if knownHi == nil {
				knownHi = make(map[uint32]uint16, len(entryImmHi)+4)
			}
			knownHi[g] = v
		}
		lastSetMask = 0
		if len(lastSetHi) > 0 {
			clear(lastSetHi)
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			switch nd.Op {
			case OpCall:
				lastSetMask = 0
				if len(lastSetHi) > 0 {
					clear(lastSetHi)
				}
				tgt := int(nd.Imm32)
				hasSummary := tgt >= 0 && tgt < len(calleeClobbers) && calleeClobbers[tgt].GlobalsValid
				var cwg uint64
				var cwh bool
				if hasSummary {
					cwg = calleeClobbers[tgt].WrittenGlobals
					cwh = calleeClobbers[tgt].WritesHighGlobal
				}
				if knownMask != 0 {
					cand := knownMask
					if hasSummary {
						cand &= cwg
					}
					for m := cand; m != 0; m &= m - 1 {
						g := bits.TrailingZeros64(m)
						v := knownLo[g]
						if int(v) < nNodes && f.Nodes[v].Op == OpGlobalGet && f.Nodes[v].Sub == 1 {
							continue
						}
						knownMask &^= uint64(1) << uint(g)
					}
				}
				if len(knownHi) > 0 && (!hasSummary || cwh) {
					for g, v := range knownHi {
						if int(v) < nNodes && f.Nodes[v].Op == OpGlobalGet && f.Nodes[v].Sub == 1 {
							continue
						}
						delete(knownHi, g)
					}
				}
			case OpCallIndirect:
				lastSetMask = 0
				if len(lastSetHi) > 0 {
					clear(lastSetHi)
				}
				for m := knownMask; m != 0; m &= m - 1 {
					g := bits.TrailingZeros64(m)
					v := knownLo[g]
					if int(v) >= nNodes || f.Nodes[v].Op != OpGlobalGet || f.Nodes[v].Sub != 1 {
						knownMask &^= uint64(1) << uint(g)
					}
				}
				for g, v := range knownHi {
					if int(v) >= nNodes || f.Nodes[v].Op != OpGlobalGet || f.Nodes[v].Sub != 1 {
						delete(knownHi, g)
					}
				}
			case OpGlobalSet:
				if prev, ok := getKnown(nd.Imm32); ok && prev == nd.Arg0 {
					nd.Dead = true
					continue
				}
				if prevSet, ok := getLastSet(nd.Imm32); ok {
					f.Nodes[prevSet].Dead = true
				}
				setKnown(nd.Imm32, nd.Arg0)
				setLastSet(nd.Imm32, nid)
			case OpGlobalGet:
				if v, ok := getKnown(nd.Imm32); ok && v != NoVal && int(v) < nNodes && !f.Nodes[v].Dead && f.Nodes[v].Typ == nd.Typ {
					setRemap(nid, v)
					nd.Dead = true
				} else {
					delLastSet(nd.Imm32)
					setKnown(nd.Imm32, nid)
					if bid == entryBid && (nd.Sub == 1 || (entryMutCount < 6 && isFuncInvariantGlobal(nd.Imm32))) {
						if nd.Imm32 < 64 {
							bit := uint64(1) << nd.Imm32
							if (entryImmMask & bit) == 0 {
								entryImmMask |= bit
								entryImmLo[nd.Imm32] = nid
								if nd.Sub != 1 {
									entryMutCount++
								}
							}
						} else {
							if entryImmHi == nil {
								entryImmHi = make(map[uint32]uint16, 4)
							}
							if _, exists := entryImmHi[nd.Imm32]; !exists {
								entryImmHi[nd.Imm32] = nid
								if nd.Sub != 1 {
									entryMutCount++
								}
							}
						}
					}
				}
			default:
				if (lastSetMask != 0 || len(lastSetHi) > 0) && !nd.Op.IsPure() {
					lastSetMask = 0
					if len(lastSetHi) > 0 {
						clear(lastSetHi)
					}
				}
			}
		}
	}
	if !remappedAny {
		return
	}
	sub := func(v uint16) uint16 {
		for int(v) < nNodes {
			nv := remap[v]
			if nv == NoVal {
				return v
			}
			v = nv
		}
		return v
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			b.TermCond = sub(b.TermCond)
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			f.RemapNodeArgs(nd, sub)
		}
	}
	for pi := range f.Phis {
		p := &f.Phis[pi]
		if f.Nodes[p.ValID].Dead {
			continue
		}
		for k := uint16(0); k < p.InCount; k++ {
			inp := &f.PhiInputs[p.InStart+uint32(k)]
			inp.Val = sub(inp.Val)
		}
	}
}

// elimDeadStores deletes intra-block OpStore nodes that are immediately
// overwritten by a subsequent identical-location OpStore (exact same Sub, Arg0,
// Imm32) with only pure non-trapping ops between them. Sound under strict Wasm
// trap semantics because if the earlier store would trap OOB, the overwriting
// store at the exact same address/width traps identically with zero observable
// state change in between.
func (f *Func) elimDeadStores() bool {
	if len(f.Nodes) < 4 {
		return false
	}
	changed := false
	for _, bid := range f.RPO {
		nodes := f.Blocks[bid].Nodes
		if len(nodes) < 2 {
			continue
		}
		for i := 0; i < len(nodes); i++ {
			st1 := &f.Nodes[nodes[i]]
			if st1.Dead || st1.Arg0 == NoVal {
				continue
			}
			if st1.Op == OpStore {
				sz1 := uint64(MemSizeBytes(st1.Sub &^ MemFlagMask))
				st1Start := uint64(st1.Imm32)
				st1End := st1Start + sz1
				for j := i + 1; j < len(nodes); j++ {
					nd := &f.Nodes[nodes[j]]
					if nd.Dead {
						continue
					}
					if nd.Op == OpStore && (nd.Sub&MemFlagMask) == (st1.Sub&MemFlagMask) && nd.Flags == st1.Flags && nd.Arg0 == st1.Arg0 &&
						(nd.Sub&MemConstBaseFlag == 0 || nd.Arg2 == st1.Arg2) {
						sz2 := uint64(MemSizeBytes(nd.Sub &^ MemFlagMask))
						ndStart := uint64(nd.Imm32)
						ndEnd := ndStart + sz2
						if sz2 > 0 && ndStart <= st1Start && ndEnd >= st1End {
							st1.Dead = true
							changed = true
							break
						}
					}
					if nd.Op.IsPure() || nd.Op == OpGlobalGet || nd.Op == OpGlobalSet || nd.Op == OpMemSize || (nd.Op == OpGCV6ArrayLoad && st1.Flags&FlagGCArrayAccess == 0) {
						continue
					}
					// Same-base disjoint load/store at an equal-or-lower end offset
					// cannot trap (st1 already proved up to st1End in bounds) and
					// cannot observe st1.
					if (nd.Op == OpLoad || nd.Op == OpStore) &&
						(nd.Sub&MemFlagMask) == (st1.Sub&MemFlagMask) && nd.Flags == st1.Flags &&
						(nd.Sub&MemConstBaseFlag == 0 || nd.Arg2 == st1.Arg2) {
						sz2 := uint64(MemSizeBytes(nd.Sub &^ MemFlagMask))
						if nd.Arg0 == st1.Arg0 {
							ndStart := uint64(nd.Imm32)
							ndEnd := ndStart + sz2
							if sz2 > 0 && ndEnd <= st1End && (ndEnd <= st1Start || st1End <= ndStart) {
								continue
							}
						} else if !f.MemAddr64 && st1.Sub&MemFlagMask == 0 && nd.Arg0 != NoVal &&
							f.Nodes[st1.Arg0].Op == OpConstI32 && f.Nodes[nd.Arg0].Op == OpConstI32 {
							a1Start := uint64(uint32(f.Nodes[st1.Arg0].Imm64)) + st1Start
							a1End := a1Start + sz1
							a2Start := uint64(uint32(f.Nodes[nd.Arg0].Imm64)) + uint64(nd.Imm32)
							a2End := a2Start + sz2
							if sz2 > 0 && a2End <= f.MemMinBytes && (a2End <= a1Start || a1End <= a2Start) {
								continue
							}
						}
					}
					break
				}
			} else if st1.Op == OpGCV6StructSet && st1.Flags&FlagGCArrayAccess == 0 {
				for j := i + 1; j < len(nodes); j++ {
					nd := &f.Nodes[nodes[j]]
					if nd.Dead {
						continue
					}
					if nd.Op == OpGCV6StructSet && nd.Flags&FlagGCArrayAccess == 0 && nd.Arg0 == st1.Arg0 && nd.Imm32 == st1.Imm32 {
						st1.Dead = true
						changed = true
						break
					}
					if nd.Op.IsPure() || nd.Op == OpGlobalGet || nd.Op == OpGlobalSet || nd.Op == OpMemSize || nd.Op == OpGCV6ArrayLoad {
						continue
					}
					// Same decoded struct addr at a different field offset cannot trap
					// (st1 already validated the non-null ref) and cannot alias st1.
					if (nd.Op == OpGCV6StructGet || nd.Op == OpGCV6StructSet) && nd.Flags&FlagGCArrayAccess == 0 &&
						nd.Arg0 == st1.Arg0 && nd.Imm32 != st1.Imm32 {
						continue
					}
					break
				}
			}
		}
	}
	return changed
}

type constCanonEntry struct {
	bits uint64
	val  uint16
	op   Op
	used bool
}

func internConstCanon(slab *Slab, stack *[64]constCanonEntry, dyn *[]constCanonEntry, count *int, op Op, bits uint64, v uint16) uint16 {
	tbl := *dyn
	if tbl == nil {
		tbl = stack[:]
	}
	mask := uint64(len(tbl) - 1)
	h := (bits*0x9e3779b97f4a7c15 ^ uint64(op)*0xbf58476d1ce4e5b9) & mask
	for {
		slot := &tbl[h]
		if !slot.used {
			if (*count+1)*4 >= len(tbl)*3 {
				newSz := len(tbl) * 2
				next := SlabMake[constCanonEntry](slab, newSz)
				nmask := uint64(newSz - 1)
				for i := range tbl {
					if tbl[i].used {
						nh := (tbl[i].bits*0x9e3779b97f4a7c15 ^ uint64(tbl[i].op)*0xbf58476d1ce4e5b9) & nmask
						for next[nh].used {
							nh = (nh + 1) & nmask
						}
						next[nh] = tbl[i]
					}
				}
				*dyn = next
				tbl = next
				mask = nmask
				nh := (bits*0x9e3779b97f4a7c15 ^ uint64(op)*0xbf58476d1ce4e5b9) & mask
				for tbl[nh].used {
					nh = (nh + 1) & mask
				}
				slot = &tbl[nh]
			}
			slot.bits = bits
			slot.op = op
			slot.val = v
			slot.used = true
			*count++
			return v
		}
		if slot.op == op && slot.bits == bits {
			return slot.val
		}
		h = (h + 1) & mask
	}
}

// peepholeUmulh recognizes standard software 64x64->128-bit and 64x32->128-bit
// unsigned multiply idioms and rewrites the high 64-bit result to OpI64Umulh
// (and matching low 64-bit reconstruction to OpI64Mul). Subsequent runDCE deletes
// intermediate half-product nodes.
// peepholeDeMorgan applies De Morgan's laws and bitwise-NOT identities (i32 & i64):
//   - ~(~x)       -> x
//   - (~a) ^ (~b) -> a ^ b
//   - (~a) & (~b) -> ~(a | b)  (single-use NOTs; exposes outer NOT for BIC/ORN/EON)
//   - (~a) | (~b) -> ~(a & b)
//
// peepholePrefixXor recognizes both 64-bit 6-stage (`{1,2,4,8,16,32}`) and
// 32-bit 5-stage (`{1,2,4,8,16}`) XOR-prefix-sum chains in any shift order
// and replaces the final XOR with OpPrefixXor (ARM64 PMULL by ~0) when
// FEAT_PMULL is available on the host CPU.
