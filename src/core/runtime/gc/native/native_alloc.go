// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import "slices"

// NativeDeadBatchSupported keeps injected allocation failures on the checked
// per-object path. Release builds may charge proven-dead batches natively.
const NativeDeadBatchSupported = !failureInjectionEnabled

// Native allocation reserves bounded identity batches. AMD64 struct allocation
// uses a larger local batch to reduce Go refills; arrays retain the measured
// 32-handle batch. Array refills also reserve a bounded nursery chunk so
// generated code can publish several objects without mutating the collector-wide
// nursery bump for every object.
const (
	nativeArrayHandleBatch                   = 32
	NativeAllocationChunkBytes        uint32 = 4096
	NativeStructAllocHandleCapacity          = nativeStructHandleBatch
	NativeArrayAllocMaxBytes          uint32 = 256
	NativeLargeArrayAllocMaxBytes     uint32 = 64 << 10
	nativeArrayGenericRefillThreshold uint8  = 9
)

// nativeStructAllocState retains its historical name because its address is part
// of the native collector ABI. The state is now shared by admitted struct and
// array constructors.
type nativeStructAllocState struct {
	Epoch       uint32
	Cursor      uint32
	Count       uint32
	HandleBase  uint32
	ChunkStart  uint32
	ChunkCursor uint32
	ChunkEnd    uint32
	ChunkBump   uint32
	Handles     [nativeStructHandleBatch]uint32
}

// nativeLargeArrayAllocState holds one exact-size array reservation. It stays
// separate from the struct and small-array batch so their refills cannot erase
// the next large roots-array allocation.
type nativeLargeArrayAllocState struct {
	Epoch       uint32
	Cursor      uint32
	Count       uint32
	HandleBase  uint32
	ChunkStart  uint32
	ChunkCursor uint32
	ChunkEnd    uint32
	ChunkBump   uint32 // handle metadata: allocation class and reserved space
	Handle      uint32
	Rewind      uint32 // prior nursery bump; unused for throughput reservations
}

const (
	NativeStructAllocEpochOffset       = 0
	NativeStructAllocCursorOffset      = 4
	NativeStructAllocCountOffset       = 8
	NativeStructAllocHandleBaseOffset  = 12
	NativeStructAllocChunkStartOffset  = 16
	NativeStructAllocChunkCursorOffset = 20
	NativeStructAllocChunkEndOffset    = 24
	NativeStructAllocChunkBumpOffset   = 28
	NativeStructAllocHandlesOffset     = 32
	NativeStructAllocStateSize         = 32 + nativeStructHandleBatch*4
	NativeLargeArrayAllocStateSize     = 40
)

func (c *Collector) nativeAllocationAllowed(minObjectBytes uint32) bool {
	return c != nil && !c.closed && c.cfg.Profile == ProfileThroughput && !c.cfg.DisableCollection && !c.cfg.CollectEveryAlloc &&
		minObjectBytes < c.cfg.LargeObjectBytes && minObjectBytes <= NativeAllocationChunkBytes && minObjectBytes <= ^uint32(0)-15
}

func (c *Collector) reserveNativeHandles(batch int) {
	s := &c.nativeStructAlloc
	clear(s.Handles[:batch])
	s.Cursor = 0
	s.Count = 0
	s.HandleBase = 0
	newHandles := batch - min(len(c.freeHandles), batch)
	if newHandles != 0 {
		c.handles = slices.Grow(c.handles, newHandles)
		c.mark = slices.Grow(c.mark, newHandles)
	}
	c.nurseryHandles = slices.Grow(c.nurseryHandles, batch)
	if c.checkedHandles != nil {
		// The checked API can retire exhausted generations while taking a batch.
		for i := range s.Handles[:batch] {
			s.Handles[i] = c.newHandle(handleEntry{})
		}
	} else {
		// Native identities have no generation bookkeeping. Extend each parallel
		// table once, rather than running the general allocator for every handle.
		reused := batch - newHandles
		free := c.freeHandles[len(c.freeHandles)-reused:]
		for i := range reused {
			h := free[reused-1-i]
			s.Handles[i] = h
		}
		c.freeHandles = c.freeHandles[:len(c.freeHandles)-reused]
		base := len(c.handles)
		c.handles = c.handles[:base+newHandles]
		clear(c.handles[base:])
		marks := len(c.mark)
		c.mark = c.mark[:marks+newHandles]
		clear(c.mark[marks:])
		for i := reused; i < batch; i++ {
			s.Handles[i] = uint32(base + i - reused)
		}
	}
	// Reserved free handles participate in this dense list before activation.
	// Collection ignores spaceFree entries and compacts them after cancellation.
	c.nurseryHandles = append(c.nurseryHandles, s.Handles[:batch]...)
	// A published reservation cannot survive a collection. Normalize pending
	// dead-object accounting once here so a nonempty reservation also proves
	// that its counters belong to the current full-width collection cycle.
	cycle := c.collectionCycle()
	if c.nativeView.deadNurseryCycle() != cycle {
		c.stats.LiveObjects = 0
		c.nativeView.setDeadNurseryCycle(cycle)
	}
	s.Count = uint32(batch)
	base := s.Handles[0]
	contiguous := base != 0
	for i, h := range s.Handles[:batch] {
		if h != base+uint32(i) {
			contiguous = false
			break
		}
	}
	if contiguous {
		s.HandleBase = base
	}
	// The nursery ledger already covers every reserved identity. Index native
	// publications once at full collection, rather than walking each batch here.
	if len(c.majorBlocks) != 0 {
		c.majorYoungDirty = true
	}
	s.Epoch = c.nativeAllocEpoch

	c.refreshNativeHandles()
}

// PrepareNativeStructAllocation retains the original direct nursery-bump struct
// path. Array chunks therefore add no cursor checks or reserved-byte gaps to the
// established native struct hot path.
func (c *Collector) PrepareNativeStructAllocation(minObjectBytes uint32) bool {
	return c.prepareNativeStructAllocation(minObjectBytes, 0)
}

// Dead charges consume no identity. One reserved handle supplies the existing
// cancellation/configuration proof without growing a full live-object batch.
func (c *Collector) PrepareNativeDeadStructAllocation(minObjectBytes uint32) bool {
	return c.prepareNativeStructAllocation(minObjectBytes, 1)
}

func (c *Collector) prepareNativeStructAllocation(minObjectBytes uint32, batch int) bool {
	if !c.nativeAllocationAllowed(minObjectBytes) {
		return false
	}
	s := &c.nativeStructAlloc
	if s.Cursor < s.Count && s.ChunkEnd == 0 {
		return true
	}
	c.discardNativeStructHandles()
	if batch == 0 {
		batch = int(c.structBatch)
		if batch == 0 {
			batch = nativeStructHandleBatchSize
		}
	}
	c.reserveNativeHandles(batch)
	return true
}

// PrepareNativeAllocation publishes a fresh bounded handle batch and reserves a
// nursery chunk for native arrays. Existing usable array reservations are kept.
func (c *Collector) PrepareNativeAllocation(minObjectBytes uint32) bool {
	if !c.nativeAllocationAllowed(minObjectBytes) {
		return false
	}
	s := &c.nativeStructAlloc
	need := Align16(minObjectBytes)
	if need == 0 {
		need = 16
	}
	if s.Cursor < s.Count && s.ChunkCursor <= s.ChunkEnd && need <= s.ChunkEnd-s.ChunkCursor {
		return true
	}
	c.discardNativeStructHandles()

	oldBump := c.nurseryBump
	start := Align16(oldBump)
	limit := c.edenBytes()
	if start > limit || need > limit-start {
		return false
	}
	chunkBytes := NativeAllocationChunkBytes
	if chunkBytes > limit-start {
		chunkBytes = limit - start
	}
	end := start + chunkBytes

	c.reserveNativeHandles(nativeArrayHandleBatch)
	s.ChunkStart = start
	s.ChunkCursor = start
	s.ChunkEnd = end
	s.ChunkBump = oldBump
	c.nurseryBump = end
	return true
}

// BeginNativeAllocationSequence resets refill admission at an invocation
// boundary, including when exact stack roots let the caller defer collection.
func (c *Collector) BeginNativeAllocationSequence() { c.arraySlow = 0 }

// PrepareNativeArrayAllocation retains only arrays that fit in the measured
// fixed chunk. Larger constructors stay on the rooted helper path; alternating a
// helper and one oversized native reservation regresses sustained throughput.
func (c *Collector) PrepareNativeArrayAllocation(objectBytes uint32) bool {
	if objectBytes > NativeArrayAllocMaxBytes {
		return c.prepareNativeLargeArrayAllocation(objectBytes)
	}
	// Measurements put the refill break-even above eight constructors.
	// Short sequences stay helper-only and the ninth slow allocation
	// reserves space for the remaining sequence.
	if c.arraySlow < nativeArrayGenericRefillThreshold-1 {
		c.arraySlow++
		return false
	}
	if !c.PrepareNativeAllocation(objectBytes) {
		return false
	}
	// A refill cancels the preceding reservation, but the current allocation
	// sequence has already paid the cold-call delay. Collection still clears
	// this state before the next sequence starts.
	c.arraySlow = nativeArrayGenericRefillThreshold - 1
	return true
}

// PrepareNativeArrayAllocationImmediate is for products without a mandatory
// collection before every public invocation. Their batch survives the boundary,
// so the first rooted constructor can profitably refill for later invocations.
func (c *Collector) PrepareNativeArrayAllocationImmediate(objectBytes uint32) bool {
	if objectBytes > NativeArrayAllocMaxBytes {
		return c.prepareNativeLargeArrayAllocation(objectBytes)
	}
	return c.PrepareNativeAllocation(objectBytes)
}

func (c *Collector) prepareNativeLargeArrayAllocation(objectBytes uint32) bool {
	if c == nil || c.closed || c.cfg.Profile != ProfileThroughput || c.cfg.DisableCollection || c.cfg.CollectEveryAlloc ||
		objectBytes <= NativeArrayAllocMaxBytes || objectBytes > NativeLargeArrayAllocMaxBytes {
		return false
	}
	s := &c.nativeLargeArrayAlloc
	// Reclamation derives the physical extent from the published handle size.
	// A single-handle reservation must not leave an unowned tail.
	if s.Cursor < s.Count && s.ChunkCursor <= s.ChunkEnd && s.ChunkEnd-s.ChunkCursor == Align16(objectBytes) {
		return true
	}
	c.discardNativeLargeArrayAllocation()

	var e handleEntry
	rewind := uint32(0)
	if objectBytes < c.cfg.LargeObjectBytes && objectBytes <= c.edenBytes() {
		rewind = c.nurseryBump
		start := Align16(rewind)
		need := Align16(objectBytes)
		limit := c.edenBytes()
		if start > limit || need > limit-start {
			return false
		}
		e = handleEntry{off: start, size: objectBytes, space: spaceNursery}
		c.nurseryBump = start + need
	} else {
		var err error
		e, err = c.throughput.alloc(objectBytes, spaceLarge)
		if err != nil {
			return false
		}
		e.setYoungAge(0)
	}
	h := c.newHandle(handleEntry{})
	c.nativeLargeArrayNurseryIndex = len(c.nurseryHandles)
	c.nurseryHandles = append(c.nurseryHandles, h)
	s.Epoch = c.nativeLargeArrayEpoch
	s.Cursor = 0
	s.Count = 1
	s.HandleBase = h
	s.ChunkStart = e.off
	s.ChunkCursor = e.off
	s.ChunkEnd = e.off + Align16(e.size)
	s.ChunkBump = uint32(e.class) | uint32(e.space)<<16
	s.Handle = h
	s.Rewind = rewind
	if e.space == spaceNursery {
		c.refreshNativeHandles()
	} else {
		c.refreshNativeView()
	}
	return true
}

func (c *Collector) discardNativeLargeArrayAllocation() {
	if c == nil {
		return
	}
	s := &c.nativeLargeArrayAlloc
	unused := s.Count != 0 && s.Cursor == 0 && s.Handle != 0 && int(s.Handle) < len(c.handles) && c.handles[s.Handle].space == spaceFree
	if unused {
		c.freeHandles = append(c.freeHandles, s.Handle)
		index := c.nativeLargeArrayNurseryIndex
		if index < 0 || index >= len(c.nurseryHandles) || c.nurseryHandles[index] != s.Handle {
			index = -1
			for i, h := range c.nurseryHandles {
				if h == s.Handle {
					index = i
					break
				}
			}
		}
		if index >= 0 {
			copy(c.nurseryHandles[index:], c.nurseryHandles[index+1:])
			c.nurseryHandles = c.nurseryHandles[:len(c.nurseryHandles)-1]
		}
		space := spaceKind((s.ChunkBump >> 16) & 0xff)
		if space == spaceNursery {
			if c.nurseryBump == s.ChunkEnd {
				c.nurseryBump = s.Rewind
			}
		} else {
			e := handleEntry{off: s.ChunkStart, size: s.ChunkEnd - s.ChunkStart, class: uint16(s.ChunkBump), space: spaceLarge}
			if err := c.throughput.free(e); err != nil {
				panic("gc: cannot cancel native large-array reservation: " + err.Error())
			}
		}
	}
	*s = nativeLargeArrayAllocState{}
	c.nativeLargeArrayEpoch++
	if c.nativeLargeArrayEpoch == 0 {
		c.nativeLargeArrayEpoch = 1
	}
	s.Epoch = c.nativeLargeArrayEpoch
}

// PrepareNativeStructHandles is retained for low-level callers and tests. New
// runtime integration should pass the known minimum object size to
// PrepareNativeAllocation.
func (c *Collector) PrepareNativeStructHandles() bool { return c.PrepareNativeStructAllocation(16) }

// NativeAllocationReservationCounts returns the sizes of the current native allocation reservations.
func (c *Collector) NativeAllocationReservationCounts() (structs, largeArrays uint32) {
	return c.nativeStructAlloc.Count, c.nativeLargeArrayAlloc.Count
}

// CancelNativeAllocationBatch invalidates unpublished native identities and
// returns an unused top chunk before a Go allocation slow path.
func (c *Collector) CancelNativeAllocationBatch() {
	if c == nil {
		return
	}
	s := &c.nativeStructAlloc
	if s.Count == 0 && s.ChunkEnd == 0 {
		return
	}
	slowCount := c.arraySlow
	c.discardNativeStructHandles()
	c.arraySlow = slowCount
}

// discardNativeStructHandles transactionally returns every unconsumed identity
// before a collecting boundary, Go allocation slow path, or shutdown. Consumed
// entries are live nursery handles and remain owned by the collector lifecycle.
func (c *Collector) discardNativeStructHandles() {
	if c == nil {
		return
	}
	s := &c.nativeStructAlloc
	end := s.Count
	if end > uint32(len(s.Handles)) {
		end = uint32(len(s.Handles))
	}
	used := s.Cursor
	if used > end {
		used = end
	}
	// Native struct constructors advance Cursor only after publishing the
	// complete object. Account for a struct-only batch once at its next
	// serialized boundary rather than updating the shared statistic per object.
	// Array chunks retain immediate accounting in generated code.
	if s.ChunkEnd == 0 {
		c.stats.Allocations += uint64(used)
		// Mixed allocation helpers may cancel a 512-handle batch after just one
		// publication. Bound the next reservation by observed use. Require a run
		// of full batches before doubling, so short bursts cannot regrow a large
		// reservation between mixed allocations. Long struct-only runs recover.
		// One-handle dead-object proofs and array chunks supply no feedback.
		if end > 1 {
			if used == end {
				if end < uint32(nativeStructHandleBatchSize) {
					c.structBatchFull++
					if c.structBatchFull == 32 {
						c.structBatch = uint16(min(end*2, uint32(nativeStructHandleBatchSize)))
						c.structBatchFull = 0
					}
				}
			} else {
				c.structBatchFull = 0
				if used < end/4 {
					c.structBatch = uint16(min(max(used*4, 8), uint32(nativeStructHandleBatchSize)))
				}
			}
		}
	}
	canceled := false
	if end > used {
		c.freeHandles = slices.Grow(c.freeHandles, int(end-used))
	}
	for i := used; i < end; i++ {
		h := s.Handles[i]
		if s.HandleBase != 0 {
			h = s.HandleBase + i
		}
		if h != 0 && int(h) < len(c.handles) && c.handles[h].space == spaceFree {
			c.freeHandles = append(c.freeHandles, h)
			canceled = true
		}
	}
	// The chunk is exclusively reserved while the collector-wide bump equals its
	// end. Rewind only in that exact state; any intervening allocation keeps the
	// harmless bounded tail gap rather than risking overlap.
	if s.ChunkEnd != 0 && c.nurseryBump == s.ChunkEnd && s.ChunkCursor >= s.ChunkStart && s.ChunkCursor <= s.ChunkEnd {
		rewind := s.ChunkCursor
		if rewind == s.ChunkStart {
			rewind = s.ChunkBump
		}
		c.nurseryBump = rewind
	}
	chargedBump := c.nurseryBump
	if canceled {
		// Reserved handles are appended as one tail batch and no Go allocation or
		// collection can append another nursery identity before cancellation. Trim
		// that bounded tail directly and retain only consumed live handles. Keep the
		// full compaction as a fail-closed fallback if the invariant is not exact.
		trimmed := false
		if int(end) <= len(c.nurseryHandles) {
			start := len(c.nurseryHandles) - int(end)
			trimmed = true
			for i := uint32(0); i < end; i++ {
				if c.nurseryHandles[start+int(i)] != s.Handles[i] {
					trimmed = false
					break
				}
			}
			if trimmed {
				out := c.nurseryHandles[:start]
				for i := uint32(0); i < end; i++ {
					h := s.Handles[i]
					if h != 0 && int(h) < len(c.handles) && c.handles[h].space != spaceFree {
						out = append(out, h)
					}
				}
				c.nurseryHandles = out
			}
		}
		if !trimmed {
			// A failed collection can return before normal nursery compaction, and
			// later handle reuse must not append a duplicate identity to the dense
			// young set.
			c.compactNurseryHandles()
			if c.hasPendingDeadNurseryObjects() && c.nurseryBump < chargedBump {
				// Native dead-struct charges have no handle extent for compaction
				// to discover. Keep their high-water mark until collection reclaims
				// the charged bytes and clears the pending object count.
				c.nurseryBump = chargedBump
			}
		}
	}
	clear(s.Handles[:end])
	s.Cursor = 0
	s.Count = 0
	s.HandleBase = 0
	s.ChunkStart = 0
	s.ChunkCursor = 0
	s.ChunkEnd = 0
	s.ChunkBump = 0
	c.arraySlow = 0
	c.nativeAllocEpoch++
	if c.nativeAllocEpoch == 0 {
		c.nativeAllocEpoch = 1
	}
	s.Epoch = c.nativeAllocEpoch
}
