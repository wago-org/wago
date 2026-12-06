// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

// prepareIntervalRegion discovers profitable integer-local lifetimes in bounded
// functions. Control edges and admitted call/helper barriers canonicalize state
// and bound
// next-use proofs. Final-read transfers require a whole straight-line body.
// Worker scratch is capped by body and local counts.
func (f *fn) prepareIntervalRegion(body []byte, hints *funcHintView) bool {
	if !intervalRegionHintStorageEligible(f.opt(optIntervalRegionPins), len(body), f.nLocals, f.moduleEH) ||
		len(hints.localScore) != f.nLocals || len(hints.localLastGet) != f.nLocals {
		return false
	}

	kept := 0
	for x := 0; x < f.nLocals; x++ {
		if (f.localType[x] == mtI32 || f.localType[x] == mtI64) && hints.localLastGet[x] != 0 && localHotness(hints.localScore[x]) >= 2 {
			kept++
		}
	}
	if kept == 0 {
		return false
	}
	f.intervalLast, f.intervalScore = hints.localLastGet, hints.localScore
	f.intervalCalls = f.opt(optIntervalCallRegions) && hints.flags.has(hintHasCall)
	f.intervalControl = hints.flags.has(hintHasControlFlow) || f.intervalCalls
	// Wide local tables primarily use regional residency, even with up to four
	// wide-reuse pins. Keep the cheaper score policy for narrow functions whose
	// permanent pins already retain the hottest locals.
	f.intervalNext = f.opt(optIntervalNextUse) && !hints.flags.has(hintModuleSIMD) && (!f.intervalControl || f.nLocals > 64 || f.intervalCalls)
	if f.intervalNext {
		f.prepareIntervalEvents(body, hints.localEventCount(), f.intervalCalls)
	}
	f.intervalRegLimit = f.currentIntervalRegLimit()
	for i := range f.intervalOwner {
		f.intervalOwner[i] = -1
	}
	f.stats.peep("interval-region")
	f.noteResidencyCandidates(kept)
	return true
}
