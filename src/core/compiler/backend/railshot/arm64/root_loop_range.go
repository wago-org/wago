// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// Recognize a constant-entry positive induction loop with exactly one counter
// write and one canonical conditional backedge. The latch either compares with
// a higher constant limit or branches on the updated value while progressing to
// zero through one final i32 wrap. Divisibility proves exact termination. The
// returned range covers values observed by the body before the latch update.
// No trapping check is hoisted.
func (f *fn) proveRootLoopRange(body []byte, known uint64, entries *[64]uint32) (local uint8, minimum, maximum uint32) {
	return f.scanRootLoopRange(body, known, entries, false)
}
