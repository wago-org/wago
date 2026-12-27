// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"cmp"
	"math/bits"
	"slices"

	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

// sinkColdPostLoopBlocksForLayout stably moves cold blocks that cannot reach
// any loop back-edge (e.g. TeaVM/Rust/Go/Zig exception/panic/throw/return blocks
// embedded inside loop diamonds by DFS RPO) to the end of f.rpo, keeping hot
// loops compact, fallthrough-friendly, and free of false call-clobber overlap.
func (f *irFunc) sinkColdPostLoopBlocksForLayout() {
	if !f.hasAnyLoop || len(f.rpo) < 4 {
		return
	}
	n := len(f.blocks)
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	rpoPos := irArenaMakeNoZero[int](f.tmpArena, n)
	for i := range rpoPos {
		rpoPos[i] = -1
	}
	for ri, bid := range f.rpo {
		rpoPos[bid] = ri
	}
	reachesLoop := irArenaMake[bool](f.tmpArena, n)
	queue := irArenaCap[uint16](f.tmpArena, n)
	markReach := func(bid uint16) {
		if !reachesLoop[bid] {
			reachesLoop[bid] = true
			queue = append(queue, bid)
		}
	}
	for ri, bid := range f.rpo {
		b := &f.blocks[bid]
		checkSucc := func(s uint16) bool {
			return s != railIRNoBlock && int(s) < n && rpoPos[s] >= 0 && rpoPos[s] <= ri
		}
		isBack := false
		switch b.term {
		case irTermJump:
			isBack = checkSucc(b.succ0)
		case irTermBranch:
			isBack = checkSucc(b.succ0) || checkSucc(b.succ1)
		case irTermBrTable:
			isBack = checkSucc(b.succ0)
			for k := uint32(0); !isBack && k < b.tableCount; k++ {
				isBack = checkSucc(f.tableTargets[b.tableStart+k])
			}
		}
		if isBack {
			markReach(bid)
		}
	}
	if len(queue) == 0 {
		return
	}
	for head := 0; head < len(queue); head++ {
		bid := queue[head]
		for _, pid := range f.blocks[bid].preds {
			if int(pid) < n && rpoPos[pid] >= 0 && !reachesLoop[pid] {
				reachesLoop[pid] = true
				queue = append(queue, pid)
			}
		}
	}
	reachesLoop[f.rpo[0]] = true
	sawCold := false
	needReorder := false
	for _, bid := range f.rpo {
		if !reachesLoop[bid] {
			f.blocks[bid].loopDepth = 0
			f.blocks[bid].isLoopHdr = false
			sawCold = true
		} else if sawCold {
			needReorder = true
		}
	}
	if !needReorder {
		return
	}
	hot := irArenaCap[uint16](f.tmpArena, len(f.rpo))
	cold := irArenaCap[uint16](f.tmpArena, len(f.rpo))
	for _, bid := range f.rpo {
		if reachesLoop[bid] {
			hot = append(hot, bid)
		} else {
			cold = append(cold, bid)
		}
	}
	copy(f.rpo, hot)
	copy(f.rpo[len(hot):], cold)
	for ri, bid := range f.rpo {
		rpoPos[bid] = ri
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if !b.isLoopHdr || b.loopEndBlk == railIRNoBlock {
			continue
		}
		if int(b.loopEndBlk) >= n || !reachesLoop[b.loopEndBlk] {
			hdrPos := rpoPos[bid]
			bestPos := -1
			var bestBlk uint16 = railIRNoBlock
			for _, p := range b.preds {
				if int(p) < n && reachesLoop[p] && rpoPos[p] >= hdrPos && rpoPos[p] > bestPos {
					bestPos = rpoPos[p]
					bestBlk = p
				}
			}
			b.loopEndBlk = bestBlk
		}
	}
}

func (f *irFunc) computeRPO() {
	n := len(f.blocks)
	prunedAny := false
	for i := 0; i < n; i++ {
		b := &f.blocks[i]
		if b.term == irTermBranch && b.termCond != railIRNoVal && f.nodes[b.termCond].op == irConstI32 {
			if uint32(f.nodes[b.termCond].imm64) == 0 {
				b.succ0 = b.succ1
			}
			b.succ1 = railIRNoBlock
			b.term = irTermJump
			b.termCond = railIRNoVal
			prunedAny = true
		}
	}
	// Identify cold blocks that unconditionally trap or exit an enclosing loop,
	// and blocks that contain calls, so RPO places loop-interior hot paths
	// contiguously as zero-taken-branch fallthroughs and sinks exits/cold calls.
	hasTrap := false
	hasLoop := false
	for i := 0; i < n; i++ {
		if f.blocks[i].term == irTermTrap || (f.blocks[i].term == irTermJump && f.blocks[i].succ0 == uint16(i)) {
			hasTrap = true
		}
		if f.blocks[i].loopDepth > 0 {
			hasLoop = true
		}
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	var alwaysTrap []bool
	if hasTrap {
		alwaysTrap = irArenaMake[bool](f.tmpArena, n)
		for i := 0; i < n; i++ {
			if f.blocks[i].term == irTermTrap || (f.blocks[i].term == irTermJump && f.blocks[i].succ0 == uint16(i)) {
				alwaysTrap[i] = true
			}
		}
		for changed := true; changed; {
			changed = false
			for i := n - 1; i >= 0; i-- {
				if alwaysTrap[i] {
					continue
				}
				b := &f.blocks[i]
				switch b.term {
				case irTermJump:
					if b.succ0 != railIRNoBlock && alwaysTrap[b.succ0] {
						alwaysTrap[i] = true
						changed = true
					}
				case irTermBranch:
					if b.succ0 != railIRNoBlock && b.succ1 != railIRNoBlock && alwaysTrap[b.succ0] && alwaysTrap[b.succ1] {
						alwaysTrap[i] = true
						changed = true
					}
				}
			}
		}
	}
	var alwaysExits []bool
	var blkHasCall []bool
	if hasLoop {
		alwaysExits = irArenaMake[bool](f.tmpArena, n)
		anyCallBlk := false
		if f.hasAnyCall {
			blkHasCall = irArenaMake[bool](f.tmpArena, n)
		}
		for i := 0; i < n; i++ {
			b := &f.blocks[i]
			if b.term == irTermReturn || b.term == irTermTrap {
				alwaysExits[i] = true
			}
			if blkHasCall != nil {
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead {
						continue
					}
					switch nd.op {
					case irCall, irCallIndirect, irMemCopy, irMemFill, irMemGrow:
						blkHasCall[i] = true
						anyCallBlk = true
					}
					if blkHasCall[i] {
						break
					}
				}
			}
		}
		for changed := true; changed; {
			changed = false
			for i := n - 1; i >= 0; i-- {
				if alwaysExits[i] {
					continue
				}
				b := &f.blocks[i]
				if b.loopDepth == 0 {
					continue
				}
				switch b.term {
				case irTermJump:
					if b.succ0 != railIRNoBlock && (alwaysExits[b.succ0] || f.blocks[b.succ0].loopDepth < b.loopDepth) {
						alwaysExits[i] = true
						changed = true
					}
				case irTermBranch:
					if b.succ0 != railIRNoBlock && b.succ1 != railIRNoBlock {
						e0 := alwaysExits[b.succ0] || f.blocks[b.succ0].loopDepth < b.loopDepth
						e1 := alwaysExits[b.succ1] || f.blocks[b.succ1].loopDepth < b.loopDepth
						if e0 && e1 {
							alwaysExits[i] = true
							changed = true
						}
					}
				}
			}
		}
		if anyCallBlk {
			for changed := true; changed; {
				changed = false
				for i := n - 1; i >= 0; i-- {
					b := &f.blocks[i]
					if blkHasCall[i] || b.isLoopHdr || b.loopDepth == 0 {
						continue
					}
					if b.term == irTermJump && b.succ0 != railIRNoBlock &&
						f.blocks[b.succ0].loopDepth == b.loopDepth && blkHasCall[b.succ0] {
						blkHasCall[i] = true
						changed = true
					}
				}
			}
		}
	}

	visited := irArenaMake[bool](f.tmpArena, n)
	post := irArenaCap[uint16](f.tmpArena, n)
	stack := append(irArenaCap[irRPOFrame](f.tmpArena, n), irRPOFrame{blk: 0, idx: 0})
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
			first, second := b.succ1, b.succ0
			if b.succ0 != railIRNoBlock && b.succ1 != railIRNoBlock {
				coldScore := func(s uint16) int {
					if hasTrap && alwaysTrap[s] {
						return 5
					}
					sb := &f.blocks[s]
					if b.loopDepth > 0 {
						if sb.loopDepth < b.loopDepth || alwaysExits[s] {
							return 4
						}
						if sb.loopDepth > b.loopDepth {
							return 0
						}
						if blkHasCall != nil && blkHasCall[s] {
							return 3
						}
						isBack := (sb.isLoopHdr && sb.loopDepth <= b.loopDepth) ||
							(len(sb.nodes) <= 4 && ((sb.term == irTermJump && sb.succ0 != railIRNoBlock && f.blocks[sb.succ0].isLoopHdr && f.blocks[sb.succ0].loopDepth <= b.loopDepth) ||
								(sb.term == irTermBranch && ((sb.succ0 != railIRNoBlock && f.blocks[sb.succ0].isLoopHdr && f.blocks[sb.succ0].loopDepth <= b.loopDepth) ||
									(sb.succ1 != railIRNoBlock && f.blocks[sb.succ1].isLoopHdr && f.blocks[sb.succ1].loopDepth <= b.loopDepth)))))
						if !isBack {
							if len(sb.preds) > 1 {
								return 2
							}
							return 1
						}
					}
					return 0
				}
				c0 := coldScore(b.succ0)
				c1 := coldScore(b.succ1)
				if c0 > c1 {
					first, second = b.succ0, b.succ1
				} else if c1 > c0 {
					first, second = b.succ1, b.succ0
				}
			}
			if top.idx == 0 {
				top.idx = 1
				next = first
			} else if top.idx == 1 {
				top.idx = 2
				next = second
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
				stack = append(stack, irRPOFrame{blk: next, idx: 0})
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
	if prunedAny {
		hasEdge := func(p, tgt uint16) bool {
			if !visited[p] {
				return false
			}
			pb := &f.blocks[p]
			switch pb.term {
			case irTermJump:
				return pb.succ0 == tgt
			case irTermBranch:
				return pb.succ0 == tgt || pb.succ1 == tgt
			case irTermBrTable:
				if pb.succ0 == tgt {
					return true
				}
				for k := uint32(0); k < pb.tableCount; k++ {
					if f.tableTargets[pb.tableStart+k] == tgt {
						return true
					}
				}
			}
			return false
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			w := 0
			for _, p := range b.preds {
				if hasEdge(p, bid) {
					b.preds[w] = p
					w++
				}
			}
			b.preds = b.preds[:w]
			for _, pnid := range b.phis {
				phi := &f.phis[f.nodes[pnid].arg0]
				pw := uint16(0)
				for k := uint16(0); k < phi.inCount; k++ {
					in := f.phiInputs[phi.inStart+uint32(k)]
					if hasEdge(in.pred, bid) {
						f.phiInputs[phi.inStart+uint32(pw)] = in
						pw++
					}
				}
				phi.inCount = pw
			}
		}
	}
}

func (f *irFunc) runDCE() {
	n := len(f.nodes)
	tmpMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(tmpMark)
	live := irArenaMake[bool](f.tmpArena, n)
	work := irArenaCap[uint16](f.tmpArena, max(16, n/2))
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
			// Earlier passes (e.g. forwardDominatedLoads) can mark a load dead
			// before compaction. Do not revive it as a trap or side-effect root.
			if nd.dead {
				continue
			}
			if !nd.op.isPure() && nd.op != irLoad && nd.op != irGlobalGet && nd.op != irMemSize {
				// Integer div/rem with a non-trapping constant divisor never traps and can be DCE'd.
				neverTraps := false
				if nd.arg1 != railIRNoVal && int(nd.arg1) < n {
					dNd := &f.nodes[nd.arg1]
					switch nd.op {
					case irI32DivU, irI32RemU, irI32RemS:
						neverTraps = dNd.op == irConstI32 && uint32(dNd.imm64) != 0
					case irI32DivS:
						if dNd.op == irConstI32 {
							d := int32(dNd.imm64)
							neverTraps = d != 0 && d != -1
						}
					case irI64DivU, irI64RemU, irI64RemS:
						neverTraps = dNd.op == irConstI64 && dNd.imm64 != 0
					case irI64DivS:
						if dNd.op == irConstI64 {
							d := int64(dNd.imm64)
							neverTraps = d != 0 && d != -1
						}
					}
				}
				if !neverTraps {
					mark(nid)
				}
			} else if nd.op == irLoad {
				// Linear-memory loads may trap OOB; keep them live unless provably in-bounds
				// (constant guest address + load size <= memMinBytes).
				neverTraps := false
				if f.memMinBytes > 0 && (nd.sub&irMemConstBaseFlag) == 0 && nd.arg0 != railIRNoVal && int(nd.arg0) < n {
					aNd := &f.nodes[nd.arg0]
					if aNd.op == irConstI32 {
						effAddr := uint64(uint32(aNd.imm64)) + uint64(nd.imm32)
						sz := uint64(irMemSizeBytes(nd.sub &^ irMemFlagMask))
						if sz > 0 && effAddr+sz <= f.memMinBytes {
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
		case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
			mark(nd.arg0)
			mark(nd.arg1)
			mark(nd.arg2)
		case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
		case irLoad:
			mark(nd.arg0)
			if nd.sub&irMemConstBaseFlag != 0 {
				mark(nd.arg2)
			}
		case irStore:
			mark(nd.arg0)
			mark(nd.arg1)
			if nd.sub&irMemConstBaseFlag != 0 {
				mark(nd.arg2)
			}
		case irCopy, irHostBase, irGlobalSet, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap, irConstLUT32,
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
		f.nodes[i].dead = !live[i]
	}
}

// markConstRemat classifies live constants as rematerializable (remat=true) vs
// register-allocatable (remat=false) so LICM and regalloc hoist/keep expensive
// multi-instruction or FP constants used inside loops or >= 2 times.
func (f *irFunc) markConstRemat() {
	n := len(f.nodes)
	hasCand := false
	for i := range f.nodes {
		nd := &f.nodes[i]
		if !nd.op.isConst() {
			continue
		}
		nd.remat = true
		if nd.dead || hasCand {
			continue
		}
		switch nd.op {
		case irConstI64:
			v := nd.imm64
			if v > 0xFFFF && ^v > 0xFFFF && v != 0xFFFFFFFF && (v&(v+1)) != 0 && (v&(v-1)) != 0 {
				hasCand = true
			}
		case irConstF32:
			if (nd.imm64 & 0x7FFFFFFF) != 0 {
				hasCand = true
			}
		case irConstF64:
			if (nd.imm64 & 0x7FFFFFFFFFFFFFFF) != 0 {
				hasCand = true
			}
		}
	}
	if !hasCand {
		return
	}
	tmpMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(tmpMark)
	constUses := irArenaMake[uint16](f.tmpArena, n)
	constInLoop := irArenaMake[bool](f.tmpArena, n)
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
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
				countUse(nd.arg0, inLoop)
				countUse(nd.arg1, inLoop)
				countUse(nd.arg2, inLoop)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
			default:
				countUse(nd.arg0, inLoop)
				if nd.arg1 != railIRNoVal && nd.op != irLoad && nd.op != irGlobalSet && nd.op != irSpillGap {
					countUse(nd.arg1, inLoop)
				}
				if (nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0 {
					countUse(nd.arg2, inLoop)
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
			// Multi-word 64-bit constant (needs >= 2 MOVZ/MOVK insns): hoist & allocate,
			// EXCEPT 0xFFFFFFFF / single-bit / contiguous bitmasks which fold into AND/ORR/EOR imm!
			v := nd.imm64
			if v > 0xFFFF && ^v > 0xFFFF && v != 0xFFFFFFFF && (v&(v+1)) != 0 && (v&(v-1)) != 0 {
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

func (f *irFunc) foldDominatedBranches() bool {
	nBlks := len(f.blocks)
	if len(f.rpo) < 6 {
		return false
	}
	nBranch := 0
	for _, bid := range f.rpo {
		if f.blocks[bid].term == irTermBranch && f.blocks[bid].succ0 != f.blocks[bid].succ1 {
			nBranch++
			if nBranch >= 2 {
				break
			}
		}
	}
	if nBranch < 2 {
		return false
	}
	if cap(f.raRPOIdx) < nBlks {
		f.raRPOIdx = irArenaMakeNoZero[int](f.arena, nBlks)
	} else {
		f.raRPOIdx = f.raRPOIdx[:nBlks]
	}
	rpoIdx := f.raRPOIdx
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}
	if cap(f.raIdom) < nBlks {
		f.raIdom = irArenaMakeNoZero[int](f.arena, nBlks)
	} else {
		f.raIdom = f.raIdom[:nBlks]
	}
	idom := f.raIdom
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
	changed := true
	for changed {
		changed = false
		for i := 1; i < len(f.rpo); i++ {
			bid := f.rpo[i]
			newIdom := -1
			for _, p := range f.blocks[bid].preds {
				pi := rpoIdx[p]
				if pi >= 0 && idom[p] >= 0 {
					if newIdom < 0 {
						newIdom = pi
					} else {
						newIdom = intersect(pi, newIdom)
					}
				}
			}
			if newIdom >= 0 && idom[bid] != newIdom {
				idom[bid] = newIdom
				changed = true
			}
		}
	}

	var firstChildBuf, nextSibBuf [256]int32
	var firstChild, nextSib []int32
	if nBlks <= len(firstChildBuf) {
		firstChild = firstChildBuf[:nBlks]
		nextSib = nextSibBuf[:nBlks]
	} else {
		firstChild = make([]int32, nBlks)
		nextSib = make([]int32, nBlks)
	}
	for i := range firstChild {
		firstChild[i] = -1
		nextSib[i] = -1
	}
	for i := 1; i < len(f.rpo); i++ {
		bid := f.rpo[i]
		pRPO := idom[bid]
		if pRPO >= 0 {
			pBid := f.rpo[pRPO]
			nextSib[bid] = firstChild[pBid]
			firstChild[pBid] = int32(bid)
		}
	}

	// Check if the function has any memory-mutating instruction; if not, any
	// dominated irLoad at the same (addr, offset, sub) is 100% redundant.
	funcHasMemWrite := false
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irStore, irCall, irCallIndirect, irMemCopy, irMemFill, irMemGrow:
				funcHasMemWrite = true
			}
			if funcHasMemWrite {
				break
			}
		}
		if funcHasMemWrite {
			break
		}
	}

	// Detect non-negative i32 loop induction variables:
	//   phi(init >= 0, phi + 1) in a loop header whose body-entry edge checks phi <s bound.
	nNodes := len(f.nodes)
	nonNegI32 := irArenaMake[bool](f.tmpArena, nNodes)
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if !b.isLoopHdr || len(b.preds) != 2 || b.term != irTermBranch || b.termCond == railIRNoVal || b.succ0 == b.succ1 {
			continue
		}
		p0, p1 := b.preds[0], b.preds[1]
		var preBlk, latchBlk uint16
		if rpoIdx[p0] >= 0 && rpoIdx[p1] >= 0 {
			if rpoIdx[p0] < rpoIdx[bid] && rpoIdx[p1] >= rpoIdx[bid] {
				preBlk, latchBlk = p0, p1
			} else if rpoIdx[p1] < rpoIdx[bid] && rpoIdx[p0] >= rpoIdx[bid] {
				preBlk, latchBlk = p1, p0
			} else {
				continue
			}
		} else {
			continue
		}
		domsLatch := func(cand uint16) bool {
			if len(f.blocks[cand].preds) != 1 || f.blocks[cand].preds[0] != bid {
				return false
			}
			cur := latchBlk
			for cur != cand && cur != bid && rpoIdx[cur] > rpoIdx[bid] {
				pr := idom[cur]
				if pr < 0 {
					return false
				}
				cur = f.rpo[pr]
			}
			return cur == cand
		}
		var bodyWantTrue bool
		if domsLatch(b.succ0) {
			bodyWantTrue = true
		} else if domsLatch(b.succ1) {
			bodyWantTrue = false
		} else {
			continue
		}
		cnd := &f.nodes[b.termCond]
		neg := false
		if cnd.op == irI32Eqz && cnd.arg0 != railIRNoVal {
			inner := &f.nodes[cnd.arg0]
			if inner.op.isCompare() && !inner.typ.isFloat() {
				cnd = inner
				neg = true
			}
		}
		tr := bodyWantTrue != neg
		var guardedIV, guardedBound uint16 = railIRNoVal, railIRNoVal
		if tr {
			if cnd.op == irI32LtS {
				guardedIV, guardedBound = cnd.arg0, cnd.arg1
			} else if cnd.op == irI32GtS {
				guardedIV, guardedBound = cnd.arg1, cnd.arg0
			}
		} else {
			if cnd.op == irI32GeS {
				guardedIV, guardedBound = cnd.arg0, cnd.arg1
			} else if cnd.op == irI32LeS {
				guardedIV, guardedBound = cnd.arg1, cnd.arg0
			}
		}
		if guardedIV == railIRNoVal || int(guardedIV) >= nNodes {
			continue
		}
		pnd := &f.nodes[guardedIV]
		if pnd.dead || pnd.op != irPhi || pnd.block != bid || pnd.typ != mtI32 {
			continue
		}
		pd := &f.phis[pnd.arg0]
		if pd.inCount != 2 {
			continue
		}
		var initV, stepV uint16 = railIRNoVal, railIRNoVal
		for k := uint16(0); k < pd.inCount; k++ {
			inp := f.phiInputs[pd.inStart+uint32(k)]
			if inp.pred == preBlk {
				initV = inp.val
			} else if inp.pred == latchBlk {
				stepV = inp.val
			}
		}
		if initV == railIRNoVal || stepV == railIRNoVal {
			continue
		}
		if in := &f.nodes[initV]; in.op != irConstI32 || int32(in.imm64) < 0 {
			continue
		}
		sn := &f.nodes[stepV]
		if sn.op != irI32Add {
			continue
		}
		var stepBase uint16 = railIRNoVal
		var stepK int32
		if sn.arg0 != railIRNoVal && sn.arg1 != railIRNoVal {
			if f.nodes[sn.arg1].op == irConstI32 {
				stepBase, stepK = sn.arg0, int32(f.nodes[sn.arg1].imm64)
			} else if f.nodes[sn.arg0].op == irConstI32 {
				stepBase, stepK = sn.arg1, int32(f.nodes[sn.arg0].imm64)
			}
		}
		if stepBase == railIRNoVal || stepK <= 0 {
			continue
		}
		isNonNegStep := false
		if stepBase == guardedIV {
			if stepK == 1 {
				isNonNegStep = true
			} else if guardedBound != railIRNoVal && int(guardedBound) < nNodes && f.nodes[guardedBound].op == irConstI32 {
				bVal := int64(int32(f.nodes[guardedBound].imm64))
				if bVal+int64(stepK)-1 <= 0x7fffffff {
					isNonNegStep = true
				}
			}
		} else if stepK == 1 {
			isAddOneOf := func(v, base uint16) bool {
				if v == railIRNoVal || int(v) >= nNodes {
					return false
				}
				vn := &f.nodes[v]
				if vn.dead || vn.op != irI32Add || vn.arg0 == railIRNoVal || vn.arg1 == railIRNoVal {
					return false
				}
				return (vn.arg0 == base && f.nodes[vn.arg1].op == irConstI32 && int32(f.nodes[vn.arg1].imm64) == 1) ||
					(vn.arg1 == base && f.nodes[vn.arg0].op == irConstI32 && int32(f.nodes[vn.arg0].imm64) == 1)
			}
			domProvesLtS := func(fromBlk, v uint16) bool {
				cur := fromBlk
				for steps := 0; steps < 8 && cur != bid && rpoIdx[cur] > rpoIdx[bid]; steps++ {
					pr := idom[cur]
					if pr < 0 {
						return false
					}
					pBlk := f.rpo[pr]
					pb := &f.blocks[pBlk]
					if pb.term == irTermBranch && pb.termCond != railIRNoVal && pb.succ0 != pb.succ1 &&
						len(f.blocks[cur].preds) == 1 && f.blocks[cur].preds[0] == pBlk {
						wantT := cur == pb.succ0
						cn := &f.nodes[pb.termCond]
						ng := false
						if cn.op == irI32Eqz && cn.arg0 != railIRNoVal {
							inn := &f.nodes[cn.arg0]
							if inn.op.isCompare() && !inn.typ.isFloat() {
								cn = inn
								ng = true
							}
						}
						t := wantT != ng
						if (t && ((cn.op == irI32LtS && cn.arg0 == v) || (cn.op == irI32GtS && cn.arg1 == v))) ||
							(!t && ((cn.op == irI32GeS && cn.arg0 == v) || (cn.op == irI32LeS && cn.arg1 == v))) {
							return true
						}
					}
					cur = pBlk
				}
				return false
			}
			var checkMergeVal func(v, predBlk uint16, depth int) bool
			checkMergeVal = func(v, predBlk uint16, depth int) bool {
				if v == guardedIV {
					return true
				}
				if isAddOneOf(v, guardedIV) && domProvesLtS(predBlk, v) {
					return true
				}
				if depth >= 3 || v == railIRNoVal || int(v) >= nNodes {
					return false
				}
				vn := &f.nodes[v]
				if vn.dead || vn.op != irPhi || vn.block == bid || rpoIdx[vn.block] <= rpoIdx[bid] {
					return false
				}
				vpd := &f.phis[vn.arg0]
				if vpd.inCount == 0 {
					return false
				}
				for k := uint16(0); k < vpd.inCount; k++ {
					inp := f.phiInputs[vpd.inStart+uint32(k)]
					if !checkMergeVal(inp.val, inp.pred, depth+1) {
						return false
					}
				}
				return true
			}
			if checkMergeVal(stepBase, latchBlk, 0) {
				isNonNegStep = true
			}
		}
		if isNonNegStep {
			nonNegI32[guardedIV] = true
		}
	}

	var valRemap []uint16
	if !funcHasMemWrite {
		valRemap = irArenaMake[uint16](f.tmpArena, nNodes)
		for i := range valRemap {
			valRemap[i] = uint16(i)
		}
	}
	resolveVal := func(v uint16) uint16 {
		if len(valRemap) == 0 || v == railIRNoVal || int(v) >= len(valRemap) {
			return v
		}
		return valRemap[v]
	}

	type cmpFact struct {
		op     irOp
		a, b   uint16
		isTrue bool
	}
	invertCmp := func(op irOp) irOp {
		switch op {
		case irI32LtU:
			return irI32GeU
		case irI32GeU:
			return irI32LtU
		case irI32LtS:
			return irI32GeS
		case irI32GeS:
			return irI32LtS
		case irI32Eq:
			return irI32Ne
		case irI32Ne:
			return irI32Eq
		case irI64LtU:
			return irI64GeU
		case irI64GeU:
			return irI64LtU
		case irI64LtS:
			return irI64GeS
		case irI64GeS:
			return irI64LtS
		case irI64Eq:
			return irI64Ne
		case irI64Ne:
			return irI64Eq
		}
		return irNop
	}
	extractCmp := func(v uint16, wantTrue bool) cmpFact {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return cmpFact{op: irNop, a: v, b: railIRNoVal, isTrue: wantTrue}
		}
		nd := &f.nodes[v]
		neg := false
		if nd.op == irI32Eqz && nd.arg0 != railIRNoVal && int(nd.arg0) < len(f.nodes) {
			inner := &f.nodes[nd.arg0]
			if inner.op.isCompare() && !inner.typ.isFloat() {
				nd = inner
				neg = true
			}
		}
		tr := wantTrue != neg
		switch nd.op {
		case irI32LtU, irI32GeU, irI32LtS, irI32GeS, irI32Eq, irI32Ne,
			irI64LtU, irI64GeU, irI64LtS, irI64GeS, irI64Eq, irI64Ne:
			op := nd.op
			if !tr {
				op = invertCmp(op)
				tr = true
			}
			return cmpFact{op: op, a: nd.arg0, b: nd.arg1, isTrue: true}
		case irI32GtU:
			op := irI32LtU
			if !tr {
				op = irI32GeU
			}
			return cmpFact{op: op, a: nd.arg1, b: nd.arg0, isTrue: true}
		case irI32LeU:
			op := irI32GeU
			if !tr {
				op = irI32LtU
			}
			return cmpFact{op: op, a: nd.arg1, b: nd.arg0, isTrue: true}
		case irI32GtS:
			op := irI32LtS
			if !tr {
				op = irI32GeS
			}
			return cmpFact{op: op, a: nd.arg1, b: nd.arg0, isTrue: true}
		case irI32LeS:
			op := irI32GeS
			if !tr {
				op = irI32LtS
			}
			return cmpFact{op: op, a: nd.arg1, b: nd.arg0, isTrue: true}
		case irI64GtU:
			op := irI64LtU
			if !tr {
				op = irI64GeU
			}
			return cmpFact{op: op, a: nd.arg1, b: nd.arg0, isTrue: true}
		case irI64LeU:
			op := irI64GeU
			if !tr {
				op = irI64LtU
			}
			return cmpFact{op: op, a: nd.arg1, b: nd.arg0, isTrue: true}
		case irI64GtS:
			op := irI64LtS
			if !tr {
				op = irI64GeS
			}
			return cmpFact{op: op, a: nd.arg1, b: nd.arg0, isTrue: true}
		case irI64LeS:
			op := irI64GeS
			if !tr {
				op = irI64LtS
			}
			return cmpFact{op: op, a: nd.arg1, b: nd.arg0, isTrue: true}
		case irI32Eqz:
			return cmpFact{op: irI32Eqz, a: nd.arg0, b: railIRNoVal, isTrue: tr}
		case irI64Eqz:
			return cmpFact{op: irI64Eqz, a: nd.arg0, b: railIRNoVal, isTrue: tr}
		}
		return cmpFact{op: irNop, a: v, b: railIRNoVal, isTrue: tr}
	}

	matchSubOne32 := func(v uint16) (uint16, bool) {
		v = resolveVal(v)
		if v == railIRNoVal || int(v) >= nNodes {
			return railIRNoVal, false
		}
		n := &f.nodes[v]
		if n.op == irI32Sub && n.arg1 != railIRNoVal && f.nodes[n.arg1].op == irConstI32 && int32(f.nodes[n.arg1].imm64) == 1 {
			return resolveVal(n.arg0), true
		}
		if n.op == irI32Add {
			if n.arg1 != railIRNoVal && f.nodes[n.arg1].op == irConstI32 && int32(f.nodes[n.arg1].imm64) == -1 {
				return resolveVal(n.arg0), true
			}
			if n.arg0 != railIRNoVal && f.nodes[n.arg0].op == irConstI32 && int32(f.nodes[n.arg0].imm64) == -1 {
				return resolveVal(n.arg1), true
			}
		}
		return railIRNoVal, false
	}
	matchAddOne32 := func(v uint16) (uint16, bool) {
		v = resolveVal(v)
		if v == railIRNoVal || int(v) >= nNodes {
			return railIRNoVal, false
		}
		n := &f.nodes[v]
		if n.op == irI32Add {
			if n.arg1 != railIRNoVal && f.nodes[n.arg1].op == irConstI32 && int32(f.nodes[n.arg1].imm64) == 1 {
				return resolveVal(n.arg0), true
			}
			if n.arg0 != railIRNoVal && f.nodes[n.arg0].op == irConstI32 && int32(f.nodes[n.arg0].imm64) == 1 {
				return resolveVal(n.arg1), true
			}
		}
		return railIRNoVal, false
	}
	matchSubOne64 := func(v uint16) (uint16, bool) {
		v = resolveVal(v)
		if v == railIRNoVal || int(v) >= nNodes {
			return railIRNoVal, false
		}
		n := &f.nodes[v]
		if n.op == irI64Sub && n.arg1 != railIRNoVal && f.nodes[n.arg1].op == irConstI64 && int64(f.nodes[n.arg1].imm64) == 1 {
			return resolveVal(n.arg0), true
		}
		if n.op == irI64Add {
			if n.arg1 != railIRNoVal && f.nodes[n.arg1].op == irConstI64 && int64(f.nodes[n.arg1].imm64) == -1 {
				return resolveVal(n.arg0), true
			}
			if n.arg0 != railIRNoVal && f.nodes[n.arg0].op == irConstI64 && int64(f.nodes[n.arg0].imm64) == -1 {
				return resolveVal(n.arg1), true
			}
		}
		return railIRNoVal, false
	}

	evalAgainst := func(known, query cmpFact) int {
		known.a = resolveVal(known.a)
		known.b = resolveVal(known.b)
		query.a = resolveVal(query.a)
		query.b = resolveVal(query.b)
		if known.op == irNop {
			if query.op == irNop && query.a == known.a {
				if known.isTrue == query.isTrue {
					return 1
				}
				return -1
			}
			if query.op == irI32Eqz && query.a == known.a {
				if known.isTrue == query.isTrue {
					return -1
				}
				return 1
			}
			if known.isTrue && int(known.a) < len(nonNegI32) && nonNegI32[known.a] &&
				(query.op == irI32LtS || query.op == irI32GeS) &&
				query.b != railIRNoVal && f.nodes[query.b].op == irConstI32 && int32(f.nodes[query.b].imm64) == 0 {
				if base, ok := matchSubOne32(query.a); ok && base == known.a {
					if query.op == irI32GeS {
						return 1
					}
					return -1
				}
			}
			return 0
		}
		if known.op == irI32Eqz {
			if query.op == irI32Eqz && query.a == known.a {
				if known.isTrue == query.isTrue {
					return 1
				}
				return -1
			}
			if query.op == irNop && query.a == known.a {
				if known.isTrue == query.isTrue {
					return -1
				}
				return 1
			}
			if !known.isTrue && int(known.a) < len(nonNegI32) && nonNegI32[known.a] &&
				(query.op == irI32LtS || query.op == irI32GeS) &&
				query.b != railIRNoVal && f.nodes[query.b].op == irConstI32 && int32(f.nodes[query.b].imm64) == 0 {
				if base, ok := matchSubOne32(query.a); ok && base == known.a {
					if query.op == irI32GeS {
						return 1
					}
					return -1
				}
			}
			return 0
		}
		if known.op == irI64Eqz {
			if query.op == irI64Eqz && query.a == known.a {
				if known.isTrue == query.isTrue {
					return 1
				}
				return -1
			}
			return 0
		}
		if query.op == irNop || query.op == irI32Eqz || query.op == irI64Eqz {
			return 0
		}
		if known.a == query.a && known.b == query.b {
			if known.op == query.op {
				return 1
			}
			if invertCmp(known.op) == query.op {
				return -1
			}
			switch known.op {
			case irI32LtU, irI32LtS:
				if query.op == irI32Ne {
					return 1
				}
				if query.op == irI32Eq {
					return -1
				}
			case irI64LtU, irI64LtS:
				if query.op == irI64Ne {
					return 1
				}
				if query.op == irI64Eq {
					return -1
				}
			case irI32Eq:
				if query.op == irI32GeU || query.op == irI32GeS {
					return 1
				}
				if query.op == irI32LtU || query.op == irI32LtS {
					return -1
				}
			case irI64Eq:
				if query.op == irI64GeU || query.op == irI64GeS {
					return 1
				}
				if query.op == irI64LtU || query.op == irI64LtS {
					return -1
				}
			}
		}
		if known.a == query.b && known.b == query.a {
			if (known.op == irI32Eq && query.op == irI32Eq) || (known.op == irI32Ne && query.op == irI32Ne) ||
				(known.op == irI64Eq && query.op == irI64Eq) || (known.op == irI64Ne && query.op == irI64Ne) {
				return 1
			}
			if (known.op == irI32Eq && query.op == irI32Ne) || (known.op == irI32Ne && query.op == irI32Eq) ||
				(known.op == irI64Eq && query.op == irI64Ne) || (known.op == irI64Ne && query.op == irI64Eq) {
				return -1
			}
			if (known.op == irI32LtU && query.op == irI32GeU) || (known.op == irI32LtS && query.op == irI32GeS) ||
				(known.op == irI64LtU && query.op == irI64GeU) || (known.op == irI64LtS && query.op == irI64GeS) {
				return 1
			}
			if (known.op == irI32LtU && query.op == irI32LtU) || (known.op == irI32LtS && query.op == irI32LtS) ||
				(known.op == irI64LtU && query.op == irI64LtU) || (known.op == irI64LtS && query.op == irI64LtS) {
				return -1
			}
		}
		if known.op == irI32LtU && known.a == query.a &&
			f.nodes[known.b].op == irConstI32 && f.nodes[query.b].op == irConstI32 {
			k1 := uint32(f.nodes[known.b].imm64)
			k2 := uint32(f.nodes[query.b].imm64)
			if k1 <= k2 {
				if query.op == irI32LtU || query.op == irI32Ne {
					return 1
				}
				if query.op == irI32GeU || query.op == irI32Eq {
					return -1
				}
			}
		}
		if known.op == irI32LtS && known.a == query.a &&
			f.nodes[known.b].op == irConstI32 && f.nodes[query.b].op == irConstI32 {
			k1 := int32(f.nodes[known.b].imm64)
			k2 := int32(f.nodes[query.b].imm64)
			if k1 <= k2 {
				if query.op == irI32LtS || query.op == irI32Ne {
					return 1
				}
				if query.op == irI32GeS || query.op == irI32Eq {
					return -1
				}
			}
		}
		if known.op == irI32GeS && known.a == query.a &&
			f.nodes[known.b].op == irConstI32 && f.nodes[query.b].op == irConstI32 {
			k1 := int32(f.nodes[known.b].imm64)
			k2 := int32(f.nodes[query.b].imm64)
			if k1 >= k2 {
				if query.op == irI32GeS {
					return 1
				}
				if query.op == irI32LtS {
					return -1
				}
				if k1 > k2 {
					if query.op == irI32Ne {
						return 1
					}
					if query.op == irI32Eq {
						return -1
					}
				}
			}
		}
		if known.op == irI32LtS && query.b == known.a && (query.op == irI32GeS || query.op == irI32LtS) {
			if base, ok := matchSubOne32(query.a); ok && base == known.b {
				if query.op == irI32GeS {
					return 1
				}
				return -1
			}
		}
		if known.op == irI64LtS && query.b == known.a && (query.op == irI64GeS || query.op == irI64LtS) {
			if base, ok := matchSubOne64(query.a); ok && base == known.b {
				if query.op == irI64GeS {
					return 1
				}
				return -1
			}
		}
		if known.op == irI32LtU && query.b == known.a && (query.op == irI32GeU || query.op == irI32LtU) {
			if base, ok := matchSubOne32(query.a); ok && base == known.b {
				if query.op == irI32GeU {
					return 1
				}
				return -1
			}
		}
		if known.op == irI64LtU && query.b == known.a && (query.op == irI64GeU || query.op == irI64LtU) {
			if base, ok := matchSubOne64(query.a); ok && base == known.b {
				if query.op == irI64GeU {
					return 1
				}
				return -1
			}
		}
		if known.op == irI32LtS && int(known.a) < len(nonNegI32) && nonNegI32[known.a] {
			if query.a == known.a && query.b == known.b {
				if query.op == irI32LtU {
					return 1
				}
				if query.op == irI32GeU {
					return -1
				}
			}
			if (query.op == irI32GeS || query.op == irI32LtS) &&
				query.b != railIRNoVal && f.nodes[query.b].op == irConstI32 && int32(f.nodes[query.b].imm64) == 0 {
				if base, ok := matchAddOne32(query.a); ok && base == known.a {
					if query.op == irI32GeS {
						return 1
					}
					return -1
				}
			}
			if qBase, okB := matchSubOne32(query.b); okB && qBase == known.a && (query.op == irI32GeS || query.op == irI32LtS) {
				if base, ok := matchSubOne32(query.a); ok && base == known.b {
					if query.op == irI32GeS {
						return 1
					}
					return -1
				}
			}
		}
		return 0
	}

	removePredEdge := func(from, to uint16) {
		tb := &f.blocks[to]
		out := tb.preds[:0]
		for _, p := range tb.preds {
			if p != from {
				out = append(out, p)
			}
		}
		tb.preds = out
		for _, pnid := range tb.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead {
				continue
			}
			pd := &f.phis[pnd.arg0]
			w := uint16(0)
			for k := uint16(0); k < pd.inCount; k++ {
				inp := f.phiInputs[pd.inStart+uint32(k)]
				if inp.pred != from {
					f.phiInputs[pd.inStart+uint32(w)] = inp
					w++
				}
			}
			pd.inCount = w
		}
	}

	type domLoadKey struct {
		isConstAddr bool
		addrOrConst uint32
		off         uint32
		sub         uint8
	}
	var domLoads map[domLoadKey]uint16
	var domLoadUndo []domLoadKey
	remappedAny := false
	if !funcHasMemWrite {
		domLoads = make(map[domLoadKey]uint16, 16)
	}

	var facts [32]cmpFact
	nFacts := 0
	folded := false

	var dfs func(bid uint16)
	dfs = func(bid uint16) {
		b := &f.blocks[bid]
		loadUndoMark := len(domLoadUndo)
		if !funcHasMemWrite {
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op != irLoad || nd.sub&irMemFlagMask != 0 {
					continue
				}
				var key domLoadKey
				aVal := resolveVal(nd.arg0)
				if aVal != railIRNoVal && int(aVal) < nNodes && f.nodes[aVal].op == irConstI32 {
					key = domLoadKey{isConstAddr: true, addrOrConst: uint32(f.nodes[aVal].imm64), off: nd.imm32, sub: nd.sub}
				} else {
					key = domLoadKey{isConstAddr: false, addrOrConst: uint32(aVal), off: nd.imm32, sub: nd.sub}
				}
				if prev, ok := domLoads[key]; ok {
					valRemap[nid] = prev
					nd.dead = true
					remappedAny = true
				} else {
					domLoads[key] = nid
					domLoadUndo = append(domLoadUndo, key)
				}
			}
		}
		if nFacts > 0 {
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op.isCompare() && !nd.op.isFloatCompare() {
					q := extractCmp(nid, true)
					if q.op != irNop {
						res := 0
						for i := nFacts - 1; i >= 0; i-- {
							if r := evalAgainst(facts[i], q); r != 0 {
								res = r
								break
							}
						}
						if res != 0 {
							v := uint64(0)
							if res > 0 {
								v = 1
							}
							nd.op = irConstI32
							nd.typ = mtI32
							nd.imm64 = v
							nd.arg0, nd.arg1, nd.arg2 = railIRNoVal, railIRNoVal, railIRNoVal
							nd.remat = true
							folded = true
						}
					}
				} else if nd.op == irI32And && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
					a0, a1 := resolveVal(nd.arg0), resolveVal(nd.arg1)
					if (f.nodes[a0].op == irConstI32 && uint32(f.nodes[a0].imm64) == 0) ||
						(f.nodes[a1].op == irConstI32 && uint32(f.nodes[a1].imm64) == 0) {
						nd.op = irConstI32
						nd.typ = mtI32
						nd.imm64 = 0
						nd.arg0, nd.arg1, nd.arg2 = railIRNoVal, railIRNoVal, railIRNoVal
						nd.remat = true
						folded = true
					}
				} else if nd.op == irSelect && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
					a0, a1 := resolveVal(nd.arg0), resolveVal(nd.arg1)
					if a0 == a1 || (f.nodes[a0].op == irConstI32 && f.nodes[a1].op == irConstI32 && uint32(f.nodes[a0].imm64) == uint32(f.nodes[a1].imm64)) {
						nd.op = irCopy
						nd.arg0 = a0
						nd.arg1, nd.arg2 = railIRNoVal, railIRNoVal
						folded = true
					} else if nd.arg2 != railIRNoVal {
						c := resolveVal(nd.arg2)
						if c != railIRNoVal && f.nodes[c].op == irConstI32 {
							pick := nd.arg1
							if uint32(f.nodes[c].imm64) != 0 {
								pick = nd.arg0
							}
							nd.op = irCopy
							nd.arg0 = pick
							nd.arg1, nd.arg2 = railIRNoVal, railIRNoVal
							folded = true
						}
					}
				}
			}
		}
		if b.term == irTermBranch && b.termCond != railIRNoVal && b.succ0 != b.succ1 {
			res := 0
			if tc := resolveVal(b.termCond); tc != railIRNoVal && f.nodes[tc].op == irConstI32 {
				if uint32(f.nodes[tc].imm64) != 0 {
					res = 1
				} else {
					res = -1
				}
			}
			var q cmpFact
			if res == 0 {
				q = extractCmp(b.termCond, true)
				qa := resolveVal(q.a)
				if int(qa) < len(nonNegI32) && nonNegI32[qa] &&
					(q.op == irI32LtS || q.op == irI32GeS) &&
					q.b != railIRNoVal && f.nodes[q.b].op == irConstI32 && int32(f.nodes[q.b].imm64) == 0 {
					if q.op == irI32GeS {
						res = 1
					} else {
						res = -1
					}
				}
			}
			if res == 0 && nFacts > 0 {
				for i := nFacts - 1; i >= 0; i-- {
					if r := evalAgainst(facts[i], q); r != 0 {
						res = r
						break
					}
				}
			}
			if res > 0 {
				deadSucc := b.succ1
				b.term = irTermJump
				b.termCond = railIRNoVal
				b.succ1 = railIRNoBlock
				removePredEdge(bid, deadSucc)
				folded = true
			} else if res < 0 {
				deadSucc := b.succ0
				b.term = irTermJump
				b.termCond = railIRNoVal
				b.succ0 = b.succ1
				b.succ1 = railIRNoBlock
				removePredEdge(bid, deadSucc)
				folded = true
			}
		}
		for ch := firstChild[bid]; ch >= 0; ch = nextSib[ch] {
			cbid := uint16(ch)
			pushed := false
			if b.term == irTermBranch && b.termCond != railIRNoVal && b.succ0 != b.succ1 &&
				len(f.blocks[cbid].preds) == 1 && f.blocks[cbid].preds[0] == bid && nFacts < len(facts) {
				if cbid == b.succ0 {
					facts[nFacts] = extractCmp(b.termCond, true)
					nFacts++
					pushed = true
				} else if cbid == b.succ1 {
					facts[nFacts] = extractCmp(b.termCond, false)
					nFacts++
					pushed = true
				}
			}
			dfs(cbid)
			if pushed {
				nFacts--
			}
		}
		for len(domLoadUndo) > loadUndoMark {
			k := domLoadUndo[len(domLoadUndo)-1]
			domLoadUndo = domLoadUndo[:len(domLoadUndo)-1]
			delete(domLoads, k)
		}
	}
	dfs(f.rpo[0])

	if remappedAny {
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				b.termCond = resolveVal(b.termCond)
			}
			for _, pnid := range b.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead {
					continue
				}
				pd := &f.phis[pnd.arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					inp := &f.phiInputs[pd.inStart+uint32(k)]
					inp.val = resolveVal(inp.val)
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				f.remapNodeArgs(nd, resolveVal)
			}
		}
	}

	if folded {
		f.computeRPO()
		hasCall := false
		for _, bid := range f.rpo {
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if !nd.dead && (nd.op == irCall || nd.op == irCallIndirect) {
					hasCall = true
					break
				}
			}
			if hasCall {
				break
			}
		}
		f.hasAnyCall = hasCall
		f.runDCE()
		return false
	}
	idom[f.rpo[0]] = int(f.rpo[0])
	for i := 1; i < len(f.rpo); i++ {
		bid := f.rpo[i]
		if pRPO := idom[bid]; pRPO >= 0 {
			idom[bid] = int(f.rpo[pRPO])
		}
	}
	return true
}

func (f *irFunc) runLICM(guardMode bool, memMinBytes uint64, idomValid bool, calleeClobbers []irCalleeClobber, fastTier bool) (bool, bool) {
	promotedDiamond := false
	hoistedConstLoad := false
	var rpoIdx, idom []int
	if idomValid {
		rpoIdx = f.raRPOIdx
		idom = f.raIdom
	} else {
		// Map block ID -> RPO index for dominance/preheader checks.
		if cap(f.raRPOIdx) < len(f.blocks) {
			f.raRPOIdx = irArenaMakeNoZero[int](f.arena, len(f.blocks))
		} else {
			f.raRPOIdx = f.raRPOIdx[:len(f.blocks)]
		}
		rpoIdx = f.raRPOIdx
		for i := range rpoIdx {
			rpoIdx[i] = -1
		}
		for i, bid := range f.rpo {
			rpoIdx[bid] = i
		}

		// Compute exact immediate dominators (Cooper-Harvey-Kennedy over RPO).
		if cap(f.raIdom) < len(f.blocks) {
			f.raIdom = irArenaMakeNoZero[int](f.arena, len(f.blocks))
		} else {
			f.raIdom = f.raIdom[:len(f.blocks)]
		}
		idom = f.raIdom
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
				for _, bid := range f.rpo[1:] {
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
	dominates := func(a, b uint16) bool {
		cur := int(b)
		for cur >= 0 {
			if cur == int(a) {
				return true
			}
			nxt := idom[cur]
			if nxt == cur {
				break
			}
			cur = nxt
		}
		return false
	}

	// Compute alwaysTraps: blocks that can only reach irTermTrap (including
	// multi-block panic/abort diamonds).
	licmMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(licmMark)
	alwaysTraps := irArenaMake[bool](f.tmpArena, len(f.blocks))
	for ri := len(f.rpo) - 1; ri >= 0; ri-- {
		bid := f.rpo[ri]
		b := &f.blocks[bid]
		switch b.term {
		case irTermTrap:
			alwaysTraps[bid] = true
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

	inLoop := irArenaMake[bool](f.tmpArena, len(f.blocks))
	inLoopList := irArenaCap[uint16](f.tmpArena, len(f.blocks))
	var addUseCnt []int32
	var addUseEp []uint32
	var curAddEp uint32
	resetAddUse := func() {
		if len(addUseCnt) < len(f.nodes) {
			sz := max(len(f.nodes)+256, len(addUseCnt)*2)
			if sz > railIRMaxNodes {
				sz = railIRMaxNodes
			}
			addUseCnt = irArenaMakeNoZero[int32](f.tmpArena, sz)
			addUseEp = irArenaMake[uint32](f.tmpArena, sz)
			curAddEp = 0
		}
		curAddEp++
	}
	bumpAddUse := func(v uint16) {
		if v != railIRNoVal && int(v) < len(addUseCnt) {
			if addUseEp[v] != curAddEp {
				addUseEp[v] = curAddEp
				addUseCnt[v] = 1
			} else {
				addUseCnt[v]++
			}
		}
	}
	getAddUse := func(v uint16) int32 {
		if v != railIRNoVal && int(v) < len(addUseCnt) && addUseEp[v] == curAddEp {
			return addUseCnt[v]
		}
		return 0
	}

	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		endRPO := hdrRPO
		hasBack := false
		reducible := true
		for _, p := range hdr.preds {
			if rpoIdx[p] >= hdrRPO {
				hasBack = true
				if !dominates(hdrID, p) {
					reducible = false
					break
				}
				if rpoIdx[p] > endRPO {
					endRPO = rpoIdx[p]
				}
			}
		}
		if !hasBack || !reducible {
			continue
		}
		if hdr.loopEndBlk != railIRNoBlock && int(hdr.loopEndBlk) < len(rpoIdx) && rpoIdx[hdr.loopEndBlk] > endRPO {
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
		// Collect true natural-loop membership via backward BFS from all
		// backedge predecessors dominated by hdrID, instead of an RPO range
		// [hdrRPO..endRPO] which can omit loop blocks ordered after a backedge
		// or include post-loop exit blocks.
		for _, b := range inLoopList {
			inLoop[b] = false
		}
		inLoopList = inLoopList[:0]
		inLoop[hdrID] = true
		inLoopList = append(inLoopList, hdrID)
		for _, p := range hdr.preds {
			if rpoIdx[p] >= 0 && dominates(hdrID, p) && !inLoop[p] {
				inLoop[p] = true
				inLoopList = append(inLoopList, p)
			}
		}
		for qi := 1; qi < len(inLoopList) && reducible; qi++ {
			cur := inLoopList[qi]
			for _, p := range f.blocks[cur].preds {
				if rpoIdx[p] >= 0 && !inLoop[p] {
					if !dominates(hdrID, p) {
						reducible = false
						break
					}
					inLoop[p] = true
					inLoopList = append(inLoopList, p)
				}
			}
		}
		if !reducible {
			continue
		}
		// Check if loop body has any store, call, or global.set.
		type loopStoreInfo struct {
			base uint16
			off  uint32
			sz   uint32
		}
		var loopStores [8]loopStoreInfo
		loopStoreCount := 0
		loopHasUnknownStore := false
		loopHasCall := false
		var loopWrittenGlobals uint64 // bitmask for globals 0..63
		loopWritesHighGlobal := false
		var loopCallWrittenGlobals uint64
		loopCallWritesHighGlobal := false
		loopHasUnknownGlobalCall := false
		for bidInt, member := range inLoop {
			if !member {
				continue
			}
			bid := uint16(bidInt)
			b := &f.blocks[bid]
			if alwaysTraps[bid] {
				continue
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irCall || nd.op == irCallIndirect {
					loopHasCall = true
					if nd.op == irCall && int(nd.imm32) < len(calleeClobbers) && calleeClobbers[nd.imm32].globalsValid {
						loopCallWrittenGlobals |= calleeClobbers[nd.imm32].writtenGlobals
						if calleeClobbers[nd.imm32].writesHighGlobal {
							loopCallWritesHighGlobal = true
						}
					} else {
						loopHasUnknownGlobalCall = true
					}
				} else if nd.op == irStore {
					if loopStoreCount < len(loopStores) {
						loopStores[loopStoreCount] = loopStoreInfo{
							base: nd.arg0,
							off:  nd.imm32,
							sz:   uint32(irMemSizeBytes(nd.sub &^ irMemFlagMask)),
						}
						loopStoreCount++
					} else {
						loopHasUnknownStore = true
					}
				} else if nd.op == irMemGrow {
					loopHasCall = true
					loopHasUnknownStore = true
					loopHasUnknownGlobalCall = true
				} else if nd.op == irMemCopy || nd.op == irMemFill {
					loopHasUnknownStore = true
				} else if nd.op == irGlobalSet {
					if nd.imm32 < 64 {
						loopWrittenGlobals |= 1 << nd.imm32
					} else {
						loopWritesHighGlobal = true
					}
				}
			}
		}
		// Helper: unwrap `base + const` or `base - const` for modular-arithmetic disjointness.
		unwrapBaseConst := func(v uint16) (uint16, int32) {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return v, 0
			}
			vn := &f.nodes[v]
			if vn.op == irI32Add {
				if vn.arg1 != railIRNoVal && f.nodes[vn.arg1].op == irConstI32 {
					return vn.arg0, int32(f.nodes[vn.arg1].imm64)
				}
				if vn.arg0 != railIRNoVal && f.nodes[vn.arg0].op == irConstI32 {
					return vn.arg1, int32(f.nodes[vn.arg0].imm64)
				}
			} else if vn.op == irI32Sub && vn.arg1 != railIRNoVal && f.nodes[vn.arg1].op == irConstI32 {
				return vn.arg0, -int32(f.nodes[vn.arg1].imm64)
			}
			return v, 0
		}
		// Helper: match `base + (idx << sh)` (or `base + idx`) where `(idx << sh)` is in [0, 0x7FFF_FFFF].
		matchBaseNonNegIdx := func(v uint16) (uint16, bool) {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return railIRNoVal, false
			}
			vn := &f.nodes[v]
			if vn.op != irI32Add || vn.arg0 == railIRNoVal || vn.arg1 == railIRNoVal {
				return railIRNoVal, false
			}
			checkIdx := func(idxV uint16) bool {
				in := &f.nodes[idxV]
				if in.op == irI32Shl && in.arg1 != railIRNoVal && f.nodes[in.arg1].op == irConstI32 {
					sh := int(f.nodes[in.arg1].imm64 & 31)
					return sh >= 1 && sh <= 3 && f.irKnownLZ32(in.arg0) >= sh+1
				}
				return f.irKnownLZ32(idxV) >= 1
			}
			if checkIdx(vn.arg1) {
				return vn.arg0, true
			}
			if checkIdx(vn.arg0) {
				return vn.arg1, true
			}
			return railIRNoVal, false
		}
		loadUnaliased := func(ld *irNode) bool {
			if loopHasCall || loopHasUnknownStore {
				return false
			}
			if loopStoreCount == 0 {
				return true
			}
			ldSz := uint64(irMemSizeBytes(ld.sub &^ irMemFlagMask))
			ldStart := uint64(ld.imm32)
			ldEnd := ldStart + ldSz
			ldBase, ldAdd := unwrapBaseConst(ld.arg0)
			// Modular header offset: ldMod = int64(ldAdd) + int64(ld.imm32).
			// When -0x7FFF_0000 <= ldMod <= -int64(ldSz), the loaded header sits
			// strictly before `ldBase` (mod 2^32) and is 100% disjoint from any
			// store at `[ldBase + off]` with `off in [0, 0x7FFF_FFFF]`.
			ldMod := int64(ldAdd) + int64(ld.imm32)
			ldIsNegHeader := ldMod <= -int64(ldSz) && ldMod >= -0x7FFF_0000 && ld.imm32 <= 0x1000
			for i := 0; i < loopStoreCount; i++ {
				st := loopStores[i]
				if st.base == ld.arg0 {
					stStart := uint64(st.off)
					stEnd := stStart + uint64(st.sz)
					if stEnd <= ldStart || ldEnd <= stStart {
						continue
					}
					return false
				}
				stBase, stAdd := unwrapBaseConst(st.base)
				if stBase == ldBase {
					ldCanonOff := uint32(ldAdd) + ld.imm32
					stCanonOff := uint32(stAdd) + st.off
					if (ldCanonOff-stCanonOff) >= uint32(st.sz) && (stCanonOff-ldCanonOff) >= uint32(ldSz) {
						continue
					}
				}
				if ldIsNegHeader && st.off <= 0x1000 {
					if stBase, ok := matchBaseNonNegIdx(st.base); ok && stBase == ldBase {
						continue
					}
				}
				return false
			}
			return true
		}
		loadNeverTraps := func(ld *irNode) bool {
			if memMinBytes == 0 || ld.sub&irMemFlagMask != 0 || ld.arg0 == railIRNoVal || f.nodes[ld.arg0].op != irConstI32 {
				return false
			}
			sz := uint64(irMemSizeBytes(ld.sub &^ irMemFlagMask))
			return uint64(uint32(f.nodes[ld.arg0].imm64))+uint64(ld.imm32)+sz <= memMinBytes
		}
		loadDominatedAccess := func(ld *irNode) bool {
			if ld.sub&irMemFlagMask != 0 || ld.arg0 == railIRNoVal {
				return false
			}
			ldSz := uint32(irMemSizeBytes(ld.sub &^ irMemFlagMask))
			ldBase, ldAdd := unwrapBaseConst(ld.arg0)
			cur := int(preID)
			for hops := 0; hops < 8 && cur >= 0; hops++ {
				cb := &f.blocks[cur]
				for _, pid := range cb.nodes {
					pn := &f.nodes[pid]
					if pn.dead || (pn.op != irLoad && pn.op != irStore) || pn.sub&irMemFlagMask != 0 || pn.arg0 == railIRNoVal {
						continue
					}
					pSz := uint32(irMemSizeBytes(pn.sub &^ irMemFlagMask))
					if pSz < ldSz {
						continue
					}
					if pn.arg0 == ld.arg0 && pn.imm32 == ld.imm32 {
						return true
					}
					pBase, pAdd := unwrapBaseConst(pn.arg0)
					if pBase == ldBase && pAdd == ldAdd && pn.imm32 == ld.imm32 {
						return true
					}
				}
				next := idom[cur]
				if next == cur || next < 0 {
					break
				}
				cur = next
			}
			return false
		}
		isInvariant := func(v uint16) bool {
			if v == railIRNoVal {
				return true
			}
			defBlk := f.nodes[v].block
			if defBlk != hdrID && dominates(defBlk, preID) {
				return true
			}
			return f.nodes[v].op.isConst() && f.nodes[v].remat && len(f.nodes) < railIRMaxNodes-8
		}

		var appendToPreheader func(nid uint16)
		appendToPreheader = func(nid uint16) {
			// Ensure any remat-constant operand whose defining block does not
			// dominate preID is cloned into preID before nid. Otherwise, if
			// regalloc later un-remats the constant (e.g. large i64/f32/f64),
			// preID would read its register before the inner loop block defines it.
			ndCopy := f.nodes[nid]
			remapped := false
			f.remapNodeArgs(&ndCopy, func(v uint16) uint16 {
				if v == railIRNoVal || int(v) >= len(f.nodes) {
					return v
				}
				cn := f.nodes[v]
				if cn.op.isConst() && cn.block != preID && !dominates(cn.block, preID) && len(f.nodes) < railIRMaxNodes-1 {
					newID := uint16(len(f.nodes))
					cn.block = preID
					f.nodes = append(f.nodes, cn)
					appendToPreheader(newID)
					remapped = true
					return newID
				}
				return v
			})
			if remapped {
				f.nodes[nid] = ndCopy
			}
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
			} else if (nd.op == irI32DivS || nd.op == irI32DivU || nd.op == irI32RemS || nd.op == irI32RemU ||
				nd.op == irI64DivS || nd.op == irI64DivU || nd.op == irI64RemS || nd.op == irI64RemU) &&
				nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op.isConst() {
				// Non-trapping constant div/rem is pure and safe to hoist out of loops!
				c := f.nodes[nd.arg1].imm64
				safeDiv := c != 0
				if nd.op == irI32DivS && int32(c) == -1 {
					safeDiv = false
				} else if nd.op == irI64DivS && int64(c) == -1 {
					safeDiv = false
				}
				if safeDiv {
					canHoist = isInvariant(nd.arg0) && isInvariant(nd.arg1)
				}
			} else if nd.op == irLoad && (!sawEffectOrTrap || loadDominatedAccess(nd) || loadNeverTraps(nd)) && loadUnaliased(nd) {
				canHoist = isInvariant(nd.arg0)
			} else if nd.op == irGlobalGet {
				if nd.sub == 1 {
					canHoist = true
				} else if !loopHasUnknownGlobalCall {
					if nd.imm32 < 64 {
						canHoist = ((loopWrittenGlobals | loopCallWrittenGlobals) & (1 << nd.imm32)) == 0
					} else {
						canHoist = !loopWritesHighGlobal && !loopCallWritesHighGlobal
					}
				}
			}
			if canHoist {
				nd.block = preID
				appendToPreheader(nid)
				continue
			}
			if !nd.op.isPure() {
				sawEffectOrTrap = true
			}
			kept = append(kept, nid)
		}
		hdr.nodes = kept
		// Also hoist loop-invariant pure ops and unaliased global.get from the
		// unconditional loop body spine (following single-pred jumps and
		// cold-trap bounds-check branches like `if (i >= len) unreachable`).
		{
			var startBlk uint16 = railIRNoBlock
			if hdr.term == irTermJump && hdr.succ0 != railIRNoBlock && hdr.succ0 != hdrID && inLoop[hdr.succ0] && len(f.blocks[hdr.succ0].preds) == 1 {
				startBlk = hdr.succ0
			} else if hdr.term == irTermBranch {
				s0In := hdr.succ0 != railIRNoBlock && hdr.succ0 != hdrID && inLoop[hdr.succ0]
				s1In := hdr.succ1 != railIRNoBlock && hdr.succ1 != hdrID && inLoop[hdr.succ1]
				if s0In && (!s1In || alwaysTraps[hdr.succ1]) && len(f.blocks[hdr.succ0].preds) == 1 {
					startBlk = hdr.succ0
				} else if s1In && (!s0In || alwaysTraps[hdr.succ0]) && len(f.blocks[hdr.succ1].preds) == 1 {
					startBlk = hdr.succ1
				}
			}
			bodyHoisted := 0
			for cur, hops := startBlk, 0; cur != railIRNoBlock && hops < 8 && bodyHoisted < 16; hops++ {
				bb := &f.blocks[cur]
				bkept := bb.nodes[:0]
				for _, nid := range bb.nodes {
					nd := &f.nodes[nid]
					if nd.dead {
						continue
					}
					canHoist := false
					if bodyHoisted < 16 {
						if nd.op.isPure() && nd.op != irPhi && nd.op != irParam && !nd.op.isConst() {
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
						} else if (nd.op == irI32DivS || nd.op == irI32DivU || nd.op == irI32RemS || nd.op == irI32RemU ||
							nd.op == irI64DivS || nd.op == irI64DivU || nd.op == irI64RemS || nd.op == irI64RemU) &&
							nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op.isConst() {
							c := f.nodes[nd.arg1].imm64
							safeDiv := c != 0
							if nd.op == irI32DivS && int32(c) == -1 {
								safeDiv = false
							} else if nd.op == irI64DivS && int64(c) == -1 {
								safeDiv = false
							}
							if safeDiv {
								canHoist = isInvariant(nd.arg0) && isInvariant(nd.arg1)
							}
						} else if nd.op == irLoad && (loadDominatedAccess(nd) || loadNeverTraps(nd)) && loadUnaliased(nd) {
							canHoist = isInvariant(nd.arg0)
							if canHoist && loadNeverTraps(nd) {
								hoistedConstLoad = true
							}
						} else if nd.op == irGlobalGet {
							if nd.sub == 1 {
								canHoist = true
							} else if !loopHasUnknownGlobalCall {
								if nd.imm32 < 64 {
									canHoist = ((loopWrittenGlobals | loopCallWrittenGlobals) & (1 << nd.imm32)) == 0
								} else {
									canHoist = !loopWritesHighGlobal && !loopCallWritesHighGlobal
								}
							}
						}
					}
					if canHoist {
						nd.block = preID
						appendToPreheader(nid)
						bodyHoisted++
						continue
					}
					bkept = append(bkept, nid)
				}
				bb.nodes = bkept
				next := railIRNoBlock
				if bb.term == irTermJump && bb.succ0 != railIRNoBlock && bb.succ0 != hdrID && bb.succ0 != cur && inLoop[bb.succ0] && len(f.blocks[bb.succ0].preds) == 1 {
					next = bb.succ0
				} else if bb.term == irTermBranch && bb.succ0 != bb.succ1 {
					if bb.succ0 != railIRNoBlock && bb.succ0 != hdrID && bb.succ0 != cur && inLoop[bb.succ0] && alwaysTraps[bb.succ1] && len(f.blocks[bb.succ0].preds) == 1 {
						next = bb.succ0
					} else if bb.succ1 != railIRNoBlock && bb.succ1 != hdrID && bb.succ1 != cur && inLoop[bb.succ1] && alwaysTraps[bb.succ0] && len(f.blocks[bb.succ1].preds) == 1 {
						next = bb.succ1
					}
				}
				cur = next
			}
		}
		// Hoist and deduplicate loop-invariant irGlobalGet appearing across inner
		// blocks of the natural loop (before inner pure-op hoisting so dependent
		// wrap/add base-address computations hoist in the same pass).
		{
			livePhis := 0
			for _, pnid := range hdr.phis {
				if !f.nodes[pnid].dead {
					livePhis++
				}
			}
			maxHoist := 5
			if loopHasCall {
				maxHoist = 2
			}
			if livePhis <= 8 {
				type gKey struct {
					idx uint32
					typ machineType
				}
				var gCounts map[gKey]int
				for bidInt, member := range inLoop {
					if !member {
						continue
					}
					bid := uint16(bidInt)
					if bid == hdrID || alwaysTraps[bid] {
						continue
					}
					for _, nid := range f.blocks[bid].nodes {
						nd := &f.nodes[nid]
						if nd.dead || nd.op != irGlobalGet {
							continue
						}
						inv := nd.sub == 1
						if !inv && !loopHasUnknownGlobalCall {
							if nd.imm32 < 64 {
								inv = ((loopWrittenGlobals | loopCallWrittenGlobals) & (1 << nd.imm32)) == 0
							} else {
								inv = !loopWritesHighGlobal && !loopCallWritesHighGlobal
							}
						}
						if inv {
							if gCounts == nil {
								gCounts = make(map[gKey]int, 8)
							}
							gCounts[gKey{idx: nd.imm32, typ: nd.typ}]++
						}
					}
				}
				if len(gCounts) > 0 {
					var hoistedG map[gKey]uint16
					// Pre-seed hoistedG with invariant irGlobalGets already present in preID
					// whose value is guaranteed live at the end of preID (invalidating on
					// intervening irGlobalSet of that global or clobbering calls in preID).
					for _, pid := range f.blocks[preID].nodes {
						pnd := &f.nodes[pid]
						if pnd.dead {
							continue
						}
						switch pnd.op {
						case irGlobalGet:
							pk := gKey{idx: pnd.imm32, typ: pnd.typ}
							if gCounts[pk] >= 1 {
								if hoistedG == nil {
									hoistedG = make(map[gKey]uint16, 8)
								}
								hoistedG[pk] = pid
							}
						case irGlobalSet:
							if hoistedG != nil {
								for pk := range hoistedG {
									if pk.idx == pnd.imm32 {
										delete(hoistedG, pk)
									}
								}
							}
						case irCall, irCallIndirect:
							if hoistedG != nil {
								for pk, hid := range hoistedG {
									if f.nodes[hid].sub == 0 {
										delete(hoistedG, pk)
									}
								}
							}
						}
					}
					var remapG map[uint16]uint16
					for _, bid := range f.rpo {
						if !inLoop[bid] || bid == hdrID || alwaysTraps[bid] {
							continue
						}
						b := &f.blocks[bid]
						bk := b.nodes[:0]
						for _, nid := range b.nodes {
							nd := &f.nodes[nid]
							if !nd.dead && nd.op == irGlobalGet {
								k := gKey{idx: nd.imm32, typ: nd.typ}
								if gCounts[k] >= 1 {
									if cid, ok := hoistedG[k]; ok {
										nd.dead = true
										if remapG == nil {
											remapG = make(map[uint16]uint16, 8)
										}
										remapG[nid] = cid
										continue
									}
									if len(hoistedG) < maxHoist {
										if hoistedG == nil {
											hoistedG = make(map[gKey]uint16, 8)
										}
										hoistedG[k] = nid
										nd.block = preID
										appendToPreheader(nid)
										continue
									}
								}
							}
							bk = append(bk, nid)
						}
						b.nodes = bk
					}
					if len(remapG) > 0 {
						subG := func(v uint16) uint16 {
							if nv, ok := remapG[v]; ok {
								return nv
							}
							return v
						}
						for _, bid := range f.rpo {
							b := &f.blocks[bid]
							if b.termCond != railIRNoVal {
								b.termCond = subG(b.termCond)
							}
							for _, nid := range b.nodes {
								nd := &f.nodes[nid]
								if !nd.dead && !nd.op.isConst() && nd.op != irPhi {
									f.remapNodeArgs(nd, subG)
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
								inp.val = subG(inp.val)
							}
						}
					}
				}
			}
		}
		// Also hoist non-remat constants and loop-invariant pure / non-trapping
		// const div/rem ops from all inner blocks in the natural loop to preID.
		innerConstLoadsHoisted := 0
		for ri := hdrRPO + 1; ri <= endRPO; ri++ {
			bid := f.rpo[ri]
			b := &f.blocks[bid]
			if b.loopDepth < hdr.loopDepth || !dominates(hdrID, bid) {
				continue
			}
			bk := b.nodes[:0]
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				hoistInner := false
				if !nd.dead {
					if nd.op.isConst() && !nd.remat {
						hoistInner = true
					} else if inLoop[bid] && innerConstLoadsHoisted < 8 && nd.op == irLoad && isInvariant(nd.arg0) && (loadNeverTraps(nd) || loadDominatedAccess(nd)) && loadUnaliased(nd) {
						hoistInner = true
						innerConstLoadsHoisted++
						hoistedConstLoad = true
					} else if inLoop[bid] && nd.op.isPure() && nd.op != irPhi && nd.op != irParam && !nd.op.isConst() {
						switch nd.op {
						case irSelect:
							hoistInner = isInvariant(nd.arg0) && isInvariant(nd.arg1) && isInvariant(nd.arg2)
						default:
							if nd.arg1 == railIRNoVal || nd.op == irI32Eqz || nd.op == irI64Eqz {
								hoistInner = isInvariant(nd.arg0)
							} else {
								hoistInner = isInvariant(nd.arg0) && isInvariant(nd.arg1)
							}
						}
					} else if inLoop[bid] && (nd.op == irI32DivS || nd.op == irI32DivU || nd.op == irI32RemS || nd.op == irI32RemU ||
						nd.op == irI64DivS || nd.op == irI64DivU || nd.op == irI64RemS || nd.op == irI64RemU) &&
						nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op.isConst() {
						c := f.nodes[nd.arg1].imm64
						safeDiv := c != 0 && !(nd.op == irI32DivS && int32(c) == -1) && !(nd.op == irI64DivS && int64(c) == -1)
						if safeDiv {
							hoistInner = isInvariant(nd.arg0) && isInvariant(nd.arg1)
						}
					}
				}
				if hoistInner {
					nd.block = preID
					appendToPreheader(nid)
					continue
				}
				bk = append(bk, nid)
			}
			b.nodes = bk
		}
		// Distributive LICM for 2D/strided array addressing:
		//   (inv + var) << sh -> (inv << sh) [hoisted] + (var << sh)
		// Only when (inv + var) is single-use inside the loop so it becomes dead.
		if !loopHasCall && len(f.nodes) < railIRMaxNodes-32 {
			nLoopBlksD := 0
			for ri := hdrRPO; ri <= endRPO; ri++ {
				if inLoop[f.rpo[ri]] {
					nLoopBlksD++
				}
			}
			if nLoopBlksD <= 8 {
				resetAddUse()
				for ri := hdrRPO; ri <= endRPO; ri++ {
					bid := f.rpo[ri]
					if !inLoop[bid] {
						continue
					}
					b := &f.blocks[bid]
					if b.termCond != railIRNoVal {
						bumpAddUse(b.termCond)
					}
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if nd.dead {
							continue
						}
						if nd.arg0 != railIRNoVal {
							bumpAddUse(nd.arg0)
						}
						if nd.arg1 != railIRNoVal {
							bumpAddUse(nd.arg1)
						}
						if nd.arg2 != railIRNoVal {
							bumpAddUse(nd.arg2)
						}
					}
				}
				type shlKey struct {
					v  uint16
					sh uint32
				}
				var hoistedShl [8]struct {
					k  shlKey
					id uint16
				}
				nHoistedShl := 0
				for ri := hdrRPO; ri <= endRPO; ri++ {
					bid := f.rpo[ri]
					if !inLoop[bid] {
						continue
					}
					b := &f.blocks[bid]
					var localVarShl [8]struct {
						k  shlKey
						id uint16
					}
					nLocalVarShl := 0
					for ni := 0; ni < len(b.nodes); ni++ {
						if len(f.nodes) >= railIRMaxNodes-16 {
							break
						}
						nid := b.nodes[ni]
						nd := &f.nodes[nid]
						if nd.dead {
							continue
						}
						if nd.op == irI32Shl && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal &&
							f.nodes[nd.arg1].op == irConstI32 && getAddUse(nd.arg0) == 1 {
							sh := uint32(f.nodes[nd.arg1].imm64) & 31
							if sh >= 1 && sh <= 3 {
								an := &f.nodes[nd.arg0]
								if !an.dead && an.op == irI32Add && an.arg0 != railIRNoVal && an.arg1 != railIRNoVal && !isInvariant(nd.arg0) {
									invArg, varArg := uint16(railIRNoVal), uint16(railIRNoVal)
									if isInvariant(an.arg0) && !isInvariant(an.arg1) {
										invArg, varArg = an.arg0, an.arg1
									} else if isInvariant(an.arg1) && !isInvariant(an.arg0) {
										invArg, varArg = an.arg1, an.arg0
									}
									if invArg != railIRNoVal && !f.nodes[invArg].op.isConst() {
										shConst := nd.arg1
										var invShl uint16 = railIRNoVal
										for hi := 0; hi < nHoistedShl; hi++ {
											if hoistedShl[hi].k.v == invArg && hoistedShl[hi].k.sh == sh {
												invShl = hoistedShl[hi].id
												break
											}
										}
										if invShl == railIRNoVal {
											invShl = uint16(len(f.nodes))
											f.nodes = append(f.nodes, irNode{
												op: irI32Shl, typ: mtI32, block: preID,
												arg0: invArg, arg1: shConst, arg2: railIRNoVal,
												physReg: regNone, homeSlot: railIRNoSlot,
											})
											appendToPreheader(invShl)
											if nHoistedShl < len(hoistedShl) {
												hoistedShl[nHoistedShl] = struct {
													k  shlKey
													id uint16
												}{shlKey{invArg, sh}, invShl}
												nHoistedShl++
											}
										}
										var varShl uint16 = railIRNoVal
										for li := 0; li < nLocalVarShl; li++ {
											if localVarShl[li].k.v == varArg && localVarShl[li].k.sh == sh {
												varShl = localVarShl[li].id
												break
											}
										}
										if varShl == railIRNoVal {
											varShl = uint16(len(f.nodes))
											f.nodes = append(f.nodes, irNode{
												op: irI32Shl, typ: mtI32, block: bid,
												arg0: varArg, arg1: shConst, arg2: railIRNoVal,
												physReg: regNone, homeSlot: railIRNoSlot,
											})
											b.nodes = append(b.nodes, 0)
											copy(b.nodes[ni+1:], b.nodes[ni:])
											b.nodes[ni] = varShl
											ni++
											if nLocalVarShl < len(localVarShl) {
												localVarShl[nLocalVarShl] = struct {
													k  shlKey
													id uint16
												}{shlKey{varArg, sh}, varShl}
												nLocalVarShl++
											}
										}
										nd = &f.nodes[nid]
										nd.op = irI32Add
										nd.arg0 = invShl
										nd.arg1 = varShl
									}
								}
							}
						}
					}
				}
				// Reassociate `((var + inv1) + inv2) -> var + (inv1 + inv2)_hoisted`
				// for non-constant loop-invariant operands when `(var + inv1)` is single-use
				// in the loop. Chains directly with distributive shift LICM above to collapse
				// 2D array addressing `((col<<k) + (row<<k)_inv) + base_inv` into one add.
				type invSumKey struct {
					a, b uint16
					is64 bool
				}
				var hoistedInvSum [8]struct {
					k  invSumKey
					id uint16
				}
				nHoistedInvSum := 0
				for ri := hdrRPO; ri <= endRPO; ri++ {
					bid := f.rpo[ri]
					if !inLoop[bid] {
						continue
					}
					b := &f.blocks[bid]
					for _, nid := range b.nodes {
						if len(f.nodes) >= railIRMaxNodes-8 {
							break
						}
						nd := &f.nodes[nid]
						if nd.dead || (nd.op != irI32Add && nd.op != irI64Add) || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
							continue
						}
						var inv2, innerID uint16 = railIRNoVal, railIRNoVal
						if isInvariant(nd.arg0) && !f.nodes[nd.arg0].op.isConst() && !isInvariant(nd.arg1) {
							inv2, innerID = nd.arg0, nd.arg1
						} else if isInvariant(nd.arg1) && !f.nodes[nd.arg1].op.isConst() && !isInvariant(nd.arg0) {
							inv2, innerID = nd.arg1, nd.arg0
						} else {
							continue
						}
						if getAddUse(innerID) != 1 {
							continue
						}
						inNd := &f.nodes[innerID]
						if inNd.dead || inNd.op != nd.op || inNd.arg0 == railIRNoVal || inNd.arg1 == railIRNoVal {
							continue
						}
						var inv1, varID uint16 = railIRNoVal, railIRNoVal
						if isInvariant(inNd.arg0) && !f.nodes[inNd.arg0].op.isConst() && !isInvariant(inNd.arg1) {
							inv1, varID = inNd.arg0, inNd.arg1
						} else if isInvariant(inNd.arg1) && !f.nodes[inNd.arg1].op.isConst() && !isInvariant(inNd.arg0) {
							inv1, varID = inNd.arg1, inNd.arg0
						} else {
							continue
						}
						is64 := nd.op == irI64Add
						ka, kb := inv1, inv2
						if ka > kb {
							ka, kb = kb, ka
						}
						var hoistID uint16 = railIRNoVal
						for hi := 0; hi < nHoistedInvSum; hi++ {
							if hoistedInvSum[hi].k.a == ka && hoistedInvSum[hi].k.b == kb && hoistedInvSum[hi].k.is64 == is64 {
								hoistID = hoistedInvSum[hi].id
								break
							}
						}
						if hoistID == railIRNoVal {
							if nHoistedInvSum >= len(hoistedInvSum) {
								continue
							}
							hoistID = uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: nd.op, typ: nd.typ, block: preID,
								arg0: ka, arg1: kb, arg2: railIRNoVal,
								physReg: regNone, homeSlot: railIRNoSlot,
							})
							appendToPreheader(hoistID)
							hoistedInvSum[nHoistedInvSum] = struct {
								k  invSumKey
								id uint16
							}{invSumKey{ka, kb, is64}, hoistID}
							nHoistedInvSum++
							nd = &f.nodes[nid]
						}
						nd.arg0 = varID
						nd.arg1 = hoistID
					}
				}
			}
		}
		// Hoist loop-invariant host base addresses (X26 + UXTW(addr)) and static table
		// bases (X26 + offset) ONLY in call-free loops (a call may execute memory.grow
		// and relocate X26!).
		if false && guardMode && !loopHasCall && f.blocks[preID].term == irTermJump {
			baseUses := make(map[uint16]int)
			for ri := hdrRPO; ri <= endRPO; ri++ {
				bid := f.rpo[ri]
				b := &f.blocks[bid]
				if b.loopDepth < hdr.loopDepth || !dominates(hdrID, bid) {
					continue
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.sub&irMemHostBaseFlag != 0 {
						continue
					}
					if nd.imm32 == 0 || !isInvariant(nd.arg0) || f.nodes[nd.arg0].op.isConst() {
						continue
					}
					sz := uint32(irMemSizeBytes(nd.sub &^ irMemFlagMask))
					if nd.imm32%sz == 0 && nd.imm32/sz <= 4095 {
						baseUses[nd.arg0]++
					}
				}
			}
			baseOrder := make([]uint16, 0, len(baseUses))
			for addrV, cnt := range baseUses {
				if cnt >= 2 {
					baseOrder = append(baseOrder, addrV)
				}
			}
			slices.Sort(baseOrder)
			hoistedBase := make(map[uint16]uint16, len(baseOrder))
			hoistCount := 0
			for _, addrV := range baseOrder {
				if hoistCount < 4 && len(f.nodes) < railIRMaxNodes-1 {
					hbID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irHostBase, typ: mtI64, arg0: addrV, arg1: railIRNoVal,
						block: preID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					f.blocks[preID].nodes = append(f.blocks[preID].nodes, hbID)
					hoistedBase[addrV] = hbID
					hoistCount++
				}
			}
			if hoistCount > 0 {
				for ri := hdrRPO; ri <= endRPO; ri++ {
					bid := f.rpo[ri]
					b := &f.blocks[bid]
					if b.loopDepth < hdr.loopDepth || !dominates(hdrID, bid) {
						continue
					}
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.sub&irMemFlagMask != 0 || nd.imm32 == 0 {
							continue
						}
						if hbID, ok := hoistedBase[nd.arg0]; ok {
							sz := uint32(irMemSizeBytes(nd.sub &^ irMemFlagMask))
							if nd.imm32%sz == 0 && nd.imm32/sz <= 4095 {
								nd.arg0 = hbID
								nd.sub |= irMemHostBaseFlag
							}
						}
					}
				}
			}
			// Hoist static table bases X_table = X26 + uint64(offset) for loads/stores
			// with unencodable or large constant offsets (collapsing 5 insns -> 1 LDR/STR!).
			constOffUses := make(map[uint32]int)
			for ri := hdrRPO; ri <= endRPO; ri++ {
				bid := f.rpo[ri]
				b := &f.blocks[bid]
				if b.loopDepth < hdr.loopDepth || !dominates(hdrID, bid) {
					continue
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.sub&irMemFlagMask != 0 || nd.imm32 == 0 {
						continue
					}
					if f.nodes[nd.arg0].op.isConst() {
						continue
					}
					sz := uint32(irMemSizeBytes(nd.sub &^ irMemFlagMask))
					if nd.imm32 > 4095 || nd.imm32%sz != 0 || nd.imm32/sz > 4095 {
						constOffUses[nd.imm32]++
					}
				}
			}
			constOrder := make([]uint32, 0, len(constOffUses))
			for off, cnt := range constOffUses {
				if cnt >= 1 {
					constOrder = append(constOrder, off)
				}
			}
			slices.Sort(constOrder)
			hoistedConst := make(map[uint32]uint16, len(constOrder))
			constCount := 0
			for _, off := range constOrder {
				if constCount < 4 && len(f.nodes) < railIRMaxNodes-1 {
					cbID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irHostConstBase, typ: mtI64, arg0: railIRNoVal, arg1: railIRNoVal, imm32: off,
						block: preID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					f.blocks[preID].nodes = append(f.blocks[preID].nodes, cbID)
					hoistedConst[off] = cbID
					constCount++
				}
			}
			if constCount > 0 {
				for ri := hdrRPO; ri <= endRPO; ri++ {
					bid := f.rpo[ri]
					b := &f.blocks[bid]
					if b.loopDepth < hdr.loopDepth || !dominates(hdrID, bid) {
						continue
					}
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.sub&irMemFlagMask != 0 || nd.imm32 == 0 {
							continue
						}
						if f.nodes[nd.arg0].op.isConst() {
							continue
						}
						if cbID, ok := hoistedConst[nd.imm32]; ok {
							nd.arg2 = cbID
							nd.sub |= irMemConstBaseFlag
						}
					}
				}
			}
		}
		if f.blocks[preID].term == irTermJump {
			if loopWrittenGlobals != 0 || loopWritesHighGlobal {
				var natBuf [96]uint16
				natBlks := natBuf[:0]
				for ri := hdrRPO; ri <= endRPO; ri++ {
					bid := f.rpo[ri]
					if f.blocks[bid].loopDepth >= hdr.loopDepth && dominates(hdrID, bid) {
						natBlks = append(natBlks, bid)
					}
				}
				if len(natBlks) > 0 && len(natBlks) <= 96 {
					f.promoteLoopGlobals(hdrID, preID, hdrRPO, natBlks, rpoIdx, dominates, calleeClobbers)
				}
			}
			if !loopHasCall && !loopHasUnknownStore && loopStoreCount > 0 {
				var pNatBlks []uint16
				for ri := hdrRPO; ri <= endRPO; ri++ {
					bid := f.rpo[ri]
					if f.blocks[bid].loopDepth >= hdr.loopDepth && dominates(hdrID, bid) {
						pNatBlks = append(pNatBlks, bid)
					}
				}
				if f.promoteLoopMemScalars(hdrID, preID, hdrRPO, endRPO, pNatBlks, dominates, memMinBytes) {
					promotedDiamond = true
				}
			}
			if !loopHasCall && (f.blocks[preID].term == irTermJump || f.blocks[preID].term == irTermBranch) && len(f.nodes) < railIRMaxNodes-16 {
				// Bit-exact modular shift distribution in innermost call-free loops:
				//   ((var + inv) << k) -> ((var << k) + (inv << k)_hoisted)  (and sub, k in {1,2,3}).
				hasSubSh := false
				for ri := hdrRPO; ri <= endRPO; ri++ {
					bid := f.rpo[ri]
					if bid != hdrID && f.blocks[bid].isLoopHdr && dominates(hdrID, bid) {
						hasSubSh = true
						break
					}
				}
				if !hasSubSh {
					type shKey struct {
						val uint16
						sh  uint8
					}
					var hoistedSh map[shKey]uint16
					var shiftedAdds map[uint16]bool
					for ri := hdrRPO; ri <= endRPO; ri++ {
						bid := f.rpo[ri]
						if f.blocks[bid].loopDepth < hdr.loopDepth || !dominates(hdrID, bid) {
							continue
						}
						var localSh map[shKey]uint16
						var newNodes []uint16
						b := &f.blocks[bid]
						for ni := 0; ni < len(b.nodes); ni++ {
							nid := b.nodes[ni]
							nd := &f.nodes[nid]
							if nd.dead || nd.op != irI32Shl || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal || len(f.nodes) >= railIRMaxNodes-4 {
								if newNodes != nil {
									newNodes = append(newNodes, nid)
								}
								continue
							}
							kn := &f.nodes[nd.arg1]
							if kn.op != irConstI32 {
								if newNodes != nil {
									newNodes = append(newNodes, nid)
								}
								continue
							}
							sh := uint8(uint32(kn.imm64) & 31)
							if sh < 1 || sh > 3 {
								if newNodes != nil {
									newNodes = append(newNodes, nid)
								}
								continue
							}
							an := &f.nodes[nd.arg0]
							if an.dead || (an.op != irI32Add && an.op != irI32Sub) || an.arg0 == railIRNoVal || an.arg1 == railIRNoVal {
								if newNodes != nil {
									newNodes = append(newNodes, nid)
								}
								continue
							}
							a0, a1 := an.arg0, an.arg1
							n0, n1 := &f.nodes[a0], &f.nodes[a1]
							isConst0 := n0.op == irConstI32
							isConst1 := n1.op == irConstI32
							inv0 := isConst0 || (!n0.op.isConst() && n0.block != hdrID && !dominates(hdrID, n0.block) && dominates(n0.block, preID))
							inv1 := isConst1 || (!n1.op.isConst() && n1.block != hdrID && !dominates(hdrID, n1.block) && dominates(n1.block, preID))
							var invID, varID uint16
							invIsConst := false
							varOnLHS := true
							if inv1 && !inv0 && !n0.op.isConst() {
								invID, varID, invIsConst, varOnLHS = a1, a0, isConst1, true
							} else if inv0 && !inv1 && !n1.op.isConst() {
								invID, varID, invIsConst, varOnLHS = a0, a1, isConst0, false
							} else {
								if newNodes != nil {
									newNodes = append(newNodes, nid)
								}
								continue
							}
							var shInv uint16
							if invIsConst {
								shiftedC := uint32(f.nodes[invID].imm64) << sh
								shInv = uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irConstI32, typ: mtI32, imm64: uint64(shiftedC),
									arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
									block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
								})
								if newNodes == nil {
									newNodes = make([]uint16, 0, len(b.nodes)+4)
									newNodes = append(newNodes, b.nodes[:ni]...)
								}
								newNodes = append(newNodes, shInv)
							} else {
								hk := shKey{val: invID, sh: sh}
								var exists bool
								shInv, exists = hoistedSh[hk]
								if !exists {
									if len(hoistedSh) >= 6 || len(f.nodes) >= railIRMaxNodes-4 {
										if newNodes != nil {
											newNodes = append(newNodes, nid)
										}
										continue
									}
									cID := uint16(len(f.nodes))
									f.nodes = append(f.nodes, irNode{
										op: irConstI32, typ: mtI32, imm64: uint64(sh),
										arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
										block: preID, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
									})
									f.blocks[preID].nodes = append(f.blocks[preID].nodes, cID)
									shInv = uint16(len(f.nodes))
									f.nodes = append(f.nodes, irNode{
										op: irI32Shl, typ: mtI32,
										arg0: invID, arg1: cID, arg2: railIRNoVal,
										block: preID, physReg: regNone, homeSlot: railIRNoSlot,
									})
									f.blocks[preID].nodes = append(f.blocks[preID].nodes, shInv)
									if hoistedSh == nil {
										hoistedSh = make(map[shKey]uint16, 6)
									}
									hoistedSh[hk] = shInv
								}
							}
							lk := shKey{val: varID, sh: sh}
							shVar, hasLocal := localSh[lk]
							if !hasLocal {
								shVar = uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI32Shl, typ: mtI32,
									arg0: varID, arg1: f.nodes[nid].arg1, arg2: railIRNoVal,
									block: bid, physReg: regNone, homeSlot: railIRNoSlot,
								})
								if localSh == nil {
									localSh = make(map[shKey]uint16, 4)
								}
								localSh[lk] = shVar
								if newNodes == nil {
									newNodes = make([]uint16, 0, len(b.nodes)+4)
									newNodes = append(newNodes, b.nodes[:ni]...)
								}
								newNodes = append(newNodes, shVar)
							}
							nd = &f.nodes[nid]
							an = &f.nodes[nd.arg0]
							nd.op = an.op
							if an.op == irI32Add || varOnLHS {
								nd.arg0 = shVar
								nd.arg1 = shInv
							} else {
								nd.arg0 = shInv
								nd.arg1 = shVar
							}
							if nd.op == irI32Add && !invIsConst {
								if shiftedAdds == nil {
									shiftedAdds = make(map[uint16]bool, 6)
								}
								shiftedAdds[nid] = true
							}
							if newNodes != nil {
								newNodes = append(newNodes, nid)
							}
						}
						if newNodes != nil {
							b.nodes = newNodes
						}
					}
					// Chain directly with shift distribution above: reassociate
					// `((var << k) + (inv1 << k)_hoisted) + inv2` -> `(var << k) + ((inv1 << k) + inv2)_hoisted`
					// so 2D array addressing collapses two loop-invariant adds into one.
					if len(shiftedAdds) > 0 && len(f.nodes) < railIRMaxNodes-8 {
						shUseCnt := make(map[uint16]int, len(shiftedAdds))
						noteShUse := func(v uint16) {
							if shiftedAdds[v] {
								shUseCnt[v]++
							}
						}
						for _, bid := range f.rpo {
							b := &f.blocks[bid]
							if b.termCond != railIRNoVal {
								noteShUse(b.termCond)
							}
							for _, pnid := range b.phis {
								if f.nodes[pnid].dead {
									continue
								}
								pd := &f.phis[f.nodes[pnid].arg0]
								for k := uint16(0); k < pd.inCount; k++ {
									noteShUse(f.phiInputs[pd.inStart+uint32(k)].val)
								}
							}
							for _, nid := range b.nodes {
								nd := &f.nodes[nid]
								if nd.dead || nd.op == irPhi {
									continue
								}
								args, nA, extra := f.nodeArgs(nd)
								for k := 0; k < nA; k++ {
									noteShUse(args[k])
								}
								for _, a := range extra {
									noteShUse(a)
								}
							}
						}
						type sumKey2 struct{ a, b uint16 }
						var hoistedSum2 map[sumKey2]uint16
						isOuterInv := func(v uint16) bool {
							if v == railIRNoVal || int(v) >= len(f.nodes) {
								return false
							}
							vn := &f.nodes[v]
							return !vn.dead && !vn.op.isConst() && vn.block != hdrID && !dominates(hdrID, vn.block) && dominates(vn.block, preID)
						}
						for ri := hdrRPO; ri <= endRPO; ri++ {
							bid := f.rpo[ri]
							if f.blocks[bid].loopDepth < hdr.loopDepth || !dominates(hdrID, bid) {
								continue
							}
							for _, nid := range f.blocks[bid].nodes {
								if len(f.nodes) >= railIRMaxNodes-4 {
									break
								}
								nd := &f.nodes[nid]
								if nd.dead || nd.op != irI32Add || nd.sub&irAluNeedOF != 0 || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
									continue
								}
								var innerID, inv2 uint16 = railIRNoVal, railIRNoVal
								if shiftedAdds[nd.arg0] && shUseCnt[nd.arg0] == 1 && isOuterInv(nd.arg1) {
									innerID, inv2 = nd.arg0, nd.arg1
								} else if shiftedAdds[nd.arg1] && shUseCnt[nd.arg1] == 1 && isOuterInv(nd.arg0) {
									innerID, inv2 = nd.arg1, nd.arg0
								} else {
									continue
								}
								inNd := &f.nodes[innerID]
								if inNd.dead || inNd.op != irI32Add || !isOuterInv(inNd.arg1) {
									continue
								}
								varID, inv1 := inNd.arg0, inNd.arg1
								ka, kb := inv1, inv2
								if ka > kb {
									ka, kb = kb, ka
								}
								sk := sumKey2{ka, kb}
								hoistID, ok := hoistedSum2[sk]
								if !ok {
									if len(hoistedSum2) >= 8 {
										continue
									}
									hoistID = uint16(len(f.nodes))
									f.nodes = append(f.nodes, irNode{
										op: irI32Add, typ: mtI32, block: preID,
										arg0: ka, arg1: kb, arg2: railIRNoVal,
										physReg: regNone, homeSlot: railIRNoSlot,
									})
									f.blocks[preID].nodes = append(f.blocks[preID].nodes, hoistID)
									if hoistedSum2 == nil {
										hoistedSum2 = make(map[sumKey2]uint16, 8)
									}
									hoistedSum2[sk] = hoistID
								}
								nd = &f.nodes[nid]
								nd.arg0 = varID
								nd.arg1 = hoistID
								f.nodes[innerID].dead = true
							}
						}
					}
				}
			}
			if !fastTier && f.opFlags&irFlagIntMul != 0 {
				f.reduceLoopMulIVs(hdrID, preID, hdrRPO, endRPO, dominates)
			}
		}
	}
	// Fold guard-mode scaled SIB indexing: Load/Store(base + (idx << s) + disp32)
	// -> [base + idx*scale + disp32] (for both RBX and irMemConstBaseFlag) whenever
	// KnownLZ32(idx) >= s or a dominating unsigned bounds check proves idx < (1 << (32 - s)).
	if guardMode {
		domBoundedBelow := func(bid, idxV uint16, limit uint64) bool {
			cur := bid
			for hops := 0; hops < 3; hops++ {
				cb := &f.blocks[cur]
				if len(cb.preds) != 1 {
					return false
				}
				p := cb.preds[0]
				pb := &f.blocks[p]
				if pb.term == irTermBranch && pb.termCond != railIRNoVal && (pb.succ0 == cur) != (pb.succ1 == cur) {
					taken := pb.succ0 == cur
					cn := &f.nodes[pb.termCond]
					if !cn.dead && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
						var op irOp = cn.op
						var c uint32
						okCmp := false
						if cn.arg0 == idxV && f.nodes[cn.arg1].op == irConstI32 {
							c, okCmp = uint32(f.nodes[cn.arg1].imm64), true
						} else if cn.arg1 == idxV && f.nodes[cn.arg0].op == irConstI32 {
							c, okCmp = uint32(f.nodes[cn.arg0].imm64), true
							switch op {
							case irI32LtU:
								op = irI32GtU
							case irI32LeU:
								op = irI32GeU
							case irI32GtU:
								op = irI32LtU
							case irI32GeU:
								op = irI32LeU
							default:
								okCmp = false
							}
						}
						if okCmp {
							if !taken {
								switch op {
								case irI32LtU:
									op = irI32GeU
								case irI32LeU:
									op = irI32GtU
								case irI32GtU:
									op = irI32LeU
								case irI32GeU:
									op = irI32LtU
								default:
									okCmp = false
								}
							}
							if okCmp {
								if (op == irI32LtU && uint64(c) <= limit) || (op == irI32LeU && uint64(c)+1 <= limit) {
									return true
								}
							}
						}
					}
				}
				cur = p
			}
			return false
		}
		foldedScale := false
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				fl := nd.sub & irMemFlagMask
				if nd.dead || (nd.op != irLoad && nd.op != irStore) || (fl != 0 && fl != irMemConstBaseFlag) || (fl == 0 && nd.imm32 > 0x7FFF_FFFF) {
					continue
				}
				shNd := &f.nodes[nd.arg0]
				if shNd.op == irI32Shl && shNd.arg1 != railIRNoVal && f.nodes[shNd.arg1].op == irConstI32 {
					shift := f.nodes[shNd.arg1].imm64 & 31
					if shift >= 1 && shift <= 3 {
						idxV := shNd.arg0
						if !f.nodes[idxV].op.isConst() && (f.irKnownLZ32(idxV) >= int(shift) || domBoundedBelow(bid, idxV, uint64(1)<<(32-shift))) {
							nd.arg0 = idxV
							nd.sub |= uint8(shift) << irMemScaleShift
							foldedScale = true
						}
					}
				}
			}
		}
		if foldedScale {
			f.runDCE()
		}
	}
	return promotedDiamond, hoistedConstLoad
}

func (f *irFunc) promoteLoopMemScalars(
	hdrID, preID uint16,
	hdrRPO, endRPO int,
	natBlks []uint16,
	dominates func(a, b uint16) bool,
	memMinBytes uint64,
) bool {
	hdr := &f.blocks[hdrID]
	pre := &f.blocks[preID]
	if (pre.term != irTermJump && pre.term != irTermBranch) || hdr.term != irTermBranch || len(hdr.preds) != 2 || len(hdr.phis) > 10 || len(f.nodes) >= railIRMaxNodes-32 {
		return false
	}
	if len(natBlks) >= 3 && len(natBlks) <= 5 {
		if f.promoteDiamondLoopMemScalars(hdrID, preID, hdrRPO, natBlks, dominates) {
			return true
		}
	}
	if len(natBlks) >= 2 && len(natBlks) <= 24 && pre.term == irTermJump {
		if f.promoteLatchLoopMemScalars(hdrID, preID, natBlks, dominates, memMinBytes) {
			return false
		}
	}
	if pre.term != irTermJump {
		return false
	}
	var exitBlk uint16 = railIRNoBlock
	var backPred uint16 = hdrID
	isEmptyBack := func(cid uint16) bool {
		if cid == railIRNoBlock || cid == hdrID {
			return false
		}
		cb := &f.blocks[cid]
		if cb.term != irTermJump || cb.succ0 != hdrID || len(cb.preds) != 1 || cb.preds[0] != hdrID || len(cb.phis) != 0 {
			return false
		}
		for _, nid := range cb.nodes {
			if !f.nodes[nid].dead && !f.nodes[nid].op.isConst() {
				return false
			}
		}
		return true
	}
	if len(natBlks) == 1 {
		if hdr.succ0 == hdrID && hdr.succ1 != hdrID && hdr.succ1 != railIRNoBlock {
			exitBlk = hdr.succ1
		} else if hdr.succ1 == hdrID && hdr.succ0 != hdrID && hdr.succ0 != railIRNoBlock {
			exitBlk = hdr.succ0
		} else {
			return false
		}
	} else if len(natBlks) == 2 {
		if isEmptyBack(hdr.succ0) && hdr.succ1 != hdrID && hdr.succ1 != railIRNoBlock {
			backPred, exitBlk = hdr.succ0, hdr.succ1
		} else if isEmptyBack(hdr.succ1) && hdr.succ0 != hdrID && hdr.succ0 != railIRNoBlock {
			backPred, exitBlk = hdr.succ1, hdr.succ0
		} else {
			return false
		}
	} else {
		return false
	}
	if f.blocks[exitBlk].term == irTermTrap || len(f.blocks[exitBlk].preds) != 1 || f.blocks[exitBlk].preds[0] != hdrID {
		if len(natBlks) == 1 && pre.term == irTermJump {
			f.promoteLatchLoopMemScalars(hdrID, preID, natBlks, dominates, memMinBytes)
		}
		return false
	}

	isInv := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return false
		}
		if f.nodes[v].op.isConst() {
			return true
		}
		defBlk := f.nodes[v].block
		return defBlk != hdrID && dominates(defBlk, preID)
	}
	isFullWordSub := func(sub uint8) bool {
		s := sub &^ irMemFlagMask
		return s == irMemI32 || s == irMemI64 || s == irMemF32 || s == irMemF64
	}
	mayTrapOther := func(nd *irNode) bool {
		if nd.op.isPure() {
			return false
		}
		if nd.arg1 != railIRNoVal && int(nd.arg1) < len(f.nodes) {
			bn := &f.nodes[nd.arg1]
			switch nd.op {
			case irI32DivS:
				if bn.op == irConstI32 && int32(bn.imm64) != 0 && int32(bn.imm64) != -1 {
					return false
				}
			case irI32RemS, irI32DivU, irI32RemU:
				if bn.op == irConstI32 && uint32(bn.imm64) != 0 {
					return false
				}
			case irI64DivS:
				if bn.op == irConstI64 && int64(bn.imm64) != 0 && int64(bn.imm64) != -1 {
					return false
				}
			case irI64RemS, irI64DivU, irI64RemU:
				if bn.op == irConstI64 && bn.imm64 != 0 {
					return false
				}
			}
		}
		return true
	}

	canonMem := func(arg0 uint16, imm32 uint32) (uint16, uint64, bool) {
		if arg0 == railIRNoVal || int(arg0) >= len(f.nodes) {
			return railIRNoVal, 0, false
		}
		base := arg0
		off := uint64(imm32) + 0x10000
		bn := &f.nodes[base]
		if bn.op == irI32Add && bn.arg0 != railIRNoVal && bn.arg1 != railIRNoVal {
			a0, a1 := &f.nodes[bn.arg0], &f.nodes[bn.arg1]
			if a1.op == irConstI32 && !a0.op.isConst() {
				if sc := int32(a1.imm64); sc >= -0x10000 && sc <= 0x10000 {
					base = bn.arg0
					off = uint64(int64(off) + int64(sc))
				}
			} else if a0.op == irConstI32 && !a1.op.isConst() {
				if sc := int32(a0.imm64); sc >= -0x10000 && sc <= 0x10000 {
					base = bn.arg1
					off = uint64(int64(off) + int64(sc))
				}
			}
		} else if bn.op == irI32Sub && bn.arg0 != railIRNoVal && bn.arg1 != railIRNoVal {
			a0, a1 := &f.nodes[bn.arg0], &f.nodes[bn.arg1]
			if a1.op == irConstI32 && !a0.op.isConst() && uint32(a1.imm64) <= 0x10000 {
				base = bn.arg0
				off -= uint64(uint32(a1.imm64))
			}
		}
		if !isInv(base) || f.nodes[base].op.isConst() {
			return railIRNoVal, 0, false
		}
		return base, off, true
	}

	type slotKey struct {
		base uint16
		off  uint64
		sub  uint8
		typ  machineType
	}
	type slotCand struct {
		key       slotKey
		rawArg0   uint16
		rawImm32  uint32
		loads     int
		stores    int
		firstIdx  int
		firstSt   int
	}
	var cands []slotCand
	for idx, nid := range hdr.nodes {
		nd := &f.nodes[nid]
		if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.sub&irMemFlagMask != 0 {
			continue
		}
		if !isFullWordSub(nd.sub) {
			continue
		}
		cBase, cOff, ok := canonMem(nd.arg0, nd.imm32)
		if !ok {
			continue
		}
		typ := nd.typ
		if nd.op == irStore {
			typ = f.nodes[nd.arg1].typ
		}
		k := slotKey{base: cBase, off: cOff, sub: nd.sub, typ: typ}
		found := -1
		for i := range cands {
			if cands[i].key == k {
				found = i
				break
			}
		}
		if found < 0 {
			if len(cands) >= 12 {
				continue
			}
			cands = append(cands, slotCand{key: k, rawArg0: nd.arg0, rawImm32: nd.imm32, firstIdx: idx, firstSt: -1})
			found = len(cands) - 1
		}
		if nd.op == irLoad {
			cands[found].loads++
		} else {
			cands[found].stores++
			if cands[found].firstSt < 0 {
				cands[found].firstSt = idx
			}
		}
	}

	promoted := 0
	var remap map[uint16]uint16
	for _, c := range cands {
		if promoted >= 4 || len(hdr.phis) >= 8 || len(f.nodes) >= railIRMaxNodes-12 {
			break
		}
		if c.stores == 0 || (c.loads == 0 && c.stores < 2) {
			continue
		}
		if !isInv(c.rawArg0) {
			continue
		}
		cSz := uint64(irMemSizeBytes(c.key.sub))
		cStart := c.key.off
		cEnd := cStart + cSz
		cRawEnd := uint64(c.rawImm32) + cSz

		maxCheckedEnd := cRawEnd
		for idx, nid := range hdr.nodes {
			if idx > c.firstSt {
				break
			}
			nd := &f.nodes[nid]
			if !nd.dead && (nd.op == irLoad || nd.op == irStore) && nd.sub&irMemFlagMask == 0 && nd.arg0 == c.rawArg0 {
				if e := uint64(nd.imm32) + uint64(irMemSizeBytes(nd.sub)); e > maxCheckedEnd {
					maxCheckedEnd = e
				}
			}
		}

		ok := true
		for idx, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irLoad || nd.op == irStore {
				if nd.sub&irMemFlagMask != 0 {
					ok = false
					break
				}
				oBase, oStart, cok := canonMem(nd.arg0, nd.imm32)
				if !cok || oBase != c.key.base {
					ok = false
					break
				}
				if oStart == cStart && nd.sub == c.key.sub &&
					((nd.op == irLoad && nd.typ == c.key.typ) || (nd.op == irStore && f.nodes[nd.arg1].typ == c.key.typ)) {
					continue
				}
				oEnd := oStart + uint64(irMemSizeBytes(nd.sub))
				if cEnd > 0x1000_0000 || oEnd > 0x1000_0000 || !(oEnd <= cStart || cEnd <= oStart) {
					ok = false
					break
				}
				if idx < c.firstIdx && nd.op == irStore {
					if nd.arg0 != c.rawArg0 || cRawEnd > uint64(nd.imm32)+uint64(irMemSizeBytes(nd.sub)) {
						ok = false
						break
					}
				}
				if idx > c.firstSt {
					if nd.arg0 != c.rawArg0 || uint64(nd.imm32)+uint64(irMemSizeBytes(nd.sub)) > maxCheckedEnd {
						ok = false
						break
					}
				}
				continue
			}
			if idx < c.firstIdx && mayTrapOther(nd) {
				ok = false
				break
			}
			if idx > c.firstSt && mayTrapOther(nd) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}

		vInit := uint16(railIRNoVal)
		scanBlk := preID
		for hop := 0; hop < 2 && vInit == railIRNoVal; hop++ {
			sb := &f.blocks[scanBlk]
			blocked := false
			for pi := len(sb.nodes) - 1; pi >= 0; pi-- {
				pnd := &f.nodes[sb.nodes[pi]]
				if pnd.dead {
					continue
				}
				if pnd.op == irCall || pnd.op == irCallIndirect || pnd.op == irMemCopy || pnd.op == irMemFill || pnd.op == irMemGrow {
					blocked = true
					break
				}
				if pnd.op != irStore {
					continue
				}
				oBase, oOff, cok := canonMem(pnd.arg0, pnd.imm32)
				if !cok || oBase != c.key.base {
					blocked = true
					break
				}
				if oOff == c.key.off && pnd.sub == c.key.sub && pnd.arg1 != railIRNoVal && f.nodes[pnd.arg1].typ == c.key.typ {
					vInit = pnd.arg1
					break
				}
				oEnd := oOff + uint64(irMemSizeBytes(pnd.sub))
				if cEnd > 0x1000_0000 || oEnd > 0x1000_0000 || !(oEnd <= cStart || cEnd <= oOff) {
					blocked = true
					break
				}
			}
			if blocked || vInit != railIRNoVal || len(sb.preds) != 1 || sb.preds[0] == scanBlk {
				break
			}
			scanBlk = sb.preds[0]
		}
		if vInit == railIRNoVal {
			vInit = uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irLoad, typ: c.key.typ, sub: c.key.sub, arg0: c.rawArg0, arg1: railIRNoVal,
				arg2: railIRNoVal, imm32: c.rawImm32, block: preID, physReg: regNone, homeSlot: railIRNoSlot,
			})
			pre.nodes = append(pre.nodes, vInit)
		}

		vPhi := uint16(len(f.nodes))
		phiIdx := uint16(len(f.phis))
		inStart := uint32(len(f.phiInputs))
		f.phiInputs = append(f.phiInputs,
			irPhiInput{pred: preID, val: vInit},
			irPhiInput{pred: backPred, val: vPhi},
		)
		f.phis = append(f.phis, irPhiDesc{
			valID: vPhi, block: hdrID, inStart: inStart, inCount: 2,
		})
		f.nodes = append(f.nodes, irNode{
			op: irPhi, typ: c.key.typ, block: hdrID, arg0: phiIdx,
			arg1: railIRNoVal, arg2: railIRNoVal, physReg: regNone, homeSlot: railIRNoSlot,
		})
		hdr.phis = append(hdr.phis, vPhi)

		curVal := vPhi
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.sub != c.key.sub {
				continue
			}
			oBase, oOff, cok := canonMem(nd.arg0, nd.imm32)
			if !cok || oBase != c.key.base || oOff != c.key.off {
				continue
			}
			if nd.op == irLoad && nd.typ == c.key.typ {
				nd.dead = true
				if remap == nil {
					remap = make(map[uint16]uint16, 4)
				}
				remap[nid] = curVal
			} else if nd.op == irStore && f.nodes[nd.arg1].typ == c.key.typ {
				nd.dead = true
				val := nd.arg1
				if nv, ok := remap[val]; ok {
					val = nv
				}
				curVal = val
			}
		}
		f.phiInputs[inStart+1].val = curVal

		stExit := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op: irStore, typ: mtNone, sub: c.key.sub, arg0: c.rawArg0, arg1: curVal,
			arg2: railIRNoVal, imm32: c.rawImm32, block: exitBlk, physReg: regNone, homeSlot: railIRNoSlot,
		})
		eb := &f.blocks[exitBlk]
		newEB := make([]uint16, 0, len(eb.nodes)+1)
		newEB = append(newEB, stExit)
		newEB = append(newEB, eb.nodes...)
		eb.nodes = newEB
		promoted++
	}

	if len(remap) == 0 {
		if len(natBlks) == 1 && pre.term == irTermJump {
			f.promoteLatchLoopMemScalars(hdrID, preID, natBlks, dominates, memMinBytes)
		}
		return false
	}
	sub := func(v uint16) uint16 {
		if nv, ok := remap[v]; ok {
			return nv
		}
		return v
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			b.termCond = sub(b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					f.extraArgs[nd.arg0+k] = sub(f.extraArgs[nd.arg0+k])
				}
				if nd.op == irCallIndirect {
					nd.arg2 = sub(nd.arg2)
				}
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
				nd.arg0 = sub(nd.arg0)
				nd.arg1 = sub(nd.arg1)
				nd.arg2 = sub(nd.arg2)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
			case irLoad:
				nd.arg0 = sub(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = sub(nd.arg2)
				}
			case irStore:
				nd.arg0 = sub(nd.arg0)
				nd.arg1 = sub(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = sub(nd.arg2)
				}
			default:
				nd.arg0 = sub(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					nd.arg1 = sub(nd.arg1)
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
			inp.val = sub(inp.val)
		}
	}
	if f.peepholeKnownNonNeg() {
		f.runDCE()
	}
	return false
}

// promoteLatchLoopMemScalars promotes unaliased latch-updated memory scalars
// (e.g. shadow-stack loop counters `[fp + off]` loaded at header and incremented/
// stored in the unique loop latch) into register Phis across multi-block call-free
// loops of up to 24 blocks, hoisting the initial load to preID and sinking the
// final store to the dedicated latch exit block.
func (f *irFunc) promoteLatchLoopMemScalars(
	hdrID, preID uint16,
	natBlks []uint16,
	dominates func(a, b uint16) bool,
	memMinBytes uint64,
) bool {
	hdr := &f.blocks[hdrID]
	if len(hdr.preds) != 2 || len(hdr.phis) > 10 || len(f.nodes) >= railIRMaxNodes-24 {
		return false
	}
	var latchID uint16 = railIRNoBlock
	for _, p := range hdr.preds {
		if p != preID {
			latchID = p
		}
	}
	if latchID == railIRNoBlock {
		return false
	}

	inNat := make(map[uint16]bool, len(natBlks))
	for _, bid := range natBlks {
		inNat[bid] = true
	}
	if !inNat[latchID] {
		return false
	}
	effLatchID := latchID
	{
		lb := &f.blocks[latchID]
		isEmpty := true
		for _, nid := range lb.nodes {
			if !f.nodes[nid].dead && f.nodes[nid].op != irNop {
				isEmpty = false
				break
			}
		}
		if isEmpty && len(lb.preds) == 1 && lb.preds[0] != hdrID && inNat[lb.preds[0]] {
			effLatchID = lb.preds[0]
		}
	}

	unwrapBaseConst := func(v uint16) (uint16, uint32) {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return v, 0
		}
		nd := &f.nodes[v]
		if nd.dead {
			return v, 0
		}
		if nd.op == irConstI32 {
			return railIRNoVal, uint32(nd.imm64)
		}
		if nd.op == irI32Add && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
			if f.nodes[nd.arg1].op == irConstI32 {
				return nd.arg0, uint32(f.nodes[nd.arg1].imm64)
			}
			if f.nodes[nd.arg0].op == irConstI32 {
				return nd.arg1, uint32(f.nodes[nd.arg0].imm64)
			}
		} else if nd.op == irI32Sub && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
			return nd.arg0, -uint32(f.nodes[nd.arg1].imm64)
		}
		return v, 0
	}

	type storeRec struct {
		bid      uint16
		nid      uint16
		base     uint16
		canonOff uint32
		sz       uint32
	}
	var stores []storeRec
	for _, bid := range natBlks {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect, irMemCopy, irMemFill, irMemGrow:
				return false
			case irStore:
				if (nd.sub & irMemFlagMask) != 0 {
					return false
				}
				cb, co := unwrapBaseConst(nd.arg0)
				stores = append(stores, storeRec{
					bid:      bid,
					nid:      nid,
					base:     cb,
					canonOff: co + nd.imm32,
					sz:       uint32(irMemSizeBytes(nd.sub &^ irMemFlagMask)),
				})
			}
		}
	}
	if len(stores) == 0 {
		return false
	}

	promoted := false
	nProm := 0
	var remap map[uint16]uint16
	for si, sr := range stores {
		if nProm >= 4 || len(hdr.phis) >= 12 || len(f.nodes) >= railIRMaxNodes-12 {
			break
		}
		if sr.bid != effLatchID && sr.bid != hdrID {
			continue
		}
		st := &f.nodes[sr.nid]
		stSub := st.sub &^ irMemFlagMask
		var ldTyp machineType
		switch stSub {
		case irMemI32:
			ldTyp = mtI32
		case irMemI64:
			ldTyp = mtI64
		case irMemF32:
			ldTyp = mtF32
		case irMemF64:
			ldTyp = mtF64
		default:
			continue
		}
		if st.arg0 == railIRNoVal || st.arg1 == railIRNoVal {
			continue
		}
		if !f.nodes[st.arg0].op.isConst() && !dominates(f.nodes[st.arg0].block, preID) {
			continue
		}
		disjoint := true
		for oi, or := range stores {
			if oi == si {
				continue
			}
			if or.base == sr.base && (sr.canonOff-or.canonOff) >= or.sz && (or.canonOff-sr.canonOff) >= sr.sz {
				continue
			}
			disjoint = false
			break
		}
		if !disjoint {
			continue
		}
		hasHdrLoad := false
		sawHdrTrap := false
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irLoad && (nd.sub&irMemFlagMask) == 0 {
				cb, co := unwrapBaseConst(nd.arg0)
				if cb == sr.base && co+nd.imm32 == sr.canonOff && (nd.sub&^irMemFlagMask) == stSub {
					if !sawHdrTrap {
						hasHdrLoad = true
					}
					break
				}
			}
			if !nd.op.isPure() {
				sawHdrTrap = true
			}
		}
		constTrapSafe := sr.base == railIRNoVal && uint64(sr.canonOff)+uint64(sr.sz) <= memMinBytes
		preTrapSafe := false
		if !hasHdrLoad && !constTrapSafe {
			stCo := sr.canonOff - st.imm32
			for _, nid := range f.blocks[preID].nodes {
				nd := &f.nodes[nid]
				if nd.dead || (nd.op != irLoad && nd.op != irStore) || (nd.sub&irMemFlagMask) != 0 {
					continue
				}
				if nd.imm32 == st.imm32 && uint32(irMemSizeBytes(nd.sub&^irMemFlagMask)) >= sr.sz {
					cb, co := unwrapBaseConst(nd.arg0)
					if cb == sr.base && co == stCo {
						preTrapSafe = true
						break
					}
				}
			}
		}
		if !hasHdrLoad && !constTrapSafe && !preTrapSafe {
			continue
		}
		// Verify no partial/mismatched-width loads of the same base overlap sr in
		// natBlks. Because sr.nid stays in place (write-through), unknown-base loads
		// after sr.nid still observe the exact updated memory value.
		loadOK := true
		hasAnyLoad := hasHdrLoad
		for _, bid := range natBlks {
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op != irLoad {
					continue
				}
				cb, co := unwrapBaseConst(nd.arg0)
				if cb != sr.base {
					continue
				}
				lOff := co + nd.imm32
				lSz := uint32(irMemSizeBytes(nd.sub &^ irMemFlagMask))
				if (sr.canonOff-lOff) >= lSz && (lOff-sr.canonOff) >= sr.sz {
					continue
				}
				if (nd.sub&irMemFlagMask) != 0 || lOff != sr.canonOff || (nd.sub&^irMemFlagMask) != stSub {
					loadOK = false
					break
				}
				hasAnyLoad = true
			}
			if !loadOK {
				break
			}
		}
		if !loadOK || !hasAnyLoad {
			continue
		}

		nextVal := st.arg1
		initAddr := st.arg0
		initOff := st.imm32
		if sr.base == railIRNoVal && !dominates(f.nodes[initAddr].block, preID) {
			cID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irConstI32, typ: mtI32, imm64: uint64(sr.canonOff),
				arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
				block: preID, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
			})
			f.blocks[preID].nodes = append(f.blocks[preID].nodes, cID)
			initAddr = cID
			initOff = 0
		}
		initID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op: irLoad, typ: ldTyp, sub: stSub,
			arg0: initAddr, arg1: railIRNoVal, arg2: railIRNoVal,
			imm32: initOff, block: preID,
			physReg: regNone, homeSlot: railIRNoSlot,
		})
		f.blocks[preID].nodes = append(f.blocks[preID].nodes, initID)

		phiIdx := uint16(len(f.phis))
		inStart := uint32(len(f.phiInputs))
		f.phiInputs = append(f.phiInputs,
			irPhiInput{pred: preID, val: initID},
			irPhiInput{pred: latchID, val: nextVal},
		)
		phiID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op: irPhi, typ: ldTyp, arg0: phiIdx, arg1: railIRNoVal, arg2: railIRNoVal,
			block: hdrID, physReg: regNone, homeSlot: railIRNoSlot,
		})
		f.phis = append(f.phis, irPhiDesc{
			valID: phiID, block: hdrID, inStart: inStart, inCount: 2,
		})
		hdr.phis = append(hdr.phis, phiID)

		storeInHdr := sr.bid == hdrID
		for _, bid := range natBlks {
			afterStore := storeInHdr && bid != hdrID
			for _, nid := range f.blocks[bid].nodes {
				if bid == sr.bid && nid == sr.nid {
					afterStore = true
					continue
				}
				nd := &f.nodes[nid]
				if nd.dead || nd.op != irLoad || (nd.sub&irMemFlagMask) != 0 {
					continue
				}
				cb, co := unwrapBaseConst(nd.arg0)
				if cb == sr.base && co+nd.imm32 == sr.canonOff && (nd.sub&^irMemFlagMask) == stSub {
					src := phiID
					if afterStore {
						src = nextVal
					}
					nd.op = irCopy
					nd.arg0 = src
					nd.arg1 = railIRNoVal
					nd.arg2 = railIRNoVal
					nd.sub = 0
					nd.imm32 = 0
					if remap == nil {
						remap = make(map[uint16]uint16, 4)
					}
					remap[nid] = src
				}
			}
		}

		// Keep sr.nid in latchID (write-through) so memory stays 100% coherent
		// for any potentially-aliasing loads or early loop exits!
		promoted = true
		nProm++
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
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				b.termCond = sub(b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						f.extraArgs[nd.arg0+k] = sub(f.extraArgs[nd.arg0+k])
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
					nd.arg0 = sub(nd.arg0)
					nd.arg1 = sub(nd.arg1)
					nd.arg2 = sub(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
				case irLoad:
					nd.arg0 = sub(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = sub(nd.arg2)
					}
				case irStore:
					nd.arg0 = sub(nd.arg0)
					nd.arg1 = sub(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = sub(nd.arg2)
					}
				default:
					nd.arg0 = sub(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						nd.arg1 = sub(nd.arg1)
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
				inp.val = sub(inp.val)
			}
		}
		f.peepholeKnownNonNeg()
		f.runDCE()
	}
	return promoted
}

func (f *irFunc) promoteDiamondLoopMemScalars(
	hdrID, preID uint16,
	hdrRPO int,
	natBlks []uint16,
	dominates func(a, b uint16) bool,
) bool {
	hdr := &f.blocks[hdrID]
	pre := &f.blocks[preID]
	if len(natBlks) < 3 || len(natBlks) > 5 || (pre.term != irTermJump && pre.term != irTermBranch) || hdr.term != irTermBranch || len(hdr.preds) != 2 || len(hdr.phis) > 6 || len(f.nodes) >= railIRMaxNodes-64 {
		return false
	}
	if hdr.succ0 == hdrID || hdr.succ1 == hdrID || hdr.succ0 == railIRNoBlock || hdr.succ1 == railIRNoBlock || hdr.succ0 == hdr.succ1 {
		return false
	}
	var arm0ID, arm1ID, latchID uint16 = railIRNoBlock, railIRNoBlock, railIRNoBlock
	isOneArm := func(candArm, candLatch uint16) bool {
		tb := &f.blocks[candArm]
		lb := &f.blocks[candLatch]
		if tb.term != irTermJump || tb.succ0 != candLatch || len(tb.preds) != 1 || tb.preds[0] != hdrID || len(tb.phis) != 0 {
			return false
		}
		if len(lb.preds) != 2 || lb.term != irTermBranch {
			return false
		}
		return (lb.preds[0] == hdrID && lb.preds[1] == candArm) || (lb.preds[1] == hdrID && lb.preds[0] == candArm)
	}
	if isOneArm(hdr.succ0, hdr.succ1) {
		arm0ID, latchID = hdr.succ0, hdr.succ1
	} else if isOneArm(hdr.succ1, hdr.succ0) {
		arm0ID, latchID = hdr.succ1, hdr.succ0
	} else {
		b0, b1 := &f.blocks[hdr.succ0], &f.blocks[hdr.succ1]
		if b0.term == irTermJump && b1.term == irTermJump && b0.succ0 == b1.succ0 &&
			b0.succ0 != railIRNoBlock && b0.succ0 != hdrID && b0.succ0 != hdr.succ0 && b0.succ0 != hdr.succ1 &&
			len(b0.preds) == 1 && b0.preds[0] == hdrID && len(b0.phis) == 0 &&
			len(b1.preds) == 1 && b1.preds[0] == hdrID && len(b1.phis) == 0 {
			lb := &f.blocks[b0.succ0]
			if lb.term == irTermBranch && len(lb.preds) == 2 &&
				((lb.preds[0] == hdr.succ0 && lb.preds[1] == hdr.succ1) || (lb.preds[1] == hdr.succ0 && lb.preds[0] == hdr.succ1)) {
				arm0ID, arm1ID, latchID = hdr.succ0, hdr.succ1, b0.succ0
			}
		}
	}
	if latchID == railIRNoBlock {
		return false
	}
	latch := &f.blocks[latchID]
	var exitBlk uint16 = railIRNoBlock
	var backPred uint16 = latchID
	var backBlk uint16 = railIRNoBlock
	isEmptyBackJump := func(cid uint16) bool {
		if cid == railIRNoBlock || cid == hdrID || cid == arm0ID || cid == arm1ID || cid == latchID {
			return false
		}
		cb := &f.blocks[cid]
		if cb.term != irTermJump || cb.succ0 != hdrID || len(cb.preds) != 1 || cb.preds[0] != latchID || len(cb.phis) != 0 {
			return false
		}
		for _, nid := range cb.nodes {
			if !f.nodes[nid].dead && !f.nodes[nid].op.isConst() {
				return false
			}
		}
		return true
	}
	baseCount := 3
	if arm1ID != railIRNoBlock {
		baseCount = 4
	}
	if len(natBlks) == baseCount {
		if latch.succ0 == hdrID && latch.succ1 != hdrID && latch.succ1 != railIRNoBlock {
			exitBlk = latch.succ1
		} else if latch.succ1 == hdrID && latch.succ0 != hdrID && latch.succ0 != railIRNoBlock {
			exitBlk = latch.succ0
		} else {
			return false
		}
	} else if len(natBlks) == baseCount+1 {
		if isEmptyBackJump(latch.succ0) && latch.succ1 != hdrID && latch.succ1 != railIRNoBlock {
			backBlk, backPred, exitBlk = latch.succ0, latch.succ0, latch.succ1
		} else if isEmptyBackJump(latch.succ1) && latch.succ0 != hdrID && latch.succ0 != railIRNoBlock {
			backBlk, backPred, exitBlk = latch.succ1, latch.succ1, latch.succ0
		} else {
			return false
		}
	} else {
		return false
	}
	for _, bid := range natBlks {
		if bid != hdrID && bid != arm0ID && bid != arm1ID && bid != latchID && bid != backBlk {
			return false
		}
	}
	if !((hdr.preds[0] == preID && hdr.preds[1] == backPred) || (hdr.preds[1] == preID && hdr.preds[0] == backPred)) {
		return false
	}
	if f.blocks[exitBlk].term == irTermTrap || len(f.blocks[exitBlk].preds) != 1 || f.blocks[exitBlk].preds[0] != latchID {
		return false
	}

	isInv := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return false
		}
		if f.nodes[v].op.isConst() {
			return true
		}
		defBlk := f.nodes[v].block
		return defBlk != hdrID && defBlk != arm0ID && defBlk != arm1ID && defBlk != latchID && defBlk != backBlk && dominates(defBlk, preID)
	}
	isFullWordSub := func(sub uint8) bool {
		s := sub &^ irMemFlagMask
		return s == irMemI32 || s == irMemI64 || s == irMemF32 || s == irMemF64
	}
	canonMem := func(arg0 uint16, imm32 uint32) (uint16, uint32, uint64, bool) {
		if arg0 == railIRNoVal || int(arg0) >= len(f.nodes) {
			return railIRNoVal, 0, 0, false
		}
		base := arg0
		var addK uint32
		off := uint64(imm32) + 0x10000
		bn := &f.nodes[base]
		if bn.op == irI32Add && bn.arg0 != railIRNoVal && bn.arg1 != railIRNoVal {
			a0, a1 := &f.nodes[bn.arg0], &f.nodes[bn.arg1]
			if a1.op == irConstI32 && !a0.op.isConst() {
				if sc := int32(a1.imm64); sc >= -0x10000 && sc <= 0x10000 {
					base = bn.arg0
					addK = uint32(sc)
					off = uint64(int64(off) + int64(sc))
				}
			} else if a0.op == irConstI32 && !a1.op.isConst() {
				if sc := int32(a0.imm64); sc >= -0x10000 && sc <= 0x10000 {
					base = bn.arg1
					addK = uint32(sc)
					off = uint64(int64(off) + int64(sc))
				}
			}
		} else if bn.op == irI32Sub && bn.arg0 != railIRNoVal && bn.arg1 != railIRNoVal {
			a0, a1 := &f.nodes[bn.arg0], &f.nodes[bn.arg1]
			if a1.op == irConstI32 && !a0.op.isConst() && uint32(a1.imm64) <= 0x10000 {
				base = bn.arg0
				addK = uint32(-int32(uint32(a1.imm64)))
				off -= uint64(uint32(a1.imm64))
			}
		}
		if !isInv(base) || f.nodes[base].op.isConst() {
			return railIRNoVal, 0, 0, false
		}
		return base, addK, off, true
	}

	type domAddrKey struct {
		base uint16
		addK uint32
	}
	domMaxEnd := make(map[domAddrKey]uint64, 8)
	loRPO := hdrRPO - 8
	if loRPO < 0 {
		loRPO = 0
	}
	for ri := hdrRPO - 1; ri >= loRPO; ri-- {
		bid := f.rpo[ri]
		if !dominates(bid, preID) {
			continue
		}
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.sub&irMemFlagMask != 0 {
				continue
			}
			db, dk, _, ok := canonMem(nd.arg0, nd.imm32)
			if !ok {
				continue
			}
			end := uint64(nd.imm32) + uint64(irMemSizeBytes(nd.sub))
			key := domAddrKey{base: db, addK: dk}
			if end > domMaxEnd[key] {
				domMaxEnd[key] = end
			}
		}
	}
	if len(domMaxEnd) == 0 {
		return false
	}

	loopBlks := make([]uint16, 0, 4)
	loopBlks = append(loopBlks, hdrID, arm0ID)
	if arm1ID != railIRNoBlock {
		loopBlks = append(loopBlks, arm1ID)
	}
	loopBlks = append(loopBlks, latchID)
	type slotKey struct {
		base uint16
		off  uint64
		sub  uint8
		typ  machineType
	}
	type slotCand struct {
		key      slotKey
		addK     uint32
		rawImm32 uint32
		loads    int
		stores   int
	}
	var cands []slotCand
	var commonBase uint16 = railIRNoVal
	for _, bid := range loopBlks {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irLoad || nd.op == irStore {
				if nd.sub&irMemFlagMask != 0 {
					return false
				}
				cBase, cAddK, cOff, ok := canonMem(nd.arg0, nd.imm32)
				if !ok || cOff+uint64(irMemSizeBytes(nd.sub)) > 0x1000_0000 {
					return false
				}
				if commonBase == railIRNoVal {
					commonBase = cBase
				} else if commonBase != cBase {
					return false
				}
				if uint64(nd.imm32)+uint64(irMemSizeBytes(nd.sub)) > domMaxEnd[domAddrKey{base: cBase, addK: cAddK}] {
					return false
				}
				if !isFullWordSub(nd.sub) {
					continue
				}
				typ := nd.typ
				if nd.op == irStore {
					typ = f.nodes[nd.arg1].typ
				}
				k := slotKey{base: cBase, off: cOff, sub: nd.sub, typ: typ}
				found := -1
				for i := range cands {
					if cands[i].key == k {
						found = i
						break
					}
				}
				if found < 0 {
					if len(cands) >= 8 {
						continue
					}
					cands = append(cands, slotCand{key: k, addK: cAddK, rawImm32: nd.imm32})
					found = len(cands) - 1
				}
				if nd.op == irLoad {
					cands[found].loads++
				} else {
					cands[found].stores++
				}
				continue
			}
			if !nd.op.isPure() {
				safeDiv := false
				if nd.arg1 != railIRNoVal && int(nd.arg1) < len(f.nodes) {
					bn := &f.nodes[nd.arg1]
					switch nd.op {
					case irI32DivS:
						safeDiv = bn.op == irConstI32 && int32(bn.imm64) != 0 && int32(bn.imm64) != -1
					case irI32RemS, irI32DivU, irI32RemU:
						safeDiv = bn.op == irConstI32 && uint32(bn.imm64) != 0
					case irI64DivS:
						safeDiv = bn.op == irConstI64 && int64(bn.imm64) != 0 && int64(bn.imm64) != -1
					case irI64RemS, irI64DivU, irI64RemU:
						safeDiv = bn.op == irConstI64 && bn.imm64 != 0
					}
				}
				if !safeDiv {
					return false
				}
			}
		}
	}
	if len(cands) == 0 {
		return false
	}

	promoted := 0
	var remap map[uint16]uint16
	for _, c := range cands {
		if promoted >= 4 || len(hdr.phis) >= 8 || len(f.nodes) >= railIRMaxNodes-16 {
			break
		}
		if c.stores == 0 || (c.loads == 0 && c.stores < 2) {
			continue
		}
		cStart := c.key.off
		cEnd := cStart + uint64(irMemSizeBytes(c.key.sub))
		ok := true
		for _, bid := range loopBlks {
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if nd.dead || (nd.op != irLoad && nd.op != irStore) {
					continue
				}
				_, _, oStart, _ := canonMem(nd.arg0, nd.imm32)
				if oStart == cStart && nd.sub == c.key.sub &&
					((nd.op == irLoad && nd.typ == c.key.typ) || (nd.op == irStore && f.nodes[nd.arg1].typ == c.key.typ)) {
					continue
				}
				oEnd := oStart + uint64(irMemSizeBytes(nd.sub))
				if !(oEnd <= cStart || cEnd <= oStart) {
					ok = false
					break
				}
			}
			if !ok {
				break
			}
		}
		if !ok {
			continue
		}

		addrArg := c.key.base
		if c.addK != 0 {
			cID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irConstI32, typ: mtI32, imm64: uint64(c.addK),
				arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
				block: preID, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
			})
			pre.nodes = append(pre.nodes, cID)
			addID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irI32Add, typ: mtI32, arg0: c.key.base, arg1: cID, arg2: railIRNoVal,
				block: preID, physReg: regNone, homeSlot: railIRNoSlot,
			})
			pre.nodes = append(pre.nodes, addID)
			addrArg = addID
		}

		vInit := uint16(railIRNoVal)
		scanBlk := preID
		for hop := 0; hop < 2 && vInit == railIRNoVal; hop++ {
			sb := &f.blocks[scanBlk]
			blocked := false
			for pi := len(sb.nodes) - 1; pi >= 0; pi-- {
				pnd := &f.nodes[sb.nodes[pi]]
				if pnd.dead {
					continue
				}
				if pnd.op == irCall || pnd.op == irCallIndirect || pnd.op == irMemCopy || pnd.op == irMemFill || pnd.op == irMemGrow {
					blocked = true
					break
				}
				if pnd.op != irStore {
					continue
				}
				oBase, _, oOff, cok := canonMem(pnd.arg0, pnd.imm32)
				if !cok || oBase != c.key.base {
					blocked = true
					break
				}
				if oOff == c.key.off && pnd.sub == c.key.sub && pnd.arg1 != railIRNoVal && f.nodes[pnd.arg1].typ == c.key.typ {
					vInit = pnd.arg1
					break
				}
				oEnd := oOff + uint64(irMemSizeBytes(pnd.sub))
				if cEnd > 0x1000_0000 || oEnd > 0x1000_0000 || !(oEnd <= cStart || cEnd <= oOff) {
					blocked = true
					break
				}
			}
			if blocked || vInit != railIRNoVal || len(sb.preds) != 1 || sb.preds[0] == scanBlk {
				break
			}
			scanBlk = sb.preds[0]
		}
		if vInit == railIRNoVal {
			vInit = uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irLoad, typ: c.key.typ, sub: c.key.sub, arg0: addrArg, arg1: railIRNoVal,
				arg2: railIRNoVal, imm32: c.rawImm32, block: preID, physReg: regNone, homeSlot: railIRNoSlot,
			})
			pre.nodes = append(pre.nodes, vInit)
		}

		vPhi := uint16(len(f.nodes))
		phiIdx := uint16(len(f.phis))
		inStart := uint32(len(f.phiInputs))
		f.phiInputs = append(f.phiInputs,
			irPhiInput{pred: preID, val: vInit},
			irPhiInput{pred: backPred, val: vPhi},
		)
		f.phis = append(f.phis, irPhiDesc{
			valID: vPhi, block: hdrID, inStart: inStart, inCount: 2,
		})
		f.nodes = append(f.nodes, irNode{
			op: irPhi, typ: c.key.typ, block: hdrID, arg0: phiIdx,
			arg1: railIRNoVal, arg2: railIRNoVal, physReg: regNone, homeSlot: railIRNoSlot,
		})
		hdr.phis = append(hdr.phis, vPhi)

		rewriteBlk := func(bid uint16, curVal uint16) uint16 {
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.sub != c.key.sub {
					continue
				}
				oBase, _, oOff, cok := canonMem(nd.arg0, nd.imm32)
				if !cok || oBase != c.key.base || oOff != c.key.off {
					continue
				}
				if nd.op == irLoad && nd.typ == c.key.typ {
					nd.dead = true
					if remap == nil {
						remap = make(map[uint16]uint16, 8)
					}
					remap[nid] = curVal
				} else if nd.op == irStore && f.nodes[nd.arg1].typ == c.key.typ {
					nd.dead = true
					val := nd.arg1
					for {
						nv, ok := remap[val]
						if !ok {
							break
						}
						val = nv
					}
					curVal = val
				}
			}
			return curVal
		}

		curHdr := rewriteBlk(hdrID, vPhi)
		cur0 := rewriteBlk(arm0ID, curHdr)
		cur1 := curHdr
		pred1 := hdrID
		if arm1ID != railIRNoBlock {
			cur1 = rewriteBlk(arm1ID, curHdr)
			pred1 = arm1ID
		}
		curLatch := cur0
		if cur0 != cur1 {
			vLatch := uint16(len(f.nodes))
			lPhiIdx := uint16(len(f.phis))
			lInStart := uint32(len(f.phiInputs))
			f.phiInputs = append(f.phiInputs,
				irPhiInput{pred: arm0ID, val: cur0},
				irPhiInput{pred: pred1, val: cur1},
			)
			f.phis = append(f.phis, irPhiDesc{
				valID: vLatch, block: latchID, inStart: lInStart, inCount: 2,
			})
			f.nodes = append(f.nodes, irNode{
				op: irPhi, typ: c.key.typ, block: latchID, arg0: lPhiIdx,
				arg1: railIRNoVal, arg2: railIRNoVal, physReg: regNone, homeSlot: railIRNoSlot,
			})
			latch.phis = append(latch.phis, vLatch)
			curLatch = vLatch
		}
		curLatch = rewriteBlk(latchID, curLatch)
		f.phiInputs[inStart+1].val = curLatch

		stExit := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op: irStore, typ: mtNone, sub: c.key.sub, arg0: addrArg, arg1: curLatch,
			arg2: railIRNoVal, imm32: c.rawImm32, block: exitBlk, physReg: regNone, homeSlot: railIRNoSlot,
		})
		eb := &f.blocks[exitBlk]
		newEB := make([]uint16, 0, len(eb.nodes)+1)
		newEB = append(newEB, stExit)
		newEB = append(newEB, eb.nodes...)
		eb.nodes = newEB
		promoted++
	}

	if promoted == 0 {
		return false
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
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				b.termCond = sub(b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						f.extraArgs[nd.arg0+k] = sub(f.extraArgs[nd.arg0+k])
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
					nd.arg0 = sub(nd.arg0)
					nd.arg1 = sub(nd.arg1)
					nd.arg2 = sub(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
				case irLoad:
					nd.arg0 = sub(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = sub(nd.arg2)
					}
				case irStore:
					nd.arg0 = sub(nd.arg0)
					nd.arg1 = sub(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = sub(nd.arg2)
					}
				default:
					nd.arg0 = sub(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						nd.arg1 = sub(nd.arg1)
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
				inp.val = sub(inp.val)
			}
		}
	}
	return true
}

func (f *irFunc) reduceLoopMulIVs(
	hdrID, preID uint16,
	hdrRPO, endRPO int,
	dominates func(a, b uint16) bool,
) {
	hdr := &f.blocks[hdrID]
	pre := &f.blocks[preID]
	if pre.term != irTermJump || len(hdr.phis) == 0 || len(hdr.phis) > 10 || len(f.nodes) >= railIRMaxNodes-32 {
		return
	}
	hasInnerLoop := false
	for ri := hdrRPO; ri <= endRPO; ri++ {
		if f.blocks[f.rpo[ri]].loopDepth > hdr.loopDepth {
			hasInnerLoop = true
			break
		}
	}
	if hasInnerLoop && len(hdr.phis) > 6 {
		return
	}
	type ivInfo struct {
		phiID    uint16
		typ      machineType
		initVal  uint16
		backPred uint16
		nextID   uint16
		updBlk   uint16
		step     int64
	}
	var ivs []ivInfo
	for _, p := range hdr.phis {
		pnd := &f.nodes[p]
		if pnd.dead || (pnd.typ != mtI32 && pnd.typ != mtI64) {
			continue
		}
		pd := &f.phis[pnd.arg0]
		if pd.inCount != 2 {
			continue
		}
		ins := f.phiInputs[pd.inStart : pd.inStart+2]
		var initVal, nextID, backPred uint16 = railIRNoVal, railIRNoVal, railIRNoBlock
		if ins[0].pred == preID && ins[1].pred != preID {
			initVal, nextID, backPred = ins[0].val, ins[1].val, ins[1].pred
		} else if ins[1].pred == preID && ins[0].pred != preID {
			initVal, nextID, backPred = ins[1].val, ins[0].val, ins[0].pred
		} else {
			continue
		}
		if nextID == railIRNoVal || int(nextID) >= len(f.nodes) || !dominates(hdrID, backPred) {
			continue
		}
		nnd := &f.nodes[nextID]
		if nnd.dead || (nnd.block != hdrID && nnd.block != backPred) {
			continue
		}
		var step int64
		okStep := false
		if pnd.typ == mtI32 {
			if nnd.op == irI32Add {
				if nnd.arg0 == p && f.nodes[nnd.arg1].op == irConstI32 {
					step, okStep = int64(int32(f.nodes[nnd.arg1].imm64)), true
				} else if nnd.arg1 == p && f.nodes[nnd.arg0].op == irConstI32 {
					step, okStep = int64(int32(f.nodes[nnd.arg0].imm64)), true
				}
			} else if nnd.op == irI32Sub && nnd.arg0 == p && f.nodes[nnd.arg1].op == irConstI32 {
				step, okStep = -int64(int32(f.nodes[nnd.arg1].imm64)), true
			}
		} else {
			if nnd.op == irI64Add {
				if nnd.arg0 == p && f.nodes[nnd.arg1].op == irConstI64 {
					step, okStep = int64(f.nodes[nnd.arg1].imm64), true
				} else if nnd.arg1 == p && f.nodes[nnd.arg0].op == irConstI64 {
					step, okStep = int64(f.nodes[nnd.arg0].imm64), true
				}
			} else if nnd.op == irI64Sub && nnd.arg0 == p && f.nodes[nnd.arg1].op == irConstI64 {
				step, okStep = -int64(f.nodes[nnd.arg1].imm64), true
			}
		}
		if !okStep || step == 0 {
			continue
		}
		ivs = append(ivs, ivInfo{
			phiID: p, typ: pnd.typ, initVal: initVal, backPred: backPred,
			nextID: nextID, updBlk: nnd.block, step: step,
		})
	}
	if len(ivs) == 0 {
		return
	}

	isInv := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return false
		}
		if f.nodes[v].op.isConst() {
			return true
		}
		defBlk := f.nodes[v].block
		return defBlk != hdrID && dominates(defBlk, preID)
	}

	type mulCand struct {
		nid     uint16
		iv      ivInfo
		kVal    uint16
		useNext bool
	}
	maxCands := 3
	if hasInnerLoop {
		maxCands = 2
	}
	var cands []mulCand
	for ri := hdrRPO; ri <= endRPO && len(cands) < maxCands; ri++ {
		bid := f.rpo[ri]
		b := &f.blocks[bid]
		if b.loopDepth < hdr.loopDepth || (hasInnerLoop && b.loopDepth != hdr.loopDepth) || !dominates(hdrID, bid) {
			continue
		}
		for _, nid := range b.nodes {
			if len(cands) >= maxCands {
				break
			}
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irI32Mul && nd.op != irI64Mul) {
				continue
			}
			for _, iv := range ivs {
				if (nd.op == irI32Mul && iv.typ != mtI32) || (nd.op == irI64Mul && iv.typ != mtI64) {
					continue
				}
				var kVal uint16 = railIRNoVal
				useNext := false
				if nd.arg0 == iv.phiID && isInv(nd.arg1) {
					kVal = nd.arg1
				} else if nd.arg1 == iv.phiID && isInv(nd.arg0) {
					kVal = nd.arg0
				} else if nd.arg0 == iv.nextID && isInv(nd.arg1) && dominates(iv.updBlk, bid) {
					kVal = nd.arg1
					useNext = true
				} else if nd.arg1 == iv.nextID && isInv(nd.arg0) && dominates(iv.updBlk, bid) {
					kVal = nd.arg0
					useNext = true
				}
				if kVal == railIRNoVal {
					continue
				}
				if hasInnerLoop && !f.nodes[kVal].op.isConst() {
					continue
				}
				if kNd := &f.nodes[kVal]; kNd.op.isConst() {
					u := kNd.imm64
					if iv.typ == mtI32 {
						u = uint64(uint32(u))
					}
					if u == 0 || (u&(u-1)) == 0 {
						continue
					}
				}
				cands = append(cands, mulCand{nid: nid, iv: iv, kVal: kVal, useNext: useNext})
				break
			}
		}
	}
	if len(cands) == 0 {
		return
	}
	if f.isSIMDCopyLoop(hdrID) || f.isSIMDConstFillLoop(hdrID) || f.isSIMDMapLoop(hdrID) || f.isSIMDReduceDAGLoop(hdrID) {
		return
	}

	remap := make(map[uint16]uint16, len(cands))
	for _, c := range cands {
		if len(f.nodes) >= railIRMaxNodes-8 {
			break
		}
		is64 := c.iv.typ == mtI64
		constOp := irConstI32
		mulOp := irI32Mul
		addOp := irI32Add
		if is64 {
			constOp = irConstI64
			mulOp = irI64Mul
			addOp = irI64Add
		}

		initIsConst := f.nodes[c.iv.initVal].op.isConst()
		initImm := f.nodes[c.iv.initVal].imm64
		kIsConst := f.nodes[c.kVal].op.isConst()
		kImm := f.nodes[c.kVal].imm64
		var initMul uint16
		if initIsConst && kIsConst {
			var prod uint64
			if is64 {
				prod = initImm * kImm
			} else {
				prod = uint64(uint32(initImm) * uint32(kImm))
			}
			initMul = uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: constOp, typ: c.iv.typ, imm64: prod, block: preID,
				physReg: regNone, homeSlot: railIRNoSlot, remat: true,
			})
			pre.nodes = append(pre.nodes, initMul)
		} else {
			initMul = uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: mulOp, typ: c.iv.typ, arg0: c.iv.initVal, arg1: c.kVal, block: preID,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			pre.nodes = append(pre.nodes, initMul)
		}

		var stepMul uint16
		if c.iv.step == 1 {
			stepMul = c.kVal
		} else if kIsConst {
			var sprod uint64
			if is64 {
				sprod = uint64(c.iv.step) * kImm
			} else {
				sprod = uint64(uint32(int32(c.iv.step)) * uint32(kImm))
			}
			stepMul = uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: constOp, typ: c.iv.typ, imm64: sprod, block: preID,
				physReg: regNone, homeSlot: railIRNoSlot, remat: true,
			})
			pre.nodes = append(pre.nodes, stepMul)
		} else {
			stepC := uint16(len(f.nodes))
			var scBits uint64
			if is64 {
				scBits = uint64(c.iv.step)
			} else {
				scBits = uint64(uint32(int32(c.iv.step)))
			}
			f.nodes = append(f.nodes, irNode{
				op: constOp, typ: c.iv.typ, imm64: scBits, block: preID,
				physReg: regNone, homeSlot: railIRNoSlot, remat: true,
			})
			pre.nodes = append(pre.nodes, stepC)
			stepMul = uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: mulOp, typ: c.iv.typ, arg0: stepC, arg1: c.kVal, block: preID,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			pre.nodes = append(pre.nodes, stepMul)
		}

		mPhi := uint16(len(f.nodes))
		mNext := mPhi + 1
		phiIdx := uint16(len(f.phis))
		inStart := uint32(len(f.phiInputs))
		f.phiInputs = append(f.phiInputs,
			irPhiInput{pred: preID, val: initMul},
			irPhiInput{pred: c.iv.backPred, val: mNext},
		)
		f.phis = append(f.phis, irPhiDesc{
			valID: mPhi, block: hdrID, inStart: inStart, inCount: 2,
		})
		f.nodes = append(f.nodes,
			irNode{
				op: irPhi, typ: c.iv.typ, block: hdrID, arg0: phiIdx,
				arg1: railIRNoVal, arg2: railIRNoVal, physReg: regNone, homeSlot: railIRNoSlot,
			},
			irNode{
				op: addOp, typ: c.iv.typ, block: c.iv.updBlk, arg0: mPhi, arg1: stepMul,
				arg2: railIRNoVal, physReg: regNone, homeSlot: railIRNoSlot,
			},
		)
		hdr.phis = append(hdr.phis, mPhi)
		ub := &f.blocks[c.iv.updBlk]
		newUB := make([]uint16, 0, len(ub.nodes)+1)
		inserted := false
		for _, id := range ub.nodes {
			newUB = append(newUB, id)
			if id == c.iv.nextID {
				newUB = append(newUB, mNext)
				inserted = true
			}
		}
		if !inserted {
			newUB = append(newUB, mNext)
		}
		ub.nodes = newUB

		f.nodes[c.nid].dead = true
		rep := mPhi
		if c.useNext {
			rep = mNext
		}
		remap[c.nid] = rep
	}

	if len(remap) == 0 {
		return
	}
	sub := func(v uint16) uint16 {
		if nv, ok := remap[v]; ok {
			return nv
		}
		return v
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			b.termCond = sub(b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					f.extraArgs[nd.arg0+k] = sub(f.extraArgs[nd.arg0+k])
				}
				if nd.op == irCallIndirect {
					nd.arg2 = sub(nd.arg2)
				}
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
				nd.arg0 = sub(nd.arg0)
				nd.arg1 = sub(nd.arg1)
				nd.arg2 = sub(nd.arg2)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
			case irLoad:
				nd.arg0 = sub(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = sub(nd.arg2)
				}
			case irStore:
				nd.arg0 = sub(nd.arg0)
				nd.arg1 = sub(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = sub(nd.arg2)
				}
			default:
				nd.arg0 = sub(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					nd.arg1 = sub(nd.arg1)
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
			inp.val = sub(inp.val)
		}
	}
}

func (f *irFunc) irKnownLZ32(v uint16) int {
	return f.irKnownLZ32Depth(v, 0)
}

func (f *irFunc) irKnownLZ32Depth(v uint16, depth int) int {
	if depth > 4 || v == railIRNoVal || int(v) >= len(f.nodes) {
		return 0
	}
	nd := &f.nodes[v]
	switch nd.op {
	case irCopy:
		return f.irKnownLZ32Depth(nd.arg0, depth+1)
	case irConstI32:
		return bits.LeadingZeros32(uint32(nd.imm64))
	case irI32And:
		if int(nd.arg1) < len(f.nodes) && f.nodes[nd.arg1].op == irConstI32 {
			return bits.LeadingZeros32(uint32(f.nodes[nd.arg1].imm64))
		}
		if int(nd.arg0) < len(f.nodes) && f.nodes[nd.arg0].op == irConstI32 {
			return bits.LeadingZeros32(uint32(f.nodes[nd.arg0].imm64))
		}
		lz0 := f.irKnownLZ32Depth(nd.arg0, depth+1)
		lz1 := f.irKnownLZ32Depth(nd.arg1, depth+1)
		if lz1 > lz0 {
			return lz1
		}
		return lz0
	case irI32ShrU:
		lz0 := f.irKnownLZ32Depth(nd.arg0, depth+1)
		if nd.arg1 != railIRNoVal && int(nd.arg1) < len(f.nodes) && f.nodes[nd.arg1].op == irConstI32 {
			lz := lz0 + int(f.nodes[nd.arg1].imm64&31)
			if lz > 32 {
				return 32
			}
			return lz
		}
		return lz0
	case irI32ShrS:
		if lz0 := f.irKnownLZ32Depth(nd.arg0, depth+1); lz0 >= 1 {
			if nd.arg1 != railIRNoVal && int(nd.arg1) < len(f.nodes) && f.nodes[nd.arg1].op == irConstI32 {
				lz := lz0 + int(f.nodes[nd.arg1].imm64&31)
				if lz > 32 {
					return 32
				}
				return lz
			}
			return lz0
		}
	case irI32Shl:
		if nd.arg1 != railIRNoVal && int(nd.arg1) < len(f.nodes) && f.nodes[nd.arg1].op == irConstI32 {
			sh := int(f.nodes[nd.arg1].imm64 & 31)
			if sh == 0 {
				return f.irKnownLZ32Depth(nd.arg0, depth+1)
			}
			if lz := f.irKnownLZ32Depth(nd.arg0, depth+1); lz > sh {
				return lz - sh
			}
		}
	case irI32Add:
		if depth < 3 && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && int(nd.arg0) < len(f.nodes) && int(nd.arg1) < len(f.nodes) {
			var x uint16
			var c uint32
			ok := false
			if f.nodes[nd.arg1].op == irConstI32 {
				x, c, ok = nd.arg0, uint32(f.nodes[nd.arg1].imm64), true
			} else if f.nodes[nd.arg0].op == irConstI32 {
				x, c, ok = nd.arg1, uint32(f.nodes[nd.arg0].imm64), true
			}
			if ok {
				if lz := f.irKnownLZ32Depth(x, depth+1); lz >= 2 {
					maxX := uint64(0xFFFF_FFFF) >> uint(lz)
					if sum := maxX + uint64(c); sum <= 0xFFFF_FFFF {
						return bits.LeadingZeros32(uint32(sum))
					}
				}
			}
		}
	case irPhi:
		return f.irKnownLZ32CountedPhi(v)
	case irI32Umulh:
		if nd.sub > 0 && nd.sub < 32 {
			return int(nd.sub)
		}
	case irI32DivU:
		if nd.arg1 != railIRNoVal && int(nd.arg1) < len(f.nodes) && f.nodes[nd.arg1].op == irConstI32 {
			if d := uint32(f.nodes[nd.arg1].imm64); d >= 2 {
				return bits.LeadingZeros32(0xFFFF_FFFF / d)
			}
		}
	case irI32DivS:
		if nd.arg1 != railIRNoVal && int(nd.arg1) < len(f.nodes) && f.nodes[nd.arg1].op == irConstI32 {
			if d := int32(f.nodes[nd.arg1].imm64); d >= 1 {
				if lz0 := f.irKnownLZ32Depth(nd.arg0, depth+1); lz0 >= 1 {
					maxX := uint32(0xFFFF_FFFF) >> uint(lz0)
					return bits.LeadingZeros32(maxX / uint32(d))
				}
			}
		}
	case irI32RemU:
		if nd.arg1 != railIRNoVal && int(nd.arg1) < len(f.nodes) && f.nodes[nd.arg1].op == irConstI32 {
			if d := uint32(f.nodes[nd.arg1].imm64); d >= 1 {
				return bits.LeadingZeros32(d - 1)
			}
		}
	case irI32RemS:
		if nd.arg1 != railIRNoVal && int(nd.arg1) < len(f.nodes) && f.nodes[nd.arg1].op == irConstI32 {
			if d := int32(f.nodes[nd.arg1].imm64); d >= 1 {
				if f.irKnownLZ32Depth(nd.arg0, depth+1) >= 1 {
					return bits.LeadingZeros32(uint32(d - 1))
				}
			}
		}
	case irI32Clz, irI32Ctz, irI32Popcnt:
		return 26 // range [0, 32]
	case irI32WrapI64:
		if nd.arg0 != railIRNoVal && int(nd.arg0) < len(f.nodes) {
			sn := &f.nodes[nd.arg0]
			if sn.op == irI64ShrU && sn.arg1 != railIRNoVal && int(sn.arg1) < len(f.nodes) && f.nodes[sn.arg1].op == irConstI64 {
				if sh := int(f.nodes[sn.arg1].imm64 & 63); sh >= 33 {
					return sh - 32
				}
			}
		}
	case irLoad:
		switch nd.sub &^ irMemFlagMask {
		case irMemI8U:
			return 24
		case irMemI16U:
			return 16
		}
	default:
		if nd.op.isCompare() {
			return 31
		}
	}
	return 0
}

// irKnownLZ32CountedPhi derives a conservative leading-zero lower bound for a
// counted loop induction variable Phi in a 2-predecessor loop header.
func (f *irFunc) irKnownLZ32CountedPhi(phiID uint16) int {
	nd := &f.nodes[phiID]
	if nd.op != irPhi || nd.typ != mtI32 || int(nd.arg0) >= len(f.phis) {
		return 0
	}
	pd := &f.phis[nd.arg0]
	if pd.inCount != 2 || int(pd.block) >= len(f.blocks) {
		return 0
	}
	hdrID := pd.block
	hdr := &f.blocks[hdrID]
	if !hdr.isLoopHdr {
		return 0
	}
	in0 := f.phiInputs[pd.inStart]
	in1 := f.phiInputs[pd.inStart+1]
	var extV, backV, backPred uint16
	var step uint32
	matchStep := func(v uint16) (uint32, bool) {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return 0, false
		}
		sn := &f.nodes[v]
		if sn.op != irI32Add || sn.arg0 == railIRNoVal || sn.arg1 == railIRNoVal {
			return 0, false
		}
		if sn.arg0 == phiID && f.nodes[sn.arg1].op == irConstI32 {
			st := int32(f.nodes[sn.arg1].imm64)
			if st > 0 && st <= 0x10000 {
				return uint32(st), true
			}
		} else if sn.arg1 == phiID && f.nodes[sn.arg0].op == irConstI32 {
			st := int32(f.nodes[sn.arg0].imm64)
			if st > 0 && st <= 0x10000 {
				return uint32(st), true
			}
		}
		return 0, false
	}
	if st, ok := matchStep(in1.val); ok {
		extV, backPred, backV, step = in0.val, in1.pred, in1.val, st
	} else if st, ok := matchStep(in0.val); ok {
		extV, backPred, backV, step = in1.val, in0.pred, in0.val, st
	} else {
		return 0
	}
	if extV == railIRNoVal || int(extV) >= len(f.nodes) || f.nodes[extV].op != irConstI32 {
		return 0
	}
	initC := uint32(f.nodes[extV].imm64)
	if initC >= 0x8000_0000 {
		return 0
	}
	if int(backPred) >= len(f.blocks) {
		return 0
	}
	backBlk := &f.blocks[backPred]
	if backBlk.term == irTermBranch && backBlk.termCond != railIRNoVal && int(backBlk.termCond) < len(f.nodes) &&
		(backBlk.succ0 == hdrID || backBlk.succ1 == hdrID) {
		stayTrue := backBlk.succ0 == hdrID
		cnd := &f.nodes[backBlk.termCond]
		op := cnd.op
		var lhs, rhs uint16
		if cnd.arg0 == backV || cnd.arg0 == phiID {
			lhs, rhs = cnd.arg0, cnd.arg1
		} else if cnd.arg1 == backV || cnd.arg1 == phiID {
			lhs, rhs = cnd.arg1, cnd.arg0
			switch op {
			case irI32LtS:
				op = irI32GtS
			case irI32LeS:
				op = irI32GeS
			case irI32GtS:
				op = irI32LtS
			case irI32GeS:
				op = irI32LeS
			case irI32LtU:
				op = irI32GtU
			case irI32LeU:
				op = irI32GeU
			case irI32GtU:
				op = irI32LtU
			case irI32GeU:
				op = irI32LeU
			}
		}
		if lhs == backV && rhs != railIRNoVal && int(rhs) < len(f.nodes) {
			if !stayTrue {
				switch op {
				case irI32LtS:
					op = irI32GeS
				case irI32LeS:
					op = irI32GtS
				case irI32GtS:
					op = irI32LeS
				case irI32GeS:
					op = irI32LtS
				case irI32LtU:
					op = irI32GeU
				case irI32LeU:
					op = irI32GtU
				case irI32GtU:
					op = irI32LeU
				case irI32GeU:
					op = irI32LtU
				case irI32Eq:
					op = irI32Ne
				case irI32Ne:
					op = irI32Eq
				default:
					op = irNop
				}
			}
			if f.nodes[rhs].op == irConstI32 {
				limC := uint32(f.nodes[rhs].imm64)
				switch op {
				case irI32LtS:
					if int32(limC) > 0 && uint64(initC)+uint64(step) <= 0x7FFF_FFFF && uint64(limC)+uint64(step) <= 0x7FFF_FFFF {
						maxV := initC
						if limC-1 > maxV {
							maxV = limC - 1
						}
						return bits.LeadingZeros32(maxV)
					}
				case irI32LeS:
					if int32(limC) >= 0 && uint64(initC)+uint64(step) <= 0x7FFF_FFFF && uint64(limC)+uint64(step) <= 0x7FFF_FFFF {
						maxV := initC
						if limC > maxV {
							maxV = limC
						}
						return bits.LeadingZeros32(maxV)
					}
				case irI32LtU:
					if limC > 0 {
						maxV := initC
						if limC-1 > maxV {
							maxV = limC - 1
						}
						return bits.LeadingZeros32(maxV)
					}
				case irI32LeU:
					maxV := initC
					if limC > maxV {
						maxV = limC
					}
					return bits.LeadingZeros32(maxV)
				case irI32Ne:
					if limC > initC && (limC-initC)%step == 0 {
						return bits.LeadingZeros32(limC - step)
					}
				}
			} else if op == irI32LtU && f.irKnownLZ32Depth(rhs, 2) >= 1 {
				return 1
			}
		}
	}
	// Check top-tested header branch (hdrID -> body / exit) comparing phiID against a constant.
	if hdr.term == irTermBranch && hdr.termCond != railIRNoVal && int(hdr.termCond) < len(f.nodes) &&
		hdr.succ0 != railIRNoBlock && hdr.succ1 != railIRNoBlock &&
		int(hdr.succ0) < len(f.blocks) && int(hdr.succ1) < len(f.blocks) {
		s0In := f.blocks[hdr.succ0].loopDepth >= hdr.loopDepth
		s1In := f.blocks[hdr.succ1].loopDepth >= hdr.loopDepth
		if s0In != s1In {
			stayTrue := s0In
			cnd := &f.nodes[hdr.termCond]
			op := cnd.op
			var lhs, rhs uint16
			if cnd.arg0 == phiID {
				lhs, rhs = cnd.arg0, cnd.arg1
			} else if cnd.arg1 == phiID {
				lhs, rhs = cnd.arg1, cnd.arg0
				switch op {
				case irI32LtS:
					op = irI32GtS
				case irI32LeS:
					op = irI32GeS
				case irI32GtS:
					op = irI32LtS
				case irI32GeS:
					op = irI32LeS
				case irI32LtU:
					op = irI32GtU
				case irI32LeU:
					op = irI32GeU
				case irI32GtU:
					op = irI32LtU
				case irI32GeU:
					op = irI32LeU
				}
			}
			if lhs == phiID && rhs != railIRNoVal && int(rhs) < len(f.nodes) && f.nodes[rhs].op == irConstI32 {
				if !stayTrue {
					switch op {
					case irI32LtS:
						op = irI32GeS
					case irI32LeS:
						op = irI32GtS
					case irI32GtS:
						op = irI32LeS
					case irI32GeS:
						op = irI32LtS
					case irI32LtU:
						op = irI32GeU
					case irI32LeU:
						op = irI32GtU
					case irI32GtU:
						op = irI32LeU
					case irI32GeU:
						op = irI32LtU
					case irI32Eq:
						op = irI32Ne
					case irI32Ne:
						op = irI32Eq
					default:
						op = irNop
					}
				}
				limC := uint32(f.nodes[rhs].imm64)
				switch op {
				case irI32LtS:
					if int32(limC) > 0 && uint64(limC)+uint64(step)-1 <= 0x7FFF_FFFF {
						maxV := initC
						if limC+step-1 > maxV {
							maxV = limC + step - 1
						}
						return bits.LeadingZeros32(maxV)
					}
				case irI32LeS:
					if int32(limC) >= 0 && uint64(limC)+uint64(step) <= 0x7FFF_FFFF {
						maxV := initC
						if limC+step > maxV {
							maxV = limC + step
						}
						return bits.LeadingZeros32(maxV)
					}
				case irI32LtU:
					if limC > 0 && uint64(limC)+uint64(step)-1 <= 0xFFFF_FFFF {
						maxV := initC
						if limC+step-1 > maxV {
							maxV = limC + step - 1
						}
						return bits.LeadingZeros32(maxV)
					}
				case irI32LeU:
					if uint64(limC)+uint64(step) <= 0xFFFF_FFFF {
						maxV := initC
						if limC+step > maxV {
							maxV = limC + step
						}
						return bits.LeadingZeros32(maxV)
					}
				case irI32Ne:
					if limC >= initC && (limC-initC)%step == 0 {
						return bits.LeadingZeros32(limC)
					}
				}
			}
		}
	}
	return 0
}

// irOutUseIndex maps each non-constant SSA node v -> blocks bid != f.nodes[v].block
// that reference v (in b.termCond, b.nodes, or b.phis). Built in O(N) on tmpArena.
type irOutUseExtra struct {
	bid  uint16
	next int32
}

type irOutUseIndex struct {
	f          *irFunc
	origNodes  int
	off        []uint32
	blks       []uint16
	extraHead  []int32
	extraNodes []irOutUseExtra
}

func (f *irFunc) forEachNodeUse(nd *irNode, visit func(uint16)) {
	switch nd.op {
	case irCall:
		for k := uint16(0); k < nd.arg1; k++ {
			visit(f.extraArgs[nd.arg0+k])
		}
	case irCallIndirect:
		for k := uint16(0); k < nd.arg1; k++ {
			visit(f.extraArgs[nd.arg0+k])
		}
		visit(nd.arg2)
	default:
		args, n, extra := f.nodeArgs(nd)
		if extra != nil {
			for _, v := range extra {
				visit(v)
			}
		} else {
			for i := 0; i < n; i++ {
				visit(args[i])
			}
		}
	}
}

func (f *irFunc) buildOutUseIndex() irOutUseIndex {
	origN := len(f.nodes)
	off := irArenaMake[uint32](f.tmpArena, origN+1)
	lastBlk := irArenaMakeNoZero[uint16](f.tmpArena, origN)
	for i := range lastBlk {
		lastBlk[i] = railIRNoBlock
	}
	countUse := func(v, bid uint16) {
		if v == railIRNoVal || int(v) >= origN {
			return
		}
		nd := &f.nodes[v]
		if nd.op.isConst() || nd.block == bid {
			return
		}
		if lastBlk[v] != bid {
			lastBlk[v] = bid
			off[v+1]++
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			countUse(b.termCond, bid)
		}
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				countUse(f.phiInputs[p.inStart+uint32(k)].val, bid)
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			f.forEachNodeUse(nd, func(v uint16) { countUse(v, bid) })
		}
	}
	for i := 1; i <= origN; i++ {
		off[i] += off[i-1]
	}
	total := off[origN]
	blks := irArenaMakeNoZero[uint16](f.tmpArena, int(total))
	cur := irArenaMakeNoZero[uint32](f.tmpArena, origN)
	copy(cur, off[:origN])
	for i := range lastBlk {
		lastBlk[i] = railIRNoBlock
	}
	fillUse := func(v, bid uint16) {
		if v == railIRNoVal || int(v) >= origN {
			return
		}
		nd := &f.nodes[v]
		if nd.op.isConst() || nd.block == bid {
			return
		}
		if lastBlk[v] != bid {
			lastBlk[v] = bid
			blks[cur[v]] = bid
			cur[v]++
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			fillUse(b.termCond, bid)
		}
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				fillUse(f.phiInputs[p.inStart+uint32(k)].val, bid)
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			f.forEachNodeUse(nd, func(v uint16) { fillUse(v, bid) })
		}
	}
	return irOutUseIndex{f: f, origNodes: origN, off: off, blks: blks}
}

func (idx *irOutUseIndex) addExtra(v, bid uint16) {
	if v == railIRNoVal || idx.f == nil {
		return
	}
	vi := int(v)
	if vi >= len(idx.extraHead) {
		newLen := max(len(idx.f.nodes)+256, vi+64)
		if newLen > railIRMaxNodes {
			newLen = railIRMaxNodes
		}
		nh := irArenaMakeNoZero[int32](idx.f.arena, newLen)
		copy(nh, idx.extraHead)
		for i := len(idx.extraHead); i < newLen; i++ {
			nh[i] = -1
		}
		idx.extraHead = nh
		if idx.extraNodes == nil {
			idx.extraNodes = irArenaCap[irOutUseExtra](idx.f.arena, 256)
		}
	}
	h := idx.extraHead[vi]
	if h >= 0 && idx.extraNodes[h].bid == bid {
		return
	}
	if len(idx.extraNodes) == cap(idx.extraNodes) {
		nn := irArenaCap[irOutUseExtra](idx.f.arena, max(256, cap(idx.extraNodes)*2))
		nn = append(nn, idx.extraNodes...)
		idx.extraNodes = nn
	}
	ni := int32(len(idx.extraNodes))
	idx.extraNodes = append(idx.extraNodes, irOutUseExtra{bid: bid, next: h})
	idx.extraHead[vi] = ni
}

func (idx *irOutUseIndex) recordBlockUses(f *irFunc, bid uint16) {
	b := &f.blocks[bid]
	rec := func(v uint16) {
		if v == railIRNoVal || int(v) >= len(f.nodes) {
			return
		}
		nd := &f.nodes[v]
		if nd.op.isConst() || nd.block == bid {
			return
		}
		idx.addExtra(v, bid)
	}
	if b.termCond != railIRNoVal {
		rec(b.termCond)
	}
	for _, pnid := range b.phis {
		if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
			continue
		}
		p := &f.phis[f.nodes[pnid].arg0]
		for k := uint16(0); k < p.inCount; k++ {
			rec(f.phiInputs[p.inStart+uint32(k)].val)
		}
	}
	for _, nid := range b.nodes {
		nd := &f.nodes[nid]
		if nd.dead || nd.op.isConst() {
			continue
		}
		f.forEachNodeUse(nd, rec)
	}
}

func (idx *irOutUseIndex) forEachUseBlock(v uint16, fn func(uint16)) {
	if int(v) < idx.origNodes {
		s, e := idx.off[v], idx.off[v+1]
		for i := s; i < e; i++ {
			fn(idx.blks[i])
		}
	}
	if int(v) < len(idx.extraHead) {
		for e := idx.extraHead[v]; e >= 0; e = idx.extraNodes[e].next {
			fn(idx.extraNodes[e].bid)
		}
	}
}

// buildDomEuler computes the Cooper-Harvey-Kennedy dominator tree and Euler
// tour timestamps on f.tmpArena so dominates(a, b) is O(1).
func (f *irFunc) buildDomEuler(rpoIdx []int) (domIn, domOut []int32) {
	nBlocks := len(f.blocks)
	if cap(f.raIdom) < nBlocks {
		f.raIdom = irArenaMakeNoZero[int](f.arena, nBlocks)
	} else {
		f.raIdom = f.raIdom[:nBlocks]
	}
	idom := f.raIdom
	for i := range idom {
		idom[i] = -1
	}
	domIn = irArenaMake[int32](f.tmpArena, nBlocks)
	domOut = irArenaMake[int32](f.tmpArena, nBlocks)
	if len(f.rpo) == 0 {
		return domIn, domOut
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
				if int(p) < nBlocks && rpoIdx[p] >= 0 && idom[p] >= 0 {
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
	}
	root := int(f.rpo[0])
	for _, bid := range f.rpo[1:] {
		b := int(bid)
		p := idom[b]
		if p >= 0 && p != b {
			domNext[b] = domHead[p]
			domHead[p] = int32(b)
		}
	}
	stk := irArenaCap[int32](f.tmpArena, max(64, nBlocks*2))
	stk = append(stk, int32(root))
	var timer int32
	for len(stk) > 0 {
		u := stk[len(stk)-1]
		stk = stk[:len(stk)-1]
		if u < 0 {
			domOut[^u] = timer
			continue
		}
		timer++
		domIn[u] = timer
		stk = append(stk, ^u)
		for ch := domHead[u]; ch >= 0; ch = domNext[ch] {
			stk = append(stk, ch)
		}
	}
	return domIn, domOut
}

// splitCallFreeLoopExits inserts an irCopy at the unique exit block of any
// call-free loop (in a function that has calls elsewhere) for loop-defined
// values that are used outside the loop. This breaks their live ranges at the
// loop exit so they stay in caller-saved registers inside the hot loop instead
// of being forced into the small callee-saved pool or spilled!
func (f *irFunc) splitCallFreeLoopExits() {
	if !f.hasAnyCall {
		return
	}
	nBlocks := len(f.blocks)
	if cap(f.raRPOIdx) < nBlocks {
		f.raRPOIdx = irArenaMakeNoZero[int](f.arena, nBlocks)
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
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	domIn, domOut := f.buildDomEuler(rpoIdx)
	dominates := func(a, b uint16) bool {
		ia := domIn[a]
		return ia != 0 && ia <= domIn[b] && domOut[b] <= domOut[a]
	}
	var outUses irOutUseIndex
	outUsesBuilt := false
	useBlkEpoch := irArenaMake[uint32](f.tmpArena, nBlocks)
	var curUseEp uint32
	candBlks := irArenaCap[uint16](f.tmpArena, 32)
	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr {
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
		inLoop := func(bid uint16) bool {
			pr := rpoIdx[bid]
			return pr >= hdrRPO && pr <= endRPO && dominates(hdrID, bid)
		}
		// Check if loop body is call-free and find its unique exit block.
		hasCall := false
		var exitBlk uint16 = railIRNoBlock
		multiExit := false
		checkSucc := func(s uint16) {
			if s == railIRNoBlock || rpoIdx[s] < 0 {
				return
			}
			if !inLoop(s) {
				if rpoIdx[s] < hdrRPO {
					multiExit = true
				} else if exitBlk == railIRNoBlock {
					exitBlk = s
				} else if exitBlk != s {
					multiExit = true
				}
			}
		}
		for ri := hdrRPO; ri <= endRPO; ri++ {
			bid := f.rpo[ri]
			if !dominates(hdrID, bid) {
				continue
			}
			b := &f.blocks[bid]
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if !nd.dead && (nd.op == irCall || nd.op == irCallIndirect) {
					hasCall = true
					break
				}
			}
			if hasCall {
				break
			}
			switch b.term {
			case irTermJump:
				checkSucc(b.succ0)
			case irTermBranch:
				checkSucc(b.succ0)
				checkSucc(b.succ1)
			case irTermBrTable:
				checkSucc(b.succ0)
				for k := uint32(0); k < b.tableCount; k++ {
					checkSucc(f.tableTargets[b.tableStart+k])
				}
			}
		}
		if hasCall || multiExit || exitBlk == railIRNoBlock {
			continue
		}
		// Verify exitBlk's predecessors are ALL inside inLoop so exitBlk dominates all post-loop uses!
		eb := &f.blocks[exitBlk]
		allFromLoop := true
		for _, p := range eb.preds {
			if rpoIdx[p] >= 0 && !inLoop(p) {
				allFromLoop = false
				break
			}
		}
		if !allFromLoop {
			continue
		}
		if !outUsesBuilt {
			outUses = f.buildOutUseIndex()
			outUsesBuilt = true
		}
		// Part A: If the call-free loop has a unique dominating preheader `preID`,
		// split any loop-invariant value (defined in entry/preheader) used >= 2 times
		// inside the loop into a preheader irCopy, so it gets a caller-saved reg
		// inside the loop even if its outer live range crosses a call!
		var preID uint16 = railIRNoBlock
		preCount := 0
		for _, p := range hdr.preds {
			if rpoIdx[p] >= 0 && !inLoop(p) {
				preID = p
				preCount++
			}
		}
		if preCount == 1 && preID != railIRNoBlock && rpoIdx[preID] < hdrRPO && f.blocks[preID].term == irTermJump {
			inLoopUses := make(map[uint16]int)
			countInv := func(v uint16) {
				if v == railIRNoVal || int(v) >= len(f.nodes) {
					return
				}
				nd := &f.nodes[v]
				if nd.dead || (nd.op.isConst() && nd.remat) || !nd.op.hasResult() {
					return
				}
				if nd.block == 0 || nd.block == preID {
					inLoopUses[v]++
				}
			}
			for ri := hdrRPO; ri <= endRPO; ri++ {
				bid := f.rpo[ri]
				if !dominates(hdrID, bid) {
					continue
				}
				b := &f.blocks[bid]
				if b.termCond != railIRNoVal {
					countInv(b.termCond)
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead || nd.op.isConst() {
						continue
					}
					switch nd.op {
					case irCall, irCallIndirect:
						for i := uint16(0); i < nd.arg1; i++ {
							countInv(f.extraArgs[nd.arg0+i])
						}
						if nd.op == irCallIndirect {
							countInv(nd.arg2)
						}
					case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
						countInv(nd.arg0)
						countInv(nd.arg1)
						countInv(nd.arg2)
					case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
					default:
						countInv(nd.arg0)
						if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irLoad && nd.op != irGlobalSet && nd.op != irSpillGap {
							countInv(nd.arg1)
						}
						if (nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0 {
							countInv(nd.arg2)
						}
					}
				}
			}
			invOrder := make([]uint16, 0, len(inLoopUses))
			for v, cnt := range inLoopUses {
				if cnt >= 2 {
					invOrder = append(invOrder, v)
				}
			}
			slices.Sort(invOrder)
			invCopy := make(map[uint16]uint16, len(invOrder))
			for _, v := range invOrder {
				if len(f.nodes) < railIRMaxNodes-1 {
					cid := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irCopy, typ: f.nodes[v].typ, arg0: v, arg1: railIRNoVal,
						block: preID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					f.blocks[preID].nodes = append(f.blocks[preID].nodes, cid)
					invCopy[v] = cid
					outUses.addExtra(v, preID)
				}
			}
			if len(invCopy) > 0 {
				for ri := hdrRPO; ri <= endRPO; ri++ {
					bid := f.rpo[ri]
					if !dominates(hdrID, bid) {
						continue
					}
					remapInv := func(v *uint16) {
						if c, ok := invCopy[*v]; ok {
							*v = c
							outUses.addExtra(c, bid)
						}
					}
					b := &f.blocks[bid]
					if b.termCond != railIRNoVal {
						remapInv(&b.termCond)
					}
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if nd.dead || nd.op.isConst() {
							continue
						}
						switch nd.op {
						case irCall, irCallIndirect:
							for i := uint16(0); i < nd.arg1; i++ {
								remapInv(&f.extraArgs[nd.arg0+i])
							}
							if nd.op == irCallIndirect {
								remapInv(&nd.arg2)
							}
						case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
							remapInv(&nd.arg0)
							remapInv(&nd.arg1)
							remapInv(&nd.arg2)
						case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
						default:
							remapInv(&nd.arg0)
							if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irLoad && nd.op != irGlobalSet && nd.op != irSpillGap {
								remapInv(&nd.arg1)
							}
							if (nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0 {
								remapInv(&nd.arg2)
							}
						}
					}
				}
			}
		}

		// Part B: Collect loop-header Phis and loop-body defs that are used outside inLoop,
		// scanning only outside blocks that reference a def inside inLoop (O(loopSize + uses)).
		curUseEp++
		candBlks = candBlks[:0]
		addCandFrom := func(v uint16) {
			nd := &f.nodes[v]
			if nd.dead || nd.op.isConst() || !nd.op.hasResult() {
				return
			}
			outUses.forEachUseBlock(v, func(bid uint16) {
				if !inLoop(bid) && useBlkEpoch[bid] != curUseEp {
					useBlkEpoch[bid] = curUseEp
					candBlks = append(candBlks, bid)
				}
			})
		}
		for ri := hdrRPO; ri <= endRPO; ri++ {
			bid := f.rpo[ri]
			if !dominates(hdrID, bid) {
				continue
			}
			b := &f.blocks[bid]
			for _, pnid := range b.phis {
				addCandFrom(pnid)
			}
			for _, nid := range b.nodes {
				addCandFrom(nid)
			}
		}
		if len(candBlks) == 0 {
			continue
		}
		if len(candBlks) > 1 {
			slices.SortFunc(candBlks, func(a, b uint16) int {
				return cmp.Compare(rpoIdx[a], rpoIdx[b])
			})
		}
		inLoopDef := make(map[uint16]uint16) // oldVal -> newCopyVal
		needCopy := make([]uint16, 0, 16)
		markOutsideUse := func(v uint16) {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return
			}
			nd := &f.nodes[v]
			if nd.dead || nd.op.isConst() || !nd.op.hasResult() {
				return
			}
			if inLoop(nd.block) {
				if _, ok := inLoopDef[v]; !ok {
					inLoopDef[v] = railIRNoVal
					needCopy = append(needCopy, v)
				}
			}
		}
		for _, bid := range candBlks {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				markOutsideUse(b.termCond)
			}
			for _, nid := range b.phis {
				if f.nodes[nid].dead {
					continue
				}
				p := &f.phis[f.nodes[nid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					inp := f.phiInputs[p.inStart+uint32(i)]
					if inp.pred != railIRNoBlock && rpoIdx[inp.pred] >= 0 && !inLoop(inp.pred) {
						markOutsideUse(inp.val)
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
						markOutsideUse(f.extraArgs[nd.arg0+i])
					}
					if nd.op == irCallIndirect {
						markOutsideUse(nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
					markOutsideUse(nd.arg0)
					markOutsideUse(nd.arg1)
					markOutsideUse(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
				default:
					markOutsideUse(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irLoad && nd.op != irGlobalSet && nd.op != irSpillGap {
						markOutsideUse(nd.arg1)
					}
					if (nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0 {
						markOutsideUse(nd.arg2)
					}
				}
			}
		}
		if len(needCopy) == 0 || len(f.nodes)+len(needCopy) >= railIRMaxNodes {
			continue
		}
		// Insert irCopy nodes at the beginning of exitBlk.nodes.
		copies := make([]uint16, 0, len(needCopy))
		for _, v := range needCopy {
			cid := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irCopy, typ: f.nodes[v].typ, arg0: v, arg1: railIRNoVal,
				block: exitBlk, physReg: regNone, homeSlot: railIRNoSlot,
			})
			inLoopDef[v] = cid
			copies = append(copies, cid)
			outUses.addExtra(v, exitBlk)
		}
		eb.nodes = append(copies, eb.nodes...)
		// Rewrite all outside uses of v to inLoopDef[v].
		for _, bid := range candBlks {
			remap := func(v *uint16) {
				if c, ok := inLoopDef[*v]; ok && c != railIRNoVal {
					*v = c
					outUses.addExtra(c, bid)
				}
			}
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				remap(&b.termCond)
			}
			for _, nid := range b.phis {
				if f.nodes[nid].dead {
					continue
				}
				p := &f.phis[f.nodes[nid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					inp := &f.phiInputs[p.inStart+uint32(i)]
					if inp.pred != railIRNoBlock && rpoIdx[inp.pred] >= 0 && !inLoop(inp.pred) {
						remap(&inp.val)
					}
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() || (bid == exitBlk && nd.op == irCopy && inLoopDef[nd.arg0] == nid) {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for i := uint16(0); i < nd.arg1; i++ {
						remap(&f.extraArgs[nd.arg0+i])
					}
					if nd.op == irCallIndirect {
						remap(&nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
					remap(&nd.arg0)
					remap(&nd.arg1)
					remap(&nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
				default:
					remap(&nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irLoad && nd.op != irGlobalSet && nd.op != irSpillGap {
						remap(&nd.arg1)
					}
					if (nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0 {
						remap(&nd.arg2)
					}
				}
			}
		}
	}
}

// splitOuterLoopGaps implements Switchyard Section 2.3 outer-loop use-gap
// lending (LiveIn(L) \ UsedIn(L)): when a loop L has high register pressure
// and outer values are live across L with zero uses inside L, spill them once
// in L's dominating preheader (irSpillGap) and reload them once at L's
// dominating exit block (irReloadGap), freeing their registers for L's body.
func (f *irFunc) splitOuterLoopGaps() {
	nBlocks := len(f.blocks)
	if nBlocks < 4 || len(f.rpo) < 4 {
		return
	}
	tmpMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(tmpMark)
	if cap(f.raRPOIdx) < nBlocks {
		f.raRPOIdx = irArenaMakeNoZero[int](f.arena, nBlocks)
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
	if cap(f.raIdom) < nBlocks {
		f.raIdom = irArenaMakeNoZero[int](f.arena, nBlocks)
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
	domIn := irArenaMake[int32](f.tmpArena, nBlocks)
	domOut := irArenaMake[int32](f.tmpArena, nBlocks)
	domHead := irArenaMakeNoZero[int32](f.tmpArena, nBlocks)
	domNext := irArenaMakeNoZero[int32](f.tmpArena, nBlocks)
	for i := range domHead {
		domHead[i] = -1
	}
	if len(f.rpo) > 0 {
		root := int(f.rpo[0])
		for _, bid := range f.rpo[1:] {
			b := int(bid)
			p := idom[b]
			if p >= 0 && p != b {
				domNext[b] = domHead[p]
				domHead[p] = int32(b)
			}
		}
		stk := irArenaCap[int32](f.tmpArena, max(64, nBlocks*2))
		stk = append(stk, int32(root))
		var timer int32
		for len(stk) > 0 {
			u := stk[len(stk)-1]
			stk = stk[:len(stk)-1]
			if u < 0 {
				domOut[^u] = timer
				continue
			}
			timer++
			domIn[u] = timer
			stk = append(stk, ^u)
			for ch := domHead[u]; ch >= 0; ch = domNext[ch] {
				stk = append(stk, ch)
			}
		}
	}
	dominates := func(a, b uint16) bool {
		ia := domIn[a]
		return ia != 0 && ia <= domIn[b] && domOut[b] <= domOut[a]
	}

	reachEpoch := irArenaMake[uint32](f.tmpArena, nBlocks)
	var curReach uint32
	bfsQ := irArenaCap[uint16](f.tmpArena, max(64, nBlocks))
	domStk := irArenaCap[uint16](f.tmpArena, max(32, nBlocks))
	phiBlocks := irArenaCap[uint16](f.tmpArena, max(16, nBlocks/4))
	for _, bid := range f.rpo {
		if len(f.blocks[bid].phis) > 0 {
			phiBlocks = append(phiBlocks, bid)
		}
	}
	var inLoopEpoch, usedOuterEpoch, candEpoch, blockedEpoch []uint32
	var curNodeEpoch uint32
	candList := make([]uint16, 0, 32)

	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		if hdrRPO <= 0 {
			continue
		}
		endRPO := hdrRPO
		var preID uint16 = railIRNoBlock
		preCount := 0
		for _, p := range hdr.preds {
			pr := rpoIdx[p]
			if pr < 0 {
				continue
			}
			if pr >= hdrRPO {
				if pr > endRPO {
					endRPO = pr
				}
			} else {
				preID = p
				preCount++
			}
		}
		if hdr.loopEndBlk != railIRNoBlock && rpoIdx[hdr.loopEndBlk] > endRPO {
			endRPO = rpoIdx[hdr.loopEndBlk]
		}
		if preCount != 1 || preID == railIRNoBlock || f.blocks[preID].term != irTermJump {
			continue
		}
		var exitBlk uint16 = railIRNoBlock
		badExit := false
		checkSucc := func(s uint16) {
			if s == railIRNoBlock || rpoIdx[s] < 0 {
				return
			}
			sr := rpoIdx[s]
			if sr < hdrRPO {
				badExit = true
			} else if sr > endRPO || !dominates(hdrID, s) {
				if exitBlk == railIRNoBlock {
					exitBlk = s
				} else if exitBlk != s {
					badExit = true
				}
			}
		}
		for ri := hdrRPO; ri <= endRPO && !badExit; ri++ {
			bid := f.rpo[ri]
			if !dominates(hdrID, bid) {
				continue
			}
			b := &f.blocks[bid]
			switch b.term {
			case irTermJump:
				checkSucc(b.succ0)
			case irTermBranch:
				checkSucc(b.succ0)
				checkSucc(b.succ1)
			case irTermBrTable:
				checkSucc(b.succ0)
				for k := uint32(0); k < b.tableCount; k++ {
					checkSucc(f.tableTargets[b.tableStart+k])
				}
			}
		}
		if badExit || exitBlk == railIRNoBlock {
			continue
		}
		eb := &f.blocks[exitBlk]
		validPreds := true
		for _, p := range eb.preds {
			pr := rpoIdx[p]
			if pr < 0 {
				continue
			}
			if pr < hdrRPO || pr > endRPO || !dominates(hdrID, p) {
				validPreds = false
				break
			}
		}
		if !validPreds {
			continue
		}

		curReach++
		bfsQ = bfsQ[:0]
		reachEpoch[exitBlk] = curReach
		bfsQ = append(bfsQ, exitBlk)
		for qi := 0; qi < len(bfsQ); qi++ {
			b := &f.blocks[bfsQ[qi]]
			pushS := func(s uint16) {
				if s != railIRNoBlock && rpoIdx[s] >= 0 && reachEpoch[s] != curReach {
					reachEpoch[s] = curReach
					bfsQ = append(bfsQ, s)
				}
			}
			switch b.term {
			case irTermJump:
				pushS(b.succ0)
			case irTermBranch:
				pushS(b.succ0)
				pushS(b.succ1)
			case irTermBrTable:
				pushS(b.succ0)
				for k := uint32(0); k < b.tableCount; k++ {
					pushS(f.tableTargets[b.tableStart+k])
				}
			}
		}

		nNodes := len(f.nodes)
		if cap(inLoopEpoch) < nNodes || cap(usedOuterEpoch) < nNodes || cap(candEpoch) < nNodes || cap(blockedEpoch) < nNodes {
			inLoopEpoch = irArenaMake[uint32](f.tmpArena, nNodes+256)
			usedOuterEpoch = irArenaMake[uint32](f.tmpArena, nNodes+256)
			candEpoch = irArenaMake[uint32](f.tmpArena, nNodes+256)
			blockedEpoch = irArenaMake[uint32](f.tmpArena, nNodes+256)
			curNodeEpoch = 0
		} else {
			prevLen := len(inLoopEpoch)
			inLoopEpoch = inLoopEpoch[:nNodes]
			usedOuterEpoch = usedOuterEpoch[:nNodes]
			candEpoch = candEpoch[:nNodes]
			blockedEpoch = blockedEpoch[:nNodes]
			if curNodeEpoch == 0 {
				clear(inLoopEpoch)
				clear(usedOuterEpoch)
				clear(candEpoch)
				clear(blockedEpoch)
			} else if nNodes > prevLen {
				clear(inLoopEpoch[prevLen:])
				clear(usedOuterEpoch[prevLen:])
				clear(candEpoch[prevLen:])
				clear(blockedEpoch[prevLen:])
			}
		}
		curNodeEpoch++
		loopGPPhis, loopFPPhis := 0, 0
		usedOuterGP, usedOuterFP := 0, 0
		preRPO := rpoIdx[preID]
		markInLoop := func(v uint16) {
			if v == railIRNoVal || int(v) >= nNodes {
				return
			}
			inLoopEpoch[v] = curNodeEpoch
			if usedOuterEpoch[v] != curNodeEpoch {
				nd := &f.nodes[v]
				if !nd.dead && !nd.op.isConst() && nd.op.hasResult() && rpoIdx[nd.block] >= 0 && rpoIdx[nd.block] <= preRPO {
					usedOuterEpoch[v] = curNodeEpoch
					if nd.typ.isFloat() {
						usedOuterFP++
					} else {
						usedOuterGP++
					}
				}
			}
		}
		// Walk only loop blocks in [hdrRPO..endRPO] plus any dominator-tree
		// descendants of hdrID outside exitBlk (O(loopSize) instead of O(B)).
		domStk = append(domStk[:0], hdrID)
		for len(domStk) > 0 {
			bid := domStk[len(domStk)-1]
			domStk = domStk[:len(domStk)-1]
			if bid == exitBlk {
				continue
			}
			for ch := domHead[bid]; ch >= 0; ch = domNext[ch] {
				if uint16(ch) != exitBlk {
					domStk = append(domStk, uint16(ch))
				}
			}
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				markInLoop(b.termCond)
			}
			for _, nid := range b.phis {
				if f.nodes[nid].dead {
					continue
				}
				inLoopEpoch[nid] = curNodeEpoch
				if bid == hdrID {
					if f.nodes[nid].typ.isFloat() {
						loopFPPhis++
					} else {
						loopGPPhis++
					}
				}
				p := &f.phis[f.nodes[nid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					markInLoop(f.phiInputs[p.inStart+uint32(i)].val)
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				if nd.op.hasResult() {
					inLoopEpoch[nid] = curNodeEpoch
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for i := uint16(0); i < nd.arg1; i++ {
						markInLoop(f.extraArgs[nd.arg0+i])
					}
					if nd.op == irCallIndirect {
						markInLoop(nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
					markInLoop(nd.arg0)
					markInLoop(nd.arg1)
					markInLoop(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
				case irLoad:
					markInLoop(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						markInLoop(nd.arg2)
					}
				case irStore:
					markInLoop(nd.arg0)
					markInLoop(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						markInLoop(nd.arg2)
					}
				default:
					markInLoop(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap {
						markInLoop(nd.arg1)
					}
				}
			}
		}

		candList = candList[:0]
		noteReachUse := func(domExit bool, v uint16) {
			if v == railIRNoVal || int(v) >= nNodes || inLoopEpoch[v] == curNodeEpoch {
				return
			}
			nd := &f.nodes[v]
			if nd.dead || nd.op.isConst() || !nd.op.hasResult() || nd.op == irHostConstBase {
				return
			}
			vr := rpoIdx[nd.block]
			if vr < 0 || vr > preRPO || !dominates(nd.block, preID) {
				return
			}
			if !domExit {
				blockedEpoch[v] = curNodeEpoch
			} else if candEpoch[v] != curNodeEpoch {
				candEpoch[v] = curNodeEpoch
				candList = append(candList, v)
			}
		}
		for _, bid := range bfsQ {
			domExit := dominates(exitBlk, bid)
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				noteReachUse(domExit, b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for i := uint16(0); i < nd.arg1; i++ {
						noteReachUse(domExit, f.extraArgs[nd.arg0+i])
					}
					if nd.op == irCallIndirect {
						noteReachUse(domExit, nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
					noteReachUse(domExit, nd.arg0)
					noteReachUse(domExit, nd.arg1)
					noteReachUse(domExit, nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
				case irLoad:
					noteReachUse(domExit, nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						noteReachUse(domExit, nd.arg2)
					}
				case irStore:
					noteReachUse(domExit, nd.arg0)
					noteReachUse(domExit, nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						noteReachUse(domExit, nd.arg2)
					}
				default:
					noteReachUse(domExit, nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap {
						noteReachUse(domExit, nd.arg1)
					}
				}
			}
		}
		for _, bid := range phiBlocks {
			b := &f.blocks[bid]
			for _, nid := range b.phis {
				if f.nodes[nid].dead {
					continue
				}
				p := &f.phis[f.nodes[nid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					inp := f.phiInputs[p.inStart+uint32(i)]
					if inp.pred != railIRNoBlock && reachEpoch[inp.pred] == curReach {
						noteReachUse(dominates(exitBlk, inp.pred), inp.val)
					}
				}
			}
		}

		var gpCands, fpCands []uint16
		for _, v := range candList {
			if blockedEpoch[v] != curNodeEpoch {
				if f.nodes[v].typ.isFloat() {
					fpCands = append(fpCands, v)
				} else {
					gpCands = append(gpCands, v)
				}
			}
		}
		var toSplit []uint16
		// On amd64 (11 allocatable GP, 14 allocatable FP), shed unused outer
		// values whenever simultaneous live values across L exceed 8 GP / 10 FP.
		if len(gpCands) > 0 && loopGPPhis+usedOuterGP+len(gpCands) > 8 {
			toSplit = append(toSplit, gpCands...)
		}
		if len(fpCands) > 0 && loopFPPhis+usedOuterFP+len(fpCands) > 10 {
			toSplit = append(toSplit, fpCands...)
		}
		if len(toSplit) == 0 {
			continue
		}
		if len(toSplit) > 32 {
			toSplit = toSplit[:32]
		}
		if len(f.nodes)+2*len(toSplit) >= railIRMaxNodes || f.numGapSlots+len(toSplit) > 256 {
			continue
		}

		remapVal := make(map[uint16]uint16, len(toSplit))
		reloads := make([]uint16, 0, len(toSplit))
		for _, v := range toSplit {
			slot := uint32(f.numGapSlots)
			f.numGapSlots++
			spillID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irSpillGap, typ: f.nodes[v].typ, arg0: v, arg1: railIRNoVal,
				imm32: slot, block: preID, physReg: regNone, homeSlot: railIRNoSlot,
			})
			f.blocks[preID].nodes = append(f.blocks[preID].nodes, spillID)

			reloadID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irReloadGap, typ: f.nodes[v].typ, arg0: railIRNoVal, arg1: railIRNoVal,
				imm32: slot, block: exitBlk, physReg: regNone, homeSlot: railIRNoSlot,
			})
			reloads = append(reloads, reloadID)
			remapVal[v] = reloadID
		}
		eb.nodes = append(reloads, eb.nodes...)

		remap := func(v *uint16) {
			if nv, ok := remapVal[*v]; ok {
				*v = nv
			}
		}
		for _, bid := range bfsQ {
			if !dominates(exitBlk, bid) {
				continue
			}
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				remap(&b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() || nd.op == irReloadGap {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for i := uint16(0); i < nd.arg1; i++ {
						remap(&f.extraArgs[nd.arg0+i])
					}
					if nd.op == irCallIndirect {
						remap(&nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
					remap(&nd.arg0)
					remap(&nd.arg1)
					remap(&nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irUnreachable, irNop:
				case irLoad:
					remap(&nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						remap(&nd.arg2)
					}
				case irStore:
					remap(&nd.arg0)
					remap(&nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						remap(&nd.arg2)
					}
				default:
					remap(&nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap {
						remap(&nd.arg1)
					}
				}
			}
		}
		for _, bid := range phiBlocks {
			b := &f.blocks[bid]
			for _, nid := range b.phis {
				if f.nodes[nid].dead {
					continue
				}
				p := &f.phis[f.nodes[nid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					inp := &f.phiInputs[p.inStart+uint32(i)]
					if inp.pred != railIRNoBlock && reachEpoch[inp.pred] == curReach && dominates(exitBlk, inp.pred) {
						remap(&inp.val)
					}
				}
			}
		}
	}
}

// markPreRegAllocFusions marks single-use same-block pure nodes (const shifts
// 1..3 feeding ADD -> LEA, int compares feeding Select/Branch) as fused BEFORE
// foldSignedOverflowChecks recognizes signed add/sub overflow checks driving a
// conditional branch — e.g. Swift/Rust/Zig `(b < 0) ^ ((a + b) < a)`,
// `(b < 0) ^ ((a - b) > a)`, or constant-RHS `(a + C) < a` (C > 0) — and folds
// them directly into `b.termOvf = true` (`JO` / `JNO`) using the hardware OF
// flag already produced by `ADD`/`SUB`!
func (f *irFunc) foldSignedOverflowChecks() bool {
	n := len(f.nodes)
	if n == 0 {
		return false
	}
	hasCand := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.term != irTermBranch || b.termOvf || b.termCond == railIRNoVal || int(b.termCond) >= n || b.succ0 == b.succ1 {
			continue
		}
		cID := b.termCond
		if f.nodes[cID].op == irI32Eqz && f.nodes[cID].arg0 != railIRNoVal && int(f.nodes[cID].arg0) < n {
			cID = f.nodes[cID].arg0
		}
		switch f.nodes[cID].op {
		case irI32Xor, irI32Ne, irI32Eq, irI32LtS, irI32GtS, irI64LtS, irI64GtS:
			hasCand = true
		}
		if hasCand {
			break
		}
	}
	if !hasCand {
		return false
	}
	tmpMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(tmpMark)
	useCount := irArenaMake[uint16](f.tmpArena, n)
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal && int(b.termCond) < n {
			useCount[b.termCond]++
		}
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				v := f.phiInputs[p.inStart+uint32(k)].val
				if v != railIRNoVal && int(v) < n {
					useCount[v]++
				}
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					v := f.extraArgs[nd.arg0+k]
					if v != railIRNoVal && int(v) < n {
						useCount[v]++
					}
				}
				if nd.op == irCallIndirect && nd.arg2 != railIRNoVal && int(nd.arg2) < n {
					useCount[nd.arg2]++
				}
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
				if nd.arg0 != railIRNoVal && int(nd.arg0) < n {
					useCount[nd.arg0]++
				}
				if nd.arg1 != railIRNoVal && int(nd.arg1) < n {
					useCount[nd.arg1]++
				}
				if nd.arg2 != railIRNoVal && int(nd.arg2) < n {
					useCount[nd.arg2]++
				}
			case irLoad:
				if nd.arg0 != railIRNoVal && int(nd.arg0) < n {
					useCount[nd.arg0]++
				}
				if nd.sub&irMemConstBaseFlag != 0 && nd.arg2 != railIRNoVal && int(nd.arg2) < n {
					useCount[nd.arg2]++
				}
			case irStore:
				if nd.arg0 != railIRNoVal && int(nd.arg0) < n {
					useCount[nd.arg0]++
				}
				if nd.arg1 != railIRNoVal && int(nd.arg1) < n {
					useCount[nd.arg1]++
				}
				if nd.sub&irMemConstBaseFlag != 0 && nd.arg2 != railIRNoVal && int(nd.arg2) < n {
					useCount[nd.arg2]++
				}
			case irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable:
			default:
				if nd.arg0 != railIRNoVal && int(nd.arg0) < n {
					useCount[nd.arg0]++
				}
				if nd.arg1 != railIRNoVal && int(nd.arg1) < n && nd.op != irCopy && nd.op != irHostBase &&
					nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					useCount[nd.arg1]++
				}
			}
		}
	}

	unwrapCopy := func(v uint16) uint16 {
		for steps := 0; steps < 4 && v != railIRNoVal && int(v) < n && f.nodes[v].op == irCopy && f.nodes[v].arg0 != railIRNoVal; steps++ {
			v = f.nodes[v].arg0
		}
		return v
	}
	isZeroConst := func(v uint16, is64 bool) bool {
		if v == railIRNoVal || int(v) >= n {
			return false
		}
		nd := &f.nodes[v]
		if is64 {
			return nd.op == irConstI64 && nd.imm64 == 0
		}
		return nd.op == irConstI32 && uint32(nd.imm64) == 0
	}
	isNegSignCheck := func(v, x uint16, is64 bool) bool {
		v = unwrapCopy(v)
		if v == railIRNoVal || int(v) >= n {
			return false
		}
		nd := &f.nodes[v]
		if !is64 {
			if nd.op == irI32LtS && unwrapCopy(nd.arg0) == x && isZeroConst(nd.arg1, false) {
				return true
			}
			if nd.op == irI32GtS && isZeroConst(nd.arg0, false) && unwrapCopy(nd.arg1) == x {
				return true
			}
			if nd.op == irI32ShrU && unwrapCopy(nd.arg0) == x && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 && (f.nodes[nd.arg1].imm64&31) == 31 {
				return true
			}
		} else {
			if nd.op == irI64LtS && unwrapCopy(nd.arg0) == x && isZeroConst(nd.arg1, true) {
				return true
			}
			if nd.op == irI64GtS && isZeroConst(nd.arg0, true) && unwrapCopy(nd.arg1) == x {
				return true
			}
		}
		return false
	}

	changed := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.term != irTermBranch || b.termOvf || b.termCond == railIRNoVal || int(b.termCond) >= n || b.succ0 == b.succ1 {
			continue
		}
		origCond := b.termCond
		cID := origCond
		inverted := false
		if f.nodes[cID].op == irI32Eqz && f.nodes[cID].arg0 != railIRNoVal && int(f.nodes[cID].arg0) < n {
			cID = f.nodes[cID].arg0
			inverted = true
		}
		// Unwrap redundant xor/or/ne with 0 (e.g. Swift overflow check ((a+b)<a)^(b<0)
		// after b<0 folded to 0) so the underlying compare fuses into jcc or add+jo.
		if cn0 := &f.nodes[cID]; !cn0.dead && (cn0.op == irI32Xor || cn0.op == irI32Or || cn0.op == irI32Ne) &&
			cn0.arg0 != railIRNoVal && cn0.arg1 != railIRNoVal {
			var inner uint16 = railIRNoVal
			if isZeroConst(cn0.arg0, false) {
				inner = cn0.arg1
			} else if isZeroConst(cn0.arg1, false) {
				inner = cn0.arg0
			}
			if inner != railIRNoVal && int(inner) < n && !f.nodes[inner].dead {
				if useCount[cID] > 0 {
					useCount[cID]--
				}
				useCount[inner]++
				if !inverted {
					b.termCond = inner
					origCond = inner
				} else {
					b.termCond = inner
					b.succ0, b.succ1 = b.succ1, b.succ0
					origCond = inner
					inverted = false
				}
				cID = inner
				changed = true
			}
		}
		cnd := &f.nodes[cID]
		if cnd.dead {
			continue
		}
		// Fold Swift/Rust/Zig i32 signed-range overflow checks:
		//   i32.ne(i32.wrap(i64.shr_u/s(x, 32)), i32.shr_s(i32.wrap(x), 31))
		// into i64.ne(x, i64.extend_i32_s(i32.wrap(x))).
		if (cnd.op == irI32Ne || cnd.op == irI32Eq) && useCount[cID] == 1 &&
			cnd.arg0 != railIRNoVal && cnd.arg1 != railIRNoVal {
			matchHi32 := func(v uint16) (uint16, bool) {
				v = unwrapCopy(v)
				if v == railIRNoVal || int(v) >= n || f.nodes[v].dead {
					return railIRNoVal, false
				}
				if f.nodes[v].op == irI32WrapI64 {
					v = unwrapCopy(f.nodes[v].arg0)
					if v == railIRNoVal || int(v) >= n || f.nodes[v].dead {
						return railIRNoVal, false
					}
				}
				sn := &f.nodes[v]
				if (sn.op == irI64ShrU || sn.op == irI64ShrS) && sn.arg0 != railIRNoVal && sn.arg1 != railIRNoVal &&
					f.nodes[sn.arg1].op == irConstI64 && (f.nodes[sn.arg1].imm64&63) == 32 {
					return unwrapCopy(sn.arg0), true
				}
				return railIRNoVal, false
			}
			matchSign31 := func(v uint16) (uint16, uint16, uint16, bool) {
				v = unwrapCopy(v)
				if v == railIRNoVal || int(v) >= n || f.nodes[v].dead || f.nodes[v].op != irI32ShrS || useCount[v] != 1 {
					return railIRNoVal, railIRNoVal, railIRNoVal, false
				}
				sn := &f.nodes[v]
				if sn.arg0 == railIRNoVal || sn.arg1 == railIRNoVal ||
					f.nodes[sn.arg1].op != irConstI32 || (f.nodes[sn.arg1].imm64&31) != 31 {
					return railIRNoVal, railIRNoVal, railIRNoVal, false
				}
				lo := unwrapCopy(sn.arg0)
				if lo == railIRNoVal || int(lo) >= n || f.nodes[lo].dead || f.nodes[lo].op != irI32WrapI64 || f.nodes[lo].arg0 == railIRNoVal {
					return railIRNoVal, railIRNoVal, railIRNoVal, false
				}
				return v, lo, unwrapCopy(f.nodes[lo].arg0), true
			}
			var xID, sgnID, loID uint16
			okPair := false
			if hx, okH := matchHi32(cnd.arg0); okH {
				if sid, lid, sx, okS := matchSign31(cnd.arg1); okS && hx == sx {
					xID, sgnID, loID, okPair = hx, sid, lid, true
				}
			}
			if !okPair {
				if hx, okH := matchHi32(cnd.arg1); okH {
					if sid, lid, sx, okS := matchSign31(cnd.arg0); okS && hx == sx {
						xID, sgnID, loID, okPair = hx, sid, lid, true
					}
				}
			}
			if okPair {
				f.nodes[sgnID].op = irI64ExtendI32S
				f.nodes[sgnID].typ = mtI64
				f.nodes[sgnID].arg0 = loID
				f.nodes[sgnID].arg1 = railIRNoVal
				if cnd.op == irI32Ne {
					cnd.op = irI64Ne
				} else {
					cnd.op = irI64Eq
				}
				cnd.arg0 = xID
				cnd.arg1 = sgnID
				changed = true
				continue
			}
		}
		// In a branch truthiness test, (x | (y != 0)) != 0 <=> (x | y) != 0
		// for all i32 x, y. When cID is single-use, unwrap any (y != 0) operand
		// of irI32Or directly to y, eliminating test + setne + movzx.
		if cnd.op == irI32Or && useCount[cID] == 1 && cnd.arg0 != railIRNoVal && cnd.arg1 != railIRNoVal {
			unwrapNeZero := func(v uint16) uint16 {
				if v == railIRNoVal || int(v) >= n {
					return v
				}
				vn := &f.nodes[v]
				if !vn.dead && vn.op == irI32Ne && vn.arg0 != railIRNoVal && vn.arg1 != railIRNoVal {
					if isZeroConst(vn.arg1, false) && !f.nodes[vn.arg0].dead {
						return vn.arg0
					}
					if isZeroConst(vn.arg0, false) && !f.nodes[vn.arg1].dead {
						return vn.arg1
					}
				}
				return v
			}
			if a0 := unwrapNeZero(cnd.arg0); a0 != cnd.arg0 {
				if useCount[cnd.arg0] > 0 {
					useCount[cnd.arg0]--
				}
				cnd.arg0 = a0
				useCount[a0]++
				changed = true
			}
			if a1 := unwrapNeZero(cnd.arg1); a1 != cnd.arg1 {
				if useCount[cnd.arg1] > 0 {
					useCount[cnd.arg1]--
				}
				cnd.arg1 = a1
				useCount[a1]++
				changed = true
			}
		}

		aluID := uint16(railIRNoVal)
		dead1, dead2 := uint16(railIRNoVal), uint16(railIRNoVal)

		matchCmpOfAlu := func(cmpID uint16, needNegSign uint16) (uint16, bool) {
			cmpID = unwrapCopy(cmpID)
			if cmpID == railIRNoVal || int(cmpID) >= n {
				return railIRNoVal, false
			}
			cn := &f.nodes[cmpID]
			if cn.dead || cn.arg0 == railIRNoVal || cn.arg1 == railIRNoVal {
				return railIRNoVal, false
			}
			var is64, isLt bool
			switch cn.op {
			case irI32LtS:
				is64, isLt = false, true
			case irI32GtS:
				is64, isLt = false, false
			case irI64LtS:
				is64, isLt = true, true
			case irI64GtS:
				is64, isLt = true, false
			default:
				return railIRNoVal, false
			}
			checkPair := func(resV, baseV uint16, lt bool) (uint16, bool) {
				resV = unwrapCopy(resV)
				baseV = unwrapCopy(baseV)
				if resV == railIRNoVal || int(resV) >= n {
					return railIRNoVal, false
				}
				rn := &f.nodes[resV]
				if rn.dead || rn.block != bid || rn.arg0 == railIRNoVal || rn.arg1 == railIRNoVal {
					return railIRNoVal, false
				}
				addOp, subOp := irI32Add, irI32Sub
				if is64 {
					addOp, subOp = irI64Add, irI64Sub
				}
				if rn.op == addOp {
					var other uint16 = railIRNoVal
					if unwrapCopy(rn.arg0) == baseV {
						other = unwrapCopy(rn.arg1)
					} else if unwrapCopy(rn.arg1) == baseV {
						other = unwrapCopy(rn.arg0)
					}
					if other == railIRNoVal || int(other) >= n {
						return railIRNoVal, false
					}
					if needNegSign != railIRNoVal {
						if lt && isNegSignCheck(needNegSign, other, is64) {
							return resV, true
						}
					} else {
						on := &f.nodes[other]
						if !is64 && on.op == irConstI32 {
							c := int32(on.imm64)
							if (lt && c > 0) || (!lt && c < 0) {
								return resV, true
							}
						} else if !is64 && lt && f.irKnownLZ32(other) >= 1 {
							return resV, true
						} else if is64 && on.op == irConstI64 {
							c := int64(on.imm64)
							if (lt && c > 0) || (!lt && c < 0) {
								return resV, true
							}
						}
					}
				} else if rn.op == subOp && unwrapCopy(rn.arg0) == baseV {
					other := unwrapCopy(rn.arg1)
					if other == railIRNoVal || int(other) >= n {
						return railIRNoVal, false
					}
					if needNegSign != railIRNoVal {
						if !lt && isNegSignCheck(needNegSign, other, is64) {
							return resV, true
						}
					} else {
						on := &f.nodes[other]
						if !is64 && on.op == irConstI32 {
							c := int32(on.imm64)
							if (!lt && c > 0) || (lt && c < 0) {
								return resV, true
							}
						} else if !is64 && !lt && f.irKnownLZ32(other) >= 1 {
							return resV, true
						} else if is64 && on.op == irConstI64 {
							c := int64(on.imm64)
							if (!lt && c > 0) || (lt && c < 0) {
								return resV, true
							}
						}
					}
				}
				return railIRNoVal, false
			}
			if r, ok := checkPair(cn.arg0, cn.arg1, isLt); ok {
				return r, true
			}
			if r, ok := checkPair(cn.arg1, cn.arg0, !isLt); ok {
				return r, true
			}
			return railIRNoVal, false
		}

		if (cnd.op == irI32Xor || cnd.op == irI32Ne) && cnd.arg0 != railIRNoVal && cnd.arg1 != railIRNoVal {
			if r, ok := matchCmpOfAlu(cnd.arg0, cnd.arg1); ok {
				aluID, dead1, dead2 = r, cnd.arg0, cnd.arg1
			} else if r, ok := matchCmpOfAlu(cnd.arg1, cnd.arg0); ok {
				aluID, dead1, dead2 = r, cnd.arg1, cnd.arg0
			}
		} else if cnd.op == irI32LtS || cnd.op == irI32GtS || cnd.op == irI64LtS || cnd.op == irI64GtS {
			if r, ok := matchCmpOfAlu(cID, railIRNoVal); ok {
				aluID = r
			}
		}
		if aluID == railIRNoVal {
			continue
		}

		aluPos := -1
		for ni, nid := range b.nodes {
			if nid == aluID {
				aluPos = ni
				break
			}
		}
		if aluPos < 0 {
			continue
		}
		origDead := useCount[origCond] == 1
		cDead := (cID == origCond && origDead) || (cID != origCond && origDead && useCount[cID] == 1)
		d1Dead := dead1 != railIRNoVal && cDead && useCount[dead1] == 1
		d2Dead := dead2 != railIRNoVal && cDead && useCount[dead2] == 1
		safe := true
		for ni := aluPos + 1; ni < len(b.nodes); ni++ {
			nid := b.nodes[ni]
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irNop || nd.op == irCopy {
				continue
			}
			if (nid == origCond && origDead) || (nid == cID && cDead) || (nid == dead1 && d1Dead) || (nid == dead2 && d2Dead) {
				continue
			}
			safe = false
			break
		}
		if !safe {
			continue
		}

		f.nodes[aluID].sub |= irAluNeedOF
		b.termCond = aluID
		b.termOvf = true
		if inverted {
			b.succ0, b.succ1 = b.succ1, b.succ0
		}
		changed = true
	}
	return changed
}

// register allocation so they consume zero registers/spill slots and their
// operands' live ranges extend cleanly to the consumer across arbitrary distance.
func (f *irFunc) markPreRegAllocFusions() {
	n := len(f.nodes)
	if cap(f.fused) < n {
		f.fused = irArenaMake[bool](f.arena, n)
	} else {
		f.fused = f.fused[:n]
		clear(f.fused)
	}
	if cap(f.raUseCount) < n {
		f.raUseCount = irArenaMake[uint16](f.arena, n)
	} else {
		f.raUseCount = f.raUseCount[:n]
		clear(f.raUseCount)
	}
	useCount := f.raUseCount
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for i := uint16(0); i < p.inCount; i++ {
				v := f.phiInputs[p.inStart+uint32(i)].val
				if v != railIRNoVal && int(v) < n {
					useCount[v]++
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
					v := f.extraArgs[nd.arg0+i]
					if v != railIRNoVal && int(v) < n {
						useCount[v]++
					}
				}
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
				if nd.arg0 != railIRNoVal && int(nd.arg0) < n {
					useCount[nd.arg0]++
				}
				if nd.arg1 != railIRNoVal && int(nd.arg1) < n {
					useCount[nd.arg1]++
				}
				if nd.arg2 != railIRNoVal && int(nd.arg2) < n {
					useCount[nd.arg2]++
				}
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
			case irLoad:
				if nd.arg0 != railIRNoVal && int(nd.arg0) < n {
					useCount[nd.arg0]++
				}
				if nd.sub&irMemConstBaseFlag != 0 && nd.arg2 != railIRNoVal && int(nd.arg2) < n {
					useCount[nd.arg2]++
				}
			case irStore:
				if nd.arg0 != railIRNoVal && int(nd.arg0) < n {
					useCount[nd.arg0]++
				}
				if nd.arg1 != railIRNoVal && int(nd.arg1) < n {
					useCount[nd.arg1]++
				}
				if nd.sub&irMemConstBaseFlag != 0 && nd.arg2 != railIRNoVal && int(nd.arg2) < n {
					useCount[nd.arg2]++
				}
			default:
				if nd.arg0 != railIRNoVal && int(nd.arg0) < n {
					useCount[nd.arg0]++
				}
				if nd.arg1 != railIRNoVal && int(nd.arg1) < n && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap {
					useCount[nd.arg1]++
				}
			}
		}
		if b.termCond != railIRNoVal && int(b.termCond) < n {
			useCount[b.termCond]++
		}
	}

	// Belt-and-suspenders: kill any dead 0-use Phis before regalloc so an empty-range
	// Phi can never collide with a live Phi at a block header.
	for changed := true; changed; {
		changed = false
		for _, bid := range f.rpo {
			for _, pnid := range f.blocks[bid].phis {
				if f.nodes[pnid].dead || useCount[pnid] != 0 {
					continue
				}
				f.nodes[pnid].dead = true
				changed = true
				p := &f.phis[f.nodes[pnid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					v := f.phiInputs[p.inStart+uint32(i)].val
					if v != railIRNoVal && int(v) < n && useCount[v] > 0 {
						useCount[v]--
					}
				}
			}
		}
	}

	hasFusedInput := func(nd *irNode) bool {
		if nd.arg0 != railIRNoVal && int(nd.arg0) < n && f.fused[nd.arg0] {
			return true
		}
		if nd.arg1 != railIRNoVal && int(nd.arg1) < n && f.fused[nd.arg1] {
			return true
		}
		return false
	}
	isLeaShift := func(v uint16, is64 bool) bool {
		if v == railIRNoVal || int(v) >= n || useCount[v] != 1 || f.fused[v] {
			return false
		}
		sn := &f.nodes[v]
		if sn.dead || sn.arg1 == railIRNoVal || hasFusedInput(sn) {
			return false
		}
		wantShl := irI32Shl
		mask := uint64(31)
		if is64 {
			wantShl = irI64Shl
			mask = 63
		}
		if sn.op != wantShl {
			return false
		}
		cn := &f.nodes[sn.arg1]
		if !cn.op.isConst() {
			return false
		}
		amt := cn.imm64 & mask
		return amt >= 1 && amt <= 3
	}

	if cap(f.raDefEpoch) < n {
		f.raDefEpoch = irArenaMake[uint16](f.arena, n)
	} else {
		f.raDefEpoch = f.raDefEpoch[:n]
		clear(f.raDefEpoch)
	}
	defEpoch := f.raDefEpoch
	hasNonAndFusedInput := func(nd *irNode) bool {
		if nd.arg0 != railIRNoVal && int(nd.arg0) < n && f.fused[nd.arg0] {
			op0 := f.nodes[nd.arg0].op
			if op0 != irI32And && op0 != irI64And {
				return true
			}
		}
		if nd.arg1 != railIRNoVal && int(nd.arg1) < n && f.fused[nd.arg1] {
			op1 := f.nodes[nd.arg1].op
			if op1 != irI32And && op1 != irI64And {
				return true
			}
		}
		return false
	}
	isTestAnd := func(v uint16, w bool, bid uint16, epoch uint16) bool {
		if v == railIRNoVal || int(v) >= n || useCount[v] != 1 || f.fused[v] {
			return false
		}
		an := &f.nodes[v]
		if an.dead || an.block != bid || defEpoch[v] != epoch || hasFusedInput(an) {
			return false
		}
		if w {
			if an.op != irI64And {
				return false
			}
		} else {
			if an.op != irI32And {
				return false
			}
		}
		return an.arg0 != railIRNoVal && an.arg1 != railIRNoVal
	}
	andHasConst := func(v uint16, w bool, want uint64) bool {
		an := &f.nodes[v]
		wantOp := irConstI32
		if w {
			wantOp = irConstI64
		}
		if an.arg1 != railIRNoVal && f.nodes[an.arg1].op == wantOp {
			c := f.nodes[an.arg1].imm64
			if !w {
				c = uint64(uint32(c))
			}
			if c == want {
				return true
			}
		}
		if an.arg0 != railIRNoVal && f.nodes[an.arg0].op == wantOp {
			c := f.nodes[an.arg0].imm64
			if !w {
				c = uint64(uint32(c))
			}
			if c == want {
				return true
			}
		}
		return false
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		epoch := uint16(1)
		for ni, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op.isConst() && nd.remat) || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
				continue
			}
			if nd.op == irCall || nd.op == irCallIndirect {
				epoch++
				defEpoch[nid] = epoch
				continue
			}
			defEpoch[nid] = epoch
			switch nd.op {
			case irI32Eqz, irI64Eqz:
				w := nd.op == irI64Eqz
				if isTestAnd(nd.arg0, w, bid, epoch) {
					f.fused[nd.arg0] = true
				}
			case irI32Eq, irI32Ne, irI64Eq, irI64Ne:
				w := nd.op == irI64Eq || nd.op == irI64Ne
				wantConstOp := irConstI32
				if w {
					wantConstOp = irConstI64
				}
				tryFuseAndCmp := func(cand, other uint16) bool {
					if !isTestAnd(cand, w, bid, epoch) || other == railIRNoVal || int(other) >= n {
						return false
					}
					on := &f.nodes[other]
					if on.op != wantConstOp {
						return false
					}
					c := on.imm64
					if !w {
						c = uint64(uint32(c))
					}
					if c == 0 || (c&(c-1) == 0 && andHasConst(cand, w, c)) {
						f.fused[cand] = true
						return true
					}
					return false
				}
				if !tryFuseAndCmp(nd.arg0, nd.arg1) {
					tryFuseAndCmp(nd.arg1, nd.arg0)
				}
			case irSelect:
				c := nd.arg2
				if c != railIRNoVal && int(c) < n && !f.fused[c] && f.nodes[c].block == bid && defEpoch[c] == epoch {
					cn := &f.nodes[c]
					canFuseC := (cn.op.isCompare() && (!cn.op.isFloatCompare() || cn.op.isOrderedFloatCompare()) && !hasNonAndFusedInput(cn)) ||
						(cn.op == irI32And && !hasFusedInput(cn) && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal)
					if canFuseC {
						if useCount[c] == 1 {
							f.fused[c] = true
						} else if useCount[c] > 1 && nd.arg0 != c && nd.arg1 != c {
							// Fuse multi-use compare into a consecutive run of irSelects
							// (plus optional immediately-following irTermBranch) sharing c,
							// since CMOVcc preserves EFLAGS and avoids materializing c.
							runUses := uint16(1)
							hitEnd := true
							for nj := ni + 1; nj < len(b.nodes); nj++ {
								mnid := b.nodes[nj]
								mnd := &f.nodes[mnid]
								if mnd.dead || (mnd.op.isConst() && mnd.remat) || mnd.op == irParam || mnd.op == irPhi || mnd.op == irNop {
									continue
								}
								if mnd.op == irSelect && mnd.arg2 == c && mnd.arg0 != c && mnd.arg1 != c {
									runUses++
									continue
								}
								hitEnd = false
								break
							}
							if hitEnd && b.term == irTermBranch && b.termCond == c {
								runUses++
							}
							if runUses == useCount[c] {
								f.fused[c] = true
							}
						}
					}
				}
			case irI32Add:
				if nd.sub&irAluNeedOF == 0 {
					if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch && isLeaShift(nd.arg1, false) {
						f.fused[nd.arg1] = true
					} else if nd.arg0 != railIRNoVal && f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch && isLeaShift(nd.arg0, false) {
						f.fused[nd.arg0] = true
					}
				}
			case irI64Add:
				if nd.sub&irAluNeedOF == 0 {
					if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch && isLeaShift(nd.arg1, true) {
						f.fused[nd.arg1] = true
					} else if nd.arg0 != railIRNoVal && f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch && isLeaShift(nd.arg0, true) {
						f.fused[nd.arg0] = true
					}
				}
			}
		}
		if b.term == irTermBranch && !b.termOvf && b.termCond != railIRNoVal && int(b.termCond) < n && !f.fused[b.termCond] {
			c := b.termCond
			cn := &f.nodes[c]
			if useCount[c] == 1 && cn.block == bid && defEpoch[c] == epoch {
				isShortCmp := func(v uint16) bool {
					if v == railIRNoVal || int(v) >= n || useCount[v] != 1 || f.fused[v] {
						return false
					}
					vn := &f.nodes[v]
					return !vn.dead && vn.block == bid && defEpoch[v] == epoch &&
						vn.op.isCompare() && !vn.op.isFloatCompare() && !hasNonAndFusedInput(vn)
				}
				if (cn.op == irI32And || cn.op == irI32Or) && isShortCmp(cn.arg0) && isShortCmp(cn.arg1) {
					f.fused[c] = true
					f.fused[cn.arg0] = true
					f.fused[cn.arg1] = true
				} else if (cn.op.isCompare() && (!cn.op.isFloatCompare() || cn.op.isOrderedFloatCompare()) && !hasNonAndFusedInput(cn)) ||
					(cn.op == irI32And && !hasFusedInput(cn) && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal) {
					f.fused[c] = true
				}
			}
		}
	}
}

func (f *irFunc) runRegAlloc(calleeSavedGP, calleeSavedFP, excludeGP regMask, calleeClobbers []irCalleeClobber, calleeSavedABI, hasSSE41, hasBMI2, guardMode, fastTier bool) error {
	raTmpMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(raTmpMark)
	// 1. Assign linear program positions in RPO order.
	if cap(f.raRPOIdx) < len(f.blocks) {
		f.raRPOIdx = irArenaMakeNoZero[int](f.arena, len(f.blocks))
	} else {
		f.raRPOIdx = f.raRPOIdx[:len(f.blocks)]
	}
	rpoIdx := f.raRPOIdx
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
			if nd.dead || (nd.op.isConst() && nd.remat) || (int(nid) < len(f.fused) && f.fused[nid]) {
				nd.pos = pos
				continue
			}
			nd.pos = pos
			if nd.op == irCall || nd.op == irCallIndirect {
				cgp := ^regMask(0)
				cfp := ^regMask(0)
				if nd.op == irCall && int(nd.imm32) < len(calleeClobbers) && calleeClobbers[nd.imm32].valid {
					var argGP, argFP regMask
					nGP, nFP := 0, 0
					for ai := uint16(0); ai < nd.arg1; ai++ {
						if f.nodes[f.extraArgs[nd.arg0+ai]].typ.isFloat() {
							if nFP < len(fpArgRegs) {
								argFP = argFP.add(fpArgRegs[nFP])
							}
							nFP++
						} else {
							if nGP < len(intArgRegs) {
								argGP = argGP.add(intArgRegs[nGP])
							}
							nGP++
						}
					}
					if nd.typ != mtNone {
						if nd.typ.isFloat() {
							argFP = argFP.add(fpArgRegs[0])
						} else {
							argGP = argGP.add(intArgRegs[0])
						}
					}
					if nGP <= len(intArgRegs) && nFP <= len(fpArgRegs) {
						cgp = calleeClobbers[nd.imm32].gp | argGP
						cfp = calleeClobbers[nd.imm32].fp | argFP
					}
				}
				if calleeSavedABI {
					cgp &^= calleeSavedGP
					cfp &^= calleeSavedFP
				}
				f.callSites = append(f.callSites, irCallSitePos{
					nodeID: nid, loopDepth: b.loopDepth, pos: pos, clobGP: cgp, clobFP: cfp,
				})
			}
			pos += 2
		}
		b.endPos = pos
		pos += 2
	}

	// 2. Exact backward dataflow liveness over RPO blocks using CrossID-compressed
	// bitsets (only values used outside their defining block or as Phi inputs
	// participate in inter-block dataflow, shrinking bitsets by ~10x).
	nNodes := len(f.nodes)
	nBlocks := len(f.blocks)
	var valToCross []uint16
	var crossToVal []uint16
	var crossUses []uint32
	var phiLiveOuts []uint32
	nCross := 0
	if !fastTier {
		if cap(f.raValToCross) < nNodes {
			f.raValToCross = irArenaMakeNoZero[uint16](f.arena, nNodes)
		} else {
			f.raValToCross = f.raValToCross[:nNodes]
		}
		valToCross = f.raValToCross
		for i := range valToCross {
			valToCross[i] = railIRNoVal
		}
		if cap(f.raCrossToVal) < nNodes {
			f.raCrossToVal = irArenaCap[uint16](f.arena, nNodes)
		}
		crossToVal = f.raCrossToVal[:0]
		addCross := func(v uint16) uint16 {
			if v == railIRNoVal || int(v) >= nNodes {
				return railIRNoVal
			}
			if c := valToCross[v]; c != railIRNoVal {
				return c
			}
			nd := &f.nodes[v]
			if nd.dead || !nd.op.hasResult() || (nd.op.isConst() && nd.remat) || rpoIdx[nd.block] < 0 {
				return railIRNoVal
			}
			c := uint16(len(crossToVal))
			valToCross[v] = c
			crossToVal = append(crossToVal, v)
			return c
		}
		crossUses = irArenaCap[uint32](f.tmpArena, max(64, nNodes/2))
		phiLiveOuts = irArenaCap[uint32](f.tmpArena, max(32, len(f.phiInputs)))
		fused := f.fused
		nFused := len(fused)
		nodes := f.nodes
		var scanFusedCross func(bid uint16, v uint16)
		scanFusedCross = func(bid uint16, v uint16) {
			if v == railIRNoVal || int(v) >= nNodes {
				return
			}
			if int(v) < nFused && fused[v] {
				fn := &nodes[v]
				scanFusedCross(bid, fn.arg0)
				if fn.arg1 != railIRNoVal && fn.op != irI32Eqz && fn.op != irI64Eqz {
					scanFusedCross(bid, fn.arg1)
				}
				return
			}
			if nodes[v].block != bid {
				if c := addCross(v); c != railIRNoVal {
					crossUses = append(crossUses, uint32(bid)<<16|uint32(c))
				}
			}
		}
		scanCrossUse := func(bid uint16, v uint16) {
			if v == railIRNoVal || int(v) >= nNodes {
				return
			}
			if int(v) < nFused && fused[v] {
				scanFusedCross(bid, v)
				return
			}
			if nodes[v].block != bid {
				if c := addCross(v); c != railIRNoVal {
					crossUses = append(crossUses, uint32(bid)<<16|uint32(c))
				}
			}
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			for _, nid := range b.phis {
				if nodes[nid].dead {
					continue
				}
				p := &f.phis[nodes[nid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					inp := f.phiInputs[p.inStart+uint32(i)]
					if inp.pred != railIRNoBlock && rpoIdx[inp.pred] >= 0 {
						if c := addCross(inp.val); c != railIRNoVal {
							phiLiveOuts = append(phiLiveOuts, uint32(inp.pred)<<16|uint32(c))
						}
					}
				}
			}
			for _, nid := range b.nodes {
				nd := &nodes[nid]
				if nd.dead || nd.op.isConst() || (int(nid) < nFused && fused[nid]) {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for i := uint16(0); i < nd.arg1; i++ {
						scanCrossUse(bid, f.extraArgs[nd.arg0+i])
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
					scanCrossUse(bid, nd.arg0)
					scanCrossUse(bid, nd.arg1)
					scanCrossUse(bid, nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
				case irLoad:
					scanCrossUse(bid, nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						scanCrossUse(bid, nd.arg2)
					}
				case irStore:
					scanCrossUse(bid, nd.arg0)
					scanCrossUse(bid, nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						scanCrossUse(bid, nd.arg2)
					}
				case irCopy, irHostBase, irGlobalSet, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap, irConstLUT32,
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
					scanCrossUse(bid, nd.arg0)
				default:
					scanCrossUse(bid, nd.arg0)
					if nd.arg1 != railIRNoVal {
						scanCrossUse(bid, nd.arg1)
					}
				}
			}
			if b.termCond != railIRNoVal {
				scanCrossUse(bid, b.termCond)
			}
		}
		f.raCrossToVal = crossToVal
		nCross = len(crossToVal)
	}
	crossWords := (nCross + 63) / 64
	if crossWords == 0 {
		crossWords = 1
	}
	maxDenseLivenessWords := 16384
	if f.lazyCompile {
		maxDenseLivenessWords = 131072
	}
	bsLen := nBlocks * crossWords
	denseLiveness := !fastTier && nCross > 0 && bsLen <= maxDenseLivenessWords
	allocU64 := func(buf *[]uint64, n int) []uint64 {
		if cap(*buf) < n {
			*buf = irArenaMake[uint64](f.arena, n)
		} else {
			*buf = (*buf)[:n]
			clear(*buf)
		}
		return *buf
	}
	var liveIn, liveOut, blkUse, blkDef []uint64
	if denseLiveness {
		liveIn = allocU64(&f.raLiveIn, bsLen)
		liveOut = allocU64(&f.raLiveOut, bsLen)
		blkUse = allocU64(&f.raUse, bsLen)
		blkDef = allocU64(&f.raDef, bsLen)
	} else {
		f.raLiveIn = nil
		f.raLiveOut = nil
		f.raUse = nil
		f.raDef = nil
	}
	if denseLiveness {
		for c, v := range crossToVal {
			db := f.nodes[v].block
			blkDef[int(db)*crossWords+c/64] |= 1 << (uint(c) & 63)
		}
		for _, u := range crossUses {
			bid := int(u >> 16)
			c := int(u & 0xFFFF)
			blkUse[bid*crossWords+c>>6] |= 1 << (uint(c) & 63)
		}
		for _, u := range phiLiveOuts {
			pred := int(u >> 16)
			c := int(u & 0xFFFF)
			liveOut[pred*crossWords+c>>6] |= 1 << (uint(c) & 63)
		}

		// Fixed-point backward liveness in reverse RPO order.
		for iter := 0; iter < 32; iter++ {
			changed := false
			for ri := len(f.rpo) - 1; ri >= 0; ri-- {
				bid := f.rpo[ri]
				b := &f.blocks[bid]
				bo := int(bid) * crossWords
				addSucc := func(succ uint16) {
					if succ == railIRNoBlock || rpoIdx[succ] < 0 {
						return
					}
					so := int(succ) * crossWords
					for w := 0; w < crossWords; w++ {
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
					prevT := b.succ0
					for k := uint32(0); k < b.tableCount; k++ {
						t := f.tableTargets[b.tableStart+k]
						if t == prevT || t == b.succ0 {
							continue
						}
						prevT = t
						addSucc(t)
					}
				}
				for w := 0; w < crossWords; w++ {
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
	} // end if denseLiveness

	// Build exact conservative live intervals [ivStart, ivEnd], loop-depth-weighted
	// use/def frequencies, lastRealUse, and ABI register hints in a single RPO pass.
	f.raStart = irArenaMakeNoZero[int32](f.tmpArena, nNodes)
	f.raEnd = irArenaMakeNoZero[int32](f.tmpArena, nNodes)
	defer func() {
		f.raStart = nil
		f.raEnd = nil
	}()
	ivStart := f.raStart
	ivEnd := f.raEnd
	for i := range f.nodes {
		nd := &f.nodes[i]
		if nd.dead || !nd.op.hasResult() || (nd.op.isConst() && nd.remat) || (i < len(f.fused) && f.fused[i]) || rpoIdx[nd.block] < 0 {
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
	depthWeight := func(d uint8) uint64 {
		if d > 6 {
			d = 6
		}
		return uint64(1) << (5 * uint(d)) // 1, 32, 1024, 32768, 1M, 33M, 1B (never overflows uint64!)
	}
	if cap(f.raWeight) < nNodes {
		f.raWeight = irArenaMake[uint64](f.tmpArena, nNodes)
	} else {
		f.raWeight = f.raWeight[:nNodes]
		clear(f.raWeight)
	}
	valWeight := f.raWeight
	if cap(f.raLastUse) < nNodes {
		f.raLastUse = irArenaMakeNoZero[int32](f.tmpArena, nNodes)
	} else {
		f.raLastUse = f.raLastUse[:nNodes]
	}
	lastRealUse := f.raLastUse
	for i := range lastRealUse {
		lastRealUse[i] = -1
	}
	if cap(f.raHintReg) < nNodes {
		f.raHintReg = irArenaMakeNoZero[Reg](f.tmpArena, nNodes)
	} else {
		f.raHintReg = f.raHintReg[:nNodes]
	}
	hintRegOf := f.raHintReg
	for i := range hintRegOf {
		hintRegOf[i] = regNone
	}
	gpP, fpP := 0, 0
	for i := 0; i < nNodes && i < f.nParams; i++ {
		nd := &f.nodes[i]
		if nd.op != irParam {
			break
		}
		if nd.typ.isFloat() {
			if fpP >= 2 && fpP < len(fpArgRegs) {
				hintRegOf[i] = fpArgRegs[fpP]
			}
			fpP++
		} else {
			if gpP >= 3 && gpP < len(intArgRegs) {
				hintRegOf[i] = intArgRegs[gpP]
			}
			gpP++
		}
	}
	effDepth := irArenaMake[uint8](f.tmpArena, nBlocks)
	if f.hasAnyLoop {
		var stack []uint16
		for _, hdrID := range f.rpo {
			hdr := &f.blocks[hdrID]
			if !hdr.isLoopHdr {
				continue
			}
			d := hdr.loopDepth
			hdrRPO := rpoIdx[hdrID]
			stack = stack[:0]
			for _, p := range hdr.preds {
				if rpoIdx[p] >= hdrRPO && f.blocks[p].loopDepth >= d {
					if effDepth[p] < d {
						effDepth[p] = d
						stack = append(stack, p)
					}
				}
			}
			if len(stack) > 0 && effDepth[hdrID] < d {
				effDepth[hdrID] = d
			}
			for len(stack) > 0 {
				cur := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if cur == hdrID {
					continue
				}
				for _, p := range f.blocks[cur].preds {
					if rpoIdx[p] >= hdrRPO && f.blocks[p].loopDepth >= d && effDepth[p] < d {
						effDepth[p] = d
						stack = append(stack, p)
					}
				}
			}
		}
	}
	for ci := range f.callSites {
		f.callSites[ci].loopDepth = effDepth[f.nodes[f.callSites[ci].nodeID].block]
	}

	var useOp func(v uint16, p int32, w uint64)
	useOp = func(v uint16, p int32, w uint64) {
		if v == railIRNoVal || int(v) >= nNodes {
			return
		}
		if int(v) < len(f.fused) && f.fused[v] {
			fn := &f.nodes[v]
			useOp(fn.arg0, p, w)
			if fn.arg1 != railIRNoVal && fn.op != irI32Eqz && fn.op != irI64Eqz {
				useOp(fn.arg1, p, w)
			}
			return
		}
		valWeight[v] += w
		if p > lastRealUse[v] {
			lastRealUse[v] = p
		}
		if ivStart[v] >= 0 && p > ivEnd[v] {
			ivEnd[v] = p
		}
	}

	// Identify cold-trap leaf blocks sunk after all their hot predecessors whose
	// only non-const instruction is at most one terminal panic/abort call before
	// unreachable. Because control jumps directly from a hot predecessor P -> T
	// without executing any intervening block in (P.endPos, T.startPos) and never
	// returns from T, values live into T do not need their linear-scan intervals
	// stretched from P.endPos all the way to the end of the function!
	var trimColdTrap []bool
	var coldTrapPredEnd []int32
	if denseLiveness && len(f.rpo) >= 4 {
		coldTrap := irArenaMake[bool](f.tmpArena, nBlocks)
		for ri := len(f.rpo) - 1; ri >= 0; ri-- {
			bid := f.rpo[ri]
			b := &f.blocks[bid]
			switch b.term {
			case irTermTrap:
				coldTrap[bid] = true
			case irTermJump:
				if b.succ0 != railIRNoBlock && coldTrap[b.succ0] {
					coldTrap[bid] = true
				}
			case irTermBranch:
				if b.succ0 != railIRNoBlock && b.succ1 != railIRNoBlock && coldTrap[b.succ0] && coldTrap[b.succ1] {
					coldTrap[bid] = true
				}
			}
		}
		isEmptyTrap := func(uid uint16) bool {
			if uid == railIRNoBlock || int(uid) >= nBlocks {
				return false
			}
			ub := &f.blocks[uid]
			if ub.term != irTermTrap || len(ub.phis) != 0 {
				return false
			}
			for _, nid := range ub.nodes {
				op := f.nodes[nid].op
				if !f.nodes[nid].dead && op != irNop && op != irUnreachable {
					return false
				}
			}
			return true
		}
		for _, bid := range f.rpo {
			if !coldTrap[bid] {
				continue
			}
			b := &f.blocks[bid]
			if b.isLoopHdr || effDepth[bid] != 0 || len(b.phis) != 0 || len(b.preds) == 0 {
				continue
			}
			if b.term != irTermTrap && !(b.term == irTermJump && isEmptyTrap(b.succ0)) {
				continue
			}
			bRPO := rpoIdx[bid]
			predsOK := true
			maxPredEnd := int32(-1)
			for _, pr := range b.preds {
				if pr == railIRNoBlock || int(pr) >= nBlocks || rpoIdx[pr] < 0 || rpoIdx[pr] >= bRPO || coldTrap[pr] {
					predsOK = false
					break
				}
				if f.blocks[pr].endPos > maxPredEnd {
					maxPredEnd = f.blocks[pr].endPos
				}
			}
			if !predsOK || maxPredEnd < 0 {
				continue
			}
			nodesOK := true
			seenCall := false
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op == irNop || nd.op == irUnreachable {
					continue
				}
				if seenCall {
					nodesOK = false
					break
				}
				switch nd.op {
				case irConstI32, irConstI64, irConstF32, irConstF64:
					// Can be forced remat so it never claims a physReg inside T.
				case irCall, irCallIndirect:
					seenCall = true
				default:
					nodesOK = false
				}
				if !nodesOK {
					break
				}
			}
			if !nodesOK {
				continue
			}
			if trimColdTrap == nil {
				trimColdTrap = irArenaMake[bool](f.tmpArena, nBlocks)
				coldTrapPredEnd = irArenaMake[int32](f.tmpArena, nBlocks)
			}
			trimColdTrap[bid] = true
			coldTrapPredEnd[bid] = maxPredEnd
			// Force all scalar constants defined inside T to remat so linear scan
			// never assigns them a register that could alias a trimmed live-in reg.
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if !nd.dead && (nd.op == irConstI32 || nd.op == irConstI64 || nd.op == irConstF32 || nd.op == irConstF64) {
					nd.remat = true
					ivStart[nid] = -1
				}
			}
		}
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		isTrimmedCold := trimColdTrap != nil && trimColdTrap[bid]
		w := depthWeight(effDepth[bid])
		if b.isLoopHdr && effDepth[bid] > 0 {
			w *= 4
		}
		if denseLiveness && !isTrimmedCold {
			bo := int(bid) * crossWords
			bEnd := b.endPos
			bStart := b.startPos
			for ww := 0; ww < crossWords; ww++ {
				wBase := ww * 64
				for m := liveOut[bo+ww]; m != 0; m &= m - 1 {
					v := crossToVal[wBase+bits.TrailingZeros64(m)]
					if ivStart[v] >= 0 && bEnd > ivEnd[v] {
						ivEnd[v] = bEnd
					}
				}
				for m := liveIn[bo+ww]; m != 0; m &= m - 1 {
					v := crossToVal[wBase+bits.TrailingZeros64(m)]
					if ivStart[v] >= 0 {
						if bStart < ivStart[v] {
							ivStart[v] = bStart
						}
						if bStart > ivEnd[v] {
							ivEnd[v] = bStart
						}
					}
				}
			}
		}
		for _, nid := range b.phis {
			if !f.nodes[nid].dead {
				valWeight[nid] += w * 2
				p := &f.phis[f.nodes[nid].arg0]
				isCountedIV := false
				for i := uint16(0); i < p.inCount; i++ {
					inp := f.phiInputs[p.inStart+uint32(i)]
					if inp.pred != railIRNoBlock && rpoIdx[inp.pred] >= 0 {
						useOp(inp.val, f.blocks[inp.pred].endPos, depthWeight(effDepth[inp.pred]))
						if b.isLoopHdr && effDepth[bid] > 0 && rpoIdx[inp.pred] >= rpoIdx[bid] && inp.val != railIRNoVal && int(inp.val) < nNodes {
							bn := &f.nodes[inp.val]
							if !bn.dead && (bn.op == irI32Add || bn.op == irI32Sub || bn.op == irI64Add || bn.op == irI64Sub) {
								if (bn.arg0 == nid && bn.arg1 != railIRNoVal && f.nodes[bn.arg1].op.isConst()) ||
									(bn.arg1 == nid && bn.arg0 != railIRNoVal && f.nodes[bn.arg0].op.isConst()) {
									isCountedIV = true
								}
							}
						}
					}
				}
				if isCountedIV {
					valWeight[nid] += w * 8
				}
			}
		}
		if b.isLoopHdr && effDepth[bid] > 0 {
			hdrUseW := w * 2
			boostHdrPhi := func(v uint16) {
				if v != railIRNoVal && int(v) < nNodes && f.nodes[v].op == irPhi && f.nodes[v].block == bid {
					valWeight[v] += hdrUseW
				}
			}
			boostHdrPhi(b.termCond)
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				args, nA, extra := f.nodeArgs(nd)
				for ai := 0; ai < nA; ai++ {
					boostHdrPhi(args[ai])
				}
				for _, av := range extra {
					boostHdrPhi(av)
				}
			}
		}
		if b.termCond != railIRNoVal {
			useOp(b.termCond, b.endPos, w)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op.isConst() && nd.remat) || (int(nid) < len(f.fused) && f.fused[nid]) {
				continue
			}
			valWeight[nid] += w
			if nd.op.isConst() {
				continue
			}
			usePos := nd.pos
			useW := w
			if isTrimmedCold {
				usePos = coldTrapPredEnd[bid]
				useW = 1
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for i := uint16(0); i < nd.arg1; i++ {
					useOp(f.extraArgs[nd.arg0+i], usePos, useW)
				}
				if isTrimmedCold {
					continue
				}
				nArgs := nd.arg1
				if nd.op == irCallIndirect {
					nArgs--
				}
				gpA, fpA := 0, 0
				for j := uint16(0); j < nArgs; j++ {
					av := f.extraArgs[nd.arg0+j]
					if int(av) >= nNodes || f.nodes[av].op.isConst() {
						if int(av) < nNodes && f.nodes[av].typ.isFloat() {
							fpA++
						} else {
							gpA++
						}
						continue
					}
					if f.nodes[av].typ.isFloat() {
						if fpA >= 2 && fpA < len(fpArgRegs) && hintRegOf[av] == regNone {
							hintRegOf[av] = fpArgRegs[fpA]
						}
						fpA++
					} else {
						if gpA >= 3 && gpA < len(intArgRegs) && hintRegOf[av] == regNone {
							hintRegOf[av] = intArgRegs[gpA]
						}
						gpA++
					}
				}
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
				useOp(nd.arg0, usePos, w)
				useOp(nd.arg1, usePos, w)
				useOp(nd.arg2, usePos, w)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
			case irLoad:
				useOp(nd.arg0, usePos, w)
				if nd.sub&irMemConstBaseFlag != 0 {
					useOp(nd.arg2, usePos, w)
				}
			case irStore:
				useOp(nd.arg0, usePos, w)
				useOp(nd.arg1, usePos, w)
				if nd.sub&irMemConstBaseFlag != 0 {
					useOp(nd.arg2, usePos, w)
				}
			case irCopy, irHostBase, irGlobalSet, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap, irConstLUT32,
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
				useOp(nd.arg0, usePos, w)
			default:
				useOp(nd.arg0, usePos, w)
				if nd.arg1 != railIRNoVal {
					useOp(nd.arg1, usePos, w)
				}
			}
		}
	}
	if !denseLiveness && f.hasAnyLoop {
		type loopSpan struct {
			startPos int32
			endPos   int32
		}
		spanMark := f.tmpArena.Mark()
		spans := irArenaCap[loopSpan](f.tmpArena, 64)
		for ri, bid := range f.rpo {
			b := &f.blocks[bid]
			maxRPO := -1
			if b.isLoopHdr {
				maxRPO = ri
				if b.loopEndBlk != railIRNoBlock && int(b.loopEndBlk) < len(rpoIdx) && rpoIdx[b.loopEndBlk] > maxRPO {
					maxRPO = rpoIdx[b.loopEndBlk]
				}
			}
			for _, p := range b.preds {
				if rp := rpoIdx[p]; rp >= ri && rp > maxRPO {
					maxRPO = rp
				}
			}
			if maxRPO < ri {
				continue
			}
			endP := f.blocks[f.rpo[maxRPO]].endPos
			if endP > b.startPos {
				spans = append(spans, loopSpan{startPos: b.startPos, endPos: endP})
			}
		}
		if nSpans := len(spans); nSpans > 0 {
			minSpanStart := spans[0].startPos
			maxSpanStart := spans[nSpans-1].startPos
			if nSpans <= 8 {
				for v := 0; v < nNodes; v++ {
					vs, ve := ivStart[v], ivEnd[v]
					if vs < 0 || ve < minSpanStart || vs >= maxSpanStart {
						continue
					}
					defB := &f.blocks[f.nodes[v].block]
					if vs >= defB.startPos && ve <= defB.endPos {
						continue
					}
					for _, sp := range spans {
						if vs < sp.startPos && ve >= sp.startPos && ve < sp.endPos {
							ve = sp.endPos
						}
					}
					ivEnd[v] = ve
				}
			} else {
				segSz := 1
				for segSz < nSpans {
					segSz <<= 1
				}
				seg := irArenaMake[int32](f.tmpArena, 2*segSz)
				for i := 0; i < nSpans; i++ {
					seg[segSz+i] = spans[i].endPos
				}
				for i := segSz - 1; i >= 1; i-- {
					a, b := seg[2*i], seg[2*i+1]
					if b > a {
						a = b
					}
					seg[i] = a
				}
				for v := 0; v < nNodes; v++ {
					vs, ve := ivStart[v], ivEnd[v]
					if vs < 0 || ve < minSpanStart || vs >= maxSpanStart {
						continue
					}
					defB := &f.blocks[f.nodes[v].block]
					if vs >= defB.startPos && ve <= defB.endPos {
						continue
					}
					lo, hi := 0, nSpans
					for lo < hi {
						mid := (lo + hi) >> 1
						if spans[mid].startPos <= vs {
							lo = mid + 1
						} else {
							hi = mid
						}
					}
					if lo >= nSpans || spans[lo].startPos > ve {
						continue
					}
					for {
						rl, rr := lo, nSpans
						for rl < rr {
							mid := (rl + rr) >> 1
							if spans[mid].startPos <= ve {
								rl = mid + 1
							} else {
								rr = mid
							}
						}
						if rl <= lo {
							break
						}
						var mx int32
						l, r := segSz+lo, segSz+rl
						for l < r {
							if l&1 != 0 {
								if seg[l] > mx {
									mx = seg[l]
								}
								l++
							}
							if r&1 != 0 {
								r--
								if seg[r] > mx {
									mx = seg[r]
								}
							}
							l >>= 1
							r >>= 1
						}
						if mx <= ve {
							break
						}
						ve = mx
					}
					ivEnd[v] = ve
				}
			}
		}
		f.tmpArena.Rewind(spanMark)
	}

	// Compute exact per-callsite live-across value lists (sparse sorted []uint16)
	// by walking each call-containing block backwards from liveOut[bid] (+ termCond).
	var csLiveVals []uint16
	var csLiveOff, csLiveEnd []uint32
	var csExtra map[int][]uint16
	var valCrossCall []bool
	var valClobGP, valClobFP []regMask
	if len(f.callSites) > 0 {
		valCrossCall = irArenaMake[bool](f.tmpArena, nNodes)
		valClobGP = irArenaMake[regMask](f.tmpArena, nNodes)
		valClobFP = irArenaMake[regMask](f.tmpArena, nNodes)
		if !denseLiveness {
			nCS := len(f.callSites)
			for v := 0; v < nNodes; v++ {
				s, e := ivStart[v], ivEnd[v]
				if s < 0 || e <= s {
					continue
				}
				lo, hi := 0, nCS
				for lo < hi {
					mid := int(uint(lo+hi) >> 1)
					if f.callSites[mid].pos <= s {
						lo = mid + 1
					} else {
						hi = mid
					}
				}
				for ci := lo; ci < nCS && f.callSites[ci].pos < e; ci++ {
					valCrossCall[v] = true
					valClobGP[v] |= f.callSites[ci].clobGP
					valClobFP[v] |= f.callSites[ci].clobFP
				}
			}
		} else {
			nCS := len(f.callSites)
			csLiveOff = irArenaMake[uint32](f.tmpArena, nCS)
			csLiveEnd = irArenaMake[uint32](f.tmpArena, nCS)
			csLiveVals = irArenaCap[uint16](f.tmpArena, max(64, nCS*32))
			if cap(f.raCSByNode) < nNodes {
				f.raCSByNode = irArenaMakeNoZero[int32](f.tmpArena, nNodes)
			} else {
				f.raCSByNode = f.raCSByNode[:nNodes]
			}
			csByNode := f.raCSByNode
			for i := range csByNode {
				csByNode[i] = -1
			}
			for ci := range f.callSites {
				csByNode[f.callSites[ci].nodeID] = int32(ci)
			}
			curLivePos := irArenaMakeNoZero[int32](f.tmpArena, nNodes)
			for i := range curLivePos {
				curLivePos[i] = -1
			}
			curLiveList := irArenaCap[uint16](f.tmpArena, min(nNodes, 256))
			setCur := func(v uint16) {
				if v == railIRNoVal || int(v) >= nNodes || ivStart[v] < 0 || curLivePos[v] >= 0 {
					return
				}
				curLivePos[v] = int32(len(curLiveList))
				curLiveList = append(curLiveList, v)
			}
			clrCur := func(v uint16) {
				if v == railIRNoVal || int(v) >= nNodes {
					return
				}
				p := curLivePos[v]
				if p < 0 {
					return
				}
				lastIdx := len(curLiveList) - 1
				if int(p) != lastIdx {
					last := curLiveList[lastIdx]
					curLiveList[p] = last
					curLivePos[last] = p
				}
				curLiveList = curLiveList[:lastIdx]
				curLivePos[v] = -1
			}
			if cap(f.raVisitedBlk) < nBlocks {
				f.raVisitedBlk = irArenaMake[bool](f.tmpArena, nBlocks)
			} else {
				f.raVisitedBlk = f.raVisitedBlk[:nBlocks]
				clear(f.raVisitedBlk)
			}
			visitedBlk := f.raVisitedBlk
			for ci := range f.callSites {
				bid := f.nodes[f.callSites[ci].nodeID].block
				if visitedBlk[bid] {
					continue
				}
				visitedBlk[bid] = true
				b := &f.blocks[bid]
				for _, v := range curLiveList {
					curLivePos[v] = -1
				}
				curLiveList = curLiveList[:0]
				bo := int(bid) * crossWords
				for w := 0; w < crossWords; w++ {
					for m := liveOut[bo+w]; m != 0; m &= m - 1 {
						setCur(crossToVal[w*64+bits.TrailingZeros64(m)])
					}
				}
				if b.termCond != railIRNoVal {
					setCur(b.termCond)
				}
				for j := len(b.nodes) - 1; j >= 0; j-- {
					nid := b.nodes[j]
					nd := &f.nodes[nid]
					if nd.dead || nd.op.isConst() {
						continue
					}
					clrCur(nid)
					if nd.op == irCall || nd.op == irCallIndirect {
						if idx := csByNode[nid]; idx >= 0 {
							off := len(csLiveVals)
							csLiveOff[idx] = uint32(off)
							cgp, cfp := f.callSites[idx].clobGP, f.callSites[idx].clobFP
							for _, v := range curLiveList {
								csLiveVals = append(csLiveVals, v)
								valCrossCall[v] = true
								valClobGP[v] |= cgp
								valClobFP[v] |= cfp
							}
							end := len(csLiveVals)
							csLiveEnd[idx] = uint32(end)
							sl := csLiveVals[off:end]
							if len(sl) <= 24 {
								for a := 1; a < len(sl); a++ {
									x := sl[a]
									bIdx := a - 1
									for bIdx >= 0 && sl[bIdx] > x {
										sl[bIdx+1] = sl[bIdx]
										bIdx--
									}
									sl[bIdx+1] = x
								}
							} else {
								slices.Sort(sl)
							}
						}
						for k := uint16(0); k < nd.arg1; k++ {
							setCur(f.extraArgs[nd.arg0+k])
						}
						continue
					}
					switch nd.op {
					case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
						setCur(nd.arg0)
						setCur(nd.arg1)
						setCur(nd.arg2)
					case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
					case irLoad:
						setCur(nd.arg0)
						if nd.sub&irMemConstBaseFlag != 0 {
							setCur(nd.arg2)
						}
					case irStore:
						setCur(nd.arg0)
						setCur(nd.arg1)
						if nd.sub&irMemConstBaseFlag != 0 {
							setCur(nd.arg2)
						}
					case irCopy, irHostBase, irGlobalSet, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap, irConstLUT32,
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
						setCur(nd.arg0)
					default:
						setCur(nd.arg0)
						if nd.arg1 != railIRNoVal {
							setCur(nd.arg1)
						}
					}
				}
			}
		}
	}
	valLiveAcrossCS := func(ci int, v uint16) bool {
		if !denseLiveness {
			pos := f.callSites[ci].pos
			return ivStart[v] >= 0 && ivStart[v] < pos && ivEnd[v] > pos
		}
		sl := csLiveVals[csLiveOff[ci]:csLiveEnd[ci]]
		lo, hi := 0, len(sl)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if sl[mid] < v {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo < len(sl) && sl[lo] == v {
			return true
		}
		if csExtra != nil {
			for _, ev := range csExtra[ci] {
				if ev == v {
					return true
				}
			}
		}
		return false
	}

	// High-fanout GEP base promotion: when a depth-0 GP value `base` feeds >= 3
	// long-lived `add/sub(base, imm)` offsets, extend `base`'s lifetime and boost
	// its weight so `base` stays in a register while spilled children become LEA RematDependent.
	var gepBaseFanout []uint16
	var gepBaseMaxEnd []int32
	var gepBaseWeight []uint64
	hasHighFanout := false
	for v := 0; v < nNodes; v++ {
		if ivStart[v] < 0 || ivEnd[v]-ivStart[v] < 32 {
			continue
		}
		nd := &f.nodes[v]
		if nd.op != irI32Add && nd.op != irI32Sub && nd.op != irI64Add && nd.op != irI64Sub {
			continue
		}
		if nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal || int(nd.arg0) >= nNodes || int(nd.arg1) >= nNodes {
			continue
		}
		bNd := &f.nodes[nd.arg0]
		cNd := &f.nodes[nd.arg1]
		if bNd.dead || ivStart[nd.arg0] < 0 || !cNd.op.isConst() {
			continue
		}
		if !(bNd.op == irParam || (bNd.op != irPhi && f.blocks[bNd.block].loopDepth == 0)) {
			continue
		}
		immOK := nd.op == irI32Add || nd.op == irI32Sub
		if !immOK {
			d64 := int64(cNd.imm64)
			if nd.op == irI64Sub {
				d64 = -d64
			}
			immOK = d64 >= -0x7FFFFFFF && d64 <= 0x7FFFFFFF
		}
		if !immOK {
			continue
		}
		if gepBaseFanout == nil {
			gepBaseFanout = irArenaMake[uint16](f.tmpArena, nNodes)
			gepBaseMaxEnd = irArenaMake[int32](f.tmpArena, nNodes)
			gepBaseWeight = irArenaMake[uint64](f.tmpArena, nNodes)
		}
		base := nd.arg0
		gepBaseFanout[base]++
		if ivEnd[v] > gepBaseMaxEnd[base] {
			gepBaseMaxEnd[base] = ivEnd[v]
		}
		gepBaseWeight[base] += valWeight[v]
		if gepBaseFanout[base] == 3 {
			hasHighFanout = true
		}
	}
	if hasHighFanout {
		for base := 0; base < nNodes; base++ {
			if gepBaseFanout[base] < 3 {
				continue
			}
			if gepBaseMaxEnd[base] > ivEnd[base] {
				oldEnd := ivEnd[base]
				ivEnd[base] = gepBaseMaxEnd[base]
				if len(f.callSites) > 0 {
					for ci, cs := range f.callSites {
						if cs.pos > oldEnd && cs.pos < ivEnd[base] {
							if denseLiveness {
								if csExtra == nil {
									csExtra = make(map[int][]uint16, 8)
								}
								csExtra[ci] = append(csExtra[ci], uint16(base))
							}
							valCrossCall[base] = true
							valClobGP[base] |= cs.clobGP
						}
					}
				}
			}
			valWeight[base] += gepBaseWeight[base] / 2
		}
	}

	// Build sorted intervals list and tag exact call crossings.
	f.intervals = irArenaCap[irInterval](f.tmpArena, nNodes)
	for v := 0; v < nNodes; v++ {
		if ivStart[v] < 0 {
			continue
		}
		nd := &f.nodes[v]
		w := valWeight[v]
		isCheapRemat := nd.op.isConst() || (nd.op == irGlobalGet && nd.sub != 0 && !nd.typ.isFloat())
		isRematGEP := false
		if isCheapRemat {
			// Constants and read-only globals are cheaper to rematerialize than spilling a mutable value.
			w = (w + 1) / 2
		} else if hasHighFanout && (nd.op == irI32Add || nd.op == irI32Sub || nd.op == irI64Add || nd.op == irI64Sub) &&
			nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && int(nd.arg0) < nNodes && int(nd.arg1) < nNodes &&
			gepBaseFanout[nd.arg0] >= 3 && f.nodes[nd.arg1].op.isConst() && ivEnd[v]-ivStart[v] >= 32 {
			// High-fanout base+const GEPs (e.g. shadow-stack frame slots) rematerialize
			// via 1-insn LEA when evicted; discount their spill weight so mutable loop
			// variables win registers over address offsets.
			isRematGEP = true
			w = (w + 3) / 4
		}
		if w == 0 {
			w = 1
		}
		// Chaitin-Briggs / Wimmer-Franz spill-cost density in uint64 (no wraparound!).
		// Dampen very short spans (+64) so 1-use temps do not evict hot loop variables.
		// Cap span for Phis, params, high-fanout bases, and non-remat outer-loop-invariant
		// values heavily used inside deeper loops so static distance does not crush them.
		span := uint64(ivEnd[v] - ivStart[v] + 64)
		if (nd.op == irPhi || (nd.op == irParam && w >= 4) || (hasHighFanout && gepBaseFanout[v] >= 3) ||
			(!isCheapRemat && !isRematGEP && effDepth[nd.block] <= 1 && w >= depthWeight(effDepth[nd.block]+2))) && span > 256 {
			span = 256
		}
		density := (w * 1024) / span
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
			hintReg: hintRegOf[v],
		}
		if len(valCrossCall) > 0 && valCrossCall[v] {
			iv.crossCall = true
			iv.clobGP = valClobGP[v]
			iv.clobFP = valClobFP[v]
		}
		f.intervals = append(f.intervals, iv)
	}
	// Sort intervals by (start, end) in O(N + maxPos) via counting sort when
	// positions are dense, falling back to slices.SortFunc for huge/sparse ranges.
	if nIv := len(f.intervals); nIv >= 32 {
		maxStart := int32(0)
		for i := range f.intervals {
			if s := f.intervals[i].start; s > maxStart {
				maxStart = s
			}
		}
		if maxStart >= 0 && int(maxStart) <= 65536 && int(maxStart) <= nIv*4+256 {
			sMark := f.tmpArena.Mark()
			cnt := irArenaMake[uint32](f.tmpArena, int(maxStart)+2)
			for i := range f.intervals {
				cnt[f.intervals[i].start+1]++
			}
			for i := 1; i < len(cnt); i++ {
				cnt[i] += cnt[i-1]
			}
			tmp := irArenaMakeNoZero[irInterval](f.tmpArena, nIv)
			for i := range f.intervals {
				iv := f.intervals[i]
				pos := cnt[iv.start]
				cnt[iv.start] = pos + 1
				tmp[pos] = iv
			}
			// Tie-break equal-start intervals by descending weight, then ascending end
			// so hot loop-header Phis and params claim callee-saved registers first.
			for i := 1; i < nIv; i++ {
				iv := tmp[i]
				if iv.start == tmp[i-1].start && (tmp[i-1].weight < iv.weight || (tmp[i-1].weight == iv.weight && tmp[i-1].end > iv.end)) {
					j := i - 1
					for j >= 0 && tmp[j].start == iv.start && (tmp[j].weight < iv.weight || (tmp[j].weight == iv.weight && tmp[j].end > iv.end)) {
						tmp[j+1] = tmp[j]
						j--
					}
					tmp[j+1] = iv
				}
			}
			copy(f.intervals, tmp)
			f.tmpArena.Rewind(sMark)
		} else {
			slices.SortFunc(f.intervals, func(a, b irInterval) int {
				if c := cmp.Compare(a.start, b.start); c != 0 {
					return c
				}
				if c := cmp.Compare(b.weight, a.weight); c != 0 {
					return c
				}
				return cmp.Compare(a.end, b.end)
			})
		}
	} else {
		slices.SortFunc(f.intervals, func(a, b irInterval) int {
			if c := cmp.Compare(a.start, b.start); c != 0 {
				return c
			}
			if c := cmp.Compare(b.weight, a.weight); c != 0 {
				return c
			}
			return cmp.Compare(a.end, b.end)
		})
	}

	// 3. Linear-scan allocation for GP and FP banks independently.
	rawGPCaller := []Reg{RDI, RSI, RBP, R8, R9, R10, R11, RCX}
	gpCalleeRegs := []Reg{R12, R13, R14, R15}
	fpCallerRegs := []Reg{2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	fpCalleeRegs := []Reg{12, 13, 14, 15}

	var gpCallerBuf [16]Reg
	gpCallerRegs := gpCallerBuf[:0]
	for _, r := range rawGPCaller {
		if !excludeGP.has(r) {
			gpCallerRegs = append(gpCallerRegs, r)
		}
	}
	// Put registers in csGP iff calleeSavedABI && calleeSavedGP.has(r); otherwise
	// they are free caller-saved regs (saved at the Go->Wasm trampoline boundary).
	var csGP, csFP []Reg
	if calleeSavedABI {
		for _, r := range gpCalleeRegs {
			if excludeGP.has(r) {
				continue
			}
			if calleeSavedGP.has(r) {
				csGP = append(csGP, r)
			} else {
				gpCallerRegs = append(gpCallerRegs, r)
			}
		}
		for _, r := range fpCalleeRegs {
			if calleeSavedFP.has(r) {
				csFP = append(csFP, r)
			} else {
				fpCallerRegs = append(fpCallerRegs, r)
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
	if cap(f.raPhiTgt) < nNodes {
		f.raPhiTgt = irArenaMakeNoZero[uint16](f.tmpArena, nNodes)
		f.raPhiSrc = irArenaMakeNoZero[uint16](f.tmpArena, nNodes)
	} else {
		f.raPhiTgt = f.raPhiTgt[:nNodes]
		f.raPhiSrc = f.raPhiSrc[:nNodes]
	}
	phiTargetOf := f.raPhiTgt
	phiSourceOf := f.raPhiSrc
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
	phiCoalesced := irArenaMake[bool](f.tmpArena, nNodes)
	holeShared := irArenaMake[bool](f.tmpArena, nNodes)

	var noDemoteGlobal []bool
	canDemoteGlobalGet := func(val uint16) bool {
		vNd := &f.nodes[val]
		if vNd.op != irGlobalGet || vNd.sub == 0 || vNd.typ.isFloat() || valWeight[val] > 2 {
			return false
		}
		if noDemoteGlobal == nil {
			noDemoteGlobal = irArenaMake[bool](f.tmpArena, nNodes)
			for pi := range f.phis {
				p := &f.phis[pi]
				if f.nodes[p.valID].dead {
					continue
				}
				for k := uint16(0); k < p.inCount; k++ {
					src := f.phiInputs[p.inStart+uint32(k)].val
					if src != railIRNoVal && int(src) < nNodes {
						noDemoteGlobal[src] = true
					}
				}
			}
			for _, bid := range f.rpo {
				for _, nid := range f.blocks[bid].nodes {
					nd := &f.nodes[nid]
					if nd.dead {
						continue
					}
					switch nd.op {
					case irCopy, irSpillGap:
						if nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes {
							noDemoteGlobal[nd.arg0] = true
						}
					case irCall, irCallIndirect:
						for k := uint16(0); k < nd.arg1; k++ {
							if v := f.extraArgs[nd.arg0+k]; v != railIRNoVal && int(v) < nNodes {
								noDemoteGlobal[v] = true
							}
						}
						if nd.op == irCallIndirect && nd.arg2 != railIRNoVal && int(nd.arg2) < nNodes {
							noDemoteGlobal[nd.arg2] = true
						}
					case irLoad, irStore:
						if nd.sub&irMemConstBaseFlag != 0 && nd.arg2 != railIRNoVal && int(nd.arg2) < nNodes {
							noDemoteGlobal[nd.arg2] = true
						}
					}
				}
			}
		}
		return !noDemoteGlobal[val]
	}

	// Precompute per-call-site weighted save/restore cost: trap-only panic/abort
	// call blocks (coldTrap) execute at most once on trap so cost 0.
	var csCallWeight []uint64
	if len(f.callSites) > 0 {
		coldTrap := irArenaMake[bool](f.tmpArena, nBlocks)
		for ri := len(f.rpo) - 1; ri >= 0; ri-- {
			bid := f.rpo[ri]
			b := &f.blocks[bid]
			switch b.term {
			case irTermTrap:
				coldTrap[bid] = true
			case irTermJump:
				if b.succ0 != railIRNoBlock && coldTrap[b.succ0] {
					coldTrap[bid] = true
				}
			case irTermBranch:
				if b.succ0 != railIRNoBlock && b.succ1 != railIRNoBlock && coldTrap[b.succ0] && coldTrap[b.succ1] {
					coldTrap[bid] = true
				}
			}
		}
		var swWeight []uint32
		if f.opFlags&irFlagBrTable != 0 {
			swWeight = irArenaMake[uint32](f.tmpArena, nBlocks)
			armTag := irArenaMake[uint32](f.tmpArena, nBlocks)
			seenTgt := irArenaMake[uint32](f.tmpArena, nBlocks)
			var seenEpoch, nextArmTag uint32
			swWeight[f.rpo[0]] = 4096
			addSucc := func(s uint16, fromRI int, tag, add uint32) {
				if s == railIRNoBlock || int(s) >= nBlocks || rpoIdx[s] <= fromRI {
					return
				}
				if swWeight[s] == 0 {
					armTag[s] = tag
					swWeight[s] = add
					return
				}
				if tag != 0 && armTag[s] == tag {
					if add > swWeight[s] {
						swWeight[s] = add
					}
					return
				}
				armTag[s] = 0
				nw := swWeight[s] + add
				if nw > 4096 {
					nw = 4096
				}
				swWeight[s] = nw
			}
			for ri, bid := range f.rpo {
				w := swWeight[bid]
				if w == 0 {
					continue
				}
				tag := armTag[bid]
				b := &f.blocks[bid]
				switch b.term {
				case irTermJump:
					addSucc(b.succ0, ri, tag, w)
				case irTermBranch:
					addSucc(b.succ0, ri, tag, w)
					addSucc(b.succ1, ri, tag, w)
				case irTermBrTable:
					seenEpoch++
					var k uint32
					cnt := func(t uint16) {
						if t != railIRNoBlock && int(t) < nBlocks && !coldTrap[t] && seenTgt[t] != seenEpoch {
							seenTgt[t] = seenEpoch
							k++
						}
					}
					for i := uint32(0); i < b.tableCount; i++ {
						cnt(f.tableTargets[b.tableStart+i])
					}
					cnt(b.succ0)
					armW := w
					split := k >= 4
					if split {
						armW = w / k
						if armW < 1 {
							armW = 1
						}
					}
					seenEpoch++
					prop := func(t uint16) {
						if t != railIRNoBlock && int(t) < nBlocks && !coldTrap[t] && seenTgt[t] != seenEpoch {
							seenTgt[t] = seenEpoch
							tTag := tag
							if split {
								nextArmTag++
								tTag = nextArmTag
							}
							addSucc(t, ri, tTag, armW)
						}
					}
					for i := uint32(0); i < b.tableCount; i++ {
						prop(f.tableTargets[b.tableStart+i])
					}
					prop(b.succ0)
				}
			}
		}
		csCallWeight = irArenaMakeNoZero[uint64](f.tmpArena, len(f.callSites))
		for ci, cs := range f.callSites {
			cb := f.nodes[cs.nodeID].block
			if coldTrap[cb] {
				csCallWeight[ci] = 0
			} else {
				w := 2 * depthWeight(cs.loopDepth)
				if swWeight != nil && swWeight[cb] > 0 && swWeight[cb] < 4096 {
					w = (w*uint64(swWeight[cb]) + 2048) / 4096
					if w == 0 {
						w = 1
					}
				}
				csCallWeight[ci] = w
			}
		}
	}

	allocateBank := func(isFloat bool, callerPool, calleePool []Reg) {
		type activeItem struct {
			ivIdx       int
			val         uint16
			end         int32
			pinnedUntil int32
			weight      uint64
			reg         Reg
		}
		var nodeUsesVal func(v, target uint16) bool
		nodeUsesVal = func(v, target uint16) bool {
			if v == railIRNoVal || int(v) >= nNodes {
				return false
			}
			if v == target {
				return true
			}
			if int(v) < len(f.fused) && f.fused[v] {
				fn := &f.nodes[v]
				if nodeUsesVal(fn.arg0, target) {
					return true
				}
				if fn.arg1 != railIRNoVal && fn.op != irI32Eqz && fn.op != irI64Eqz && nodeUsesVal(fn.arg1, target) {
					return true
				}
			}
			return false
		}
		usedAfterInBlock := func(bid uint16, afterPos int32, target uint16) bool {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal && nodeUsesVal(b.termCond, target) {
				return true
			}
			for j := len(b.nodes) - 1; j >= 0; j-- {
				nid := b.nodes[j]
				nd := &f.nodes[nid]
				if nd.pos <= afterPos {
					break
				}
				if nd.dead || nd.op.isConst() || (int(nid) < len(f.fused) && f.fused[nid]) {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						if nodeUsesVal(f.extraArgs[nd.arg0+k], target) {
							return true
						}
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
					if nodeUsesVal(nd.arg0, target) || nodeUsesVal(nd.arg1, target) || nodeUsesVal(nd.arg2, target) {
						return true
					}
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
				case irLoad:
					if nodeUsesVal(nd.arg0, target) || (nd.sub&irMemConstBaseFlag != 0 && nodeUsesVal(nd.arg2, target)) {
						return true
					}
				case irStore:
					if nodeUsesVal(nd.arg0, target) || nodeUsesVal(nd.arg1, target) || (nd.sub&irMemConstBaseFlag != 0 && nodeUsesVal(nd.arg2, target)) {
						return true
					}
				default:
					if nodeUsesVal(nd.arg0, target) {
						return true
					}
					if nd.arg1 != railIRNoVal && nd.op != irI32Eqz && nd.op != irI64Eqz && nd.op != irGlobalSet && nd.op != irSpillGap && nodeUsesVal(nd.arg1, target) {
						return true
					}
				}
			}
			return false
		}
		var activeBuf [32]activeItem
		active := activeBuf[:0]
		var usedMask regMask
		var regCount [16]int8

		hasHole := func(aVal uint16, ivStart, ivEnd int32, ivStartBlk uint16) bool {
			if !denseLiveness || phiCoalesced[aVal] || (gepBaseFanout != nil && gepBaseFanout[aVal] >= 3) {
				return false
			}
			c := valToCross[aVal]
			if c == railIRNoVal {
				return false
			}
			cWord := int(c >> 6)
			cBit := uint64(1) << (c & 63)
			startRI := rpoIdx[ivStartBlk]
			if startRI < 0 {
				return false
			}
			for startRI > 0 && f.blocks[f.rpo[startRI-1]].endPos > ivStart {
				startRI--
			}
			for ri := startRI; ri < len(f.rpo); ri++ {
				bid := f.rpo[ri]
				b := &f.blocks[bid]
				if b.startPos >= ivEnd {
					break
				}
				if b.endPos <= ivStart {
					continue
				}
				if f.nodes[aVal].block == bid {
					return false
				}
				bo := int(bid) * crossWords
				if (liveIn[bo+cWord]&cBit) != 0 || (liveOut[bo+cWord]&cBit) != 0 {
					return false
				}
			}
			return true
		}
		canReuseRegHole := func(r Reg, iv *irInterval) bool {
			if !denseLiveness {
				return false
			}
			if iv.isConst && valToCross[iv.val] != railIRNoVal {
				return false
			}
			ivBlk := f.nodes[iv.val].block
			found := false
			for ai := range active {
				if active[ai].reg == r {
					found = true
					if active[ai].pinnedUntil > iv.start || !hasHole(active[ai].val, iv.start, iv.end, ivBlk) {
						return false
					}
				}
			}
			return found
		}

		for idx := range f.intervals {
			iv := &f.intervals[idx]
			if iv.isFloat != isFloat {
				continue
			}
			// Expire finished intervals (<= allows dest to reuse dead operand reg & coalesce Phi backedges!).
			w := 0
			for _, a := range active {
				if a.end <= iv.start {
					regCount[a.reg]--
					if regCount[a.reg] == 0 {
						usedMask = usedMask.remove(a.reg)
					}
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
			pickedHole := false
			activeWeight := iv.weight
			// Try bidirectional Phi coalescing hint first.
			if tgt := phiTargetOf[iv.val]; tgt != railIRNoVal {
				if hr := f.nodes[tgt].physReg; hr != regNone && (!iv.crossCall || !clob.has(hr)) {
					if !usedMask.has(hr) {
						pick = hr
						if f.nodes[tgt].op == irPhi && f.blocks[f.nodes[tgt].block].isLoopHdr {
							// Preserve the loop-header Phi's spill-cost density on its coalesced
							// backedge continuation so short-lived temps do not evict it and
							// break backedge coalescing.
							tSpan := uint64(ivEnd[tgt] - ivStart[tgt] + 64)
							if tSpan > 256 {
								tSpan = 256
							}
							if tw := (valWeight[tgt] * 1024) / tSpan; tw > activeWeight {
								activeWeight = tw
							}
						}
					} else if regCount[hr] == 1 && f.nodes[tgt].op == irPhi && lastRealUse[tgt] <= iv.start {
						// Zero-move loop backedge Phi coalescing: tgt's last real use is at or
						// before iv.start (e.g. i_next = phi_i + 1) and tgt is not live-out of
						// iv's block. Reuse tgt's register directly!
						ivBlk := f.nodes[iv.val].block
						if valToCross != nil {
							tgtC := valToCross[tgt]
							if tgtC == railIRNoVal || (denseLiveness && (liveOut[int(ivBlk)*crossWords+int(tgtC>>6)]&(uint64(1)<<(tgtC&63))) == 0) {
							for ai := range active {
								if active[ai].val == tgt && active[ai].reg == hr {
									f.nodes[iv.val].physReg = hr
									// Shrink tgt's interval end to iv.start so a call at iv.start
									// does not treat dead tgt as live across the call!
									f.intervals[active[ai].ivIdx].end = iv.start
									if iv.end > active[ai].end {
										active[ai].end = iv.end
									}
									// Pin coalesced Phi register against eviction: tgt still holds hr,
									// so evicting iv.val and reassigning hr to another interval would clobber tgt!
									active[ai].weight = ^uint64(0)
									active[ai].pinnedUntil = active[ai].end
									active[ai].val = iv.val
									active[ai].ivIdx = idx
									phiCoalesced[tgt] = true
									phiCoalesced[iv.val] = true
									pick = hr
									break
								}
							}
							if pick != regNone {
								continue
							}
						}
						}
					} else if regCount[hr] == 1 && f.nodes[tgt].op == irPhi {
						// Same-block dead-Phi in-place coalescing for br_table/if-else backedges.
						ivBlk := f.nodes[iv.val].block
						blk := &f.blocks[ivBlk]
						if denseLiveness && iv.start >= blk.startPos && iv.end <= blk.endPos &&
							(valToCross[tgt] == railIRNoVal || (liveOut[int(ivBlk)*crossWords+int(valToCross[tgt]>>6)]&(uint64(1)<<(valToCross[tgt]&63))) == 0) &&
							!usedAfterInBlock(ivBlk, iv.start, tgt) {
							for ai := range active {
								if active[ai].val == tgt && active[ai].reg == hr && active[ai].end >= iv.end && active[ai].pinnedUntil <= iv.start {
									f.nodes[iv.val].physReg = hr
									active[ai].pinnedUntil = iv.end
									phiCoalesced[tgt] = true
									pick = hr
									break
								}
							}
							if pick != regNone {
								continue
							}
						}
					}
				}
			}
			if pick == regNone {
				if src := phiSourceOf[iv.val]; src != railIRNoVal {
					if hr := f.nodes[src].physReg; hr != regNone && (!iv.crossCall || !clob.has(hr)) {
						if !usedMask.has(hr) {
							pick = hr
						} else if canReuseRegHole(hr, iv) {
							pick = hr
							pickedHole = true
						}
					}
				}
			}
			if pick == regNone && iv.hintReg != regNone && !usedMask.has(iv.hintReg) && (!iv.crossCall || !clob.has(iv.hintReg)) {
				if isFloat || !excludeGP.has(iv.hintReg) {
					pick = iv.hintReg
				}
			}
			// Dead-operand register reuse: if arg0 just expired at iv.start, reuse its
			// register to minimize distinct register footprint and prologue/epilogue saves.
			if pick == regNone {
				nd := &f.nodes[iv.val]
				if nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes && nd.op != irPhi && nd.op != irCall && nd.op != irCallIndirect && nd.op != irParam && !nd.op.isConst() {
					if a0 := &f.nodes[nd.arg0]; a0.typ.isFloat() == isFloat && a0.physReg != regNone && !usedMask.has(a0.physReg) && (!iv.crossCall || !clob.has(a0.physReg)) {
						if isFloat || !excludeGP.has(a0.physReg) {
							pick = a0.physReg
						}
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
			tryHolePool := func(pool []Reg) Reg {
				if !denseLiveness {
					return regNone
				}
				for _, r := range pool {
					if usedMask.has(r) && (!iv.crossCall || !clob.has(r)) && canReuseRegHole(r, iv) {
						return r
					}
				}
				return regNone
			}
			if pick == regNone {
				pick = tryPool(callerPool)
			}
			// Prefer an already-saved free callee-saved register (0 extra prologue cost),
			// then a dead liveness hole in an already-used caller-saved register (0 extra
			// prologue cost & 0 extra clobbers), before allocating a brand-new CS register.
			if pick == regNone {
				curCS := f.usedCSGP
				if isFloat {
					curCS = f.usedCSFP
				}
				for _, r := range calleePool {
					if curCS.has(r) && !usedMask.has(r) && (!iv.crossCall || !clob.has(r)) {
						pick = r
						break
					}
				}
			}
			if pick == regNone {
				if r := tryHolePool(callerPool); r != regNone {
					pick = r
					pickedHole = true
				}
			}
			if pick == regNone {
				pick = tryPool(calleePool)
			}
			if pick == regNone {
				if r := tryHolePool(calleePool); r != regNone {
					pick = r
					pickedHole = true
				}
			}

			// Call-site caller-save: compute per-reg save/restore cost in a single
			// binary-searched pass over f.callSites in (iv.start, iv.end).
			var callCostByReg [32]uint64
			callCostDone := false
			computeCallCosts := func() {
				if callCostDone {
					return
				}
				callCostDone = true
				nCS := len(f.callSites)
				lo, hi := 0, nCS
				for lo < hi {
					mid := int(uint(lo+hi) >> 1)
					if f.callSites[mid].pos <= iv.start {
						lo = mid + 1
					} else {
						hi = mid
					}
				}
				for ci := lo; ci < nCS; ci++ {
					cs := f.callSites[ci]
					if cs.pos >= iv.end {
						break
					}
					if !valLiveAcrossCS(ci, iv.val) {
						continue
					}
					cMask := cs.clobGP
					if isFloat {
						cMask = cs.clobFP
					}
					wCall := csCallWeight[ci]
					if wCall == 0 {
						continue
					}
					for m := uint32(cMask); m != 0; m &= m - 1 {
						r := bits.TrailingZeros32(m)
						callCostByReg[r] += wCall
					}
				}
			}

			allowCallerSave := false
			ivOp := f.nodes[iv.val].op
			if pick == regNone && iv.crossCall && !iv.isConst && ivOp != irHostBase && ivOp != irHostConstBase {
				hasFreeCaller := false
				for _, r := range callerPool {
					if !usedMask.has(r) {
						hasFreeCaller = true
						break
					}
				}
				if hasFreeCaller {
					computeCallCosts()
					bestReg := regNone
					bestCost := valWeight[iv.val]
					for _, r := range callerPool {
						if usedMask.has(r) {
							continue
						}
						if c := callCostByReg[r]; c < bestCost {
							bestCost = c
							bestReg = r
						}
					}
					if bestReg != regNone {
						cheaperVictim := false
						for _, a := range active {
							if a.pinnedUntil > iv.start || regCount[a.reg] > 1 || clob.has(a.reg) {
								continue
							}
							if valWeight[a.val]*2 < bestCost && a.weight*2 < iv.weight {
								cheaperVictim = true
								break
							}
						}
						if !cheaperVictim {
							allowCallerSave = true
							pick = bestReg
						}
					}
				}
			}

			if pick != regNone {
				if pickedHole {
					holeShared[iv.val] = true
					for ai := range active {
						if active[ai].reg == pick {
							holeShared[active[ai].val] = true
							if iv.end > active[ai].pinnedUntil {
								active[ai].pinnedUntil = iv.end
							}
						}
					}
				}
				f.nodes[iv.val].physReg = pick
				regCount[pick]++
				usedMask = usedMask.add(pick)
				active = append(active, activeItem{ivIdx: idx, val: iv.val, end: iv.end, weight: activeWeight, reg: pick})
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
				if a.pinnedUntil > iv.start || regCount[a.reg] > 1 {
					continue
				}
				if iv.crossCall && !allowCallerSave && clob.has(a.reg) {
					continue
				}
				if a.weight < iv.weight || (a.weight == iv.weight && a.end > iv.end) {
					if bestVictim < 0 || a.weight < active[bestVictim].weight ||
						(a.weight == active[bestVictim].weight && a.end > active[bestVictim].end) {
						bestVictim = ai
					}
				}
			}
			// If no non-clobbered victim exists for a hot crossCall value, allow
			// evicting a much colder caller-saved interval when call-site save/restore
			// is cheaper than spilling iv.
			if bestVictim < 0 && iv.crossCall && !allowCallerSave && !iv.isConst && ivOp != irHostBase && ivOp != irHostConstBase {
				for ai, a := range active {
					if a.pinnedUntil > iv.start || regCount[a.reg] > 1 || !clob.has(a.reg) || a.weight*2 >= iv.weight {
						continue
					}
					computeCallCosts()
					if callCostByReg[a.reg] < valWeight[iv.val] {
						if bestVictim < 0 || a.weight < active[bestVictim].weight ||
							(a.weight == active[bestVictim].weight && a.end > active[bestVictim].end) {
							bestVictim = ai
						}
					}
				}
			}
			if bestVictim >= 0 {
				vItem := active[bestVictim]
				reg := vItem.reg
				f.nodes[vItem.val].physReg = regNone
				vIV := f.intervals[vItem.ivIdx]
				if vIV.isConst || canDemoteGlobalGet(vItem.val) {
					// Evicted constant or read-only global falls back to zero-spill-slot rematerialization!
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

			// Spill current interval (or rematerialize if constant or read-only global).
			f.nodes[iv.val].physReg = regNone
			if iv.isConst || canDemoteGlobalGet(iv.val) {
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

	// Second-chance spill reclamation: when a later hot loop evicts outer intervals
	// that occupied all registers during an earlier prefix, intervals spilled during
	// that prefix now have completely free register ranges. Reclaim them without
	// adding any call-site saves or evictions, using un-truncated ivEnd[] bounds.
	reclaimEvictedSpills := func(isFloat bool, callerPool, calleePool []Reg, spills *[]shared.HomeHull, spillVals *[]uint16) {
		nS := len(*spillVals)
		if nS == 0 {
			return
		}
		type ivSeg struct {
			start int32
			end   int32
		}
		var occ [16][]ivSeg
		valToIv := irArenaMake[int32](f.tmpArena, nNodes)
		for i := range valToIv {
			valToIv[i] = -1
		}
		for idx := range f.intervals {
			iv := &f.intervals[idx]
			if iv.isFloat != isFloat {
				continue
			}
			valToIv[iv.val] = int32(idx)
			r := f.nodes[iv.val].physReg
			if r != regNone && int(r) < len(occ) {
				end := iv.end
				if ivEnd[iv.val] > end {
					end = ivEnd[iv.val]
				}
				// f.intervals is sorted by start; coalesce overlapping segments on the fly.
				segs := occ[r]
				if n := len(segs); n > 0 && iv.start <= segs[n-1].end {
					if end > segs[n-1].end {
						segs[n-1].end = end
					}
				} else {
					occ[r] = append(segs, ivSeg{start: iv.start, end: end})
				}
			}
		}
		order := irArenaMake[int](f.tmpArena, nS)
		for i := 0; i < nS; i++ {
			order[i] = i
		}
		sv := *spillVals
		useSweep := nS > 512
		if useSweep {
			slices.SortFunc(order, func(a, b int) int {
				ia, ib := valToIv[sv[a]], valToIv[sv[b]]
				if ia < 0 || ib < 0 {
					return cmp.Compare(ib, ia)
				}
				return cmp.Compare(f.intervals[ia].start, f.intervals[ib].start)
			})
		} else {
			slices.SortFunc(order, func(a, b int) int {
				ia, ib := valToIv[sv[a]], valToIv[sv[b]]
				if ia < 0 || ib < 0 {
					return cmp.Compare(ib, ia)
				}
				wa, wb := f.intervals[ia].weight, f.intervals[ib].weight
				if wa != wb {
					return cmp.Compare(wb, wa)
				}
				sa := ivEnd[sv[a]] - f.intervals[ia].start
				sb := ivEnd[sv[b]] - f.intervals[ib].start
				return cmp.Compare(sa, sb)
			})
		}
		var sweepPtr [16]int
		var sweepAddedEnd [16]int32
		isFreeReg := func(r Reg, iv *irInterval, vEnd int32, clob regMask) bool {
			if (!isFloat && excludeGP.has(r)) || (iv.crossCall && clob.has(r)) {
				return false
			}
			segs := occ[r]
			if useSweep {
				if sweepAddedEnd[r] > iv.start {
					return false
				}
				p := sweepPtr[r]
				for p < len(segs) && segs[p].end <= iv.start {
					p++
				}
				sweepPtr[r] = p
				return p >= len(segs) || segs[p].start >= vEnd
			}
			// Binary search first segment with end > iv.start in disjoint sorted segs.
			lo, hi := 0, len(segs)
			for lo < hi {
				mid := int(uint(lo+hi) >> 1)
				if segs[mid].end <= iv.start {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
			return lo >= len(segs) || segs[lo].start >= vEnd
		}
		insertOcc := func(r Reg, start, end int32) {
			if useSweep {
				sweepAddedEnd[r] = end
				return
			}
			segs := occ[r]
			lo, hi := 0, len(segs)
			for lo < hi {
				mid := int(uint(lo+hi) >> 1)
				if segs[mid].start < start {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
			segs = append(segs, ivSeg{})
			copy(segs[lo+1:], segs[lo:])
			segs[lo] = ivSeg{start: start, end: end}
			occ[r] = segs
		}
		reclaimed := irArenaMake[bool](f.tmpArena, nS)
		anyReclaimed := false
		for _, si := range order {
			v := sv[si]
			ivIdx := valToIv[v]
			if ivIdx < 0 {
				continue
			}
			iv := &f.intervals[ivIdx]
			vEnd := iv.end
			if ivEnd[v] > vEnd {
				vEnd = ivEnd[v]
			}
			clob := iv.clobGP
			if isFloat {
				clob = iv.clobFP
			}
			pick := regNone
			for _, r := range callerPool {
				if isFreeReg(r, iv, vEnd, clob) {
					pick = r
					break
				}
			}
			if pick == regNone {
				curCS := f.usedCSGP
				if isFloat {
					curCS = f.usedCSFP
				}
				for _, r := range calleePool {
					if curCS.has(r) && isFreeReg(r, iv, vEnd, clob) {
						pick = r
						break
					}
				}
			}
			if pick == regNone && valWeight[v] >= 4 {
				for _, r := range calleePool {
					if isFreeReg(r, iv, vEnd, clob) {
						pick = r
						break
					}
				}
			}
			if pick != regNone {
				f.nodes[v].physReg = pick
				insertOcc(pick, iv.start, vEnd)
				if isFloat {
					if calleeSavedFP.has(pick) {
						f.usedCSFP = f.usedCSFP.add(pick)
					}
				} else if calleeSavedGP.has(pick) {
					f.usedCSGP = f.usedCSGP.add(pick)
				}
				reclaimed[si] = true
				anyReclaimed = true
			}
		}
		if anyReclaimed {
			sp := *spills
			w := 0
			for i := 0; i < nS; i++ {
				if reclaimed[i] {
					continue
				}
				sp[w] = sp[i]
				sp[w].HomeID = uint16(w)
				sv[w] = sv[i]
				w++
			}
			*spills = sp[:w]
			*spillVals = sv[:w]
		}
	}
	if !fastTier {
		reclaimEvictedSpills(false, gpCallerRegs, csGP, &gpSpills, &gpSpillVals)
		reclaimEvictedSpills(true, fpCallerRegs, csFP, &fpSpills, &fpSpillVals)
	}

	// Record live caller-saved registers that must be saved/restored around each call site
	// by walking sparse set bits of csLive (or O(N log C) interval scan when !denseLiveness).
	if len(f.callSites) > 0 {
		if denseLiveness {
			for ci := range f.callSites {
				cs := &f.callSites[ci]
				callNd := &f.nodes[cs.nodeID]
				callReg := callNd.physReg
				callFloat := callNd.typ.isFloat()
				noteCSLive := func(v uint16) {
					vNd := &f.nodes[v]
					r := vNd.physReg
					if r == regNone {
						return
					}
					vFloat := vNd.typ.isFloat()
					if callReg == r && callFloat == vFloat {
						return
					}
					if vFloat {
						if cs.clobFP.has(r) {
							cs.saveFP = cs.saveFP.add(r)
						}
					} else {
						if cs.clobGP.has(r) {
							cs.saveGP = cs.saveGP.add(r)
						}
					}
				}
				for _, v := range csLiveVals[csLiveOff[ci]:csLiveEnd[ci]] {
					noteCSLive(v)
				}
				if csExtra != nil {
					for _, v := range csExtra[ci] {
						noteCSLive(v)
					}
				}
			}
		} else {
			nCS := len(f.callSites)
			for idx := range f.intervals {
				iv := &f.intervals[idx]
				if !iv.crossCall {
					continue
				}
				vNd := &f.nodes[iv.val]
				r := vNd.physReg
				if r == regNone {
					continue
				}
				lo, hi := 0, nCS
				for lo < hi {
					mid := int(uint(lo+hi) >> 1)
					if f.callSites[mid].pos <= iv.start {
						lo = mid + 1
					} else {
						hi = mid
					}
				}
				vFloat := vNd.typ.isFloat()
				for ci := lo; ci < nCS && f.callSites[ci].pos < iv.end; ci++ {
					cs := &f.callSites[ci]
					callNd := &f.nodes[cs.nodeID]
					if callNd.physReg == r && callNd.typ.isFloat() == vFloat {
						continue
					}
					if vFloat {
						if cs.clobFP.has(r) {
							cs.saveFP = cs.saveFP.add(r)
						}
					} else {
						if cs.clobGP.has(r) {
							cs.saveGP = cs.saveGP.add(r)
						}
					}
				}
			}
		}
		for ci := range f.callSites {
			cs := &f.callSites[ci]
			n := cs.saveGP.count() + cs.saveFP.count()
			if n > 0 {
				if n > f.callSaveSlots {
					f.callSaveSlots = n
				}
				if f.callSiteOf == nil {
					f.callSiteOf = make(map[uint16]int, len(f.callSites))
				}
				f.callSiteOf[cs.nodeID] = ci
			}
		}
	}

	// RematDependent: demote spilled add/sub(reg, const) GEPs whose base register
	// stays live and preserved across the entire interval, and spilled store-free
	// constant-address loads ([RBX + disp32]) in guardMode.
	hasRematCand := false
	hasConstLoadCand := false
	for _, v := range gpSpillVals {
		op := f.nodes[v].op
		if op == irI32Add || op == irI32Sub || op == irI64Add || op == irI64Sub {
			hasRematCand = true
		} else if guardMode && op == irLoad && (f.nodes[v].sub == irMemI32 || f.nodes[v].sub == irMemI64) &&
			f.nodes[v].arg0 != railIRNoVal && int(f.nodes[v].arg0) < nNodes && f.nodes[f.nodes[v].arg0].op == irConstI32 {
			hasRematCand = true
			hasConstLoadCand = true
		}
	}
	if hasRematCand {
		noRemat := irArenaMake[bool](f.tmpArena, nNodes)
		for pi := range f.phis {
			p := &f.phis[pi]
			if f.nodes[p.valID].dead {
				continue
			}
			for k := uint16(0); k < p.inCount; k++ {
				if v := f.phiInputs[p.inStart+uint32(k)].val; v != railIRNoVal && int(v) < nNodes {
					noRemat[v] = true
				}
			}
		}
		type memWriteEntry struct {
			pos        int32
			hasConstEA bool
			ea         uint64
			sz         uint64
		}
		var memWrites []memWriteEntry
		maxUsePos := irArenaMake[int32](f.tmpArena, nNodes)
		otherBlkUse := irArenaMake[bool](f.tmpArena, nNodes)
		bumpUsePos := func(u uint16, p int32, useBlk uint16) {
			if u != railIRNoVal && int(u) < nNodes {
				if p > maxUsePos[u] {
					maxUsePos[u] = p
				}
				if f.nodes[u].block != useBlk {
					otherBlkUse[u] = true
				}
			}
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if hasConstLoadCand {
					switch nd.op {
					case irStore:
						mw := memWriteEntry{pos: nd.pos}
						if nd.sub&irMemFlagMask == 0 && nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes && f.nodes[nd.arg0].op == irConstI32 {
							mw.hasConstEA = true
							mw.ea = uint64(uint32(f.nodes[nd.arg0].imm64)) + uint64(nd.imm32)
							mw.sz = uint64(irMemSizeBytes(nd.sub))
						}
						memWrites = append(memWrites, mw)
					case irCall, irCallIndirect, irMemCopy, irMemFill, irMemVecAddI32, irMemGrow:
						memWrites = append(memWrites, memWriteEntry{pos: nd.pos})
					}
				}
				useP := nd.pos
				if int(nid) < len(f.fused) && f.fused[nid] {
					// Fused nodes are emitted at their consumer's position inside bid.
					useP = b.endPos
				}
				if nd.op == irCall || nd.op == irCallIndirect {
					for k := uint16(0); k < nd.arg1; k++ {
						bumpUsePos(f.extraArgs[nd.arg0+k], useP, bid)
					}
				} else if !nd.op.isConst() {
					bumpUsePos(nd.arg0, useP, bid)
					if nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						bumpUsePos(nd.arg1, useP, bid)
					}
					if nd.op == irSelect || nd.op == irMemCopy || nd.op == irMemFill || nd.op == irMemScanI32 || nd.op == irMemVecAddI32 || ((nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0) {
						bumpUsePos(nd.arg2, useP, bid)
					}
				}
				if nd.op == irCall || nd.op == irCallIndirect {
					for k := uint16(0); k < nd.arg1; k++ {
						if v := f.extraArgs[nd.arg0+k]; v != railIRNoVal && int(v) < nNodes {
							noRemat[v] = true
						}
					}
				} else if nd.op == irCopy || nd.op == irSpillGap {
					if nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes {
						noRemat[nd.arg0] = true
					}
				}
			}
			if b.termCond != railIRNoVal {
				bumpUsePos(b.termCond, b.endPos, bid)
			}
		}
		hasAliasingMemWrite := func(ea, sz uint64, lo, hi int32) bool {
			// memWrites is sorted ascending by pos (RPO order).
			l, r := 0, len(memWrites)
			for l < r {
				m := int(uint(l+r) >> 1)
				if memWrites[m].pos < lo {
					l = m + 1
				} else {
					r = m
				}
			}
			for ; l < len(memWrites) && memWrites[l].pos <= hi; l++ {
				mw := memWrites[l]
				if !mw.hasConstEA || !(mw.ea+mw.sz <= ea || ea+sz <= mw.ea) {
					return true
				}
			}
			return false
		}
		finalEnd := irArenaMake[int32](f.tmpArena, nNodes)
		for idx := range f.intervals {
			iv := &f.intervals[idx]
			finalEnd[iv.val] = iv.end
		}
		w := 0
		for i, v := range gpSpillVals {
			nd := &f.nodes[v]
			canRemat := false
			if !noRemat[v] && (nd.op == irI32Add || nd.op == irI32Sub || nd.op == irI64Add || nd.op == irI64Sub) &&
				nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal &&
				int(nd.arg0) < nNodes && int(nd.arg1) < nNodes {
				bNd := &f.nodes[nd.arg0]
				cNd := &f.nodes[nd.arg1]
				if !bNd.dead && bNd.physReg != regNone && cNd.op.isConst() {
					immOK := nd.op == irI32Add || nd.op == irI32Sub
					if !immOK {
						d64 := int64(cNd.imm64)
						if nd.op == irI64Sub {
							d64 = -d64
						}
						immOK = d64 >= -0x7FFF_FFFF && d64 <= 0x7FFF_FFFF
					}
					if immOK {
						if !phiCoalesced[nd.arg0] && !holeShared[nd.arg0] &&
							(bNd.op == irParam || (bNd.op != irPhi && f.blocks[bNd.block].loopDepth == 0)) &&
							finalEnd[nd.arg0] >= finalEnd[v] {
							callSafe := true
							if len(f.callSites) > 0 && !(calleeSavedABI && calleeSavedGP.has(bNd.physReg)) {
								for ci, cs := range f.callSites {
									if valLiveAcrossCS(ci, v) && cs.clobGP.has(bNd.physReg) {
										if !valLiveAcrossCS(ci, nd.arg0) {
											callSafe = false
											break
										}
									}
								}
							}
							canRemat = callSafe
						} else if !otherBlkUse[v] && maxUsePos[v] > nd.pos {
							// Same-block rematerialization: safe even for loop Phis/loop-local
							// bases whenever bNd.physReg is not overwritten between nd.pos and
							// maxUsePos[v] inside nd.block.
							sameSafe := true
							blk := &f.blocks[nd.block]
							for _, unid := range blk.nodes {
								un := &f.nodes[unid]
								if un.dead || un.pos <= nd.pos {
									continue
								}
								if un.pos > maxUsePos[v] {
									break
								}
								if !un.remat && !un.typ.isFloat() && un.physReg == bNd.physReg {
									sameSafe = false
									break
								}
								switch un.op {
								case irCall, irCallIndirect, irSpillGap, irReloadGap,
									irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32, irMemGrow:
									sameSafe = false
								}
								if !sameSafe {
									break
								}
							}
							canRemat = sameSafe
						}
					}
				}
			} else if hasConstLoadCand && !noRemat[v] && nd.op == irLoad &&
				(nd.sub == irMemI32 || nd.sub == irMemI64) &&
				nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes && f.nodes[nd.arg0].op == irConstI32 &&
				finalEnd[v] > nd.pos && finalEnd[v] <= maxUsePos[v] {
				ea := uint64(uint32(f.nodes[nd.arg0].imm64)) + uint64(nd.imm32)
				sz := uint64(4)
				if nd.sub == irMemI64 {
					sz = 8
				}
				if ea <= 0x7FFF_FFFF && ea+sz <= f.memMinBytes && !hasAliasingMemWrite(ea, sz, nd.pos, finalEnd[v]) {
					canRemat = true
				}
			}
			if canRemat {
				nd.remat = true
				nd.homeSlot = railIRNoSlot
				continue
			}
			gpSpills[w] = gpSpills[i]
			gpSpills[w].HomeID = uint16(w)
			gpSpillVals[w] = v
			w++
		}
		gpSpills = gpSpills[:w]
		gpSpillVals = gpSpillVals[:w]
	}

	// Pack spill slots via O(H log H) Switchyard PackHomeHulls, coalescing
	// non-overlapping spilled Phi/input HomeHulls first to eliminate [RSP]->[RSP] copies!
	packCoalesced := func(spills []shared.HomeHull, spillVals []uint16, baseSlot int) int {
		nS := len(spills)
		if nS == 0 {
			return 0
		}
		if nS < 4 || len(f.phis) == 0 {
			slots, totalBytes := shared.PackHomeHulls(spills)
			for i, s := range slots {
				f.nodes[spillVals[i]].homeSlot = int16(baseSlot + int(s.Offset/8))
			}
			return int(totalBytes / 8)
		}
		pMark := f.tmpArena.Mark()
		defer f.tmpArena.Rewind(pMark)
		spillIdx := irArenaMakeNoZero[int32](f.tmpArena, nNodes)
		for i := range spillIdx {
			spillIdx[i] = -1
		}
		parent := irArenaMakeNoZero[int32](f.tmpArena, nS)
		hStart := irArenaMakeNoZero[uint32](f.tmpArena, nS)
		hEnd := irArenaMakeNoZero[uint32](f.tmpArena, nS)
		for i := 0; i < nS; i++ {
			spillIdx[spillVals[i]] = int32(i)
			parent[i] = int32(i)
			hStart[i] = spills[i].StartInst
			hEnd[i] = spills[i].EndInst
		}
		find := func(x int32) int32 {
			for parent[x] != x {
				parent[x] = parent[parent[x]]
				x = parent[x]
			}
			return x
		}
		mergedAny := false
		for pi := range f.phis {
			p := &f.phis[pi]
			if f.nodes[p.valID].dead {
				continue
			}
			psi := spillIdx[p.valID]
			if psi < 0 {
				continue
			}
			for k := uint16(0); k < p.inCount; k++ {
				v := f.phiInputs[p.inStart+uint32(k)].val
				if v == railIRNoVal || int(v) >= nNodes {
					continue
				}
				vsi := spillIdx[v]
				if vsi < 0 {
					continue
				}
				rp, rv := find(psi), find(vsi)
				if rp == rv {
					continue
				}
				if hEnd[rp] <= hStart[rv] || hEnd[rv] <= hStart[rp] {
					parent[rv] = rp
					if hStart[rv] < hStart[rp] {
						hStart[rp] = hStart[rv]
					}
					if hEnd[rv] > hEnd[rp] {
						hEnd[rp] = hEnd[rv]
					}
					mergedAny = true
				}
			}
		}
		if !mergedAny {
			slots, totalBytes := shared.PackHomeHulls(spills)
			for i, s := range slots {
				f.nodes[spillVals[i]].homeSlot = int16(baseSlot + int(s.Offset/8))
			}
			return int(totalBytes / 8)
		}
		rootMap := irArenaMakeNoZero[int32](f.tmpArena, nS)
		mergedHulls := irArenaCap[shared.HomeHull](f.tmpArena, nS)
		for i := 0; i < nS; i++ {
			if parent[i] == int32(i) {
				rootMap[i] = int32(len(mergedHulls))
				mergedHulls = append(mergedHulls, shared.HomeHull{
					HomeID:    uint16(len(mergedHulls)),
					StartInst: hStart[i],
					EndInst:   hEnd[i],
					Width:     8,
				})
			}
		}
		slots, totalBytes := shared.PackHomeHulls(mergedHulls)
		for i := 0; i < nS; i++ {
			r := find(int32(i))
			s := slots[rootMap[r]]
			f.nodes[spillVals[i]].homeSlot = int16(baseSlot + int(s.Offset/8))
		}
		return int(totalBytes / 8)
	}
	// Coalesce loop-interior merge Phis (both register-allocated and spilled)
	// into their loop-header Phi's homeSlot (or register when header Phi is in
	// a register and merge Phi is spilled) when the bypass edge passes the header
	// Phi unchanged. Eliminates hot critical-edge copy trampolines and redundant
	// backedge stack-to-stack copies!
	type bypassCoalescePair struct {
		mPhi uint16
		hPhi uint16
	}
	mBlkSuccsSafe := func(mBlkID, hBlkID uint16) bool {
		mBlk := &f.blocks[mBlkID]
		mRPO := rpoIdx[mBlkID]
		checkSucc := func(s uint16) bool {
			return s == railIRNoBlock || s == hBlkID || (int(s) < len(rpoIdx) && rpoIdx[s] > mRPO)
		}
		switch mBlk.term {
		case irTermJump:
			return checkSucc(mBlk.succ0)
		case irTermBranch:
			return checkSucc(mBlk.succ0) && checkSucc(mBlk.succ1)
		case irTermBrTable:
			if !checkSucc(mBlk.succ0) {
				return false
			}
			for k := uint32(0); k < mBlk.tableCount; k++ {
				if !checkSucc(f.tableTargets[mBlk.tableStart+k]) {
					return false
				}
			}
			return true
		default:
			return true
		}
	}
	runBypassCoalesce := func(spills []shared.HomeHull, spillVals []uint16) ([]shared.HomeHull, []uint16, []bypassCoalescePair) {
		var pairs []bypassCoalescePair
		if !f.hasAnyLoop || len(spills) == 0 || len(f.phis) == 0 {
			return spills, spillVals, nil
		}
		spillIdx := irArenaMakeNoZero[int32](f.tmpArena, nNodes)
		for i := range spillIdx {
			spillIdx[i] = -1
		}
		for i, v := range spillVals {
			spillIdx[v] = int32(i)
		}
		var candH []uint16
		var candM []uint16
		var candEnd []int32
		seenM := make(map[uint16]bool, 8)
		seenH := make(map[uint16]bool, 8)
		for _, hPhi := range spillVals {
			hNd := &f.nodes[hPhi]
			if hNd.dead || hNd.op != irPhi || !f.blocks[hNd.block].isLoopHdr || seenH[hPhi] {
				continue
			}
			hdrRPO := rpoIdx[hNd.block]
			if hdrRPO < 0 {
				continue
			}
			hPd := &f.phis[hNd.arg0]
			for k := uint16(0); k < hPd.inCount; k++ {
				inp := f.phiInputs[hPd.inStart+uint32(k)]
				if inp.val == railIRNoVal || int(inp.val) >= nNodes || rpoIdx[inp.pred] < hdrRPO {
					continue
				}
				mPhi := inp.val
				if seenM[mPhi] || mPhi == hPhi {
					continue
				}
				mNd := &f.nodes[mPhi]
				if mNd.dead || mNd.op != irPhi || mNd.typ != hNd.typ {
					continue
				}
				mAlreadySpilled := mNd.physReg == regNone && spillIdx[mPhi] >= 0
				if mNd.physReg == regNone && !mAlreadySpilled {
					continue
				}
				mBlkID := mNd.block
				mBlk := &f.blocks[mBlkID]
				if mBlk.isLoopHdr || mBlk.loopDepth != f.blocks[hNd.block].loopDepth || rpoIdx[mBlkID] <= hdrRPO {
					continue
				}
				if !mBlkSuccsSafe(mBlkID, hNd.block) {
					continue
				}
				// Require mPhi to have hPhi as one of its inputs (bypass edge).
				mPd := &f.phis[mNd.arg0]
				hasBypass := false
				for mk := uint16(0); mk < mPd.inCount; mk++ {
					if f.phiInputs[mPd.inStart+uint32(mk)].val == hPhi {
						hasBypass = true
						break
					}
				}
				if !hasBypass {
					continue
				}
				// For register-allocated mPhi, require mPhi not used inside mBlk itself
				// (otherwise demoting it to stack adds a reload inside mBlk).
				// For already-spilled mPhi, coalescing homeSlots adds zero reloads.
				if !mAlreadySpilled {
					usedInM := mBlk.termCond == mPhi
					if !usedInM {
						for _, nid := range mBlk.nodes {
							un := &f.nodes[nid]
							if un.dead {
								continue
							}
							if un.op == irCall || un.op == irCallIndirect {
								for ak := uint16(0); ak < un.arg1; ak++ {
									if f.extraArgs[un.arg0+ak] == mPhi {
										usedInM = true
										break
									}
								}
								if un.op == irCallIndirect && un.arg2 == mPhi {
									usedInM = true
								}
							} else if un.arg0 == mPhi || un.arg1 == mPhi || un.arg2 == mPhi {
								usedInM = true
							}
							if usedInM {
								break
							}
						}
					}
					if usedInM {
						continue
					}
				}
				seenM[mPhi] = true
				seenH[hPhi] = true
				candH = append(candH, hPhi)
				candM = append(candM, mPhi)
				candEnd = append(candEnd, 0)
				break
			}
		}
		if len(candH) == 0 {
			return spills, spillVals, nil
		}
		for idx := range f.intervals {
			iv := &f.intervals[idx]
			for ci, mPhi := range candM {
				if iv.val == mPhi && iv.end > candEnd[ci] {
					candEnd[ci] = iv.end
				}
			}
		}
		// Verify each candidate hPhi has NO uses at rpoIdx >= rpoIdx[mBlk]
		// other than as an input of mPhi itself.
		badCand := make([]bool, len(candH))
		candMap := make(map[uint16][]int, len(candH))
		for ci, hPhi := range candH {
			candMap[hPhi] = append(candMap[hPhi], ci)
		}
		checkHUse := func(v uint16, useBlk uint16, phiTarget uint16) {
			cis, ok := candMap[v]
			if !ok {
				return
			}
			ur := rpoIdx[useBlk]
			for _, ci := range cis {
				if badCand[ci] {
					continue
				}
				if phiTarget == candM[ci] {
					continue
				}
				if ur >= rpoIdx[f.nodes[candM[ci]].block] {
					badCand[ci] = true
				}
			}
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				checkHUse(b.termCond, bid, railIRNoVal)
			}
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					if v := f.phiInputs[pd.inStart+uint32(k)].val; v != railIRNoVal {
						checkHUse(v, bid, pnid)
					}
				}
			}
			for _, nid := range b.nodes {
				un := &f.nodes[nid]
				if un.dead {
					continue
				}
				if un.op == irCall || un.op == irCallIndirect {
					for ak := uint16(0); ak < un.arg1; ak++ {
						if v := f.extraArgs[un.arg0+ak]; v != railIRNoVal {
							checkHUse(v, bid, railIRNoVal)
						}
					}
					if un.op == irCallIndirect && un.arg2 != railIRNoVal {
						checkHUse(un.arg2, bid, railIRNoVal)
					}
				} else {
					if un.arg0 != railIRNoVal {
						checkHUse(un.arg0, bid, railIRNoVal)
					}
					if un.arg1 != railIRNoVal {
						checkHUse(un.arg1, bid, railIRNoVal)
					}
					if un.arg2 != railIRNoVal {
						checkHUse(un.arg2, bid, railIRNoVal)
					}
				}
			}
		}
		var dropped []bool
		for ci := range candH {
			if badCand[ci] {
				continue
			}
			hPhi, mPhi := candH[ci], candM[ci]
			hIdx := spillIdx[hPhi]
			if uint32(candEnd[ci]+1) > spills[hIdx].EndInst {
				spills[hIdx].EndInst = uint32(candEnd[ci] + 1)
			}
			if mIdx := spillIdx[mPhi]; mIdx >= 0 {
				if spills[mIdx].EndInst > spills[hIdx].EndInst {
					spills[hIdx].EndInst = spills[mIdx].EndInst
				}
				if dropped == nil {
					dropped = make([]bool, len(spills))
				}
				dropped[mIdx] = true
			}
			f.nodes[mPhi].physReg = regNone
			pairs = append(pairs, bypassCoalescePair{mPhi: mPhi, hPhi: hPhi})
		}
		if dropped != nil {
			w := 0
			for i := range spills {
				if dropped[i] {
					continue
				}
				spills[w] = spills[i]
				spills[w].HomeID = uint16(w)
				spillVals[w] = spillVals[i]
				w++
			}
			spills = spills[:w]
			spillVals = spillVals[:w]
		}
		return spills, spillVals, pairs
	}
	// Dual case: when loop-header Phi hPhi is in a register r and loop-bypass
	// merge Phi mPhi is spilled (and mPhi's sole use is hPhi's backedge input
	// from mBlk), promote mPhi into r if r is unallocated/unclobbered across mBlk.
	promoteBypassToHeaderReg := func(spills []shared.HomeHull, spillVals []uint16, isFloat bool) ([]shared.HomeHull, []uint16) {
		if !f.hasAnyLoop || len(spills) == 0 || len(f.phis) == 0 {
			return spills, spillVals
		}
		spillIdx := irArenaMakeNoZero[int32](f.tmpArena, nNodes)
		for i := range spillIdx {
			spillIdx[i] = -1
		}
		for i, v := range spillVals {
			spillIdx[v] = int32(i)
		}
		var candH, candM []uint16
		seenM := make(map[uint16]bool, 8)
		seenH := make(map[uint16]bool, 8)
		for _, bid := range f.rpo {
			hb := &f.blocks[bid]
			if !hb.isLoopHdr {
				continue
			}
			hdrRPO := rpoIdx[bid]
			for _, hPhi := range hb.phis {
				hNd := &f.nodes[hPhi]
				if hNd.dead || hNd.remat || hNd.physReg == regNone || hNd.typ.isFloat() != isFloat || holeShared[hPhi] || seenH[hPhi] {
					continue
				}
				hPd := &f.phis[hNd.arg0]
				for k := uint16(0); k < hPd.inCount; k++ {
					inp := f.phiInputs[hPd.inStart+uint32(k)]
					if inp.val == railIRNoVal || int(inp.val) >= nNodes || rpoIdx[inp.pred] < hdrRPO {
						continue
					}
					mPhi := inp.val
					if seenM[mPhi] || mPhi == hPhi || spillIdx[mPhi] < 0 {
						continue
					}
					mNd := &f.nodes[mPhi]
					if mNd.dead || mNd.op != irPhi || mNd.physReg != regNone || mNd.typ != hNd.typ {
						continue
					}
					mBlkID := mNd.block
					mBlk := &f.blocks[mBlkID]
					if mBlk.isLoopHdr || mBlk.loopDepth != hb.loopDepth || rpoIdx[mBlkID] <= hdrRPO || !mBlkSuccsSafe(mBlkID, bid) {
						continue
					}
					mPd := &f.phis[mNd.arg0]
					hasBypass := false
					for mk := uint16(0); mk < mPd.inCount; mk++ {
						if f.phiInputs[mPd.inStart+uint32(mk)].val == hPhi {
							hasBypass = true
							break
						}
					}
					if !hasBypass {
						continue
					}
					// Check no call in mPhi's live range if hNd.physReg is caller-saved.
					csPool := calleeSavedGP
					if isFloat {
						csPool = calleeSavedFP
					}
					mStart := mBlk.startPos
					mEnd := mBlk.endPos
					if ivEnd[mPhi] > mEnd {
						mEnd = ivEnd[mPhi]
					}
					if !csPool.has(hNd.physReg) {
						hasCall := false
						for _, cs := range f.callSites {
							if cs.pos >= mStart && cs.pos <= mEnd {
								hasCall = true
								break
							}
						}
						if hasCall {
							continue
						}
					}
					seenM[mPhi] = true
					seenH[hPhi] = true
					candH = append(candH, hPhi)
					candM = append(candM, mPhi)
					break
				}
			}
		}
		if len(candH) == 0 {
			return spills, spillVals
		}
		badCand := make([]bool, len(candH))
		candHMap := make(map[uint16]int, len(candH))
		candMMap := make(map[uint16]int, len(candM))
		candMStart := make([]int32, len(candH))
		candMEnd := make([]int32, len(candH))
		for ci := range candH {
			candHMap[candH[ci]] = ci
			candMMap[candM[ci]] = ci
			mb := &f.blocks[f.nodes[candM[ci]].block]
			candMStart[ci] = mb.startPos
			candMEnd[ci] = mb.endPos
			if ivEnd[candM[ci]] > candMEnd[ci] {
				candMEnd[ci] = ivEnd[candM[ci]]
			}
		}
		// Reject if hPhi used at >= rpoIdx[mBlk] other than mPhi, OR if mPhi
		// is used before mBlk in RPO other than as hPhi's backedge input from mBlk.
		checkUse := func(v uint16, useBlk uint16, phiTarget uint16, phiPred uint16) {
			if v != railIRNoVal && int(v) < nNodes && f.nodes[v].remat && !f.nodes[v].op.isConst() && f.nodes[v].arg0 != railIRNoVal {
				base := f.nodes[v].arg0
				if ci, ok := candHMap[base]; ok && !badCand[ci] {
					if rpoIdx[useBlk] >= rpoIdx[f.nodes[candM[ci]].block] {
						badCand[ci] = true
					}
				}
			}
			if ci, ok := candHMap[v]; ok && !badCand[ci] {
				if phiTarget != candM[ci] && rpoIdx[useBlk] >= rpoIdx[f.nodes[candM[ci]].block] {
					badCand[ci] = true
				}
			}
			if ci, ok := candMMap[v]; ok && !badCand[ci] {
				mBlkID := f.nodes[candM[ci]].block
				if !(phiTarget == candH[ci] && phiPred == mBlkID) && rpoIdx[useBlk] < rpoIdx[mBlkID] {
					badCand[ci] = true
				}
			}
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				checkUse(b.termCond, bid, railIRNoVal, railIRNoBlock)
			}
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					in := f.phiInputs[pd.inStart+uint32(k)]
					if in.val != railIRNoVal {
						checkUse(in.val, bid, pnid, in.pred)
					}
				}
			}
			for _, nid := range b.nodes {
				un := &f.nodes[nid]
				if un.dead {
					continue
				}
				if un.op == irCall || un.op == irCallIndirect {
					for ak := uint16(0); ak < un.arg1; ak++ {
						if v := f.extraArgs[un.arg0+ak]; v != railIRNoVal {
							checkUse(v, bid, railIRNoVal, railIRNoBlock)
						}
					}
					if un.op == irCallIndirect && un.arg2 != railIRNoVal {
						checkUse(un.arg2, bid, railIRNoVal, railIRNoBlock)
					}
				} else {
					if un.arg0 != railIRNoVal {
						checkUse(un.arg0, bid, railIRNoVal, railIRNoBlock)
					}
					if un.arg1 != railIRNoVal {
						checkUse(un.arg1, bid, railIRNoVal, railIRNoBlock)
					}
					if un.arg2 != railIRNoVal {
						checkUse(un.arg2, bid, railIRNoVal, railIRNoBlock)
					}
				}
			}
		}
		// Verify no other live interval uses hPhi's physReg across mBlk.
		for idx := range f.intervals {
			iv := &f.intervals[idx]
			if iv.isFloat != isFloat {
				continue
			}
			r := f.nodes[iv.val].physReg
			if r == regNone {
				continue
			}
			for ci := range candH {
				if badCand[ci] {
					continue
				}
				hPhi, mPhi := candH[ci], candM[ci]
				if iv.val == hPhi || iv.val == mPhi || r != f.nodes[hPhi].physReg {
					continue
				}
				if iv.end >= candMStart[ci] && iv.start <= candMEnd[ci] {
					badCand[ci] = true
				}
			}
		}
		var dropped []bool
		type regSpan struct{ s, e int32 }
		usedRegSpans := make(map[Reg][]regSpan, len(candH))
		for ci := range candH {
			if badCand[ci] {
				continue
			}
			hPhi, mPhi := candH[ci], candM[ci]
			r := f.nodes[hPhi].physReg
			ms, me := candMStart[ci], candMEnd[ci]
			conflict := false
			for _, sp := range usedRegSpans[r] {
				if sp.e >= ms && sp.s <= me {
					conflict = true
					break
				}
			}
			if conflict {
				continue
			}
			usedRegSpans[r] = append(usedRegSpans[r], regSpan{ms, me})
			f.nodes[mPhi].physReg = r
			f.nodes[mPhi].homeSlot = railIRNoSlot
			if dropped == nil {
				dropped = make([]bool, len(spills))
			}
			dropped[spillIdx[mPhi]] = true
		}
		if dropped != nil {
			w := 0
			for i := range spills {
				if dropped[i] {
					continue
				}
				spills[w] = spills[i]
				spills[w].HomeID = uint16(w)
				spillVals[w] = spillVals[i]
				w++
			}
			spills = spills[:w]
			spillVals = spillVals[:w]
		}
		return spills, spillVals
	}
	gpSpills, gpSpillVals = promoteBypassToHeaderReg(gpSpills, gpSpillVals, false)
	fpSpills, fpSpillVals = promoteBypassToHeaderReg(fpSpills, fpSpillVals, true)
	var bypassPairsGP, bypassPairsFP []bypassCoalescePair
	gpSpills, gpSpillVals, bypassPairsGP = runBypassCoalesce(gpSpills, gpSpillVals)
	fpSpills, fpSpillVals, bypassPairsFP = runBypassCoalesce(fpSpills, fpSpillVals)
	f.numSpillGP = packCoalesced(gpSpills, gpSpillVals, 0)
	for _, bp := range bypassPairsGP {
		f.nodes[bp.mPhi].homeSlot = f.nodes[bp.hPhi].homeSlot
	}
	f.numSpillFP = packCoalesced(fpSpills, fpSpillVals, f.numSpillGP)
	for _, bp := range bypassPairsFP {
		f.nodes[bp.mPhi].homeSlot = f.nodes[bp.hPhi].homeSlot
	}

	// Post-regalloc backedge/merge Phi-def coalescing to eliminate edge MOVs.
	if !denseLiveness {
		var realCSGP, realCSFP regMask
		for i := range f.nodes {
			nd := &f.nodes[i]
			if nd.dead || nd.physReg == regNone || (i < len(f.fused) && f.fused[i]) {
				continue
			}
			if nd.typ.isFloat() {
				if calleeSavedFP.has(nd.physReg) {
					realCSFP = realCSFP.add(nd.physReg)
				}
			} else if calleeSavedGP.has(nd.physReg) && !excludeGP.has(nd.physReg) {
				realCSGP = realCSGP.add(nd.physReg)
			}
		}
		f.usedCSGP = realCSGP
		f.usedCSFP = realCSFP
		f.computeLoopLiveMasks()
		return nil
	}
	if len(f.phis) > 0 {
		f.coalesceEdgePhiDefs(liveIn, valToCross, crossToVal, crossWords, rpoIdx, nil, nil)
	}

	// Fill register holes for block-local spilled values before loop promotions.
	if f.numSpillGP > 0 || f.numSpillFP > 0 {
		f.fillBlockHoleRegisters(liveIn, liveOut, valToCross, crossToVal, crossWords, gpCallerRegs, csGP, fpCallerRegs, csFP, calleeSavedGP, calleeSavedFP)
	}

	// Post-regalloc loop-invariant spill promotion into unused loop registers,
	// followed by live-through register lending (first for loop Phis/body values
	// before edge-Phi coalescing, then for remaining spilled loop invariants
	// after coalescing so newly created preheader copies never race with stale liveness).
	if f.hasAnyLoop && (f.numSpillGP > 0 || f.numSpillFP > 0) {
		lentBlkGP := irArenaMake[regMask](f.tmpArena, nBlocks)
		lentBlkFP := irArenaMake[regMask](f.tmpArena, nBlocks)
		f.promoteSpilledLoopValues(liveIn, liveOut, crossToVal, crossWords, rpoIdx, effDepth, gpCallerRegs, csGP, fpCallerRegs, csFP, calleeSavedGP, calleeSavedFP, lentBlkGP, lentBlkFP)
		if f.lendLoopRegisters(liveIn, liveOut, valToCross, crossToVal, crossWords, rpoIdx, gpCallerRegs, csGP, fpCallerRegs, csFP, calleeSavedGP, calleeSavedFP, lentBlkGP, lentBlkFP, false) {
			if len(f.phis) > 0 {
				f.coalesceEdgePhiDefs(liveIn, valToCross, crossToVal, crossWords, rpoIdx, lentBlkGP, lentBlkFP)
			}
		}
		f.lendLoopRegisters(liveIn, liveOut, valToCross, crossToVal, crossWords, rpoIdx, gpCallerRegs, csGP, fpCallerRegs, csFP, calleeSavedGP, calleeSavedFP, lentBlkGP, lentBlkFP, true)
	}
	// Recompute exact callee-saved register usage after evictions and coalescing
	// so evicted/coalesced phantom registers are never saved/restored in prologues.
	{
		var realCSGP, realCSFP regMask
		for i := range f.nodes {
			nd := &f.nodes[i]
			if nd.dead || nd.physReg == regNone || (i < len(f.fused) && f.fused[i]) {
				continue
			}
			if nd.typ.isFloat() {
				if calleeSavedFP.has(nd.physReg) {
					realCSFP = realCSFP.add(nd.physReg)
				}
			} else if calleeSavedGP.has(nd.physReg) && !excludeGP.has(nd.physReg) {
				realCSGP = realCSGP.add(nd.physReg)
			}
		}
		f.usedCSGP = realCSGP
		f.usedCSFP = realCSFP
	}
	if (f.numSpillGP > 0 || f.numSpillFP > 0) && (len(f.rpo) <= 256 || (f.lazyCompile && len(f.rpo) <= 2048)) {
		f.assignAltSpillHomes(calleeSavedGP, calleeSavedFP, excludeGP, hasSSE41, hasBMI2)
	}
	// Record exact live GP/FP register masks for candidate 1-block self-loop headers
	// while f.intervals is still live in tmpArena (used by tryEmitSIMDArrayPreLoop).
	f.computeLoopLiveMasks()
	return nil
}

func (f *irFunc) computeLoopLiveMasks() {
	if !f.hasAnyLoop {
		return
	}
	type loopSpan struct {
		bi       uint16
		startPos int32
		endPos   int32
		lgp      regMask
		lfp      regMask
		entryFP  regMask
	}
	var loopsBuf [32]loopSpan
	loops := loopsBuf[:0]
	for bi := range f.blocks {
		b := &f.blocks[bi]
		b.loopLiveGP = 0
		b.loopLiveFP = 0
		b.loopEntryFP = 0
		if !b.isLoopHdr {
			continue
		}
		startPos := b.startPos
		endPos := b.endPos
		for _, p := range b.preds {
			if int(p) >= len(f.blocks) {
				continue
			}
			pb := &f.blocks[p]
			if pb.startPos >= b.startPos && pb.endPos > endPos {
				endPos = pb.endPos
			}
		}
		loops = append(loops, loopSpan{bi: uint16(bi), startPos: startPos, endPos: endPos})
	}
	if len(loops) == 0 {
		return
	}
	// Sort loops by startPos (insertion sort; usually already nearly sorted by block/RPO order).
	for i := 1; i < len(loops); i++ {
		cur := loops[i]
		j := i - 1
		for j >= 0 && loops[j].startPos > cur.startPos {
			loops[j+1] = loops[j]
			j--
		}
		loops[j+1] = cur
	}
	// Precompute prefix max endPos so interval overlap search skips non-overlapping prefixes.
	var maxEndBuf [32]int32
	var prefixMaxEnd []int32
	if len(loops) <= len(maxEndBuf) {
		prefixMaxEnd = maxEndBuf[:len(loops)]
	} else {
		prefixMaxEnd = make([]int32, len(loops))
	}
	var runMax int32
	for i := range loops {
		if loops[i].endPos > runMax {
			runMax = loops[i].endPos
		}
		prefixMaxEnd[i] = runMax
	}

	var maxIvVal uint16
	for idx := range f.intervals {
		if f.intervals[idx].val > maxIvVal {
			maxIvVal = f.intervals[idx].val
		}
	}
	nodeMasks := func(nid uint16) (gp, fp, efp regMask, ok bool) {
		if int(nid) >= len(f.nodes) {
			return 0, 0, 0, false
		}
		nd := &f.nodes[nid]
		if nd.dead {
			return 0, 0, 0, false
		}
		if nd.physReg != regNone {
			if nd.typ.isFloat() {
				fp = fp.add(nd.physReg)
				efp = efp.add(nd.physReg)
			} else {
				gp = gp.add(nd.physReg)
			}
		}
		if int(nid) < len(f.altHomes) {
			ah := f.altHomes[nid]
			if ah.kind != irAltNone {
				if ah.kind == irAltHi32 {
					gp = gp.add(ah.reg)
				} else {
					fp = fp.add(ah.reg)
					efp = efp.add(ah.reg)
				}
			}
		}
		return gp, fp, efp, (gp | fp | efp) != 0
	}

	// Single scan over f.intervals.
	for idx := range f.intervals {
		iv := &f.intervals[idx]
		if iv.start > runMax {
			continue
		}
		gp, fp, efp, ok := nodeMasks(iv.val)
		if !ok {
			continue
		}
		vnd := &f.nodes[iv.val]
		alwaysEntry := vnd.op == irPhi || vnd.pos == 0
		lo, hi := 0, len(loops)
		for lo < hi {
			mid := (lo + hi) >> 1
			if prefixMaxEnd[mid] < iv.start {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		for li := lo; li < len(loops); li++ {
			lp := &loops[li]
			if lp.startPos > iv.end {
				break
			}
			if lp.endPos >= iv.start {
				lp.lgp |= gp
				lp.lfp |= fp
				if alwaysEntry || vnd.block != lp.bi {
					lp.entryFP |= efp
				}
			}
		}
	}

	// Single scan over f.nodes.
	var globalGP, globalFP, globalEntryFP regMask
	for i := range f.nodes {
		nd := &f.nodes[i]
		if nd.dead || nd.op.isConst() {
			continue
		}
		gp, fp, efp, ok := nodeMasks(uint16(i))
		if !ok {
			continue
		}
		if nd.pos == 0 || nd.op == irPhi {
			globalGP |= gp
			globalFP |= fp
			globalEntryFP |= efp
			continue
		}
		if uint16(i) > maxIvVal {
			globalGP |= gp
			globalFP |= fp
			if efp != 0 {
				for li := range loops {
					if nd.block != loops[li].bi {
						loops[li].entryFP |= efp
					}
				}
			}
			continue
		}
		if nd.pos > runMax {
			continue
		}
		// Binary search first loop with prefixMaxEnd >= nd.pos, then scan while startPos <= nd.pos.
		lo, hi := 0, len(loops)
		for lo < hi {
			mid := (lo + hi) >> 1
			if prefixMaxEnd[mid] < nd.pos {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		for li := lo; li < len(loops); li++ {
			lp := &loops[li]
			if lp.startPos > nd.pos {
				break
			}
			if lp.endPos >= nd.pos {
				lp.lgp |= gp
				lp.lfp |= fp
				if nd.block != lp.bi {
					lp.entryFP |= efp
				}
			}
		}
	}
	for li := range loops {
		lp := &loops[li]
		b := &f.blocks[lp.bi]
		b.loopLiveGP = lp.lgp | globalGP
		b.loopLiveFP = lp.lfp | globalFP
		b.loopEntryFP = lp.entryFP | globalEntryFP
	}
}

func (f *irFunc) coalesceEdgePhiDefs(liveIn []uint64, valToCross, crossToVal []uint16, words int, rpoIdx []int, lentBlkGP, lentBlkFP []regMask) {
	nNodes := len(f.nodes)
	testLiveIn := func(bid, v uint16) bool {
		if bid == railIRNoBlock || rpoIdx[bid] < 0 || v == railIRNoVal || int(v) >= nNodes {
			return false
		}
		if int(v) >= len(valToCross) {
			return true
		}
		c := valToCross[v]
		if c == railIRNoVal {
			return false
		}
		return liveIn[int(bid)*words+int(c)/64]&(1<<(c&63)) != 0
	}
	liveInRegs := func(bid uint16) (gp, fp regMask) {
		if bid == railIRNoBlock || rpoIdx[bid] < 0 {
			return 0, 0
		}
		bo := int(bid) * words
		for w := 0; w < words; w++ {
			for m := liveIn[bo+w]; m != 0; m &= m - 1 {
				v := int(crossToVal[w*64+bits.TrailingZeros64(m)])
				if v >= nNodes {
					continue
				}
				nd := &f.nodes[v]
				if nd.physReg != regNone {
					if nd.typ.isFloat() {
						fp = fp.add(nd.physReg)
					} else {
						gp = gp.add(nd.physReg)
					}
				} else if nd.remat && !nd.op.isConst() && nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes {
					if br := f.nodes[nd.arg0].physReg; br != regNone {
						gp = gp.add(br)
					}
				}
			}
		}
		return gp, fp
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if len(b.nodes) == 0 && len(b.phis) == 0 {
			continue
		}
		var targetSucc, otherSucc uint16 = railIRNoBlock, railIRNoBlock
		switch b.term {
		case irTermJump:
			targetSucc = b.succ0
		case irTermBranch:
			if b.succ0 != railIRNoBlock && f.blocks[b.succ0].isLoopHdr {
				targetSucc, otherSucc = b.succ0, b.succ1
			} else if b.succ1 != railIRNoBlock && f.blocks[b.succ1].isLoopHdr {
				targetSucc, otherSucc = b.succ1, b.succ0
			} else if b.succ0 != railIRNoBlock && len(f.blocks[b.succ0].phis) > 0 {
				targetSucc, otherSucc = b.succ0, b.succ1
			} else if b.succ1 != railIRNoBlock && len(f.blocks[b.succ1].phis) > 0 {
				targetSucc, otherSucc = b.succ1, b.succ0
			}
		default:
			continue
		}
		if targetSucc == railIRNoBlock || rpoIdx[targetSucc] < 0 || len(f.blocks[targetSucc].phis) == 0 {
			continue
		}
		sb := &f.blocks[targetSucc]

		var phiSrcMap map[uint16]uint16
		var multiFeed map[uint16]bool
		for _, pnid := range sb.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.physReg == regNone {
				continue
			}
			p := &f.phis[pnd.arg0]
			for i := uint16(0); i < p.inCount; i++ {
				inp := f.phiInputs[p.inStart+uint32(i)]
				if inp.pred != bid || inp.val == railIRNoVal || int(inp.val) >= nNodes {
					continue
				}
				src := &f.nodes[inp.val]
				if src.dead || src.block != bid || src.physReg == pnd.physReg {
					continue
				}
				if src.physReg == regNone && (src.homeSlot == railIRNoSlot || src.remat) {
					continue
				}
				if src.op.isConst() || src.op == irParam || src.op == irCall || src.op == irCallIndirect {
					continue
				}
				if src.op == irPhi && b.isLoopHdr {
					continue
				}
				if phiSrcMap == nil {
					phiSrcMap = make(map[uint16]uint16, 4)
				}
				if _, dup := phiSrcMap[inp.val]; dup {
					if multiFeed == nil {
						multiFeed = make(map[uint16]bool, 2)
					}
					multiFeed[inp.val] = true
				} else {
					phiSrcMap[inp.val] = pnid
				}
			}
		}
		if len(phiSrcMap) == 0 {
			continue
		}

		forbGP, forbFP := liveInRegs(targetSucc)
		if lentBlkGP != nil && !sb.isLoopHdr && int(targetSucc) < len(lentBlkGP) {
			forbGP |= lentBlkGP[targetSucc]
			forbFP |= lentBlkFP[targetSucc]
		}
		if otherSucc != railIRNoBlock && rpoIdx[otherSucc] >= 0 {
			ogp, ofp := liveInRegs(otherSucc)
			forbGP |= ogp
			forbFP |= ofp
			if lentBlkGP != nil && int(otherSucc) < len(lentBlkGP) {
				forbGP |= lentBlkGP[otherSucc]
				forbFP |= lentBlkFP[otherSucc]
			}
			for _, pnid := range f.blocks[otherSucc].phis {
				if f.nodes[pnid].dead {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					inp := f.phiInputs[p.inStart+uint32(i)]
					if inp.pred == bid && inp.val != railIRNoVal && int(inp.val) < nNodes {
						sn := &f.nodes[inp.val]
						if sn.physReg != regNone {
							if sn.typ.isFloat() {
								forbFP = forbFP.add(sn.physReg)
							} else {
								forbGP = forbGP.add(sn.physReg)
							}
						}
						delete(phiSrcMap, inp.val)
					}
				}
			}
		}
		if len(phiSrcMap) == 0 {
			continue
		}

		var afterGP, afterFP regMask
		var noteValReg func(v uint16, depth int)
		noteValReg = func(v uint16, depth int) {
			if v == railIRNoVal || int(v) >= nNodes {
				return
			}
			vn := &f.nodes[v]
			if vn.physReg != regNone {
				if vn.typ.isFloat() {
					afterFP = afterFP.add(vn.physReg)
				} else {
					afterGP = afterGP.add(vn.physReg)
				}
			} else if vn.remat && !vn.op.isConst() && vn.arg0 != railIRNoVal && int(vn.arg0) < nNodes {
				if br := f.nodes[vn.arg0].physReg; br != regNone {
					afterGP = afterGP.add(br)
				}
			}
			if depth < 8 && vn.block == bid && ((int(v) < len(f.fused) && f.fused[v]) || (depth == 0 && (vn.op.isCompare() || vn.op == irI32Shl || vn.op == irI64Shl))) {
				noteValReg(vn.arg0, depth+1)
				if vn.arg1 != railIRNoVal && vn.op != irI32Eqz && vn.op != irI64Eqz {
					noteValReg(vn.arg1, depth+1)
				}
				if vn.op == irSelect && vn.arg2 != railIRNoVal {
					noteValReg(vn.arg2, depth+1)
				}
			}
		}
		if b.termCond != railIRNoVal {
			noteValReg(b.termCond, 0)
		}

		hitBarrier := false
		for j := len(b.nodes) - 1; j >= 0; j-- {
			nid := b.nodes[j]
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || (int(nid) < len(f.fused) && f.fused[nid]) {
				continue
			}
			if nd.op == irCall || nd.op == irCallIndirect || nd.op == irMemCopy || nd.op == irMemFill || nd.op == irMemVecAddI32 || nd.op == irMemGrow {
				hitBarrier = true
				break
			}
			if pnid, ok := phiSrcMap[nid]; ok && !multiFeed[nid] && !testLiveIn(targetSucc, nid) && !testLiveIn(otherSucc, nid) {
				targetReg := f.nodes[pnid].physReg
				isFP := nd.typ.isFloat()
				conflict := false
				if isFP {
					conflict = forbFP.has(targetReg) || afterFP.has(targetReg)
				} else {
					conflict = forbGP.has(targetReg) || afterGP.has(targetReg)
				}
				if !conflict {
					for _, opn := range sb.phis {
						if opn == pnid || f.nodes[opn].dead {
							continue
						}
						if f.nodes[opn].physReg == targetReg && f.nodes[opn].typ.isFloat() == isFP {
							conflict = true
							break
						}
						op := &f.phis[f.nodes[opn].arg0]
						for i := uint16(0); i < op.inCount; i++ {
							inp := f.phiInputs[op.inStart+uint32(i)]
							if inp.pred == bid && inp.val != railIRNoVal && int(inp.val) < nNodes {
								sn := &f.nodes[inp.val]
								if sn.physReg == targetReg && sn.typ.isFloat() == isFP {
									conflict = true
									break
								}
							}
						}
						if conflict {
							break
						}
					}
				}
				if !conflict {
					nd.physReg = targetReg
					nd.homeSlot = railIRNoSlot
				}
			}
			if nd.physReg != regNone {
				if nd.typ.isFloat() {
					afterFP = afterFP.add(nd.physReg)
				} else {
					afterGP = afterGP.add(nd.physReg)
				}
			}
			switch nd.op {
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
				noteValReg(nd.arg0, 0)
				noteValReg(nd.arg1, 0)
				noteValReg(nd.arg2, 0)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
			case irLoad:
				noteValReg(nd.arg0, 0)
				if nd.sub&irMemConstBaseFlag != 0 && nd.arg2 != railIRNoVal {
					noteValReg(nd.arg2, 0)
				}
			case irStore:
				noteValReg(nd.arg0, 0)
				noteValReg(nd.arg1, 0)
				if nd.sub&irMemConstBaseFlag != 0 && nd.arg2 != railIRNoVal {
					noteValReg(nd.arg2, 0)
				}
			default:
				noteValReg(nd.arg0, 0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap {
					noteValReg(nd.arg1, 0)
				}
			}
		}
		if !hitBarrier && len(b.phis) > 0 && !b.isLoopHdr {
			inGP, inFP := liveInRegs(bid)
			if lentBlkGP != nil && int(bid) < len(lentBlkGP) {
				inGP |= lentBlkGP[bid]
				inFP |= lentBlkFP[bid]
			}
			var phiGP, phiFP regMask
			for _, pid := range b.phis {
				p := &f.nodes[pid]
				if !p.dead && p.physReg != regNone {
					if p.typ.isFloat() {
						phiFP = phiFP.add(p.physReg)
					} else {
						phiGP = phiGP.add(p.physReg)
					}
				}
			}
			for _, pid := range b.phis {
				pnid, ok := phiSrcMap[pid]
				if !ok || multiFeed[pid] || testLiveIn(targetSucc, pid) || testLiveIn(otherSucc, pid) {
					continue
				}
				nd := &f.nodes[pid]
				targetReg := f.nodes[pnid].physReg
				isFP := nd.typ.isFloat()
				conflict := false
				if isFP {
					conflict = forbFP.has(targetReg) || afterFP.has(targetReg) || inFP.has(targetReg) || phiFP.has(targetReg)
				} else {
					conflict = forbGP.has(targetReg) || afterGP.has(targetReg) || inGP.has(targetReg) || phiGP.has(targetReg)
				}
				if !conflict {
					for _, opn := range sb.phis {
						if opn == pnid || f.nodes[opn].dead {
							continue
						}
						if f.nodes[opn].physReg == targetReg && f.nodes[opn].typ.isFloat() == isFP {
							conflict = true
							break
						}
						op := &f.phis[f.nodes[opn].arg0]
						for i := uint16(0); i < op.inCount; i++ {
							inp := f.phiInputs[op.inStart+uint32(i)]
							if inp.pred == bid && inp.val != railIRNoVal && int(inp.val) < nNodes {
								sn := &f.nodes[inp.val]
								if sn.physReg == targetReg && sn.typ.isFloat() == isFP {
									conflict = true
									break
								}
							}
						}
						if conflict {
							break
						}
					}
				}
				if !conflict {
					nd.physReg = targetReg
					nd.homeSlot = railIRNoSlot
					if isFP {
						phiFP = phiFP.add(targetReg)
					} else {
						phiGP = phiGP.add(targetReg)
					}
				}
			}
		}
	}
}

func (f *irFunc) promoteSpilledLoopValues(
	liveIn, liveOut []uint64, crossToVal []uint16, words int, rpoIdx []int, effDepth []uint8,
	gpCallerRegs, csGP, fpCallerRegs, csFP []Reg,
	calleeSavedGP, calleeSavedFP regMask,
	promoGP, promoFP []regMask,
) {
	nOrigNodes := len(f.nodes)
	nBlocks := len(f.blocks)
	if f.numSpillGP == 0 && f.numSpillFP == 0 {
		hasNonRematConst := false
		for i := range f.nodes {
			nd := &f.nodes[i]
			if !nd.dead && !nd.remat && nd.physReg == regNone && nd.op.isConst() {
				hasNonRematConst = true
				break
			}
		}
		if !hasNonRematConst {
			return
		}
	}
	pMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(pMark)

	var csByNode []int32
	if len(f.callSites) > 0 && len(f.raCSByNode) >= nOrigNodes {
		csByNode = f.raCSByNode
	}

	type loopHdrEntry struct {
		ri     int
		endRPO int
		bid    uint16
		depth  uint8
	}
	var hdrs []loopHdrEntry
	for ri, bid := range f.rpo {
		if b := &f.blocks[bid]; b.isLoopHdr {
			endRPO := ri
			for _, p := range b.preds {
				if rpoIdx[p] > endRPO {
					endRPO = rpoIdx[p]
				}
			}
			if b.loopEndBlk != railIRNoBlock && rpoIdx[b.loopEndBlk] > endRPO {
				endRPO = rpoIdx[b.loopEndBlk]
			}
			hdrs = append(hdrs, loopHdrEntry{ri: ri, endRPO: endRPO, bid: bid, depth: b.loopDepth})
		}
	}
	if len(hdrs) == 0 {
		return
	}
	slices.SortFunc(hdrs, func(a, b loopHdrEntry) int {
		if c := cmp.Compare(b.depth, a.depth); c != 0 {
			return c
		}
		if c := cmp.Compare(a.endRPO-a.ri, b.endRPO-b.ri); c != 0 {
			return c
		}
		return cmp.Compare(a.ri, b.ri)
	})

	inLoop := irArenaMake[bool](f.tmpArena, nBlocks)
	var loopBlks []uint16
	var loopCalls []int
	var liveBuf [64]uint64
	var loopLive []uint64
	if words <= len(liveBuf) {
		loopLive = liveBuf[:words]
	} else {
		loopLive = irArenaMake[uint64](f.tmpArena, words)
	}
	useCounts := make(map[uint16]int, 16)
	remap := make(map[uint16]uint16, 8)
	seenPhiBlk := irArenaMake[uint32](f.tmpArena, nBlocks)
	var phiEpoch uint32

	for _, he := range hdrs {
		ri := he.ri
		hdrID := he.bid
		hdr := &f.blocks[hdrID]
		endRPO := ri
		for _, p := range hdr.preds {
			if rpoIdx[p] > endRPO {
				endRPO = rpoIdx[p]
			}
		}
		if hdr.loopEndBlk != railIRNoBlock && rpoIdx[hdr.loopEndBlk] > endRPO {
			endRPO = rpoIdx[hdr.loopEndBlk]
		}
		if endRPO <= ri {
			continue
		}

		loopBlks = loopBlks[:0]
		for j := ri; j <= endRPO; j++ {
			b := f.rpo[j]
			if f.blocks[b].loopDepth >= hdr.loopDepth {
				inLoop[b] = true
				loopBlks = append(loopBlks, b)
			}
		}
		maxLoopBlks := 512
		if f.lazyCompile {
			maxLoopBlks = 1024
		}
		if len(loopBlks) > maxLoopBlks {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			continue
		}

		reducible := true
		hasEntry, hasBack := false, false
		for _, p := range hdr.preds {
			if rpoIdx[p] < 0 {
				continue
			}
			if inLoop[p] {
				hasBack = true
			} else {
				hasEntry = true
			}
		}
		if !hasEntry || !hasBack {
			reducible = false
		}
		if reducible {
			for _, bid := range loopBlks {
				if bid == hdrID {
					continue
				}
				for _, p := range f.blocks[bid].preds {
					if rpoIdx[p] >= 0 && !inLoop[p] {
						reducible = false
						break
					}
				}
				if !reducible {
					break
				}
			}
		}

		if reducible {
			var bodyUsedGP, bodyUsedFP regMask
			var callClobGP, callClobFP regMask
			loopCalls = loopCalls[:0]
			hasUnknownCall := false
			hotUncondCalls := 0
			allCallsColdExit := true
			hdrEff := effDepth[hdrID]

			addValReg := func(v int) {
				if v >= len(f.nodes) {
					return
				}
				nd := &f.nodes[v]
				if nd.physReg != regNone {
					if nd.typ.isFloat() {
						bodyUsedFP = bodyUsedFP.add(nd.physReg)
					} else {
						bodyUsedGP = bodyUsedGP.add(nd.physReg)
					}
				} else if nd.remat && !nd.op.isConst() && nd.arg0 != railIRNoVal && int(nd.arg0) < len(f.nodes) {
					if br := f.nodes[nd.arg0].physReg; br != regNone {
						bodyUsedGP = bodyUsedGP.add(br)
					}
				}
			}
			for w := 0; w < words; w++ {
				loopLive[w] = 0
			}
			for _, bid := range loopBlks {
				b := &f.blocks[bid]
				bodyUsedGP |= promoGP[bid]
				bodyUsedFP |= promoFP[bid]
				bo := int(bid) * words
				for w := 0; w < words; w++ {
					loopLive[w] |= liveIn[bo+w] | liveOut[bo+w]
				}
				for _, nid := range b.phis {
					if !f.nodes[nid].dead {
						addValReg(int(nid))
					}
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead {
						continue
					}
					addValReg(int(nid))
					switch nd.op {
					case irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr,
						irI64Shl, irI64ShrS, irI64ShrU, irI64Rotl, irI64Rotr:
						if nd.arg1 != railIRNoVal && int(nd.arg1) < len(f.nodes) && !f.nodes[nd.arg1].op.isConst() {
							bodyUsedGP = bodyUsedGP.add(RCX)
						}
					case irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32, irMemGrow:
						bodyUsedGP = bodyUsedGP.add(RDI).add(RSI).add(RCX)
					case irCallIndirect:
						bodyUsedGP = bodyUsedGP.add(RCX)
					}
					if nd.op == irCall || nd.op == irCallIndirect {
						ci := -1
						if int(nid) < len(csByNode) {
							ci = int(csByNode[nid])
						}
						if ci >= 0 {
							callClobGP |= f.callSites[ci].clobGP
							callClobFP |= f.callSites[ci].clobFP
							loopCalls = append(loopCalls, ci)
							if effDepth[bid] > 0 {
								allCallsColdExit = false
							}
							if bid == hdrID || (len(loopBlks) <= 2 && effDepth[bid] >= hdrEff) {
								hotUncondCalls++
							}
						} else {
							callClobGP = ^regMask(0)
							callClobFP = ^regMask(0)
							hasUnknownCall = true
						}
					}
				}
			}
			for w := 0; w < words; w++ {
				for m := loopLive[w]; m != 0; m &= m - 1 {
					addValReg(int(crossToVal[w*64+bits.TrailingZeros64(m)]))
				}
			}

			usedGP := bodyUsedGP | callClobGP
			usedFP := bodyUsedFP | callClobFP
			var freeGPBuf, freeFPBuf [16]Reg
			freeGP := freeGPBuf[:0]
			freeFP := freeFPBuf[:0]
			for _, r := range gpCallerRegs {
				if !usedGP.has(r) {
					freeGP = append(freeGP, r)
				}
			}
			for _, r := range csGP {
				if !usedGP.has(r) {
					freeGP = append(freeGP, r)
				}
			}
			for _, r := range fpCallerRegs {
				if !usedFP.has(r) {
					freeFP = append(freeFP, r)
				}
			}
			for _, r := range csFP {
				if !usedFP.has(r) {
					freeFP = append(freeFP, r)
				}
			}

			var csSaveGPBuf, csSaveFPBuf [16]Reg
			csSaveGP := csSaveGPBuf[:0]
			csSaveFP := csSaveFPBuf[:0]
			minCallSaveUses := 0
			if len(loopCalls) > 0 && !hasUnknownCall && allCallsColdExit && len(loopCalls) <= 64 {
				minCallSaveUses = 1
			}
			if minCallSaveUses > 0 {
				for _, r := range gpCallerRegs {
					if !bodyUsedGP.has(r) && callClobGP.has(r) {
						csSaveGP = append(csSaveGP, r)
					}
				}
				for _, r := range fpCallerRegs {
					if !bodyUsedFP.has(r) && callClobFP.has(r) {
						csSaveFP = append(csSaveFP, r)
					}
				}
			}

			if len(freeGP) > 0 || len(freeFP) > 0 || len(csSaveGP) > 0 || len(csSaveFP) > 0 {
				clear(useCounts)
				noteCand := func(v uint16) {
					if v == railIRNoVal || int(v) >= nOrigNodes {
						return
					}
					nd := &f.nodes[v]
					if nd.dead || nd.remat || nd.physReg != regNone || (nd.homeSlot == railIRNoSlot && !nd.op.isConst()) {
						return
					}
					if inLoop[nd.block] {
						return
					}
					if nd.op != irParam && (rpoIdx[nd.block] < 0 || rpoIdx[nd.block] >= ri) {
						return
					}
					useCounts[v]++
				}
				phiEpoch++
				var phiBlksBuf [32]uint16
				phiBlks := phiBlksBuf[:0]
				markPhiBlk := func(s uint16) {
					if s != railIRNoBlock && int(s) < nBlocks && len(f.blocks[s].phis) > 0 && seenPhiBlk[s] != phiEpoch {
						seenPhiBlk[s] = phiEpoch
						phiBlks = append(phiBlks, s)
					}
				}
				for _, bid := range loopBlks {
					b := &f.blocks[bid]
					if b.termCond != railIRNoVal {
						noteCand(b.termCond)
					}
					switch b.term {
					case irTermJump:
						markPhiBlk(b.succ0)
					case irTermBranch:
						markPhiBlk(b.succ0)
						markPhiBlk(b.succ1)
					case irTermBrTable:
						markPhiBlk(b.succ0)
						for k := uint32(0); k < b.tableCount; k++ {
							markPhiBlk(f.tableTargets[b.tableStart+k])
						}
					}
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if nd.dead || nd.op.isConst() {
							continue
						}
						switch nd.op {
						case irCall, irCallIndirect:
							for k := uint16(0); k < nd.arg1; k++ {
								noteCand(f.extraArgs[nd.arg0+k])
							}
						case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
							noteCand(nd.arg0)
							noteCand(nd.arg1)
							noteCand(nd.arg2)
						case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
						case irLoad:
							noteCand(nd.arg0)
							if nd.sub&irMemConstBaseFlag != 0 && nd.arg2 != railIRNoVal {
								noteCand(nd.arg2)
							}
						case irStore:
							noteCand(nd.arg0)
							noteCand(nd.arg1)
							if nd.sub&irMemConstBaseFlag != 0 && nd.arg2 != railIRNoVal {
								noteCand(nd.arg2)
							}
						case irI32DivS, irI32DivU, irI32RemS, irI32RemU, irI64DivS, irI64DivU, irI64RemS, irI64RemU:
							noteCand(nd.arg0)
							if nd.arg1 != railIRNoVal && !f.nodes[nd.arg1].op.isConst() {
								noteCand(nd.arg1)
							}
						default:
							noteCand(nd.arg0)
							if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
								noteCand(nd.arg1)
							}
						}
					}
				}
				for _, sbid := range phiBlks {
					for _, phiNID := range f.blocks[sbid].phis {
						if f.nodes[phiNID].dead {
							continue
						}
						p := &f.phis[f.nodes[phiNID].arg0]
						for k := uint16(0); k < p.inCount; k++ {
							inp := f.phiInputs[p.inStart+uint32(k)]
							if inp.pred != railIRNoBlock && inLoop[inp.pred] {
								noteCand(inp.val)
							}
						}
					}
				}

				if len(useCounts) > 0 {
					type cand struct {
						v   uint16
						cnt int
					}
					cands := make([]cand, 0, len(useCounts))
					for v, cnt := range useCounts {
						cands = append(cands, cand{v: v, cnt: cnt})
					}
					slices.SortFunc(cands, func(a, b cand) int {
						if c := cmp.Compare(b.cnt, a.cnt); c != 0 {
							return c
						}
						return cmp.Compare(a.v, b.v)
					})

					clear(remap)
					origPhiCount := len(f.phis)
					gpIdx, fpIdx := 0, 0
					csGPIdx, csFPIdx := 0, 0
					for _, c := range cands {
						if len(f.nodes) >= railIRMaxNodes-1 {
							break
						}
						vNd := &f.nodes[c.v]
						var r Reg = regNone
						needsCallSave := false
						if vNd.typ.isFloat() {
							if fpIdx < len(freeFP) {
								r = freeFP[fpIdx]
								fpIdx++
							} else if csFPIdx < len(csSaveFP) && c.cnt >= minCallSaveUses {
								r = csSaveFP[csFPIdx]
								csFPIdx++
								needsCallSave = true
							}
						} else {
							if gpIdx < len(freeGP) {
								r = freeGP[gpIdx]
								gpIdx++
							} else if csGPIdx < len(csSaveGP) && c.cnt >= minCallSaveUses {
								r = csSaveGP[csGPIdx]
								csGPIdx++
								needsCallSave = true
							}
						}
						if r == regNone {
							continue
						}

						newID := uint16(len(f.nodes))
						phiIdx := uint16(len(f.phis))
						inStart := uint32(len(f.phiInputs))
						var inCount uint16
						for _, p := range hdr.preds {
							if rpoIdx[p] < 0 {
								continue
							}
							val := c.v
							if inLoop[p] {
								val = newID
							}
							f.phiInputs = append(f.phiInputs, irPhiInput{pred: p, val: val})
							inCount++
						}
						f.phis = append(f.phis, irPhiDesc{
							valID:   newID,
							block:   hdrID,
							inStart: inStart,
							inCount: inCount,
						})
						f.nodes = append(f.nodes, irNode{
							op:       irPhi,
							typ:      vNd.typ,
							block:    hdrID,
							arg0:     phiIdx,
							arg1:     railIRNoVal,
							arg2:     railIRNoVal,
							physReg:  r,
							homeSlot: railIRNoSlot,
							pos:      hdr.startPos,
						})
						if len(f.fused) > 0 {
							f.fused = append(f.fused, false)
						}
						hdr.phis = append(hdr.phis, newID)
						if vNd.typ.isFloat() {
							if calleeSavedFP.has(r) {
								f.usedCSFP = f.usedCSFP.add(r)
							}
							for _, bid := range loopBlks {
								promoFP[bid] = promoFP[bid].add(r)
							}
						} else {
							if calleeSavedGP.has(r) {
								f.usedCSGP = f.usedCSGP.add(r)
							}
							for _, bid := range loopBlks {
								promoGP[bid] = promoGP[bid].add(r)
							}
						}
						if needsCallSave {
							for _, ci := range loopCalls {
								cs := &f.callSites[ci]
								added := false
								if vNd.typ.isFloat() {
									if cs.clobFP.has(r) {
										cs.saveFP = cs.saveFP.add(r)
										added = true
									}
								} else {
									if cs.clobGP.has(r) {
										cs.saveGP = cs.saveGP.add(r)
										added = true
									}
								}
								if added {
									n := cs.saveGP.count() + cs.saveFP.count()
									if n > f.callSaveSlots {
										f.callSaveSlots = n
									}
									if f.callSiteOf == nil {
										f.callSiteOf = make(map[uint16]int, len(f.callSites))
									}
									f.callSiteOf[cs.nodeID] = ci
								}
							}
						}
						remap[c.v] = newID
					}

					if len(remap) > 0 {
						subVal := func(v uint16) uint16 {
							if nv, ok := remap[v]; ok {
								return nv
							}
							return v
						}
						for _, bid := range loopBlks {
							b := &f.blocks[bid]
							if b.termCond != railIRNoVal {
								b.termCond = subVal(b.termCond)
							}
							for _, nid := range b.nodes {
								nd := &f.nodes[nid]
								if nd.dead || nd.op.isConst() {
									continue
								}
								switch nd.op {
								case irCall, irCallIndirect:
									for k := uint16(0); k < nd.arg1; k++ {
										f.extraArgs[nd.arg0+k] = subVal(f.extraArgs[nd.arg0+k])
									}
								case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
									nd.arg0 = subVal(nd.arg0)
									nd.arg1 = subVal(nd.arg1)
									nd.arg2 = subVal(nd.arg2)
								case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
								case irLoad:
									nd.arg0 = subVal(nd.arg0)
									if nd.sub&irMemConstBaseFlag != 0 && nd.arg2 != railIRNoVal {
										nd.arg2 = subVal(nd.arg2)
									}
								case irStore:
									nd.arg0 = subVal(nd.arg0)
									nd.arg1 = subVal(nd.arg1)
									if nd.sub&irMemConstBaseFlag != 0 && nd.arg2 != railIRNoVal {
										nd.arg2 = subVal(nd.arg2)
									}
								case irI32DivS, irI32DivU, irI32RemS, irI32RemU, irI64DivS, irI64DivU, irI64RemS, irI64RemU:
									nd.arg0 = subVal(nd.arg0)
									if nd.arg1 != railIRNoVal && !f.nodes[nd.arg1].op.isConst() {
										nd.arg1 = subVal(nd.arg1)
									}
								default:
									nd.arg0 = subVal(nd.arg0)
									if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
										nd.arg1 = subVal(nd.arg1)
									}
								}
							}
						}
						for _, sbid := range phiBlks {
							for _, phiNID := range f.blocks[sbid].phis {
								if f.nodes[phiNID].dead {
									continue
								}
								pi := int(f.nodes[phiNID].arg0)
								if pi >= origPhiCount {
									continue
								}
								p := &f.phis[pi]
								for k := uint16(0); k < p.inCount; k++ {
									inp := &f.phiInputs[p.inStart+uint32(k)]
									if inp.pred != railIRNoBlock && inLoop[inp.pred] {
										inp.val = subVal(inp.val)
									}
								}
							}
						}
					}
				}
			}
		}

		for _, bid := range loopBlks {
			inLoop[bid] = false
		}
	}
}

// lendLoopRegisters implements post-regalloc live-through register lending for
// innermost loops that still contain spilled Phis or spilled loop-body values.
// splitInnerLoopMultiPredExits inserts a dedicated empty exit trampoline for
// single-entry loops whose normal exit block also has non-loop predecessors
// (e.g. a zero-trip bypass guard). That makes loop exits single-source so
// post-regalloc lendLoopRegisters can place irReloadGap only on loop exits.
func (f *irFunc) splitInnerLoopMultiPredExits() {
	if !f.hasAnyLoop || len(f.nodes) < 64 || len(f.blocks) >= railIRMaxBlocks-32 {
		return
	}
	nBlocks := len(f.blocks)
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for ri, bid := range f.rpo {
		rpoIdx[bid] = ri
	}
	inLoop := irArenaMake[bool](f.tmpArena, nBlocks)
	var loopBlks []uint16
	anySplit := false

	rpoSnap := make([]uint16, len(f.rpo))
	copy(rpoSnap, f.rpo)
	for ri, hdrID := range rpoSnap {
		if len(f.blocks) >= railIRMaxBlocks-16 {
			break
		}
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || hdr.loopDepth == 0 {
			continue
		}
		if f.isSIMDCopyLoop(hdrID) || f.isSIMDConstFillLoop(hdrID) || f.isSIMDMapLoop(hdrID) || f.isSIMDReduceDAGLoop(hdrID) {
			continue
		}
		var preID uint16 = railIRNoBlock
		preCount := 0
		loopBlks = loopBlks[:0]
		inLoop[hdrID] = true
		loopBlks = append(loopBlks, hdrID)
		for _, p := range hdr.preds {
			if int(p) >= nBlocks || rpoIdx[p] < 0 {
				continue
			}
			if rpoIdx[p] >= ri {
				if !inLoop[p] {
					inLoop[p] = true
					loopBlks = append(loopBlks, p)
				}
			} else {
				preID = p
				preCount++
			}
		}
		if preCount != 1 || preID == railIRNoBlock || f.blocks[preID].term != irTermJump {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			continue
		}
		for qi := 1; qi < len(loopBlks); qi++ {
			for _, p := range f.blocks[loopBlks[qi]].preds {
				if int(p) < nBlocks && rpoIdx[p] >= 0 && !inLoop[p] {
					inLoop[p] = true
					loopBlks = append(loopBlks, p)
				}
			}
		}
		okEntry := true
		for _, bid := range loopBlks {
			if bid == hdrID {
				continue
			}
			for _, p := range f.blocks[bid].preds {
				if int(p) < nBlocks && rpoIdx[p] >= 0 && !inLoop[p] {
					okEntry = false
					break
				}
			}
			if !okEntry {
				break
			}
		}
		if !okEntry {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			continue
		}
		// Find each normal exit block with >= 1 outside pred and exactly 1 in-loop pred
		// (connected via jump/branch, not br_table).
		type exitSplit struct {
			src uint16
			ext uint16
		}
		var splits []exitSplit
		for _, bid := range loopBlks {
			b := &f.blocks[bid]
			if b.term != irTermJump && b.term != irTermBranch {
				continue
			}
			if b.term == irTermBranch && b.succ0 == b.succ1 {
				continue
			}
			var succs [2]uint16
			nS := 0
			if b.succ0 != railIRNoBlock {
				succs[nS] = b.succ0
				nS++
			}
			if b.term == irTermBranch && b.succ1 != railIRNoBlock {
				succs[nS] = b.succ1
				nS++
			}
			for si := 0; si < nS; si++ {
				ext := succs[si]
				if int(ext) >= nBlocks || rpoIdx[ext] < 0 || inLoop[ext] {
					continue
				}
				eb := &f.blocks[ext]
				if eb.term == irTermTrap || eb.isLoopHdr {
					continue
				}
				inCnt, outCnt := 0, 0
				for _, ep := range eb.preds {
					if int(ep) < nBlocks && inLoop[ep] {
						inCnt++
					} else {
						outCnt++
					}
				}
				if inCnt == 1 && outCnt >= 1 {
					splits = append(splits, exitSplit{src: bid, ext: ext})
				}
			}
		}
		for _, sp := range splits {
			if len(f.blocks) >= railIRMaxBlocks-16 {
				break
			}
			trampID := uint16(len(f.blocks))
			extDepth := f.blocks[sp.ext].loopDepth
			f.blocks = append(f.blocks, irBlock{
				id:         trampID,
				preds:      []uint16{sp.src},
				term:       irTermJump,
				succ0:      sp.ext,
				succ1:      railIRNoBlock,
				loopDepth:  extDepth,
				loopEndBlk: railIRNoBlock,
			})
			sb := &f.blocks[sp.src]
			if sb.succ0 == sp.ext {
				sb.succ0 = trampID
			}
			if sb.term == irTermBranch && sb.succ1 == sp.ext {
				sb.succ1 = trampID
			}
			eb := &f.blocks[sp.ext]
			for pi, ep := range eb.preds {
				if ep == sp.src {
					eb.preds[pi] = trampID
				}
			}
			for _, pnid := range eb.phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					if f.phiInputs[pd.inStart+uint32(k)].pred == sp.src {
						f.phiInputs[pd.inStart+uint32(k)].pred = trampID
					}
				}
			}
			anySplit = true
		}
		for _, bid := range loopBlks {
			inLoop[bid] = false
		}
	}
	if anySplit {
		f.computeRPO()
	}
}

func (f *irFunc) lendLoopRegisters(
	liveIn, liveOut []uint64,
	valToCross, crossToVal []uint16,
	words int,
	rpoIdx []int,
	gpCallerRegs, csGP, fpCallerRegs, csFP []Reg,
	calleeSavedGP, calleeSavedFP regMask,
	lentBlkGP, lentBlkFP []regMask,
	invOnly bool,
) bool {
	nBlocks := len(f.blocks)
	nOrigNodes := len(f.nodes)
	if nBlocks < 2 || len(f.rpo) < 2 {
		return false
	}
	lentAny := false

	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	var csByNode []int32
	if len(f.callSites) > 0 {
		csByNode = irArenaMakeNoZero[int32](f.tmpArena, nOrigNodes)
		for i := range csByNode {
			csByNode[i] = -1
		}
		for i, cs := range f.callSites {
			if int(cs.nodeID) < nOrigNodes {
				csByNode[cs.nodeID] = int32(i)
			}
		}
	}

	inLoop := irArenaMake[bool](f.tmpArena, nBlocks)
	var loopBlks []uint16
	var exitBlks []uint16
	exitSeen := irArenaMake[uint32](f.tmpArena, nBlocks)
	var exitEpoch uint32

	var liveBuf [64]uint64
	var loopLive []uint64
	if words <= len(liveBuf) {
		loopLive = liveBuf[:words]
	} else {
		loopLive = irArenaMake[uint64](f.tmpArena, words)
	}

	isLiveInBlk := func(bid, v uint16) bool {
		if int(v) >= len(valToCross) {
			return false
		}
		c := valToCross[v]
		if c == railIRNoVal {
			return false
		}
		return liveIn[int(bid)*words+int(c)/64]&(uint64(1)<<(uint(c)%64)) != 0
	}
	// Process innermost loops first so tight inner loops get first pick of
	// outer-loop live-through registers.
	type lendHdr struct {
		ri    int
		hdrID uint16
		depth uint8
	}
	var lendHdrs []lendHdr
	for ri, hdrID := range f.rpo {
		if b := &f.blocks[hdrID]; b.isLoopHdr {
			lendHdrs = append(lendHdrs, lendHdr{ri: ri, hdrID: hdrID, depth: b.loopDepth})
		}
	}
	slices.SortFunc(lendHdrs, func(a, b lendHdr) int {
		if c := cmp.Compare(b.depth, a.depth); c != 0 {
			return c
		}
		return cmp.Compare(a.ri, b.ri)
	})

	for _, lh := range lendHdrs {
		ri := lh.ri
		hdrID := lh.hdrID
		hdr := &f.blocks[hdrID]
		var preID uint16 = railIRNoBlock
		preCount := 0
		loopBlks = loopBlks[:0]
		inLoop[hdrID] = true
		loopBlks = append(loopBlks, hdrID)
		for _, p := range hdr.preds {
			pr := rpoIdx[p]
			if pr < 0 {
				continue
			}
			if pr >= ri {
				if !inLoop[p] {
					inLoop[p] = true
					loopBlks = append(loopBlks, p)
				}
			} else {
				preID = p
				preCount++
			}
		}
		if len(loopBlks) < 1 {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			continue
		}
		for qi := 1; qi < len(loopBlks); qi++ {
			for _, p := range f.blocks[loopBlks[qi]].preds {
				if rpoIdx[p] >= 0 && !inLoop[p] {
					inLoop[p] = true
					loopBlks = append(loopBlks, p)
				}
			}
		}
		okEntry := true
		hasSubLoop := false
		for _, bid := range loopBlks {
			if bid == hdrID {
				continue
			}
			if f.blocks[bid].isLoopHdr {
				hasSubLoop = true
			}
			for _, p := range f.blocks[bid].preds {
				if rpoIdx[p] >= 0 && !inLoop[p] {
					okEntry = false
					break
				}
			}
			if !okEntry {
				break
			}
		}
		if !okEntry {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			continue
		}

		exitEpoch++
		exitBlks = exitBlks[:0]
		allExitsSinglePred := true
		addExit := func(s uint16) {
			if s == railIRNoBlock || rpoIdx[s] < 0 || inLoop[s] {
				return
			}
			sb := &f.blocks[s]
			if sb.term == irTermTrap {
				return
			}
			if len(sb.preds) != 1 {
				allIn := len(sb.preds) > 0
				for _, ep := range sb.preds {
					if rpoIdx[ep] >= 0 && !inLoop[ep] {
						allIn = false
						break
					}
				}
				if !allIn {
					allExitsSinglePred = false
				}
			}
			if exitSeen[s] != exitEpoch {
				exitSeen[s] = exitEpoch
				exitBlks = append(exitBlks, s)
			}
		}
		for _, bid := range loopBlks {
			b := &f.blocks[bid]
			switch b.term {
			case irTermJump:
				addExit(b.succ0)
			case irTermBranch:
				addExit(b.succ0)
				addExit(b.succ1)
			case irTermBrTable:
				addExit(b.succ0)
				for k := uint32(0); k < b.tableCount; k++ {
					addExit(f.tableTargets[b.tableStart+k])
				}
			}
		}
		canLendLiveThrough := allExitsSinglePred && len(exitBlks) > 0 &&
			preCount == 1 && preID != railIRNoBlock && f.blocks[preID].term == irTermJump &&
			hdr.loopDepth >= 1 && f.numGapSlots < 240 && len(f.nodes) < railIRMaxNodes-16
		_ = hasSubLoop

		hasSpillInLoop := false
		if !invOnly {
			for _, pnid := range hdr.phis {
				pnd := &f.nodes[pnid]
				if !pnd.dead && pnd.physReg == regNone && pnd.homeSlot != railIRNoSlot {
					hasSpillInLoop = true
					break
				}
			}
			if !hasSpillInLoop {
				for _, bid := range loopBlks {
					for _, nid := range f.blocks[bid].nodes {
						nd := &f.nodes[nid]
						if !nd.dead && !nd.remat && !nd.op.isConst() && nd.physReg == regNone && nd.homeSlot != railIRNoSlot && !(int(nid) < len(f.fused) && f.fused[nid]) {
							hasSpillInLoop = true
							break
						}
					}
					if hasSpillInLoop {
						break
					}
				}
			}
		}
		canLendInv := invOnly && preCount == 1 && preID != railIRNoBlock && f.blocks[preID].term == irTermJump &&
			len(f.nodes) < railIRMaxNodes-16
		var invUseCount map[uint16]int
		if canLendInv {
			noteInvCand := func(v uint16) {
				if v == railIRNoVal || int(v) >= len(f.nodes) {
					return
				}
				vn := &f.nodes[v]
				if vn.dead || vn.remat || vn.op.isConst() || vn.physReg != regNone || vn.homeSlot == railIRNoSlot || inLoop[vn.block] {
					return
				}
				if invUseCount == nil {
					invUseCount = make(map[uint16]int, 8)
				}
				invUseCount[v]++
			}
			for _, bid := range loopBlks {
				b := &f.blocks[bid]
				if b.termCond != railIRNoVal {
					noteInvCand(b.termCond)
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead || nd.op.isConst() {
						continue
					}
					switch nd.op {
					case irCall, irCallIndirect:
						for k := uint16(0); k < nd.arg1; k++ {
							noteInvCand(f.extraArgs[nd.arg0+k])
						}
						if nd.op == irCallIndirect {
							noteInvCand(nd.arg2)
						}
					case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
						noteInvCand(nd.arg0)
						noteInvCand(nd.arg1)
						noteInvCand(nd.arg2)
					case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
					case irLoad:
						noteInvCand(nd.arg0)
						if nd.sub&irMemConstBaseFlag != 0 {
							noteInvCand(nd.arg2)
						}
					case irStore:
						noteInvCand(nd.arg0)
						noteInvCand(nd.arg1)
						if nd.sub&irMemConstBaseFlag != 0 {
							noteInvCand(nd.arg2)
						}
					default:
						noteInvCand(nd.arg0)
						if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
							noteInvCand(nd.arg1)
						}
					}
				}
			}
		}
		if (invOnly && len(invUseCount) == 0) || (!invOnly && !hasSpillInLoop) {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			continue
		}

		var exitPhiUsed map[uint16]bool
		for _, ext := range exitBlks {
			for _, pnid := range f.blocks[ext].phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					inp := f.phiInputs[pd.inStart+uint32(k)]
					if inp.pred != railIRNoBlock && inLoop[inp.pred] && inp.val != railIRNoVal {
						if exitPhiUsed == nil {
							exitPhiUsed = make(map[uint16]bool, 8)
						}
						exitPhiUsed[inp.val] = true
					}
				}
			}
		}

		isLiveOutOfLoop := func(v uint16) bool {
			if exitPhiUsed[v] {
				return true
			}
			for _, ext := range exitBlks {
				if isLiveInBlk(ext, v) {
					return true
				}
			}
			return false
		}

		var touchedGP, touchedFP regMask
		var callClobGP, callClobFP regMask
		markValReg := func(v uint16, dstGP, dstFP *regMask) {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return
			}
			nd := &f.nodes[v]
			if nd.physReg != regNone {
				if nd.typ.isFloat() {
					*dstFP = dstFP.add(nd.physReg)
				} else {
					*dstGP = dstGP.add(nd.physReg)
				}
			} else if nd.remat && !nd.op.isConst() && nd.arg0 != railIRNoVal && int(nd.arg0) < len(f.nodes) {
				if br := f.nodes[nd.arg0].physReg; br != regNone {
					*dstGP = dstGP.add(br)
				}
			}
		}

		type bodyCand struct {
			v        uint16
			startPos int32
			endPos   int32
			isFloat  bool
		}
		var spilledPhis []uint16
		var bodyIdx map[uint16]int
		var spilledBody []bodyCand
		minLoopPos := int32(1 << 30)
		maxLoopPos := int32(0)

		for _, bid := range loopBlks {
			b := &f.blocks[bid]
			if b.startPos < minLoopPos {
				minLoopPos = b.startPos
			}
			if b.endPos > maxLoopPos {
				maxLoopPos = b.endPos
			}
		}

		for _, pnid := range hdr.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead {
				continue
			}
			markValReg(pnid, &touchedGP, &touchedFP)
			if pnd.physReg == regNone && pnd.homeSlot != railIRNoSlot && !isLiveOutOfLoop(pnid) {
				spilledPhis = append(spilledPhis, pnid)
			}
		}
		for _, bid := range loopBlks {
			b := &f.blocks[bid]
			for _, pnid := range b.phis {
				if !f.nodes[pnid].dead {
					markValReg(pnid, &touchedGP, &touchedFP)
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				markValReg(nid, &touchedGP, &touchedFP)
				if !nd.remat && !nd.op.isConst() && nd.op != irSpillGap && nd.op != irReloadGap &&
					nd.physReg == regNone && nd.homeSlot != railIRNoSlot &&
					!(int(nid) < len(f.fused) && f.fused[nid]) && !isLiveOutOfLoop(nid) {
					if bodyIdx == nil {
						bodyIdx = make(map[uint16]int, 16)
					}
					bodyIdx[nid] = len(spilledBody)
					spilledBody = append(spilledBody, bodyCand{
						v:        nid,
						startPos: nd.pos,
						endPos:   nd.pos,
						isFloat:  nd.typ.isFloat(),
					})
				}
				if nd.op == irMemCopy || nd.op == irMemFill || nd.op == irMemScanI32 || nd.op == irMemVecAddI32 || nd.op == irMemGrow {
					for _, r := range gpCallerRegs {
						callClobGP = callClobGP.add(r)
					}
					for _, r := range fpCallerRegs {
						callClobFP = callClobFP.add(r)
					}
				} else if nd.op == irCall || nd.op == irCallIndirect {
					ci := -1
					if int(nid) < len(csByNode) {
						ci = int(csByNode[nid])
					}
					if ci >= 0 {
						callClobGP |= f.callSites[ci].clobGP
						callClobFP |= f.callSites[ci].clobFP
					} else {
						callClobGP = ^regMask(0)
						callClobFP = ^regMask(0)
					}
				}
			}
		}

		type invCand struct {
			v       uint16
			uses    int
			isFloat bool
		}
		var spilledInv []invCand
		for v, cnt := range invUseCount {
			spilledInv = append(spilledInv, invCand{v: v, uses: cnt, isFloat: f.nodes[v].typ.isFloat()})
		}
		slices.SortFunc(spilledInv, func(a, b invCand) int {
			if c := cmp.Compare(b.uses, a.uses); c != 0 {
				return c
			}
			return cmp.Compare(a.v, b.v)
		})

		if len(spilledPhis) == 0 && len(spilledBody) == 0 && len(spilledInv) == 0 {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			continue
		}

		noteUse := func(useBlk uint16, usePos int32, v uint16, crossBlockOnly bool) {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return
			}
			markValReg(v, &touchedGP, &touchedFP)
			if bodyIdx != nil {
				if idx, ok := bodyIdx[v]; ok {
					bc := &spilledBody[idx]
					if crossBlockOnly || f.nodes[v].block != useBlk {
						bc.startPos = minLoopPos
						bc.endPos = maxLoopPos
					} else if usePos > bc.endPos {
						bc.endPos = usePos
					}
				}
			}
		}
		for _, bid := range loopBlks {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				noteUse(bid, b.endPos, b.termCond, false)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				uPos := nd.pos
				if int(nid) < len(f.fused) && f.fused[nid] {
					uPos = b.endPos
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						noteUse(bid, uPos, f.extraArgs[nd.arg0+k], false)
					}
					if nd.op == irCallIndirect {
						noteUse(bid, uPos, nd.arg2, false)
					}
					if nd.op == irCallIndirect {
						noteUse(bid, uPos, nd.arg2, false)
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
					noteUse(bid, uPos, nd.arg0, false)
					noteUse(bid, uPos, nd.arg1, false)
					noteUse(bid, uPos, nd.arg2, false)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
				case irLoad:
					noteUse(bid, uPos, nd.arg0, false)
					if nd.sub&irMemConstBaseFlag != 0 {
						noteUse(bid, uPos, nd.arg2, false)
					}
				case irStore:
					noteUse(bid, uPos, nd.arg0, false)
					noteUse(bid, uPos, nd.arg1, false)
					if nd.sub&irMemConstBaseFlag != 0 {
						noteUse(bid, uPos, nd.arg2, false)
					}
				default:
					noteUse(bid, uPos, nd.arg0, false)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						noteUse(bid, uPos, nd.arg1, false)
					}
				}
			}
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					inp := f.phiInputs[pd.inStart+uint32(k)]
					if inp.pred != railIRNoBlock && inLoop[inp.pred] {
						noteUse(inp.pred, f.blocks[inp.pred].endPos, inp.val, true)
					}
				}
			}
		}

		for w := 0; w < words; w++ {
			loopLive[w] = 0
		}
		for _, bid := range loopBlks {
			bo := int(bid) * words
			for w := 0; w < words; w++ {
				loopLive[w] |= liveIn[bo+w] | liveOut[bo+w]
			}
		}
		const regOwnerNone = uint16(0xFFFF)
		const regOwnerConflict = uint16(0xFFFE)
		var gpOwner, fpOwner [16]uint16
		for i := range gpOwner {
			gpOwner[i] = regOwnerNone
			fpOwner[i] = regOwnerNone
		}
		for w := 0; w < words; w++ {
			for m := loopLive[w]; m != 0; m &= m - 1 {
				u := crossToVal[w*64+bits.TrailingZeros64(m)]
				if int(u) >= len(f.nodes) {
					continue
				}
				und := &f.nodes[u]
				if und.physReg != regNone && int(und.physReg) < 16 {
					arr := &gpOwner
					if und.typ.isFloat() {
						arr = &fpOwner
					}
					if arr[und.physReg] == regOwnerNone {
						arr[und.physReg] = u
					} else if arr[und.physReg] != u {
						arr[und.physReg] = regOwnerConflict
					}
				} else if und.remat && !und.op.isConst() && und.arg0 != railIRNoVal && int(und.arg0) < len(f.nodes) {
					if br := f.nodes[und.arg0].physReg; br != regNone && int(br) < 16 {
						gpOwner[br] = regOwnerConflict
					}
				}
			}
		}
		// Mark registers read on loop-entry Phi edges as touched so free hole
		// registers never collide with entry-edge Phi sources.
		for _, pnid := range hdr.phis {
			if f.nodes[pnid].dead {
				continue
			}
			pd := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				inp := f.phiInputs[pd.inStart+uint32(k)]
				if inp.pred != railIRNoBlock && !inLoop[inp.pred] {
					markValReg(inp.val, &touchedGP, &touchedFP)
				}
			}
		}

		type lendCand struct {
			r     Reg
			owner uint16
		}
		var gpLend, fpLend []lendCand
		collectLend := func(pool []Reg, touched, clob, lent regMask, owners *[16]uint16, out *[]lendCand) {
			for _, r := range pool {
				if touched.has(r) || clob.has(r) || lent.has(r) || int(r) >= 16 {
					continue
				}
				u := owners[r]
				if u == regOwnerConflict {
					continue
				}
				if u != regOwnerNone {
					if !canLendLiveThrough {
						continue
					}
					und := &f.nodes[u]
					if inLoop[und.block] || und.remat || und.op.isConst() || exitPhiUsed[u] || !isLiveInBlk(hdrID, u) {
						continue
					}
				}
				*out = append(*out, lendCand{r: r, owner: u})
			}
		}
		var loopLentGP, loopLentFP regMask
		for _, bid := range loopBlks {
			loopLentGP |= lentBlkGP[bid]
			loopLentFP |= lentBlkFP[bid]
		}
		collectLend(gpCallerRegs, touchedGP, callClobGP, loopLentGP, &gpOwner, &gpLend)
		collectLend(csGP, touchedGP, callClobGP, loopLentGP, &gpOwner, &gpLend)
		collectLend(fpCallerRegs, touchedFP, callClobFP, loopLentFP, &fpOwner, &fpLend)
		collectLend(csFP, touchedFP, callClobFP, loopLentFP, &fpOwner, &fpLend)
		slices.SortFunc(gpLend, func(a, b lendCand) int {
			af := a.owner == regOwnerNone
			bf := b.owner == regOwnerNone
			if af != bf {
				if af {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.r, b.r)
		})
		slices.SortFunc(fpLend, func(a, b lendCand) int {
			af := a.owner == regOwnerNone
			bf := b.owner == regOwnerNone
			if af != bf {
				if af {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.r, b.r)
		})

		if len(gpLend) == 0 && len(fpLend) == 0 {
			for _, bid := range loopBlks {
				inLoop[bid] = false
			}
			continue
		}

		slices.SortFunc(spilledBody, func(a, b bodyCand) int {
			if c := cmp.Compare(a.startPos, b.startPos); c != 0 {
				return c
			}
			return cmp.Compare(a.endPos, b.endPos)
		})
		bodyAssigned := make([]bool, len(spilledBody))
		phiAssigned := make([]bool, len(spilledPhis))
		invAssigned := make([]bool, len(spilledInv))
		var invRemap map[uint16]uint16

		applyBank := func(isFloat bool, cands []lendCand, csMask regMask) {
			for _, lc := range cands {
				if lc.owner != regOwnerNone && (f.numGapSlots >= 240 || len(f.nodes)+2+len(exitBlks) >= railIRMaxNodes) {
					break
				}
				assignedAny := false
				promotedInvVal := uint16(railIRNoVal)
				if !invOnly {
					for pi, pnid := range spilledPhis {
						if !phiAssigned[pi] && f.nodes[pnid].typ.isFloat() == isFloat {
							phiAssigned[pi] = true
							f.nodes[pnid].physReg = lc.r
							f.nodes[pnid].homeSlot = railIRNoSlot
							assignedAny = true
							break
						}
					}
					if !assignedAny {
						lastEnd := int32(-1)
						for bi, bc := range spilledBody {
							if bodyAssigned[bi] || bc.isFloat != isFloat {
								continue
							}
							if bc.startPos > lastEnd {
								bodyAssigned[bi] = true
								f.nodes[bc.v].physReg = lc.r
								f.nodes[bc.v].homeSlot = railIRNoSlot
								lastEnd = bc.endPos
								assignedAny = true
							}
						}
					}
				}
				if !assignedAny && canLendInv && len(f.nodes)+2+len(exitBlks) < railIRMaxNodes {
					for ii, ic := range spilledInv {
						if invAssigned[ii] || ic.isFloat != isFloat {
							continue
						}
						invAssigned[ii] = true
						promotedInvVal = ic.v
						assignedAny = true
						break
					}
				}
				if !assignedAny {
					continue
				}
				lentAny = true
				for _, bid := range loopBlks {
					if isFloat {
						lentBlkFP[bid] = lentBlkFP[bid].add(lc.r)
					} else {
						lentBlkGP[bid] = lentBlkGP[bid].add(lc.r)
					}
				}
				if preID != railIRNoBlock && int(preID) < len(lentBlkGP) {
					if isFloat {
						lentBlkFP[preID] = lentBlkFP[preID].add(lc.r)
					} else {
						lentBlkGP[preID] = lentBlkGP[preID].add(lc.r)
					}
				}
				for _, ext := range exitBlks {
					if int(ext) < len(lentBlkGP) {
						if isFloat {
							lentBlkFP[ext] = lentBlkFP[ext].add(lc.r)
						} else {
							lentBlkGP[ext] = lentBlkGP[ext].add(lc.r)
						}
					}
				}
				if csMask.has(lc.r) {
					if isFloat {
						f.usedCSFP = f.usedCSFP.add(lc.r)
					} else {
						f.usedCSGP = f.usedCSGP.add(lc.r)
					}
				}
				if lc.owner != regOwnerNone {
					gapSlot := uint32(f.numGapSlots)
					f.numGapSlots++
					uTyp := f.nodes[lc.owner].typ
					spID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op:       irSpillGap,
						typ:      uTyp,
						block:    preID,
						arg0:     lc.owner,
						arg1:     railIRNoVal,
						arg2:     railIRNoVal,
						imm32:    gapSlot,
						physReg:  regNone,
						homeSlot: railIRNoSlot,
						pos:      f.blocks[preID].endPos,
					})
					if len(f.fused) > 0 {
						f.fused = append(f.fused, false)
					}
					if len(f.raUseCount) > 0 {
						f.raUseCount = append(f.raUseCount, 0)
					}
					f.blocks[preID].nodes = append(f.blocks[preID].nodes, spID)
					for _, ext := range exitBlks {
						if !isLiveInBlk(ext, lc.owner) {
							continue
						}
						rlID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op:       irReloadGap,
							typ:      uTyp,
							block:    ext,
							arg0:     railIRNoVal,
							arg1:     railIRNoVal,
							arg2:     railIRNoVal,
							imm32:    gapSlot,
							physReg:  lc.r,
							homeSlot: railIRNoSlot,
							pos:      f.blocks[ext].startPos,
						})
						if len(f.fused) > 0 {
							f.fused = append(f.fused, false)
						}
						if len(f.raUseCount) > 0 {
							f.raUseCount = append(f.raUseCount, 0)
						}
						eb := &f.blocks[ext]
						eb.nodes = append(eb.nodes, 0)
						copy(eb.nodes[1:], eb.nodes[:len(eb.nodes)-1])
						eb.nodes[0] = rlID
					}
				}
				if promotedInvVal != railIRNoVal {
					copyID := uint16(len(f.nodes))
					vTyp := f.nodes[promotedInvVal].typ
					f.nodes = append(f.nodes, irNode{
						op:       irCopy,
						typ:      vTyp,
						block:    preID,
						arg0:     promotedInvVal,
						arg1:     railIRNoVal,
						arg2:     railIRNoVal,
						physReg:  lc.r,
						homeSlot: railIRNoSlot,
						pos:      f.blocks[preID].endPos,
					})
					if len(f.fused) > 0 {
						f.fused = append(f.fused, false)
					}
					if len(f.raUseCount) > 0 {
						f.raUseCount = append(f.raUseCount, 2)
					}
					f.blocks[preID].nodes = append(f.blocks[preID].nodes, copyID)
					if invRemap == nil {
						invRemap = make(map[uint16]uint16, 4)
					}
					invRemap[promotedInvVal] = copyID
				}
			}
		}
		applyBank(false, gpLend, calleeSavedGP)
		applyBank(true, fpLend, calleeSavedFP)

		if len(invRemap) > 0 {
			subVal := func(v uint16) uint16 {
				if nv, ok := invRemap[v]; ok {
					return nv
				}
				return v
			}
			for _, bid := range loopBlks {
				b := &f.blocks[bid]
				if b.termCond != railIRNoVal {
					b.termCond = subVal(b.termCond)
				}
				for _, pnid := range b.phis {
					if f.nodes[pnid].dead {
						continue
					}
					pd := &f.phis[f.nodes[pnid].arg0]
					for k := uint16(0); k < pd.inCount; k++ {
						inp := &f.phiInputs[pd.inStart+uint32(k)]
						if inp.pred != railIRNoBlock && inLoop[inp.pred] {
							inp.val = subVal(inp.val)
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
						for k := uint16(0); k < nd.arg1; k++ {
							f.extraArgs[nd.arg0+k] = subVal(f.extraArgs[nd.arg0+k])
						}
						if nd.op == irCallIndirect {
							nd.arg2 = subVal(nd.arg2)
						}
					case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
						nd.arg0 = subVal(nd.arg0)
						nd.arg1 = subVal(nd.arg1)
						nd.arg2 = subVal(nd.arg2)
					case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
					case irLoad:
						nd.arg0 = subVal(nd.arg0)
						if nd.sub&irMemConstBaseFlag != 0 {
							nd.arg2 = subVal(nd.arg2)
						}
					case irStore:
						nd.arg0 = subVal(nd.arg0)
						nd.arg1 = subVal(nd.arg1)
						if nd.sub&irMemConstBaseFlag != 0 {
							nd.arg2 = subVal(nd.arg2)
						}
					default:
						nd.arg0 = subVal(nd.arg0)
						if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
							nd.arg1 = subVal(nd.arg1)
						}
					}
				}
			}
		}

		for _, bid := range loopBlks {
			inLoop[bid] = false
		}
	}
	return lentAny
}

// peepholeUmulh recognizes LLVM's standard 16-instruction software 64x64->128-bit
// unsigned multiply idiom and rewrites the high 64-bit result to irI64Umulh(a, b)
// (and matching low 64-bit reconstruction to irI64Mul(a, b)).
func (f *irFunc) peepholeUmulh() {
	nNodes := len(f.nodes)
	if nNodes < 12 {
		return
	}
	isHi32 := func(v uint16) (uint16, bool) {
		if v == railIRNoVal || int(v) >= nNodes {
			return 0, false
		}
		nd := &f.nodes[v]
		if nd.op == irI64ShrU && nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes {
			c := &f.nodes[nd.arg1]
			if c.op == irConstI64 && (c.imm64&63) == 32 {
				return nd.arg0, true
			}
		}
		return 0, false
	}
	isLo32 := func(v uint16) (uint16, bool) {
		if v == railIRNoVal || int(v) >= nNodes {
			return 0, false
		}
		nd := &f.nodes[v]
		if nd.op == irI64And && nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes {
			c := &f.nodes[nd.arg1]
			if c.op == irConstI64 && c.imm64 == 0xFFFFFFFF {
				return nd.arg0, true
			}
		}
		if nd.op == irI64ExtendI32U && nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes {
			w := &f.nodes[nd.arg0]
			if w.op == irI32WrapI64 {
				return w.arg0, true
			}
		}
		return 0, false
	}
	isShl32 := func(v uint16) (uint16, bool) {
		if v == railIRNoVal || int(v) >= nNodes {
			return 0, false
		}
		nd := &f.nodes[v]
		if nd.op == irI64Shl && nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes {
			c := &f.nodes[nd.arg1]
			if c.op == irConstI64 && (c.imm64&63) == 32 {
				return nd.arg0, true
			}
		}
		return 0, false
	}
	matchHalfProd := func(v uint16) (ok bool, hi0 bool, x0 uint16, hi1 bool, x1 uint16) {
		if v == railIRNoVal || int(v) >= nNodes {
			return false, false, 0, false, 0
		}
		nd := &f.nodes[v]
		if nd.op != irI64Mul {
			return false, false, 0, false, 0
		}
		if a, y := isHi32(nd.arg0); y {
			hi0, x0 = true, a
		} else if a, y := isLo32(nd.arg0); y {
			hi0, x0 = false, a
		} else {
			return false, false, 0, false, 0
		}
		if b, y := isHi32(nd.arg1); y {
			hi1, x1 = true, b
		} else if b, y := isLo32(nd.arg1); y {
			hi1, x1 = false, b
		} else {
			return false, false, 0, false, 0
		}
		return true, hi0, x0, hi1, x1
	}
	isProdOf := func(v uint16, wantHiA bool, a uint16, wantHiB bool, b uint16) bool {
		ok, h0, x0, h1, x1 := matchHalfProd(v)
		if !ok {
			return false
		}
		return (h0 == wantHiA && x0 == a && h1 == wantHiB && x1 == b) ||
			(h0 == wantHiB && x0 == b && h1 == wantHiA && x1 == a)
	}
	var flattenAdd func(v uint16, out []uint16, maxT int) []uint16
	flattenAdd = func(v uint16, out []uint16, maxT int) []uint16 {
		if len(out) >= maxT || v == railIRNoVal || int(v) >= nNodes {
			return append(out, v)
		}
		nd := &f.nodes[v]
		if nd.op == irI64Add {
			out = flattenAdd(nd.arg0, out, maxT)
			if len(out) >= maxT {
				return out
			}
			out = flattenAdd(nd.arg1, out, maxT)
			return out
		}
		return append(out, v)
	}

	type loMatch struct {
		pLL, c, a, b uint16
	}
	var loMatches []loMatch

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		loMatches = loMatches[:0]
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irI64Add {
				continue
			}
			var termsBuf [5]uint16
			terms := flattenAdd(nid, termsBuf[:0], 5)
			if len(terms) == 3 {
				pHHIdx := -1
				var aVal, bVal uint16
				for i, t := range terms {
					if ok, h0, x0, h1, x1 := matchHalfProd(t); ok && h0 && h1 {
						pHHIdx = i
						aVal, bVal = x0, x1
						break
					}
				}
				if pHHIdx >= 0 {
					var hiPair [2]uint16
					hiCnt := 0
					for i, t := range terms {
						if i == pHHIdx {
							continue
						}
						inner, ok := isHi32(t)
						if !ok || hiCnt >= 2 {
							hiCnt = -1
							break
						}
						hiPair[hiCnt] = inner
						hiCnt++
					}
					if hiCnt == 2 {
						match3Term := func(tID, uID uint16) bool {
							if int(tID) >= nNodes || int(uID) >= nNodes {
								return false
							}
							tn, un := &f.nodes[tID], &f.nodes[uID]
							if tn.dead || un.dead || tn.op != irI64Add || un.op != irI64Add {
								return false
							}
							var pCross1, pLL uint16 = railIRNoVal, railIRNoVal
							checkT := func(x, y uint16) bool {
								ll, ok := isHi32(y)
								if !ok || !isProdOf(ll, false, aVal, false, bVal) {
									return false
								}
								if isProdOf(x, true, aVal, false, bVal) || isProdOf(x, false, aVal, true, bVal) {
									pCross1, pLL = x, ll
									return true
								}
								return false
							}
							if !checkT(tn.arg0, tn.arg1) && !checkT(tn.arg1, tn.arg0) {
								return false
							}
							wantHiA := !isProdOf(pCross1, true, aVal, false, bVal)
							wantHiB := !wantHiA
							checkU := func(x, y uint16) bool {
								loT, ok := isLo32(y)
								if !ok || loT != tID {
									return false
								}
								return isProdOf(x, wantHiA, aVal, wantHiB, bVal)
							}
							if checkU(un.arg0, un.arg1) || checkU(un.arg1, un.arg0) {
								loMatches = append(loMatches, loMatch{pLL: pLL, c: uID, a: aVal, b: bVal})
								return true
							}
							return false
						}
						if match3Term(hiPair[0], hiPair[1]) || match3Term(hiPair[1], hiPair[0]) {
							nd.op = irI64Umulh
							nd.arg0 = aVal
							nd.arg1 = bVal
							continue
						}
					}
				}
			}
			if len(terms) == 4 {
				pHHIdx := -1
				var aVal, bVal uint16
				for i, t := range terms {
					if ok, h0, x0, h1, x1 := matchHalfProd(t); ok && h0 && h1 {
						pHHIdx = i
						aVal, bVal = x0, x1
						break
					}
				}
				if pHHIdx >= 0 {
					var pHL, pLH, carry uint16 = railIRNoVal, railIRNoVal, railIRNoVal
					valid := true
					for i, t := range terms {
						if i == pHHIdx {
							continue
						}
						inner, ok := isHi32(t)
						if !ok {
							valid = false
							break
						}
						if pHL == railIRNoVal && isProdOf(inner, true, aVal, false, bVal) {
							pHL = inner
						} else if pLH == railIRNoVal && isProdOf(inner, false, aVal, true, bVal) {
							pLH = inner
						} else if carry == railIRNoVal {
							carry = inner
						} else {
							valid = false
							break
						}
					}
					if valid && pHL != railIRNoVal && pLH != railIRNoVal && carry != railIRNoVal {
						var cBuf [4]uint16
						cTerms := flattenAdd(carry, cBuf[:0], 4)
						if len(cTerms) == 3 {
							gotHL, gotLH := false, false
							pLL := railIRNoVal
							cOK := true
							for _, ct := range cTerms {
								if lo, ok := isLo32(ct); ok {
									if !gotHL && lo == pHL {
										gotHL = true
										continue
									}
									if !gotLH && lo == pLH {
										gotLH = true
										continue
									}
								}
								if hi, ok := isHi32(ct); ok && pLL == railIRNoVal && isProdOf(hi, false, aVal, false, bVal) {
									pLL = hi
									continue
								}
								cOK = false
								break
							}
							if cOK && gotHL && gotLH && pLL != railIRNoVal {
								nd.op = irI64Umulh
								nd.arg0 = aVal
								nd.arg1 = bVal
								loMatches = append(loMatches, loMatch{pLL: pLL, c: carry, a: aVal, b: bVal})
								continue
							}
						}
					}
				}
			}
		}
		if len(loMatches) > 0 {
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || (nd.op != irI64Or && nd.op != irI64Add) {
					continue
				}
				lo, okLo := isLo32(nd.arg0)
				sh, okSh := isShl32(nd.arg1)
				if !okLo || !okSh {
					lo, okLo = isLo32(nd.arg1)
					sh, okSh = isShl32(nd.arg0)
				}
				if !okLo || !okSh {
					continue
				}
				for _, lm := range loMatches {
					if lo == lm.pLL && sh == lm.c {
						nd.op = irI64Mul
						nd.arg0 = lm.a
						nd.arg1 = lm.b
						break
					}
				}
			}
		}
	}
}

// irKnownTZ32 returns a conservative lower bound on trailing zero bits of a 32-bit
// SSA value (used to prove uint32(base) + C cannot wrap when C < (1 << tz)).
func (f *irFunc) irKnownTZ32(v uint16, depth int) int {
	if v == railIRNoVal || int(v) >= len(f.nodes) || depth > 3 {
		return 0
	}
	nd := &f.nodes[v]
	switch nd.op {
	case irConstI32:
		return bits.TrailingZeros32(uint32(nd.imm64))
	case irI32Shl:
		if nd.arg1 != railIRNoVal && int(nd.arg1) < len(f.nodes) && f.nodes[nd.arg1].op == irConstI32 {
			return int(f.nodes[nd.arg1].imm64 & 31)
		}
	case irI32And:
		tz := 0
		if nd.arg1 != railIRNoVal && int(nd.arg1) < len(f.nodes) && f.nodes[nd.arg1].op == irConstI32 {
			tz = bits.TrailingZeros32(uint32(f.nodes[nd.arg1].imm64))
		}
		if nd.arg0 != railIRNoVal && int(nd.arg0) < len(f.nodes) && f.nodes[nd.arg0].op == irConstI32 {
			if t := bits.TrailingZeros32(uint32(f.nodes[nd.arg0].imm64)); t > tz {
				tz = t
			}
		}
		return tz
	case irI32Mul:
		tz := 0
		if nd.arg1 != railIRNoVal && int(nd.arg1) < len(f.nodes) && f.nodes[nd.arg1].op == irConstI32 {
			tz = bits.TrailingZeros32(uint32(f.nodes[nd.arg1].imm64))
		}
		if nd.arg0 != railIRNoVal && int(nd.arg0) < len(f.nodes) && f.nodes[nd.arg0].op == irConstI32 {
			if t := bits.TrailingZeros32(uint32(f.nodes[nd.arg0].imm64)); t > tz {
				tz = t
			}
		}
		return tz
	case irI32Add, irI32Sub:
		if nd.op == irI32Add && nd.arg0 == nd.arg1 {
			t := f.irKnownTZ32(nd.arg0, depth+1) + 1
			if t > 32 {
				t = 32
			}
			return t
		}
		t0 := f.irKnownTZ32(nd.arg0, depth+1)
		if t0 == 0 {
			return 0
		}
		t1 := f.irKnownTZ32(nd.arg1, depth+1)
		if t1 < t0 {
			return t1
		}
		return t0
	case irPhi:
		if depth > 0 || int(nd.arg0) >= len(f.phis) {
			return 0
		}
		p := &f.phis[nd.arg0]
		if p.inCount == 0 {
			return 0
		}
		minTZ := 32
		for k := uint16(0); k < p.inCount; k++ {
			iv := f.phiInputs[p.inStart+uint32(k)].val
			if iv == v {
				continue
			}
			inNd := &f.nodes[iv]
			if (inNd.op == irI32Add || inNd.op == irI32Sub) && inNd.arg0 == v {
				t := f.irKnownTZ32(inNd.arg1, depth+1)
				if t < minTZ {
					minTZ = t
				}
			} else if inNd.op == irI32Add && inNd.arg1 == v {
				t := f.irKnownTZ32(inNd.arg0, depth+1)
				if t < minTZ {
					minTZ = t
				}
			} else {
				t := f.irKnownTZ32(iv, depth+1)
				if t < minTZ {
					minTZ = t
				}
			}
			if minTZ == 0 {
				return 0
			}
		}
		return minTZ
	}
	return 0
}

// foldSafeAddOffsets folds load/store(i32.add(base, C), off) -> load/store(base, off+C)
// whenever uint32(base)+C cannot wrap 2^32 and off+C fits in AMD64 signed disp32.
func (f *irFunc) foldSafeAddOffsets(guardMode, memBelow4GiB bool) bool {
	if !guardMode || len(f.blocks) == 0 {
		return false
	}
	fMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(fMark)
	var accessedEpoch []uint32
	var maxAccessedEnd []uint32
	var curEpoch uint32
	changed := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		curEpoch++
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.sub&irMemFlagMask != 0 {
				continue
			}
			addrV := nd.arg0
			if addrV != railIRNoVal && int(addrV) < len(f.nodes) {
				aNd := &f.nodes[addrV]
				if aNd.op == irI32Add && aNd.arg0 != railIRNoVal && aNd.arg1 != railIRNoVal {
					var baseV uint16
					var cVal uint32
					okAdd := false
					if f.nodes[aNd.arg1].op == irConstI32 {
						baseV = aNd.arg0
						cVal = uint32(f.nodes[aNd.arg1].imm64)
						okAdd = true
					} else if f.nodes[aNd.arg0].op == irConstI32 {
						baseV = aNd.arg1
						cVal = uint32(f.nodes[aNd.arg0].imm64)
						okAdd = true
					}
					if okAdd && cVal > 0 && !f.nodes[baseV].op.isConst() {
						newOff := uint64(nd.imm32) + uint64(cVal)
						if newOff <= 0x7FFF_FFFF {
							noWrap := false
							if cVal < 0x80000000 && f.irKnownLZ32(baseV) >= 1 {
								noWrap = true
							} else if tz := f.irKnownTZ32(baseV, 0); tz >= 32 || (tz >= 1 && cVal < (uint32(1)<<uint(tz))) {
								noWrap = true
							} else if accessedEpoch != nil && int(baseV) < len(accessedEpoch) && accessedEpoch[baseV] == curEpoch {
								if (memBelow4GiB && cVal < 65536) || cVal < maxAccessedEnd[baseV] {
									noWrap = true
								}
							}
							if noWrap {
								nd.arg0 = baseV
								nd.imm32 = uint32(newOff)
								addrV = baseV
								changed = true
							}
						}
					}
				}
			}
			if addrV != railIRNoVal && !f.nodes[addrV].op.isConst() {
				endOff := uint64(nd.imm32) + uint64(irMemSizeBytes(nd.sub))
				if endOff <= 0xFFFF_FFFF && (memBelow4GiB && nd.imm32 <= 4096 || endOff > 0) {
					if accessedEpoch == nil {
						accessedEpoch = irArenaMake[uint32](f.tmpArena, len(f.nodes))
						maxAccessedEnd = irArenaMake[uint32](f.tmpArena, len(f.nodes))
					}
					if int(addrV) < len(accessedEpoch) {
						if accessedEpoch[addrV] != curEpoch {
							accessedEpoch[addrV] = curEpoch
							maxAccessedEnd[addrV] = uint32(endOff)
						} else if uint32(endOff) > maxAccessedEnd[addrV] {
							maxAccessedEnd[addrV] = uint32(endOff)
						}
					}
				}
			}
		}
	}
	return changed
}

// promoteLoopGlobals promotes read-modify-write Wasm globals inside an innermost
// call-free loop into SSA Phis while keeping irGlobalSet write-through for exact
// trap semantics.
func (f *irFunc) promoteLoopGlobals(
	hdrID, preID uint16,
	hdrRPO int,
	natBlks []uint16,
	rpoIdx []int,
	dominates func(a, b uint16) bool,
	calleeClobbers []irCalleeClobber,
) {
	hdr := &f.blocks[hdrID]
	pre := &f.blocks[preID]
	if len(natBlks) == 0 || len(natBlks) > 96 || len(f.nodes) >= railIRMaxNodes-64 || len(f.phis) >= 65500 {
		return
	}
	var bodyBuf [96]uint16
	bodyRPO := append(bodyBuf[:0], natBlks...)
	slices.SortFunc(bodyRPO, func(a, b uint16) int {
		return cmp.Compare(rpoIdx[a], rpoIdx[b])
	})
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
		b := &f.blocks[bid]
		if b.isLoopHdr {
			return
		}
		for _, p := range b.preds {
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
	for _, p := range hdr.preds {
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
		typ  machineType
	}
	var stats []gStat
	totalCalls := 0
	for _, bid := range bodyRPO {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irCall || nd.op == irCallIndirect {
				totalCalls++
				continue
			}
			if nd.op != irGlobalGet && nd.op != irGlobalSet {
				continue
			}
			g := nd.imm32
			idx := -1
			for k := range stats {
				if stats[k].g == g {
					idx = k
					break
				}
			}
			if idx < 0 {
				typ := nd.typ
				if nd.op == irGlobalSet {
					typ = f.nodes[nd.arg0].typ
				}
				idx = len(stats)
				stats = append(stats, gStat{g: g, typ: typ})
			}
			if nd.op == irGlobalGet {
				stats[idx].gets++
			} else {
				stats[idx].sets++
			}
		}
	}
	if len(stats) == 0 || totalCalls > 16 {
		return
	}
	slices.SortFunc(stats, func(a, b gStat) int {
		if c := cmp.Compare(b.gets+b.sets, a.gets+a.sets); c != 0 {
			return c
		}
		return cmp.Compare(a.g, b.g)
	})

	callMayWriteGlobal := func(nd *irNode, g uint32) bool {
		if nd.op == irCall {
			tgt := int(nd.imm32)
			if tgt >= 0 && tgt < len(calleeClobbers) && calleeClobbers[tgt].globalsValid {
				if g < 64 {
					return (calleeClobbers[tgt].writtenGlobals & (1 << g)) != 0
				}
				return calleeClobbers[tgt].writesHighGlobal
			}
		}
		return true
	}

	type gRemapPair struct{ old, new uint16 }
	var remap []gRemapPair
	lookupRemap := func(v uint16) uint16 {
		for _, p := range remap {
			if p.old == v {
				return p.new
			}
		}
		return v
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
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if !nd.dead && (nd.op == irCall || nd.op == irCallIndirect) && callMayWriteGlobal(nd, st.g) {
				hdrClobbersG = true
				break
			}
		}
		if hdrClobbersG {
			continue
		}
		if st.typ.isFloat() {
			if fpPromoted >= 4 {
				continue
			}
		} else {
			if gpPromoted >= 4 {
				continue
			}
		}
		if len(f.nodes)+len(bodyRPO)+totalCalls+4 >= railIRMaxNodes || len(f.phis)+len(bodyRPO)+2 >= 65530 {
			break
		}
		g := st.g
		initID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op: irGlobalGet, typ: st.typ, imm32: g, block: preID,
			physReg: regNone, homeSlot: railIRNoSlot,
		})
		pre.nodes = append(pre.nodes, initID)

		pIdx := len(f.phis)
		inStart := uint32(len(f.phiInputs))
		f.phiInputs = append(f.phiInputs, irPhiInput{pred: preID, val: initID})
		for _, bp := range backPreds {
			f.phiInputs = append(f.phiInputs, irPhiInput{pred: bp, val: railIRNoVal})
		}
		inCnt := uint16(1 + len(backPreds))
		phiID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op: irPhi, typ: st.typ, arg0: uint16(pIdx), block: hdrID,
			physReg: regNone, homeSlot: railIRNoSlot,
		})
		hdr.phis = append(hdr.phis, phiID)
		f.phis = append(f.phis, irPhiDesc{
			valID: phiID, local: 0xFFFF, typ: st.typ, block: hdrID,
			inStart: inStart, inCount: inCnt, inCap: inCnt,
		})

		for bi, bid := range bodyRPO {
			b := &f.blocks[bid]
			var curVal uint16
			if bi == 0 {
				curVal = phiID
			} else {
				firstVal := railIRNoVal
				allSame := true
				var inPredsBuf [8]irPhiInput
				inPreds := inPredsBuf[:0]
				for _, p := range b.preds {
					if rpoIdx[p] < 0 {
						continue
					}
					pi := posInBody(p)
					pv := blkOut[pi]
					inPreds = append(inPreds, irPhiInput{pred: p, val: pv})
					if firstVal == railIRNoVal {
						firstVal = pv
					} else if pv != firstVal {
						allSame = false
					}
				}
				if allSame || len(inPreds) <= 1 {
					curVal = firstVal
				} else {
					mpIdx := len(f.phis)
					mStart := uint32(len(f.phiInputs))
					f.phiInputs = append(f.phiInputs, inPreds...)
					mCnt := uint16(len(inPreds))
					mPhiID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irPhi, typ: st.typ, arg0: uint16(mpIdx), block: bid,
						physReg: regNone, homeSlot: railIRNoSlot,
					})
					b.phis = append(b.phis, mPhiID)
					f.phis = append(f.phis, irPhiDesc{
						valID: mPhiID, local: 0xFFFF, typ: st.typ, block: bid,
						inStart: mStart, inCount: mCnt, inCap: mCnt,
					})
					curVal = mPhiID
				}
			}
			for ni := 0; ni < len(b.nodes); ni++ {
				nid := b.nodes[ni]
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irCall || nd.op == irCallIndirect {
					if callMayWriteGlobal(nd, g) {
						reID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irGlobalGet, typ: st.typ, imm32: g, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						b.nodes = append(b.nodes, 0)
						copy(b.nodes[ni+2:], b.nodes[ni+1:])
						b.nodes[ni+1] = reID
						curVal = reID
						ni++
					}
					continue
				}
				if nd.imm32 != g {
					continue
				}
				if nd.op == irGlobalGet {
					remap = append(remap, gRemapPair{old: nid, new: curVal})
					nd.dead = true
				} else if nd.op == irGlobalSet {
					v := lookupRemap(nd.arg0)
					nd.arg0 = v
					curVal = v
				}
			}
			blkOut[bi] = curVal
		}
		for k, bp := range backPreds {
			f.phiInputs[inStart+1+uint32(k)].val = blkOut[posInBody(bp)]
		}
		if st.typ.isFloat() {
			fpPromoted++
		} else {
			gpPromoted++
		}
	}
	if len(remap) == 0 {
		return
	}
	for _, bid := range f.rpo[hdrRPO:] {
		if !dominates(hdrID, bid) {
			continue
		}
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			b.termCond = lookupRemap(b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					f.extraArgs[nd.arg0+k] = lookupRemap(f.extraArgs[nd.arg0+k])
				}
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
				nd.arg0 = lookupRemap(nd.arg0)
				nd.arg1 = lookupRemap(nd.arg1)
				nd.arg2 = lookupRemap(nd.arg2)
			case irLoad:
				nd.arg0 = lookupRemap(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = lookupRemap(nd.arg2)
				}
			case irStore:
				nd.arg0 = lookupRemap(nd.arg0)
				nd.arg1 = lookupRemap(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = lookupRemap(nd.arg2)
				}
			case irGlobalGet, irMemSize, irHostConstBase:
			default:
				nd.arg0 = lookupRemap(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					nd.arg1 = lookupRemap(nd.arg1)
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
			inp.val = lookupRemap(inp.val)
		}
	}
}

// lowerLoopConstDivRem lowers in-loop unsigned division/remainder by non-power-of-2
// constants into explicit SSA magic multiplications (irI32Umulh / irI64Umulh +
// hoisted magic/divisor constants), replacing 20-40 cycle x86 DIV instructions.
func (f *irFunc) lowerLoopConstDivRem() bool {
	if !f.hasAnyLoop || len(f.nodes) >= railIRMaxNodes-64 {
		return false
	}
	type divKey struct {
		is64   bool
		signed bool
		x      uint16
		d      uint64
	}
	var remap map[uint16]uint16
	changed := false
	// Lazily compute immediate dominators only if a loop contains a variable
	// i32 div/rem whose divisor might be a proven positive power-of-2 Phi.
	domReady := false
	var idomArr []int
	var rpoIdxArr []int
	ensureDom := func() {
		if domReady {
			return
		}
		domReady = true
		nBlks := len(f.blocks)
		rpoIdxArr = make([]int, nBlks)
		for i := range rpoIdxArr {
			rpoIdxArr[i] = -1
		}
		for i, b0 := range f.rpo {
			rpoIdxArr[b0] = i
		}
		idomArr = make([]int, nBlks)
		for i := range idomArr {
			idomArr[i] = -1
		}
		idomArr[f.rpo[0]] = 0
		intersect := func(b1, b2 int) int {
			for b1 != b2 {
				for b1 > b2 {
					b1 = idomArr[f.rpo[b1]]
				}
				for b2 > b1 {
					b2 = idomArr[f.rpo[b2]]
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
					if int(p) < nBlks && rpoIdxArr[p] >= 0 && idomArr[p] >= 0 {
						if newIdom < 0 {
							newIdom = rpoIdxArr[p]
						} else {
							newIdom = intersect(rpoIdxArr[p], newIdom)
						}
					}
				}
				if newIdom >= 0 && idomArr[b0] != newIdom {
					idomArr[b0] = newIdom
					ch = true
				}
			}
		}
	}
	dominates := func(a, b uint16) bool {
		if a == b {
			return true
		}
		aRPO := rpoIdxArr[a]
		if aRPO < 0 || rpoIdxArr[b] < 0 {
			return false
		}
		cur := b
		for steps := 0; steps <= len(f.rpo); steps++ {
			pr := idomArr[cur]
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
	var pow2Ranges map[uint16][2]uint32
	var provenPosPow2Range func(v, useBlk uint16, depth int) (bool, uint32, uint32)
	provenPosPow2Range = func(v, useBlk uint16, depth int) (bool, uint32, uint32) {
		if depth > 6 || v == railIRNoVal || int(v) >= len(f.nodes) {
			return false, 0, 0
		}
		if r, ok := pow2Ranges[v]; ok {
			return true, r[0], r[1]
		}
		vn := &f.nodes[v]
		if vn.dead {
			return false, 0, 0
		}
		switch vn.op {
		case irConstI32:
			c := uint32(vn.imm64)
			if c >= 1 && c <= 0x4000_0000 && (c&(c-1)) == 0 {
				return true, c, c
			}
		case irCopy:
			return provenPosPow2Range(vn.arg0, useBlk, depth+1)
		case irSelect:
			ok0, lo0, hi0 := provenPosPow2Range(vn.arg0, useBlk, depth+1)
			if !ok0 {
				return false, 0, 0
			}
			ok1, lo1, hi1 := provenPosPow2Range(vn.arg1, useBlk, depth+1)
			if !ok1 {
				return false, 0, 0
			}
			if lo1 < lo0 {
				lo0 = lo1
			}
			if hi1 > hi0 {
				hi0 = hi1
			}
			return true, lo0, hi0
		case irPhi:
			if int(vn.block) < len(f.blocks) && !f.blocks[vn.block].isLoopHdr {
				pd := &f.phis[vn.arg0]
				if pd.inCount >= 1 && pd.inCount <= 4 {
					var lo, hi uint32 = 0x7FFF_FFFF, 0
					for k := uint16(0); k < pd.inCount; k++ {
						inp := f.phiInputs[pd.inStart+uint32(k)]
						okI, loI, hiI := provenPosPow2Range(inp.val, useBlk, depth+1)
						if !okI {
							return false, 0, 0
						}
						if loI < lo {
							lo = loI
						}
						if hiI > hi {
							hi = hiI
						}
					}
					if lo <= hi {
						return true, lo, hi
					}
				}
			}
		case irI32DivS, irI32DivU:
			if vn.arg0 != railIRNoVal && int(vn.arg0) < len(f.nodes) && f.nodes[vn.arg0].op == irConstI32 {
				c := uint32(f.nodes[vn.arg0].imm64)
				if c >= 1 && c <= 0x4000_0000 && (c&(c-1)) == 0 {
					if ok1, lo1, hi1 := provenPosPow2Range(vn.arg1, useBlk, depth+1); ok1 && hi1 <= c {
						return true, c / hi1, c / lo1
					}
				}
			}
		case irI32ShrU:
			if vn.arg0 != railIRNoVal && int(vn.arg0) < len(f.nodes) && f.nodes[vn.arg0].op == irConstI32 &&
				vn.arg1 != railIRNoVal && int(vn.arg1) < len(f.nodes) && f.nodes[vn.arg1].op == irI32Ctz {
				c := uint32(f.nodes[vn.arg0].imm64)
				if c >= 1 && c <= 0x4000_0000 && (c&(c-1)) == 0 {
					if ok1, lo1, hi1 := provenPosPow2Range(f.nodes[vn.arg1].arg0, useBlk, depth+1); ok1 && hi1 <= c {
						return true, c / hi1, c / lo1
					}
				}
			}
			if vn.arg1 != railIRNoVal && int(vn.arg1) < len(f.nodes) && f.nodes[vn.arg1].op == irConstI32 {
				sh := uint32(f.nodes[vn.arg1].imm64) & 31
				if ok0, lo0, hi0 := provenPosPow2Range(vn.arg0, useBlk, depth+1); ok0 && (lo0>>sh) >= 1 {
					return true, lo0 >> sh, hi0 >> sh
				}
			}
		case irI32Shl:
			if vn.arg0 != railIRNoVal && vn.arg1 != railIRNoVal &&
				f.nodes[vn.arg0].op == irConstI32 && uint32(f.nodes[vn.arg0].imm64) == 1 {
				shn := &f.nodes[vn.arg1]
				if !shn.dead && shn.op == irI32And {
					if shn.arg1 != railIRNoVal && f.nodes[shn.arg1].op == irConstI32 && uint32(f.nodes[shn.arg1].imm64) <= 30 {
						return true, 1, uint32(1) << uint32(f.nodes[shn.arg1].imm64)
					}
					if shn.arg0 != railIRNoVal && f.nodes[shn.arg0].op == irConstI32 && uint32(f.nodes[shn.arg0].imm64) <= 30 {
						return true, 1, uint32(1) << uint32(f.nodes[shn.arg0].imm64)
					}
				}
			}
			if vn.arg1 != railIRNoVal && int(vn.arg1) < len(f.nodes) && f.nodes[vn.arg1].op == irConstI32 {
				sh := uint32(f.nodes[vn.arg1].imm64) & 31
				if ok0, lo0, hi0 := provenPosPow2Range(vn.arg0, useBlk, depth+1); ok0 && (uint64(hi0)<<sh) <= 0x4000_0000 {
					return true, lo0 << sh, hi0 << sh
				}
			}
		}
		return false, 0, 0
	}
	// provenPosPow2 checks whether divisor d is proven to be 2^sh with 0 <= sh <= 30
	// at useBlk. If shiftNode != railIRNoVal, shiftNode already holds sh; otherwise
	// irI32Ctz(d) yields sh.
	provenPosPow2 := func(d, useBlk uint16) (ok bool, shiftNode uint16) {
		if d == railIRNoVal || int(d) >= len(f.nodes) {
			return false, railIRNoVal
		}
		dn := &f.nodes[d]
		if dn.dead {
			return false, railIRNoVal
		}
		// Case 1: d = 1 << sh where sh is proven in [0, 30].
		if dn.op == irI32Shl && dn.arg0 != railIRNoVal && dn.arg1 != railIRNoVal &&
			f.nodes[dn.arg0].op == irConstI32 && uint32(f.nodes[dn.arg0].imm64) == 1 {
			sh := dn.arg1
			shn := &f.nodes[sh]
			if !shn.dead && shn.op == irI32And && shn.arg1 != railIRNoVal && f.nodes[shn.arg1].op == irConstI32 && uint32(f.nodes[shn.arg1].imm64) <= 30 {
				return true, sh
			}
			if !shn.dead && shn.op == irI32And && shn.arg0 != railIRNoVal && f.nodes[shn.arg0].op == irConstI32 && uint32(f.nodes[shn.arg0].imm64) <= 30 {
				return true, sh
			}
		}
		if okR, _, _ := provenPosPow2Range(d, useBlk, 0); okR {
			return true, railIRNoVal
		}
		// Case 2: d is a 2-input loop-header Phi starting at positive pow2 c0 <= 2^30,
		// stepping by d << k (1 <= k <= 30), and guarded on the dominating loop-body
		// entry edge by d <= C or d < C with (maxBodyVal << k) < 2^31 (so d can never
		// overflow to 0 or negative).
		if dn.op != irPhi {
			return false, railIRNoVal
		}
		hdrID := dn.block
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || hdr.term != irTermBranch || hdr.termCond == railIRNoVal ||
			hdr.succ0 == railIRNoBlock || hdr.succ1 == railIRNoBlock || hdr.succ0 == hdr.succ1 {
			return false, railIRNoVal
		}
		pd := &f.phis[dn.arg0]
		if pd.inCount != 2 {
			return false, railIRNoVal
		}
		var initVal, backVal, backPred uint16 = railIRNoVal, railIRNoVal, railIRNoBlock
		for k := uint16(0); k < 2; k++ {
			inp := f.phiInputs[pd.inStart+uint32(k)]
			if inp.val != railIRNoVal && int(inp.val) < len(f.nodes) && f.nodes[inp.val].op == irConstI32 && initVal == railIRNoVal {
				initVal = inp.val
			} else {
				backVal = inp.val
				backPred = inp.pred
			}
		}
		if initVal == railIRNoVal || backVal == railIRNoVal || backPred == railIRNoBlock {
			return false, railIRNoVal
		}
		c0 := uint32(f.nodes[initVal].imm64)
		if c0 == 0 || c0 > 0x4000_0000 || (c0&(c0-1)) != 0 {
			return false, railIRNoVal
		}
		bn := &f.nodes[backVal]
		if bn.dead {
			return false, railIRNoVal
		}
		var stepK uint32
		if bn.op == irI32Shl && bn.arg0 == d && bn.arg1 != railIRNoVal && f.nodes[bn.arg1].op == irConstI32 {
			stepK = uint32(f.nodes[bn.arg1].imm64) & 31
		} else if bn.op == irI32Mul {
			var mulC uint32
			if bn.arg0 == d && bn.arg1 != railIRNoVal && f.nodes[bn.arg1].op == irConstI32 {
				mulC = uint32(f.nodes[bn.arg1].imm64)
			} else if bn.arg1 == d && bn.arg0 != railIRNoVal && f.nodes[bn.arg0].op == irConstI32 {
				mulC = uint32(f.nodes[bn.arg0].imm64)
			}
			if mulC >= 2 && mulC <= 0x4000_0000 && (mulC&(mulC-1)) == 0 {
				stepK = uint32(bits.TrailingZeros32(mulC))
			}
		}
		if stepK == 0 || stepK > 30 {
			return false, railIRNoVal
		}
		ensureDom()
		var bodySucc uint16 = railIRNoBlock
		bodyIsTrue := false
		for edge := 0; edge < 2; edge++ {
			s := hdr.succ0
			if edge == 1 {
				s = hdr.succ1
			}
			sb := &f.blocks[s]
			if len(sb.preds) == 1 && sb.preds[0] == hdrID && dominates(s, useBlk) && dominates(s, backPred) {
				bodySucc = s
				bodyIsTrue = edge == 0
				break
			}
		}
		if bodySucc == railIRNoBlock {
			return false, railIRNoVal
		}
		cond := hdr.termCond
		isTrue := bodyIsTrue
		for hops := 0; hops < 2 && cond != railIRNoVal && int(cond) < len(f.nodes) && f.nodes[cond].op == irI32Eqz; hops++ {
			cond = f.nodes[cond].arg0
			isTrue = !isTrue
		}
		if cond == railIRNoVal || int(cond) >= len(f.nodes) || f.nodes[cond].dead {
			return false, railIRNoVal
		}
		cn := &f.nodes[cond]
		op := cn.op
		if op < irI32Eq || op > irI32GeU {
			return false, railIRNoVal
		}
		if !isTrue {
			op = invertIntCmpOp(op)
		}
		var limC uint16 = railIRNoVal
		if cn.arg0 == d {
			limC = cn.arg1
		} else if cn.arg1 == d {
			limC = cn.arg0
			op = swapIntCmpOp(op)
		}
		if limC == railIRNoVal || int(limC) >= len(f.nodes) || f.nodes[limC].op != irConstI32 {
			return false, railIRNoVal
		}
		var maxBodyVal int64
		switch op {
		case irI32LeS:
			maxBodyVal = int64(int32(f.nodes[limC].imm64))
		case irI32LtS:
			maxBodyVal = int64(int32(f.nodes[limC].imm64)) - 1
		case irI32LeU:
			u := uint32(f.nodes[limC].imm64)
			if u > 0x4000_0000 {
				return false, railIRNoVal
			}
			maxBodyVal = int64(u)
		case irI32LtU:
			u := uint32(f.nodes[limC].imm64)
			if u == 0 || u-1 > 0x4000_0000 {
				return false, railIRNoVal
			}
			maxBodyVal = int64(u - 1)
		default:
			return false, railIRNoVal
		}
		if maxBodyVal <= 0 || maxBodyVal > 0x4000_0000 {
			return false, railIRNoVal
		}
		if (uint64(maxBodyVal) << stepK) >= 0x8000_0000 {
			return false, railIRNoVal
		}
		return true, railIRNoVal
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.loopDepth == 0 || len(b.nodes) == 0 {
			continue
		}
		hasCand := false
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.arg1 == railIRNoVal {
				continue
			}
			if (nd.op == irI32DivU || nd.op == irI32RemU || nd.op == irI64DivU || nd.op == irI64RemU ||
				nd.op == irI32DivS || nd.op == irI32RemS || nd.op == irI64DivS || nd.op == irI64RemS) && f.nodes[nd.arg1].op.isConst() {
				hasCand = true
				break
			}
			if (nd.op == irI32DivS || nd.op == irI32RemS || nd.op == irI32DivU || nd.op == irI32RemU) &&
				!f.nodes[nd.arg1].op.isConst() {
				switch f.nodes[nd.arg1].op {
				case irPhi, irI32Shl, irSelect, irCopy, irI32DivS, irI32DivU, irI32ShrU:
					hasCand = true
				}
				if hasCand {
					break
				}
			}
		}
		if !hasCand {
			continue
		}
		var qCache map[divKey]uint16
		var pow2Sh map[uint16]uint16
		var pow2Mask map[uint16]uint16
		newNodes := make([]uint16, 0, len(b.nodes)+8)
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || len(f.nodes) >= railIRMaxNodes-16 {
				newNodes = append(newNodes, nid)
				continue
			}
			if (nd.op == irI32DivU || nd.op == irI32RemU) && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
				d := uint32(f.nodes[nd.arg1].imm64)
				if d >= 3 && (d&(d-1)) != 0 {
					magic, shift, add := railcore.MagicU(uint64(d), 32)
					use64Magic := add || shift >= 32
					if use64Magic {
						if lz := f.irKnownLZ32(nd.arg0); lz >= 1 {
							maxX := uint64((uint32(1) << (32 - lz)) - 1)
							m := ((uint64(1) << 32) + uint64(d) - 1) / uint64(d)
							err := m*uint64(d) - (uint64(1) << 32)
							if m <= 0xFFFFFFFF && (err == 0 || maxX < (uint64(1)<<32)/err) {
								magic, shift, use64Magic = m, 0, false
							}
						}
					}
					if !use64Magic || len(f.nodes) < railIRMaxNodes-24 {
						x := nd.arg0
						isRem := nd.op == irI32RemU
						key := divKey{is64: false, x: x, d: uint64(d)}
						if qCache == nil {
							qCache = make(map[divKey]uint16, 4)
						}
						qID, haveQ := qCache[key]
						if !haveQ {
							if !use64Magic {
								cMag := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irConstI32, typ: mtI32, imm64: magic, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot, remat: true,
								})
								newNodes = append(newNodes, cMag)
								if !isRem {
									nd = &f.nodes[nid]
									nd.op = irI32Umulh
									nd.sub = uint8(shift)
									nd.arg0 = x
									nd.arg1 = cMag
									qCache[key] = nid
									newNodes = append(newNodes, nid)
									changed = true
									continue
								}
								qID = uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI32Umulh, typ: mtI32, sub: uint8(shift), arg0: x, arg1: cMag, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot,
								})
								newNodes = append(newNodes, qID)
								qCache[key] = qID
							} else {
								mag64 := (^uint64(0))/uint64(d) + 1
								cMag64 := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irConstI64, typ: mtI64, imm64: mag64, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot, remat: false,
								})
								x64 := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI64ExtendI32U, typ: mtI64, arg0: x, arg1: railIRNoVal, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot,
								})
								q64 := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI64Umulh, typ: mtI64, arg0: x64, arg1: cMag64, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot,
								})
								newNodes = append(newNodes, cMag64, x64, q64)
								if !isRem {
									nd = &f.nodes[nid]
									nd.op = irI32WrapI64
									nd.arg0 = q64
									nd.arg1 = railIRNoVal
									qCache[key] = nid
									newNodes = append(newNodes, nid)
									changed = true
									continue
								}
								qID = uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI32WrapI64, typ: mtI32, arg0: q64, arg1: railIRNoVal, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot,
								})
								newNodes = append(newNodes, qID)
								qCache[key] = qID
							}
						} else if !isRem {
							if remap == nil {
								remap = make(map[uint16]uint16, 4)
							}
							remap[nid] = qID
							f.nodes[nid].dead = true
							changed = true
							continue
						}
						cD := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: uint64(d), block: bid,
							physReg: regNone, homeSlot: railIRNoSlot, remat: true,
						})
						newNodes = append(newNodes, cD)
						prodID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32Mul, typ: mtI32, arg0: qID, arg1: cD, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						newNodes = append(newNodes, prodID)
						nd = &f.nodes[nid]
						nd.op = irI32Sub
						nd.arg0 = x
						nd.arg1 = prodID
						newNodes = append(newNodes, nid)
						changed = true
						continue
					}
				}
			} else if (nd.op == irI64DivU || nd.op == irI64RemU) && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI64 {
				d := f.nodes[nd.arg1].imm64
				if d >= 3 && (d&(d-1)) != 0 {
					if magic, shift, add := railcore.MagicU(d, 64); !add && shift < 64 {
						x := nd.arg0
						isRem := nd.op == irI64RemU
						key := divKey{is64: true, x: x, d: d}
						if qCache == nil {
							qCache = make(map[divKey]uint16, 4)
						}
						qID, haveQ := qCache[key]
						if !haveQ {
							cMag := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irConstI64, typ: mtI64, imm64: magic, block: bid,
								physReg: regNone, homeSlot: railIRNoSlot, remat: false,
							})
							newNodes = append(newNodes, cMag)
							if !isRem {
								nd = &f.nodes[nid]
								nd.op = irI64Umulh
								nd.sub = uint8(shift)
								nd.arg0 = x
								nd.arg1 = cMag
								qCache[key] = nid
								newNodes = append(newNodes, nid)
								changed = true
								continue
							}
							qID = uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irI64Umulh, typ: mtI64, sub: uint8(shift), arg0: x, arg1: cMag, block: bid,
								physReg: regNone, homeSlot: railIRNoSlot,
							})
							newNodes = append(newNodes, qID)
							qCache[key] = qID
						} else if !isRem {
							if remap == nil {
								remap = make(map[uint16]uint16, 4)
							}
							remap[nid] = qID
							f.nodes[nid].dead = true
							changed = true
							continue
						}
						cD := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI64, typ: mtI64, imm64: d, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot, remat: d <= 0x7FFF_FFFF,
						})
						newNodes = append(newNodes, cD)
						prodID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI64Mul, typ: mtI64, arg0: qID, arg1: cD, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						newNodes = append(newNodes, prodID)
						nd = &f.nodes[nid]
						nd.op = irI64Sub
						nd.arg0 = x
						nd.arg1 = prodID
						newNodes = append(newNodes, nid)
						changed = true
						continue
					}
				}
			} else if (nd.op == irI32DivS || nd.op == irI32RemS) && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
				sc32 := int32(f.nodes[nd.arg1].imm64)
				neg := sc32 < 0
				ad := uint64(sc32)
				if neg && sc32 != -2147483648 {
					ad = uint64(-int64(sc32))
				}
				if sc32 != -2147483648 && ad >= 3 && (ad&(ad-1)) != 0 && len(f.nodes) < railIRMaxNodes-24 {
					x := nd.arg0
					isRem := nd.op == irI32RemS
					nonNeg := f.irKnownLZ32(x) >= 1
					key := divKey{is64: false, signed: !nonNeg, x: x, d: ad}
					if qCache == nil {
						qCache = make(map[divKey]uint16, 4)
					}
					qPos, haveQ := qCache[key]
					if !haveQ {
						if nonNeg {
							d32 := uint32(ad)
							magic, shift, add := railcore.MagicU(ad, 32)
							use64Magic := add || shift >= 32
							if use64Magic {
								lz := f.irKnownLZ32(x)
								maxX := uint64((uint32(1) << (32 - lz)) - 1)
								m := ((uint64(1) << 32) + ad - 1) / ad
								err := m*ad - (uint64(1) << 32)
								if m <= 0xFFFFFFFF && (err == 0 || maxX < (uint64(1)<<32)/err) {
									magic, shift, use64Magic = m, 0, false
								}
							}
							if !use64Magic {
								cMag := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irConstI32, typ: mtI32, imm64: magic, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot, remat: true,
								})
								newNodes = append(newNodes, cMag)
								if !isRem && !neg {
									nd = &f.nodes[nid]
									nd.op = irI32Umulh
									nd.sub = uint8(shift)
									nd.arg0 = x
									nd.arg1 = cMag
									qCache[key] = nid
									newNodes = append(newNodes, nid)
									changed = true
									continue
								}
								qPos = uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI32Umulh, typ: mtI32, sub: uint8(shift), arg0: x, arg1: cMag, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot,
								})
								newNodes = append(newNodes, qPos)
								qCache[key] = qPos
							} else {
								mag64 := (^uint64(0))/uint64(d32) + 1
								cMag64 := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irConstI64, typ: mtI64, imm64: mag64, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot, remat: false,
								})
								x64 := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI64ExtendI32U, typ: mtI64, arg0: x, arg1: railIRNoVal, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot,
								})
								q64 := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI64Umulh, typ: mtI64, arg0: x64, arg1: cMag64, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot,
								})
								newNodes = append(newNodes, cMag64, x64, q64)
								if !isRem && !neg {
									nd = &f.nodes[nid]
									nd.op = irI32WrapI64
									nd.arg0 = q64
									nd.arg1 = railIRNoVal
									qCache[key] = nid
									newNodes = append(newNodes, nid)
									changed = true
									continue
								}
								qPos = uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI32WrapI64, typ: mtI32, arg0: q64, arg1: railIRNoVal, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot,
								})
								newNodes = append(newNodes, qPos)
								qCache[key] = qPos
							}
						} else {
							magic, shift, addN := railcore.MagicS(ad, 32)
							cMag := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irConstI32, typ: mtI32, imm64: uint64(uint32(int32(magic))), block: bid,
								physReg: regNone, homeSlot: railIRNoSlot, remat: true,
							})
							newNodes = append(newNodes, cMag)
							var hiID uint16
							if !addN && shift < 32 {
								hiID = uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI32Smulh, typ: mtI32, sub: uint8(shift), arg0: x, arg1: cMag, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot,
								})
								newNodes = append(newNodes, hiID)
							} else {
								hi0 := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI32Smulh, typ: mtI32, sub: 0, arg0: x, arg1: cMag, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot,
								})
								sumID := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI32Add, typ: mtI32, arg0: hi0, arg1: x, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot,
								})
								newNodes = append(newNodes, hi0, sumID)
								hiID = sumID
								if shift > 0 {
									cSh := uint16(len(f.nodes))
									f.nodes = append(f.nodes, irNode{
										op: irConstI32, typ: mtI32, imm64: uint64(shift), block: bid,
										physReg: regNone, homeSlot: railIRNoSlot, remat: true,
									})
									hiID = uint16(len(f.nodes))
									f.nodes = append(f.nodes, irNode{
										op: irI32ShrS, typ: mtI32, arg0: sumID, arg1: cSh, block: bid,
										physReg: regNone, homeSlot: railIRNoSlot,
									})
									newNodes = append(newNodes, cSh, hiID)
								}
							}
							c31 := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irConstI32, typ: mtI32, imm64: 31, block: bid,
								physReg: regNone, homeSlot: railIRNoSlot, remat: true,
							})
							sgnID := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irI32ShrU, typ: mtI32, arg0: hiID, arg1: c31, block: bid,
								physReg: regNone, homeSlot: railIRNoSlot,
							})
							newNodes = append(newNodes, c31, sgnID)
							if !isRem && !neg {
								nd = &f.nodes[nid]
								nd.op = irI32Add
								nd.arg0 = hiID
								nd.arg1 = sgnID
								qCache[key] = nid
								newNodes = append(newNodes, nid)
								changed = true
								continue
							}
							qPos = uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irI32Add, typ: mtI32, arg0: hiID, arg1: sgnID, block: bid,
								physReg: regNone, homeSlot: railIRNoSlot,
							})
							newNodes = append(newNodes, qPos)
							qCache[key] = qPos
						}
					} else if !isRem && !neg {
						if remap == nil {
							remap = make(map[uint16]uint16, 4)
						}
						remap[nid] = qPos
						f.nodes[nid].dead = true
						changed = true
						continue
					}
					if !isRem {
						c0 := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: 0, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot, remat: true,
						})
						newNodes = append(newNodes, c0)
						nd = &f.nodes[nid]
						nd.op = irI32Sub
						nd.arg0 = c0
						nd.arg1 = qPos
						newNodes = append(newNodes, nid)
						changed = true
						continue
					}
					cD := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irConstI32, typ: mtI32, imm64: ad, block: bid,
						physReg: regNone, homeSlot: railIRNoSlot, remat: true,
					})
					prodID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irI32Mul, typ: mtI32, arg0: qPos, arg1: cD, block: bid,
						physReg: regNone, homeSlot: railIRNoSlot,
					})
					newNodes = append(newNodes, cD, prodID)
					nd = &f.nodes[nid]
					nd.op = irI32Sub
					nd.arg0 = x
					nd.arg1 = prodID
					newNodes = append(newNodes, nid)
					changed = true
					continue
				}
			} else if (nd.op == irI64DivS || nd.op == irI64RemS) && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI64 {
				sc64 := int64(f.nodes[nd.arg1].imm64)
				neg := sc64 < 0
				ad := uint64(sc64)
				if neg && sc64 != -1<<63 {
					ad = uint64(-sc64)
				}
				if sc64 != -1<<63 && ad >= 3 && (ad&(ad-1)) != 0 && len(f.nodes) < railIRMaxNodes-24 {
					x := nd.arg0
					isRem := nd.op == irI64RemS
					key := divKey{is64: true, signed: true, x: x, d: ad}
					if qCache == nil {
						qCache = make(map[divKey]uint16, 4)
					}
					qPos, haveQ := qCache[key]
					if !haveQ {
						magic, shift, addN := railcore.MagicS(ad, 64)
						cMag := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI64, typ: mtI64, imm64: uint64(magic), block: bid,
							physReg: regNone, homeSlot: railIRNoSlot, remat: false,
						})
						newNodes = append(newNodes, cMag)
						var hiID uint16
						if !addN && shift < 64 {
							hiID = uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irI64Smulh, typ: mtI64, sub: uint8(shift), arg0: x, arg1: cMag, block: bid,
								physReg: regNone, homeSlot: railIRNoSlot,
							})
							newNodes = append(newNodes, hiID)
						} else {
							hi0 := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irI64Smulh, typ: mtI64, sub: 0, arg0: x, arg1: cMag, block: bid,
								physReg: regNone, homeSlot: railIRNoSlot,
							})
							sumID := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irI64Add, typ: mtI64, arg0: hi0, arg1: x, block: bid,
								physReg: regNone, homeSlot: railIRNoSlot,
							})
							newNodes = append(newNodes, hi0, sumID)
							hiID = sumID
							if shift > 0 {
								cSh := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irConstI64, typ: mtI64, imm64: uint64(shift), block: bid,
									physReg: regNone, homeSlot: railIRNoSlot, remat: true,
								})
								hiID = uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI64ShrS, typ: mtI64, arg0: sumID, arg1: cSh, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot,
								})
								newNodes = append(newNodes, cSh, hiID)
							}
						}
						c63 := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI64, typ: mtI64, imm64: 63, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot, remat: true,
						})
						sgnID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI64ShrU, typ: mtI64, arg0: hiID, arg1: c63, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						newNodes = append(newNodes, c63, sgnID)
						if !isRem && !neg {
							nd = &f.nodes[nid]
							nd.op = irI64Add
							nd.arg0 = hiID
							nd.arg1 = sgnID
							qCache[key] = nid
							newNodes = append(newNodes, nid)
							changed = true
							continue
						}
						qPos = uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI64Add, typ: mtI64, arg0: hiID, arg1: sgnID, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						newNodes = append(newNodes, qPos)
						qCache[key] = qPos
					} else if !isRem && !neg {
						if remap == nil {
							remap = make(map[uint16]uint16, 4)
						}
						remap[nid] = qPos
						f.nodes[nid].dead = true
						changed = true
						continue
					}
					if !isRem {
						c0 := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI64, typ: mtI64, imm64: 0, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot, remat: true,
						})
						newNodes = append(newNodes, c0)
						nd = &f.nodes[nid]
						nd.op = irI64Sub
						nd.arg0 = c0
						nd.arg1 = qPos
						newNodes = append(newNodes, nid)
						changed = true
						continue
					}
					cD := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irConstI64, typ: mtI64, imm64: ad, block: bid,
						physReg: regNone, homeSlot: railIRNoSlot, remat: ad <= 0x7FFF_FFFF,
					})
					prodID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irI64Mul, typ: mtI64, arg0: qPos, arg1: cD, block: bid,
						physReg: regNone, homeSlot: railIRNoSlot,
					})
					newNodes = append(newNodes, cD, prodID)
					nd = &f.nodes[nid]
					nd.op = irI64Sub
					nd.arg0 = x
					nd.arg1 = prodID
					newNodes = append(newNodes, nid)
					changed = true
					continue
				}
			} else if (nd.op == irI32DivS || nd.op == irI32RemS || nd.op == irI32DivU || nd.op == irI32RemU) &&
				nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && !f.nodes[nd.arg1].op.isConst() {
				dID := nd.arg1
				if okP2, knownSh := provenPosPow2(dID, bid); okP2 {
					x := nd.arg0
					if (nd.op == irI32DivU || nd.op == irI32DivS) && f.nodes[x].op == irConstI32 {
						cx := uint32(f.nodes[x].imm64)
						if cx >= 1 && cx <= 0x4000_0000 && (cx&(cx-1)) == 0 {
							if okR, loR, hiR := provenPosPow2Range(dID, bid, 0); okR && hiR <= cx {
								if pow2Ranges == nil {
									pow2Ranges = make(map[uint16][2]uint32, 4)
								}
								pow2Ranges[nid] = [2]uint32{cx / hiR, cx / loR}
							}
						}
					}
					getSh := func() uint16 {
						if knownSh != railIRNoVal {
							return knownSh
						}
						if s, ok := pow2Sh[dID]; ok {
							return s
						}
						if pow2Sh == nil {
							pow2Sh = make(map[uint16]uint16, 2)
						}
						s := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32Ctz, typ: mtI32, arg0: dID, arg1: railIRNoVal, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						newNodes = append(newNodes, s)
						pow2Sh[dID] = s
						return s
					}
					getMask := func() uint16 {
						if m, ok := pow2Mask[dID]; ok {
							return m
						}
						if pow2Mask == nil {
							pow2Mask = make(map[uint16]uint16, 2)
						}
						c1 := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: 1, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot, remat: true,
						})
						newNodes = append(newNodes, c1)
						m := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32Sub, typ: mtI32, arg0: dID, arg1: c1, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						newNodes = append(newNodes, m)
						pow2Mask[dID] = m
						return m
					}
					switch nd.op {
					case irI32DivU:
						sh := getSh()
						nd = &f.nodes[nid]
						nd.op = irI32ShrU
						nd.arg0 = x
						nd.arg1 = sh
						newNodes = append(newNodes, nid)
						changed = true
						continue
					case irI32RemU:
						mask := getMask()
						nd = &f.nodes[nid]
						nd.op = irI32And
						nd.arg0 = x
						nd.arg1 = mask
						newNodes = append(newNodes, nid)
						changed = true
						continue
					case irI32DivS, irI32RemS:
						isRem := nd.op == irI32RemS
						sh := getSh()
						var qSrc uint16
						if f.irKnownLZ32(x) >= 1 {
							if !isRem {
								nd = &f.nodes[nid]
								nd.op = irI32ShrU
								nd.arg0 = x
								nd.arg1 = sh
								newNodes = append(newNodes, nid)
								changed = true
								continue
							}
							mask := getMask()
							nd = &f.nodes[nid]
							nd.op = irI32And
							nd.arg0 = x
							nd.arg1 = mask
							newNodes = append(newNodes, nid)
							changed = true
							continue
						}
						mask := getMask()
						c31 := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: 31, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot, remat: true,
						})
						newNodes = append(newNodes, c31)
						sgn := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32ShrS, typ: mtI32, arg0: x, arg1: c31, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						newNodes = append(newNodes, sgn)
						bias := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32And, typ: mtI32, arg0: sgn, arg1: mask, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						newNodes = append(newNodes, bias)
						adj := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32Add, typ: mtI32, arg0: x, arg1: bias, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						newNodes = append(newNodes, adj)
						if !isRem {
							nd = &f.nodes[nid]
							nd.op = irI32ShrS
							nd.arg0 = adj
							nd.arg1 = sh
							newNodes = append(newNodes, nid)
							changed = true
							continue
						}
						qSrc = uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32ShrS, typ: mtI32, arg0: adj, arg1: sh, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						newNodes = append(newNodes, qSrc)
						prod := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32Shl, typ: mtI32, arg0: qSrc, arg1: sh, block: bid,
							physReg: regNone, homeSlot: railIRNoSlot,
						})
						newNodes = append(newNodes, prod)
						nd = &f.nodes[nid]
						nd.op = irI32Sub
						nd.arg0 = x
						nd.arg1 = prod
						newNodes = append(newNodes, nid)
						changed = true
						continue
					}
				}
			}
			newNodes = append(newNodes, nid)
		}
		b.nodes = newNodes
	}
	if len(remap) > 0 {
		sub := func(v uint16) uint16 {
			if nv, ok := remap[v]; ok {
				return nv
			}
			return v
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				b.termCond = sub(b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						f.extraArgs[nd.arg0+k] = sub(f.extraArgs[nd.arg0+k])
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
					nd.arg0 = sub(nd.arg0)
					nd.arg1 = sub(nd.arg1)
					nd.arg2 = sub(nd.arg2)
				case irLoad:
					nd.arg0 = sub(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = sub(nd.arg2)
					}
				case irStore:
					nd.arg0 = sub(nd.arg0)
					nd.arg1 = sub(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = sub(nd.arg2)
					}
				case irGlobalGet, irMemSize, irHostConstBase:
				default:
					nd.arg0 = sub(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						nd.arg1 = sub(nd.arg1)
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
				inp.val = sub(inp.val)
			}
		}
	}
	return changed
}

// fillBlockHoleRegisters promotes block-local spilled values into physical
// registers that are unoccupied across their [startPos, endPos] span.
func (f *irFunc) fillBlockHoleRegisters(
	liveIn, liveOut []uint64,
	valToCross, crossToVal []uint16,
	words int,
	gpCallerRegs, csGP, fpCallerRegs, csFP []Reg,
	calleeSavedGP, calleeSavedFP regMask,
) {
	nNodes := len(f.nodes)
	if nNodes == 0 || len(f.rpo) == 0 {
		return
	}
	var csByNode []int32
	if len(f.callSites) > 0 {
		csByNode = make([]int32, nNodes)
		for i := range csByNode {
			csByNode[i] = -1
		}
		for i, cs := range f.callSites {
			if int(cs.nodeID) < nNodes {
				csByNode[cs.nodeID] = int32(i)
			}
		}
	}
	var allCallerGP, allCallerFP regMask
	for _, r := range gpCallerRegs {
		allCallerGP = allCallerGP.add(r)
	}
	for _, r := range fpCallerRegs {
		allCallerFP = allCallerFP.add(r)
	}

	type regSpan struct {
		start int32
		end   int32
	}
	type localCand struct {
		v        uint16
		startPos int32
		endPos   int32
		clobGP   regMask
		clobFP   regMask
		isFloat  bool
	}
	type blkCall struct {
		pos    int32
		clobGP regMask
		clobFP regMask
	}

	var gpSpans [32][]regSpan
	var fpSpans [32][]regSpan
	var cands []localCand
	var calls []blkCall
	var candIdx map[uint16]int
	var succPhiUsed map[uint16]bool
	var localRegEnd map[uint16]int32

	isLiveOut := func(bid, v uint16) bool {
		if int(v) >= len(valToCross) {
			return false
		}
		c := valToCross[v]
		if c == railIRNoVal {
			return false
		}
		return liveOut[int(bid)*words+int(c)/64]&(uint64(1)<<(uint(c)%64)) != 0
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if len(b.nodes) == 0 {
			continue
		}
		hasSpill := false
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if !nd.dead && !nd.remat && !nd.op.isConst() && nd.op != irSpillGap && nd.op != irReloadGap &&
				nd.physReg == regNone && nd.homeSlot != railIRNoSlot && !(int(nid) < len(f.fused) && f.fused[nid]) {
				hasSpill = true
				break
			}
		}
		if !hasSpill {
			continue
		}

		var boundGP, boundFP regMask
		markBoundVal := func(u uint16) {
			if u == railIRNoVal || int(u) >= nNodes {
				return
			}
			und := &f.nodes[u]
			if und.physReg != regNone {
				if und.typ.isFloat() {
					boundFP = boundFP.add(und.physReg)
				} else {
					boundGP = boundGP.add(und.physReg)
				}
			} else if und.remat && !und.op.isConst() && und.arg0 != railIRNoVal && int(und.arg0) < nNodes {
				if br := f.nodes[und.arg0].physReg; br != regNone {
					boundGP = boundGP.add(br)
				}
			}
		}
		bo := int(bid) * words
		for w := 0; w < words; w++ {
			for m := liveIn[bo+w] | liveOut[bo+w]; m != 0; m &= m - 1 {
				markBoundVal(crossToVal[w*64+bits.TrailingZeros64(m)])
			}
		}
		for _, pnid := range b.phis {
			if !f.nodes[pnid].dead {
				markBoundVal(pnid)
			}
		}
		if succPhiUsed != nil {
			clear(succPhiUsed)
		}
		scanSuccPhis := func(s uint16) {
			if s == railIRNoBlock || int(s) >= len(f.blocks) {
				return
			}
			for _, pnid := range f.blocks[s].phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					inp := f.phiInputs[pd.inStart+uint32(k)]
					if inp.pred == bid && inp.val != railIRNoVal {
						if succPhiUsed == nil {
							succPhiUsed = make(map[uint16]bool, 8)
						}
						succPhiUsed[inp.val] = true
						markBoundVal(inp.val)
					}
				}
			}
		}
		switch b.term {
		case irTermJump:
			scanSuccPhis(b.succ0)
		case irTermBranch:
			scanSuccPhis(b.succ0)
			scanSuccPhis(b.succ1)
		case irTermBrTable:
			scanSuccPhis(b.succ0)
			for k := uint32(0); k < b.tableCount; k++ {
				scanSuccPhis(f.tableTargets[b.tableStart+k])
			}
		}

		cands = cands[:0]
		calls = calls[:0]
		if candIdx != nil {
			clear(candIdx)
		}
		if localRegEnd != nil {
			clear(localRegEnd)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irMemCopy || nd.op == irMemFill || nd.op == irMemGrow {
				calls = append(calls, blkCall{pos: nd.pos, clobGP: allCallerGP, clobFP: allCallerFP})
			} else if nd.op == irCall || nd.op == irCallIndirect {
				var cgp, cfp regMask
				if int(nid) < len(csByNode) && csByNode[nid] >= 0 {
					cs := &f.callSites[csByNode[nid]]
					cgp, cfp = cs.clobGP, cs.clobFP
				} else {
					cgp, cfp = ^regMask(0), ^regMask(0)
				}
				calls = append(calls, blkCall{pos: nd.pos, clobGP: cgp, clobFP: cfp})
			}
			if nd.physReg != regNone {
				if localRegEnd == nil {
					localRegEnd = make(map[uint16]int32, 16)
				}
				localRegEnd[nid] = nd.pos
			} else if !nd.remat && !nd.op.isConst() && nd.op != irSpillGap && nd.op != irReloadGap &&
				nd.homeSlot != railIRNoSlot && !(int(nid) < len(f.fused) && f.fused[nid]) &&
				!isLiveOut(bid, nid) && !succPhiUsed[nid] {
				if candIdx == nil {
					candIdx = make(map[uint16]int, 16)
				}
				candIdx[nid] = len(cands)
				cands = append(cands, localCand{
					v:        nid,
					startPos: nd.pos,
					endPos:   nd.pos,
					isFloat:  nd.typ.isFloat(),
				})
			}
		}
		if len(cands) == 0 {
			continue
		}

		noteUse := func(usePos int32, v uint16) {
			if v == railIRNoVal || int(v) >= nNodes {
				return
			}
			vnd := &f.nodes[v]
			if vnd.remat && !vnd.op.isConst() && vnd.arg0 != railIRNoVal && int(vnd.arg0) < nNodes {
				if br := f.nodes[vnd.arg0].physReg; br != regNone {
					boundGP = boundGP.add(br)
				}
			}
			if candIdx != nil {
				if idx, ok := candIdx[v]; ok && usePos > cands[idx].endPos {
					cands[idx].endPos = usePos
				}
			}
			if localRegEnd != nil {
				if cur, ok := localRegEnd[v]; ok && usePos > cur {
					localRegEnd[v] = usePos
				}
			}
		}
		if b.termCond != railIRNoVal {
			noteUse(b.endPos, b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			uPos := nd.pos
			if int(nid) < len(f.fused) && f.fused[nid] {
				uPos = b.endPos
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					noteUse(uPos, f.extraArgs[nd.arg0+k])
				}
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
				noteUse(uPos, nd.arg0)
				noteUse(uPos, nd.arg1)
				noteUse(uPos, nd.arg2)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
			case irLoad:
				noteUse(uPos, nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					noteUse(uPos, nd.arg2)
				}
			case irStore:
				noteUse(uPos, nd.arg0)
				noteUse(uPos, nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					noteUse(uPos, nd.arg2)
				}
			default:
				noteUse(uPos, nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					noteUse(uPos, nd.arg1)
				}
			}
		}

		if len(calls) > 0 {
			for i := range cands {
				c := &cands[i]
				for _, cl := range calls {
					if cl.pos > c.startPos && cl.pos < c.endPos {
						c.clobGP |= cl.clobGP
						c.clobFP |= cl.clobFP
					}
				}
			}
		}

		for i := range gpSpans {
			gpSpans[i] = gpSpans[i][:0]
			fpSpans[i] = fpSpans[i][:0]
		}
		for nid, endPos := range localRegEnd {
			nd := &f.nodes[nid]
			r := nd.physReg
			if r == regNone || int(r) >= 32 {
				continue
			}
			if nd.typ.isFloat() {
				if !boundFP.has(r) {
					fpSpans[r] = append(fpSpans[r], regSpan{start: nd.pos, end: endPos})
				}
			} else {
				if !boundGP.has(r) {
					gpSpans[r] = append(gpSpans[r], regSpan{start: nd.pos, end: endPos})
				}
			}
		}

		tryAssign := func(c *localCand, pool []Reg, bound regMask, spans *[32][]regSpan, csMask regMask) bool {
			clob := c.clobGP
			if c.isFloat {
				clob = c.clobFP
			}
			for _, r := range pool {
				if int(r) >= 32 || bound.has(r) || clob.has(r) {
					continue
				}
				conflict := false
				for _, sp := range spans[r] {
					if !(c.endPos < sp.start || c.startPos > sp.end) {
						conflict = true
						break
					}
				}
				if conflict {
					continue
				}
				f.nodes[c.v].physReg = r
				f.nodes[c.v].homeSlot = railIRNoSlot
				spans[r] = append(spans[r], regSpan{start: c.startPos, end: c.endPos})
				if csMask.has(r) {
					if c.isFloat {
						f.usedCSFP = f.usedCSFP.add(r)
					} else {
						f.usedCSGP = f.usedCSGP.add(r)
					}
				}
				return true
			}
			return false
		}

		for i := range cands {
			c := &cands[i]
			if c.isFloat {
				if !tryAssign(c, fpCallerRegs, boundFP, &fpSpans, calleeSavedFP) {
					tryAssign(c, csFP, boundFP, &fpSpans, calleeSavedFP)
				}
			} else {
				if !tryAssign(c, gpCallerRegs, boundGP, &gpSpans, calleeSavedGP) {
					tryAssign(c, csGP, boundGP, &gpSpans, calleeSavedGP)
				}
			}
		}
	}
}

// clusterCondSelects hoists pure irSelect nodes within the same basic block up
// immediately after their compare condition when both value operands are
// already available at the condition. This lets multiple selects sharing a
// compare (e.g. argmin/argmax bestVal + bestIdx) and separated selects reuse
// the condition's CPU flags directly, eliminating redundant setcc/test pairs
// and shortening the serial critical path.
func (f *irFunc) clusterCondSelects() {
	nNodes := len(f.nodes)
	if nNodes < 4 {
		return
	}
	var posInBlk []int32
	var seenBlk []uint32
	var blkEpoch uint32
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		m := len(b.nodes)
		if m < 3 {
			continue
		}
		if posInBlk == nil {
			posInBlk = make([]int32, nNodes)
			seenBlk = make([]uint32, nNodes)
		}
		blkEpoch++
		hasCandidate := false
		for i, nid := range b.nodes {
			posInBlk[nid] = int32(i)
			seenBlk[nid] = blkEpoch
		}
		for i := 2; i < m; i++ {
			nd := &f.nodes[b.nodes[i]]
			if !nd.dead && nd.op == irSelect && nd.arg2 != railIRNoVal && int(nd.arg2) < nNodes {
				cnd := &f.nodes[nd.arg2]
				if !cnd.dead && seenBlk[nd.arg2] == blkEpoch && cnd.op.isCompare() {
					hasCandidate = true
					break
				}
			}
		}
		if !hasCandidate {
			continue
		}
		var moved []bool
		var attach map[uint16][]uint16
		for i := 0; i < m; i++ {
			nid := b.nodes[i]
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irSelect || nd.arg2 == railIRNoVal || int(nd.arg2) >= nNodes {
				continue
			}
			cid := nd.arg2
			cnd := &f.nodes[cid]
			if cnd.dead || seenBlk[cid] != blkEpoch || !cnd.op.isCompare() {
				continue
			}
			cpos := posInBlk[cid]
			if cpos >= int32(i) {
				continue
			}
			readyAt := func(v uint16) bool {
				if v == railIRNoVal || int(v) >= nNodes {
					return true
				}
				vn := &f.nodes[v]
				if vn.op == irPhi || vn.op == irParam || seenBlk[v] != blkEpoch {
					return true
				}
				return posInBlk[v] < cpos
			}
			if !readyAt(nd.arg0) || !readyAt(nd.arg1) {
				continue
			}
			alreadyAdj := true
			for k := int(cpos) + 1; k < i; k++ {
				kn := &f.nodes[b.nodes[k]]
				if kn.dead || kn.op.isConst() {
					continue
				}
				if !(kn.op == irSelect && kn.arg2 == cid) {
					alreadyAdj = false
					break
				}
			}
			if alreadyAdj {
				continue
			}
			if moved == nil {
				moved = make([]bool, m)
				attach = make(map[uint16][]uint16, 4)
			}
			moved[i] = true
			attach[cid] = append(attach[cid], nid)
		}
		if len(attach) == 0 {
			continue
		}
		newNodes := make([]uint16, 0, m)
		for i, nid := range b.nodes {
			if moved[i] {
				continue
			}
			newNodes = append(newNodes, nid)
			if sels := attach[nid]; len(sels) > 0 {
				newNodes = append(newNodes, sels...)
			}
		}
		b.nodes = newNodes
	}
}

// splitLoopExitBackedgeVals inserts LCSSA irCopy nodes in the unique dedicated
// exit block of call-free natural loops for any loop-carried backedge value
// that also escapes beyond the exit block (e.g. across subsequent loops or
// calls). Splitting the live range at loop exit lets the inner loop's backedge
// value coalesce directly into its header Phi register instead of spilling and
// reloading on every iteration of the inner loop.
func (f *irFunc) splitLoopExitBackedgeVals() {
	if !f.hasAnyLoop || len(f.phis) == 0 || len(f.nodes) >= railIRMaxNodes-64 {
		return
	}
	nNodes := len(f.nodes)
	nBlks := len(f.blocks)
	rpoIdx := make([]int, nBlks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}

	type candLoop struct {
		hdrID  uint16
		exitID uint16
		depth  uint8
		inLoop []bool
	}
	var loops []candLoop
	var candLoopIdx []int16
	nCands := 0
	var mark []int
	epoch := 0
	var stack []uint16

	for _, hdrID := range f.rpo {
		if len(loops) >= 32 {
			break
		}
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || len(hdr.phis) == 0 {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		if hdrRPO < 0 {
			continue
		}
		if mark == nil {
			mark = make([]int, nBlks)
		}
		epoch++
		mark[hdrID] = epoch
		stack = stack[:0]
		loopBlks := []uint16{hdrID}
		for _, p := range hdr.preds {
			if rpoIdx[p] >= hdrRPO && f.blocks[p].loopDepth >= hdr.loopDepth && mark[p] != epoch {
				mark[p] = epoch
				stack = append(stack, p)
				loopBlks = append(loopBlks, p)
			}
		}
		tooBig := false
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, p := range f.blocks[cur].preds {
				if rpoIdx[p] < 0 {
					continue
				}
				if mark[p] != epoch {
					mark[p] = epoch
					stack = append(stack, p)
					loopBlks = append(loopBlks, p)
					if len(loopBlks) > 128 {
						tooBig = true
						break
					}
				}
			}
			if tooBig {
				break
			}
		}
		if tooBig {
			continue
		}

		// Verify single-entry natural loop, call-free body, and unique dedicated single-pred exit.
		valid := true
		var exitID uint16 = railIRNoBlock
		for _, bid := range loopBlks {
			b := &f.blocks[bid]
			if bid != hdrID {
				for _, p := range b.preds {
					if rpoIdx[p] >= 0 && mark[p] != epoch {
						valid = false
						break
					}
				}
				if !valid {
					break
				}
			}
			for _, nid := range b.nodes {
				op := f.nodes[nid].op
				if !f.nodes[nid].dead && (op == irCall || op == irCallIndirect) {
					valid = false
					break
				}
			}
			if !valid {
				break
			}
			checkSucc := func(s uint16) bool {
				if s == railIRNoBlock || mark[s] == epoch {
					return true
				}
				if exitID == railIRNoBlock {
					exitID = s
					return true
				}
				return exitID == s
			}
			if !checkSucc(b.succ0) || !checkSucc(b.succ1) {
				valid = false
				break
			}
			if b.term == irTermBrTable {
				for k := uint32(0); k < b.tableCount; k++ {
					if !checkSucc(f.tableTargets[b.tableStart+k]) {
						valid = false
						break
					}
				}
				if !valid {
					break
				}
			}
		}
		if !valid || exitID == railIRNoBlock {
			continue
		}
		eb := &f.blocks[exitID]
		if len(eb.preds) != 1 || mark[eb.preds[0]] != epoch || len(eb.phis) != 0 {
			continue
		}
		exitPred := eb.preds[0]

		loopIdx := int16(-1)
		for _, pnid := range hdr.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.op != irPhi {
				continue
			}
			pd := &f.phis[pnd.arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				inp := f.phiInputs[pd.inStart+uint32(k)]
				// Require backedge from exitPred so inp.val is guaranteed to dominate exitID.
				if inp.pred != exitPred || inp.val == railIRNoVal || int(inp.val) >= nNodes {
					continue
				}
				vn := &f.nodes[inp.val]
				if vn.dead || mark[vn.block] != epoch || vn.op.isConst() ||
					(vn.op == irPhi && vn.block == hdrID) ||
					vn.op == irParam || vn.op == irHostBase || vn.op == irHostConstBase ||
					vn.typ == mtNone || vn.typ == mtV128 {
					continue
				}
				if candLoopIdx == nil {
					candLoopIdx = make([]int16, nNodes)
					for i := range candLoopIdx {
						candLoopIdx[i] = -1
					}
				}
				if loopIdx < 0 {
					inL := make([]bool, nBlks)
					for _, lb := range loopBlks {
						inL[lb] = true
					}
					loopIdx = int16(len(loops))
					loops = append(loops, candLoop{hdrID: hdrID, exitID: exitID, depth: hdr.loopDepth, inLoop: inL})
				}
				prev := candLoopIdx[inp.val]
				if prev < 0 || hdr.loopDepth > loops[prev].depth {
					if prev < 0 {
						nCands++
					}
					candLoopIdx[inp.val] = loopIdx
				}
			}
		}
	}
	if nCands == 0 {
		return
	}

	escapes := make([]bool, nNodes)
	anyEsc := false
	markUse := func(v, bid uint16) {
		if v == railIRNoVal || int(v) >= nNodes {
			return
		}
		li := candLoopIdx[v]
		if li >= 0 && !loops[li].inLoop[bid] && bid != loops[li].exitID {
			if !escapes[v] {
				escapes[v] = true
				anyEsc = true
			}
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			markUse(b.termCond, bid)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irPhi {
				continue
			}
			args, nA, extra := f.nodeArgs(nd)
			for i := 0; i < nA; i++ {
				markUse(args[i], bid)
			}
			for _, ev := range extra {
				markUse(ev, bid)
			}
		}
		for _, pnid := range b.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.op != irPhi {
				continue
			}
			pd := &f.phis[pnd.arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				inp := f.phiInputs[pd.inStart+uint32(k)]
				if inp.val != railIRNoVal && int(inp.val) < nNodes {
					li := candLoopIdx[inp.val]
					if li >= 0 && inp.pred != railIRNoBlock && !loops[li].inLoop[inp.pred] {
						if !escapes[inp.val] {
							escapes[inp.val] = true
							anyEsc = true
						}
					}
				}
			}
		}
	}
	if !anyEsc {
		return
	}

	remap := make([]uint16, nNodes)
	for i := range remap {
		remap[i] = railIRNoVal
	}
	exitCopies := make([][]uint16, nBlks)
	for v := 0; v < nNodes; v++ {
		if !escapes[v] {
			continue
		}
		if len(f.nodes) >= railIRMaxNodes-32 {
			break
		}
		ex := loops[candLoopIdx[v]].exitID
		vn := &f.nodes[v]
		cID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op: irCopy, typ: vn.typ,
			arg0: uint16(v), arg1: railIRNoVal, arg2: railIRNoVal,
			block: ex, physReg: regNone, homeSlot: railIRNoSlot,
		})
		remap[v] = cID
		exitCopies[ex] = append(exitCopies[ex], cID)
	}

	for ex, copies := range exitCopies {
		if len(copies) == 0 {
			continue
		}
		eb := &f.blocks[ex]
		oldLen := len(eb.nodes)
		nAdd := len(copies)
		eb.nodes = append(eb.nodes, copies...)
		copy(eb.nodes[nAdd:], eb.nodes[:oldLen])
		copy(eb.nodes[:nAdd], copies)
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		sub := func(v uint16) uint16 {
			if v != railIRNoVal && int(v) < nNodes && remap[v] != railIRNoVal && !loops[candLoopIdx[v]].inLoop[bid] {
				return remap[v]
			}
			return v
		}
		if b.termCond != railIRNoVal {
			b.termCond = sub(b.termCond)
		}
		startIdx := len(exitCopies[bid])
		for ni := startIdx; ni < len(b.nodes); ni++ {
			nd := &f.nodes[b.nodes[ni]]
			if !nd.dead && nd.op != irPhi {
				f.remapNodeArgs(nd, sub)
			}
		}
		for _, pnid := range b.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.op != irPhi {
				continue
			}
			pd := &f.phis[pnd.arg0]
			for k := uint16(0); k < pd.inCount; k++ {
				inp := &f.phiInputs[pd.inStart+uint32(k)]
				v := inp.val
				if v != railIRNoVal && int(v) < nNodes && remap[v] != railIRNoVal && inp.pred != railIRNoBlock && !loops[candLoopIdx[v]].inLoop[inp.pred] {
					inp.val = remap[v]
				}
			}
		}
	}
}
