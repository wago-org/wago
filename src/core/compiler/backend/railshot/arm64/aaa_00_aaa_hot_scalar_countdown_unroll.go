// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

// Separate from size-preserving peepholes: the original body entry redirects
// to a bounded appended loop. A parity peel leaves an even count, allowing two
// exact iterations per backedge. The final SUBS preserves the original exit
// counter representation and NZCV. The original zero-entry guard remains.
func (f *fn) finalizeScalarLoopUnroll(entries ...int) {
	if !f.opt(optScalarLoopUnroll) || profileEnabled || f.stats != nil && f.stats.RecordSources || f.moduleEH || f.loopInterruptible() || f.guardMode || f.threadedMemory0 || f.memoryAddr64(0) || f.opaqueFragments || len(f.customInstructions) != 0 || f.tracksGCFrameRoots() {
		return
	}
	n := len(f.a.B) &^ 3
	if n > 64<<10 || !hasScalarUnrollLatch(f.a.B[:n]) {
		return
	}
	f.emitScalarLoopUnroll(n, entries)
}
