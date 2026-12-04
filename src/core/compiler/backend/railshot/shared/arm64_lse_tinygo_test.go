// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build tinygo && (!arm64 || (!darwin && !linux))

package shared

import "testing"

func TestTinyGoDisablesNativeLSEProbe(t *testing.T) {
	if ARM64SupportsLSE() {
		t.Fatal("TinyGo must not use the native host LSE probe")
	}
}
