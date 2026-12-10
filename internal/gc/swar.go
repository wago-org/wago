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
)

// 64-bit full-word-saturation SWAR masks over the 1-byte-per-512B dual-bit card table.
// Each uint64 spans 8 consecutive cards = 4 KiB of heap; 4× unrolling saturates
// 4 independent 64-bit registers = 32 cards = 16 KiB of heap per iteration.
const (
	swarMaskMinor64 uint64 = 0x0101010101010101
	swarMaskCycle64 uint64 = 0x0202020202020202
)

// swarComputeTodo64 computes todo[i] = mark[i] &^ scanned[i] and updates
// scanned[i] |= todo[i] across all 64 uint64 bitmap words (512 bytes) using
// 4×-unrolled 64-bit SWAR (256 bits/iter, zero branches). Serves as the
// high-throughput fallback for all non-SIMD targets and TinyGo.
func swarComputeTodo64(todo, mark, scanned *[cage.BitmapWords]uint64) uint64 {
	var any0, any1, any2, any3 uint64
	for i := 0; i < cage.BitmapWords; i += 4 {
		m0, m1, m2, m3 := mark[i], mark[i+1], mark[i+2], mark[i+3]
		s0, s1, s2, s3 := scanned[i], scanned[i+1], scanned[i+2], scanned[i+3]
		t0 := m0 &^ s0
		t1 := m1 &^ s1
		t2 := m2 &^ s2
		t3 := m3 &^ s3
		todo[i], todo[i+1], todo[i+2], todo[i+3] = t0, t1, t2, t3
		scanned[i], scanned[i+1], scanned[i+2], scanned[i+3] = s0|t0, s1|t1, s2|t2, s3|t3
		any0 |= t0
		any1 |= t1
		any2 |= t2
		any3 |= t3
	}
	return (any0 | any1) | (any2 | any3)
}

// swarHasMinorDirty reports whether any card byte in cards has CardMinorDirty
// (bit 0) set, scanning 32 cards (4 × uint64 = 16 KiB of heap) per iteration.
func swarHasMinorDirty(cards []byte) bool {
	n := len(cards)
	if n == 0 {
		return false
	}
	if n >= 64 {
		aligned := n &^ 63
		if hybridHasMinorDirtyCards(&cards[0], aligned) != 0 {
			return true
		}
		if aligned == n {
			return false
		}
		return swarHasMinorDirtyPure(cards[aligned:])
	}
	return swarHasMinorDirtyPure(cards)
}

func swarHasMinorDirtyPure(cards []byte) bool {
	n := len(cards)
	if n == 0 {
		return false
	}
	base := unsafe.Pointer(&cards[0])
	i := 0
	for ; i+32 <= n; i += 32 {
		w0 := *(*uint64)(unsafe.Add(base, i))
		w1 := *(*uint64)(unsafe.Add(base, i+8))
		w2 := *(*uint64)(unsafe.Add(base, i+16))
		w3 := *(*uint64)(unsafe.Add(base, i+24))
		if ((w0 | w1) | (w2 | w3))&swarMaskMinor64 != 0 {
			return true
		}
	}
	for ; i+8 <= n; i += 8 {
		if *(*uint64)(unsafe.Add(base, i))&swarMaskMinor64 != 0 {
			return true
		}
	}
	for ; i < n; i++ {
		if cards[i]&cage.CardMinorDirty != 0 {
			return true
		}
	}
	return false
}

// swarCountCycleDirty counts cards with CardCycleDirty (bit 1) set using
// 4×-unrolled 64-bit SWAR + hardware popcount (8 instructions per 32 KiB block).
func swarCountCycleDirty(cards []byte) int {
	n := len(cards)
	if n == 0 {
		return 0
	}
	base := unsafe.Pointer(&cards[0])
	total := 0
	i := 0
	for ; i+32 <= n; i += 32 {
		w0 := *(*uint64)(unsafe.Add(base, i)) & swarMaskCycle64
		w1 := *(*uint64)(unsafe.Add(base, i+8)) & swarMaskCycle64
		w2 := *(*uint64)(unsafe.Add(base, i+16)) & swarMaskCycle64
		w3 := *(*uint64)(unsafe.Add(base, i+24)) & swarMaskCycle64
		total += bits.OnesCount64(w0) + bits.OnesCount64(w1) + bits.OnesCount64(w2) + bits.OnesCount64(w3)
	}
	for ; i+8 <= n; i += 8 {
		total += bits.OnesCount64(*(*uint64)(unsafe.Add(base, i)) & swarMaskCycle64)
	}
	for ; i < n; i++ {
		if cards[i]&cage.CardCycleDirty != 0 {
			total++
		}
	}
	return total
}

// swarClearCycleDirty clears CardCycleDirty (bit 1) across all cards in 64-bit
// full-word stores (4× unrolled).
func swarClearCycleDirty(cards []byte) {
	n := len(cards)
	if n == 0 {
		return
	}
	if n >= 64 {
		aligned := n &^ 63
		hybridClearCycleDirtyCards(&cards[0], aligned)
		if aligned == n {
			return
		}
		swarClearCycleDirtyPure(cards[aligned:])
		return
	}
	swarClearCycleDirtyPure(cards)
}

func swarClearCycleDirtyPure(cards []byte) {
	n := len(cards)
	if n == 0 {
		return
	}
	base := unsafe.Pointer(&cards[0])
	i := 0
	for ; i+32 <= n; i += 32 {
		p0 := (*uint64)(unsafe.Add(base, i))
		p1 := (*uint64)(unsafe.Add(base, i+8))
		p2 := (*uint64)(unsafe.Add(base, i+16))
		p3 := (*uint64)(unsafe.Add(base, i+24))
		*p0 &^= swarMaskCycle64
		*p1 &^= swarMaskCycle64
		*p2 &^= swarMaskCycle64
		*p3 &^= swarMaskCycle64
	}
	for ; i+8 <= n; i += 8 {
		*(*uint64)(unsafe.Add(base, i)) &^= swarMaskCycle64
	}
	for ; i < n; i++ {
		cards[i] &^= cage.CardCycleDirty
	}
}

// swarClearMinorAndCheckCycle clears CardMinorDirty (bit 0) across all cards
// in 64-bit full-word operations and reports whether any cleared card also had
// CardCycleDirty (bit 1) set.
func swarClearMinorAndCheckCycle(cards []byte) bool {
	n := len(cards)
	if n == 0 {
		return false
	}
	base := unsafe.Pointer(&cards[0])
	var anyCycle uint64
	i := 0
	for ; i+32 <= n; i += 32 {
		p0 := (*uint64)(unsafe.Add(base, i))
		p1 := (*uint64)(unsafe.Add(base, i+8))
		p2 := (*uint64)(unsafe.Add(base, i+16))
		p3 := (*uint64)(unsafe.Add(base, i+24))
		w0, w1, w2, w3 := *p0, *p1, *p2, *p3
		// Only cards that had MinorDirty set contribute to CycleTouched on clear.
		m0 := (w0 & swarMaskMinor64) << 1
		m1 := (w1 & swarMaskMinor64) << 1
		m2 := (w2 & swarMaskMinor64) << 1
		m3 := (w3 & swarMaskMinor64) << 1
		anyCycle |= (w0 & m0) | (w1 & m1) | (w2 & m2) | (w3 & m3)
		if ((w0 | w1) | (w2 | w3))&swarMaskMinor64 != 0 {
			*p0 = w0 &^ swarMaskMinor64
			*p1 = w1 &^ swarMaskMinor64
			*p2 = w2 &^ swarMaskMinor64
			*p3 = w3 &^ swarMaskMinor64
		}
	}
	for ; i+8 <= n; i += 8 {
		p := (*uint64)(unsafe.Add(base, i))
		w := *p
		if w&swarMaskMinor64 != 0 {
			anyCycle |= w & ((w & swarMaskMinor64) << 1)
			*p = w &^ swarMaskMinor64
		}
	}
	for ; i < n; i++ {
		b := cards[i]
		if b&cage.CardMinorDirty != 0 {
			cards[i] = b &^ cage.CardMinorDirty
			if b&cage.CardCycleDirty != 0 {
				anyCycle |= 1
			}
		}
	}
	return anyCycle != 0
}

// swarVisitMinorDirtyCards scans cards using 64-bit SWAR (skipping 32 clean
// cards = 16 KiB per check), invokes visit(cardIdx) for each card with
// CardMinorDirty set, clears CardMinorDirty in bulk word stores, and returns
// true if any visited card also had CardCycleDirty set.
func swarVisitMinorDirtyCards(cards []byte, visit func(cardIdx int)) bool {
	n := len(cards)
	if n == 0 {
		return false
	}
	base := unsafe.Pointer(&cards[0])
	var anyCycle uint64
	i := 0
	for ; i+32 <= n; i += 32 {
		w0 := *(*uint64)(unsafe.Add(base, i))
		w1 := *(*uint64)(unsafe.Add(base, i+8))
		w2 := *(*uint64)(unsafe.Add(base, i+16))
		w3 := *(*uint64)(unsafe.Add(base, i+24))
		if ((w0 | w1) | (w2 | w3))&swarMaskMinor64 == 0 {
			continue
		}
		words := [4]uint64{w0, w1, w2, w3}
		for k := 0; k < 4; k++ {
			w := words[k]
			dirty := w & swarMaskMinor64
			if dirty == 0 {
				continue
			}
			wordOff := i + k*8
			for dirty != 0 {
				lane := bits.TrailingZeros64(dirty) >> 3
				visit(wordOff + lane)
				dirty &= dirty - 1
			}
			anyCycle |= w & ((w & swarMaskMinor64) << 1)
			p := (*uint64)(unsafe.Add(base, wordOff))
			*p = *p &^ swarMaskMinor64
		}
	}
	for ; i+8 <= n; i += 8 {
		p := (*uint64)(unsafe.Add(base, i))
		w := *p
		dirty := w & swarMaskMinor64
		if dirty == 0 {
			continue
		}
		for dirty != 0 {
			lane := bits.TrailingZeros64(dirty) >> 3
			visit(i + lane)
			dirty &= dirty - 1
		}
		anyCycle |= w & ((w & swarMaskMinor64) << 1)
		*p = *p &^ swarMaskMinor64
	}
	for ; i < n; i++ {
		b := cards[i]
		if b&cage.CardMinorDirty != 0 {
			visit(i)
			cards[i] = b &^ cage.CardMinorDirty
			if b&cage.CardCycleDirty != 0 {
				anyCycle |= 1
			}
		}
	}
	return anyCycle != 0
}

// swarVisitCycleDirtyCards scans cards using 64-bit SWAR (skipping 32 clean
// cards = 16 KiB per check) and invokes visit(cardIdx) for each card with
// CardCycleDirty (bit 1) set.
func swarVisitCycleDirtyCards(cards []byte, visit func(cardIdx int)) {
	n := len(cards)
	if n == 0 {
		return
	}
	base := unsafe.Pointer(&cards[0])
	i := 0
	for ; i+32 <= n; i += 32 {
		w0 := *(*uint64)(unsafe.Add(base, i))
		w1 := *(*uint64)(unsafe.Add(base, i+8))
		w2 := *(*uint64)(unsafe.Add(base, i+16))
		w3 := *(*uint64)(unsafe.Add(base, i+24))
		if ((w0 | w1) | (w2 | w3))&swarMaskCycle64 == 0 {
			continue
		}
		words := [4]uint64{w0, w1, w2, w3}
		for k := 0; k < 4; k++ {
			dirty := words[k] & swarMaskCycle64
			if dirty == 0 {
				continue
			}
			wordOff := i + k*8
			for dirty != 0 {
				lane := bits.TrailingZeros64(dirty) >> 3
				visit(wordOff + lane)
				dirty &= dirty - 1
			}
		}
	}
	for ; i+8 <= n; i += 8 {
		dirty := *(*uint64)(unsafe.Add(base, i)) & swarMaskCycle64
		for dirty != 0 {
			lane := bits.TrailingZeros64(dirty) >> 3
			visit(i + lane)
			dirty &= dirty - 1
		}
	}
	for ; i < n; i++ {
		if cards[i]&cage.CardCycleDirty != 0 {
			visit(i)
		}
	}
}
