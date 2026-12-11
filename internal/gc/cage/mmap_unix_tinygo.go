// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (darwin || linux) && tinygo

package cage

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/unix"
)

//export mmap
func libcMmap(addr unsafe.Pointer, length uintptr, prot, flags, fd int32, offset int64) uintptr

//export munmap
func libcMunmap(addr unsafe.Pointer, length uintptr) int32

//export mprotect
func libcMprotect(addr unsafe.Pointer, length uintptr, prot int32) int32

//export madvise
func libcMadvise(addr unsafe.Pointer, length uintptr, advice int32) int32

var errTinyGoMmap = errors.New("gc/cage: tinygo mmap/mprotect failed")

func reserveVirtual(size uintptr) (uintptr, error) {
	flags := int32(unix.MAP_PRIVATE | unix.MAP_ANON | mmapReserveExtraFlags)
	addr := libcMmap(nil, size, int32(unix.PROT_NONE), flags, -1, 0)
	if addr == 0 || addr == ^uintptr(0) {
		return 0, errTinyGoMmap
	}
	return addr, nil
}

func reserveAndCommitVirtual(size uintptr) (uintptr, error) {
	flags := int32(unix.MAP_PRIVATE | unix.MAP_ANON)
	addr := libcMmap(nil, size, int32(unix.PROT_READ|unix.PROT_WRITE), flags, -1, 0)
	if addr == 0 || addr == ^uintptr(0) {
		return 0, errTinyGoMmap
	}
	return addr, nil
}

func commitVirtual(addr, size uintptr) error {
	if libcMprotect(unsafe.Pointer(addr), size, int32(unix.PROT_READ|unix.PROT_WRITE)) != 0 {
		return errTinyGoMmap
	}
	return nil
}

func decommitVirtual(addr, size uintptr) error {
	_ = libcMadvise(unsafe.Pointer(addr), size, int32(unix.MADV_DONTNEED))
	if libcMprotect(unsafe.Pointer(addr), size, int32(unix.PROT_NONE)) != 0 {
		return errTinyGoMmap
	}
	return nil
}

func releaseVirtual(addr, size uintptr) error {
	if addr == 0 || size == 0 {
		return nil
	}
	if libcMunmap(unsafe.Pointer(addr), size) != 0 {
		return errTinyGoMmap
	}
	return nil
}
