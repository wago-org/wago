// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package roots implements the canonical root visitor interface, WasmRootTable
// (Go holding Wasm objects), the lock-free 2-level ExternValTable (Wasm holding
// Go values), and StackMap frame-walking metadata.
package roots

import (
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/internal/gc/types"
)

// RootHandle is a generation-checked handle into a Store's WasmRootTable.
type RootHandle struct {
	Index uint32
	Gen   uint32
}

// IsZero reports whether h is the zero/invalid handle.
func (h RootHandle) IsZero() bool { return h.Gen == 0 }

type rootSlot struct {
	ref   types.WasmRef
	gen   uint32
	inUse bool
}

// WasmRootTable stores WasmRefs held by Go host code (and unwinding exception
// packages crossing Go frames). Every live slot is visited and patched in place
// by Store.VisitRoots.
type WasmRootTable struct {
	slots            []rootSlot
	freeList         []uint32
	activeCount      int
	NurseryRootCount int // entries currently pointing into Nursery chunks (for ResetEpoch fast path)
}

// Push adds ref to the root table and returns its generation-checked handle.
// If isNursery is true, NurseryRootCount is incremented.
func (t *WasmRootTable) Push(ref types.WasmRef, isNursery bool) RootHandle {
	var idx uint32
	if n := len(t.freeList); n > 0 {
		idx = t.freeList[n-1]
		t.freeList = t.freeList[:n-1]
		s := &t.slots[idx]
		s.gen++
		if s.gen == 0 {
			s.gen = 1
		}
		s.ref = ref
		s.inUse = true
	} else {
		idx = uint32(len(t.slots))
		t.slots = append(t.slots, rootSlot{
			ref:   ref,
			gen:   1,
			inUse: true,
		})
	}
	t.activeCount++
	if isNursery {
		t.NurseryRootCount++
	}
	return RootHandle{Index: idx, Gen: t.slots[idx].gen}
}

// Get returns the current WasmRef for handle h (after any GC forwarding).
func (t *WasmRootTable) Get(h RootHandle) (types.WasmRef, bool) {
	if h.Gen == 0 || int(h.Index) >= len(t.slots) {
		return types.NullRef, false
	}
	s := &t.slots[h.Index]
	if !s.inUse || s.gen != h.Gen {
		return types.NullRef, false
	}
	return s.ref, true
}

// Set updates the WasmRef stored at handle h.
func (t *WasmRootTable) Set(h RootHandle, ref types.WasmRef, wasNursery, isNursery bool) bool {
	if h.Gen == 0 || int(h.Index) >= len(t.slots) {
		return false
	}
	s := &t.slots[h.Index]
	if !s.inUse || s.gen != h.Gen {
		return false
	}
	s.ref = ref
	if wasNursery && !isNursery && t.NurseryRootCount > 0 {
		t.NurseryRootCount--
	} else if !wasNursery && isNursery {
		t.NurseryRootCount++
	}
	return true
}

// Pop removes handle h from the root table.
func (t *WasmRootTable) Pop(h RootHandle, wasNursery bool) bool {
	if h.Gen == 0 || int(h.Index) >= len(t.slots) {
		return false
	}
	s := &t.slots[h.Index]
	if !s.inUse || s.gen != h.Gen {
		return false
	}
	s.ref = types.NullRef
	s.inUse = false
	t.freeList = append(t.freeList, h.Index)
	t.activeCount--
	if wasNursery && t.NurseryRootCount > 0 {
		t.NurseryRootCount--
	}
	return true
}

// Len returns the number of currently active root handles.
func (t *WasmRootTable) Len() int { return t.activeCount }

// Visit invokes fn with a pointer to every active WasmRef slot so Minor GC,
// major snapshot, and evacuation can read and patch roots in place.
func (t *WasmRootTable) Visit(fn func(slot *types.WasmRef)) {
	for i := range t.slots {
		if t.slots[i].inUse {
			fn(&t.slots[i].ref)
		}
	}
}

const (
	ExternValChunkShift = 12 // 4096 handles per chunk
	ExternValChunkSize  = 1 << ExternValChunkShift
	ExternValChunkMask  = ExternValChunkSize - 1
	// ExternValMaxChunks supports up to 16,777,216 concurrent extern handles
	// per Store without ever reallocating a live chunk directory.
	ExternValMaxChunks = 4096
)

// ExternValTable maps Wasm extern handles (ref >= 0xF000_0000) to Go `any`
// values (Section 3.5). It is NOT a root set: handles are kept alive only if
// marked during GC tracing or allocated while MarkActive == 1.
//
// Uses a fixed 2-level chunk directory so growth never relocates existing
// chunks under a concurrent marker (Invariant 11).
type ExternValTable struct {
	vals      [ExternValMaxChunks]atomic.Pointer[[ExternValChunkSize]any]
	marks     [ExternValMaxChunks]atomic.Pointer[[ExternValChunkSize]atomic.Uint32]
	occupied  [ExternValMaxChunks]*[ExternValChunkSize]uint8 // mutator-only
	numChunks int
	nextIdx   uint32
	freeList  []uint32
	liveCount int
}

// Alloc registers val in the ExternValTable and returns its encoded WasmRef.
// If markActive is true, the new handle is immediately marked so it survives
// the in-flight concurrent mark cycle (Section 3.5).
func (t *ExternValTable) Alloc(val any, markActive bool) types.WasmRef {
	var idx uint32
	if n := len(t.freeList); n > 0 {
		idx = t.freeList[n-1]
		t.freeList = t.freeList[:n-1]
	} else {
		idx = t.nextIdx
		t.nextIdx++
		chunkIdx := int(idx >> ExternValChunkShift)
		if chunkIdx >= ExternValMaxChunks {
			panic("gc/roots: ExternValTable capacity exhausted")
		}
		if chunkIdx >= t.numChunks {
			for c := t.numChunks; c <= chunkIdx; c++ {
				t.vals[c].Store(new([ExternValChunkSize]any))
				t.marks[c].Store(new([ExternValChunkSize]atomic.Uint32))
				t.occupied[c] = new([ExternValChunkSize]uint8)
			}
			t.numChunks = chunkIdx + 1
		}
	}
	c := int(idx >> ExternValChunkShift)
	off := idx & ExternValChunkMask
	t.vals[c].Load()[off] = val
	t.occupied[c][off] = 1
	t.liveCount++
	if markActive {
		t.marks[c].Load()[off].Store(1)
	}
	return types.EncodeExternVal(idx)
}

// Get retrieves the Go value for an encoded ExternVal WasmRef.
func (t *ExternValTable) Get(ref types.WasmRef) (any, bool) {
	if !types.IsExternVal(ref) {
		return nil, false
	}
	idx := types.DecodeExternVal(ref)
	c := int(idx >> ExternValChunkShift)
	if c >= t.numChunks {
		return nil, false
	}
	off := idx & ExternValChunkMask
	if t.occupied[c][off] == 0 {
		return nil, false
	}
	return t.vals[c].Load()[off], true
}

// Mark sets ExternMark[idx] = 1 for ref. Safe to call concurrently from the
// GC worker and the mutator (uses atomic.Uint32 per slot).
func (t *ExternValTable) Mark(ref types.WasmRef) {
	if !types.IsExternVal(ref) {
		return
	}
	idx := types.DecodeExternVal(ref)
	c := int(idx >> ExternValChunkShift)
	if c >= ExternValMaxChunks {
		return
	}
	mc := t.marks[c].Load()
	if mc == nil {
		return
	}
	mc[idx&ExternValChunkMask].Store(1)
}

// IsMarked reports whether ref is currently marked (for gcverify oracle).
func (t *ExternValTable) IsMarked(ref types.WasmRef) bool {
	if !types.IsExternVal(ref) {
		return false
	}
	idx := types.DecodeExternVal(ref)
	c := int(idx >> ExternValChunkShift)
	if c >= t.numChunks {
		return false
	}
	mc := t.marks[c].Load()
	if mc == nil {
		return false
	}
	return mc[idx&ExternValChunkMask].Load() != 0
}

// Sweep runs inside Final Pause (Section 5.5 step 6): it nils every unmarked
// live slot, pushes freed indices to the mutator free-list, and clears all
// mark flags. Returns the number of reclaimed handles.
func (t *ExternValTable) Sweep() int {
	freed := 0
	for c := 0; c < t.numChunks; c++ {
		vc := t.vals[c].Load()
		mc := t.marks[c].Load()
		occ := t.occupied[c]
		limit := ExternValChunkSize
		if base := uint32(c) << ExternValChunkShift; base+uint32(limit) > t.nextIdx {
			limit = int(t.nextIdx - base)
		}
		for off := 0; off < limit; off++ {
			if occ[off] == 0 {
				mc[off].Store(0)
				continue
			}
			if mc[off].Swap(0) == 0 {
				vc[off] = nil
				occ[off] = 0
				t.freeList = append(t.freeList, (uint32(c)<<ExternValChunkShift)|uint32(off))
				t.liveCount--
				freed++
			}
		}
	}
	return freed
}

// LiveCount returns the number of currently occupied ExternValTable slots.
func (t *ExternValTable) LiveCount() int { return t.liveCount }

// ForEachLive visits every currently occupied ExternValTable ref (for gcverify).
func (t *ExternValTable) ForEachLive(fn func(ref types.WasmRef)) {
	for c := 0; c < t.numChunks; c++ {
		occ := t.occupied[c]
		limit := ExternValChunkSize
		if base := uint32(c) << ExternValChunkShift; base+uint32(limit) > t.nextIdx {
			limit = int(t.nextIdx - base)
		}
		for off := 0; off < limit; off++ {
			if occ[off] != 0 {
				fn(types.EncodeExternVal((uint32(c) << ExternValChunkShift) | uint32(off)))
			}
		}
	}
}

// StackSafepoint describes the live WasmRef slots in a single Wasm stack frame
// at a safepoint or call site.
type StackSafepoint struct {
	FrameBytes  uint32
	StackAdjust uint32 // caller SP delta across callsite
	RefOffsets  []uint32
}

// StackMapTable maps safepoint IDs and return PCs to StackSafepoint entries.
type StackMapTable struct {
	Safepoints map[uint32]StackSafepoint
	Callsites  map[uintptr]StackSafepoint
}

// VisitFrame visits all live WasmRef slots in a frame rooted at frameBase.
func (sp StackSafepoint) VisitFrame(frameBase uintptr, fn func(slot *types.WasmRef)) {
	for _, off := range sp.RefOffsets {
		addr := frameBase + uintptr(off)
		slot := (*types.WasmRef)(*(*unsafe.Pointer)(unsafe.Pointer(&addr)))
		fn(slot)
	}
}
