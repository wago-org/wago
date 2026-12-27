// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/wago-org/wago/internal/gc/cage"
	"github.com/wago-org/wago/internal/gc/roots"
	"github.com/wago-org/wago/internal/gc/types"
)

// StoreState tracks the mutator's execution state for unified lock handshakes
// (Section 3.7, Invariant 12).
type StoreState uint8

const (
	StateIdle StoreState = iota
	StateRunning
	StateParked
)

// RootSource is a callback registered on a Store to enumerate additional roots
// (Wasm stacks, globals, instance tables, passive ref segments) through the
// single canonical Store.VisitRoots iterator (Invariant 7).
type RootSource func(visit func(slot *types.WasmRef))

// Store is an isolated WasmGC heap sub-allocated from an Engine's 16 GiB cage.
// Invariant 12: at most one mutator holds Store.mu while running Wasm or Store APIs.
type Store struct {
	Engine *Engine
	ID     uint32
	cfg    Config

	// Ctx is the pinned Railshot MutatorCtx for this Store.
	Ctx MutatorCtx

	// Unified Store lock + handshake synchronization (Section 3.7).
	mu                 sync.Mutex
	state              StoreState
	handshakeCond      *sync.Cond
	handshakeActive    bool
	nativeHeld         atomic.Bool // true while mutator owns Store execution (EnterNative/EnterRunning/Unpark)
	nativeFastUnlocked bool        // true while ModeDredge EnterNative skipped s.mu (no active worker/decay)
	muHeldByMutator    bool        // true while mutator holds s.mu via EnterRunning/EnterNative/Unpark
	workerScheduled    atomic.Bool
	warmPoolLen        atomic.Int32
	closed             atomic.Bool

	// Host handle tables (Section 3.5). externTab is lazily allocated on first
	// NewExternVal so cold-start Store RSS stays minimal (~3 KiB/Store). Stored
	// atomically so concurrent DREDGE markers can observe lazy initialization.
	RootTable roots.WasmRootTable
	externTab atomic.Pointer[roots.ExternValTable]

	// Registered root sources (globals, tables, segments, active Wasm stacks).
	globalRoots        []*types.WasmRef // mutable ref globals
	tableRoots         []*types.WasmRef // instance table backing-array WasmRefs
	segmentRoots       []*types.WasmRef // passive ref segment WasmRefs (pretenured, immutable)
	extraRootsMu       sync.Mutex
	extraRoots         atomic.Pointer[[]RootSource] // COW slice of Wasm stack walkers / custom root sources
	pendingResultRoots []types.WasmRef              // raw WasmRef return values bridged across LeaveNative -> issueGCRef

	// Nursery blocks (Kind == ChunkNursery) and contiguous nursery slabs.
	nurseryBlocks          []*cage.BlockHeader
	nurseryNoPtrBlocks     []*cage.BlockHeader
	curNursery             *cage.BlockHeader
	curNurseryNoPtr        *cage.BlockHeader
	nurserySlabStart       uintptr
	nurserySlabEnd         uintptr
	nurserySlabChunk       uint32
	nurserySlabChunks      uint32
	nurseryNoPtrSlabStart  uintptr
	nurseryNoPtrSlabEnd    uintptr
	nurseryNoPtrSlabChunk  uint32
	nurseryNoPtrSlabChunks uint32
	bumpFloor              uintptr    // pinned floor inside current ptr bump slab (>= nurserySlabStart)
	bumpNoPtrFloor         uintptr    // pinned floor inside current no-ptr bump slab (>= nurseryNoPtrSlabStart)
	bumpSlabs              []bumpSlab // ephemeral overflow slabs for ModeBumpOnly (ptr-bearing)
	bumpNoPtrSlabs         []bumpSlab // ephemeral overflow slabs for ModeBumpOnly (ptr-free)
	bumpPinnedPtrSlabs     []bumpSlab // permanently pinned ptr-bearing bump slabs (freed on Close)
	bumpPinnedNoPtrSlabs   []bumpSlab // permanently pinned ptr-free bump slabs (freed on Close)
	pretenureAlloc         bool       // instantiation-time const-expr pretenuring (Section 3.6)
	nurseryWantGrow        bool
	nurseryNoPtrWantGrow   bool
	minorGCsSinceGrow      uint32      // DREDGE adaptive nursery growth counter
	nurseryAdapted         atomic.Bool // true while DREDGE nursery is adaptively grown above 1 MiB

	// Tenured blocks (Kind == ChunkTenured or ChunkTenuredNoPtr).
	tenuredBlocks      []*cage.BlockHeader
	tenuredNoPtrBlocks []*cage.BlockHeader
	// Partial blocks with free 128 B holes available for promotion/tenured alloc.
	partialBlocks      []*cage.BlockHeader
	partialNoPtrBlocks []*cage.BlockHeader
	// Current hole-fill cursor for Minor GC promotion when !cycleActive.
	holeBlock       *cage.BlockHeader
	holeCursor      uintptr
	holeLimit       uintptr
	holeNoPtrBlock  *cage.BlockHeader
	holeNoPtrCursor uintptr
	holeNoPtrLimit  uintptr
	// Fresh dense promotion cursor used when cycleActive == true.
	freshPromoBlock      *cage.BlockHeader
	freshPromoCursor     uintptr
	freshPromoLimit      uintptr
	freshPromoNoPtrBlock *cage.BlockHeader
	freshPromoNoPtrCur   uintptr
	freshPromoNoPtrLim   uintptr

	// Large Object Space extents.
	losList []*cage.LOSHeader

	// Reusable Cheney promotion scratch buffer (zero Go allocs per Minor GC).
	promoQueue []uintptr

	// Warm pool of empty committed blocks (with gradual decay).
	warmPool []*cage.BlockHeader

	// Major GC cycle state (Sections 5.3–5.6).
	currentCycle         uint64
	cycleActive          bool // Invariant 5: stays true until Final Pause completes
	cyclePreTenuredCount int  // snapshot at cycle start for race-free parallel mark gating
	cyclePreLOSCount     int
	holeReuseFrozen      bool
	majorTrigger         uint64
	tenuredLiveBytes     uint64
	allocSinceMark       uint64 // SLUICE pacing debt accumulator
	markWorkDebt         int64

	// SATB local buffer + SPSC ring (lazily allocated on first major cycle).
	satbLocal *satbChunk
	satbQueue *satbQueue

	// Green-Tea marking queues (FIFO of blocks + LOS queue + root snapshot).
	scanHead        *cage.BlockHeader
	scanTail        *cage.BlockHeader
	losScanHead     *cage.LOSHeader
	losScanTail     *cage.LOSHeader
	rootSnapshot    []types.WasmRef
	evacCandidates  []*cage.BlockHeader
	incomingByChunk map[uint32][]uintptr // Go-heap-rooted IncomingSlots per candidate ChunkIdx
	incomingTotal   int
	quarantineEmpty []*cage.BlockHeader
	quarantineEvac  []*cage.BlockHeader
	quarantineSlabs []bumpSlab // nursery slabs deferred until cycleActive == false

	// Incremental sweep state (SLUICE) / concurrent sweep output (DREDGE).
	// sweepPtrEnd / sweepNoPtrEnd snapshot slice lengths at cycle end so
	// mid-sweep tenuredBlocks growth never shifts sweepIdx backwards.
	sweepIdx          int
	sweepPtrEnd       int
	sweepNoPtrEnd     int
	sweepPending      bool
	reusableFromSweep chan *cage.BlockHeader

	// Stats.
	Stats Stats
}

var (
	// ErrNullRef is returned when a Go runtime helper dereferences ref.null.
	ErrNullRef = errors.New("gc: null reference")
	// ErrOutOfBounds is returned for out-of-bounds array or table operations.
	ErrOutOfBounds = errors.New("gc: out of bounds")
	// ErrStoreClosed is returned when operating on a closed Store.
	ErrStoreClosed = errors.New("gc: store closed")
)

func newStore(e *Engine, id uint32, cfg Config) *Store {
	s := &Store{
		Engine:       e,
		ID:           id,
		cfg:          cfg,
		majorTrigger: cfg.MajorTriggerBytes,
	}
	if cfg.Mode == ModeDredge {
		s.reusableFromSweep = make(chan *cage.BlockHeader, 128)
		s.handshakeCond = sync.NewCond(&s.mu)
	}
	s.Ctx.CageBase = e.Cage.Base()
	s.Ctx.CardTableBase = e.Cage.Base() - cage.CardTableSize
	return s
}

func (s *Store) ensureExternTab() *roots.ExternValTable {
	if et := s.externTab.Load(); et != nil {
		return et
	}
	et := &roots.ExternValTable{}
	s.externTab.Store(et)
	return et
}

func (s *Store) ensureSATBQueue() *satbQueue {
	if s.satbQueue == nil {
		s.satbQueue = &satbQueue{}
	}
	return s.satbQueue
}

// Close releases all blocks and LOS extents owned by this Store back to the Engine.
func (s *Store) Close() {
	s.Engine.mu.Lock()
	if s.Engine.stores != nil {
		delete(s.Engine.stores, s.ID)
	}
	s.Engine.mu.Unlock()
	s.closeInternal()
}

func (s *Store) closeInternal() {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	// Wait for any in-flight DREDGE worker to finish before freeing chunks.
	for s.workerScheduled.Load() {
		time.Sleep(time.Millisecond)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.Engine.Cage
	if s.nurserySlabChunks > 0 {
		c.FreeNurserySlab(s.nurserySlabChunk, s.nurserySlabChunks)
		s.nurserySlabStart, s.nurserySlabEnd = 0, 0
		s.nurserySlabChunk, s.nurserySlabChunks = 0, 0
	}
	if s.nurseryNoPtrSlabChunks > 0 {
		c.FreeNurserySlab(s.nurseryNoPtrSlabChunk, s.nurseryNoPtrSlabChunks)
		s.nurseryNoPtrSlabStart, s.nurseryNoPtrSlabEnd = 0, 0
		s.nurseryNoPtrSlabChunk, s.nurseryNoPtrSlabChunks = 0, 0
	}
	for _, sl := range s.bumpSlabs {
		c.FreeNurserySlab(sl.chunk, sl.chunks)
	}
	for _, sl := range s.bumpNoPtrSlabs {
		c.FreeNurserySlab(sl.chunk, sl.chunks)
	}
	for _, sl := range s.bumpPinnedPtrSlabs {
		c.FreeNurserySlab(sl.chunk, sl.chunks)
	}
	for _, sl := range s.bumpPinnedNoPtrSlabs {
		c.FreeNurserySlab(sl.chunk, sl.chunks)
	}
	for _, sl := range s.quarantineSlabs {
		c.FreeNurserySlab(sl.chunk, sl.chunks)
	}
	s.bumpSlabs = nil
	s.bumpNoPtrSlabs = nil
	s.bumpPinnedPtrSlabs = nil
	s.bumpPinnedNoPtrSlabs = nil
	s.quarantineSlabs = nil
	s.bumpFloor = 0
	s.bumpNoPtrFloor = 0
	decommitted := make(map[*cage.BlockHeader]struct{}, len(s.tenuredBlocks)+len(s.warmPool)+len(s.quarantineEmpty)+len(s.quarantineEvac))
	decommitOnce := func(b *cage.BlockHeader) {
		if b == nil {
			return
		}
		if _, dup := decommitted[b]; dup {
			return
		}
		decommitted[b] = struct{}{}
		c.DecommitBlock(b)
	}
	for _, b := range s.nurseryBlocks {
		decommitOnce(b)
	}
	for _, b := range s.nurseryNoPtrBlocks {
		decommitOnce(b)
	}
	for _, b := range s.tenuredBlocks {
		decommitOnce(b)
	}
	for _, b := range s.tenuredNoPtrBlocks {
		decommitOnce(b)
	}
	for _, b := range s.warmPool {
		decommitOnce(b)
	}
	for _, b := range s.quarantineEmpty {
		decommitOnce(b)
	}
	for _, b := range s.quarantineEvac {
		decommitOnce(b)
	}
	for _, l := range s.losList {
		c.FreeLOS(l)
	}
	s.nurseryBlocks = nil
	s.nurseryNoPtrBlocks = nil
	s.tenuredBlocks = nil
	s.tenuredNoPtrBlocks = nil
	s.partialBlocks = nil
	s.partialNoPtrBlocks = nil
	s.warmPool = nil
	s.warmPoolLen.Store(0)
	s.quarantineEmpty = nil
	s.quarantineEvac = nil
	s.losList = nil
}

// Mode returns the Store's configured CollectorMode.
func (s *Store) Mode() CollectorMode { return s.cfg.Mode }

// SetPretenureAlloc toggles instantiation-time pretenured allocation (Section 3.6)
// so constant-expression globals, tables, and passive segments allocate directly
// into tenured space instead of dirtying the nursery.
func (s *Store) SetPretenureAlloc(enabled bool) { s.pretenureAlloc = enabled }

// PretenureAlloc reports whether instantiation-time pretenuring is active.
func (s *Store) PretenureAlloc() bool { return s.pretenureAlloc }

// SetDisableEvacuation disables or enables tenured block evacuation during
// major GC cycles (used by checked Go handles that pin object identities).
func (s *Store) SetDisableEvacuation(disable bool) { s.cfg.DisableEvacuation = disable }

// IsInActiveNursery reports whether addr is an 8-byte-aligned address inside
// the active allocated portion of this Store's nursery or bump slabs.
func (s *Store) IsInActiveNursery(addr uintptr) bool {
	if (addr & (cage.GranuleSize - 1)) != 0 {
		return false
	}
	c := s.Engine.Cage
	if addr < c.Base() || addr >= c.Base()+cage.HeapEndOffset {
		return false
	}
	chunkIdx := c.AddrToChunk(addr)
	if s.nurserySlabChunks > 0 && chunkIdx >= s.nurserySlabChunk && chunkIdx < s.nurserySlabChunk+s.nurserySlabChunks {
		return addr >= s.nurserySlabStart && addr < s.Ctx.AllocPtr
	}
	if s.nurseryNoPtrSlabChunks > 0 && chunkIdx >= s.nurseryNoPtrSlabChunk && chunkIdx < s.nurseryNoPtrSlabChunk+s.nurseryNoPtrSlabChunks {
		return addr >= s.nurseryNoPtrSlabStart && addr < s.Ctx.NoPtrAllocPtr
	}
	if s.curNursery != nil && chunkIdx == s.curNursery.ChunkIdx {
		return addr >= cage.BlockPayloadStart(s.curNursery) && addr < s.Ctx.AllocPtr
	}
	if s.curNurseryNoPtr != nil && chunkIdx == s.curNurseryNoPtr.ChunkIdx {
		return addr >= cage.BlockPayloadStart(s.curNurseryNoPtr) && addr < s.Ctx.NoPtrAllocPtr
	}
	for _, b := range s.nurseryBlocks {
		if b.ChunkIdx == chunkIdx {
			off := addr - uintptr(unsafe.Pointer(b))
			return off >= cage.BlockHeaderSize && off < cage.ChunkSize
		}
	}
	for _, b := range s.nurseryNoPtrBlocks {
		if b.ChunkIdx == chunkIdx {
			off := addr - uintptr(unsafe.Pointer(b))
			return off >= cage.BlockHeaderSize && off < cage.ChunkSize
		}
	}
	for _, sl := range s.bumpSlabs {
		if chunkIdx >= sl.chunk && chunkIdx < sl.chunk+sl.chunks {
			return true
		}
	}
	for _, sl := range s.bumpNoPtrSlabs {
		if chunkIdx >= sl.chunk && chunkIdx < sl.chunk+sl.chunks {
			return true
		}
	}
	for _, sl := range s.bumpPinnedPtrSlabs {
		if chunkIdx >= sl.chunk && chunkIdx < sl.chunk+sl.chunks {
			return true
		}
	}
	for _, sl := range s.bumpPinnedNoPtrSlabs {
		if chunkIdx >= sl.chunk && chunkIdx < sl.chunk+sl.chunks {
			return true
		}
	}
	return false
}

// IsCheckedRefLive reports whether a valid heap ref is live, rejecting both
// swept dead objects and unswept dead objects from a recently completed major
// cycle whose incremental or concurrent sweep has not yet finished.
// Caller owns the Store mutator lock (e.g. via EnterRunning / v6EnterDredge).
func (s *Store) IsCheckedRefLive(ref types.WasmRef) bool {
	if !types.IsHeapRef(ref) {
		return false
	}
	if s.sweepPending && s.cfg.Mode == ModeDredge && s.workerScheduled.Load() {
		s.ensureNativeMuLocked()
		for s.sweepPending && s.workerScheduled.Load() && !s.closed.Load() {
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
	c := s.Engine.Cage
	addr := c.RefToAddr(ref)
	if (addr & (cage.GranuleSize - 1)) != 0 {
		return false
	}
	e := c.LookupAddr(addr)
	switch cage.EntryKind(e) {
	case cage.ChunkFree, cage.ChunkLOSTail:
		return false
	case cage.ChunkTenured, cage.ChunkTenuredNoPtr:
		blk := c.BlockAt(c.AddrToChunk(addr))
		if blk.StoreID != s.ID {
			return false
		}
		off := addr - uintptr(unsafe.Pointer(blk))
		if off < cage.BlockHeaderSize || off >= cage.ChunkSize || !blk.HasAllocBit(off) {
			return false
		}
		if s.sweepPending && cage.EntryAllocCycle(e) < s.currentCycle && blk.SweptCycle < s.currentCycle {
			return blk.HasMarkBit(off)
		}
		return true
	case cage.ChunkLOSHead:
		los := c.LookupLOSHead(addr)
		if los == nil || los.StoreID != s.ID || addr != cage.LOSObjectAddr(los) {
			return false
		}
		if s.sweepPending && los.AllocCycle < s.currentCycle {
			return los.Marked != 0
		}
		return true
	case cage.ChunkNursery:
		return s.IsInActiveNursery(addr)
	default:
		return false
	}
}

// CheckpointBumpInit pins any objects allocated during module instantiation
// (such as a (start) function that initializes module globals) as permanent
// bump-arena storage so subsequent clean invocations rewind to the post-init
// high-water mark in O(1) without leaking cold pages.
func (s *Store) CheckpointBumpInit() {
	if s.cfg.Mode != ModeBumpOnly {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.canFastResetEpochLocked() {
		if s.nurserySlabChunks > 0 || s.nurseryNoPtrSlabChunks > 0 {
			s.resetBumpLocked()
		}
		return
	}
	if s.RootTable.NurseryRootCount != 0 {
		return
	}
	c := s.Engine.Cage
	if len(s.bumpSlabs) > 0 {
		for _, sl := range s.bumpSlabs {
			start := c.ChunkAddr(sl.chunk)
			sl.pinnedStart = start
			sl.pinnedEnd = start + uintptr(sl.chunks)*cage.ChunkSize
			s.bumpPinnedPtrSlabs = append(s.bumpPinnedPtrSlabs, sl)
		}
		s.bumpSlabs = s.bumpSlabs[:0]
	}
	if len(s.bumpNoPtrSlabs) > 0 {
		s.bumpPinnedNoPtrSlabs = append(s.bumpPinnedNoPtrSlabs, s.bumpNoPtrSlabs...)
		s.bumpNoPtrSlabs = s.bumpNoPtrSlabs[:0]
	}
	if s.nurserySlabChunks > 0 && s.Ctx.AllocPtr > s.bumpFloor {
		// Align bumpFloor up to a 512-byte card boundary so pinned objects
		// (< bumpFloor) never share a card with future ephemeral allocations.
		rounded := (s.Ctx.AllocPtr + cage.CardSize - 1) &^ (cage.CardSize - 1)
		if rounded > s.nurserySlabEnd {
			rounded = s.nurserySlabEnd
		}
		s.bumpFloor = rounded
		s.Ctx.AllocPtr = rounded
	}
	if s.nurseryNoPtrSlabChunks > 0 && s.Ctx.NoPtrAllocPtr > s.bumpNoPtrFloor {
		s.bumpNoPtrFloor = s.Ctx.NoPtrAllocPtr
	}
	hasPinnedPtr := len(s.bumpPinnedPtrSlabs) > 0 || (s.nurserySlabChunks > 0 && s.bumpFloor > s.nurserySlabStart)
	if hasPinnedPtr {
		s.setBarrierHasTenured()
		for i := range s.bumpPinnedPtrSlabs {
			sl := &s.bumpPinnedPtrSlabs[i]
			sl.pinnedStart = c.ChunkAddr(sl.chunk)
			sl.pinnedEnd = sl.pinnedStart + uintptr(sl.chunks)*cage.ChunkSize
			clear(c.RangeCards(sl.pinnedStart, sl.pinnedEnd))
		}
		if s.nurserySlabChunks > 0 && s.bumpFloor > s.nurserySlabStart {
			clear(c.RangeCards(s.nurserySlabStart, s.bumpFloor))
		}
	}
	for _, los := range s.losList {
		if los.PointerFree == 0 {
			clear(c.ExtentCards(los.ChunkIdx, los.NumChunks))
		}
	}
	for _, blk := range s.tenuredBlocks {
		clear(c.ChunkCards(blk.ChunkIdx))
	}
	s.Ctx.DirtyGlobals = 0
	s.verifyIfEnabled("after CheckpointBumpInit")
}

// Stats returns a snapshot of Store statistics.
func (s *Store) TenuredLiveBytes() uint64 { return s.tenuredLiveBytes }

// EnterNative acquires Store.mu for the duration of a native Wasm invocation
// (Invariant 12). Paired with LeaveNative. In single-threaded ModeSluice /
// ModeSTW / ModeBumpOnly (no background worker goroutines), avoids mutex traffic.
func (s *Store) EnterNative() {
	if s.cfg.Mode != ModeDredge {
		s.state = StateRunning
		s.nativeHeld.Store(true)
		return
	}
	if !s.workerScheduled.Load() && s.warmPoolLen.Load() <= int32(s.cfg.WarmFloorBlocks) && !s.nurseryAdapted.Load() {
		s.nativeHeld.Store(true)
		if !s.workerScheduled.Load() && s.warmPoolLen.Load() <= int32(s.cfg.WarmFloorBlocks) && !s.nurseryAdapted.Load() {
			s.state = StateRunning
			s.nativeFastUnlocked = true
			return
		}
		s.nativeHeld.Store(false)
	}
	s.EnterRunning()
	s.nativeFastUnlocked = false
}

// ensureNativeMuLocked upgrades a lock-free ModeDredge EnterNative() frame to
// hold s.mu before enabling any background worker or warm-pool decay activity.
func (s *Store) ensureNativeMuLocked() {
	if s.nativeFastUnlocked {
		s.mu.Lock()
		s.muHeldByMutator = true
		s.nativeFastUnlocked = false
	}
}

// LeaveNative releases Store.mu after a native Wasm invocation exits.
func (s *Store) LeaveNative() {
	if s.cfg.Mode != ModeDredge {
		s.nativeHeld.Store(false)
		s.state = StateIdle
		return
	}
	if s.nativeFastUnlocked {
		s.nativeFastUnlocked = false
		s.nativeHeld.Store(false)
		s.state = StateIdle
		return
	}
	s.LeaveRunning()
}

// LeaveNativeCleanBoundary releases Store.mu after a top-level Wasm invocation
// with strictly numeric (non-reference) results exits and the Wasm stack is
// empty. When the nursery is at least half full and no tenured card, global,
// or host root references the nursery (verified by canFastResetEpochLocked,
// Section 5.2), it performs an O(1) nursery reset before releasing the lock.
func (s *Store) LeaveNativeCleanBoundary() {
	if s.cfg.Mode == ModeBumpOnly {
		if (s.nurserySlabChunks > 0 || s.nurseryNoPtrSlabChunks > 0) && s.canFastResetEpochLocked() {
			s.Stats.EpochResetsFast++
			if len(s.bumpSlabs) == 0 && len(s.bumpNoPtrSlabs) == 0 {
				if s.nurserySlabChunks > 0 {
					s.Ctx.AllocPtr = s.bumpFloor
				}
				if s.nurseryNoPtrSlabChunks > 0 {
					s.Ctx.NoPtrAllocPtr = s.bumpNoPtrFloor
				}
			} else {
				s.resetBumpLocked()
			}
			s.verifyIfEnabled("after LeaveNativeCleanBoundary")
		}
		s.nativeHeld.Store(false)
		s.state = StateIdle
		return
	}
	if (s.cfg.Mode == ModeSluice || s.cfg.Mode == ModeDredge) && !s.cycleActive {
		hasNursery := len(s.nurseryBlocks) > 0 || len(s.nurseryNoPtrBlocks) > 0 || s.nurserySlabChunks > 0 || s.nurseryNoPtrSlabChunks > 0
		if hasNursery && s.canFastResetEpochLocked() {
			s.Stats.EpochResetsFast++
			if !s.nurseryWantGrow && !s.nurseryNoPtrWantGrow && len(s.nurseryBlocks) == 0 && len(s.nurseryNoPtrBlocks) == 0 {
				// Fast L1-hot in-place rewind of contiguous nursery slabs: zero
				// warmPool churn, zero time.Now(), zero PublishChunks fences, and
				// zero allocNurserySlow traps!
				if s.nurserySlabChunks > 0 {
					s.Ctx.AllocPtr = s.nurserySlabStart
				}
				if s.nurseryNoPtrSlabChunks > 0 {
					s.Ctx.NoPtrAllocPtr = s.nurseryNoPtrSlabStart
				}
			} else if !s.nurseryWantGrow && !s.nurseryNoPtrWantGrow && len(s.nurseryBlocks) <= 1 && len(s.nurseryNoPtrBlocks) <= 1 && s.nurserySlabChunks == 0 && s.nurseryNoPtrSlabChunks == 0 {
				if s.curNursery != nil {
					s.Ctx.AllocPtr = cage.BlockPayloadStart(s.curNursery)
				}
				if s.curNurseryNoPtr != nil {
					s.Ctx.NoPtrAllocPtr = cage.BlockPayloadStart(s.curNurseryNoPtr)
				}
			} else {
				// If a single request spilled across multiple nursery blocks,
				// promote directly to a contiguous nursery slab sized to fit so
				// subsequent requests take the O(1) in-place rewind with zero
				// allocNurserySlow / warmPool churn.
				if s.nurserySlabChunks == 0 && len(s.nurseryBlocks) > 1 {
					target := uint32(min(maxNurserySlabChunks, max(2, len(s.nurseryBlocks))))
					if start, end, chunk, err := s.Engine.Cage.AllocNurserySlab(s.currentCycle, target); err == nil {
						s.nurserySlabStart = start
						s.nurserySlabEnd = end
						s.nurserySlabChunk = chunk
						s.nurserySlabChunks = target
					}
				}
				if s.nurseryNoPtrSlabChunks == 0 && len(s.nurseryNoPtrBlocks) > 1 {
					target := uint32(min(maxNurserySlabChunks, max(2, len(s.nurseryNoPtrBlocks))))
					if start, end, chunk, err := s.Engine.Cage.AllocNurserySlab(s.currentCycle, target); err == nil {
						s.nurseryNoPtrSlabStart = start
						s.nurseryNoPtrSlabEnd = end
						s.nurseryNoPtrSlabChunk = chunk
						s.nurseryNoPtrSlabChunks = target
					}
				}
				s.resetNurseryLocked()
			}
			s.verifyIfEnabled("after LeaveNativeCleanBoundary")
		}
	}
	s.LeaveNative()
}

// IsNativeHeld reports whether the current mutator already owns the Store
// execution lock (via EnterNative, EnterRunning, or lock-free ModeDredge fast
// entry). Returns false while Parked in a host callback.
func (s *Store) IsNativeHeld() bool {
	return s.nativeHeld.Load()
}

// EnterRunning acquires Store.mu and transitions the Store into StateRunning.
func (s *Store) EnterRunning() {
	s.mu.Lock()
	for s.handshakeActive {
		s.handshakeCond.Wait()
	}
	s.muHeldByMutator = true
	s.state = StateRunning
	s.nativeHeld.Store(true)
}

// LeaveRunning transitions the Store back to StateIdle and releases Store.mu.
func (s *Store) LeaveRunning() {
	s.nativeHeld.Store(false)
	s.muHeldByMutator = false
	s.state = StateIdle
	s.mu.Unlock()
}

// ParkForHostCall transitions a Running Store to StateParked and releases
// Store.mu so an DREDGE worker can execute handshakes while the mutator is
// blocked inside a Go host import (Section 3.7).
func (s *Store) ParkForHostCall() {
	s.state = StateParked
	s.nativeHeld.Store(false)
	if s.cfg.Mode != ModeDredge {
		return
	}
	if s.nativeFastUnlocked {
		s.nativeFastUnlocked = false
		return
	}
	s.muHeldByMutator = false
	s.mu.Unlock()
}

// UnparkFromHostCall re-acquires Store.mu after a Go host import returns,
// waits if a handshake is in progress, and transitions back to StateRunning.
func (s *Store) UnparkFromHostCall() {
	if s.cfg.Mode != ModeDredge {
		s.state = StateRunning
		s.nativeHeld.Store(true)
		return
	}
	s.mu.Lock()
	for s.handshakeActive {
		s.handshakeCond.Wait()
	}
	s.muHeldByMutator = true
	s.state = StateRunning
	s.nativeHeld.Store(true)
}

// CheckSafepoint is called by the mutator when MutatorCtx.Poll != 0.
// Caller holds s.mu (StateRunning). Releases s.mu while the worker executes
// the requested handshake, then re-acquires s.mu.
func (s *Store) CheckSafepoint() {
	if atomic.LoadUint32(&s.Ctx.Poll) == 0 {
		return
	}
	// Release s.mu and yield briefly so a concurrent DREDGE worker completing
	// a microsecond-scale handshake avoids an OS condvar park/unpark round-trip.
	s.state = StateParked
	s.mu.Unlock()
	for spin := 0; spin < 64 && atomic.LoadUint32(&s.Ctx.Poll) != 0; spin++ {
		runtime.Gosched()
	}
	s.mu.Lock()
	for atomic.LoadUint32(&s.Ctx.Poll) != 0 || s.handshakeActive {
		s.state = StateParked
		s.handshakeCond.Wait()
	}
	s.state = StateRunning
}

// runHandshake is called by an DREDGE worker to execute fn atomically with
// respect to the Store (works identically for Running, Parked, and Idle Stores).
func (s *Store) runHandshake(fn func()) {
	atomic.StoreUint32(&s.Ctx.Poll, 1)
	// Also zero nursery bump limits so JIT inline allocators trap into the
	// slow path (and CheckSafepoint) with zero extra Poll-load instructions.
	atomic.StoreUintptr(&s.Ctx.AllocLimit, 0)
	atomic.StoreUintptr(&s.Ctx.NoPtrLimit, 0)
	s.mu.Lock()
	s.handshakeActive = true
	fn()
	if s.curNursery != nil {
		atomic.StoreUintptr(&s.Ctx.AllocLimit, cage.BlockEnd(s.curNursery))
	} else if s.nurserySlabEnd != 0 {
		atomic.StoreUintptr(&s.Ctx.AllocLimit, s.nurserySlabEnd)
	}
	if s.curNurseryNoPtr != nil {
		atomic.StoreUintptr(&s.Ctx.NoPtrLimit, cage.BlockEnd(s.curNurseryNoPtr))
	} else if s.nurseryNoPtrSlabEnd != 0 {
		atomic.StoreUintptr(&s.Ctx.NoPtrLimit, s.nurseryNoPtrSlabEnd)
	}
	s.handshakeActive = false
	atomic.StoreUint32(&s.Ctx.Poll, 0)
	s.handshakeCond.Broadcast()
	s.mu.Unlock()
}

// RegisterGlobalRoot registers a mutable reference global slot on the Store.
func (s *Store) RegisterGlobalRoot(slot *types.WasmRef) {
	s.globalRoots = append(s.globalRoots, slot)
}

// RegisterTableRoot registers an instance table's backing-array WasmRef slot.
func (s *Store) RegisterTableRoot(slot *types.WasmRef) {
	s.tableRoots = append(s.tableRoots, slot)
}

// RegisterSegmentRoot registers a passive reference element segment's WasmRef slot.
func (s *Store) RegisterSegmentRoot(slot *types.WasmRef) {
	s.segmentRoots = append(s.segmentRoots, slot)
}

// RegisterRootSource adds a dynamic root walker (e.g., active Wasm stack)
// using copy-on-write publication so concurrent VisitRoots never races.
func (s *Store) RegisterRootSource(src RootSource) {
	s.extraRootsMu.Lock()
	var next []RootSource
	if cur := s.extraRoots.Load(); cur != nil {
		next = make([]RootSource, len(*cur)+1)
		copy(next, *cur)
		next[len(*cur)] = src
	} else {
		next = []RootSource{src}
	}
	s.extraRoots.Store(&next)
	s.extraRootsMu.Unlock()
}

// ClearRootSources removes all dynamic root sources.
func (s *Store) ClearRootSources() {
	s.extraRootsMu.Lock()
	s.extraRoots.Store(nil)
	s.extraRootsMu.Unlock()
}

// SetPendingResultRoots installs raw WasmRef return values onto Store.VisitRoots
// before releasing Store.mu so concurrent DREDGE cycles mark and relocate them
// until the host boundary translates them into permanent GCRef tokens.
func (s *Store) SetPendingResultRoots(refs []types.WasmRef) {
	s.pendingResultRoots = append(s.pendingResultRoots[:0], refs...)
}

// GetPendingResultRoot returns the current (possibly GC-relocated) pending result ref,
// and false if no pending result root was captured at index i.
func (s *Store) GetPendingResultRoot(i int) (types.WasmRef, bool) {
	if i < 0 || i >= len(s.pendingResultRoots) {
		return types.NullRef, false
	}
	return s.pendingResultRoots[i], true
}

// ClearPendingResultRoots drops the temporary pending result roots after egress translation.
func (s *Store) ClearPendingResultRoots() {
	s.pendingResultRoots = s.pendingResultRoots[:0]
}

// VisitRoots is the SINGLE canonical root iterator (Invariant 7) covering
// Wasm stacks, globals, WasmRootTable, instance table refs, and live passive
// reference element segments. If includeImmutableSegments is false (Minor GC),
// pretenured immutable segments are skipped for young refs (Section 5.1).
func (s *Store) VisitRoots(includeImmutableSegments bool, fn func(slot *types.WasmRef)) {
	if p := s.extraRoots.Load(); p != nil {
		for _, src := range *p {
			if src != nil {
				src(fn)
			}
		}
	}
	for _, g := range s.globalRoots {
		if g != nil {
			fn(g)
		}
	}
	for i := range s.pendingResultRoots {
		fn(&s.pendingResultRoots[i])
	}
	s.RootTable.Visit(fn)
	for _, t := range s.tableRoots {
		if t != nil {
			fn(t)
		}
	}
	if includeImmutableSegments {
		for _, seg := range s.segmentRoots {
			if seg != nil {
				fn(seg)
			}
		}
	}
}

// IsNurseryRef reports whether ref currently points into a Nursery chunk.
func (s *Store) IsNurseryRef(ref types.WasmRef) bool {
	if !types.IsHeapRef(ref) {
		return false
	}
	addr := s.Engine.Cage.RefToAddr(ref)
	return cage.EntryKind(s.Engine.Cage.LookupAddr(addr)) == cage.ChunkNursery
}

// PushRoot registers a Go-held WasmRef in WasmRootTable, tracking NurseryRootCount.
func (s *Store) PushRoot(ref types.WasmRef) roots.RootHandle {
	return s.RootTable.Push(ref, s.IsNurseryRef(ref))
}

// PopRoot releases a Go-held WasmRef from WasmRootTable.
func (s *Store) PopRoot(h roots.RootHandle) bool {
	ref, ok := s.RootTable.Get(h)
	if !ok {
		return false
	}
	return s.RootTable.Pop(h, s.IsNurseryRef(ref))
}

// NewExternVal allocates an ExternValTable handle (respecting MarkActive == 1).
func (s *Store) NewExternVal(val any) types.WasmRef {
	return s.ensureExternTab().Alloc(val, s.Ctx.MarkActive != 0)
}

// GetExternVal retrieves the Go value for an ExternVal WasmRef.
func (s *Store) GetExternVal(ref types.WasmRef) (any, bool) {
	et := s.externTab.Load()
	if et == nil {
		return nil, false
	}
	return et.Get(ref)
}

// TouchExternVal marks an existing ExternValTable handle if SATB marking is
// active (required whenever deduplicating or re-issuing a live handle during a
// major cycle).
func (s *Store) TouchExternVal(ref types.WasmRef) {
	if s.Ctx.MarkActive != 0 {
		if et := s.externTab.Load(); et != nil {
			et.Mark(ref)
		}
	}
}

// --- SATB Helpers ---

func (s *Store) installFreshSATBChunk() {
	ch := s.ensureSATBQueue().getChunk()
	s.satbLocal = ch
	s.Ctx.SATBCur = ch.startPtr()
	s.Ctx.SATBEnd = ch.endPtr()
}

// LogSATB logs oldVal into the mutator's local SATB buffer if MarkActive != 0.
func (s *Store) LogSATB(oldVal types.WasmRef) {
	if s.Ctx.MarkActive == 0 {
		return
	}
	if !types.IsHeapRef(oldVal) && !types.IsExternVal(oldVal) {
		return
	}
	if s.satbLocal == nil || s.Ctx.SATBCur >= s.Ctx.SATBEnd {
		s.FlushSATBLocal()
	}
	idx := int((s.Ctx.SATBCur - s.satbLocal.startPtr()) / unsafe.Sizeof(types.WasmRef(0)))
	s.satbLocal.buf[idx] = oldVal
	s.Ctx.SATBCur += unsafe.Sizeof(types.WasmRef(0))
}

// FlushSATBLocal pushes any written entries in s.satbLocal onto the SPSC ring
// and installs a fresh local chunk.
func (s *Store) FlushSATBLocal() bool {
	if s.satbLocal == nil {
		s.installFreshSATBChunk()
		return false
	}
	written := int((s.Ctx.SATBCur - s.satbLocal.startPtr()) / unsafe.Sizeof(types.WasmRef(0)))
	if written <= 0 {
		return false
	}
	s.satbLocal.len = written
	s.ensureSATBQueue().push(s.satbLocal)
	s.installFreshSATBChunk()
	return true
}

// --- Card Marking & Write Barriers (Invariant 6) ---

// MarkSlotCard sets both MinorDirty and CycleDirty (0x03) on the card for slotAddr.
func (s *Store) MarkSlotCard(slotAddr uintptr) {
	cardAddr := s.Engine.Cage.CardAddr(slotAddr)
	*(*byte)(cage.Ptr(cardAddr)) = cage.CardBothDirty
}

// MarkRangeCards sets 0x03 on all cards covering [startAddr, endAddr) and
// marks CycleTouched on the owning block/LOS if needed.
func (s *Store) MarkRangeCards(startAddr, endAddr uintptr) {
	if endAddr <= startAddr {
		return
	}
	c := s.Engine.Cage
	firstCard := c.CardAddr(startAddr)
	lastCard := c.CardAddr(endAddr - 1)
	for p := firstCard; p <= lastCard; p++ {
		*(*byte)(cage.Ptr(p)) = cage.CardBothDirty
	}
}

// CycleActive reports whether a major GC cycle is currently active.
func (s *Store) CycleActive() bool { return s.cycleActive }

// WriteRefSlot performs the full write barrier (SATB oldVal + store + dual-bit
// card mark) for any heap slot write (struct.set, array.set, table.set, host API).
func (s *Store) WriteRefSlot(slotAddr uintptr, newVal types.WasmRef) {
	slot := (*types.WasmRef)(cage.Ptr(slotAddr))
	if s.Ctx.MarkActive != 0 {
		s.LogSATB(*slot)
	}
	*slot = newVal
	if s.Ctx.BarrierFlags != 0 && (!s.pretenureAlloc || s.cycleActive || s.IsNurseryRef(newVal)) {
		s.MarkSlotCard(slotAddr)
	}
}

// WriteGlobalRef performs the global.set barrier (SATB oldVal + store + DirtyGlobals=1).
func (s *Store) WriteGlobalRef(globalSlot *types.WasmRef, newVal types.WasmRef) {
	if s.Ctx.MarkActive != 0 {
		s.LogSATB(*globalSlot)
	}
	*globalSlot = newVal
	s.Ctx.DirtyGlobals = 1
}

// --- Warm Pool & Decay ---

func (s *Store) setBarrierHasTenured() {
	if atomic.LoadUint32(&s.Ctx.BarrierFlags)&1 != 0 {
		return
	}
	for {
		old := atomic.LoadUint32(&s.Ctx.BarrierFlags)
		if old&1 != 0 || atomic.CompareAndSwapUint32(&s.Ctx.BarrierFlags, old, old|1) {
			return
		}
	}
}

func (s *Store) setBarrierMarkActive(active bool) {
	for {
		old := atomic.LoadUint32(&s.Ctx.BarrierFlags)
		var next uint32
		if active {
			next = old | 2
		} else {
			next = old &^ 2
		}
		if old == next || atomic.CompareAndSwapUint32(&s.Ctx.BarrierFlags, old, next) {
			return
		}
	}
}

func (s *Store) allocBlockFromWarmOrCage(allocCycle uint64, kind cage.ChunkKind) (*cage.BlockHeader, error) {
	if kind == cage.ChunkTenured {
		s.setBarrierHasTenured()
	}
	if n := len(s.warmPool); n > 0 {
		hdr := s.warmPool[n-1]
		s.warmPool = s.warmPool[:n-1]
		s.warmPoolLen.Store(int32(n - 1))
		idx := hdr.ChunkIdx
		if kind == cage.ChunkNursery {
			// Copying nursery chunks never use AllocBits, MarkBits, ScannedBits,
			// LineMarks, or ChunkCards; avoid a 2 KiB memmove on every refill.
			hdr.StoreID = s.ID
			hdr.Kind = kind
			hdr.CycleTouched = 0
			hdr.InScanQueue = 0
			hdr.IsEvacCandidate = 0
			hdr.EvacAbort = 0
			hdr.Next = nil
			hdr.ScanNext = nil
		} else {
			*hdr = cage.BlockHeader{
				ChunkIdx: idx,
				StoreID:  s.ID,
				Kind:     kind,
			}
			clear(s.Engine.Cage.ChunkCards(idx))
		}
		s.Engine.Cage.PublishChunk(idx, allocCycle, kind)
		return hdr, nil
	}
	return s.Engine.Cage.AllocBlock(s.ID, allocCycle, kind)
}

func (s *Store) returnBlockToWarmPool(hdr *cage.BlockHeader, nowNano int64) {
	if hdr == nil {
		return
	}
	if len(s.warmPool) >= s.cfg.WarmFloorBlocks {
		s.ensureNativeMuLocked()
	}
	hdr.Next = nil
	hdr.ScanNext = nil
	hdr.IdleSince = nowNano
	s.warmPool = append(s.warmPool, hdr)
	s.warmPoolLen.Store(int32(len(s.warmPool)))
}

// decayWarmPoolLocked decommits idle excess blocks above WarmFloorBlocks whose
// IdleSince is older than DecayWindow. Caller holds s.mu.
func (s *Store) decayWarmPoolLocked(nowNano int64, maxDecommit int) int {
	if s.cycleActive {
		return 0
	}
	excess := len(s.warmPool) - s.cfg.WarmFloorBlocks
	if excess <= 0 {
		return 0
	}
	cutoff := nowNano - s.cfg.DecayWindow.Nanoseconds()
	decommitted := 0
	kept := s.warmPool[:0]
	for _, b := range s.warmPool {
		if excess > 0 && decommitted < maxDecommit && b.IdleSince > 0 && b.IdleSince <= cutoff {
			s.Engine.Cage.DecommitBlock(b)
			s.Stats.BlocksDecommitted++
			excess--
			decommitted++
		} else {
			kept = append(kept, b)
		}
	}
	s.warmPool = kept
	s.warmPoolLen.Store(int32(len(kept)))
	return decommitted
}

func (s *Store) storeNurseryLimit(dst *uintptr, end uintptr) {
	if atomic.LoadUint32(&s.Ctx.Poll) != 0 {
		atomic.StoreUintptr(dst, 0)
		return
	}
	atomic.StoreUintptr(dst, end)
	if atomic.LoadUint32(&s.Ctx.Poll) != 0 {
		atomic.StoreUintptr(dst, 0)
	}
}

func (s *Store) tryDecayWarmPool(nowNano int64) {
	if s.warmPoolLen.Load() <= int32(s.cfg.WarmFloorBlocks) && !s.nurseryAdapted.Load() {
		return
	}
	if !s.mu.TryLock() {
		return
	}
	defer s.mu.Unlock()
	if s.closed.Load() || s.nativeHeld.Load() || s.cycleActive || (s.warmPoolLen.Load() <= int32(s.cfg.WarmFloorBlocks) && !s.nurseryAdapted.Load()) {
		return
	}
	s.decayWarmPoolLocked(nowNano, 64)
	if s.nurseryAdapted.Load() && s.state == StateIdle && s.isNurseryEmptyLocked() {
		if s.nurserySlabChunks > 32 {
			if start, end, chunk, err := s.Engine.Cage.AllocNurserySlab(s.currentCycle, 32); err == nil {
				s.Engine.Cage.FreeNurserySlab(s.nurserySlabChunk, s.nurserySlabChunks)
				s.nurserySlabStart = start
				s.nurserySlabEnd = end
				s.nurserySlabChunk = chunk
				s.nurserySlabChunks = 32
				s.Ctx.AllocPtr = start
				s.storeNurseryLimit(&s.Ctx.AllocLimit, end)
			}
		}
		if s.nurseryNoPtrSlabChunks > 32 {
			if start, end, chunk, err := s.Engine.Cage.AllocNurserySlab(s.currentCycle, 32); err == nil {
				s.Engine.Cage.FreeNurserySlab(s.nurseryNoPtrSlabChunk, s.nurseryNoPtrSlabChunks)
				s.nurseryNoPtrSlabStart = start
				s.nurseryNoPtrSlabEnd = end
				s.nurseryNoPtrSlabChunk = chunk
				s.nurseryNoPtrSlabChunks = 32
				s.Ctx.NoPtrAllocPtr = start
				s.storeNurseryLimit(&s.Ctx.NoPtrLimit, end)
			}
		}
		s.cfg.NurseryBlocks = 32
		s.nurseryAdapted.Store(false)
	}
}

// --- Allocation Fast & Slow Paths ---

// AllocStruct allocates a zero-initialized struct (or exception package) of typeID.
func (s *Store) AllocStruct(typeID types.TypeID) (types.WasmRef, error) {
	desc := s.Engine.Registry.Lookup(typeID)
	if desc == nil {
		return types.NullRef, cage.ErrInvalidSize
	}
	return s.allocObject(desc, desc.Size, 0, false)
}

// AllocStructRaw allocates a struct (or exception package) of typeID without
// zeroing its field payload (only the 4-byte header is initialized). Callers
// must initialize every field before any GC.
func (s *Store) AllocStructRaw(typeID types.TypeID) (types.WasmRef, error) {
	desc := s.Engine.Registry.Lookup(typeID)
	if desc == nil {
		return types.NullRef, cage.ErrInvalidSize
	}
	return s.allocObjectRaw(desc, desc.Size, 0, false, false)
}

// AllocArray allocates a zero-initialized array of typeID with length elements.
func (s *Store) AllocArray(typeID types.TypeID, length uint32) (types.WasmRef, error) {
	desc := s.Engine.Registry.Lookup(typeID)
	if desc == nil || !desc.IsArray() {
		return types.NullRef, cage.ErrInvalidSize
	}
	size, ok := desc.ObjectSizeChecked(length)
	if !ok {
		return types.NullRef, cage.ErrInvalidSize
	}
	return s.allocObject(desc, size, length, false)
}

// AllocArrayRaw allocates an array of typeID with length elements without
// zeroing the element payload (header, length, and trailing alignment padding
// are initialized). Callers must overwrite all length elements before any GC.
func (s *Store) AllocArrayRaw(typeID types.TypeID, length uint32) (types.WasmRef, error) {
	desc := s.Engine.Registry.Lookup(typeID)
	if desc == nil || !desc.IsArray() {
		return types.NullRef, cage.ErrInvalidSize
	}
	size, ok := desc.ObjectSizeChecked(length)
	if !ok {
		return types.NullRef, cage.ErrInvalidSize
	}
	return s.allocObjectRaw(desc, size, length, false, false)
}

// AllocPretenuredArray allocates a pretenured array directly into tenured space
// (or LOS if > 8192 B), used for tables, passive element segments, and
// instantiation-time constant expressions (Section 3.6).
func (s *Store) AllocPretenuredArray(typeID types.TypeID, length uint32) (types.WasmRef, error) {
	desc := s.Engine.Registry.Lookup(typeID)
	if desc == nil || !desc.IsArray() {
		return types.NullRef, cage.ErrInvalidSize
	}
	size, ok := desc.ObjectSizeChecked(length)
	if !ok {
		return types.NullRef, cage.ErrInvalidSize
	}
	return s.allocObject(desc, size, length, true)
}

// AllocPretenuredStruct allocates a pretenured struct directly into tenured
// space (used for instantiation-time constant expressions, Section 3.6).
func (s *Store) AllocPretenuredStruct(typeID types.TypeID) (types.WasmRef, error) {
	desc := s.Engine.Registry.Lookup(typeID)
	if desc == nil {
		return types.NullRef, cage.ErrInvalidSize
	}
	return s.allocObject(desc, desc.Size, 0, true)
}

type bumpSlab struct {
	chunk       uint32
	chunks      uint32
	pinnedStart uintptr // pinned card range start (bumpPinnedPtrSlabs only)
	pinnedEnd   uintptr // pinned card range end (bumpPinnedPtrSlabs only)
}

const (
	maxBumpSlabChunks  = 256     // 8 MiB max single contiguous bump slab
	maxBumpInlineBytes = 4 << 20 // 4 MiB max bump-inline object in ModeBumpOnly
)

func (s *Store) allocObject(desc *types.TypeDesc, size, arrayLen uint32, pretenured bool) (types.WasmRef, error) {
	return s.allocObjectRaw(desc, size, arrayLen, pretenured, true)
}

func (s *Store) allocObjectRaw(desc *types.TypeDesc, size, arrayLen uint32, pretenured, zeroPayload bool) (types.WasmRef, error) {
	if s.pretenureAlloc {
		pretenured = true
	}
	ptrFree := desc.IsPointerFree()
	size = types.Align8(size)

	// SLUICE incremental pacing on allocation slow/go paths.
	if s.cfg.Mode == ModeSluice && s.Ctx.MarkActive != 0 {
		s.epochPaceWork(size)
	}

	// Large Object Space (> 8192 B): direct allocation in 32 KiB-aligned LOS extent.
	// ModeBumpOnly allocates non-pretenured objects up to 4 MiB directly from its
	// contiguous bump slab to avoid LOS mprotect/header/barrier overhead.
	if size > cage.MaxSmallObject && (pretenured || s.cfg.Mode != ModeBumpOnly || size > maxBumpInlineBytes) {
		return s.allocLOSObject(desc, size, arrayLen)
	}

	// Pretenured small object (tables, passive segments, const-exprs).
	if pretenured {
		return s.allocTenuredSmall(desc, size, arrayLen)
	}

	// Fast bump in nursery / bump arena.
	var addr uintptr
	if ptrFree {
		lim := atomic.LoadUintptr(&s.Ctx.NoPtrLimit)
		if s.Ctx.NoPtrAllocPtr+uintptr(size) <= lim {
			addr = s.Ctx.NoPtrAllocPtr
			s.Ctx.NoPtrAllocPtr += uintptr(size)
		}
	} else {
		lim := atomic.LoadUintptr(&s.Ctx.AllocLimit)
		if s.Ctx.AllocPtr+uintptr(size) <= lim {
			addr = s.Ctx.AllocPtr
			s.Ctx.AllocPtr += uintptr(size)
		}
	}

	if addr == 0 {
		var err error
		if s.cfg.Mode == ModeBumpOnly {
			addr, err = s.allocBumpSlow(size, ptrFree)
		} else {
			addr, err = s.allocNurserySlow(size, ptrFree)
		}
		if err != nil {
			return types.NullRef, err
		}
	}

	if zeroPayload {
		s.initObjectAt(addr, desc, size, arrayLen, false, true)
	} else {
		*(*uint32)(cage.Ptr(addr)) = desc.HeaderWord
		if desc.IsArray() {
			*(*uint32)(cage.Ptr(addr + types.ArrayLengthOffset)) = arrayLen
			payloadEnd := types.ArrayPayloadOffset + uintptr(arrayLen)*uintptr(desc.ElemSize)
			for p := payloadEnd; p < uintptr(size); p++ {
				*(*byte)(cage.Ptr(addr + p)) = 0
			}
		}
	}
	s.Stats.BytesAllocated += uint64(size)
	return s.Engine.Cage.AddrToRef(addr), nil
}

// allocBumpSlow grows ModeBumpOnly's contiguous bump arena geometrically
// (64 KiB -> 128 KiB -> ... -> 8 MiB) without per-block metadata headers or GC.
func (s *Store) allocBumpSlow(size uint32, ptrFree bool) (uintptr, error) {
	need := uint32((uint64(size) + cage.ChunkSize - 1) >> cage.ChunkShift)
	if need == 0 {
		need = 1
	}
	var curChunks uint32
	if ptrFree {
		curChunks = s.nurseryNoPtrSlabChunks
	} else {
		curChunks = s.nurserySlabChunks
	}
	var n uint32
	if curChunks == 0 {
		n = 2 // 64 KiB initial demand-paged bump slab
		if s.cfg.nurseryExplicit && s.cfg.NurseryBlocks > 0 {
			n = uint32(min(maxBumpSlabChunks, s.cfg.NurseryBlocks))
		}
	} else {
		n = min(uint32(maxBumpSlabChunks), curChunks*2)
	}
	if n < need {
		n = need
	}
	start, end, chunk, err := s.Engine.Cage.AllocNurserySlab(s.currentCycle, n)
	if err != nil {
		return 0, err
	}
	if curChunks > 0 {
		if ptrFree {
			if s.bumpNoPtrFloor > s.nurseryNoPtrSlabStart {
				s.bumpPinnedNoPtrSlabs = append(s.bumpPinnedNoPtrSlabs, bumpSlab{chunk: s.nurseryNoPtrSlabChunk, chunks: curChunks})
			} else {
				s.bumpNoPtrSlabs = append(s.bumpNoPtrSlabs, bumpSlab{chunk: s.nurseryNoPtrSlabChunk, chunks: curChunks})
			}
		} else {
			if s.bumpFloor > s.nurserySlabStart {
				s.bumpPinnedPtrSlabs = append(s.bumpPinnedPtrSlabs, bumpSlab{
					chunk:       s.nurserySlabChunk,
					chunks:      curChunks,
					pinnedStart: s.nurserySlabStart,
					pinnedEnd:   s.bumpFloor,
				})
			} else {
				s.bumpSlabs = append(s.bumpSlabs, bumpSlab{chunk: s.nurserySlabChunk, chunks: curChunks})
			}
		}
	}
	if ptrFree {
		s.nurseryNoPtrSlabStart = start
		s.nurseryNoPtrSlabEnd = end
		s.nurseryNoPtrSlabChunk = chunk
		s.nurseryNoPtrSlabChunks = n
		s.bumpNoPtrFloor = start
		s.Ctx.NoPtrAllocPtr = start + uintptr(size)
		atomic.StoreUintptr(&s.Ctx.NoPtrLimit, end)
	} else {
		s.nurserySlabStart = start
		s.nurserySlabEnd = end
		s.nurserySlabChunk = chunk
		s.nurserySlabChunks = n
		s.bumpFloor = start
		s.Ctx.AllocPtr = start + uintptr(size)
		atomic.StoreUintptr(&s.Ctx.AllocLimit, end)
	}
	return start, nil
}

// resetBumpLocked rewinds ModeBumpOnly's bump arena at a clean request boundary.
// If the prior request spilled into overflow slabs, it consolidates into one
// warm contiguous slab (up to 8 MiB) so subsequent requests run with zero traps.
func (s *Store) resetBumpLocked() {
	c := s.Engine.Cage
	if s.nurserySlabChunks > 0 {
		if len(s.bumpSlabs) > 0 {
			total := s.nurserySlabChunks
			for _, sl := range s.bumpSlabs {
				total += sl.chunks
			}
			target := min(uint32(maxBumpSlabChunks), total)
			oldChunk, oldChunks := s.nurserySlabChunk, s.nurserySlabChunks
			if target > oldChunks && s.bumpFloor == s.nurserySlabStart {
				if start, end, chunk, err := c.AllocNurserySlab(s.currentCycle, target); err == nil {
					c.FreeNurserySlab(oldChunk, oldChunks)
					s.nurserySlabStart = start
					s.nurserySlabEnd = end
					s.nurserySlabChunk = chunk
					s.nurserySlabChunks = target
					s.bumpFloor = start
				}
			}
			for _, sl := range s.bumpSlabs {
				c.FreeNurserySlab(sl.chunk, sl.chunks)
			}
			s.bumpSlabs = s.bumpSlabs[:0]
		}
		s.Ctx.AllocPtr = s.bumpFloor
		atomic.StoreUintptr(&s.Ctx.AllocLimit, s.nurserySlabEnd)
	}
	if s.nurseryNoPtrSlabChunks > 0 {
		if len(s.bumpNoPtrSlabs) > 0 {
			total := s.nurseryNoPtrSlabChunks
			for _, sl := range s.bumpNoPtrSlabs {
				total += sl.chunks
			}
			target := min(uint32(maxBumpSlabChunks), total)
			oldChunk, oldChunks := s.nurseryNoPtrSlabChunk, s.nurseryNoPtrSlabChunks
			if target > oldChunks && s.bumpNoPtrFloor == s.nurseryNoPtrSlabStart {
				if start, end, chunk, err := c.AllocNurserySlab(s.currentCycle, target); err == nil {
					c.FreeNurserySlab(oldChunk, oldChunks)
					s.nurseryNoPtrSlabStart = start
					s.nurseryNoPtrSlabEnd = end
					s.nurseryNoPtrSlabChunk = chunk
					s.nurseryNoPtrSlabChunks = target
					s.bumpNoPtrFloor = start
				}
			}
			for _, sl := range s.bumpNoPtrSlabs {
				c.FreeNurserySlab(sl.chunk, sl.chunks)
			}
			s.bumpNoPtrSlabs = s.bumpNoPtrSlabs[:0]
		}
		s.Ctx.NoPtrAllocPtr = s.bumpNoPtrFloor
		atomic.StoreUintptr(&s.Ctx.NoPtrLimit, s.nurseryNoPtrSlabEnd)
	}
}

func (s *Store) initObjectAt(addr uintptr, desc *types.TypeDesc, size, arrayLen uint32, isLOS, isNursery bool) {
	// Zero payload (header + length + fields/elements).
	clear(unsafe.Slice((*byte)(cage.Ptr(addr)), size))
	// Write 4-byte immutable live header at offset 0.
	*(*uint32)(cage.Ptr(addr)) = desc.HeaderWord
	if desc.IsArray() {
		*(*uint32)(cage.Ptr(addr + types.ArrayLengthOffset)) = arrayLen
	}
	// Copying nursery chunks are never card-scanned or swept, so only tenured
	// blocks need AllocBits maintained on allocation.
	if !isLOS && !isNursery {
		blk := s.Engine.Cage.BlockAt(s.Engine.Cage.AddrToChunk(addr))
		blk.SetAllocBit(addr - uintptr(unsafe.Pointer(blk)))
	}
}

func (s *Store) allocNurserySlow(size uint32, ptrFree bool) (uintptr, error) {
	// Service any pending DREDGE handshake immediately (runHandshake zeroes
	// AllocLimit/NoPtrLimit to trap JIT inline allocators into this slow path).
	if atomic.LoadUint32(&s.Ctx.Poll) != 0 {
		s.CheckSafepoint()
		if ptrFree {
			if s.Ctx.NoPtrAllocPtr+uintptr(size) <= atomic.LoadUintptr(&s.Ctx.NoPtrLimit) {
				addr := s.Ctx.NoPtrAllocPtr
				s.Ctx.NoPtrAllocPtr += uintptr(size)
				return addr, nil
			}
		} else {
			if s.Ctx.AllocPtr+uintptr(size) <= atomic.LoadUintptr(&s.Ctx.AllocLimit) {
				addr := s.Ctx.AllocPtr
				s.Ctx.AllocPtr += uintptr(size)
				return addr, nil
			}
		}
	}
	// In SLUICE, drive incremental sweep even between major cycles so empty
	// tenured blocks return to warmPool for reuse without OS mprotect/page faults.
	if s.cfg.Mode == ModeSluice {
		if s.sweepPending {
			s.sweepStepLocked(16)
		}
		if s.Ctx.MarkActive != 0 {
			s.epochPaceWork(cage.ChunkSize - cage.BlockHeaderSize)
		}
	}
	// In SLUICE, drive gradual decay incrementally on alloc slow paths, but keep
	// at least NurseryBlocks warm while actively allocating to avoid decommit/recommit
	// thrashing on the active nursery working set.
	if s.cfg.Mode == ModeSluice && len(s.warmPool) > s.cfg.NurseryBlocks && len(s.warmPool) > s.cfg.WarmFloorBlocks {
		s.decayWarmPoolLocked(time.Now().UnixNano(), 2)
	}
	// Check if nursery block limit reached -> trigger Minor GC (unless BumpOnly).
	totalNursery := int(s.nurserySlabChunks) + len(s.nurseryBlocks) + int(s.nurseryNoPtrSlabChunks) + len(s.nurseryNoPtrBlocks)
	if totalNursery >= s.cfg.NurseryBlocks && s.cfg.Mode != ModeBumpOnly {
		s.minorGC()
		if s.cfg.ForceMajorOnMinor {
			s.maybeStartMajorCycle(true)
		} else {
			s.maybeStartMajorCycle(false)
		}
		if atomic.LoadUint32(&s.Ctx.Poll) != 0 {
			s.CheckSafepoint()
		}
		// Fast path: resetNurseryLocked retained the contiguous slab (or 1 empty block).
		if ptrFree {
			lim := atomic.LoadUintptr(&s.Ctx.NoPtrLimit)
			if s.Ctx.NoPtrAllocPtr != 0 && s.Ctx.NoPtrAllocPtr+uintptr(size) <= lim {
				addr := s.Ctx.NoPtrAllocPtr
				s.Ctx.NoPtrAllocPtr = addr + uintptr(size)
				return addr, nil
			}
		} else {
			lim := atomic.LoadUintptr(&s.Ctx.AllocLimit)
			if s.Ctx.AllocPtr != 0 && s.Ctx.AllocPtr+uintptr(size) <= lim {
				addr := s.Ctx.AllocPtr
				s.Ctx.AllocPtr = addr + uintptr(size)
				return addr, nil
			}
		}
	}
	storeNurseryLimit := s.storeNurseryLimit
	// Claim an initial 2-chunk (64 KiB) contiguous nursery slab for the first
	// allocation of each kind (demand-paged by OS, zero RSS for untouched pages).
	// If a Store overflows its 64 KiB slab, mark wantGrow so the next empty
	// nursery reset promotes it to up to 8 chunks (256 KiB), eliminating slow-path
	// traps on medium-to-large allocations like mergesort/sliding-window.
	if s.cfg.Mode != ModeBumpOnly {
		if ptrFree {
			if s.nurseryNoPtrSlabChunks == 0 {
				n := uint32(2)
				if s.cfg.NurseryBlocks < int(n) {
					n = uint32(max(1, s.cfg.NurseryBlocks))
				}
				start, end, chunk, err := s.Engine.Cage.AllocNurserySlab(s.currentCycle, n)
				if err != nil {
					return 0, err
				}
				s.nurseryNoPtrSlabStart = start
				s.nurseryNoPtrSlabEnd = end
				s.nurseryNoPtrSlabChunk = chunk
				s.nurseryNoPtrSlabChunks = n
				s.curNurseryNoPtr = nil
				s.Ctx.NoPtrAllocPtr = start + uintptr(size)
				storeNurseryLimit(&s.Ctx.NoPtrLimit, end)
				return start, nil
			}
			maxSlab := uint32(min(maxNurserySlabChunks, s.cfg.NurseryBlocks))
			if s.nurseryNoPtrSlabChunks < maxSlab {
				s.nurseryNoPtrWantGrow = true
			}
		} else {
			if s.nurserySlabChunks == 0 {
				n := uint32(2)
				if s.cfg.NurseryBlocks < int(n) {
					n = uint32(max(1, s.cfg.NurseryBlocks))
				}
				start, end, chunk, err := s.Engine.Cage.AllocNurserySlab(s.currentCycle, n)
				if err != nil {
					return 0, err
				}
				s.nurserySlabStart = start
				s.nurserySlabEnd = end
				s.nurserySlabChunk = chunk
				s.nurserySlabChunks = n
				s.curNursery = nil
				s.Ctx.AllocPtr = start + uintptr(size)
				storeNurseryLimit(&s.Ctx.AllocLimit, end)
				return start, nil
			}
			maxSlab := uint32(min(maxNurserySlabChunks, s.cfg.NurseryBlocks))
			if s.nurserySlabChunks < maxSlab {
				s.nurseryWantGrow = true
			}
		}
	}
	blk, err := s.allocBlockFromWarmOrCage(s.currentCycle, cage.ChunkNursery)
	if err != nil {
		return 0, err
	}
	start := cage.BlockPayloadStart(blk)
	end := cage.BlockEnd(blk)
	if ptrFree {
		s.nurseryNoPtrBlocks = append(s.nurseryNoPtrBlocks, blk)
		s.curNurseryNoPtr = blk
		s.Ctx.NoPtrAllocPtr = start + uintptr(size)
		storeNurseryLimit(&s.Ctx.NoPtrLimit, end)
	} else {
		s.nurseryBlocks = append(s.nurseryBlocks, blk)
		s.curNursery = blk
		s.Ctx.AllocPtr = start + uintptr(size)
		storeNurseryLimit(&s.Ctx.AllocLimit, end)
	}
	return start, nil
}

func (s *Store) allocTenuredSmall(desc *types.TypeDesc, size, arrayLen uint32) (types.WasmRef, error) {
	addr, dstBlk, err := s.allocTenuredSpace(size, desc.IsPointerFree())
	if err != nil {
		return types.NullRef, err
	}
	s.initObjectAt(addr, desc, size, arrayLen, false, false)
	// Update LineMarks / OccupiedLines when allocating into a tenured block.
	c := s.Engine.Cage
	dstOff := addr - uintptr(unsafe.Pointer(dstBlk))
	if !s.cycleActive {
		firstLine := uint32((dstOff - cage.BlockHeaderSize) >> cage.LineShift)
		lastLine := uint32((dstOff + uintptr(size) - 1 - cage.BlockHeaderSize) >> cage.LineShift)
		for l := firstLine; l <= lastLine && l < cage.LinesPerBlock; l++ {
			if !dstBlk.IsLineMarked(l) {
				dstBlk.SetLineMarked(l)
				dstBlk.OccupiedLines++
			}
		}
	}
	s.tenuredLiveBytes += uint64(size)
	s.Stats.BytesAllocated += uint64(size)
	return c.AddrToRef(addr), nil
}

func (s *Store) allocLOSObject(desc *types.TypeDesc, size, arrayLen uint32) (types.WasmRef, error) {
	if s.cfg.Mode != ModeBumpOnly {
		s.maybeStartMajorCycle(false)
	}
	hdr, err := s.Engine.Cage.AllocLOS(s.ID, s.currentCycle, size, desc.IsPointerFree())
	if err != nil {
		return types.NullRef, err
	}
	s.losList = append(s.losList, hdr)
	if !desc.IsPointerFree() {
		s.setBarrierHasTenured()
	}
	addr := cage.LOSObjectAddr(hdr)
	// Cage.AllocLOS already zeroed [hdr, hdr+LOSObjectOffset+size); write
	// the immutable 4-byte header (and array length) directly without re-zeroing.
	*(*uint32)(cage.Ptr(addr)) = desc.HeaderWord
	if desc.IsArray() {
		*(*uint32)(cage.Ptr(addr + types.ArrayLengthOffset)) = arrayLen
	}
	s.tenuredLiveBytes += uint64(size)
	s.Stats.BytesAllocated += uint64(size)
	return s.Engine.Cage.AddrToRef(addr), nil
}

// MarkLOSInitializedCards implements the Direct LOS Rule (Section 4.3.1):
// any direct LOS allocation of a non-pointer-free type initialized with
// non-null/non-i31 heap refs marks its initialized slot cards 0x03 and sets
// CycleTouched = 1.
func (s *Store) MarkLOSInitializedCards(ref types.WasmRef, startOff, endOff uintptr) {
	if !types.IsHeapRef(ref) {
		return
	}
	addr := s.Engine.Cage.RefToAddr(ref)
	los := s.Engine.Cage.LookupLOSHead(addr)
	if los == nil || los.PointerFree != 0 {
		return
	}
	s.MarkRangeCards(addr+startOff, addr+endOff)
	los.CycleTouched = 1
}

// --- Bulk Operations with Full Barrier Coverage (Invariant 6) ---

// ArrayLen returns the length of a WasmGC array, or ErrNullRef if null.
func (s *Store) ArrayLen(ref types.WasmRef) (uint32, error) {
	if !types.IsHeapRef(ref) {
		return 0, ErrNullRef
	}
	addr := s.Engine.Cage.RefToAddr(ref)
	return *(*uint32)(cage.Ptr(addr + types.ArrayLengthOffset)), nil
}

// ArrayGetRef reads a WasmRef element from a reference array.
func (s *Store) ArrayGetRef(ref types.WasmRef, index uint32) (types.WasmRef, error) {
	if !types.IsHeapRef(ref) {
		return types.NullRef, ErrNullRef
	}
	addr := s.Engine.Cage.RefToAddr(ref)
	length := *(*uint32)(cage.Ptr(addr + types.ArrayLengthOffset))
	if index >= length {
		return types.NullRef, ErrOutOfBounds
	}
	return *(*types.WasmRef)(cage.Ptr(addr + types.ArrayPayloadOffset + uintptr(index)*4)), nil
}

// ArraySetRef writes a WasmRef element with full SATB + dual-bit card barrier.
func (s *Store) ArraySetRef(ref types.WasmRef, index uint32, val types.WasmRef) error {
	if !types.IsHeapRef(ref) {
		return ErrNullRef
	}
	addr := s.Engine.Cage.RefToAddr(ref)
	length := *(*uint32)(cage.Ptr(addr + types.ArrayLengthOffset))
	if index >= length {
		return ErrOutOfBounds
	}
	slotAddr := addr + types.ArrayPayloadOffset + uintptr(index)*4
	s.WriteRefSlot(slotAddr, val)
	return nil
}

// ArrayFillRef implements array.fill / table.fill for traced reference arrays:
// validates null & bounds first, logs overwritten refs to SATB if MarkActive,
// writes val, and marks destination slot cards 0x03.
func (s *Store) ArrayFillRef(dstRef types.WasmRef, dstOff uint32, val types.WasmRef, count uint32) error {
	if !types.IsHeapRef(dstRef) {
		return ErrNullRef
	}
	addr := s.Engine.Cage.RefToAddr(dstRef)
	length := *(*uint32)(cage.Ptr(addr + types.ArrayLengthOffset))
	if uint64(dstOff)+uint64(count) > uint64(length) {
		return ErrOutOfBounds
	}
	if count == 0 {
		return nil
	}
	base := addr + types.ArrayPayloadOffset + uintptr(dstOff)*4
	slots := unsafe.Slice((*types.WasmRef)(cage.Ptr(base)), count)
	if s.Ctx.MarkActive != 0 {
		for _, old := range slots {
			s.LogSATB(old)
		}
	}
	for i := range slots {
		slots[i] = val
	}
	if s.Ctx.BarrierFlags != 0 {
		s.MarkRangeCards(base, base+uintptr(count)*4)
	}
	return nil
}

// ArrayCopyRef implements array.copy / table.copy for traced reference arrays
// with overlap safety, bounds checks before mutation, SATB logging, and card marks.
func (s *Store) ArrayCopyRef(dstRef types.WasmRef, dstOff uint32, srcRef types.WasmRef, srcOff uint32, count uint32) error {
	if !types.IsHeapRef(dstRef) || !types.IsHeapRef(srcRef) {
		return ErrNullRef
	}
	c := s.Engine.Cage
	dstAddr := c.RefToAddr(dstRef)
	srcAddr := c.RefToAddr(srcRef)
	dstLen := *(*uint32)(cage.Ptr(dstAddr + types.ArrayLengthOffset))
	srcLen := *(*uint32)(cage.Ptr(srcAddr + types.ArrayLengthOffset))
	if uint64(dstOff)+uint64(count) > uint64(dstLen) || uint64(srcOff)+uint64(count) > uint64(srcLen) {
		return ErrOutOfBounds
	}
	if count == 0 {
		return nil
	}
	dstBase := dstAddr + types.ArrayPayloadOffset + uintptr(dstOff)*4
	srcBase := srcAddr + types.ArrayPayloadOffset + uintptr(srcOff)*4
	dstSlots := unsafe.Slice((*types.WasmRef)(cage.Ptr(dstBase)), count)
	srcSlots := unsafe.Slice((*types.WasmRef)(cage.Ptr(srcBase)), count)
	if s.Ctx.MarkActive != 0 {
		for _, old := range dstSlots {
			s.LogSATB(old)
		}
	}
	copy(dstSlots, srcSlots)
	if s.Ctx.BarrierFlags != 0 {
		s.MarkRangeCards(dstBase, dstBase+uintptr(count)*4)
	}
	return nil
}

// TableGrowRef implements table.grow for cage-backed reference tables (Section 3.6):
// allocates pretenured storage, copies existing slots with card marks, initializes
// the delta tail (marking cards if initVal is a heap ref), and swaps *tableSlot.
func (s *Store) TableGrowRef(tableSlot *types.WasmRef, typeID types.TypeID, delta uint32, initVal types.WasmRef, maxLen uint32) (int32, error) {
	oldRef := *tableSlot
	oldLen := uint32(0)
	if types.IsHeapRef(oldRef) {
		var err error
		oldLen, err = s.ArrayLen(oldRef)
		if err != nil {
			return -1, err
		}
	}
	newLen64 := uint64(oldLen) + uint64(delta)
	if newLen64 > uint64(maxLen) {
		return -1, nil
	}
	if delta == 0 {
		return int32(oldLen), nil
	}
	newLen := uint32(newLen64)
	var initHandle roots.RootHandle
	hasInitRoot := types.IsHeapRef(initVal) || types.IsExternVal(initVal)
	if hasInitRoot {
		initHandle = s.PushRoot(initVal)
	}
	newRef, err := s.AllocPretenuredArray(typeID, newLen)
	if hasInitRoot {
		if updated, ok := s.RootTable.Get(initHandle); ok {
			initVal = updated
		}
		s.PopRoot(initHandle)
	}
	if err != nil {
		return -1, err
	}
	// Re-read oldRef from *tableSlot in case AllocPretenuredArray triggered GC.
	oldRef = *tableSlot
	if oldLen > 0 && types.IsHeapRef(oldRef) {
		if err := s.ArrayCopyRef(newRef, 0, oldRef, 0, oldLen); err != nil {
			return -1, err
		}
	}
	if !types.IsNull(initVal) {
		if err := s.ArrayFillRef(newRef, oldLen, initVal, delta); err != nil {
			return -1, err
		}
		if types.IsHeapRef(initVal) {
			s.MarkLOSInitializedCards(newRef, types.ArrayPayloadOffset+uintptr(oldLen)*4, types.ArrayPayloadOffset+uintptr(newLen)*4)
		}
	}
	if s.Ctx.MarkActive != 0 {
		s.LogSATB(oldRef)
	}
	*tableSlot = newRef
	return int32(oldLen), nil
}

// StructGetRef reads a traced WasmRef field at byte offset fieldOff.
func (s *Store) StructGetRef(ref types.WasmRef, fieldOff uint32) (types.WasmRef, error) {
	if !types.IsHeapRef(ref) {
		return types.NullRef, ErrNullRef
	}
	addr := s.Engine.Cage.RefToAddr(ref)
	return *(*types.WasmRef)(cage.Ptr(addr + uintptr(fieldOff))), nil
}

// StructSetRef writes a traced WasmRef field at byte offset fieldOff with full barrier.
func (s *Store) StructSetRef(ref types.WasmRef, fieldOff uint32, val types.WasmRef) error {
	if !types.IsHeapRef(ref) {
		return ErrNullRef
	}
	addr := s.Engine.Cage.RefToAddr(ref)
	s.WriteRefSlot(addr+uintptr(fieldOff), val)
	return nil
}

// ObjectHeader reads the 4-byte object header of a heap ref (returns 0 for non-heap).
func (s *Store) ObjectHeader(ref types.WasmRef) uint32 {
	if !types.IsHeapRef(ref) {
		return 0
	}
	return *(*uint32)(cage.Ptr(s.Engine.Cage.RefToAddr(ref)))
}

// TypeOf returns the *TypeDesc for a live heap ref (nil for non-heap).
func (s *Store) TypeOf(ref types.WasmRef) *types.TypeDesc {
	hdr := s.ObjectHeader(ref)
	if hdr == 0 || types.IsForwarded(hdr) {
		return nil
	}
	return s.Engine.Registry.Lookup(types.HeaderTypeID(hdr))
}
