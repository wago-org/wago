// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"math/bits"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/wago-org/wago/internal/gc/cage"
	"github.com/wago-org/wago/internal/gc/types"
)

// MinorGC runs a synchronous Minor GC on the Store. Caller holds s.mu (or
// executes inside a handshake).
func (s *Store) MinorGC() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.MinorGCLocked()
}

// MinorGCLocked runs a minor collection while the caller already holds s.mu.
func (s *Store) MinorGCLocked() {
	if s.cfg.Mode == ModeBumpOnly {
		return
	}
	s.minorGC()
}

// ResetEpoch implements Section 5.2 (opt-in request boundary reset).
// Caller invokes while the Wasm stack is empty.
// Fast path: zero MinorDirty cards across all tenured blocks and LOS extents,
// DirtyGlobals == 0, NurseryRootCount == 0 -> O(1) nursery reset, returning
// excess nursery blocks to the warm pool (no immediate MADV_DONTNEED).
// Escape path: runs Minor GC (5.1).
func (s *Store) ResetEpoch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.Mode == ModeBumpOnly {
		if s.canFastResetEpochLocked() {
			s.Stats.EpochResetsFast++
			s.resetBumpLocked()
			s.verifyIfEnabled("after ResetEpoch bump fast path")
		}
		return
	}
	if s.cfg.Mode == ModeSluice || s.cfg.Mode == ModeDredge {
		s.decayWarmPoolLocked(time.Now().UnixNano(), len(s.warmPool))
	}
	if s.canFastResetEpochLocked() {
		s.Stats.EpochResetsFast++
		s.resetNurseryLocked()
		s.verifyIfEnabled("after ResetEpoch fast path")
		return
	}
	s.Stats.EpochResetsEscape++
	s.minorGC()
}

func (s *Store) canFastResetEpochLocked() bool {
	if s.Ctx.DirtyGlobals != 0 || s.RootTable.NurseryRootCount != 0 {
		return false
	}
	if s.Ctx.BarrierFlags == 0 {
		return true
	}
	c := s.Engine.Cage
	if s.cfg.Mode == ModeBumpOnly {
		for _, sl := range s.bumpPinnedPtrSlabs {
			if hasAnyMinorDirtyCard(c.RangeCards(sl.pinnedStart, sl.pinnedEnd)) {
				return false
			}
		}
		if s.nurserySlabChunks > 0 && s.bumpFloor > s.nurserySlabStart {
			if hasAnyMinorDirtyCard(c.RangeCards(s.nurserySlabStart, s.bumpFloor)) {
				return false
			}
		}
	}
	// Check LOS extents first (usually few, e.g. large root/table arrays) so
	// dirty persistent roots fail fast without scanning all tenured blocks.
	for _, los := range s.losList {
		if los.PointerFree != 0 {
			continue
		}
		if hasAnyMinorDirtyCard(c.ExtentCards(los.ChunkIdx, los.NumChunks)) {
			return false
		}
	}
	for _, blk := range s.tenuredBlocks {
		if hasAnyMinorDirtyCard(c.ChunkCards(blk.ChunkIdx)) {
			return false
		}
	}
	return true
}

func hasAnyMinorDirtyCard(cards []byte) bool {
	return swarHasMinorDirty(cards)
}

// minorGC executes Section 5.1. Caller holds s.mu.
func (s *Store) minorGC() {
	nurseryEmpty := (len(s.nurseryBlocks) == 0 && (s.nurserySlabChunks == 0 || s.Ctx.AllocPtr == s.nurserySlabStart)) &&
		(len(s.nurseryNoPtrBlocks) == 0 && (s.nurseryNoPtrSlabChunks == 0 || s.Ctx.NoPtrAllocPtr == s.nurseryNoPtrSlabStart))
	if nurseryEmpty {
		// Still clear dirty flags if any.
		s.clearMinorCardsAndResetDirty()
		return
	}

	// Cheney queue of newly promoted pointer-bearing objects to scan for further
	// nursery references (reused across Minor GCs for zero Go allocations).
	s.promoQueue = s.promoQueue[:0]

	// 1a. Visit canonical roots (skipping pretenured immutable passive segments).
	s.VisitRoots(false, s.minorEvacSlot)

	// 1b. Scan MinorDirty (bit 0) cards across all tenured pointer-bearing blocks
	// using hybrid SWAR+NEON fast pre-check and inline SWAR word loop (zero closures).
	// On large DREDGE heaps (>= 64 tenured blocks), pre-filter dirty blocks in
	// parallel across idle Engine helpers so clean blocks are skipped at memory-bandwidth speed.
	c := s.Engine.Cage
	scanBlocks := s.tenuredBlocks
	preFiltered := false
	if s.cfg.Mode == ModeDredge && len(scanBlocks) >= 512 && s.Engine.Config.WorkerCount > 1 {
		scanBlocks = s.filterMinorDirtyBlocksParallel()
		preFiltered = true
	}
	for _, blk := range scanBlocks {
		cards := c.ChunkCards(blk.ChunkIdx)
		if !preFiltered && !swarHasMinorDirty(cards) {
			continue
		}
		blkBase := uintptr(unsafe.Pointer(blk))
		base := unsafe.Pointer(&cards[0])
		var cycleAcc uint64
		n := len(cards)
		for i := 0; i < n; i += 8 {
			p := (*uint64)(unsafe.Add(base, i))
			w := *p
			minor := w & swarMaskMinor64
			if minor != 0 {
				for m := minor; m != 0; m &= m - 1 {
					ci := i + (bits.TrailingZeros64(m) >> 3)
					cardStart := blkBase + uintptr(ci)<<cage.CardShift
					cardEnd := cardStart + cage.CardSize
					if cardEnd > blkBase+cage.BlockHeaderSize {
						if cardStart < blkBase+cage.BlockHeaderSize {
							cardStart = blkBase + cage.BlockHeaderSize
						}
						s.scanBlockCard(blk, cardStart, cardEnd, s.minorEvacSlot)
					}
				}
				w = *p &^ swarMaskMinor64
				*p = w
			}
			cycleAcc |= w & swarMaskCycle64
		}
		if cycleAcc != 0 {
			blk.CycleTouched = 1
		}
	}

	// 1c. Scan MinorDirty (bit 0) cards across all pointer-bearing LOS extents.
	for _, los := range s.losList {
		if los.PointerFree != 0 {
			continue
		}
		cards := c.ExtentCards(los.ChunkIdx, los.NumChunks)
		if !swarHasMinorDirty(cards) {
			continue
		}
		extBase := uintptr(unsafe.Pointer(los))
		if swarVisitMinorDirtyCards(cards, func(ci int) {
			cardStart := extBase + uintptr(ci)<<cage.CardShift
			cardEnd := cardStart + cage.CardSize
			s.scanLOSCard(los, cardStart, cardEnd, s.minorEvacSlot)
		}) {
			los.CycleTouched = 1
		}
	}

	// 2. Cheney scan all newly promoted pointer-bearing objects (zero closures,
	// inlined fast path for small structs <= 256B with no PtrBitmapExt).
	// On large high-survival DREDGE nurseries (>= 256 promoted roots, !cycleActive),
	// parallelize Cheney copying across Engine helpers with atomic forwarding CAS.
	reg := s.Engine.Registry
	if s.cycleActive {
		for i := 0; i < len(s.promoQueue); i++ {
			s.visitObjectRefSlots(s.promoQueue[i], s.minorEvacSlotCycleActive)
		}
	} else if s.cfg.Mode == ModeDredge && len(s.promoQueue) >= 256 && s.Engine.Config.WorkerCount > 1 {
		s.parallelCheneyPromoteLocked()
	} else {
		for i := 0; i < len(s.promoQueue); i++ {
			objAddr := s.promoQueue[i]
			hdr := *(*uint32)(cage.Ptr(objAddr))
			desc := reg.Lookup(types.HeaderTypeID(hdr))
			if desc != nil && !desc.IsArray() && desc.PtrBitmapExt == nil {
				for bm := desc.PtrBitmap; bm != 0; bm &= bm - 1 {
					bit := bits.TrailingZeros64(bm)
					slot := (*types.WasmRef)(cage.Ptr(objAddr + uintptr(bit)*4))
					s.minorEvacSlot(slot)
				}
			} else {
				s.visitObjectRefSlots(objAddr, s.minorEvacSlot)
			}
		}
	}
	s.promoQueue = s.promoQueue[:0]

	// 3. Reset dirty root tracking.
	s.Ctx.DirtyGlobals = 0
	s.RootTable.NurseryRootCount = 0

	// 4. Adaptive nursery growth under sustained Minor GC churn:
	//    if a default-configured Store triggers repeated Minor GCs, double the
	//    demand-paged nursery ceiling (up to 16 MiB for DREDGE, 4 MiB for SLUICE)
	//    so churn-heavy workloads amortize Minor GC pauses without bloating small Stores.
	if (s.cfg.Mode == ModeDredge || s.cfg.Mode == ModeSluice) && !s.cfg.nurseryExplicit {
		maxBlocks := adaptiveMaxNurseryBlocks
		threshold := uint32(4)
		if s.cfg.Mode == ModeSluice {
			maxBlocks = 128 // 4 MiB ceiling for SLUICE
			threshold = 2
		}
		if s.cfg.NurseryBlocks < maxBlocks {
			s.minorGCsSinceGrow++
			if s.minorGCsSinceGrow >= threshold {
				s.minorGCsSinceGrow = 0
				next := s.cfg.NurseryBlocks * 2
				if next > maxBlocks {
					next = maxBlocks
				}
				s.cfg.NurseryBlocks = next
				s.ensureNativeMuLocked()
				s.nurseryAdapted.Store(true)
				if s.nurserySlabChunks > 0 && s.nurserySlabChunks < uint32(next) {
					s.nurseryWantGrow = true
				}
				if s.nurseryNoPtrSlabChunks > 0 && s.nurseryNoPtrSlabChunks < uint32(next) {
					s.nurseryNoPtrWantGrow = true
				}
			}
		}
	}

	// 5. Reset nursery (chunks retain Kind = ChunkNursery).
	s.resetNurseryLocked()
	s.Stats.MinorCollections++
	s.verifyIfEnabled("after minorGC")
}

func (s *Store) minorEvacSlot(slot *types.WasmRef) {
	ref := *slot
	if !types.IsHeapRef(ref) {
		return
	}
	c := s.Engine.Cage
	addr := c.RefToAddr(ref)
	e := c.LookupAddr(addr)
	if cage.EntryKind(e) != cage.ChunkNursery {
		return
	}
	newRef, newAddr, ptrFree := s.promoteNurseryObject(addr)
	*slot = newRef
	if newAddr != 0 && !ptrFree {
		s.promoQueue = append(s.promoQueue, newAddr)
	}
}

func (s *Store) minorEvacSlotCycleActive(slot *types.WasmRef) {
	s.minorEvacSlot(slot)
	// Section 5.1 step 2: if cycleActive and a promoted object's field
	// points into an EvacCandidate, set CycleDirty (bit 1) on its card
	// and CycleTouched = 1 on its block.
	if types.IsHeapRef(*slot) {
		c := s.Engine.Cage
		targetAddr := c.RefToAddr(*slot)
		targetEntry := c.LookupAddr(targetAddr)
		if cage.EntryKind(targetEntry) == cage.ChunkTenured {
			targetBlk := c.BlockAt(c.AddrToChunk(targetAddr))
			if targetBlk.IsEvacCandidate != 0 {
				slotAddr := uintptr(unsafe.Pointer(slot))
				cardPtr := (*byte)(cage.Ptr(c.CardAddr(slotAddr)))
				*cardPtr |= cage.CardCycleDirty
				ownerBlk := c.BlockAt(c.AddrToChunk(slotAddr))
				ownerBlk.CycleTouched = 1
			}
		}
	}
}

func (s *Store) clearMinorCardsAndResetDirty() {
	c := s.Engine.Cage
	for _, blk := range s.tenuredBlocks {
		if swarClearMinorAndCheckCycle(c.ChunkCards(blk.ChunkIdx)) {
			blk.CycleTouched = 1
		}
	}
	for _, los := range s.losList {
		if los.PointerFree != 0 {
			continue
		}
		if swarClearMinorAndCheckCycle(c.ExtentCards(los.ChunkIdx, los.NumChunks)) {
			los.CycleTouched = 1
		}
	}
	s.Ctx.DirtyGlobals = 0
	s.RootTable.NurseryRootCount = 0
}

const (
	maxNurserySlabChunks     = 1024 // up to 32 MiB contiguous nursery slab (demand-paged from 64 KiB)
	adaptiveMaxNurseryBlocks = 512  // 16 MiB adaptive ceiling for default DREDGE under sustained churn
)

// resetNurseryLocked resets nursery bump cursors and returns excess nursery
// blocks to the warm pool, retaining at most 1 empty block per kind (still
// stamped Kind = ChunkNursery) so the next allocation bumps immediately without
// warmPool churn or PublishChunk fences (preserves Invariants 3 & 8).
func (s *Store) resetNurseryLocked() {
	var nowNano int64
	if len(s.nurseryBlocks) > 0 || len(s.nurseryNoPtrBlocks) > 0 {
		nowNano = time.Now().UnixNano()
	}
	pollActive := atomic.LoadUint32(&s.Ctx.Poll) != 0
	if s.nurserySlabChunks > 0 {
		for _, b := range s.nurseryBlocks {
			s.returnBlockToWarmPool(b, nowNano)
		}
		s.nurseryBlocks = s.nurseryBlocks[:0]
		s.curNursery = nil
		if s.nurseryWantGrow {
			s.nurseryWantGrow = false
			target := uint32(min(maxNurserySlabChunks, s.cfg.NurseryBlocks))
			if target > s.nurserySlabChunks {
				if start, end, chunk, err := s.Engine.Cage.AllocNurserySlab(s.currentCycle, target); err == nil {
					s.Engine.Cage.FreeNurserySlab(s.nurserySlabChunk, s.nurserySlabChunks)
					s.nurserySlabStart = start
					s.nurserySlabEnd = end
					s.nurserySlabChunk = chunk
					s.nurserySlabChunks = target
				}
			}
		}
		s.Ctx.AllocPtr = s.nurserySlabStart
		if pollActive {
			atomic.StoreUintptr(&s.Ctx.AllocLimit, 0)
		} else {
			atomic.StoreUintptr(&s.Ctx.AllocLimit, s.nurserySlabEnd)
		}
	} else if len(s.nurseryBlocks) > 0 {
		for _, b := range s.nurseryBlocks[1:] {
			s.returnBlockToWarmPool(b, nowNano)
		}
		blk := s.nurseryBlocks[0]
		s.nurseryBlocks = s.nurseryBlocks[:1]
		s.curNursery = blk
		s.Ctx.AllocPtr = cage.BlockPayloadStart(blk)
		if pollActive {
			atomic.StoreUintptr(&s.Ctx.AllocLimit, 0)
		} else {
			atomic.StoreUintptr(&s.Ctx.AllocLimit, cage.BlockEnd(blk))
		}
	} else {
		s.curNursery = nil
		s.Ctx.AllocPtr = 0
		atomic.StoreUintptr(&s.Ctx.AllocLimit, 0)
	}
	if s.nurseryNoPtrSlabChunks > 0 {
		for _, b := range s.nurseryNoPtrBlocks {
			s.returnBlockToWarmPool(b, nowNano)
		}
		s.nurseryNoPtrBlocks = s.nurseryNoPtrBlocks[:0]
		s.curNurseryNoPtr = nil
		if s.nurseryNoPtrWantGrow {
			s.nurseryNoPtrWantGrow = false
			target := uint32(min(maxNurserySlabChunks, s.cfg.NurseryBlocks))
			if target > s.nurseryNoPtrSlabChunks {
				if start, end, chunk, err := s.Engine.Cage.AllocNurserySlab(s.currentCycle, target); err == nil {
					s.Engine.Cage.FreeNurserySlab(s.nurseryNoPtrSlabChunk, s.nurseryNoPtrSlabChunks)
					s.nurseryNoPtrSlabStart = start
					s.nurseryNoPtrSlabEnd = end
					s.nurseryNoPtrSlabChunk = chunk
					s.nurseryNoPtrSlabChunks = target
				}
			}
		}
		s.Ctx.NoPtrAllocPtr = s.nurseryNoPtrSlabStart
		if pollActive {
			atomic.StoreUintptr(&s.Ctx.NoPtrLimit, 0)
		} else {
			atomic.StoreUintptr(&s.Ctx.NoPtrLimit, s.nurseryNoPtrSlabEnd)
		}
	} else if len(s.nurseryNoPtrBlocks) > 0 {
		for _, b := range s.nurseryNoPtrBlocks[1:] {
			s.returnBlockToWarmPool(b, nowNano)
		}
		blk := s.nurseryNoPtrBlocks[0]
		s.nurseryNoPtrBlocks = s.nurseryNoPtrBlocks[:1]
		s.curNurseryNoPtr = blk
		s.Ctx.NoPtrAllocPtr = cage.BlockPayloadStart(blk)
		if pollActive {
			atomic.StoreUintptr(&s.Ctx.NoPtrLimit, 0)
		} else {
			atomic.StoreUintptr(&s.Ctx.NoPtrLimit, cage.BlockEnd(blk))
		}
	} else {
		s.curNurseryNoPtr = nil
		s.Ctx.NoPtrAllocPtr = 0
		atomic.StoreUintptr(&s.Ctx.NoPtrLimit, 0)
	}
}

// isNurseryEmptyLocked reports whether zero bytes have been allocated in either
// the pointer-bearing or pointer-free nursery since the last reset.
func (s *Store) isNurseryEmptyLocked() bool {
	if s.nurserySlabChunks > 0 {
		if s.Ctx.AllocPtr != s.nurserySlabStart || len(s.nurseryBlocks) > 0 {
			return false
		}
	} else if len(s.nurseryBlocks) > 1 {
		return false
	} else if s.curNursery != nil && s.Ctx.AllocPtr != cage.BlockPayloadStart(s.curNursery) {
		return false
	}
	if s.nurseryNoPtrSlabChunks > 0 {
		if s.Ctx.NoPtrAllocPtr != s.nurseryNoPtrSlabStart || len(s.nurseryNoPtrBlocks) > 0 {
			return false
		}
	} else if len(s.nurseryNoPtrBlocks) > 1 {
		return false
	} else if s.curNurseryNoPtr != nil && s.Ctx.NoPtrAllocPtr != cage.BlockPayloadStart(s.curNurseryNoPtr) {
		return false
	}
	return true
}

// promoteNurseryObject copies a live nursery object at addr into tenured space,
// leaving a forwarding header (newRef | 1) in the nursery copy. Returns
// (newRef, newAddr, ptrFree) where newAddr == 0 if already forwarded.
func (s *Store) promoteNurseryObject(addr uintptr) (types.WasmRef, uintptr, bool) {
	hdr := *(*uint32)(cage.Ptr(addr))
	if types.IsForwarded(hdr) {
		return types.ForwardedRef(hdr), 0, true
	}
	desc := s.Engine.Registry.Lookup(types.HeaderTypeID(hdr))
	var length uint32
	if desc.IsArray() {
		length = *(*uint32)(cage.Ptr(addr + types.ArrayLengthOffset))
	}
	size := desc.ObjectSize(length)
	ptrFree := desc.IsPointerFree()

	dstAddr, dstBlk, err := s.allocTenuredSpace(size, ptrFree)
	if err != nil {
		panic(err)
	}
	// Copy bytes from nursery to tenured (inline fast path for common 8..64B structs).
	switch size {
	case 8:
		*(*uint64)(cage.Ptr(dstAddr)) = *(*uint64)(cage.Ptr(addr))
	case 16:
		*(*[2]uint64)(cage.Ptr(dstAddr)) = *(*[2]uint64)(cage.Ptr(addr))
	case 24:
		*(*[3]uint64)(cage.Ptr(dstAddr)) = *(*[3]uint64)(cage.Ptr(addr))
	case 32:
		*(*[4]uint64)(cage.Ptr(dstAddr)) = *(*[4]uint64)(cage.Ptr(addr))
	case 40:
		*(*[5]uint64)(cage.Ptr(dstAddr)) = *(*[5]uint64)(cage.Ptr(addr))
	case 48:
		*(*[6]uint64)(cage.Ptr(dstAddr)) = *(*[6]uint64)(cage.Ptr(addr))
	case 56:
		*(*[7]uint64)(cage.Ptr(dstAddr)) = *(*[7]uint64)(cage.Ptr(addr))
	case 64:
		*(*[8]uint64)(cage.Ptr(dstAddr)) = *(*[8]uint64)(cage.Ptr(addr))
	default:
		copy(unsafe.Slice((*byte)(cage.Ptr(dstAddr)), size), unsafe.Slice((*byte)(cage.Ptr(addr)), size))
	}

	// Set AllocBit on destination block (exclusive mutator ownership during minorGC).
	c := s.Engine.Cage
	dstOff := dstAddr - uintptr(unsafe.Pointer(dstBlk))
	dstBlk.SetAllocBitExclusive(dstOff)
	// Update OccupiedLines when filling a recycled hole in an existing block.
	if !s.cycleActive {
		if (dstOff&(cage.LineSize-1))+uintptr(size) <= cage.LineSize {
			l := uint32((dstOff - cage.BlockHeaderSize) >> cage.LineShift)
			w := l >> 6
			b := uint64(1) << (l & 63)
			if dstBlk.LineMarks[w]&b == 0 {
				dstBlk.LineMarks[w] |= b
				dstBlk.OccupiedLines++
			}
		} else {
			firstLine := uint32((dstOff - cage.BlockHeaderSize) >> cage.LineShift)
			lastLine := uint32((dstOff + uintptr(size) - 1 - cage.BlockHeaderSize) >> cage.LineShift)
			for l := firstLine; l <= lastLine && l < cage.LinesPerBlock; l++ {
				if !dstBlk.IsLineMarked(l) {
					dstBlk.SetLineMarked(l)
					dstBlk.OccupiedLines++
				}
			}
		}
	}

	newRef := c.AddrToRef(dstAddr)
	// Leave forwarding header in nursery object.
	*(*uint32)(cage.Ptr(addr)) = types.MakeForwardedHeader(newRef)
	s.tenuredLiveBytes += uint64(size)
	return newRef, dstAddr, ptrFree
}

// allocTenuredSpace allocates size bytes in tenured space.
// Section 5.1 step 2 & Invariant 5:
//   - If !cycleActive (and !holeReuseFrozen): fill free 128 B lines in partial tenured blocks first.
//   - If cycleActive: promote strictly into fresh chunks stamped AllocCycle = currentCycle
//     and published via PublishChunk.
func (s *Store) allocTenuredSpace(size uint32, ptrFree bool) (uintptr, *cage.BlockHeader, error) {
	size = types.Align8(size)
	kind := cage.ChunkTenured
	if ptrFree {
		kind = cage.ChunkTenuredNoPtr
	}

	if s.cycleActive || s.holeReuseFrozen {
		if ptrFree {
			if s.freshPromoNoPtrCur+uintptr(size) <= s.freshPromoNoPtrLim {
				addr := s.freshPromoNoPtrCur
				s.freshPromoNoPtrCur += uintptr(size)
				return addr, s.freshPromoNoPtrBlock, nil
			}
			blk, err := s.allocBlockFromWarmOrCage(s.currentCycle, kind)
			if err != nil {
				return 0, nil, err
			}
			s.tenuredNoPtrBlocks = append(s.tenuredNoPtrBlocks, blk)
			s.freshPromoNoPtrBlock = blk
			start := cage.BlockPayloadStart(blk)
			s.freshPromoNoPtrCur = start + uintptr(size)
			s.freshPromoNoPtrLim = cage.BlockEnd(blk)
			return start, blk, nil
		}
		if s.freshPromoCursor+uintptr(size) <= s.freshPromoLimit {
			addr := s.freshPromoCursor
			s.freshPromoCursor += uintptr(size)
			return addr, s.freshPromoBlock, nil
		}
		blk, err := s.allocBlockFromWarmOrCage(s.currentCycle, kind)
		if err != nil {
			return 0, nil, err
		}
		s.tenuredBlocks = append(s.tenuredBlocks, blk)
		s.freshPromoBlock = blk
		start := cage.BlockPayloadStart(blk)
		s.freshPromoCursor = start + uintptr(size)
		s.freshPromoLimit = cage.BlockEnd(blk)
		return start, blk, nil
	}

	// Not in a major cycle: try current hole cursor first.
	if ptrFree {
		if s.holeNoPtrCursor+uintptr(size) <= s.holeNoPtrLimit {
			addr := s.holeNoPtrCursor
			s.holeNoPtrCursor += uintptr(size)
			return addr, s.holeNoPtrBlock, nil
		}
		if addr, blk, ok := s.findHoleInPartialBlocks(size, true); ok {
			return addr, blk, nil
		}
		blk, err := s.allocBlockFromWarmOrCage(s.currentCycle, kind)
		if err != nil {
			return 0, nil, err
		}
		s.tenuredNoPtrBlocks = append(s.tenuredNoPtrBlocks, blk)
		s.holeNoPtrBlock = blk
		start := cage.BlockPayloadStart(blk)
		s.holeNoPtrCursor = start + uintptr(size)
		s.holeNoPtrLimit = cage.BlockEnd(blk)
		return start, blk, nil
	}

	if s.holeCursor+uintptr(size) <= s.holeLimit {
		addr := s.holeCursor
		s.holeCursor += uintptr(size)
		return addr, s.holeBlock, nil
	}
	if addr, blk, ok := s.findHoleInPartialBlocks(size, false); ok {
		return addr, blk, nil
	}
	blk, err := s.allocBlockFromWarmOrCage(s.currentCycle, kind)
	if err != nil {
		return 0, nil, err
	}
	s.tenuredBlocks = append(s.tenuredBlocks, blk)
	s.holeBlock = blk
	start := cage.BlockPayloadStart(blk)
	s.holeCursor = start + uintptr(size)
	s.holeLimit = cage.BlockEnd(blk)
	return start, blk, nil
}

// findHoleInPartialBlocks searches partial blocks for a contiguous run of
// unmarked 128 B lines large enough for size bytes.
func (s *Store) findHoleInPartialBlocks(size uint32, ptrFree bool) (uintptr, *cage.BlockHeader, bool) {
	// Drain any reusable partial blocks sent by DREDGE concurrent sweep only
	// when the active bump cursor is exhausted.
	s.drainReusableFromSweep()
	list := &s.partialBlocks
	if ptrFree {
		list = &s.partialNoPtrBlocks
	}
	neededLines := (size + cage.LineSize - 1) >> cage.LineShift
	for len(*list) > 0 {
		blk := (*list)[len(*list)-1]
		blkBase := uintptr(unsafe.Pointer(blk))
		// Find first run of >= neededLines unmarked lines.
		runStart := -1
		runLen := uint32(0)
		for l := uint32(0); l < cage.LinesPerBlock; l++ {
			if !blk.IsLineMarked(l) {
				if runStart < 0 {
					runStart = int(l)
					runLen = 1
				} else {
					runLen++
				}
				if runLen >= neededLines {
					// Extend run to maximal contiguous unmarked lines for bump cursor.
					endLine := uint32(runStart) + runLen
					for endLine < cage.LinesPerBlock && !blk.IsLineMarked(endLine) {
						endLine++
					}
					holeStart := blkBase + cage.BlockHeaderSize + uintptr(runStart)<<cage.LineShift
					holeEnd := blkBase + cage.BlockHeaderSize + uintptr(endLine)<<cage.LineShift
					if ptrFree {
						s.holeNoPtrBlock = blk
						s.holeNoPtrCursor = holeStart + uintptr(size)
						s.holeNoPtrLimit = holeEnd
					} else {
						s.holeBlock = blk
						s.holeCursor = holeStart + uintptr(size)
						s.holeLimit = holeEnd
					}
					return holeStart, blk, true
				}
			} else {
				runStart = -1
				runLen = 0
			}
		}
		// No suitable hole left in this block; pop it from partial list.
		*list = (*list)[:len(*list)-1]
	}
	return 0, nil, false
}

// scanBlockCard scans all traced reference slots inside [cardStart, cardEnd)
// belonging to live objects in blk. Uses backward CLZ on AllocBits to find the
// first object overlapping cardStart (Section 5.1 step 1).
func (s *Store) scanBlockCard(blk *cage.BlockHeader, cardStart, cardEnd uintptr, visit func(slot *types.WasmRef)) {
	blkBase := uintptr(unsafe.Pointer(blk))
	startGran := int((cardStart - blkBase) >> cage.GranuleShift)
	endGran := int((cardEnd - blkBase) >> cage.GranuleShift)

	// 1. Find the last object start at or before startGran using backward CLZ.
	firstGran := findPrevAllocBit(blk, startGran)
	if firstGran >= cage.FirstUsableGran {
		objAddr := blkBase + uintptr(firstGran)<<cage.GranuleShift
		s.visitObjectRefSlotsInRange(objAddr, cardStart, cardEnd, visit)
	}

	// 2. Scan all object starts strictly inside (startGran, endGran).
	g := startGran + 1
	if firstGran < startGran {
		g = startGran
	}
	if g < cage.FirstUsableGran {
		g = cage.FirstUsableGran
	}
	for g < endGran {
		wordIdx := g >> 6
		bitOff := uint(g & 63)
		w := blk.AllocBits[wordIdx].Load() >> bitOff
		if w == 0 {
			g = (wordIdx + 1) << 6
			continue
		}
		tz := bits.TrailingZeros64(w)
		g += tz
		if g >= endGran {
			break
		}
		objAddr := blkBase + uintptr(g)<<cage.GranuleShift
		s.visitObjectRefSlotsInRange(objAddr, cardStart, cardEnd, visit)
		g++
	}
}

// findPrevAllocBit returns the highest granule index <= gran with AllocBits set,
// or -1 if none exists in [FirstUsableGran, gran].
func findPrevAllocBit(blk *cage.BlockHeader, gran int) int {
	if gran < cage.FirstUsableGran {
		return -1
	}
	wordIdx := gran >> 6
	bitOff := uint(gran & 63)
	// Mask off bits above bitOff.
	mask := (^uint64(0)) >> (63 - bitOff)
	w := blk.AllocBits[wordIdx].Load() & mask
	if w != 0 {
		return (wordIdx << 6) + (63 - bits.LeadingZeros64(w))
	}
	minWord := cage.FirstUsableGran >> 6
	for wordIdx--; wordIdx >= minWord; wordIdx-- {
		w = blk.AllocBits[wordIdx].Load()
		if w != 0 {
			return (wordIdx << 6) + (63 - bits.LeadingZeros64(w))
		}
	}
	return -1
}

// scanLOSCard scans traced reference slots within [cardStart, cardEnd) of a LOS
// object (Section 5.1 step 1).
func (s *Store) scanLOSCard(los *cage.LOSHeader, cardStart, cardEnd uintptr, visit func(slot *types.WasmRef)) {
	objAddr := cage.LOSObjectAddr(los)
	s.visitObjectRefSlotsInRange(objAddr, cardStart, cardEnd, visit)
}

// visitObjectRefSlots visits every traced WasmRef slot of the live object at objAddr.
func (s *Store) visitObjectRefSlots(objAddr uintptr, visit func(slot *types.WasmRef)) {
	hdr := *(*uint32)(cage.Ptr(objAddr))
	if hdr == 0 || types.IsForwarded(hdr) || types.HeaderIsPointerFree(hdr) {
		return
	}
	desc := s.Engine.Registry.Lookup(types.HeaderTypeID(hdr))
	if desc == nil || desc.IsPointerFree() {
		return
	}
	if desc.IsArray() {
		length := *(*uint32)(cage.Ptr(objAddr + types.ArrayLengthOffset))
		base := objAddr + types.ArrayPayloadOffset
		for i := uint32(0); i < length; i++ {
			visit((*types.WasmRef)(cage.Ptr(base + uintptr(i)*4)))
		}
		return
	}
	// Struct / Exn: walk PtrBitmap + PtrBitmapExt (1 bit per 4-byte word).
	bm := desc.PtrBitmap
	for bm != 0 {
		tz := bits.TrailingZeros64(bm)
		visit((*types.WasmRef)(cage.Ptr(objAddr + uintptr(tz)*4)))
		bm &= bm - 1
	}
	for wi, ext := range desc.PtrBitmapExt {
		baseWord := uintptr(64 + wi*64)
		for ext != 0 {
			tz := bits.TrailingZeros64(ext)
			visit((*types.WasmRef)(cage.Ptr(objAddr + (baseWord+uintptr(tz))*4)))
			ext &= ext - 1
		}
	}
}

// visitObjectRefSlotsInRange visits only traced WasmRef slots of objAddr whose
// address lies in [rangeStart, rangeEnd).
func (s *Store) visitObjectRefSlotsInRange(objAddr, rangeStart, rangeEnd uintptr, visit func(slot *types.WasmRef)) {
	hdr := *(*uint32)(cage.Ptr(objAddr))
	if hdr == 0 || types.IsForwarded(hdr) || types.HeaderIsPointerFree(hdr) {
		return
	}
	desc := s.Engine.Registry.Lookup(types.HeaderTypeID(hdr))
	if desc == nil || desc.IsPointerFree() {
		return
	}
	if desc.IsArray() {
		length := *(*uint32)(cage.Ptr(objAddr + types.ArrayLengthOffset))
		payloadStart := objAddr + types.ArrayPayloadOffset
		payloadEnd := payloadStart + uintptr(length)*4
		lo := rangeStart
		if lo < payloadStart {
			lo = payloadStart
		}
		hi := rangeEnd
		if hi > payloadEnd {
			hi = payloadEnd
		}
		// Align lo up to 4-byte slot boundary relative to payloadStart.
		if rem := (lo - payloadStart) & 3; rem != 0 {
			lo += 4 - rem
		}
		for p := lo; p+4 <= hi; p += 4 {
			visit((*types.WasmRef)(cage.Ptr(p)))
		}
		return
	}
	objEnd := objAddr + uintptr(desc.Size)
	if objEnd <= rangeStart || objAddr >= rangeEnd {
		return
	}
	bm := desc.PtrBitmap
	for bm != 0 {
		tz := bits.TrailingZeros64(bm)
		p := objAddr + uintptr(tz)*4
		if p >= rangeStart && p < rangeEnd {
			visit((*types.WasmRef)(cage.Ptr(p)))
		}
		bm &= bm - 1
	}
	for wi, ext := range desc.PtrBitmapExt {
		baseWord := uintptr(64 + wi*64)
		for ext != 0 {
			tz := bits.TrailingZeros64(ext)
			p := objAddr + (baseWord+uintptr(tz))*4
			if p >= rangeStart && p < rangeEnd {
				visit((*types.WasmRef)(cage.Ptr(p)))
			}
			ext &= ext - 1
		}
	}
}

// parallelCheneyPromoteLocked evacuates surviving nursery subgraphs in parallel
// across Engine workers using atomic CAS forwarding on the 4-byte nursery object
// header and per-worker exclusive tenured promotion blocks.
// Caller holds s.mu and !s.cycleActive.
func (s *Store) parallelCheneyPromoteLocked() {
	nRoots := len(s.promoQueue)
	budget := s.Engine.storeParallelBudget()
	workers := nRoots / 64
	if workers > budget {
		workers = budget
	}
	if workers < 2 {
		workers = 2
	}

	c := s.Engine.Cage
	reg := s.Engine.Registry
	var blkMu sync.Mutex
	var nextIdx atomic.Int64
	var totalPromoted atomic.Uint64

	type promoBuf struct {
		blk *cage.BlockHeader
		cur uintptr
		lim uintptr
	}
	allocBuf := func(pb *promoBuf, size uint32, ptrFree bool) (uintptr, *cage.BlockHeader) {
		size = types.Align8(size)
		if pb.cur+uintptr(size) <= pb.lim {
			addr := pb.cur
			pb.cur += uintptr(size)
			return addr, pb.blk
		}
		kind := cage.ChunkTenured
		if ptrFree {
			kind = cage.ChunkTenuredNoPtr
		}
		blkMu.Lock()
		blk, err := s.allocBlockFromWarmOrCage(s.currentCycle, kind)
		if err == nil {
			if ptrFree {
				s.tenuredNoPtrBlocks = append(s.tenuredNoPtrBlocks, blk)
			} else {
				s.tenuredBlocks = append(s.tenuredBlocks, blk)
			}
		}
		blkMu.Unlock()
		if err != nil {
			panic(err)
		}
		start := cage.BlockPayloadStart(blk)
		pb.blk = blk
		pb.cur = start + uintptr(size)
		pb.lim = cage.BlockEnd(blk)
		return start, blk
	}

	s.Engine.runParallel(workers, nil, func(_, _ int) {
		var ptrBuf, noPtrBuf promoBuf
		localQueue := make([]uintptr, 0, 256)
		var localBytes uint64

		evacSlot := func(slot *types.WasmRef) {
			r := *slot
			if !types.IsHeapRef(r) {
				return
			}
			addr := c.RefToAddr(r)
			if cage.EntryKind(c.LookupAddr(addr)) != cage.ChunkNursery {
				return
			}
			hdrPtr := (*uint32)(cage.Ptr(addr))
			hdr := atomic.LoadUint32(hdrPtr)
			if types.IsForwarded(hdr) {
				*slot = types.ForwardedRef(hdr)
				return
			}
			desc := reg.Lookup(types.HeaderTypeID(hdr))
			var length uint32
			if desc.IsArray() {
				length = *(*uint32)(cage.Ptr(addr + types.ArrayLengthOffset))
			}
			size := types.Align8(desc.ObjectSize(length))
			ptrFree := desc.IsPointerFree()

			pb := &ptrBuf
			if ptrFree {
				pb = &noPtrBuf
			}
			dstAddr, dstBlk := allocBuf(pb, size, ptrFree)

			// Write live header word directly and copy only bytes [4..size),
			// avoiding any non-atomic read of bytes 0..3 that race with CAS.
			*(*uint32)(cage.Ptr(dstAddr)) = hdr
			if size > 4 {
				copy(
					unsafe.Slice((*byte)(cage.Ptr(dstAddr+4)), size-4),
					unsafe.Slice((*byte)(cage.Ptr(addr+4)), size-4),
				)
			}
			newRef := c.AddrToRef(dstAddr)
			if !atomic.CompareAndSwapUint32(hdrPtr, hdr, types.MakeForwardedHeader(newRef)) {
				// Another worker won forwarding; rewind our private bump cursor.
				pb.cur -= uintptr(size)
				winnerHdr := atomic.LoadUint32(hdrPtr)
				*slot = types.ForwardedRef(winnerHdr)
				return
			}

			// We won forwarding: mark AllocBit + LineMarks on our exclusively owned block.
			dstOff := dstAddr - uintptr(unsafe.Pointer(dstBlk))
			dstBlk.SetAllocBitExclusive(dstOff)
			if (dstOff&(cage.LineSize-1))+uintptr(size) <= cage.LineSize {
				l := uint32((dstOff - cage.BlockHeaderSize) >> cage.LineShift)
				w := l >> 6
				b := uint64(1) << (l & 63)
				if dstBlk.LineMarks[w]&b == 0 {
					dstBlk.LineMarks[w] |= b
					dstBlk.OccupiedLines++
				}
			} else {
				firstLine := uint32((dstOff - cage.BlockHeaderSize) >> cage.LineShift)
				lastLine := uint32((dstOff + uintptr(size) - 1 - cage.BlockHeaderSize) >> cage.LineShift)
				for l := firstLine; l <= lastLine && l < cage.LinesPerBlock; l++ {
					if !dstBlk.IsLineMarked(l) {
						dstBlk.SetLineMarked(l)
						dstBlk.OccupiedLines++
					}
				}
			}
			*slot = newRef
			localBytes += uint64(size)
			if !ptrFree {
				localQueue = append(localQueue, dstAddr)
			}
		}

		scanObj := func(objAddr uintptr) {
			hdr := *(*uint32)(cage.Ptr(objAddr))
			desc := reg.Lookup(types.HeaderTypeID(hdr))
			if desc != nil && !desc.IsArray() && desc.PtrBitmapExt == nil {
				for bm := desc.PtrBitmap; bm != 0; bm &= bm - 1 {
					bit := bits.TrailingZeros64(bm)
					slot := (*types.WasmRef)(cage.Ptr(objAddr + uintptr(bit)*4))
					evacSlot(slot)
				}
			} else {
				s.visitObjectRefSlots(objAddr, evacSlot)
			}
		}

		for {
			end := int(nextIdx.Add(64))
			start := end - 64
			if start >= nRoots {
				break
			}
			if end > nRoots {
				end = nRoots
			}
			for i := start; i < end; i++ {
				scanObj(s.promoQueue[i])
			}
			for head := 0; head < len(localQueue); head++ {
				scanObj(localQueue[head])
			}
			localQueue = localQueue[:0]
		}
		totalPromoted.Add(localBytes)
	})

	s.tenuredLiveBytes += totalPromoted.Load()
}
