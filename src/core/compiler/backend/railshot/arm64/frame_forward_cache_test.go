// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "testing"

func TestSpeculativeLoadCachesDoNotReserveArgumentRegisters(t *testing.T) {
	f := &zT1Fn{}
	f.frameForwardEnd, f.frameForwardReg = 4, X0
	f.frameFwdExtra[0] = frameFwdSlot{end: 8, reg: X1}
	f.memLoadCache[0] = memLoadCacheEntry{endPC: 12, reg: X2}
	if got := f.liveCacheRegMask(); got != 0 {
		t.Fatalf("speculative cache registers must remain allocatable, got mask %#x", got)
	}
	f.v6StructBaseLocal = 1
	if got := f.liveCacheRegMask(); !got.has(X15) {
		t.Fatalf("structural base must remain reserved, got mask %#x", got)
	}
}
