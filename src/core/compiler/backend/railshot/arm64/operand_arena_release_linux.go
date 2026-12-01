// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && linux

package arm64

import "syscall"

// releaseOperandPages discards only whole pages that were used before the
// rewind and contain no live nodes now. Failed advice leaves the reusable
// mapping intact.
func (s *stack) releaseOperandPages(previousEnd int) {
	page := syscall.Getpagesize()
	start := (s.activeOperandMappingEnd() + page - 1) & -page
	end := previousEnd & -page
	if end-start >= 16<<10 {
		_ = syscall.Madvise(s.mappedArena().mapping[start:end], syscall.MADV_DONTNEED)
	}
}
