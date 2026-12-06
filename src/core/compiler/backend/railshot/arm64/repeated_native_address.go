// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "os"

var repeatedNativeAddressEnabled = os.Getenv("WAGO_ARM64_NO_REPEATED_NATIVE_ADDRESS") != "1"

// Used by focused tests to exercise every possible local site.
func reuseRepeatedNativeAddress(b []byte, targets []uint64, entries []int) int {
	hits := 0
	for pc := 0; pc+20 <= len(b); pc += 4 {
		if reuseRepeatedNativeAddressAt(b, pc, targets, entries) {
			hits++
			pc += 16
		}
	}
	return hits
}
