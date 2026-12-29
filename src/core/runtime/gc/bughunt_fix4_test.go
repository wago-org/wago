// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc_test

import (
	"testing"

	"github.com/wago-org/wago/src/core/runtime/gc"
)

// Regression test for [RT3-7] & [RV64-RT-4]: nil/zero Collector Stats() must not panic,
// and checked objects must stay pinned across major collections without false invalidation.
func TestCheckedCollectorNilStatsAndPinnedAcrossMajorCycles(t *testing.T) {
	var nilCol *gc.Collector
	if st := nilCol.Stats(); st != (gc.Stats{}) {
		t.Fatalf("nil Stats() = %+v, want zero", st)
	}
	var zeroCol gc.Collector
	if st := zeroCol.Stats(); st != (gc.Stats{}) {
		t.Fatalf("zero Stats() = %+v, want zero", st)
	}

	c := collector(t, gc.ProfileSluice)
	defer c.Close()

	// Allocate many structs so a block becomes sparse after dropping most of them,
	// then run multiple CollectFull cycles to verify checked mode disables evacuation
	// and keeps rooted checked Refs valid while dead ones are rejected.
	live, err := c.NewStructDefault(0)
	if err != nil {
		t.Fatal(err)
	}
	dead, err := c.NewStructDefault(0)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 64; i++ {
		if _, err := c.NewStructDefault(0); err != nil {
			t.Fatal(err)
		}
	}
	roots := gc.RefSliceRoots{live}
	for i := 0; i < 3; i++ {
		if err := c.CollectFull(roots); err != nil {
			t.Fatalf("CollectFull %d: %v", i, err)
		}
	}
	if _, err := c.StructGet(live, 0); err != nil {
		t.Fatalf("live checked Ref became invalid after major cycles: %v", err)
	}
	if _, err := c.StructGet(dead, 0); err == nil {
		t.Fatalf("expected dead checked Ref to be rejected after CollectFull")
	}
}
