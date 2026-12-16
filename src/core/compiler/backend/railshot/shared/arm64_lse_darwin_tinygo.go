// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && darwin && tinygo

package shared

/*
#include <stdint.h>
#include <sys/sysctl.h>

static int wago_arm64_lse(void) {
	uint32_t enabled = 0;
	size_t size = sizeof(enabled);
	if (sysctlbyname("hw.optional.arm.FEAT_LSE", &enabled, &size, 0, 0) != 0) {
		size = sizeof(enabled);
		if (sysctlbyname("hw.optional.armv8_1_atomics", &enabled, &size, 0, 0) != 0) {
			return 0;
		}
	}
	return size == sizeof(enabled) && enabled == 1;
}
static int wago_arm64_pmull(void) {
	uint32_t enabled = 0;
	size_t size = sizeof(enabled);
	if (sysctlbyname("hw.optional.arm.FEAT_PMULL", &enabled, &size, 0, 0) != 0) {
		return 0;
	}
	return size == sizeof(enabled) && enabled == 1;
}
*/
import "C"

var arm64LSEAvailable = C.wago_arm64_lse() != 0
var arm64PMULLAvailable = C.wago_arm64_pmull() != 0

// ARM64SupportsLSE reports native acquire/release single-instruction atomics.
func ARM64SupportsLSE() bool { return arm64LSEAvailable }

// ARM64SupportsPMULL reports native 64x64->128 polynomial multiply (PMULL).
func ARM64SupportsPMULL() bool { return arm64PMULLAvailable }
