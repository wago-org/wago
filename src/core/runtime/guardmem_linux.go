// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && ((wago_guardpage && (amd64 || arm64 || (riscv64 && !tinygo && !wago_target_tinygo))) || (amd64 && !tinygo && !wago_target_tinygo && !wago_no_guardpage))

package runtime

import (
	"fmt"
	goruntime "runtime"
	"sync"
	"syscall"
	"unsafe"
)

// Guard-page linear memory (EXPERIMENTAL). Instead of an exactly-sized RW
// mapping with explicit per-access bounds checks, reserve a large PROT_NONE
// region and commit only the used pages. A wasm access reaches
// linMem + addr(≤4 GiB-1) + offset(≤4 GiB-1) + size, so the reservation covers
// the full 8 GiB an in-range *or* out-of-range wasm32 access can name; an
// out-of-range address lands on a PROT_NONE page and faults. The SIGSEGV/SIGBUS
// handler turns that fault into a wasm trap so the JIT can omit the inline check.
const (
	maxLinMemBytes   = uintptr(1) << 32               // 4 GiB: max wasm32 linear memory
	offsetGuardBytes = (uintptr(1) << 32) + (1 << 16) // 4 GiB + 64 KiB: max memarg offset reach
)

// guardReserveBytes is the total virtual reservation per guarded memory.
var guardReserveBytes = func() uintptr {
	prefix := basedataSize
	if goruntime.GOARCH != "amd64" {
		prefix += wasmPageBytes - 1
	}
	return uintptr(roundUpPage(prefix + int(maxLinMemBytes+offsetGuardBytes)))
}()

// wasmPageBytes is the wasm linear-memory page size (64 KiB).
const wasmPageBytes = 1 << 16

func guardedLinOff(base uintptr) int {
	// AMD64 commits host pages. ARM64 and RV64 commit Wasm pages.
	if goruntime.GOARCH == "amd64" {
		return roundUpPage(basedataSize)
	}
	linMem := (base + uintptr(basedataSize) + wasmPageBytes - 1) &^ uintptr(wasmPageBytes-1)
	return int(linMem - base)
}

// NewJobMemoryGuarded lays out [ basedata | linear memory ] inside a large
// PROT_NONE reservation, committing (RW) only basedata + the initial linear
// pages. The bytes beyond stay PROT_NONE and fault on access; the trap handler
// lazily commits pages within the (grown) logical size and traps only on a
// genuinely out-of-range address. memory.grow may raise the logical size up to
// maxBytes without any remap. Pair with InstallGuardTrapHandler and code
// compiled in signals-based bounds mode.
func NewJobMemoryGuarded(linBytes, maxBytes int) (*JobMemory, error) {
	if err := validateGuardedJobMemorySizes(linBytes, maxBytes); err != nil {
		return nil, err
	}
	base, _, errno := syscall.Syscall6(syscall.SYS_MMAP, 0, guardReserveBytes,
		syscall.PROT_NONE, syscall.MAP_ANON|syscall.MAP_PRIVATE|syscall.MAP_NORESERVE,
		^uintptr(0), 0)
	if errno != 0 {
		return nil, fmt.Errorf("guard mmap reserve: %w", errno)
	}
	linOff := guardedLinOff(base)
	commit := uintptr(linOff + linBytes)
	if _, _, errno := syscall.Syscall(syscall.SYS_MPROTECT, base, commit,
		syscall.PROT_READ|syscall.PROT_WRITE); errno != 0 {
		_, _, _ = syscall.Syscall(syscall.SYS_MUNMAP, base, guardReserveBytes, 0)
		return nil, fmt.Errorf("guard mprotect commit: %w", errno)
	}
	mem := unsafe.Slice((*byte)(offHeapPointer(base)), commit)
	j := &JobMemory{
		mem:         mem,
		linOff:      linOff,
		linLen:      linBytes,
		reserveBase: base,
		reserveLen:  guardReserveBytes,
	}
	j.putGuardedSizeCaches(linBytes, maxBytes)
	if err := registerGuardRegion(base, base+guardReserveBytes, base+uintptr(linOff)); err != nil {
		_, _, _ = syscall.Syscall(syscall.SYS_MUNMAP, base, guardReserveBytes, 0)
		return nil, err
	}
	if err := j.registerInterruptLinearMemory(); err != nil {
		_ = j.Close()
		return nil, err
	}
	return j, nil
}

// putGuardedSizeCaches writes the three basedata size caches native code reads:
// the current byte size, the current wasm-page count, and the grow ceiling.
// memory.grow raises the logical size (and thus the region the fault handler
// commits on demand) up to the complete 65,536-page memory32 limit. The u64
// byte-size cache represents the 4-GiB boundary exactly.
func (j *JobMemory) putGuardedSizeCaches(linBytes, maxBytes int) {
	j.putU32(offActualLinMemByteSize, uint32(linBytes))
	j.putU64(offActualLinMemByteSize64, uint64(linBytes))
	j.putU32(offLinMemWasmSize, uint32(linBytes/wasmPageBytes))
	maxPages := maxBytes / wasmPageBytes
	if maxPages > 65536 {
		maxPages = 65536
	}
	if maxPages < linBytes/wasmPageBytes {
		maxPages = linBytes / wasmPageBytes
	}
	j.putU32(offMaxLinMemPages, uint32(maxPages))
}

// jobMemoryGuardedCache parks at most one released guarded reservation, kept
// mapped and registered with the trap handler to avoid reservation and registry
// churn. Cached contents are cleared or reclaimed; the next acquisition guards
// any pages outside its requested initial size.
var jobMemoryGuardedCache struct {
	sync.Mutex
	j *JobMemory
}

func init() { guardReleaseHook = releaseGuardedJobMemory }

// AcquireJobMemoryGuarded returns a guard-page linear memory of the requested
// size, reusing the cached reservation when one is parked. Every guarded
// reservation has enough address space for the maximum Wasm memory32 size, so
// any cached reservation can back any request. The committed initial region and
// the basedata size caches differ, which rearmGuarded installs.
func AcquireJobMemoryGuarded(linBytes, maxBytes int) (*JobMemory, error) {
	if err := validateGuardedJobMemorySizes(linBytes, maxBytes); err != nil {
		return nil, err
	}
	jobMemoryGuardedCache.Lock()
	j := jobMemoryGuardedCache.j
	jobMemoryGuardedCache.j = nil
	if j != nil {
		changeInterruptLinearMemoryCache(-1)
	}
	jobMemoryGuardedCache.Unlock()
	if j == nil {
		return NewJobMemoryGuarded(linBytes, maxBytes)
	}
	if err := j.rearmGuarded(linBytes, maxBytes); err != nil {
		// The reservation is unusable; drop it (unregister + unmap) and start clean.
		_ = j.Close()
		return NewJobMemoryGuarded(linBytes, maxBytes)
	}
	return j, nil
}

// releaseGuardedJobMemory decommits a finished guarded reservation to a clean,
// fully-guarded, zeroed state and parks it in the one-slot cache. It returns
// false — leaving ReleaseJobMemory to Close it — when the slot is taken or the
// decommit fails, so at most one reservation is ever retained and the mapping is
// never leaked on error. The reservation keeps its trap-handler registry entry
// while parked; nothing accesses the idle range, so the handler never matches it.
func releaseGuardedJobMemory(j *JobMemory) bool {
	if j == nil || j.reserveBase == 0 {
		return false
	}
	if err := j.decommitGuarded(); err != nil {
		return false
	}
	jobMemoryGuardedCache.Lock()
	if jobMemoryGuardedCache.j == nil {
		jobMemoryGuardedCache.j = j
		changeInterruptLinearMemoryCache(1)
		jobMemoryGuardedCache.Unlock()
		return true
	}
	jobMemoryGuardedCache.Unlock()
	return false
}

// decommitGuarded clears or reclaims every page the instance could have dirtied.
// On AMD64, initial pages can remain writable while parked; growth pages are
// re-guarded, and rearmGuarded adjusts protections when the next size differs.
// Other architectures re-guard the entire range. Runs off the cache lock.
func (j *JobMemory) decommitGuarded() error {
	used := uintptr(roundUpPage(j.curBytes()))
	if used == 0 {
		return nil
	}
	linBase := j.reserveBase + uintptr(j.linOff)
	if goruntime.GOARCH == "amd64" {
		// Keep the initial region writable when the reservation is parked.
		// A subsequent same-sized instance can reuse it without mprotect.
		// Pages committed after memory.grow must still be re-guarded.
		initial := uintptr(j.linLen)
		if used > initial {
			if _, _, errno := syscall.Syscall(syscall.SYS_MPROTECT, linBase+initial, used-initial, syscall.PROT_NONE); errno != 0 {
				return errno
			}
			if _, _, errno := syscall.Syscall(syscall.SYS_MADVISE, linBase+initial, used-initial, syscall.MADV_DONTNEED); errno != 0 {
				return errno
			}
		}
		if initial <= jobMemoryReclaimThreshold {
			clear(j.mem[j.linOff : j.linOff+int(initial)])
		} else if _, _, errno := syscall.Syscall(syscall.SYS_MADVISE, linBase, initial, syscall.MADV_DONTNEED); errno != 0 {
			return errno
		}
		return nil
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_MPROTECT, linBase, used, syscall.PROT_NONE); errno != 0 {
		return errno
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_MADVISE, linBase, used, syscall.MADV_DONTNEED); errno != 0 {
		return errno
	}
	return nil
}

// rearmGuarded prepares a parked reservation for a new instance: adjust page
// protections, re-slice the basedata+initial view, clear basedata, and install
// the size caches. decommitGuarded has already zeroed the old linear memory.
// The reservation and its registry entry remain unchanged. Runs off the lock.
func (j *JobMemory) rearmGuarded(linBytes, maxBytes int) error {
	linBase := j.reserveBase + uintptr(j.linOff)
	if goruntime.GOARCH == "amd64" {
		old := j.linLen
		if linBytes > old {
			if _, _, errno := syscall.Syscall(syscall.SYS_MPROTECT, linBase+uintptr(old), uintptr(linBytes-old), syscall.PROT_READ|syscall.PROT_WRITE); errno != 0 {
				return errno
			}
		} else if linBytes < old {
			if _, _, errno := syscall.Syscall(syscall.SYS_MPROTECT, linBase+uintptr(linBytes), uintptr(old-linBytes), syscall.PROT_NONE); errno != 0 {
				return errno
			}
		}
	} else if linBytes > 0 {
		if _, _, errno := syscall.Syscall(syscall.SYS_MPROTECT, linBase, uintptr(linBytes),
			syscall.PROT_READ|syscall.PROT_WRITE); errno != 0 {
			return errno
		}
	}
	// j.mem's base pointer is the reservation base; re-slice through the existing
	// *byte (not the reserveBase uintptr) so the length covers basedata + the newly
	// committed initial region without a uintptr->Pointer round-trip.
	j.mem = unsafe.Slice(&j.mem[0], j.linOff+linBytes)
	j.linLen = linBytes
	clear(j.mem[j.linOff-basedataSize : j.linOff]) // basedata: match fresh-mmap zeroing
	// A cached secondary memory may still name the previous instance's primary.
	j.SetGuardOwner(linBase)
	j.putGuardedSizeCaches(linBytes, maxBytes)
	return nil
}
