// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func (f *fn) recordSingleBitTest(off int, reg Reg, bit uint8) {
	if !f.opt(optBranchFold) || !nativeFinalizerEnabled || !f.compactNative() {
		return
	}
	sc := f.scratchState()
	if int(sc.singleBitTestN) == maxFinalizerDeletions {
		return
	}
	storage := sc.compactionStorage()
	storage.singleBits[sc.singleBitTestN] = singleBitTestSite{off: off, reg: reg, bit: bit}
	sc.singleBitTestN++
}

func (f *fn) foldBranchPairs(b []byte, n int, targets []uint64) {
	b = b[:n:n]
	for pc := 0; pc <= len(b)-8; pc += 4 {
		w := rdWord(b, pc)
		cc, ok := bcondSkipOne(w) // B.cond whose displacement is exactly +2 words
		if !ok {
			continue
		}
		mid := pc + 4
		if branchTargeted(targets, mid) {
			continue // something jumps to the middle word — cannot NOP it
		}
		wm := rdWord(b, mid)
		off, ok := uncondBranchImm(wm)
		if !ok {
			continue // middle word is not an unconditional B
		}
		tgt := mid + off
		d := (tgt - pc) / 4
		if d < -(1<<18) || d >= (1<<18) {
			continue // target out of B.cond (imm19) range — keep the two-branch form
		}
		inv := uint32(cc.Invert())
		wrWord(b, pc, 0x54000000|(uint32(d)&0x7FFFF)<<5|inv)
		wrWord(b, mid, nopWord)
		f.recordDeadHole(mid)
		f.stats.peep("br-pair-fold")
		if diagnosticsEnabled && f.stats != nil {
			f.stats.NativeSize.BranchFoldHoleBytes += 4
		}
		pc += 4 // step past the NOP we just wrote
	}
}

func (f *fn) forwardStoreLoads(b []byte, n int, targets []uint64) {
	b = b[:n:n]
	for pc := 0; pc <= len(b)-8; pc += 4 {
		if f.forwardStoreLoadAt(b, n, pc, targets, true) {
			pc += 4 // step past the word we just rewrote
		}
	}
}

// recordDeadHole retains explicit hole positions in the branch-target map after
// the target scan is complete. Negative keys cannot be valid function-relative
// branch targets, so this reuses existing scratch without another allocation or
// per-function slice. The finalizer decodes these entries before compaction.
func (f *fn) recordDeadHole(off int) {
	if !nativeFinalizerEnabled || !f.compactNative() {
		return
	}
	sc := f.scratchState()
	if int(sc.deadHoleN) == maxFinalizerDeletions {
		sc.deadHoleOverflow = true
		return
	}
	storage := sc.compactionStorage()
	storage.deadHoles[sc.deadHoleN] = off
	sc.deadHoleN++
	if nativeFinalizerValidate {
		f.recordFinalizerMarker(off, markerDeadHole)
	}
}

// uncondBranchImm returns the signed word displacement of an unconditional `B`
// (imm26), or ok=false if w is not a plain B (BL is excluded).
func uncondBranchImm(w uint32) (int, bool) {
	if w&0xFC000000 != 0x14000000 { // B: 000101 imm26
		return 0, false
	}
	d := int(w & 0x03FFFFFF)
	if d&(1<<25) != 0 {
		d -= 1 << 26
	}
	return d * 4, true
}
