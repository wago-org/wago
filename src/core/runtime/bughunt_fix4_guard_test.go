// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (darwin && arm64 && !tinygo && !wago_target_tinygo && !wago_no_guardpage) || (linux && ((wago_guardpage && (amd64 || arm64)) || (amd64 && !tinygo && !wago_target_tinygo && !wago_no_guardpage)))

package runtime

import "testing"

// Regression tests for [DIRTY-1], [RT2-6], and [SNAPSHOT-2]/[DYN3-3] guarded tail re-guard.
func TestGuardedDirtyTrackingReuseAndZeroSizeDecommit(t *testing.T) {
	// [RT2-6]: 0-byte guarded JobMemory decommit must not panic or fail.
	j0, err := NewJobMemoryGuarded(0, 65536)
	if err != nil {
		t.Fatalf("NewJobMemoryGuarded(0, 65536): %v", err)
	}
	if err := j0.decommitGuarded(); err != nil {
		j0.Close()
		t.Fatalf("decommitGuarded on 0-byte memory failed: %v", err)
	}
	if err := j0.Close(); err != nil {
		t.Fatalf("Close j0: %v", err)
	}

	// [DIRTY-1]: Guarded JobMemory with dirty tracking enabled must restore RW
	// and clear dirtyTracked on ReleaseJobMemory so reuse does not SIGSEGV.
	j1, err := AcquireJobMemoryGuarded(65536, 131072)
	if err != nil {
		t.Fatalf("AcquireJobMemoryGuarded: %v", err)
	}
	if err := j1.EnableDirtyTracking(); err != nil {
		j1.Close()
		t.Fatalf("EnableDirtyTracking: %v", err)
	}
	if !j1.DirtyTrackingActive() {
		j1.Close()
		t.Fatalf("expected DirtyTrackingActive() == true")
	}
	if err := ReleaseJobMemory(j1); err != nil {
		t.Fatalf("ReleaseJobMemory with active dirty tracking failed: %v", err)
	}

	j2, err := AcquireJobMemoryGuarded(65536, 131072)
	if err != nil {
		t.Fatalf("re-AcquireJobMemoryGuarded: %v", err)
	}
	defer j2.Close()
	if j2.DirtyTrackingActive() {
		t.Fatalf("expected reused JobMemory to have DirtyTrackingActive() == false")
	}
	// Writing directly to reused linear memory must succeed (pages are RW, not PROT_READ).
	j2.HostBytes()[0] = 0xAB
	if j2.HostBytes()[0] != 0xAB {
		t.Fatalf("unexpected byte value after reuse")
	}

	// [SNAPSHOT-2]/[DYN3-3]: Guarded ApplyCoWBacking with non-OS-page-aligned snapshot size
	// must round up tail re-guarding cleanly.
	src := make([]byte, 100)
	src[0] = 0x5A
	src[99] = 0xA5
	backing, err := NewCoWMemoryBacking(src, 131072)
	if err != nil {
		t.Fatalf("NewCoWMemoryBacking: %v", err)
	}
	defer backing.Close()
	if err := j2.ApplyCoWBacking(backing); err != nil {
		t.Fatalf("ApplyCoWBacking unaligned size on guarded memory failed: %v", err)
	}
	hb := j2.HostBytes()
	if len(hb) != 100 || hb[0] != 0x5A || hb[99] != 0xA5 {
		t.Fatalf("unexpected restored guarded bytes: len=%d [0]=%#x [99]=%#x", len(hb), hb[0], hb[99])
	}
}
