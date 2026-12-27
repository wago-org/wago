// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"math/bits"
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/wago-org/wago/internal/gc/cage"
	"github.com/wago-org/wago/internal/gc/types"
)

// CollectMajor forces a complete major GC cycle (used by Instance.CollectGC
// and tests). Works uniformly across STW, SLUICE, and DREDGE.
func (s *Store) CollectMajor() {
	if s.cfg.Mode == ModeBumpOnly {
		return
	}
	if s.cfg.Mode == ModeDredge {
		// Wait for any in-flight worker cycle, then run one synchronously via worker protocol.
		for {
			if s.closed.Load() {
				return
			}
			if s.workerScheduled.CompareAndSwap(false, true) {
				if s.closed.Load() {
					s.workerScheduled.Store(false)
					return
				}
				s.runConcurrentCycle()
				return
			}
			time.Sleep(100 * time.Microsecond)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.CollectMajorLocked()
}

// CollectMajorLocked runs a full synchronous major cycle while the caller
// already holds s.mu (e.g. from a Go host import invoked during native Wasm).
func (s *Store) CollectMajorLocked() {
	if s.cfg.Mode == ModeBumpOnly {
		return
	}
	if s.cfg.Mode == ModeDredge {
		s.ensureNativeMuLocked()
		for s.workerScheduled.Load() {
			prevState := s.state
			s.state = StateParked
			s.mu.Unlock()
			runtime.Gosched()
			s.mu.Lock()
			for s.handshakeActive {
				s.handshakeCond.Wait()
			}
			s.state = prevState
		}
	}
	if !s.cycleActive {
		s.startMajorCycleLocked()
	}
	// Drain any locally buffered SATB entries and all remaining mark work synchronously.
	s.FlushSATBLocal()
	s.drainMarkWorkLocked(-1)
	s.finishMajorCycleLocked()
	s.finishAllSweepLocked()
}

// maybeStartMajorCycle checks whether tenured occupancy crossed majorTrigger
// and kicks off a major cycle according to Store.cfg.Mode. Caller holds s.mu.
func (s *Store) maybeStartMajorCycle(force bool) {
	if s.cfg.Mode == ModeBumpOnly || s.cycleActive {
		return
	}
	if !force && s.tenuredLiveBytes < s.majorTrigger {
		return
	}
	switch s.cfg.Mode {
	case ModeSTW:
		s.startMajorCycleLocked()
		s.drainMarkWorkLocked(-1)
		s.finishMajorCycleLocked()
		s.finishAllSweepLocked()
	case ModeSluice:
		s.startMajorCycleLocked()
	case ModeDredge:
		// Mutator already holds s.mu (or upgrades from lock-free fast path),
		// so start the major cycle right here without a redundant start handshake
		// and hand off only concurrent marking + termination + sweep to the worker.
		s.ensureNativeMuLocked()
		if s.workerScheduled.CompareAndSwap(false, true) {
			s.startMajorCycleLocked()
			s.Engine.enqueueCycleAlreadyScheduled(s)
		}
	}
}

// startMajorCycleLocked executes Section 5.3 (Major Cycle Start).
// Caller holds s.mu (either mutator in STW/SLUICE, or worker inside start handshake).
func (s *Store) startMajorCycleLocked() {
	// 1. Finish any incomplete sweep from the previous cycle (including releasing
	//    quarantined empty blocks).
	s.finishAllSweepLocked()

	// 2. Run Minor GC so the nursery is 100% empty at snapshot time (Invariant 3).
	if !s.isNurseryEmptyLocked() {
		s.minorGC()
	}

	// 3. Select EvacCandidates: pre-existing tenured blocks whose current
	//    OccupiedLines / 240 < threshold, excluding blocks claimed in the
	//    previous cycle (never marked yet), capped at EvacBudgetBytes.
	s.evacCandidates = s.evacCandidates[:0]
	clear(s.incomingByChunk)
	s.incomingTotal = 0
	if !s.cfg.DisableEvacuation && s.currentCycle > 0 {
		var budgetUsed uint64
		c := s.Engine.Cage
		for _, blk := range s.tenuredBlocks {
			blk.IsEvacCandidate = 0
			blk.EvacAbort = 0
			entry := c.LoadChunkEntry(blk.ChunkIdx)
			if cage.EntryAllocCycle(entry) == s.currentCycle {
				// Claimed in previous cycle: never marked yet.
				continue
			}
			occRatio := float64(blk.OccupiedLines) / float64(cage.LinesPerBlock)
			if occRatio < s.cfg.EvacOccupiedLineThreshold && blk.OccupiedLines > 0 {
				estLive := uint64(blk.OccupiedLines) * cage.LineSize
				if budgetUsed+estLive > s.cfg.EvacBudgetBytes {
					continue
				}
				blk.IsEvacCandidate = 1
				s.evacCandidates = append(s.evacCandidates, blk)
				budgetUsed += estLive
			}
		}
	} else {
		for _, blk := range s.tenuredBlocks {
			blk.IsEvacCandidate = 0
			blk.EvacAbort = 0
		}
	}

	// 4. Clear stale LineMarks from pre-cycle hole reuse, freeze hole reuse in
	//    pre-existing blocks, set cycleActive = true (Invariant 5), and increment
	//    currentCycle.
	for _, blk := range s.tenuredBlocks {
		clear(blk.LineMarks[:])
	}
	for _, blk := range s.tenuredNoPtrBlocks {
		clear(blk.LineMarks[:])
	}
	s.holeReuseFrozen = true
	s.holeBlock = nil
	s.holeCursor = 0
	s.holeLimit = 0
	s.holeNoPtrBlock = nil
	s.holeNoPtrCursor = 0
	s.holeNoPtrLimit = 0
	s.freshPromoBlock = nil
	s.freshPromoCursor = 0
	s.freshPromoLimit = 0
	s.freshPromoNoPtrBlock = nil
	s.freshPromoNoPtrCur = 0
	s.freshPromoNoPtrLim = 0
	s.partialBlocks = s.partialBlocks[:0]
	s.partialNoPtrBlocks = s.partialNoPtrBlocks[:0]
	s.discardReusableFromSweep()
	s.cycleActive = true
	s.currentCycle++
	s.cyclePreTenuredCount = len(s.tenuredBlocks)
	s.cyclePreLOSCount = len(s.losList)

	// 5. Snapshot Store.VisitRoots into the off-heap root buffer (marking any
	//    ExternValTable handles found).
	s.rootSnapshot = s.rootSnapshot[:0]
	s.VisitRoots(true, func(slot *types.WasmRef) {
		r := *slot
		if types.IsExternVal(r) {
			if et := s.externTab.Load(); et != nil {
				et.Mark(r)
			}
		} else if types.IsHeapRef(r) {
			s.rootSnapshot = append(s.rootSnapshot, r)
		}
	})

	// Reset scan queues and ensure SATB queue/chunk are initialized before
	// publishing MarkActive = 1 (race-free under concurrent DREDGE worker).
	s.ensureSATBQueue()
	if s.satbLocal == nil {
		s.installFreshSATBChunk()
	}
	s.scanHead = nil
	s.scanTail = nil
	s.losScanHead = nil
	s.losScanTail = nil

	// 6. Set MarkActive = 1 with release semantics.
	atomic.StoreUint32(&s.Ctx.MarkActive, 1)
	s.setBarrierMarkActive(true)
}

// markRef implements Section 5.4 steps 1–3 for a single WasmRef.
// Returns true if a newly unmarked object was marked.
// Invariant 8: never reads header or fields in a Nursery chunk or any chunk
// with AllocCycle == currentCycle.
func (s *Store) markRef(ref types.WasmRef) bool {
	if types.IsExternVal(ref) {
		if et := s.externTab.Load(); et != nil {
			et.Mark(ref)
		}
		return false
	}
	if !types.IsHeapRef(ref) {
		return false
	}
	c := s.Engine.Cage
	addr := c.RefToAddr(ref)
	e := c.LookupAddr(addr) // acquire load
	kind := cage.EntryKind(e)
	if kind == cage.ChunkNursery || kind == cage.ChunkFree {
		return false
	}
	if cage.EntryAllocCycle(e) == s.currentCycle {
		// Invariant 8: fresh chunk claimed during this cycle -> implicitly live,
		// marker NEVER reads its header or fields.
		return false
	}

	switch kind {
	case cage.ChunkTenured, cage.ChunkTenuredNoPtr:
		blk := c.BlockAt(c.AddrToChunk(addr))
		if blk.StoreID != s.ID {
			return false
		}
		off := addr - uintptr(unsafe.Pointer(blk))
		if !blk.SetMarkBit(off) {
			return false
		}
		// Compute object size to mark covered 128 B lines.
		hdr := *(*uint32)(cage.Ptr(addr))
		desc := s.Engine.Registry.Lookup(types.HeaderTypeID(hdr))
		var length uint32
		if desc.IsArray() {
			length = *(*uint32)(cage.Ptr(addr + types.ArrayLengthOffset))
		}
		size := desc.ObjectSize(length)
		blk.MarkLines(off, uintptr(size))

		if kind == cage.ChunkTenuredNoPtr {
			return true
		}
		if blk.InScanQueue == 0 {
			blk.InScanQueue = 1
			blk.ScanNext = nil
			if s.scanTail == nil {
				s.scanHead = blk
				s.scanTail = blk
			} else {
				s.scanTail.ScanNext = blk
				s.scanTail = blk
			}
		}
		return true

	case cage.ChunkLOSHead, cage.ChunkLOSTail:
		los := c.LookupLOSHead(addr)
		if los == nil || los.StoreID != s.ID || los.Marked != 0 {
			return false
		}
		los.Marked = 1
		los.MarkState.Store(1)
		if los.PointerFree == 0 && los.InScanQueue == 0 {
			los.InScanQueue = 1
			los.ScanNext = nil
			if s.losScanTail == nil {
				s.losScanHead = los
				s.losScanTail = los
			} else {
				s.losScanTail.ScanNext = los
				s.losScanTail = los
			}
		}
		return true
	}
	return false
}

// recordIncomingSlot records &slot in target candidate block B if slot lies
// outside candidate chunks and target lies inside a non-aborted candidate block.
func (s *Store) recordIncomingSlot(slotAddr uintptr, targetRef types.WasmRef, ownerIsCandidate bool) {
	if ownerIsCandidate || !types.IsHeapRef(targetRef) {
		return
	}
	c := s.Engine.Cage
	targetAddr := c.RefToAddr(targetRef)
	e := c.LookupAddr(targetAddr)
	if cage.EntryKind(e) != cage.ChunkTenured {
		return
	}
	targetBlk := c.BlockAt(c.AddrToChunk(targetAddr))
	if targetBlk.StoreID != s.ID || targetBlk.IsEvacCandidate == 0 || targetBlk.EvacAbort != 0 {
		return
	}
	if s.incomingByChunk == nil {
		s.incomingByChunk = make(map[uint32][]uintptr)
	}
	slots := s.incomingByChunk[targetBlk.ChunkIdx]
	if len(slots) >= s.cfg.MaxIncomingPerBlock || s.incomingTotal >= s.cfg.MaxIncomingTotal {
		targetBlk.EvacAbort = 1
		delete(s.incomingByChunk, targetBlk.ChunkIdx)
		return
	}
	s.incomingByChunk[targetBlk.ChunkIdx] = append(slots, slotAddr)
	s.incomingTotal++
}

// drainMarkWorkLocked drains rootSnapshot, SATB chunks, and Green-Tea block/LOS
// queues up to budgetBytes (or unbounded if budgetBytes < 0). Returns the
// number of bytes scanned and whether any newly unmarked refs were marked.
func (s *Store) drainMarkWorkLocked(budgetBytes int64) (scannedBytes int64, markedAny bool) {
	// 1. Drain root snapshot first.
	for len(s.rootSnapshot) > 0 {
		n := len(s.rootSnapshot) - 1
		r := s.rootSnapshot[n]
		s.rootSnapshot = s.rootSnapshot[:n]
		if s.markRef(r) {
			markedAny = true
		}
	}

	for {
		// 2. Drain queued SATB chunks.
		if s.satbQueue != nil {
			for {
				ch := s.satbQueue.pop()
				if ch == nil {
					break
				}
				for i := 0; i < ch.len; i++ {
					if s.markRef(ch.buf[i]) {
						markedAny = true
					}
				}
				s.satbQueue.putChunk(ch)
			}
		}

		// 3. Pop one dirty block from Green-Tea FIFO and batch-scan it.
		if s.scanHead != nil {
			blk := s.scanHead
			s.scanHead = blk.ScanNext
			if s.scanHead == nil {
				s.scanTail = nil
			}
			blk.ScanNext = nil
			blk.InScanQueue = 0

			bytesDone, m := s.scanBlockGreenTea(blk)
			scannedBytes += bytesDone
			if m {
				markedAny = true
			}
			if budgetBytes >= 0 && scannedBytes >= budgetBytes {
				return scannedBytes, markedAny
			}
			continue
		}

		// 4. Pop one dirty LOS object and scan it.
		if s.losScanHead != nil {
			los := s.losScanHead
			s.losScanHead = los.ScanNext
			if s.losScanHead == nil {
				s.losScanTail = nil
			}
			los.ScanNext = nil
			los.InScanQueue = 0

			if los.Scanned == 0 {
				los.Scanned = 1
				objAddr := cage.LOSObjectAddr(los)
				s.visitObjectRefSlots(objAddr, func(slot *types.WasmRef) {
					r := *slot
					if s.markRef(r) {
						markedAny = true
					}
					s.recordIncomingSlot(uintptr(unsafe.Pointer(slot)), r, false)
				})
				scannedBytes += int64(los.ObjectBytes)
			}
			if budgetBytes >= 0 && scannedBytes >= budgetBytes {
				return scannedBytes, markedAny
			}
			continue
		}

		// All queues empty!
		break
	}
	return scannedBytes, markedAny
}

// epochPaceWork executes Section 5.4 SLUICE pacing: each allocated byte performs
// pacingRatio bytes of mark work on the mutator thread. When both SATB and
// grey worklists empty, enters Final Pause immediately.
func (s *Store) epochPaceWork(allocBytes uint32) {
	if s.Ctx.MarkActive == 0 {
		return
	}
	// First sweep a slice if an incremental sweep is pending.
	if s.sweepPending {
		s.sweepStepLocked(4)
	}
	budget := int64(float64(allocBytes) * s.cfg.PacingRatio)
	if budget < 256 {
		budget = 256
	}
	s.FlushSATBLocal()
	s.drainMarkWorkLocked(budget)
	if len(s.rootSnapshot) == 0 && s.scanHead == nil && s.losScanHead == nil && (s.satbQueue == nil || s.satbQueue.empty()) {
		// Flush once more to ensure local SATB buffer is empty.
		if !s.FlushSATBLocal() {
			s.finishMajorCycleLocked()
		}
	}
}

// runConcurrentCycle is executed by an Engine worker goroutine for an DREDGE
// Store (Sections 5.3–5.6).
func (s *Store) runConcurrentCycle() {
	defer s.workerScheduled.Store(false)
	if s.closed.Load() {
		return
	}
	s.Engine.activeCycles.Add(1)
	defer s.Engine.activeCycles.Add(-1)

	// 1. Start handshake (Section 5.3): runs under unified Store lock if not
	// already started inline by the mutator at the end of minorGC.
	if atomic.LoadUint32(&s.Ctx.MarkActive) == 0 {
		s.runHandshake(func() {
			if !s.cycleActive {
				s.startMajorCycleLocked()
			}
		})
	}

	// 2. Concurrent marking + bounded K-round termination (Section 5.4, Invariant 4).
	rounds := 0
	for {
		// Drain concurrently WITHOUT holding Store.mu (fanned out across WorkerCount
		// goroutines when the Store has enough pre-existing tenured work).
		s.drainMarkWorkConcurrent()

		// Request finish handshake with MarkActive STILL 1 (Invariant 4).
		finished := false
		s.runHandshake(func() {
			s.FlushSATBLocal()
			// Check if flushing SATB introduced any new unmarked refs.
			if rounds >= s.cfg.MaxTerminateRounds {
				// Bounded K-round fallback: finish remaining drain inside safepoint.
				s.drainMarkWorkLocked(-1)
				finished = true
			} else {
				_, markedNew := s.drainMarkWorkLocked(4096)
				if !markedNew && len(s.rootSnapshot) == 0 && s.scanHead == nil && s.losScanHead == nil && (s.satbQueue == nil || s.satbQueue.empty()) {
					finished = true
				}
			}
			if finished {
				s.Stats.TerminateRoundsLast = rounds
				// Enter Final Pause inside the exact same termination safepoint!
				s.finishMajorCycleLocked()
			}
		})
		if finished {
			break
		}
		rounds++
	}

	// 3. Concurrent sweep with empty-block quarantine (Section 5.6).
	s.runConcurrentSweep()
}

// finishMajorCycleLocked sets MarkActive = 0 (keeping cycleActive = true,
// Invariant 5) and executes Final Pause (Section 5.5) inside the termination
// safepoint. Caller holds s.mu.
func (s *Store) finishMajorCycleLocked() {
	// MarkActive = 0, but cycleActive remains true until Final Pause finishes!
	atomic.StoreUint32(&s.Ctx.MarkActive, 0)
	s.setBarrierMarkActive(false)
	s.verifyBeforeFinalPause()

	// Step 1: Minor GC FIRST while cycleActive == true, so all promotions go
	// into fresh AllocCycle == currentCycle chunks and any promoted field
	// targeting an EvacCandidate sets CycleDirty + CycleTouched.
	s.minorGC()

	// Step 2: Budget check — count surviving IncomingSlots + CycleDirty cards
	// in CycleTouched blocks/extents. Separate aborted candidates so they are
	// never reclaimed and their outgoing refs to moved blocks are still patched.
	var activeCandidates []*cage.BlockHeader
	var abortedCandidates []*cage.BlockHeader
	work := 0
	for _, blk := range s.evacCandidates {
		if blk.IsEvacCandidate == 0 {
			continue
		}
		if blk.EvacAbort != 0 {
			abortedCandidates = append(abortedCandidates, blk)
			s.Stats.EvacAborts++
			continue
		}
		activeCandidates = append(activeCandidates, blk)
		work += len(s.incomingByChunk[blk.ChunkIdx])
	}
	c := s.Engine.Cage
	if len(activeCandidates) > 0 {
		for _, blk := range s.tenuredBlocks {
			if blk.CycleTouched == 0 {
				continue
			}
			work += swarCountCycleDirty(c.ChunkCards(blk.ChunkIdx))
		}
		for _, los := range s.losList {
			if los.CycleTouched == 0 || los.PointerFree != 0 {
				continue
			}
			work += swarCountCycleDirty(c.ExtentCards(los.ChunkIdx, los.NumChunks))
		}
	}

	if len(activeCandidates) > 0 && work <= s.cfg.MaxEvacWork {
		// Clear candidate flags on aborted blocks before evacuation so Step 6
		// never reclaims them and Step 5c/5d can patch their outgoing pointers.
		for _, blk := range abortedCandidates {
			blk.IsEvacCandidate = 0
			blk.EvacAbort = 0
			delete(s.incomingByChunk, blk.ChunkIdx)
		}
		s.evacuateCandidatesLocked(activeCandidates, abortedCandidates)
	} else {
		if len(activeCandidates) > 0 {
			s.Stats.EvacAborts++
		}
		for _, blk := range s.evacCandidates {
			blk.IsEvacCandidate = 0
			blk.EvacAbort = 0
		}
		clear(s.incomingByChunk)
	}
	s.evacCandidates = s.evacCandidates[:0]

	// Step 6: Clear CycleDirty and CycleTouched across all tenured blocks & LOS,
	// sweep ExternValTable, set cycleActive = false, unfreeze hole reuse.
	for _, blk := range s.tenuredBlocks {
		if blk.CycleTouched != 0 {
			swarClearCycleDirty(c.ChunkCards(blk.ChunkIdx))
			blk.CycleTouched = 0
		}
	}
	for _, los := range s.losList {
		if los.CycleTouched != 0 {
			swarClearCycleDirty(c.ExtentCards(los.ChunkIdx, los.NumChunks))
			los.CycleTouched = 0
		}
	}

	if et := s.externTab.Load(); et != nil {
		freedExterns := et.Sweep()
		s.Stats.ExternHandlesSwept += uint64(freedExterns)
	}

	s.cycleActive = false
	s.holeReuseFrozen = false
	for _, sl := range s.quarantineSlabs {
		c.FreeNurserySlab(sl.chunk, sl.chunks)
	}
	s.quarantineSlabs = s.quarantineSlabs[:0]
	s.sweepIdx = 0
	s.sweepPtrEnd = len(s.tenuredBlocks)
	s.sweepNoPtrEnd = len(s.tenuredNoPtrBlocks)
	s.sweepPending = true
	s.Stats.MajorCycles++

	// Update pacing trigger for next major cycle.
	s.recomputeTenuredLiveEstimateLocked(false)
	nextTrigger := uint64(float64(s.tenuredLiveBytes) * s.cfg.MajorGrowthFactor)
	if nextTrigger < s.cfg.MajorTriggerBytes {
		nextTrigger = s.cfg.MajorTriggerBytes
	}
	s.majorTrigger = nextTrigger

	s.verifyIfEnabled("after Final Pause")
}

// evacuateCandidatesLocked executes Section 5.5 steps 3–5 inside Final Pause.
func (s *Store) evacuateCandidatesLocked(candidates, abortedCandidates []*cage.BlockHeader) {
	c := s.Engine.Cage
	var newCopies []uintptr
	var dstBlk *cage.BlockHeader
	var dstCur, dstLim uintptr

	allocEvacDst := func(size uint32) uintptr {
		size = types.Align8(size)
		if dstCur+uintptr(size) <= dstLim {
			a := dstCur
			dstCur += uintptr(size)
			return a
		}
		blk, err := s.allocBlockFromWarmOrCage(s.currentCycle, cage.ChunkTenured)
		if err != nil {
			panic(err)
		}
		s.tenuredBlocks = append(s.tenuredBlocks, blk)
		dstBlk = blk
		start := cage.BlockPayloadStart(blk)
		dstCur = start + uintptr(size)
		dstLim = cage.BlockEnd(blk)
		return start
	}

	// Step 3: Copy every marked object out of remaining EvacCandidates into
	// fresh dense blocks stamped AllocCycle = currentCycle, setting AllocBits
	// and writing newRef | 1 forwarding headers in the old copies.
	for _, cand := range candidates {
		candBase := uintptr(unsafe.Pointer(cand))
		for w := cage.FirstUsableGran >> 6; w < cage.BitmapWords; w++ {
			mb := cand.MarkBits[w]
			for mb != 0 {
				tz := bits.TrailingZeros64(mb)
				mb &= mb - 1
				gran := (w << 6) + tz
				oldAddr := candBase + uintptr(gran)<<cage.GranuleShift
				hdr := *(*uint32)(cage.Ptr(oldAddr))
				desc := s.Engine.Registry.Lookup(types.HeaderTypeID(hdr))
				var length uint32
				if desc.IsArray() {
					length = *(*uint32)(cage.Ptr(oldAddr + types.ArrayLengthOffset))
				}
				size := desc.ObjectSize(length)

				newAddr := allocEvacDst(size)
				copy(
					unsafe.Slice((*byte)(cage.Ptr(newAddr)), size),
					unsafe.Slice((*byte)(cage.Ptr(oldAddr)), size),
				)
				dstOff := newAddr - uintptr(unsafe.Pointer(dstBlk))
				dstBlk.SetAllocBit(dstOff)
				newRef := c.AddrToRef(newAddr)
				*(*uint32)(cage.Ptr(oldAddr)) = types.MakeForwardedHeader(newRef)
				newCopies = append(newCopies, newAddr)
				s.Stats.EvacuatedObjects++
			}
		}
	}

	forwardIfNeeded := func(slot *types.WasmRef) {
		r := *slot
		if !types.IsHeapRef(r) {
			return
		}
		addr := c.RefToAddr(r)
		hdr := *(*uint32)(cage.Ptr(addr))
		if types.IsForwarded(hdr) {
			*slot = types.ForwardedRef(hdr)
		}
	}

	// Step 4: Cheney scan new copies linearly, forwarding candidate-to-candidate pointers.
	for _, objAddr := range newCopies {
		s.visitObjectRefSlots(objAddr, forwardIfNeeded)
	}

	// Helper to skip any slot whose address lies inside an EvacCandidate chunk.
	isInsideCandidate := func(slotAddr uintptr) bool {
		if slotAddr < c.Base() || slotAddr >= c.Base()+cage.HeapEndOffset {
			return false
		}
		e := c.LookupAddr(slotAddr)
		if cage.EntryKind(e) != cage.ChunkTenured {
			return false
		}
		return c.BlockAt(c.AddrToChunk(slotAddr)).IsEvacCandidate != 0
	}

	// Step 5a: Patch canonical roots (including pretenured tables & passive segments).
	s.VisitRoots(true, forwardIfNeeded)

	// Step 5b: Patch non-aborted IncomingSlots entries.
	for _, cand := range candidates {
		for _, slotAddr := range s.incomingByChunk[cand.ChunkIdx] {
			if isInsideCandidate(slotAddr) {
				continue
			}
			forwardIfNeeded((*types.WasmRef)(cage.Ptr(slotAddr)))
		}
		delete(s.incomingByChunk, cand.ChunkIdx)
	}

	// Step 5c: Patch every slot on a CycleDirty card in CycleTouched blocks & LOS extents (64-bit SWAR).
	for _, blk := range s.tenuredBlocks {
		if blk.CycleTouched == 0 || blk.IsEvacCandidate != 0 {
			continue
		}
		cards := c.ChunkCards(blk.ChunkIdx)
		blkBase := uintptr(unsafe.Pointer(blk))
		swarVisitCycleDirtyCards(cards, func(ci int) {
			cardStart := blkBase + uintptr(ci)<<cage.CardShift
			cardEnd := cardStart + cage.CardSize
			if cardEnd <= blkBase+cage.BlockHeaderSize {
				return
			}
			if cardStart < blkBase+cage.BlockHeaderSize {
				cardStart = blkBase + cage.BlockHeaderSize
			}
			s.scanBlockCard(blk, cardStart, cardEnd, forwardIfNeeded)
		})
	}
	for _, los := range s.losList {
		if los.CycleTouched == 0 || los.PointerFree != 0 {
			continue
		}
		cards := c.ExtentCards(los.ChunkIdx, los.NumChunks)
		extBase := uintptr(unsafe.Pointer(los))
		swarVisitCycleDirtyCards(cards, func(ci int) {
			cardStart := extBase + uintptr(ci)<<cage.CardShift
			cardEnd := cardStart + cage.CardSize
			s.scanLOSCard(los, cardStart, cardEnd, forwardIfNeeded)
		})
	}

	// Step 5d: Patch outgoing pointers from aborted candidate blocks (whose
	// outgoing edges to moved candidates were skipped by recordIncoming).
	for _, blk := range abortedCandidates {
		blkBase := uintptr(unsafe.Pointer(blk))
		for w := 0; w < cage.BitmapWords; w++ {
			bitsWord := blk.MarkBits[w]
			for bitsWord != 0 {
				b := bits.TrailingZeros64(bitsWord)
				bitsWord &^= uint64(1) << uint(b)
				granule := w*64 + b
				objAddr := blkBase + uintptr(granule)*cage.GranuleSize
				s.visitObjectRefSlots(objAddr, forwardIfNeeded)
			}
		}
	}

	// Step 6 (evacuated block removal): remove evacuated candidates from
	// tenuredBlocks and quarantine them until Sweep finishes clearing dead
	// AllocBits across every pre-existing block (Invariant 10).
	kept := s.tenuredBlocks[:0]
	for _, blk := range s.tenuredBlocks {
		if blk.IsEvacCandidate != 0 {
			blk.IsEvacCandidate = 0
			s.quarantineEvac = append(s.quarantineEvac, blk)
			s.Stats.EvacuatedBlocks++
		} else {
			kept = append(kept, blk)
		}
	}
	s.tenuredBlocks = kept
}

// --- Sweep & Empty-Block Quarantine (Section 5.6, Invariant 10) ---

func (s *Store) sweepOneBlock(blk *cage.BlockHeader) (isEmpty bool, isPartial bool) {
	c := s.Engine.Cage
	e := c.LoadChunkEntry(blk.ChunkIdx)
	if cage.EntryAllocCycle(e) == s.currentCycle {
		// Invariant 10: fresh chunks claimed during currentCycle are 100% live
		// and skipped by sweep (will be marked next cycle).
		return false, false
	}

	// 1. Clear dead object starts atomically (4×-unrolled 64-bit SWAR): AllocBits[w] &= MarkBits[w].
	for w := 0; w < cage.BitmapWords; w += 4 {
		blk.AndAllocBitsWord(w, blk.MarkBits[w])
		blk.AndAllocBitsWord(w+1, blk.MarkBits[w+1])
		blk.AndAllocBitsWord(w+2, blk.MarkBits[w+2])
		blk.AndAllocBitsWord(w+3, blk.MarkBits[w+3])
	}

	// 2. Count marked 128 B lines -> OccupiedLines (4 × uint64 popcount).
	occ := uint16(bits.OnesCount64(blk.LineMarks[0]) +
		bits.OnesCount64(blk.LineMarks[1]) +
		bits.OnesCount64(blk.LineMarks[2]) +
		bits.OnesCount64(blk.LineMarks[3]))
	blk.OccupiedLines = occ

	// 3. Clear MarkBits, ScannedBits, LineMarks, and InScanQueue.
	// Note: keep LineMarks on partial blocks so findHoleInPartialBlocks knows
	// which 128 B lines are occupied vs free holes! Only clear MarkBits,
	// ScannedBits, InScanQueue.
	clear(blk.MarkBits[:])
	clear(blk.ScannedBits[:])
	blk.InScanQueue = 0
	blk.ScanState.Store(0)
	blk.SweptCycle = s.currentCycle

	if occ == 0 {
		clear(blk.LineMarks[:])
		return true, false
	}
	return false, occ < cage.LinesPerBlock
}

// sweepStepLocked sweeps up to maxBlocks pre-existing blocks (used by SLUICE
// incremental sweep). Only releases quarantined empty blocks once ALL blocks
// have finished AllocBits &= MarkBits (Invariant 10).
func (s *Store) sweepStepLocked(maxBlocks int) {
	if !s.sweepPending {
		return
	}
	totalPtr := s.sweepPtrEnd
	if totalPtr > len(s.tenuredBlocks) {
		totalPtr = len(s.tenuredBlocks)
	}
	totalNoPtr := s.sweepNoPtrEnd
	if totalNoPtr > len(s.tenuredNoPtrBlocks) {
		totalNoPtr = len(s.tenuredNoPtrBlocks)
	}
	totalAll := totalPtr + totalNoPtr
	swept := 0
	for s.sweepIdx < totalAll && (maxBlocks < 0 || swept < maxBlocks) {
		var blk *cage.BlockHeader
		isNoPtr := s.sweepIdx >= totalPtr
		if !isNoPtr {
			blk = s.tenuredBlocks[s.sweepIdx]
		} else {
			blk = s.tenuredNoPtrBlocks[s.sweepIdx-totalPtr]
		}
		s.sweepIdx++
		swept++

		empty, partial := s.sweepOneBlock(blk)
		if empty {
			s.quarantineEmpty = append(s.quarantineEmpty, blk)
		} else if partial {
			if isNoPtr {
				s.partialNoPtrBlocks = append(s.partialNoPtrBlocks, blk)
			} else {
				s.partialBlocks = append(s.partialBlocks, blk)
			}
		}
	}
	if s.sweepIdx >= totalAll {
		s.releaseQuarantineAndSweepLOSLocked()
		s.sweepPending = false
		s.verifyIfEnabled("after sweep")
	}
}

func (s *Store) finishAllSweepLocked() {
	if !s.sweepPending {
		return
	}
	s.sweepStepLocked(-1)
}

// runConcurrentSweep executes Section 5.6 on the DREDGE worker goroutine:
// snapshots the pre-existing block lists under lock, sweeps AllocBits &= MarkBits
// across every pre-existing block concurrently, pushes partial blocks to the
// mutator over s.reusableFromSweep, and releases quarantined empty blocks &
// dead LOS extents only after EVERY pre-existing block has finished (Invariant 10).
func (s *Store) runConcurrentSweep() {
	s.mu.Lock()
	if !s.sweepPending {
		s.mu.Unlock()
		return
	}
	// Snapshot pre-existing blocks (AllocCycle < currentCycle).
	c := s.Engine.Cage
	curCycle := s.currentCycle
	var ptrPre []*cage.BlockHeader
	for _, b := range s.tenuredBlocks {
		if cage.EntryAllocCycle(c.LoadChunkEntry(b.ChunkIdx)) < curCycle {
			ptrPre = append(ptrPre, b)
		}
	}
	var noPtrPre []*cage.BlockHeader
	for _, b := range s.tenuredNoPtrBlocks {
		if cage.EntryAllocCycle(c.LoadChunkEntry(b.ChunkIdx)) < curCycle {
			noPtrPre = append(noPtrPre, b)
		}
	}
	s.mu.Unlock()

	// Phase 1 (concurrent, no Store.mu): clear AllocBits &= MarkBits on ALL
	// pre-existing blocks (parallelized across WorkerCount goroutines for large
	// heaps) and collect empty quarantine list.
	emptyQuarantine := s.sweepBlocksParallel(ptrPre, noPtrPre)

	// Phase 2 (under Store.mu): now that EVERY pre-existing block has finished
	// AllocBits &= MarkBits, remove quarantined empty blocks from tenured lists,
	// return them to the warm pool, and free unmarked pre-existing LOS extents.
	s.mu.Lock()
	s.quarantineEmpty = append(s.quarantineEmpty, emptyQuarantine...)
	s.releaseQuarantineAndSweepLOSLocked()
	s.sweepPending = false
	s.verifyIfEnabled("after concurrent sweep")
	s.mu.Unlock()
}

func (s *Store) discardReusableFromSweep() {
	if s.reusableFromSweep == nil {
		return
	}
	for {
		select {
		case <-s.reusableFromSweep:
		default:
			return
		}
	}
}

func (s *Store) drainReusableFromSweep() {
	if s.reusableFromSweep == nil {
		return
	}
	for {
		select {
		case blk := <-s.reusableFromSweep:
			if blk == nil || blk.Quarantined != 0 {
				continue
			}
			if blk.Kind == cage.ChunkTenuredNoPtr {
				s.partialNoPtrBlocks = append(s.partialNoPtrBlocks, blk)
			} else if blk.Kind == cage.ChunkTenured {
				s.partialBlocks = append(s.partialBlocks, blk)
			}
		default:
			return
		}
	}
}

func (s *Store) releaseQuarantineAndSweepLOSLocked() {
	if len(s.quarantineEmpty) > 0 {
		for _, b := range s.quarantineEmpty {
			b.Quarantined = 1
		}
		nowNano := time.Now().UnixNano()
		keptPtr := s.tenuredBlocks[:0]
		for _, b := range s.tenuredBlocks {
			if b.Quarantined != 0 {
				b.Quarantined = 0
				s.returnBlockToWarmPool(b, nowNano)
			} else {
				keptPtr = append(keptPtr, b)
			}
		}
		s.tenuredBlocks = keptPtr

		keptNoPtr := s.tenuredNoPtrBlocks[:0]
		for _, b := range s.tenuredNoPtrBlocks {
			if b.Quarantined != 0 {
				b.Quarantined = 0
				s.returnBlockToWarmPool(b, nowNano)
			} else {
				keptNoPtr = append(keptNoPtr, b)
			}
		}
		s.tenuredNoPtrBlocks = keptNoPtr
		s.quarantineEmpty = s.quarantineEmpty[:0]
	}
	if len(s.quarantineEvac) > 0 {
		nowNano := time.Now().UnixNano()
		for _, b := range s.quarantineEvac {
			s.returnBlockToWarmPool(b, nowNano)
		}
		s.quarantineEvac = s.quarantineEvac[:0]
	}

	// Sweep pre-existing LOS extents (skip AllocCycle == currentCycle, Invariant 10).
	c := s.Engine.Cage
	keptLOS := s.losList[:0]
	for _, los := range s.losList {
		if los.AllocCycle == s.currentCycle {
			los.Marked = 0
			los.MarkState.Store(0)
			los.Scanned = 0
			los.InScanQueue = 0
			keptLOS = append(keptLOS, los)
			continue
		}
		if los.Marked != 0 {
			los.Marked = 0
			los.MarkState.Store(0)
			los.Scanned = 0
			los.InScanQueue = 0
			keptLOS = append(keptLOS, los)
		} else {
			c.FreeLOS(los)
		}
	}
	s.losList = keptLOS
	s.recomputeTenuredLiveEstimateLocked(true)
}

func (s *Store) recomputeTenuredLiveEstimateLocked(swept bool) {
	var total uint64
	c := s.Engine.Cage
	markedLines := func(b *cage.BlockHeader) uint64 {
		return uint64(bits.OnesCount64(b.LineMarks[0]) +
			bits.OnesCount64(b.LineMarks[1]) +
			bits.OnesCount64(b.LineMarks[2]) +
			bits.OnesCount64(b.LineMarks[3]))
	}
	blockLiveBytes := func(b *cage.BlockHeader) uint64 {
		if cage.EntryAllocCycle(c.LoadChunkEntry(b.ChunkIdx)) == s.currentCycle {
			return cage.UsableBlockSize
		}
		if swept {
			return uint64(b.OccupiedLines) * cage.LineSize
		}
		return markedLines(b) * cage.LineSize
	}
	for _, b := range s.tenuredBlocks {
		total += blockLiveBytes(b)
	}
	for _, b := range s.tenuredNoPtrBlocks {
		total += blockLiveBytes(b)
	}
	for _, l := range s.losList {
		if swept || l.Marked != 0 || cage.EntryAllocCycle(c.LoadChunkEntry(l.ChunkIdx)) == s.currentCycle {
			total += uint64(l.ObjectBytes)
		}
	}
	s.tenuredLiveBytes = total
	s.Stats.TenuredLiveBytes = total
}
