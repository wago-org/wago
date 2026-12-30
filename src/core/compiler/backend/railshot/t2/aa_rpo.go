// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

type irRPOFrame struct {
	blk uint16
	idx int
}

// ComputeRPO computes reverse postorder, prunes dead predecessors, and marks loop headers/depths.
func (f *Func) ComputeRPO() {
	n := len(f.Blocks)
	if n == 1 {
		b := &f.Blocks[0]
		if b.Term == TermBranch && b.TermCond != NoVal && f.Nodes[b.TermCond].Op == OpConstI32 {
			if uint32(f.Nodes[b.TermCond].Imm64) == 0 {
				b.Succ0 = b.Succ1
			}
			b.Succ1 = NoBlock
			b.Term = TermJump
			b.TermCond = NoVal
		}
		if cap(f.RPO) < 1 {
			f.RPO = SlabCap[uint16](f.Slab, 1)
		}
		f.RPO = f.RPO[:1]
		f.RPO[0] = 0
		isLoop := (b.Term == TermJump && b.Succ0 == 0) || (b.Term == TermBranch && (b.Succ0 == 0 || b.Succ1 == 0))
		b.IsLoopHdr = isLoop
		if isLoop {
			b.LoopDepth = 1
			b.LoopEndBlk = 0
		} else {
			b.LoopDepth = 0
			b.LoopEndBlk = NoBlock
		}
		f.HasAnyLoop = isLoop
		return
	}
	// Fold constant-condition branches before RPO so untaken arms (common after
	// inlining helpers with constant mode/flag params) are pruned completely.
	prunedAny := false
	for i := 0; i < n; i++ {
		b := &f.Blocks[i]
		if b.Term == TermBranch && b.TermCond != NoVal && f.Nodes[b.TermCond].Op == OpConstI32 {
			if uint32(f.Nodes[b.TermCond].Imm64) == 0 {
				b.Succ0 = b.Succ1
			}
			b.Succ1 = NoBlock
			b.Term = TermJump
			b.TermCond = NoVal
			prunedAny = true
		}
	}
	// Identify cold blocks that unconditionally trap or exit an enclosing loop,
	// and blocks that contain calls, so RPO places loop-interior hot paths
	// contiguously as zero-taken-branch fallthroughs and sinks exits/cold calls.
	hasTrap := false
	hasLoop := false
	for i := 0; i < n; i++ {
		if f.Blocks[i].Term == TermTrap || (f.Blocks[i].Term == TermJump && f.Blocks[i].Succ0 == uint16(i)) {
			hasTrap = true
		}
		if f.Blocks[i].LoopDepth > 0 {
			hasLoop = true
		}
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	var alwaysTrap []bool
	if hasTrap {
		alwaysTrap = SlabMake[bool](f.TmpSlab, n)
		for i := 0; i < n; i++ {
			if f.Blocks[i].Term == TermTrap || (f.Blocks[i].Term == TermJump && f.Blocks[i].Succ0 == uint16(i)) {
				alwaysTrap[i] = true
			}
		}
		for changed := true; changed; {
			changed = false
			for i := n - 1; i >= 0; i-- {
				if alwaysTrap[i] {
					continue
				}
				b := &f.Blocks[i]
				switch b.Term {
				case TermJump:
					if b.Succ0 != NoBlock && alwaysTrap[b.Succ0] {
						alwaysTrap[i] = true
						changed = true
					}
				case TermBranch:
					if b.Succ0 != NoBlock && b.Succ1 != NoBlock && alwaysTrap[b.Succ0] && alwaysTrap[b.Succ1] {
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
		alwaysExits = SlabMake[bool](f.TmpSlab, n)
		anyCallBlk := false
		if f.HasAnyCall {
			blkHasCall = SlabMake[bool](f.TmpSlab, n)
		}
		loopBlks := SlabCap[uint16](f.TmpSlab, n)
		for i := n - 1; i >= 0; i-- {
			b := &f.Blocks[i]
			if b.Term == TermReturn || b.Term == TermTrap || b.Term == TermTailCall {
				alwaysExits[i] = true
			} else if b.LoopDepth > 0 {
				loopBlks = append(loopBlks, uint16(i))
			}
			if blkHasCall != nil && b.LoopDepth > 0 {
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead {
						continue
					}
					switch nd.Op {
					case OpCall, OpCallIndirect, OpMemCopy, OpMemFill, OpMemGrow:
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
			for _, i := range loopBlks {
				if alwaysExits[i] {
					continue
				}
				b := &f.Blocks[i]
				switch b.Term {
				case TermJump:
					if b.Succ0 != NoBlock && (alwaysExits[b.Succ0] || f.Blocks[b.Succ0].LoopDepth < b.LoopDepth) {
						alwaysExits[i] = true
						changed = true
					}
				case TermBranch:
					if b.Succ0 != NoBlock && b.Succ1 != NoBlock {
						e0 := alwaysExits[b.Succ0] || f.Blocks[b.Succ0].LoopDepth < b.LoopDepth
						e1 := alwaysExits[b.Succ1] || f.Blocks[b.Succ1].LoopDepth < b.LoopDepth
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
				for _, i := range loopBlks {
					b := &f.Blocks[i]
					if blkHasCall[i] || b.IsLoopHdr {
						continue
					}
					if b.Term == TermJump && b.Succ0 != NoBlock &&
						f.Blocks[b.Succ0].LoopDepth == b.LoopDepth && blkHasCall[b.Succ0] {
						blkHasCall[i] = true
						changed = true
					}
				}
			}
		}
	}

	visited := SlabMake[bool](f.TmpSlab, n)
	post := SlabCap[uint16](f.TmpSlab, n)
	stack := append(SlabCap[irRPOFrame](f.TmpSlab, n), irRPOFrame{blk: 0, idx: 0})
	visited[0] = true
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		b := &f.Blocks[top.blk]
		var next uint16 = NoBlock
		switch b.Term {
		case TermJump:
			if top.idx == 0 {
				top.idx = 1
				next = b.Succ0
			}
		case TermBranch:
			first, second := b.Succ1, b.Succ0
			if b.Succ0 != NoBlock && b.Succ1 != NoBlock {
				coldScore := func(s uint16) int {
					if hasTrap && alwaysTrap[s] {
						return 5
					}
					sb := &f.Blocks[s]
					if b.LoopDepth > 0 {
						if sb.LoopDepth < b.LoopDepth || alwaysExits[s] {
							return 4
						}
						if sb.LoopDepth > b.LoopDepth {
							return 0
						}
						if blkHasCall != nil && blkHasCall[s] {
							return 3
						}
						// Prefer direct backedge latches (jump or rotated branch latch) as
						// fallthrough over multi-block side paths. Only treat a jump to a
						// loop header at depth <= b.LoopDepth as a backedge (not a preheader
						// entering a deeper cold inner loop).
						isBack := (sb.IsLoopHdr && sb.LoopDepth <= b.LoopDepth) ||
							(len(sb.Nodes) <= 4 && ((sb.Term == TermJump && sb.Succ0 != NoBlock && f.Blocks[sb.Succ0].IsLoopHdr && f.Blocks[sb.Succ0].LoopDepth <= b.LoopDepth) ||
								(sb.Term == TermBranch && ((sb.Succ0 != NoBlock && f.Blocks[sb.Succ0].IsLoopHdr && f.Blocks[sb.Succ0].LoopDepth <= b.LoopDepth) ||
									(sb.Succ1 != NoBlock && f.Blocks[sb.Succ1].IsLoopHdr && f.Blocks[sb.Succ1].LoopDepth <= b.LoopDepth)))))
						if !isBack {
							if len(sb.Preds) > 1 {
								return 2
							}
							return 1
						}
					}
					return 0
				}
				c0 := coldScore(b.Succ0)
				c1 := coldScore(b.Succ1)
				if c0 > c1 {
					first, second = b.Succ0, b.Succ1
				} else if c1 > c0 {
					first, second = b.Succ1, b.Succ0
				}
			}
			if top.idx == 0 {
				top.idx = 1
				next = first
			} else if top.idx == 1 {
				top.idx = 2
				next = second
			}
		case TermBrTable:
			if top.idx == 0 {
				top.idx = 1
				next = b.Succ0
			} else if uint32(top.idx-1) < b.TableCount {
				next = f.TableTargets[b.TableStart+uint32(top.idx-1)]
				top.idx++
			}
		}
		if next != NoBlock {
			if !visited[next] {
				visited[next] = true
				stack = append(stack, irRPOFrame{blk: next, idx: 0})
			}
			continue
		}
		post = append(post, top.blk)
		stack = stack[:len(stack)-1]
	}
	if cap(f.RPO) < n {
		f.RPO = SlabCap[uint16](f.Slab, max(n+n/4, n+64))
	} else {
		f.RPO = f.RPO[:0]
	}
	coldSinkJump := SlabCap[uint16](f.TmpSlab, 16)
	coldSinkTerm := SlabCap[uint16](f.TmpSlab, 16)
	var sinkTermSet []bool
	for i := len(post) - 1; i >= 0; i-- {
		bid := post[i]
		if hasLoop && bid != 0 {
			b := &f.Blocks[bid]
			if len(b.Preds) > 0 && !b.IsLoopHdr {
				fromLoop := false
				for _, p := range b.Preds {
					if f.Blocks[p].LoopDepth > 0 {
						fromLoop = true
						break
					}
				}
				if fromLoop {
					if b.Term == TermReturn || b.Term == TermTrap || b.Term == TermTailCall {
						coldSinkTerm = SlabAppendOne(f.TmpSlab, coldSinkTerm, bid)
						continue
					}
					if b.Term == TermJump && b.Succ0 != NoBlock && b.Succ0 != bid {
						sb := &f.Blocks[b.Succ0]
						if !sb.IsLoopHdr && (sb.Term == TermReturn || sb.Term == TermTrap || sb.Term == TermTailCall) {
							if sinkTermSet == nil {
								sinkTermSet = SlabMake[bool](f.TmpSlab, n)
							}
							sinkTermSet[b.Succ0] = true
							coldSinkJump = SlabAppendOne(f.TmpSlab, coldSinkJump, bid)
							continue
						}
					}
				}
			}
		}
		f.RPO = append(f.RPO, bid)
	}
	if len(sinkTermSet) > 0 {
		w := 0
		for _, bid := range f.RPO {
			if sinkTermSet[bid] {
				coldSinkTerm = SlabAppendOne(f.TmpSlab, coldSinkTerm, bid)
				continue
			}
			f.RPO[w] = bid
			w++
		}
		f.RPO = f.RPO[:w]
	}
	if len(coldSinkJump) > 0 {
		f.RPO = append(f.RPO, coldSinkJump...)
	}
	if len(coldSinkTerm) > 0 {
		f.RPO = append(f.RPO, coldSinkTerm...)
	}
	if prunedAny {
		hasEdge := func(p, tgt uint16) bool {
			if !visited[p] {
				return false
			}
			pb := &f.Blocks[p]
			switch pb.Term {
			case TermJump:
				return pb.Succ0 == tgt
			case TermBranch:
				return pb.Succ0 == tgt || pb.Succ1 == tgt
			case TermBrTable:
				if pb.Succ0 == tgt {
					return true
				}
				for k := uint32(0); k < pb.TableCount; k++ {
					if f.TableTargets[pb.TableStart+k] == tgt {
						return true
					}
				}
			}
			return false
		}
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			w := 0
			for _, p := range b.Preds {
				if hasEdge(p, bid) {
					b.Preds[w] = p
					w++
				}
			}
			b.Preds = b.Preds[:w]
			for _, pnid := range b.Phis {
				phi := &f.Phis[f.Nodes[pnid].Arg0]
				pw := uint16(0)
				for k := uint16(0); k < phi.InCount; k++ {
					in := f.PhiInputs[phi.InStart+uint32(k)]
					if hasEdge(in.Pred, bid) {
						f.PhiInputs[phi.InStart+uint32(pw)] = in
						pw++
					}
				}
				phi.InCount = pw
			}
		}
	}
}
