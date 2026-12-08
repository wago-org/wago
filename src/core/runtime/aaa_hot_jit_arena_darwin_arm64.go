// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && !tinygo

package runtime

import (
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

func libcPthreadJITWriteProtectTrampoline()
func addrLibcPthreadJITWriteProtectTrampoline() uintptr

func libcSysIcacheInvalidateTrampoline()
func addrLibcSysIcacheInvalidateTrampoline() uintptr

//go:cgo_import_dynamic libc_pthread_jit_write_protect_np pthread_jit_write_protect_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_sys_icache_invalidate sys_icache_invalidate "/usr/lib/libSystem.B.dylib"

// pthreadJITWriteProtectNP toggles Apple Silicon's per-thread MAP_JIT write
// protection (0 = writable, 1 = executable) without mprotect or CGO.
func pthreadJITWriteProtectNP(enabled int) {
	_, _, _ = rawSyscall6(addrLibcPthreadJITWriteProtectTrampoline(), uintptr(enabled), 0, 0, 0, 0, 0)
}

// sysIcacheInvalidate flushes the data cache and invalidates the instruction
// cache for [addr, addr+size) on Darwin ARM64.
func sysIcacheInvalidate(addr uintptr, size int) {
	if addr == 0 || size <= 0 {
		return
	}
	_, _, _ = rawSyscall6(addrLibcSysIcacheInvalidateTrampoline(), addr, uintptr(size), 0, 0, 0, 0)
}

const defaultJITArenaSlabBytes = 4 << 20 // 4 MiB virtual reservation (0 RSS until touched)

type jitSlab struct {
	mem  []byte
	used int
}

// JITArena is Railshot v2's Executable Arena B on Darwin ARM64.
// It reserves MAP_JIT slabs (0 physical RSS until written) and publishes
// machine code incrementally using per-thread pthread_jit_write_protect_np
// toggles + sys_icache_invalidate, requiring zero mprotect syscalls and never
// moving previously published code addresses.
type JITArena struct {
	mu       sync.Mutex
	slabSize int
	slabs    []jitSlab
	total    int
	closed   bool
}

// NewJITArena creates an incremental executable arena. If slabBytes <= 0,
// defaultJITArenaSlabBytes (4 MiB virtual) is used. No physical pages are
// touched until Publish / Emit is called.
func NewJITArena(slabBytes int) (*JITArena, error) {
	if slabBytes <= 0 {
		slabBytes = defaultJITArenaSlabBytes
	}
	slabSize := roundUpPage(slabBytes)
	return &JITArena{slabSize: slabSize}, nil
}

func (a *JITArena) allocSlabLocked(minBytes int) (*jitSlab, error) {
	size := a.slabSize
	if minBytes > size {
		size = roundUpPage(minBytes)
	}
	mem, err := syscall.Mmap(-1, 0, size,
		syscall.PROT_READ|syscall.PROT_WRITE|syscall.PROT_EXEC,
		syscall.MAP_ANON|syscall.MAP_PRIVATE|syscall.MAP_JIT)
	if err != nil {
		return nil, fmt.Errorf("jit: map MAP_JIT arena (%d bytes): %w", size, err)
	}
	if err := registerExecutableCode(mem); err != nil {
		_ = munmap(mem)
		return nil, fmt.Errorf("jit: register MAP_JIT arena: %w", err)
	}
	a.slabs = append(a.slabs, jitSlab{mem: mem})
	return &a.slabs[len(a.slabs)-1], nil
}

func (a *JITArena) ensureSpaceLocked(need, align int) (*jitSlab, int, error) {
	if align < 4 {
		align = 4
	}
	mask := align - 1
	if len(a.slabs) > 0 {
		s := &a.slabs[len(a.slabs)-1]
		start := (s.used + mask) &^ mask
		if start+need <= len(s.mem) {
			return s, start, nil
		}
	}
	s, err := a.allocSlabLocked(need + align)
	if err != nil {
		return nil, 0, err
	}
	return s, 0, nil
}

// Emit invokes writeFn with a directly writable MAP_JIT destination slice of at
// least maxBytes, flushes icache for the returned byte count, restores RX
// protection, and returns the stable executable entry address.
func (a *JITArena) Emit(maxBytes, align int, writeFn func(dst []byte) (int, error)) (addr uintptr, written int, err error) {
	if maxBytes <= 0 {
		return 0, 0, fmt.Errorf("jit: non-positive emit reservation %d", maxBytes)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return 0, 0, fmt.Errorf("jit: arena closed")
	}
	slab, start, err := a.ensureSpaceLocked(maxBytes, align)
	if err != nil {
		return 0, 0, err
	}
	dst := slab.mem[start : start+maxBytes : start+maxBytes]
	runtime.LockOSThread()
	pthreadJITWriteProtectNP(0)
	n, werr := writeFn(dst)
	if werr == nil && (n < 0 || n > maxBytes) {
		werr = fmt.Errorf("jit: emit wrote %d bytes (limit %d)", n, maxBytes)
	}
	if werr == nil && n > 0 {
		addr = uintptr(unsafe.Pointer(&slab.mem[start]))
		sysIcacheInvalidate(addr, n)
	}
	pthreadJITWriteProtectNP(1)
	runtime.UnlockOSThread()
	if werr != nil {
		return 0, 0, werr
	}
	slab.used = start + n
	a.total += n
	return addr, n, nil
}

// PublishBytes copies machine code directly into Arena B, flushes icache, and
// returns its stable executable address.
func (a *JITArena) PublishBytes(code []byte, align int) (uintptr, error) {
	if len(code) == 0 {
		return 0, fmt.Errorf("jit: empty code publish")
	}
	addr, _, err := a.Emit(len(code), align, func(dst []byte) (int, error) {
		return copy(dst, code), nil
	})
	return addr, err
}

// ReserveBase ensures the first MAP_JIT slab is mapped (0 physical RSS until
// written) and returns its fixed base address. Subsequent EmitAtOffset calls
// stay within this contiguous slab as long as capacity permits.
func (a *JITArena) ReserveBase() (uintptr, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return 0, fmt.Errorf("jit: arena closed")
	}
	if len(a.slabs) == 0 {
		if _, err := a.allocSlabLocked(a.slabSize); err != nil {
			return 0, err
		}
	}
	return uintptr(unsafe.Pointer(&a.slabs[0].mem[0])), nil
}

// Base returns the base address of the primary MAP_JIT slab, or 0 if unmapped.
func (a *JITArena) Base() uintptr {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.slabs) == 0 || len(a.slabs[0].mem) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&a.slabs[0].mem[0]))
}

// PublishBatchAtOffset writes a batch of functions into the primary contiguous
// MAP_JIT slab under a single pthread_jit_write_protect_np toggle, allows
// patchFn to patch relocations inside the slab while writable, flushes icache,
// and restores RX protection.
func (a *JITArena) PublishBatchAtOffset(needBytes, align int, writeFn func(slab []byte, startOff int) (written int, err error)) (startOff int, written int, err error) {
	if needBytes <= 0 {
		return 0, 0, fmt.Errorf("jit: non-positive batch reservation %d", needBytes)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return 0, 0, fmt.Errorf("jit: arena closed")
	}
	if len(a.slabs) == 0 {
		if _, err := a.allocSlabLocked(max(a.slabSize, needBytes+align)); err != nil {
			return 0, 0, err
		}
	}
	s := &a.slabs[0]
	if align < 4 {
		align = 4
	}
	mask := align - 1
	start := (s.used + mask) &^ mask
	if start+needBytes > len(s.mem) {
		return 0, 0, fmt.Errorf("jit: primary MAP_JIT slab exhausted (%d + %d > %d)", start, needBytes, len(s.mem))
	}
	runtime.LockOSThread()
	pthreadJITWriteProtectNP(0)
	n, werr := writeFn(s.mem, start)
	if werr == nil && (n < 0 || start+n > len(s.mem)) {
		werr = fmt.Errorf("jit: batch wrote %d bytes past slab limit %d", n, len(s.mem)-start)
	}
	if werr == nil && n > 0 {
		addr := uintptr(unsafe.Pointer(&s.mem[start]))
		sysIcacheInvalidate(addr, n)
	}
	pthreadJITWriteProtectNP(1)
	runtime.UnlockOSThread()
	if werr != nil {
		return 0, 0, werr
	}
	s.used = start + n
	a.total += n
	return start, n, nil
}

// UsedBytes returns the total number of executable bytes published so far.
func (a *JITArena) UsedBytes() int {
	a.mu.Lock()
	n := a.total
	a.mu.Unlock()
	return n
}

// SlabCount returns the number of MAP_JIT slabs currently mapped.
func (a *JITArena) SlabCount() int {
	a.mu.Lock()
	n := len(a.slabs)
	a.mu.Unlock()
	return n
}

// Close unmaps all MAP_JIT slabs owned by this arena.
func (a *JITArena) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	a.closed = true
	var firstErr error
	for i := range a.slabs {
		unregisterExecutableCode(a.slabs[i].mem)
		if err := munmap(a.slabs[i].mem); err != nil && firstErr == nil {
			firstErr = err
		}
		a.slabs[i].mem = nil
		a.slabs[i].used = 0
	}
	a.slabs = nil
	a.total = 0
	return firstErr
}
