// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

const NativeDeadBatchSupported = !failureInjectionEnabled

const (
	nativeArrayHandleBatch                   = 32
	NativeAllocationChunkBytes        uint32 = 4096
	NativeStructAllocHandleCapacity          = nativeStructHandleBatch
	NativeArrayAllocMaxBytes          uint32 = 256
	NativeLargeArrayAllocMaxBytes     uint32 = 64 << 10
	nativeArrayGenericRefillThreshold uint8  = 9
)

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

type nativeLargeArrayAllocState struct {
	Epoch       uint32
	Cursor      uint32
	Count       uint32
	HandleBase  uint32
	ChunkStart  uint32
	ChunkCursor uint32
	ChunkEnd    uint32
	ChunkBump   uint32
	Handle      uint32
	Rewind      uint32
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

func (c *Collector) PrepareNativeStructAllocation(minObjectBytes uint32) bool          { return false }
func (c *Collector) PrepareNativeDeadStructAllocation(minObjectBytes uint32) bool      { return false }
func (c *Collector) PrepareNativeArrayAllocation(minObjectBytes uint32) bool           { return false }
func (c *Collector) PrepareNativeArrayAllocationImmediate(minObjectBytes uint32) bool  { return false }
func (c *Collector) PrepareNativeLargeArrayAllocation(objectBytes uint32) bool         { return false }
func (c *Collector) CommitNativeLargeArrayAllocation(typeID TypeID, length uint32) Ref { return Null() }
func (c *Collector) BeginNativeAllocationSequence()                                    {}
func (c *Collector) CancelNativeAllocationBatch()                                      {}
