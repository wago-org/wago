// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && !tinygo

package shared

import (
	"syscall"
	"unsafe"
)

// madvFreeReusable is XNU's MADV_FREE_REUSABLE (0x7), which marks anonymous
// scratch pages reclaimable and drops them from phys_footprint immediately.
const madvFreeReusable = 7

// ReleaseUnusedOperandPages marks whole anonymous pages between the current and
// previous active ends reusable on Darwin. Chunk addresses remain reusable.
func ReleaseUnusedOperandPages(mapping []byte, activeEnd, previousEnd int) {
	page := syscall.Getpagesize()
	start := (activeEnd + page - 1) & -page
	end := previousEnd & -page
	if end-start >= page && end <= len(mapping) {
		_, _, _ = syscall.Syscall(syscall.SYS_MADVISE,
			uintptr(unsafe.Pointer(&mapping[start])),
			uintptr(end-start),
			madvFreeReusable)
	}
}
