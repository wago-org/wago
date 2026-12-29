// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && ((arm64 && ((!tinygo && !wago_target_tinygo && !wago_no_guardpage) || (tinygo && wago_guardpage))) || (amd64 && wago_guardpage && !tinygo && !wago_target_tinygo))

package runtime

import (
	"syscall"
	"unsafe"
)

func growGuardedHostView(j *JobMemory, logicalBytes int) error {
	j.hostViewMu.Lock()
	defer j.hostViewMu.Unlock()
	committed := int(j.hostCommitted.Load())
	if logicalBytes <= committed {
		return nil
	}
	region := unsafe.Slice((*byte)(offHeapPointer(j.reserveBase+uintptr(j.linOff+committed))), logicalBytes-committed)
	if err := syscall.Mprotect(region, syscall.PROT_READ|syscall.PROT_WRITE); err != nil {
		return err
	}
	j.hostCommitted.Store(uint64(logicalBytes))
	return nil
}
