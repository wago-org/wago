// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

var loopLocalParamsEnabled = true

// The proof excludes nested loops, so only one optimized loop can be active.
// Keep this cold data off the ordinary control-frame and merge arenas.
type loopLocalParamHomes struct {
	depth uint32 // control-frame index plus one
	local [4]uint16
}

// Consume parameters from top to bottom, as the leading local.set sequence
// would. setLocal preserves outstanding reads before each write, including
// overlapping deferred argument trees and rotations of destination locals.
func (f *fn) bindLoopLocalParams(homes loopLocalParamHomes, count int) {
	for _, local := range homes.local[:count] {
		if local < 64 {
			f.localWritten |= uint64(1) << local
		}
		f.setLocal(nil, int(local), false)
		f.setFactsForLocal(int(local), 0)
	}
}
