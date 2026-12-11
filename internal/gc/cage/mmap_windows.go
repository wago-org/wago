// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build windows

package cage

import (
	"fmt"

	"golang.org/x/sys/windows"
)

func reserveVirtual(size uintptr) (uintptr, error) {
	addr, err := windows.VirtualAlloc(0, size, windows.MEM_RESERVE, windows.PAGE_NOACCESS)
	if err != nil {
		return 0, fmt.Errorf("gc/cage: VirtualAlloc reserve %d bytes: %w", size, err)
	}
	return addr, nil
}

func reserveAndCommitVirtual(size uintptr) (uintptr, error) {
	addr, err := windows.VirtualAlloc(0, size, windows.MEM_RESERVE|windows.MEM_COMMIT, windows.PAGE_READWRITE)
	if err != nil {
		return 0, fmt.Errorf("gc/cage: VirtualAlloc commit %d bytes: %w", size, err)
	}
	return addr, nil
}

func commitVirtual(addr, size uintptr) error {
	_, err := windows.VirtualAlloc(addr, size, windows.MEM_COMMIT, windows.PAGE_READWRITE)
	if err != nil {
		return fmt.Errorf("gc/cage: VirtualAlloc MEM_COMMIT %#x+%d: %w", addr, size, err)
	}
	return nil
}

func decommitVirtual(addr, size uintptr) error {
	if err := windows.VirtualFree(addr, size, windows.MEM_DECOMMIT); err != nil {
		return fmt.Errorf("gc/cage: VirtualFree MEM_DECOMMIT %#x+%d: %w", addr, size, err)
	}
	return nil
}

func releaseVirtual(addr, size uintptr) error {
	if addr == 0 {
		return nil
	}
	return windows.VirtualFree(addr, 0, windows.MEM_RELEASE)
}
