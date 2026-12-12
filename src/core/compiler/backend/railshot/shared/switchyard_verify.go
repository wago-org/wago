// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"fmt"
	"math/bits"
)

// HomeHull records the conservative lifetime span [StartInst, EndInst] and byte
// width of one logical HomeID for O(H log H) physical spill-slot packing.
type HomeHull struct {
	HomeID    uint16
	StartInst uint32
	EndInst   uint32
	Width     uint8 // 4, 8, or 16 bytes
	IsGCRoot  bool
	Pinned    bool // true if must keep a dedicated frame offset (e.g. EH/GC fixed root)
}

// PackedSlot is the physical frame assignment for one logical HomeID.
type PackedSlot struct {
	Offset int32 // byte offset from spill base (aligned to Width)
	Width  uint8
}

// PackHomeHulls performs O(H log H) min-heap physical spill-slot packing over
// conservative HomeHulls. Disjoint non-overlapping hulls of compatible alignment
// reuse the same physical frame offset, minimizing stack frame footprint.
// GC-root hulls are never aliased with non-GC-root hulls so exact GC root
// bitmaps remain 100% unambiguous.
func PackHomeHulls(hulls []HomeHull) (slots []PackedSlot, totalBytes int32) {
	if len(hulls) == 0 {
		return nil, 0
	}
	slots = make([]PackedSlot, len(hulls))
	order := make([]int, 0, len(hulls))
	for i := range hulls {
		if hulls[i].Width == 0 {
			continue
		}
		order = append(order, i)
	}
	// Insertion/shell/heap sort by StartInst (deterministic tie-break by index).
	sortHullIndices(order, hulls)

	type activeEntry struct {
		endInst uint32
		offset  int32
		width   uint8
		gcRoot  bool
	}
	var active []activeEntry
	type freeSlot struct {
		offset int32
		width  uint8
		gcRoot bool
	}
	var freeList []freeSlot

	heapPush := func(e activeEntry) {
		active = append(active, e)
		i := len(active) - 1
		for i > 0 {
			p := (i - 1) / 2
			if active[p].endInst <= active[i].endInst {
				break
			}
			active[p], active[i] = active[i], active[p]
			i = p
		}
	}
	heapPop := func() activeEntry {
		top := active[0]
		last := len(active) - 1
		active[0] = active[last]
		active = active[:last]
		i := 0
		for {
			l, r := 2*i+1, 2*i+2
			s := i
			if l < len(active) && active[l].endInst < active[s].endInst {
				s = l
			}
			if r < len(active) && active[r].endInst < active[s].endInst {
				s = r
			}
			if s == i {
				break
			}
			active[i], active[s] = active[s], active[i]
			i = s
		}
		return top
	}

	nextOff := int32(0)
	for _, idx := range order {
		h := hulls[idx]
		w := int32(h.Width)
		if w < 8 {
			w = 8 // 8-byte frame slot granularity keeps Wago's stack slots uniform
		}
		// Expire finished hulls into freeList.
		for len(active) > 0 && active[0].endInst < h.StartInst {
			done := heapPop()
			freeList = append(freeList, freeSlot{offset: done.offset, width: done.width, gcRoot: done.gcRoot})
		}
		assigned := int32(-1)
		if !h.Pinned {
			best := -1
			for j := range freeList {
				if freeList[j].gcRoot == h.IsGCRoot && int32(freeList[j].width) == w {
					if best < 0 || freeList[j].offset < freeList[best].offset {
						best = j
					}
				}
			}
			if best >= 0 {
				assigned = freeList[best].offset
				freeList[best] = freeList[len(freeList)-1]
				freeList = freeList[:len(freeList)-1]
			}
		}
		if assigned < 0 {
			// Align nextOff to w (16-byte alignment for v128).
			nextOff = (nextOff + w - 1) &^ (w - 1)
			assigned = nextOff
			nextOff += w
		}
		slots[idx] = PackedSlot{Offset: assigned, Width: uint8(w)}
		if !h.Pinned {
			heapPush(activeEntry{endInst: h.EndInst, offset: assigned, width: uint8(w), gcRoot: h.IsGCRoot})
		}
	}
	// Align total frame spill region to 16 bytes.
	totalBytes = (nextOff + 15) &^ 15
	return slots, totalBytes
}

func sortHullIndices(order []int, hulls []HomeHull) {
	// Heapsort: O(H log H) worst-case, zero allocations, deterministic.
	less := func(a, b int) bool {
		ha, hb := hulls[a], hulls[b]
		if ha.StartInst != hb.StartInst {
			return ha.StartInst < hb.StartInst
		}
		if ha.EndInst != hb.EndInst {
			return ha.EndInst < hb.EndInst
		}
		return a < b
	}
	n := len(order)
	siftDown := func(root, end int) {
		for {
			child := 2*root + 1
			if child >= end {
				return
			}
			if child+1 < end && less(order[child], order[child+1]) {
				child++
			}
			if !less(order[root], order[child]) {
				return
			}
			order[root], order[child] = order[child], order[root]
			root = child
		}
	}
	for i := n/2 - 1; i >= 0; i-- {
		siftDown(i, n)
	}
	for end := n - 1; end > 0; end-- {
		order[0], order[end] = order[end], order[0]
		siftDown(0, end)
	}
}

// VerifyPackedHomeHulls is part of railverify: it checks that no two
// overlapping HomeHulls share overlapping physical byte ranges and that every
// offset satisfies its alignment requirement.
func VerifyPackedHomeHulls(hulls []HomeHull, slots []PackedSlot) error {
	if len(hulls) != len(slots) {
		return fmt.Errorf("railverify: hull/slot count mismatch (%d vs %d)", len(hulls), len(slots))
	}
	for i := range hulls {
		if hulls[i].Width == 0 {
			continue
		}
		si := slots[i]
		if si.Width == 0 || si.Offset < 0 || si.Offset%int32(si.Width) != 0 {
			return fmt.Errorf("railverify: home %d has invalid slot offset=%d width=%d", hulls[i].HomeID, si.Offset, si.Width)
		}
		for j := i + 1; j < len(hulls); j++ {
			if hulls[j].Width == 0 {
				continue
			}
			// Check temporal overlap.
			if hulls[i].EndInst < hulls[j].StartInst || hulls[j].EndInst < hulls[i].StartInst {
				continue
			}
			sj := slots[j]
			// Check physical byte-range overlap.
			if si.Offset < sj.Offset+int32(sj.Width) && sj.Offset < si.Offset+int32(si.Width) {
				return fmt.Errorf("railverify: overlapping homes %d [%d..%d] and %d [%d..%d] collide at offsets %d and %d",
					hulls[i].HomeID, hulls[i].StartInst, hulls[i].EndInst,
					hulls[j].HomeID, hulls[j].StartInst, hulls[j].EndInst,
					si.Offset, sj.Offset)
			}
		}
	}
	return nil
}

// VerifyEdgeBundle checks that an immutable EdgeBundle satisfies Switchyard's
// parallel-copy and sparse-recovery invariants (no duplicate destination
// registers, no reading from an uninitialized register).
func VerifyEdgeBundle(pre RegSnapshot, edits []EdgeEdit) error {
	var dstRegMask uint64
	for i, e := range edits {
		switch e.Kind {
		case EdgeEditRegMove:
			if e.SrcReg >= 64 || e.DstReg >= 64 {
				return fmt.Errorf("railverify: edit %d invalid reg move %d -> %d", i, e.SrcReg, e.DstReg)
			}
			if pre.Owners[e.SrcReg] == 0 {
				return fmt.Errorf("railverify: edit %d reads unoccupied src reg %d", i, e.SrcReg)
			}
			bit := e.DstReg.Bit()
			if dstRegMask&bit != 0 {
				return fmt.Errorf("railverify: duplicate destination reg %d in EdgeBundle", e.DstReg)
			}
			dstRegMask |= bit
		case EdgeEditReload, EdgeEditRemat:
			if e.DstReg >= 64 {
				return fmt.Errorf("railverify: edit %d invalid dst reg %d", i, e.DstReg)
			}
			bit := e.DstReg.Bit()
			if dstRegMask&bit != 0 {
				return fmt.Errorf("railverify: duplicate destination reg %d in EdgeBundle", e.DstReg)
			}
			dstRegMask |= bit
		case EdgeEditSpill:
			if e.SrcReg >= 64 || pre.Owners[e.SrcReg] == 0 {
				return fmt.Errorf("railverify: edit %d spills unoccupied src reg %d", i, e.SrcReg)
			}
		}
	}
	return nil
}

// VerifyOperandTimings checks that assigned physical input/output registers
// obey RecipeHeader's EarlyUse / LateUse / EarlyClobberDef and TiedTo rules.
func VerifyOperandTimings(r *RecipeHeader, inRegs, outRegs []PhysReg) error {
	if len(inRegs) < int(r.NumInputs) || len(outRegs) < int(r.NumOutputs) {
		return fmt.Errorf("railverify: recipe %d operand count mismatch", r.ID)
	}
	for oi := 0; oi < int(r.NumOutputs); oi++ {
		oc := r.Outputs[oi]
		oreg := outRegs[oi]
		if oc.FixedReg != PhysRegNone && oreg != oc.FixedReg {
			return fmt.Errorf("railverify: recipe %d output %d expected fixed reg %d, got %d", r.ID, oi, oc.FixedReg, oreg)
		}
		if oc.TiedTo >= 0 && int(oc.TiedTo) < len(inRegs) && oreg != inRegs[oc.TiedTo] {
			return fmt.Errorf("railverify: recipe %d output %d must be tied to input %d (reg %d != %d)", r.ID, oi, oc.TiedTo, oreg, inRegs[oc.TiedTo])
		}
		for ii := 0; ii < int(r.NumInputs); ii++ {
			ic := r.Inputs[ii]
			ireg := inRegs[ii]
			if ireg == oreg && oc.TiedTo != int8(ii) {
				if oc.Timing == TimingEarlyClobberDef || ic.Timing == TimingLateUse {
					return fmt.Errorf("railverify: recipe %d output %d (reg %d) aliases early-clobber/late-use input %d", r.ID, oi, oreg, ii)
				}
			}
		}
	}
	// Check duplicate output registers.
	var outMask uint64
	for oi := 0; oi < int(r.NumOutputs); oi++ {
		if oreg := outRegs[oi]; oreg < 64 {
			bit := oreg.Bit()
			if outMask&bit != 0 {
				return fmt.Errorf("railverify: recipe %d duplicate output reg %d", r.ID, oreg)
			}
			outMask |= bit
		}
	}
	_ = bits.OnesCount64(outMask)
	return nil
}
