// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "os"

var repeatedStoreRegionEnabled = os.Getenv("WAGO_ARM64_NO_REPEATED_STORE_REGION") != "1"

// A short NOP run is cheap enough to leave size-stable. Longer deleted regions
// would still consume frontend bandwidth on every execution, so skip them with
// one direct branch. The fold already proves that no native entry lands inside
// the removed region.
const minRepeatedStoreBranchWords = 8

// Keep each link local. Longer runs are discovered as a chain, so the compiler
// never scans a multi-kilobyte window just to find the next repeated block.
const maxRepeatedStoreDistance = 384

// Keep scratch-constant reuse local to one short straight-line expression
// group; longer-lived constants belong in the ordinary allocator.
const maxScratchConstantReloadDistance = 64

func repeatedStoreOriginsCover(b []byte, first, second, words int, origins []uint64) bool {
	for i := 0; i < words; i++ {
		a, c := first+4*i, second+4*i
		if repeatRegionStore(rdWord(b, a)) && (!branchTargeted(origins, a) || !branchTargeted(origins, c)) {
			return false
		}
	}
	return true
}

func repeatRegionWord(w uint32) bool {
	return w == nopWord || w&0x7f800000 == 0x52800000 || repeatRegionStore(w)
}

func repeatRegionAnyStore(w uint32) bool {
	if repeatRegionStore(w) || w&0x3b200c00 == 0x38000000 && w&(1<<26) == 0 && w&(1<<22) == 0 {
		return true
	}
	return w&0xffe0fc00 == 0xbc206800 || w&0xffe0fc00 == 0xfc206800 || w&0xffc00000 == 0xbd000000 || w&0xffc00000 == 0xfd000000
}

// Admit only addresses derived from the reserved linear-memory base. Native
// stores to globals, frames, or runtime state need a different effect model.
func repeatLinearStoreRegion(b []byte, first, words int, targets []uint64, entries []int) bool {
	if first < 4 || first+4*words > len(b) || branchTargeted(targets, first) {
		return false
	}
	for _, e := range entries {
		if e == first {
			return false
		}
	}
	a := rdWord(b, first-4)
	index := a >> 16 & 31
	if a&0xffe0fc00 != 0x8b000000 || a&31 != 16 || a>>5&31 != 26 || index == 16 || index == 26 || index == 31 {
		return false
	}
	for i := 0; i < words; i++ {
		w := rdWord(b, first+4*i)
		if repeatRegionStore(w) && w>>5&31 != 16 && w>>5&31 != 26 {
			return false
		}
		x, ok := nativeLoopConstExitWord(w)
		if !ok || x.writes&(1<<16|1<<26) != 0 {
			return false
		}
	}
	return true
}

func repeatedStoreRegionLocalSafe(b []byte, first, second, words int, targets []uint64, entries []int) bool {
	if words < 4 || words > 24 || first < 0 || second < first+4*words || second+4*words > len(b) || second-(first+4*words) > maxRepeatedStoreDistance {
		return false
	}
	endFirst, endSecond := first+4*words, second+4*words
	var readsBefore, writes uint32
	stores := 0
	for i := 0; i < words; i++ {
		a, c := first+4*i, second+4*i
		w := rdWord(b, a)
		if w != rdWord(b, c) || !repeatRegionWord(w) {
			return false
		}
		if repeatRegionStore(w) {
			// The effect decoder omits SP; do not infer its stability here.
			if w>>5&31 == 31 {
				return false
			}
			stores++
		}
		x, ok := nativeLoopConstExitWord(w)
		if !ok {
			return false
		}
		readsBefore |= x.reads &^ writes
		writes |= x.writes
		if i > 0 && (branchTargeted(targets, a) || branchTargeted(targets, c)) {
			return false
		}
	}
	if stores < 2 || readsBefore&writes != 0 {
		return false
	}
	relevant := readsBefore | writes
	for _, e := range entries {
		if e > first && e < endSecond {
			return false
		}
	}
	for at := endFirst; at < second; at += 4 {
		w := rdWord(b, at)
		if to, branch := branchTarget(at, w); branch {
			if w&0xfc000000 == 0x94000000 || to <= at && to >= first && to < endSecond {
				return false
			}
			continue
		}
		if repeatRegionAnyStore(w) {
			return false
		}
		// SP is excluded from the generic register-effect masks. A stack
		// adjustment could invalidate addresses captured through another GPR.
		if w&0xffc0001f == 0x9100001f {
			return false
		}
		x, ok := nativeLoopConstExitWord(w)
		if !ok || x.writes&relevant != 0 {
			return false
		}
	}
	return true
}

func repeatedStoreRegionBranchesSafe(b []byte, first, second, words int) bool {
	endFirst, endSecond := first+4*words, second+4*words
	for at := 0; at+4 <= len(b); at += 4 {
		to, branch := branchTarget(at, rdWord(b, at))
		if !branch {
			continue
		}
		if to > first && to < endFirst || to > second && to < endSecond {
			return false
		}
		if to >= endFirst && to <= second && (at < endFirst || at >= second) {
			return false
		}
	}
	return true
}

func repeatedStoreRegionSafe(b []byte, first, second, words int, targets []uint64, entries []int) bool {
	return repeatedStoreRegionLocalSafe(b, first, second, words, targets, entries) && repeatedStoreRegionBranchesSafe(b, first, second, words)
}

func repeatedStoreChainBranchPrefix(b []byte, first int, matches []int, words int) int {
	safe := len(matches)
	for at := 0; safe != 0 && at+4 <= len(b); at += 4 {
		to, branch := branchTarget(at, rdWord(b, at))
		if !branch {
			continue
		}
		anchor := first
		for i, second := range matches[:safe] {
			endFirst, endSecond := anchor+4*words, second+4*words
			if to > anchor && to < endFirst || to > second && to < endSecond {
				safe = i
				break
			}
			if to >= endFirst && to <= second && (at < endFirst || at >= second) {
				safe = i
				break
			}
			anchor = second
		}
	}
	return safe
}

func removeRepeatedStoreRegion(b []byte, second, words int) {
	clearFrom, endSecond := second, second+4*words
	if words >= minRepeatedStoreBranchWords {
		wrWord(b, second, 0x14000000|uint32(words)&0x03ffffff)
		clearFrom += 4
	}
	for at := clearFrom; at < endSecond; at += 4 {
		wrWord(b, at, nopWord)
	}
}

// repeatStoreRegionAt removes the second of two identical bounded store
// sequences only when the first dominates it, every input and written register
// is unchanged between them, and the intervening region has no stores or calls.
func repeatStoreRegionAt(b []byte, first, second, words int, targets []uint64, entries []int) bool {
	if !repeatedStoreRegionSafe(b, first, second, words, targets, entries) {
		return false
	}
	removeRepeatedStoreRegion(b, second, words)
	return true
}
