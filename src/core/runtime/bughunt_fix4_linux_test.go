// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && (amd64 || arm64) && !tinygo && !wago_target_tinygo

package runtime

import (
	"sync/atomic"
	"testing"
	"time"
)

// Regression test for [RT-VER-8]: colliding trapPtrs in acquireInterruptRequest
// must not create duplicate entries after freeing an earlier slot, and
// SetInterruptDeadline must not arm timer_create when interruptSignal == 0.
func TestLinuxInterruptRequestNoDuplicatesAndZeroSignal(t *testing.T) {
	// Two trapPtrs with identical hash bucket ((ptr>>4) & 63).
	a := uintptr(0x10000)
	b := uintptr(0x10000 + maxInterruptRequests*16)

	reqA := acquireInterruptRequest(a)
	if reqA == nil {
		t.Fatalf("acquireInterruptRequest(a) returned nil")
	}
	reqB1 := acquireInterruptRequest(b)
	if reqB1 == nil || reqB1 == reqA {
		releaseInterruptRequest(reqA, a)
		t.Fatalf("acquireInterruptRequest(b) = %p, reqA = %p", reqB1, reqA)
	}
	releaseInterruptRequest(reqA, a)
	// Re-acquiring b must return the EXISTING reqB1 slot, not create a duplicate at reqA's freed slot!
	reqB2 := acquireInterruptRequest(b)
	defer func() {
		releaseInterruptRequest(reqB2, b)
		releaseInterruptRequest(reqB1, b)
	}()
	if reqB2 != reqB1 {
		t.Fatalf("duplicate interruptRequest created for %#x: got %p, want %p", b, reqB2, reqB1)
	}

	// SetInterruptDeadline with interruptSignal == 0 must succeed as no-op.
	if atomic.LoadUint32(&interruptSignal) == 0 {
		trap := make([]byte, TrapBufferBytes)
		cancel, err := SetInterruptDeadline(trap, time.Now().Add(time.Second))
		if err != nil {
			t.Fatalf("SetInterruptDeadline with sig==0 failed: %v", err)
		}
		cancel()
	}
}
