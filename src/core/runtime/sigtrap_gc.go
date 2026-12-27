// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (darwin && arm64 && !tinygo && !wago_target_tinygo && !wago_no_guardpage) || (linux && amd64 && (wago_guardpage || (!tinygo && !wago_target_tinygo && !wago_no_guardpage))) || (wago_guardpage && ((linux && arm64) || (darwin && ((arm64 && tinygo) || (amd64 && !tinygo && !wago_target_tinygo))) || (windows && (amd64 || arm64))))

package runtime

import (
	"errors"
	"sync"
	"sync/atomic"
	"unsafe"
)

// GCGuardPageSupported reports whether this build installs the signal handler
// that converts 64 KiB GC null-guard-page faults into TrapNullReference.
const GCGuardPageSupported = true

const (
	maxGCGuardCages = 256
	_               = uint(TrapNullReference - 16)
	_               = uint(16 - TrapNullReference)
)

// ErrGCGuardRegistryFull is returned when all GC null-guard cage slots are occupied.
var ErrGCGuardRegistryFull = errors.New("wago: GC guard-page cage registry exhausted")

type gcGuardSegment struct {
	next    uintptr // offset 0: atomic *gcGuardSegment
	entries [maxGCGuardCages]uintptr
}

const (
	_ = uint(unsafe.Offsetof(gcGuardSegment{}.next) - 0)
	_ = uint(0 - unsafe.Offsetof(gcGuardSegment{}.next))
	_ = uint(unsafe.Offsetof(gcGuardSegment{}.entries) - 8)
	_ = uint(8 - unsafe.Offsetof(gcGuardSegment{}.entries))
)

// gcGuardRegions holds active v6 WasmGC cage base addresses whose [base, base+64KiB)
// PROT_NONE null guard page is trapped into TrapNullReference by guardSigHandler.
// Scanned locklessly by the assembly signal handler via acquire loads.
var (
	gcGuardMu              sync.Mutex
	gcGuardRegions         [maxGCGuardCages]uintptr
	gcGuardRegionsOverflow uintptr // atomic pointer to first overflow *gcGuardSegment
	gcGuardSegments        []*gcGuardSegment
)

// RegisterGCGuardCage installs the process-wide guard-page signal handler (if
// not already installed) and registers cageBase's 64 KiB null guard page.
func RegisterGCGuardCage(cageBase uintptr) error {
	if cageBase == 0 {
		return nil
	}
	if err := InstallGuardTrapHandler(); err != nil {
		return err
	}
	gcGuardMu.Lock()
	defer gcGuardMu.Unlock()
	for i := range gcGuardRegions {
		if atomic.LoadUintptr(&gcGuardRegions[i]) == cageBase {
			return nil
		}
	}
	for _, seg := range gcGuardSegments {
		for i := range seg.entries {
			if atomic.LoadUintptr(&seg.entries[i]) == cageBase {
				return nil
			}
		}
	}
	for i := range gcGuardRegions {
		if atomic.LoadUintptr(&gcGuardRegions[i]) == 0 {
			atomic.StoreUintptr(&gcGuardRegions[i], cageBase)
			return nil
		}
	}
	for _, seg := range gcGuardSegments {
		for i := range seg.entries {
			if atomic.LoadUintptr(&seg.entries[i]) == 0 {
				atomic.StoreUintptr(&seg.entries[i], cageBase)
				return nil
			}
		}
	}
	seg := new(gcGuardSegment)
	seg.entries[0] = cageBase
	segPtr := uintptr(unsafe.Pointer(seg))
	if n := len(gcGuardSegments); n == 0 {
		gcGuardSegments = append(gcGuardSegments, seg)
		atomic.StoreUintptr(&gcGuardRegionsOverflow, segPtr)
	} else {
		prev := gcGuardSegments[n-1]
		gcGuardSegments = append(gcGuardSegments, seg)
		atomic.StoreUintptr(&prev.next, segPtr)
	}
	return nil
}

// UnregisterGCGuardCage removes cageBase from the signal handler's table.
func UnregisterGCGuardCage(cageBase uintptr) {
	if cageBase == 0 {
		return
	}
	gcGuardMu.Lock()
	defer gcGuardMu.Unlock()
	for i := range gcGuardRegions {
		if atomic.LoadUintptr(&gcGuardRegions[i]) == cageBase {
			atomic.StoreUintptr(&gcGuardRegions[i], 0)
			return
		}
	}
	for _, seg := range gcGuardSegments {
		for i := range seg.entries {
			if atomic.LoadUintptr(&seg.entries[i]) == cageBase {
				atomic.StoreUintptr(&seg.entries[i], 0)
				return
			}
		}
	}
}
