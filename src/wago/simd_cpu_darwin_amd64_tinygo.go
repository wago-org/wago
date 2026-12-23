// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && amd64 && tinygo

package wago

/*
#include <stdint.h>

static void wago_cpuid(uint32_t eax, uint32_t ecx, uint32_t *a, uint32_t *b, uint32_t *c, uint32_t *d) {
	__asm__ volatile("cpuid" : "=a"(*a), "=b"(*b), "=c"(*c), "=d"(*d) : "a"(eax), "c"(ecx));
}

static uint32_t wago_xgetbv0(void) {
	uint32_t a, d;
	__asm__ volatile("xgetbv" : "=a"(a), "=d"(d) : "c"(0));
	return a;
}
*/
import "C"

import "github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"

func cpuidTinyGo(eax, ecx uint32) (uint32, uint32, uint32, uint32) {
	var a, b, c, d C.uint32_t
	C.wago_cpuid(C.uint32_t(eax), C.uint32_t(ecx), &a, &b, &c, &d)
	return uint32(a), uint32(b), uint32(c), uint32(d)
}

func architectureAMD64CPUFeatures() (shared.AMD64Features, bool) {
	maxID, _, _, _ := cpuidTinyGo(0, 0)
	if maxID < 1 {
		return 0, false
	}
	_, _, ecx1, edx1 := cpuidTinyGo(1, 0)
	if edx1&(1<<26) == 0 {
		return 0, false
	}
	var ebx7, extECX, xcr0 uint32
	if maxID >= 7 {
		_, ebx7, _, _ = cpuidTinyGo(7, 0)
	}
	maxExt, _, _, _ := cpuidTinyGo(0x80000000, 0)
	if maxExt >= 0x80000001 {
		_, _, extECX, _ = cpuidTinyGo(0x80000001, 0)
	}
	if ecx1&(1<<26|1<<27) == 1<<26|1<<27 {
		xcr0 = uint32(C.wago_xgetbv0())
	}
	return amd64CPUIDFeatures(ecx1, ebx7, extECX, xcr0), true
}

func architectureSupportsSIMD() bool {
	_, ok := cachedAMD64CPUFeatures()
	return ok
}

func architectureSupportsBMI2() bool {
	f, ok := cachedAMD64CPUFeatures()
	return ok && f.Has(shared.AMD64BMI2)
}

func architectureAMD64BitCountFeatures() uint8 {
	f, ok := cachedAMD64CPUFeatures()
	if !ok {
		return 0
	}
	return f.BitCountCapabilities()
}
