// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"encoding/binary"
	"runtime"
)

// threadJumpTables rewrites br_table jump-table offsets that point to pure
// unconditional B trampolines so BR jumps directly to the final case target,
// eliminating the second branch on every VM/parser dispatch.
func (f *fn) threadJumpTables() {
	sc := f.scratchState()
	if len(sc.reuseData) == 0 {
		return
	}
	b := f.a.B
	n := len(b) &^ 3
	for _, r := range sc.reuseData {
		if !r.jump || r.start < 0 || r.end > n || r.start >= r.end {
			continue
		}
		for pos := r.start; pos+4 <= r.end; pos += 4 {
			off := int(int32(binary.LittleEndian.Uint32(b[pos:])))
			target := r.start + off
			cur := target
			for hop := 0; hop < 4 && cur >= 0 && cur+4 <= n; hop++ {
				w := binary.LittleEndian.Uint32(b[cur:])
				if w>>26 != 0x05 {
					break
				}
				imm26 := int32(w<<6) >> 6
				next := cur + int(imm26)*4
				if next < 0 || next >= n || next == cur {
					break
				}
				cur = next
			}
			if cur != target {
				binary.LittleEndian.PutUint32(b[pos:], uint32(int32(cur-r.start)))
				f.stats.peep("br-table-direct-target")
			}
		}
	}
}

// finalizePeepholes runs the size-preserving post-assembly peepholes over the
// finalized function code. They share one linear scan's worth of preconditions:
// the code must contain no indirect branch (br_table jump table — its embedded
// data words would be misread and its case stubs are reached through computed
// targets), and each rewrite must not disturb a word another branch targets. So
// the branch-target set is collected once here and threaded into both passes.
func (f *fn) finalizePeepholes(entryOffsets ...int) error {
	compact := nativeFinalizerEnabled && f.compactNative()
	if !f.opt(optRepeatedNativeAddress) && !f.opt(optRepeatedStoreRegion) && !f.opt(optBranchFold) && !f.opt(optStoreLoadFwd) && !f.opt(optGuardedTestCCMP) && !f.opt(optDominatedIndexedBase) && !f.opt(optCommonExitCompare) && !f.opt(optGuardedBooleanXor) && !f.opt(optTakenZeroBranch) && !f.opt(optCsetLineage) && !compact {
		return f.validateIndexedReuse(entryOffsets...)
	}
	// The established size-stable peephole abandons a function when it reaches
	// an indirect branch because jump-table data follows in the instruction
	// stream. Keep that no-rewrite boundary under compaction too: the explicit
	// fragment inventory still lets the finalizer shrink frame reservations and
	// repatch PC-relative words without retaining every branch target in a large
	// map merely to prove local peepholes safe.
	if compact && f.opaqueFragments {
		return f.validateIndexedReuse(entryOffsets...)
	}
	b := f.a.B
	n := len(b) &^ 3 // whole words only
	if n < 8 {
		return f.validateIndexedReuse(entryOffsets...)
	}
	if f.gcDisableLegacyHandleCast && (f.m == nil || f.m.MemCount() == 0) && !f.opaqueFragments && f.a.IndexedReuseCount() == 0 && !compact {
		return nil
	}
	if !f.hasLoop && !f.scopedConstHints.flags.has(hintHasInlineLoopCall) && !compact && !f.opaqueFragments && f.a.IndexedReuseCount() == 0 && f.m != nil && len(f.m.Code) >= 512 {
		return nil
	}
	sc := f.scratchState()
	validateReuse := f.a.IndexedReuseCount() != 0
	if validateReuse && len(sc.reuseData) != 0 {
		// Jump tables and opaque data need their explicit range inventory.
		if err := f.validateIndexedReuse(entryOffsets...); err != nil {
			return err
		}
		validateReuse = false
	}
	if validateReuse {
		f.stats.peep("indexed-reuse-fused-scan")
		for _, entry := range entryOffsets {
			if !f.a.IndexedReuseAcceptsTarget(entry) {
				return errIndexedReuseTarget
			}
		}
	}
	instructions := n / 4
	words := (instructions + 63) / 64
	var targets []uint64
	if words <= len(sc.branchTargetInline) {
		targets = sc.branchTargetInline[:words]
		clear(targets)
	} else if words <= 4096 {
		if cap(sc.branchTargetOverflow) < words {
			sc.branchTargetOverflow = make([]uint64, words)
		} else {
			sc.branchTargetOverflow = sc.branchTargetOverflow[:words]
			clear(sc.branchTargetOverflow)
		}
		targets = sc.branchTargetOverflow
	} else {
		// A giant function gets exact ephemeral backing. Do not retain its
		// high-water in module or parallel-worker scratch.
		targets = make([]uint64, words)
	}
	sc.branchTargets = targets
	threadEligible := f.opt(optTakenZeroBranch) && !f.opaqueFragments && !f.moduleEH && len(f.customInstructions) == 0
	threadCandidate := false
	hasMem := f.m != nil && f.m.MemCount() > 0
	addressEligible := hasMem && f.opt(optRepeatedNativeAddress) && !f.opaqueFragments && !f.moduleEH && !f.loopInterruptible() && len(f.customInstructions) == 0
	var addressSites [32]uint32
	addressSiteN := 0
	gcFastPeep := f.gcDisableLegacyHandleCast && !hasMem && !f.opaqueFragments && f.a.IndexedReuseCount() == 0
	guardedEligible := !gcFastPeep && f.opt(optGuardedBooleanXor) && !f.moduleEH && len(f.customInstructions) == 0 && !f.opaqueFragments
	guardedCandidate := false
	lineageEligible := !gcFastPeep && f.opt(optCsetLineage) && n <= csetLineageFunctionLimit && !f.opaqueFragments && !f.moduleEH && len(f.customInstructions) == 0
	lineageCandidate := false
	firstLineageSet := -1
	lastLineageCandidate := -1
	scratchReloadEligible := !gcFastPeep && f.opt(optRepeatedStoreRegion) && f.hasLoop && !f.threadedMemory0 && !f.moduleEH && !f.loopInterruptible() && !f.opaqueFragments && !profileEnabled && len(f.customInstructions) == 0
	var scratchReloadSites [64]uint32
	scratchReloadN := 0
	lastScratchMove, lastScratchMoveAt := uint32(0), -maxScratchConstantReloadDistance-4
	swapHeadEligible := hasMem && affineSwapForwardEnabled && f.guardMode && f.hasLoop && !f.threadedMemory0 && !f.memoryAddr64(0) &&
		!f.opaqueFragments && !compact && !f.moduleEH && !f.tracksGCFrameRoots() && !f.loopInterruptible() && !f.a.ReserveBranch19 &&
		!profileEnabled && !regallocCheckEnabled && len(f.customInstructions) == 0 && (f.stats == nil || !f.stats.RecordSources)
	var swapHeadSites [8]int
	swapHeadN := 0
	condNegEligible := !gcFastPeep && conditionalNegationEnabled && f.hasLoop && n <= 16<<10 && !f.opaqueFragments && !f.moduleEH &&
		!f.tracksGCFrameRoots() && !compact && !profileEnabled && !regallocCheckEnabled &&
		len(f.customInstructions) == 0 && (f.stats == nil || !f.stats.RecordSources)
	var condNegSites [16]int
	condNegN := 0
	var multiplyCompareSites [16]int
	multiplyCompareN := 0
	multiplyCompareEligible := !gcFastPeep && f.hasLoop && !f.opaqueFragments && !f.moduleEH && len(f.customInstructions) == 0
	branchPairCandidate := false
	var storeLoadSites [64]uint32
	storeLoadN := 0
	storeLoadOverflow := false
	exitCompareCandidate, testCompareCandidate := false, false
	branchFold := f.opt(optBranchFold)
	storeLoad := f.opt(optStoreLoadFwd)
	exitCompare := !gcFastPeep && f.opt(optCommonExitCompare) && !f.opaqueFragments && !f.moduleEH && len(f.customInstructions) == 0
	testCompare := !gcFastPeep && f.opt(optGuardedTestCCMP) && !f.opaqueFragments
	b = b[:n:n]
	// The Darwin scan for loop-free functions omits checks whose eligibility
	// requires f.hasLoop. Keep all other checks in the same order as the
	// general scan below so both paths make the same rewrite decisions.
	if gcFastPeep {
		for pc := 0; pc <= len(b)-4; pc += 4 {
			w := rdWord(b, pc)
			if storeLoad && !storeLoadOverflow && w&0xbfc003e0 == 0xb90003e0 && pc+8 <= n && rdWord(b, pc+4)&^uint32(31) == (w|1<<22)&^uint32(31) {
				if storeLoadN == len(storeLoadSites) || uint64(pc) > uint64(^uint32(0)) {
					storeLoadOverflow = true
				} else {
					storeLoadSites[storeLoadN] = uint32(pc)
					storeLoadN++
				}
			}
			if !compact && isIndirectBranch(w) {
				return nil
			}
			if t, ok := branchTarget(pc, w); ok {
				sc.hasBranchTargets = true
				branchTargetAdd(targets, t, n)
				if branchFold && !branchPairCandidate && w&0xff000010 == 0x54000000 && pc+8 <= n {
					_, skip := bcondSkipOne(w)
					branchPairCandidate = skip && rdWord(b, pc+4)&0xfc000000 == 0x14000000
				}
				if compact && t == pc+4 && w&0xFC000000 != 0x94000000 {
					f.recordBranchNext(pc)
				}
			}
		}
	} else if runtime.GOOS == "darwin" && !f.hasLoop {
		for pc := 0; pc <= len(b)-4; pc += 4 {
			w := rdWord(b, pc)
			// Earlier rewrites cannot introduce frame loads/stores. Record bounded
			// candidates now; overflow falls back to the original whole-function walk.
			if storeLoad && !storeLoadOverflow && w&0xbfc003e0 == 0xb90003e0 && pc+8 <= n && rdWord(b, pc+4)&^uint32(31) == (w|1<<22)&^uint32(31) {
				if storeLoadN == len(storeLoadSites) || uint64(pc) > uint64(^uint32(0)) {
					storeLoadOverflow = true
				} else {
					storeLoadSites[storeLoadN] = uint32(pc)
					storeLoadN++
				}
			}
			if addressEligible && addressSiteN < len(addressSites) && pc+20 <= n && w&0xffe0fc00 == 0x8b000000 && w&31 == 16 && w>>5&31 == 26 && rdWord(b, pc+12) == w {
				addressSites[addressSiteN] = uint32(pc)
				addressSiteN++
			}
			if addressEligible && isIndirectBranch(w) {
				addressEligible = false
			}
			if lineageEligible {
				// No boolean lineage can precede its first CSET. Record the last
				// possible consumer while the native stream is already being read.
				if firstLineageSet < 0 {
					if w&0x7fff0fe0 == 0x1a9f07e0 {
						firstLineageSet = pc
					}
				} else if w & ^uint32(31<<5) == 0x7100001f && pc+8 <= n && csetLineagePair(w, rdWord(b, pc+4)) {
					lineageCandidate = true
					lastLineageCandidate = pc
				}
			}
			if !compact && isIndirectBranch(w) {
				if validateReuse {
					// Peepholes stop at an indirect branch, but validation must also
					// inspect its remaining suffix. The prefix was already checked.
					for at := pc + 4; at <= n-4; at += 4 {
						word := rdWord(b, at)
						if target, ok := branchTarget(at, word); ok && !f.a.IndexedReuseAcceptsTarget(target) {
							return errIndexedReuseTarget
						}
						if word&0x9f000000 == 0x10000000 {
							imm := int32((word>>5&0x7ffff)<<2|word>>29&3) << 11 >> 11
							if !f.a.IndexedReuseAcceptsTarget(at + int(imm)) {
								return errIndexedReuseTarget
							}
						}
					}
				}
				return nil
			}
			if t, ok := branchTarget(pc, w); ok {
				if validateReuse && !f.a.IndexedReuseAcceptsTarget(t) {
					return errIndexedReuseTarget
				}
				sc.hasBranchTargets = true
				branchTargetAdd(targets, t, n)
				if w&0xff000010 == 0x54000000 {
					if branchFold && !branchPairCandidate && pc+8 <= n {
						_, skip := bcondSkipOne(w)
						branchPairCandidate = skip && rdWord(b, pc+4)&0xfc000000 == 0x14000000
					}
					// These folds require two adjacent compare/branch pairs. Earlier
					// passes can remove such roots, but cannot create new compares.
					if pc >= 4 && pc+12 <= n && rdWord(b, pc+8)&0xff000010 == 0x54000000 {
						first := rdWord(b, pc-4)
						exitCompareCandidate = exitCompareCandidate || exitCompare && pureCompareWord(first)
						testCompareCandidate = testCompareCandidate || testCompare && first&0x7fe0fc1f == 0x6a00001f
					}
				}
				if threadEligible && !threadCandidate && w&0x7e000000 == 0x34000000 && t >= 0 && t+4 <= n && t != pc {
					next := rdWord(b, t)
					threadCandidate = next&0x7e000000 == 0x34000000 && (w^next)&0xfe00001f == 0
				}
				if compact && t == pc+4 && w&0xFC000000 != 0x94000000 {
					f.recordBranchNext(pc)
				}
				// Inspect only bounded direct branch destinations in the existing
				// scan; other functions never pay a second boolean-region walk.
				// Include B here because branch folding may turn its preceding
				// conditional skip into the eventual guarded region branch.
				if guardedEligible && !guardedCandidate && w&0xfc000000 != 0x94000000 && t >= pc+20 && t <= pc+68 && t <= n {
					guardedCandidate = rdWord(b, t-8)&0x7fff0fe0 == 0x1a9f07e0 && rdWord(b, t-4)&0x7fe0fc00 == 0x4a000000
				}
			}
			if validateReuse && w&0x9f000000 == 0x10000000 { // ADR
				imm := int32((w>>5&0x7ffff)<<2|w>>29&3) << 11 >> 11
				if !f.a.IndexedReuseAcceptsTarget(pc + int(imm)) {
					return errIndexedReuseTarget
				}
			}
		}
	} else {
		for pc := 0; pc <= len(b)-4; pc += 4 {
			w := rdWord(b, pc)
			if multiplyCompareEligible && multiplyCompareN < len(multiplyCompareSites) && pc+12 <= n &&
				w&0x7fe0fc00 == 0x1b007c00 && multiplyCompareWords(w, rdWord(b, pc+4)) &&
				rdWord(b, pc+8)&0xff000010 == 0x54000000 {
				multiplyCompareSites[multiplyCompareN] = pc
				multiplyCompareN++
			}
			if condNegEligible && condNegN < len(condNegSites) && pc+12 <= n &&
				(w&0xffffffe0 == 0xd2800000 && rdWord(b, pc+4)&0xffe0fc00 == 0x4b000000 ||
					w&0xfffffc00 == 0x131f7c00) {
				condNegSites[condNegN] = pc
				condNegN++
			}
			if swapHeadEligible && swapHeadN < len(swapHeadSites) && pc+32 <= n &&
				w&0xffc0001f == 0x7100001f && rdWord(b, pc+4)&0xff00001f == 0x54000000|uint32(condAE) &&
				rdWord(b, pc+8)&0xffe0fc00 == 0x0b000800 {
				swapHeadSites[swapHeadN] = pc
				swapHeadN++
			}
			// Earlier rewrites cannot introduce frame loads/stores. Record bounded
			// candidates now; overflow falls back to the original whole-function walk.
			if storeLoad && !storeLoadOverflow && w&0xbfc003e0 == 0xb90003e0 && pc+8 <= n && rdWord(b, pc+4)&^uint32(31) == (w|1<<22)&^uint32(31) {
				if storeLoadN == len(storeLoadSites) || uint64(pc) > uint64(^uint32(0)) {
					storeLoadOverflow = true
				} else {
					storeLoadSites[storeLoadN] = uint32(pc)
					storeLoadN++
				}
			}
			if scratchReloadEligible && w&0x7f80001f == 0x52800011 {
				if scratchReloadN < len(scratchReloadSites) && w == lastScratchMove && pc-lastScratchMoveAt <= maxScratchConstantReloadDistance {
					scratchReloadSites[scratchReloadN] = uint32(pc)
					scratchReloadN++
				}
				lastScratchMove, lastScratchMoveAt = w, pc
			}
			if addressEligible && addressSiteN < len(addressSites) && pc+20 <= n && w&0xffe0fc00 == 0x8b000000 && w&31 == 16 && w>>5&31 == 26 && rdWord(b, pc+12) == w {
				addressSites[addressSiteN] = uint32(pc)
				addressSiteN++
			}
			if addressEligible && isIndirectBranch(w) {
				addressEligible = false
			}
			if lineageEligible {
				// No boolean lineage can precede its first CSET. Record the last
				// possible consumer while the native stream is already being read.
				if firstLineageSet < 0 {
					if w&0x7fff0fe0 == 0x1a9f07e0 {
						firstLineageSet = pc
					}
				} else if w & ^uint32(31<<5) == 0x7100001f && pc+8 <= n && csetLineagePair(w, rdWord(b, pc+4)) {
					lineageCandidate = true
					lastLineageCandidate = pc
				}
			}
			if !compact && isIndirectBranch(w) {
				if validateReuse {
					// Peepholes stop at an indirect branch, but validation must also
					// inspect its remaining suffix. The prefix was already checked.
					for at := pc + 4; at <= n-4; at += 4 {
						word := rdWord(b, at)
						if target, ok := branchTarget(at, word); ok && !f.a.IndexedReuseAcceptsTarget(target) {
							return errIndexedReuseTarget
						}
						if word&0x9f000000 == 0x10000000 {
							imm := int32((word>>5&0x7ffff)<<2|word>>29&3) << 11 >> 11
							if !f.a.IndexedReuseAcceptsTarget(at + int(imm)) {
								return errIndexedReuseTarget
							}
						}
					}
				}
				return nil
			}
			if t, ok := branchTarget(pc, w); ok {
				if validateReuse && !f.a.IndexedReuseAcceptsTarget(t) {
					return errIndexedReuseTarget
				}
				sc.hasBranchTargets = true
				branchTargetAdd(targets, t, n)
				if w&0xff000010 == 0x54000000 {
					if branchFold && !branchPairCandidate && pc+8 <= n {
						_, skip := bcondSkipOne(w)
						branchPairCandidate = skip && rdWord(b, pc+4)&0xfc000000 == 0x14000000
					}
					// These folds require two adjacent compare/branch pairs. Earlier
					// passes can remove such roots, but cannot create new compares.
					if pc >= 4 && pc+12 <= n && rdWord(b, pc+8)&0xff000010 == 0x54000000 {
						first := rdWord(b, pc-4)
						exitCompareCandidate = exitCompareCandidate || exitCompare && pureCompareWord(first)
						testCompareCandidate = testCompareCandidate || testCompare && first&0x7fe0fc1f == 0x6a00001f
					}
				}
				if threadEligible && !threadCandidate && w&0x7e000000 == 0x34000000 && t >= 0 && t+4 <= n && t != pc {
					next := rdWord(b, t)
					threadCandidate = next&0x7e000000 == 0x34000000 && (w^next)&0xfe00001f == 0
				}
				if compact && t == pc+4 && w&0xFC000000 != 0x94000000 {
					f.recordBranchNext(pc)
				}
				// Inspect only bounded direct branch destinations in the existing
				// scan; other functions never pay a second boolean-region walk.
				// Include B here because branch folding may turn its preceding
				// conditional skip into the eventual guarded region branch.
				if guardedEligible && !guardedCandidate && w&0xfc000000 != 0x94000000 && t >= pc+20 && t <= pc+68 && t <= n {
					guardedCandidate = rdWord(b, t-8)&0x7fff0fe0 == 0x1a9f07e0 && rdWord(b, t-4)&0x7fe0fc00 == 0x4a000000
				}
			}
			if validateReuse && w&0x9f000000 == 0x10000000 { // ADR
				imm := int32((w>>5&0x7ffff)<<2|w>>29&3) << 11 >> 11
				if !f.a.IndexedReuseAcceptsTarget(pc + int(imm)) {
					return errIndexedReuseTarget
				}
			}
		}
	}
	if addressEligible {
		for _, site := range addressSites[:addressSiteN] {
			if reuseRepeatedNativeAddressAt(b, int(site), targets, entryOffsets) {
				f.stats.peep("repeated-native-address")
			}
		}
	}
	if branchFold {
		f.foldSingleBitBranches(b, n, targets)
		if branchPairCandidate {
			f.foldBranchPairs(b, n, targets)
		}
	}
	if threadCandidate {
		f.threadTakenZeroBranches(b, n, targets)
	}
	for _, first := range multiplyCompareSites[:multiplyCompareN] {
		if second, ok := repeatedMultiplyCompare(b, first, targets, entryOffsets); ok {
			wrWord(b, second, nopWord)
			f.recordDeadHole(second)
			f.stats.peep("repeated-multiply-compare")
			if foldConditionalAccumulatorIncrement(b, second+4, targets, entryOffsets) {
				f.recordDeadHole(second + 12)
				f.stats.peep("conditional-accumulator-increment")
			}
		}
	}
	if storeLoadOverflow {
		f.forwardStoreLoads(b, n, targets)
	} else {
		for _, site := range storeLoadSites[:storeLoadN] {
			f.forwardStoreLoadAt(b, n, int(site), targets, true)
		}
	}
	if exitCompareCandidate {
		f.foldCommonExitCompares(b, n, targets, entryOffsets...)
	}
	if testCompareCandidate {
		f.foldGuardedTests(b, n, targets)
	}
	if guardedCandidate {
		f.foldGuardedBooleanXors(b, n, targets, entryOffsets...)
	}
	if lineageCandidate && firstLineageSet >= 0 {
		last := n - 4
		// Earlier rewrites can introduce or move candidate words. Preserve
		// the full scan whenever any such rewrite might have occurred.
		if !branchPairCandidate && !threadCandidate && sc.singleBitTestN == 0 && multiplyCompareN == 0 &&
			!exitCompareCandidate && !testCompareCandidate && !guardedCandidate {
			last = lastLineageCandidate
		}
		f.foldCsetLineageUntil(b, n, firstLineageSet, last, targets, entryOffsets...)
	}
	// Reuse proofs must see scratch-register writes introduced by every earlier
	// fold, including guarded tests that materialize their result in X16.
	if f.opt(optDominatedIndexedBase) && f.a.DominatedIndexedCandidates >= 2 && !f.moduleEH && len(f.customInstructions) == 0 {
		hits := 0
		if f.opt(optDominatedIndexedKey) {
			hits = f.a.FoldDominatedIndexedBasesByKey(entryOffsets...)
			f.stats.peepN("dominated-indexed-key", hits)
		} else {
			hits = f.a.FoldDominatedIndexedBases(entryOffsets...)
		}
		for ; hits > 0; hits-- {
			f.stats.peep("dominated-indexed-base")
		}
	}
	if f.opt(optRepeatedStoreRegion) {
		f.foldRepeatedStoreRegions(b, targets, entryOffsets...)
	}

	if condNegN != 0 {
		// The flag-lineage pass runs first so it can remove compare/result
		// round trips while the original select encodings are still present.
		if threadCandidate || branchPairCandidate {
			for pc := 0; pc < n; pc += 4 {
				if target, ok := branchTarget(pc, rdWord(b, pc)); ok {
					branchTargetAdd(targets, target, n)
				}
			}
		}
		f.foldConditionalNegation(b, condNegSites[:condNegN], targets, entryOffsets)
	}
	if swapHeadN != 0 {
		f.stats.peepN("affine-swap-head-forward", f.forwardAffineSwapHeads(b, swapHeadSites[:swapHeadN], targets, entryOffsets))
	}
	for _, site := range scratchReloadSites[:scratchReloadN] {
		if scratchConstantReloadAt(b, int(site), targets, entryOffsets) {
			f.stats.peep("scratch-constant-reload")
		}
	}
	return nil
}

// foldSingleBitBranches consumes only candidates explicitly recorded by the
// masked-eqz lowering. The final target is now known, so an adjacent TST plus
// EQ/NE branch can become TBZ/TBNZ when the tighter imm14 range permits it.
func branchTargetAdd(targets []uint64, off, n int) {
	if off < 0 || off >= n || off&3 != 0 {
		return
	}
	word := off >> 8
	targets[word] |= uint64(1) << ((off >> 2) & 63)
}

func branchTargeted(targets []uint64, off int) bool {
	if off < 0 || off&3 != 0 {
		return false
	}
	word := off >> 8
	return word < len(targets) && targets[word]&(uint64(1)<<((off>>2)&63)) != 0
}

func (f *fn) foldSingleBitBranches(b []byte, n int, targets []uint64) {
	sc := f.scratchState()
	if sc.singleBitTestN == 0 {
		return
	}
	for _, site := range sc.compaction.singleBits[:sc.singleBitTestN] {
		test, branch := site.off, site.off+4
		if test < 0 || branch+4 > n || branchTargeted(targets, branch) || int(sc.deadHoleN) == maxFinalizerDeletions {
			continue
		}
		w := rdWord(b, branch)
		if w&0xFF000010 != 0x54000000 {
			continue
		}
		cc := Cond(w & 0xF)
		if cc != condE && cc != condNE {
			continue
		}
		target, ok := branchTarget(branch, w)
		if !ok {
			continue
		}
		delta := target - test
		if delta&3 != 0 {
			continue
		}
		words := delta / 4
		if words < -(1<<13) || words >= 1<<13 {
			continue
		}
		base := uint32(0x36000000) // TBZ
		if cc == condNE {
			base |= 0x01000000 // TBNZ
		}
		word := base | uint32(site.bit>>5)<<31 | uint32(site.bit&31)<<19 |
			(uint32(words)&0x3FFF)<<5 | uint32(site.reg&31)
		wrWord(b, test, word)
		wrWord(b, branch, nopWord)
		f.recordDeadHole(branch)
		f.stats.peep("single-bit-test-branch")
	}
}

func (f *fn) forwardStoreLoadAt(b []byte, n, pc int, targets []uint64, recordHole bool) bool {
	rs, k, w64, ok := spStoreImm(rdWord(b, pc))
	if !ok {
		return false
	}
	ld := pc + 4
	if ld+4 > n || branchTargeted(targets, ld) {
		return false // a branch lands on the load — it must read memory
	}
	rd, k2, w642, ok := spLoadImm(rdWord(b, ld))
	if !ok || k != k2 || w64 != w642 || rd == 31 {
		return false
	}
	if rd == rs {
		wrWord(b, ld, nopWord)
		if recordHole {
			f.recordDeadHole(ld)
		}
		if diagnosticsEnabled && f.stats != nil {
			f.stats.NativeSize.StoreLoadNopBytes += 4
		}
	} else if w64 {
		wrWord(b, ld, 0xAA0003E0|uint32(rs)<<16|uint32(rd))
	} else {
		wrWord(b, ld, 0x2A0003E0|uint32(rs)<<16|uint32(rd))
	}
	f.stats.peep("store-load-fwd")
	return true
}

// spStoreImm / spLoadImm decode an unsigned-offset SP-relative STR/LDR of a full
// 32- or 64-bit GPR, returning the transferred register, the byte offset, and
// whether it is 64-bit. Only the SP base (Rn==31) is matched: these slots are the
// only ones the store→load-forwarding invariant (adjacent, no aliasing) holds for.
func spStoreImm(w uint32) (rt Reg, off int, w64, ok bool) {
	switch {
	case w&0xFFC00000 == 0xF9000000: // STR Xt,[SP,#imm]
		w64 = true
	case w&0xFFC00000 == 0xB9000000: // STR Wt,[SP,#imm]
	default:
		return 0, 0, false, false
	}
	if (w>>5)&0x1F != 31 { // base must be SP
		return 0, 0, false, false
	}
	scale := 4
	if w64 {
		scale = 8
	}
	return Reg(w & 0x1F), int((w>>10)&0xFFF) * scale, w64, true
}

func spLoadImm(w uint32) (rt Reg, off int, w64, ok bool) {
	switch {
	case w&0xFFC00000 == 0xF9400000: // LDR Xt,[SP,#imm]
		w64 = true
	case w&0xFFC00000 == 0xB9400000: // LDR Wt,[SP,#imm]
	default:
		return 0, 0, false, false
	}
	if (w>>5)&0x1F != 31 {
		return 0, 0, false, false
	}
	scale := 4
	if w64 {
		scale = 8
	}
	return Reg(w & 0x1F), int((w>>10)&0xFFF) * scale, w64, true
}

// rdWord/wrWord read and write a little-endian 32-bit instruction word.
func rdWord(b []byte, pc int) uint32 {
	return binary.LittleEndian.Uint32(b[pc:])
}

func wrWord(b []byte, pc int, w uint32) {
	binary.LittleEndian.PutUint32(b[pc:], w)
}

// bcondSkipOne reports whether w is a `B.cond` whose displacement is exactly +2
// words (it skips the following instruction), returning its condition.
func bcondSkipOne(w uint32) (Cond, bool) {
	if w&0xFF000010 != 0x54000000 { // B.cond: 0101_0100 ... 0 cccc
		return 0, false
	}
	if imm19(w) != 2 {
		return 0, false
	}
	return Cond(w & 0xF), true
}

// branchTarget returns the byte offset a PC-relative branch at pc jumps to.
// Covers B, BL, B.cond, CBZ/CBNZ, TBZ/TBNZ — every static branch that can land
// inside the function. Explicit fragment markers keep embedded data out of the
// instruction walk; indirect branches require no target entry.
func branchTarget(pc int, w uint32) (int, bool) {
	if w&0x1c000000 != 0x14000000 {
		return 0, false
	}
	return decodeBranchTarget(pc, w)
}

func decodeBranchTarget(pc int, w uint32) (int, bool) {
	switch {
	case w&0xFC000000 == 0x14000000, w&0xFC000000 == 0x94000000: // B / BL (imm26)
		d := int(w & 0x03FFFFFF)
		if d&(1<<25) != 0 {
			d -= 1 << 26
		}
		return pc + d*4, true
	case w&0xFF000010 == 0x54000000: // B.cond (imm19)
		return pc + imm19(w)*4, true
	case w&0x7E000000 == 0x34000000: // CBZ/CBNZ (imm19)
		return pc + imm19(w)*4, true
	case w&0x7E000000 == 0x36000000: // TBZ/TBNZ (imm14)
		d := int((w >> 5) & 0x3FFF)
		if d&(1<<13) != 0 {
			d -= 1 << 14
		}
		return pc + d*4, true
	}
	return 0, false
}

// imm19 sign-extends the 19-bit branch displacement field (bits 23:5), in words.
func imm19(w uint32) int {
	d := int((w >> 5) & 0x7FFFF)
	if d&(1<<18) != 0 {
		d -= 1 << 19
	}
	return d
}

// isIndirectBranch reports whether w is a BR (unconditional indirect branch).
// Without explicit fragment handling, the old peephole path stops here because
// a br_table may place data immediately after the dispatch.
func isIndirectBranch(w uint32) bool {
	return w&0xFFFFFC1F == 0xD61F0000 // BR Xn
}
