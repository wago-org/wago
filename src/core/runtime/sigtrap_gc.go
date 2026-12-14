// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (darwin && arm64 && !tinygo && !wago_target_tinygo) || (linux && amd64 && !tinygo && !wago_target_tinygo && !wago_no_guardpage) || (wago_guardpage && ((linux && (amd64 || arm64)) || (darwin && (amd64 || arm64)) || (windows && (amd64 || arm64))))

package runtime

import (
	"errors"
	"sync"
	"sync/atomic"
)

const (
	maxGCGuardCages = 256
	_               = uint(TrapNullReference - 16)
	_               = uint(16 - TrapNullReference)
)

// ErrGCGuardRegistryFull is returned when all GC null-guard cage slots are occupied.
var ErrGCGuardRegistryFull = errors.New("wago: GC guard-page cage registry exhausted")

// gcGuardRegions holds active v6 WasmGC cage base addresses whose [base, base+64KiB)
// PROT_NONE null guard page is trapped into TrapNullReference by guardSigHandler.
// Scanned locklessly by the assembly signal handler via acquire loads.
var (
	gcGuardMu      sync.Mutex
	gcGuardRegions [maxGCGuardCages]uintptr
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
	for i := range gcGuardRegions {
		if atomic.LoadUintptr(&gcGuardRegions[i]) == 0 {
			atomic.StoreUintptr(&gcGuardRegions[i], cageBase)
			return nil
		}
	}
	return ErrGCGuardRegistryFull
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
}
