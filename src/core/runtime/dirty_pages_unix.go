// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build ((linux || darwin) && (amd64 || arm64) && !tinygo) || (linux && riscv64 && !tinygo && !wago_target_tinygo)

package runtime

import (
	"fmt"
	"math/bits"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/wago-org/wago/src/core/runtime/abi"
)

// EnableDirtyTracking activates hardware write-protection dirty-page tracking
// on a guarded JobMemory. Reads proceed at full native speed; the first write
// to any tracked host page faults once into guardSigHandler, which atomically
// sets that page's bit in dirtyBitmap and upgrades the page to RW.
func (j *JobMemory) EnableDirtyTracking() error {
	if j == nil || j.reserveBase == 0 {
		return fmt.Errorf("runtime: hardware dirty-page tracking requires guard-page linear memory")
	}
	j.hostViewMu.Lock()
	defer j.hostViewMu.Unlock()

	raw := j.curBytes()
	if raw <= 0 {
		j.clearDirtyTrackingLocked()
		return nil
	}
	curBytes := roundUpPage(raw)
	ps := pageSize
	shift := uint32(bits.TrailingZeros(uint(ps)))
	numPages := curBytes / ps
	words := (numPages + 63) / 64
	if cap(j.dirtyBitmap) < words {
		j.dirtyBitmap = make([]uint64, words)
	} else {
		j.dirtyBitmap = j.dirtyBitmap[:words]
		clear(j.dirtyBitmap)
	}
	j.dirtyTracked = curBytes
	j.dirtyShift = shift

	// Publish metadata to basedata BEFORE write-protecting pages so any fault
	// immediately observes a valid bitmap pointer and tracked extent.
	j.putU64(abi.DirtyPageShiftOffset, uint64(shift))
	j.putU64(abi.DirtyTrackedBytesOffset, uint64(curBytes))
	j.putU64(abi.DirtyBitmapPtrOffset, uint64(uintptr(unsafe.Pointer(&j.dirtyBitmap[0]))))

	linBase := j.reserveBase + uintptr(j.linOff)
	region := unsafe.Slice((*byte)(offHeapPointer(linBase)), curBytes)
	if err := syscall.Mprotect(region, syscall.PROT_READ); err != nil {
		j.clearDirtyTrackingLocked()
		return fmt.Errorf("runtime: dirty-track mprotect PROT_READ: %w", err)
	}
	return nil
}

// DisableDirtyTracking disables hardware dirty-page tracking and restores RW
// permissions on all tracked pages.
func (j *JobMemory) DisableDirtyTracking() error {
	if j == nil || j.reserveBase == 0 {
		return nil
	}
	j.hostViewMu.Lock()
	defer j.hostViewMu.Unlock()

	tracked := j.dirtyTracked
	j.clearDirtyTrackingLocked()
	if tracked > 0 {
		linBase := j.reserveBase + uintptr(j.linOff)
		region := unsafe.Slice((*byte)(offHeapPointer(linBase)), tracked)
		if err := syscall.Mprotect(region, syscall.PROT_READ|syscall.PROT_WRITE); err != nil {
			return fmt.Errorf("runtime: dirty-track restore RW: %w", err)
		}
	}
	return nil
}

func (j *JobMemory) clearDirtyTrackingLocked() {
	j.putU64(abi.DirtyBitmapPtrOffset, 0)
	j.putU64(abi.DirtyTrackedBytesOffset, 0)
	j.putU64(abi.DirtyPageShiftOffset, 0)
	j.dirtyTracked = 0
}

// DirtyTrackingActive reports whether hardware dirty-page tracking is active on j.
func (j *JobMemory) DirtyTrackingActive() bool {
	if j == nil {
		return false
	}
	j.hostViewMu.Lock()
	active := j.dirtyTracked > 0 && len(j.dirtyBitmap) > 0
	j.hostViewMu.Unlock()
	return active
}

// DirtyPages returns the sorted list of host page indices modified since
// EnableDirtyTracking (or the last ClearDirtyPages), including any pages grown
// via memory.grow beyond the initial tracked extent.
func (j *JobMemory) DirtyPages() (pages []uint32, hostPageSize int, tracked bool) {
	if j == nil {
		return nil, pageSize, false
	}
	j.hostViewMu.Lock()
	defer j.hostViewMu.Unlock()
	if j.dirtyTracked == 0 || len(j.dirtyBitmap) == 0 {
		return nil, pageSize, false
	}
	ps := pageSize
	trackedPages := j.dirtyTracked / ps
	for wi := range j.dirtyBitmap {
		w := atomic.LoadUint64(&j.dirtyBitmap[wi])
		for w != 0 {
			bit := bits.TrailingZeros64(w)
			idx := wi*64 + bit
			if idx < trackedPages {
				pages = append(pages, uint32(idx))
			}
			w &= w - 1
		}
	}
	// Any pages grown beyond dirtyTracked are conservatively treated as dirty.
	curPages := 0
	if raw := j.curBytes(); raw > 0 {
		curPages = roundUpPage(raw) / ps
	}
	for p := trackedPages; p < curPages; p++ {
		pages = append(pages, uint32(p))
	}
	return pages, ps, true
}

// ClearDirtyPages re-arms PROT_READ only on the pages that were actually
// dirtied (plus any grown pages) and clears the dirty bitmap.
func (j *JobMemory) ClearDirtyPages() error {
	if j == nil || j.reserveBase == 0 {
		return nil
	}
	j.hostViewMu.Lock()
	defer j.hostViewMu.Unlock()
	if j.dirtyTracked == 0 || len(j.dirtyBitmap) == 0 {
		return nil
	}
	ps := pageSize
	linBase := j.reserveBase + uintptr(j.linOff)
	trackedPages := j.dirtyTracked / ps
	for wi := range j.dirtyBitmap {
		w := atomic.SwapUint64(&j.dirtyBitmap[wi], 0)
		for w != 0 {
			bit := bits.TrailingZeros64(w)
			idx := wi*64 + bit
			if idx < trackedPages {
				pg := unsafe.Slice((*byte)(offHeapPointer(linBase+uintptr(idx*ps))), ps)
				if err := syscall.Mprotect(pg, syscall.PROT_READ); err != nil {
					return fmt.Errorf("runtime: clear dirty re-arm page %d: %w", idx, err)
				}
			}
			w &= w - 1
		}
	}
	// If memory grew since tracking started, expand tracking to cover the new size.
	curBytes := 0
	if raw := j.curBytes(); raw > 0 {
		curBytes = roundUpPage(raw)
	}
	if curBytes > j.dirtyTracked {
		extra := unsafe.Slice((*byte)(offHeapPointer(linBase+uintptr(j.dirtyTracked))), curBytes-j.dirtyTracked)
		if err := syscall.Mprotect(extra, syscall.PROT_READ); err != nil {
			return fmt.Errorf("runtime: clear dirty expand track: %w", err)
		}
		numPages := curBytes / ps
		words := (numPages + 63) / 64
		if cap(j.dirtyBitmap) < words {
			j.dirtyBitmap = make([]uint64, words)
		} else {
			j.dirtyBitmap = j.dirtyBitmap[:words]
		}
		j.dirtyTracked = curBytes
		j.putU64(abi.DirtyTrackedBytesOffset, uint64(curBytes))
		j.putU64(abi.DirtyBitmapPtrOffset, uint64(uintptr(unsafe.Pointer(&j.dirtyBitmap[0]))))
	}
	return nil
}
