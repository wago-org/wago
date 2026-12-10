// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"math/bits"
	"unsafe"

	"github.com/wago-org/wago/internal/gc/cage"
	"github.com/wago-org/wago/internal/gc/types"
)

// computeTodoPureGo delegates to the 4×-unrolled 64-bit SWAR kernel so all
// non-SIMD targets, TinyGo, and differential tests share the exact same
// full-word-saturated implementation.
func computeTodoPureGo(todo, mark, scanned *[cage.BitmapWords]uint64) uint64 {
	return swarComputeTodo64(todo, mark, scanned)
}

// scanBlockGreenTea executes Green-Tea block-batched scanning (Section 5.4):
// 1. Computes todo = MarkBits &^ ScannedBits and sets ScannedBits |= todo using
//    the SIMD kernel (NEON on arm64, SSE2/AVX2 on amd64, pure-Go fallback).
// 2. Scans every set bit in todo linearly in address order.
func (s *Store) scanBlockGreenTea(blk *cage.BlockHeader) (scannedBytes int64, markedAny bool) {
	var todo [cage.BitmapWords]uint64
	var any uint64
	if s.cfg.UsePureGoScanner {
		any = computeTodoPureGo(&todo, &blk.MarkBits, &blk.ScannedBits)
	} else {
		any = computeTodoSIMD(&todo, &blk.MarkBits, &blk.ScannedBits)
	}
	if any == 0 {
		return 0, false
	}

	blkBase := uintptr(unsafe.Pointer(blk))
	ownerIsCand := blk.IsEvacCandidate != 0

	// Linear address-order scan over set bits in todo (granules >= FirstUsableGran).
	// Skip empty 256-bit (4-word) super-chunks in one SWAR OR before bit-jumping.
	for base := cage.FirstUsableGran >> 6; base < cage.BitmapWords; base += 4 {
		if (todo[base]|todo[base+1])|(todo[base+2]|todo[base+3]) == 0 {
			continue
		}
		for w := base; w < base+4; w++ {
			bitsWord := todo[w]
			for bitsWord != 0 {
				tz := bits.TrailingZeros64(bitsWord)
				bitsWord &= bitsWord - 1
				gran := (w << 6) + tz
				objAddr := blkBase + uintptr(gran)<<cage.GranuleShift
				hdr := *(*uint32)(unsafe.Pointer(objAddr))
				if hdr == 0 || types.IsForwarded(hdr) || types.HeaderIsPointerFree(hdr) {
					continue
				}
				desc := s.Engine.Registry.Lookup(types.HeaderTypeID(hdr))
				if desc == nil || desc.IsPointerFree() {
					continue
				}
				if desc.IsArray() {
					length := *(*uint32)(unsafe.Pointer(objAddr + types.ArrayLengthOffset))
					baseAddr := objAddr + types.ArrayPayloadOffset
					for i := uint32(0); i < length; i++ {
						slotAddr := baseAddr + uintptr(i)*4
						r := *(*types.WasmRef)(unsafe.Pointer(slotAddr))
						if s.markRef(r) {
							markedAny = true
						}
						s.recordIncomingSlot(slotAddr, r, ownerIsCand)
					}
					scannedBytes += int64(desc.ObjectSize(length))
					continue
				}
				// Struct / Exn: walk PtrBitmap + PtrBitmapExt.
				bm := desc.PtrBitmap
				for bm != 0 {
					btz := bits.TrailingZeros64(bm)
					bm &= bm - 1
					slotAddr := objAddr + uintptr(btz)*4
					r := *(*types.WasmRef)(unsafe.Pointer(slotAddr))
					if s.markRef(r) {
						markedAny = true
					}
					s.recordIncomingSlot(slotAddr, r, ownerIsCand)
				}
				for wi, ext := range desc.PtrBitmapExt {
					baseWord := uintptr(64 + wi*64)
					for ext != 0 {
						btz := bits.TrailingZeros64(ext)
						ext &= ext - 1
						slotAddr := objAddr + (baseWord+uintptr(btz))*4
						r := *(*types.WasmRef)(unsafe.Pointer(slotAddr))
						if s.markRef(r) {
							markedAny = true
						}
						s.recordIncomingSlot(slotAddr, r, ownerIsCand)
					}
				}
				scannedBytes += int64(desc.Size)
			}
		}
	}
	return scannedBytes, markedAny
}
