// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

// HomeHull records the conservative lifetime span [StartInst, EndInst] and byte
// width of one logical spill home for O(H log H) physical spill-slot packing.
type HomeHull struct {
	HomeID    uint16
	StartInst uint32
	EndInst   uint32
	Width     uint8 // 4, 8, or 16 bytes
	IsGCRoot  bool
	Pinned    bool
}

// PackedSlot is the physical frame assignment for one logical spill home.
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
	return PackHomeHullsSlab(nil, hulls)
}

// PackHomeHullsSlab runs PackHomeHulls using s for all scratch and output
// slices when s != nil, avoiding Go heap allocations during register allocation.
func PackHomeHullsSlab(s *Slab, hulls []HomeHull) (slots []PackedSlot, totalBytes int32) {
	if len(hulls) == 0 {
		return nil, 0
	}
	if s != nil {
		slots = SlabMake[PackedSlot](s, len(hulls))
	} else {
		slots = make([]PackedSlot, len(hulls))
	}
	mark := s.Mark()
	defer s.Rewind(mark)
	var order []int
	if s != nil {
		order = SlabCap[int](s, len(hulls))
	} else {
		order = make([]int, 0, len(hulls))
	}
	for i := range hulls {
		if hulls[i].Width == 0 {
			continue
		}
		order = append(order, i)
	}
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
	if s != nil {
		active = SlabCap[activeEntry](s, min(len(order), 64))
		freeList = SlabCap[freeSlot](s, min(len(order), 64))
	}

	heapPush := func(e activeEntry) {
		if s != nil {
			active = SlabAppendOne(s, active, e)
		} else {
			active = append(active, e)
		}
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
			w = 8
		}
		for len(active) > 0 && active[0].endInst < h.StartInst {
			done := heapPop()
			if s != nil {
				freeList = SlabAppendOne(s, freeList, freeSlot{offset: done.offset, width: done.width, gcRoot: done.gcRoot})
			} else {
				freeList = append(freeList, freeSlot{offset: done.offset, width: done.width, gcRoot: done.gcRoot})
			}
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
			nextOff = (nextOff + w - 1) &^ (w - 1)
			assigned = nextOff
			nextOff += w
		}
		slots[idx] = PackedSlot{Offset: assigned, Width: uint8(w)}
		if !h.Pinned {
			heapPush(activeEntry{endInst: h.EndInst, offset: assigned, width: uint8(w), gcRoot: h.IsGCRoot})
		}
	}
	totalBytes = (nextOff + 15) &^ 15
	return slots, totalBytes
}

func sortHullIndices(order []int, hulls []HomeHull) {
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
