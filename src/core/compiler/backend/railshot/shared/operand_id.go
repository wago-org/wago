// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

// OperandID is a stable coordinate in a chunked operand tape. Its low
// 16 bits hold the slot plus one, leaving a zero ID for an absent operand.
type OperandID uint32

const (
	FirstOperandID  OperandID = 1
	MaxOperandSlots           = 1<<16 - 1
	MaxOperandChunk           = 1<<16 - 1
)

// NewOperandID packs an allocated slot in an existing chunk.
func NewOperandID(chunk, slot int) OperandID {
	return OperandID(chunk)<<16 | OperandID(slot+1)
}

func (id OperandID) Chunk() int { return int(id >> 16) }
func (id OperandID) Slot() int  { return int(uint16(id)) - 1 }

// PackOperandPair shares a record's 64-bit literal slot with two operand links.
func PackOperandPair(left, right OperandID) int64 {
	return int64(uint64(left) | uint64(right)<<32)
}

func UnpackOperandPair(payload int64) (OperandID, OperandID) {
	return OperandID(uint32(payload)), OperandID(uint64(payload) >> 32)
}

// PackMemoryOperand stores load flags and one-based borrowed local ownership
// in the literal word of a memory operand. A borrow of -1 means the tape
// record owns its address register.
func PackMemoryOperand(borrow int, flags uint32) int64 {
	return int64(uint64(flags)<<32 | uint64(uint32(borrow+1)))
}

func MemoryOperandFlags(payload int64) uint32 { return uint32(uint64(payload) >> 32) }
func MemoryOperandBorrow(payload int64) int   { return int(uint32(payload)) - 1 }
