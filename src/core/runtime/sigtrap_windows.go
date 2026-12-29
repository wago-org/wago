// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build windows && (amd64 || arm64) && wago_guardpage

package runtime

import (
	"fmt"
	"unsafe"

	"github.com/wago-org/wago/src/core/runtime/abi"
)

const (
	_ = uint(abi.TrapCellPtrOffset - 104)
	_ = uint(104 - abi.TrapCellPtrOffset)
	_ = uint(unsafe.Sizeof(guardRegion{}) - 32)
	_ = uint(32 - unsafe.Sizeof(guardRegion{}))
	_ = uint(TrapLinMemOutOfBounds - 3)
	_ = uint(3 - TrapLinMemOutOfBounds)
	_ = uint(TrapLinMemCouldNotExtend - 4)
	_ = uint(4 - TrapLinMemCouldNotExtend)
)

var (
	procAddVectoredExceptionHandler = kernel32.NewProc("AddVectoredExceptionHandler")
	procRtlRestoreContext           = kernel32.NewProc("RtlRestoreContext")
	procGetEnabledXStateFeatures    = kernel32.NewProc("GetEnabledXStateFeatures")
	guardTrapExitHandlerJumpPC      uintptr
	guardVirtualAllocPC             uintptr
	guardRtlRestoreContextPC        uintptr
	guardHasAVX                     uint32
)

func installWindowsExceptionHandler() error {
	if err := procVirtualAlloc.Find(); err != nil {
		return fmt.Errorf("resolve VirtualAlloc: %w", err)
	}
	guardVirtualAllocPC = procVirtualAlloc.Addr()
	if err := procRtlRestoreContext.Find(); err != nil {
		return fmt.Errorf("resolve RtlRestoreContext: %w", err)
	}
	guardRtlRestoreContextPC = procRtlRestoreContext.Addr()
	if procGetEnabledXStateFeatures.Find() == nil {
		if features, _, _ := procGetEnabledXStateFeatures.Call(); features&0x4 != 0 {
			guardHasAVX = 1
		}
	}
	guardTrapExitHandlerJumpPC = addrNativeTrapExitHandlerJump()
	handle, _, callErr := procAddVectoredExceptionHandler.Call(1, addrGuardExceptionHandler())
	if handle == 0 {
		return fmt.Errorf("AddVectoredExceptionHandler: %w", callErr)
	}
	return nil
}

// Both handlers are assembly-only: entering Go from a vectored exception that
// interrupted enterNative's foreign stack corrupts the runtime syscall frame.
func guardExceptionHandler()
func addrGuardExceptionHandler() uintptr
func nativeTrapExitHandlerJump()
func addrNativeTrapExitHandlerJump() uintptr
