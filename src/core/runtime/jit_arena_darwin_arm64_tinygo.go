// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && tinygo && !wago_minimal

package runtime

/*
#include <stddef.h>
#include <stdint.h>

extern void pthread_jit_write_protect_np(int enabled);

static void wago_icache_invalidate(uintptr_t addr, size_t size) {
	if (addr == 0 || size == 0) {
		return;
	}
	const uintptr_t line = 64;
	uintptr_t end = addr + size;
	for (uintptr_t p = addr & ~(line - 1); p < end; p += line) {
		__asm__ volatile("dc cvau, %0" :: "r"(p) : "memory");
	}
	__asm__ volatile("dsb ish" ::: "memory");
	for (uintptr_t p = addr & ~(line - 1); p < end; p += line) {
		__asm__ volatile("ic ivau, %0" :: "r"(p) : "memory");
	}
	__asm__ volatile("dsb ish\n\tisb" ::: "memory");
}
*/
import "C"

func pthreadJITWriteProtectNP(enabled int) {
	C.pthread_jit_write_protect_np(C.int(enabled))
}

func sysIcacheInvalidate(addr uintptr, size int) {
	if addr == 0 || size <= 0 {
		return
	}
	C.wago_icache_invalidate(C.uintptr_t(addr), C.size_t(size))
}

func lockJITThread()   {}
func unlockJITThread() {}
