// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package runtime

import (
	"bytes"
	"testing"
)

func TestScratchArenaLifecycleAndReclaim(t *testing.T) {
	a, err := NewScratchArena(256 << 10)
	if err != nil {
		t.Fatalf("NewScratchArena: %v", err)
	}
	defer func() {
		if err := a.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	b1 := a.Alloc(4096)
	if len(b1) != 4096 {
		t.Fatalf("Alloc(4096) len = %d", len(b1))
	}
	b1[0] = 0xAB
	b1[4095] = 0xCD

	b2 := a.AllocAligned(100, 64)
	if len(b2) != 100 {
		t.Fatalf("AllocAligned len = %d", len(b2))
	}
	if a.Used() < 4096+100 || a.HighWater() != a.Used() {
		t.Fatalf("unexpected used=%d highWater=%d", a.Used(), a.HighWater())
	}

	a.Reset()
	if a.Used() != 0 {
		t.Fatalf("Used after Reset = %d, want 0", a.Used())
	}
	if a.HighWater() == 0 {
		t.Fatalf("HighWater should remain non-zero before Reclaim")
	}

	a.Reclaim()
	if a.HighWater() != 0 || a.Used() != 0 {
		t.Fatalf("after Reclaim used=%d highWater=%d, want 0/0", a.Used(), a.HighWater())
	}

	// Arena remains usable after Reclaim.
	b3 := a.Alloc(64)
	if len(b3) != 64 {
		t.Fatalf("Alloc after Reclaim failed")
	}
	b3[0] = 0x42
}

func TestColdSlabRoundTrip(t *testing.T) {
	payload := bytes.Repeat([]byte{0x11, 0x22, 0x33, 0x44}, 1024)
	slab, err := NewColdSlab(payload)
	if err != nil {
		t.Fatalf("NewColdSlab: %v", err)
	}
	if slab.Len() != len(payload) || slab.Addr() == 0 {
		t.Fatalf("unexpected slab len=%d addr=%#x", slab.Len(), slab.Addr())
	}
	if !bytes.Equal(slab.Bytes(), payload) {
		t.Fatalf("slab contents mismatch")
	}
	if err := slab.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if slab.Bytes() != nil || slab.Len() != 0 {
		t.Fatalf("slab not cleared after Close")
	}
}
