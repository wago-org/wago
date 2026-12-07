// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && (amd64 || arm64) && !tinygo

package runtime

import (
	"runtime"
	"syscall"
	"unsafe"
)

const madvZero = 11

func madviseDontNeed(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	// MADV_ZERO reports success under Rosetta but leaves Intel pages intact.
	// Clear there to preserve the allocator's zero-on-reuse contract. Native
	// Apple Silicon uses the lazy kernel operation below.
	if runtime.GOARCH == "amd64" {
		clear(b)
		return nil
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_MADVISE,
		uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), madvZero); errno == 0 {
		return nil
	}
	// Darwin may reject MADV_ZERO after the process has forked. MADV_DONTNEED
	// does not guarantee that a private anonymous mapping reads back as zero, so
	// clear explicitly to preserve the allocator's zero-on-reuse contract.
	clear(b)
	return nil
}

const madvFreeReusable = 7

// madviseFreeReusable marks anonymous pages reusable on Darwin (MADV_FREE_REUSABLE),
// dropping their contribution to phys_footprint while keeping the virtual mapping valid.
func madviseFreeReusable(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_MADVISE,
		uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), madvFreeReusable); errno != 0 {
		return errno
	}
	return nil
}
