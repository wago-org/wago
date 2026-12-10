// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package types defines the unified 32-bit WasmRef encoding, 4-byte object
// header format, canonical TypeDesc layout, and refcounted Engine TypeRegistry.
package types

// WasmRef is the unified 32-bit reference encoding shared across any, extern,
// and exn (Invariant 2: any.convert_extern and extern.convert_any are 0-op).
type WasmRef = uint32

const (
	NullRef WasmRef = 0x0000_0000

	// HeapRefMin is the smallest valid heap WasmRef (64 KiB >> 2 = 0x4000).
	HeapRefMin WasmRef = 0x0000_4000
	// HeapRefMax is the largest valid even heap WasmRef (< 15 GiB >> 2).
	HeapRefMax WasmRef = 0xEFFF_FFFE

	// ExternValBase is the start of the ExternValTable handle space
	// (decodes into the permanently uncommitted [15 GiB, 16 GiB) trap zone).
	ExternValBase WasmRef = 0xF000_0000
)

// IsNull reports whether r is ref.null.
func IsNull(r WasmRef) bool { return r == NullRef }

// IsI31 reports whether r is an unboxed 31-bit integer (odd).
func IsI31(r WasmRef) bool { return (r & 1) == 1 }

// IsHeapRef reports whether r is a non-null heap object reference in [64KiB, 15GiB).
func IsHeapRef(r WasmRef) bool {
	return (r&1) == 0 && (r-HeapRefMin) < (ExternValBase-HeapRefMin)
}

// IsExternVal reports whether r is an ExternValTable handle (>= 0xF000_0000, even).
func IsExternVal(r WasmRef) bool {
	return (r&1) == 0 && r >= ExternValBase
}

// EncodeI31 encodes a 31-bit integer into a WasmRef.
func EncodeI31(v int32) WasmRef { return (uint32(v) << 1) | 1 }

// DecodeI31Signed decodes a signed 31-bit integer from an i31 WasmRef.
func DecodeI31Signed(r WasmRef) int32 { return int32(r) >> 1 }

// DecodeI31Unsigned decodes an unsigned 31-bit integer from an i31 WasmRef.
func DecodeI31Unsigned(r WasmRef) uint32 { return r >> 1 }

// EncodeExternVal encodes a 0-based ExternValTable index into a WasmRef.
func EncodeExternVal(idx uint32) WasmRef { return ExternValBase + (idx << 1) }

// DecodeExternVal extracts the 0-based ExternValTable index from an extern handle.
func DecodeExternVal(r WasmRef) uint32 { return (r - ExternValBase) >> 1 }

// 4-byte Object Header encoding (at offset 0 of every 8-byte-aligned heap object):
//   Live:      [ TypeID (24 bits, 31..8) | Flags (7 bits, 7..1) | 0 ]
//   Forwarded: [ newRef (31 bits, 31..1)                        | 1 ]
const (
	HeaderForwardBit      uint32 = 1 << 0
	HeaderFlagIsArray     uint32 = 1 << 1
	HeaderFlagIsExn       uint32 = 1 << 2
	HeaderFlagPointerFree uint32 = 1 << 3
	HeaderFlagFinal       uint32 = 1 << 4
	HeaderTypeShift              = 8

	ObjectHeaderSize   = 4
	ArrayLengthOffset  = 4
	ArrayPayloadOffset = 8
)

// MakeLiveHeader constructs the immutable 4-byte header for a live heap object.
func MakeLiveHeader(id TypeID, flags uint32) uint32 {
	return (uint32(id) << HeaderTypeShift) | (flags & 0xFE)
}

// IsForwarded reports whether a 4-byte object header is a STW forwarding pointer.
func IsForwarded(hdr uint32) bool { return (hdr & HeaderForwardBit) != 0 }

// MakeForwardedHeader constructs a forwarding header pointing to newRef.
// Because newRef is an even WasmRef, newRef|1 preserves all 31 upper bits.
func MakeForwardedHeader(newRef WasmRef) uint32 { return newRef | HeaderForwardBit }

// ForwardedRef extracts the target WasmRef from a forwarding header.
func ForwardedRef(hdr uint32) WasmRef { return hdr &^ HeaderForwardBit }

// HeaderTypeID extracts the 24-bit TypeID from a live object header.
func HeaderTypeID(hdr uint32) TypeID { return TypeID(hdr >> HeaderTypeShift) }

// HeaderIsArray reports whether the live header has HeaderFlagIsArray set.
func HeaderIsArray(hdr uint32) bool { return (hdr & HeaderFlagIsArray) != 0 }

// HeaderIsExn reports whether the live header has HeaderFlagIsExn set.
func HeaderIsExn(hdr uint32) bool { return (hdr & HeaderFlagIsExn) != 0 }

// HeaderIsPointerFree reports whether the live header has HeaderFlagPointerFree set.
func HeaderIsPointerFree(hdr uint32) bool { return (hdr & HeaderFlagPointerFree) != 0 }

// Align8 rounds n up to the next multiple of 8 (minimum 8 for heap objects).
func Align8(n uint32) uint32 {
	if n < 8 {
		return 8
	}
	return (n + 7) &^ 7
}
