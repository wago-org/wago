// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

// Guards choose an exact scalar clone. They never trap and never reorder memory
// effects; failure enters the original checked body with its original registers.
func (f *fn) finalizeAffineBoundsLoops(entries ...int) {
	if !f.opt(optAffineBoundsLoop) || !f.loopMemory || f.guardMode || f.threadedMemory0 || f.memoryAddr64(0) || f.moduleEH || f.loopInterruptible() || f.opaqueFragments || len(f.customInstructions) != 0 || f.tracksGCFrameRoots() || f.memSizeReg == regNone {
		return
	}
	n := len(f.a.B) &^ 3
	if n > 64<<10 || !hasAffineBoundsLoopCandidate(f.a.B[:n], f.memSizeReg) {
		return
	}
	f.emitAffineBoundsLoops(n, entries)
}
