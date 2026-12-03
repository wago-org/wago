// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "syscall"

// ReleaseUnusedOperandPages discards whole anonymous pages between the current
// and previous active ends. Chunk addresses and capacities remain reusable.
func ReleaseUnusedOperandPages(mapping []byte, activeEnd, previousEnd int) {
	page := syscall.Getpagesize()
	start := (activeEnd + page - 1) & -page
	end := previousEnd & -page
	if end-start >= 16<<10 {
		_ = syscall.Madvise(mapping[start:end], syscall.MADV_DONTNEED)
	}
}
