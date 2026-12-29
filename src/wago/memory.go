// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"fmt"
	"sync"
	"sync/atomic"

	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

// Memory is a linear-memory object the host can create and import into a module,
// mirroring JS WebAssembly.Memory. The host owns it: access UnsafeBytes(), and
// Close() it when no instance importing it is still in use.
//
// The handle stays two pointers wide. Ordinary instance-owned memories keep the
// lifecycle sidecar nil; it is allocated only for host-created or exported/shared
// memories, so scalar instantiation retains its existing allocation footprint.
type Memory struct {
	jm    *coreruntime.JobMemory
	state atomic.Pointer[memoryState]
}

type memoryState struct {
	mu    sync.Mutex
	owner *Instance // non-nil for an instance-owned exported memory
	// A maximum uses value+1; zero means absent.
	// memory32: max u17 | count u32 | unused u8 | flags u7.
	// memory64: max u49 | inline count u8 | flags u7.
	meta              uint64
	customDeclaredMax uint64 // set when declared maximum exceeds memory32DeclaredMaxMask (e.g., 1-byte pages)
	hasCustomMax      bool

	// Lock-free mirror fields for sharded atomic.wait / atomic.notify fast paths.
	closed     atomic.Bool
	wasmShared atomic.Bool
	jm         atomic.Pointer[coreruntime.JobMemory]
	waiters    atomic.Pointer[memoryWaitTable]
}

const (
	memoryStateShared uint16 = 1 << iota
	memoryStateWasmShared
	memoryStateAddr64
	memoryStateLimitsKnown // address form and declared limits are fixed together
	memoryStateClosed
	memoryStateWasmTypeKnown
	memoryStateDeclaredShared

	memoryStateDeclaredMaxMask = uint64(1<<49 - 1)
	memory32DeclaredMaxMask    = uint64(1<<17 - 1)
	memory32ImporterShift      = 17
	memory32ImporterMask       = uint64(1<<32-1) << memory32ImporterShift
	memoryStateImporterShift   = 49
	memoryStateImporterMask    = uint64(1<<8 - 1)
	memoryStateFlagsShift      = 57
)

func (s *memoryState) has(flag uint16) bool {
	return uint16(s.meta>>memoryStateFlagsShift)&flag != 0
}

func (s *memoryState) set(flag uint16, enabled bool) {
	bits := uint64(flag) << memoryStateFlagsShift
	if enabled {
		s.meta |= bits
	} else {
		s.meta &^= bits
	}
	if flag == memoryStateClosed {
		s.closed.Store(enabled)
	} else if flag == memoryStateWasmShared {
		s.wasmShared.Store(enabled)
	}
}

// Only memory64 overflow counts use this table. Updates reuse map storage instead of
// allocating replacement sync.Map entries; callers hold the memory state lock.
var memoryImporterOverflow memoryImporterTable

type memoryImporterTable struct {
	mu     sync.Mutex
	counts map[*memoryState]uint32
}

func (t *memoryImporterTable) Load(s *memoryState) (uint32, bool) {
	t.mu.Lock()
	count, ok := t.counts[s]
	t.mu.Unlock()
	return count, ok
}

func (t *memoryImporterTable) Store(s *memoryState, count uint32) {
	t.mu.Lock()
	if t.counts == nil {
		t.counts = make(map[*memoryState]uint32)
	}
	t.counts[s] = count
	t.mu.Unlock()
}

func (t *memoryImporterTable) Delete(s *memoryState) {
	t.mu.Lock()
	delete(t.counts, s)
	t.mu.Unlock()
}

func (s *memoryState) importerCount() uint32 {
	if !memoryImportsForImage {
		return 0
	}
	if !s.has(memoryStateAddr64) {
		return uint32(s.meta >> memory32ImporterShift)
	}
	inline := uint32(s.meta>>memoryStateImporterShift) & uint32(memoryStateImporterMask)
	if inline != uint32(memoryStateImporterMask) {
		return inline
	}
	if count, ok := memoryImporterOverflow.Load(s); ok {
		return count
	}
	return inline
}

func (s *memoryState) setImporterCount(count uint32) {
	if !memoryImportsForImage {
		return
	}
	if !s.has(memoryStateAddr64) {
		s.meta = s.meta&^memory32ImporterMask | uint64(count)<<memory32ImporterShift
		return
	}
	inline := count
	if inline >= uint32(memoryStateImporterMask) {
		inline = uint32(memoryStateImporterMask)
		memoryImporterOverflow.Store(s, count)
	} else if (s.meta>>memoryStateImporterShift)&memoryStateImporterMask == memoryStateImporterMask {
		memoryImporterOverflow.Delete(s)
	}
	s.meta = s.meta&^(memoryStateImporterMask<<memoryStateImporterShift) |
		uint64(inline)<<memoryStateImporterShift
}

func (s *memoryState) declaredLimits() (maximum uint64, hasMaximum bool) {
	if s.hasCustomMax {
		return s.customDeclaredMax, true
	}
	mask := memoryStateDeclaredMaxMask
	if !s.has(memoryStateAddr64) {
		mask = memory32DeclaredMaxMask
	}
	encoded := s.meta & mask
	if encoded == 0 {
		return 0, false
	}
	return encoded - 1, true
}

func (s *memoryState) declaredMaximum() uint64 {
	maximum, _ := s.declaredLimits()
	return maximum
}

func (s *memoryState) setDeclaredLimits(maximum uint64, hasMaximum bool) {
	mask := memoryStateDeclaredMaxMask
	if !s.has(memoryStateAddr64) {
		mask = memory32DeclaredMaxMask
	}
	if hasMaximum && maximum >= mask {
		s.customDeclaredMax = maximum
		s.hasCustomMax = true
		s.meta &^= mask
		return
	}
	s.hasCustomMax = false
	s.customDeclaredMax = 0
	encoded := uint64(0)
	if hasMaximum {
		encoded = maximum + 1
	}
	s.meta = s.meta&^mask | encoded&mask
}

// NewMemory creates a host-owned linear memory. minPages/maxPages are in 64 KiB
// wasm pages. It is growable up to maxPages (via a memory.grow from wasm) without
// the base pointer moving; maxPages == 0 means a fixed memory pinned at minPages.
//
// In a signals-based (guard-page) build it is backed by a guard-page reservation,
// so it can be imported by modules compiled with either explicit or signals-based
// bounds checks; a default build produces an explicitly-bounded mapping usable
// only by explicit-bounds modules.
func NewMemory(minPages, maxPages uint32) (*Memory, error) {
	return newMemoryWithPageSize(minPages, maxPages, false, 16)
}

// NewMemoryWithPageSize creates a host-owned linear memory with a custom page
// size (currently 1 or 65536 bytes per the WebAssembly custom-page-sizes spec).
func NewMemoryWithPageSize(minPages, maxPages uint32, pageSize uint64) (*Memory, error) {
	log2, err := parseMemoryPageSize(pageSize)
	if err != nil {
		return nil, err
	}
	return newMemoryWithPageSize(minPages, maxPages, false, log2)
}

// NewSharedMemory creates a file-/runtime-scoped host memory that compatible
// modules may import concurrently. State and memory.grow effects are visible to
// every importer. Close rejects while any importer remains live.
func NewSharedMemory(minPages, maxPages uint32) (*Memory, error) {
	return newMemoryWithPageSize(minPages, maxPages, true, 16)
}

// NewSharedMemoryWithPageSize creates a shared host memory with a custom page
// size (1 or 65536 bytes).
func NewSharedMemoryWithPageSize(minPages, maxPages uint32, pageSize uint64) (*Memory, error) {
	log2, err := parseMemoryPageSize(pageSize)
	if err != nil {
		return nil, err
	}
	return newMemoryWithPageSize(minPages, maxPages, true, log2)
}

func parseMemoryPageSize(pageSize uint64) (uint8, error) {
	switch pageSize {
	case 1:
		return 0, nil
	case 65536:
		return 16, nil
	default:
		return 0, fmt.Errorf("wago: invalid custom page size %d (must be 1 or 65536)", pageSize)
	}
}

// PageSize returns this memory's WebAssembly page size in bytes (65536 by
// default, or 1 for 1-byte custom-page-size memories).
func (m *Memory) PageSize() uint64 {
	if m == nil {
		return 65536
	}
	if s := m.state.Load(); s != nil {
		s.mu.Lock()
		if s.has(memoryStateClosed) || m.jm == nil {
			s.mu.Unlock()
			return 65536
		}
		ps := m.jm.PageSize()
		s.mu.Unlock()
		return ps
	}
	if m.jm == nil {
		return 65536
	}
	return m.jm.PageSize()
}

func newMemoryWithPageSize(minPages, maxPages uint32, shared bool, pageSizeLog2 uint8) (*Memory, error) {
	if pageSizeLog2 == 16 && (minPages > 65536 || maxPages > 65536) {
		return nil, fmt.Errorf("wago: memory32 limit exceeds 65536 pages: minimum %d maximum %d", minPages, maxPages)
	}
	if maxPages != 0 && maxPages < minPages {
		return nil, fmt.Errorf("wago: memory maximum %d < minimum %d", maxPages, minPages)
	}
	pageBytes := uint64(1) << pageSizeLog2
	initial := int(uint64(minPages) * pageBytes)
	max := initial
	if maxPages != 0 {
		max = int(uint64(maxPages) * pageBytes)
	}
	// Prefer a guard-page reservation for standard 64 KiB memories when this
	// build supports it. Non-64KiB custom-page-size memories always use an
	// explicitly-bounded mapping so byte-exact bounds traps are enforced even
	// when the OS page size is larger than the Wasm page size.
	var (
		jm  *coreruntime.JobMemory
		err error
	)
	if pageSizeLog2 == 16 && guardPageBuilt {
		jm, err = newGuardedJobMemory(initial, max)
	} else {
		jm, err = coreruntime.NewJobMemoryGrowableWithPageSize(initial, max, pageSizeLog2)
	}
	if err != nil {
		return nil, err
	}
	if shared {
		jm.SetGuardOwner(coreruntime.GuardSharedOwner)
	}
	m := &Memory{jm: jm}
	declaredMax := maxPages
	if maxPages == 0 {
		declaredMax = minPages
	}
	state := &memoryState{}
	state.jm.Store(jm)
	state.setDeclaredLimits(uint64(declaredMax), true)
	state.set(memoryStateLimitsKnown, true)
	state.set(memoryStateShared, shared)
	state.set(memoryStateWasmShared, shared)
	m.state.Store(state)
	return m, nil
}

// UnsafeBytes returns the zero-copy linear-memory view shared with wasm, at the
// current (possibly grown) size. The returned slice is valid only while the
// Memory and its owner instance remain open, and Close must not race any access.
// Retaining or using it after Close is unsafe because the off-heap mapping may
// be recycled for another instance. Prefer Instance.Read and Instance.Write
// when a retained or close-safe view is required.
//
// It uses the host-facing accessor so it stays valid after a memory.grow in
// guard-page mode — where the Go-side j.mem slice is capped at the initial commit
// while the grown pages live in the reservation. CurrentBytes would panic there
// (slice bounds beyond the initial commit); this mirrors what Instance.Read/Write
// already use via mem().
func (m *Memory) UnsafeBytes() []byte {
	if m == nil {
		return nil
	}
	if s := m.state.Load(); s != nil {
		s.mu.Lock()
		owner, closed := s.owner, s.has(memoryStateClosed)
		if s.has(memoryStateWasmShared) && !closed && (owner == nil || !owner.isLogicallyClosed()) {
			var bytes []byte
			if m.jm != nil {
				bytes = m.jm.HostBytes()
			}
			s.mu.Unlock()
			return bytes
		}
		s.mu.Unlock()
		if closed || (owner != nil && owner.isLogicallyClosed()) {
			return nil
		}
	}
	return m.hostBytes()
}

// hostBytes serializes guard-view extension with shared growth. Native
// accesses use the stable backing base and acquire-load its logical extent.
func (m *Memory) hostBytes() []byte {
	if m == nil {
		return nil
	}
	if s := m.state.Load(); s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.has(memoryStateClosed) {
			return nil
		}
	}
	if m.jm == nil {
		return nil
	}
	return m.jm.HostBytes()
}

func (m *Memory) growShared(delta, policyMaximum uint32) uint32 {
	if m == nil {
		return ^uint32(0)
	}
	s := m.state.Load()
	if s == nil {
		return ^uint32(0)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.has(memoryStateClosed) || !s.has(memoryStateWasmShared) || m.jm == nil {
		return ^uint32(0)
	}
	previous, ok := m.jm.GrowShared(delta, policyMaximum)
	if !ok {
		return ^uint32(0)
	}
	return previous
}

// Close releases a host-created memory after every importer closes. An exported
// instance-owned memory is released by closing its producer instance instead.
func (m *Memory) Close() error {
	if m == nil {
		return nil
	}
	s := m.state.Load()
	if s == nil {
		return fmt.Errorf("wago: instance-owned memory must be released by closing its producer")
	}
	s.mu.Lock()
	if s.has(memoryStateClosed) || m.jm == nil {
		s.mu.Unlock()
		return nil
	}
	if s.owner != nil {
		s.mu.Unlock()
		return fmt.Errorf("wago: instance-owned memory must be released by closing its producer")
	}
	if count := s.importerCount(); count != 0 {
		s.mu.Unlock()
		return fmt.Errorf("wago: memory has %d live importer(s); close consumers before the memory", count)
	}
	s.set(memoryStateClosed, true)
	if memoryWaitQueuesForImage {
		s.closeWaitersLocked(m.jm)
	}
	s.jm.Store(nil)
	jm := m.jm
	m.jm = nil
	s.mu.Unlock()
	return jm.Close()
}

func (m *Memory) attachImporter() error {
	if m == nil {
		return fmt.Errorf("memory is nil")
	}
	s := m.state.Load()
	if s == nil {
		return fmt.Errorf("memory has not been exported for import")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	count, err := m.validateImporterLocked(s)
	if err != nil {
		return err
	}
	if s.owner != nil && !s.owner.retainResourceRoot() {
		return fmt.Errorf("memory owner instance is closed")
	}
	s.setImporterCount(count + 1)
	return nil
}

// validateImporterLocked has no acquisition side effects. The caller holds
// this Memory's state mutex; a future receipt path must revalidate after doing
// graph work outside that container lock, before committing its counter unit.
func (m *Memory) validateImporterLocked(s *memoryState) (uint32, error) {
	if s.has(memoryStateClosed) || m.jm == nil {
		return 0, fmt.Errorf("memory owner is closed")
	}
	if s.owner != nil && !s.has(memoryStateShared) {
		return 0, fmt.Errorf("memory has not been exported for import")
	}
	count := s.importerCount()
	if !s.has(memoryStateShared) && count != 0 {
		return 0, fmt.Errorf("memory is already used by another instance")
	}
	if count == ^uint32(0) {
		return 0, fmt.Errorf("memory importer count overflows uint32")
	}
	return count, nil
}

func (m *Memory) detachImporter() {
	owner, _ := m.detachImporterCounter()
	if owner != nil {
		owner.releaseResourceRoot()
	}
}

// detachImporterCounter consumes only a counter unit, then unlocks before the
// caller releases its physical root. Exact managed receipts will supply that
// root release themselves; ordinary detachImporter retains the existing path.
// The bool distinguishes a consumed host-only unit from an empty counter.
func (m *Memory) detachImporterCounter() (*Instance, bool) {
	return m.detachImporterCounterMatching(nil, false)
}

// Managed receipts validate the expected producer before the counter commits.
// A mismatch consumes nothing and leaves the same physical acquisition owned.
func (m *Memory) consumeImporterCounter(expected *Instance) bool {
	_, consumed := m.detachImporterCounterMatching(expected, true)
	return consumed
}

func (m *Memory) detachImporterCounterMatching(expected *Instance, checkExpected bool) (*Instance, bool) {
	if m == nil {
		return nil, false
	}
	s := m.state.Load()
	if s == nil {
		return nil, false
	}
	s.mu.Lock()
	if checkExpected && (m.state.Load() != s || s.owner != expected) {
		s.mu.Unlock()
		return nil, false
	}
	if count := s.importerCount(); count > 0 {
		s.setImporterCount(count - 1)
		owner := s.owner
		s.mu.Unlock()
		return owner, true
	}
	s.mu.Unlock()
	return nil, false
}

func (m *Memory) observeOwner(owner *Instance) error {
	if m == nil || owner == nil {
		return fmt.Errorf("memory owner is nil")
	}
	s := m.state.Load()
	if s == nil {
		fresh := &memoryState{}
		fresh.jm.Store(m.jm)
		if m.state.CompareAndSwap(nil, fresh) {
			s = fresh
		} else {
			s = m.state.Load()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.has(memoryStateClosed) || m.jm == nil {
		return fmt.Errorf("memory owner is closed")
	}
	if s.owner != nil && s.owner != owner {
		return fmt.Errorf("memory already has a different producer owner")
	}
	s.owner = owner
	return nil
}

func (m *Memory) share(owner *Instance, def memoryDef) error {
	if m == nil {
		return fmt.Errorf("memory is nil")
	}
	s := m.state.Load()
	if s == nil {
		fresh := &memoryState{}
		fresh.jm.Store(m.jm)
		if m.state.CompareAndSwap(nil, fresh) {
			s = fresh
		} else {
			s = m.state.Load()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.has(memoryStateClosed) || m.jm == nil {
		return fmt.Errorf("memory owner is closed")
	}
	if s.has(memoryStateLimitsKnown) && s.has(memoryStateAddr64) != def.Addr64 {
		return fmt.Errorf("memory address form does not match prior export")
	}
	if s.has(memoryStateWasmTypeKnown) && s.has(memoryStateDeclaredShared) != def.Shared {
		return fmt.Errorf("memory shared type does not match prior export")
	}
	if s.has(memoryStateAddr64) != def.Addr64 {
		if memoryImportsForImage {
			// The first export can establish memory64 after owner observation.
			count := s.importerCount()
			s.setImporterCount(0)
			s.set(memoryStateAddr64, def.Addr64)
			s.setImporterCount(count)
		} else {
			s.set(memoryStateAddr64, def.Addr64)
		}
	}
	// The original local owner defines the provider's exact external type. A
	// re-exported import forwards that type rather than replacing it with the
	// consumer's possibly weaker import declaration.
	if !s.has(memoryStateLimitsKnown) {
		s.set(memoryStateLimitsKnown, true)
		s.setDeclaredLimits(def.Max, def.HasMax)
	}
	if owner != nil {
		if s.owner != nil && s.owner != owner {
			return fmt.Errorf("memory already has a different producer owner")
		}
		s.owner = owner
	}
	s.set(memoryStateShared, true)
	if !s.has(memoryStateWasmTypeKnown) {
		s.set(memoryStateDeclaredShared, def.Shared)
		if def.Shared {
			s.set(memoryStateWasmShared, true)
			if m.jm != nil {
				m.jm.SetGuardOwner(coreruntime.GuardSharedOwner)
			}
		}
		s.set(memoryStateWasmTypeKnown, true)
	}
	return nil
}

func (m *Memory) instanceOwner() *Instance {
	if m == nil {
		return nil
	}
	s := m.state.Load()
	if s == nil {
		return nil
	}
	s.mu.Lock()
	owner := s.owner
	s.mu.Unlock()
	return owner
}

func (m *Memory) validateLimits(min, max uint64, hasMax, addr64, shared bool, pageSizeLog2 uint8) error {
	if m == nil {
		return fmt.Errorf("memory is nil")
	}
	s := m.state.Load()
	if s == nil {
		return fmt.Errorf("memory has not been exported for import")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.has(memoryStateClosed) || m.jm == nil {
		return fmt.Errorf("memory owner is closed")
	}
	providerPageLog := m.jm.PageSizeLog2()
	if providerPageLog != pageSizeLog2 {
		return fmt.Errorf("memory page size mismatch: provider has page size %d, import requires %d", uint64(1)<<providerPageLog, uint64(1)<<pageSizeLog2)
	}
	providerAddr64, limitsKnown := s.has(memoryStateAddr64), s.has(memoryStateLimitsKnown)
	providerShared := s.has(memoryStateWasmShared)
	sharedKnown := s.has(memoryStateWasmTypeKnown)
	if sharedKnown {
		providerShared = s.has(memoryStateDeclaredShared)
	}
	if sharedKnown && shared != providerShared {
		return fmt.Errorf("memory shared type mismatch: provider shared=%t, import shared=%t", providerShared, shared)
	}
	if shared && !providerShared {
		return fmt.Errorf("import requires shared memory, but provider is not shared")
	}
	providerMax, providerHasMax := s.declaredLimits()
	actualMin, actualMax := uint64(m.jm.CurrentPages()), uint64(m.jm.MaxPages())
	if limitsKnown && providerAddr64 != addr64 {
		providerBits, importBits := 32, 32
		if providerAddr64 {
			providerBits = 64
		}
		if addr64 {
			importBits = 64
		}
		return fmt.Errorf("address form mismatch: provider is memory%d, import requires memory%d", providerBits, importBits)
	}
	if actualMin < min {
		return fmt.Errorf("memory current minimum %d pages is below required %d", actualMin, min)
	}
	if hasMax {
		if limitsKnown && !providerHasMax {
			return fmt.Errorf("memory has no declared maximum but a maximum of %d pages is required", max)
		}
		if limitsKnown && providerHasMax {
			actualMax = providerMax
		}
		if actualMax > max {
			return fmt.Errorf("memory maximum %d pages exceeds required %d", actualMax, max)
		}
	}
	// Pin host-created NewSharedMemory to the first valid importer's sharedness
	// so shared and unshared importers cannot concurrently alias basedata slots.
	if !sharedKnown && s.has(memoryStateWasmShared) {
		s.set(memoryStateDeclaredShared, shared)
		s.set(memoryStateWasmTypeKnown, true)
	}
	return nil
}

func (m *Memory) importShape() (guarded, shared bool) {
	if m == nil {
		return false, false
	}
	s := m.state.Load()
	if s == nil {
		jm := m.jm
		if jm != nil {
			base, _ := jm.ReserveRange()
			guarded = base != 0
		}
		return guarded, false
	}
	s.mu.Lock()
	shared = s.has(memoryStateShared)
	if !s.has(memoryStateClosed) && m.jm != nil {
		base, _ := m.jm.ReserveRange()
		guarded = base != 0
	}
	s.mu.Unlock()
	return guarded, shared
}

func (m *Memory) currentPages() (uint32, bool) {
	if m == nil {
		return 0, false
	}
	s := m.state.Load()
	if s == nil {
		jm := m.jm
		if jm == nil {
			return 0, false
		}
		return jm.CurrentPages(), true
	}
	s.mu.Lock()
	if s.has(memoryStateClosed) || m.jm == nil {
		s.mu.Unlock()
		return 0, false
	}
	pages := m.jm.CurrentPages()
	s.mu.Unlock()
	return pages, true
}

func (m *Memory) jobMemory() *coreruntime.JobMemory {
	if m == nil {
		return nil
	}
	s := m.state.Load()
	if s == nil {
		return m.jm
	}
	s.mu.Lock()
	jm := m.jm
	s.mu.Unlock()
	return jm
}

func (m *Memory) ownerClosed() {
	if m == nil {
		return
	}
	s := m.state.Load()
	if s == nil {
		m.jm = nil
		return
	}
	s.mu.Lock()
	s.set(memoryStateClosed, true)
	if memoryWaitQueuesForImage {
		s.closeWaitersLocked(m.jm)
	}
	s.jm.Store(nil)
	m.jm = nil
	s.mu.Unlock()
}

// memory returns the *Memory provided for key, if any.
func (im resolvedImports) memory(key string) (*Memory, bool) {
	m, ok := im[key].(*Memory)
	return m, ok
}

// table returns the *Table provided for key, if any.
func (im resolvedImports) table(key string) (*Table, bool) {
	t, ok := im[key].(*Table)
	return t, ok
}
