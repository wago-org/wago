// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package cage implements the 16 GiB virtual address cage, O(1) chunk map,
// dual-bit slot-granular card table, 32 KiB Immix block and LOS extent
// allocators, warm pool, gradual decay scavenger, and weak-memory publication
// fences for Wago's WasmGC collectors.
package cage

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	// PageSize is the minimum OS commitment granularity we align to (16 KiB on
	// darwin/arm64, 4 KiB on linux/amd64; 32 KiB chunks are always a multiple).
	ChunkSize  = 32 * 1024 // 32 KiB
	ChunkShift = 15

	// NullGuardSize is the PROT_NONE guard region at [CAGE_BASE, CAGE_BASE+64KiB).
	NullGuardSize = 64 * 1024 // 64 KiB

	// HeapStartOffset is the offset from CAGE_BASE where allocatable chunks begin.
	HeapStartOffset = NullGuardSize // 64 KiB = chunk 2
	HeapStartChunk  = HeapStartOffset >> ChunkShift

	// HeapEndOffset is 15 GiB; [15 GiB, 16 GiB) is the permanently uncommitted
	// trap zone where ExternValTable handles decode.
	HeapEndOffset = 15 * 1024 * 1024 * 1024 // 15 GiB
	HeapEndChunk  = HeapEndOffset >> ChunkShift

	// CageSize is the total virtual address span of the cage (16 GiB).
	CageSize = 16 * 1024 * 1024 * 1024 // 16 GiB

	// TotalChunks is the number of 32 KiB chunks in the 15 GiB heap + 64 KiB guard.
	// We size ChunkMap to cover the full 16 GiB (524,288 entries = 4 MiB virtual)
	// so any cage-relative address indexes without bounds branching.
	TotalChunks = CageSize >> ChunkShift // 524,288

	// CardShift is 9 (1 card byte per 512 B of heap).
	CardShift = 9
	CardSize  = 1 << CardShift // 512 B

	// CardTableSize is 32 MiB (covers full 16 GiB at 1 byte per 512 B), placed
	// immediately below CAGE_BASE so:
	//   cardAddr = CAGE_BASE - CardTableSize + ((slotAddr - CAGE_BASE) >> 9)
	CardTableSize = CageSize >> CardShift // 32 MiB

	// CardsPerChunk is 32 KiB / 512 B = 64 card bytes per chunk.
	CardsPerChunk = ChunkSize >> CardShift // 64

	// Card bit flags.
	CardMinorDirty byte = 0x01
	CardCycleDirty byte = 0x02
	CardBothDirty  byte = 0x03

	// Immix block layout constants.
	BlockHeaderSize  = 2048 // 2 KiB metadata header at offset 0 of every 32 KiB block
	LineSize         = 128  // 128 B lines
	LineShift        = 7
	UsableBlockSize  = ChunkSize - BlockHeaderSize // 30,720 B
	LinesPerBlock    = UsableBlockSize / LineSize  // 240 usable lines
	GranuleSize      = 8                           // 8-byte object alignment
	GranuleShift     = 3
	GranulesPerLine  = LineSize / GranuleSize        // 16 granules per line
	FirstUsableGran  = BlockHeaderSize / GranuleSize // 256
	GranulesPerChunk = ChunkSize / GranuleSize       // 4096
	BitmapWords      = GranulesPerChunk / 64         // 64 uint64s = 512 B

	// MaxSmallObject is the largest object allocated in an Immix block (8192 B).
	// Larger objects are allocated as 32 KiB-aligned LOS extents.
	MaxSmallObject = 8192

	// LOSObjectOffset is the byte offset from a LOSHead chunk start to the
	// 4-byte Wasm object header. Must be 8-byte aligned and >= sizeof(LOSHeader).
	LOSObjectOffset = 128

	// DefaultWarmFloorBlocks is the default warm-pool floor per Store (256 KiB = 8 blocks).
	DefaultWarmFloorBlocks = 8

	// DefaultDecayWindow is the default gradual decay window for idle excess blocks.
	DefaultDecayWindow = 500 * time.Millisecond
)

// ChunkKind is stored in bits 23..20 of each ChunkMap entry.
type ChunkKind uint8

const (
	ChunkFree ChunkKind = iota
	ChunkNursery
	ChunkTenured
	ChunkTenuredNoPtr
	ChunkLOSHead
	ChunkLOSTail
)

const (
	chunkKindShift  = 20
	chunkKindMask   = 0xF << chunkKindShift
	chunkCycleShift = 24
	chunkDeltaMask  = (1 << 20) - 1
)

// EncodeChunkEntry packs AllocCycle (40 bits), Kind (4 bits), and HeadDelta (20 bits).
func EncodeChunkEntry(allocCycle uint64, kind ChunkKind, headDelta uint32) uint64 {
	return (allocCycle << chunkCycleShift) | (uint64(kind&0xF) << chunkKindShift) | uint64(headDelta&chunkDeltaMask)
}

// EntryAllocCycle extracts the 40-bit AllocCycle from a chunk map entry.
func EntryAllocCycle(e uint64) uint64 { return e >> chunkCycleShift }

// EntryKind extracts the ChunkKind from a chunk map entry.
func EntryKind(e uint64) ChunkKind { return ChunkKind((e >> chunkKindShift) & 0xF) }

// EntryHeadDelta extracts the 20-bit HeadDelta (chunks back to LOSHead) from a chunk map entry.
func EntryHeadDelta(e uint64) uint32 { return uint32(e & chunkDeltaMask) }

// Ptr converts a non-Go-heap address (inside an mmap'd cage or off-heap slab)
// to unsafe.Pointer. Off-heap cage addresses are never managed or moved by Go's
// garbage collector; routing conversions through Ptr keeps go vet's unsafeptr
// check clean with zero runtime overhead.
//
//go:nosplit
func Ptr(addr uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&addr))
}

// BlockHeader sits at offset 0 of every 32 KiB Immix block (<= 2048 bytes).
// Metadata ownership follows Section 3.4:
//   - AllocBits: mutator writes (alloc/promote/evac), sweeper clears dead bits atomically.
//   - MarkBits, ScannedBits, LineMarks: marker during cycle, sweeper after cycle.
//   - CycleTouched: mutator-owned byte.
//   - InScanQueue, EvacAbort: worker-owned bytes.
type BlockHeader struct {
	AllocBits   [BitmapWords]atomic.Uint64 // 512 B: 1 bit per 8B granule
	MarkBits    [BitmapWords]uint64        // 512 B: 1 bit per 8B granule
	ScannedBits [BitmapWords]uint64        // 512 B: 1 bit per 8B granule
	LineMarks   [4]uint64                  // 32 B: 240 bits for lines 0..239

	ChunkIdx      uint32
	StoreID       uint32
	OccupiedLines uint16
	Kind          ChunkKind
	// Mutator-owned flags byte:
	CycleTouched uint8
	// Worker-owned flags bytes (separate bytes -> no torn RMW with mutator):
	InScanQueue     uint8
	EvacAbort       uint8
	IsEvacCandidate uint8
	// Sweep/hole state:
	Frozen      uint8 // 1 while hole reuse is frozen during major cycle
	Quarantined uint8 // 1 while awaiting quarantine release in releaseQuarantineAndSweepLOSLocked

	// Intrusive list links for Store block lists / scan queue / warm pool.
	// Note: these point strictly to off-heap mmap'd BlockHeaders, never Go heap objects.
	Next     *BlockHeader
	ScanNext *BlockHeader

	// Parallel mark state machine (0=idle, 1=queued, 2=scanning, 3=scanning+dirty).
	ScanState atomic.Uint32

	// Warm-pool decay timestamp (UnixNano when returned to warm pool).
	IdleSince int64

	// Cycle number of the most recent sweepOneBlock completion on this block.
	SweptCycle uint64
}

// LOSHeader sits at offset 0 of every LOSHead chunk (<= LOSObjectOffset = 128 bytes).
// Immediately followed by the 4-byte Wasm object header at offset LOSObjectOffset.
type LOSHeader struct {
	ChunkIdx     uint32
	NumChunks    uint32
	StoreID      uint32
	ObjectBytes  uint32 // total bytes of the Wasm object (header + payload)
	AllocCycle   uint64
	PointerFree  uint8
	Marked       uint8
	Scanned      uint8
	CycleTouched uint8 // mutator-owned
	InScanQueue  uint8 // worker-owned
	_            [3]byte
	MarkState    atomic.Uint32 // parallel mark deduplication (0=unmarked, 1=marked)
	Next         *LOSHeader
	ScanNext     *LOSHeader
}

// compile-time size checks for headers
var (
	_ [BlockHeaderSize - unsafe.Sizeof(BlockHeader{})]byte
	_ [LOSObjectOffset - unsafe.Sizeof(LOSHeader{})]byte
)

var (
	// ErrCageExhausted is returned when the 15 GiB virtual cage has no free chunks.
	ErrCageExhausted = errors.New("gc/cage: virtual cage exhausted")
	// ErrInvalidSize is returned for invalid allocation sizes.
	ErrInvalidSize = errors.New("gc/cage: invalid allocation size")
)

// Cage manages one 16 GiB virtual address cage per Engine along with its
// negative-offset 32 MiB card table and O(1) chunk map.
type Cage struct {
	mappingBase uintptr // base of contiguous [CardTable (32 MiB) | Cage (16 GiB)] mapping
	mappingSize uintptr
	base        uintptr // CAGE_BASE = mappingBase + CardTableSize
	cardBase    uintptr // mappingBase = CAGE_BASE - CardTableSize

	// chunkMap holds one atomic.Uint64 per 32 KiB chunk across the 16 GiB cage.
	// Stored in an off-heap mmap'd slice so Go GC never scans it.
	chunkMapBase uintptr
	chunkMapSize uintptr
	chunkMap     []atomic.Uint64

	mu              sync.Mutex
	nextChunk       uint32   // bump cursor in [HeapStartChunk, HeapEndChunk)
	freeSingle      []uint32 // recycled committed 1-chunk indices (warm)
	decommitted     []uint32 // recycled decommitted 1-chunk indices
	warmExtents     []extent // recycled committed multi-chunk LOS ranges (warm, <= 16 chunks total)
	warmExtentTotal uint32
	freeExtents     []extent // recycled multi-chunk LOS virtual ranges (decommitted)
	cardCommit      []uint64 // bitset of committed card-table pages (1 bit per 64 KiB card page)
	committedCnt    atomic.Int64
	closed          atomic.Bool
}

type extent struct {
	start uint32
	count uint32
}

// New reserves a fresh 16 GiB virtual cage, its 32 MiB negative-offset card
// table, and its 4 MiB chunk map. Zero physical RSS is consumed until chunks
// are committed.
func New() (*Cage, error) {
	totalSize := uintptr(CardTableSize) + uintptr(CageSize)
	mem, err := reserveVirtual(totalSize)
	if err != nil {
		return nil, err
	}

	cmSize := uintptr(TotalChunks) * unsafe.Sizeof(atomic.Uint64{})
	cmMem, err := reserveAndCommitVirtual(cmSize)
	if err != nil {
		_ = releaseVirtual(mem, totalSize)
		return nil, err
	}

	c := &Cage{
		mappingBase:  mem,
		mappingSize:  totalSize,
		base:         mem + uintptr(CardTableSize),
		cardBase:     mem,
		chunkMapBase: cmMem,
		chunkMapSize: cmSize,
		chunkMap:     unsafe.Slice((*atomic.Uint64)(Ptr(cmMem)), TotalChunks),
		nextChunk:    HeapStartChunk,
		cardCommit:   make([]uint64, (CardTableSize/(64*1024)+63)/64),
	}
	return c, nil
}

// Close releases all virtual memory owned by the Cage.
func (c *Cage) Close() error {
	if c == nil || !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	err1 := releaseVirtual(c.chunkMapBase, c.chunkMapSize)
	err2 := releaseVirtual(c.mappingBase, c.mappingSize)
	if err1 != nil {
		return err1
	}
	return err2
}

// Base returns CAGE_BASE.
func (c *Cage) Base() uintptr { return c.base }

// CardTableBase returns CAGE_BASE - CardTableSize.
func (c *Cage) CardTableBase() uintptr { return c.cardBase }

// CommittedChunks returns the number of currently committed 32 KiB chunks.
func (c *Cage) CommittedChunks() int64 { return c.committedCnt.Load() }

// ChunkAddr returns the virtual address of chunk idx.
func (c *Cage) ChunkAddr(idx uint32) uintptr {
	return c.base + (uintptr(idx) << ChunkShift)
}

// AddrToChunk returns the chunk index containing addr.
func (c *Cage) AddrToChunk(addr uintptr) uint32 {
	return uint32((addr - c.base) >> ChunkShift)
}

// RefToAddr decodes an even heap WasmRef into its virtual address inside the cage.
func (c *Cage) RefToAddr(ref uint32) uintptr {
	return c.base + (uintptr(ref) << 2)
}

// AddrToRef encodes a heap virtual address (8-byte aligned) into a 32-bit WasmRef.
func (c *Cage) AddrToRef(addr uintptr) uint32 {
	return uint32((addr - c.base) >> 2)
}

// CardAddr returns the card byte address for an arbitrary heap slot address.
func (c *Cage) CardAddr(slotAddr uintptr) uintptr {
	return c.cardBase + ((slotAddr - c.base) >> CardShift)
}

// ChunkCards returns the 64-byte slice of card bytes covering chunk idx.
func (c *Cage) ChunkCards(idx uint32) []byte {
	ptr := c.cardBase + uintptr(idx)*CardsPerChunk
	return unsafe.Slice((*byte)(Ptr(ptr)), CardsPerChunk)
}

// ExtentCards returns the card bytes covering numChunks starting at startIdx.
func (c *Cage) ExtentCards(startIdx, numChunks uint32) []byte {
	ptr := c.cardBase + uintptr(startIdx)*CardsPerChunk
	return unsafe.Slice((*byte)(Ptr(ptr)), int(numChunks)*CardsPerChunk)
}

// RangeCards returns the card bytes covering [startAddr, endAddr) where both
// addresses lie within committed chunks.
func (c *Cage) RangeCards(startAddr, endAddr uintptr) []byte {
	if endAddr <= startAddr {
		return nil
	}
	first := c.CardAddr(startAddr)
	last := c.CardAddr(endAddr - 1)
	return unsafe.Slice((*byte)(Ptr(first)), int(last-first+1))
}

// LoadChunkEntry performs an acquire load of chunkMap[idx].
func (c *Cage) LoadChunkEntry(idx uint32) uint64 {
	return c.chunkMap[idx].Load()
}

// LookupAddr performs the O(1) chunk map lookup for any heap address.
func (c *Cage) LookupAddr(addr uintptr) uint64 {
	return c.chunkMap[(addr-c.base)>>ChunkShift].Load()
}

// LookupLOSHead resolves any address inside a LOS extent (LOSHead or LOSTail)
// to its *LOSHeader in at most two lookups.
func (c *Cage) LookupLOSHead(addr uintptr) *LOSHeader {
	idx := c.AddrToChunk(addr)
	e := c.chunkMap[idx].Load()
	switch EntryKind(e) {
	case ChunkLOSHead:
		return (*LOSHeader)(Ptr(c.ChunkAddr(idx)))
	case ChunkLOSTail:
		headIdx := idx - EntryHeadDelta(e)
		return (*LOSHeader)(Ptr(c.ChunkAddr(headIdx)))
	default:
		return nil
	}
}

// BlockAt returns the *BlockHeader at offset 0 of chunk idx.
func (c *Cage) BlockAt(idx uint32) *BlockHeader {
	return (*BlockHeader)(Ptr(c.ChunkAddr(idx)))
}

// PublishChunk writes a single chunk map entry and executes the store-store
// publication fence (Section 5.7) before any pointer into the chunk is written.
func (c *Cage) PublishChunk(idx uint32, allocCycle uint64, kind ChunkKind) {
	c.chunkMap[idx].Store(EncodeChunkEntry(allocCycle, kind, 0))
	StoreStoreFence()
}

// PublishLOSExtent stamps LOSHead and all LOSTail entries in the chunk map and
// executes the store-store publication fence (Section 5.7).
func (c *Cage) PublishLOSExtent(startIdx, numChunks uint32, allocCycle uint64) {
	c.chunkMap[startIdx].Store(EncodeChunkEntry(allocCycle, ChunkLOSHead, 0))
	for i := uint32(1); i < numChunks; i++ {
		c.chunkMap[startIdx+i].Store(EncodeChunkEntry(allocCycle, ChunkLOSTail, i))
	}
	StoreStoreFence()
}

// ensureCardPagesLocked commits the 64 KiB card-table page(s) covering
// [startIdx, startIdx+numChunks). Caller holds c.mu.
func (c *Cage) ensureCardPagesLocked(startIdx, numChunks uint32) error {
	firstByte := uintptr(startIdx) * CardsPerChunk
	lastByte := uintptr(startIdx+numChunks)*CardsPerChunk - 1
	firstPage := firstByte >> 16
	lastPage := lastByte >> 16
	for p := firstPage; p <= lastPage; p++ {
		word := p >> 6
		bit := uint64(1) << (p & 63)
		if c.cardCommit[word]&bit != 0 {
			continue
		}
		if err := commitVirtual(c.cardBase+(p<<16), 64*1024); err != nil {
			return err
		}
		c.cardCommit[word] |= bit
	}
	return nil
}

// AllocBlock claims a zeroed 32 KiB Immix block from the cage, stamps its chunk
// map entry with (allocCycle, kind), and executes PublishChunk.
func (c *Cage) AllocBlock(storeID uint32, allocCycle uint64, kind ChunkKind) (*BlockHeader, error) {
	c.mu.Lock()
	var idx uint32
	var needCommit bool
	if n := len(c.freeSingle); n > 0 {
		idx = c.freeSingle[n-1]
		c.freeSingle = c.freeSingle[:n-1]
	} else if n := len(c.decommitted); n > 0 {
		idx = c.decommitted[n-1]
		c.decommitted = c.decommitted[:n-1]
		needCommit = true
	} else {
		// Batch-commit up to 2 contiguous chunks (64 KiB) in one mprotect
		// syscall to minimize initial heap RSS while keeping syscall cost low.
		const batchChunks = 2
		if c.nextChunk >= HeapEndChunk {
			c.mu.Unlock()
			return nil, ErrCageExhausted
		}
		avail := HeapEndChunk - c.nextChunk
		n := uint32(batchChunks)
		if avail < n {
			n = avail
		}
		idx = c.nextChunk
		c.nextChunk += n
		if err := c.ensureCardPagesLocked(idx, n); err != nil {
			c.nextChunk -= n
			c.mu.Unlock()
			return nil, err
		}
		c.mu.Unlock()

		batchAddr := c.ChunkAddr(idx)
		if err := commitVirtual(batchAddr, uintptr(n)*ChunkSize); err != nil {
			c.mu.Lock()
			if c.nextChunk == idx+n {
				c.nextChunk = idx
			} else {
				for k := uint32(0); k < n; k++ {
					c.decommitted = append(c.decommitted, idx+k)
				}
			}
			c.mu.Unlock()
			return nil, err
		}
		c.committedCnt.Add(int64(n))
		if n > 1 {
			c.mu.Lock()
			for k := uint32(1); k < n; k++ {
				c.freeSingle = append(c.freeSingle, idx+k)
			}
			c.mu.Unlock()
		}
		hdr := (*BlockHeader)(Ptr(batchAddr))
		*hdr = BlockHeader{
			ChunkIdx: idx,
			StoreID:  storeID,
			Kind:     kind,
		}
		clear(c.ChunkCards(idx))
		c.PublishChunk(idx, allocCycle, kind)
		return hdr, nil
	}
	if err := c.ensureCardPagesLocked(idx, 1); err != nil {
		if needCommit {
			c.decommitted = append(c.decommitted, idx)
		} else {
			c.freeSingle = append(c.freeSingle, idx)
		}
		c.mu.Unlock()
		return nil, err
	}
	c.mu.Unlock()

	addr := c.ChunkAddr(idx)
	if needCommit {
		if err := commitVirtual(addr, ChunkSize); err != nil {
			c.mu.Lock()
			c.decommitted = append(c.decommitted, idx)
			c.mu.Unlock()
			return nil, err
		}
		c.committedCnt.Add(1)
	}
	// Zero block header and clear its 64 card bytes.
	hdr := (*BlockHeader)(Ptr(addr))
	*hdr = BlockHeader{
		ChunkIdx: idx,
		StoreID:  storeID,
		Kind:     kind,
	}
	cards := c.ChunkCards(idx)
	clear(cards)

	c.PublishChunk(idx, allocCycle, kind)
	return hdr, nil
}

// FreeBlock returns a 32 KiB block to the cage's warm pool (keeping it
// committed) or decommits it immediately if decommit is true.
func (c *Cage) FreeBlock(hdr *BlockHeader, decommit bool) {
	if hdr == nil {
		return
	}
	idx := hdr.ChunkIdx
	hdr.Next = nil
	hdr.ScanNext = nil
	c.chunkMap[idx].Store(EncodeChunkEntry(0, ChunkFree, 0))
	if decommit {
		_ = decommitVirtual(c.ChunkAddr(idx), ChunkSize)
		c.committedCnt.Add(-1)
		c.mu.Lock()
		c.decommitted = append(c.decommitted, idx)
		c.mu.Unlock()
		return
	}
	c.mu.Lock()
	c.freeSingle = append(c.freeSingle, idx)
	c.mu.Unlock()
}

// DecommitBlock decommits a block's physical pages and returns its virtual
// slot to the decommitted list.
func (c *Cage) DecommitBlock(hdr *BlockHeader) {
	c.FreeBlock(hdr, true)
}

// AllocLOS allocates a 32 KiB-aligned LOS extent capable of holding an object
// of objectBytes (including its 4-byte header). Only the 32 KiB chunks needed
// are committed; the extent is stamped and published via PublishLOSExtent.
func (c *Cage) AllocLOS(storeID uint32, allocCycle uint64, objectBytes uint32, pointerFree bool) (*LOSHeader, error) {
	if objectBytes == 0 {
		return nil, ErrInvalidSize
	}
	totalBytes := uint64(LOSObjectOffset) + uint64(objectBytes)
	numChunks := uint32((totalBytes + ChunkSize - 1) >> ChunkShift)
	if numChunks == 0 {
		numChunks = 1
	}

	c.mu.Lock()
	var startIdx uint32
	found := false
	fromWarm := false
	for i, ex := range c.warmExtents {
		if ex.count == numChunks {
			startIdx = ex.start
			c.warmExtents[i] = c.warmExtents[len(c.warmExtents)-1]
			c.warmExtents = c.warmExtents[:len(c.warmExtents)-1]
			c.warmExtentTotal -= numChunks
			found = true
			fromWarm = true
			break
		}
	}
	if !found {
		for i, ex := range c.freeExtents {
			if ex.count >= numChunks {
				startIdx = ex.start
				if ex.count == numChunks {
					c.freeExtents[i] = c.freeExtents[len(c.freeExtents)-1]
					c.freeExtents = c.freeExtents[:len(c.freeExtents)-1]
				} else {
					c.freeExtents[i].start += numChunks
					c.freeExtents[i].count -= numChunks
				}
				found = true
				break
			}
		}
	}
	if !found {
		if numChunks > HeapEndChunk || c.nextChunk > HeapEndChunk-numChunks {
			c.mu.Unlock()
			return nil, ErrCageExhausted
		}
		startIdx = c.nextChunk
		c.nextChunk += numChunks
	}
	if err := c.ensureCardPagesLocked(startIdx, numChunks); err != nil {
		if !found {
			c.nextChunk -= numChunks
		} else {
			c.freeExtents = append(c.freeExtents, extent{start: startIdx, count: numChunks})
		}
		c.mu.Unlock()
		return nil, err
	}
	c.mu.Unlock()

	addr := c.ChunkAddr(startIdx)
	if !fromWarm {
		if err := commitVirtual(addr, uintptr(numChunks)*ChunkSize); err != nil {
			c.mu.Lock()
			if !found && c.nextChunk == startIdx+numChunks {
				c.nextChunk = startIdx
			} else {
				c.freeExtents = append(c.freeExtents, extent{start: startIdx, count: numChunks})
			}
			c.mu.Unlock()
			return nil, err
		}
		c.committedCnt.Add(int64(numChunks))
	}

	// Zero the header + object bytes (freshly committed OS pages are zeroed,
	// but recycled/decommitted pages on some OSes might retain contents under
	// MADV_FREE; zeroing guarantees deterministic Wasm zero-initialization).
	clear(unsafe.Slice((*byte)(Ptr(addr)), int(totalBytes)))
	clear(c.ExtentCards(startIdx, numChunks))

	hdr := (*LOSHeader)(Ptr(addr))
	hdr.ChunkIdx = startIdx
	hdr.NumChunks = numChunks
	hdr.StoreID = storeID
	hdr.ObjectBytes = objectBytes
	hdr.AllocCycle = allocCycle
	if pointerFree {
		hdr.PointerFree = 1
	}

	c.PublishLOSExtent(startIdx, numChunks, allocCycle)
	return hdr, nil
}

// AllocNurserySlab claims numChunks contiguous 32 KiB chunks as a single
// bump-pointer nursery slab, stamps every chunk in chunkMap with ChunkNursery,
// and executes PublishChunks. Physical pages remain demand-paged until touched.
func (c *Cage) AllocNurserySlab(allocCycle uint64, numChunks uint32) (start, end uintptr, startIdx uint32, err error) {
	if numChunks == 0 {
		return 0, 0, 0, ErrInvalidSize
	}
	c.mu.Lock()
	found := false
	for i, ex := range c.freeExtents {
		if ex.count >= numChunks {
			startIdx = ex.start
			if ex.count == numChunks {
				c.freeExtents[i] = c.freeExtents[len(c.freeExtents)-1]
				c.freeExtents = c.freeExtents[:len(c.freeExtents)-1]
			} else {
				c.freeExtents[i].start += numChunks
				c.freeExtents[i].count -= numChunks
			}
			found = true
			break
		}
	}
	if !found {
		if numChunks > HeapEndChunk || c.nextChunk > HeapEndChunk-numChunks {
			c.mu.Unlock()
			return 0, 0, 0, ErrCageExhausted
		}
		startIdx = c.nextChunk
		c.nextChunk += numChunks
	}
	if err := c.ensureCardPagesLocked(startIdx, numChunks); err != nil {
		if !found {
			c.nextChunk -= numChunks
		} else {
			c.freeExtents = append(c.freeExtents, extent{start: startIdx, count: numChunks})
		}
		c.mu.Unlock()
		return 0, 0, 0, err
	}
	c.mu.Unlock()

	addr := c.ChunkAddr(startIdx)
	sizeBytes := uintptr(numChunks) * ChunkSize
	if err := commitVirtual(addr, sizeBytes); err != nil {
		c.mu.Lock()
		if !found && c.nextChunk == startIdx+numChunks {
			c.nextChunk = startIdx
		} else {
			c.freeExtents = append(c.freeExtents, extent{start: startIdx, count: numChunks})
		}
		c.mu.Unlock()
		return 0, 0, 0, err
	}
	c.committedCnt.Add(int64(numChunks))

	entry := EncodeChunkEntry(allocCycle, ChunkNursery, 0)
	for i := uint32(0); i < numChunks; i++ {
		c.chunkMap[startIdx+i].Store(entry)
	}
	StoreStoreFence()
	return addr, addr + sizeBytes, startIdx, nil
}

// FreeNurserySlab clears chunkMap entries, decommits the slab pages, and
// returns the contiguous chunk run to the cage extent free-list.
func (c *Cage) FreeNurserySlab(startIdx, numChunks uint32) {
	if numChunks == 0 {
		return
	}
	for i := uint32(0); i < numChunks; i++ {
		c.chunkMap[startIdx+i].Store(EncodeChunkEntry(0, ChunkFree, 0))
	}
	_ = decommitVirtual(c.ChunkAddr(startIdx), uintptr(numChunks)*ChunkSize)
	c.committedCnt.Add(-int64(numChunks))
	c.mu.Lock()
	if numChunks == 1 {
		c.decommitted = append(c.decommitted, startIdx)
	} else {
		c.freeExtents = append(c.freeExtents, extent{start: startIdx, count: numChunks})
	}
	c.mu.Unlock()
}

// FreeLOS recycles a LOS extent into the warm cache (avoiding MADV_DONTNEED
// and kernel page-fault storms on repeated large allocations) up to 512 KiB,
// decommitting larger or excess extents immediately.
func (c *Cage) FreeLOS(hdr *LOSHeader) {
	if hdr == nil {
		return
	}
	startIdx := hdr.ChunkIdx
	numChunks := hdr.NumChunks
	for i := uint32(0); i < numChunks; i++ {
		c.chunkMap[startIdx+i].Store(EncodeChunkEntry(0, ChunkFree, 0))
	}

	const maxWarmLOSChunks = 16 // 512 KiB warm LOS ceiling
	c.mu.Lock()
	if numChunks <= 8 && c.warmExtentTotal+numChunks <= maxWarmLOSChunks {
		c.warmExtents = append(c.warmExtents, extent{start: startIdx, count: numChunks})
		c.warmExtentTotal += numChunks
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()

	_ = decommitVirtual(c.ChunkAddr(startIdx), uintptr(numChunks)*ChunkSize)
	c.committedCnt.Add(-int64(numChunks))

	c.mu.Lock()
	if numChunks == 1 {
		c.decommitted = append(c.decommitted, startIdx)
	} else {
		c.freeExtents = append(c.freeExtents, extent{start: startIdx, count: numChunks})
	}
	c.mu.Unlock()
}

// BlockPayloadStart returns the start address of usable lines in block hdr.
func BlockPayloadStart(hdr *BlockHeader) uintptr {
	return uintptr(unsafe.Pointer(hdr)) + BlockHeaderSize
}

// BlockEnd returns the exclusive end address of block hdr.
func BlockEnd(hdr *BlockHeader) uintptr {
	return uintptr(unsafe.Pointer(hdr)) + ChunkSize
}

// LOSObjectAddr returns the virtual address of the 4-byte Wasm object header
// inside a LOS extent.
func LOSObjectAddr(hdr *LOSHeader) uintptr {
	return uintptr(unsafe.Pointer(hdr)) + LOSObjectOffset
}

// SetAllocBit sets the AllocBits bit for an 8-byte-aligned object at offset
// off (in bytes, relative to block start) inside hdr.
func (hdr *BlockHeader) SetAllocBit(off uintptr) {
	gran := off >> GranuleShift
	word := gran >> 6
	bit := uint64(1) << (gran & 63)
	for {
		old := hdr.AllocBits[word].Load()
		if old&bit != 0 {
			return
		}
		if hdr.AllocBits[word].CompareAndSwap(old, old|bit) {
			return
		}
	}
}

// SetAllocBitExclusive sets the AllocBits bit when the caller exclusively owns
// hdr's AllocBits (during STW minorGC promotion or final-pause evacuation into
// fresh or already-swept blocks), avoiding atomic RMW latency while remaining
// data-race free.
func (hdr *BlockHeader) SetAllocBitExclusive(off uintptr) {
	gran := off >> GranuleShift
	word := gran >> 6
	bit := uint64(1) << (gran & 63)
	old := hdr.AllocBits[word].Load()
	hdr.AllocBits[word].Store(old | bit)
}

// ClearAllocBit clears the AllocBits bit at byte offset off inside hdr.
func (hdr *BlockHeader) ClearAllocBit(off uintptr) {
	gran := off >> GranuleShift
	word := gran >> 6
	bit := uint64(1) << (gran & 63)
	for {
		old := hdr.AllocBits[word].Load()
		if old&bit == 0 {
			return
		}
		if hdr.AllocBits[word].CompareAndSwap(old, old&^bit) {
			return
		}
	}
}

// AndAllocBitsWord atomically masks AllocBits[word] with mask (used by Sweep).
func (hdr *BlockHeader) AndAllocBitsWord(word int, mask uint64) uint64 {
	for {
		old := hdr.AllocBits[word].Load()
		next := old & mask
		if old == next || hdr.AllocBits[word].CompareAndSwap(old, next) {
			return next
		}
	}
}

// HasAllocBit returns true if an object starts at byte offset off inside hdr.
func (hdr *BlockHeader) HasAllocBit(off uintptr) bool {
	gran := off >> GranuleShift
	word := gran >> 6
	bit := uint64(1) << (gran & 63)
	return (hdr.AllocBits[word].Load() & bit) != 0
}

// SetMarkBit sets the MarkBits bit at byte offset off and returns true if it
// was newly marked (previously 0).
func (hdr *BlockHeader) SetMarkBit(off uintptr) bool {
	gran := off >> GranuleShift
	word := gran >> 6
	bit := uint64(1) << (gran & 63)
	if hdr.MarkBits[word]&bit != 0 {
		return false
	}
	hdr.MarkBits[word] |= bit
	return true
}

// SetMarkBitAtomic atomically sets the MarkBits bit at byte offset off and
// returns true if this call transitioned the bit from 0 to 1.
func (hdr *BlockHeader) SetMarkBitAtomic(off uintptr) bool {
	gran := off >> GranuleShift
	word := gran >> 6
	bit := uint64(1) << (gran & 63)
	addr := &hdr.MarkBits[word]
	if atomic.LoadUint64(addr)&bit != 0 {
		return false
	}
	return (atomicOrUint64(addr, bit) & bit) == 0
}

// MarkLinesAtomic atomically marks all 128 B lines covered by an object at
// [off, off+size) (relative to block start). The common single-line case
// (size <= 128 B without straddling a line boundary) is inlineable.
func (hdr *BlockHeader) MarkLinesAtomic(off, size uintptr) {
	if size == 0 {
		return
	}
	if (off&(LineSize-1))+size <= LineSize {
		l := (off - BlockHeaderSize) >> LineShift
		addr := &hdr.LineMarks[l>>6]
		bit := uint64(1) << (l & 63)
		if atomic.LoadUint64(addr)&bit == 0 {
			atomicOrUint64Void(addr, bit)
		}
		return
	}
	hdr.markLinesAtomicSlow(off, size)
}

func (hdr *BlockHeader) markLinesAtomicSlow(off, size uintptr) {
	firstLine := (off - BlockHeaderSize) >> LineShift
	lastLine := (off + size - 1 - BlockHeaderSize) >> LineShift
	if lastLine >= LinesPerBlock {
		lastLine = LinesPerBlock - 1
	}
	for l := firstLine; l <= lastLine; {
		w := l >> 6
		lo := l & 63
		end := (w+1)<<6 - 1
		if end > lastLine {
			end = lastLine
		}
		hi := end & 63
		count := hi - lo + 1
		var mask uint64
		if count >= 64 {
			mask = ^uint64(0)
		} else {
			mask = ((uint64(1) << count) - 1) << lo
		}
		addr := &hdr.LineMarks[w]
		if atomic.LoadUint64(addr)&mask != mask {
			atomicOrUint64Void(addr, mask)
		}
		l = end + 1
	}
}

// HasMarkBit returns true if MarkBits is set at byte offset off inside hdr.
func (hdr *BlockHeader) HasMarkBit(off uintptr) bool {
	gran := off >> GranuleShift
	word := gran >> 6
	bit := uint64(1) << (gran & 63)
	return (hdr.MarkBits[word] & bit) != 0
}

// MarkLines marks all 128 B lines covered by an object at [off, off+size)
// (relative to block start).
func (hdr *BlockHeader) MarkLines(off, size uintptr) {
	if size == 0 {
		return
	}
	firstLine := (off - BlockHeaderSize) >> LineShift
	lastLine := (off + size - 1 - BlockHeaderSize) >> LineShift
	for l := firstLine; l <= lastLine && l < LinesPerBlock; l++ {
		hdr.LineMarks[l>>6] |= uint64(1) << (l & 63)
	}
}

// IsLineMarked reports whether usable line l (0..239) is marked.
func (hdr *BlockHeader) IsLineMarked(l uint32) bool {
	return (hdr.LineMarks[l>>6] & (uint64(1) << (l & 63))) != 0
}

// SetLineMarked marks usable line l (0..239).
func (hdr *BlockHeader) SetLineMarked(l uint32) {
	hdr.LineMarks[l>>6] |= uint64(1) << (l & 63)
}
