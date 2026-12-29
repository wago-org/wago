// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package types

import "testing"

// Regression test for [GC-CORE-4]: maxDescChunks off-by-one caused index-out-of-range
// panic on high TypeIDs up to MaxTypeID.
func TestRegistryHighTypeIDNoPanic(t *testing.T) {
	r := NewRegistry()
	if got := r.Lookup(MaxTypeID); got != nil {
		t.Fatalf("expected nil for unregistered MaxTypeID, got %+v", got)
	}
	want := &TypeDesc{ID: MaxTypeID, Kind: KindStruct}
	r.storeDescLocked(MaxTypeID, want)
	if got := r.Lookup(MaxTypeID); got != want {
		t.Fatalf("Lookup(MaxTypeID) = %p, want %p", got, want)
	}
	// Also test the boundary of the top chunk.
	topChunkFirst := TypeID(MaxTypeID &^ descChunkMask)
	if got := r.Lookup(topChunkFirst); got != nil {
		t.Fatalf("expected nil for unregistered %#x, got %+v", topChunkFirst, got)
	}
}
