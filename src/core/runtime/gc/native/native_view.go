// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"fmt"
	"unsafe"
)

// NativeABIVersion identifies the checked collector metadata layout consumed by
// generated code. Artifact loading and instantiation must validate it before
// publishing the basedata pointer; generated operations then trust that immutable
// contract while reloading every mutable backing pointer/count they consume. The
// view is refreshed in place whenever growable backing can relocate, and callers
// must still serialize access with collector mutation.
// Version 8 also gates the dead-reservation/native-preparation helper dispatch.
const NativeABIVersion uint32 = 10

// Native allocation-stat offsets are relative to the AllocationCount pointer
// in NativeCollectorView. Generated AMD64 dead charges use these counters to
// invalidate pending-object accounting after a collection without adding work
// to ordinary allocation or collection paths.
const (
	NativeAllocationMinorCollectionsOffset = 8
	NativeAllocationFullCollectionsOffset  = 16
	NativeAllocationDeadObjectsOffset      = 56
)

// Native handle-entry layout. These constants are part of NativeABIVersion and
// are verified against handleEntry below.
const (
	NativeHandleStride                = 16
	NativeHandleOffsetOffset          = 0
	NativeHandleSizeOffset            = 4
	NativeHandleCardSlotOffset        = 8
	NativeHandleMetadataOffset        = 12
	NativeHandleSpaceOffset           = 14
	NativeHandleRememberedOffset      = 15
	NativeSpaceFree              byte = byte(spaceFree)
	NativeSpaceNursery           byte = byte(spaceNursery)
	NativeSpaceOld               byte = byte(spaceOld)
	NativeSpaceLarge             byte = byte(spaceLarge)
	NativeSpaceTiny              byte = byte(spaceTiny)
	NativeSpaceCount                  = 5
	NativeObjectCardStride            = 16
	NativeObjectCardHandleOffset      = 0
	NativeObjectCardStartOffset       = 4
	NativeObjectCardEndOffset         = 8
	NativeObjectCardNextOffset        = 12
)

// NativeSpaceView names one collector heap backing. Space zero deliberately
// remains empty so a handle's native space byte indexes this array directly.
type NativeSpaceView struct {
	Base  uintptr
	Bytes uint32
	_     uint32
}

// NativeCollectorView is a stable, versioned descriptor for the collector's
// relocatable handle table and fixed heap spaces. The Collector owns this object
// for its complete lifetime, so generated code may cache only the view pointer;
// it must reload all backing pointers and lengths for each access.
//
// All fields use naturally aligned fixed-width words so their offsets are the
// same on amd64 and arm64. Keep offset constants below in sync.
type NativeCollectorView struct {
	Version               uint32
	HandleStride          uint32
	Handles               uintptr
	HandleCount           uint32
	_                     uint32
	Spaces                [NativeSpaceCount]NativeSpaceView
	RefreshGeneration     uint64
	ObjectCards           uintptr
	ObjectCardCount       uint32
	NurseryAllocBytes     uint32
	StructAllocState      uintptr
	StructAllocEpoch      uintptr
	NurseryBump           uintptr
	AllocationCount       uintptr
	NurseryObjectMaxBytes uint32
	SubtypeIntervalCount  uint32
	SubtypeIntervals      uintptr
	DeadNurseryCycle      uint64
	LargeArrayAllocState  uintptr
	LargeArrayAllocEpoch  uintptr
}

const (
	NativeViewVersionOffset               = 0
	NativeViewHandleStrideOffset          = 4
	NativeViewHandlesOffset               = 8
	NativeViewHandleCountOffset           = 16
	NativeViewSpacesOffset                = 24
	NativeViewSpaceStride                 = 16
	NativeSpaceBaseOffset                 = 0
	NativeSpaceBytesOffset                = 8
	NativeViewRefreshGenerationOffset     = 104
	NativeViewObjectCardsOffset           = 112
	NativeViewObjectCardCountOffset       = 120
	NativeViewNurseryAllocBytesOffset     = 124
	NativeViewStructAllocStateOffset      = 128
	NativeViewStructAllocEpochOffset      = 136
	NativeViewNurseryBumpOffset           = 144
	NativeViewAllocationCountOffset       = 152
	NativeViewNurseryObjectMaxBytesOffset = 160
	NativeViewSubtypeIntervalCountOffset  = 164
	NativeViewSubtypeIntervalsOffset      = 168
	NativeViewDeadNurseryCycleOffset      = 176
	NativeViewLargeArrayAllocStateOffset  = 184
	NativeViewLargeArrayAllocEpochOffset  = 192
	NativeCollectorViewSize               = 200
)

// NativeInstanceView adds the immutable module-local to canonical-domain type
// map needed by generated type checks. Collector points at the shared view above.
type NativeInstanceView struct {
	Version           uint32
	_                 uint32
	Collector         uintptr
	LocalTypes        uintptr
	LocalTypeCount    uint32
	IdentityTypes     uint32
	MutatorCtx        uintptr    // v6 shared Railshot ABI MutatorCtx pointer (non-zero iff v6 collector)
	V6TypeHeaders     uintptr    // v6 precomputed 4-byte HeaderWord table indexed by local typeIndex
	V6InlineHeaders   [16]uint32 // v6 inline HeaderWord cache for local typeIndex 0..15 (avoids 1 dependent load)
	V6SuperDisplay    uintptr    // v6 flat [V6SuperDisplayLen][16]uint32 supertype table indexed by v6 TypeID
	V6SuperDisplayLen uint32     // number of rows in V6SuperDisplay
	_                 uint32

	// keepTypes / keepV6Headers / keepV6SuperDisplay are outside the native ABI prefix so Go GC keeps them alive.
	keepTypes          []TypeID
	keepV6Headers      []uint32
	keepV6SuperDisplay [][16]uint32
}

const (
	NativeInstanceViewVersionOffset           = 0
	NativeInstanceViewCollectorOffset         = 8
	NativeInstanceViewLocalTypesOffset        = 16
	NativeInstanceViewLocalTypeCountOffset    = 24
	NativeInstanceViewIdentityTypesOffset     = 28
	NativeInstanceViewMutatorCtxOffset        = 32
	NativeInstanceViewV6TypeHeadersOffset     = 40
	NativeInstanceViewV6InlineHeadersOffset   = 48
	NativeInstanceViewV6InlineHeadersCount    = 16
	NativeInstanceViewV6SuperDisplayOffset    = 112
	NativeInstanceViewV6SuperDisplayLenOffset = 120
	NativeInstanceViewV6SuperDisplayMaxDepth  = 16
	NativeInstanceViewABISize                 = 128
)

func sliceData[T any](s []T) uintptr {
	if len(s) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&s[0]))
}

// ValidateNativeABI verifies the Go layouts behind the native collector ABI.
// It belongs at collector/artifact construction boundaries, never in generated
// hot paths. Any mismatch is fail-closed before native code can follow a field.
func ValidateNativeABI() error {
	var stats Stats
	if unsafe.Offsetof(stats.MinorCollections)-unsafe.Offsetof(stats.Allocations) != NativeAllocationMinorCollectionsOffset ||
		unsafe.Offsetof(stats.FullCollections)-unsafe.Offsetof(stats.Allocations) != NativeAllocationFullCollectionsOffset ||
		unsafe.Offsetof(stats.LiveObjects)-unsafe.Offsetof(stats.Allocations) != NativeAllocationDeadObjectsOffset {
		return fmt.Errorf("gc: native allocation-stat layout mismatch")
	}
	var entry handleEntry
	if unsafe.Sizeof(entry) != NativeHandleStride ||
		unsafe.Offsetof(entry.off) != NativeHandleOffsetOffset ||
		unsafe.Offsetof(entry.size) != NativeHandleSizeOffset ||
		unsafe.Offsetof(entry.cardSlot) != NativeHandleCardSlotOffset ||
		unsafe.Offsetof(entry.class) != NativeHandleMetadataOffset ||
		unsafe.Offsetof(entry.space) != NativeHandleSpaceOffset ||
		unsafe.Offsetof(entry.remembered) != NativeHandleRememberedOffset {
		return fmt.Errorf("gc: native handle ABI layout mismatch")
	}
	var card objectCard
	if unsafe.Sizeof(card) != NativeObjectCardStride ||
		unsafe.Offsetof(card.handle) != NativeObjectCardHandleOffset ||
		unsafe.Offsetof(card.index) != NativeObjectCardStartOffset ||
		unsafe.Offsetof(card.end) != NativeObjectCardEndOffset ||
		unsafe.Offsetof(card.next) != NativeObjectCardNextOffset {
		return fmt.Errorf("gc: native object-card ABI layout mismatch")
	}
	var alloc nativeStructAllocState
	if unsafe.Sizeof(alloc) != NativeStructAllocStateSize ||
		unsafe.Offsetof(alloc.Epoch) != NativeStructAllocEpochOffset ||
		unsafe.Offsetof(alloc.Cursor) != NativeStructAllocCursorOffset ||
		unsafe.Offsetof(alloc.Count) != NativeStructAllocCountOffset ||
		unsafe.Offsetof(alloc.HandleBase) != NativeStructAllocHandleBaseOffset ||
		unsafe.Offsetof(alloc.ChunkStart) != NativeStructAllocChunkStartOffset ||
		unsafe.Offsetof(alloc.ChunkCursor) != NativeStructAllocChunkCursorOffset ||
		unsafe.Offsetof(alloc.ChunkEnd) != NativeStructAllocChunkEndOffset ||
		unsafe.Offsetof(alloc.ChunkBump) != NativeStructAllocChunkBumpOffset ||
		unsafe.Offsetof(alloc.Handles) != NativeStructAllocHandlesOffset {
		return fmt.Errorf("gc: native allocation-state ABI layout mismatch")
	}
	var largeAlloc nativeLargeArrayAllocState
	if unsafe.Sizeof(largeAlloc) != NativeLargeArrayAllocStateSize ||
		unsafe.Offsetof(largeAlloc.Epoch) != NativeStructAllocEpochOffset ||
		unsafe.Offsetof(largeAlloc.Cursor) != NativeStructAllocCursorOffset ||
		unsafe.Offsetof(largeAlloc.Count) != NativeStructAllocCountOffset ||
		unsafe.Offsetof(largeAlloc.HandleBase) != NativeStructAllocHandleBaseOffset ||
		unsafe.Offsetof(largeAlloc.ChunkStart) != NativeStructAllocChunkStartOffset ||
		unsafe.Offsetof(largeAlloc.ChunkCursor) != NativeStructAllocChunkCursorOffset ||
		unsafe.Offsetof(largeAlloc.ChunkEnd) != NativeStructAllocChunkEndOffset ||
		unsafe.Offsetof(largeAlloc.ChunkBump) != NativeStructAllocChunkBumpOffset ||
		unsafe.Offsetof(largeAlloc.Handle) != NativeStructAllocHandlesOffset || unsafe.Offsetof(largeAlloc.Rewind) != 36 {
		return fmt.Errorf("gc: native large-array allocation-state ABI layout mismatch")
	}
	var space NativeSpaceView
	if unsafe.Sizeof(space) != NativeViewSpaceStride ||
		unsafe.Offsetof(space.Base) != NativeSpaceBaseOffset ||
		unsafe.Offsetof(space.Bytes) != NativeSpaceBytesOffset {
		return fmt.Errorf("gc: native space ABI layout mismatch")
	}
	var view NativeCollectorView
	if unsafe.Sizeof(view) != NativeCollectorViewSize ||
		unsafe.Offsetof(view.Version) != NativeViewVersionOffset ||
		unsafe.Offsetof(view.HandleStride) != NativeViewHandleStrideOffset ||
		unsafe.Offsetof(view.Handles) != NativeViewHandlesOffset ||
		unsafe.Offsetof(view.HandleCount) != NativeViewHandleCountOffset ||
		unsafe.Offsetof(view.Spaces) != NativeViewSpacesOffset ||
		unsafe.Offsetof(view.RefreshGeneration) != NativeViewRefreshGenerationOffset ||
		unsafe.Offsetof(view.ObjectCards) != NativeViewObjectCardsOffset ||
		unsafe.Offsetof(view.ObjectCardCount) != NativeViewObjectCardCountOffset ||
		unsafe.Offsetof(view.NurseryAllocBytes) != NativeViewNurseryAllocBytesOffset ||
		unsafe.Offsetof(view.StructAllocState) != NativeViewStructAllocStateOffset ||
		unsafe.Offsetof(view.StructAllocEpoch) != NativeViewStructAllocEpochOffset ||
		unsafe.Offsetof(view.NurseryBump) != NativeViewNurseryBumpOffset ||
		unsafe.Offsetof(view.AllocationCount) != NativeViewAllocationCountOffset ||
		unsafe.Offsetof(view.NurseryObjectMaxBytes) != NativeViewNurseryObjectMaxBytesOffset ||
		unsafe.Offsetof(view.SubtypeIntervalCount) != NativeViewSubtypeIntervalCountOffset ||
		unsafe.Offsetof(view.SubtypeIntervals) != NativeViewSubtypeIntervalsOffset ||
		unsafe.Offsetof(view.DeadNurseryCycle) != NativeViewDeadNurseryCycleOffset {
		return fmt.Errorf("gc: native collector ABI layout mismatch")
	}
	if unsafe.Offsetof(view.LargeArrayAllocState) != NativeViewLargeArrayAllocStateOffset ||
		unsafe.Offsetof(view.LargeArrayAllocEpoch) != NativeViewLargeArrayAllocEpochOffset {
		return fmt.Errorf("gc: native large-array allocation ABI layout mismatch")
	}
	var instance NativeInstanceView
	if unsafe.Offsetof(instance.keepTypes) != NativeInstanceViewABISize ||
		unsafe.Offsetof(instance.Version) != NativeInstanceViewVersionOffset ||
		unsafe.Offsetof(instance.Collector) != NativeInstanceViewCollectorOffset ||
		unsafe.Offsetof(instance.LocalTypes) != NativeInstanceViewLocalTypesOffset ||
		unsafe.Offsetof(instance.LocalTypeCount) != NativeInstanceViewLocalTypeCountOffset ||
		unsafe.Offsetof(instance.IdentityTypes) != NativeInstanceViewIdentityTypesOffset ||
		unsafe.Offsetof(instance.V6SuperDisplay) != NativeInstanceViewV6SuperDisplayOffset ||
		unsafe.Offsetof(instance.V6SuperDisplayLen) != NativeInstanceViewV6SuperDisplayLenOffset {
		return fmt.Errorf("gc: native instance ABI layout mismatch")
	}
	return nil
}

// ValidateNativeInstanceView proves the immutable per-instance/native collector
// contract before native execution. Mutable handle, heap, card, and nursery
// pointers are intentionally not cached or validated here; generated code must
// continue reloading and semantically validating them at each access.
func ValidateNativeInstanceView(view *NativeInstanceView, collector *Collector, localTypeCount uint32) error {
	if err := ValidateNativeABI(); err != nil {
		return err
	}
	if view == nil {
		return fmt.Errorf("gc: native instance view is missing")
	}
	if collector == nil || collector.closed || collector.nativeView == nil {
		return fmt.Errorf("gc: native collector view is unavailable")
	}
	if view.Version != NativeABIVersion {
		return fmt.Errorf("gc: native instance ABI version %d unsupported (want %d)", view.Version, NativeABIVersion)
	}
	if view.LocalTypeCount != localTypeCount || uint32(len(view.keepTypes)) != localTypeCount {
		return fmt.Errorf("gc: native local type map count %d does not match module count %d", view.LocalTypeCount, localTypeCount)
	}
	if view.LocalTypes != sliceData(view.keepTypes) {
		return fmt.Errorf("gc: native local type map pointer does not match immutable backing")
	}
	identity := nativeTypeMapIdentity(view.keepTypes)
	if view.IdentityTypes != identity {
		return fmt.Errorf("gc: native identity type-map marker %d does not match %d", view.IdentityTypes, identity)
	}
	collectorPointer := uintptr(unsafe.Pointer(collector.nativeView))
	if view.Collector != collectorPointer {
		return fmt.Errorf("gc: native collector view pointer does not match instance collector")
	}
	if collector.nativeView.Version != NativeABIVersion {
		return fmt.Errorf("gc: native collector ABI version %d unsupported (want %d)", collector.nativeView.Version, NativeABIVersion)
	}
	if collector.nativeView.HandleStride != NativeHandleStride {
		return fmt.Errorf("gc: native handle stride %d unsupported (want %d)", collector.nativeView.HandleStride, NativeHandleStride)
	}
	if collector.nativeView.SubtypeIntervalCount != uint32(len(collector.subtypeIntervals)) || collector.nativeView.SubtypeIntervals != sliceData(collector.subtypeIntervals) {
		return fmt.Errorf("gc: native subtype interval view does not match immutable collector backing")
	}
	return nil
}

func (c *Collector) initNativeView() {
	if c.nativeView == nil {
		c.nativeView = &NativeCollectorView{}
	}
	c.refreshNativeView()
}

func (c *Collector) refreshNativeView() {
	if c == nil || c.nativeView == nil {
		return
	}
	v := c.nativeView
	v.Version = NativeABIVersion
	v.HandleStride = NativeHandleStride
	v.Handles = sliceData(c.handles)
	v.HandleCount = uint32(len(c.handles))
	v.Spaces[NativeSpaceNursery] = NativeSpaceView{Base: sliceData(c.nursery), Bytes: uint32(len(c.nursery))}
	v.Spaces[NativeSpaceOld] = NativeSpaceView{Base: sliceData(c.throughput.mem), Bytes: uint32(len(c.throughput.mem))}
	v.Spaces[NativeSpaceLarge] = v.Spaces[NativeSpaceOld]
	v.Spaces[NativeSpaceTiny] = NativeSpaceView{Base: sliceData(c.tiny.mem), Bytes: uint32(len(c.tiny.mem))}
	v.ObjectCards = sliceData(c.objectCards)
	v.ObjectCardCount = uint32(len(c.objectCards))
	v.SubtypeIntervals = sliceData(c.subtypeIntervals)
	v.SubtypeIntervalCount = uint32(len(c.subtypeIntervals))
	if c.closed {
		v.NurseryAllocBytes = 0
		v.StructAllocState = 0
		v.StructAllocEpoch = 0
		v.NurseryBump = 0
		v.AllocationCount = 0
		v.NurseryObjectMaxBytes = 0
		v.setDeadNurseryCycle(0)
		v.LargeArrayAllocState = 0
		v.LargeArrayAllocEpoch = 0
	} else {
		v.NurseryAllocBytes = c.edenBytes()
		v.StructAllocState = uintptr(unsafe.Pointer(&c.nativeStructAlloc))
		v.StructAllocEpoch = uintptr(unsafe.Pointer(&c.nativeAllocEpoch))
		v.NurseryBump = uintptr(unsafe.Pointer(&c.nurseryBump))
		v.AllocationCount = uintptr(unsafe.Pointer(&c.stats.Allocations))
		v.NurseryObjectMaxBytes = c.cfg.LargeObjectBytes
		v.LargeArrayAllocState = uintptr(unsafe.Pointer(&c.nativeLargeArrayAlloc))
		v.LargeArrayAllocEpoch = uintptr(unsafe.Pointer(&c.nativeLargeArrayEpoch))
	}
	v.RefreshGeneration++
}

// refreshNativeCards republishes the relocatable object-card backing after
// append/remove/clear operations. In-place range coalescing needs no refresh.
func (c *Collector) refreshNativeCards() {
	if c == nil || c.nativeView == nil {
		return
	}
	v := c.nativeView
	v.ObjectCards = sliceData(c.objectCards)
	v.ObjectCardCount = uint32(len(c.objectCards))
	v.RefreshGeneration++
}

// refreshNativeHandles updates only allocation-mutated handle metadata. A
// nursery allocation cannot relocate any heap-space backing, so rewriting all
// five space descriptors on every hot allocation is redundant. Collection,
// large-space growth, and Tiny allocation continue to publish the full view.
func (c *Collector) refreshNativeHandles() {
	if c == nil || c.nativeView == nil {
		return
	}
	v := c.nativeView
	v.Handles = sliceData(c.handles)
	v.HandleCount = uint32(len(c.handles))
	v.RefreshGeneration++
}

// NativeView returns the collector-owned stable metadata view. The returned
// pointer becomes invalid only after Collector.Close; Close first zeros all
// backing pointers and increments RefreshGeneration.
func (c *Collector) NativeView() *NativeCollectorView {
	if c == nil {
		return nil
	}
	return c.nativeView
}

// NewNativeInstanceView constructs an instance-owned immutable type-map view.
// localTypes must remain alive and unchanged for the view's lifetime.
func NewNativeInstanceView(c *Collector, localTypes []TypeID) *NativeInstanceView {
	view, err := BuildNativeInstanceView(c, localTypes)
	if err != nil {
		return nil
	}
	return view
}

// nativeTypeMapIdentity reports whether every module-local type ID is already
// its canonical collector ID. The map can be an identity prefix of a collector
// that later grows; appended collector types do not change this instance fact.
func nativeTypeMapIdentity(localTypes []TypeID) uint32 {
	for i, typ := range localTypes {
		if typ != TypeID(i) {
			return 0
		}
	}
	return 1
}

// BuildNativeInstanceView constructs and validates the immutable instance view.
// Callers that install the pointer into basedata should use this error-returning
// form so malformed internal state is rejected before native execution.
func BuildNativeInstanceView(c *Collector, localTypes []TypeID) (*NativeInstanceView, error) {
	if c == nil || c.nativeView == nil {
		return nil, fmt.Errorf("gc: native collector view is unavailable")
	}
	identity := nativeTypeMapIdentity(localTypes)
	view := &NativeInstanceView{
		Version:        NativeABIVersion,
		Collector:      uintptr(unsafe.Pointer(c.nativeView)),
		LocalTypes:     sliceData(localTypes),
		LocalTypeCount: uint32(len(localTypes)),
		IdentityTypes:  identity,
		keepTypes:      localTypes,
	}
	if err := ValidateNativeInstanceView(view, c, uint32(len(localTypes))); err != nil {
		return nil, err
	}
	return view, nil
}
