// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && ((wago_guardpage && (amd64 || arm64 || (riscv64 && !tinygo && !wago_target_tinygo))) || (amd64 && !tinygo && !wago_target_tinygo && !wago_no_guardpage))

package runtime

import (
	"syscall"
)

func growGuardedHostView(j *JobMemory, logicalBytes int) error {
	j.hostViewMu.Lock()
	defer j.hostViewMu.Unlock()
	committed := int(j.hostCommitted.Load())
	if logicalBytes <= committed {
		return nil
	}
	start := j.reserveBase + uintptr(j.linOff+committed)
	length := uintptr(logicalBytes - committed)
	if _, _, errno := syscall.Syscall(syscall.SYS_MPROTECT, start, length, syscall.PROT_READ|syscall.PROT_WRITE); errno != 0 {
		return errno
	}
	j.hostCommitted.Store(uint64(logicalBytes))
	return nil
}
