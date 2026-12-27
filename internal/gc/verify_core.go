// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"fmt"
	"math/bits"
	"unsafe"

	"github.com/wago-org/wago/internal/gc/cage"
	"github.com/wago-org/wago/internal/gc/types"
)

// VerifyHeap performs an independent full-heap STW reachability audit from
// Store.VisitRoots, panicking with a diagnostic message if any invariant fails.
// Called automatically under -tags=gcverify or when Config.VerifyAfterCollect is set.
func (s *Store) VerifyHeap(phase string) {
	c := s.Engine.Cage

	// Build set of live chunks owned by this Store.
	ownedBlocks := make(map[uint32]*cage.BlockHeader, len(s.nurseryBlocks)+len(s.nurseryNoPtrBlocks)+len(s.tenuredBlocks)+len(s.tenuredNoPtrBlocks))
	for _, b := range s.nurseryBlocks {
		ownedBlocks[b.ChunkIdx] = b
	}
	for _, b := range s.nurseryNoPtrBlocks {
		ownedBlocks[b.ChunkIdx] = b
	}
	for _, b := range s.tenuredBlocks {
		ownedBlocks[b.ChunkIdx] = b
	}
	for _, b := range s.tenuredNoPtrBlocks {
		ownedBlocks[b.ChunkIdx] = b
	}
	ownedLOS := make(map[uint32]*cage.LOSHeader, len(s.losList))
	for _, l := range s.losList {
		ownedLOS[l.ChunkIdx] = l
	}

	visited := make(map[types.WasmRef]struct{})
	var queue []types.WasmRef

	checkRef := func(ref types.WasmRef, context string) {
		if types.IsNull(ref) || types.IsI31(ref) {
			return
		}
		if types.IsExternVal(ref) {
			et := s.externTab.Load()
			if et == nil {
				panic(fmt.Sprintf("gcverify [%s]: dangling ExternVal ref %#x (%s)", phase, ref, context))
			}
			if _, ok := et.Get(ref); !ok {
				panic(fmt.Sprintf("gcverify [%s]: dangling ExternVal ref %#x (%s)", phase, ref, context))
			}
			return
		}
		if !types.IsHeapRef(ref) {
			panic(fmt.Sprintf("gcverify [%s]: invalid ref encoding %#x (%s)", phase, ref, context))
		}
		if _, seen := visited[ref]; seen {
			return
		}
		addr := c.RefToAddr(ref)
		e := c.LookupAddr(addr)
		kind := cage.EntryKind(e)
		if kind == cage.ChunkFree {
			panic(fmt.Sprintf("gcverify [%s]: dangling ref %#x points to ChunkFree (%s)", phase, ref, context))
		}
		chunkIdx := c.AddrToChunk(addr)
		switch kind {
		case cage.ChunkNursery, cage.ChunkTenured, cage.ChunkTenuredNoPtr:
			if kind == cage.ChunkNursery {
				if phase == "after minorGC" || phase == "after Final Pause" || phase == "after ResetEpoch fast path" || (phase == "after LeaveNativeCleanBoundary" && s.cfg.Mode != ModeBumpOnly) {
					panic(fmt.Sprintf("gcverify [%s]: dangling nursery ref %#x (chunk %d) survived empty-nursery phase (%s)", phase, ref, chunkIdx, context))
				}
				inSlab := false
				if s.nurserySlabChunks > 0 && chunkIdx >= s.nurserySlabChunk && chunkIdx < s.nurserySlabChunk+s.nurserySlabChunks {
					if addr < s.nurserySlabStart || addr >= s.Ctx.AllocPtr {
						panic(fmt.Sprintf("gcverify [%s]: dangling ref %#x in unwound/unallocated active ptr nursery slab [%#x..%#x) (%s)", phase, ref, s.nurserySlabStart, s.Ctx.AllocPtr, context))
					}
					inSlab = true
				} else if s.nurseryNoPtrSlabChunks > 0 && chunkIdx >= s.nurseryNoPtrSlabChunk && chunkIdx < s.nurseryNoPtrSlabChunk+s.nurseryNoPtrSlabChunks {
					if addr < s.nurseryNoPtrSlabStart || addr >= s.Ctx.NoPtrAllocPtr {
						panic(fmt.Sprintf("gcverify [%s]: dangling ref %#x in unwound/unallocated active noPtr nursery slab [%#x..%#x) (%s)", phase, ref, s.nurseryNoPtrSlabStart, s.Ctx.NoPtrAllocPtr, context))
					}
					inSlab = true
				}
				if !inSlab {
					for _, sl := range s.bumpSlabs {
						if chunkIdx >= sl.chunk && chunkIdx < sl.chunk+sl.chunks {
							inSlab = true
							break
						}
					}
				}
				if !inSlab {
					for _, sl := range s.bumpNoPtrSlabs {
						if chunkIdx >= sl.chunk && chunkIdx < sl.chunk+sl.chunks {
							inSlab = true
							break
						}
					}
				}
				if !inSlab {
					for _, sl := range s.bumpPinnedPtrSlabs {
						if chunkIdx >= sl.chunk && chunkIdx < sl.chunk+sl.chunks {
							inSlab = true
							break
						}
					}
				}
				if !inSlab {
					for _, sl := range s.bumpPinnedNoPtrSlabs {
						if chunkIdx >= sl.chunk && chunkIdx < sl.chunk+sl.chunks {
							inSlab = true
							break
						}
					}
				}
				if inSlab {
					if (addr & (cage.GranuleSize - 1)) != 0 {
						panic(fmt.Sprintf("gcverify [%s]: ref %#x has misaligned offset in nursery slab chunk %d (%s)", phase, ref, chunkIdx, context))
					}
					break
				}
			}
			blk, ok := ownedBlocks[chunkIdx]
			if !ok {
				panic(fmt.Sprintf("gcverify [%s]: ref %#x points to unowned block chunk %d kind=%v (%s)", phase, ref, chunkIdx, kind, context))
			}
			off := addr - uintptr(unsafe.Pointer(blk))
			if off < cage.BlockHeaderSize || off >= cage.ChunkSize || (off&(cage.GranuleSize-1)) != 0 {
				panic(fmt.Sprintf("gcverify [%s]: ref %#x has misaligned offset %#x in block %d (%s)", phase, ref, off, chunkIdx, context))
			}
			if kind == cage.ChunkNursery {
				if blk == s.curNursery && addr >= s.Ctx.AllocPtr {
					panic(fmt.Sprintf("gcverify [%s]: dangling ref %#x in unwound/unallocated active ptr nursery block %d [%#x..%#x) (%s)", phase, ref, chunkIdx, cage.BlockPayloadStart(blk), s.Ctx.AllocPtr, context))
				}
				if blk == s.curNurseryNoPtr && addr >= s.Ctx.NoPtrAllocPtr {
					panic(fmt.Sprintf("gcverify [%s]: dangling ref %#x in unwound/unallocated active noPtr nursery block %d [%#x..%#x) (%s)", phase, ref, chunkIdx, cage.BlockPayloadStart(blk), s.Ctx.NoPtrAllocPtr, context))
				}
			} else if !blk.HasAllocBit(off) {
				panic(fmt.Sprintf("gcverify [%s]: reachable ref %#x missing AllocBit in block %d off=%#x (%s)", phase, ref, chunkIdx, off, context))
			}
		case cage.ChunkLOSHead:
			los, ok := ownedLOS[chunkIdx]
			if !ok {
				panic(fmt.Sprintf("gcverify [%s]: ref %#x points to unowned LOS chunk %d (%s)", phase, ref, chunkIdx, context))
			}
			if addr != cage.LOSObjectAddr(los) {
				panic(fmt.Sprintf("gcverify [%s]: ref %#x points into LOS interior %#x != %#x (%s)", phase, ref, addr, cage.LOSObjectAddr(los), context))
			}
		default:
			panic(fmt.Sprintf("gcverify [%s]: ref %#x points to unexpected chunk kind %v (%s)", phase, ref, kind, context))
		}

		hdr := *(*uint32)(cage.Ptr(addr))
		if types.IsForwarded(hdr) {
			panic(fmt.Sprintf("gcverify [%s]: stale forwarding header %#x at ref %#x (%s)", phase, hdr, ref, context))
		}
		desc := s.Engine.Registry.Lookup(types.HeaderTypeID(hdr))
		if desc == nil {
			panic(fmt.Sprintf("gcverify [%s]: unknown TypeID %d at ref %#x (%s)", phase, types.HeaderTypeID(hdr), ref, context))
		}
		visited[ref] = struct{}{}
		queue = append(queue, ref)
	}

	// Walk canonical roots.
	s.VisitRoots(true, func(slot *types.WasmRef) {
		checkRef(*slot, "root")
	})

	// BFS over reachable object graph.
	for len(queue) > 0 {
		ref := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		addr := c.RefToAddr(ref)
		s.visitObjectRefSlots(addr, func(slot *types.WasmRef) {
			checkRef(*slot, fmt.Sprintf("field of %#x", ref))
		})
	}

	// Verify no stale forwarding headers remain in any AllocBits-marked tenured block.
	for _, blk := range s.tenuredBlocks {
		blkBase := uintptr(unsafe.Pointer(blk))
		for w := cage.FirstUsableGran >> 6; w < cage.BitmapWords; w++ {
			ab := blk.AllocBits[w].Load()
			for ab != 0 {
				tz := bits.TrailingZeros64(ab)
				ab &= ab - 1
				gran := (w << 6) + tz
				objAddr := blkBase + uintptr(gran)<<cage.GranuleShift
				hdr := *(*uint32)(cage.Ptr(objAddr))
				if types.IsForwarded(hdr) {
					panic(fmt.Sprintf("gcverify [%s]: stale forwarding header %#x in tenured block %d gran %d", phase, hdr, blk.ChunkIdx, gran))
				}
			}
		}
	}
}

// verifyBeforeFinalPause checks that every reachable pre-existing object (not
// in Nursery and AllocCycle < currentCycle) has its MarkBit set before Final
// Pause proceeds to sweep/evacuate.
func (s *Store) verifyBeforeFinalPause() {
	if !gcVerifyBuildTag && !s.cfg.VerifyAfterCollect {
		return
	}
	c := s.Engine.Cage
	visited := make(map[types.WasmRef]struct{})
	var queue []types.WasmRef

	check := func(ref types.WasmRef, ctx string) {
		if types.IsNull(ref) || types.IsI31(ref) {
			return
		}
		if types.IsExternVal(ref) {
			et := s.externTab.Load()
			if et == nil || !et.IsMarked(ref) {
				panic(fmt.Sprintf("gcverify [before Final Pause]: reachable ExternVal %#x is unmarked (%s)", ref, ctx))
			}
			return
		}
		if !types.IsHeapRef(ref) {
			panic(fmt.Sprintf("gcverify [before Final Pause]: invalid ref %#x (%s)", ref, ctx))
		}
		if _, seen := visited[ref]; seen {
			return
		}
		addr := c.RefToAddr(ref)
		e := c.LookupAddr(addr)
		kind := cage.EntryKind(e)
		if kind == cage.ChunkFree {
			panic(fmt.Sprintf("gcverify [before Final Pause]: dangling ref %#x (%s)", ref, ctx))
		}
		// Only check mark bits on pre-existing non-nursery chunks.
		if kind != cage.ChunkNursery && cage.EntryAllocCycle(e) < s.currentCycle {
			switch kind {
			case cage.ChunkTenured, cage.ChunkTenuredNoPtr:
				blk := c.BlockAt(c.AddrToChunk(addr))
				off := addr - uintptr(unsafe.Pointer(blk))
				if !blk.HasMarkBit(off) {
					panic(fmt.Sprintf("gcverify [before Final Pause]: reachable pre-existing object %#x (block %d off %#x cycle %d < %d) is UNMARKED (%s)",
						ref, blk.ChunkIdx, off, cage.EntryAllocCycle(e), s.currentCycle, ctx))
				}
				hdr := *(*uint32)(cage.Ptr(addr))
				desc := s.Engine.Registry.Lookup(types.HeaderTypeID(hdr))
				if desc != nil {
					var length uint32
					if desc.IsArray() {
						length = *(*uint32)(cage.Ptr(addr + types.ArrayLengthOffset))
					}
					size := uintptr(desc.ObjectSize(length))
					if size > 0 {
						firstLine := uint32((off - cage.BlockHeaderSize) >> cage.LineShift)
						lastLine := uint32((off + size - 1 - cage.BlockHeaderSize) >> cage.LineShift)
						for l := firstLine; l <= lastLine && l < cage.LinesPerBlock; l++ {
							if !blk.IsLineMarked(l) {
								panic(fmt.Sprintf("gcverify [before Final Pause]: reachable pre-existing object %#x (block %d off %#x size %d) missing LineMark on line %d (%s)",
									ref, blk.ChunkIdx, off, size, l, ctx))
							}
						}
					}
				}
			case cage.ChunkLOSHead:
				los := c.LookupLOSHead(addr)
				if los == nil || los.Marked == 0 {
					panic(fmt.Sprintf("gcverify [before Final Pause]: reachable pre-existing LOS %#x is UNMARKED (%s)", ref, ctx))
				}
			}
		}
		visited[ref] = struct{}{}
		queue = append(queue, ref)
	}

	s.VisitRoots(true, func(slot *types.WasmRef) {
		check(*slot, "root")
	})
	for len(queue) > 0 {
		ref := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		addr := c.RefToAddr(ref)
		s.visitObjectRefSlots(addr, func(slot *types.WasmRef) {
			check(*slot, fmt.Sprintf("field of %#x", ref))
		})
	}
}

func (s *Store) verifyIfEnabled(phase string) {
	if !gcVerifyBuildTag && !s.cfg.VerifyAfterCollect {
		return
	}
	s.VerifyHeap(phase)
}
