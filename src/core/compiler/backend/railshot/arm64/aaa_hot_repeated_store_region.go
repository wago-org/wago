// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// truncateNativeCode preserves the assembler's existing rollback behavior and
// discards provenance for bytes that may subsequently be reused for other code.
func (f *fn) truncateNativeCode(n int) {
	if f.sc != nil && f.sc.repeatedStoreOriginsSet && n < len(f.sc.repeatedStoreOrigins)*256 {
		word, bit := n>>8, uint((n>>2)&63)
		f.sc.repeatedStoreOrigins[word] &= (uint64(1) << bit) - 1
		clear(f.sc.repeatedStoreOrigins[word+1:])
	}
	f.a.B = f.a.B[:n]
}

// Record only native stores emitted directly by an unshared Wasm constant
// store. The fixed bitset is reused per function and does not retain code.
func (f *fn) recordRepeatedWasmStores(start, end int) {
	if f.threadedMemory0 || f.moduleEH || f.loopInterruptible() || len(f.customInstructions) != 0 {
		return
	}
	sc := f.scratchState()
	for pc := start; pc+4 <= end && pc>>8 < len(sc.repeatedStoreOrigins); pc += 4 {
		if repeatRegionStore(rdWord(f.a.B, pc)) {
			bit := uint64(1) << ((pc >> 2) & 63)
			if sc.repeatedStoreOrigins[pc>>8]&bit == 0 && sc.repeatedStoreOriginsN != ^uint16(0) {
				sc.repeatedStoreOriginsN++
			}
			sc.repeatedStoreOrigins[pc>>8] |= bit
			sc.repeatedStoreOriginsSet = true
		}
	}
}

func repeatRegionStore(w uint32) bool {
	return w&0x3b000000 == 0x39000000 && w&(1<<26) == 0 && w>>22&3 == 0 || w&0x3fe00c00 == 0x38200800
}

func nativeEntryAt(entries []int, at int) bool {
	for _, entry := range entries {
		if entry == at {
			return true
		}
	}
	return false
}

// scratchConstantReloadAt removes a redundant one-instruction MOVZ into X17.
// The nearest earlier write to X17 must be the exact same MOVZ, and every
// intervening instruction must be straight-line code that preserves X17.
// Removing a nontrapping register write leaves all memory effects and trap
// positions unchanged.
func scratchConstantReloadAt(b []byte, moveAt int, targets []uint64, entries []int) bool {
	if moveAt < 4 || moveAt+4 > len(b) {
		return false
	}
	move := rdWord(b, moveAt)
	if move&0x7f80001f != 0x52800011 || branchTargeted(targets, moveAt) || nativeEntryAt(entries, moveAt) {
		return false
	}
	limit := moveAt - maxScratchConstantReloadDistance
	if limit < 0 {
		limit = 0
	}
	for at := moveAt - 4; at >= limit; at -= 4 {
		w := rdWord(b, at)
		effect, ok := nativeLoopConstExitWord(w)
		if !ok {
			return false
		}
		if effect.writes&uint32(1<<X17) != 0 {
			if w != move {
				return false
			}
			wrWord(b, moveAt, nopWord)
			return true
		}
		if branchTargeted(targets, at) || nativeEntryAt(entries, at) {
			return false
		}
	}
	return false
}
