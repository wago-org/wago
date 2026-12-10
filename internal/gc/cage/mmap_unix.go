// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build unix && !tinygo

package cage

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func reserveVirtual(size uintptr) (uintptr, error) {
	flags := unix.MAP_PRIVATE | unix.MAP_ANON | mmapReserveExtraFlags
	addr, _, errno := unix.Syscall6(
		unix.SYS_MMAP,
		0,
		size,
		unix.PROT_NONE,
		uintptr(flags),
		^uintptr(0), // fd = -1
		0,
	)
	if errno != 0 {
		return 0, fmt.Errorf("gc/cage: mmap reserve %d bytes: %w", size, errno)
	}
	return addr, nil
}

func reserveAndCommitVirtual(size uintptr) (uintptr, error) {
	flags := unix.MAP_PRIVATE | unix.MAP_ANON
	addr, _, errno := unix.Syscall6(
		unix.SYS_MMAP,
		0,
		size,
		unix.PROT_READ|unix.PROT_WRITE,
		uintptr(flags),
		^uintptr(0),
		0,
	)
	if errno != 0 {
		return 0, fmt.Errorf("gc/cage: mmap commit %d bytes: %w", size, errno)
	}
	return addr, nil
}

func commitVirtual(addr, size uintptr) error {
	_, _, errno := unix.Syscall(
		unix.SYS_MPROTECT,
		addr,
		size,
		unix.PROT_READ|unix.PROT_WRITE,
	)
	if errno != 0 {
		return fmt.Errorf("gc/cage: mprotect RW %#x+%d: %w", addr, size, errno)
	}
	return nil
}

func decommitVirtual(addr, size uintptr) error {
	// Advise the kernel that physical pages can be discarded immediately,
	// then drop permissions back to PROT_NONE so any accidental access traps.
	b := unsafe.Slice((*byte)(unsafe.Pointer(addr)), size)
	_ = unix.Madvise(b, unix.MADV_DONTNEED)
	_, _, errno := unix.Syscall(
		unix.SYS_MPROTECT,
		addr,
		size,
		unix.PROT_NONE,
	)
	if errno != 0 {
		return fmt.Errorf("gc/cage: mprotect NONE %#x+%d: %w", addr, size, errno)
	}
	return nil
}

func releaseVirtual(addr, size uintptr) error {
	if addr == 0 || size == 0 {
		return nil
	}
	_, _, errno := unix.Syscall(unix.SYS_MUNMAP, addr, size, 0)
	if errno != 0 {
		return syscall.Errno(errno)
	}
	return nil
}
