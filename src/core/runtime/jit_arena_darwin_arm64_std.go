// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && !tinygo

package runtime

import "runtime"

func libcPthreadJITWriteProtectTrampoline()
func addrLibcPthreadJITWriteProtectTrampoline() uintptr

func libcSysIcacheInvalidateTrampoline()
func addrLibcSysIcacheInvalidateTrampoline() uintptr

//go:cgo_import_dynamic libc_pthread_jit_write_protect_np pthread_jit_write_protect_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_sys_icache_invalidate sys_icache_invalidate "/usr/lib/libSystem.B.dylib"

// pthreadJITWriteProtectNP toggles Apple Silicon's per-thread MAP_JIT write
// protection (0 = writable, 1 = executable) without mprotect or CGO.
func pthreadJITWriteProtectNP(enabled int) {
	_, _, _ = rawSyscall6(addrLibcPthreadJITWriteProtectTrampoline(), uintptr(enabled), 0, 0, 0, 0, 0)
}

// sysIcacheInvalidate flushes the data cache and invalidates the instruction
// cache for [addr, addr+size) on Darwin ARM64.
func sysIcacheInvalidate(addr uintptr, size int) {
	if addr == 0 || size <= 0 {
		return
	}
	_, _, _ = rawSyscall6(addrLibcSysIcacheInvalidateTrampoline(), addr, uintptr(size), 0, 0, 0, 0)
}

func lockJITThread()   { runtime.LockOSThread() }
func unlockJITThread() { runtime.UnlockOSThread() }
