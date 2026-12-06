// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

// Lease an otherwise unused native register for exactly one loop. No memory
// operation, arithmetic result, NZCV producer/consumer or side exit is removed.
func (f *fn) finalizeNativeLoopConsts(entries ...int) {
	if !f.opt(optNativeLoopConst) || !f.hasLoop || f.makesCalls || f.moduleEH || f.loopInterruptible() || f.guardMode || f.threadedMemory0 || f.memoryAddr64(0) || f.opaqueFragments || f.preserveCallerPins || len(f.customInstructions) != 0 || f.tracksGCFrameRoots() {
		return
	}
	n := len(f.a.B) &^ 3
	if n > 64<<10 || !hasNativeLoopConstCandidate(f.a.B[:n]) {
		return
	}
	f.emitNativeLoopConsts(n, entries)
}
