// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (!arm64 && !amd64) || tinygo

package gc

import "unsafe"

// Fallback for architectures without the hybrid SWAR+NEON assembly kernel:
// runs 4x-unrolled 64-bit SWAR across 64-byte chunks.
func hybridHasMinorDirtyCards(ptr *byte, n int) uint64 {
	s := unsafe.Slice(ptr, n)
	if swarHasMinorDirtyPure(s) {
		return 1
	}
	return 0
}

func hybridClearCycleDirtyCards(ptr *byte, n int) {
	swarClearCycleDirtyPure(unsafe.Slice(ptr, n))
}
