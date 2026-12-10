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

type parallelMarkState struct {
	s      *Store
	mu     sync.Mutex
	cond   *sync.Cond
	blocks []*cage.BlockHeader
	los    []*cage.LOSHeader
	active int
	done   bool
}

func (p *parallelMarkState) enqueueBlock(blk *cage.BlockHeader) {
	for {
		st := blk.ScanState.Load()
		switch st {
		case scanStateQueued, scanStateRescan:
			return
		case scanStateIdle:
			if blk.ScanState.CompareAndSwap(scanStateIdle, scanStateQueued) {
				p.mu.Lock()
				p.blocks = append(p.blocks, blk)
				p.cond.Signal()
				p.mu.Unlock()
				return
			}
		case scanStateScanning:
			if blk.ScanState.CompareAndSwap(scanStateScanning, scanStateRescan) {
				return
			}
		}
	}
}

func (p *parallelMarkState) enqueueLOS(los *cage.LOSHeader) {
	p.mu.Lock()
	p.los = append(p.los, los)
	p.cond.Signal()
	p.mu.Unlock()
}

func (p *parallelMarkState) markRef(ref types.WasmRef) {
	s := p.s
	if types.IsExternVal(ref) {
		if s.externTab != nil {
			s.externTab.Mark(ref)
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
		off := addr - uintptr(unsafe.Pointer(blk))
		if !blk.SetMarkBitAtomic(off) {
			return
		}
		hdr := *(*uint32)(unsafe.Pointer(addr))
		desc := s.Engine.Registry.Lookup(types.HeaderTypeID(hdr))
		var length uint32
		if desc.IsArray() {
			length = *(*uint32)(unsafe.Pointer(addr + types.ArrayLengthOffset))
		}
		size := desc.ObjectSize(length)
		blk.MarkLinesAtomic(off, uintptr(size))

		if kind == cage.ChunkTenuredNoPtr {
			return
		}
		p.enqueueBlock(blk)

	case cage.ChunkLOSHead, cage.ChunkLOSTail:
		los := c.LookupLOSHead(addr)
		if los == nil {
			return
		}
		if !los.MarkState.CompareAndSwap(0, 1) {
			return
		}
		los.Marked = 1
		if los.PointerFree == 0 {
			p.enqueueLOS(los)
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
	if targetBlk.IsEvacCandidate == 0 {
		return
	}
	*local = append(*local, incomingPair{chunkIdx: targetBlk.ChunkIdx, slotAddr: slotAddr})
}

func (p *parallelMarkState) scanBlock(blk *cage.BlockHeader, local *[]incomingPair) {
	s := p.s
	blkBase := uintptr(unsafe.Pointer(blk))
	ownerIsCand := blk.IsEvacCandidate != 0
	hasEvac := len(s.evacCandidates) > 0

	for {
		var todo [cage.BitmapWords]uint64
		var any uint64
		for w := cage.FirstUsableGran >> 6; w < cage.BitmapWords; w++ {
			m := atomic.LoadUint64(&blk.MarkBits[w])
			sc := blk.ScannedBits[w]
			t := m &^ sc
			todo[w] = t
			blk.ScannedBits[w] = sc | t
			any |= t
		}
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
						hdr := *(*uint32)(unsafe.Pointer(objAddr))
						if hdr == 0 || types.IsForwarded(hdr) || types.HeaderIsPointerFree(hdr) {
							continue
						}
						desc := s.Engine.Registry.Lookup(types.HeaderTypeID(hdr))
						if desc == nil || desc.IsPointerFree() {
							continue
						}
						if desc.IsArray() {
							length := *(*uint32)(unsafe.Pointer(objAddr + types.ArrayLengthOffset))
							baseAddr := objAddr + types.ArrayPayloadOffset
							for i := uint32(0); i < length; i++ {
								slotAddr := baseAddr + uintptr(i)*4
								r := *(*types.WasmRef)(unsafe.Pointer(slotAddr))
								p.markRef(r)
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
							r := *(*types.WasmRef)(unsafe.Pointer(slotAddr))
							p.markRef(r)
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
								r := *(*types.WasmRef)(unsafe.Pointer(slotAddr))
								p.markRef(r)
								if hasEvac {
									p.recordIncoming(slotAddr, r, ownerIsCand, local)
								}
							}
						}
					}
				}
			}
		}

		// Transition scanning -> idle; if another worker marked new bits while we
		// were scanning (state == rescan), transition rescan -> scanning and loop
		// immediately while blk is hot in L1.
		if blk.ScanState.CompareAndSwap(scanStateScanning, scanStateIdle) {
			return
		}
		blk.ScanState.Store(scanStateScanning)
	}
}

func (p *parallelMarkState) worker(local *[]incomingPair) {
	s := p.s
	hasEvac := len(s.evacCandidates) > 0
	for {
		p.mu.Lock()
		for len(p.blocks) == 0 && len(p.los) == 0 && !p.done {
			if p.active == 0 {
				p.done = true
				p.cond.Broadcast()
				p.mu.Unlock()
				return
			}
			p.cond.Wait()
		}
		if p.done {
			p.mu.Unlock()
			return
		}
		var blk *cage.BlockHeader
		var los *cage.LOSHeader
		if len(p.blocks) > 0 {
			n := len(p.blocks) - 1
			blk = p.blocks[n]
			p.blocks = p.blocks[:n]
		} else {
			n := len(p.los) - 1
			los = p.los[n]
			p.los = p.los[:n]
		}
		p.active++
		p.mu.Unlock()

		if blk != nil {
			blk.ScanState.Store(scanStateScanning)
			p.scanBlock(blk, local)
		} else if los != nil {
			if los.Scanned == 0 {
				los.Scanned = 1
				objAddr := cage.LOSObjectAddr(los)
				s.visitObjectRefSlots(objAddr, func(slot *types.WasmRef) {
					r := *slot
					p.markRef(r)
					if hasEvac {
						p.recordIncoming(uintptr(unsafe.Pointer(slot)), r, false, local)
					}
				})
			}
		}

		p.mu.Lock()
		p.active--
		if p.active == 0 && len(p.blocks) == 0 && len(p.los) == 0 {
			p.done = true
			p.cond.Broadcast()
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()
	}
}

// drainMarkWorkConcurrent runs concurrent marking for DREDGE without holding
// Store.mu. When WorkerCount > 1 and the Store has enough pre-existing tenured
// blocks/LOS extents, it fans out Green-Tea block-batched marking across up to
// WorkerCount goroutines; small heaps stay on the zero-overhead single-worker
// path.
func (s *Store) drainMarkWorkConcurrent() {
	workers := s.Engine.Config.WorkerCount
	if workers <= 1 || (s.cyclePreTenuredCount < 8 && s.cyclePreLOSCount < 4) {
		s.drainMarkWorkLocked(-1)
		return
	}

	p := &parallelMarkState{s: s}
	p.cond = sync.NewCond(&p.mu)

	// Transfer any blocks/LOS already queued on the single-threaded FIFO.
	for s.scanHead != nil {
		blk := s.scanHead
		s.scanHead = blk.ScanNext
		blk.ScanNext = nil
		blk.InScanQueue = 0
		p.enqueueBlock(blk)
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
		p.enqueueLOS(los)
	}
	s.losScanTail = nil

	// Seed root snapshot and currently queued SATB chunks.
	for len(s.rootSnapshot) > 0 {
		n := len(s.rootSnapshot) - 1
		r := s.rootSnapshot[n]
		s.rootSnapshot = s.rootSnapshot[:n]
		p.markRef(r)
	}
	if s.satbQueue != nil {
		for {
			ch := s.satbQueue.pop()
			if ch == nil {
				break
			}
			for i := 0; i < ch.len; i++ {
				p.markRef(ch.buf[i])
			}
			s.satbQueue.putChunk(ch)
		}
	}

	if len(p.blocks) == 0 && len(p.los) == 0 {
		return
	}

	// Fan out across up to WorkerCount goroutines (coordinator acts as worker 0).
	locals := make([][]incomingPair, workers)
	var wg sync.WaitGroup
	for w := 1; w < workers; w++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			p.worker(&locals[idx])
		}(w)
	}
	p.worker(&locals[0])
	wg.Wait()

	// Merge per-worker incoming slot lists into s.incomingByChunk (single-threaded).
	c := s.Engine.Cage
	for w := 0; w < workers; w++ {
		for _, ip := range locals[w] {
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
				s.Stats.EvacAborts++
				continue
			}
			s.incomingByChunk[ip.chunkIdx] = append(slots, ip.slotAddr)
			s.incomingTotal++
		}
	}
}

// sweepBlocksParallel sweeps pre-existing pointer-bearing and pointer-free
// tenured blocks across up to WorkerCount goroutines (Phase 1 of concurrent
// sweep, no Store.mu held). Returns the merged empty-block quarantine list.
func (s *Store) sweepBlocksParallel(ptrPre, noPtrPre []*cage.BlockHeader) []*cage.BlockHeader {
	total := len(ptrPre) + len(noPtrPre)
	workers := s.Engine.Config.WorkerCount
	if workers <= 1 || total < 16 {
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

	if workers > total/8 {
		workers = total / 8
		if workers < 2 {
			workers = 2
		}
	}
	perWorkerEmpty := make([][]*cage.BlockHeader, workers)
	var wg sync.WaitGroup
	runRange := func(workerIdx, lo, hi int) {
		var localEmpty []*cage.BlockHeader
		nPtr := len(ptrPre)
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
	}

	chunk := (total + workers - 1) / workers
	for w := 1; w < workers; w++ {
		lo := w * chunk
		if lo >= total {
			break
		}
		hi := lo + chunk
		if hi > total {
			hi = total
		}
		wg.Add(1)
		go func(idx, l, h int) {
			defer wg.Done()
			runRange(idx, l, h)
		}(w, lo, hi)
	}
	hi0 := chunk
	if hi0 > total {
		hi0 = total
	}
	runRange(0, 0, hi0)
	wg.Wait()

	var merged []*cage.BlockHeader
	for w := 0; w < workers; w++ {
		merged = append(merged, perWorkerEmpty[w]...)
	}
	return merged
}
