// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"cmp"
	"math/bits"
	"slices"

	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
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
	// Fold constant-condition branches before RPO so untaken arms (common after
	// inlining helpers with constant mode/flag params) are pruned completely.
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
		// Propagate blkHasCall backwards across single-successor jump blocks within the
		// same loop so a cold multi-block escape path leading into a call is sunk.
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
						// Prefer direct backedge latches (jump or rotated branch latch) as
						// fallthrough over multi-block side paths. Only treat a jump to a
						// loop header at depth <= b.loopDepth as a backedge (not a preheader
						// entering a deeper cold inner loop).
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
	coldSinkJump := irArenaCap[uint16](f.tmpArena, 16)
	coldSinkTerm := irArenaCap[uint16](f.tmpArena, 16)
	var sinkTermSet []bool
	for i := len(post) - 1; i >= 0; i-- {
		bid := post[i]
		if hasLoop && bid != 0 {
			b := &f.blocks[bid]
			if len(b.preds) > 0 && !b.isLoopHdr {
				fromLoop := false
				for _, p := range b.preds {
					if f.blocks[p].loopDepth > 0 {
						fromLoop = true
						break
					}
				}
				if fromLoop {
					if b.term == irTermReturn || b.term == irTermTrap {
						coldSinkTerm = append(coldSinkTerm, bid)
						continue
					}
					if b.term == irTermJump && b.succ0 != railIRNoBlock && b.succ0 != bid {
						sb := &f.blocks[b.succ0]
						if !sb.isLoopHdr && (sb.term == irTermReturn || sb.term == irTermTrap) {
							if sinkTermSet == nil {
								sinkTermSet = irArenaMake[bool](f.tmpArena, n)
							}
							sinkTermSet[b.succ0] = true
							coldSinkJump = append(coldSinkJump, bid)
							continue
						}
					}
				}
			}
		}
		f.rpo = append(f.rpo, bid)
	}
	if len(sinkTermSet) > 0 {
		w := 0
		for _, bid := range f.rpo {
			if sinkTermSet[bid] {
				coldSinkTerm = append(coldSinkTerm, bid)
				continue
			}
			f.rpo[w] = bid
			w++
		}
		f.rpo = f.rpo[:w]
	}
	if len(coldSinkJump) > 0 {
		f.rpo = append(f.rpo, coldSinkJump...)
	}
	if len(coldSinkTerm) > 0 {
		f.rpo = append(f.rpo, coldSinkTerm...)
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
			// Earlier CFG transforms can remove dead nodes from block lists.
			// Do not revive one as a trap or side-effect root.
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
		case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
			mark(nd.arg0)
			mark(nd.arg1)
			mark(nd.arg2)
		case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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
			irI64Clz, irI64Ctz, irI64Popcnt, irPrefixXor,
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
			irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64, irV128Unary:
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
	hasLoop := f.hasAnyLoop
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
		case irConstI32:
			if hasLoop {
				v := uint32(nd.imm64)
				fitsImm12 := v <= 0xFFF || (v <= 0xFFF000 && (v&0xFFF) == 0)
				neg := uint32(-int32(v))
				fitsNegImm12 := neg <= 0xFFF || (neg <= 0xFFF000 && (neg&0xFFF) == 0)
				if !fitsImm12 && !fitsNegImm12 && !a64.LogicalImmediate32(v) {
					hasCand = true
				}
			}
		case irConstI64:
			v := nd.imm64
			if v > 0xFFFF && ^v > 0xFFFF && !a64.LogicalImmediate64(v) {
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
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
				countUse(nd.arg0, inLoop)
				countUse(nd.arg1, inLoop)
				countUse(nd.arg2, inLoop)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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
		case irConstI32:
			// 32-bit constants that do not fit in ARM64 ADD/SUB/CMP imm12 (or shifted imm12<<12)
			// or simple bitmasks used inside a loop: hoist & allocate (falls back to zero-spill
			// remat if evicted, so it never displaces a real variable!).
			if constInLoop[i] {
				v := uint32(nd.imm64)
				fitsImm12 := v <= 0xFFF || (v <= 0xFFF000 && (v&0xFFF) == 0)
				neg := uint32(-int32(v))
				fitsNegImm12 := neg <= 0xFFF || (neg <= 0xFFF000 && (neg&0xFFF) == 0)
				if !fitsImm12 && !fitsNegImm12 && !a64.LogicalImmediate32(v) {
					nd.remat = false
				}
			}
		case irConstI64:
			// Multi-word 64-bit constant (needs >= 2 MOVZ/MOVK insns): hoist & allocate,
			// EXCEPT 1-instruction logical immediates (which fold into AND/ORR/EOR/MOV imm!).
			v := nd.imm64
			if v > 0xFFFF && ^v > 0xFFFF && !a64.LogicalImmediate64(v) {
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

// irKnownLZ32 returns a conservative lower bound on leading zero bits of a 32-bit
// unsigned SSA value (used for Rule E1 scaled UXTW #s addressing legality).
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
	// Identify (extV, backPred, backV) where backV = phiID + positive step.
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
	// Check bottom-tested latch branch (backPred -> hdrID).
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
			// Handle IV backedge phi + const or phi - const.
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
// whenever uint32(base)+C is mathematically proven not to wrap 2^32 (via KnownLZ32,
// KnownTZ32 no-carry, or a prior same-block access at base under memBelow4GiB).
// This eliminates redundant ADD instructions and unlocks LDP/STP pairing and host-base sharing.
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
						if newOff <= 0xFFFF && irArm64OffEncodable(nd.sub, uint32(newOff)) {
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

// foldDominatedBranches propagates known branch-condition facts down the
// dominator tree and folds implied dominated branches (e.g., redundant bounds
// checks `i >= len` inside `for i < len` loops), eliminating dead trap/panic
// calls and unlocking call-free LICM and host-pointer IV promotion.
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

	// Build dominator-tree child linked lists indexed by block ID.
	domMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(domMark)
	firstChild := irArenaMakeNoZero[int32](f.tmpArena, nBlks)
	nextSib := irArenaMakeNoZero[int32](f.tmpArena, nBlks)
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
			case irStore, irCall, irCallIndirect, irMemCopy, irMemFill, irMemGrow,
				irGCV6StructSet, irGCV6StructAlloc, irGCV6ArrayAlloc:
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
	// Because phi <s bound => phi <= INT32_MAX-1, phi + 1 cannot wrap negative.
	nNodes := len(f.nodes)
	nonNegI32 := irArenaMake[bool](f.tmpArena, nNodes)
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if !b.isLoopHdr || len(b.preds) != 2 || b.term != irTermBranch || b.termCond == railIRNoVal || b.succ0 == b.succ1 {
			continue
		}
		// Identify preheader (rpoIdx < rpoIdx[bid]) and backedge latch (rpoIdx >= rpoIdx[bid]).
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
		// Determine which successor enters the loop body (dominates latchBlk).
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
		// Check if b.termCond (with bodyWantTrue) proves iv <s bound.
		cnd := &f.nodes[b.termCond]
		neg := false
		if cnd.op == irI32Eqz && cnd.arg0 != railIRNoVal {
			inner := &f.nodes[cnd.arg0]
			if inner.op.isCompare() && !irIsFPBank(inner.typ) {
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
			// Also prove multi-step lexer/parser IVs: stepBase is a merge Phi inside
			// the loop whose inputs are either guardedIV or (guardedIV + 1) guarded by
			// a dominating (v <s anyBound) check on the incoming edge.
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
							if inn.op.isCompare() && !irIsFPBank(inn.typ) {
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

	// Value replacement table for store-free dominated load CSE.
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

	// Canonical comparison representation:
	//   op in {irI32LtU, irI32GeU, irI32LtS, irI32GeS, irI32Eq, irI32Ne,
	//          irI64LtU, irI64GeU, irI64LtS, irI64GeS, irI64Eq, irI64Ne}
	// or raw boolean (op == irNop, a == condVal, b == railIRNoVal).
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
			if inner.op.isCompare() && !irIsFPBank(inner.typ) {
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

	// evalAgainst returns +1 if known proves query TRUE, -1 if FALSE, 0 if unknown.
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
			// If known is (X != 0) and X is non-negative i32, then (X - 1) >=s 0.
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
		// Both are normalized binary comparisons (isTrue == true).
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
		// Symmetric equality/inequality: (a == b) <=> (b == a), (a != b) <=> (b != a).
		if known.a == query.b && known.b == query.a {
			if (known.op == irI32Eq && query.op == irI32Eq) || (known.op == irI32Ne && query.op == irI32Ne) ||
				(known.op == irI64Eq && query.op == irI64Eq) || (known.op == irI64Ne && query.op == irI64Ne) {
				return 1
			}
			if (known.op == irI32Eq && query.op == irI32Ne) || (known.op == irI32Ne && query.op == irI32Eq) ||
				(known.op == irI64Eq && query.op == irI64Ne) || (known.op == irI64Ne && query.op == irI64Eq) {
				return -1
			}
			// a <u b => b >=u a (TRUE) and b <u a (FALSE).
			if (known.op == irI32LtU && query.op == irI32GeU) || (known.op == irI32LtS && query.op == irI32GeS) ||
				(known.op == irI64LtU && query.op == irI64GeU) || (known.op == irI64LtS && query.op == irI64GeS) {
				return 1
			}
			if (known.op == irI32LtU && query.op == irI32LtU) || (known.op == irI32LtS && query.op == irI32LtS) ||
				(known.op == irI64LtU && query.op == irI64LtU) || (known.op == irI64LtS && query.op == irI64LtS) {
				return -1
			}
		}
		// Constant unsigned range implication: a <u K1 => a <u K2 (K1 <= K2), a >=u K2 FALSE, a == K2 FALSE.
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
		// Constant signed range implications.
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
		// Exact theorem: a <s b => (b - 1) >=s a (TRUE) and (b - 1) <s a (FALSE).
		// Because a <s b guarantees b != INT_MIN, b - 1 cannot underflow.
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
		// Exact theorem: a <u b => (b - 1) >=u a (TRUE) and (b - 1) <u a (FALSE).
		// Because a <u b guarantees b != 0, b - 1 cannot underflow.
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
		// Non-negative i32 IV implications:
		// If known is (X <s Y) and X >= 0, then X <u Y, (X + 1) >=s 0, and (X - 1) <s Y (if X != 0).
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
			// If X >= 0 and X <s Y, then (Y - 1) >=s (X - 1) (neither can underflow:
			// X >= 0 => X - 1 >= -1, Y > X >= 0 => Y - 1 >= 0).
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
				if (nd.op >= irI32Eq && nd.op <= irI64GeU) || nd.op == irI32Eqz || nd.op == irI64Eqz {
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
			}
			// Direct non-negative IV check (even if nFacts == 0): iv >=s 0 is TRUE, iv <s 0 is FALSE.
			if res == 0 {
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
		// Recompute hasAnyCall in case all dead panic/trap calls became unreachable.
		hasCall := false
		for _, bid := range f.rpo {
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if !nd.dead && (nd.op == irCall || nd.op == irCallIndirect || nd.op == irGCV6StructAlloc || nd.op == irGCV6ArrayAlloc) {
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
	// Convert raIdom from RPO indices to block IDs so runLICM can reuse it directly.
	idom[f.rpo[0]] = int(f.rpo[0])
	for i := 1; i < len(f.rpo); i++ {
		bid := f.rpo[i]
		if pRPO := idom[bid]; pRPO >= 0 {
			idom[bid] = int(f.rpo[pRPO])
		}
	}
	return true
}

// foldSwitchChainsToBrTable rewrites dense sequential `if (x == c0) ... else if (x == c1) ...`
// dispatch chains (>= 5 cases on the same i32 ValueID, span <= 64, density >= 50%)
// into a single irTermBrTable jump table.
func (f *irFunc) foldSwitchChainsToBrTable() bool {
	if len(f.rpo) < 6 || len(f.nodes) >= railIRMaxNodes-4 {
		return false
	}

	matchEqConst := func(b *irBlock) (key uint16, c int32, matchBlk, nextBlk uint16, ok bool) {
		if b.term != irTermBranch || b.termCond == railIRNoVal || int(b.termCond) >= len(f.nodes) {
			return 0, 0, 0, 0, false
		}
		if b.succ0 == railIRNoBlock || b.succ1 == railIRNoBlock || b.succ0 == b.succ1 {
			return 0, 0, 0, 0, false
		}
		cnd := &f.nodes[b.termCond]
		if cnd.dead {
			return 0, 0, 0, 0, false
		}
		switch cnd.op {
		case irI32Eqz:
			if cnd.arg0 != railIRNoVal && int(cnd.arg0) < len(f.nodes) && f.nodes[cnd.arg0].typ == mtI32 && !f.nodes[cnd.arg0].op.isConst() {
				return cnd.arg0, 0, b.succ0, b.succ1, true
			}
		case irI32Eq, irI32Ne:
			if cnd.arg0 == railIRNoVal || cnd.arg1 == railIRNoVal || int(cnd.arg0) >= len(f.nodes) || int(cnd.arg1) >= len(f.nodes) {
				return 0, 0, 0, 0, false
			}
			a0, a1 := &f.nodes[cnd.arg0], &f.nodes[cnd.arg1]
			var k uint16
			var cv int32
			if a1.op == irConstI32 && a0.typ == mtI32 && !a0.op.isConst() {
				k, cv = cnd.arg0, int32(a1.imm64)
			} else if a0.op == irConstI32 && a1.typ == mtI32 && !a1.op.isConst() {
				k, cv = cnd.arg1, int32(a0.imm64)
			} else {
				return 0, 0, 0, 0, false
			}
			if cnd.op == irI32Eq {
				return k, cv, b.succ0, b.succ1, true
			}
			return k, cv, b.succ1, b.succ0, true
		}
		return 0, 0, 0, 0, false
	}

	// Only allow intermediate link blocks that contain nothing except their branch
	// comparison and pure constant nodes (which we hoist to head on fold).
	isPureLinkBlock := func(b *irBlock) bool {
		if len(b.phis) != 0 {
			return false
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nid == b.termCond || nd.op.isConst() {
				continue
			}
			return false
		}
		return true
	}

	isEmptyJump := func(b *irBlock) bool {
		if b.term != irTermJump || b.succ0 == railIRNoBlock || len(b.phis) != 0 {
			return false
		}
		for _, nid := range b.nodes {
			if !f.nodes[nid].dead {
				return false
			}
		}
		return true
	}

	type switchCase struct {
		val int32
		tgt uint16
	}

	folded := make([]bool, len(f.blocks))
	changed := false

	for _, headID := range f.rpo {
		if folded[headID] || len(f.nodes) >= railIRMaxNodes-4 {
			continue
		}
		head := &f.blocks[headID]
		key, c0, m0, nxt, ok := matchEqConst(head)
		if !ok {
			continue
		}

		// Walk the sequential equality chain from head.
		var cases []switchCase
		cases = append(cases, switchCase{val: c0, tgt: m0})
		chainBlks := []uint16{headID}
		inChain := map[uint16]bool{headID: true}
		seenVal := map[int32]bool{c0: true}
		defaultBlk := nxt
		prev := headID

		for len(chainBlks) < 96 {
			// Skip at most one empty single-predecessor jump trampoline between links.
			cur := nxt
			if cur == railIRNoBlock || inChain[cur] || folded[cur] {
				break
			}
			cb := &f.blocks[cur]
			if len(cb.preds) != 1 || cb.preds[0] != prev {
				break
			}
			if isEmptyJump(cb) {
				trampNext := cb.succ0
				if trampNext == railIRNoBlock || inChain[trampNext] || folded[trampNext] {
					break
				}
				tb := &f.blocks[trampNext]
				if len(tb.preds) != 1 || tb.preds[0] != cur || !isPureLinkBlock(tb) {
					break
				}
				k2, c2, m2, n2, ok2 := matchEqConst(tb)
				if !ok2 || k2 != key {
					break
				}
				inChain[cur] = true
				chainBlks = append(chainBlks, cur)
				inChain[trampNext] = true
				chainBlks = append(chainBlks, trampNext)
				if !seenVal[c2] {
					seenVal[c2] = true
					cases = append(cases, switchCase{val: c2, tgt: m2})
				}
				defaultBlk = n2
				prev = trampNext
				nxt = n2
				continue
			}
			if !isPureLinkBlock(cb) {
				break
			}
			k2, c2, m2, n2, ok2 := matchEqConst(cb)
			if !ok2 || k2 != key {
				break
			}
			inChain[cur] = true
			chainBlks = append(chainBlks, cur)
			if !seenVal[c2] {
				seenVal[c2] = true
				cases = append(cases, switchCase{val: c2, tgt: m2})
			}
			defaultBlk = n2
			prev = cur
			nxt = n2
		}

		if len(cases) < 5 || defaultBlk == railIRNoBlock || inChain[defaultBlk] {
			continue
		}
		minC, maxC := int64(cases[0].val), int64(cases[0].val)
		for _, cs := range cases[1:] {
			if int64(cs.val) < minC {
				minC = int64(cs.val)
			}
			if int64(cs.val) > maxC {
				maxC = int64(cs.val)
			}
		}
		var orDiff uint32
		for _, cs := range cases {
			orDiff |= uint32(int64(cs.val) - minC)
		}
		shift := 0
		if orDiff != 0 {
			if tz := bits.TrailingZeros32(orDiff); tz >= 1 && tz <= 3 {
				shift = tz
			}
		}
		scaledSpan := ((maxC - minC) >> uint(shift)) + 1
		maxSpan := int64(128)
		maxInvDensity := int64(2)
		if len(cases) >= 10 {
			maxSpan = 256
			maxInvDensity = 4
		}
		if scaledSpan < 5 || scaledSpan > maxSpan || int64(len(cases))*maxInvDensity < scaledSpan {
			continue
		}
		// Never target an intermediate chain block.
		badTgt := false
		for _, cs := range cases {
			if cs.tgt == railIRNoBlock || inChain[cs.tgt] {
				badTgt = true
				break
			}
		}
		if badTgt {
			continue
		}

		// Collect unique outgoing targets (all cases + defaultBlk) and verify Phi
		// compatibility: every target with Phis must agree on incoming values across
		// all predecessors in chainBlks.
		uniqTgts := make([]uint16, 0, len(cases)+1)
		seenTgt := make(map[uint16]bool, len(cases)+1)
		addTgt := func(t uint16) {
			if !seenTgt[t] {
				seenTgt[t] = true
				uniqTgts = append(uniqTgts, t)
			}
		}
		addTgt(defaultBlk)
		for _, cs := range cases {
			addTgt(cs.tgt)
		}

		phiOK := true
		for _, t := range uniqTgts {
			tb := &f.blocks[t]
			if len(tb.phis) == 0 {
				continue
			}
			for _, pnid := range tb.phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				var agreed uint16 = railIRNoVal
				hasAgreed := false
				for k := uint16(0); k < pd.inCount; k++ {
					inp := f.phiInputs[pd.inStart+uint32(k)]
					if inChain[inp.pred] {
						if !hasAgreed {
							agreed = inp.val
							hasAgreed = true
						} else if inp.val != agreed {
							phiOK = false
							break
						}
					}
				}
				if !phiOK {
					break
				}
			}
			if !phiOK {
				break
			}
		}
		if !phiOK {
			continue
		}

		// Hoist any constant nodes from intermediate chain blocks into head so no
		// surviving target can reference a dead block's constant.
		for _, bid := range chainBlks[1:] {
			folded[bid] = true
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if !nd.dead && nd.op.isConst() {
					nd.block = headID
					head.nodes = append(head.nodes, nid)
				}
			}
			f.blocks[bid].nodes = nil
			f.blocks[bid].term = irTermTrap
			f.blocks[bid].termCond = railIRNoVal
			f.blocks[bid].succ0 = railIRNoBlock
			f.blocks[bid].succ1 = railIRNoBlock
		}
		// Update any loopEndBlk pointing to a removed chain block.
		for bi := range f.blocks {
			if lb := f.blocks[bi].loopEndBlk; lb != railIRNoBlock && lb != headID && inChain[lb] {
				f.blocks[bi].loopEndBlk = headID
			}
		}

		// Compute index = key - minC (if minC != 0).
		idxVal := key
		if minC != 0 {
			cMinID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irConstI32, typ: mtI32, imm64: uint64(uint32(int32(minC))), block: headID,
				physReg: regNone, homeSlot: railIRNoSlot, remat: true,
			})
			subID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irI32Sub, typ: mtI32, arg0: key, arg1: cMinID, arg2: railIRNoVal, block: headID,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			head.nodes = append(head.nodes, cMinID, subID)
			idxVal = subID
		}

		if shift > 0 {
			cShID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irConstI32, typ: mtI32, imm64: uint64(shift), block: headID,
				physReg: regNone, homeSlot: railIRNoSlot, remat: true,
			})
			rotID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irI32Rotr, typ: mtI32, arg0: idxVal, arg1: cShID, arg2: railIRNoVal, block: headID,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			head.nodes = append(head.nodes, cShID, rotID)
			idxVal = rotID
		}

		// Rewrite head into irTermBrTable.
		tStart := uint32(len(f.tableTargets))
		for i := int64(0); i < scaledSpan; i++ {
			f.tableTargets = append(f.tableTargets, defaultBlk)
		}
		for _, cs := range cases {
			f.tableTargets[tStart+uint32((int64(cs.val)-minC)>>uint(shift))] = cs.tgt
		}
		head.term = irTermBrTable
		head.termCond = idxVal
		head.succ0 = defaultBlk
		head.succ1 = railIRNoBlock
		head.tableStart = tStart
		head.tableCount = uint32(scaledSpan)

		// Rewrite preds and Phi inputs on every outgoing target block.
		for _, t := range uniqTgts {
			tb := &f.blocks[t]
			hasHead := false
			w := 0
			for _, p := range tb.preds {
				if inChain[p] {
					if !hasHead {
						tb.preds[w] = headID
						w++
						hasHead = true
					}
					continue
				}
				tb.preds[w] = p
				w++
			}
			if !hasHead {
				tb.preds = append(tb.preds[:w], headID)
			} else {
				tb.preds = tb.preds[:w]
			}
			for _, pnid := range tb.phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				hasHeadPhi := false
				pw := uint16(0)
				for k := uint16(0); k < pd.inCount; k++ {
					inp := f.phiInputs[pd.inStart+uint32(k)]
					if inChain[inp.pred] {
						if !hasHeadPhi {
							inp.pred = headID
							f.phiInputs[pd.inStart+uint32(pw)] = inp
							pw++
							hasHeadPhi = true
						}
						continue
					}
					f.phiInputs[pd.inStart+uint32(pw)] = inp
					pw++
				}
				pd.inCount = pw
			}
		}
		changed = true
	}

	if changed {
		f.computeRPO()
	}
	return changed
}

// ifConvertDiamonds converts small pure 1-arm (`if (c) x = a`) and 2-arm
// (`if (c) x = a else x = b`) control-flow diamonds into branchless irSelect
// (ARM64 CSEL/FCSEL), eliminating branch mispredictions in binary search,
// clamping, min/max, and ring-buffer wraparound, and collapsing multi-block
// loop bodies into single blocks for LICM and loop rotation.
// foldSelectBranches simplifies branches on irSelect(constT, constF, cond) (and
// eq/ne/eqz comparisons against such selects) directly to branches on cond, and
// specializes irSelect(vT, vF, cond) uses along outgoing edges and single-pred
// successors. This cleans up state-flag breaks produced by ifConvertDiamonds
// and restores linear induction variables for LSR.
func (f *irFunc) foldSelectBranches() bool {
	changed := false
	hasSel := false
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			if !f.nodes[nid].dead && f.nodes[nid].op == irSelect {
				hasSel = true
				break
			}
		}
		if hasSel {
			break
		}
	}
	if hasSel {
		nNodes := len(f.nodes)
		isBool := irArenaMake[bool](f.tmpArena, nNodes)
		for _, bid := range f.rpo {
			for _, pid := range f.blocks[bid].phis {
				nd := &f.nodes[pid]
				if !nd.dead && nd.typ == mtI32 {
					isBool[pid] = true
				}
			}
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.typ != mtI32 {
					continue
				}
				switch {
				case nd.op == irConstI32 && nd.imm64 <= 1:
					isBool[nid] = true
				case nd.op.isCompare():
					isBool[nid] = true
				case nd.op == irI32And && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal:
					if (f.nodes[nd.arg0].op == irConstI32 && f.nodes[nd.arg0].imm64 <= 1) ||
						(f.nodes[nd.arg1].op == irConstI32 && f.nodes[nd.arg1].imm64 <= 1) ||
						(isBool[nd.arg0] && isBool[nd.arg1]) {
						isBool[nid] = true
					}
				case (nd.op == irI32Or || nd.op == irI32Xor) && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal:
					if isBool[nd.arg0] && isBool[nd.arg1] {
						isBool[nid] = true
					}
				case nd.op == irSelect && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal:
					if isBool[nd.arg0] && isBool[nd.arg1] {
						isBool[nid] = true
					}
				case nd.op == irCopy && nd.arg0 != railIRNoVal:
					isBool[nid] = isBool[nd.arg0]
				}
			}
		}
		for refining := true; refining; {
			refining = false
			for _, bid := range f.rpo {
				for _, pid := range f.blocks[bid].phis {
					if !isBool[pid] {
						continue
					}
					p := &f.phis[f.nodes[pid].arg0]
					if p.inCount == 0 {
						isBool[pid] = false
						refining = true
						continue
					}
					for k := uint16(0); k < p.inCount; k++ {
						inV := f.phiInputs[p.inStart+uint32(k)].val
						if inV == railIRNoVal || int(inV) >= nNodes || !isBool[inV] {
							isBool[pid] = false
							refining = true
							break
						}
					}
				}
				for _, nid := range f.blocks[bid].nodes {
					if !isBool[nid] {
						continue
					}
					nd := &f.nodes[nid]
					switch nd.op {
					case irI32And:
						if !((f.nodes[nd.arg0].op == irConstI32 && f.nodes[nd.arg0].imm64 <= 1) ||
							(f.nodes[nd.arg1].op == irConstI32 && f.nodes[nd.arg1].imm64 <= 1) ||
							(isBool[nd.arg0] && isBool[nd.arg1])) {
							isBool[nid] = false
							refining = true
						}
					case irI32Or, irI32Xor, irSelect:
						if !isBool[nd.arg0] || !isBool[nd.arg1] {
							isBool[nid] = false
							refining = true
						}
					case irCopy:
						if !isBool[nd.arg0] {
							isBool[nid] = false
							refining = true
						}
					}
				}
			}
		}
		var copyRemap map[uint16]uint16
		resolveCopy := func(v uint16) uint16 {
			if copyRemap == nil || v == railIRNoVal {
				return v
			}
			for {
				nv, ok := copyRemap[v]
				if !ok {
					return v
				}
				v = nv
			}
		}
		recordCopy := func(nid, src uint16) {
			src = resolveCopy(src)
			if copyRemap == nil {
				copyRemap = make(map[uint16]uint16, 8)
			}
			copyRemap[nid] = src
			f.nodes[nid].dead = true
			changed = true
		}
		stripHigh32 := func(v uint16) uint16 {
			v = resolveCopy(v)
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return v
			}
			vn := &f.nodes[v]
			if vn.op == irI64Add && vn.arg0 != railIRNoVal && vn.arg1 != railIRNoVal {
				if f.nodes[vn.arg1].op == irConstI64 && uint32(f.nodes[vn.arg1].imm64) == 0 {
					return resolveCopy(vn.arg0)
				}
				if f.nodes[vn.arg0].op == irConstI64 && uint32(f.nodes[vn.arg0].imm64) == 0 {
					return resolveCopy(vn.arg1)
				}
			} else if vn.op == irI64Sub && vn.arg0 != railIRNoVal && vn.arg1 != railIRNoVal {
				if f.nodes[vn.arg1].op == irConstI64 && uint32(f.nodes[vn.arg1].imm64) == 0 {
					return resolveCopy(vn.arg0)
				}
			}
			return v
		}
		matchSignBitI64 := func(cID uint16, wantNeg bool) uint16 {
			if cID == railIRNoVal || int(cID) >= len(f.nodes) {
				return railIRNoVal
			}
			cn := &f.nodes[cID]
			if cn.dead || cn.arg0 == railIRNoVal || cn.arg1 == railIRNoVal {
				return railIRNoVal
			}
			ca0, ca1 := resolveCopy(cn.arg0), resolveCopy(cn.arg1)
			if wantNeg {
				if cn.op == irI64LtS && f.nodes[ca1].op == irConstI64 && f.nodes[ca1].imm64 == 0 {
					return ca0
				}
				if cn.op == irI64GtS && f.nodes[ca0].op == irConstI64 && f.nodes[ca0].imm64 == 0 {
					return ca1
				}
			} else {
				if cn.op == irI64GeS && f.nodes[ca1].op == irConstI64 && f.nodes[ca1].imm64 == 0 {
					return ca0
				}
				if cn.op == irI64LeS && f.nodes[ca0].op == irConstI64 && f.nodes[ca0].imm64 == 0 {
					return ca1
				}
			}
			return railIRNoVal
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			for ni := 0; ni < len(b.nodes); ni++ {
				nid := b.nodes[ni]
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irI32WrapI64 && nd.arg0 != railIRNoVal {
					s := resolveCopy(nd.arg0)
					if s != railIRNoVal && int(s) < len(f.nodes) && f.nodes[s].op == irSelect &&
						f.nodes[s].arg0 != railIRNoVal && f.nodes[s].arg1 != railIRNoVal {
						sa, sb := stripHigh32(f.nodes[s].arg0), stripHigh32(f.nodes[s].arg1)
						if sa == sb && sa != railIRNoVal {
							nd.arg0 = sa
							changed = true
						}
					} else if s2 := stripHigh32(s); s2 != s && s2 != railIRNoVal {
						nd.arg0 = s2
						changed = true
					}
					continue
				}
				if nd.op == irStore && (nd.sub&^irMemFlagMask) == irMemI32 && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].typ == mtI64 {
					s := resolveCopy(nd.arg1)
					if s != railIRNoVal && int(s) < len(f.nodes) && f.nodes[s].op == irSelect &&
						f.nodes[s].arg0 != railIRNoVal && f.nodes[s].arg1 != railIRNoVal {
						sa, sb := stripHigh32(f.nodes[s].arg0), stripHigh32(f.nodes[s].arg1)
						if sa == sb && sa != railIRNoVal {
							nd.arg1 = sa
							changed = true
						}
					} else if s2 := stripHigh32(s); s2 != s && s2 != railIRNoVal {
						nd.arg1 = s2
						changed = true
					}
					continue
				}
				if nd.op == irSelect && nd.typ == mtI64 {
					a0, a1, cond := resolveCopy(nd.arg0), resolveCopy(nd.arg1), resolveCopy(nd.arg2)
					if a0 == railIRNoVal || a1 == railIRNoVal || cond == railIRNoVal {
						continue
					}
					if a0 == a1 {
						recordCopy(nid, a0)
						continue
					}
					if f.nodes[a0].op == irConstI64 && f.nodes[a1].op == irConstI64 && len(f.nodes)+2 < railIRMaxNodes {
						c0, c1 := f.nodes[a0].imm64, f.nodes[a1].imm64
						if c0 == c1 {
							nd.op = irConstI64
							nd.arg0, nd.arg1, nd.arg2 = railIRNoVal, railIRNoVal, railIRNoVal
							nd.imm64 = c0
							nd.remat = true
							changed = true
							continue
						}
						var xSign uint16 = railIRNoVal
						if c0 == 1 && c1 == 0 {
							xSign = matchSignBitI64(cond, true)
						} else if c0 == 0 && c1 == 1 {
							xSign = matchSignBitI64(cond, false)
						}
						if xSign != railIRNoVal {
							c63 := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irConstI64, typ: mtI64, imm64: 63, remat: true,
								arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
								block: bid, physReg: regNone, homeSlot: railIRNoSlot,
							})
							b.nodes = append(b.nodes, 0)
							copy(b.nodes[ni+1:], b.nodes[ni:])
							b.nodes[ni] = c63
							ni++
							nd = &f.nodes[nid]
							nd.op = irI64ShrU
							nd.arg0 = xSign
							nd.arg1 = c63
							nd.arg2 = railIRNoVal
							changed = true
							continue
						}
					}
					continue
				}
				if nd.typ != mtI32 {
					continue
				}
				switch nd.op {
				case irSelect:
					a0, a1, cond := resolveCopy(nd.arg0), resolveCopy(nd.arg1), resolveCopy(nd.arg2)
					if a0 == railIRNoVal || a1 == railIRNoVal || cond == railIRNoVal {
						continue
					}
					if a0 == a1 {
						recordCopy(nid, a0)
						continue
					}
					if f.nodes[a0].op == irConstI32 && f.nodes[a1].op == irConstI32 {
						c0, c1 := uint32(f.nodes[a0].imm64), uint32(f.nodes[a1].imm64)
						if c0 == c1 {
							nd.op = irConstI32
							nd.arg0, nd.arg1, nd.arg2 = railIRNoVal, railIRNoVal, railIRNoVal
							nd.imm64 = uint64(c0)
							nd.remat = true
							changed = true
							continue
						} else if c0 == 1 && c1 == 0 && isBool[cond] {
							recordCopy(nid, cond)
							continue
						} else if c0 == 0 && c1 == 1 {
							nd.op = irI32Eqz
							nd.arg0 = cond
							nd.arg1, nd.arg2 = railIRNoVal, railIRNoVal
							isBool[nid] = true
							changed = true
							continue
						}
					}
					if isBool[cond] {
						if ((f.nodes[a1].op == irConstI32 && f.nodes[a1].imm64 == 0) || a1 == cond) && isBool[a0] {
							nd.op = irI32And
							nd.arg0, nd.arg1, nd.arg2 = a0, cond, railIRNoVal
							isBool[nid] = true
							changed = true
						} else if ((f.nodes[a0].op == irConstI32 && f.nodes[a0].imm64 == 1) || a0 == cond) && isBool[a1] {
							nd.op = irI32Or
							nd.arg0, nd.arg1, nd.arg2 = a1, cond, railIRNoVal
							isBool[nid] = true
							changed = true
						} else if f.nodes[cond].op == irI32Eqz && f.nodes[cond].arg0 != railIRNoVal {
							x := resolveCopy(f.nodes[cond].arg0)
							if x != railIRNoVal {
								isNeZero := func(v uint16) bool {
									vn := &f.nodes[v]
									if vn.op != irI32Ne || vn.arg0 == railIRNoVal || vn.arg1 == railIRNoVal {
										return false
									}
									va, vb := resolveCopy(vn.arg0), resolveCopy(vn.arg1)
									return (va == x && f.nodes[vb].op == irConstI32 && f.nodes[vb].imm64 == 0) ||
										(vb == x && f.nodes[va].op == irConstI32 && f.nodes[va].imm64 == 0)
								}
								if isBool[x] && isBool[a1] && ((f.nodes[a0].op == irConstI32 && f.nodes[a0].imm64 == 0) || a0 == x) {
									nd.op = irI32And
									nd.arg0, nd.arg1, nd.arg2 = x, a1, railIRNoVal
									isBool[nid] = true
									changed = true
								} else if isBool[x] && isBool[a0] && ((f.nodes[a1].op == irConstI32 && f.nodes[a1].imm64 == 1) || a1 == x) {
									nd.op = irI32Or
									nd.arg0, nd.arg1, nd.arg2 = a0, x, railIRNoVal
									isBool[nid] = true
									changed = true
								} else if isNeZero(a0) && isBool[a1] {
									nd.op = irI32And
									nd.arg0, nd.arg1, nd.arg2 = a0, a1, railIRNoVal
									isBool[nid] = true
									changed = true
								} else if isNeZero(a1) && isBool[a0] {
									nd.op = irI32Or
									nd.arg0, nd.arg1, nd.arg2 = a0, a1, railIRNoVal
									isBool[nid] = true
									changed = true
								}
							}
						}
					}
				case irI32Eq:
					a0, a1 := resolveCopy(nd.arg0), resolveCopy(nd.arg1)
					if a0 != railIRNoVal && a1 != railIRNoVal {
						var x uint16 = railIRNoVal
						var k uint32
						if f.nodes[a1].op == irConstI32 {
							x, k = a0, uint32(f.nodes[a1].imm64)
						} else if f.nodes[a0].op == irConstI32 {
							x, k = a1, uint32(f.nodes[a0].imm64)
						}
						if x != railIRNoVal {
							if k == 1 && isBool[x] {
								recordCopy(nid, x)
							} else if k == 0 {
								nd.op = irI32Eqz
								nd.arg0 = x
								nd.arg1 = railIRNoVal
								changed = true
							}
						}
					}
				case irI32Ne:
					a0, a1 := resolveCopy(nd.arg0), resolveCopy(nd.arg1)
					if a0 != railIRNoVal && a1 != railIRNoVal {
						var x uint16 = railIRNoVal
						var k uint32
						if f.nodes[a1].op == irConstI32 {
							x, k = a0, uint32(f.nodes[a1].imm64)
						} else if f.nodes[a0].op == irConstI32 {
							x, k = a1, uint32(f.nodes[a0].imm64)
						}
						if x != railIRNoVal && isBool[x] {
							if k == 0 {
								recordCopy(nid, x)
							} else if k == 1 {
								nd.op = irI32Eqz
								nd.arg0 = x
								nd.arg1 = railIRNoVal
								changed = true
							}
						}
					}
				case irI32Eqz:
					a0 := resolveCopy(nd.arg0)
					if a0 != railIRNoVal && !f.nodes[a0].dead && f.nodes[a0].op == irI32Eqz {
						inner := resolveCopy(f.nodes[a0].arg0)
						if inner != railIRNoVal && isBool[inner] {
							recordCopy(nid, inner)
						}
					}
				}
			}
		}
		if len(copyRemap) > 0 {
			for _, bid := range f.rpo {
				b := &f.blocks[bid]
				if b.termCond != railIRNoVal {
					b.termCond = resolveCopy(b.termCond)
				}
				for _, pid := range b.phis {
					if f.nodes[pid].dead {
						continue
					}
					p := &f.phis[f.nodes[pid].arg0]
					for k := uint16(0); k < p.inCount; k++ {
						idx := p.inStart + uint32(k)
						f.phiInputs[idx].val = resolveCopy(f.phiInputs[idx].val)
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
							f.extraArgs[nd.arg0+k] = resolveCopy(f.extraArgs[nd.arg0+k])
						}
					case irSelect, irMemCopy, irMemFill:
						nd.arg0 = resolveCopy(nd.arg0)
						nd.arg1 = resolveCopy(nd.arg1)
						nd.arg2 = resolveCopy(nd.arg2)
					case irLoad:
						nd.arg0 = resolveCopy(nd.arg0)
						if nd.sub&irMemConstBaseFlag != 0 {
							nd.arg2 = resolveCopy(nd.arg2)
						}
					case irStore:
						nd.arg0 = resolveCopy(nd.arg0)
						nd.arg1 = resolveCopy(nd.arg1)
						if nd.sub&irMemConstBaseFlag != 0 {
							nd.arg2 = resolveCopy(nd.arg2)
						}
					case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
					default:
						nd.arg0 = resolveCopy(nd.arg0)
						if nd.arg1 != railIRNoVal && nd.op != irGlobalSet && nd.op != irSpillGap {
							nd.arg1 = resolveCopy(nd.arg1)
						}
					}
				}
			}
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.term != irTermBranch || b.termCond == railIRNoVal || b.succ0 == b.succ1 || b.succ0 == railIRNoBlock || b.succ1 == railIRNoBlock {
			continue
		}
		tc := &f.nodes[b.termCond]
		if !tc.dead {
			var sel *irNode
			var cmpOp irOp
			var cmpK uint32
			if tc.op == irSelect {
				sel = tc
			} else if tc.op == irI32Eqz && tc.arg0 != railIRNoVal && !f.nodes[tc.arg0].dead && f.nodes[tc.arg0].op == irSelect {
				sel = &f.nodes[tc.arg0]
				cmpOp = irI32Eqz
			} else if (tc.op == irI32Eq || tc.op == irI32Ne) && tc.arg0 != railIRNoVal && tc.arg1 != railIRNoVal {
				if !f.nodes[tc.arg0].dead && f.nodes[tc.arg0].op == irSelect && f.nodes[tc.arg1].op == irConstI32 {
					sel = &f.nodes[tc.arg0]
					cmpOp = tc.op
					cmpK = uint32(f.nodes[tc.arg1].imm64)
				} else if !f.nodes[tc.arg1].dead && f.nodes[tc.arg1].op == irSelect && f.nodes[tc.arg0].op == irConstI32 {
					sel = &f.nodes[tc.arg1]
					cmpOp = tc.op
					cmpK = uint32(f.nodes[tc.arg0].imm64)
				}
			}
			if sel != nil && sel.arg0 != railIRNoVal && sel.arg1 != railIRNoVal && sel.arg2 != railIRNoVal &&
				f.nodes[sel.arg0].op == irConstI32 && f.nodes[sel.arg1].op == irConstI32 &&
				!f.nodes[sel.arg2].dead && f.nodes[sel.arg2].typ == mtI32 {
				cT := uint32(f.nodes[sel.arg0].imm64)
				cF := uint32(f.nodes[sel.arg1].imm64)
				eval := func(v uint32) bool {
					switch cmpOp {
					case 0:
						return v != 0
					case irI32Eqz:
						return v == 0
					case irI32Eq:
						return v == cmpK
					case irI32Ne:
						return v != cmpK
					}
					return false
				}
				tRes := eval(cT)
				fRes := eval(cF)
				if tRes && !fRes {
					b.termCond = sel.arg2
					changed = true
				} else if !tRes && fRes {
					b.termCond = sel.arg2
					b.succ0, b.succ1 = b.succ1, b.succ0
					changed = true
				}
			}
		}

		cond := b.termCond
		if cond == railIRNoVal || f.nodes[cond].dead {
			continue
		}
		matchCondRel := func(sc, bc uint16) (same, inv bool) {
			if sc == bc {
				return true, false
			}
			if sc == railIRNoVal || bc == railIRNoVal || int(sc) >= len(f.nodes) || int(bc) >= len(f.nodes) {
				return false, false
			}
			sn, bn := &f.nodes[sc], &f.nodes[bc]
			if sn.dead || bn.dead {
				return false, false
			}
			if (sn.op == irI32Eqz && sn.arg0 == bc) || (bn.op == irI32Eqz && bn.arg0 == sc) {
				return false, true
			}
			swapCmp := func(op irOp) irOp {
				switch op {
				case irI32LtS:
					return irI32GtS
				case irI32GtS:
					return irI32LtS
				case irI32LeS:
					return irI32GeS
				case irI32GeS:
					return irI32LeS
				case irI32LtU:
					return irI32GtU
				case irI32GtU:
					return irI32LtU
				case irI32LeU:
					return irI32GeU
				case irI32GeU:
					return irI32LeU
				case irI64LtS:
					return irI64GtS
				case irI64GtS:
					return irI64LtS
				case irI64LeS:
					return irI64GeS
				case irI64GeS:
					return irI64LeS
				case irI64LtU:
					return irI64GtU
				case irI64GtU:
					return irI64LtU
				case irI64LeU:
					return irI64GeU
				case irI64GeU:
					return irI64LeU
				}
				return op
			}
			if sn.op >= irI32Eq && sn.op <= irI64GeU && bn.op >= irI32Eq && bn.op <= irI64GeU {
				sameArgs := sn.arg0 == bn.arg0 && sn.arg1 == bn.arg1
				swapArgs := sn.arg0 == bn.arg1 && sn.arg1 == bn.arg0
				if sameArgs {
					if sn.op == bn.op {
						return true, false
					}
					if invertIntCmpOp(sn.op) == bn.op {
						return false, true
					}
				} else if swapArgs {
					sop := swapCmp(sn.op)
					if sop == bn.op {
						return true, false
					}
					if invertIntCmpOp(sop) == bn.op {
						return false, true
					}
				}
			}
			// Canonicalize integer constant comparisons (including ±1 equivalent
			// bounds like `x <s 1` vs `!(x >s 0)` and `eqz(x)` vs `x <u 1`).
			type canonCmp struct {
				ok     bool
				is64   bool
				domain uint8 // 1: eq(bound), 2: lt_s(bound), 3: lt_u(bound)
				neg    bool
				lhs    uint16
				bound  uint64
			}
			canon := func(n *irNode) canonCmp {
				if n.op == irI32Eqz && n.arg0 != railIRNoVal {
					return canonCmp{ok: true, is64: false, domain: 1, neg: false, lhs: n.arg0, bound: 0}
				}
				if n.op == irI64Eqz && n.arg0 != railIRNoVal {
					return canonCmp{ok: true, is64: true, domain: 1, neg: false, lhs: n.arg0, bound: 0}
				}
				if n.op < irI32Eq || n.op > irI64GeU || n.arg0 == railIRNoVal || n.arg1 == railIRNoVal {
					return canonCmp{}
				}
				is64 := n.op >= irI64Eq
				constOp := irConstI32
				if is64 {
					constOp = irConstI64
				}
				op := n.op
				lhs := n.arg0
				var k uint64
				if f.nodes[n.arg1].op == constOp {
					k = f.nodes[n.arg1].imm64
				} else if f.nodes[n.arg0].op == constOp {
					lhs = n.arg1
					k = f.nodes[n.arg0].imm64
					op = swapCmp(op)
				} else {
					return canonCmp{}
				}
				if !is64 {
					k = uint64(uint32(k))
				}
				switch op {
				case irI32Eq, irI64Eq:
					return canonCmp{ok: true, is64: is64, domain: 1, neg: false, lhs: lhs, bound: k}
				case irI32Ne, irI64Ne:
					return canonCmp{ok: true, is64: is64, domain: 1, neg: true, lhs: lhs, bound: k}
				case irI32LtS, irI32GeS, irI32LeS, irI32GtS:
					ks := int64(int32(k))
					const minS, maxS = -1 << 31, 1<<31 - 1
					switch op {
					case irI32LtS:
						if ks > minS {
							return canonCmp{ok: true, is64: false, domain: 2, neg: false, lhs: lhs, bound: uint64(ks)}
						}
					case irI32GeS:
						if ks > minS {
							return canonCmp{ok: true, is64: false, domain: 2, neg: true, lhs: lhs, bound: uint64(ks)}
						}
					case irI32LeS:
						if ks < maxS {
							return canonCmp{ok: true, is64: false, domain: 2, neg: false, lhs: lhs, bound: uint64(ks + 1)}
						}
					case irI32GtS:
						if ks < maxS {
							return canonCmp{ok: true, is64: false, domain: 2, neg: true, lhs: lhs, bound: uint64(ks + 1)}
						}
					}
				case irI64LtS, irI64GeS, irI64LeS, irI64GtS:
					ks := int64(k)
					const minS, maxS = -1 << 63, 1<<63 - 1
					switch op {
					case irI64LtS:
						if ks > minS {
							return canonCmp{ok: true, is64: true, domain: 2, neg: false, lhs: lhs, bound: uint64(ks)}
						}
					case irI64GeS:
						if ks > minS {
							return canonCmp{ok: true, is64: true, domain: 2, neg: true, lhs: lhs, bound: uint64(ks)}
						}
					case irI64LeS:
						if ks < maxS {
							return canonCmp{ok: true, is64: true, domain: 2, neg: false, lhs: lhs, bound: uint64(ks + 1)}
						}
					case irI64GtS:
						if ks < maxS {
							return canonCmp{ok: true, is64: true, domain: 2, neg: true, lhs: lhs, bound: uint64(ks + 1)}
						}
					}
				case irI32LtU, irI32GeU, irI32LeU, irI32GtU, irI64LtU, irI64GeU, irI64LeU, irI64GtU:
					maxU := ^uint64(0)
					if !is64 {
						maxU = 0xffffffff
					}
					switch op {
					case irI32LtU, irI64LtU:
						if k == 1 {
							return canonCmp{ok: true, is64: is64, domain: 1, neg: false, lhs: lhs, bound: 0}
						} else if k > 1 {
							return canonCmp{ok: true, is64: is64, domain: 3, neg: false, lhs: lhs, bound: k}
						}
					case irI32GeU, irI64GeU:
						if k == 1 {
							return canonCmp{ok: true, is64: is64, domain: 1, neg: true, lhs: lhs, bound: 0}
						} else if k > 1 {
							return canonCmp{ok: true, is64: is64, domain: 3, neg: true, lhs: lhs, bound: k}
						}
					case irI32LeU, irI64LeU:
						if k == 0 {
							return canonCmp{ok: true, is64: is64, domain: 1, neg: false, lhs: lhs, bound: 0}
						} else if k < maxU {
							return canonCmp{ok: true, is64: is64, domain: 3, neg: false, lhs: lhs, bound: k + 1}
						}
					case irI32GtU, irI64GtU:
						if k == 0 {
							return canonCmp{ok: true, is64: is64, domain: 1, neg: true, lhs: lhs, bound: 0}
						} else if k < maxU {
							return canonCmp{ok: true, is64: is64, domain: 3, neg: true, lhs: lhs, bound: k + 1}
						}
					}
				}
				return canonCmp{}
			}
			cs, cb := canon(sn), canon(bn)
			if cs.ok && cb.ok && cs.is64 == cb.is64 && cs.domain == cb.domain && cs.lhs == cb.lhs && cs.bound == cb.bound {
				if cs.neg == cb.neg {
					return true, false
				}
				return false, true
			}
			return false, false
		}
		for side := 0; side < 2; side++ {
			succID := b.succ0
			isTrue := true
			if side == 1 {
				succID = b.succ1
				isTrue = false
			}
			if succID == railIRNoBlock {
				continue
			}
			sb := &f.blocks[succID]
			for _, pnid := range sb.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead || pnd.op != irPhi {
					continue
				}
				pd := &f.phis[pnd.arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					inp := &f.phiInputs[pd.inStart+uint32(k)]
					if inp.pred == bid && inp.val != railIRNoVal && int(inp.val) < len(f.nodes) {
						vn := &f.nodes[inp.val]
						if !vn.dead && vn.op == irSelect {
							if same, inv := matchCondRel(vn.arg2, cond); same || inv {
								pickTrue := isTrue
								if inv {
									pickTrue = !pickTrue
								}
								if pickTrue {
									inp.val = vn.arg0
								} else {
									inp.val = vn.arg1
								}
								changed = true
							}
						}
					}
				}
			}
			if succID != bid && len(sb.preds) == 1 && sb.preds[0] == bid {
				spec := func(v uint16) uint16 {
					if v != railIRNoVal && int(v) < len(f.nodes) {
						vn := &f.nodes[v]
						if !vn.dead && vn.op == irSelect {
							if same, inv := matchCondRel(vn.arg2, cond); same || inv {
								changed = true
								pickTrue := isTrue
								if inv {
									pickTrue = !pickTrue
								}
								if pickTrue {
									return vn.arg0
								}
								return vn.arg1
							}
						}
					}
					return v
				}
				if sb.termCond != railIRNoVal {
					sb.termCond = spec(sb.termCond)
				}
				for _, nid := range sb.nodes {
					nd := &f.nodes[nid]
					if !nd.dead && nd.op != irPhi && !nd.op.isConst() {
						f.remapNodeArgs(nd, spec)
					}
				}
				for s2i := 0; s2i < 2; s2i++ {
					s2 := sb.succ0
					if s2i == 1 {
						s2 = sb.succ1
					}
					if s2 == railIRNoBlock || (s2i == 1 && s2 == sb.succ0) {
						continue
					}
					s2b := &f.blocks[s2]
					for _, pnid := range s2b.phis {
						pnd := &f.nodes[pnid]
						if pnd.dead || pnd.op != irPhi {
							continue
						}
						pd := &f.phis[pnd.arg0]
						for k := uint16(0); k < pd.inCount; k++ {
							inp := &f.phiInputs[pd.inStart+uint32(k)]
							if inp.pred == succID {
								inp.val = spec(inp.val)
							}
						}
					}
				}
			}
		}
	}
	return changed
}

func (f *irFunc) ifConvertDiamonds(allowCondStore bool) bool {
	if len(f.blocks) < 3 || len(f.rpo) < 3 {
		return false
	}
	isPureSpeculable := func(nd *irNode) bool {
		if nd.op.isConst() {
			return true
		}
		if !nd.op.isPure() {
			// Power-of-2 constant div/rem can never trap (divisor != 0 && != -1)
			// and lowers to 2-3 cheap shift/mask instructions.
			switch nd.op {
			case irI32DivS, irI32DivU, irI32RemS, irI32RemU:
				if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
					d := int32(f.nodes[nd.arg1].imm64)
					if d > 0 && (d&(d-1)) == 0 {
						return true
					}
				}
			case irI64DivS, irI64DivU, irI64RemS, irI64RemU:
				if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI64 {
					d := int64(f.nodes[nd.arg1].imm64)
					if d > 0 && (d&(d-1)) == 0 {
						return true
					}
				}
			}
			return false
		}
		switch nd.op {
		case irParam, irPhi, irNop, irHostBase, irHostConstBase,
			irF32Div, irF64Div, irF32Sqrt, irF64Sqrt:
			return false
		}
		return true
	}
	anyChanged := false
	for pass := 0; pass < 8; pass++ {
		changed := false
		deadBlk := make([]bool, len(f.blocks))
		for _, headID := range f.rpo {
			if deadBlk[headID] {
				continue
			}
			head := &f.blocks[headID]
			if head.term != irTermBranch || head.termCond == railIRNoVal ||
				head.succ0 == railIRNoBlock || head.succ1 == railIRNoBlock ||
				head.succ0 == head.succ1 || head.succ0 == headID || head.succ1 == headID {
				continue
			}
			if f.nodes[head.termCond].typ != mtI32 {
				continue
			}
			hasLivePhi := func(blk *irBlock) bool {
				for _, pnid := range blk.phis {
					if !f.nodes[pnid].dead {
						return true
					}
				}
				return false
			}
			irMemAccessWidth := func(sub uint8) uint8 {
				switch sub &^ irMemFlagMask {
				case irMemI8S, irMemI8U:
					return 1
				case irMemI16S, irMemI16U:
					return 2
				case irMemI32, irMemI32S, irMemI32U, irMemF32:
					return 4
				case irMemI64, irMemF64:
					return 8
				case irMemV128:
					return 16
				}
				return 0
			}
			findSafeLoadAddr := func(minW uint8, targetAddr uint16) (uint16, bool) {
				if minW == 0 {
					return 0, false
				}
				// Extract base pointer of targetAddr (if targetAddr = base + const or base - const)
				// so non-zero-offset dominating loads only speculate on the same object/buffer.
				targetBase := targetAddr
				if targetAddr != railIRNoVal && int(targetAddr) < len(f.nodes) {
					tn := &f.nodes[targetAddr]
					if tn.op == irI32Add || tn.op == irI32Sub {
						if tn.arg0 != railIRNoVal && tn.arg1 != railIRNoVal && f.nodes[tn.arg1].op == irConstI32 && !f.nodes[tn.arg0].op.isConst() {
							targetBase = tn.arg0
						} else if tn.op == irI32Add && tn.arg0 != railIRNoVal && tn.arg1 != railIRNoVal && f.nodes[tn.arg0].op == irConstI32 && !f.nodes[tn.arg1].op.isConst() {
							targetBase = tn.arg1
						}
					}
				}
				cur := headID
				for hops := 0; hops < 5; hops++ {
					cb := &f.blocks[cur]
					for _, nid := range cb.nodes {
						ld := &f.nodes[nid]
						if ld.dead || ld.op != irLoad || (ld.sub&irMemFlagMask) != 0 {
							continue
						}
						if ld.imm32 != 0 && ld.arg0 != targetBase {
							continue
						}
						// In Wasm linear memory, effective address is 33-bit (uint64(arg0) + uint64(imm32)),
						// so a dominating non-trapping load of width >= minW proves uint64(arg0) + minW <= memSize.
						if ld.arg0 != railIRNoVal && int(ld.arg0) < len(f.nodes) && !f.nodes[ld.arg0].dead &&
							f.nodes[ld.arg0].typ == mtI32 && irMemAccessWidth(ld.sub) >= minW {
							return ld.arg0, true
						}
					}
					if len(cb.preds) != 1 || cb.preds[0] == cur {
						break
					}
					cur = cb.preds[0]
				}
				return 0, false
			}
			isPureOrSafeLoadArm := func(armID, mergeID uint16, oneArm, allowSafeLoad bool) (bool, int, uint16, uint16) {
				if deadBlk[armID] {
					return false, 0, railIRNoVal, railIRNoVal
				}
				arm := &f.blocks[armID]
				if arm.isLoopHdr || len(arm.preds) != 1 || arm.preds[0] != headID || hasLivePhi(arm) {
					return false, 0, railIRNoVal, railIRNoVal
				}
				if arm.term != irTermJump || arm.succ0 != mergeID {
					return false, 0, railIRNoVal, railIRNoVal
				}
				cost := 0
				selectChainOnly := true
				loadID := uint16(railIRNoVal)
				safeAddr := uint16(railIRNoVal)
				for _, nid := range arm.nodes {
					nd := &f.nodes[nid]
					if nd.dead {
						continue
					}
					if nd.op == irLoad {
						if !allowSafeLoad || loadID != railIRNoVal || nd.imm32 != 0 || (nd.sub&irMemConstBaseFlag) != 0 ||
							nd.arg0 == railIRNoVal || int(nd.arg0) >= len(f.nodes) || f.nodes[nd.arg0].typ != mtI32 {
							return false, 0, railIRNoVal, railIRNoVal
						}
						sa, ok := findSafeLoadAddr(irMemAccessWidth(nd.sub), nd.arg0)
						if !ok || f.nodes[sa].typ != mtI32 {
							return false, 0, railIRNoVal, railIRNoVal
						}
						loadID = nid
						safeAddr = sa
						cost += 2
						if cost > 4 {
							return false, 0, railIRNoVal, railIRNoVal
						}
						continue
					}
					if !isPureSpeculable(nd) {
						return false, 0, railIRNoVal, railIRNoVal
					}
					if !nd.op.isConst() {
						opCost := 1
						switch nd.op {
						case irF32Div, irF64Div, irF32Sqrt, irF64Sqrt, irF32Min, irF32Max, irF64Min, irF64Max:
							opCost = 10
						case irI32Mul, irI64Mul, irF32Add, irF32Sub, irF32Mul, irF64Add, irF64Sub, irF64Mul:
							if oneArm {
								opCost = 2
							}
						}
						if nd.op != irSelect && !nd.op.isCompare() &&
							nd.op != irI32And && nd.op != irI32Or && nd.op != irI32Xor && nd.op != irI32Eqz {
							selectChainOnly = false
						}
						cost += opCost
						maxC := 4
						if head.loopDepth > 0 && loadID == railIRNoVal {
							maxC = 8
						}
						if selectChainOnly && loadID == railIRNoVal && (!oneArm || head.loopDepth > 0) {
							maxC = 20
						}
						if cost > maxC {
							return false, 0, railIRNoVal, railIRNoVal
						}
					}
				}
				return true, cost, loadID, safeAddr
			}
			isPureArm := func(armID, mergeID uint16, oneArm bool) (bool, int) {
				ok, c, _, _ := isPureOrSafeLoadArm(armID, mergeID, oneArm, false)
				return ok, c
			}

			var thenID, elseID, mergeID uint16 = railIRNoBlock, railIRNoBlock, railIRNoBlock
			twoArm := false
			condTrueIsThen := true
			specLoadID := uint16(railIRNoVal)
			specSafeAddr := uint16(railIRNoVal)
			specLoadInTrue := true
			var dualLoad0, dualLoad1 uint16 = railIRNoVal, railIRNoVal
			var condStoreID, condStoreOldLoad uint16 = railIRNoVal, railIRNoVal
			condStoreKeepOld := false

			hasPredM := func(m *irBlock, p uint16) bool {
				for _, x := range m.preds {
					if x == p {
						return true
					}
				}
				return false
			}
			s0, s1 := head.succ0, head.succ1
			b0, b1 := &f.blocks[s0], &f.blocks[s1]
			// Case 1: 2-arm diamond (head -> s0 -> M, head -> s1 -> M), including when M has >2 preds!
			if b0.term == irTermJump && b1.term == irTermJump && b0.succ0 == b1.succ0 && b0.succ0 != railIRNoBlock {
				mID := b0.succ0
				if mID != headID && mID != s0 && mID != s1 && !deadBlk[mID] {
					m := &f.blocks[mID]
					if !m.isLoopHdr && len(m.preds) >= 2 && hasPredM(m, s0) && hasPredM(m, s1) && (len(m.preds) == 2 || !hasPredM(m, headID)) {
						ok0, c0, ld0, sa0 := isPureOrSafeLoadArm(s0, mID, false, len(f.nodes)+4 < int(railIRNoVal))
						ok1, c1, ld1, sa1 := isPureOrSafeLoadArm(s1, mID, false, ld0 == railIRNoVal && len(f.nodes)+4 < int(railIRNoVal))
						maxSum := 5
						if ld0 == railIRNoVal && ld1 == railIRNoVal && (c0 > 4 || c1 > 4) {
							maxSum = 22
						}
						if ok0 && ok1 && c0+c1 <= maxSum && !(ld0 != railIRNoVal && ld1 != railIRNoVal) {
							thenID, elseID, mergeID = s0, s1, mID
							twoArm = true
							if ld0 != railIRNoVal {
								specLoadID, specSafeAddr, specLoadInTrue = ld0, sa0, true
							} else if ld1 != railIRNoVal {
								specLoadID, specSafeAddr, specLoadInTrue = ld1, sa1, false
							}
						}
					}
					// Case 1b: 2-arm dual-load diamond (`if c { *p0 } else { *p1 }` -> `*select(p0, p1, c)`).
					// 100% sound with zero speculation: the exact selected address is loaded on both paths.
					if mergeID == railIRNoBlock && len(f.nodes)+4 < railIRMaxNodes &&
						(!m.isLoopHdr || (len(m.preds) > 2 && head.loopDepth >= m.loopDepth)) &&
						len(m.preds) >= 2 && hasPredM(m, s0) && hasPredM(m, s1) && (len(m.preds) == 2 || !hasPredM(m, headID)) {
						matchDualLoadArm := func(armID uint16) (uint16, int, bool) {
							if deadBlk[armID] {
								return railIRNoVal, 0, false
							}
							arm := &f.blocks[armID]
							if arm.isLoopHdr || len(arm.preds) != 1 || arm.preds[0] != headID || hasLivePhi(arm) ||
								arm.term != irTermJump || arm.succ0 != mID {
								return railIRNoVal, 0, false
							}
							ldID := uint16(railIRNoVal)
							cost := 0
							for _, nid := range arm.nodes {
								nd := &f.nodes[nid]
								if nd.dead {
									continue
								}
								if nd.op == irLoad {
									if ldID != railIRNoVal || (nd.sub&irMemFlagMask) != 0 ||
										nd.arg0 == railIRNoVal || int(nd.arg0) >= len(f.nodes) || f.nodes[nd.arg0].typ != mtI32 {
										return railIRNoVal, 0, false
									}
									ldID = nid
									continue
								}
								if !isPureSpeculable(nd) {
									return railIRNoVal, 0, false
								}
								if ldID != railIRNoVal && (nd.arg0 == ldID || nd.arg1 == ldID || nd.arg2 == ldID) {
									return railIRNoVal, 0, false
								}
								if !nd.op.isConst() {
									cost++
									if cost > 4 {
										return railIRNoVal, 0, false
									}
								}
							}
							return ldID, cost, ldID != railIRNoVal
						}
						if ld0, c0, ok0 := matchDualLoadArm(s0); ok0 {
							if ld1, c1, ok1 := matchDualLoadArm(s1); ok1 && c0+c1 <= 6 {
								n0, n1 := &f.nodes[ld0], &f.nodes[ld1]
								if n0.sub == n1.sub && n0.imm32 == n1.imm32 && n0.typ == n1.typ {
									thenID, elseID, mergeID, twoArm = s0, s1, mID, true
									dualLoad0, dualLoad1 = ld0, ld1
								}
							}
						}
					}
				}
			}
			// Case 2: 1-arm triangle (head -> arm -> M, head -> M), including when M has >2 preds!
			if mergeID == railIRNoBlock {
				maxOneArm := 3
				if head.loopDepth > 0 {
					maxOneArm = 20 // non-select-chain arms are already capped at 6 in isPureOrSafeLoadArm
				}
				if b0.term == irTermJump && b0.succ0 == s1 && !deadBlk[s1] {
					m := &f.blocks[s1]
					if !m.isLoopHdr && len(m.preds) >= 2 && hasPredM(m, headID) && hasPredM(m, s0) {
						if ok0, c0, ld0, sa0 := isPureOrSafeLoadArm(s0, s1, true, len(f.nodes)+4 < int(railIRNoVal)); ok0 && ((ld0 == railIRNoVal && c0 <= maxOneArm) || (ld0 != railIRNoVal && c0 <= 4)) {
							thenID, mergeID, condTrueIsThen = s0, s1, true
							specLoadID, specSafeAddr, specLoadInTrue = ld0, sa0, true
						}
					}
				} else if b1.term == irTermJump && b1.succ0 == s0 && !deadBlk[s0] {
					m := &f.blocks[s0]
					if !m.isLoopHdr && len(m.preds) >= 2 && hasPredM(m, headID) && hasPredM(m, s1) {
						if ok1, c1, ld1, sa1 := isPureOrSafeLoadArm(s1, s0, true, len(f.nodes)+4 < int(railIRNoVal)); ok1 && ((ld1 == railIRNoVal && c1 <= maxOneArm) || (ld1 != railIRNoVal && c1 <= 4)) {
							thenID, mergeID, condTrueIsThen = s1, s0, false
							specLoadID, specSafeAddr, specLoadInTrue = ld1, sa1, false
						}
					}
				}
			}
			// Case 2b: Conditional store after unconditional load/store of the exact
			// same address & width in head (`old = *p; if (c) *p = v` -> `*p = select(v, old, c)`).
			if mergeID == railIRNoBlock && allowCondStore && len(f.nodes)+2 < railIRMaxNodes {
				matchCondStoreArm := func(armID, mID uint16) (uint16, uint16, bool, bool) {
					if deadBlk[armID] {
						return railIRNoVal, railIRNoVal, false, false
					}
					arm := &f.blocks[armID]
					if arm.isLoopHdr || len(arm.preds) != 1 || arm.preds[0] != headID || hasLivePhi(arm) ||
						arm.term != irTermJump || arm.succ0 != mID {
						return railIRNoVal, railIRNoVal, false, false
					}
					stID := uint16(railIRNoVal)
					pureCost := 0
					for _, nid := range arm.nodes {
						nd := &f.nodes[nid]
						if nd.dead || nd.op.isConst() || nd.op == irNop {
							continue
						}
						if nd.op == irStore {
							if stID != railIRNoVal || nd.arg1 == railIRNoVal || (nd.sub&irMemFlagMask) != 0 {
								return railIRNoVal, railIRNoVal, false, false
							}
							switch nd.sub {
							case irMemI32, irMemI64, irMemF32, irMemF64:
							default:
								return railIRNoVal, railIRNoVal, false, false
							}
							stID = nid
							continue
						}
						if !isPureSpeculable(nd) {
							return railIRNoVal, railIRNoVal, false, false
						}
						pureCost++
						if pureCost > 4 {
							return railIRNoVal, railIRNoVal, false, false
						}
					}
					if stID == railIRNoVal {
						return railIRNoVal, railIRNoVal, false, false
					}
					var sameAddrExpr func(a, b uint16, depth int) bool
					sameAddrExpr = func(a, b uint16, depth int) bool {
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
						case irCopy:
							return sameAddrExpr(na.arg0, nb.arg0, depth-1)
						case irI32Add, irI32Mul, irI32And, irI32Or, irI32Xor:
							return (sameAddrExpr(na.arg0, nb.arg0, depth-1) && sameAddrExpr(na.arg1, nb.arg1, depth-1)) ||
								(sameAddrExpr(na.arg0, nb.arg1, depth-1) && sameAddrExpr(na.arg1, nb.arg0, depth-1))
						case irI32Sub, irI32Shl, irI32ShrU, irI32ShrS:
							return sameAddrExpr(na.arg0, nb.arg0, depth-1) && sameAddrExpr(na.arg1, nb.arg1, depth-1)
						}
						return false
					}
					st := &f.nodes[stID]
					// Skip if-converting conditional stores to indirect/scattered addresses
					// (e.g. DP/graph updates `if (cand < dp[next[i]]) dp[next[i]] = cand`)
					// where the address depends on an in-loop load: those loops cannot be
					// vectorized and unconditional stores trigger store-to-load forwarding
					// stalls whenever indices repeat.
					if head.loopDepth > 0 {
						var addrUsesLoad func(v uint16, depth int) bool
						addrUsesLoad = func(v uint16, depth int) bool {
							if depth <= 0 || v == railIRNoVal || int(v) >= len(f.nodes) {
								return false
							}
							an := &f.nodes[v]
							if an.dead || an.op.isConst() || f.blocks[an.block].loopDepth < head.loopDepth {
								return false
							}
							if an.op == irLoad {
								return true
							}
							if an.op == irPhi {
								return false
							}
							return addrUsesLoad(an.arg0, depth-1) || addrUsesLoad(an.arg1, depth-1)
						}
						if addrUsesLoad(st.arg0, 5) {
							return railIRNoVal, railIRNoVal, false, false
						}
					}
					wantTyp := f.nodes[st.arg1].typ
					stSz := uint32(irMemSizeBytes(st.sub &^ irMemFlagMask))
					unwrapAddr := func(v uint16) (uint16, uint32) {
						if v == railIRNoVal || int(v) >= len(f.nodes) {
							return v, 0
						}
						an := &f.nodes[v]
						if an.dead {
							return v, 0
						}
						if an.op == irI32Add && an.arg0 != railIRNoVal && an.arg1 != railIRNoVal {
							if f.nodes[an.arg1].op == irConstI32 {
								return an.arg0, uint32(f.nodes[an.arg1].imm64)
							}
							if f.nodes[an.arg0].op == irConstI32 {
								return an.arg1, uint32(f.nodes[an.arg0].imm64)
							}
						} else if an.op == irI32Sub && an.arg0 != railIRNoVal && an.arg1 != railIRNoVal && f.nodes[an.arg1].op == irConstI32 {
							return an.arg0, -uint32(f.nodes[an.arg1].imm64)
						}
						return v, 0
					}
					stBase, stAdd := unwrapAddr(st.arg0)
					stCanonOff := stAdd + st.imm32
					isDisjointFromSt := func(hnd *irNode) bool {
						if (hnd.sub & irMemFlagMask) != 0 {
							return false
						}
						hSz := uint32(irMemSizeBytes(hnd.sub &^ irMemFlagMask))
						hBase, hAdd := unwrapAddr(hnd.arg0)
						if hBase == stBase {
							hCanonOff := hAdd + hnd.imm32
							return (stCanonOff-hCanonOff) >= hSz && (hCanonOff-stCanonOff) >= stSz
						}
						return false
					}
					seenAliasingLoad := false
					for hi := len(head.nodes) - 1; hi >= 0; hi-- {
						hnid := head.nodes[hi]
						hnd := &f.nodes[hnid]
						if hnd.dead || hnd.op.isConst() || hnd.op == irNop {
							continue
						}
						if hnd.op == irLoad {
							if hnd.imm32 == st.imm32 && hnd.sub == st.sub && hnd.typ == wantTyp && sameAddrExpr(hnd.arg0, st.arg0, 3) {
								st.arg0 = hnd.arg0
								return stID, hnid, false, true
							}
							if !isDisjointFromSt(hnd) {
								seenAliasingLoad = true
							}
							continue
						}
						if hnd.op == irStore {
							if hnd.imm32 == st.imm32 && hnd.sub == st.sub &&
								hnd.arg1 != railIRNoVal && f.nodes[hnd.arg1].typ == wantTyp && sameAddrExpr(hnd.arg0, st.arg0, 3) {
								st.arg0 = hnd.arg0
								return stID, hnid, seenAliasingLoad, true
							}
							if isDisjointFromSt(hnd) {
								continue
							}
							break
						}
						if !hnd.op.isPure() {
							break
						}
					}
					return railIRNoVal, railIRNoVal, false, false
				}
				isEmptyArm := func(armID, mID uint16) bool {
					if deadBlk[armID] {
						return false
					}
					arm := &f.blocks[armID]
					if arm.isLoopHdr || len(arm.preds) != 1 || arm.preds[0] != headID || hasLivePhi(arm) ||
						arm.term != irTermJump || arm.succ0 != mID {
						return false
					}
					for _, nid := range arm.nodes {
						nd := &f.nodes[nid]
						if !nd.dead && !nd.op.isConst() && nd.op != irNop {
							return false
						}
					}
					return true
				}
				hasPred := func(m *irBlock, p uint16) bool {
					for _, x := range m.preds {
						if x == p {
							return true
						}
					}
					return false
				}
				if b0.term == irTermJump && b1.term == irTermJump && b0.succ0 == b1.succ0 && b0.succ0 != railIRNoBlock {
					mID := b0.succ0
					if mID != headID && mID != s0 && mID != s1 && !deadBlk[mID] {
						m := &f.blocks[mID]
						if !m.isLoopHdr && len(m.preds) == 2 && hasPred(m, s0) && hasPred(m, s1) && !hasLivePhi(m) {
							if stID, oldID, keepOld, okS := matchCondStoreArm(s0, mID); okS && isEmptyArm(s1, mID) {
								thenID, elseID, mergeID, twoArm, condTrueIsThen = s0, s1, mID, true, true
								condStoreID, condStoreOldLoad, condStoreKeepOld = stID, oldID, keepOld
							} else if stID, oldID, keepOld, okS := matchCondStoreArm(s1, mID); okS && isEmptyArm(s0, mID) {
								thenID, elseID, mergeID, twoArm, condTrueIsThen = s1, s0, mID, true, false
								condStoreID, condStoreOldLoad, condStoreKeepOld = stID, oldID, keepOld
							} else {
								matchSingleStoreArm := func(armID uint16) (uint16, bool) {
									if deadBlk[armID] {
										return railIRNoVal, false
									}
									arm := &f.blocks[armID]
									if arm.isLoopHdr || len(arm.preds) != 1 || arm.preds[0] != headID || hasLivePhi(arm) ||
										arm.term != irTermJump || arm.succ0 != mID {
										return railIRNoVal, false
									}
									stID := uint16(railIRNoVal)
									pureCost := 0
									for _, nid := range arm.nodes {
										nd := &f.nodes[nid]
										if nd.dead || nd.op.isConst() || nd.op == irNop {
											continue
										}
										if nd.op == irStore {
											if stID != railIRNoVal || nd.arg1 == railIRNoVal || (nd.sub&irMemFlagMask) != 0 {
												return railIRNoVal, false
											}
											switch nd.sub {
											case irMemI32, irMemI64, irMemF32, irMemF64:
											default:
												return railIRNoVal, false
											}
											stID = nid
											continue
										}
										if !isPureSpeculable(nd) {
											return railIRNoVal, false
										}
										pureCost++
										if pureCost > 4 {
											return railIRNoVal, false
										}
									}
									return stID, stID != railIRNoVal
								}
								if st0, ok0 := matchSingleStoreArm(s0); ok0 {
									if st1, ok1 := matchSingleStoreArm(s1); ok1 {
										n0, n1 := &f.nodes[st0], &f.nodes[st1]
										var sameAddr func(a, b uint16, depth int) bool
										sameAddr = func(a, b uint16, depth int) bool {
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
											case irCopy:
												return sameAddr(na.arg0, nb.arg0, depth-1)
											case irI32Add, irI32Mul, irI32And, irI32Or, irI32Xor:
												return (sameAddr(na.arg0, nb.arg0, depth-1) && sameAddr(na.arg1, nb.arg1, depth-1)) ||
													(sameAddr(na.arg0, nb.arg1, depth-1) && sameAddr(na.arg1, nb.arg0, depth-1))
											case irI32Sub, irI32Shl, irI32ShrU, irI32ShrS:
												return sameAddr(na.arg0, nb.arg0, depth-1) && sameAddr(na.arg1, nb.arg1, depth-1)
											}
											return false
										}
										if n0.sub == n1.sub && n0.imm32 == n1.imm32 &&
											f.nodes[n0.arg1].typ == f.nodes[n1.arg1].typ &&
											sameAddr(n0.arg0, n1.arg0, 4) {
											thenID, elseID, mergeID, twoArm, condTrueIsThen = s0, s1, mID, true, true
											condStoreID, condStoreOldLoad = st0, st1
										}
									}
								}
							}
						}
					}
				}
				if mergeID == railIRNoBlock {
					if b0.term == irTermJump && b0.succ0 == s1 && !deadBlk[s1] {
						m := &f.blocks[s1]
						if !m.isLoopHdr && len(m.preds) == 2 && hasPred(m, headID) && hasPred(m, s0) && !hasLivePhi(m) {
							if stID, oldID, keepOld, okS := matchCondStoreArm(s0, s1); okS {
								thenID, mergeID, condTrueIsThen = s0, s1, true
								condStoreID, condStoreOldLoad, condStoreKeepOld = stID, oldID, keepOld
							}
						}
					} else if b1.term == irTermJump && b1.succ0 == s0 && !deadBlk[s0] {
						m := &f.blocks[s0]
						if !m.isLoopHdr && len(m.preds) == 2 && hasPred(m, headID) && hasPred(m, s1) && !hasLivePhi(m) {
							if stID, oldID, keepOld, okS := matchCondStoreArm(s1, s0); okS {
								thenID, mergeID, condTrueIsThen = s1, s0, false
								condStoreID, condStoreOldLoad, condStoreKeepOld = stID, oldID, keepOld
							}
						}
					}
				}
			}
			// Case 3: Semi-diamond (head -> jumpArm -> M, head -> branchArm -> (Exit | M)).
			if mergeID == railIRNoBlock && len(f.nodes)+4 < int(railIRNoVal) &&
				f.tryIfConvertSemiDiamond(headID, s0, s1, deadBlk, hasLivePhi, isPureSpeculable, isPureArm) {
				changed = true
				anyChanged = true
				continue
			}
			if mergeID == railIRNoBlock {
				continue
			}
			mBlk := &f.blocks[mergeID]
			multiPred := len(mBlk.preds) > 2
			livePhis := 0
			okPhis := true
			for _, pnid := range mBlk.phis {
				if f.nodes[pnid].dead {
					continue
				}
				livePhis++
				if livePhis > 4 {
					okPhis = false
					break
				}
				p := &f.phis[f.nodes[pnid].arg0]
				if int(p.inCount) != len(mBlk.preds) {
					okPhis = false
					break
				}
			}
			if !okPhis || (multiPred && len(f.nodes)+livePhis+4 >= railIRMaxNodes) {
				continue
			}

			if !multiPred {
				succHasHead := func(s uint16) bool {
					if s == railIRNoBlock {
						return false
					}
					for _, p := range f.blocks[s].preds {
						if p == headID {
							return true
						}
					}
					return false
				}
				badSucc := false
				switch mBlk.term {
				case irTermJump:
					badSucc = succHasHead(mBlk.succ0)
				case irTermBranch:
					badSucc = succHasHead(mBlk.succ0) || succHasHead(mBlk.succ1)
				case irTermBrTable:
					if succHasHead(mBlk.succ0) {
						badSucc = true
					}
					for k := uint32(0); k < mBlk.tableCount && !badSucc; k++ {
						if succHasHead(f.tableTargets[mBlk.tableStart+k]) {
							badSucc = true
						}
					}
				}
				if badSucc {
					continue
				}
			}

			// 1. Move pure (or safe-address speculated load) arm nodes into headBlk.
			condID := head.termCond
			moveArmNodes := func(armID uint16) {
				for _, nid := range f.blocks[armID].nodes {
					if f.nodes[nid].dead {
						continue
					}
					if nid == dualLoad0 || nid == dualLoad1 {
						continue
					}
					if nid == specLoadID {
						origAddr := f.nodes[nid].arg0
						arg0, arg1 := origAddr, specSafeAddr
						if !specLoadInTrue {
							arg0, arg1 = specSafeAddr, origAddr
						}
						selAddr := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irSelect, typ: mtI32,
							arg0: arg0, arg1: arg1, arg2: condID, block: headID,
						})
						head.nodes = append(head.nodes, selAddr)
						f.nodes[nid].arg0 = selAddr
					}
					f.nodes[nid].block = headID
					head.nodes = append(head.nodes, nid)
				}
				f.blocks[armID].nodes = f.blocks[armID].nodes[:0]
			}
			moveArmNodes(thenID)
			if twoArm {
				moveArmNodes(elseID)
			}
			if dualLoad0 != railIRNoVal && dualLoad1 != railIRNoVal {
				selAddr := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irSelect, typ: mtI32,
					arg0: f.nodes[dualLoad0].arg0, arg1: f.nodes[dualLoad1].arg0, arg2: condID,
					block: headID, physReg: regNone, homeSlot: railIRNoSlot,
				})
				head.nodes = append(head.nodes, selAddr)
				f.nodes[dualLoad0].arg0 = selAddr
				f.nodes[dualLoad0].block = headID
				head.nodes = append(head.nodes, dualLoad0)
				f.nodes[dualLoad1].dead = true
				for _, pnid := range mBlk.phis {
					if f.nodes[pnid].dead {
						continue
					}
					p := &f.phis[f.nodes[pnid].arg0]
					for k := uint16(0); k < p.inCount; k++ {
						inp := &f.phiInputs[p.inStart+uint32(k)]
						if inp.val == dualLoad1 {
							inp.val = dualLoad0
						}
					}
				}
			}
			if condStoreID != railIRNoVal {
				st := &f.nodes[condStoreID]
				oldVal := condStoreOldLoad
				if f.nodes[condStoreOldLoad].op == irStore {
					oldVal = f.nodes[condStoreOldLoad].arg1
					if !condStoreKeepOld {
						f.nodes[condStoreOldLoad].dead = true
					}
				}
				newVal := st.arg1
				a0, a1 := newVal, oldVal
				if !condTrueIsThen {
					a0, a1 = oldVal, newVal
				}
				selID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irSelect, typ: f.nodes[newVal].typ,
					arg0: a0, arg1: a1, arg2: condID, block: headID,
					physReg: regNone, homeSlot: railIRNoSlot,
				})
				f.nodes[condStoreID].arg1 = selID
				// Remove condStoreID from its earlier position and append selID + condStoreID
				// at the end of head.nodes so both arms' pure value computations dominate selID.
				for hi := len(head.nodes) - 1; hi >= 0; hi-- {
					if head.nodes[hi] == condStoreID {
						copy(head.nodes[hi:], head.nodes[hi+1:])
						head.nodes = head.nodes[:len(head.nodes)-1]
						break
					}
				}
				head.nodes = append(head.nodes, selID, condStoreID)
			}

			// 2. Rewrite each live Phi in mergeBlk in-place into irSelect (or collapse 2 inputs for multiPred).
			truePred, falsePred := thenID, elseID
			if !twoArm {
				if condTrueIsThen {
					truePred, falsePred = thenID, headID
				} else {
					truePred, falsePred = headID, thenID
				}
			}
			if multiPred {
				for _, pnid := range mBlk.phis {
					pnd := &f.nodes[pnid]
					if pnd.dead {
						continue
					}
					p := &f.phis[pnd.arg0]
					var vTrue, vFalse uint16 = railIRNoVal, railIRNoVal
					for k := uint16(0); k < p.inCount; k++ {
						inp := f.phiInputs[p.inStart+uint32(k)]
						if inp.pred == truePred {
							vTrue = inp.val
						} else if inp.pred == falsePred {
							vFalse = inp.val
						}
					}
					selID := vTrue
					if vTrue != vFalse {
						selID = uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op:       irSelect,
							typ:      pnd.typ,
							arg0:     vTrue,
							arg1:     vFalse,
							arg2:     condID,
							block:    headID,
							physReg:  regNone,
							homeSlot: railIRNoSlot,
						})
						head.nodes = append(head.nodes, selID)
					}
					w := uint16(0)
					for k := uint16(0); k < p.inCount; k++ {
						inp := f.phiInputs[p.inStart+uint32(k)]
						if inp.pred == truePred || inp.pred == falsePred {
							continue
						}
						f.phiInputs[p.inStart+uint32(w)] = inp
						w++
					}
					f.phiInputs[p.inStart+uint32(w)] = irPhiInput{pred: headID, val: selID}
					p.inCount = w + 1
				}
				newPreds := mBlk.preds[:0]
				for _, p := range mBlk.preds {
					if p != truePred && p != falsePred {
						newPreds = append(newPreds, p)
					}
				}
				mBlk.preds = append(newPreds, headID)
				if mBlk.isLoopHdr && (mBlk.loopEndBlk == thenID || mBlk.loopEndBlk == elseID) {
					mBlk.loopEndBlk = headID
				}
				head.term = irTermJump
				head.termCond = railIRNoVal
				head.succ0 = mergeID
				head.succ1 = railIRNoBlock
				deadBlk[thenID] = true
				f.blocks[thenID].preds = f.blocks[thenID].preds[:0]
				f.blocks[thenID].term = irTermNone
				if twoArm {
					deadBlk[elseID] = true
					f.blocks[elseID].preds = f.blocks[elseID].preds[:0]
					f.blocks[elseID].term = irTermNone
				}
				changed = true
				anyChanged = true
				continue
			}
			for _, pnid := range mBlk.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead {
					continue
				}
				p := &f.phis[pnd.arg0]
				var vTrue, vFalse uint16 = railIRNoVal, railIRNoVal
				for k := uint16(0); k < p.inCount; k++ {
					inp := f.phiInputs[p.inStart+uint32(k)]
					if inp.pred == truePred {
						vTrue = inp.val
					} else if inp.pred == falsePred {
						vFalse = inp.val
					}
				}
				p.inCount = 0
				if vTrue == vFalse {
					pnd.op = irCopy
					pnd.arg0 = vTrue
					pnd.arg1 = railIRNoVal
					pnd.arg2 = railIRNoVal
				} else {
					// On the false arm of condID, condID is guaranteed 0; normalize
					// select(vTrue, condID, condID) -> select(vTrue, 0, condID) so
					// terminator branch fusion can lower it to CMP + CCMP.
					if vFalse == condID && pnd.typ == mtI32 && len(f.nodes)+1 < int(railIRNoVal) {
						zID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: 0, remat: true,
							arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, block: headID,
						})
						vFalse = zID
						pnd = &f.nodes[pnid]
					}
					pnd.op = irSelect
					pnd.arg0 = vTrue
					pnd.arg1 = vFalse
					pnd.arg2 = condID
				}
				pnd.block = headID
				head.nodes = append(head.nodes, pnid)
			}
			mBlk.phis = mBlk.phis[:0]

			// 3. Append mergeBlk's body and adopt its terminator.
			for _, nid := range mBlk.nodes {
				if !f.nodes[nid].dead {
					f.nodes[nid].block = headID
					head.nodes = append(head.nodes, nid)
				}
			}
			mBlk.nodes = mBlk.nodes[:0]
			head.term = mBlk.term
			head.termCond = mBlk.termCond
			head.succ0 = mBlk.succ0
			head.succ1 = mBlk.succ1
			head.tableStart = mBlk.tableStart
			head.tableCount = mBlk.tableCount

			// 4. Retarget successor pred & Phi references from mergeID -> headID.
			retargetSucc := func(s uint16) {
				if s == railIRNoBlock {
					return
				}
				sb := &f.blocks[s]
				for i, p := range sb.preds {
					if p == mergeID {
						sb.preds[i] = headID
					}
				}
				for _, pnid := range sb.phis {
					if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
						continue
					}
					p := &f.phis[f.nodes[pnid].arg0]
					for k := uint16(0); k < p.inCount; k++ {
						if f.phiInputs[p.inStart+uint32(k)].pred == mergeID {
							f.phiInputs[p.inStart+uint32(k)].pred = headID
						}
					}
				}
			}
			switch head.term {
			case irTermJump:
				retargetSucc(head.succ0)
			case irTermBranch:
				retargetSucc(head.succ0)
				if head.succ1 != head.succ0 {
					retargetSucc(head.succ1)
				}
			case irTermBrTable:
				retargetSucc(head.succ0)
				for k := uint32(0); k < head.tableCount; k++ {
					retargetSucc(f.tableTargets[head.tableStart+k])
				}
			}
			for bi := range f.blocks {
				le := f.blocks[bi].loopEndBlk
				if le == mergeID || le == thenID || (twoArm && le == elseID) {
					f.blocks[bi].loopEndBlk = headID
				}
			}

			deadBlk[thenID] = true
			if twoArm {
				deadBlk[elseID] = true
			}
			deadBlk[mergeID] = true
			changed = true
		}
		if !changed {
			break
		}
		anyChanged = true
		f.computeRPO()
	}
	return anyChanged
}

// sinkBitmaskSelectChains guards chains of >= 3 expensive bitmask-controlled
// pure irSelect updates (`h = select(f_i(h), h, mask & bit_i)`) behind a single
// `if (mask & unionMask) != 0` branch so the common zero-mask fast path skips
// the entire speculative multiply/hash chain.
func (f *irFunc) sinkBitmaskSelectChains() bool {
	if len(f.blocks)+2 >= railIRMaxBlocks || len(f.nodes)+8 >= railIRMaxNodes {
		return false
	}
	hasCandidate := false
	for _, bid := range f.rpo {
		nSel := 0
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if !nd.dead && nd.op == irSelect && nd.typ == mtI32 {
				nSel++
				if nSel >= 3 {
					hasCandidate = true
					break
				}
			}
		}
		if hasCandidate {
			break
		}
	}
	if !hasCandidate {
		return false
	}

	nNodes := len(f.nodes)
	tmpMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(tmpMark)
	useCount := irArenaMake[uint16](f.tmpArena, nNodes)
	addUse := func(v uint16) {
		if v != railIRNoVal && int(v) < nNodes {
			useCount[v]++
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, pnid := range b.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead {
				continue
			}
			p := &f.phis[pnd.arg0]
			for k := uint16(0); k < p.inCount; k++ {
				addUse(f.phiInputs[p.inStart+uint32(k)].val)
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					addUse(f.extraArgs[nd.arg0+k])
				}
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
				addUse(nd.arg0)
				addUse(nd.arg1)
				addUse(nd.arg2)
			case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
			case irLoad:
				addUse(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					addUse(nd.arg2)
				}
			case irStore:
				addUse(nd.arg0)
				addUse(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					addUse(nd.arg2)
				}
			default:
				addUse(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irI32Eqz && nd.op != irI64Eqz && nd.op != irGlobalSet && nd.op != irSpillGap {
					addUse(nd.arg1)
				}
			}
		}
		switch b.term {
		case irTermBranch, irTermBrTable, irTermReturn:
			addUse(b.termCond)
		}
	}

	matchBitMask := func(condID uint16) (maskVal uint16, bit uint32, ok bool) {
		if condID == railIRNoVal || int(condID) >= nNodes {
			return 0, 0, false
		}
		cn := &f.nodes[condID]
		if cn.op == irI32Ne {
			if cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op == irConstI32 && f.nodes[cn.arg1].imm64 == 0 {
				condID = cn.arg0
			} else if cn.arg0 != railIRNoVal && f.nodes[cn.arg0].op == irConstI32 && f.nodes[cn.arg0].imm64 == 0 {
				condID = cn.arg1
			} else {
				return 0, 0, false
			}
			if condID == railIRNoVal || int(condID) >= nNodes {
				return 0, 0, false
			}
			cn = &f.nodes[condID]
		}
		if cn.op != irI32And {
			return 0, 0, false
		}
		if cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op == irConstI32 && cn.arg0 != railIRNoVal && !f.nodes[cn.arg0].op.isConst() {
			b := uint32(f.nodes[cn.arg1].imm64)
			return cn.arg0, b, b != 0
		}
		if cn.arg0 != railIRNoVal && f.nodes[cn.arg0].op == irConstI32 && cn.arg1 != railIRNoVal && !f.nodes[cn.arg1].op.isConst() {
			b := uint32(f.nodes[cn.arg0].imm64)
			return cn.arg1, b, b != 0
		}
		return 0, 0, false
	}

	isPureChainOp := func(op irOp) bool {
		if !op.isPure() || op.isConst() {
			return false
		}
		switch op {
		case irParam, irPhi, irNop, irHostBase, irHostConstBase, irCopy:
			return false
		}
		return true
	}

	changed := false
	origRPO := irArenaMakeNoZero[uint16](f.tmpArena, len(f.rpo))
	copy(origRPO, f.rpo)
	for _, bid := range origRPO {
		if len(f.blocks)+2 >= railIRMaxBlocks || len(f.nodes)+8 >= railIRMaxNodes {
			break
		}
		b := &f.blocks[bid]
		type selLink struct {
			nid     uint16
			nodeIdx int
			maskVal uint16
			bit     uint32
			cost    int
		}
		// Compute local speculative cost of a single select's true-arm pure tree.
		armPureCost := func(trueID, falseID uint16) int {
			if trueID == falseID || trueID == railIRNoVal || int(trueID) >= nNodes {
				return 0
			}
			seen := make(map[uint16]struct{}, 8)
			cost := 0
			var walk func(v uint16, depth int)
			walk = func(v uint16, depth int) {
				if depth > 12 || v == falseID || v == railIRNoVal || int(v) >= nNodes {
					return
				}
				if _, ok := seen[v]; ok {
					return
				}
				nd := &f.nodes[v]
				if nd.dead || nd.block != bid || !isPureChainOp(nd.op) || nd.op == irSelect {
					return
				}
				seen[v] = struct{}{}
				if nd.op == irI32Mul || nd.op == irI64Mul {
					cost += 4
				} else {
					cost += 1
				}
				walk(nd.arg0, depth+1)
				if nd.arg1 != railIRNoVal && nd.op != irI32Eqz && nd.op != irI64Eqz {
					walk(nd.arg1, depth+1)
				}
			}
			walk(trueID, 0)
			return cost
		}

		// Find longest qualifying chain of >= 3 expensive selects on the same maskVal.
		var bestChain []selLink
		var bestUnion uint32
		var bestCost int
		var curChain []selLink
		var curMask uint16 = railIRNoVal
		var curUnion uint32
		curCost := 0
		flushChain := func() {
			if len(curChain) >= 3 && curCost >= 20 && bits.OnesCount32(curUnion) >= 4 && curCost > bestCost {
				bestChain = append(bestChain[:0], curChain...)
				bestUnion = curUnion
				bestCost = curCost
			}
			curChain = curChain[:0]
			curMask = railIRNoVal
			curUnion = 0
			curCost = 0
		}
		for ni, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irSelect || nd.typ != mtI32 {
				continue
			}
			mv, bit, ok := matchBitMask(nd.arg2)
			if !ok {
				flushChain()
				continue
			}
			c := armPureCost(nd.arg0, nd.arg1)
			if c < 6 {
				flushChain()
				continue
			}
			if len(curChain) > 0 && mv == curMask && nd.arg1 == curChain[len(curChain)-1].nid {
				curChain = append(curChain, selLink{nid: nid, nodeIdx: ni, maskVal: mv, bit: bit, cost: c})
				curUnion |= bit
				curCost += c
			} else {
				flushChain()
				curChain = append(curChain, selLink{nid: nid, nodeIdx: ni, maskVal: mv, bit: bit, cost: c})
				curMask = mv
				curUnion = bit
				curCost = c
			}
		}
		flushChain()
		if len(bestChain) < 3 {
			continue
		}

		initVal := f.nodes[bestChain[0].nid].arg1
		lastSel := bestChain[len(bestChain)-1].nid
		lastIdx := bestChain[len(bestChain)-1].nodeIdx
		maskVal := bestChain[0].maskVal
		if maskVal == initVal {
			continue
		}

		// Collect the exact closed pure slice inside bid belonging strictly to bestChain.
		inSlice := make(map[uint16]bool, len(bestChain)*6)
		var collect func(v uint16) bool
		collect = func(v uint16) bool {
			if v == railIRNoVal || int(v) >= nNodes || v == initVal || v == maskVal {
				return true
			}
			if inSlice[v] {
				return true
			}
			nd := &f.nodes[v]
			if nd.dead || nd.block != bid || nd.op.isConst() {
				return true
			}
			if !isPureChainOp(nd.op) || (nd.op != irSelect && useCount[v] != 1) {
				return true
			}
			inSlice[v] = true
			if !collect(nd.arg0) {
				return false
			}
			if nd.op == irSelect {
				if !collect(nd.arg1) || !collect(nd.arg2) {
					return false
				}
			} else if nd.arg1 != railIRNoVal && nd.op != irI32Eqz && nd.op != irI64Eqz {
				if !collect(nd.arg1) {
					return false
				}
			}
			return true
		}
		sliceOK := true
		for _, lk := range bestChain {
			inSlice[lk.nid] = true
		}
		for _, lk := range bestChain {
			nd := &f.nodes[lk.nid]
			if !collect(nd.arg0) || !collect(nd.arg2) {
				sliceOK = false
				break
			}
		}
		if !sliceOK || inSlice[initVal] || inSlice[maskVal] {
			continue
		}

		// Verify every node in inSlice (except lastSel) has ZERO uses outside inSlice.
		sliceUses := make(map[uint16]uint16, len(inSlice))
		for v := range inSlice {
			nd := &f.nodes[v]
			if inSlice[nd.arg0] {
				sliceUses[nd.arg0]++
			}
			if nd.op == irSelect {
				if inSlice[nd.arg1] {
					sliceUses[nd.arg1]++
				}
				if inSlice[nd.arg2] {
					sliceUses[nd.arg2]++
				}
			} else if nd.arg1 != railIRNoVal && nd.op != irI32Eqz && nd.op != irI64Eqz {
				if inSlice[nd.arg1] {
					sliceUses[nd.arg1]++
				}
			}
		}
		for v := range inSlice {
			if v == lastSel {
				continue
			}
			if sliceUses[v] != useCount[v] {
				sliceOK = false
				break
			}
		}
		if !sliceOK {
			continue
		}

		// Split bid into: bid (prefix + if (mask & bestUnion)) -> chainBlk (slice) -> mergeBlk (phi + suffix).
		chainID := uint16(len(f.blocks))
		mergeID := chainID + 1
		origTerm := b.term
		origTermCond := b.termCond
		origSucc0 := b.succ0
		origSucc1 := b.succ1
		origTableStart := b.tableStart
		origTableCount := b.tableCount
		origLoopDepth := b.loopDepth

		var headNodes, chainNodes, mergeNodes []uint16
		for ni, nid := range b.nodes {
			if ni <= lastIdx {
				if inSlice[nid] {
					chainNodes = append(chainNodes, nid)
				} else {
					headNodes = append(headNodes, nid)
				}
			} else {
				mergeNodes = append(mergeNodes, nid)
			}
		}

		cMaskID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{op: irConstI32, typ: mtI32, block: bid, imm64: uint64(bestUnion), physReg: regNone, homeSlot: -1, remat: true})
		tstID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{op: irI32And, typ: mtI32, block: bid, arg0: maskVal, arg1: cMaskID, physReg: regNone, homeSlot: -1})
		headNodes = append(headNodes, cMaskID, tstID)

		phiInStart := uint32(len(f.phiInputs))
		f.phiInputs = append(f.phiInputs,
			irPhiInput{pred: bid, val: initVal},
			irPhiInput{pred: chainID, val: lastSel},
		)
		phiIdx := uint16(len(f.phis))
		resPhiID := uint16(len(f.nodes))
		f.phis = append(f.phis, irPhiDesc{
			valID:   resPhiID,
			local:   0xFFFF,
			typ:     mtI32,
			block:   mergeID,
			inStart: phiInStart,
			inCount: 2,
			inCap:   2,
		})
		f.nodes = append(f.nodes, irNode{op: irPhi, typ: mtI32, block: mergeID, arg0: phiIdx, physReg: regNone, homeSlot: -1})

		f.blocks = append(f.blocks,
			irBlock{
				nodes:     chainNodes,
				preds:     []uint16{bid},
				term:      irTermJump,
				succ0:     mergeID,
				succ1:     railIRNoBlock,
				loopDepth: origLoopDepth,
			},
			irBlock{
				phis:       []uint16{resPhiID},
				nodes:      mergeNodes,
				preds:      []uint16{bid, chainID},
				term:       origTerm,
				termCond:   origTermCond,
				succ0:      origSucc0,
				succ1:      origSucc1,
				tableStart: origTableStart,
				tableCount: origTableCount,
				loopDepth:  origLoopDepth,
			},
		)
		// Re-fetch b after append.
		b = &f.blocks[bid]
		b.nodes = headNodes
		b.term = irTermBranch
		b.termCond = tstID
		b.succ0 = chainID
		b.succ1 = mergeID
		b.tableStart = 0
		b.tableCount = 0

		for _, nid := range chainNodes {
			f.nodes[nid].block = chainID
		}
		for _, nid := range mergeNodes {
			f.nodes[nid].block = mergeID
		}

		// Retarget successors' pred & Phi references from bid -> mergeID.
		retarget := func(s uint16) {
			if s == railIRNoBlock {
				return
			}
			sb := &f.blocks[s]
			for i, p := range sb.preds {
				if p == bid {
					sb.preds[i] = mergeID
				}
			}
			for _, pnid := range sb.phis {
				if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					if f.phiInputs[p.inStart+uint32(k)].pred == bid {
						f.phiInputs[p.inStart+uint32(k)].pred = mergeID
					}
				}
			}
		}
		switch origTerm {
		case irTermJump:
			retarget(origSucc0)
		case irTermBranch:
			retarget(origSucc0)
			if origSucc1 != origSucc0 {
				retarget(origSucc1)
			}
		case irTermBrTable:
			retarget(origSucc0)
			for k := uint32(0); k < origTableCount; k++ {
				retarget(f.tableTargets[origTableStart+k])
			}
		}
		for bi := range f.blocks {
			if f.blocks[bi].loopEndBlk == bid {
				f.blocks[bi].loopEndBlk = mergeID
			}
		}

		// Rewrite all uses of lastSel outside chainBlk to resPhiID.
		sub := func(v uint16) uint16 {
			if v == lastSel {
				return resPhiID
			}
			return v
		}
		for bi := range f.blocks {
			if uint16(bi) == chainID {
				continue
			}
			blk := &f.blocks[bi]
			for _, pnid := range blk.phis {
				if pnid == resPhiID || f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					if f.phiInputs[p.inStart+uint32(k)].val == lastSel {
						f.phiInputs[p.inStart+uint32(k)].val = resPhiID
					}
				}
			}
			for _, nid := range blk.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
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
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					nd.arg0 = sub(nd.arg0)
					nd.arg1 = sub(nd.arg1)
					nd.arg2 = sub(nd.arg2)
				case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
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
					if nd.arg1 != railIRNoVal && nd.op != irI32Eqz && nd.op != irI64Eqz && nd.op != irGlobalSet && nd.op != irSpillGap {
						nd.arg1 = sub(nd.arg1)
					}
				}
			}
			switch blk.term {
			case irTermBranch, irTermBrTable, irTermReturn:
				blk.termCond = sub(blk.termCond)
			}
		}
		changed = true
		nNodes = len(f.nodes)
		useCount = append(useCount, 0, 0, 0)
	}
	if changed {
		f.computeRPO()
	}
	return changed
}

// rotateTopTestedLoops converts top-tested `while (cond) { body }` loops into
// bottom-tested `if (cond) { do { body } while (cond); }` loops right before
// runLICM. Reuses hdrID as the dedicated fallthrough preheader (so LICM/spills
// hoisted into hdrID never execute on the 0-trip path, and emitIR threads hdrID
// away with zero cost when empty). Cuts hot-loop branches in half (2 -> 1/iter)
// and turns 2-block `while` loops into 1-block loops for LICM & scalar promotion.
func (f *irFunc) rotateTopTestedLoops(idomValid bool) bool {
	nBlocks := len(f.blocks)
	if nBlocks < 3 || len(f.rpo) < 3 || len(f.nodes) >= railIRMaxNodes-64 {
		return false
	}
	// Fast O(B) pre-check: skip dominator computation entirely if no loop header
	// has the 2-pred conditional-branch shape eligible for rotation.
	hasRotCand := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.isLoopHdr && b.term == irTermBranch && len(b.preds) == 2 &&
			b.succ0 != railIRNoBlock && b.succ1 != railIRNoBlock &&
			b.succ0 != b.succ1 && b.succ0 != bid && b.succ1 != bid {
			hasRotCand = true
			break
		}
	}
	if !hasRotCand {
		return false
	}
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
	if !idomValid || len(f.raIdom) != nBlocks {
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
	}
	idom := f.raIdom
	domIn, domOut := f.buildDomTimes(idom)
	dominates := func(a, b uint16) bool {
		if int(a) >= len(domIn) || int(b) >= len(domIn) {
			return false
		}
		ia := domIn[a]
		return ia != 0 && ia <= domIn[b] && domOut[b] <= domOut[a]
	}

	evalConstCond := func(v uint16) (known bool, val bool) {
		nd := &f.nodes[v]
		switch nd.op {
		case irConstI32:
			return true, uint32(nd.imm64) != 0
		case irI32Eqz:
			if f.nodes[nd.arg0].op == irConstI32 {
				return true, uint32(f.nodes[nd.arg0].imm64) == 0
			}
		case irI64Eqz:
			if f.nodes[nd.arg0].op == irConstI64 {
				return true, f.nodes[nd.arg0].imm64 == 0
			}
		case irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU:
			a, b := &f.nodes[nd.arg0], &f.nodes[nd.arg1]
			if a.op == irConstI32 && b.op == irConstI32 {
				ua, ub := uint32(a.imm64), uint32(b.imm64)
				sa, sb := int32(ua), int32(ub)
				switch nd.op {
				case irI32Eq:
					return true, ua == ub
				case irI32Ne:
					return true, ua != ub
				case irI32LtS:
					return true, sa < sb
				case irI32LtU:
					return true, ua < ub
				case irI32GtS:
					return true, sa > sb
				case irI32GtU:
					return true, ua > ub
				case irI32LeS:
					return true, sa <= sb
				case irI32LeU:
					return true, ua <= ub
				case irI32GeS:
					return true, sa >= sb
				case irI32GeU:
					return true, ua >= ub
				}
			}
		case irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU:
			a, b := &f.nodes[nd.arg0], &f.nodes[nd.arg1]
			if a.op == irConstI64 && b.op == irConstI64 {
				ua, ub := a.imm64, b.imm64
				sa, sb := int64(ua), int64(ub)
				switch nd.op {
				case irI64Eq:
					return true, ua == ub
				case irI64Ne:
					return true, ua != ub
				case irI64LtS:
					return true, sa < sb
				case irI64LtU:
					return true, ua < ub
				case irI64GtS:
					return true, sa > sb
				case irI64GtU:
					return true, ua > ub
				case irI64LeS:
					return true, sa <= sb
				case irI64LeU:
					return true, ua <= ub
				case irI64GeS:
					return true, sa >= sb
				case irI64GeU:
					return true, ua >= ub
				}
			}
		}
		return false, false
	}

	rotTmpMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(rotTmpMark)
	touched := irArenaMake[bool](f.tmpArena, nBlocks+16)[:nBlocks]
	retiredHdr := irArenaMake[bool](f.tmpArena, nBlocks+16)[:nBlocks]
	natEpoch := irArenaMake[uint32](f.tmpArena, nBlocks+16)[:nBlocks]
	var curNat uint32
	natQ := irArenaCap[uint16](f.tmpArena, max(16, nBlocks))

	// Pre-index all uses of nodes/phis defined in candidate loop headers in one O(N) pass
	// so each loop checks only its own header uses instead of rescanning the entire CFG.
	nInitNodes := len(f.nodes)
	isCandHdr := irArenaMake[bool](f.tmpArena, nBlocks)
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.isLoopHdr && b.term == irTermBranch && len(b.preds) == 2 &&
			b.succ0 != railIRNoBlock && b.succ1 != railIRNoBlock &&
			b.succ0 != b.succ1 && b.succ0 != bid && b.succ1 != bid {
			isCandHdr[bid] = true
		}
	}
	type rotUse struct {
		useBlk uint16
		phiBlk uint16 // railIRNoBlock for non-phi use, else block owning the Phi
	}
	type rotExtraUse struct {
		val    uint16
		useBlk uint16
		phiBlk uint16
	}
	useCount := irArenaMake[uint32](f.tmpArena, nInitNodes)
	countCandUse := func(v uint16) {
		if v == railIRNoVal || int(v) >= nInitNodes {
			return
		}
		vn := &f.nodes[v]
		if !vn.dead && !vn.op.isConst() && int(vn.block) < nBlocks && isCandHdr[vn.block] {
			useCount[v]++
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			countCandUse(b.termCond)
		}
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if inp.pred != railIRNoBlock && rpoIdx[inp.pred] >= 0 {
					countCandUse(inp.val)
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
					countCandUse(f.extraArgs[nd.arg0+k])
				}
				if nd.op == irCallIndirect {
					countCandUse(nd.arg2)
				}
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
				countCandUse(nd.arg0)
				countCandUse(nd.arg1)
				countCandUse(nd.arg2)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
			case irLoad:
				countCandUse(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					countCandUse(nd.arg2)
				}
			case irStore:
				countCandUse(nd.arg0)
				countCandUse(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					countCandUse(nd.arg2)
				}
			default:
				countCandUse(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					countCandUse(nd.arg1)
				}
			}
		}
	}
	useOff := irArenaMakeNoZero[uint32](f.tmpArena, nInitNodes+1)
	var totalCandUses uint32
	for i := 0; i < nInitNodes; i++ {
		useOff[i] = totalCandUses
		totalCandUses += useCount[i]
	}
	useOff[nInitNodes] = totalCandUses
	useBuf := irArenaMakeNoZero[rotUse](f.tmpArena, int(totalCandUses))
	useCur := irArenaMakeNoZero[uint32](f.tmpArena, nInitNodes)
	copy(useCur, useOff[:nInitNodes])
	addCandUse := func(v, useBlk, phiBlk uint16) {
		if v == railIRNoVal || int(v) >= nInitNodes {
			return
		}
		vn := &f.nodes[v]
		if !vn.dead && !vn.op.isConst() && int(vn.block) < nBlocks && isCandHdr[vn.block] {
			idx := useCur[v]
			useBuf[idx] = rotUse{useBlk: useBlk, phiBlk: phiBlk}
			useCur[v] = idx + 1
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			addCandUse(b.termCond, bid, railIRNoBlock)
		}
		for _, pnid := range b.phis {
			if f.nodes[pnid].dead {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if inp.pred != railIRNoBlock && rpoIdx[inp.pred] >= 0 {
					addCandUse(inp.val, inp.pred, bid)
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
					addCandUse(f.extraArgs[nd.arg0+k], bid, railIRNoBlock)
				}
				if nd.op == irCallIndirect {
					addCandUse(nd.arg2, bid, railIRNoBlock)
				}
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
				addCandUse(nd.arg0, bid, railIRNoBlock)
				addCandUse(nd.arg1, bid, railIRNoBlock)
				addCandUse(nd.arg2, bid, railIRNoBlock)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
			case irLoad:
				addCandUse(nd.arg0, bid, railIRNoBlock)
				if nd.sub&irMemConstBaseFlag != 0 {
					addCandUse(nd.arg2, bid, railIRNoBlock)
				}
			case irStore:
				addCandUse(nd.arg0, bid, railIRNoBlock)
				addCandUse(nd.arg1, bid, railIRNoBlock)
				if nd.sub&irMemConstBaseFlag != 0 {
					addCandUse(nd.arg2, bid, railIRNoBlock)
				}
			default:
				addCandUse(nd.arg0, bid, railIRNoBlock)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					addCandUse(nd.arg1, bid, railIRNoBlock)
				}
			}
		}
	}
	var extraUses []rotExtraUse
	recordExtraUse := func(v, useBlk, phiBlk uint16) {
		if v == railIRNoVal || int(v) >= nInitNodes {
			return
		}
		vn := &f.nodes[v]
		if !vn.dead && !vn.op.isConst() && int(vn.block) < nBlocks && isCandHdr[vn.block] {
			extraUses = append(extraUses, rotExtraUse{val: v, useBlk: useBlk, phiBlk: phiBlk})
		}
	}
	rewriteBodyEpoch := irArenaMake[uint32](f.tmpArena, nBlocks+16)[:nBlocks]
	rewritePhiEpoch := irArenaMake[uint32](f.tmpArena, nBlocks+16)[:nBlocks]
	var curRewriteEpoch uint32
	rewriteBodyBlks := irArenaCap[uint16](f.tmpArena, 16)
	rewritePhiBlks := irArenaCap[uint16](f.tmpArena, 16)

	anyRotated := false
	for pass := 0; pass < 1; pass++ {
		if pass > 0 {
			nBlocks = len(f.blocks)
			if cap(f.raRPOIdx) < nBlocks {
				f.raRPOIdx = irArenaMakeNoZero[int](f.arena, nBlocks)
			} else {
				f.raRPOIdx = f.raRPOIdx[:nBlocks]
			}
			rpoIdx = f.raRPOIdx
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
			if len(touched) < nBlocks {
				touched = make([]bool, nBlocks)
			} else {
				clear(touched[:nBlocks])
			}
			if len(natEpoch) < nBlocks {
				natEpoch = make([]uint32, nBlocks)
			}
		}
		rotated := false
		skippedTouched := false
		// Walk in reverse RPO so innermost loops rotate before enclosing outer loops!
		for ri := len(f.rpo) - 1; ri >= 0; ri-- {
			hdrID := f.rpo[ri]
			hdr := &f.blocks[hdrID]
			if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 {
				continue
			}
			if touched[hdrID] {
				skippedTouched = true
				continue
			}
			if hdr.succ0 == railIRNoBlock || hdr.succ1 == railIRNoBlock || hdr.succ0 == hdr.succ1 ||
				hdr.succ0 == hdrID || hdr.succ1 == hdrID || hdr.termCond == railIRNoVal {
				continue
			}
			hdrRPO := rpoIdx[hdrID]
			if hdrRPO <= 0 {
				continue
			}
			var preID, latchID uint16 = railIRNoBlock, railIRNoBlock
			for _, p := range hdr.preds {
				pr := rpoIdx[p]
				if pr < 0 {
					continue
				}
				if pr < hdrRPO {
					if preID != railIRNoBlock {
						preID = railIRNoBlock
						break
					}
					preID = p
				} else if pr > hdrRPO {
					if latchID != railIRNoBlock {
						latchID = railIRNoBlock
						break
					}
					latchID = p
				}
			}
			if preID == railIRNoBlock || latchID == railIRNoBlock {
				continue
			}
			if touched[preID] || touched[latchID] {
				skippedTouched = true
				continue
			}
			pre := &f.blocks[preID]
			latch := &f.blocks[latchID]
			preIsJump := pre.term == irTermJump && pre.succ0 == hdrID
			preIsBranch := pre.term == irTermBranch && (pre.succ0 == hdrID || pre.succ1 == hdrID) && pre.succ0 != pre.succ1
			if (!preIsJump && !preIsBranch) || latch.term != irTermJump || latch.succ0 != hdrID {
				continue
			}
			var bodyID, exitID uint16
			var condTrueEntersBody bool
			if dominates(hdr.succ0, latchID) && !dominates(hdr.succ1, latchID) {
				bodyID, exitID, condTrueEntersBody = hdr.succ0, hdr.succ1, true
			} else if dominates(hdr.succ1, latchID) && !dominates(hdr.succ0, latchID) {
				bodyID, exitID, condTrueEntersBody = hdr.succ1, hdr.succ0, false
			} else {
				continue
			}
			if bodyID == hdrID || bodyID == preID || exitID == hdrID || exitID == preID || exitID == latchID {
				continue
			}
			if touched[bodyID] || touched[exitID] {
				skippedTouched = true
				continue
			}
			body := &f.blocks[bodyID]
			exit := &f.blocks[exitID]
			if body.isLoopHdr || len(body.preds) != 1 || body.preds[0] != hdrID || len(body.phis) != 0 {
				continue
			}
			exitHasLivePhi := false
			for _, pnid := range exit.phis {
				if !f.nodes[pnid].dead {
					exitHasLivePhi = true
					break
				}
			}
			exitMultiPred := len(exit.preds) != 1 || exit.preds[0] != hdrID || exitHasLivePhi
			if exitMultiPred {
				hasHdrPred := false
				hasLatchPred := false
				for _, p := range exit.preds {
					if p == hdrID {
						hasHdrPred = true
					}
					if p == latchID {
						hasLatchPred = true
					}
				}
				if !hasHdrPred || hasLatchPred {
					continue
				}
			}

			liveHdrNodes := 0
			okHdr := true
			for _, nid := range hdr.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				liveHdrNodes++
				if liveHdrNodes > 8 {
					okHdr = false
					break
				}
				if !nd.op.isConst() && (!nd.op.isPure() || nd.op == irParam || nd.op == irPhi || nd.op == irNop ||
					nd.op == irHostBase || nd.op == irHostConstBase || nd.op == irCopy) {
					okHdr = false
					break
				}
			}
			if !okHdr || len(f.nodes)+2*liveHdrNodes+len(hdr.phis)+4 >= railIRMaxNodes {
				continue
			}

			type phiPair struct {
				phiID   uint16
				initVal uint16
				nextVal uint16
			}
			phiPairs := make([]phiPair, 0, len(hdr.phis))
			phiIdxOf := make(map[uint16]int, len(hdr.phis))
			okPhis := true
			for _, pnid := range hdr.phis {
				if f.nodes[pnid].dead {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				var initV, nextV uint16 = railIRNoVal, railIRNoVal
				for k := uint16(0); k < p.inCount; k++ {
					inp := f.phiInputs[p.inStart+uint32(k)]
					if inp.pred == preID {
						initV = inp.val
					} else if inp.pred == latchID {
						nextV = inp.val
					}
				}
				if initV == railIRNoVal || nextV == railIRNoVal {
					okPhis = false
					break
				}
				phiIdxOf[pnid] = len(phiPairs)
				phiPairs = append(phiPairs, phiPair{phiID: pnid, initVal: initV, nextVal: nextV})
			}
			if !okPhis {
				continue
			}

			// Reject if any hdr.phi's initVal or nextVal is defined inside hdr.nodes
			// (since hdr.nodes will be retired/deleted).
			hdrNodeSet := make(map[uint16]bool, liveHdrNodes)
			for _, nid := range hdr.nodes {
				if !f.nodes[nid].dead && !f.nodes[nid].op.isConst() {
					hdrNodeSet[nid] = true
				}
			}
			for _, pp := range phiPairs {
				if hdrNodeSet[pp.initVal] || hdrNodeSet[pp.nextVal] {
					okPhis = false
					break
				}
			}
			if !okPhis {
				continue
			}

			// Ensure exitID is not itself a loop header at this depth.
			if exit.loopDepth >= hdr.loopDepth && exit.isLoopHdr {
				continue
			}

			curNat++
			natEpoch[hdrID] = curNat
			natQ = natQ[:0]
			if natEpoch[latchID] != curNat {
				natEpoch[latchID] = curNat
				natQ = append(natQ, latchID)
			}
			for qi := 0; qi < len(natQ); qi++ {
				for _, p := range f.blocks[natQ[qi]].preds {
					if rpoIdx[p] >= 0 && natEpoch[p] != curNat {
						natEpoch[p] = curNat
						natQ = append(natQ, p)
					}
				}
			}
			// Compute actual max-RPO block inside the natural loop for body.loopEndBlk.
			maxNatBlk := latchID
			maxNatRPO := rpoIdx[latchID]
			for _, nb := range natQ {
				if rpoIdx[nb] > maxNatRPO {
					maxNatRPO = rpoIdx[nb]
					maxNatBlk = nb
				}
			}
			// Check only uses of hdr.nodes and hdr.phis via the O(N) CSR index (plus any
			// uses introduced by earlier rotations in this pass).
			var phiNeedsBuf [16]bool
			var phiNeedsExit []bool
			if len(phiPairs) <= len(phiNeedsBuf) {
				phiNeedsExit = phiNeedsBuf[:len(phiPairs)]
			} else {
				phiNeedsExit = make([]bool, len(phiPairs))
			}
			badUse := false
			for _, nid := range hdr.nodes {
				if f.nodes[nid].dead || f.nodes[nid].op.isConst() || int(nid) >= nInitNodes {
					continue
				}
				for ui := useOff[nid]; ui < useOff[nid+1]; ui++ {
					u := useBuf[ui]
					if u.phiBlk == hdrID || (u.phiBlk == railIRNoBlock && u.useBlk == hdrID) {
						continue
					}
					if (u.phiBlk != railIRNoBlock && retiredHdr[u.phiBlk]) || (u.phiBlk == railIRNoBlock && retiredHdr[u.useBlk]) {
						continue
					}
					if u.useBlk != hdrID {
						badUse = true
						break
					}
				}
				if badUse {
					break
				}
			}
			if !badUse {
				for pi, pp := range phiPairs {
					if int(pp.phiID) >= nInitNodes {
						continue
					}
					for ui := useOff[pp.phiID]; ui < useOff[pp.phiID+1]; ui++ {
						u := useBuf[ui]
						if u.phiBlk == hdrID || (u.phiBlk == railIRNoBlock && u.useBlk == hdrID) {
							continue
						}
						if (u.phiBlk != railIRNoBlock && retiredHdr[u.phiBlk]) || (u.phiBlk == railIRNoBlock && retiredHdr[u.useBlk]) {
							continue
						}
						if natEpoch[u.useBlk] != curNat {
							if dominates(exitID, u.useBlk) {
								phiNeedsExit[pi] = true
							} else if !dominates(bodyID, u.useBlk) {
								badUse = true
								break
							}
						}
					}
					if badUse {
						break
					}
				}
			}
			if !badUse && len(extraUses) > 0 {
				for _, eu := range extraUses {
					if eu.phiBlk == hdrID || (eu.phiBlk == railIRNoBlock && eu.useBlk == hdrID) {
						continue
					}
					if hdrNodeSet[eu.val] {
						if eu.useBlk != hdrID {
							badUse = true
							break
						}
					} else if pi, ok := phiIdxOf[eu.val]; ok {
						if int(eu.useBlk) < len(natEpoch) && natEpoch[eu.useBlk] != curNat {
							if int(eu.useBlk) < nBlocks && dominates(exitID, eu.useBlk) {
								phiNeedsExit[pi] = true
							} else if int(eu.useBlk) >= nBlocks || !dominates(bodyID, eu.useBlk) {
								badUse = true
								break
							}
						}
					}
				}
			}
			if exitMultiPred {
				for _, need := range phiNeedsExit {
					if need {
						badUse = true
						break
					}
				}
			}
			if badUse {
				continue
			}

			cloneNodesInto := func(dstBlk uint16, srcNodes []uint16, srcCond uint16, useNext bool) uint16 {
				subMap := make(map[uint16]uint16, len(phiPairs)+liveHdrNodes)
				for _, pp := range phiPairs {
					if useNext {
						subMap[pp.phiID] = pp.nextVal
					} else {
						subMap[pp.phiID] = pp.initVal
					}
				}
				mapV := func(v uint16) uint16 {
					if v == railIRNoVal {
						return v
					}
					if nv, ok := subMap[v]; ok {
						return nv
					}
					return v
				}
				for _, nid := range srcNodes {
					orig := f.nodes[nid]
					if orig.dead || orig.op.isConst() {
						continue
					}
					c := orig
					c.block = dstBlk
					c.physReg = regNone
					c.homeSlot = railIRNoSlot
					if !c.op.isConst() {
						c.arg0 = mapV(c.arg0)
						recordExtraUse(c.arg0, dstBlk, railIRNoBlock)
						if c.arg1 != railIRNoVal && c.op != irI32Eqz && c.op != irI64Eqz {
							c.arg1 = mapV(c.arg1)
							recordExtraUse(c.arg1, dstBlk, railIRNoBlock)
						}
						if c.op == irSelect || c.op == irV128Ternary || c.op == irMemCopy || c.op == irMemFill {
							c.arg2 = mapV(c.arg2)
							recordExtraUse(c.arg2, dstBlk, railIRNoBlock)
						}
					}
					newID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, c)
					f.blocks[dstBlk].nodes = append(f.blocks[dstBlk].nodes, newID)
					subMap[nid] = newID
				}
				resCond := mapV(srcCond)
				recordExtraUse(resCond, dstBlk, railIRNoBlock)
				return resCond
			}

			preNodesBefore := len(f.blocks[preID].nodes)
			nodesBefore := len(f.nodes)
			extraBefore := len(extraUses)
			preCond := cloneNodesInto(preID, hdr.nodes, hdr.termCond, false)
			knownPre, preTaken := evalConstCond(preCond)
			if knownPre && preTaken != condTrueEntersBody {
				// Roll back cloned nodes for 0-trip constant loop.
				f.blocks[preID].nodes = f.blocks[preID].nodes[:preNodesBefore]
				f.nodes = f.nodes[:nodesBefore]
				extraUses = extraUses[:extraBefore]
				continue
			}
			alwaysEnters := knownPre && preTaken == condTrueEntersBody
			guardInHdr := false
			if alwaysEnters {
				f.blocks[preID].nodes = f.blocks[preID].nodes[:preNodesBefore]
				f.nodes = f.nodes[:nodesBefore]
				extraUses = extraUses[:extraBefore]
			} else if exitMultiPred {
				f.blocks[preID].nodes = f.blocks[preID].nodes[:preNodesBefore]
				f.nodes = f.nodes[:nodesBefore]
				extraUses = extraUses[:extraBefore]
				continue
			} else if !preIsJump {
				f.blocks[preID].nodes = f.blocks[preID].nodes[:preNodesBefore]
				f.nodes = f.nodes[:nodesBefore]
				extraUses = extraUses[:extraBefore]
				if len(f.blocks) >= railIRMaxBlocks-4 {
					continue
				}
				guardInHdr = true
			}
			origHdrNodes := hdr.nodes
			origHdrCond := hdr.termCond
			latchCond := cloneNodesInto(latchID, origHdrNodes, origHdrCond, true)

			var prehdrID uint16 = hdrID
			var guardCond uint16 = preCond
			if guardInHdr {
				prehdrID = uint16(len(f.blocks))
				f.blocks = append(f.blocks, irBlock{
					id:         prehdrID,
					loopDepth:  pre.loopDepth,
					loopEndBlk: railIRNoBlock,
					preds:      []uint16{hdrID},
					term:       irTermJump,
					termCond:   railIRNoVal,
					succ0:      bodyID,
					succ1:      railIRNoBlock,
				})
				touched = append(touched, true)
				retiredHdr = append(retiredHdr, false)
				natEpoch = append(natEpoch, 0)
				rewriteBodyEpoch = append(rewriteBodyEpoch, 0)
				rewritePhiEpoch = append(rewritePhiEpoch, 0)
				pre = &f.blocks[preID]
				hdr = &f.blocks[hdrID]
				body = &f.blocks[bodyID]
				latch = &f.blocks[latchID]
				exit = &f.blocks[exitID]
				hdr.nodes = nil
				guardCond = cloneNodesInto(hdrID, origHdrNodes, origHdrCond, false)
			}

			constDstID := preID
			if guardInHdr {
				constDstID = hdrID
			}
			var keepConsts []uint16
			for _, nid := range origHdrNodes {
				if !f.nodes[nid].dead && f.nodes[nid].op.isConst() {
					f.nodes[nid].block = constDstID
					keepConsts = append(keepConsts, nid)
				} else {
					f.nodes[nid].dead = true
				}
			}
			if !guardInHdr {
				hdr.nodes = hdr.nodes[:0]
			}
			if len(keepConsts) > 0 {
				dstB := &f.blocks[constDstID]
				dstB.nodes = append(keepConsts, dstB.nodes...)
			}
			body.phis = hdr.phis
			hdr.phis = nil
			body.isLoopHdr = true
			hdr.isLoopHdr = false
			body.loopEndBlk = maxNatBlk
			hdr.loopEndBlk = railIRNoBlock
			hdr.loopDepth = pre.loopDepth
			if exit.loopDepth >= body.loopDepth {
				exit.loopDepth = pre.loopDepth
			}
			for _, pnid := range body.phis {
				f.nodes[pnid].block = bodyID
				p := &f.phis[f.nodes[pnid].arg0]
				p.block = bodyID
				livePhi := !f.nodes[pnid].dead
				for k := uint16(0); k < p.inCount; k++ {
					inp := &f.phiInputs[p.inStart+uint32(k)]
					if inp.pred == preID {
						inp.pred = prehdrID
					}
					if livePhi {
						useB := inp.pred
						if int(useB) >= nBlocks {
							useB = hdrID
						}
						recordExtraUse(inp.val, useB, bodyID)
					}
				}
			}

			if guardInHdr {
				hdr.term = irTermBranch
				hdr.termCond = guardCond
				if condTrueEntersBody {
					hdr.succ0 = prehdrID
					hdr.succ1 = exitID
				} else {
					hdr.succ0 = exitID
					hdr.succ1 = prehdrID
				}
				hdr.preds = []uint16{preID}
				body.preds = []uint16{prehdrID, latchID}
				exit.preds = []uint16{hdrID, latchID}
			} else {
				hdr.term = irTermJump
				hdr.succ0 = bodyID
				hdr.succ1 = railIRNoBlock
				hdr.termCond = railIRNoVal
				hdr.preds = []uint16{preID}

				body.preds = []uint16{hdrID, latchID}

				if alwaysEnters {
					if preIsJump {
						pre.term = irTermJump
						pre.succ0 = hdrID
						pre.succ1 = railIRNoBlock
						pre.termCond = railIRNoVal
					}
					if exitMultiPred {
						for i, p := range exit.preds {
							if p == hdrID {
								exit.preds[i] = latchID
							}
						}
						for _, pnid := range exit.phis {
							if f.nodes[pnid].dead {
								continue
							}
							ep := &f.phis[f.nodes[pnid].arg0]
							for k := uint16(0); k < ep.inCount; k++ {
								inp := &f.phiInputs[ep.inStart+uint32(k)]
								if inp.pred == hdrID {
									inp.pred = latchID
									if pi, ok := phiIdxOf[inp.val]; ok {
										inp.val = phiPairs[pi].nextVal
									}
									recordExtraUse(inp.val, latchID, exitID)
								}
							}
						}
					} else {
						exit.preds = []uint16{latchID}
					}
				} else {
					pre.term = irTermBranch
					pre.termCond = preCond
					if condTrueEntersBody {
						pre.succ0 = hdrID
						pre.succ1 = exitID
					} else {
						pre.succ0 = exitID
						pre.succ1 = hdrID
					}
					exit.preds = []uint16{preID, latchID}
				}
			}

			latch.term = irTermBranch
			latch.termCond = latchCond
			if condTrueEntersBody {
				latch.succ0 = bodyID
				latch.succ1 = exitID
			} else {
				latch.succ0 = exitID
				latch.succ1 = bodyID
			}

			guardPred := preID
			if guardInHdr {
				guardPred = hdrID
			}
			var exitRemap map[uint16]uint16
			for pi, pp := range phiPairs {
				if !phiNeedsExit[pi] {
					continue
				}
				if exitRemap == nil {
					exitRemap = make(map[uint16]uint16, len(phiPairs))
				}
				if alwaysEnters {
					exitRemap[pp.phiID] = pp.nextVal
					continue
				}
				phiIdx := uint16(len(f.phis))
				inStart := uint32(len(f.phiInputs))
				f.phiInputs = append(f.phiInputs,
					irPhiInput{pred: guardPred, val: pp.initVal},
					irPhiInput{pred: latchID, val: pp.nextVal},
				)
				recordExtraUse(pp.initVal, guardPred, exitID)
				recordExtraUse(pp.nextVal, latchID, exitID)
				exID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op:       irPhi,
					typ:      f.nodes[pp.phiID].typ,
					arg0:     phiIdx,
					arg1:     railIRNoVal,
					arg2:     railIRNoVal,
					block:    exitID,
					physReg:  regNone,
					homeSlot: railIRNoSlot,
					isGCRef:  f.nodes[pp.phiID].isGCRef,
					refKind:  f.nodes[pp.phiID].refKind,
				})
				f.phis = append(f.phis, irPhiDesc{
					valID:   exID,
					block:   exitID,
					inStart: inStart,
					inCount: 2,
				})
				exit.phis = append(exit.phis, exID)
				exitRemap[pp.phiID] = exID
			}
			if len(exitRemap) > 0 {
				subEx := func(v uint16) uint16 {
					if nv, ok := exitRemap[v]; ok {
						return nv
					}
					return v
				}
				curRewriteEpoch++
				rewriteBodyBlks = rewriteBodyBlks[:0]
				rewritePhiBlks = rewritePhiBlks[:0]
				markRewrite := func(useBlk, phiBlk uint16) {
					if !dominates(exitID, useBlk) {
						return
					}
					if phiBlk == railIRNoBlock {
						if int(useBlk) < len(rewriteBodyEpoch) && rewriteBodyEpoch[useBlk] != curRewriteEpoch {
							rewriteBodyEpoch[useBlk] = curRewriteEpoch
							rewriteBodyBlks = append(rewriteBodyBlks, useBlk)
						}
					} else if int(phiBlk) < len(rewritePhiEpoch) && rewritePhiEpoch[phiBlk] != curRewriteEpoch {
						rewritePhiEpoch[phiBlk] = curRewriteEpoch
						rewritePhiBlks = append(rewritePhiBlks, phiBlk)
					}
				}
				for oldV := range exitRemap {
					if int(oldV) < nInitNodes {
						for ui := useOff[oldV]; ui < useOff[oldV+1]; ui++ {
							u := useBuf[ui]
							markRewrite(u.useBlk, u.phiBlk)
						}
					}
				}
				for _, eu := range extraUses {
					if _, ok := exitRemap[eu.val]; ok {
						markRewrite(eu.useBlk, eu.phiBlk)
					}
				}
				for _, bid := range rewriteBodyBlks {
					b := &f.blocks[bid]
					if b.termCond != railIRNoVal {
						nv := subEx(b.termCond)
						if nv != b.termCond {
							b.termCond = nv
							recordExtraUse(nv, bid, railIRNoBlock)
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
								ov := f.extraArgs[nd.arg0+k]
								nv := subEx(ov)
								if nv != ov {
									f.extraArgs[nd.arg0+k] = nv
									recordExtraUse(nv, bid, railIRNoBlock)
								}
							}
							if nd.op == irCallIndirect {
								if nv := subEx(nd.arg2); nv != nd.arg2 {
									nd.arg2 = nv
									recordExtraUse(nv, bid, railIRNoBlock)
								}
							}
						case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
							if nv := subEx(nd.arg0); nv != nd.arg0 {
								nd.arg0 = nv
								recordExtraUse(nv, bid, railIRNoBlock)
							}
							if nv := subEx(nd.arg1); nv != nd.arg1 {
								nd.arg1 = nv
								recordExtraUse(nv, bid, railIRNoBlock)
							}
							if nv := subEx(nd.arg2); nv != nd.arg2 {
								nd.arg2 = nv
								recordExtraUse(nv, bid, railIRNoBlock)
							}
						case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
						case irLoad:
							if nv := subEx(nd.arg0); nv != nd.arg0 {
								nd.arg0 = nv
								recordExtraUse(nv, bid, railIRNoBlock)
							}
							if nd.sub&irMemConstBaseFlag != 0 {
								if nv := subEx(nd.arg2); nv != nd.arg2 {
									nd.arg2 = nv
									recordExtraUse(nv, bid, railIRNoBlock)
								}
							}
						case irStore:
							if nv := subEx(nd.arg0); nv != nd.arg0 {
								nd.arg0 = nv
								recordExtraUse(nv, bid, railIRNoBlock)
							}
							if nv := subEx(nd.arg1); nv != nd.arg1 {
								nd.arg1 = nv
								recordExtraUse(nv, bid, railIRNoBlock)
							}
							if nd.sub&irMemConstBaseFlag != 0 {
								if nv := subEx(nd.arg2); nv != nd.arg2 {
									nd.arg2 = nv
									recordExtraUse(nv, bid, railIRNoBlock)
								}
							}
						default:
							if nv := subEx(nd.arg0); nv != nd.arg0 {
								nd.arg0 = nv
								recordExtraUse(nv, bid, railIRNoBlock)
							}
							if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
								if nv := subEx(nd.arg1); nv != nd.arg1 {
									nd.arg1 = nv
									recordExtraUse(nv, bid, railIRNoBlock)
								}
							}
						}
					}
				}
				for _, bid := range rewritePhiBlks {
					b := &f.blocks[bid]
					for _, pnid := range b.phis {
						if f.nodes[pnid].dead {
							continue
						}
						p := &f.phis[f.nodes[pnid].arg0]
						for k := uint16(0); k < p.inCount; k++ {
							inp := &f.phiInputs[p.inStart+uint32(k)]
							if inp.pred != railIRNoBlock && int(inp.pred) < len(rpoIdx) && rpoIdx[inp.pred] >= 0 && dominates(exitID, inp.pred) {
								if nv := subEx(inp.val); nv != inp.val {
									inp.val = nv
									recordExtraUse(nv, inp.pred, bid)
								}
							}
						}
					}
				}
			}

			touched[preID] = true
			touched[hdrID] = true
			retiredHdr[hdrID] = true
			touched[bodyID] = true
			touched[latchID] = true
			touched[exitID] = true
			rotated = true
		}
		if !rotated {
			break
		}
		anyRotated = true
		f.computeRPO()
		if !skippedTouched {
			break
		}
	}
	return anyRotated
}

// unrollCountedLoops performs exact 2x scalar unrolling on tight single-block
// bottom-tested call-free loops whose constant trip count T is guaranteed even
// (T >= 4 && T%2 == 0). Halves branch/latch overhead and exposes back-to-back
// loads/stores & independent ALU chains with zero epilogue and exact trap/FP order.
func (f *irFunc) unrollCountedLoops() bool {
	nBlocks := len(f.blocks)
	if nBlocks < 2 || len(f.rpo) < 2 || len(f.nodes) >= railIRMaxNodes-128 {
		return false
	}
	unrolledAny := false
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	var outUses irOutUseIndex
	outUsesBuilt := false
	var useBlkEpoch []uint32
	var curUseEp uint32
	candBlks := make([]uint16, 0, 16)
	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 || hdr.termCond == railIRNoVal {
			continue
		}
		var condTrueLoops bool
		if hdr.succ0 == hdrID && hdr.succ1 != hdrID && hdr.succ1 != railIRNoBlock {
			condTrueLoops = true
		} else if hdr.succ1 == hdrID && hdr.succ0 != hdrID && hdr.succ0 != railIRNoBlock {
			condTrueLoops = false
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
		if preID == railIRNoBlock || len(hdr.phis) == 0 {
			continue
		}
		liveHdrPhis := 0
		for _, pnid := range hdr.phis {
			if !f.nodes[pnid].dead {
				liveHdrPhis++
			}
		}
		if liveHdrPhis == 0 || liveHdrPhis > 8 {
			continue
		}

		// Require tight call-free body (<= 24 live non-const nodes).
		liveBody := 0
		okBody := true
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect, irMemGrow, irMemCopy, irMemFill, irUnreachable, irSpillGap, irReloadGap, irParam, irPhi, irGCV6StructAlloc, irGCV6ArrayAlloc:
				okBody = false
			}
			if !okBody {
				break
			}
			if !nd.op.isConst() {
				liveBody++
				if liveBody > 40 {
					okBody = false
					break
				}
			}
		}
		if !okBody || liveBody == 0 || len(f.nodes)+2*len(hdr.nodes)+8 >= railIRMaxNodes {
			continue
		}

		// Collect live header Phis and their (initVal, nextVal) pairs.
		type uPhi struct {
			phiID   uint16
			initVal uint16
			nextVal uint16
		}
		phis := make([]uPhi, 0, len(hdr.phis))
		phiByID := make(map[uint16]int, len(hdr.phis))
		okPhis := true
		for _, pnid := range hdr.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			var initV, nextV uint16 = railIRNoVal, railIRNoVal
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if inp.pred == preID {
					initV = inp.val
				} else if inp.pred == hdrID {
					nextV = inp.val
				}
			}
			if initV == railIRNoVal || nextV == railIRNoVal {
				okPhis = false
				break
			}
			phiByID[pnid] = len(phis)
			phis = append(phis, uPhi{phiID: pnid, initVal: initV, nextVal: nextV})
		}
		if !okPhis || len(phis) == 0 {
			continue
		}

		// Match exact constant trip count on hdr.termCond.
		condNd := &f.nodes[hdr.termCond]
		if condNd.dead || condNd.block != hdrID {
			continue
		}
		var exactTrips int64
		for _, up := range phis {
			initNd := &f.nodes[up.initVal]
			nextNd := &f.nodes[up.nextVal]
			if initNd.op != irConstI32 || nextNd.dead || nextNd.block != hdrID || f.nodes[up.phiID].typ != mtI32 {
				continue
			}
			var step int64
			okStep := false
			if nextNd.op == irI32Add {
				if nextNd.arg0 == up.phiID && f.nodes[nextNd.arg1].op == irConstI32 {
					step, okStep = int64(int32(f.nodes[nextNd.arg1].imm64)), true
				} else if nextNd.arg1 == up.phiID && f.nodes[nextNd.arg0].op == irConstI32 {
					step, okStep = int64(int32(f.nodes[nextNd.arg0].imm64)), true
				}
			} else if nextNd.op == irI32Sub && nextNd.arg0 == up.phiID && f.nodes[nextNd.arg1].op == irConstI32 {
				step, okStep = -int64(int32(f.nodes[nextNd.arg1].imm64)), true
			}
			if !okStep || step == 0 {
				continue
			}
			c0s := int64(int32(initNd.imm64))
			c0u := uint64(uint32(initNd.imm64))

			// Check condNd tests up.nextVal against a constant limit.
			var c1s int64
			var c1u uint64
			var op irOp
			matched := false
			if condNd.op == irI32Eqz && condNd.arg0 == up.nextVal && !condTrueLoops {
				op, c1s, c1u, matched = irI32Ne, 0, 0, true
			} else if condNd.arg0 == up.nextVal && condNd.arg1 != railIRNoVal && f.nodes[condNd.arg1].op == irConstI32 {
				c1s = int64(int32(f.nodes[condNd.arg1].imm64))
				c1u = uint64(uint32(f.nodes[condNd.arg1].imm64))
				op = condNd.op
				if !condTrueLoops {
					op = invertIntCmpOp(op)
				}
				matched = op != irNop
			}
			if !matched {
				continue
			}
			var trips int64
			switch op {
			case irI32LtS:
				if step > 0 && c0s < c1s {
					t := (c1s - c0s + step - 1) / step
					if t >= 2 && c0s+t*step <= 0x7FFFFFFF {
						trips = t
					}
				}
			case irI32LeS:
				if step > 0 && c0s <= c1s && c1s < 0x7FFFFFFF {
					t := (c1s + 1 - c0s + step - 1) / step
					if t >= 2 && c0s+t*step <= 0x7FFFFFFF {
						trips = t
					}
				}
			case irI32LtU:
				if step > 0 && c0u < c1u {
					tu := (c1u - c0u + uint64(step) - 1) / uint64(step)
					if tu >= 2 && c0u+tu*uint64(step) <= 0xFFFFFFFF {
						trips = int64(tu)
					}
				}
			case irI32GtS:
				if step < 0 && c0s > c1s {
					st := -step
					t := (c0s - c1s + st - 1) / st
					if t >= 2 && c0s-t*st >= -0x80000000 {
						trips = t
					}
				}
			case irI32Ne:
				if step > 0 && c1s > c0s && (c1s-c0s)%step == 0 {
					t := (c1s - c0s) / step
					if t >= 2 {
						trips = t
					}
				} else if step < 0 && c0s > c1s && (c0s-c1s)%(-step) == 0 {
					t := (c0s - c1s) / (-step)
					if t >= 2 {
						trips = t
					}
				}
			}
			if trips >= 2 {
				exactTrips = trips
				break
			}
		}
		fullUnroll := exactTrips >= 2 && exactTrips <= 12 && int64(liveBody)*exactTrips <= 320 &&
			len(f.nodes)+int(exactTrips)*len(hdr.nodes)+32 < railIRMaxNodes
		if !fullUnroll && !(liveBody <= 24 && exactTrips >= 4 && exactTrips%2 == 0) {
			continue
		}
		if f.isNeonArrayVectorizable(hdrID) || f.isNeonConstFillLoop(hdrID) || f.isNeonMapLoop(hdrID) || f.isNeonIndexedCopyLoop(hdrID) || f.isNeonReduceDAGLoop(hdrID) || f.isNeonF64x2DotLoop(hdrID) {
			continue
		}

		origNodes := make([]uint16, len(hdr.nodes))
		copy(origNodes, hdr.nodes)
		var cloneMap map[uint16]uint16
		if fullUnroll {
			origSnap := make([]irNode, len(origNodes))
			for i, nid := range origNodes {
				origSnap[i] = f.nodes[nid]
			}
			rewriteNodeArgs := func(nd *irNode, mv func(uint16) uint16) {
				switch nd.op {
				case irSelect, irV128Ternary, irMemCopy, irMemFill:
					nd.arg0 = mv(nd.arg0)
					nd.arg1 = mv(nd.arg1)
					nd.arg2 = mv(nd.arg2)
				case irGlobalGet, irMemSize, irHostConstBase, irConstV128, irGCV6TypeHeader, irGCV6RefFunc, irGCV6StructAlloc:
				case irLoad:
					nd.arg0 = mv(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = mv(nd.arg2)
					}
				case irStore:
					nd.arg0 = mv(nd.arg0)
					nd.arg1 = mv(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = mv(nd.arg2)
					}
				default:
					nd.arg0 = mv(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irI32Eqz && nd.op != irI64Eqz {
						nd.arg1 = mv(nd.arg1)
					}
				}
			}
			curMap := make(map[uint16]uint16, len(phis)+len(origNodes))
			for _, up := range phis {
				curMap[up.phiID] = up.initVal
			}
			mapCur := func(v uint16) uint16 {
				if nv, ok := curMap[v]; ok {
					return nv
				}
				return v
			}
			for _, nid := range origNodes {
				nd := &f.nodes[nid]
				if !nd.dead && !nd.op.isConst() {
					rewriteNodeArgs(nd, mapCur)
				}
				curMap[nid] = nid
			}
			for iter := int64(1); iter < exactTrips; iter++ {
				nextMap := make(map[uint16]uint16, len(phis)+len(origNodes))
				for _, up := range phis {
					nextMap[up.phiID] = mapCur(up.nextVal)
				}
				mapNext := func(v uint16) uint16 {
					if nv, ok := nextMap[v]; ok {
						return nv
					}
					return v
				}
				for i, nid := range origNodes {
					orig := origSnap[i]
					if orig.dead {
						continue
					}
					if orig.op.isConst() {
						nextMap[nid] = nid
						continue
					}
					c := orig
					c.physReg = regNone
					c.homeSlot = railIRNoSlot
					rewriteNodeArgs(&c, mapNext)
					newID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, c)
					hdr.nodes = append(hdr.nodes, newID)
					nextMap[nid] = newID
				}
				curMap = nextMap
			}
			cloneMap = curMap
			exitID := hdr.succ1
			if !condTrueLoops {
				exitID = hdr.succ0
			}
			for _, up := range phis {
				f.nodes[up.phiID].dead = true
			}
			hdr.phis = hdr.phis[:0]
			hdr.isLoopHdr = false
			hdr.term = irTermJump
			hdr.succ0 = exitID
			hdr.succ1 = railIRNoBlock
			hdr.termCond = railIRNoVal
			newPreds := hdr.preds[:0]
			for _, p := range hdr.preds {
				if p != hdrID {
					newPreds = append(newPreds, p)
				}
			}
			hdr.preds = newPreds
		} else {
			// Clone hdr.nodes once for iteration 1, mapping each header Phi -> its iter-0 nextVal.
			cloneMap = make(map[uint16]uint16, len(phis)+len(origNodes))
		for _, up := range phis {
			cloneMap[up.phiID] = up.nextVal
		}
		mapV := func(v uint16) uint16 {
			if v == railIRNoVal {
				return v
			}
			if nv, ok := cloneMap[v]; ok {
				return nv
			}
			return v
		}
		for _, nid := range origNodes {
			orig := f.nodes[nid]
			if orig.dead {
				continue
			}
			if orig.op.isConst() {
				cloneMap[nid] = nid
				continue
			}
			c := orig
			c.physReg = regNone
			c.homeSlot = railIRNoSlot
			switch c.op {
			case irSelect, irV128Ternary, irMemCopy, irMemFill:
				c.arg0 = mapV(c.arg0)
				c.arg1 = mapV(c.arg1)
				c.arg2 = mapV(c.arg2)
			case irGlobalGet, irMemSize, irHostConstBase, irConstV128:
			case irLoad:
				c.arg0 = mapV(c.arg0)
				if c.sub&irMemConstBaseFlag != 0 {
					c.arg2 = mapV(c.arg2)
				}
			case irStore:
				c.arg0 = mapV(c.arg0)
				c.arg1 = mapV(c.arg1)
				if c.sub&irMemConstBaseFlag != 0 {
					c.arg2 = mapV(c.arg2)
				}
			default:
				c.arg0 = mapV(c.arg0)
				if c.arg1 != railIRNoVal && c.op != irCopy && c.op != irHostBase && c.op != irGlobalSet && c.op != irI32Eqz && c.op != irI64Eqz {
					c.arg1 = mapV(c.arg1)
				}
				// Fold chained constant IV updates: (x + C1) + C2 -> x + (C1 + C2)
				// so iter-0's dead IV increment is eliminated by runDCE!
				if c.op == irI32Add && f.nodes[c.arg1].op == irConstI32 && f.nodes[c.arg0].op == irI32Add && f.nodes[f.nodes[c.arg0].arg1].op == irConstI32 {
					sum := uint32(f.nodes[f.nodes[c.arg0].arg1].imm64) + uint32(f.nodes[c.arg1].imm64)
					cNew := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irConstI32, typ: mtI32, imm64: uint64(sum), block: hdrID,
						physReg: regNone, homeSlot: railIRNoSlot, remat: true,
					})
					hdr.nodes = append(hdr.nodes, cNew)
					c.arg0 = f.nodes[c.arg0].arg0
					c.arg1 = cNew
				} else if c.op == irI64Add && f.nodes[c.arg1].op == irConstI64 && f.nodes[c.arg0].op == irI64Add && f.nodes[f.nodes[c.arg0].arg1].op == irConstI64 {
					sum := f.nodes[f.nodes[c.arg0].arg1].imm64 + f.nodes[c.arg1].imm64
					cNew := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irConstI64, typ: mtI64, imm64: sum, block: hdrID,
						physReg: regNone, homeSlot: railIRNoSlot, remat: true,
					})
					hdr.nodes = append(hdr.nodes, cNew)
					c.arg0 = f.nodes[c.arg0].arg0
					c.arg1 = cNew
				}
			}
			// Fold 64-bit host-pointer offset adds directly into iter-1 loads/stores:
			// load([p + C1] + off) -> load([p] + (off + C1)) so iter-0 & iter-1 pair into LDP/STP!
			if (c.op == irLoad || c.op == irStore) && c.sub&irMemHostBaseFlag != 0 && c.arg0 != railIRNoVal {
				aNd := &f.nodes[c.arg0]
				if aNd.op == irI64Add && aNd.arg1 != railIRNoVal && f.nodes[aNd.arg1].op == irConstI64 {
					addC := int64(f.nodes[aNd.arg1].imm64)
					if addC > 0 && addC <= 4095 {
						newOff := uint64(c.imm32) + uint64(addC)
						if newOff <= 0xFFFF && irArm64OffEncodable(c.sub&^irMemFlagMask, uint32(newOff)) {
							c.arg0 = aNd.arg0
							c.imm32 = uint32(newOff)
						}
					}
				}
			}
			newID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, c)
			hdr.nodes = append(hdr.nodes, newID)
			cloneMap[nid] = newID
		}

		// Update hdr.termCond to iteration-1's comparison and backedge Phi inputs to iter-1 nextVals.
		hdr.termCond = mapV(hdr.termCond)
			for _, up := range phis {
				p := &f.phis[f.nodes[up.phiID].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					inp := &f.phiInputs[p.inStart+uint32(k)]
					if inp.pred == hdrID {
						inp.val = mapV(up.nextVal)
					}
				}
			}
		}

		// Rewrite any outside uses (in blocks != hdrID, or Phi inputs from pred == hdrID)
		// of hdr.phis -> iter-0 nextVal and hdr.nodes -> iter-1 cloneMap[nid].
		if !outUsesBuilt {
			outUses = f.buildOutUseIndex()
			outUsesBuilt = true
		}
		if len(useBlkEpoch) < len(f.blocks) {
			useBlkEpoch = irArenaMake[uint32](f.tmpArena, len(f.blocks)+32)
			curUseEp = 0
		}
		curUseEp++
		candBlks = candBlks[:0]
		for oldV := range cloneMap {
			outUses.forEachUseBlock(oldV, func(bid uint16) {
				if bid != hdrID && int(bid) < len(useBlkEpoch) && useBlkEpoch[bid] != curUseEp {
					useBlkEpoch[bid] = curUseEp
					candBlks = append(candBlks, bid)
				}
			})
		}
		subOut := func(v uint16) uint16 {
			if nv, ok := cloneMap[v]; ok {
				return nv
			}
			return v
		}
		for _, bid := range candBlks {
			b := &f.blocks[bid]
			subAndTrack := func(v uint16) uint16 {
				if nv, ok := cloneMap[v]; ok {
					if nv != v {
						outUses.addExtra(nv, bid)
					}
					return nv
				}
				return v
			}
			_ = subOut
			if b.termCond != railIRNoVal {
				b.termCond = subAndTrack(b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						f.extraArgs[nd.arg0+k] = subAndTrack(f.extraArgs[nd.arg0+k])
					}
					if nd.op == irCallIndirect {
						nd.arg2 = subAndTrack(nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					nd.arg0 = subAndTrack(nd.arg0)
					nd.arg1 = subAndTrack(nd.arg1)
					nd.arg2 = subAndTrack(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
				case irLoad:
					nd.arg0 = subAndTrack(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = subAndTrack(nd.arg2)
					}
				case irStore:
					nd.arg0 = subAndTrack(nd.arg0)
					nd.arg1 = subAndTrack(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = subAndTrack(nd.arg2)
					}
				default:
					nd.arg0 = subAndTrack(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						nd.arg1 = subAndTrack(nd.arg1)
					}
				}
			}
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					inp := &f.phiInputs[p.inStart+uint32(k)]
					inp.val = subAndTrack(inp.val)
				}
			}
		}
		unrolledAny = true
	}
	if f.unrollTopTestedCountedLoops() {
		unrolledAny = true
	}
	if f.unrollCountedTrapChainLoops() {
		unrolledAny = true
	}
	return unrolledAny
}

// unrollCountedTrapChainLoops fully unrolls small constant-trip bottom-tested
// loops whose body is a linear chain of 2..12 blocks exiting only to cold trap
// blocks (e.g. Virgil/Swift/Pascal bounds- or overflow-checked 3x3 kernels).
func (f *irFunc) unrollCountedTrapChainLoops() bool {
	if len(f.blocks) < 3 || len(f.rpo) < 3 || len(f.nodes) >= railIRMaxNodes-128 {
		return false
	}
	isPureColdTrap := func(bid uint16) bool {
		for hops := 0; hops < 2; hops++ {
			if bid == railIRNoBlock || int(bid) >= len(f.blocks) {
				return false
			}
			tb := &f.blocks[bid]
			if len(tb.phis) != 0 {
				return false
			}
			for _, nid := range tb.nodes {
				nd := &f.nodes[nid]
				if !nd.dead && !nd.op.isConst() && nd.op != irNop && nd.op != irUnreachable {
					return false
				}
			}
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
	rpoSnap := make([]uint16, len(f.rpo))
	copy(rpoSnap, f.rpo)
	unrolledAny := false
	for _, hdrID := range rpoSnap {
		if len(f.blocks) >= railIRMaxBlocks-64 || len(f.nodes) >= railIRMaxNodes-128 {
			break
		}
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || len(hdr.preds) != 2 || len(hdr.phis) == 0 {
			continue
		}
		// Walk a linear chain hdrID = chain[0] -> ... -> latchID = chain[k-1]
		// where every intermediate block exits only to a pure cold trap block.
		var chain [12]uint16
		var trapSucc [12]uint16
		var contOnTrue [12]bool
		chain[0] = hdrID
		k := 1
		var latchID, exitID uint16 = railIRNoBlock, railIRNoBlock
		var condTrueLoops bool
		cur := hdrID
		for k < len(chain) {
			cb := &f.blocks[cur]
			if cb.term == irTermJump && cb.succ0 != railIRNoBlock && cb.succ0 != hdrID && cb.succ0 != cur {
				nxt := cb.succ0
				nb := &f.blocks[nxt]
				if nb.isLoopHdr || len(nb.preds) != 1 || nb.preds[0] != cur || len(nb.phis) != 0 {
					break
				}
				trapSucc[k-1] = railIRNoBlock
				chain[k] = nxt
				k++
				cur = nxt
				continue
			}
			if cb.term == irTermBranch && cb.termCond != railIRNoVal && cb.succ0 != cb.succ1 {
				if cur != hdrID && (cb.succ0 == hdrID || cb.succ1 == hdrID) {
					latchID = cur
					if cb.succ0 == hdrID {
						exitID, condTrueLoops = cb.succ1, true
					} else {
						exitID, condTrueLoops = cb.succ0, false
					}
					break
				}
				var nxt, trp uint16 = railIRNoBlock, railIRNoBlock
				var ct bool
				if isPureColdTrap(cb.succ1) && cb.succ0 != railIRNoBlock && cb.succ0 != hdrID {
					nxt, trp, ct = cb.succ0, cb.succ1, true
				} else if isPureColdTrap(cb.succ0) && cb.succ1 != railIRNoBlock && cb.succ1 != hdrID {
					nxt, trp, ct = cb.succ1, cb.succ0, false
				}
				if nxt == railIRNoBlock {
					break
				}
				nb := &f.blocks[nxt]
				if nb.isLoopHdr || len(nb.preds) != 1 || nb.preds[0] != cur || len(nb.phis) != 0 {
					break
				}
				trapSucc[k-1] = trp
				contOnTrue[k-1] = ct
				chain[k] = nxt
				k++
				cur = nxt
				continue
			}
			break
		}
		if latchID == railIRNoBlock || exitID == railIRNoBlock || exitID == hdrID || k < 2 {
			continue
		}
		inChain := make(map[uint16]bool, k)
		for ci := 0; ci < k; ci++ {
			inChain[chain[ci]] = true
		}
		if inChain[exitID] {
			continue
		}
		var preID uint16 = railIRNoBlock
		if hdr.preds[0] == latchID && hdr.preds[1] != latchID {
			preID = hdr.preds[1]
		} else if hdr.preds[1] == latchID && hdr.preds[0] != latchID {
			preID = hdr.preds[0]
		} else {
			continue
		}
		if preID == railIRNoBlock || inChain[preID] {
			continue
		}

		// Validate nodes across all chain blocks.
		liveBody, totalNodes := 0, 0
		okBody := true
		for ci := 0; ci < k && okBody; ci++ {
			b := &f.blocks[chain[ci]]
			totalNodes += len(b.nodes)
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect, irMemGrow, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32, irUnreachable, irSpillGap, irReloadGap, irParam, irPhi, irGCV6StructAlloc, irGCV6ArrayAlloc:
					okBody = false
				}
				if !okBody {
					break
				}
				if !nd.op.isConst() {
					liveBody++
					if liveBody > 56 {
						okBody = false
						break
					}
				}
			}
		}
		if !okBody || liveBody == 0 {
			continue
		}

		type uPhi struct {
			phiID   uint16
			initVal uint16
			nextVal uint16
		}
		var phis []uPhi
		okPhis := true
		for _, pnid := range hdr.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			var initV, nextV uint16 = railIRNoVal, railIRNoVal
			for j := uint16(0); j < p.inCount; j++ {
				inp := f.phiInputs[p.inStart+uint32(j)]
				if inp.pred == preID {
					initV = inp.val
				} else if inp.pred == latchID {
					nextV = inp.val
				}
			}
			if initV == railIRNoVal || nextV == railIRNoVal {
				okPhis = false
				break
			}
			phis = append(phis, uPhi{phiID: pnid, initVal: initV, nextVal: nextV})
		}
		if !okPhis || len(phis) == 0 || len(phis) > 8 {
			continue
		}

		condNd := &f.nodes[f.blocks[latchID].termCond]
		if condNd.dead || !inChain[condNd.block] {
			continue
		}
		var exactTrips int64
		for _, up := range phis {
			initNd := &f.nodes[up.initVal]
			nextNd := &f.nodes[up.nextVal]
			if initNd.op != irConstI32 || nextNd.dead || !inChain[nextNd.block] || f.nodes[up.phiID].typ != mtI32 {
				continue
			}
			var step int64
			okStep := false
			if nextNd.op == irI32Add {
				if nextNd.arg0 == up.phiID && f.nodes[nextNd.arg1].op == irConstI32 {
					step, okStep = int64(int32(f.nodes[nextNd.arg1].imm64)), true
				} else if nextNd.arg1 == up.phiID && f.nodes[nextNd.arg0].op == irConstI32 {
					step, okStep = int64(int32(f.nodes[nextNd.arg0].imm64)), true
				}
			} else if nextNd.op == irI32Sub && nextNd.arg0 == up.phiID && f.nodes[nextNd.arg1].op == irConstI32 {
				step, okStep = -int64(int32(f.nodes[nextNd.arg1].imm64)), true
			}
			if !okStep || step == 0 {
				continue
			}
			c0s := int64(int32(initNd.imm64))
			c0u := uint64(uint32(initNd.imm64))
			var c1s int64
			var c1u uint64
			var op irOp
			matched := false
			if condNd.op == irI32Eqz && condNd.arg0 == up.nextVal && !condTrueLoops {
				op, c1s, c1u, matched = irI32Ne, 0, 0, true
			} else if condNd.arg0 == up.nextVal && condNd.arg1 != railIRNoVal && f.nodes[condNd.arg1].op == irConstI32 {
				c1s = int64(int32(f.nodes[condNd.arg1].imm64))
				c1u = uint64(uint32(f.nodes[condNd.arg1].imm64))
				op = condNd.op
				if !condTrueLoops {
					op = invertIntCmpOp(op)
				}
				matched = op != irNop
			} else if condNd.arg1 == up.nextVal && condNd.arg0 != railIRNoVal && f.nodes[condNd.arg0].op == irConstI32 {
				c1s = int64(int32(f.nodes[condNd.arg0].imm64))
				c1u = uint64(uint32(f.nodes[condNd.arg0].imm64))
				op = condNd.op
				if !condTrueLoops {
					op = invertIntCmpOp(op)
				}
				switch op {
				case irI32GtS:
					op = irI32LtS
				case irI32GeS:
					op = irI32LeS
				case irI32GtU:
					op = irI32LtU
				case irI32LtS:
					op = irI32GtS
				case irI32Ne:
				default:
					op = irNop
				}
				matched = op != irNop
			}
			if !matched {
				continue
			}
			var trips int64
			switch op {
			case irI32LtS:
				if step > 0 && c0s < c1s {
					t := (c1s - c0s + step - 1) / step
					if t >= 2 && c0s+t*step <= 0x7FFFFFFF {
						trips = t
					}
				}
			case irI32LeS:
				if step > 0 && c0s <= c1s && c1s < 0x7FFFFFFF {
					t := (c1s + 1 - c0s + step - 1) / step
					if t >= 2 && c0s+t*step <= 0x7FFFFFFF {
						trips = t
					}
				}
			case irI32LtU:
				if step > 0 && c0u < c1u {
					tu := (c1u - c0u + uint64(step) - 1) / uint64(step)
					if tu >= 2 && c0u+tu*uint64(step) <= 0xFFFFFFFF {
						trips = int64(tu)
					}
				}
			case irI32GtS:
				if step < 0 && c0s > c1s {
					st := -step
					t := (c0s - c1s + st - 1) / st
					if t >= 2 && c0s-t*st >= -0x80000000 {
						trips = t
					}
				}
			case irI32Ne:
				if step > 0 && c1s > c0s && (c1s-c0s)%step == 0 {
					t := (c1s - c0s) / step
					if t >= 2 {
						trips = t
					}
				} else if step < 0 && c0s > c1s && (c0s-c1s)%(-step) == 0 {
					t := (c0s - c1s) / (-step)
					if t >= 2 {
						trips = t
					}
				}
			}
			if trips >= 2 {
				exactTrips = trips
				break
			}
		}
		if exactTrips < 2 || exactTrips > 12 || int64(liveBody)*exactTrips > 480 ||
			len(f.nodes)+int(exactTrips)*totalNodes+32 >= railIRMaxNodes ||
			len(f.blocks)+int(exactTrips-1)*k+8 >= railIRMaxBlocks {
			continue
		}

		// Snapshot original chain blocks' nodes and termConds before mutating iter 0.
		origBlkNodes := make([][]uint16, k)
		origBlkSnaps := make([][]irNode, k)
		origTermCond := make([]uint16, k)
		for ci := 0; ci < k; ci++ {
			b := &f.blocks[chain[ci]]
			origBlkNodes[ci] = make([]uint16, len(b.nodes))
			copy(origBlkNodes[ci], b.nodes)
			origBlkSnaps[ci] = make([]irNode, len(b.nodes))
			for ni, nid := range b.nodes {
				origBlkSnaps[ci][ni] = f.nodes[nid]
			}
			origTermCond[ci] = b.termCond
		}
		rewriteNodeArgs := func(nd *irNode, mv func(uint16) uint16) {
			switch nd.op {
			case irSelect, irV128Ternary, irMemCopy, irMemFill, irMemScanI32:
				nd.arg0 = mv(nd.arg0)
				nd.arg1 = mv(nd.arg1)
				nd.arg2 = mv(nd.arg2)
			case irGlobalGet, irMemSize, irHostConstBase, irConstV128, irGCV6TypeHeader, irGCV6RefFunc, irGCV6StructAlloc:
			case irLoad:
				nd.arg0 = mv(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = mv(nd.arg2)
				}
			case irStore:
				nd.arg0 = mv(nd.arg0)
				nd.arg1 = mv(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = mv(nd.arg2)
				}
			default:
				nd.arg0 = mv(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irI32Eqz && nd.op != irI64Eqz {
					nd.arg1 = mv(nd.arg1)
				}
			}
		}

		// Iteration 0: rewrite chain[0..k-1] in place, substituting header Phis -> initVal.
		curMap := make(map[uint16]uint16, len(phis)+totalNodes)
		for _, up := range phis {
			curMap[up.phiID] = up.initVal
		}
		mapCur := func(v uint16) uint16 {
			if nv, ok := curMap[v]; ok {
				return nv
			}
			return v
		}
		for ci := 0; ci < k; ci++ {
			for _, nid := range origBlkNodes[ci] {
				nd := &f.nodes[nid]
				if !nd.dead && !nd.op.isConst() {
					rewriteNodeArgs(nd, mapCur)
				}
				curMap[nid] = nid
			}
			if ci < k-1 && f.blocks[chain[ci]].termCond != railIRNoVal {
				f.blocks[chain[ci]].termCond = mapCur(f.blocks[chain[ci]].termCond)
			}
		}

		prevLatch := latchID
		baseDepth := f.blocks[hdrID].loopDepth
		if baseDepth > 0 {
			baseDepth--
		}
		// Iterations 1 .. exactTrips-1: clone chain[0..k-1] blocks and link sequentially.
		for iter := int64(1); iter < exactTrips; iter++ {
			nextMap := make(map[uint16]uint16, len(phis)+totalNodes)
			for _, up := range phis {
				nextMap[up.phiID] = mapCur(up.nextVal)
			}
			mapNext := func(v uint16) uint16 {
				if nv, ok := nextMap[v]; ok {
					return nv
				}
				return v
			}
			var newChain [12]uint16
			for ci := 0; ci < k; ci++ {
				newID := uint16(len(f.blocks))
				newChain[ci] = newID
				f.blocks = append(f.blocks, irBlock{
					loopDepth:  baseDepth,
					loopEndBlk: railIRNoBlock,
				})
			}
			// Link prevLatch -> newChain[0].
			pl := &f.blocks[prevLatch]
			pl.term = irTermJump
			pl.termCond = railIRNoVal
			pl.succ0 = newChain[0]
			pl.succ1 = railIRNoBlock
			f.blocks[newChain[0]].preds = []uint16{prevLatch}

			for ci := 0; ci < k; ci++ {
				nbID := newChain[ci]
				if ci > 0 {
					f.blocks[nbID].preds = []uint16{newChain[ci-1]}
				}
				for ni, nid := range origBlkNodes[ci] {
					orig := origBlkSnaps[ci][ni]
					if orig.dead {
						continue
					}
					if orig.op.isConst() {
						nextMap[nid] = nid
						continue
					}
					c := orig
					c.block = nbID
					c.physReg = regNone
					c.homeSlot = railIRNoSlot
					rewriteNodeArgs(&c, mapNext)
					newNID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, c)
					f.blocks[nbID].nodes = append(f.blocks[nbID].nodes, newNID)
					nextMap[nid] = newNID
				}
				if ci < k-1 {
					if trapSucc[ci] == railIRNoBlock {
						f.blocks[nbID].term = irTermJump
						f.blocks[nbID].succ0 = newChain[ci+1]
						f.blocks[nbID].succ1 = railIRNoBlock
						f.blocks[nbID].termCond = railIRNoVal
					} else {
						f.blocks[nbID].term = irTermBranch
						f.blocks[nbID].termCond = mapNext(origTermCond[ci])
						if contOnTrue[ci] {
							f.blocks[nbID].succ0 = newChain[ci+1]
							f.blocks[nbID].succ1 = trapSucc[ci]
						} else {
							f.blocks[nbID].succ0 = trapSucc[ci]
							f.blocks[nbID].succ1 = newChain[ci+1]
						}
						f.blocks[trapSucc[ci]].preds = append(f.blocks[trapSucc[ci]].preds, nbID)
					}
				}
			}
			prevLatch = newChain[k-1]
			curMap = nextMap
		}

		// Connect final latch -> exitID unconditionally.
		ll := &f.blocks[prevLatch]
		ll.term = irTermJump
		ll.termCond = railIRNoVal
		ll.succ0 = exitID
		ll.succ1 = railIRNoBlock

		// Update hdr (no longer a loop header) and kill header Phis.
		for _, up := range phis {
			f.nodes[up.phiID].dead = true
		}
		hdr = &f.blocks[hdrID]
		hdr.phis = hdr.phis[:0]
		hdr.isLoopHdr = false
		newHdrPreds := hdr.preds[:0]
		for _, p := range hdr.preds {
			if p != latchID {
				newHdrPreds = append(newHdrPreds, p)
			}
		}
		hdr.preds = newHdrPreds

		// Update exitID preds & Phi preds from latchID -> prevLatch.
		eb := &f.blocks[exitID]
		for pi, p := range eb.preds {
			if p == latchID {
				eb.preds[pi] = prevLatch
			}
		}
		for _, pnid := range eb.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			for j := uint16(0); j < p.inCount; j++ {
				inp := &f.phiInputs[p.inStart+uint32(j)]
				if inp.pred == latchID {
					inp.pred = prevLatch
				}
			}
		}

		// Rewrite any outside uses of original chain values to final iteration's values.
		subOut := func(v uint16) uint16 {
			if nv, ok := curMap[v]; ok {
				return nv
			}
			return v
		}
		for _, obid := range rpoSnap {
			if inChain[obid] {
				continue
			}
			ob := &f.blocks[obid]
			if ob.termCond != railIRNoVal {
				ob.termCond = subOut(ob.termCond)
			}
			for _, nid := range ob.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for j := uint16(0); j < nd.arg1; j++ {
						f.extraArgs[nd.arg0+j] = subOut(f.extraArgs[nd.arg0+j])
					}
					if nd.op == irCallIndirect {
						nd.arg2 = subOut(nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					nd.arg0 = subOut(nd.arg0)
					nd.arg1 = subOut(nd.arg1)
					nd.arg2 = subOut(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
				case irLoad:
					nd.arg0 = subOut(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = subOut(nd.arg2)
					}
				case irStore:
					nd.arg0 = subOut(nd.arg0)
					nd.arg1 = subOut(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = subOut(nd.arg2)
					}
				default:
					nd.arg0 = subOut(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						nd.arg1 = subOut(nd.arg1)
					}
				}
			}
			for _, pnid := range ob.phis {
				if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for j := uint16(0); j < p.inCount; j++ {
					inp := &f.phiInputs[p.inStart+uint32(j)]
					inp.val = subOut(inp.val)
				}
			}
		}
		unrolledAny = true
	}
	return unrolledAny
}

func (f *irFunc) unrollTopTestedCountedLoops() bool {
	if len(f.blocks) < 3 || len(f.rpo) < 3 || len(f.nodes) >= railIRMaxNodes-128 {
		return false
	}
	swapCmp := func(op irOp) irOp {
		switch op {
		case irI32Eq, irI32Ne:
			return op
		case irI32LtS:
			return irI32GtS
		case irI32LeS:
			return irI32GeS
		case irI32GtS:
			return irI32LtS
		case irI32GeS:
			return irI32LeS
		case irI32LtU:
			return irI32GtU
		case irI32LeU:
			return irI32GeU
		case irI32GtU:
			return irI32LtU
		case irI32GeU:
			return irI32LeU
		default:
			return irNop
		}
	}
	rpoSnap := make([]uint16, len(f.rpo))
	copy(rpoSnap, f.rpo)
	unrolledAny := false
	for _, hdrID := range rpoSnap {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 || hdr.termCond == railIRNoVal {
			continue
		}
		if hdr.succ0 == hdrID || hdr.succ1 == hdrID || hdr.succ0 == railIRNoBlock || hdr.succ1 == railIRNoBlock || hdr.succ0 == hdr.succ1 {
			continue
		}
		var bodyID, exitID uint16 = railIRNoBlock, railIRNoBlock
		var trueEntersBody bool
		isSinglePredLatch := func(cid uint16) bool {
			cb := &f.blocks[cid]
			return cb.term == irTermJump && cb.succ0 == hdrID && len(cb.preds) == 1 && cb.preds[0] == hdrID && len(cb.phis) == 0
		}
		if isSinglePredLatch(hdr.succ0) {
			bodyID, exitID, trueEntersBody = hdr.succ0, hdr.succ1, true
		} else if isSinglePredLatch(hdr.succ1) {
			bodyID, exitID, trueEntersBody = hdr.succ1, hdr.succ0, false
		} else {
			continue
		}
		var preID uint16 = railIRNoBlock
		if hdr.preds[0] == bodyID && hdr.preds[1] != bodyID && hdr.preds[1] != hdrID {
			preID = hdr.preds[1]
		} else if hdr.preds[1] == bodyID && hdr.preds[0] != bodyID && hdr.preds[0] != hdrID {
			preID = hdr.preds[0]
		} else {
			continue
		}
		if f.isNeonArrayVectorizable(hdrID) || f.isNeonConstFillLoop(hdrID) || f.isNeonMapLoop(hdrID) || f.isNeonIndexedCopyLoop(hdrID) || f.isNeonReduceDAGLoop(hdrID) || f.isNeonF64x2DotLoop(hdrID) {
			continue
		}

		// Collect live header Phis.
		type uPhi struct {
			phiID   uint16
			initVal uint16
			nextVal uint16
		}
		var phis []uPhi
		okPhis := true
		for _, pnid := range hdr.phis {
			if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
				continue
			}
			p := &f.phis[f.nodes[pnid].arg0]
			var initV, nextV uint16 = railIRNoVal, railIRNoVal
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				if inp.pred == preID {
					initV = inp.val
				} else if inp.pred == bodyID {
					nextV = inp.val
				}
			}
			if initV == railIRNoVal || nextV == railIRNoVal {
				okPhis = false
				break
			}
			phis = append(phis, uPhi{phiID: pnid, initVal: initV, nextVal: nextV})
		}
		if !okPhis || len(phis) == 0 || len(phis) > 8 {
			continue
		}

		// Header nodes must be pure (only exit condition computation) and unused outside hdrID.
		okHdr := true
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			if !nd.op.isPure() {
				okHdr = false
				break
			}
		}
		if !okHdr {
			continue
		}

		// Body nodes must be tight and call-free.
		body := &f.blocks[bodyID]
		liveBody := 0
		okBody := true
		for _, nid := range body.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect, irMemGrow, irMemCopy, irMemFill, irUnreachable, irSpillGap, irReloadGap, irParam, irPhi, irGCV6StructAlloc, irGCV6ArrayAlloc:
				okBody = false
			}
			if !okBody {
				break
			}
			if !nd.op.isConst() {
				liveBody++
				if liveBody > 40 {
					okBody = false
					break
				}
			}
		}
		if !okBody || liveBody == 0 {
			continue
		}

		// Peel up to 2 levels of logical negation (irI32Eqz / irI32Eq(_, 0)) on hdr.termCond.
		cndID := hdr.termCond
		for peel := 0; peel < 2; peel++ {
			cn := &f.nodes[cndID]
			if cn.dead || cn.block != hdrID {
				break
			}
			if cn.op == irI32Eqz && cn.arg0 != railIRNoVal {
				cndID = cn.arg0
				trueEntersBody = !trueEntersBody
			} else if cn.op == irI32Eq && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
				if f.nodes[cn.arg1].op == irConstI32 && uint32(f.nodes[cn.arg1].imm64) == 0 {
					cndID = cn.arg0
					trueEntersBody = !trueEntersBody
				} else if f.nodes[cn.arg0].op == irConstI32 && uint32(f.nodes[cn.arg0].imm64) == 0 {
					cndID = cn.arg1
					trueEntersBody = !trueEntersBody
				} else {
					break
				}
			} else {
				break
			}
		}
		condNd := &f.nodes[cndID]
		if condNd.dead || condNd.block != hdrID {
			continue
		}

		// Match exact constant trip count on header Phi.
		var exactTrips int64
		for _, up := range phis {
			initNd := &f.nodes[up.initVal]
			nextNd := &f.nodes[up.nextVal]
			if initNd.op != irConstI32 || nextNd.dead || nextNd.block != bodyID || f.nodes[up.phiID].typ != mtI32 {
				continue
			}
			var step int64
			okStep := false
			if nextNd.op == irI32Add {
				if nextNd.arg0 == up.phiID && f.nodes[nextNd.arg1].op == irConstI32 {
					step, okStep = int64(int32(f.nodes[nextNd.arg1].imm64)), true
				} else if nextNd.arg1 == up.phiID && f.nodes[nextNd.arg0].op == irConstI32 {
					step, okStep = int64(int32(f.nodes[nextNd.arg0].imm64)), true
				}
			} else if nextNd.op == irI32Sub && nextNd.arg0 == up.phiID && f.nodes[nextNd.arg1].op == irConstI32 {
				step, okStep = -int64(int32(f.nodes[nextNd.arg1].imm64)), true
			}
			if !okStep || step == 0 {
				continue
			}
			var c1s int64
			var c1u uint64
			var op irOp
			matched := false
			if condNd.arg0 == up.phiID && condNd.arg1 != railIRNoVal && f.nodes[condNd.arg1].op == irConstI32 {
				c1s = int64(int32(f.nodes[condNd.arg1].imm64))
				c1u = uint64(uint32(f.nodes[condNd.arg1].imm64))
				op = condNd.op
				if !trueEntersBody {
					op = invertIntCmpOp(op)
				}
				matched = op != irNop
			} else if condNd.arg1 == up.phiID && condNd.arg0 != railIRNoVal && f.nodes[condNd.arg0].op == irConstI32 {
				c1s = int64(int32(f.nodes[condNd.arg0].imm64))
				c1u = uint64(uint32(f.nodes[condNd.arg0].imm64))
				op = swapCmp(condNd.op)
				if op != irNop && !trueEntersBody {
					op = invertIntCmpOp(op)
				}
				matched = op != irNop
			}
			if !matched {
				continue
			}
			c0s := int64(int32(initNd.imm64))
			c0u := uint64(uint32(initNd.imm64))
			var trips int64
			switch op {
			case irI32LtS:
				if step > 0 && c0s < c1s {
					t := (c1s - c0s + step - 1) / step
					if t >= 2 && c0s+t*step <= 0x7FFFFFFF {
						trips = t
					}
				}
			case irI32LeS:
				if step > 0 && c0s <= c1s && c1s < 0x7FFFFFFF {
					t := (c1s + 1 - c0s + step - 1) / step
					if t >= 2 && c0s+t*step <= 0x7FFFFFFF {
						trips = t
					}
				}
			case irI32LtU:
				if step > 0 && c0u < c1u {
					tu := (c1u - c0u + uint64(step) - 1) / uint64(step)
					if tu >= 2 && c0u+tu*uint64(step) <= 0xFFFFFFFF {
						trips = int64(tu)
					}
				}
			case irI32GtS:
				if step < 0 && c0s > c1s {
					st := -step
					t := (c0s - c1s + st - 1) / st
					if t >= 2 && c0s-t*st >= -0x80000000 {
						trips = t
					}
				}
			case irI32Ne:
				if step > 0 && c1s > c0s && (c1s-c0s)%step == 0 {
					t := (c1s - c0s) / step
					if t >= 2 {
						trips = t
					}
				} else if step < 0 && c0s > c1s && (c0s-c1s)%(-step) == 0 {
					t := (c0s - c1s) / (-step)
					if t >= 2 {
						trips = t
					}
				}
			}
			if trips >= 2 {
				exactTrips = trips
				break
			}
		}
		if exactTrips < 2 || exactTrips > 12 || int64(liveBody)*exactTrips > 320 ||
			len(f.nodes)+int(exactTrips)*len(body.nodes)+32 >= railIRMaxNodes {
			continue
		}

		// Verify no non-const node in hdr.nodes is used outside hdrID.
		hdrNonConst := make(map[uint16]bool, len(hdr.nodes))
		for _, nid := range hdr.nodes {
			if !f.nodes[nid].dead && !f.nodes[nid].op.isConst() {
				hdrNonConst[nid] = true
			}
		}
		hdrEscapes := false
		if len(hdrNonConst) > 0 {
			checkUse := func(v uint16) {
				if hdrNonConst[v] {
					hdrEscapes = true
				}
			}
			for _, bid := range f.rpo {
				if bid == hdrID {
					continue
				}
				b := &f.blocks[bid]
				checkUse(b.termCond)
				for _, pnid := range b.phis {
					if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
						continue
					}
					p := &f.phis[f.nodes[pnid].arg0]
					for k := uint16(0); k < p.inCount; k++ {
						checkUse(f.phiInputs[p.inStart+uint32(k)].val)
					}
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead || nd.op.isConst() {
						continue
					}
					if nd.op == irCall || nd.op == irCallIndirect {
						for k := uint16(0); k < nd.arg1; k++ {
							checkUse(f.extraArgs[nd.arg0+k])
						}
						if nd.op == irCallIndirect {
							checkUse(nd.arg2)
						}
						continue
					}
					checkUse(nd.arg0)
					if nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						checkUse(nd.arg1)
					}
					if nd.op == irSelect || nd.op == irMemCopy || nd.op == irMemFill || nd.op == irMemScanI32 || nd.op == irV128Ternary || ((nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0) {
						checkUse(nd.arg2)
					}
				}
				if hdrEscapes {
					break
				}
			}
		}
		if hdrEscapes {
			continue
		}

		// Kill old non-const header condition nodes (keep constants in place).
		for _, nid := range hdr.nodes {
			if !f.nodes[nid].dead && !f.nodes[nid].op.isConst() {
				f.nodes[nid].dead = true
			}
		}

		origBodyNodes := make([]uint16, len(body.nodes))
		copy(origBodyNodes, body.nodes)
		origSnap := make([]irNode, len(origBodyNodes))
		for i, nid := range origBodyNodes {
			origSnap[i] = f.nodes[nid]
			if !f.nodes[nid].dead && f.nodes[nid].op.isConst() {
				// Hoist body constants into hdrID so they remain in a reachable block.
				f.nodes[nid].block = hdrID
				hdr.nodes = append(hdr.nodes, nid)
			} else if !f.nodes[nid].dead {
				f.nodes[nid].dead = true
			}
		}

		rewriteNodeArgs := func(nd *irNode, mv func(uint16) uint16) {
			switch nd.op {
			case irSelect, irV128Ternary, irMemCopy, irMemFill:
				nd.arg0 = mv(nd.arg0)
				nd.arg1 = mv(nd.arg1)
				nd.arg2 = mv(nd.arg2)
			case irGlobalGet, irMemSize, irHostConstBase, irConstV128, irGCV6TypeHeader, irGCV6RefFunc, irGCV6StructAlloc:
			case irLoad:
				nd.arg0 = mv(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = mv(nd.arg2)
				}
			case irStore:
				nd.arg0 = mv(nd.arg0)
				nd.arg1 = mv(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = mv(nd.arg2)
				}
			default:
				nd.arg0 = mv(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irI32Eqz && nd.op != irI64Eqz {
					nd.arg1 = mv(nd.arg1)
				}
			}
		}

		var curMap map[uint16]uint16
		for iter := int64(0); iter < exactTrips; iter++ {
			nextMap := make(map[uint16]uint16, len(phis)+len(origBodyNodes))
			for _, up := range phis {
				if iter == 0 {
					nextMap[up.phiID] = up.initVal
				} else {
					v := up.nextVal
					if nv, ok := curMap[v]; ok {
						v = nv
					}
					nextMap[up.phiID] = v
				}
			}
			mapNext := func(v uint16) uint16 {
				if nv, ok := nextMap[v]; ok {
					return nv
				}
				return v
			}
			for i, nid := range origBodyNodes {
				orig := origSnap[i]
				if orig.dead {
					continue
				}
				if orig.op.isConst() {
					nextMap[nid] = nid
					continue
				}
				c := orig
				c.block = hdrID
				c.physReg = regNone
				c.homeSlot = railIRNoSlot
				rewriteNodeArgs(&c, mapNext)
				newID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, c)
				hdr.nodes = append(hdr.nodes, newID)
				nextMap[nid] = newID
			}
			curMap = nextMap
		}

		finalPhiMap := make(map[uint16]uint16, len(phis))
		for _, up := range phis {
			v := up.nextVal
			if nv, ok := curMap[v]; ok {
				v = nv
			}
			finalPhiMap[up.phiID] = v
			f.nodes[up.phiID].dead = true
		}

		hdr.phis = hdr.phis[:0]
		hdr.isLoopHdr = false
		hdr.term = irTermJump
		hdr.succ0 = exitID
		hdr.succ1 = railIRNoBlock
		hdr.termCond = railIRNoVal
		newPreds := hdr.preds[:0]
		for _, p := range hdr.preds {
			if p != bodyID {
				newPreds = append(newPreds, p)
			}
		}
		hdr.preds = newPreds

		body.nodes = body.nodes[:0]
		body.term = irTermTrap
		body.succ0 = railIRNoBlock
		body.succ1 = railIRNoBlock
		body.termCond = railIRNoVal
		body.preds = body.preds[:0]

		subOut := func(v uint16) uint16 {
			if nv, ok := finalPhiMap[v]; ok {
				return nv
			}
			return v
		}
		for _, bid := range f.rpo {
			if bid == hdrID || bid == bodyID {
				continue
			}
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				b.termCond = subOut(b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						f.extraArgs[nd.arg0+k] = subOut(f.extraArgs[nd.arg0+k])
					}
					if nd.op == irCallIndirect {
						nd.arg2 = subOut(nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					nd.arg0 = subOut(nd.arg0)
					nd.arg1 = subOut(nd.arg1)
					nd.arg2 = subOut(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
				case irLoad:
					nd.arg0 = subOut(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = subOut(nd.arg2)
					}
				case irStore:
					nd.arg0 = subOut(nd.arg0)
					nd.arg1 = subOut(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = subOut(nd.arg2)
					}
				default:
					nd.arg0 = subOut(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						nd.arg1 = subOut(nd.arg1)
					}
				}
			}
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead || f.nodes[pnid].op != irPhi {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					inp := &f.phiInputs[p.inStart+uint32(k)]
					inp.val = subOut(inp.val)
				}
			}
		}
		unrolledAny = true
	}
	if unrolledAny {
		f.computeRPO()
	}
	return unrolledAny
}

func (f *irFunc) foldUnrolledConstants() bool {
	changed := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for ni := 0; ni < len(b.nodes); ni++ {
			nid := b.nodes[ni]
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			a0, a1 := nd.arg0, nd.arg1
			var c0, c1 uint64
			has0 := a0 != railIRNoVal && int(a0) < len(f.nodes) && (f.nodes[a0].op == irConstI32 || f.nodes[a0].op == irConstI64)
			if has0 {
				c0 = f.nodes[a0].imm64
			}
			has1 := a1 != railIRNoVal && int(a1) < len(f.nodes) && (f.nodes[a1].op == irConstI32 || f.nodes[a1].op == irConstI64)
			if has1 {
				c1 = f.nodes[a1].imm64
			}
			setConst32 := func(v uint32) {
				nd.op = irConstI32
				nd.typ = mtI32
				nd.imm64 = uint64(v)
				nd.arg0 = railIRNoVal
				nd.arg1 = railIRNoVal
				nd.arg2 = railIRNoVal
				nd.remat = true
				changed = true
			}
			setConst64 := func(v uint64) {
				nd.op = irConstI64
				nd.typ = mtI64
				nd.imm64 = v
				nd.arg0 = railIRNoVal
				nd.arg1 = railIRNoVal
				nd.arg2 = railIRNoVal
				nd.remat = true
				changed = true
			}
			setCopy := func(src uint16) {
				nd.op = irCopy
				nd.arg0 = src
				nd.arg1 = railIRNoVal
				nd.arg2 = railIRNoVal
				changed = true
			}
			switch nd.op {
			case irCopy:
				if has0 {
					if f.nodes[a0].op == irConstI32 {
						setConst32(uint32(c0))
					} else {
						setConst64(c0)
					}
				}
			case irI64ExtendI32S:
				if has0 {
					setConst64(uint64(int64(int32(uint32(c0)))))
				}
			case irI64ExtendI32U:
				if has0 {
					setConst64(uint64(uint32(c0)))
				}
			case irI32WrapI64:
				if has0 {
					setConst32(uint32(c0))
				}
			case irI32Eqz:
				if has0 {
					if uint32(c0) == 0 {
						setConst32(1)
					} else {
						setConst32(0)
					}
				}
			case irI32Add:
				if has0 && has1 {
					setConst32(uint32(c0) + uint32(c1))
				} else if has1 && uint32(c1) == 0 {
					setCopy(a0)
				} else if has0 && uint32(c0) == 0 {
					setCopy(a1)
				} else if (has0 || has1) && len(f.nodes) < railIRMaxNodes-2 {
					x, k2 := a0, uint32(c1)
					if has0 {
						x, k2 = a1, uint32(c0)
					}
					xn := &f.nodes[x]
					if !xn.dead && xn.op == irI32Add && xn.arg0 != railIRNoVal && xn.arg1 != railIRNoVal {
						var base uint16 = railIRNoVal
						var k1 uint32
						if f.nodes[xn.arg1].op == irConstI32 && !f.nodes[xn.arg0].op.isConst() {
							base, k1 = xn.arg0, uint32(f.nodes[xn.arg1].imm64)
						} else if f.nodes[xn.arg0].op == irConstI32 && !f.nodes[xn.arg1].op.isConst() {
							base, k1 = xn.arg1, uint32(f.nodes[xn.arg0].imm64)
						}
						if base != railIRNoVal {
							sum := k1 + k2
							if sum == 0 {
								setCopy(base)
							} else {
								cID := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irConstI32, typ: mtI32, imm64: uint64(sum),
									arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
									block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
								})
								b.nodes = append(b.nodes, 0)
								copy(b.nodes[ni+1:], b.nodes[ni:])
								b.nodes[ni] = cID
								ni++
								nd = &f.nodes[nid]
								nd.arg0 = base
								nd.arg1 = cID
								changed = true
							}
						}
					}
				}
			case irI32Sub:
				if has0 && has1 {
					setConst32(uint32(c0) - uint32(c1))
				} else if has1 && uint32(c1) == 0 {
					setCopy(a0)
				}
			case irI32Mul:
				if has0 && has1 {
					setConst32(uint32(c0) * uint32(c1))
				} else if (has1 && uint32(c1) == 0) || (has0 && uint32(c0) == 0) {
					setConst32(0)
				} else if has1 && uint32(c1) == 1 {
					setCopy(a0)
				} else if has0 && uint32(c0) == 1 {
					setCopy(a1)
				} else if (has0 || has1) && len(f.nodes) < railIRMaxNodes-4 {
					x, k2, k2ID := a0, uint32(c1), a1
					if has0 {
						x, k2, k2ID = a1, uint32(c0), a0
					}
					if k2 > 1 && (k2&(k2-1)) == 0 {
						cID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: uint64(bits.TrailingZeros32(k2)),
							arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
							block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
						})
						b.nodes = append(b.nodes, 0)
						copy(b.nodes[ni+1:], b.nodes[ni:])
						b.nodes[ni] = cID
						ni++
						nd = &f.nodes[nid]
						nd.op = irI32Shl
						nd.arg0 = x
						nd.arg1 = cID
						changed = true
					} else {
						xn := &f.nodes[x]
						if !xn.dead && xn.op == irI32Add && xn.arg0 != railIRNoVal && xn.arg1 != railIRNoVal {
							var base uint16 = railIRNoVal
							var k1 uint32
							if f.nodes[xn.arg1].op == irConstI32 && !f.nodes[xn.arg0].op.isConst() {
								base, k1 = xn.arg0, uint32(f.nodes[xn.arg1].imm64)
							} else if f.nodes[xn.arg0].op == irConstI32 && !f.nodes[xn.arg1].op.isConst() {
								base, k1 = xn.arg1, uint32(f.nodes[xn.arg0].imm64)
							}
							if base != railIRNoVal {
								mulID := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI32Mul, typ: mtI32,
									arg0: base, arg1: k2ID, arg2: railIRNoVal,
									block: bid, physReg: regNone, homeSlot: railIRNoSlot,
								})
								b.nodes = append(b.nodes, 0)
								copy(b.nodes[ni+1:], b.nodes[ni:])
								b.nodes[ni] = mulID
								ni++
								cID := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irConstI32, typ: mtI32, imm64: uint64(k1 * k2),
									arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
									block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
								})
								b.nodes = append(b.nodes, 0)
								copy(b.nodes[ni+1:], b.nodes[ni:])
								b.nodes[ni] = cID
								ni++
								nd = &f.nodes[nid]
								nd.op = irI32Add
								nd.arg0 = mulID
								nd.arg1 = cID
								changed = true
							}
						}
					}
				}
			case irI32Shl:
				if has0 && has1 {
					setConst32(uint32(c0) << (uint32(c1) & 31))
				} else if has1 && (uint32(c1)&31) == 0 {
					setCopy(a0)
				} else if has1 && !has0 && len(f.nodes) < railIRMaxNodes-4 {
					sh := uint32(c1) & 31
					xn := &f.nodes[a0]
					if !xn.dead && xn.op == irI32Shl && xn.arg0 != railIRNoVal && xn.arg1 != railIRNoVal && f.nodes[xn.arg1].op == irConstI32 {
						sh1 := uint32(f.nodes[xn.arg1].imm64) & 31
						if sh1+sh >= 32 {
							setConst32(0)
						} else {
							cID := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irConstI32, typ: mtI32, imm64: uint64(sh1 + sh),
								arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
								block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
							})
							b.nodes = append(b.nodes, 0)
							copy(b.nodes[ni+1:], b.nodes[ni:])
							b.nodes[ni] = cID
							ni++
							nd = &f.nodes[nid]
							nd.arg0 = xn.arg0
							nd.arg1 = cID
							changed = true
						}
					} else if !xn.dead && xn.op == irI32Add && xn.arg0 != railIRNoVal && xn.arg1 != railIRNoVal {
						var base uint16 = railIRNoVal
						var k1 uint32
						if f.nodes[xn.arg1].op == irConstI32 && !f.nodes[xn.arg0].op.isConst() {
							base, k1 = xn.arg0, uint32(f.nodes[xn.arg1].imm64)
						} else if f.nodes[xn.arg0].op == irConstI32 && !f.nodes[xn.arg1].op.isConst() {
							base, k1 = xn.arg1, uint32(f.nodes[xn.arg0].imm64)
						}
						if base != railIRNoVal {
							shlID := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irI32Shl, typ: mtI32,
								arg0: base, arg1: a1, arg2: railIRNoVal,
								block: bid, physReg: regNone, homeSlot: railIRNoSlot,
							})
							b.nodes = append(b.nodes, 0)
							copy(b.nodes[ni+1:], b.nodes[ni:])
							b.nodes[ni] = shlID
							ni++
							cID := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irConstI32, typ: mtI32, imm64: uint64(k1 << sh),
								arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
								block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
							})
							b.nodes = append(b.nodes, 0)
							copy(b.nodes[ni+1:], b.nodes[ni:])
							b.nodes[ni] = cID
							ni++
							nd = &f.nodes[nid]
							nd.op = irI32Add
							nd.arg0 = shlID
							nd.arg1 = cID
							changed = true
						}
					}
				}
			case irI32ShrS:
				if has0 && has1 {
					setConst32(uint32(int32(uint32(c0)) >> (uint32(c1) & 31)))
				} else if has1 && (uint32(c1)&31) == 0 {
					setCopy(a0)
				}
			case irI32ShrU:
				if has0 && has1 {
					setConst32(uint32(c0) >> (uint32(c1) & 31))
				} else if has1 && (uint32(c1)&31) == 0 {
					setCopy(a0)
				}
			case irI32And:
				if has0 && has1 {
					setConst32(uint32(c0) & uint32(c1))
				} else if (has1 && uint32(c1) == 0) || (has0 && uint32(c0) == 0) {
					setConst32(0)
				} else if has1 && uint32(c1) == 0xFFFFFFFF {
					setCopy(a0)
				} else if has0 && uint32(c0) == 0xFFFFFFFF {
					setCopy(a1)
				} else if has1 && uint32(c1) == 1 && f.nodes[a0].op.isCompare() {
					setCopy(a0)
				} else if has0 && uint32(c0) == 1 && f.nodes[a1].op.isCompare() {
					setCopy(a1)
				}
			case irI32Or:
				if has0 && has1 {
					setConst32(uint32(c0) | uint32(c1))
				} else if has1 && uint32(c1) == 0 {
					setCopy(a0)
				} else if has0 && uint32(c0) == 0 {
					setCopy(a1)
				}
			case irI32Xor:
				if has0 && has1 {
					setConst32(uint32(c0) ^ uint32(c1))
				} else if has1 && uint32(c1) == 0 {
					setCopy(a0)
				} else if has0 && uint32(c0) == 0 {
					setCopy(a1)
				}
			case irI32DivS:
				if has0 && has1 {
					d := int32(uint32(c1))
					n := int32(uint32(c0))
					if d != 0 && !(n == -0x80000000 && d == -1) {
						setConst32(uint32(n / d))
					}
				}
			case irI32DivU:
				if has0 && has1 && uint32(c1) != 0 {
					setConst32(uint32(c0) / uint32(c1))
				}
			case irI32RemS:
				if has0 && has1 {
					d := int32(uint32(c1))
					n := int32(uint32(c0))
					if d != 0 && !(n == -0x80000000 && d == -1) {
						setConst32(uint32(n % d))
					}
				}
			case irI32RemU:
				if has0 && has1 && uint32(c1) != 0 {
					setConst32(uint32(c0) % uint32(c1))
				}
			case irI64Add:
				if has0 && has1 {
					setConst64(c0 + c1)
				}
			case irI64Sub:
				if has0 && has1 {
					setConst64(c0 - c1)
				}
			case irI64Mul:
				if has0 && has1 {
					setConst64(c0 * c1)
				}
			case irI32Umulh:
				if has0 && has1 && nd.sub < 32 {
					setConst32(uint32((uint64(uint32(c0)) * uint64(uint32(c1))) >> (32 + uint(nd.sub))))
				}
			case irI32Smulh:
				if has0 && has1 && nd.sub < 32 {
					setConst32(uint32(int32((int64(int32(c0)) * int64(int32(c1))) >> (32 + uint(nd.sub)))))
				}
			case irI64Umulh:
				if has0 && has1 && nd.sub < 64 {
					hi, _ := bits.Mul64(c0, c1)
					setConst64(hi >> uint(nd.sub))
				}
			case irI64Smulh:
				if has0 && has1 && nd.sub < 64 {
					hi, _ := bits.Mul64(c0, c1)
					if int64(c0) < 0 {
						hi -= c1
					}
					if int64(c1) < 0 {
						hi -= c0
					}
					setConst64(uint64(int64(hi) >> uint(nd.sub)))
				}
			case irI64ShrS:
				if has0 && has1 {
					setConst64(uint64(int64(c0) >> (c1 & 63)))
				}
			case irI64ShrU:
				if has0 && has1 {
					setConst64(c0 >> (c1 & 63))
				}
			case irI64Shl:
				if has0 && has1 {
					setConst64(c0 << (c1 & 63))
				}
			case irI64And:
				if has0 && has1 {
					setConst64(c0 & c1)
				}
			case irI32Eq, irI32Ne, irI32LtS, irI32LeS, irI32GtS, irI32GeS, irI32LtU, irI32LeU, irI32GtU, irI32GeU:
				if has0 && has1 {
					u0, u1 := uint32(c0), uint32(c1)
					var res bool
					switch nd.op {
					case irI32Eq:
						res = u0 == u1
					case irI32Ne:
						res = u0 != u1
					case irI32LtS:
						res = int32(u0) < int32(u1)
					case irI32LeS:
						res = int32(u0) <= int32(u1)
					case irI32GtS:
						res = int32(u0) > int32(u1)
					case irI32GeS:
						res = int32(u0) >= int32(u1)
					case irI32LtU:
						res = u0 < u1
					case irI32LeU:
						res = u0 <= u1
					case irI32GtU:
						res = u0 > u1
					case irI32GeU:
						res = u0 >= u1
					}
					if res {
						setConst32(1)
					} else {
						setConst32(0)
					}
				}
			}
		}
	}
	if changed {
		resolve := func(v uint16) uint16 {
			for steps := 0; steps < 8 && v != railIRNoVal && int(v) < len(f.nodes); steps++ {
				if f.nodes[v].op != irCopy || f.nodes[v].arg0 == railIRNoVal {
					break
				}
				v = f.nodes[v].arg0
			}
			return v
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < p.inCount; k++ {
					pIn := &f.phiInputs[p.inStart+uint32(k)]
					pIn.val = resolve(pIn.val)
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					nd.arg0 = resolve(nd.arg0)
					nd.arg1 = resolve(nd.arg1)
					nd.arg2 = resolve(nd.arg2)
				case irGlobalGet, irMemSize, irHostConstBase, irConstV128, irGCV6TypeHeader, irGCV6RefFunc, irGCV6StructAlloc:
				case irLoad:
					nd.arg0 = resolve(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = resolve(nd.arg2)
					}
					if nd.sub&irMemScaledIdxFlag != 0 && nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irConstI32 && len(f.nodes) < railIRMaxNodes-2 {
						shift := uint(0)
						switch irMemSizeBytes(nd.sub &^ irMemFlagMask) {
						case 2:
							shift = 1
						case 4:
							shift = 2
						case 8:
							shift = 3
						}
						scaled := uint32(f.nodes[nd.arg0].imm64) << shift
						cID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: uint64(scaled),
							arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
							block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
						})
						nd = &f.nodes[nid]
						nd.arg0 = cID
						nd.sub &^= irMemScaledIdxFlag
					}
				case irStore:
					nd.arg0 = resolve(nd.arg0)
					nd.arg1 = resolve(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						nd.arg2 = resolve(nd.arg2)
					}
					if nd.sub&irMemScaledIdxFlag != 0 && nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irConstI32 && len(f.nodes) < railIRMaxNodes-2 {
						shift := uint(0)
						switch irMemSizeBytes(nd.sub &^ irMemFlagMask) {
						case 2:
							shift = 1
						case 4:
							shift = 2
						case 8:
							shift = 3
						}
						scaled := uint32(f.nodes[nd.arg0].imm64) << shift
						cID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: uint64(scaled),
							arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
							block: bid, remat: true, physReg: regNone, homeSlot: railIRNoSlot,
						})
						nd = &f.nodes[nid]
						nd.arg0 = cID
						nd.sub &^= irMemScaledIdxFlag
					}
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						f.extraArgs[nd.arg0+k] = resolve(f.extraArgs[nd.arg0+k])
					}
					if nd.op == irCallIndirect && nd.arg2 != railIRNoVal {
						nd.arg2 = resolve(nd.arg2)
					}
				default:
					nd.arg0 = resolve(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irI32Eqz && nd.op != irI64Eqz {
						nd.arg1 = resolve(nd.arg1)
					}
				}
			}
			if b.termCond != railIRNoVal {
				b.termCond = resolve(b.termCond)
			}
		}
	}
	return changed
}

func invertIntCmpOp(op irOp) irOp {
	switch op {
	case irI32Eq:
		return irI32Ne
	case irI32Ne:
		return irI32Eq
	case irI32LtS:
		return irI32GeS
	case irI32GeS:
		return irI32LtS
	case irI32GtS:
		return irI32LeS
	case irI32LeS:
		return irI32GtS
	case irI32LtU:
		return irI32GeU
	case irI32GeU:
		return irI32LtU
	case irI32GtU:
		return irI32LeU
	case irI32LeU:
		return irI32GtU
	case irI64Eq:
		return irI64Ne
	case irI64Ne:
		return irI64Eq
	case irI64LtS:
		return irI64GeS
	case irI64GeS:
		return irI64LtS
	case irI64GtS:
		return irI64LeS
	case irI64LeS:
		return irI64GtS
	case irI64LtU:
		return irI64GeU
	case irI64GeU:
		return irI64LtU
	case irI64GtU:
		return irI64LeU
	case irI64LeU:
		return irI64GtU
	default:
		return irNop
	}
}

func swapIntCmpOp(op irOp) irOp {
	switch op {
	case irI32Eq, irI32Ne, irI64Eq, irI64Ne:
		return op
	case irI32LtS:
		return irI32GtS
	case irI32GtS:
		return irI32LtS
	case irI32LeS:
		return irI32GeS
	case irI32GeS:
		return irI32LeS
	case irI32LtU:
		return irI32GtU
	case irI32GtU:
		return irI32LtU
	case irI32LeU:
		return irI32GeU
	case irI32GeU:
		return irI32LeU
	case irI64LtS:
		return irI64GtS
	case irI64GtS:
		return irI64LtS
	case irI64LeS:
		return irI64GeS
	case irI64GeS:
		return irI64LeS
	case irI64LtU:
		return irI64GtU
	case irI64GtU:
		return irI64LtU
	case irI64LeU:
		return irI64GeU
	case irI64GeU:
		return irI64LeU
	default:
		return irNop
	}
}

func (f *irFunc) buildDomTimes(idom []int) ([]int32, []int32) {
	n := len(f.blocks)
	if cap(f.raDomIn) < n {
		f.raDomIn = irArenaMakeNoZero[int32](f.arena, n)
		f.raDomOut = irArenaMakeNoZero[int32](f.arena, n)
		f.raDomHead = irArenaMakeNoZero[int32](f.arena, n)
		f.raDomNext = irArenaMakeNoZero[int32](f.arena, n)
	} else {
		f.raDomIn = f.raDomIn[:n]
		f.raDomOut = f.raDomOut[:n]
		f.raDomHead = f.raDomHead[:n]
		f.raDomNext = f.raDomNext[:n]
	}
	domIn := f.raDomIn
	domOut := f.raDomOut
	head := f.raDomHead
	next := f.raDomNext
	clear(domIn)
	clear(domOut)
	for i := range head {
		head[i] = -1
	}
	if len(f.rpo) == 0 {
		return domIn, domOut
	}
	root := int(f.rpo[0])
	for _, bid := range f.rpo[1:] {
		b := int(bid)
		p := idom[b]
		if p >= 0 && p != b {
			next[b] = head[p]
			head[p] = int32(b)
		}
	}
	tmpMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(tmpMark)
	stack := irArenaCap[int32](f.tmpArena, max(64, n*2))
	stack = append(stack, int32(root))
	var timer int32
	for len(stack) > 0 {
		u := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if u < 0 {
			domOut[^u] = timer
			continue
		}
		timer++
		domIn[u] = timer
		stack = append(stack, ^u)
		for ch := head[u]; ch >= 0; ch = next[ch] {
			stack = append(stack, ch)
		}
	}
	return domIn, domOut
}

func (f *irFunc) runLICM(guardMode bool, memBelow4GiB bool, memMinBytes uint64, calleeClobbers []calleeClobberSummary, idomValid bool, v6ReadOnly bool, fastTier bool) (bool, bool) {
	promotedDiamond := false
	hoistedConstLoad := false
	if !fastTier {
		f.foldSafeAddOffsets(guardMode, memBelow4GiB)
	}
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
	domIn, domOut := f.buildDomTimes(idom)
	dominates := func(a, b uint16) bool {
		ia := domIn[a]
		return ia != 0 && ia <= domIn[b] && domOut[b] <= domOut[a]
	}

	// Dominator-based CSE for immutable/idempotent WasmGC v6 metadata ops
	// (irGCV6AsNonNull, irGCV6Decode, irGCV6ArrayLen, and payload addr+8).
	// Unifying dominated duplicates BEFORE loop hoisting lets LICM hoist one
	// shared base/len/payload out of loops and lets elimGCV6BoundsChecks match
	// a single canonical arrLen SSA value across all blocks.
	f.cseDominatedGCV6Metadata(domIn, domOut)

	// Compute alwaysTraps: blocks that can only reach irTermTrap (including
	// multi-block panic/abort diamonds). Side effects in always-trapping blocks
	// never return to the loop and do not inhibit LICM.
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

	natEpoch := irArenaMake[uint32](f.tmpArena, len(f.blocks))
	var curNatEpoch uint32
	natBlks := irArenaCap[uint16](f.tmpArena, len(f.blocks))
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
	reassocChanged := false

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
		// Compute exact natural loop membership (blocks reaching a backedge of hdrID)
		// BEFORE scanning for loop stores/calls/globals, so exit merge blocks sitting
		// inside hdrRPO..endRPO (e.g. `(loop (if cond (then ... br 1)))` exit stores)
		// do not falsely poison a store-free inner loop!
		curNatEpoch++
		natBlks = natBlks[:0]
		natEpoch[hdrID] = curNatEpoch
		natBlks = append(natBlks, hdrID)
		for _, p := range hdr.preds {
			if rpoIdx[p] >= hdrRPO && natEpoch[p] != curNatEpoch {
				natEpoch[p] = curNatEpoch
				natBlks = append(natBlks, p)
			}
		}
		for qi := 1; qi < len(natBlks) && reducible; qi++ {
			for _, p := range f.blocks[natBlks[qi]].preds {
				if rpoIdx[p] >= 0 && natEpoch[p] != curNatEpoch {
					if !dominates(hdrID, p) {
						reducible = false
						break
					}
					natEpoch[p] = curNatEpoch
					natBlks = append(natBlks, p)
				}
			}
		}
		if !reducible || (fastTier && len(natBlks) > 128) {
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
		loopHasGCStore := false
		loopHasGCAlloc := false
		loopHasGCOps := false
		loopHasCall := false
		var loopWrittenGlobals uint64 // bitmask for globals 0..63
		loopWritesHighGlobal := false
		for _, bid := range natBlks {
			b := &f.blocks[bid]
			if alwaysTraps[bid] {
				continue
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irCall {
					loopHasCall = true
					if f.hasAllocCall {
						loopHasGCAlloc = true
					}
					tgt := int(nd.imm32)
					if tgt >= 0 && tgt < len(calleeClobbers) && calleeClobbers[tgt].globalsValid {
						loopWrittenGlobals |= calleeClobbers[tgt].writtenGlobals
						if calleeClobbers[tgt].writesHighGlobal {
							loopWritesHighGlobal = true
						}
					} else {
						loopWrittenGlobals = ^uint64(0)
						loopWritesHighGlobal = true
					}
				} else if nd.op == irCallIndirect {
					loopHasCall = true
					if f.hasAllocCall {
						loopHasGCAlloc = true
					}
					loopWrittenGlobals = ^uint64(0)
					loopWritesHighGlobal = true
				} else if nd.op == irGCV6StructAlloc || nd.op == irGCV6ArrayAlloc {
					loopHasGCAlloc = true
				} else if nd.op == irGCV6Decode || nd.op == irGCV6StructGet || nd.op == irGCV6RefFunc {
					loopHasGCOps = true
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
				} else if nd.op == irMemCopy || nd.op == irMemFill {
					loopHasUnknownStore = true
				} else if nd.op == irGCV6StructSet {
					loopHasGCStore = true
				} else if nd.op == irGlobalSet {
					if nd.imm32 < 64 {
						loopWrittenGlobals |= 1 << nd.imm32
					} else {
						loopWritesHighGlobal = true
					}
				}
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
		loadUnaliased := func(ld *irNode) bool {
			if loopHasCall || loopHasUnknownStore {
				return false
			}
			if loopStoreCount == 0 {
				return true
			}
			ldSz := uint32(irMemSizeBytes(ld.sub &^ irMemFlagMask))
			ldStart := uint64(ld.imm32)
			ldEnd := ldStart + uint64(ldSz)
			ldBase, ldAdd := unwrapBaseConst(ld.arg0)
			ldCanonOff := ldAdd + ld.imm32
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
					stCanonOff := stAdd + st.off
					// Modular 2^32 disjointness: [ldCanonOff, ldCanonOff+ldSz) and [stCanonOff, stCanonOff+st.sz)
					// cannot overlap for any uint32 base value when both modular distances >= other size.
					if (ldCanonOff-stCanonOff) >= st.sz && (stCanonOff-ldCanonOff) >= ldSz {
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
		// First: for alloc-free loops, distribute irGCV6Decode and immutable irGCV6StructGet
		// over irSelect(invA, invB, cond) when both arms are loop-invariant non-null refs/addrs,
		// so LICM hoists both decodes and both immutable field loads into preID!
		if !loopHasGCAlloc && (loopHasGCOps || f.opFlags&irFlagSelect != 0) && len(f.nodes)+16 < int(railIRNoVal) {
			if loopHasGCOps {
			isNonNullRef := func(v uint16) bool {
				if v == railIRNoVal || int(v) >= len(f.nodes) {
					return false
				}
				vn := &f.nodes[v]
				return (vn.op == irParam && vn.imm32 < 64 && f.nonNullParams&(1<<vn.imm32) != 0) ||
					vn.op == irGCV6AsNonNull || vn.op == irGCV6StructAlloc || vn.op == irGCV6ArrayAlloc ||
					(vn.op == irGCV6RefCast && vn.sub&1 == 0) || vn.refKind == 2
			}
			for _, bid := range natBlks {
				b := &f.blocks[bid]
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead || nd.op != irGCV6Decode || nd.arg0 == railIRNoVal {
						continue
					}
					sel := &f.nodes[nd.arg0]
					if sel.dead || sel.op != irSelect || sel.arg0 == railIRNoVal || sel.arg1 == railIRNoVal {
						continue
					}
					if !isInvariant(sel.arg0) || !isInvariant(sel.arg1) || !isNonNullRef(sel.arg0) || !isNonNullRef(sel.arg1) {
						continue
					}
					if len(f.nodes)+4 >= int(railIRNoVal) {
						break
					}
					sArg0, sArg1, sArg2 := sel.arg0, sel.arg1, sel.arg2
					d0 := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{op: irGCV6Decode, typ: mtI64, arg0: sArg0, arg1: railIRNoVal, arg2: railIRNoVal, block: preID})
					appendToPreheader(d0)
					d1 := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{op: irGCV6Decode, typ: mtI64, arg0: sArg1, arg1: railIRNoVal, arg2: railIRNoVal, block: preID})
					appendToPreheader(d1)
					nd = &f.nodes[nid]
					nd.op = irSelect
					nd.arg0 = d0
					nd.arg1 = d1
					nd.arg2 = sArg2
				}
			}
			findImmutableAllocField := func(addrID uint16, off uint32, memKind uint8) uint16 {
				if addrID == railIRNoVal || int(addrID) >= len(f.nodes) || f.nodes[addrID].op != irGCV6Decode {
					return railIRNoVal
				}
				allocID := f.nodes[addrID].arg0
				if allocID == railIRNoVal || int(allocID) >= len(f.nodes) || f.nodes[allocID].op != irGCV6StructAlloc {
					return railIRNoVal
				}
				if memKind != irMemI32 && memKind != irMemI64 {
					return railIRNoVal
				}
				ab := &f.blocks[f.nodes[allocID].block]
				for _, snid := range ab.nodes {
					sn := &f.nodes[snid]
					if sn.dead || sn.op != irGCV6StructSet || sn.imm32 != off || (sn.sub&^irMemFlagMask) != memKind {
						continue
					}
					if sn.arg0 != railIRNoVal && f.nodes[sn.arg0].op == irGCV6Decode && f.nodes[sn.arg0].arg0 == allocID {
						if sn.arg1 != railIRNoVal && dominates(f.nodes[sn.arg1].block, preID) {
							return sn.arg1
						}
					}
				}
				return railIRNoVal
			}
			for _, bid := range natBlks {
				b := &f.blocks[bid]
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead || nd.op != irGCV6StructGet || nd.sub&irMemConstBaseFlag == 0 || nd.arg0 == railIRNoVal {
						continue
					}
					sel := &f.nodes[nd.arg0]
					if sel.dead || sel.op != irSelect || sel.arg0 == railIRNoVal || sel.arg1 == railIRNoVal {
						continue
					}
					if !isInvariant(sel.arg0) || !isInvariant(sel.arg1) || !f.isNonNullAddr(sel.arg0) || !f.isNonNullAddr(sel.arg1) {
						continue
					}
					if len(f.nodes)+4 >= int(railIRNoVal) {
						break
					}
					sArg0, sArg1, sArg2 := sel.arg0, sel.arg1, sel.arg2
					ndTyp, ndSub, ndImm32, ndIsGCRef, ndRefKind := nd.typ, nd.sub, nd.imm32, nd.isGCRef, nd.refKind
					mk := ndSub &^ irMemFlagMask
					g0 := findImmutableAllocField(sArg0, ndImm32, mk)
					if g0 == railIRNoVal {
						g0 = uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irGCV6StructGet, typ: ndTyp, sub: ndSub,
							arg0: sArg0, arg1: railIRNoVal, arg2: railIRNoVal,
							imm32: ndImm32, block: preID, isGCRef: ndIsGCRef, refKind: ndRefKind,
						})
						appendToPreheader(g0)
					}
					g1 := findImmutableAllocField(sArg1, ndImm32, mk)
					if g1 == railIRNoVal {
						g1 = uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irGCV6StructGet, typ: ndTyp, sub: ndSub,
							arg0: sArg1, arg1: railIRNoVal, arg2: railIRNoVal,
							imm32: ndImm32, block: preID, isGCRef: ndIsGCRef, refKind: ndRefKind,
						})
						appendToPreheader(g1)
					}
					nd = &f.nodes[nid]
					nd.op = irSelect
					nd.sub = 0
					nd.imm32 = 0
					nd.arg0 = g0
					nd.arg1 = g1
					nd.arg2 = sArg2
				}
			}
			// Simplify irI64Eq(irSelect(fn0, fn1, cond), fn0/fn1) when fn0 != fn1 are
			// distinct irGCV6RefFunc nodes, and fold irSelect(x, y, cond) inside
			// single-predecessor blocks guarded by branch on cond.
			for _, bid := range natBlks {
				b := &f.blocks[bid]
				if b.term == irTermBranch && b.termCond != railIRNoVal {
					cn := &f.nodes[b.termCond]
					if !cn.dead && cn.op == irI64Eq && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal {
						selID, kID := cn.arg0, cn.arg1
						if f.nodes[selID].op != irSelect && f.nodes[kID].op == irSelect {
							selID, kID = kID, selID
						}
						sn := &f.nodes[selID]
						kn := &f.nodes[kID]
						if !sn.dead && sn.op == irSelect && sn.arg0 != railIRNoVal && sn.arg1 != railIRNoVal && sn.arg2 != railIRNoVal &&
							kn.op == irGCV6RefFunc && f.nodes[sn.arg0].op == irGCV6RefFunc && f.nodes[sn.arg1].op == irGCV6RefFunc &&
							f.nodes[sn.arg0].imm32 != f.nodes[sn.arg1].imm32 {
							if kn.imm32 == f.nodes[sn.arg0].imm32 {
								b.termCond = sn.arg2
							} else if kn.imm32 == f.nodes[sn.arg1].imm32 {
								b.termCond = sn.arg2
								b.succ0, b.succ1 = b.succ1, b.succ0
							}
						}
					}
				}
			}
			}
			var selRemap map[uint16]uint16
			if f.opFlags&irFlagSelect != 0 {
			for _, bid := range natBlks {
				b := &f.blocks[bid]
				if len(b.preds) != 1 {
					continue
				}
				pb := &f.blocks[b.preds[0]]
				if pb.term != irTermBranch || pb.termCond == railIRNoVal || pb.succ0 == pb.succ1 {
					continue
				}
				isTrue := pb.succ0 == bid
				if !isTrue && pb.succ1 != bid {
					continue
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if !nd.dead && nd.op == irSelect && nd.arg2 == pb.termCond {
						rep := nd.arg1
						if isTrue {
							rep = nd.arg0
						}
						if selRemap == nil {
							selRemap = make(map[uint16]uint16, 4)
						}
						selRemap[nid] = rep
						nd.dead = true
					}
				}
			}
			}
			if selRemap != nil {
				resSel := func(v uint16) uint16 {
					for {
						nv, ok := selRemap[v]
						if !ok || nv == v {
							return v
						}
						v = nv
					}
				}
				for _, bid := range natBlks {
					b := &f.blocks[bid]
					if b.termCond != railIRNoVal {
						b.termCond = resSel(b.termCond)
					}
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if !nd.dead && nd.op != irPhi {
							f.remapNodeArgs(nd, resSel)
						}
					}
				}
				for i := range f.phiInputs {
					if f.phiInputs[i].val != railIRNoVal {
						f.phiInputs[i].val = resSel(f.phiInputs[i].val)
					}
				}
			}
		}
		isSafeConstDivRem := func(nd *irNode) bool {
			switch nd.op {
			case irI32DivS, irI32DivU, irI32RemS, irI32RemU, irI64DivS, irI64DivU, irI64RemS, irI64RemU:
				if nd.arg1 == railIRNoVal || !f.nodes[nd.arg1].op.isConst() {
					return false
				}
				c := f.nodes[nd.arg1].imm64
				if c == 0 {
					return false
				}
				if nd.op == irI32DivS && int32(c) == -1 {
					return false
				}
				if nd.op == irI64DivS && int64(c) == -1 {
					return false
				}
				return isInvariant(nd.arg0) && isInvariant(nd.arg1)
			}
			return false
		}
		isHoistablePure := func(nd *irNode) bool {
			if nd.op.isPure() && nd.op != irPhi && nd.op != irParam && !nd.op.isConst() {
				if loopHasGCAlloc && (nd.op == irGCV6Decode || nd.op == irGCV6ElemAddr ||
					(nd.op == irI64Add && ((nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irGCV6Decode) || (nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irGCV6Decode)))) {
					return false
				}
				switch nd.op {
				case irConstV128:
					return true
				case irSelect, irV128Ternary:
					return isInvariant(nd.arg0) && isInvariant(nd.arg1) && isInvariant(nd.arg2)
				default:
					if nd.arg1 == railIRNoVal || nd.op == irI32Eqz || nd.op == irI64Eqz {
						return isInvariant(nd.arg0)
					}
					return isInvariant(nd.arg0) && isInvariant(nd.arg1)
				}
			}
			return isSafeConstDivRem(nd)
		}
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
			} else if isHoistablePure(nd) {
				canHoist = true
			} else if nd.op == irLoad && (!sawEffectOrTrap || loadDominatedAccess(nd) || loadNeverTraps(nd)) && loadUnaliased(nd) {
				canHoist = isInvariant(nd.arg0)
			} else if nd.op == irGCV6ArrayLen && (!sawEffectOrTrap || f.isNonNullAddr(nd.arg0)) {
				canHoist = isInvariant(nd.arg0)
			} else if nd.op == irGCV6AsNonNull && !sawEffectOrTrap {
				canHoist = isInvariant(nd.arg0)
			} else if nd.op == irGCV6StructGet && (!sawEffectOrTrap || (f.isNonNullAddr(nd.arg0) && nd.sub&irMemConstBaseFlag != 0)) && (v6ReadOnly || nd.sub&irMemConstBaseFlag != 0 || (!loopHasCall && !loopHasGCStore)) {
				canHoist = isInvariant(nd.arg0)
			} else if nd.op == irGlobalGet {
				if nd.sub == 1 {
					canHoist = true
				} else if nd.imm32 < 64 {
					canHoist = (loopWrittenGlobals & (1 << nd.imm32)) == 0
				} else {
					canHoist = !loopWritesHighGlobal
				}
			}
			if canHoist {
				nd.block = preID
				appendToPreheader(nid)
				continue
			}
			if !nd.op.isPure() && nd.op != irLoad && nd.op != irGlobalGet {
				sawEffectOrTrap = true
			}
			kept = append(kept, nid)
		}
		hdr.nodes = kept

		// Also hoist loop-invariant pure ops, unaliased global.get, and (when iteration 0
		// is statically proven to enter bodyBlk before any trap) unaliased loads from the
		// unconditional loop body block when hdr is a while/for loop-exit guard.
		if hdr.term == irTermBranch {
			bodyBlk := railIRNoBlock
			s0In := hdr.succ0 != railIRNoBlock && hdr.succ0 != hdrID && natEpoch[hdr.succ0] == curNatEpoch
			s1In := hdr.succ1 != railIRNoBlock && hdr.succ1 != hdrID && natEpoch[hdr.succ1] == curNatEpoch
			if s0In && !s1In && len(f.blocks[hdr.succ0].preds) == 1 {
				bodyBlk = hdr.succ0
			} else if s1In && !s0In && len(f.blocks[hdr.succ1].preds) == 1 {
				bodyBlk = hdr.succ1
			}
			guaranteedFirstTrip := false
			if bodyBlk != railIRNoBlock && !sawEffectOrTrap && hdr.termCond != railIRNoVal && int(hdr.termCond) < len(f.nodes) {
				evalEntryConst := func(v uint16) (uint64, bool) {
					if v == railIRNoVal || int(v) >= len(f.nodes) {
						return 0, false
					}
					vn := &f.nodes[v]
					if vn.op.isConst() {
						return vn.imm64, true
					}
					if vn.op == irPhi && vn.block == hdrID {
						pd := &f.phis[vn.arg0]
						for k := uint16(0); k < pd.inCount; k++ {
							inp := f.phiInputs[pd.inStart+uint32(k)]
							if inp.pred == preID && inp.val != railIRNoVal && int(inp.val) < len(f.nodes) && f.nodes[inp.val].op.isConst() {
								return f.nodes[inp.val].imm64, true
							}
						}
					}
					return 0, false
				}
				cnd := &f.nodes[hdr.termCond]
				condTrue, condKnown := false, false
				switch cnd.op {
				case irI32Eqz:
					if a, ok := evalEntryConst(cnd.arg0); ok {
						condTrue, condKnown = uint32(a) == 0, true
					}
				case irI64Eqz:
					if a, ok := evalEntryConst(cnd.arg0); ok {
						condTrue, condKnown = a == 0, true
					}
				case irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU:
					a, okA := evalEntryConst(cnd.arg0)
					b, okB := evalEntryConst(cnd.arg1)
					if okA && okB {
						condKnown = true
						au, bu := uint32(a), uint32(b)
						as, bs := int32(au), int32(bu)
						switch cnd.op {
						case irI32Eq:
							condTrue = au == bu
						case irI32Ne:
							condTrue = au != bu
						case irI32LtS:
							condTrue = as < bs
						case irI32LtU:
							condTrue = au < bu
						case irI32GtS:
							condTrue = as > bs
						case irI32GtU:
							condTrue = au > bu
						case irI32LeS:
							condTrue = as <= bs
						case irI32LeU:
							condTrue = au <= bu
						case irI32GeS:
							condTrue = as >= bs
						case irI32GeU:
							condTrue = au >= bu
						}
					}
				case irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU:
					a, okA := evalEntryConst(cnd.arg0)
					b, okB := evalEntryConst(cnd.arg1)
					if okA && okB {
						condKnown = true
						as, bs := int64(a), int64(b)
						switch cnd.op {
						case irI64Eq:
							condTrue = a == b
						case irI64Ne:
							condTrue = a != b
						case irI64LtS:
							condTrue = as < bs
						case irI64LtU:
							condTrue = a < b
						case irI64GtS:
							condTrue = as > bs
						case irI64GtU:
							condTrue = a > b
						case irI64LeS:
							condTrue = as <= bs
						case irI64LeU:
							condTrue = a <= b
						case irI64GeS:
							condTrue = as >= bs
						case irI64GeU:
							condTrue = a >= b
						}
					}
				}
				if condKnown {
					firstTarget := hdr.succ1
					if condTrue {
						firstTarget = hdr.succ0
					}
					if firstTarget == bodyBlk {
						guaranteedFirstTrip = true
					}
				}
			}
			if bodyBlk != railIRNoBlock {
				bb := &f.blocks[bodyBlk]
				bkept := bb.nodes[:0]
				bodyHoisted := 0
				sawBodyEffectOrTrap := false
				for _, nid := range bb.nodes {
					nd := &f.nodes[nid]
					if nd.dead {
						continue
					}
					canHoist := false
					if isHoistablePure(nd) {
						canHoist = true
					} else if bodyHoisted < 8 {
						if nd.op == irGlobalGet {
							if nd.sub == 1 {
								canHoist = true
							} else if nd.imm32 < 64 {
								canHoist = (loopWrittenGlobals & (1 << nd.imm32)) == 0
							} else {
								canHoist = !loopWritesHighGlobal
							}
						} else if nd.op == irLoad && ((guaranteedFirstTrip && !sawBodyEffectOrTrap) || loadDominatedAccess(nd) || loadNeverTraps(nd)) && loadUnaliased(nd) {
							canHoist = isInvariant(nd.arg0)
							if canHoist && loadNeverTraps(nd) {
								hoistedConstLoad = true
							}
						} else if nd.op == irGCV6ArrayLen && ((guaranteedFirstTrip && !sawBodyEffectOrTrap) || f.isNonNullAddr(nd.arg0)) {
							canHoist = isInvariant(nd.arg0)
						} else if nd.op == irGCV6AsNonNull && guaranteedFirstTrip && !sawBodyEffectOrTrap {
							canHoist = isInvariant(nd.arg0)
						} else if nd.op == irGCV6StructGet && ((guaranteedFirstTrip && !sawBodyEffectOrTrap) || (f.isNonNullAddr(nd.arg0) && nd.sub&irMemConstBaseFlag != 0)) && (v6ReadOnly || nd.sub&irMemConstBaseFlag != 0 || (!loopHasCall && !loopHasGCStore)) {
							canHoist = isInvariant(nd.arg0)
						}
					}
					if canHoist {
						nd.block = preID
						appendToPreheader(nid)
						bodyHoisted++
						continue
					}
					if !nd.op.isPure() && nd.op != irLoad && nd.op != irGlobalGet {
						sawBodyEffectOrTrap = true
					}
					bkept = append(bkept, nid)
				}
				bb.nodes = bkept
			}
		}
		// Also hoist non-remat constants and provably non-null invariant
		// irGCV6Decode / irGCV6ArrayLen / payload(+8) from all inner blocks
		// dominated by hdrID to preID (they are immutable and can never trap).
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
					if (nd.op.isConst() && !nd.remat) || nd.op == irConstV128 || nd.op == irGCV6TypeHeader {
						hoistInner = true
					} else if natEpoch[bid] == curNatEpoch && isHoistablePure(nd) {
						hoistInner = true
					} else if natEpoch[bid] == curNatEpoch && innerConstLoadsHoisted < 8 && nd.op == irLoad && isInvariant(nd.arg0) && (loadNeverTraps(nd) || loadDominatedAccess(nd)) && loadUnaliased(nd) {
						hoistInner = true
						innerConstLoadsHoisted++
						hoistedConstLoad = true
					} else if !loopHasGCAlloc && natEpoch[bid] == curNatEpoch && nd.op == irGCV6Decode && isInvariant(nd.arg0) {
						hoistInner = true
					} else if !loopHasGCAlloc && natEpoch[bid] == curNatEpoch && nd.op == irGCV6ArrayLen && f.isNonNullAddr(nd.arg0) && isInvariant(nd.arg0) {
						hoistInner = true
					} else if !loopHasGCAlloc && natEpoch[bid] == curNatEpoch && nd.op == irI64Add && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal &&
						f.nodes[nd.arg0].op == irGCV6Decode && f.nodes[nd.arg1].op == irConstI64 && f.nodes[nd.arg1].imm64 == 8 &&
						isInvariant(nd.arg0) && isInvariant(nd.arg1) {
						hoistInner = true
					}
				}
				// Large natural loops can carry many independent constants and
				// live ranges. Keep their constants local to avoid overwhelming
				// register allocation in nested loops.
				if hoistInner && len(natBlks) <= 64 {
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
		// Only when (inv + var) is single-use inside the loop so it becomes dead
		// (avoiding duplicating work when (inv + var) is also used by a bounds check).
		if !loopHasCall && len(natBlks) <= 8 && len(f.nodes) < railIRMaxNodes-32 {
			resetAddUse()
			for _, bid := range natBlks {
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
			for _, bid := range natBlks {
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
		}
		// Hoist and deduplicate loop-invariant irGlobalGet appearing across inner
		// blocks (loopWrittenGlobals already unions calleeClobbers.writtenGlobals).
		{
			livePhis := 0
			for _, pnid := range hdr.phis {
				if !f.nodes[pnid].dead {
					livePhis++
				}
			}
			maxHoist := 8
			if loopHasCall {
				maxHoist = 4
			}
			if livePhis <= 10 {
				type gKey struct {
					idx uint32
					typ machineType
				}
				var gCounts map[gKey]int
				for _, bid := range natBlks {
					if bid == hdrID || alwaysTraps[bid] {
						continue
					}
					for _, nid := range f.blocks[bid].nodes {
						nd := &f.nodes[nid]
						if nd.dead || nd.op != irGlobalGet {
							continue
						}
						inv := nd.sub == 1
						if !inv {
							if nd.imm32 < 64 {
								inv = (loopWrittenGlobals & (1 << nd.imm32)) == 0
							} else {
								inv = !loopWritesHighGlobal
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
					for _, bid := range natBlks {
						if bid == hdrID || alwaysTraps[bid] {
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
								if nd.dead || nd.op.isConst() {
									continue
								}
								switch nd.op {
								case irCall, irCallIndirect:
									for k := uint16(0); k < nd.arg1; k++ {
										f.extraArgs[nd.arg0+k] = subG(f.extraArgs[nd.arg0+k])
									}
								case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
									nd.arg0 = subG(nd.arg0)
									nd.arg1 = subG(nd.arg1)
									nd.arg2 = subG(nd.arg2)
								case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
								case irLoad:
									nd.arg0 = subG(nd.arg0)
									if nd.sub&irMemConstBaseFlag != 0 {
										nd.arg2 = subG(nd.arg2)
									}
								case irStore:
									nd.arg0 = subG(nd.arg0)
									nd.arg1 = subG(nd.arg1)
									if nd.sub&irMemConstBaseFlag != 0 {
										nd.arg2 = subG(nd.arg2)
									}
								default:
									nd.arg0 = subG(nd.arg0)
									if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
										nd.arg1 = subG(nd.arg1)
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
								inp.val = subG(inp.val)
							}
						}
					}
				}
			}
		}
		// Bit-exact modular ADD/SUB reassociation for non-12-bit constant offsets in
		// innermost call-free loops: `((inv + var) + C) -> ((inv + C)_hoisted + var)`
		// (and `((inv - var) + C) -> ((inv + C)_hoisted - var)`). Eliminates multi-insn
		// MOVZ/MOVK offset materializations inside stencil/SoA/grid loops.
		if !loopHasCall && (f.blocks[preID].term == irTermJump || f.blocks[preID].term == irTermBranch) {
			hasSub := false
			for _, bid := range natBlks {
				if bid != hdrID && f.blocks[bid].isLoopHdr {
					hasSub = true
					break
				}
			}
			liveP := 0
			for _, pnid := range hdr.phis {
				if !f.nodes[pnid].dead {
					liveP++
				}
			}
			if !hasSub && liveP <= 10 && len(f.nodes) < railIRMaxNodes-16 {
				isArm64AddSubImm := func(v int64) bool {
					if v < 0 {
						v = -v
					}
					return v <= 4095 || (v&0xFFF == 0 && (v>>12) <= 4095)
				}
				type reassocKey struct {
					inv   uint16
					delta uint64
					is64  bool
				}
				var hoistedReassoc map[reassocKey]uint16
				for _, bid := range natBlks {
					if alwaysTraps[bid] {
						continue
					}
					for _, nid := range f.blocks[bid].nodes {
						nd := &f.nodes[nid]
						if nd.dead || (nd.op != irI32Add && nd.op != irI32Sub && nd.op != irI64Add && nd.op != irI64Sub) {
							continue
						}
						if nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
							continue
						}
						is64 := nd.op == irI64Add || nd.op == irI64Sub
						isSub := nd.op == irI32Sub || nd.op == irI64Sub
						// Match (x + C), (C + x), or (x - C).
						var xID, cID uint16 = railIRNoVal, railIRNoVal
						if f.nodes[nd.arg1].op.isConst() {
							xID, cID = nd.arg0, nd.arg1
						} else if !isSub && f.nodes[nd.arg0].op.isConst() {
							xID, cID = nd.arg1, nd.arg0
						} else {
							continue
						}
						var delta int64
						if is64 {
							delta = int64(f.nodes[cID].imm64)
						} else {
							delta = int64(int32(f.nodes[cID].imm64))
						}
						if isSub {
							delta = -delta
						}
						if delta == 0 || isArm64AddSubImm(delta) {
							continue
						}
						xNd := &f.nodes[xID]
						if xNd.dead || isInvariant(xID) {
							continue
						}
						xAddOp, xSubOp := irI32Add, irI32Sub
						if is64 {
							xAddOp, xSubOp = irI64Add, irI64Sub
						}
						if xNd.op != xAddOp && xNd.op != xSubOp {
							continue
						}
						var invID, varID uint16 = railIRNoVal, railIRNoVal
						outOp := xAddOp
						if xNd.op == xAddOp {
							if isInvariant(xNd.arg0) && !f.nodes[xNd.arg0].op.isConst() && !isInvariant(xNd.arg1) {
								invID, varID = xNd.arg0, xNd.arg1
							} else if isInvariant(xNd.arg1) && !f.nodes[xNd.arg1].op.isConst() && !isInvariant(xNd.arg0) {
								invID, varID = xNd.arg1, xNd.arg0
							}
						} else {
							// (inv - var) + delta == (inv + delta) - var
							if isInvariant(xNd.arg0) && !f.nodes[xNd.arg0].op.isConst() && !isInvariant(xNd.arg1) {
								invID, varID = xNd.arg0, xNd.arg1
								outOp = xSubOp
							}
						}
						if invID == railIRNoVal {
							continue
						}
						var uDelta uint64
						if is64 {
							uDelta = uint64(delta)
						} else {
							uDelta = uint64(uint32(int32(delta)))
						}
						rk := reassocKey{inv: invID, delta: uDelta, is64: is64}
						hoistID, exists := hoistedReassoc[rk]
						if !exists {
							if len(hoistedReassoc) >= 5 || len(f.nodes) >= railIRMaxNodes-2 {
								continue
							}
							constOp := irConstI32
							if is64 {
								constOp = irConstI64
							}
							cNew := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: constOp, typ: nd.typ, imm64: uDelta, block: preID,
								physReg: regNone, homeSlot: railIRNoSlot, remat: true,
							})
							hNew := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: xAddOp, typ: nd.typ, arg0: invID, arg1: cNew, arg2: railIRNoVal, block: preID,
								physReg: regNone, homeSlot: railIRNoSlot,
							})
							appendToPreheader(cNew)
							appendToPreheader(hNew)
							if hoistedReassoc == nil {
								hoistedReassoc = make(map[reassocKey]uint16, 5)
							}
							hoistedReassoc[rk] = hNew
							hoistID = hNew
							nd = &f.nodes[nid] // re-fetch after f.nodes append!
						}
						nd.op = outOp
						nd.arg0 = hoistID
						nd.arg1 = varID
						reassocChanged = true
					}
				}
				// Bit-exact modular shift distribution in innermost call-free loops:
				//   ((var + inv) << k) -> ((var << k) + (inv << k)_hoisted)  (and sub, k in {1,2,3}).
				// Hoists inv<<k out of the loop, enables CSE on var<<k across sibling
				// arrays, and unlocks scaled-load folding & NEON map/reduce vectorization.
				type shKey struct {
					val uint16
					sh  uint8
				}
				var hoistedSh map[shKey]uint16
				for _, bid := range natBlks {
					if alwaysTraps[bid] {
						continue
					}
					var localSh map[shKey]uint16
					var origNodes []uint16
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
								origNodes = b.nodes
								newNodes = make([]uint16, 0, len(origNodes)+4)
								newNodes = append(newNodes, origNodes[:ni]...)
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
								origNodes = b.nodes
								newNodes = make([]uint16, 0, len(origNodes)+4)
								newNodes = append(newNodes, origNodes[:ni]...)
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
						if newNodes != nil {
							newNodes = append(newNodes, nid)
						}
						reassocChanged = true
					}
					if newNodes != nil {
						b.nodes = newNodes
					}
				}
				// Reassociate `((var + inv1) + inv2) -> var + (inv1 + inv2)_hoisted`
				// for non-constant loop-invariant operands when `(var + inv1)` is single-use
				// in the loop. Chains with distributive shift LICM above to collapse 2D
				// array addressing `((col<<k) + (row<<k)_inv) + base_inv` into one add.
				resetAddUse()
				for _, bid := range natBlks {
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
				type invSumKey struct {
					a, b uint16
					is64 bool
				}
				var hoistedInvSum [8]struct {
					k  invSumKey
					id uint16
				}
				nHoistedInvSum := 0
				isStrictInv := func(id uint16) bool {
					n := &f.nodes[id]
					return !n.op.isConst() && n.block != hdrID && !dominates(hdrID, n.block) && dominates(n.block, preID)
				}
				for _, bid := range natBlks {
					if alwaysTraps[bid] {
						continue
					}
					for _, nid := range f.blocks[bid].nodes {
						if len(f.nodes) >= railIRMaxNodes-8 {
							break
						}
						nd := &f.nodes[nid]
						if nd.dead || (nd.op != irI32Add && nd.op != irI64Add) || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal {
							continue
						}
						var inv2, innerID uint16 = railIRNoVal, railIRNoVal
						if isStrictInv(nd.arg0) && !isInvariant(nd.arg1) {
							inv2, innerID = nd.arg0, nd.arg1
						} else if isStrictInv(nd.arg1) && !isInvariant(nd.arg0) {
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
						if isStrictInv(inNd.arg0) && !isInvariant(inNd.arg1) {
							inv1, varID = inNd.arg0, inNd.arg1
						} else if isStrictInv(inNd.arg1) && !isInvariant(inNd.arg0) {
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
						reassocChanged = true
					}
				}
			}
		}
		// Hoist loop-invariant host base addresses (X26 + UXTW(addr)) and static table
		// bases (X26 + offset). In guardMode X26 never relocates across calls, and
		// allocateBank demotes any spilled irHostBase/irHostConstBase back to remat
		// with zero spill slot when GP registers are full.
		if guardMode && (f.blocks[preID].term == irTermJump || f.blocks[preID].term == irTermBranch) {
			hasSubHB := false
			for _, bid := range natBlks {
				if bid != hdrID && f.blocks[bid].isLoopHdr {
					hasSubHB = true
					break
				}
			}
			liveGPPhis, liveFPPhis := 0, 0
			for _, pnid := range hdr.phis {
				if !f.nodes[pnid].dead {
					if irIsFPBank(f.nodes[pnid].typ) {
						liveFPPhis++
					} else {
						liveGPPhis++
					}
				}
			}
			minBaseUses, maxBaseHoist := 2, 4
			minConstUses, maxConstHoist := 1, 4
			if loopHasCall {
				if hasSubHB || liveGPPhis > 6 {
					minBaseUses, maxBaseHoist = 999, 0
				} else {
					minBaseUses, maxBaseHoist = 4, 2
				}
				minConstUses, maxConstHoist = 999, 0
			} else if !hasSubHB && liveGPPhis <= 8 {
				minBaseUses = 1
			}
			// Un-mark remat on non-zero FP constants and multi-instruction i64 constants
			// used inside innermost call-free loops (allocateBank automatically demotes
			// back to remat=true with zero spill slot if registers are full!).
			if !loopHasCall && !hasSubHB && (liveFPPhis <= 12 || liveGPPhis <= 10) {
				fpConstHoist := 0
				i64ConstHoist := 0
				isSimpleI64Imm := func(v uint64) bool {
					if v <= 0xFFFF || ^v <= 0xFFFF {
						return true
					}
					// Single MOVZ/MOVN shifted 16-bit chunk.
					for s := uint(16); s <= 48; s += 16 {
						if (v &^ (uint64(0xFFFF) << s)) == 0 {
							return true
						}
						if ((^v) &^ (uint64(0xFFFF) << s)) == 0 {
							return true
						}
					}
					return false
				}
				for _, bid := range natBlks {
					if alwaysTraps[bid] {
						continue
					}
					b := &f.blocks[bid]
					bk := b.nodes[:0]
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if !nd.dead && nd.remat && liveFPPhis <= 12 && fpConstHoist < 6 &&
							((nd.op == irConstF32 && (nd.imm64&0x7FFFFFFF) != 0) ||
								(nd.op == irConstF64 && (nd.imm64&0x7FFFFFFFFFFFFFFF) != 0)) {
							nd.remat = false
							nd.block = preID
							appendToPreheader(nid)
							fpConstHoist++
							continue
						}
						if !nd.dead && nd.remat && liveGPPhis <= 10 && i64ConstHoist < 4 &&
							nd.op == irConstI64 && !isSimpleI64Imm(nd.imm64) {
							nd.remat = false
							nd.block = preID
							appendToPreheader(nid)
							i64ConstHoist++
							continue
						}
						bk = append(bk, nid)
					}
					b.nodes = bk
				}
			}
			var baseKeys [32]uint16
			var baseCnts [32]int
			nBaseKeys := 0
			for _, bid := range natBlks {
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
					if irArm64OffEncodable(nd.sub, nd.imm32) {
						found := false
						for bi := 0; bi < nBaseKeys; bi++ {
							if baseKeys[bi] == nd.arg0 {
								baseCnts[bi]++
								found = true
								break
							}
						}
						if !found && nBaseKeys < len(baseKeys) {
							baseKeys[nBaseKeys] = nd.arg0
							baseCnts[nBaseKeys] = 1
							nBaseKeys++
						}
					}
				}
			}
			var hoistedBaseK [16]uint16
			var hoistedBaseV [16]uint16
			hoistCount := 0
			for bi := 0; bi < nBaseKeys; bi++ {
				if baseCnts[bi] >= minBaseUses && hoistCount < maxBaseHoist && hoistCount < len(hoistedBaseK) && len(f.nodes) < railIRMaxNodes-1 {
					addrV := baseKeys[bi]
					hbID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irHostBase, typ: mtI64, arg0: addrV, arg1: railIRNoVal,
						block: preID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					appendToPreheader(hbID)
					hoistedBaseK[hoistCount] = addrV
					hoistedBaseV[hoistCount] = hbID
					hoistCount++
				}
			}
			if hoistCount > 0 {
				for _, bid := range natBlks {
					b := &f.blocks[bid]
					if b.loopDepth < hdr.loopDepth || !dominates(hdrID, bid) {
						continue
					}
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.sub&irMemFlagMask != 0 {
							continue
						}
						for hi := 0; hi < hoistCount; hi++ {
							if hoistedBaseK[hi] == nd.arg0 {
								if nd.imm32 == 0 || irArm64OffEncodable(nd.sub, nd.imm32) {
									nd.arg0 = hoistedBaseV[hi]
									nd.sub |= irMemHostBaseFlag
								}
								break
							}
						}
					}
				}
			}
			// Hoist static table bases X_table = X26 + uint64(offset) for loads/stores
			// with unencodable or large constant offsets (collapsing 5 insns -> 1 LDR/STR!).
			var constOffKeys [32]uint32
			var constOffCnts [32]int
			nConstOffs := 0
			for _, bid := range natBlks {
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
						found := false
						for ci := 0; ci < nConstOffs; ci++ {
							if constOffKeys[ci] == nd.imm32 {
								constOffCnts[ci]++
								found = true
								break
							}
						}
						if !found && nConstOffs < len(constOffKeys) {
							constOffKeys[nConstOffs] = nd.imm32
							constOffCnts[nConstOffs] = 1
							nConstOffs++
						}
					}
				}
			}
			var hoistedConstK [16]uint32
			var hoistedConstV [16]uint16
			constCount := 0
			for ci := 0; ci < nConstOffs; ci++ {
				if constOffCnts[ci] >= minConstUses && constCount < maxConstHoist && constCount < len(hoistedConstK) && len(f.nodes) < railIRMaxNodes-1 {
					off := constOffKeys[ci]
					cbID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irHostConstBase, typ: mtI64, arg0: railIRNoVal, arg1: railIRNoVal, imm32: off,
						block: preID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					appendToPreheader(cbID)
					hoistedConstK[constCount] = off
					hoistedConstV[constCount] = cbID
					constCount++
				}
			}
			if constCount > 0 {
				for _, bid := range natBlks {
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
						for hi := 0; hi < constCount; hi++ {
							if hoistedConstK[hi] == nd.imm32 {
								nd.arg2 = hoistedConstV[hi]
								nd.sub |= irMemConstBaseFlag
								break
							}
						}
					}
				}
			}
			// Loop-carried memory scalar promotion: promote loop-modified struct
			// fields / stack slots `[base + off]` into register Phis across single-block
			// call-free loops when provably unaliased and trap-exact.
			if !fastTier && !loopHasCall && !loopHasUnknownStore && loopStoreCount > 0 {
				if f.promoteLoopMemScalars(hdrID, preID, hdrRPO, endRPO, natBlks, dominates, alwaysTraps, memMinBytes) {
					promotedDiamond = true
				}
			}
			// Loop-carried Wasm global promotion: in innermost loops (including multi-block
			// loops with cold-branch calls and if/else diamonds), promote read-modify-write
			// globals into register Phis while keeping irGlobalSet write-through and reloading
			// after any call that may modify the global.
			if f.opFlags&irFlagGlobal != 0 && len(natBlks) <= 96 && f.blocks[preID].term == irTermJump && len(hdr.phis) <= 14 {
				f.promoteLoopGlobals(hdrID, preID, hdrRPO, natBlks, rpoIdx, dominates, calleeClobbers)
			}
		}
		if !fastTier && f.blocks[preID].term == irTermJump {
			// Induction-variable strength reduction: replace loop mul(iv, K) with
			// an additive Phi acc += step*K (1-cycle ADD instead of 3-cycle MUL).
			if f.opFlags&irFlagIntMul != 0 {
				f.reduceLoopMulIVs(hdrID, preID, hdrRPO, endRPO, dominates)
			}

			// Host-pointer induction variable strength reduction: promote ascending
			// i32 pointer Phis p = phi(pInit, p + stride) into 64-bit host pointers
			// X_p = X26 + UXTW(p) when unconditional header/body accesses prove
			// p + stride cannot wrap 32-bit unsigned (safe across calls in guardMode
			// because X26 never relocates and X_p replaces p in-place with 0 extra regs).
			if guardMode && f.opFlags&irFlagMem != 0 {
				f.promoteLoopHostPtrIVs(hdrID, preID, hdrRPO, endRPO, memBelow4GiB, dominates)
			}
		}
	}

	// Fold mathematically provable non-wrapping load/store(i32.add(base, C), off)
	// before promoteLoopHostPtrIVs and promoteBlockHostBases so adjacent accesses
	// share host bases and pair into LDP/STP.
	if !fastTier && f.opFlags&irFlagMem != 0 && f.foldSafeAddOffsets(guardMode, memBelow4GiB) {
		reassocChanged = true
	}

	if reassocChanged {
		f.runDCE()
	}

	// Intra-block host-base materialization for interleaved non-invariant pointers.
	if !fastTier && f.opFlags&irFlagMem != 0 {
		f.promoteBlockHostBases(guardMode)
	}

	if guardMode {
		// Rule E1: Fold i32.shl(idx, log2(size)) into scaled ARM64 [base, W_idx, UXTW #s]
		// (both linMemReg and irMemConstBaseFlag) when offset == 0 and either
		// KnownLZ32(idx) >= log2(size) or a dominating unsigned bounds check proves
		// idx < (1 << (32 - shift)) (zero 32-bit wraparound).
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
				if nd.dead || (nd.op != irLoad && nd.op != irStore) || (fl != 0 && fl != irMemConstBaseFlag) || (fl == 0 && nd.imm32 != 0) {
					continue
				}
				sub := nd.sub &^ irMemFlagMask
				sz := irMemSizeBytes(sub)
				var shift uint64
				switch sz {
				case 2:
					shift = 1
				case 4:
					shift = 2
				case 8:
					shift = 3
				default:
					continue
				}
				shNd := &f.nodes[nd.arg0]
				if shNd.op == irI32Shl && shNd.arg1 != railIRNoVal && f.nodes[shNd.arg1].op == irConstI32 && (f.nodes[shNd.arg1].imm64&31) == shift {
					idxV := shNd.arg0
					if !f.nodes[idxV].op.isConst() && (f.irKnownLZ32(idxV) >= int(shift) || domBoundedBelow(bid, idxV, uint64(1)<<(32-shift))) {
						nd.arg0 = idxV
						nd.sub |= irMemScaledIdxFlag
						foldedScale = true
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

// promoteLoopMemScalars promotes loop-modified unaliased memory slots
// `[base + off]` (i32/i64/f32/f64) into header Phis across single-block
// and 1-arm diamond call-free loops, hoisting the initial load to preID
// and sinking the final store to the unique dedicated exit block.
// Returns true if a multi-block diamond loop had scalars promoted.
func (f *irFunc) promoteLoopMemScalars(
	hdrID, preID uint16,
	hdrRPO, endRPO int,
	natBlks []uint16,
	dominates func(a, b uint16) bool,
	alwaysTraps []bool,
	memMinBytes uint64,
) bool {
	hdr := &f.blocks[hdrID]
	pre := &f.blocks[preID]
	if (pre.term != irTermJump && pre.term != irTermBranch) || hdr.term != irTermBranch || len(hdr.preds) != 2 || len(hdr.phis) > 10 || len(f.nodes) >= railIRMaxNodes-32 {
		return false
	}
	if len(natBlks) >= 3 && len(natBlks) <= 5 {
		if f.promoteDiamondLoopMemScalars(hdrID, preID, hdrRPO, natBlks, dominates, alwaysTraps) {
			return true
		}
	}
	if len(natBlks) >= 2 && len(natBlks) <= 24 && pre.term == irTermJump {
		if f.promoteLatchLoopMemScalars(hdrID, preID, natBlks, dominates, alwaysTraps, memMinBytes) {
			return false
		}
	}
	if pre.term != irTermJump {
		return false
	}
	// Require a single-block loop (hdr -> hdr backedge, or hdr -> empty backBlk -> hdr,
	// with hdr -> exitBlk dedicated exit).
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
	if alwaysTraps[exitBlk] || len(f.blocks[exitBlk].preds) != 1 || f.blocks[exitBlk].preds[0] != hdrID {
		if len(natBlks) == 1 && pre.term == irTermJump {
			f.promoteLatchLoopMemScalars(hdrID, preID, natBlks, dominates, alwaysTraps, memMinBytes)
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
		return s == irMemI32 || s == irMemI64 || s == irMemF32 || s == irMemF64 || s == irMemV128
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

	// Canonicalize (arg0, imm32) into (base, off) by peeling one invariant
	// irI32Add/irI32Sub(base, smallConst) so [FP + 8], [FP - 56], and [add(FP, 12) + 0] share base=FP.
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
		if promoted >= 4 || len(hdr.phis) >= 12 || len(f.nodes) >= railIRMaxNodes-12 {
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

		// Track highest provably in-bounds end offset on c.rawArg0 reached at or before firstSt.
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

		// Verify:
		// 1. Every other load/store in hdr is provably disjoint from [cStart, cEnd) on same base.
		// 2. No earlier non-load trapping op before first access (hoisting initial load is trap-safe).
		// 3. No potentially trapping op after first store (exact trap-observable memory).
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
				// Guard against 32-bit wraparound aliasing when canonicalizing i32.add offsets.
				if cEnd > 0x1000_0000 || oEnd > 0x1000_0000 || !(oEnd <= cStart || cEnd <= oStart) {
					ok = false
					break
				}
				if idx < c.firstIdx && nd.op == irStore {
					// Store before first access of c: safe only if c cannot trap when nd succeeded.
					if nd.arg0 != c.rawArg0 || cRawEnd > uint64(nd.imm32)+uint64(irMemSizeBytes(nd.sub)) {
						ok = false
						break
					}
				}
				if idx > c.firstSt {
					// Access after first store of c: safe only if nd cannot trap (dominated by an earlier in-bounds check).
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

		// 1. Reuse a dominating preheader store to the exact same slot if unaliased,
		// stepping back 1 block through a single-pred empty/dedicated preheader.
		// Otherwise emit initial load in preheader.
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

		// 2. Create header Phi vPhi.
		vPhi := uint16(len(f.nodes))
		phiIdx := uint16(len(f.phis))
		inStart := uint32(len(f.phiInputs))
		f.phiInputs = append(f.phiInputs,
			irPhiInput{pred: preID, val: vInit},
			irPhiInput{pred: backPred, val: vPhi}, // backedge patched below
		)
		f.phis = append(f.phis, irPhiDesc{
			valID: vPhi, block: hdrID, inStart: inStart, inCount: 2,
		})
		f.nodes = append(f.nodes, irNode{
			op: irPhi, typ: c.key.typ, block: hdrID, arg0: phiIdx,
			arg1: railIRNoVal, arg2: railIRNoVal, physReg: regNone, homeSlot: railIRNoSlot,
		})
		hdr.phis = append(hdr.phis, vPhi)

		// 3. Walk hdr.nodes: forward loads and elide stores.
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

		// 4. Prepend final store to dedicated exitBlk.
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
			f.promoteLatchLoopMemScalars(hdrID, preID, natBlks, dominates, alwaysTraps, memMinBytes)
		}
		return false
	}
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
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
				nd.arg0 = sub(nd.arg0)
				nd.arg1 = sub(nd.arg1)
				nd.arg2 = sub(nd.arg2)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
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
	alwaysTraps []bool,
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
	// If latchID is an empty backedge trampoline (e.g. from Wasm loop br after
	// conditional br_if exit), follow its unique predecessor for store matching.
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
		if alwaysTraps[bid] {
			continue
		}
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
		// Require every other store in the loop to be provably disjoint from sr.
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
		// Require an unconditional trap-safe load of the exact same slot in hdrID,
		// OR a provably in-bounds constant address (<= memMinBytes) loaded in the loop.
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
		// Also verify no partial/mismatched-width loads of the same base overlap sr
		// in natBlks. Because sr.nid stays in place (write-through), unknown-base loads
		// after sr.nid still observe the exact updated memory value.
		loadOK := true
		hasAnyLoad := hasHdrLoad
		for _, bid := range natBlks {
			if alwaysTraps[bid] {
				continue
			}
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

		// Promote slot sr to a register Phi!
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

		// Rewrite all loads of sr in natBlks to irCopy(phiID) (before store) or irCopy(nextVal) (after store).
		storeInHdr := sr.bid == hdrID
		for _, bid := range natBlks {
			if alwaysTraps[bid] {
				continue
			}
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
					if nd.op == irCallIndirect {
						nd.arg2 = sub(nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					nd.arg0 = sub(nd.arg0)
					nd.arg1 = sub(nd.arg1)
					nd.arg2 = sub(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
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

// promoteDiamondLoopMemScalars promotes unaliased, provably trap-free memory
// scalars `[base + off]` across 3-block 1-arm diamond loops (`hdr -> then -> latch`,
// `hdr -> latch`, `latch -> hdr / exitBlk`), enabling downstream if-conversion
// to collapse the diamond into branchless selects.
func (f *irFunc) promoteDiamondLoopMemScalars(
	hdrID, preID uint16,
	hdrRPO int,
	natBlks []uint16,
	dominates func(a, b uint16) bool,
	alwaysTraps []bool,
) bool {
	hdr := &f.blocks[hdrID]
	pre := &f.blocks[preID]
	if len(natBlks) < 3 || len(natBlks) > 5 || (pre.term != irTermJump && pre.term != irTermBranch) || hdr.term != irTermBranch || len(hdr.preds) != 2 || len(hdr.phis) > 8 || len(f.nodes) >= railIRMaxNodes-64 {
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
		// Check 2-arm diamond: hdr -> arm0 -> latch, hdr -> arm1 -> latch.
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
	if alwaysTraps[exitBlk] || len(f.blocks[exitBlk].preds) != 1 || f.blocks[exitBlk].preds[0] != latchID {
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
	// Peel one irI32Add(base, smallConst) -> (base, addK, totalOff, ok).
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

	// Collect provably in-bounds (base, addK) -> max(imm32+sz) from dominating blocks
	// before hdr (Wasm linear memory never shrinks, so any prior dominating access
	// proves the address range is in-bounds forever).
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
				// Every memory access in the diamond must be provably trap-free from a dominating access.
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

	// Verify all candidates are pairwise disjoint from every non-matching access in the diamond.
	promoted := 0
	var remap map[uint16]uint16
	for _, c := range cands {
		if promoted >= 4 || len(hdr.phis) >= 12 || len(f.nodes) >= railIRMaxNodes-16 {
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

		// Materialize address in preID (dominates both preID and exitBlk).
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

		// 1. Reuse a dominating preheader store to the exact same slot if unaliased,
		// stepping back 1 block through a single-pred dedicated preheader.
		// Otherwise emit initial load in preheader.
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

		// 2. Create header Phi vPhi.
		vPhi := uint16(len(f.nodes))
		phiIdx := uint16(len(f.phis))
		inStart := uint32(len(f.phiInputs))
		f.phiInputs = append(f.phiInputs,
			irPhiInput{pred: preID, val: vInit},
			irPhiInput{pred: backPred, val: vPhi}, // patched below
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

		// 3. Rewrite hdr, arm0, optional arm1, and latch (inserting latch Phi if arms diverge).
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

		// 4. Prepend final store to dedicated exitBlk.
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
					if nd.op == irCallIndirect {
						nd.arg2 = sub(nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					nd.arg0 = sub(nd.arg0)
					nd.arg1 = sub(nd.arg1)
					nd.arg2 = sub(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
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

// reduceLoopMulIVs strength-reduces loop-body multiplies `iv * K` (where `iv` is
// an integer induction variable `phi(init, iv + step)` and `K` is loop-invariant)
// into additive recurrence Phis `acc = phi(init*K, acc + step*K)`. Exact under
// Wasm 32-bit and 64-bit modular arithmetic by ring distributivity.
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
				// Skip power-of-2 constants (cheaper as shifts / scaled loads).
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
	neonChecked := false
	if len(cands) > 0 {
		neonChecked = true
		if f.isNeonArrayVectorizable(hdrID) || f.isNeonIndexedCopyLoop(hdrID) || f.isNeonConstFillLoop(hdrID) || f.isNeonMapLoop(hdrID) || f.isNeonReduceDAGLoop(hdrID) || f.isNeonF64x2DotLoop(hdrID) {
			return
		}
		type remapPair struct{ old, new uint16 }
		var remapBuf [4]remapPair
		remap := remapBuf[:0]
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

			// 1. Compute initMul = iv.initVal * kVal in preheader.
			// Copy const metadata before appending to f.nodes (which may reallocate).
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

			// 2. Compute stepMul = iv.step * kVal in preheader.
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

			// 3. Create header Phi mPhi and update mNext = mPhi + stepMul in iv.updBlk.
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
			// Insert mNext right after c.iv.nextID in iv.updBlk.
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
			remap = append(remap, remapPair{old: c.nid, new: rep})
		}

		if len(remap) == 0 {
			return
		}
		sub := func(v uint16) uint16 {
			for _, p := range remap {
				if v == p.old {
					return p.new
				}
			}
			return v
		}
		for _, bid := range f.rpo[hdrRPO:] {
			if !dominates(hdrID, bid) {
				continue
			}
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
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					nd.arg0 = sub(nd.arg0)
					nd.arg1 = sub(nd.arg1)
					nd.arg2 = sub(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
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
			if f.nodes[p.valID].dead || f.nodes[p.valID].op != irPhi {
				continue
			}
			for k := uint16(0); k < p.inCount; k++ {
				inp := &f.phiInputs[p.inStart+uint32(k)]
				inp.val = sub(inp.val)
			}
		}
	}

	// Bit-exact modular linear addressing strength reduction:
	// Pattern 1: invBase + ((iv + invOff) << s2)          -> ptr_phi += (step << s2)
	// Pattern 2: invBase + ((invOff + (iv << s1)) << s2)  -> ptr_phi += (step << (s1+s2))
	// 100% bit-exact in modular 32/64-bit arithmetic (zero overflow assumption!).
	if hasInnerLoop || len(hdr.phis) >= 11 || len(f.nodes) >= railIRMaxNodes-24 {
		return
	}
	type addrCand struct {
		nid     uint16
		iv      ivInfo
		invBase uint16
		invOff  uint16
		s1      uint8
		s2      uint8
		stride  int64
	}
	maxAddrCands := 12 - len(hdr.phis)
	if maxAddrCands > 3 {
		maxAddrCands = 3
	}
	// Build fast set of nodes used as irLoad/irStore addresses in the loop (for s2==0 invBase+iv SR).
	var memAddrUsed []bool
	mMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mMark)
	if len(hdr.phis) <= 8 && f.opFlags&irFlagMem != 0 {
		for ri := hdrRPO; ri <= endRPO; ri++ {
			b := &f.blocks[f.rpo[ri]]
			if b.loopDepth < hdr.loopDepth || !dominates(hdrID, f.rpo[ri]) {
				continue
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if !nd.dead && (nd.op == irLoad || nd.op == irStore) && nd.sub&irMemFlagMask == 0 && nd.arg0 != railIRNoVal && int(nd.arg0) < len(f.nodes) {
					if memAddrUsed == nil {
						memAddrUsed = irArenaMake[bool](f.tmpArena, len(f.nodes))
					}
					memAddrUsed[nd.arg0] = true
				}
			}
		}
	}
	var aCands []addrCand
	for ri := hdrRPO; ri <= endRPO && len(aCands) < maxAddrCands; ri++ {
		bid := f.rpo[ri]
		b := &f.blocks[bid]
		if b.loopDepth < hdr.loopDepth || !dominates(hdrID, bid) {
			continue
		}
		for _, nid := range b.nodes {
			if len(aCands) >= maxAddrCands {
				break
			}
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irI32Add && nd.op != irI64Add) {
				continue
			}
			is64 := nd.op == irI64Add
			shlOp := irI32Shl
			addOp := irI32Add
			if is64 {
				shlOp = irI64Shl
				addOp = irI64Add
			}
			var invBase, scaledID uint16 = railIRNoVal, railIRNoVal
			if isInv(nd.arg0) && !f.nodes[nd.arg0].op.isConst() && !isInv(nd.arg1) {
				invBase, scaledID = nd.arg0, nd.arg1
			} else if isInv(nd.arg1) && !f.nodes[nd.arg1].op.isConst() && !isInv(nd.arg0) {
				invBase, scaledID = nd.arg1, nd.arg0
			} else {
				continue
			}
			var invOff uint16 = railIRNoVal
			var s1, s2 uint8
			var ivID uint16 = railIRNoVal
			scNd := &f.nodes[scaledID]
			if !scNd.dead && scNd.op == shlOp && f.nodes[scNd.arg1].op.isConst() {
				sh2 := uint8(f.nodes[scNd.arg1].imm64 & 31)
				if is64 {
					sh2 = uint8(f.nodes[scNd.arg1].imm64 & 63)
				}
				if sh2 == 0 || sh2 > 8 {
					continue
				}
				s2 = sh2
				inNd := &f.nodes[scNd.arg0]
				if !inNd.dead && inNd.op == addOp {
					var varPart uint16 = railIRNoVal
					if isInv(inNd.arg0) && !isInv(inNd.arg1) {
						invOff, varPart = inNd.arg0, inNd.arg1
					} else if isInv(inNd.arg1) && !isInv(inNd.arg0) {
						invOff, varPart = inNd.arg1, inNd.arg0
					} else {
						continue
					}
					ivID = varPart
					vpNd := &f.nodes[varPart]
					if !vpNd.dead && vpNd.op == shlOp && f.nodes[vpNd.arg1].op.isConst() {
						sh := uint8(f.nodes[vpNd.arg1].imm64 & 31)
						if is64 {
							sh = uint8(f.nodes[vpNd.arg1].imm64 & 63)
						}
						if sh > 0 && sh+s2 <= 11 {
							s1 = sh
							ivID = vpNd.arg0
						}
					}
				} else {
					// Direct invBase + (iv << s2) (no inner invOff).
					ivID = scNd.arg0
				}
			} else if memAddrUsed != nil && int(nid) < len(memAddrUsed) && memAddrUsed[nid] {
				// Direct invBase + iv feeding a memory load/store (e.g. byte/struct scan).
				ivID = scaledID
			} else {
				continue
			}
			for _, iv := range ivs {
				if iv.phiID != ivID || (is64 != (iv.typ == mtI64)) {
					continue
				}
				stride := iv.step << (s1 + s2)
				absStride := stride
				if absStride < 0 {
					absStride = -absStride
				}
				if absStride == 0 || absStride > 4095 {
					continue
				}
				aCands = append(aCands, addrCand{
					nid: nid, iv: iv, invBase: invBase, invOff: invOff,
					s1: s1, s2: s2, stride: stride,
				})
				break
			}
		}
	}
	if len(aCands) == 0 {
		return
	}
	if !neonChecked {
		if f.isNeonArrayVectorizable(hdrID) || f.isNeonIndexedCopyLoop(hdrID) || f.isNeonConstFillLoop(hdrID) || f.isNeonMapLoop(hdrID) || f.isNeonReduceDAGLoop(hdrID) || f.isNeonF64x2DotLoop(hdrID) {
			return
		}
	}
	type aRemapPair struct{ old, new uint16 }
	var aRemapBuf [4]aRemapPair
	aRemap := aRemapBuf[:0]
	for _, c := range aCands {
		if len(f.nodes) >= railIRMaxNodes-10 {
			break
		}
		is64 := c.iv.typ == mtI64
		constOp, addOp, shlOp := irConstI32, irI32Add, irI32Shl
		if is64 {
			constOp, addOp, shlOp = irConstI64, irI64Add, irI64Shl
		}
		var initAddr uint16
		if c.invOff == railIRNoVal {
			curInit := c.iv.initVal
			if f.nodes[curInit].op.isConst() && f.nodes[curInit].imm64 == 0 {
				initAddr = c.invBase
			} else {
				term := curInit
				if c.s2 > 0 {
					cS2 := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{op: constOp, typ: c.iv.typ, imm64: uint64(c.s2), block: preID, physReg: regNone, homeSlot: railIRNoSlot, remat: true})
					pre.nodes = append(pre.nodes, cS2)
					scaledInit := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{op: shlOp, typ: c.iv.typ, arg0: curInit, arg1: cS2, arg2: railIRNoVal, block: preID, physReg: regNone, homeSlot: railIRNoSlot})
					pre.nodes = append(pre.nodes, scaledInit)
					term = scaledInit
				}
				initAddr = uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{op: addOp, typ: c.iv.typ, arg0: c.invBase, arg1: term, arg2: railIRNoVal, block: preID, physReg: regNone, homeSlot: railIRNoSlot})
				pre.nodes = append(pre.nodes, initAddr)
			}
		} else {
			curInit := c.iv.initVal
			if f.nodes[curInit].op.isConst() && f.nodes[curInit].imm64 == 0 {
				curInit = c.invOff
			} else {
				if c.s1 > 0 {
					cS1 := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{op: constOp, typ: c.iv.typ, imm64: uint64(c.s1), block: preID, physReg: regNone, homeSlot: railIRNoSlot, remat: true})
					pre.nodes = append(pre.nodes, cS1)
					shID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{op: shlOp, typ: c.iv.typ, arg0: curInit, arg1: cS1, arg2: railIRNoVal, block: preID, physReg: regNone, homeSlot: railIRNoSlot})
					pre.nodes = append(pre.nodes, shID)
					curInit = shID
				}
				sumID := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{op: addOp, typ: c.iv.typ, arg0: c.invOff, arg1: curInit, arg2: railIRNoVal, block: preID, physReg: regNone, homeSlot: railIRNoSlot})
				pre.nodes = append(pre.nodes, sumID)
				curInit = sumID
			}
			cS2 := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{op: constOp, typ: c.iv.typ, imm64: uint64(c.s2), block: preID, physReg: regNone, homeSlot: railIRNoSlot, remat: true})
			pre.nodes = append(pre.nodes, cS2)
			scaledInit := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{op: shlOp, typ: c.iv.typ, arg0: curInit, arg1: cS2, arg2: railIRNoVal, block: preID, physReg: regNone, homeSlot: railIRNoSlot})
			pre.nodes = append(pre.nodes, scaledInit)
			initAddr = uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{op: addOp, typ: c.iv.typ, arg0: c.invBase, arg1: scaledInit, arg2: railIRNoVal, block: preID, physReg: regNone, homeSlot: railIRNoSlot})
			pre.nodes = append(pre.nodes, initAddr)
		}

		var strideBits uint64
		if is64 {
			strideBits = uint64(c.stride)
		} else {
			strideBits = uint64(uint32(int32(c.stride)))
		}
		cStride := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{op: constOp, typ: c.iv.typ, imm64: strideBits, block: preID, physReg: regNone, homeSlot: railIRNoSlot, remat: true})
		pre.nodes = append(pre.nodes, cStride)

		aPhi := uint16(len(f.nodes))
		aNext := aPhi + 1
		phiIdx := uint16(len(f.phis))
		inStart := uint32(len(f.phiInputs))
		f.phiInputs = append(f.phiInputs,
			irPhiInput{pred: preID, val: initAddr},
			irPhiInput{pred: c.iv.backPred, val: aNext},
		)
		f.nodes = append(f.nodes, irNode{
			op: irPhi, typ: c.iv.typ, arg0: phiIdx, arg1: railIRNoVal, arg2: railIRNoVal,
			block: hdrID, physReg: regNone, homeSlot: railIRNoSlot,
		})
		f.phis = append(f.phis, irPhiDesc{
			valID:   aPhi,
			local:   0xFFFF,
			typ:     c.iv.typ,
			block:   hdrID,
			inStart: inStart,
			inCount: 2,
			inCap:   2,
		})
		hdr.phis = append(hdr.phis, aPhi)

		f.nodes = append(f.nodes, irNode{
			op: addOp, typ: c.iv.typ, arg0: aPhi, arg1: cStride, arg2: railIRNoVal,
			block: c.iv.updBlk, physReg: regNone, homeSlot: railIRNoSlot,
		})
		ub := &f.blocks[c.iv.updBlk]
		insPos := len(ub.nodes)
		for i, id := range ub.nodes {
			if id == c.iv.nextID {
				insPos = i + 1
				break
			}
		}
		newUB := make([]uint16, 0, len(ub.nodes)+1)
		newUB = append(newUB, ub.nodes[:insPos]...)
		newUB = append(newUB, aNext)
		newUB = append(newUB, ub.nodes[insPos:]...)
		ub.nodes = newUB

		f.nodes[c.nid].dead = true
		aRemap = append(aRemap, aRemapPair{old: c.nid, new: aPhi})
	}
	if len(aRemap) == 0 {
		return
	}
	subA := func(v uint16) uint16 {
		for _, p := range aRemap {
			if v == p.old {
				return p.new
			}
		}
		return v
	}
	for _, bid := range f.rpo[hdrRPO:] {
		if !dominates(hdrID, bid) {
			continue
		}
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			b.termCond = subA(b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					f.extraArgs[nd.arg0+k] = subA(f.extraArgs[nd.arg0+k])
				}
				if nd.op == irCallIndirect {
					nd.arg2 = subA(nd.arg2)
				}
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
				nd.arg0 = subA(nd.arg0)
				nd.arg1 = subA(nd.arg1)
				nd.arg2 = subA(nd.arg2)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
			case irLoad:
				nd.arg0 = subA(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = subA(nd.arg2)
				}
			case irStore:
				nd.arg0 = subA(nd.arg0)
				nd.arg1 = subA(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					nd.arg2 = subA(nd.arg2)
				}
			default:
				nd.arg0 = subA(nd.arg0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					nd.arg1 = subA(nd.arg1)
				}
			}
		}
	}
	for pi := range f.phis {
		p := &f.phis[pi]
		if f.nodes[p.valID].dead || f.nodes[p.valID].op != irPhi {
			continue
		}
		for k := uint16(0); k < p.inCount; k++ {
			inp := &f.phiInputs[p.inStart+uint32(k)]
			inp.val = subA(inp.val)
		}
	}
}

// promoteLoopHostPtrIVs promotes ascending i32 pointer induction variables
// p = phi(pInit, p + stride) into 64-bit host pointers X_p = X26 + UXTW(p)
// when unconditional header memory accesses prove p + stride cannot wrap
// 32-bit unsigned. Eliminates per-iteration ADD X16, X26, W_p, UXTW!
func (f *irFunc) promoteLoopHostPtrIVs(
	hdrID, preID uint16,
	hdrRPO, endRPO int,
	memBelow4GiB bool,
	dominates func(a, b uint16) bool,
) {
	hdr := &f.blocks[hdrID]
	if len(hdr.phis) == 0 || len(f.nodes) >= railIRMaxNodes-32 {
		return
	}
	neonChecked := false
	tmpMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(tmpMark)
	var inLoop []bool
	ensureInLoop := func() {
		if inLoop != nil {
			return
		}
		inLoop = irArenaMake[bool](f.tmpArena, len(f.blocks))
		for ri := hdrRPO; ri <= endRPO; ri++ {
			bid := f.rpo[ri]
			if f.blocks[bid].loopDepth >= hdr.loopDepth && dominates(hdrID, bid) {
				inLoop[bid] = true
			}
		}
	}

	var xLimitCache map[uint16]uint16
	promoted := 0
	for _, p := range hdr.phis {
		if promoted >= 4 || len(f.nodes) >= railIRMaxNodes-32 {
			break
		}
		pnd := &f.nodes[p]
		if pnd.dead || pnd.typ != mtI32 {
			continue
		}
		pd := &f.phis[pnd.arg0]
		if pd.inCount != 2 {
			continue
		}
		ins := f.phiInputs[pd.inStart : pd.inStart+2]
		var preInIdx int = -1
		var pInit, pNext uint16 = railIRNoVal, railIRNoVal
		if ins[0].pred == preID {
			preInIdx = 0
			pInit, pNext = ins[0].val, ins[1].val
		} else if ins[1].pred == preID {
			preInIdx = 1
			pInit, pNext = ins[1].val, ins[0].val
		} else {
			continue
		}
		if pInit == railIRNoVal || pNext == railIRNoVal || pNext == p {
			continue
		}
		nextNd := &f.nodes[pNext]
		if nextNd.dead || nextNd.op != irI32Add || nextNd.arg0 != p || nextNd.arg1 == railIRNoVal {
			continue
		}
		strideNd := &f.nodes[nextNd.arg1]
		if strideNd.op != irConstI32 {
			continue
		}
		stride := int32(strideNd.imm64)
		if stride <= 0 || stride > 4095 {
			continue
		}
		ensureInLoop()
		backPred := ins[1-preInIdx].pred
		if !inLoop[backPred] || !inLoop[nextNd.block] {
			continue
		}

		// Quick header/body pre-check before full-function use scan: require an
		// unconditional load/store on p in hdr (or single-pred bodyBlk dominating
		// backPred for while-loops) that satisfies non-wraparound.
		hasHdrMemUse := false
		var maxHdrEnd uint64
		scanUncondBlk := func(blk *irBlock) {
			for _, nid := range blk.nodes {
				nd := &f.nodes[nid]
				if !nd.dead && (nd.op == irLoad || nd.op == irStore) &&
					nd.arg0 == p && (nd.op == irLoad || nd.arg1 != p) &&
					nd.sub&irMemFlagMask == 0 && irArm64OffEncodable(nd.sub, nd.imm32) {
					hasHdrMemUse = true
					endOff := uint64(nd.imm32) + uint64(irMemSizeBytes(nd.sub))
					if endOff > maxHdrEnd {
						maxHdrEnd = endOff
					}
				}
			}
		}
		scanUncondBlk(hdr)
		if !hasHdrMemUse && hdr.term == irTermBranch {
			var bodyBlk uint16 = railIRNoBlock
			if hdr.succ0 != railIRNoBlock && inLoop[hdr.succ0] && hdr.succ0 != hdrID &&
				len(f.blocks[hdr.succ0].preds) == 1 && f.blocks[hdr.succ0].preds[0] == hdrID &&
				dominates(hdr.succ0, backPred) {
				bodyBlk = hdr.succ0
			} else if hdr.succ1 != railIRNoBlock && inLoop[hdr.succ1] && hdr.succ1 != hdrID &&
				len(f.blocks[hdr.succ1].preds) == 1 && f.blocks[hdr.succ1].preds[0] == hdrID &&
				dominates(hdr.succ1, backPred) {
				bodyBlk = hdr.succ1
			}
			if bodyBlk != railIRNoBlock {
				scanUncondBlk(&f.blocks[bodyBlk])
			}
		}
		if !hasHdrMemUse || (!memBelow4GiB && maxHdrEnd <= uint64(stride)) {
			continue
		}
		if !neonChecked {
			neonChecked = true
			if f.isNeonArrayVectorizable(hdrID) || f.isNeonMapLoop(hdrID) || f.isNeonIndexedCopyLoop(hdrID) || f.isNeonReduceDAGLoop(hdrID) || f.isNeonF64x2DotLoop(hdrID) {
				return
			}
		}

		// Verify EVERY use of p and pNext across blocks dominated by hdrID.
		valid := true
		var memUses []uint16
		type cmpUse struct {
			nid      uint16
			other    uint16
			otherRHS bool
		}
		var cmpUses []cmpUse
		type addOffUse struct {
			nid uint16
			off uint32
		}
		var addUses []addOffUse

		checkSuccPhis := func(succ uint16) bool {
			if succ == railIRNoBlock {
				return true
			}
			sb := &f.blocks[succ]
			for _, pnid := range sb.phis {
				if f.nodes[pnid].dead {
					continue
				}
				opd := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < opd.inCount; k++ {
					inp := f.phiInputs[opd.inStart+uint32(k)]
					if inp.val == p || inp.val == pNext {
						if pnid == p && inp.val == pNext && inLoop[inp.pred] {
							continue
						}
						return false
					}
				}
			}
			return true
		}

		for _, bid := range f.rpo[hdrRPO:] {
			if !dominates(hdrID, bid) {
				continue
			}
			b := &f.blocks[bid]
			if b.termCond == p || b.termCond == pNext {
				valid = false
				break
			}
			switch b.term {
			case irTermJump:
				if !checkSuccPhis(b.succ0) {
					valid = false
				}
			case irTermBranch:
				if !checkSuccPhis(b.succ0) || !checkSuccPhis(b.succ1) {
					valid = false
				}
			case irTermBrTable:
				if !checkSuccPhis(b.succ0) {
					valid = false
				} else {
					prevT := b.succ0
					for k := uint32(0); k < b.tableCount; k++ {
						t := f.tableTargets[b.tableStart+k]
						if t == prevT || t == b.succ0 {
							continue
						}
						prevT = t
						if !checkSuccPhis(t) {
							valid = false
							break
						}
					}
				}
			}
			if !valid {
				break
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nid == pNext {
					continue
				}
				usesP := false
				usesPNext := false
				switch nd.op {
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						av := f.extraArgs[nd.arg0+k]
						if av == p {
							usesP = true
						} else if av == pNext {
							usesPNext = true
						}
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					if nd.arg0 == p || nd.arg1 == p || nd.arg2 == p {
						usesP = true
					}
					if nd.arg0 == pNext || nd.arg1 == pNext || nd.arg2 == pNext {
						usesPNext = true
					}
				case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
				default:
					if nd.arg0 == p {
						usesP = true
					} else if nd.arg0 == pNext {
						usesPNext = true
					}
					if nd.arg1 != railIRNoVal && nd.op != irLoad && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irCopy && nd.op != irHostBase {
						if nd.arg1 == p {
							usesP = true
						} else if nd.arg1 == pNext {
							usesPNext = true
						}
					}
				}
				if !usesP && !usesPNext {
					continue
				}
				if !inLoop[bid] {
					valid = false
					break
				}
				if (usesP != usesPNext) && (nd.op == irLoad || nd.op == irStore) &&
					((usesP && nd.arg0 == p && (nd.op == irLoad || nd.arg1 != p)) ||
						(usesPNext && nd.arg0 == pNext && (nd.op == irLoad || nd.arg1 != pNext))) &&
					nd.sub&irMemFlagMask == 0 && irArm64OffEncodable(nd.sub, nd.imm32) {
					memUses = append(memUses, nid)
					if usesP && bid == hdrID {
						hasHdrMemUse = true
						endOff := uint64(nd.imm32) + uint64(irMemSizeBytes(nd.sub))
						if endOff > maxHdrEnd {
							maxHdrEnd = endOff
						}
					}
					continue
				}
				if usesP && !usesPNext && nd.op == irI32Add && len(addUses) < 4 {
					var cOff uint32
					okAdd := false
					if nd.arg0 == p && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 {
						cOff = uint32(f.nodes[nd.arg1].imm64)
						okAdd = true
					} else if nd.arg1 == p && nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irConstI32 {
						cOff = uint32(f.nodes[nd.arg0].imm64)
						okAdd = true
					}
					if okAdd && cOff > 0 && ((memBelow4GiB && uint64(cOff) <= uint64(stride)) || uint64(cOff) < maxHdrEnd) {
						addUses = append(addUses, addOffUse{nid: nid, off: cOff})
						continue
					}
				}
				if nd.op == irI32LtU || nd.op == irI32LeU || nd.op == irI32GtU || nd.op == irI32GeU || nd.op == irI32Eq || nd.op == irI32Ne {
					if usesP && usesPNext {
						valid = false
						break
					}
					var other uint16
					var otherRHS bool
					if nd.arg0 == p || nd.arg0 == pNext {
						other, otherRHS = nd.arg1, true
					} else {
						other, otherRHS = nd.arg0, false
					}
					if other != railIRNoVal && other != p && other != pNext &&
						f.nodes[other].block != hdrID && dominates(f.nodes[other].block, preID) {
						cmpUses = append(cmpUses, cmpUse{nid: nid, other: other, otherRHS: otherRHS})
						continue
					}
				}
				valid = false
				break
			}
			if !valid {
				break
			}
		}
		if !valid || !hasHdrMemUse || (!memBelow4GiB && maxHdrEnd <= uint64(stride)) {
			continue
		}
		// If p feeds irI32Add(p, const C) struct-field offset nodes, verify every use of
		// each add node is a safe in-loop load/store whose folded offset is ARM64-encodable.
		type foldedAddMem struct {
			memNID uint16
			addOff uint32
		}
		var foldedMems []foldedAddMem
		if len(addUses) > 0 {
			for _, au := range addUses {
				aid := au.nid
				for _, bid := range f.rpo[hdrRPO:] {
					if !dominates(hdrID, bid) {
						continue
					}
					b := &f.blocks[bid]
					if b.termCond == aid {
						valid = false
						break
					}
					checkAddSuccPhis := func(succ uint16) bool {
						if succ == railIRNoBlock {
							return true
						}
						for _, pnid := range f.blocks[succ].phis {
							if f.nodes[pnid].dead {
								continue
							}
							opd := &f.phis[f.nodes[pnid].arg0]
							for k := uint16(0); k < opd.inCount; k++ {
								if f.phiInputs[opd.inStart+uint32(k)].val == aid {
									return false
								}
							}
						}
						return true
					}
					switch b.term {
					case irTermJump:
						if !checkAddSuccPhis(b.succ0) {
							valid = false
						}
					case irTermBranch:
						if !checkAddSuccPhis(b.succ0) || !checkAddSuccPhis(b.succ1) {
							valid = false
						}
					case irTermBrTable:
						if !checkAddSuccPhis(b.succ0) {
							valid = false
						} else {
							prevT := b.succ0
							for k := uint32(0); k < b.tableCount; k++ {
								t := f.tableTargets[b.tableStart+k]
								if t == prevT || t == b.succ0 {
									continue
								}
								prevT = t
								if !checkAddSuccPhis(t) {
									valid = false
									break
								}
							}
						}
					}
					if !valid {
						break
					}
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if nd.dead || nid == aid {
							continue
						}
						usesA := false
						switch nd.op {
						case irCall, irCallIndirect:
							for k := uint16(0); k < nd.arg1; k++ {
								if f.extraArgs[nd.arg0+k] == aid {
									usesA = true
									break
								}
							}
							if nd.op == irCallIndirect && nd.arg2 == aid {
								usesA = true
							}
						case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
							usesA = nd.arg0 == aid || nd.arg1 == aid || nd.arg2 == aid
						case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
						default:
							if nd.arg0 == aid {
								usesA = true
							}
							if nd.arg1 != railIRNoVal && nd.op != irLoad && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irCopy && nd.op != irHostBase && nd.arg1 == aid {
								usesA = true
							}
						}
						if !usesA {
							continue
						}
						if !inLoop[bid] {
							valid = false
							break
						}
						if (nd.op == irLoad || nd.op == irStore) && nd.arg0 == aid && (nd.op == irLoad || nd.arg1 != aid) &&
							nd.sub&irMemFlagMask == 0 && uint64(nd.imm32)+uint64(au.off) <= 0xFFFFFFFF &&
							irArm64OffEncodable(nd.sub, nd.imm32+au.off) {
							foldedMems = append(foldedMems, foldedAddMem{memNID: nid, addOff: au.off})
							continue
						}
						valid = false
						break
					}
					if !valid {
						break
					}
				}
				if !valid {
					break
				}
			}
			if !valid {
				continue
			}
		}
		if len(f.nodes)+4+len(cmpUses) >= railIRMaxNodes {
			continue
		}

		// Promote p to 64-bit host pointer X_p = X26 + UXTW(p).
		xInitID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op: irHostBase, typ: mtI64, sub: 1, arg0: pInit, arg1: railIRNoVal,
			block: preID, physReg: regNone, homeSlot: railIRNoSlot,
		})
		f.blocks[preID].nodes = append(f.blocks[preID].nodes, xInitID)

		f.nodes[p].typ = mtI64
		f.phis[f.nodes[p].arg0].typ = mtI64
		f.phiInputs[pd.inStart+uint32(preInIdx)].val = xInitID

		cStrideID := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op: irConstI64, typ: mtI64, imm64: uint64(stride), remat: true,
			block: nextNd.block, physReg: regNone, homeSlot: railIRNoSlot,
		})
		f.blocks[nextNd.block].nodes = append(f.blocks[nextNd.block].nodes, cStrideID)
		f.nodes[pNext].op = irI64Add
		f.nodes[pNext].typ = mtI64
		f.nodes[pNext].arg1 = cStrideID

		for _, mid := range memUses {
			f.nodes[mid].sub |= irMemHostBaseFlag
		}
		for _, fm := range foldedMems {
			f.nodes[fm.memNID].arg0 = p
			f.nodes[fm.memNID].imm32 += fm.addOff
			f.nodes[fm.memNID].sub |= irMemHostBaseFlag
		}
		for _, au := range addUses {
			f.nodes[au.nid].dead = true
		}
		for _, cu := range cmpUses {
			if xLimitCache == nil {
				xLimitCache = make(map[uint16]uint16, 4)
			}
			xOther, ok := xLimitCache[cu.other]
			if !ok {
				xOther = uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op: irHostBase, typ: mtI64, sub: 1, arg0: cu.other, arg1: railIRNoVal,
					block: preID, physReg: regNone, homeSlot: railIRNoSlot,
				})
				f.blocks[preID].nodes = append(f.blocks[preID].nodes, xOther)
				xLimitCache[cu.other] = xOther
			}
			cn := &f.nodes[cu.nid]
			switch cn.op {
			case irI32LtU:
				cn.op = irI64LtU
			case irI32LeU:
				cn.op = irI64LeU
			case irI32GtU:
				cn.op = irI64GtU
			case irI32GeU:
				cn.op = irI64GeU
			case irI32Eq:
				cn.op = irI64Eq
			case irI32Ne:
				cn.op = irI64Ne
			}
			if cu.otherRHS {
				cn.arg1 = xOther
			} else {
				cn.arg0 = xOther
			}
		}
		promoted++
	}
}

// splitCallFreeLoopExits inserts an irCopy at the unique exit block of any
// call-free loop (in a function that has calls elsewhere) for loop-defined
// values that are used outside the loop. This breaks their live ranges at the
// loop exit so they stay in caller-saved registers inside the hot loop instead
// of being forced into the small callee-saved pool or spilled!
func (f *irFunc) promoteBlockHostBases(guardMode bool) {
	if !guardMode {
		return
	}
	// 1. Entry-block irHostBase promotion for i32 base pointers (irParam, shadow-stack
	// pointer irI32Sub/irI32Add, irGlobalGet, irLoad) used >= 4 times with encodable
	// non-zero offsets across the function. Rewrites both non-zero and zero-offset uses
	// so the original i32 pointer dies immediately in block 0 when it has no other uses.
	if len(f.blocks) > 0 {
		entry := &f.blocks[0]
		var paramIDs [12]uint16
		var memUses [12]int
		var zeroUses [12]int
		var otherUses [12]int
		nParams := 0
		var minParamID uint16 = railIRNoVal
		var maxParamID uint16
		for _, nid := range entry.nodes {
			nd := &f.nodes[nid]
			if nd.typ == mtI32 && !nd.dead && nParams < len(paramIDs) &&
				(nd.op == irParam || nd.op == irI32Sub || nd.op == irI32Add || nd.op == irGlobalGet || nd.op == irLoad) {
				paramIDs[nParams] = nid
				if nid < minParamID {
					minParamID = nid
				}
				if nid > maxParamID {
					maxParamID = nid
				}
				nParams++
			}
		}
		if nParams > 0 {
			findParam := func(v uint16) int {
				if v < minParamID || v > maxParamID {
					return -1
				}
				for i := 0; i < nParams; i++ {
					if paramIDs[i] == v {
						return i
					}
				}
				return -1
			}
			for _, bid := range f.rpo {
				b := &f.blocks[bid]
				if b.termCond != railIRNoVal {
					if pi := findParam(b.termCond); pi >= 0 {
						otherUses[pi]++
					}
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
						continue
					}
					switch nd.op {
					case irLoad:
						if pi := findParam(nd.arg0); pi >= 0 {
							if nd.sub&irMemFlagMask == 0 && nd.imm32 > 0 && irArm64OffEncodable(nd.sub, nd.imm32) {
								memUses[pi]++
							} else if nd.sub&irMemFlagMask == 0 && nd.imm32 == 0 {
								zeroUses[pi]++
							} else {
								otherUses[pi]++
							}
						}
					case irStore:
						if pi := findParam(nd.arg0); pi >= 0 {
							if nd.sub&irMemFlagMask == 0 && nd.imm32 > 0 && irArm64OffEncodable(nd.sub, nd.imm32) {
								memUses[pi]++
							} else if nd.sub&irMemFlagMask == 0 && nd.imm32 == 0 {
								zeroUses[pi]++
							} else {
								otherUses[pi]++
							}
						}
						if pi := findParam(nd.arg1); pi >= 0 {
							otherUses[pi]++
						}
					case irCall, irCallIndirect:
						for k := uint16(0); k < nd.arg1; k++ {
							if pi := findParam(f.extraArgs[nd.arg0+k]); pi >= 0 {
								otherUses[pi]++
							}
						}
					case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
						if pi := findParam(nd.arg0); pi >= 0 {
							otherUses[pi]++
						}
						if pi := findParam(nd.arg1); pi >= 0 {
							otherUses[pi]++
						}
						if pi := findParam(nd.arg2); pi >= 0 {
							otherUses[pi]++
						}
					default:
						if pi := findParam(nd.arg0); pi >= 0 {
							otherUses[pi]++
						}
						if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
							if pi := findParam(nd.arg1); pi >= 0 {
								otherUses[pi]++
							}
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
					if idx := findParam(f.phiInputs[p.inStart+uint32(k)].val); idx >= 0 {
						otherUses[idx]++
					}
				}
			}
			var promoted [12]uint16
			nProm := 0
			for i := 0; i < nParams; i++ {
				if memUses[i] >= 4 && (!f.hasAnyCall || otherUses[i] == 0) && nProm < 4 && len(f.nodes) < railIRMaxNodes-1 {
					hbID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irHostBase, typ: mtI64, arg0: paramIDs[i], arg1: railIRNoVal,
						block: 0, physReg: regNone, homeSlot: railIRNoSlot,
					})
					promoted[i] = hbID
					nProm++
				}
			}
			if nProm > 0 {
				// Insert each irHostBase immediately after its defining node in block 0,
				// EXCEPT for irParam nodes: all irParam nodes are materialized together
				// in emitStandardEntry before any block-0 instruction runs, so placing an
				// irHostBase between two irParams would let linear-scan regalloc expire an
				// earlier irParam before a later irParam and assign them the same register.
				// Defer irParam host-bases until right after the last irParam in entry.nodes.
				lastParamIdx := -1
				for idx, nid := range entry.nodes {
					if f.nodes[nid].op == irParam {
						lastParamIdx = idx
					}
				}
				newEntry := make([]uint16, 0, len(entry.nodes)+nProm)
				var paramHBs [4]uint16
				nParamHBs := 0
				for idx, nid := range entry.nodes {
					newEntry = append(newEntry, nid)
					if f.nodes[nid].op == irParam {
						if pi := findParam(nid); pi >= 0 && promoted[pi] != 0 {
							paramHBs[nParamHBs] = promoted[pi]
							nParamHBs++
						}
						if idx == lastParamIdx {
							for k := 0; k < nParamHBs; k++ {
								newEntry = append(newEntry, paramHBs[k])
							}
						}
					} else if pi := findParam(nid); pi >= 0 && promoted[pi] != 0 {
						newEntry = append(newEntry, promoted[pi])
					}
				}
				entry.nodes = newEntry
				// Rewrite all matching offset (and zero-offset) loads/stores across the function.
				for _, bid := range f.rpo {
					b := &f.blocks[bid]
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if !nd.dead && (nd.op == irLoad || nd.op == irStore) && nd.sub&irMemFlagMask == 0 && (nd.imm32 == 0 || irArm64OffEncodable(nd.sub, nd.imm32)) {
							if pi := findParam(nd.arg0); pi >= 0 && promoted[pi] != 0 {
								nd.arg0 = promoted[pi]
								nd.sub |= irMemHostBaseFlag
							}
						}
					}
				}
			}
		}
	}
	type ptrTrack struct {
		addrV       uint16
		firstIdx    int
		uses        int
		interleaved bool
	}
	type promoteCand struct {
		addrV    uint16
		firstIdx int
		hbID     uint16
	}
	pbMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(pbMark)
	tracked := irArenaCap[ptrTrack](f.tmpArena, 16)
	cands := irArenaCap[promoteCand](f.tmpArena, 4)
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		// Materializing extra host bases in very large blocks creates
		// overlapping GP live ranges with hundreds of memory operations.
		if (f.hasAnyLoop && b.loopDepth == 0) || len(b.nodes) < 3 || len(b.nodes) > 256 {
			continue
		}
		tracked = tracked[:0]
		curX16 := railIRNoVal
		if !guardMode {
			hasCall := false
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if !nd.dead && (nd.op == irCall || nd.op == irCallIndirect || nd.op == irGCV6StructAlloc || nd.op == irGCV6ArrayAlloc) {
					hasCall = true
					break
				}
			}
			if hasCall {
				// Without guardMode, a call may execute memory.grow and relocate linMemReg (X26).
				continue
			}
		}
		for idx, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if (nd.op == irLoad || nd.op == irStore) && nd.sub&irMemFlagMask == 0 && nd.imm32 > 0 && !f.nodes[nd.arg0].op.isConst() {
				if irArm64OffEncodable(nd.sub, nd.imm32) {
					var pt *ptrTrack
					for ti := range tracked {
						if tracked[ti].addrV == nd.arg0 {
							pt = &tracked[ti]
							break
						}
					}
					if pt == nil {
						tracked = append(tracked, ptrTrack{addrV: nd.arg0, firstIdx: idx, uses: 1})
					} else {
						pt.uses++
						if curX16 != nd.arg0 {
							pt.interleaved = true
						}
					}
					curX16 = nd.arg0
					continue
				}
			}
			// Ops that clobber X16 in the emitter break contiguity.
			switch nd.op {
			case irCall, irCallIndirect, irGlobalGet, irGlobalSet, irMemCopy, irMemFill,
				irI32DivS, irI32DivU, irI32RemS, irI32RemU,
				irI64DivS, irI64DivU, irI64RemS, irI64RemU:
				curX16 = railIRNoVal
			}
		}
		if len(tracked) == 0 {
			continue
		}
		// Pick up to 4 interleaved pointers in deterministic block order.
		cands = cands[:0]
		for ti := range tracked {
			pt := &tracked[ti]
			if pt.uses >= 2 && pt.interleaved {
				if len(cands) < 4 && len(f.nodes) < railIRMaxNodes-1 {
					hbID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irHostBase, typ: mtI64, arg0: pt.addrV, arg1: railIRNoVal,
						block: bid, physReg: regNone, homeSlot: railIRNoSlot,
					})
					cands = append(cands, promoteCand{addrV: pt.addrV, firstIdx: pt.firstIdx, hbID: hbID})
				}
			}
		}
		if len(cands) == 0 {
			continue
		}
		newNodes := irArenaCap[uint16](f.arena, len(b.nodes)+len(cands))
		ci := 0
		for idx, nid := range b.nodes {
			if ci < len(cands) && cands[ci].firstIdx == idx {
				newNodes = append(newNodes, cands[ci].hbID)
				ci++
			}
			nd := &f.nodes[nid]
			if !nd.dead && (nd.op == irLoad || nd.op == irStore) && nd.sub&irMemFlagMask == 0 && nd.imm32 > 0 {
				for _, c := range cands {
					if c.addrV == nd.arg0 {
						if irArm64OffEncodable(nd.sub, nd.imm32) {
							nd.arg0 = c.hbID
							nd.sub |= irMemHostBaseFlag
						}
						break
					}
				}
			}
			newNodes = append(newNodes, nid)
		}
		b.nodes = newNodes
	}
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
				if !nd.dead && (nd.op == irCall || nd.op == irCallIndirect || nd.op == irGCV6StructAlloc || nd.op == irGCV6ArrayAlloc) {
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
					case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
						countInv(nd.arg0)
						countInv(nd.arg1)
						countInv(nd.arg2)
					case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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
						isGCRef: f.nodes[v].isGCRef, refKind: f.nodes[v].refKind,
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
						case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
							remapInv(&nd.arg0)
							remapInv(&nd.arg1)
							remapInv(&nd.arg2)
						case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					markOutsideUse(nd.arg0)
					markOutsideUse(nd.arg1)
					markOutsideUse(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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
				isGCRef: f.nodes[v].isGCRef, refKind: f.nodes[v].refKind,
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
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					remap(&nd.arg0)
					remap(&nd.arg1)
					remap(&nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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
	if len(f.raIdom) != nBlocks {
		if cap(f.raIdom) < nBlocks {
			f.raIdom = irArenaMakeNoZero[int](f.arena, nBlocks)
		} else {
			f.raIdom = f.raIdom[:nBlocks]
		}
		idom := f.raIdom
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
	}
	idom := f.raIdom
	domIn, domOut := f.buildDomTimes(idom)
	dominates := func(a, b uint16) bool {
		ia := domIn[a]
		return ia != 0 && ia <= domIn[b] && domOut[b] <= domOut[a]
	}

	// Dominator-based CSE for immutable/idempotent WasmGC v6 metadata ops
	// (irGCV6AsNonNull, irGCV6Decode, irGCV6ArrayLen, and payload addr+8).
	// Unifying dominated duplicates BEFORE loop hoisting lets LICM hoist one
	// shared base/len/payload out of loops and lets elimGCV6BoundsChecks match
	// a single canonical arrLen SSA value across all blocks.
	f.cseDominatedGCV6Metadata(domIn, domOut)

	tmpMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(tmpMark)
	reachEpoch := irArenaMake[uint32](f.tmpArena, nBlocks)
	var curReach uint32
	bfsQ := irArenaCap[uint16](f.tmpArena, max(64, nBlocks))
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
		// Find unique post-loop exit block (all loop exits from hdr-dominated blocks must target exitBlk).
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
		// Verify every predecessor of exitBlk is inside L and dominated by hdrID,
		// so preID strictly dominates both L and exitBlk.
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

		// Compute reachFromExit (BFS from exitBlk).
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

		// Mark values used or defined inside L, and compute exact lower bound on
		// simultaneously live registers inside L (loop Phis + loop-invariant outer uses).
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
					if irIsFPBank(nd.typ) {
						usedOuterFP++
					} else {
						usedOuterGP++
					}
				}
			}
		}
		for ri := hdrRPO; ri <= endRPO; ri++ {
			b := &f.blocks[f.rpo[ri]]
			if b.termCond != railIRNoVal {
				markInLoop(b.termCond)
			}
			for _, nid := range b.phis {
				if f.nodes[nid].dead {
					continue
				}
				inLoopEpoch[nid] = curNodeEpoch
				if ri == hdrRPO {
					if irIsFPBank(f.nodes[nid].typ) {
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
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					markInLoop(nd.arg0)
					markInLoop(nd.arg1)
					markInLoop(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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

		// Collect outer values (defined before hdrRPO, not used inside L) that are
		// used in blocks reachable from exitBlk. Block any value that has a
		// reachable use NOT dominated by exitBlk (e.g. an outer loop header).
		candList = candList[:0]
		noteReachUse := func(domExit bool, v uint16) {
			if v == railIRNoVal || int(v) >= nNodes || inLoopEpoch[v] == curNodeEpoch {
				return
			}
			nd := &f.nodes[v]
			if nd.dead || nd.op.isConst() || !nd.op.hasResult() || nd.op == irHostConstBase || (f.hasGCAlloc && nd.isGCRef) {
				return
			}
			vr := rpoIdx[nd.block]
			if vr < 0 || vr > preRPO {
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
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					noteReachUse(domExit, nd.arg0)
					noteReachUse(domExit, nd.arg1)
					noteReachUse(domExit, nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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
		// Check Phi inputs whose predecessor is reachable from exitBlk.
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
				if irIsFPBank(f.nodes[v].typ) {
					fpCands = append(fpCands, v)
				} else {
					gpCands = append(gpCands, v)
				}
			}
		}
		var toSplit []uint16
		// Only split when simultaneously live values across L exceed comfortable register pressure.
		if len(gpCands) > 0 && loopGPPhis+usedOuterGP+len(gpCands) > 16 {
			toSplit = append(toSplit, gpCands...)
		}
		if len(fpCands) > 0 && loopFPPhis+usedOuterFP+len(fpCands) > 20 {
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

			rlSub := uint8(0)
			rlImm := uint64(0)
			origV := v
			for steps := 0; steps < 6 && origV != railIRNoVal && int(origV) < len(f.nodes); steps++ {
				on := &f.nodes[origV]
				if on.op == irCopy {
					origV = on.arg0
					continue
				}
				if on.op == irReloadGap && on.sub == 1 {
					rlSub = 1
					rlImm = on.imm64
					break
				}
				if on.op == irReloadGap && on.sub == 2 {
					origV = uint16(on.imm64)
					continue
				}
				break
			}
			if rlSub == 0 && origV != railIRNoVal && int(origV) < len(f.nodes) {
				if f.nodes[origV].op == irConstI32 {
					rlSub = 1
					rlImm = f.nodes[origV].imm64
				} else {
					rlSub = 2
					rlImm = uint64(origV)
				}
			}
			reloadID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irReloadGap, typ: f.nodes[v].typ, sub: rlSub, arg0: railIRNoVal, arg1: railIRNoVal,
				imm32: slot, imm64: rlImm, block: exitBlk, physReg: regNone, homeSlot: railIRNoSlot,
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
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					remap(&nd.arg0)
					remap(&nd.arg1)
					remap(&nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irUnreachable, irNop:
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
		for _, bid := range f.rpo {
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

// markPreRegAllocFusions marks single-use same-block pure nodes (constant shifts
// feeding ALU, compares feeding Select/Branch, i32.and feeding Branch) as fused
// BEFORE register allocation so they consume zero registers/spill slots and their
// operands' live ranges extend cleanly to the consumer across arbitrary distance.
// foldSignedOverflowChecks fuses explicit signed add/sub overflow checks into
// hardware ADDS/SUBS + B.VS/B.VC.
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
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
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
			case irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irGCV6TypeHeader, irGCV6RefFunc, irGCV6StructAlloc:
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
		// after b<0 folded to 0) so the underlying compare fuses into b.cond or adds+b.vs.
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
		//   i32.ne([i32.wrap](i64.shr_u/s(x, 32)), i32.shr_s(i32.wrap(x), 31))
		// into i64.ne(x, i64.extend_i32_s(i32.wrap(x))) (1-insn `cmp x, w, sxtw` on arm64).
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
		// of irI32Or directly to y, eliminating cmp #0 + cset ne.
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

func (f *irFunc) markPreRegAllocFusions() {
	n := len(f.nodes)
	if cap(f.fused) < n {
		f.fused = irArenaMake[bool](f.arena, n+64)[:n]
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
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
				if nd.arg0 != railIRNoVal && int(nd.arg0) < n {
					useCount[nd.arg0]++
				}
				if nd.arg1 != railIRNoVal && int(nd.arg1) < n {
					useCount[nd.arg1]++
				}
				if nd.arg2 != railIRNoVal && int(nd.arg2) < n {
					useCount[nd.arg2]++
				}
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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
	if len(f.phis) > 0 {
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
	isConstShift := func(v uint16, is64 bool) bool {
		if v == railIRNoVal || int(v) >= n || useCount[v] != 1 || f.fused[v] {
			return false
		}
		sn := &f.nodes[v]
		if sn.dead || sn.arg1 == railIRNoVal || int(sn.arg1) >= n || hasFusedInput(sn) {
			return false
		}
		if !is64 {
			return (sn.op == irI32Shl || sn.op == irI32ShrU || sn.op == irI32ShrS) && f.nodes[sn.arg1].op == irConstI32
		}
		return (sn.op == irI64Shl || sn.op == irI64ShrU || sn.op == irI64ShrS) && f.nodes[sn.arg1].op == irConstI64
	}
	// isConstRot matches single-use constant rotates (ROTR/ROTL) which AArch64
	// logical ALU ops (AND/ORR/EOR) can fuse via RegShiftROR in 1 instruction.
	isConstRot := func(v uint16, is64 bool) bool {
		if v == railIRNoVal || int(v) >= n || useCount[v] != 1 || f.fused[v] {
			return false
		}
		sn := &f.nodes[v]
		if sn.dead || hasFusedInput(sn) {
			return false
		}
		if !is64 {
			if sn.op != irI32Rotr && sn.op != irI32Rotl {
				return false
			}
			return sn.arg0 != railIRNoVal && int(sn.arg0) < n && !f.nodes[sn.arg0].op.isConst() &&
				sn.arg1 != railIRNoVal && int(sn.arg1) < n && f.nodes[sn.arg1].op == irConstI32
		}
		if sn.op != irI64Rotr && sn.op != irI64Rotl {
			return false
		}
		return sn.arg0 != railIRNoVal && int(sn.arg0) < n && !f.nodes[sn.arg0].op.isConst() &&
			sn.arg1 != railIRNoVal && int(sn.arg1) < n && f.nodes[sn.arg1].op == irConstI64
	}
	// isFusableMul matches single-use non-constant multiplies for non-adjacent MADD/MSUB.
	isFusableMul := func(v uint16, is64, allowWidened bool) bool {
		if v == railIRNoVal || int(v) >= n || useCount[v] != 1 || f.fused[v] {
			return false
		}
		mn := &f.nodes[v]
		if mn.dead {
			return false
		}
		if !is64 {
			if mn.op != irI32Mul || hasFusedInput(mn) {
				return false
			}
		} else {
			if mn.op != irI64Mul || (!allowWidened && hasFusedInput(mn)) {
				return false
			}
		}
		if mn.arg0 == railIRNoVal || int(mn.arg0) >= n || mn.arg1 == railIRNoVal || int(mn.arg1) >= n {
			return false
		}
		if f.nodes[mn.arg0].op.isConst() || f.nodes[mn.arg1].op.isConst() {
			return false
		}
		return true
	}
	isBitNot := func(v uint16, is64 bool) bool {
		if v == railIRNoVal || int(v) >= n || useCount[v] != 1 || f.fused[v] {
			return false
		}
		sn := &f.nodes[v]
		if sn.dead || sn.arg0 == railIRNoVal || sn.arg1 == railIRNoVal || hasFusedInput(sn) {
			return false
		}
		if !is64 {
			if sn.op != irI32Xor {
				return false
			}
			return (f.nodes[sn.arg1].op == irConstI32 && uint32(f.nodes[sn.arg1].imm64) == 0xFFFFFFFF && !f.nodes[sn.arg0].op.isConst()) ||
				(f.nodes[sn.arg0].op == irConstI32 && uint32(f.nodes[sn.arg0].imm64) == 0xFFFFFFFF && !f.nodes[sn.arg1].op.isConst())
		}
		if sn.op != irI64Xor {
			return false
		}
		return (f.nodes[sn.arg1].op == irConstI64 && f.nodes[sn.arg1].imm64 == ^uint64(0) && !f.nodes[sn.arg0].op.isConst()) ||
			(f.nodes[sn.arg0].op == irConstI64 && f.nodes[sn.arg0].imm64 == ^uint64(0) && !f.nodes[sn.arg1].op.isConst())
	}

	// Track per-block call epoch so we never stretch a fusion across an intervening call.
	isU32Widen := func(v uint16, reqUses uint16) bool {
		if v == railIRNoVal || int(v) >= n || useCount[v] != reqUses || f.fused[v] {
			return false
		}
		wn := &f.nodes[v]
		if wn.dead || hasFusedInput(wn) || wn.arg0 == railIRNoVal || f.nodes[wn.arg0].op.isConst() {
			return false
		}
		if wn.op == irI64ExtendI32U {
			return true
		}
		if wn.op == irI64And && wn.arg1 != railIRNoVal && f.nodes[wn.arg1].op == irConstI64 && f.nodes[wn.arg1].imm64 == 0xFFFFFFFF {
			return true
		}
		return false
	}
	isKnownU32 := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= n {
			return false
		}
		wn := &f.nodes[v]
		if wn.dead {
			return false
		}
		switch wn.op {
		case irI64ExtendI32U:
			return true
		case irI64ShrU:
			return wn.arg1 != railIRNoVal && f.nodes[wn.arg1].op == irConstI64 && (f.nodes[wn.arg1].imm64&63) >= 32
		case irI64And:
			return wn.arg1 != railIRNoVal && f.nodes[wn.arg1].op == irConstI64 && f.nodes[wn.arg1].imm64 <= 0xFFFFFFFF
		case irLoad:
			sub := wn.sub &^ irMemFlagMask
			return sub == irMemI8U || sub == irMemI16U || sub == irMemI32U
		case irConstI64:
			return wn.imm64 <= 0xFFFFFFFF
		}
		return false
	}
	isS32Widen := func(v uint16, reqUses uint16) bool {
		if v == railIRNoVal || int(v) >= n || useCount[v] != reqUses || f.fused[v] {
			return false
		}
		wn := &f.nodes[v]
		return !wn.dead && wn.op == irI64ExtendI32S && !hasFusedInput(wn) && wn.arg0 != railIRNoVal && !f.nodes[wn.arg0].op.isConst()
	}

	if cap(f.raDefEpoch) < n {
		f.raDefEpoch = irArenaMake[uint16](f.arena, n)
	} else {
		f.raDefEpoch = f.raDefEpoch[:n]
		clear(f.raDefEpoch)
	}
	defEpoch := f.raDefEpoch
	isIntCmp := func(v, bid, epoch uint16) bool {
		if v == railIRNoVal || int(v) >= n || f.fused[v] || useCount[v] != 1 {
			return false
		}
		cn := &f.nodes[v]
		return !cn.dead && cn.block == bid && defEpoch[v] == epoch && ((cn.op >= irI32Eq && cn.op <= irI64GeU) || cn.op == irI32Eqz || cn.op == irI64Eqz) && !hasFusedInput(cn)
	}
	isCmpLeaf := func(v, bid, epoch uint16) bool {
		if isIntCmp(v, bid, epoch) {
			return true
		}
		if v == railIRNoVal || int(v) >= n || f.fused[v] || useCount[v] != 1 {
			return false
		}
		cn := &f.nodes[v]
		return !cn.dead && cn.block == bid && defEpoch[v] == epoch && cn.op >= irF32Eq && cn.op <= irF64Ge && !hasFusedInput(cn)
	}
	isTestAndEqzLeaf := func(v, bid, epoch uint16) bool {
		if v == railIRNoVal || int(v) >= n || f.fused[v] || useCount[v] != 1 {
			return false
		}
		cn := &f.nodes[v]
		if cn.dead || cn.block != bid || defEpoch[v] != epoch || cn.arg0 == railIRNoVal || int(cn.arg0) >= n || !f.fused[cn.arg0] {
			return false
		}
		an := &f.nodes[cn.arg0]
		return (cn.op == irI32Eqz && an.op == irI32And) || (cn.op == irI64Eqz && an.op == irI64And)
	}
	var canCmpChain func(v, bid, epoch uint16, depth int) bool
	canCmpChain = func(v, bid, epoch uint16, depth int) bool {
		if isCmpLeaf(v, bid, epoch) || (depth > 0 && isTestAndEqzLeaf(v, bid, epoch)) {
			return true
		}
		if depth >= 8 || v == railIRNoVal || int(v) >= n || f.fused[v] || useCount[v] != 1 {
			return false
		}
		cn := &f.nodes[v]
		if cn.dead || cn.block != bid || defEpoch[v] != epoch || (cn.op != irI32Or && cn.op != irI32And) || hasFusedInput(cn) {
			return false
		}
		// Keep float FCCMP chains short (<=2 chained FCCMPs) so deep 5-way float
		// predicates don't serialize on NZCV flags.
		if depth >= 2 && cn.arg1 != railIRNoVal && int(cn.arg1) < n && f.nodes[cn.arg1].op >= irF32Eq && f.nodes[cn.arg1].op <= irF64Ge {
			return false
		}
		if canCmpChain(cn.arg0, bid, epoch, depth+1) && isCmpLeaf(cn.arg1, bid, epoch) {
			return true
		}
		if isTestAndEqzLeaf(cn.arg1, bid, epoch) && isCmpLeaf(cn.arg0, bid, epoch) {
			cn.arg0, cn.arg1 = cn.arg1, cn.arg0
			return true
		}
		return false
	}
	var markCmpChain func(v uint16)
	markCmpChain = func(v uint16) {
		f.fused[v] = true
		cn := &f.nodes[v]
		if cn.op == irI32Or || cn.op == irI32And {
			markCmpChain(cn.arg0)
			f.fused[cn.arg1] = true
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		epoch := uint16(1)
		isNearNode := func(v uint16, ni int) bool {
			lo := ni - 4
			if lo < 0 {
				lo = 0
			}
			for k := ni - 1; k >= lo; k-- {
				if b.nodes[k] == v {
					return true
				}
			}
			return false
		}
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
			case irSelect:
				c := nd.arg2
				if c != railIRNoVal && int(c) < n && !f.fused[c] && useCount[c] == 1 && f.nodes[c].block == bid && defEpoch[c] == epoch {
					cn := &f.nodes[c]
					if cn.op.isCompare() && !hasFusedInput(cn) {
						f.fused[c] = true
					} else if (cn.op == irI32Or || cn.op == irI32And) && canCmpChain(c, bid, epoch, 0) {
						markCmpChain(c)
					}
				}
				// CINC fusion: select(x + 1, x, c) or select(x, x + 1, c) -> CSINC d, x, x, cc.
				if (nd.typ == mtI32 || nd.typ == mtI64) && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
					isAdd1Of := func(addID, baseID uint16) bool {
						if int(addID) >= n || f.fused[addID] || useCount[addID] != 1 {
							return false
						}
						an := &f.nodes[addID]
						if an.dead || an.block != bid || defEpoch[addID] != epoch || hasFusedInput(an) {
							return false
						}
						if nd.typ == mtI32 && an.op == irI32Add {
							return (an.arg0 == baseID && an.arg1 != railIRNoVal && f.nodes[an.arg1].op == irConstI32 && f.nodes[an.arg1].imm64 == 1) ||
								(an.arg1 == baseID && an.arg0 != railIRNoVal && f.nodes[an.arg0].op == irConstI32 && f.nodes[an.arg0].imm64 == 1)
						}
						if nd.typ == mtI64 && an.op == irI64Add {
							return (an.arg0 == baseID && an.arg1 != railIRNoVal && f.nodes[an.arg1].op == irConstI64 && f.nodes[an.arg1].imm64 == 1) ||
								(an.arg1 == baseID && an.arg0 != railIRNoVal && f.nodes[an.arg0].op == irConstI64 && f.nodes[an.arg0].imm64 == 1)
						}
						return false
					}
					if isAdd1Of(nd.arg0, nd.arg1) && !f.nodes[nd.arg1].op.isConst() {
						f.fused[nd.arg0] = true
					} else if isAdd1Of(nd.arg1, nd.arg0) && !f.nodes[nd.arg0].op.isConst() {
						f.fused[nd.arg1] = true
					} else {
						// CSINV fusion: select(~y, x, c) or select(x, ~y, c) -> CSINV d, x, y, cc.
						isBitNot := func(notID uint16) bool {
							if int(notID) >= n || f.fused[notID] || useCount[notID] != 1 {
								return false
							}
							xn := &f.nodes[notID]
							if xn.dead || xn.block != bid || defEpoch[notID] != epoch || hasFusedInput(xn) {
								return false
							}
							if nd.typ == mtI32 && xn.op == irI32Xor {
								return (xn.arg1 != railIRNoVal && f.nodes[xn.arg1].op == irConstI32 && uint32(f.nodes[xn.arg1].imm64) == 0xFFFFFFFF && !f.nodes[xn.arg0].op.isConst()) ||
									(xn.arg0 != railIRNoVal && f.nodes[xn.arg0].op == irConstI32 && uint32(f.nodes[xn.arg0].imm64) == 0xFFFFFFFF && !f.nodes[xn.arg1].op.isConst())
							}
							if nd.typ == mtI64 && xn.op == irI64Xor {
								return (xn.arg1 != railIRNoVal && f.nodes[xn.arg1].op == irConstI64 && f.nodes[xn.arg1].imm64 == ^uint64(0) && !f.nodes[xn.arg0].op.isConst()) ||
									(xn.arg0 != railIRNoVal && f.nodes[xn.arg0].op == irConstI64 && f.nodes[xn.arg0].imm64 == ^uint64(0) && !f.nodes[xn.arg1].op.isConst())
							}
							return false
						}
						if isBitNot(nd.arg0) && !f.nodes[nd.arg1].op.isConst() {
							f.fused[nd.arg0] = true
						} else if isBitNot(nd.arg1) && !f.nodes[nd.arg0].op.isConst() {
							f.fused[nd.arg1] = true
						} else {
							// CSNEG fusion: select(0 - y, x, c) or select(x, 0 - y, c) -> CSNEG d, x, y, cc.
							isNeg := func(negID uint16) bool {
								if int(negID) >= n || f.fused[negID] || useCount[negID] != 1 {
									return false
								}
								sn := &f.nodes[negID]
								if sn.dead || sn.block != bid || defEpoch[negID] != epoch || hasFusedInput(sn) {
									return false
								}
								if nd.typ == mtI32 && sn.op == irI32Sub {
									return sn.arg0 != railIRNoVal && f.nodes[sn.arg0].op == irConstI32 && uint32(f.nodes[sn.arg0].imm64) == 0 && !f.nodes[sn.arg1].op.isConst()
								}
								if nd.typ == mtI64 && sn.op == irI64Sub {
									return sn.arg0 != railIRNoVal && f.nodes[sn.arg0].op == irConstI64 && f.nodes[sn.arg0].imm64 == 0 && !f.nodes[sn.arg1].op.isConst()
								}
								return false
							}
							if isNeg(nd.arg0) && !f.nodes[nd.arg1].op.isConst() {
								f.fused[nd.arg0] = true
							} else if isNeg(nd.arg1) && !f.nodes[nd.arg0].op.isConst() {
								f.fused[nd.arg1] = true
							}
						}
					}
				}
			case irI32Add:
				if nd.sub&irAluNeedOF != 0 {
					continue
				}
				if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch && isConstShift(nd.arg1, false) {
					f.fused[nd.arg1] = true
				} else if nd.arg0 != railIRNoVal && f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch && isConstShift(nd.arg0, false) {
					f.fused[nd.arg0] = true
				} else if nd.arg1 != railIRNoVal && nd.arg0 != railIRNoVal && !f.nodes[nd.arg0].op.isConst() && f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch && isNearNode(nd.arg1, ni) && isFusableMul(nd.arg1, false, false) {
					f.fused[nd.arg1] = true
				} else if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && !f.nodes[nd.arg1].op.isConst() && f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch && isNearNode(nd.arg0, ni) && isFusableMul(nd.arg0, false, false) {
					f.fused[nd.arg0] = true
				} else if isIntCmp(nd.arg1, bid, epoch) && nd.arg0 != railIRNoVal && !f.nodes[nd.arg0].op.isConst() {
					f.fused[nd.arg1] = true
				} else if isIntCmp(nd.arg0, bid, epoch) && nd.arg1 != railIRNoVal && !f.nodes[nd.arg1].op.isConst() {
					f.fused[nd.arg0] = true
				}
			case irI32And, irI32Or, irI32Xor:
				if nd.op == irI32Or && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && nd.arg0 != nd.arg1 &&
					f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch &&
					f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch &&
					isConstShift(nd.arg0, false) && isConstShift(nd.arg1, false) {
					s0, s1 := &f.nodes[nd.arg0], &f.nodes[nd.arg1]
					sh0, sh1 := uint8(s0.imm64), uint8(s1.imm64)
					if s0.arg1 != railIRNoVal {
						sh0 = uint8(f.nodes[s0.arg1].imm64) & 31
					}
					if s1.arg1 != railIRNoVal {
						sh1 = uint8(f.nodes[s1.arg1].imm64) & 31
					}
					if sh0 != 0 && sh1 != 0 && uint32(sh0)+uint32(sh1) == 32 &&
						((s0.op == irI32Shl && s1.op == irI32ShrU) || (s0.op == irI32ShrU && s1.op == irI32Shl)) &&
						!f.nodes[s0.arg0].op.isConst() && !f.nodes[s1.arg0].op.isConst() {
						f.fused[nd.arg0] = true
						f.fused[nd.arg1] = true
						break
					}
				}
				if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch && (isConstShift(nd.arg1, false) || (nd.arg0 != railIRNoVal && !f.nodes[nd.arg0].op.isConst() && isConstRot(nd.arg1, false))) {
					f.fused[nd.arg1] = true
				} else if nd.arg0 != railIRNoVal && f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch && (isConstShift(nd.arg0, false) || (nd.arg1 != railIRNoVal && !f.nodes[nd.arg1].op.isConst() && isConstRot(nd.arg0, false))) {
					f.fused[nd.arg0] = true
				} else if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch && isBitNot(nd.arg1, false) && nd.arg0 != railIRNoVal && !f.nodes[nd.arg0].op.isConst() {
					f.fused[nd.arg1] = true
				} else if nd.arg0 != railIRNoVal && f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch && isBitNot(nd.arg0, false) && nd.arg1 != railIRNoVal && !f.nodes[nd.arg1].op.isConst() {
					f.fused[nd.arg0] = true
				}
			case irI64Add:
				if nd.sub&irAluNeedOF != 0 {
					continue
				}
				if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch && isConstShift(nd.arg1, true) {
					f.fused[nd.arg1] = true
				} else if nd.arg0 != railIRNoVal && f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch && isConstShift(nd.arg0, true) {
					f.fused[nd.arg0] = true
				} else if nd.arg1 != railIRNoVal && nd.arg0 != railIRNoVal && !f.nodes[nd.arg0].op.isConst() && f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch && isNearNode(nd.arg1, ni) && isFusableMul(nd.arg1, true, false) {
					f.fused[nd.arg1] = true
				} else if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && !f.nodes[nd.arg1].op.isConst() && f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch && isNearNode(nd.arg0, ni) && isFusableMul(nd.arg0, true, false) {
					f.fused[nd.arg0] = true
				}
			case irI64And, irI64Or, irI64Xor:
				if nd.op == irI64Or && nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && nd.arg0 != nd.arg1 &&
					f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch &&
					f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch &&
					isConstShift(nd.arg0, true) && isConstShift(nd.arg1, true) {
					s0, s1 := &f.nodes[nd.arg0], &f.nodes[nd.arg1]
					sh0 := uint8(f.nodes[s0.arg1].imm64) & 63
					sh1 := uint8(f.nodes[s1.arg1].imm64) & 63
					if sh0 != 0 && sh1 != 0 && uint32(sh0)+uint32(sh1) == 64 &&
						((s0.op == irI64Shl && s1.op == irI64ShrU) || (s0.op == irI64ShrU && s1.op == irI64Shl)) &&
						!f.nodes[s0.arg0].op.isConst() && !f.nodes[s1.arg0].op.isConst() {
						f.fused[nd.arg0] = true
						f.fused[nd.arg1] = true
						break
					}
				}
				if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch && (isConstShift(nd.arg1, true) || (nd.arg0 != railIRNoVal && !f.nodes[nd.arg0].op.isConst() && isConstRot(nd.arg1, true))) {
					f.fused[nd.arg1] = true
				} else if nd.arg0 != railIRNoVal && f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch && (isConstShift(nd.arg0, true) || (nd.arg1 != railIRNoVal && !f.nodes[nd.arg1].op.isConst() && isConstRot(nd.arg0, true))) {
					f.fused[nd.arg0] = true
				} else if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch && isBitNot(nd.arg1, true) && nd.arg0 != railIRNoVal && !f.nodes[nd.arg0].op.isConst() {
					f.fused[nd.arg1] = true
				} else if nd.arg0 != railIRNoVal && f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch && isBitNot(nd.arg0, true) && nd.arg1 != railIRNoVal && !f.nodes[nd.arg1].op.isConst() {
					f.fused[nd.arg0] = true
				}
			case irI32Sub:
				if nd.sub&irAluNeedOF != 0 {
					continue
				}
				if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch && isConstShift(nd.arg1, false) {
					f.fused[nd.arg1] = true
				} else if nd.arg1 != railIRNoVal && nd.arg0 != railIRNoVal && !f.nodes[nd.arg0].op.isConst() && f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch && isNearNode(nd.arg1, ni) && isFusableMul(nd.arg1, false, false) {
					f.fused[nd.arg1] = true
				} else if isIntCmp(nd.arg0, bid, epoch) && isIntCmp(nd.arg1, bid, epoch) && nd.arg0 != nd.arg1 {
					c0, c1 := &f.nodes[nd.arg0], &f.nodes[nd.arg1]
					if c0.arg0 == c1.arg0 && c0.arg1 == c1.arg1 &&
						((c0.op == irI32GtS && c1.op == irI32LtS) || (c0.op == irI32LtS && c1.op == irI32GtS) ||
							(c0.op == irI32GtU && c1.op == irI32LtU) || (c0.op == irI32LtU && c1.op == irI32GtU) ||
							(c0.op == irI64GtS && c1.op == irI64LtS) || (c0.op == irI64LtS && c1.op == irI64GtS) ||
							(c0.op == irI64GtU && c1.op == irI64LtU) || (c0.op == irI64LtU && c1.op == irI64GtU)) {
						f.fused[nd.arg0] = true
						f.fused[nd.arg1] = true
					}
				}
			case irI64Sub:
				if nd.sub&irAluNeedOF != 0 {
					continue
				}
				if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch && isConstShift(nd.arg1, true) {
					f.fused[nd.arg1] = true
				} else if nd.arg1 != railIRNoVal && nd.arg0 != railIRNoVal && !f.nodes[nd.arg0].op.isConst() && f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch && isNearNode(nd.arg1, ni) && isFusableMul(nd.arg1, true, false) {
					f.fused[nd.arg1] = true
				}
			case irI32ShrU:
				// UBFX fusion: (x << s1) >>u s2 when s2 >= s1 && s2 > 0 -> UBFX d, x, #(s2-s1), #(32-s2).
				if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 &&
					f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch && isConstShift(nd.arg0, false) {
					s0 := &f.nodes[nd.arg0]
					if s0.op == irI32Shl && !f.nodes[s0.arg0].op.isConst() {
						sh1 := uint8(f.nodes[s0.arg1].imm64) & 31
						sh2 := uint8(f.nodes[nd.arg1].imm64) & 31
						if sh2 >= sh1 && sh2 > 0 {
							f.fused[nd.arg0] = true
						}
					}
				}
			case irI64ShrU:
				// UBFX fusion: (x << s1) >>u s2 when s2 >= s1 && s2 > 0 -> UBFX d, x, #(s2-s1), #(64-s2).
				if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI64 &&
					f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch && isConstShift(nd.arg0, true) {
					s0 := &f.nodes[nd.arg0]
					if s0.op == irI64Shl && !f.nodes[s0.arg0].op.isConst() {
						sh1 := uint8(f.nodes[s0.arg1].imm64) & 63
						sh2 := uint8(f.nodes[nd.arg1].imm64) & 63
						if sh2 >= sh1 && sh2 > 0 {
							f.fused[nd.arg0] = true
						}
					}
				}
			case irI64Mul:
				if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal {
					same0 := f.nodes[nd.arg0].block == bid && defEpoch[nd.arg0] == epoch
					same1 := f.nodes[nd.arg1].block == bid && defEpoch[nd.arg1] == epoch
					if nd.arg0 == nd.arg1 {
						if same0 && (isU32Widen(nd.arg0, 2) || isS32Widen(nd.arg0, 2)) {
							f.fused[nd.arg0] = true
						}
					} else if same0 && same1 && isS32Widen(nd.arg0, 1) && isS32Widen(nd.arg1, 1) {
						f.fused[nd.arg0] = true
						f.fused[nd.arg1] = true
					} else if same0 && isU32Widen(nd.arg0, 1) && isKnownU32(nd.arg1) {
						f.fused[nd.arg0] = true
						if same1 && isU32Widen(nd.arg1, 1) {
							f.fused[nd.arg1] = true
						}
					} else if same1 && isU32Widen(nd.arg1, 1) && isKnownU32(nd.arg0) {
						f.fused[nd.arg1] = true
					}
				}
			}
		}
		if b.term == irTermBranch && !b.termOvf && b.termCond != railIRNoVal && int(b.termCond) < n && !f.fused[b.termCond] {
			c := b.termCond
			cn := &f.nodes[c]
			if useCount[c] == 1 && cn.block == bid && defEpoch[c] == epoch {
				if !hasFusedInput(cn) {
					if (cn.op == irI32Or || cn.op == irI32And) && canCmpChain(c, bid, epoch, 0) {
						markCmpChain(c)
					} else if cn.op == irI32Eqz && cn.arg0 != railIRNoVal && int(cn.arg0) < n &&
						!f.fused[cn.arg0] && useCount[cn.arg0] == 1 && f.nodes[cn.arg0].block == bid && defEpoch[cn.arg0] == epoch &&
						f.nodes[cn.arg0].op == irSelect && f.nodes[cn.arg0].typ == mtI32 && !hasFusedInput(&f.nodes[cn.arg0]) &&
						(f.nodes[f.nodes[cn.arg0].arg0].op == irConstI32) != (f.nodes[f.nodes[cn.arg0].arg1].op == irConstI32) {
						f.fused[cn.arg0] = true
						f.fused[c] = true
					} else if cn.op.isCompare() || cn.op == irI32And {
						f.fused[c] = true
					} else if cn.op == irSelect && cn.typ == mtI32 && cn.arg0 != railIRNoVal && cn.arg1 != railIRNoVal && cn.arg2 != railIRNoVal {
						a0c := f.nodes[cn.arg0].op == irConstI32
						a1c := f.nodes[cn.arg1].op == irConstI32
						if a0c != a1c {
							if a1c && f.nodes[cn.arg1].imm64 == 0 && !f.fused[cn.arg2] && isIntCmp(cn.arg0, bid, epoch) {
								f.fused[cn.arg0] = true
							}
							f.fused[c] = true
						}
					}
				}
			}
		}
	}
}

func (f *irFunc) runRegAlloc(calleeSavedGP, calleeSavedFP, excludeGP regMask, calleeClobbers []calleeClobberSummary, calleeSavedABI bool, roModGlobals map[uint32]Reg, guardMode, fastTier bool) error {
	raTmpMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(raTmpMark)
	// Ensure every node (including ones synthesized by IR opt passes) starts
	// with unallocated register and spill slot sentinels.
	for i := range f.nodes {
		f.nodes[i].physReg = regNone
		f.nodes[i].homeSlot = railIRNoSlot
	}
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
	hasBulkOrGrow := false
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
			if nd.op == irMemCopy || nd.op == irMemFill || nd.op == irMemGrow {
				hasBulkOrGrow = true
			}
			if nd.op == irCall || nd.op == irCallIndirect {
				cgp := ^regMask(0)
				cfp := ^regMask(0)
				tgt := -1
				if nd.op == irCall {
					tgt = int(nd.imm32)
				} else if int64(nd.imm64) >= 0 {
					tgt = int(int64(nd.imm64))
				}
				if tgt >= 0 && tgt < len(calleeClobbers) && calleeClobbers[tgt].valid && !(nd.op == irCall && nd.sub == 1) {
					var argGP, argFP regMask
					nGP, nFP := 0, 0
					if nd.op == irCall && nd.sub == 1 {
						continue
					}
					nArgs := nd.arg1
					if nd.op == irCallIndirect {
						nArgs--
					}
					for ai := uint16(0); ai < nArgs; ai++ {
						if irIsFPBank(f.nodes[f.extraArgs[nd.arg0+ai]].typ) {
							argFP = argFP.add(Reg(nFP))
							nFP++
						} else {
							argGP = argGP.add(Reg(nGP))
							nGP++
						}
					}
					if nd.typ != mtNone {
						if irIsFPBank(nd.typ) {
							argFP = argFP.add(0)
						} else {
							argGP = argGP.add(0)
						}
					}
					cgp = calleeClobbers[tgt].gp | argGP
					cfp = calleeClobbers[tgt].fp | argFP
				}
				if calleeSavedABI {
					cgp &^= calleeSavedGP
					if !f.hasV128 {
						cfp &^= calleeSavedFP
					}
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
	if !fastTier || f.hasGCAlloc {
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
				if fn.op == irSelect && fn.arg2 != railIRNoVal {
					scanFusedCross(bid, fn.arg2)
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
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					scanCrossUse(bid, nd.arg0)
					scanCrossUse(bid, nd.arg1)
					scanCrossUse(bid, nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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
					irI64Clz, irI64Ctz, irI64Popcnt, irPrefixXor,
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
					irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64, irV128Unary:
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
	denseLiveness := f.hasGCAlloc || (!fastTier && nCross > 0 && bsLen <= maxDenseLivenessWords)
	allocU64 := func(buf *[]uint64, n int) []uint64 {
		if cap(*buf) < n {
			*buf = irArenaMake[uint64](f.arena, n)
		} else {
			*buf = (*buf)[:n]
			clear(*buf)
		}
		return *buf
	}
	var liveIn, liveOut []uint64
	if denseLiveness {
		liveIn = allocU64(&f.raLiveIn, bsLen)
		liveOut = allocU64(&f.raLiveOut, bsLen)
	} else {
		f.raLiveIn = nil
		f.raLiveOut = nil
	}
	if denseLiveness {
		// Compact CSR of CrossIDs defined in each block (replaces dense nBlocks*crossWords
		// blkDef and blkUse bitsets, cutting liveness allocation by 50%).
		if cap(f.raDefStart) < nBlocks+1 {
			f.raDefStart = irArenaMake[uint32](f.tmpArena, nBlocks+1)
		} else {
			f.raDefStart = f.raDefStart[:nBlocks+1]
			clear(f.raDefStart)
		}
		defStart := f.raDefStart
		for _, v := range crossToVal {
			defStart[int(f.nodes[v].block)+1]++
		}
		for i := 1; i <= nBlocks; i++ {
			defStart[i] += defStart[i-1]
		}
		if cap(f.raDefCross) < len(crossToVal) {
			f.raDefCross = irArenaMakeNoZero[uint16](f.tmpArena, len(crossToVal))
		} else {
			f.raDefCross = f.raDefCross[:len(crossToVal)]
		}
		defCross := f.raDefCross
		if cap(f.raDefCursor) < nBlocks {
			f.raDefCursor = irArenaMakeNoZero[uint32](f.tmpArena, nBlocks)
		} else {
			f.raDefCursor = f.raDefCursor[:nBlocks]
		}
		defCursor := f.raDefCursor
		copy(defCursor, defStart[:nBlocks])
		for c, v := range crossToVal {
			db := f.nodes[v].block
			defCross[defCursor[db]] = uint16(c)
			defCursor[db]++
		}
		for _, u := range crossUses {
			bid := int(u >> 16)
			c := int(u & 0xFFFF)
			liveIn[bid*crossWords+c>>6] |= 1 << (uint(c) & 63)
		}
		for _, u := range phiLiveOuts {
			pred := int(u >> 16)
			c := int(u & 0xFFFF)
			liveOut[pred*crossWords+c>>6] |= 1 << (uint(c) & 63)
		}

		// Fixed-point backward liveness in reverse RPO order with dirty-block filtering.
		tmpOut := irArenaMake[uint64](f.tmpArena, crossWords)
		if cap(f.raDirtyBlk) < nBlocks {
			f.raDirtyBlk = irArenaMake[bool](f.tmpArena, nBlocks)
			f.raNextDirty = irArenaMake[bool](f.tmpArena, nBlocks)
		} else {
			f.raDirtyBlk = f.raDirtyBlk[:nBlocks]
			f.raNextDirty = f.raNextDirty[:nBlocks]
			clear(f.raNextDirty)
		}
		dirty := f.raDirtyBlk
		nextDirty := f.raNextDirty
		for _, bid := range f.rpo {
			dirty[bid] = true
		}
		for iter := 0; iter < 32; iter++ {
			changed := false
			for ri := len(f.rpo) - 1; ri >= 0; ri-- {
				bid := f.rpo[ri]
				if !dirty[bid] {
					continue
				}
				dirty[bid] = false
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
				inChanged := false
				ds, de := defStart[bid], defStart[int(bid)+1]
				if ds == de {
					for w := 0; w < crossWords; w++ {
						nv := liveIn[bo+w] | liveOut[bo+w]
						if nv != liveIn[bo+w] {
							liveIn[bo+w] = nv
							inChanged = true
						}
					}
				} else {
					copy(tmpOut, liveOut[bo:bo+crossWords])
					for _, c := range defCross[ds:de] {
						tmpOut[c>>6] &^= 1 << (c & 63)
					}
					for w := 0; w < crossWords; w++ {
						nv := liveIn[bo+w] | tmpOut[w]
						if nv != liveIn[bo+w] {
							liveIn[bo+w] = nv
							inChanged = true
						}
					}
				}
				if inChanged {
					changed = true
					for _, p := range b.preds {
						rp := rpoIdx[p]
						if rp >= 0 {
							if rp < ri {
								dirty[p] = true
							} else {
								nextDirty[p] = true
							}
						}
					}
				}
			}
			if !changed {
				break
			}
			dirty, nextDirty = nextDirty, dirty
			clear(nextDirty)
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
		if irIsFPBank(nd.typ) {
			if (fpP >= 2 || (fpP == 0 && !hasBulkOrGrow)) && fpP < len(fpArgRegs) {
				hintRegOf[i] = fpArgRegs[fpP]
			}
			fpP++
		} else {
			if (gpP >= 2 || (gpP == 0 && !hasBulkOrGrow)) && gpP < len(intArgRegs) {
				hintRegOf[i] = intArgRegs[gpP]
			}
			gpP++
		}
	}
	// Compute exact natural-loop effective depth (effDepth[bid]): blocks inside
	// a loop that can only reach return/trap/outer-exit without ever reaching a
	// backedge execute at most once per outer iteration, so they get effDepth=0
	// (or their enclosing loop's depth) instead of inflating cold error values.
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
			if fn.op == irSelect && fn.arg2 != railIRNoVal {
				useOp(fn.arg2, p, w)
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
	if denseLiveness && !f.hasGCAlloc && len(f.rpo) >= 4 {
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
			if !hasBulkOrGrow && b.term == irTermReturn && int(b.termCond) < nNodes {
				rn := &f.nodes[b.termCond]
				if !rn.dead && !rn.op.isConst() && hintRegOf[b.termCond] == regNone {
					if irIsFPBank(rn.typ) {
						hintRegOf[b.termCond] = 0
					} else {
						hintRegOf[b.termCond] = X0
					}
				}
			}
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
				if !hasBulkOrGrow && nd.typ != mtNone && hintRegOf[nid] == regNone {
					if irIsFPBank(nd.typ) {
						hintRegOf[nid] = 0
					} else {
						hintRegOf[nid] = X0
					}
				}
				if !isTrimmedCold && !(nd.op == irCall && nd.sub == 1) {
					nArgs := nd.arg1
					if nd.op == irCallIndirect {
						nArgs--
					}
					gpA, fpA := 0, 0
					for j := uint16(0); j < nArgs; j++ {
						av := f.extraArgs[nd.arg0+j]
						if int(av) >= nNodes || f.nodes[av].op.isConst() {
							if int(av) < nNodes && irIsFPBank(f.nodes[av].typ) {
								fpA++
							} else {
								gpA++
							}
							continue
						}
						if irIsFPBank(f.nodes[av].typ) {
							if (fpA >= 2 || (fpA == 0 && !hasBulkOrGrow)) && fpA < len(fpArgRegs) && hintRegOf[av] == regNone {
								hintRegOf[av] = fpArgRegs[fpA]
							}
							fpA++
						} else {
							if (gpA >= 2 || (gpA == 0 && !hasBulkOrGrow)) && gpA < len(intArgRegs) && hintRegOf[av] == regNone {
								hintRegOf[av] = intArgRegs[gpA]
							}
							gpA++
						}
					}
				}
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
				useOp(nd.arg0, usePos, w)
				useOp(nd.arg1, usePos, w)
				useOp(nd.arg2, usePos, w)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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
				irI64Clz, irI64Ctz, irI64Popcnt, irPrefixXor,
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
				irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64, irV128Unary:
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
		// Sparse O(N) SSA loop-lifetime extension: any value defined before a loop
		// header (or any backedge target) H and used inside loop H must remain live
		// through the loop's end.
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
					// lo = first i with spans[i].startPos > vs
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
						// r = first i in [lo, nSpans) with spans[i].startPos > ve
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
	// Storing only the ~5-25 live values per call site instead of a dense
	// (callSites * nNodes/64) bitset matrix eliminates ~30% of compile allocations!
	var csLiveVals []uint16
	var csLiveOff, csLiveEnd []uint32
	var csExtra map[int][]uint16
	var valCrossCall []bool
	var valClobGP, valClobFP []regMask
	if len(f.callSites) > 0 {
		if cap(f.raValCrossCall) < nNodes {
			f.raValCrossCall = irArenaMake[bool](f.tmpArena, nNodes)
		} else {
			f.raValCrossCall = f.raValCrossCall[:nNodes]
			clear(f.raValCrossCall)
		}
		valCrossCall = f.raValCrossCall
		if cap(f.raValClobGP) < nNodes {
			f.raValClobGP = irArenaMake[regMask](f.tmpArena, nNodes)
		} else {
			f.raValClobGP = f.raValClobGP[:nNodes]
			clear(f.raValClobGP)
		}
		valClobGP = f.raValClobGP
		if cap(f.raValClobFP) < nNodes {
			f.raValClobFP = irArenaMake[regMask](f.tmpArena, nNodes)
		} else {
			f.raValClobFP = f.raValClobFP[:nNodes]
			clear(f.raValClobFP)
		}
		valClobFP = f.raValClobFP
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
			if cap(f.raCSLiveOff) < nCS {
				f.raCSLiveOff = irArenaMake[uint32](f.tmpArena, nCS)
				f.raCSLiveEnd = irArenaMake[uint32](f.tmpArena, nCS)
			} else {
				f.raCSLiveOff = f.raCSLiveOff[:nCS]
				f.raCSLiveEnd = f.raCSLiveEnd[:nCS]
			}
			csLiveOff = f.raCSLiveOff
			csLiveEnd = f.raCSLiveEnd
			if cap(f.raCSLiveVals) < nCS*16 {
				f.raCSLiveVals = irArenaCap[uint16](f.tmpArena, max(64, nCS*32))
			}
			csLiveVals = f.raCSLiveVals[:0]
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
					case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
						setCur(nd.arg0)
						setCur(nd.arg1)
						setCur(nd.arg2)
					case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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
						irI64Clz, irI64Ctz, irI64Popcnt, irPrefixXor,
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
						irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64, irV128Unary:
						setCur(nd.arg0)
					default:
						setCur(nd.arg0)
						if nd.arg1 != railIRNoVal {
							setCur(nd.arg1)
						}
					}
				}
			}
			f.raCSLiveVals = csLiveVals
		}
	}
	csHasVal := func(ci int, v uint16) bool {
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

	// High-fanout GEP base promotion: when a depth-0 GP value `base` (e.g. a
	// struct pointer or shadow-stack pointer) feeds >= 3 long-lived `add/sub(base, imm)`
	// offsets, extend `base`'s lifetime across its children and boost its weight so
	// `base` stays in a register while spilled children become zero-slot RematDependent!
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
		immOK := false
		if nd.op == irI32Add || nd.op == irI32Sub {
			d32 := int32(cNd.imm64)
			if nd.op == irI32Sub {
				d32 = -d32
			}
			immOK = d32 >= -0xFFFFFF && d32 <= 0xFFFFFF
		} else {
			d64 := int64(cNd.imm64)
			if nd.op == irI64Sub {
				d64 = -d64
			}
			immOK = d64 >= -0xFFFFFF && d64 <= 0xFFFFFF
		}
		if !immOK {
			continue
		}
		if gepBaseFanout == nil {
			if cap(f.raGepFanout) < nNodes {
				f.raGepFanout = irArenaMake[uint16](f.tmpArena, nNodes)
			} else {
				f.raGepFanout = f.raGepFanout[:nNodes]
				clear(f.raGepFanout)
			}
			if cap(f.raGepMaxEnd) < nNodes {
				f.raGepMaxEnd = irArenaMake[int32](f.tmpArena, nNodes)
			} else {
				f.raGepMaxEnd = f.raGepMaxEnd[:nNodes]
				clear(f.raGepMaxEnd)
			}
			if cap(f.raGepWeight) < nNodes {
				f.raGepWeight = irArenaMake[uint64](f.tmpArena, nNodes)
			} else {
				f.raGepWeight = f.raGepWeight[:nNodes]
				clear(f.raGepWeight)
			}
			gepBaseFanout = f.raGepFanout
			gepBaseMaxEnd = f.raGepMaxEnd
			gepBaseWeight = f.raGepWeight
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
							if !csHasVal(ci, uint16(base)) {
								if csExtra == nil {
									csExtra = make(map[int][]uint16, 16)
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
		if nd.op == irGlobalGet && !irIsFPBank(nd.typ) && len(roModGlobals) > 0 {
			if mr, ok := roModGlobals[nd.imm32]; ok {
				nd.physReg = mr
				continue
			}
		}
		w := valWeight[v]
		if nd.op.isConst() || (nd.op == irGlobalGet && nd.sub != 0 && !irIsFPBank(nd.typ)) {
			// Constants and read-only globals are cheaper to rematerialize than spilling a mutable value.
			w = (w + 1) / 2
		} else if nd.op == irHostBase || nd.op == irHostConstBase {
			// Hoisted host bases are cheap 1-2 op rematerializations; never evict hotter values.
			w = (w + 3) / 4
		}
		if w == 0 {
			w = 1
		}
		// Chaitin-Briggs / Wimmer-Franz spill-cost density in uint64 (no wraparound!).
		// Dampen very short spans (+64) so 1-use temps do not evict hot loop variables,
		// and cap span for loop Phis and params so long spans do not crush their priority.
		span := uint64(ivEnd[v] - ivStart[v] + 64)
		if (nd.op == irPhi || (nd.op == irParam && w >= 4) || (hasHighFanout && gepBaseFanout[v] >= 3)) && span > 256 {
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
			isFloat: irIsFPBank(nd.typ),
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
	rawGPCaller := []Reg{X9, X10, X11, X12, X13, X14, X15, X8, X2, X3, X4, X5, X6, X7}
	gpCalleeRegs := []Reg{X19, X20, X21, X22, X23, X24, X25, X27}
	fpCallerRegs := []Reg{16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 4, 5, 6, 7, 2, 3}
	if !hasBulkOrGrow {
		rawGPCaller = append(rawGPCaller, X0)
		fpCallerRegs = append(fpCallerRegs, 0)
	}
	fpCalleeRegs := []Reg{8, 9, 10, 11, 12, 13, 14}

	var gpCallerBuf [32]Reg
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
		if f.nodes[p.valID].dead || f.nodes[p.valID].op != irPhi {
			continue
		}
		for i := uint16(0); i < p.inCount; i++ {
			src := f.phiInputs[p.inStart+uint32(i)].val
			for hops := 0; hops < 4 && src != railIRNoVal && int(src) < nNodes && !f.nodes[src].op.isConst(); hops++ {
				if phiTargetOf[src] == railIRNoVal {
					phiTargetOf[src] = p.valID
				}
				if phiSourceOf[p.valID] == railIRNoVal {
					phiSourceOf[p.valID] = src
				}
				if f.nodes[src].op != irCopy || f.nodes[src].arg0 == railIRNoVal {
					break
				}
				src = f.nodes[src].arg0
			}
		}
		// For loop-header Phis, also propagate the Phi register hint backwards
		// through a short recurrence chain (e.g. unrolled `x1 = op(phi, ...); x2 = op(x1, ...)`)
		// so every intermediate recurrence value stays in the Phi's register with zero moves!
		phiBlk := &f.blocks[f.nodes[p.valID].block]
		if phiBlk.isLoopHdr {
			for i := uint16(0); i < p.inCount; i++ {
				inp := f.phiInputs[p.inStart+uint32(i)]
				if inp.pred == railIRNoBlock || rpoIdx[inp.pred] < rpoIdx[phiBlk.id] {
					continue
				}
				// Walk backwards along arg0/arg1 chains up to 10 hops checking if it reaches p.valID.
				var chain [10]uint16
				cLen := 0
				cur := inp.val
				reached := false
				for hops := 0; hops < 10 && cur != railIRNoVal && int(cur) < nNodes; hops++ {
					if cur == p.valID {
						reached = true
						break
					}
					cnd := &f.nodes[cur]
					if cnd.dead || f.blocks[cnd.block].loopDepth < phiBlk.loopDepth {
						break
					}
					var next uint16 = railIRNoVal
					switch cnd.op {
					case irCopy:
						next = cnd.arg0
					case irI32Add, irI32Sub, irI32And, irI32Or, irI32Xor,
						irI64Add, irI64Sub, irI64And, irI64Or, irI64Xor:
						next = cnd.arg0
					}
					if next == railIRNoVal {
						break
					}
					chain[cLen] = cur
					cLen++
					cur = next
				}
				if reached {
					for ci := 0; ci < cLen; ci++ {
						if phiTargetOf[chain[ci]] == railIRNoVal {
							phiTargetOf[chain[ci]] = p.valID
						}
					}
				}
			}
		}
	}

	var gpSpills, fpSpills []shared.HomeHull
	var gpSpillVals, fpSpillVals []uint16
	if cap(f.raPhiCoalesced) < nNodes {
		f.raPhiCoalesced = irArenaMake[bool](f.tmpArena, nNodes)
	} else {
		f.raPhiCoalesced = f.raPhiCoalesced[:nNodes]
		clear(f.raPhiCoalesced)
	}
	phiCoalesced := f.raPhiCoalesced
	holeShared := irArenaMake[bool](f.tmpArena, nNodes)

	// Any irHostBase / irHostConstBase consumed by irSpillGap, irCopy, irPhi, or any
	// op other than a direct irLoad/irStore base cannot be demoted in-place back to
	// its underlying i32 address without leaving dangling references.
	hasAnyHostBase := false
	for i := range f.nodes {
		nd := &f.nodes[i]
		if !nd.dead && (nd.op == irHostBase || nd.op == irHostConstBase) {
			hasAnyHostBase = true
			break
		}
	}
	var noDemoteHost []bool
	if hasAnyHostBase {
		if cap(f.raNoRemat) < nNodes {
			f.raNoRemat = irArenaMake[bool](f.tmpArena, nNodes)
		} else {
			f.raNoRemat = f.raNoRemat[:nNodes]
			clear(f.raNoRemat)
		}
		noDemoteHost = f.raNoRemat
		markNoDemote := func(v uint16) {
			if v != railIRNoVal && int(v) < nNodes {
				op := f.nodes[v].op
				if op == irHostBase || op == irHostConstBase {
					noDemoteHost[v] = true
				}
			}
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				markNoDemote(b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
					continue
				}
				switch nd.op {
				case irLoad:
					// Direct arg0 irHostBase and unscaled arg2 irHostConstBase uses are rewritten by
					// hasDemotedHostBase, but arg2 irHostBase or scaled irMemScaledIdxFlag loads
					// cannot drop their base into emitMemBase with nd.imm32 != 0.
					if nd.sub&irMemConstBaseFlag != 0 && nd.arg2 != railIRNoVal && int(nd.arg2) < nNodes && (f.nodes[nd.arg2].op == irHostBase || nd.sub&irMemScaledIdxFlag != 0) {
						markNoDemote(nd.arg2)
					}
				case irStore:
					markNoDemote(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 && nd.arg2 != railIRNoVal && int(nd.arg2) < nNodes && (f.nodes[nd.arg2].op == irHostBase || nd.sub&irMemScaledIdxFlag != 0) {
						markNoDemote(nd.arg2)
					}
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						markNoDemote(f.extraArgs[nd.arg0+k])
					}
					if nd.op == irCallIndirect {
						markNoDemote(nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					markNoDemote(nd.arg0)
					markNoDemote(nd.arg1)
					markNoDemote(nd.arg2)
				case irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable:
				default:
					markNoDemote(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						markNoDemote(nd.arg1)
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
				markNoDemote(f.phiInputs[p.inStart+uint32(k)].val)
			}
		}
	}
	var hostBaseDemoted map[uint16]bool
	noteHostDemoted := func(v uint16) {
		if nd := &f.nodes[v]; nd.op == irHostBase && nd.arg0 != railIRNoVal {
			if hostBaseDemoted == nil {
				hostBaseDemoted = make(map[uint16]bool, 4)
			}
			hostBaseDemoted[nd.arg0] = true
		}
	}
	var noDemoteGlobal []bool
	canDemoteHost := func(val uint16, vIV *irInterval) bool {
		vNd := &f.nodes[val]
		if vNd.op == irGlobalGet && vNd.sub != 0 && !irIsFPBank(vNd.typ) && valWeight[val] <= 2 {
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
		if noDemoteHost != nil && noDemoteHost[val] {
			return false
		}
		return vNd.op == irHostConstBase || (vNd.op == irHostBase && vNd.sub == 0 && !vIV.crossCall && !phiCoalesced[vNd.arg0] && !holeShared[vNd.arg0] && ivEnd[vNd.arg0] >= vIV.end)
	}

	// Precompute per-call-site weighted save/restore cost: trap-only panic/abort
	// call blocks (coldTrap) execute at most once on trap so cost 0; br_table arms
	// inside loops divide weight by switch arity (capped at 8).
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

			holePhiPlus1 uint16 // inner-loop header Phi (+1) currently borrowing this reg in a live-range hole
			holeCurVal   uint16 // latest recurrence value holding the borrowed hole register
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
				if fn.op == irSelect && fn.arg2 != railIRNoVal && nodeUsesVal(fn.arg2, target) {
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
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					if nodeUsesVal(nd.arg0, target) || nodeUsesVal(nd.arg1, target) || nodeUsesVal(nd.arg2, target) {
						return true
					}
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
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
		var regCount [32]int8
		var loopPhiAvoidUntil [32]int32

		hasHole := func(aVal uint16, ivStart, ivEnd int32, ivStartBlk uint16) bool {
			if !denseLiveness || phiCoalesced[aVal] || hostBaseDemoted[aVal] {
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
					if active[ai].pinnedUntil > iv.start || active[ai].holePhiPlus1 != 0 || !hasHole(active[ai].val, iv.start, iv.end, ivBlk) {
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
					if f.nodes[a.val].op == irPhi && f.blocks[f.nodes[a.val].block].isLoopHdr {
						hdrBlk := &f.blocks[f.nodes[a.val].block]
						blkEnd := f.blocks[f.nodes[iv.val].block].endPos
						if hdrBlk.loopEndBlk != railIRNoBlock && int(hdrBlk.loopEndBlk) < len(f.blocks) {
							if le := f.blocks[hdrBlk.loopEndBlk].endPos; le > blkEnd {
								blkEnd = le
							}
						}
						if blkEnd > loopPhiAvoidUntil[a.reg] {
							loopPhiAvoidUntil[a.reg] = blkEnd
						}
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
					} else if regCount[hr] == 1 && f.nodes[tgt].op == irPhi {
						// Check if tgt is an inner-loop header Phi currently borrowing hr in a
						// live-range hole of an outer value: advance holeCurVal if dead at iv.start!
						ivBlk := f.nodes[iv.val].block
						for ai := range active {
							if active[ai].reg == hr && active[ai].holePhiPlus1 == tgt+1 && active[ai].pinnedUntil >= iv.end {
								prevH := active[ai].holeCurVal
								if prevH != railIRNoVal && lastRealUse[prevH] <= iv.start && denseLiveness {
									prevC := valToCross[prevH]
									if prevC == railIRNoVal || (liveOut[int(ivBlk)*crossWords+int(prevC>>6)]&(uint64(1)<<(prevC&63))) == 0 {
										f.nodes[iv.val].physReg = hr
										active[ai].holeCurVal = iv.val
										phiCoalesced[tgt] = true
										pick = hr
										break
									}
								}
							}
						}
						if pick != regNone {
							continue
						}
						if lastRealUse[tgt] <= iv.start {
							// Zero-move loop backedge Phi coalescing: tgt's last real use is at or
							// before iv.start (e.g. i_next = phi_i + 1) and tgt is not live-out of
							// iv's block. Reuse tgt's register directly!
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
						} else {
							// Same-block dead-Phi in-place coalescing: if iv.val is strictly
							// live within its defining block, tgt is not live-out of that block,
							// and tgt has no uses after iv.start in that block, write iv.val
							// directly into tgt's register! Eliminates br_table/if-else backedge
							// MOVs and avoids consuming an extra register.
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
			}
			noCallee := f.hasAllocCall && !isFloat && iv.crossCall && f.nodes[iv.val].isGCRef
			if pick == regNone {
				if src := phiSourceOf[iv.val]; src != railIRNoVal {
					if hr := f.nodes[src].physReg; hr != regNone && (!iv.crossCall || !clob.has(hr)) && !(noCallee && calleeSavedGP.has(hr)) {
						if !usedMask.has(hr) {
							pick = hr
						} else if regCount[hr] == 1 && f.nodes[iv.val].op == irPhi {
							// Hole-aware inner-loop Phi coalescing: if iv.val is a loop-header
							// Phi whose entry value src is completely dead throughout [hdr..loopEndBlk]
							// (only live in a disjoint RPO hole such as a skipped-loop edge or cold
							// sibling branch), borrow src's register hr for iv.val and its recurrence!
							hdrBlk := &f.blocks[f.nodes[iv.val].block]
							if denseLiveness && hdrBlk.isLoopHdr && hdrBlk.loopEndBlk != railIRNoBlock && int(hdrBlk.loopEndBlk) < len(f.blocks) {
								loopEndPos := f.blocks[hdrBlk.loopEndBlk].endPos
								srcC := valToCross[src]
								if loopEndPos >= iv.end && srcC != railIRNoVal && !hostBaseDemoted[src] {
									holeSafe := true
									for _, otherPhi := range hdrBlk.phis {
										if otherPhi == iv.val || f.nodes[otherPhi].dead || f.nodes[otherPhi].op != irPhi {
											continue
										}
										op := &f.phis[f.nodes[otherPhi].arg0]
										for k := uint16(0); k < op.inCount; k++ {
											if f.phiInputs[op.inStart+uint32(k)].val == src {
												holeSafe = false
												break
											}
										}
										if !holeSafe {
											break
										}
									}
									if holeSafe && !denseLiveness {
										holeSafe = false
									}
									if holeSafe {
										srcWord := int(srcC >> 6)
										srcBit := uint64(1) << (srcC & 63)
										startRI := rpoIdx[f.nodes[iv.val].block]
										if startRI < 0 {
											startRI = 0
										}
										for ri := startRI; ri < len(f.rpo); ri++ {
											bid := f.rpo[ri]
											b := &f.blocks[bid]
											if b.startPos >= loopEndPos {
												break
											}
											if b.endPos <= hdrBlk.startPos {
												continue
											}
											bo := int(bid) * crossWords
											if (liveIn[bo+srcWord]&srcBit) != 0 || (liveOut[bo+srcWord]&srcBit) != 0 {
												holeSafe = false
												break
											}
											if b.termCond == src || usedAfterInBlock(bid, b.startPos-1, src) {
												holeSafe = false
												break
											}
										}
									}
									if holeSafe {
										for ai := range active {
											if active[ai].val == src && active[ai].reg == hr && active[ai].end >= loopEndPos && active[ai].pinnedUntil <= iv.start {
												f.nodes[iv.val].physReg = hr
												active[ai].pinnedUntil = loopEndPos
												active[ai].weight = ^uint64(0)
												active[ai].holePhiPlus1 = iv.val + 1
												active[ai].holeCurVal = iv.val
												phiCoalesced[iv.val] = true
												phiCoalesced[src] = true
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
						if pick == regNone && usedMask.has(hr) && (isFloat || !excludeGP.has(hr)) && canReuseRegHole(hr, iv) {
							pick = hr
							pickedHole = true
						}
					}
				}
			}
			// A phi hint must not reuse a register reserved for a module-global pin.
			if pick != regNone && !isFloat && excludeGP.has(pick) {
				pick = regNone
			}
			if pick == regNone && iv.hintReg != regNone && !usedMask.has(iv.hintReg) && (!iv.crossCall || !clob.has(iv.hintReg)) && !(noCallee && calleeSavedGP.has(iv.hintReg)) {
				if isFloat || !excludeGP.has(iv.hintReg) {
					pick = iv.hintReg
				}
			}
			// Dead-operand register reuse: if arg0 just expired at iv.start, reuse its
			// register to minimize distinct register footprint and prologue/epilogue saves.
			// Never steal a loop-header Phi's register for an intermediate non-backedge node
			// (e.g. `sub` feeding `csel` backedge), which would force a backedge MOV trampoline.
			if pick == regNone {
				nd := &f.nodes[iv.val]
				if nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes && nd.op != irPhi && nd.op != irCall && nd.op != irCallIndirect && nd.op != irParam && !nd.op.isConst() {
					a0 := &f.nodes[nd.arg0]
					if !(a0.op == irPhi && f.blocks[a0.block].isLoopHdr && phiTargetOf[iv.val] != nd.arg0) &&
						irIsFPBank(a0.typ) == isFloat && a0.physReg != regNone && !usedMask.has(a0.physReg) && (!iv.crossCall || !clob.has(a0.physReg)) && !(noCallee && calleeSavedGP.has(a0.physReg)) {
						if isFloat || !excludeGP.has(a0.physReg) {
							pick = a0.physReg
						}
					}
				}
			}
			tryPool := func(pool []Reg) Reg {
				var fallback Reg = regNone
				for _, r := range pool {
					if !usedMask.has(r) && (!iv.crossCall || !clob.has(r)) {
						if loopPhiAvoidUntil[r] > iv.start {
							if fallback == regNone {
								fallback = r
							}
							continue
						}
						return r
					}
				}
				return fallback
			}
			tryHolePool := func(pool []Reg) Reg {
				if !denseLiveness {
					return regNone
				}
				var fallback Reg = regNone
				for _, r := range pool {
					if usedMask.has(r) && (!iv.crossCall || !clob.has(r)) && canReuseRegHole(r, iv) {
						if loopPhiAvoidUntil[r] > iv.start {
							if fallback == regNone {
								fallback = r
							}
							continue
						}
						return r
					}
				}
				return fallback
			}
			if pick == regNone {
				pick = tryPool(callerPool)
			}
			// Prefer an already-saved free callee-saved register (0 extra prologue cost),
			// then a dead liveness hole in an already-used caller-saved register (0 extra
			// prologue cost & 0 extra clobbers), before allocating a brand-new CS register.
			if pick == regNone && !noCallee {
				curCS := f.usedCSGP
				if isFloat {
					curCS = f.usedCSFP
				}
				for _, r := range calleePool {
					if curCS.has(r) && !usedMask.has(r) && (!iv.crossCall || !clob.has(r)) && loopPhiAvoidUntil[r] <= iv.start {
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
			if pick == regNone && !noCallee {
				pick = tryPool(calleePool)
			}
			if pick == regNone && !noCallee {
				if r := tryHolePool(calleePool); r != regNone {
					pick = r
					pickedHole = true
				}
			}

			// Call-site caller-save: if iv crosses calls and all un-clobbered regs are
			// full, compute per-register weighted save/restore cost in ONE O(log C + k)
			// pass over calls strictly inside (iv.start, iv.end).
			var callCostByReg [32]uint64
			callCostComputed := false
			computeCallCosts := func() {
				if callCostComputed {
					return
				}
				callCostComputed = true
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
					if !csHasVal(ci, iv.val) {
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
						// Check if evicting a truly cold non-clobbered active interval (< half
						// the real call-save cost in matching raw weight units) is strictly
						// cheaper than saving/restoring bestReg at every hot loop call inside iv!
						cheaperVictim := false
						for _, a := range active {
							if a.pinnedUntil > iv.start || regCount[a.reg] > 1 || clob.has(a.reg) || (noCallee && calleeSavedGP.has(a.reg)) {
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
			// Zero-spill-cost remat candidates (constants, irHostConstBase, demotable
			// irHostBase) must never evict a real variable that would spill to [SP].
			isZeroSpill := func(val uint16, vIV *irInterval) bool {
				return vIV.isConst || canDemoteHost(val, vIV)
			}
			ivZeroSpill := isZeroSpill(iv.val, iv)
			bestVictim := -1
			for ai, a := range active {
				if a.pinnedUntil > iv.start || regCount[a.reg] > 1 || (noCallee && calleeSavedGP.has(a.reg)) {
					continue
				}
				if iv.crossCall && !allowCallerSave && clob.has(a.reg) {
					continue
				}
				if ivZeroSpill && !isZeroSpill(a.val, &f.intervals[a.ivIdx]) {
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
					if a.pinnedUntil > iv.start || regCount[a.reg] > 1 || !clob.has(a.reg) || (noCallee && calleeSavedGP.has(a.reg)) || a.weight*2 >= iv.weight {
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
				if vIV.isConst {
					// Evicted constant falls back to zero-spill-slot rematerialization!
					f.nodes[vItem.val].remat = true
				} else if canDemoteHost(vItem.val, &vIV) {
					// RematClosed irHostConstBase or RematDependent irHostBase whose input
					// already outlives it without intervening call/coalesce clobber: demote with zero spill slot!
					f.nodes[vItem.val].remat = true
					noteHostDemoted(vItem.val)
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

			// Spill current interval (or rematerialize if constant / demotable host base).
			f.nodes[iv.val].physReg = regNone
			if iv.isConst {
				f.nodes[iv.val].remat = true
			} else if canDemoteHost(iv.val, iv) {
				f.nodes[iv.val].remat = true
				noteHostDemoted(iv.val)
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
		var occ [32][]ivSeg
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
		var sweepPtr [32]int
		var sweepAddedEnd [32]int32
		isFreeReg := func(r Reg, iv *irInterval, vEnd int32, clob regMask, noCallee bool) bool {
			if (!isFloat && excludeGP.has(r)) || (iv.crossCall && clob.has(r)) || (noCallee && calleeSavedGP.has(r)) {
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
			noCallee := f.hasAllocCall && !isFloat && iv.crossCall && f.nodes[v].isGCRef
			pick := regNone
			for _, r := range callerPool {
				if isFreeReg(r, iv, vEnd, clob, noCallee) {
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
					if curCS.has(r) && isFreeReg(r, iv, vEnd, clob, noCallee) {
						pick = r
						break
					}
				}
			}
			if pick == regNone && valWeight[v] >= 4 {
				for _, r := range calleePool {
					if isFreeReg(r, iv, vEnd, clob, noCallee) {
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

	// Demote any spilled irHostBase / irHostConstBase that was marked remat back to
	// normal emitMemBase so it emits zero spill-slot loads/stores.
	hasDemotedHostBase := false
	for i := range f.nodes {
		nd := &f.nodes[i]
		if !nd.dead && nd.remat && (nd.op == irHostBase || nd.op == irHostConstBase) {
			nd.dead = true
			hasDemotedHostBase = true
		}
	}
	if hasDemotedHostBase {
		for i := range f.nodes {
			nd := &f.nodes[i]
			if nd.dead || (nd.op != irLoad && nd.op != irStore) {
				continue
			}
			if nd.sub&irMemHostBaseFlag != 0 && f.nodes[nd.arg0].dead {
				nd.arg0 = f.nodes[nd.arg0].arg0
				nd.sub &^= irMemHostBaseFlag
			}
			if nd.sub&irMemConstBaseFlag != 0 && f.nodes[nd.arg2].dead && f.nodes[nd.arg2].op == irHostConstBase {
				nd.arg2 = railIRNoVal
				nd.sub &^= irMemConstBaseFlag
			}
		}
	}

	// Record live caller-saved registers that must be saved/restored around each call site
	// by walking the sparse per-call live value list (or O(N log C) interval scan when !denseLiveness).
	if len(f.callSites) > 0 {
		if denseLiveness {
			for ci := range f.callSites {
				cs := &f.callSites[ci]
				callNd := &f.nodes[cs.nodeID]
				callReg := callNd.physReg
				callFloat := irIsFPBank(callNd.typ)
				noteCSLive := func(v uint16) {
					vNd := &f.nodes[v]
					r := vNd.physReg
					if r == regNone {
						return
					}
					vFloat := irIsFPBank(vNd.typ)
					if callReg == r && callFloat == vFloat {
						return
					}
					if vFloat {
						if cs.clobFP.has(r) {
							cs.saveFP = cs.saveFP.add(r)
						}
					} else {
						if cs.clobGP.has(r) || (f.hasAllocCall && vNd.isGCRef) {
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
				vFloat := irIsFPBank(vNd.typ)
				for ci := lo; ci < nCS && f.callSites[ci].pos < iv.end; ci++ {
					cs := &f.callSites[ci]
					callNd := &f.nodes[cs.nodeID]
					if callNd.physReg == r && irIsFPBank(callNd.typ) == vFloat {
						continue
					}
					if vFloat {
						if cs.clobFP.has(r) {
							cs.saveFP = cs.saveFP.add(r)
						}
					} else {
						if cs.clobGP.has(r) || (f.hasAllocCall && vNd.isGCRef) {
							cs.saveGP = cs.saveGP.add(r)
						}
					}
				}
			}
		}
		for ci := range f.callSites {
			cs := &f.callSites[ci]
			n := cs.saveGP.count() + cs.saveFP.count()
			if f.hasV128 && cs.saveFP != 0 {
				n = cs.saveGP.count() + 1 + 2*cs.saveFP.count()
			}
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
	// constant-address loads ([X26, #ea]) in guardMode.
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
		if cap(f.raNoRemat) < nNodes {
			f.raNoRemat = irArenaMake[bool](f.tmpArena, nNodes)
		} else {
			f.raNoRemat = f.raNoRemat[:nNodes]
			clear(f.raNoRemat)
		}
		noRemat := f.raNoRemat
		type memWriteEntry struct {
			pos        int32
			hasConstEA bool
			ea         uint64
			sz         uint64
		}
		var memWrites []memWriteEntry
		maxUsePos := irArenaMake[int32](f.tmpArena, nNodes)
		otherBlkUse := irArenaMake[bool](f.tmpArena, nNodes)
		var noLoadRemat []bool
		for pi := range f.phis {
			p := &f.phis[pi]
			if f.nodes[p.valID].dead {
				continue
			}
			for k := uint16(0); k < p.inCount; k++ {
				if v := f.phiInputs[p.inStart+uint32(k)].val; v != railIRNoVal && int(v) < nNodes {
					otherBlkUse[v] = true
				}
			}
		}
		if hasConstLoadCand {
			noLoadRemat = irArenaMake[bool](f.tmpArena, nNodes)
			copy(noLoadRemat, otherBlkUse)
		}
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
					useP = b.endPos
				}
				if nd.op == irCall || nd.op == irCallIndirect {
					for k := uint16(0); k < nd.arg1; k++ {
						u := f.extraArgs[nd.arg0+k]
						bumpUsePos(u, useP, bid)
						if u != railIRNoVal && int(u) < nNodes {
							otherBlkUse[u] = true
							if hasConstLoadCand {
								noLoadRemat[u] = true
							}
						}
					}
				} else if !nd.op.isConst() {
					bumpUsePos(nd.arg0, useP, bid)
					if nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						bumpUsePos(nd.arg1, useP, bid)
					}
					if nd.op == irSelect || nd.op == irMemCopy || nd.op == irMemFill || nd.op == irMemScanI32 || nd.op == irV128Ternary || ((nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0) {
						bumpUsePos(nd.arg2, useP, bid)
					}
				}
				if nd.op == irCopy || nd.op == irSpillGap {
					if nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes {
						noRemat[nd.arg0] = true
					}
				} else if (nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0 {
					if nd.arg2 != railIRNoVal && int(nd.arg2) < nNodes {
						noRemat[nd.arg2] = true
					}
				}
			}
			if b.termCond != railIRNoVal {
				bumpUsePos(b.termCond, b.endPos, bid)
			}
		}
		hasAliasingMemWrite := func(ea, sz uint64, lo, hi int32) bool {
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
		if cap(f.raFinalEnd) < nNodes {
			f.raFinalEnd = irArenaMake[int32](f.tmpArena, nNodes)
		} else {
			f.raFinalEnd = f.raFinalEnd[:nNodes]
			clear(f.raFinalEnd)
		}
		finalEnd := f.raFinalEnd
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
					d32 := int32(cNd.imm64)
					if nd.op == irI32Sub {
						d32 = -d32
					}
					immOK := (nd.op == irI32Add || nd.op == irI32Sub) && d32 >= -0xFFFFFF && d32 <= 0xFFFFFF
					if !immOK && (nd.op == irI64Add || nd.op == irI64Sub) {
						d64 := int64(cNd.imm64)
						if nd.op == irI64Sub {
							d64 = -d64
						}
						immOK = d64 >= -0xFFFFFF && d64 <= 0xFFFFFF
					}
					if immOK {
						if !phiCoalesced[nd.arg0] && !holeShared[nd.arg0] &&
							(bNd.op == irParam || (bNd.op != irPhi && f.blocks[bNd.block].loopDepth == 0)) &&
							finalEnd[nd.arg0] >= finalEnd[v] {
							callSafe := true
							if len(f.callSites) > 0 && !(calleeSavedABI && calleeSavedGP.has(bNd.physReg)) {
								for ci, cs := range f.callSites {
									if cs.clobGP.has(bNd.physReg) && csHasVal(ci, v) {
										if !csHasVal(ci, nd.arg0) {
											callSafe = false
											break
										}
									}
								}
							}
							canRemat = callSafe
						} else if !otherBlkUse[v] && maxUsePos[v] > nd.pos {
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
									irMemCopy, irMemFill, irMemVecAddI32, irMemGrow:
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
			} else if hasConstLoadCand && !noRemat[v] && !noLoadRemat[v] && nd.op == irLoad &&
				(nd.sub == irMemI32 || nd.sub == irMemI64) &&
				nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes && f.nodes[nd.arg0].op == irConstI32 &&
				finalEnd[v] > nd.pos && finalEnd[v] <= maxUsePos[v] {
				ea := uint64(uint32(f.nodes[nd.arg0].imm64)) + uint64(nd.imm32)
				sz := uint64(4)
				fitsImm := ea <= 16380 && (ea&3) == 0
				if nd.sub == irMemI64 {
					sz = 8
					fitsImm = ea <= 32760 && (ea&7) == 0
				}
				if fitsImm && ea+sz <= f.memMinBytes && !hasAliasingMemWrite(ea, sz, nd.pos, finalEnd[v]) {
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
	// non-overlapping spilled Phi/input HomeHulls first to eliminate [SP]->[SP] copies!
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
		curNodes := len(f.nodes)
		if cap(f.raSpillIdx) < curNodes {
			f.raSpillIdx = irArenaMakeNoZero[int32](f.tmpArena, curNodes)
		} else {
			f.raSpillIdx = f.raSpillIdx[:curNodes]
		}
		spillIdx := f.raSpillIdx
		for i := range spillIdx {
			spillIdx[i] = -1
		}
		pMark := f.tmpArena.Mark()
		defer f.tmpArena.Rewind(pMark)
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
			if f.nodes[p.valID].dead || f.nodes[p.valID].op != irPhi {
				continue
			}
			psi := spillIdx[p.valID]
			if psi < 0 {
				continue
			}
			for k := uint16(0); k < p.inCount; k++ {
				v := f.phiInputs[p.inStart+uint32(k)].val
				if v == railIRNoVal || int(v) >= curNodes {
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
				// Merge iff their merged live hulls are strictly disjoint.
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
				if hNd.dead || hNd.remat || hNd.physReg == regNone || irIsFPBank(hNd.typ) != isFloat || holeShared[hPhi] || seenH[hPhi] {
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

	// Protect base registers of any live rematerialized GEP (nd.remat && !isConst)
	// from being reused or overwritten by post-regalloc hole/lending/coalescing passes.
	var rematBaseGP regMask
	for i := range f.nodes {
		nd := &f.nodes[i]
		if !nd.dead && nd.remat && !nd.op.isConst() && nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes {
			if br := f.nodes[nd.arg0].physReg; br != regNone {
				rematBaseGP = rematBaseGP.add(br)
			}
		}
	}
	postGPCaller := gpCallerRegs
	postCSGP := csGP
	if rematBaseGP != 0 {
		postGPCaller = make([]Reg, 0, len(gpCallerRegs))
		for _, r := range gpCallerRegs {
			if !rematBaseGP.has(r) {
				postGPCaller = append(postGPCaller, r)
			}
		}
		postCSGP = make([]Reg, 0, len(csGP))
		for _, r := range csGP {
			if !rematBaseGP.has(r) {
				postCSGP = append(postCSGP, r)
			}
		}
	}

	if !denseLiveness {
		var realCSGP, realCSFP regMask
		for i := range f.nodes {
			nd := &f.nodes[i]
			if nd.dead || nd.physReg == regNone || (i < len(f.fused) && f.fused[i]) {
				continue
			}
			if irIsFPBank(nd.typ) {
				if calleeSavedFP.has(nd.physReg) {
					realCSFP = realCSFP.add(nd.physReg)
				}
			} else if calleeSavedGP.has(nd.physReg) && !excludeGP.has(nd.physReg) {
				realCSGP = realCSGP.add(nd.physReg)
			}
		}
		f.usedCSGP = realCSGP
		f.usedCSFP = realCSFP
		return nil
	}
	// Post-regalloc backedge/merge Phi-def coalescing: when a block b computes a
	// value v feeding a Phi p in successor succ (e.g. `i_next = i + 1; b hdr`),
	// linear scan assigns v != p.physReg because p is live across the loop. If
	// p.physReg is dead after v in b and not needed by any other Phi/successor,
	// retarget v.physReg = p.physReg directly to eliminate the edge MOV.
	if len(f.phis) > 0 {
		f.coalesceEdgePhiDefs(liveIn, valToCross, crossToVal, crossWords, rpoIdx, rematBaseGP, nil, nil)
	}

	// Post-regalloc block-local lifetime-hole register reuse: linear scan models
	// flat [ivStart, ivEnd] spans without holes, so long-lived outer values can
	// starve unrelated blocks/loops where they are not even live. Reclaim free
	// hole registers inside every block with zero spills and zero reloads.
	if f.numSpillGP > 0 || f.numSpillFP > 0 {
		f.fillBlockHoleRegisters(liveIn, liveOut, valToCross, crossToVal, crossWords, postGPCaller, postCSGP, fpCallerRegs, csFP, calleeSavedGP, calleeSavedFP)
	}

	// Post-regalloc loop-invariant spill promotion: if a globally spilled value
	// (e.g. evicted by a call or high-pressure block elsewhere) is used inside a
	// loop that has unused registers across the entire loop, hoist a single reload
	// onto the loop entry edge(s) via a self-looping header Phi.
	var lentBlkGP []regMask
	if f.hasAnyLoop && (f.numSpillGP > 0 || f.numSpillFP > 0) {
		lentBlkGP = irArenaMake[regMask](f.tmpArena, nBlocks)
		lentBlkFP := irArenaMake[regMask](f.tmpArena, nBlocks)
		f.promoteSpilledLoopValues(liveIn, liveOut, crossToVal, crossWords, rpoIdx, effDepth, postGPCaller, postCSGP, fpCallerRegs, csFP, calleeSavedGP, calleeSavedFP, lentBlkGP, lentBlkFP)
		if f.lendLoopRegisters(liveIn, liveOut, valToCross, crossToVal, crossWords, rpoIdx, postGPCaller, postCSGP, fpCallerRegs, csFP, calleeSavedGP, calleeSavedFP, lentBlkGP, lentBlkFP, false) {
			if len(f.phis) > 0 {
				f.coalesceEdgePhiDefs(liveIn, valToCross, crossToVal, crossWords, rpoIdx, rematBaseGP, lentBlkGP, lentBlkFP)
			}
		}
		f.lendLoopRegisters(liveIn, liveOut, valToCross, crossToVal, crossWords, rpoIdx, postGPCaller, postCSGP, fpCallerRegs, csFP, calleeSavedGP, calleeSavedFP, lentBlkGP, lentBlkFP, true)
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
			if irIsFPBank(nd.typ) {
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
	if f.numSpillGP > 0 && (len(f.rpo) <= 256 || (f.lazyCompile && len(f.rpo) <= 2048)) {
		f.assignAltSpillHomes(rpoIdx, effDepth, postGPCaller, postCSGP, fpCallerRegs, csFP, calleeSavedGP, calleeSavedFP, excludeGP, rematBaseGP, lentBlkGP, fpSpills, fpSpillVals, bypassPairsGP, bypassPairsFP, packCoalesced)
	}
	return nil
}

func (f *irFunc) coalesceEdgePhiDefs(liveIn []uint64, valToCross, crossToVal []uint16, words int, rpoIdx []int, rematBaseGP regMask, lentBlkGP, lentBlkFP []regMask) {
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
	// Collect regs live-in to a block (excluding its own Phis, which are defined at startPos).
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
					if irIsFPBank(nd.typ) {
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

	tmpMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(tmpMark)
	phiSrcEpoch := irArenaMake[uint32](f.tmpArena, nNodes)
	phiSrcVal := irArenaMakeNoZero[uint16](f.tmpArena, nNodes)
	var curPhiEpoch uint32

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
			// Prefer the loop-header backedge successor if present.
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

		// Map srcVal -> target Phi node ID for edge bid -> targetSucc.
		// Track regs live-in to targetSucc, otherSucc, and regs read by other Phis.
		curPhiEpoch++
		phiSrcCount := 0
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
				if phiSrcEpoch[inp.val] == curPhiEpoch {
					if phiSrcVal[inp.val] != railIRNoVal {
						phiSrcVal[inp.val] = railIRNoVal
						phiSrcCount--
					}
				} else {
					phiSrcEpoch[inp.val] = curPhiEpoch
					phiSrcVal[inp.val] = pnid
					phiSrcCount++
				}
			}
		}
		if phiSrcCount == 0 {
			continue
		}

		// Compute forbidden registers at block exit:
		// 1. Live-in to targetSucc or otherSucc.
		// 2. Used by any Phi in otherSucc from bid.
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
							if irIsFPBank(sn.typ) {
								forbFP = forbFP.add(sn.physReg)
							} else {
								forbGP = forbGP.add(sn.physReg)
							}
						}
						// Also forbid retargeting inp.val itself since otherSucc's Phi reads it.
						if phiSrcEpoch[inp.val] == curPhiEpoch && phiSrcVal[inp.val] != railIRNoVal {
							phiSrcVal[inp.val] = railIRNoVal
							phiSrcCount--
						}
					}
				}
			}
		}
		if phiSrcCount == 0 {
			continue
		}

		// Walk b.nodes backward from the end, tracking every register read or written
		// by nodes after the current position (starting with b.termCond).
		// Stop at any call site (cannot move reg across a call without updating saveGP/saveFP).
		var afterGP, afterFP regMask
		var noteValReg func(v uint16, depth int)
		noteValReg = func(v uint16, depth int) {
			if v == railIRNoVal || int(v) >= nNodes {
				return
			}
			vn := &f.nodes[v]
			if vn.physReg != regNone {
				if irIsFPBank(vn.typ) {
					afterFP = afterFP.add(vn.physReg)
				} else {
					afterGP = afterGP.add(vn.physReg)
				}
			} else if vn.remat && !vn.op.isConst() && vn.arg0 != railIRNoVal && int(vn.arg0) < nNodes {
				if br := f.nodes[vn.arg0].physReg; br != regNone {
					afterGP = afterGP.add(br)
				}
			}
			// If vn is defined in this block and fused (or may be fused into a later
			// consumer), recurse through the fused tree so all leaf operands read at
			// the consumer are protected in afterGP/afterFP (including irSelect.arg2
			// and nested fused compares/compare chains).
			if depth < 8 && vn.block == bid && ((int(v) < len(f.fused) && f.fused[v]) || (depth == 0 && (vn.op.isCompare() || vn.op == irI32Mul || vn.op == irI64Mul ||
				(vn.op >= irI32Shl && vn.op <= irI32ShrU) || (vn.op >= irI64Shl && vn.op <= irI64ShrU)))) {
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
			if nd.op == irCall || nd.op == irCallIndirect || nd.op == irMemCopy || nd.op == irMemFill || nd.op == irMemGrow {
				hitBarrier = true
				break
			}
			if phiSrcEpoch[nid] == curPhiEpoch && phiSrcVal[nid] != railIRNoVal && !testLiveIn(targetSucc, nid) && !testLiveIn(otherSucc, nid) {
				pnid := phiSrcVal[nid]
				targetReg := f.nodes[pnid].physReg
				isFP := irIsFPBank(nd.typ)
				// Check targetReg is not forbidden at exit, not touched by any later
				// instruction in b, and not read by any OTHER Phi in targetSucc from bid.
				conflict := false
				if isFP {
					conflict = forbFP.has(targetReg) || afterFP.has(targetReg)
				} else {
					conflict = forbGP.has(targetReg) || afterGP.has(targetReg) || rematBaseGP.has(targetReg) || rematBaseGP.has(nd.physReg)
				}
				if !conflict {
					// Check no OTHER Phi in targetSucc reads targetReg from bid or holds targetReg.
					for _, opn := range sb.phis {
						if opn == pnid || f.nodes[opn].dead {
							continue
						}
						if f.nodes[opn].physReg == targetReg && irIsFPBank(f.nodes[opn].typ) == isFP {
							conflict = true
							break
						}
						op := &f.phis[f.nodes[opn].arg0]
						for i := uint16(0); i < op.inCount; i++ {
							inp := f.phiInputs[op.inStart+uint32(i)]
							if inp.pred == bid && inp.val != railIRNoVal && int(inp.val) < nNodes {
								sn := &f.nodes[inp.val]
								if sn.physReg == targetReg && irIsFPBank(sn.typ) == isFP {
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
			// Record nid's def reg and operand regs into afterGP/afterFP for earlier nodes.
			if nd.physReg != regNone {
				if irIsFPBank(nd.typ) {
					afterFP = afterFP.add(nd.physReg)
				} else {
					afterGP = afterGP.add(nd.physReg)
				}
			}
			switch nd.op {
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
				noteValReg(nd.arg0, 0)
				noteValReg(nd.arg1, 0)
				noteValReg(nd.arg2, 0)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop:
			case irLoad:
				noteValReg(nd.arg0, 0)
				if nd.sub&irMemConstBaseFlag != 0 {
					noteValReg(nd.arg2, 0)
				}
			case irStore:
				noteValReg(nd.arg0, 0)
				noteValReg(nd.arg1, 0)
				if nd.sub&irMemConstBaseFlag != 0 {
					noteValReg(nd.arg2, 0)
				}
			default:
				noteValReg(nd.arg0, 0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap {
					noteValReg(nd.arg1, 0)
				}
			}
		}
		// Coalesce diamond-join Phis in b (including spilled ones!) directly into
		// targetSucc's Phi register when targetReg is completely untouched across b
		// and not live-in to b.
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
					if irIsFPBank(p.typ) {
						phiFP = phiFP.add(p.physReg)
					} else {
						phiGP = phiGP.add(p.physReg)
					}
				}
			}
			for _, pid := range b.phis {
				if phiSrcEpoch[pid] != curPhiEpoch || phiSrcVal[pid] == railIRNoVal || testLiveIn(targetSucc, pid) || testLiveIn(otherSucc, pid) {
					continue
				}
				pnid := phiSrcVal[pid]
				nd := &f.nodes[pid]
				targetReg := f.nodes[pnid].physReg
				isFP := irIsFPBank(nd.typ)
				conflict := false
				if isFP {
					conflict = forbFP.has(targetReg) || afterFP.has(targetReg) || inFP.has(targetReg) || phiFP.has(targetReg)
				} else {
					conflict = forbGP.has(targetReg) || afterGP.has(targetReg) || inGP.has(targetReg) || phiGP.has(targetReg) || rematBaseGP.has(targetReg) || rematBaseGP.has(nd.physReg)
				}
				if !conflict {
					for _, opn := range sb.phis {
						if opn == pnid || f.nodes[opn].dead {
							continue
						}
						if f.nodes[opn].physReg == targetReg && irIsFPBank(f.nodes[opn].typ) == isFP {
							conflict = true
							break
						}
						op := &f.phis[f.nodes[opn].arg0]
						for i := uint16(0); i < op.inCount; i++ {
							inp := f.phiInputs[op.inStart+uint32(i)]
							if inp.pred == bid && inp.val != railIRNoVal && int(inp.val) < nNodes {
								sn := &f.nodes[inp.val]
								if sn.physReg == targetReg && irIsFPBank(sn.typ) == isFP {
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

	var csByNode []int32
	if len(f.callSites) > 0 && len(f.raCSByNode) >= nOrigNodes {
		csByNode = f.raCSByNode
	}

	// Collect loop headers sorted innermost-first (decreasing loopDepth, then smaller RPO span).
	type loopHdrEntry struct {
		ri     int
		endRPO int
		bid    uint16
		depth  uint8
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	hdrs := irArenaCap[loopHdrEntry](f.tmpArena, 64)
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
	loopBlks := irArenaCap[uint16](f.tmpArena, min(nBlocks, 256))
	loopCalls := irArenaCap[int](f.tmpArena, 64)
	freeGP := irArenaCap[Reg](f.tmpArena, 32)
	freeFP := irArenaCap[Reg](f.tmpArena, 32)
	csSaveGP := irArenaCap[Reg](f.tmpArena, 32)
	csSaveFP := irArenaCap[Reg](f.tmpArena, 32)
	loopLive := irArenaMake[uint64](f.tmpArena, words)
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

		// Verify reducibility and presence of both entry and backedge preds.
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
			// Compute registers used by values in loopBlks separately from call clobbers.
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
					if irIsFPBank(nd.typ) {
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
					case irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32, irMemGrow:
						bodyUsedGP = bodyUsedGP.add(X0)
						bodyUsedFP = bodyUsedFP.add(0).add(1)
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
			freeGP = freeGP[:0]
			freeFP = freeFP[:0]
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

			// Allow promoting high-use loop-invariant values into body-unused caller-saved
			// registers when all calls in the loop are cold/conditional (or a single call
			// with >= 4 uses), saving/restoring only around those rare call sites.
			csSaveGP = csSaveGP[:0]
			csSaveFP = csSaveFP[:0]
			minCallSaveUses := 0
			if len(loopCalls) > 0 && !hasUnknownCall {
				if allCallsColdExit && len(loopCalls) <= 64 {
					minCallSaveUses = 1
				} else if hotUncondCalls == 0 && len(loopCalls) <= 32 {
					minCallSaveUses = 2
				} else if len(loopCalls) == 1 {
					minCallSaveUses = 4
				}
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
						case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
							noteCand(nd.arg0)
							noteCand(nd.arg1)
							noteCand(nd.arg2)
						case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
						case irLoad:
							noteCand(nd.arg0)
							if nd.sub&irMemConstBaseFlag != 0 {
								noteCand(nd.arg2)
							}
						case irStore:
							noteCand(nd.arg0)
							noteCand(nd.arg1)
							if nd.sub&irMemConstBaseFlag != 0 {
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
						if irIsFPBank(vNd.typ) {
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

						if f.hasGCAlloc && vNd.isGCRef {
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
						if irIsFPBank(vNd.typ) {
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
								if irIsFPBank(vNd.typ) {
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
									if f.hasV128 && cs.saveFP != 0 {
										n = cs.saveGP.count() + 1 + 2*cs.saveFP.count()
									}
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
								case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
									nd.arg0 = subVal(nd.arg0)
									nd.arg1 = subVal(nd.arg1)
									nd.arg2 = subVal(nd.arg2)
								case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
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
// When an outer value u holds register R across the loop with zero uses inside
// the loop, u is spilled once in the loop's preheader (irSpillGap) and reloaded
// once at each non-trapping loop exit (irReloadGap), lending R to the loop's
// spilled values with zero per-iteration spills.
func (f *irFunc) fillBlockHoleRegisters(
	liveIn, liveOut []uint64,
	valToCross, crossToVal []uint16,
	words int,
	gpCallerRegs, csGP, fpCallerRegs, csFP []Reg,
	calleeSavedGP, calleeSavedFP regMask,
) {
	nNodes := len(f.nodes)
	if nNodes == 0 || len(f.rpo) == 0 || f.hasGCAlloc {
		return
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	var csByNode []int32
	if len(f.callSites) > 0 {
		csByNode = irArenaMakeNoZero[int32](f.tmpArena, nNodes)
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

		// Mark registers live across block boundaries (liveIn | liveOut | phis | succPhi inputs).
		var boundGP, boundFP regMask
		markBoundVal := func(u uint16) {
			if u == railIRNoVal || int(u) >= nNodes {
				return
			}
			und := &f.nodes[u]
			if und.physReg != regNone {
				if irIsFPBank(und.typ) {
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

		// Collect block-local spilled candidates, calls, and block-local register spans.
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
					isFloat:  irIsFPBank(nd.typ),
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
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
				noteUse(uPos, nd.arg0)
				noteUse(uPos, nd.arg1)
				noteUse(uPos, nd.arg2)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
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

		// Record call clobbers strictly inside (startPos, endPos) for each candidate.
		if len(calls) > 0 {
			for i := range cands {
				c := &cands[i]
				for _, cl := range calls {
					if cl.pos > c.startPos && cl.pos < c.endPos {
						if f.hasGCAlloc && f.nodes[c.v].isGCRef {
							c.clobGP = ^regMask(0)
						} else {
							c.clobGP |= cl.clobGP
						}
						c.clobFP |= cl.clobFP
					}
				}
			}
		}

		// Populate per-register occupied spans inside this block for registers
		// that are NOT live across the block boundary.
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
			if irIsFPBank(nd.typ) {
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
		if f.isNeonArrayVectorizable(hdrID) || f.isNeonConstFillLoop(hdrID) || f.isNeonMapLoop(hdrID) || f.isNeonIndexedCopyLoop(hdrID) || f.isNeonReduceDAGLoop(hdrID) || f.isNeonF64x2DotLoop(hdrID) {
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
	promotedPhi := false
	nBlocks := len(f.blocks)
	nOrigNodes := len(f.nodes)
	if nBlocks < 3 || len(f.rpo) < 3 || f.numGapSlots >= 240 || f.hasGCAlloc {
		return false
	}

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

	loopLive := irArenaMake[uint64](f.tmpArena, words)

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
		// Require single-entry reducible loop (no side entries).
		// Sub-loops disable live-through lending (irSpillGap/irReloadGap) but still
		// allow zero-cost free hole registers (owner == regOwnerNone)!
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

		// Collect ALL exit blocks; live-through lending requires single-predecessor
		// non-trapping exits and a unique jump preheader, whereas free hole registers
		// work with arbitrary exits and sub-loops.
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

		// Quick check: are there any spilled candidates for this pass inside L?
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
				if vn.dead || vn.remat || vn.op.isConst() || vn.physReg != regNone || vn.homeSlot == railIRNoSlot || inLoop[vn.block] || (f.hasGCAlloc && vn.isGCRef) {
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
					case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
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

		// Compute exit-Phi inputs (values read on exit edges before exitBlks execute).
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

		// Compute touched registers inside L, call clobbers, and spilled candidates.
		var touchedGP, touchedFP regMask
		var callClobGP, callClobFP regMask
		markValReg := func(v uint16, dstGP, dstFP *regMask) {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return
			}
			nd := &f.nodes[v]
			if nd.physReg != regNone {
				if irIsFPBank(nd.typ) {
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

		// Track per-spilled-body-value last use position inside L.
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
						isFloat:  irIsFPBank(nd.typ),
					})
				}
				if nd.op == irMemCopy || nd.op == irMemFill || nd.op == irMemGrow {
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
			spilledInv = append(spilledInv, invCand{v: v, uses: cnt, isFloat: irIsFPBank(f.nodes[v].typ)})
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

		// Record all operand uses inside L (for touchedGP/FP and bodyCand endPos).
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
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
					noteUse(bid, uPos, nd.arg0, false)
					noteUse(bid, uPos, nd.arg1, false)
					noteUse(bid, uPos, nd.arg2, false)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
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
			// Mark Phi inputs on backedges / internal edges.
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

		// Map each register to its unique live-through owner across loopLive.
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
		var gpOwner, fpOwner [32]uint16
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
				if und.physReg != regNone && int(und.physReg) < 32 {
					arr := &gpOwner
					if irIsFPBank(und.typ) {
						arr = &fpOwner
					}
					if f.hasGCAlloc && und.isGCRef {
						arr[und.physReg] = regOwnerConflict
					} else if arr[und.physReg] == regOwnerNone {
						arr[und.physReg] = u
					} else if arr[und.physReg] != u {
						arr[und.physReg] = regOwnerConflict
					}
				} else if und.remat && !und.op.isConst() && und.arg0 != railIRNoVal && int(und.arg0) < len(f.nodes) {
					if br := f.nodes[und.arg0].physReg; br != regNone && int(br) < 32 {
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
			owner uint16 // regOwnerNone if completely free!
		}
		var gpLend, fpLend []lendCand
		var loopLentGP, loopLentFP regMask
		for _, bid := range loopBlks {
			loopLentGP |= lentBlkGP[bid]
			loopLentFP |= lentBlkFP[bid]
		}
		collectLend := func(pool []Reg, touched, clob, lent regMask, owners *[32]uint16, out *[]lendCand) {
			for _, r := range pool {
				if touched.has(r) || clob.has(r) || lent.has(r) || int(r) >= 32 {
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
		// Prefer completely free registers first, then lent live-through registers.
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
				// First try assigning a spilled header Phi of this bank.
				assignedAny := false
				promotedInvVal := uint16(railIRNoVal)
				if !invOnly {
					for pi, pnid := range spilledPhis {
						if !phiAssigned[pi] && irIsFPBank(f.nodes[pnid].typ) == isFloat && !(f.hasGCAlloc && callClobGP != 0 && f.nodes[pnid].isGCRef) {
							phiAssigned[pi] = true
							f.nodes[pnid].physReg = lc.r
							f.nodes[pnid].homeSlot = railIRNoSlot
							assignedAny = true
							promotedPhi = true
							break
						}
					}
					// Otherwise pack non-overlapping spilled body nodes into lc.r.
					if !assignedAny {
						lastEnd := int32(-1)
						for bi, bc := range spilledBody {
							if bodyAssigned[bi] || bc.isFloat != isFloat || (f.hasGCAlloc && callClobGP != 0 && f.nodes[bc.v].isGCRef) {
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
					// Append irSpillGap(u, gapSlot) at end of preID.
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
					// Prepend irReloadGap(gapSlot -> lc.r) at start of each exit block where lc.owner is live.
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
					case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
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
	return promotedPhi
}

// elimRedundantZeroExt eliminates irI64ExtendI32U(x) when x is already
// architecturally zero-extended to 64 bits on ARM64 (32-bit loads and 32-bit
// W-register ALU/compare/conversion ops). Eliminates redundant `mov w, w`
// instructions and halves GP register pressure when both x and zext(x) are live.
func (f *irFunc) elimRedundantZeroExt() {
	nNodes := len(f.nodes)
	if nNodes == 0 {
		return
	}
	isZeroExt32 := func(nd *irNode) bool {
		if nd.dead || nd.typ != mtI32 {
			return false
		}
		switch nd.op {
		case irLoad, irMemSize,
			irI32Add, irI32Sub, irI32Mul,
			irI32And, irI32Or, irI32Xor,
			irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr,
			irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap, irConstLUT32,
			irI32WrapI64, irI32Extend8S, irI32Extend16S,
			irI32Eqz, irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU,
			irI64Eqz, irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU,
			irF32Eq, irF32Ne, irF32Lt, irF32Gt, irF32Le, irF32Ge,
			irF64Eq, irF64Ne, irF64Lt, irF64Gt, irF64Le, irF64Ge,
			irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
			irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
			irI32ReinterpretF32, irV128Unary, irV128Binary:
			return true
		}
		return false
	}
	// isNonNegZeroExt32 reports whether an mtI32 node is guaranteed both zero-extended
	// in bits 32..63 AND non-negative (bit 31 == 0), making i64.extend_i32_s a no-op.
	isNonNegZeroExt32 := func(nd *irNode) bool {
		if nd.dead || nd.typ != mtI32 {
			return false
		}
		switch nd.op {
		case irLoad:
			sub := nd.sub &^ irMemFlagMask
			return sub == irMemI8U || sub == irMemI16U
		case irI32Clz, irI32Ctz, irI32Popcnt,
			irI32Eqz, irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU,
			irI64Eqz, irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU,
			irF32Eq, irF32Ne, irF32Lt, irF32Gt, irF32Le, irF32Ge,
			irF64Eq, irF64Ne, irF64Lt, irF64Gt, irF64Le, irF64Ge:
			return true
		case irI32And:
			if nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes {
				c := &f.nodes[nd.arg1]
				return c.op == irConstI32 && (uint32(c.imm64)&0x80000000) == 0
			}
		case irI32ShrU:
			if nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes {
				c := &f.nodes[nd.arg1]
				return c.op == irConstI32 && (c.imm64&31) >= 1
			}
		case irV128Unary:
			return nd.imm32 == 22 || nd.imm32 == 25 || nd.imm32 == 83 || nd.imm32 == 99 || nd.imm32 == 131 || nd.imm32 == 163 || nd.imm32 == 195 || nd.imm32 == 196
		case irV128Binary:
			return nd.imm32 == 100 || nd.imm32 == 132 || nd.imm32 == 164
		}
		return false
	}
	// isZeroExt64To32 reports whether an mtI64 node is guaranteed to have bits 32..63
	// all zero, making i32.wrap_i64 a no-op on ARM64.
	isZeroExt64To32 := func(nd *irNode) bool {
		if nd.dead || nd.typ != mtI64 {
			return false
		}
		switch nd.op {
		case irI64Clz, irI64Ctz, irI64Popcnt, irI64ExtendI32U:
			return true
		case irI64ShrU:
			if nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes {
				c := &f.nodes[nd.arg1]
				return c.op == irConstI64 && (c.imm64&63) >= 32
			}
		case irI64And:
			if nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes {
				c := &f.nodes[nd.arg1]
				return c.op == irConstI64 && c.imm64 <= 0xFFFFFFFF
			}
		case irLoad:
			sub := nd.sub &^ irMemFlagMask
			return sub == irMemI8U || sub == irMemI16U || sub == irMemI32U
		}
		return false
	}
	var remap map[uint16]uint16
	var wrapRemap map[uint16]bool
	for nid := 0; nid < nNodes; nid++ {
		nd := &f.nodes[nid]
		if nd.dead || nd.arg0 == railIRNoVal || int(nd.arg0) >= nNodes {
			continue
		}
		if nd.op == irI64ExtendI32U && isZeroExt32(&f.nodes[nd.arg0]) {
			if remap == nil {
				remap = make(map[uint16]uint16, 16)
			}
			remap[uint16(nid)] = nd.arg0
		} else if nd.op == irI64ExtendI32S && isNonNegZeroExt32(&f.nodes[nd.arg0]) {
			if remap == nil {
				remap = make(map[uint16]uint16, 16)
			}
			remap[uint16(nid)] = nd.arg0
		} else if nd.op == irI32WrapI64 {
			src := &f.nodes[nd.arg0]
			// Narrow i32.wrap_i64(i64.shl(x, C)) -> i32.shl(x, C) for 1 <= C <= 31 so
			// ARM64 can emit a single 32-bit shift or fuse into ADD/SUB shifted operand.
			if !src.dead && src.op == irI64Shl && src.arg0 != railIRNoVal && src.arg1 != railIRNoVal &&
				int(src.arg0) < nNodes && int(src.arg1) < nNodes &&
				!f.nodes[src.arg0].op.isConst() && f.nodes[src.arg1].op == irConstI64 &&
				len(f.nodes)+1 < int(railIRNoVal) {
				sh := f.nodes[src.arg1].imm64 & 63
				if sh >= 1 && sh <= 31 {
					cID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irConstI32, typ: mtI32, imm64: sh, remat: true,
						arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, block: nd.block,
					})
					nd = &f.nodes[nid]
					nd.op = irI32Shl
					nd.arg0 = src.arg0
					nd.arg1 = cID
					continue
				}
			}
			if isZeroExt64To32(src) {
				if remap == nil {
					remap = make(map[uint16]uint16, 16)
				}
				if wrapRemap == nil {
					wrapRemap = make(map[uint16]bool, 8)
				}
				remap[uint16(nid)] = nd.arg0
				wrapRemap[uint16(nid)] = true
			}
		}
	}
	if len(remap) == 0 {
		return
	}
	// irGlobalSet inspects arg0.typ to pick st64 vs st32; keep any remapped node
	// consumed by irGlobalSet untouched. For i32.wrap_i64 -> mtI64 remaps, also
	// keep nodes consumed by termCond/call/return untouched so their mtI32 type
	// remains intact for downstream passes.
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if len(wrapRemap) > 0 && b.termCond != railIRNoVal && wrapRemap[b.termCond] {
			delete(remap, b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irGlobalSet {
				delete(remap, nd.arg0)
			} else if len(wrapRemap) > 0 && (nd.op == irCall || nd.op == irCallIndirect) {
				for k := uint16(0); k < nd.arg1; k++ {
					v := f.extraArgs[nd.arg0+k]
					if wrapRemap[v] {
						delete(remap, v)
					}
				}
			}
		}
	}
	if len(remap) == 0 {
		return
	}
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
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
				nd.arg0 = sub(nd.arg0)
				nd.arg1 = sub(nd.arg1)
				nd.arg2 = sub(nd.arg2)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi:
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
	for nid := range remap {
		f.nodes[nid].dead = true
	}
}

// peepholeUmulh recognizes LLVM's standard 16-instruction software 64x64->128-bit
// unsigned multiply idiom (a_hi*b_hi + (a_hi*b_lo)>>32 + (a_lo*b_hi)>>32 + carry>>32)
// and rewrites the high 64-bit result to a single irI64Umulh(a, b) (and matching
// low 64-bit reconstruction to irI64Mul(a, b)). Subsequent runDCE deletes all 14
// intermediate half-product nodes.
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
		if nd.op == irI64And {
			if nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes && f.nodes[nd.arg1].op == irConstI64 && f.nodes[nd.arg1].imm64 == 0xFFFFFFFF {
				return nd.arg0, true
			}
			if nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes && f.nodes[nd.arg0].op == irConstI64 && f.nodes[nd.arg0].imm64 == 0xFFFFFFFF {
				return nd.arg1, true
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
	// isZeroUpper32 reports whether i64 value v is provably in [0, 0xFFFFFFFF].
	isZeroUpper32 := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= nNodes {
			return false
		}
		nd := &f.nodes[v]
		switch nd.op {
		case irConstI64:
			return nd.imm64 <= 0xFFFFFFFF
		case irI64ExtendI32U:
			return true
		case irI64And:
			return (nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes && f.nodes[nd.arg1].op == irConstI64 && f.nodes[nd.arg1].imm64 <= 0xFFFFFFFF) ||
				(nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes && f.nodes[nd.arg0].op == irConstI64 && f.nodes[nd.arg0].imm64 <= 0xFFFFFFFF)
		case irI64ShrU:
			return nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes && f.nodes[nd.arg1].op == irConstI64 && (f.nodes[nd.arg1].imm64&63) >= 32
		}
		return false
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
		// Pass 1: Match larger 64x64->128 schoolbook idioms (3-term & 4-term) FIRST
		// so the smaller 64x32 matcher cannot cannibalize an inner `(t >> 32)` subexpression
		// (where `c = b & 0xFFFFFFFF` satisfies isZeroUpper32).
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irI64Add {
				continue
			}
			var termsBuf [5]uint16
			terms := flattenAdd(nid, termsBuf[:0], 5)
			// 3-term schoolbook 64x64->128 high-half idiom:
			//   t  = pHL + (pLL >> 32)         [or pLH + (pLL >> 32)]
			//   u  = pLH + (t & 0xffffffff)    [or pHL + (t & 0xffffffff)]
			//   hi = pHH + (t >> 32) + (u >> 32)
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
						if !ok {
							hiCnt = -1
							break
						}
						hiPair[hiCnt] = inner
						hiCnt++
					}
					if hiCnt == 2 {
						// Match (tID, uID) in either order:
						// tID = add(pCross1, pLL>>32), uID = add(pCross2, tID&0xffffffff)
						match3Term := func(tID, uID uint16) bool {
							if int(tID) >= nNodes || int(uID) >= nNodes {
								return false
							}
							tn, un := &f.nodes[tID], &f.nodes[uID]
							if tn.dead || un.dead || tn.op != irI64Add || un.op != irI64Add {
								return false
							}
							// Extract pCross1 and pLL from tID.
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
							// Require pCross2 to be the OTHER cross product (or same when aVal == bVal).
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
		// Pass 2: Match standalone 64x32->128 high-half idioms (constant or dynamic 32-bit c):
		// ((a>>32)*c + (((a&0xffffffff)*c)>>32))>>32 == umulh(a, c) for 0 <= c <= 0xffffffff.
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irI64ShrU || nd.arg0 == railIRNoVal || nd.arg1 == railIRNoVal || int(nd.arg1) >= nNodes {
				continue
			}
			sh := &f.nodes[nd.arg1]
			if sh.op != irConstI64 || (sh.imm64&63) != 32 || int(nd.arg0) >= nNodes {
				continue
			}
			sum := &f.nodes[nd.arg0]
			if sum.dead || sum.op != irI64Add {
				continue
			}
			match64x32 := func(hiProdID, loCarryID uint16) (uint16, uint16, bool) {
				if hiProdID == railIRNoVal || loCarryID == railIRNoVal || int(hiProdID) >= nNodes || int(loCarryID) >= nNodes {
					return 0, 0, false
				}
				hp := &f.nodes[hiProdID]
				if hp.dead || hp.op != irI64Mul {
					return 0, 0, false
				}
				var aVal, cVal uint16
				if a, ok := isHi32(hp.arg0); ok && isZeroUpper32(hp.arg1) {
					aVal, cVal = a, hp.arg1
				} else if a, ok := isHi32(hp.arg1); ok && isZeroUpper32(hp.arg0) {
					aVal, cVal = a, hp.arg0
				} else {
					return 0, 0, false
				}
				loProdID, ok := isHi32(loCarryID)
				if !ok || int(loProdID) >= nNodes {
					return 0, 0, false
				}
				lp := &f.nodes[loProdID]
				if lp.dead || lp.op != irI64Mul {
					return 0, 0, false
				}
				sameC := func(v uint16) bool {
					if v == cVal {
						return true
					}
					return v != railIRNoVal && int(v) < nNodes &&
						f.nodes[cVal].op == irConstI64 && f.nodes[v].op == irConstI64 &&
						f.nodes[v].imm64 == f.nodes[cVal].imm64
				}
				if a0, ok := isLo32(lp.arg0); ok && a0 == aVal && sameC(lp.arg1) {
					return aVal, cVal, true
				}
				if a0, ok := isLo32(lp.arg1); ok && a0 == aVal && sameC(lp.arg0) {
					return aVal, cVal, true
				}
				return 0, 0, false
			}
			if aVal, cVal, ok := match64x32(sum.arg0, sum.arg1); ok {
				nd.op = irI64Umulh
				nd.arg0 = aVal
				nd.arg1 = cVal
				continue
			}
			if aVal, cVal, ok := match64x32(sum.arg1, sum.arg0); ok {
				nd.op = irI64Umulh
				nd.arg0 = aVal
				nd.arg1 = cVal
				continue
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

// dedupConstants deduplicates identical non-remat constants (F32, F64, I64, I32)
// within block 0 and within each basic block (e.g. loop preheaders after LICM
// or unrolled copies), eliminating redundant constant loads and register pressure.
func (f *irFunc) dedupConstants() bool {
	if len(f.blocks) == 0 || len(f.nodes) == 0 {
		return false
	}
	type constKey struct {
		op   irOp
		bits uint64
	}
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	nNodes := len(f.nodes)
	var entryMap map[constKey]uint16
	var remap []uint16
	hasRemap := false
	setRemap := func(oldV, newV uint16) {
		if remap == nil {
			remap = irArenaMakeNoZero[uint16](f.tmpArena, nNodes)
			for i := range remap {
				remap[i] = railIRNoVal
			}
		}
		remap[oldV] = newV
		hasRemap = true
	}
	scanBlock := func(bid uint16, isEntry bool) {
		b := &f.blocks[bid]
		var blkMap map[constKey]uint16
		nNonRemat := 0
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if !nd.dead && !nd.remat && nd.op.isConst() {
				nNonRemat++
			}
		}
		if nNonRemat == 0 {
			return
		}
		if isEntry {
			entryMap = make(map[constKey]uint16, nNonRemat)
		} else if nNonRemat >= 2 {
			blkMap = make(map[constKey]uint16, nNonRemat)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.remat || !nd.op.isConst() || nd.op == irConstV128 {
				continue
			}
			k := constKey{op: nd.op, bits: nd.imm64}
			if !isEntry && entryMap != nil {
				if prev, ok := entryMap[k]; ok {
					setRemap(nid, prev)
					nd.dead = true
					continue
				}
			}
			m := blkMap
			if isEntry {
				m = entryMap
			}
			if m != nil {
				if prev, ok := m[k]; ok {
					setRemap(nid, prev)
					nd.dead = true
				} else {
					m[k] = nid
				}
			}
		}
	}
	scanBlock(0, true)
	for _, bid := range f.rpo {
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
			if nv == railIRNoVal {
				return v
			}
			v = nv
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
			f.remapNodeArgs(nd, sub)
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
	return true
}

// promoteLoopGlobals promotes read-modify-write Wasm globals inside an innermost
// call-free loop (including multi-block loops with if/else diamonds) into register
// Phis, eliminating 3-load pointer-chasing irGlobalGet chains while keeping
// irGlobalSet write-through for exact trap semantics.
func (f *irFunc) promoteLoopGlobals(
	hdrID, preID uint16,
	hdrRPO int,
	natBlks []uint16,
	rpoIdx []int,
	dominates func(a, b uint16) bool,
	calleeClobbers []calleeClobberSummary,
) {
	hdr := &f.blocks[hdrID]
	pre := &f.blocks[preID]
	if len(natBlks) == 0 || len(natBlks) > 96 || len(f.nodes) >= railIRMaxNodes-64 || len(f.phis) >= 65500 {
		return
	}
	// Build a local membership set and verify acyclic innermost loop body
	// (no nested sub-loops and every non-header pred is strictly earlier in RPO).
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
	for _, bid := range bodyRPO {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irGlobalGet && nd.op != irGlobalSet) {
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
	if len(stats) == 0 {
		return
	}
	slices.SortFunc(stats, func(a, b gStat) int {
		if c := cmp.Compare(b.gets+b.sets, a.gets+a.sets); c != 0 {
			return c
		}
		return cmp.Compare(a.g, b.g)
	})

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

	totalCalls := 0
	for _, bid := range bodyRPO {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op == irCall || nd.op == irCallIndirect {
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
		if irIsFPBank(st.typ) {
			if fpPromoted >= 6 {
				continue
			}
		} else {
			if gpPromoted >= 6 {
				continue
			}
		}
		if len(f.nodes)+len(bodyRPO)+totalCalls+4 >= railIRMaxNodes || len(f.phis)+len(bodyRPO)+2 >= 65530 {
			break
		}
		g := st.g
		// 1. Hoist initial global.get to preheader and create header Phi.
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

		// 2. Walk loop blocks in RPO order, inserting merge Phis at multi-pred joins.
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
						copy(b.nodes[ni+2:], b.nodes[ni+1:len(b.nodes)-1])
						b.nodes[ni+1] = reID
						ni++
						curVal = reID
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
		if irIsFPBank(st.typ) {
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
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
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
			case irGlobalGet, irMemSize, irHostConstBase, irConstV128:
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
// hoisted magic/divisor constants + MSUB). Enables runLICM to hoist magic constants
// out of loops and shares the quotient when a loop computes both x/d and x%d.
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
	provenPosPow2 := func(d, useBlk uint16) (ok bool, shiftNode uint16) {
		if d == railIRNoVal || int(d) >= len(f.nodes) {
			return false, railIRNoVal
		}
		dn := &f.nodes[d]
		if dn.dead {
			return false, railIRNoVal
		}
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
									physReg: regNone, homeSlot: railIRNoSlot, remat: false,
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
								// Exact 64-bit UMULH quotient for any non-pow2 uint32 d >= 3:
								// floor(uint64(x) * (floor((2^64-1)/d) + 1) / 2^64) == x / d.
								// Emitting cMag64 as an SSA irConstI64 lets LICM hoist the 4x MOVZ/MOVK
								// out of the loop instead of rematerializing it on every iteration!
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
						// Emit rem = x - (q * d) -> fuses into MSUB!
						cD := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, imm64: uint64(d), block: bid,
							physReg: regNone, homeSlot: railIRNoSlot, remat: false,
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
							if !isRem && shift == 0 {
								nd = &f.nodes[nid]
								nd.op = irI64Umulh
								nd.arg0 = x
								nd.arg1 = cMag
								qCache[key] = nid
								newNodes = append(newNodes, nid)
								changed = true
								continue
							}
							hiID := uint16(len(f.nodes))
							f.nodes = append(f.nodes, irNode{
								op: irI64Umulh, typ: mtI64, arg0: x, arg1: cMag, block: bid,
								physReg: regNone, homeSlot: railIRNoSlot,
							})
							newNodes = append(newNodes, hiID)
							qID = hiID
							if shift > 0 {
								cSh := uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irConstI64, typ: mtI64, imm64: uint64(shift), block: bid,
									physReg: regNone, homeSlot: railIRNoSlot, remat: true,
								})
								newNodes = append(newNodes, cSh)
								if !isRem {
									nd = &f.nodes[nid]
									nd.op = irI64ShrU
									nd.arg0 = hiID
									nd.arg1 = cSh
									qCache[key] = nid
									newNodes = append(newNodes, nid)
									changed = true
									continue
								}
								qID = uint16(len(f.nodes))
								f.nodes = append(f.nodes, irNode{
									op: irI64ShrU, typ: mtI64, arg0: hiID, arg1: cSh, block: bid,
									physReg: regNone, homeSlot: railIRNoSlot,
								})
								newNodes = append(newNodes, qID)
							}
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
							physReg: regNone, homeSlot: railIRNoSlot, remat: false,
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
							// x >= 0: trunc(x / ad) == uint32(x) / uint32(ad), skip sign adjustment!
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
									physReg: regNone, homeSlot: railIRNoSlot, remat: false,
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
								physReg: regNone, homeSlot: railIRNoSlot, remat: false,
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
						// neg == true: q = 0 - qPos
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
					// rem = x - qPos * ad (identical for +ad and -ad) -> fuses into MSUB32!
					cD := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irConstI32, typ: mtI32, imm64: ad, block: bid,
						physReg: regNone, homeSlot: railIRNoSlot, remat: false,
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
						physReg: regNone, homeSlot: railIRNoSlot, remat: false,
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
				f.remapNodeArgs(nd, sub)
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

func (f *irFunc) isNonNullAddr(addrID uint16) bool {
	if addrID == railIRNoVal || int(addrID) >= len(f.nodes) {
		return false
	}
	an := &f.nodes[addrID]
	if an.op != irGCV6Decode || an.arg0 == railIRNoVal || int(an.arg0) >= len(f.nodes) {
		return false
	}
	rn := &f.nodes[an.arg0]
	return (rn.op == irParam && rn.imm32 < 64 && f.nonNullParams&(1<<rn.imm32) != 0) ||
		rn.op == irGCV6AsNonNull ||
		rn.op == irGCV6StructAlloc || rn.op == irGCV6ArrayAlloc ||
		(rn.op == irGCV6RefCast && rn.sub&1 == 0)
}

// cseDominatedGCV6Metadata eliminates dominated duplicate WasmGC v6 metadata
// nodes (irGCV6AsNonNull, irGCV6Decode, irGCV6ArrayLen, and payload addr+8).
func (f *irFunc) cseDominatedGCV6Metadata(domIn, domOut []int32) {
	nNodes := len(f.nodes)
	if nNodes == 0 || len(f.rpo) == 0 {
		return
	}
	hasGC := false
	for i := range f.nodes {
		nd := &f.nodes[i]
		if !nd.dead && (nd.op == irGCV6AsNonNull || nd.op == irGCV6Decode || nd.op == irGCV6ArrayLen || nd.op == irGCV6TypeHeader) {
			hasGC = true
			break
		}
	}
	if !hasGC {
		return
	}

	dominates := func(a, b uint16) bool {
		ia := domIn[a]
		return ia != 0 && ia <= domIn[b] && domOut[b] <= domOut[a]
	}

	// Prove non-null SSA values (non-null params, AsNonNull, non-null RefCast,
	// and phis whose every incoming edge is non-null or guarded by a branch
	// proving val != 0).
	edgeProvesNonNull := func(pred, dst, val uint16) bool {
		if pred == railIRNoBlock || int(pred) >= len(f.blocks) || val == railIRNoVal {
			return false
		}
		pb := &f.blocks[pred]
		if pb.term != irTermBranch || pb.termCond == railIRNoVal || int(pb.termCond) >= nNodes {
			return false
		}
		cn := &f.nodes[pb.termCond]
		if pb.termCond == val && pb.succ0 == dst && pb.succ1 != dst {
			return true
		}
		switch cn.op {
		case irI64Eqz, irI32Eqz:
			return cn.arg0 == val && pb.succ1 == dst && pb.succ0 != dst
		case irI64Ne, irI32Ne:
			if pb.succ0 == dst && pb.succ1 != dst {
				if cn.arg0 == val && cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op.isConst() && f.nodes[cn.arg1].imm64 == 0 {
					return true
				}
				if cn.arg1 == val && cn.arg0 != railIRNoVal && f.nodes[cn.arg0].op.isConst() && f.nodes[cn.arg0].imm64 == 0 {
					return true
				}
			}
		case irI64Eq, irI32Eq:
			if pb.succ1 == dst && pb.succ0 != dst {
				if cn.arg0 == val && cn.arg1 != railIRNoVal && f.nodes[cn.arg1].op.isConst() && f.nodes[cn.arg1].imm64 == 0 {
					return true
				}
				if cn.arg1 == val && cn.arg0 != railIRNoVal && f.nodes[cn.arg0].op.isConst() && f.nodes[cn.arg0].imm64 == 0 {
					return true
				}
			}
		}
		return false
	}

	nonNull := make([]bool, nNodes)
	for i := range f.nodes {
		nd := &f.nodes[i]
		if nd.dead {
			continue
		}
		if (nd.op == irParam && nd.imm32 < 64 && f.nonNullParams&(1<<nd.imm32) != 0) ||
			nd.op == irGCV6AsNonNull ||
			nd.op == irGCV6StructAlloc || nd.op == irGCV6ArrayAlloc ||
			(nd.op == irGCV6RefCast && nd.sub&1 == 0) {
			nonNull[i] = true
		}
	}
	for iter := 0; iter < 4; iter++ {
		prog := false
		for pi := range f.phis {
			pd := &f.phis[pi]
			if pd.inCount == 0 || nonNull[pd.valID] || f.nodes[pd.valID].dead {
				continue
			}
			allNN := true
			for k := uint16(0); k < pd.inCount; k++ {
				inp := f.phiInputs[pd.inStart+uint32(k)]
				if inp.val == railIRNoVal || inp.val == pd.valID {
					continue
				}
				if !nonNull[inp.val] && !edgeProvesNonNull(inp.pred, pd.block, inp.val) {
					allNN = false
					break
				}
			}
			if allNN {
				nonNull[pd.valID] = true
				prog = true
			}
		}
		if !prog {
			break
		}
	}

	type cseEntry struct {
		op    irOp
		arg0  uint16
		blk   uint16
		val   uint16
		epoch uint32
	}
	seen := make([]cseEntry, 0, 16)
	var remap []uint16
	resolve := func(v uint16) uint16 {
		if remap == nil || v == railIRNoVal || int(v) >= len(remap) {
			return v
		}
		for remap[v] != v {
			v = remap[v]
		}
		return v
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		var gcEpoch uint32
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			// Canonicalize inputs first so cascaded Decode(AsNonNull(x)) and
			// ArrayLen(Decode(x)) and Payload(Decode(x)+8) unify in one RPO pass.
			if remap != nil {
				if nd.arg0 != railIRNoVal && nd.op != irPhi && nd.op != irCall && nd.op != irCallIndirect {
					nd.arg0 = resolve(nd.arg0)
				}
				if nd.arg1 != railIRNoVal && nd.op != irPhi && nd.op != irCall && nd.op != irCallIndirect {
					nd.arg1 = resolve(nd.arg1)
				}
				if nd.arg2 != railIRNoVal && (nd.op == irSelect || nd.op == irMemCopy || nd.op == irMemFill || nd.op == irMemScanI32 || nd.op == irV128Ternary || ((nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0)) {
					nd.arg2 = resolve(nd.arg2)
				}
			}
			if nd.op == irGCV6StructAlloc || nd.op == irGCV6ArrayAlloc || (f.hasAllocCall && (nd.op == irCall || nd.op == irCallIndirect)) {
				gcEpoch++
				continue
			}

			var keyOp irOp
			var keyArg uint16
			checkGCPath := false
			switch nd.op {
			case irGCV6AsNonNull:
				// Eliminate AsNonNull if arg0 is already provably non-null (or
				// immediately guarded by single-predecessor branch proving arg0 != 0).
				if nd.arg0 != railIRNoVal && (nonNull[nd.arg0] || (len(b.preds) == 1 && edgeProvesNonNull(b.preds[0], bid, nd.arg0))) {
					if remap == nil {
						remap = make([]uint16, nNodes)
						for i := range remap {
							remap[i] = uint16(i)
						}
					}
					remap[nid] = nd.arg0
					nd.dead = true
					continue
				}
				keyOp = nd.op
				keyArg = nd.arg0
			case irGCV6TypeHeader:
				keyOp = nd.op
				keyArg = uint16(nd.imm32)
			case irGCV6Decode:
				if f.hasGCAlloc {
					checkGCPath = true
				}
				keyOp = nd.op
				keyArg = nd.arg0
			case irGCV6ArrayLen:
				// Array length is immutable: if decoding a known irGCV6ArrayAlloc,
				// fold directly to the allocation's length operand (enabling BCE!).
				if nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irGCV6Decode {
					ref := f.nodes[nd.arg0].arg0
					if ref != railIRNoVal && f.nodes[ref].op == irGCV6AsNonNull {
						ref = f.nodes[ref].arg0
					}
					if ref != railIRNoVal && f.nodes[ref].op == irGCV6ArrayAlloc {
						lenVal := f.nodes[ref].arg0
						if lenVal != railIRNoVal && dominates(f.nodes[lenVal].block, bid) {
							if remap == nil {
								remap = make([]uint16, nNodes)
								for i := range remap {
									remap[i] = uint16(i)
								}
							}
							remap[nid] = lenVal
							nd.dead = true
							continue
						}
					}
				}
				if f.hasGCAlloc {
					checkGCPath = true
				}
				keyOp = nd.op
				keyArg = nd.arg0
			case irI64Add:
				if f.hasGCAlloc {
					checkGCPath = true
				}
				if nd.arg0 != railIRNoVal && nd.arg1 != railIRNoVal &&
					f.nodes[nd.arg0].op == irGCV6Decode &&
					f.nodes[nd.arg1].op == irConstI64 && f.nodes[nd.arg1].imm64 == 8 {
					keyOp = irI64Add
					keyArg = nd.arg0
				} else {
					continue
				}
			default:
				continue
			}

			found := railIRNoVal
			for _, e := range seen {
				if e.op == keyOp && e.arg0 == keyArg {
					if checkGCPath {
						if e.blk == bid && e.epoch == gcEpoch {
							found = e.val
							break
						}
					} else if dominates(e.blk, bid) {
						found = e.val
						break
					}
				}
			}
			if found != railIRNoVal {
				if remap == nil {
					remap = make([]uint16, nNodes)
					for i := range remap {
						remap[i] = uint16(i)
					}
				}
				remap[nid] = found
				nd.dead = true
			} else {
				seen = append(seen, cseEntry{op: keyOp, arg0: keyArg, blk: bid, val: nid, epoch: gcEpoch})
			}
		}
	}
	if remap == nil {
		return
	}

	// Rewrite any remaining references (calls, terminators, phis, and non-RPO nodes).
	for i := range f.nodes {
		nd := &f.nodes[i]
		if nd.dead || nd.op == irPhi {
			continue
		}
		if nd.op == irCall || nd.op == irCallIndirect {
			if nd.op == irCallIndirect && nd.arg2 != railIRNoVal {
				nd.arg2 = resolve(nd.arg2)
			}
			continue
		}
		if nd.arg0 != railIRNoVal {
			nd.arg0 = resolve(nd.arg0)
		}
		if nd.arg1 != railIRNoVal {
			nd.arg1 = resolve(nd.arg1)
		}
		if nd.arg2 != railIRNoVal {
			nd.arg2 = resolve(nd.arg2)
		}
	}
	for i := range f.extraArgs {
		f.extraArgs[i] = resolve(f.extraArgs[i])
	}
	for i := range f.phiInputs {
		if f.phiInputs[i].val != railIRNoVal {
			f.phiInputs[i].val = resolve(f.phiInputs[i].val)
		}
	}
	for i := range f.blocks {
		b := &f.blocks[i]
		if b.termCond != railIRNoVal {
			b.termCond = resolve(b.termCond)
		}
	}
}

// runV6LoopFreeCSE computes the dominator tree for loop-free WasmGC v6
// functions and runs cseDominatedGCV6Metadata so chained casts/decodes/headers
// share a single dominated load.
func (f *irFunc) runV6LoopFreeCSE() {
	if len(f.nodes) == 0 || len(f.rpo) < 2 {
		return
	}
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
	if cap(f.raIdom) < len(f.blocks) {
		f.raIdom = irArenaMakeNoZero[int](f.arena, len(f.blocks))
	} else {
		f.raIdom = f.raIdom[:len(f.blocks)]
	}
	idom := f.raIdom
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
	domIn, domOut := f.buildDomTimes(idom)
	f.cseDominatedGCV6Metadata(domIn, domOut)
}

// elimGCV6BoundsChecks eliminates redundant irGCV6BoundsCheck(idx, arrLen) nodes
// dominated by a signed or unsigned range check proving 0 <= idx < arrLen.
// Uses f.raIdom / f.raRPOIdx already computed by runLICM.
func (f *irFunc) elimGCV6BoundsChecks() {
	nNodes := len(f.nodes)
	if nNodes == 0 || len(f.raIdom) < len(f.blocks) || len(f.raRPOIdx) < len(f.blocks) {
		return
	}
	hasCheck := false
	for i := range f.nodes {
		if !f.nodes[i].dead && (f.nodes[i].op == irGCV6BoundsCheck || f.nodes[i].op == irGCV6AsNonNull) {
			hasCheck = true
			break
		}
	}
	if !hasCheck {
		return
	}

	rpoIdx := f.raRPOIdx
	idom := f.raIdom
	dominates := func(a, b uint16) bool {
		if a == b {
			return true
		}
		if rpoIdx[a] < 0 || rpoIdx[b] < 0 {
			return false
		}
		cur := int(b)
		for cur >= 0 && rpoIdx[cur] > rpoIdx[a] {
			next := idom[cur]
			if next == cur {
				break
			}
			cur = next
		}
		return cur == int(a)
	}

	// Step 1: Collect provably non-negative i32 SSA values (0 <= int32(v) <= 0x7fffffff).
	nonNeg := make([]bool, nNodes)
	for i := range f.nodes {
		nd := &f.nodes[i]
		if nd.dead {
			continue
		}
		switch nd.op {
		case irConstI32:
			if int32(nd.imm64) >= 0 {
				nonNeg[i] = true
			}
		case irLoad, irGCV6StructGet, irGCV6ArrayLoad:
			sub := nd.sub &^ irMemFlagMask
			if sub == irMemI8U || sub == irMemI16U {
				nonNeg[i] = true
			}
		case irI32And:
			if (nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irConstI32 && int32(f.nodes[nd.arg0].imm64) >= 0) ||
				(nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 && int32(f.nodes[nd.arg1].imm64) >= 0) {
				nonNeg[i] = true
			}
		case irI32ShrU:
			if nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32 && (f.nodes[nd.arg1].imm64&31) >= 1 {
				nonNeg[i] = true
			}
		}
	}

	// Step 1b: Proven non-negative loop induction phis:
	//   phi(preheader: nonNeg, backedge: phi + step) with 1 <= step <= 0x3fffffff
	//   where the loop continues only when phi <s bound (or phi+step <s bound when
	//   preVal + step cannot overflow int32) and bound + (step - 1) <= 0x7fffffff.
	//   Note: when step == 1, ANY signed i32 bound guarantees phi <= 0x7ffffffe so
	//   phi + 1 <= 0x7fffffff can never overflow int32.
	isSmallUnsignedLoad := func(v uint16) bool {
		if v == railIRNoVal || int(v) >= nNodes {
			return false
		}
		nd := &f.nodes[v]
		if nd.op == irLoad || nd.op == irGCV6StructGet || nd.op == irGCV6ArrayLoad {
			sub := nd.sub &^ irMemFlagMask
			return sub == irMemI8U || sub == irMemI16U
		}
		return false
	}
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
		var preVal, backVal uint16
		var backBlk uint16
		if rpoIdx[in0.pred] < rpoIdx[pd.block] && rpoIdx[in1.pred] >= rpoIdx[pd.block] {
			preVal, backVal, backBlk = in0.val, in1.val, in1.pred
		} else if rpoIdx[in1.pred] < rpoIdx[pd.block] && rpoIdx[in0.pred] >= rpoIdx[pd.block] {
			preVal, backVal, backBlk = in1.val, in0.val, in0.pred
		} else {
			continue
		}
		if preVal == railIRNoVal || backVal == railIRNoVal || !nonNeg[preVal] {
			continue
		}
		bn := &f.nodes[backVal]
		if bn.op != irI32Add {
			continue
		}
		var step int32
		if bn.arg0 == pd.valID && bn.arg1 != railIRNoVal && f.nodes[bn.arg1].op == irConstI32 {
			step = int32(f.nodes[bn.arg1].imm64)
		} else if bn.arg1 == pd.valID && bn.arg0 != railIRNoVal && f.nodes[bn.arg0].op == irConstI32 {
			step = int32(f.nodes[bn.arg0].imm64)
		} else {
			continue
		}
		if step <= 0 || step > 0x3fffffff {
			continue
		}
		// Ensure preVal + step cannot overflow int32 on iteration 1 if guarded by backVal <s bound.
		preSmall := false
		if pn := &f.nodes[preVal]; pn.op == irConstI32 {
			c := int64(int32(pn.imm64))
			preSmall = c >= 0 && c+int64(step) <= 0x7fffffff
		} else if isSmallUnsignedLoad(preVal) && step <= 0x7fff0000 {
			preSmall = true
		}
		// Ensure bound - 1 + step cannot overflow int32.
		boundSafeForStep := func(v uint16) bool {
			if v == railIRNoVal || int(v) >= nNodes {
				return false
			}
			if step == 1 {
				// Signed comparison `<s bound` implies LHS <= 0x7ffffffe, so LHS + 1 <= 0x7fffffff.
				return true
			}
			nd := &f.nodes[v]
			if nd.op == irConstI32 {
				return int64(int32(nd.imm64))+int64(step-1) <= 0x7fffffff
			}
			return isSmallUnsignedLoad(v) && step <= 0x7fff0000
		}
		// Ensure bound - 1 + 2*step cannot overflow int32 so even on an exiting
		// iteration after a taken `phi <s bound` backedge, `backVal = phi + step`
		// stays non-negative.
		boundSafeForTwoSteps := func(v uint16) bool {
			if v == railIRNoVal || int(v) >= nNodes {
				return false
			}
			nd := &f.nodes[v]
			if nd.op == irConstI32 {
				return int64(int32(nd.imm64))-1+2*int64(step) <= 0x7fffffff
			}
			return isSmallUnsignedLoad(v) && step <= 0x3fff0000
		}
		// Check if backBlk (bottom-tested loop) or hdr (top-tested loop) guards
		// the backedge with `phi <s bound` or `phi + step <s bound`.
		// Return (okPhi, okBack) separately: `phi <s bound` proves the backedge
		// input stays non-negative (so phi >= 0), but on the exiting iteration
		// `phi + step` can still wrap to negative unless preSmall && bound - 1 + 2*step <= 0x7fffffff.
		guardedPhi, guardedBack := false, false
		checkGuard := func(blk *irBlock, loopSucc uint16) (bool, bool) {
			if blk.term != irTermBranch || blk.termCond == railIRNoVal || blk.succ0 == blk.succ1 {
				return false, false
			}
			cn := &f.nodes[blk.termCond]
			isTrueEdge := blk.succ0 == loopSucc
			if !isTrueEdge && blk.succ1 != loopSucc {
				return false, false
			}
			op := cn.op
			a0, a1 := cn.arg0, cn.arg1
			if op == irI32Eqz && a0 != railIRNoVal {
				cn = &f.nodes[a0]
				op, a0, a1 = cn.op, cn.arg0, cn.arg1
				isTrueEdge = !isTrueEdge
			}
			evalBound := func(lhs, bound uint16) (bool, bool) {
				if !boundSafeForStep(bound) {
					return false, false
				}
				if lhs == backVal && preSmall {
					// On iter 0, preSmall proves 0 <= preVal + step <= 0x7fffffff;
					// on iter k >= 1, previous taken backedge proved phi <s bound,
					// so boundSafeForStep proves 0 <= phi + step <= 0x7fffffff even
					// on the exiting iteration.
					return true, true
				}
				if lhs == pd.valID {
					return true, preSmall && boundSafeForTwoSteps(bound)
				}
				return false, false
			}
			if isTrueEdge {
				if op == irI32LtS {
					return evalBound(a0, a1)
				}
				if op == irI32GtS {
					return evalBound(a1, a0)
				}
			} else {
				if op == irI32GeS {
					return evalBound(a0, a1)
				}
				if op == irI32LeS {
					return evalBound(a1, a0)
				}
			}
			return false, false
		}
		if okP, okB := checkGuard(&f.blocks[backBlk], pd.block); okP {
			guardedPhi, guardedBack = okP, okB
		} else if hdr.term == irTermBranch {
			if hdr.succ0 != railIRNoBlock && len(f.blocks[hdr.succ0].preds) == 1 && dominates(hdr.succ0, backBlk) {
				if okP, okB := checkGuard(hdr, hdr.succ0); okP {
					guardedPhi, guardedBack = okP, okB
				}
			}
			if !guardedPhi && hdr.succ1 != railIRNoBlock && len(f.blocks[hdr.succ1].preds) == 1 && dominates(hdr.succ1, backBlk) {
				if okP, okB := checkGuard(hdr, hdr.succ1); okP {
					guardedPhi, guardedBack = okP, okB
				}
			}
		}
		if guardedPhi {
			nonNeg[pd.valID] = true
			if guardedBack {
				nonNeg[backVal] = true
			}
		}
	}

	// Step 2: Collect branch-proven (idx, arrLen) facts on single-predecessor blocks
	// and on bottom-tested rotated loop induction phis (whose preheader proves
	// 0 <= preVal < arrLen and whose backedge proves backVal < arrLen), then
	// eliminate dominated irGCV6BoundsCheck(idx, arrLen) nodes.
	type boundFact struct {
		blk    uint16
		idx    uint16
		arrLen uint16
	}
	var facts []boundFact

	// Helper: extract (idx, arrLen) proven by branch edge pred -> dst (returns
	// railIRNoVal if none). When requireNonNegIdx is true, signed comparisons
	// require nonNeg[idx].
	edgeBound := func(pred, dst uint16, checkNonNeg bool) (uint16, uint16) {
		p := &f.blocks[pred]
		if p.term != irTermBranch || p.termCond == railIRNoVal {
			return railIRNoVal, railIRNoVal
		}
		isTrueEdge := p.succ0 == dst
		if !isTrueEdge && p.succ1 != dst {
			return railIRNoVal, railIRNoVal
		}
		if p.succ0 == p.succ1 {
			return railIRNoVal, railIRNoVal
		}
		cn := &f.nodes[p.termCond]
		op, a0, a1 := cn.op, cn.arg0, cn.arg1
		if op == irI32Eqz && a0 != railIRNoVal {
			cn = &f.nodes[a0]
			op, a0, a1 = cn.op, cn.arg0, cn.arg1
			isTrueEdge = !isTrueEdge
		}
		if isTrueEdge {
			switch op {
			case irI32LtU:
				return a0, a1
			case irI32GtU:
				return a1, a0
			case irI32LtS:
				if a0 != railIRNoVal && (!checkNonNeg || nonNeg[a0]) {
					return a0, a1
				}
			case irI32GtS:
				if a1 != railIRNoVal && (!checkNonNeg || nonNeg[a1]) {
					return a1, a0
				}
			}
		} else {
			switch op {
			case irI32GeU:
				return a0, a1
			case irI32LeU:
				return a1, a0
			case irI32GeS:
				if a0 != railIRNoVal && (!checkNonNeg || nonNeg[a0]) {
					return a0, a1
				}
			case irI32LeS:
				if a1 != railIRNoVal && (!checkNonNeg || nonNeg[a1]) {
					return a1, a0
				}
			}
		}
		return railIRNoVal, railIRNoVal
	}

	// Step 2a: Single-predecessor branch-proven bounds.
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if len(b.preds) != 1 {
			continue
		}
		idx, arrLen := edgeBound(b.preds[0], bid, true)
		if idx != railIRNoVal && arrLen != railIRNoVal {
			facts = append(facts, boundFact{blk: bid, idx: idx, arrLen: arrLen})
		}
	}

	// Step 2b: Bottom-tested rotated loop induction phis.
	// If phi(preBlk: preVal, backBlk: backVal) is nonNeg, backBlk -> hdr proves
	// backVal < arrLen, and preBlk is dominated by a fact proving preVal < arrLen
	// (including constant preVal == K with a dominating `arrLen > K` / `K < arrLen`),
	// then `0 <= phi < arrLen` holds at hdr!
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
		var preBlk, preVal, backBlk, backVal uint16
		if rpoIdx[in0.pred] < rpoIdx[pd.block] && rpoIdx[in1.pred] >= rpoIdx[pd.block] {
			preBlk, preVal, backBlk, backVal = in0.pred, in0.val, in1.pred, in1.val
		} else if rpoIdx[in1.pred] < rpoIdx[pd.block] && rpoIdx[in0.pred] >= rpoIdx[pd.block] {
			preBlk, preVal, backBlk, backVal = in1.pred, in1.val, in0.pred, in0.val
		} else {
			continue
		}
		if preVal == railIRNoVal || backVal == railIRNoVal {
			continue
		}
		bIdx, arrLen := edgeBound(backBlk, pd.block, true)
		if bIdx != backVal || arrLen == railIRNoVal {
			continue
		}
		// Verify preVal < arrLen holds on entry from preBlk.
		preOK := false
		// Case 0: both preVal and arrLen are compile-time constants with uint32(preVal) < uint32(arrLen).
		if f.nodes[preVal].op == irConstI32 && f.nodes[arrLen].op == irConstI32 &&
			uint32(f.nodes[preVal].imm64) < uint32(f.nodes[arrLen].imm64) {
			preOK = true
		}
		// Case 1: direct edge preBlk -> hdr proves preVal < arrLen.
		if !preOK {
			if pIdx, pLen := edgeBound(preBlk, pd.block, true); pLen == arrLen && pIdx == preVal {
				preOK = true
			}
		}
		// Case 2: a dominating single-pred fact proves preVal < arrLen (or const K <= preVal? No: const preVal <= K < arrLen).
		if !preOK && nonNeg[preVal] {
			preIsConst := f.nodes[preVal].op == irConstI32
			preConst := int32(f.nodes[preVal].imm64)
			for _, fc := range facts {
				if fc.arrLen != arrLen || !dominates(fc.blk, preBlk) {
					continue
				}
				if fc.idx == preVal {
					preOK = true
					break
				}
				// If preVal is constant C >= 0 and a dominating fact proves K < arrLen with K >= C, then C < arrLen!
				if preIsConst && f.nodes[fc.idx].op == irConstI32 && int32(f.nodes[fc.idx].imm64) >= preConst {
					preOK = true
					break
				}
			}
		}
		if preOK {
			facts = append(facts, boundFact{blk: pd.block, idx: pd.valID, arrLen: arrLen})
		}
	}

	// Step 2c: Countdown loop induction phis:
	//   phi(preBlk: const start >= 0, backBlk: phi - step) with 1 <= step <= 0x3fffffff.
	//   On any block dominated by a branch proving phi >=s 0 (or !(phi <s 0)),
	//   0 <= phi <= start holds, so uint32(phi) < uint32(L) for any constant L > start.
	type constUpperFact struct {
		blk   uint16
		idx   uint16
		limit uint32 // proven: uint32(idx) < limit
	}
	var upperFacts []constUpperFact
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
		var preBlk, preVal, backBlk, backVal uint16
		if rpoIdx[in0.pred] < rpoIdx[pd.block] && rpoIdx[in1.pred] >= rpoIdx[pd.block] {
			preBlk, preVal, backBlk, backVal = in0.pred, in0.val, in1.pred, in1.val
		} else if rpoIdx[in1.pred] < rpoIdx[pd.block] && rpoIdx[in0.pred] >= rpoIdx[pd.block] {
			preBlk, preVal, backBlk, backVal = in1.pred, in1.val, in0.pred, in0.val
		} else {
			continue
		}
		_ = preBlk
		if preVal == railIRNoVal || backVal == railIRNoVal || f.nodes[preVal].op != irConstI32 {
			continue
		}
		start := int32(f.nodes[preVal].imm64)
		if start < 0 || start >= 0x3fffffff {
			continue
		}
		bn := &f.nodes[backVal]
		isDec := false
		if bn.op == irI32Sub && bn.arg0 == pd.valID && bn.arg1 != railIRNoVal && f.nodes[bn.arg1].op == irConstI32 {
			step := int32(f.nodes[bn.arg1].imm64)
			isDec = step >= 1 && step <= 0x3fffffff
		} else if bn.op == irI32Add && ((bn.arg0 == pd.valID && bn.arg1 != railIRNoVal && f.nodes[bn.arg1].op == irConstI32 && int32(f.nodes[bn.arg1].imm64) <= -1 && int32(f.nodes[bn.arg1].imm64) >= -0x3fffffff) ||
			(bn.arg1 == pd.valID && bn.arg0 != railIRNoVal && f.nodes[bn.arg0].op == irConstI32 && int32(f.nodes[bn.arg0].imm64) <= -1 && int32(f.nodes[bn.arg0].imm64) >= -0x3fffffff)) {
			isDec = true
		}
		if !isDec {
			continue
		}
		checkGeZero := func(blk *irBlock, val uint16) uint16 {
			if blk.term != irTermBranch || blk.termCond == railIRNoVal || blk.succ0 == blk.succ1 {
				return railIRNoBlock
			}
			cn := &f.nodes[blk.termCond]
			op, a0, a1 := cn.op, cn.arg0, cn.arg1
			inv := false
			if op == irI32Eqz && a0 != railIRNoVal {
				cn = &f.nodes[a0]
				op, a0, a1 = cn.op, cn.arg0, cn.arg1
				inv = true
			}
			if op == irI32GeS && a0 == val && a1 != railIRNoVal && f.nodes[a1].op == irConstI32 && int32(f.nodes[a1].imm64) == 0 {
				if inv {
					return blk.succ1
				}
				return blk.succ0
			}
			if op == irI32LtS && a0 == val && a1 != railIRNoVal && f.nodes[a1].op == irConstI32 && int32(f.nodes[a1].imm64) == 0 {
				if inv {
					return blk.succ0
				}
				return blk.succ1
			}
			return railIRNoBlock
		}
		// Top-tested countdown loop: header branches on phi >=s 0 -> bodyBlk,
		// and bodyBlk must dominate backBlk so phi < 0 cannot reach backBlk and wrap.
		if bodyBlk := checkGeZero(hdr, pd.valID); bodyBlk != railIRNoBlock && len(f.blocks[bodyBlk].preds) == 1 && dominates(bodyBlk, backBlk) {
			upperFacts = append(upperFacts, constUpperFact{blk: bodyBlk, idx: pd.valID, limit: uint32(start) + 1})
		} else if checkGeZero(&f.blocks[backBlk], backVal) == pd.block {
			// Bottom-tested rotated countdown loop: preVal = start >= 0 and backedge
			// only returns to hdr when backVal >=s 0, so 0 <= phi <= start at hdr!
			upperFacts = append(upperFacts, constUpperFact{blk: pd.block, idx: pd.valID, limit: uint32(start) + 1})
		}
	}

	// Step 2d: Dominated irGCV6AsNonNull elision.
	// On any single-pred edge proving x != 0 (e.g. false edge of ref.is_null),
	// or after a dominating irGCV6AsNonNull(x), mark subsequent irGCV6AsNonNull(x)
	// with sub=1 so emission skips the redundant null trap.
	type nonNullFact struct {
		blk uint16
		val uint16
	}
	var nnFacts []nonNullFact
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if len(b.preds) == 1 {
			p := &f.blocks[b.preds[0]]
			if p.term == irTermBranch && p.termCond != railIRNoVal && p.succ0 != p.succ1 {
				isTrue := p.succ0 == bid
				cn := &f.nodes[p.termCond]
				op, a0, a1 := cn.op, cn.arg0, cn.arg1
				if op == irI32Eqz && a0 != railIRNoVal {
					cn = &f.nodes[a0]
					op, a0, a1 = cn.op, cn.arg0, cn.arg1
					isTrue = !isTrue
				}
				var nnVal uint16 = railIRNoVal
				if !isTrue && (op == irI64Eqz || op == irI32Eqz) {
					nnVal = a0
				} else if !isTrue && (op == irI64Eq || op == irI32Eq) && a1 != railIRNoVal && f.nodes[a1].op.isConst() && f.nodes[a1].imm64 == 0 {
					nnVal = a0
				} else if isTrue && (op == irI64Ne || op == irI32Ne) && a1 != railIRNoVal && f.nodes[a1].op.isConst() && f.nodes[a1].imm64 == 0 {
					nnVal = a0
				}
				if nnVal != railIRNoVal {
					nnFacts = append(nnFacts, nonNullFact{blk: bid, val: nnVal})
				}
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irGCV6AsNonNull || nd.sub != 0 {
				continue
			}
			known := false
			for _, nf := range nnFacts {
				if nf.val == nd.arg0 && dominates(nf.blk, bid) {
					known = true
					break
				}
			}
			if known {
				nd.sub = 1
			} else {
				nnFacts = append(nnFacts, nonNullFact{blk: bid, val: nd.arg0})
			}
		}
	}

	// Walk blocks in RPO order so every surviving irGCV6BoundsCheck(idx, arrLen)
	// also proves `uint32(idx) < uint32(arrLen)` for all subsequent checks in the
	// same block and all dominated blocks.
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irGCV6BoundsCheck {
				continue
			}
			arg1IsConst := nd.arg1 != railIRNoVal && f.nodes[nd.arg1].op == irConstI32
			arg1Const := uint32(0)
			if arg1IsConst {
				arg1Const = uint32(f.nodes[nd.arg1].imm64)
			}
			if arg1IsConst && nd.arg0 != railIRNoVal && f.nodes[nd.arg0].op == irConstI32 && uint32(f.nodes[nd.arg0].imm64) < arg1Const {
				nd.dead = true
				continue
			}
			elided := false
			for _, fc := range facts {
				if fc.idx != nd.arg0 || !dominates(fc.blk, bid) {
					continue
				}
				if fc.arrLen == nd.arg1 || (arg1IsConst && f.nodes[fc.arrLen].op == irConstI32 && uint32(f.nodes[fc.arrLen].imm64) <= arg1Const) {
					nd.dead = true
					elided = true
					break
				}
			}
			if !elided && arg1IsConst {
				for _, uf := range upperFacts {
					if uf.idx == nd.arg0 && uf.limit <= arg1Const && dominates(uf.blk, bid) {
						nd.dead = true
						elided = true
						break
					}
				}
			}
			if !elided {
				facts = append(facts, boundFact{blk: bid, idx: nd.arg0, arrLen: nd.arg1})
			}
		}
	}
}

// promoteLoopStructFields promotes mutable scalar fields of a single
// loop-invariant struct in a call-free, alloc-free, trap-free single-block
// natural loop to loop-carried SSA phis (loading initial values in the
// preheader and storing final values back on loop exit).
func (f *irFunc) promoteLoopStructFields() {
	if len(f.blocks) < 3 || len(f.rpo) < 3 || len(f.raRPOIdx) < len(f.blocks) {
		return
	}
	rpoIdx := f.raRPOIdx

	type fieldSpec struct {
		off       uint32
		storeKind uint8
		typ       machineType
		phiVal    uint16
		curVal    uint16
	}

	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || hdr.term != irTermBranch || len(hdr.preds) != 2 {
			continue
		}
		var preID uint16 = railIRNoBlock
		hasSelfPred := false
		for _, p := range hdr.preds {
			if p == hdrID {
				hasSelfPred = true
			} else if rpoIdx[p] >= 0 && rpoIdx[p] < rpoIdx[hdrID] {
				preID = p
			}
		}
		if !hasSelfPred || preID == railIRNoBlock {
			continue
		}
		var exitID uint16 = railIRNoBlock
		if hdr.succ0 == hdrID && hdr.succ1 != hdrID {
			exitID = hdr.succ1
		} else if hdr.succ1 == hdrID && hdr.succ0 != hdrID {
			exitID = hdr.succ0
		} else {
			continue
		}
		if exitID == railIRNoBlock || len(f.blocks[exitID].preds) != 1 || f.blocks[exitID].preds[0] != hdrID {
			continue
		}

		// Verify all nodes in hdr are non-trapping, call-free, alloc-free, and
		// collect the single loop-invariant mutated struct baseAddr and fields.
		baseAddr := railIRNoVal
		var fields [8]fieldSpec
		nFields := 0
		ok := true
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irGCV6StructSet:
				if nd.arg0 == railIRNoVal || f.nodes[nd.arg0].block == hdrID || nd.sub&irMemRefBarrierFlag != 0 {
					ok = false
					break
				}
				sk := nd.sub &^ irMemFlagMask
				var ftyp machineType
				switch sk {
				case irMemI8S, irMemI8U, irMemI16S, irMemI16U, irMemI32:
					ftyp = mtI32
				case irMemI64:
					ftyp = mtI64
				default:
					ok = false
				}
				if !ok {
					break
				}
				if baseAddr == railIRNoVal {
					baseAddr = nd.arg0
				} else if baseAddr != nd.arg0 {
					ok = false
					break
				}
				found := -1
				for k := 0; k < nFields; k++ {
					if fields[k].off == nd.imm32 {
						if fields[k].storeKind != sk {
							ok = false
						}
						found = k
						break
					}
				}
				if found < 0 {
					if nFields >= len(fields) {
						ok = false
						break
					}
					fields[nFields] = fieldSpec{off: nd.imm32, storeKind: sk, typ: ftyp}
					nFields++
				}
			case irGCV6StructGet:
				// Checked in second pass once baseAddr and fields are known.
			case irPhi, irCopy, irGlobalGet, irGlobalSet:
			default:
				if !nd.op.isPure() {
					ok = false
				}
			}
			if !ok {
				break
			}
		}
		if !ok || nFields == 0 || baseAddr == railIRNoVal || !f.isNonNullAddr(baseAddr) {
			continue
		}
		// Second pass: ensure no aliasing irGCV6StructGet and compatible field kinds.
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op != irGCV6StructGet {
				continue
			}
			if nd.arg0 != baseAddr {
				if nd.sub&irMemConstBaseFlag == 0 {
					ok = false
					break
				}
				continue
			}
			gk := nd.sub &^ irMemFlagMask
			for k := 0; k < nFields; k++ {
				if fields[k].off != nd.imm32 {
					continue
				}
				sk := fields[k].storeKind
				compat := false
				switch sk {
				case irMemI8S, irMemI8U:
					compat = gk == irMemI8S || gk == irMemI8U
				case irMemI16S, irMemI16U:
					compat = gk == irMemI16S || gk == irMemI16U
				case irMemI32:
					compat = gk == irMemI32
				case irMemI64:
					compat = gk == irMemI64
				}
				if !compat {
					ok = false
				}
				break
			}
			if !ok {
				break
			}
		}
		if !ok {
			continue
		}

		// Ensure we have room for new nodes/phis.
		if len(f.nodes)+nFields*4+16 >= int(railIRNoVal) {
			continue
		}

		// 1. Insert initial loads into preID (before termCond if present).
		pb := &f.blocks[preID]
		appendPre := func(nid uint16) {
			if pb.term == irTermBranch && pb.termCond != railIRNoVal && len(pb.nodes) > 0 && pb.nodes[len(pb.nodes)-1] == pb.termCond {
				last := pb.nodes[len(pb.nodes)-1]
				pb.nodes[len(pb.nodes)-1] = nid
				pb.nodes = append(pb.nodes, last)
				return
			}
			pb.nodes = append(pb.nodes, nid)
		}

		var newPhis [8]uint16
		for k := 0; k < nFields; k++ {
			initSub := fields[k].storeKind
			if initSub == irMemI8S {
				initSub = irMemI8U
			} else if initSub == irMemI16S {
				initSub = irMemI16U
			}
			initID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op:    irGCV6StructGet,
				typ:   fields[k].typ,
				sub:   initSub,
				arg0:  baseAddr,
				arg1:  railIRNoVal,
				arg2:  railIRNoVal,
				imm32: fields[k].off,
				block: preID,
			})
			appendPre(initID)

			phiIdx := uint16(len(f.phis))
			inStart := uint32(len(f.phiInputs))
			f.phiInputs = append(f.phiInputs,
				irPhiInput{pred: preID, val: initID},
				irPhiInput{pred: hdrID, val: railIRNoVal},
			)
			phiValID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op:    irPhi,
				typ:   fields[k].typ,
				arg0:  phiIdx,
				arg1:  railIRNoVal,
				arg2:  railIRNoVal,
				block: hdrID,
			})
			f.phis = append(f.phis, irPhiDesc{
				valID:   phiValID,
				local:   0xFFFF,
				block:   hdrID,
				typ:     fields[k].typ,
				inStart: inStart,
				inCount: 2,
				inCap:   2,
			})
			hdr.phis = append(hdr.phis, phiValID)
			fields[k].phiVal = phiValID
			fields[k].curVal = phiValID
			newPhis[k] = phiValID
		}

		// 2. Rewrite hdr.nodes in order, replacing promoted StructGet/StructSet.
		remap := make(map[uint16]uint16, 16)
		resolve := func(v uint16) uint16 {
			for {
				nv, ok := remap[v]
				if !ok || nv == v {
					return v
				}
				v = nv
			}
		}

		_ = newPhis
		newHdrNodes := make([]uint16, 0, len(hdr.nodes)+nFields*2)
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			if nd.op != irPhi {
				f.remapNodeArgs(nd, resolve)
			}
			if nd.op == irGCV6StructGet && nd.arg0 == baseAddr {
				k := -1
				for i := 0; i < nFields; i++ {
					if fields[i].off == nd.imm32 {
						k = i
						break
					}
				}
				if k >= 0 {
					gk := nd.sub &^ irMemFlagMask
					rep := fields[k].curVal
					switch gk {
					case irMemI8S:
						extID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32Extend8S, typ: mtI32, arg0: rep, arg1: railIRNoVal, arg2: railIRNoVal, block: hdrID,
						})
						newHdrNodes = append(newHdrNodes, extID)
						rep = extID
					case irMemI8U:
						maskID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, imm64: 0xff, remat: true, block: hdrID,
						})
						andID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32And, typ: mtI32, arg0: rep, arg1: maskID, arg2: railIRNoVal, block: hdrID,
						})
						newHdrNodes = append(newHdrNodes, maskID, andID)
						rep = andID
					case irMemI16S:
						extID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32Extend16S, typ: mtI32, arg0: rep, arg1: railIRNoVal, arg2: railIRNoVal, block: hdrID,
						})
						newHdrNodes = append(newHdrNodes, extID)
						rep = extID
					case irMemI16U:
						maskID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irConstI32, typ: mtI32, arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal, imm64: 0xffff, remat: true, block: hdrID,
						})
						andID := uint16(len(f.nodes))
						f.nodes = append(f.nodes, irNode{
							op: irI32And, typ: mtI32, arg0: rep, arg1: maskID, arg2: railIRNoVal, block: hdrID,
						})
						newHdrNodes = append(newHdrNodes, maskID, andID)
						rep = andID
					}
					remap[nid] = rep
					nd.dead = true
					continue
				}
			}
			if nd.op == irGCV6StructSet && nd.arg0 == baseAddr {
				k := -1
				for i := 0; i < nFields; i++ {
					if fields[i].off == nd.imm32 {
						k = i
						break
					}
				}
				if k >= 0 {
					fields[k].curVal = nd.arg1
					nd.dead = true
					continue
				}
			}
			newHdrNodes = append(newHdrNodes, nid)
		}
		hdr.nodes = newHdrNodes

		// 3. Patch promoted phis' backedge inputs to final curVal.
		for k := 0; k < nFields; k++ {
			phiIdx := f.nodes[fields[k].phiVal].arg0
			pd := &f.phis[phiIdx]
			f.phiInputs[pd.inStart+1].val = fields[k].curVal
		}

		// 4. Rewrite any remaining uses of dead StructGets in terminators, phis, and other blocks.
		if len(remap) > 0 {
			for bi := range f.blocks {
				b := &f.blocks[bi]
				if b.termCond != railIRNoVal {
					b.termCond = resolve(b.termCond)
				}
				if uint16(bi) != hdrID {
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if !nd.dead && nd.op != irPhi {
							f.remapNodeArgs(nd, resolve)
						}
					}
				}
			}
			for i := range f.phiInputs {
				if f.phiInputs[i].val != railIRNoVal {
					f.phiInputs[i].val = resolve(f.phiInputs[i].val)
				}
			}
		}

		// 5. Store final promoted field values back to the struct at exitID entry.
		eb := &f.blocks[exitID]
		exitStores := make([]uint16, 0, nFields+len(eb.nodes))
		for k := 0; k < nFields; k++ {
			stID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op:    irGCV6StructSet,
				typ:   mtNone,
				sub:   fields[k].storeKind,
				arg0:  baseAddr,
				arg1:  fields[k].curVal,
				arg2:  railIRNoVal,
				imm32: fields[k].off,
				block: exitID,
			})
			exitStores = append(exitStores, stID)
		}
		exitStores = append(exitStores, eb.nodes...)
		eb.nodes = exitStores
	}
}

// appendPhiInputAlloc appends (pred, val) to phi phiIdx, relocating phiInputs
// into a fresh slice when the phi's current capacity is full.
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
	for i := uint16(0); i < pd.inCount; i++ {
		f.phiInputs = append(f.phiInputs, f.phiInputs[pd.inStart+uint32(i)])
	}
	f.phiInputs = append(f.phiInputs, irPhiInput{pred: pred, val: val})
	for i := pd.inCount + 1; i < newCap; i++ {
		f.phiInputs = append(f.phiInputs, irPhiInput{pred: railIRNoBlock, val: railIRNoVal})
	}
	pd.inStart = newStart
	pd.inCount++
	pd.inCap = newCap
}

// dupTinyLoopLatches tail-duplicates tiny pure loop latches (e.g. i = i + 1;
// br_if hdr (i < N)) into a jumping predecessor inside the loop, eliminating
// an unconditional jump per iteration (halving taken branches on hot paths of
// loops with an internal if/else diamond).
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
		if len(f.blocks[hdrID].preds) != 2 ||
			f.blocks[hdrID].loopDepth != latch.loopDepth {
			continue
		}
		if len(f.blocks[exitID].preds) != 1 || f.blocks[exitID].preds[0] != latchID {
			continue
		}
		// Pick the non-fallthrough predecessor that jumps unconditionally to latchID.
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

		// Verify latch contains only <= 6 tiny pure nodes.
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

		// Map each latch phi to its incoming value from predJ.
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

		// 1. Clone live latch nodes into predJ.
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

		// 2. Update CFG predecessors.
		latch.preds = latch.preds[:1]
		latch.preds[0] = predF
		f.blocks[hdrID].preds = append(f.blocks[hdrID].preds, predJ)
		f.blocks[exitID].preds = append(f.blocks[exitID].preds, predJ)

		// 3. Remove predJ from latch.phis (leaving predF only).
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

		// 4. Add predJ incoming edge to hdrID phis and existing exitID phis.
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

		// 5. If any value defined in latch (phi or node) is used outside
		//    {latchID, predJ} (excluding hdrID.phis and exitID.phis), create a
		//    merge phi in exitID and rewrite only those candidate blocks.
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
			if len(candBlks) > 1 {
				slices.Sort(candBlks)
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
				rv := resolve(v)
				f.phiInputs = append(f.phiInputs,
					irPhiInput{pred: latchID, val: v},
					irPhiInput{pred: predJ, val: rv},
				)
				epVal := uint16(len(f.nodes))
				f.nodes = append(f.nodes, irNode{
					op:      irPhi,
					typ:     f.nodes[v].typ,
					arg0:    phiIdx,
					arg1:    railIRNoVal,
					arg2:    railIRNoVal,
					block:   exitID,
					isGCRef: f.nodes[v].isGCRef,
					refKind: f.nodes[v].refKind,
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

// clusterCondSelects hoists pure irSelect nodes within the same basic block up
// immediately after their compare condition when both value operands are
// already available at the condition. This lets multiple selects sharing a
// compare (e.g. argmin/argmax bestVal + bestIdx) and separated selects reuse
// the condition's CPU flags directly, eliminating redundant cset/cmp pairs and
// shortening the serial critical path.
func (f *irFunc) clusterCondSelects() {
	nNodes := len(f.nodes)
	if nNodes < 4 {
		return
	}
	cMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(cMark)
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
			posInBlk = irArenaMakeNoZero[int32](f.tmpArena, nNodes)
			seenBlk = irArenaMake[uint32](f.tmpArena, nNodes)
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
		// Attach each eligible irSelect right after its compare node (preserving
		// relative order of multiple selects on the same compare).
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
			// Check that both arg0 and arg1 are defined before cid (or in another block / Phi).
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
			// Skip if already directly after cid (only preceded by other selects on cid).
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
	sMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(sMark)
	nNodes := len(f.nodes)
	nBlks := len(f.blocks)
	rpoIdx := irArenaMakeNoZero[int](f.tmpArena, nBlks)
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
			mark = irArenaMake[int](f.tmpArena, nBlks)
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
					candLoopIdx = irArenaMakeNoZero[int16](f.tmpArena, nNodes)
					for i := range candLoopIdx {
						candLoopIdx[i] = -1
					}
				}
				if loopIdx < 0 {
					inL := irArenaMake[bool](f.tmpArena, nBlks)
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
			op: irCopy, typ: vn.typ, isGCRef: vn.isGCRef,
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
