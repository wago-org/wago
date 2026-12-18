// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && amd64 && !tinygo && (wago_guardpage || (!wago_target_tinygo && !wago_no_guardpage))

package runtime

// nativeTrapExitHandlerJump is a signal-rewrite landing pad. Never called from Go.
//
//lint:ignore U1000 Its address is taken by assembly.
func nativeTrapExitHandlerJump()

// asm symbol-address getters (raw ABI0 entry points for the kernel/sigaction).
func addrGuardSigHandler() uintptr
func addrGuardSigRestorer() uintptr
func addrNativeTrapExitHandlerJump() uintptr

// guardSigHandler / guardSigRestorer are implemented in sigtrap_amd64.s and are
// only ever invoked by the kernel as a signal handler / restorer.
//
//lint:ignore U1000 Its address is taken by assembly.
func guardSigHandler()

//lint:ignore U1000 Its address is taken by assembly.
func guardSigRestorer()

func installLinuxAMD64GuardHandler() error {
	guardTrapExitHandlerJumpPC = addrNativeTrapExitHandlerJump()
	act := kernelSigaction{
		handler:  addrGuardSigHandler(),
		flags:    _SA_SIGINFO | _SA_ONSTACK | _SA_RESTORER,
		restorer: addrGuardSigRestorer(),
	}
	return installLinuxSignalHandlers(&act, rtSigaction)
}
