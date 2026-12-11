// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"math/bits"
	"sort"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

func (f *irFunc) computeRPO() {
	n := len(f.blocks)
	visited := make([]bool, n)
	post := make([]uint16, 0, n)
	type frame struct {
		blk uint16
		idx int
	}
	stack := []frame{{blk: 0, idx: 0}}
	visited[0] = true
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		b := &f.blocks[top.blk]
		var next uint16 = railIRNoBlock
		switch b.term {
		case irTermJump:
			if top.idx == 0 {
				top.idx = 1
				next = b.succ0
			}
		case irTermBranch:
			if top.idx == 0 {
				top.idx = 1
				next = b.succ1 // visit fallthrough/else second in RPO -> push first
			} else if top.idx == 1 {
				top.idx = 2
				next = b.succ0
			}
		case irTermBrTable:
			if top.idx == 0 {
				top.idx = 1
				next = b.succ0
			} else if uint32(top.idx-1) < b.tableCount {
				next = f.tableTargets[b.tableStart+uint32(top.idx-1)]
				top.idx++
			}
		}
		if next != railIRNoBlock {
			if !visited[next] {
				visited[next] = true
				stack = append(stack, frame{blk: next, idx: 0})
			}
			continue
		}
		post = append(post, top.blk)
		stack = stack[:len(stack)-1]
	}
	f.rpo = f.rpo[:0]
	for i := len(post) - 1; i >= 0; i-- {
		f.rpo = append(f.rpo, post[i])
	}
}

func (f *irFunc) runDCE() {
	n := len(f.nodes)
	live := make([]bool, n)
	work := make([]uint16, 0, n/2)
	mark := func(v uint16) {
		if v == railIRNoVal || int(v) >= n || live[v] {
			return
		}
		live[v] = true
		work = append(work, v)
	}

	// Mark all roots in reachable blocks.
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			mark(b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if !nd.op.isPure() && nd.op != irLoad && nd.op != irGlobalGet && nd.op != irMemSize {
				mark(nid)
			} else if nd.op == irLoad {
				// Linear-memory loads may trap OOB; keep them live for exact trap semantics.
				mark(nid)
			}
		}
	}

	for len(work) > 0 {
		v := work[len(work)-1]
		work = work[:len(work)-1]
		nd := &f.nodes[v]
		switch nd.op {
		case irPhi:
			p := &f.phis[nd.arg0]
			for i := uint16(0); i < p.inCount; i++ {
				mark(f.phiInputs[p.inStart+uint32(i)].val)
			}
		case irCall, irCallIndirect:
			for i := uint16(0); i < nd.arg1; i++ {
				mark(f.extraArgs[nd.arg0+i])
			}
		case irSelect:
			mark(nd.arg0)
			mark(nd.arg1)
			mark(nd.arg2)
		case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irUnreachable, irNop:
		case irLoad, irGlobalSet, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt,
			irI64Clz, irI64Ctz, irI64Popcnt,
			irF32Abs, irF32Neg, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Sqrt,
			irF64Abs, irF64Neg, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Sqrt,
			irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
			irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
			irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
			irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
			irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
			irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
			irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
			irF32DemoteF64, irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
			irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64:
			mark(nd.arg0)
		default:
			mark(nd.arg0)
			mark(nd.arg1)
		}
	}

	for i := range f.nodes {
		nd := &f.nodes[i]
		nd.dead = !live[i]
		if nd.op.isConst() {
			nd.remat = true
		}
	}

	// Mark multi-word i64 constants and non-zero float constants used inside
	// loops (or >= 2 times) as register-allocatable (remat=false) so LICM hoists
	// them out of loops instead of emitting 4x MOVZ/MOVK per iteration!
	constUses := make([]uint16, n)
	constInLoop := make([]bool, n)
	countUse := func(v uint16, inLoop bool) {
		if v == railIRNoVal || int(v) >= n || !f.nodes[v].op.isConst() {
			return
		}
		constUses[v]++
		if inLoop {
			constInLoop[v] = true
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		inLoop := b.loopDepth > 0
		if b.termCond != railIRNoVal {
			countUse(b.termCond, inLoop)
		}
		for _, nid := range b.phis {
			if f.nodes[nid].dead {
				continue
			}
			p := &f.phis[f.nodes[nid].arg0]
			for i := uint16(0); i < p.inCount; i++ {
				inp := f.phiInputs[p.inStart+uint32(i)]
				if inp.pred != railIRNoBlock {
					countUse(inp.val, f.blocks[inp.pred].loopDepth > 0)
				}
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for i := uint16(0); i < nd.arg1; i++ {
					countUse(f.extraArgs[nd.arg0+i], inLoop)
				}
			case irSelect:
				countUse(nd.arg0, inLoop)
				countUse(nd.arg1, inLoop)
				countUse(nd.arg2, inLoop)
			case irParam, irGlobalGet, irMemSize, irUnreachable, irNop:
			default:
				countUse(nd.arg0, inLoop)
				if nd.arg1 != railIRNoVal && nd.op != irLoad && nd.op != irGlobalSet {
					countUse(nd.arg1, inLoop)
				}
			}
		}
	}
	for i := range f.nodes {
		nd := &f.nodes[i]
		if nd.dead || !nd.op.isConst() {
			continue
		}
		if !constInLoop[i] && constUses[i] < 2 {
			continue
		}
		switch nd.op {
		case irConstI64:
			// Multi-word 64-bit constant (needs >= 2 MOVZ/MOVK insns): hoist & allocate!
			if nd.imm64 > 0xFFFF && ^nd.imm64 > 0xFFFF {
				nd.remat = false
			}
		case irConstF32:
			if (nd.imm64 & 0x7FFFFFFF) != 0 {
				nd.remat = false
			}
		case irConstF64:
			if (nd.imm64 & 0x7FFFFFFFFFFFFFFF) != 0 {
				nd.remat = false
			}
		}
	}
}

func (f *irFunc) runLICM() {
	// Map block ID -> RPO index for dominance/preheader checks.
	rpoIdx := make([]int, len(f.blocks))
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}

	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || hdr.loopEndBlk == railIRNoBlock {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		endRPO := hdrRPO
		for _, p := range hdr.preds {
			if rpoIdx[p] > endRPO {
				endRPO = rpoIdx[p]
			}
		}
		if hdr.loopEndBlk != railIRNoBlock && rpoIdx[hdr.loopEndBlk] > endRPO {
			endRPO = rpoIdx[hdr.loopEndBlk]
		}
		if hdrRPO <= 0 {
			continue
		}
		// Find unique preheader (single predecessor before hdrRPO).
		var preID uint16 = railIRNoBlock
		preCount := 0
		for _, p := range hdr.preds {
			if rpoIdx[p] >= 0 && rpoIdx[p] < hdrRPO {
				preID = p
				preCount++
			}
		}
		if preCount != 1 || preID == railIRNoBlock {
			continue
		}
		// Check if loop body has any store or call (for 5-part read-only load hoisting).
		loopHasStoreOrCall := false
		for ri := hdrRPO; ri <= endRPO; ri++ {
			b := &f.blocks[f.rpo[ri]]
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irStore || nd.op == irGlobalSet || nd.op == irCall || nd.op == irCallIndirect {
					loopHasStoreOrCall = true
					break
				}
			}
			if loopHasStoreOrCall {
				break
			}
		}
		isInvariant := func(v uint16) bool {
			if v == railIRNoVal {
				return true
			}
			defBlk := f.nodes[v].block
			dr := rpoIdx[defBlk]
			return dr >= 0 && dr < hdrRPO
		}

		// Hoist invariant pure ops, non-remat constants, and (if read-only loop) invariant loads from hdrID.
		// Hoisting from hdrID alone guarantees unconditional first-iteration execution
		// (5-part LICM safety without speculating past any branch or trap!).
		kept := hdr.nodes[:0]
		sawEffectOrTrap := false
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			canHoist := false
			if nd.op.isConst() && !nd.remat {
				canHoist = true
			} else if nd.op.isPure() && nd.op != irPhi && nd.op != irParam && !nd.op.isConst() {
				switch nd.op {
				case irSelect:
					canHoist = isInvariant(nd.arg0) && isInvariant(nd.arg1) && isInvariant(nd.arg2)
				default:
					if nd.arg1 == railIRNoVal || nd.op == irI32Eqz || nd.op == irI64Eqz {
						canHoist = isInvariant(nd.arg0)
					} else {
						canHoist = isInvariant(nd.arg0) && isInvariant(nd.arg1)
					}
				}
			} else if nd.op == irLoad && !loopHasStoreOrCall && !sawEffectOrTrap {
				canHoist = isInvariant(nd.arg0)
			}
			if canHoist {
				nd.block = preID
				f.blocks[preID].nodes = append(f.blocks[preID].nodes, nid)
				continue
			}
			if !nd.op.isPure() {
				sawEffectOrTrap = true
			}
			kept = append(kept, nid)
		}
		hdr.nodes = kept
		// Also hoist non-remat constants from all inner blocks of this loop to preID
		// (constants are pure and never trap!).
		for ri := hdrRPO + 1; ri <= endRPO; ri++ {
			b := &f.blocks[f.rpo[ri]]
			bk := b.nodes[:0]
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if !nd.dead && nd.op.isConst() && !nd.remat {
					nd.block = preID
					f.blocks[preID].nodes = append(f.blocks[preID].nodes, nid)
					continue
				}
				bk = append(bk, nid)
			}
			b.nodes = bk
		}
	}
}

func (f *irFunc) runRegAlloc(calleeSavedGP, calleeSavedFP, excludeGP regMask, calleeClobbers []calleeClobberSummary, calleeSavedABI bool) error {
	// 1. Assign linear program positions in RPO order.
	rpoIdx := make([]int, len(f.blocks))
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}

	pos := int32(2)
	f.callSites = f.callSites[:0]
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		b.startPos = pos
		for _, nid := range b.phis {
			f.nodes[nid].pos = pos
		}
		pos += 2
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op.isConst() && nd.remat) {
				nd.pos = pos
				continue
			}
			nd.pos = pos
			if nd.op == irCall || nd.op == irCallIndirect {
				cgp := ^regMask(0)
				cfp := ^regMask(0)
				if nd.op == irCall && int(nd.imm32) < len(calleeClobbers) && calleeClobbers[nd.imm32].valid {
					cgp = calleeClobbers[nd.imm32].gp | regMask(0xFF) // X0..X7 arg/res
					cfp = calleeClobbers[nd.imm32].fp | regMask(0xFF) // V0..V7 arg/res
				}
				if calleeSavedABI {
					cgp &^= calleeSavedGP
					cfp &^= calleeSavedFP
				}
				f.callSites = append(f.callSites, irCallSitePos{pos: pos, clobGP: cgp, clobFP: cfp})
			}
			pos += 2
		}
		b.endPos = pos
		pos += 2
	}

	// 2. Exact backward dataflow liveness over RPO blocks -> conservative live intervals [start, end].
	nNodes := len(f.nodes)
	nBlocks := len(f.blocks)
	words := (nNodes + 63) / 64
	liveIn := make([]uint64, nBlocks*words)
	liveOut := make([]uint64, nBlocks*words)
	// Per-block gen (use-before-def) and kill (defs in block) sets.
	blkUse := make([]uint64, nBlocks*words)
	blkDef := make([]uint64, nBlocks*words)
	setBit := func(arr []uint64, bid uint16, v uint16) {
		if v == railIRNoVal || int(v) >= nNodes {
			return
		}
		nd := &f.nodes[v]
		if nd.dead || !nd.op.hasResult() || (nd.op.isConst() && nd.remat) || rpoIdx[nd.block] < 0 {
			return
		}
		arr[int(bid)*words+int(v)/64] |= 1 << (v & 63)
	}
	testBit := func(arr []uint64, bid uint16, v uint16) bool {
		return arr[int(bid)*words+int(v)/64]&(1<<(v&63)) != 0
	}
	markUse := func(bid uint16, v uint16) {
		if v == railIRNoVal || int(v) >= nNodes {
			return
		}
		if !testBit(blkDef, bid, v) {
			setBit(blkUse, bid, v)
		}
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, nid := range b.phis {
			if !f.nodes[nid].dead {
				setBit(blkDef, bid, nid)
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for i := uint16(0); i < nd.arg1; i++ {
					markUse(bid, f.extraArgs[nd.arg0+i])
				}
			case irSelect:
				markUse(bid, nd.arg0)
				markUse(bid, nd.arg1)
				markUse(bid, nd.arg2)
			case irParam, irGlobalGet, irMemSize, irUnreachable, irNop:
			case irLoad, irGlobalSet, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt,
				irI64Clz, irI64Ctz, irI64Popcnt,
				irF32Abs, irF32Neg, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Sqrt,
				irF64Abs, irF64Neg, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Sqrt,
				irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
				irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
				irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
				irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
				irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
				irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
				irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
				irF32DemoteF64, irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
				irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64:
				markUse(bid, nd.arg0)
			default:
				markUse(bid, nd.arg0)
				if nd.arg1 != railIRNoVal {
					markUse(bid, nd.arg1)
				}
			}
			if nd.op.hasResult() {
				setBit(blkDef, bid, nid)
			}
		}
		if b.termCond != railIRNoVal {
			markUse(bid, b.termCond)
		}
	}

	// Pre-populate liveOut[pred] with Phi inputs on edges pred -> succ.
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, nid := range b.phis {
			if f.nodes[nid].dead {
				continue
			}
			p := &f.phis[f.nodes[nid].arg0]
			for i := uint16(0); i < p.inCount; i++ {
				inp := f.phiInputs[p.inStart+uint32(i)]
				if inp.pred != railIRNoBlock && rpoIdx[inp.pred] >= 0 {
					setBit(liveOut, inp.pred, inp.val)
				}
			}
		}
	}

	// Fixed-point backward liveness in reverse RPO order.
	for iter := 0; iter < 32; iter++ {
		changed := false
		for ri := len(f.rpo) - 1; ri >= 0; ri-- {
			bid := f.rpo[ri]
			b := &f.blocks[bid]
			bo := int(bid) * words
			addSucc := func(succ uint16) {
				if succ == railIRNoBlock || rpoIdx[succ] < 0 {
					return
				}
				so := int(succ) * words
				for w := 0; w < words; w++ {
					nv := liveOut[bo+w] | liveIn[so+w]
					if nv != liveOut[bo+w] {
						liveOut[bo+w] = nv
						changed = true
					}
				}
			}
			switch b.term {
			case irTermJump:
				addSucc(b.succ0)
			case irTermBranch:
				addSucc(b.succ0)
				addSucc(b.succ1)
			case irTermBrTable:
				addSucc(b.succ0)
				for k := uint32(0); k < b.tableCount; k++ {
					addSucc(f.tableTargets[b.tableStart+k])
				}
			}
			for w := 0; w < words; w++ {
				inW := blkUse[bo+w] | (liveOut[bo+w] &^ blkDef[bo+w])
				if inW != liveIn[bo+w] {
					liveIn[bo+w] = inW
					changed = true
				}
			}
		}
		if !changed {
			break
		}
	}

	// Build exact conservative live intervals [ivStart, ivEnd].
	ivStart := make([]int32, nNodes)
	ivEnd := make([]int32, nNodes)
	for i := range f.nodes {
		nd := &f.nodes[i]
		if nd.dead || !nd.op.hasResult() || (nd.op.isConst() && nd.remat) || rpoIdx[nd.block] < 0 {
			ivStart[i] = -1
			continue
		}
		if nd.op == irParam {
			ivStart[i] = 0
		} else {
			ivStart[i] = nd.pos
		}
		ivEnd[i] = nd.pos
	}
	extend := func(v uint16, p int32) {
		if v == railIRNoVal || int(v) >= nNodes || ivStart[v] < 0 {
			return
		}
		if p > ivEnd[v] {
			ivEnd[v] = p
		}
	}
	extendStart := func(v uint16, p int32) {
		if v == railIRNoVal || int(v) >= nNodes || ivStart[v] < 0 {
			return
		}
		if p < ivStart[v] {
			ivStart[v] = p
		}
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		bo := int(bid) * words
		// Any value in liveOut[b] is live through b.endPos; any value in liveIn[b] is live at b.startPos.
		for w := 0; w < words; w++ {
			for m := liveOut[bo+w]; m != 0; m &= m - 1 {
				v := uint16(w*64 + bits.TrailingZeros64(m))
				extend(v, b.endPos)
			}
			for m := liveIn[bo+w]; m != 0; m &= m - 1 {
				v := uint16(w*64 + bits.TrailingZeros64(m))
				extendStart(v, b.startPos)
				extend(v, b.startPos)
			}
		}
		if b.termCond != railIRNoVal {
			extend(b.termCond, b.endPos)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			usePos := nd.pos
			switch nd.op {
			case irCall, irCallIndirect:
				for i := uint16(0); i < nd.arg1; i++ {
					extend(f.extraArgs[nd.arg0+i], usePos)
				}
			case irSelect:
				extend(nd.arg0, usePos)
				extend(nd.arg1, usePos)
				extend(nd.arg2, usePos)
			case irParam, irGlobalGet, irMemSize, irUnreachable, irNop:
			case irLoad, irGlobalSet, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt,
				irI64Clz, irI64Ctz, irI64Popcnt,
				irF32Abs, irF32Neg, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Sqrt,
				irF64Abs, irF64Neg, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Sqrt,
				irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
				irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
				irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
				irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
				irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
				irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
				irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
				irF32DemoteF64, irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
				irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64:
				extend(nd.arg0, usePos)
			default:
				extend(nd.arg0, usePos)
				if nd.arg1 != railIRNoVal {
					extend(nd.arg1, usePos)
				}
			}
		}
	}

	// Compute loop-depth-weighted use/def frequency for each value so linear-scan
	// eviction keeps hot inner-loop values in registers and spills cold outer values.
	depthWeight := func(d uint8) uint32 {
		switch d {
		case 0:
			return 1
		case 1:
			return 16
		case 2:
			return 256
		default:
			return 4096
		}
	}
	valWeight := make([]uint32, nNodes)
	addW := func(v uint16, w uint32) {
		if v != railIRNoVal && int(v) < nNodes {
			valWeight[v] += w
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		w := depthWeight(b.loopDepth)
		for _, nid := range b.phis {
			if !f.nodes[nid].dead {
				addW(nid, w*2)
				p := &f.phis[f.nodes[nid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					inp := f.phiInputs[p.inStart+uint32(i)]
					if inp.pred != railIRNoBlock && rpoIdx[inp.pred] >= 0 {
						addW(inp.val, depthWeight(f.blocks[inp.pred].loopDepth))
					}
				}
			}
		}
		if b.termCond != railIRNoVal {
			addW(b.termCond, w)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op.isConst() && nd.remat) {
				continue
			}
			addW(nid, w)
			switch nd.op {
			case irCall, irCallIndirect:
				for i := uint16(0); i < nd.arg1; i++ {
					addW(f.extraArgs[nd.arg0+i], w)
				}
			case irSelect:
				addW(nd.arg0, w)
				addW(nd.arg1, w)
				addW(nd.arg2, w)
			case irParam, irGlobalGet, irMemSize, irUnreachable, irNop,
				irConstI32, irConstI64, irConstF32, irConstF64:
			default:
				addW(nd.arg0, w)
				if nd.arg1 != railIRNoVal && nd.op != irLoad && nd.op != irGlobalSet {
					addW(nd.arg1, w)
				}
			}
		}
	}

	// Build sorted intervals list and tag call crossings.
	f.intervals = f.intervals[:0]
	for v := 0; v < nNodes; v++ {
		if ivStart[v] < 0 {
			continue
		}
		nd := &f.nodes[v]
		w := valWeight[v]
		if nd.op.isConst() {
			// Constants are slightly cheaper to rematerialize than spilling a mutable value.
			w = (w + 1) / 2
		}
		if w == 0 {
			w = 1
		}
		// Chaitin-Briggs / Wimmer-Franz spill-cost density: weight per unit live-range length
		// so hot tight inner-loop intervals beat long cold function-spanning intervals!
		span := uint64(ivEnd[v] - ivStart[v] + 4)
		density := uint32((uint64(w) * 1024) / span)
		if density == 0 {
			density = 1
		}
		iv := irInterval{
			val:     uint16(v),
			start:   ivStart[v],
			end:     ivEnd[v],
			weight:  density,
			isFloat: nd.typ.isFloat(),
			isConst: nd.op.isConst(),
			hintReg: regNone,
		}
		for _, cs := range f.callSites {
			if cs.pos > iv.start && cs.pos < iv.end {
				iv.crossCall = true
				iv.clobGP |= cs.clobGP
				iv.clobFP |= cs.clobFP
			}
		}
		f.intervals = append(f.intervals, iv)
	}
	sort.Slice(f.intervals, func(i, j int) bool {
		if f.intervals[i].start != f.intervals[j].start {
			return f.intervals[i].start < f.intervals[j].start
		}
		return f.intervals[i].end < f.intervals[j].end
	})

	// 3. Linear-scan allocation for GP and FP banks independently.
	rawGPCaller := []Reg{X9, X10, X11, X12, X13, X14, X15, X8, X2, X3, X4, X5, X6, X7, X24, X25, X27}
	gpCalleeRegs := []Reg{X19, X20, X21, X22, X23}
	fpCallerRegs := []Reg{16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 4, 5, 6, 7, 2, 3}
	fpCalleeRegs := []Reg{8, 9, 10, 11, 12, 13, 14}

	gpCallerRegs := make([]Reg, 0, len(rawGPCaller)+len(gpCalleeRegs))
	for _, r := range rawGPCaller {
		if !excludeGP.has(r) {
			gpCallerRegs = append(gpCallerRegs, r)
		}
	}
	// When calleeSavedABI is inactive, the Go->Wasm trampoline already saves/restores
	// X19..X23 and D8..D14 at the boundary, so all of them are free caller-saved regs!
	var csGP, csFP []Reg
	if calleeSavedABI {
		for _, r := range gpCalleeRegs {
			if calleeSavedGP.has(r) && !excludeGP.has(r) {
				csGP = append(csGP, r)
			}
		}
		for _, r := range fpCalleeRegs {
			if calleeSavedFP.has(r) {
				csFP = append(csFP, r)
			}
		}
	} else {
		for _, r := range gpCalleeRegs {
			if !excludeGP.has(r) {
				gpCallerRegs = append(gpCallerRegs, r)
			}
		}
		fpCallerRegs = append(fpCallerRegs, fpCalleeRegs...)
	}

	// Build bidirectional Phi coalescing hints:
	// - phiTargetOf[src] = phiVal (backedge/merge input -> Phi reg)
	// - phiSourceOf[phiVal] = first non-const incoming value (Phi -> entry input reg)
	phiTargetOf := make([]uint16, nNodes)
	phiSourceOf := make([]uint16, nNodes)
	for i := range phiTargetOf {
		phiTargetOf[i] = railIRNoVal
		phiSourceOf[i] = railIRNoVal
	}
	for pi := range f.phis {
		p := &f.phis[pi]
		if f.nodes[p.valID].dead {
			continue
		}
		for i := uint16(0); i < p.inCount; i++ {
			src := f.phiInputs[p.inStart+uint32(i)].val
			if src != railIRNoVal && int(src) < nNodes && !f.nodes[src].op.isConst() {
				if phiTargetOf[src] == railIRNoVal {
					phiTargetOf[src] = p.valID
				}
				if phiSourceOf[p.valID] == railIRNoVal {
					phiSourceOf[p.valID] = src
				}
			}
		}
	}

	var gpSpills, fpSpills []shared.HomeHull
	var gpSpillVals, fpSpillVals []uint16

	allocateBank := func(isFloat bool, callerPool, calleePool []Reg) {
		type activeItem struct {
			ivIdx  int
			val    uint16
			end    int32
			weight uint32
			reg    Reg
		}
		active := make([]activeItem, 0, 32)
		var usedMask regMask

		for idx := range f.intervals {
			iv := &f.intervals[idx]
			if iv.isFloat != isFloat {
				continue
			}
			// Expire finished intervals (<= allows dest to reuse dead operand reg & coalesce Phi backedges!).
			w := 0
			for _, a := range active {
				if a.end <= iv.start {
					usedMask = usedMask.remove(a.reg)
					continue
				}
				active[w] = a
				w++
			}
			active = active[:w]

			// Choose an available register honoring call clobbers.
			clob := iv.clobGP
			if isFloat {
				clob = iv.clobFP
			}
			pick := regNone
			// Try bidirectional Phi coalescing hint first.
			if tgt := phiTargetOf[iv.val]; tgt != railIRNoVal {
				if hr := f.nodes[tgt].physReg; hr != regNone && !usedMask.has(hr) && (!iv.crossCall || !clob.has(hr)) {
					pick = hr
				}
			}
			if pick == regNone {
				if src := phiSourceOf[iv.val]; src != railIRNoVal {
					if hr := f.nodes[src].physReg; hr != regNone && !usedMask.has(hr) && (!iv.crossCall || !clob.has(hr)) {
						pick = hr
					}
				}
			}
			tryPool := func(pool []Reg) Reg {
				for _, r := range pool {
					if !usedMask.has(r) && (!iv.crossCall || !clob.has(r)) {
						return r
					}
				}
				return regNone
			}
			if pick == regNone {
				pick = tryPool(callerPool)
				if pick == regNone {
					pick = tryPool(calleePool)
				}
			}

			if pick != regNone {
				f.nodes[iv.val].physReg = pick
				usedMask = usedMask.add(pick)
				active = append(active, activeItem{ivIdx: idx, val: iv.val, end: iv.end, weight: iv.weight, reg: pick})
				if isFloat {
					if calleeSavedFP.has(pick) {
						f.usedCSFP = f.usedCSFP.add(pick)
					}
				} else {
					if calleeSavedGP.has(pick) {
						f.usedCSGP = f.usedCSGP.add(pick)
					}
				}
				continue
			}

			// Evict lowest-weight compatible active interval (tie-break by furthest end).
			bestVictim := -1
			for ai, a := range active {
				if iv.crossCall && clob.has(a.reg) {
					continue
				}
				if a.weight < iv.weight || (a.weight == iv.weight && a.end > iv.end) {
					if bestVictim < 0 || a.weight < active[bestVictim].weight ||
						(a.weight == active[bestVictim].weight && a.end > active[bestVictim].end) {
						bestVictim = ai
					}
				}
			}
			if bestVictim >= 0 {
				vItem := active[bestVictim]
				reg := vItem.reg
				f.nodes[vItem.val].physReg = regNone
				vIV := f.intervals[vItem.ivIdx]
				if vIV.isConst {
					// Evicted constant falls back to zero-spill-slot rematerialization!
					f.nodes[vItem.val].remat = true
				} else if isFloat {
					fpSpills = append(fpSpills, shared.HomeHull{HomeID: uint16(len(fpSpillVals)), StartInst: uint32(vIV.start), EndInst: uint32(vIV.end + 1), Width: 8})
					fpSpillVals = append(fpSpillVals, vItem.val)
				} else {
					gpSpills = append(gpSpills, shared.HomeHull{HomeID: uint16(len(gpSpillVals)), StartInst: uint32(vIV.start), EndInst: uint32(vIV.end + 1), Width: 8})
					gpSpillVals = append(gpSpillVals, vItem.val)
				}
				f.nodes[iv.val].physReg = reg
				active[bestVictim] = activeItem{ivIdx: idx, val: iv.val, end: iv.end, weight: iv.weight, reg: reg}
				continue
			}

			// Spill current interval (or rematerialize if constant).
			f.nodes[iv.val].physReg = regNone
			if iv.isConst {
				f.nodes[iv.val].remat = true
			} else if isFloat {
				fpSpills = append(fpSpills, shared.HomeHull{HomeID: uint16(len(fpSpillVals)), StartInst: uint32(iv.start), EndInst: uint32(iv.end + 1), Width: 8})
				fpSpillVals = append(fpSpillVals, iv.val)
			} else {
				gpSpills = append(gpSpills, shared.HomeHull{HomeID: uint16(len(gpSpillVals)), StartInst: uint32(iv.start), EndInst: uint32(iv.end + 1), Width: 8})
				gpSpillVals = append(gpSpillVals, iv.val)
			}
		}
	}

	allocateBank(false, gpCallerRegs, csGP)
	allocateBank(true, fpCallerRegs, csFP)

	// Pack spill slots via O(H log H) Switchyard PackHomeHulls!
	if len(gpSpills) > 0 {
		slots, totalBytes := shared.PackHomeHulls(gpSpills)
		f.numSpillGP = int(totalBytes / 8)
		for i, s := range slots {
			f.nodes[gpSpillVals[i]].homeSlot = int16(s.Offset / 8)
		}
	}
	if len(fpSpills) > 0 {
		slots, totalBytes := shared.PackHomeHulls(fpSpills)
		f.numSpillFP = int(totalBytes / 8)
		for i, s := range slots {
			f.nodes[fpSpillVals[i]].homeSlot = int16(f.numSpillGP + int(s.Offset/8))
		}
	}
	return nil
}
