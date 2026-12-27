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
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/internal/gc/cage"
	"github.com/wago-org/wago/internal/gc/types"
)

const (
	scanStateIdle     uint32 = 0
	scanStateQueued   uint32 = 1
	scanStateScanning uint32 = 2
	scanStateRescan   uint32 = 3
)

type incomingPair struct {
	chunkIdx uint32
	slotAddr uintptr
}

// workerDeque is a cache-line-padded per-worker work-stealing deque.
// The owning worker pushes/pops at the tail (LIFO, L1/L2 hot); thieves steal
// half the slice from the head (FIFO, oldest/broadest subtrees).
type workerDeque struct {
	mu       sync.Mutex
	count    atomic.Int32 // fast lock-free emptiness check for thieves
	blocks   []*cage.BlockHeader
	los      []*cage.LOSHeader
	incoming []incomingPair
	_        [64]byte // prevent false sharing between sibling workers
}

type parallelMarkState struct {
	s           *Store
	deques      []workerDeque
	pending     atomic.Int64 // total queued + actively scanning items across all deques
	sleeping    atomic.Int32 // exact number of workers parked on wakeCond
	wakePending atomic.Bool  // coalesces concurrent wakeOne() calls
	satbMu      sync.Mutex   // serializes concurrent SATB pops from the SPSC queue
	wakeMu      sync.Mutex
	wakeCond    *sync.Cond
	done        bool
}

func (p *parallelMarkState) wakeOne() {
	if p.sleeping.Load() > 0 && p.wakePending.CompareAndSwap(false, true) {
		p.wakeMu.Lock()
		p.wakePending.Store(false)
		p.wakeCond.Signal()
		p.wakeMu.Unlock()
	}
}

func (p *parallelMarkState) enqueueBlock(workerIdx int, blk *cage.BlockHeader) {
	for {
		st := blk.ScanState.Load()
		switch st {
		case scanStateQueued, scanStateRescan:
			return
		case scanStateIdle:
			if blk.ScanState.CompareAndSwap(scanStateIdle, scanStateQueued) {
				p.pending.Add(1)
				dq := &p.deques[workerIdx]
				dq.mu.Lock()
				dq.blocks = append(dq.blocks, blk)
				dq.count.Store(int32(len(dq.blocks) + len(dq.los)))
				dq.mu.Unlock()
				p.wakeOne()
				return
			}
		case scanStateScanning:
			if blk.ScanState.CompareAndSwap(scanStateScanning, scanStateRescan) {
				return
			}
		}
	}
}

func (p *parallelMarkState) enqueueLOS(workerIdx int, los *cage.LOSHeader) {
	p.pending.Add(1)
	dq := &p.deques[workerIdx]
	dq.mu.Lock()
	dq.los = append(dq.los, los)
	dq.count.Store(int32(len(dq.blocks) + len(dq.los)))
	dq.mu.Unlock()
	p.wakeOne()
}

func (p *parallelMarkState) markRef(workerIdx int, ref types.WasmRef) {
	s := p.s
	if types.IsExternVal(ref) {
		if et := s.externTab.Load(); et != nil {
			et.Mark(ref)
		}
		return
	}
	if !types.IsHeapRef(ref) {
		return
	}
	c := s.Engine.Cage
	addr := c.RefToAddr(ref)
	e := c.LookupAddr(addr) // acquire load
	kind := cage.EntryKind(e)
	if kind == cage.ChunkNursery || kind == cage.ChunkFree {
		return
	}
	if cage.EntryAllocCycle(e) == s.currentCycle {
		// Invariant 8: fresh chunk claimed during this cycle is implicitly live.
		return
	}

	switch kind {
	case cage.ChunkTenured, cage.ChunkTenuredNoPtr:
		blk := c.BlockAt(c.AddrToChunk(addr))
		if blk.StoreID != s.ID {
			return
		}
		off := addr - uintptr(unsafe.Pointer(blk))
		if !blk.SetMarkBitAtomic(off) {
			return
		}
		hdr := *(*uint32)(cage.Ptr(addr))
		desc := s.Engine.Registry.Lookup(types.HeaderTypeID(hdr))
		var length uint32
		if desc.IsArray() {
			length = *(*uint32)(cage.Ptr(addr + types.ArrayLengthOffset))
		}
		size := desc.ObjectSize(length)
		blk.MarkLinesAtomic(off, uintptr(size))

		if kind == cage.ChunkTenuredNoPtr {
			return
		}
		p.enqueueBlock(workerIdx, blk)

	case cage.ChunkLOSHead, cage.ChunkLOSTail:
		los := c.LookupLOSHead(addr)
		if los == nil || los.StoreID != s.ID {
			return
		}
		if !los.MarkState.CompareAndSwap(0, 1) {
			return
		}
		los.Marked = 1
		if los.PointerFree == 0 {
			p.enqueueLOS(workerIdx, los)
		}
	}
}

func (p *parallelMarkState) recordIncoming(slotAddr uintptr, targetRef types.WasmRef, ownerIsCand bool, local *[]incomingPair) {
	if ownerIsCand || !types.IsHeapRef(targetRef) {
		return
	}
	c := p.s.Engine.Cage
	targetAddr := c.RefToAddr(targetRef)
	e := c.LookupAddr(targetAddr)
	if cage.EntryKind(e) != cage.ChunkTenured {
		return
	}
	targetBlk := c.BlockAt(c.AddrToChunk(targetAddr))
	if targetBlk.StoreID != p.s.ID || targetBlk.IsEvacCandidate == 0 {
		return
	}
	*local = append(*local, incomingPair{chunkIdx: targetBlk.ChunkIdx, slotAddr: slotAddr})
}

// markRefInBlock fast-paths null refs and intra-block pointers (which skip
// ChunkMap lookup, BlockAt, and deque/ScanState updates completely).
func (p *parallelMarkState) markRefInBlock(workerIdx int, ref types.WasmRef, curBlk *cage.BlockHeader, curBlkBase uintptr, selfDirty *bool) {
	if ref == 0 {
		return
	}
	if types.IsHeapRef(ref) {
		addr := p.s.Engine.Cage.RefToAddr(ref)
		if addr >= curBlkBase && addr-curBlkBase < cage.ChunkSize {
			off := addr - curBlkBase
			if !curBlk.SetMarkBitAtomic(off) {
				return
			}
			hdr := *(*uint32)(cage.Ptr(addr))
			desc := p.s.Engine.Registry.Lookup(types.HeaderTypeID(hdr))
			var length uint32
			if desc.IsArray() {
				length = *(*uint32)(cage.Ptr(addr + types.ArrayLengthOffset))
			}
			curBlk.MarkLinesAtomic(off, uintptr(desc.ObjectSize(length)))
			*selfDirty = true
			return
		}
	}
	p.markRef(workerIdx, ref)
}

func (p *parallelMarkState) scanBlock(workerIdx int, blk *cage.BlockHeader, local *[]incomingPair) {
	s := p.s
	blkBase := uintptr(unsafe.Pointer(blk))
	ownerIsCand := blk.IsEvacCandidate != 0
	hasEvac := len(s.evacCandidates) > 0

	for {
		var todo [cage.BitmapWords]uint64
		any := s.computeTodoParallel(&todo, blk)
		selfDirty := false
		if any != 0 {
			for base := cage.FirstUsableGran >> 6; base < cage.BitmapWords; base += 4 {
				if (todo[base]|todo[base+1])|(todo[base+2]|todo[base+3]) == 0 {
					continue
				}
				for w := base; w < base+4; w++ {
					bitsWord := todo[w]
					for bitsWord != 0 {
						tz := bits.TrailingZeros64(bitsWord)
						bitsWord &= bitsWord - 1
						gran := (w << 6) + tz
						objAddr := blkBase + uintptr(gran)<<cage.GranuleShift
						hdr := *(*uint32)(cage.Ptr(objAddr))
						if hdr == 0 || types.IsForwarded(hdr) || types.HeaderIsPointerFree(hdr) {
							continue
						}
						desc := s.Engine.Registry.Lookup(types.HeaderTypeID(hdr))
						if desc == nil || desc.IsPointerFree() {
							continue
						}
						if desc.IsArray() {
							length := *(*uint32)(cage.Ptr(objAddr + types.ArrayLengthOffset))
							baseAddr := objAddr + types.ArrayPayloadOffset
							for i := uint32(0); i < length; i++ {
								slotAddr := baseAddr + uintptr(i)*4
								r := *(*types.WasmRef)(cage.Ptr(slotAddr))
								if r == 0 {
									continue
								}
								p.markRefInBlock(workerIdx, r, blk, blkBase, &selfDirty)
								if hasEvac {
									p.recordIncoming(slotAddr, r, ownerIsCand, local)
								}
							}
							continue
						}
						bm := desc.PtrBitmap
						for bm != 0 {
							btz := bits.TrailingZeros64(bm)
							bm &= bm - 1
							slotAddr := objAddr + uintptr(btz)*4
							r := *(*types.WasmRef)(cage.Ptr(slotAddr))
							if r == 0 {
								continue
							}
							p.markRefInBlock(workerIdx, r, blk, blkBase, &selfDirty)
							if hasEvac {
								p.recordIncoming(slotAddr, r, ownerIsCand, local)
							}
						}
						for wi, ext := range desc.PtrBitmapExt {
							baseWord := uintptr(64 + wi*64)
							for ext != 0 {
								btz := bits.TrailingZeros64(ext)
								ext &= ext - 1
								slotAddr := objAddr + (baseWord+uintptr(btz))*4
								r := *(*types.WasmRef)(cage.Ptr(slotAddr))
								if r == 0 {
									continue
								}
								p.markRefInBlock(workerIdx, r, blk, blkBase, &selfDirty)
								if hasEvac {
									p.recordIncoming(slotAddr, r, ownerIsCand, local)
								}
							}
						}
					}
				}
			}
		}

		if selfDirty {
			continue
		}
		// Transition scanning -> idle; if another worker marked new bits while we
		// were scanning (state == rescan), transition rescan -> scanning and loop
		// immediately while blk is hot in L1.
		if blk.ScanState.CompareAndSwap(scanStateScanning, scanStateIdle) {
			return
		}
		// Swap provides acquire+release ordering (SWPALW on arm64) so subsequent
		// plain SIMD/SWAR loads of MarkBits cannot hoist before the state store.
		blk.ScanState.Swap(scanStateScanning)
	}
}

// drainSATBChunk pops at most one queued SATB chunk from s.satbQueue and marks
// its entries into workerIdx's local deque, absorbing mutator writes in-flight.
func (p *parallelMarkState) drainSATBChunk(workerIdx int) bool {
	q := p.s.satbQueue
	if q == nil || q.empty() {
		return false
	}
	p.satbMu.Lock()
	ch := q.pop()
	p.satbMu.Unlock()
	if ch == nil {
		return false
	}
	for i := 0; i < ch.len; i++ {
		p.markRef(workerIdx, ch.buf[i])
	}
	p.satbMu.Lock()
	q.putChunk(ch)
	p.satbMu.Unlock()
	return true
}

func (p *parallelMarkState) popLocal(dq *workerDeque) (*cage.BlockHeader, *cage.LOSHeader) {
	if dq.count.Load() == 0 {
		return nil, nil
	}
	dq.mu.Lock()
	if n := len(dq.blocks); n > 0 {
		blk := dq.blocks[n-1]
		dq.blocks = dq.blocks[:n-1]
		dq.count.Store(int32(len(dq.blocks) + len(dq.los)))
		dq.mu.Unlock()
		return blk, nil
	}
	if n := len(dq.los); n > 0 {
		los := dq.los[n-1]
		dq.los = dq.los[:n-1]
		dq.count.Store(int32(len(dq.blocks) + len(dq.los)))
		dq.mu.Unlock()
		return nil, los
	}
	dq.count.Store(0)
	dq.mu.Unlock()
	return nil, nil
}

// stealHalf steals half of the blocks (or 1 LOS extent) from a sibling worker's
// deque using a lock-free emptiness check and TryLock to eliminate mutex
// contention when scaling to 8-16 workers.
func (p *parallelMarkState) stealHalf(workerIdx int, dq *workerDeque) (*cage.BlockHeader, *cage.LOSHeader) {
	nW := len(p.deques)
	for step := 1; step < nW; step++ {
		vIdx := (workerIdx + step) % nW
		vdq := &p.deques[vIdx]
		if vdq.count.Load() == 0 {
			continue
		}
		if !vdq.mu.TryLock() {
			continue
		}
		if n := len(vdq.blocks); n > 0 {
			steal := (n + 1) / 2
			first := vdq.blocks[0]
			var extra []*cage.BlockHeader
			if steal > 1 {
				extra = make([]*cage.BlockHeader, steal-1)
				copy(extra, vdq.blocks[1:steal])
			}
			rem := copy(vdq.blocks, vdq.blocks[steal:])
			vdq.blocks = vdq.blocks[:rem]
			vdq.count.Store(int32(len(vdq.blocks) + len(vdq.los)))
			vdq.mu.Unlock()
			if len(extra) > 0 {
				dq.mu.Lock()
				dq.blocks = append(dq.blocks, extra...)
				dq.count.Store(int32(len(dq.blocks) + len(dq.los)))
				dq.mu.Unlock()
				p.wakeOne()
			}
			return first, nil
		}
		if n := len(vdq.los); n > 0 {
			los := vdq.los[0]
			rem := copy(vdq.los, vdq.los[1:])
			vdq.los = vdq.los[:rem]
			vdq.count.Store(int32(len(vdq.blocks) + len(vdq.los)))
			vdq.mu.Unlock()
			return nil, los
		}
		vdq.count.Store(0)
		vdq.mu.Unlock()
	}
	return nil, nil
}

func (p *parallelMarkState) worker(workerIdx int) {
	s := p.s
	dq := &p.deques[workerIdx]
	hasEvac := len(s.evacCandidates) > 0
	spins := 0

	for {
		blk, los := p.popLocal(dq)
		if blk == nil && los == nil {
			// Periodically absorb in-flight SATB chunks pushed by the mutator.
			if p.drainSATBChunk(workerIdx) {
				spins = 0
				continue
			}
			blk, los = p.stealHalf(workerIdx, dq)
		}
		if blk == nil && los == nil {
			if p.pending.Load() == 0 {
				p.wakeMu.Lock()
				p.done = true
				p.wakeCond.Broadcast()
				p.wakeMu.Unlock()
				return
			}
			// Adaptive spin before kernel condvar sleep: absorbs short bursty
			// block discovery without pthread_cond_wait / pthread_cond_signal storms.
			if spins < 24 {
				spins++
				if spins == 8 || spins == 16 {
					runtime.Gosched()
				}
				continue
			}
			spins = 0
			p.wakeMu.Lock()
			if p.done || p.pending.Load() == 0 {
				p.done = true
				p.wakeCond.Broadcast()
				p.wakeMu.Unlock()
				return
			}
			p.sleeping.Add(1)
			p.wakeCond.Wait()
			p.sleeping.Add(-1)
			done := p.done
			p.wakeMu.Unlock()
			if done {
				return
			}
			continue
		}
		spins = 0

		if blk != nil {
			// Swap provides acquire+release ordering (SWPALW on arm64) so subsequent
			// plain SIMD/SWAR loads of MarkBits cannot hoist before the state store.
			blk.ScanState.Swap(scanStateScanning)
			p.scanBlock(workerIdx, blk, &dq.incoming)
		} else if los != nil {
			if los.Scanned == 0 {
				los.Scanned = 1
				objAddr := cage.LOSObjectAddr(los)
				s.visitObjectRefSlots(objAddr, func(slot *types.WasmRef) {
					r := *slot
					p.markRef(workerIdx, r)
					if hasEvac {
						p.recordIncoming(uintptr(unsafe.Pointer(slot)), r, false, &dq.incoming)
					}
				})
			}
		}

		if p.pending.Add(-1) == 0 {
			p.wakeMu.Lock()
			p.done = true
			p.wakeCond.Broadcast()
			p.wakeMu.Unlock()
			return
		}
	}
}

// drainMarkWorkConcurrent runs concurrent marking for DREDGE without holding
// Store.mu. When WorkerCount > 1 and the Store has enough pre-existing tenured
// blocks/LOS extents, it fans out work-stealing Green-Tea block-batched marking
// across the persistent Engine helper pool; tiny heaps stay on the zero-overhead
// single-worker path.
func (s *Store) drainMarkWorkConcurrent() {
	maxWorkers := s.Engine.storeParallelBudget()
	if maxWorkers <= 1 || (s.cyclePreTenuredCount < 4 && s.cyclePreLOSCount < 2) {
		s.drainMarkWorkLocked(-1)
		return
	}

	var p *parallelMarkState
	s.Engine.runParallel(maxWorkers, func(totalWorkers int) {
		p = &parallelMarkState{
			s:      s,
			deques: make([]workerDeque, totalWorkers),
		}
		p.wakeCond = sync.NewCond(&p.wakeMu)

		// Transfer any blocks/LOS already queued on the single-threaded FIFO.
		rr := 0
		for s.scanHead != nil {
			blk := s.scanHead
			s.scanHead = blk.ScanNext
			blk.ScanNext = nil
			blk.InScanQueue = 0
			p.enqueueBlock(rr%totalWorkers, blk)
			rr++
		}
		s.scanTail = nil
		for s.losScanHead != nil {
			los := s.losScanHead
			s.losScanHead = los.ScanNext
			los.ScanNext = nil
			los.InScanQueue = 0
			if los.Marked != 0 {
				los.MarkState.Store(1)
			}
			p.enqueueLOS(rr%totalWorkers, los)
			rr++
		}
		s.losScanTail = nil

		// Seed root snapshot and queued SATB chunks round-robin across worker deques
		// so every worker starts with immediate local work before stealing.
		for len(s.rootSnapshot) > 0 {
			n := len(s.rootSnapshot) - 1
			r := s.rootSnapshot[n]
			s.rootSnapshot = s.rootSnapshot[:n]
			p.markRef(rr%totalWorkers, r)
			rr++
		}
		if s.satbQueue != nil {
			for {
				ch := s.satbQueue.pop()
				if ch == nil {
					break
				}
				for i := 0; i < ch.len; i++ {
					p.markRef(rr%totalWorkers, ch.buf[i])
					rr++
				}
				s.satbQueue.putChunk(ch)
			}
		}
		if p.pending.Load() == 0 {
			p.done = true
		}
	}, func(workerIdx, _ int) {
		if p.pending.Load() == 0 {
			return
		}
		p.worker(workerIdx)
	})

	// Merge per-worker incoming slot lists into s.incomingByChunk (single-threaded).
	if p == nil {
		return
	}
	c := s.Engine.Cage
	for w := range p.deques {
		for _, ip := range p.deques[w].incoming {
			targetBlk := c.BlockAt(ip.chunkIdx)
			if targetBlk.IsEvacCandidate == 0 || targetBlk.EvacAbort != 0 {
				continue
			}
			if s.incomingByChunk == nil {
				s.incomingByChunk = make(map[uint32][]uintptr)
			}
			slots := s.incomingByChunk[ip.chunkIdx]
			if len(slots) >= s.cfg.MaxIncomingPerBlock || s.incomingTotal >= s.cfg.MaxIncomingTotal {
				targetBlk.EvacAbort = 1
				delete(s.incomingByChunk, ip.chunkIdx)
				continue
			}
			s.incomingByChunk[ip.chunkIdx] = append(slots, ip.slotAddr)
			s.incomingTotal++
		}
	}
}

// sweepBlocksParallel sweeps pre-existing pointer-bearing and pointer-free
// tenured blocks across the persistent Engine helper pool (Phase 1 of concurrent
// sweep, no Store.mu held). Returns the merged empty-block quarantine list.
func (s *Store) sweepBlocksParallel(ptrPre, noPtrPre []*cage.BlockHeader) []*cage.BlockHeader {
	total := len(ptrPre) + len(noPtrPre)
	maxWorkers := s.Engine.storeParallelBudget()
	if maxWorkers <= 1 || total < 8 {
		var emptyQuarantine []*cage.BlockHeader
		for _, b := range ptrPre {
			empty, partial := s.sweepOneBlock(b)
			if empty {
				emptyQuarantine = append(emptyQuarantine, b)
			} else if partial {
				select {
				case s.reusableFromSweep <- b:
				default:
				}
			}
		}
		for _, b := range noPtrPre {
			empty, partial := s.sweepOneBlock(b)
			if empty {
				emptyQuarantine = append(emptyQuarantine, b)
			} else if partial {
				select {
				case s.reusableFromSweep <- b:
				default:
				}
			}
		}
		return emptyQuarantine
	}

	if maxWorkers > total/4 {
		maxWorkers = total / 4
		if maxWorkers < 2 {
			maxWorkers = 2
		}
	}
	var perWorkerEmpty [][]*cage.BlockHeader
	nPtr := len(ptrPre)
	s.Engine.runParallel(maxWorkers, func(totalWorkers int) {
		perWorkerEmpty = make([][]*cage.BlockHeader, totalWorkers)
	}, func(workerIdx, totalWorkers int) {
		chunk := (total + totalWorkers - 1) / totalWorkers
		lo := workerIdx * chunk
		if lo >= total {
			return
		}
		hi := lo + chunk
		if hi > total {
			hi = total
		}
		var localEmpty []*cage.BlockHeader
		for idx := lo; idx < hi; idx++ {
			var b *cage.BlockHeader
			if idx < nPtr {
				b = ptrPre[idx]
			} else {
				b = noPtrPre[idx-nPtr]
			}
			empty, partial := s.sweepOneBlock(b)
			if empty {
				localEmpty = append(localEmpty, b)
			} else if partial {
				select {
				case s.reusableFromSweep <- b:
				default:
				}
			}
		}
		perWorkerEmpty[workerIdx] = localEmpty
	})

	var merged []*cage.BlockHeader
	for w := range perWorkerEmpty {
		merged = append(merged, perWorkerEmpty[w]...)
	}
	return merged
}

// filterMinorDirtyBlocksParallel scans all tenured block card slices in parallel
// across idle Engine helpers during MinorGC when a Store holds >= 64 tenured
// blocks, returning only blocks with at least one MinorDirty card.
func (s *Store) filterMinorDirtyBlocksParallel() []*cage.BlockHeader {
	blocks := s.tenuredBlocks
	total := len(blocks)
	maxWorkers := s.Engine.storeParallelBudget()
	if maxWorkers <= 1 {
		var dirty []*cage.BlockHeader
		c := s.Engine.Cage
		for _, blk := range blocks {
			if swarHasMinorDirty(c.ChunkCards(blk.ChunkIdx)) {
				dirty = append(dirty, blk)
			}
		}
		return dirty
	}
	if maxWorkers > total/32 {
		maxWorkers = total / 32
		if maxWorkers < 2 {
			maxWorkers = 2
		}
	}
	c := s.Engine.Cage
	var perWorker [][]*cage.BlockHeader
	s.Engine.runParallel(maxWorkers, func(totalWorkers int) {
		perWorker = make([][]*cage.BlockHeader, totalWorkers)
	}, func(workerIdx, totalWorkers int) {
		chunk := (total + totalWorkers - 1) / totalWorkers
		lo := workerIdx * chunk
		if lo >= total {
			return
		}
		hi := lo + chunk
		if hi > total {
			hi = total
		}
		var dirty []*cage.BlockHeader
		for idx := lo; idx < hi; idx++ {
			blk := blocks[idx]
			if swarHasMinorDirty(c.ChunkCards(blk.ChunkIdx)) {
				dirty = append(dirty, blk)
			}
		}
		perWorker[workerIdx] = dirty
	})

	var merged []*cage.BlockHeader
	for w := range perWorker {
		merged = append(merged, perWorker[w]...)
	}
	return merged
}
