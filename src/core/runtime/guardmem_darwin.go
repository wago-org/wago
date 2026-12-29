// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && ((arm64 && ((!tinygo && !wago_target_tinygo && !wago_no_guardpage) || (tinygo && wago_guardpage))) || (amd64 && wago_guardpage && !tinygo && !wago_target_tinygo))

package runtime

import (
	"fmt"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/wago-org/wago/src/core/runtime/abi"
)

const (
	maxLinMemBytes   = uintptr(1) << 32
	offsetGuardBytes = (uintptr(1) << 32) + (1 << 16)
	wasmPageBytes    = 1 << 16
)

var guardReserveBytes = func() uintptr {
	bytes := uintptr(basedataSize) + wasmPageBytes - 1 + maxLinMemBytes + offsetGuardBytes
	if goruntime.GOARCH == "arm64" {
		// An unmapped trailing page changes the spacing of adjacent guarded
		// memories. On Apple Silicon the original stride can stall repeated
		// accesses to matching offsets in two memories by a large factor.
		bytes += wasmPageBytes
	}
	return uintptr(roundUpPage(int(bytes)))
}()

func guardedLinOff(base uintptr) int {
	linMem := (base + uintptr(basedataSize) + wasmPageBytes - 1) &^ uintptr(wasmPageBytes-1)
	return int(linMem - base)
}

func NewJobMemoryGuarded(linBytes, maxBytes int) (*JobMemory, error) {
	if err := validateGuardedJobMemorySizes(linBytes, maxBytes); err != nil {
		return nil, err
	}
	mem, err := syscall.Mmap(-1, 0, int(guardReserveBytes), syscall.PROT_NONE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return nil, fmt.Errorf("guard mmap reserve: %w", err)
	}
	base := uintptr(unsafe.Pointer(&mem[0]))
	// The ARM64 signal handler commits a complete 64 KiB wasm page. Align the
	// linear-memory base to that boundary rather than merely to the Darwin host
	// page, and reserve one wasm page of slack for the adjustment.
	linOff := guardedLinOff(base)
	commit := uintptr(linOff + linBytes)
	if err := syscall.Mprotect(mem[:commit], syscall.PROT_READ|syscall.PROT_WRITE); err != nil {
		_ = syscall.Munmap(mem)
		return nil, fmt.Errorf("guard mprotect commit: %w", err)
	}
	j := &JobMemory{
		mem:         mem[:commit],
		linOff:      linOff,
		linLen:      linBytes,
		reserveBase: base,
		reserveLen:  guardReserveBytes,
	}
	j.putGuardedSizeCaches(linBytes, maxBytes)
	if err := registerGuardRegion(base, base+guardReserveBytes, base+uintptr(linOff)); err != nil {
		_ = syscall.Munmap(mem)
		return nil, err
	}
	return j, nil
}

func (j *JobMemory) putGuardedSizeCaches(linBytes, maxBytes int) {
	j.hostCommitted.Store(uint64(linBytes))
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

var jobMemoryGuardedCache struct {
	sync.Mutex
	j *JobMemory
}

func init() {
	guardReleaseHook = releaseGuardedJobMemory
	guardCloseHook = unregisterGuardRegion
	guardOwnerHook = setGuardRegionOwner
}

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
		_ = j.Close()
		return NewJobMemoryGuarded(linBytes, maxBytes)
	}
	return j, nil
}

func releaseGuardedJobMemory(j *JobMemory) bool {
	if j == nil || j.reserveBase == 0 {
		return false
	}
	jobMemoryGuardedCache.Lock()
	full := jobMemoryGuardedCache.j != nil
	jobMemoryGuardedCache.Unlock()
	if full {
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

func (j *JobMemory) decommitGuarded() error {
	if j.dirtyTracked > 0 {
		if err := j.DisableDirtyTracking(); err != nil {
			return err
		}
	}
	var used uintptr
	if cur := j.curBytes(); cur > 0 {
		used = uintptr(roundUpPage(cur))
	}
	initial := uintptr(j.linLen)
	extent := used
	if initial > extent {
		extent = initial
	}
	if extent == 0 {
		return nil
	}
	full := j.mem[:j.linOff+int(extent)]
	lin := full[j.linOff:]
	if used > initial {
		grown := lin[initial:used]
		if err := syscall.Mprotect(grown, syscall.PROT_READ|syscall.PROT_WRITE); err != nil {
			return err
		}
		// Reclaim while the range is writable. On Intel macOS madviseDontNeed
		// deliberately clears the range because Rosetta's MADV_ZERO does not discard
		// translated pages; doing that after PROT_NONE would fault in host code.
		if err := madviseDontNeed(grown); err != nil {
			return err
		}
		if err := syscall.Mprotect(grown, syscall.PROT_NONE); err != nil {
			return err
		}
	}
	if initial == 0 {
		return nil
	}
	if initial <= jobMemoryReclaimThreshold {
		// Keep small initial regions writable while parked so a subsequent
		// same-sized instance reuses the mapping without mprotect syscalls.
		clear(lin[:initial])
		return nil
	}
	if err := madviseDontNeed(lin[:initial]); err != nil {
		return err
	}
	if err := syscall.Mprotect(lin[:initial], syscall.PROT_NONE); err != nil {
		return err
	}
	j.linLen = 0
	return nil
}

func (j *JobMemory) rearmGuarded(linBytes, maxBytes int) error {
	old := j.linLen
	if linBytes > old {
		grow := j.mem[:j.linOff+linBytes][j.linOff+old:]
		if err := syscall.Mprotect(grow, syscall.PROT_READ|syscall.PROT_WRITE); err != nil {
			return err
		}
	} else if linBytes < old {
		shrink := j.mem[:j.linOff+old][j.linOff+linBytes:]
		if err := syscall.Mprotect(shrink, syscall.PROT_NONE); err != nil {
			return err
		}
	}
	j.mem = j.mem[:j.linOff+linBytes]
	j.linLen = linBytes
	j.dirtyTracked = 0
	j.dirtyBitmap = j.dirtyBitmap[:0]
	clear(j.mem[j.linOff-basedataSize : j.linOff])
	j.SetGuardOwner(j.reserveBase + uintptr(j.linOff))
	j.putGuardedSizeCaches(linBytes, maxBytes)
	return nil
}

type guardRegion struct {
	start       uintptr
	end         uintptr
	linMem      uintptr
	ownerLinMem uintptr
}

const (
	_ = uint(unsafe.Sizeof(guardRegion{}) - 32)
	_ = uint(32 - unsafe.Sizeof(guardRegion{}))
)

const maxGuardRegions = 256

type guardRegionSegment struct {
	next    uintptr // offset 0: atomic *guardRegionSegment
	entries [maxGuardRegions]guardRegion
}

const (
	_ = uint(unsafe.Offsetof(guardRegionSegment{}.next) - 0)
	_ = uint(0 - unsafe.Offsetof(guardRegionSegment{}.next))
	_ = uint(unsafe.Offsetof(guardRegionSegment{}.entries) - 8)
	_ = uint(8 - unsafe.Offsetof(guardRegionSegment{}.entries))
)

var (
	guardRegions         [maxGuardRegions]guardRegion
	guardRegionsOverflow uintptr               // atomic pointer to first overflow *guardRegionSegment
	guardRegionSegments  []*guardRegionSegment // Go-rooted slice keeping overflow segments alive
	guardRegionFree      []int                 // O(1) free-list of global slot IDs
	guardRegionNext      int                   // next never-used global slot ID
	guardRegionMu        sync.Mutex
)

func guardRegionSlotPtr(id int) *guardRegion {
	segIdx, idx := id/maxGuardRegions, id%maxGuardRegions
	if segIdx == 0 {
		return &guardRegions[idx]
	}
	return &guardRegionSegments[segIdx-1].entries[idx]
}

func registerGuardRegion(start, end, linMem uintptr) error {
	guardRegionMu.Lock()
	defer guardRegionMu.Unlock()

	var r *guardRegion
	if n := len(guardRegionFree); n > 0 {
		id := guardRegionFree[n-1]
		guardRegionFree = guardRegionFree[:n-1]
		r = guardRegionSlotPtr(id)
	} else {
		id := guardRegionNext
		segIdx := id / maxGuardRegions
		if segIdx > len(guardRegionSegments) {
			seg := new(guardRegionSegment)
			segPtr := uintptr(unsafe.Pointer(seg))
			if n := len(guardRegionSegments); n == 0 {
				guardRegionSegments = append(guardRegionSegments, seg)
				atomic.StoreUintptr(&guardRegionsOverflow, segPtr)
			} else {
				prev := guardRegionSegments[n-1]
				guardRegionSegments = append(guardRegionSegments, seg)
				atomic.StoreUintptr(&prev.next, segPtr)
			}
		}
		guardRegionNext++
		r = guardRegionSlotPtr(id)
	}
	r.linMem = linMem
	r.ownerLinMem = linMem
	r.end = end
	// Publish last; the signal handler acquire-loads start before it
	// consumes the rest of the entry.
	atomic.StoreUintptr(&r.start, start)
	return nil
}

func setGuardRegionOwner(start, ownerLinMem uintptr) {
	guardRegionMu.Lock()
	defer guardRegionMu.Unlock()
	for i := range guardRegions {
		if guardRegions[i].start == start {
			atomic.StoreUintptr(&guardRegions[i].ownerLinMem, ownerLinMem)
			return
		}
	}
	for _, seg := range guardRegionSegments {
		for i := range seg.entries {
			if seg.entries[i].start == start {
				atomic.StoreUintptr(&seg.entries[i].ownerLinMem, ownerLinMem)
				return
			}
		}
	}
}

func unregisterGuardRegion(start uintptr) {
	guardRegionMu.Lock()
	defer guardRegionMu.Unlock()
	for i := range guardRegions {
		if guardRegions[i].start == start {
			// Disable first so the handler cannot begin a new match while the
			// remaining fields are cleared.
			atomic.StoreUintptr(&guardRegions[i].start, 0)
			guardRegions[i].end = 0
			guardRegions[i].linMem = 0
			guardRegions[i].ownerLinMem = 0
			guardRegionFree = append(guardRegionFree, i)
			return
		}
	}
	for sIdx, seg := range guardRegionSegments {
		for i := range seg.entries {
			if seg.entries[i].start == start {
				atomic.StoreUintptr(&seg.entries[i].start, 0)
				seg.entries[i].end = 0
				seg.entries[i].linMem = 0
				seg.entries[i].ownerLinMem = 0
				guardRegionFree = append(guardRegionFree, (sIdx+1)*maxGuardRegions+i)
				return
			}
		}
	}
}

var (
	guardMu        sync.Mutex
	guardInstalled bool
)

func InstallGuardTrapHandler() error {
	guardMu.Lock()
	defer guardMu.Unlock()
	if guardInstalled {
		return nil
	}
	if err := installDarwinSignalHandlers(); err != nil {
		return err
	}
	guardInstalled = true
	return nil
}

func (e *Engine) CallGuarded(code uintptr, serArgs []byte, linMemBase uintptr, trap, results []byte, j *JobMemory) error {
	if j.reserveBase == 0 || linMemBase == 0 {
		return fmt.Errorf("CallGuarded requires NewJobMemoryGuarded")
	}
	if err := validateTrapBuffer(trap); err != nil {
		return err
	}
	interrupted := clearTrapUnlessInterrupted(trap)
	j.putU64(abi.TrapCellPtrOffset, uint64(slicePtr(trap)))
	if interrupted {
		return trapErrorFromBuffer(TrapInterrupted, trap)
	}
	e.enterNative(code, slicePtr(serArgs), linMemBase, slicePtr(trap), slicePtr(results))
	goruntime.KeepAlive(serArgs)
	goruntime.KeepAlive(trap)
	goruntime.KeepAlive(results)
	goruntime.KeepAlive(j)
	goruntime.KeepAlive(e)
	if tc := TrapCode(loadTrap(trap)); tc != TrapNone {
		err := trapErrorFromBuffer(tc, trap)
		clearTrapUnlessInterrupted(trap)
		return err
	}
	return nil
}
