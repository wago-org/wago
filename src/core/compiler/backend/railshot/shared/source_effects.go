// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

// SourceEffects describes observable WebAssembly behavior, not native
// register clobbers or safepoints. Unknown instructions conservatively carry
// every effect until their complete opcode and immediates are classified.
type SourceEffects uint16

const (
	SourceMemoryRead SourceEffects = 1 << iota
	SourceMemoryWrite
	SourceMayTrap
	SourceCall
	SourceSynchronize
	SourceGC
	SourceControl
	SourceLocalRead
	SourceLocalWrite
	SourceGlobalRead
	SourceGlobalWrite
	SourceTableRead
	SourceTableWrite
)

const SourceUnknown = SourceMemoryRead | SourceMemoryWrite | SourceMayTrap | SourceCall | SourceSynchronize | SourceGC | SourceControl | SourceLocalRead | SourceLocalWrite | SourceGlobalRead | SourceGlobalWrite | SourceTableRead | SourceTableWrite

// OpcodeEffects classifies common scalar instructions. Prefixes and other
// instructions stay conservative until their full operands can be inspected.
func OpcodeEffects(op byte) SourceEffects {
	entry := integerOpcode[op]
	if entry != 0 {
		if entry&integerMayTrap != 0 {
			return SourceMayTrap
		}
		return 0
	}
	switch {
	case op >= 0x28 && op <= 0x35:
		return SourceMemoryRead | SourceMayTrap
	case op >= 0x36 && op <= 0x3e:
		return SourceMemoryWrite | SourceMayTrap
	}
	switch op {
	case 0x01, 0x41, 0x42, 0x43, 0x44:
		return 0
	case 0x20:
		return SourceLocalRead
	case 0x21, 0x22:
		return SourceLocalWrite
	case 0x23:
		return SourceGlobalRead
	case 0x24:
		return SourceGlobalWrite
	case 0x25:
		return SourceTableRead | SourceMayTrap
	case 0x26:
		return SourceTableWrite | SourceMayTrap
	default:
		return SourceUnknown
	}
}

// SourceMemoryTrap records independently removable causes of a memory trap.
type SourceMemoryTrap uint8

const (
	SourceBoundsTrap SourceMemoryTrap = 1 << iota
	// SourceOtherMemoryTrap includes alignment and any unrefined trap cause.
	SourceOtherMemoryTrap
)

// SourceMemoryAccess describes one scalar access relative to a separately
// proven base. Relative offsets may be negative after address normalization.
// An absent proof or an unrepresentable range never establishes disjointness.
// Traps must cover all possible trap causes; zero means they are unclassified.
type SourceMemoryAccess struct {
	RelativeOffset int64
	MemoryIndex    uint32
	Width          uint8
	Effects        SourceEffects
	Traps          SourceMemoryTrap
}

// WithProvenBounds removes only the bounds-trap dependency. The memory access
// remains observable to later memory and synchronization decisions.
func (a SourceMemoryAccess) WithProvenBounds() SourceMemoryAccess {
	if a.Traps&SourceBoundsTrap != 0 {
		a.Traps &^= SourceBoundsTrap
		// A scalar memory access can only discard its trap dependency when
		// its other effects have also been classified. A combined or unknown
		// descriptor may include calls or other independently trapping work.
		const scalarEffects = SourceMemoryRead | SourceMemoryWrite | SourceMayTrap
		if a.Traps == 0 && a.Effects & ^scalarEffects == 0 {
			a.Effects &^= SourceMayTrap
		}
	}
	return a
}

// DisjointSourceMemoryAccesses is deliberately conservative about multiple
// memory indices: distinct imports can designate the same underlying memory.
// sameBase must prove the complete dynamic address base is equal, rather than
// merely asserting that the two addresses have the same type or shape.
// Unclassified accesses or descriptors containing other effects cannot be
// represented completely by these ranges.
// A true result proves disjoint addresses, not that trapping accesses may move.
func DisjointSourceMemoryAccesses(a, b SourceMemoryAccess, sameBase bool) bool {
	const scalarMemory = SourceMemoryRead | SourceMemoryWrite | SourceMayTrap
	const memoryAccess = SourceMemoryRead | SourceMemoryWrite
	if a.Effects&memoryAccess == 0 || b.Effects&memoryAccess == 0 ||
		(a.Effects|b.Effects)&^scalarMemory != 0 {
		return false
	}
	return DisjointScalarMemoryRanges(a, b, sameBase)
}

// DisjointScalarMemoryRanges tests only address ranges. Callers must already
// have proved that both descriptors describe scalar memory accesses and that
// no other effects are being reordered. Trap ordering remains a separate proof.
func DisjointScalarMemoryRanges(a, b SourceMemoryAccess, sameBase bool) bool {
	if !sameBase || a.MemoryIndex != b.MemoryIndex || a.Width == 0 || b.Width == 0 {
		return false
	}
	const maxInt64 = int64(^uint64(0) >> 1)
	if a.RelativeOffset > maxInt64-int64(a.Width) || b.RelativeOffset > maxInt64-int64(b.Width) {
		return false
	}
	return a.RelativeOffset+int64(a.Width) <= b.RelativeOffset || b.RelativeOffset+int64(b.Width) <= a.RelativeOffset
}
