// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && (amd64 || arm64 || (riscv64 && !tinygo && !wago_target_tinygo))

package runtime

import (
	"sync"
	"syscall"
	"unsafe"
)

const pageSize = 4096

// madviseDontNeed drops the physical pages backing b (a private anonymous
// mapping), so the range reads back as zero on next access without being
// unmapped. Used to zero-reclaim a reused reservation's dirtied region cheaply,
// avoiding a full clear() of a possibly multi-GiB reservation.
func madviseDontNeed(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_MADVISE,
		uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), syscall.MADV_DONTNEED); errno != 0 {
		return errno
	}
	return nil
}

func roundUpPage(n int) int {
	if n <= 0 {
		return pageSize
	}
	return (n + pageSize - 1) &^ (pageSize - 1)
}

func mmapRW(n int) ([]byte, error) {
	return syscall.Mmap(-1, 0, roundUpPage(n),
		syscall.PROT_READ|syscall.PROT_WRITE,
		syscall.MAP_ANON|syscall.MAP_PRIVATE)
}

// mmapRWReserve maps n bytes RW with MAP_NORESERVE: the address space is
// reserved and pages become readable/writable on first touch, but physical
// memory (and swap) is only consumed as pages are used. Used to back growable
// linear memory so memory.grow is a pure size-cache update with no remap.
func mmapRWReserve(n int) ([]byte, error) {
	return syscall.Mmap(-1, 0, roundUpPage(n),
		syscall.PROT_READ|syscall.PROT_WRITE,
		syscall.MAP_ANON|syscall.MAP_PRIVATE|syscall.MAP_NORESERVE)
}

func mmapCodeRW(n int) ([]byte, error) { return mmapRW(n) }

func protectCodeRX(mem []byte) error {
	if err := syscall.Mprotect(mem, syscall.PROT_READ|syscall.PROT_EXEC); err != nil {
		return err
	}
	return synchronizeExecutableCode(mem)
}

// mmapExec uses W^X: allocate RW, copy, then flip to R-X.
func mmapExec(code []byte) ([]byte, error) {
	return mmapExecWith(code, mmapRW, protectCodeRX, munmap)
}

func munmap(b []byte) error {
	if b == nil {
		return nil
	}
	return syscall.Munmap(b)
}

// Arena is a bump allocator over stable off-heap memory.
type Arena struct {
	mem         []byte
	off         int
	zeroOnAlloc bool
}

func NewArena(n int) (*Arena, error) {
	mem, err := mmapRW(n)
	if err != nil {
		return nil, err
	}
	return &Arena{mem: mem}, nil
}

var arenaCache struct {
	sync.Mutex
	a *Arena
}

// AcquireArena returns an arena of at least n bytes, reusing one recently
// released by ReleaseArena when possible. The cache is a single mapping bounded
// by InstantiateArenaCacheBytes so short instantiate/close loops avoid mmap churn
// without retaining unbounded off-heap memory.
func AcquireArena(n int) (*Arena, error) {
	need := roundUpPage(n)
	arenaCache.Lock()
	a := arenaCache.a
	if a != nil && len(a.mem) >= need {
		arenaCache.a = nil
		arenaCache.Unlock()
		a.off = 0
		a.zeroOnAlloc = true
		return a, nil
	}
	if a != nil && len(a.mem) < need {
		arenaCache.a = nil
		arenaCache.Unlock()
		_ = a.Close()
		return NewArena(n)
	}
	arenaCache.Unlock()
	return NewArena(n)
}

func (a *Arena) Alloc(n int) []byte {
	b := a.AllocNoZero(n)
	if a.zeroOnAlloc {
		clear(b)
	}
	return b
}

// AllocNoZero skips explicit zeroing. Callers must fully initialize the bytes
// before use. This is for buffers that native or host code writes before reading.
func (a *Arena) AllocNoZero(n int) []byte {
	a.off = (a.off + 7) &^ 7
	if a.off+n > len(a.mem) {
		panic("jit: arena out of memory")
	}
	b := a.mem[a.off : a.off+n : a.off+n]
	a.off += n
	return b
}

func (a *Arena) Close() error {
	if err := closeOwnedMapping(&a.mem, 0, 0); err != nil {
		return err
	}
	a.off = 0
	a.zeroOnAlloc = false
	return nil
}

// ReleaseArena returns a to the bounded cache or unmaps it if the cache is
// occupied. All allocations and borrowed views must be released first. Reused
// arenas zero each Alloc call; pages above the warm threshold are reclaimed
// via MADV_DONTNEED so idle RSS stays bounded.
func ReleaseArena(a *Arena) error {
	if a == nil {
		return nil
	}
	if len(a.mem) > roundUpPage(InstantiateArenaCacheBytes) {
		return a.Close()
	}
	arenaCache.Lock()
	if arenaCache.a == nil {
		const arenaReuseKeepBytes = 64 << 10
		dirtyEnd := roundUpPage(a.off)
		if dirtyEnd > len(a.mem) {
			dirtyEnd = len(a.mem)
		}
		if dirtyEnd > arenaReuseKeepBytes {
			if err := madviseDontNeed(a.mem[arenaReuseKeepBytes:dirtyEnd]); err != nil {
				arenaCache.Unlock()
				return a.Close()
			}
		}
		a.off = 0
		a.zeroOnAlloc = true
		arenaCache.a = a
		arenaCache.Unlock()
		return nil
	}
	arenaCache.Unlock()
	return a.Close()
}
