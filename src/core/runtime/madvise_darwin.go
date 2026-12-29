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

// madviseFreeReusable returns anonymous RW pages to the OS on Darwin.
// For page-aligned slices, re-mapping in place with MAP_FIXED|MAP_ANON|MAP_PRIVATE
// immediately drops resident set size (ru_maxrss) and supplies fresh zero pages
// on next touch, preventing scratch arenas from stacking in peak RSS.
func madviseFreeReusable(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	addr := uintptr(unsafe.Pointer(&b[0]))
	n := uintptr(len(b))
	ps := uintptr(pageSize)
	if ps > 0 && addr&(ps-1) == 0 && n&(ps-1) == 0 {
		p, _, errno := syscall.Syscall6(syscall.SYS_MMAP,
			addr, n,
			uintptr(syscall.PROT_READ|syscall.PROT_WRITE),
			uintptr(syscall.MAP_PRIVATE|syscall.MAP_ANON|syscall.MAP_FIXED),
			^uintptr(0), 0)
		if errno == 0 && p == addr {
			return nil
		}
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_MADVISE,
		addr, n, madvFreeReusable); errno != 0 {
		return errno
	}
	return nil
}
