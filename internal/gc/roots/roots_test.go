// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package roots

import (
	"sync"
	"testing"

	"github.com/wago-org/wago/internal/gc/types"
)

func TestWasmRootTableLifecycle(t *testing.T) {
	var rt WasmRootTable
	h1 := rt.Push(0x4000, true)
	h2 := rt.Push(0x8000, false)
	if rt.Len() != 2 || rt.NurseryRootCount != 1 {
		t.Fatalf("unexpected counts: len=%d nursery=%d", rt.Len(), rt.NurseryRootCount)
	}

	// Patch in place via Visit (simulating evacuation).
	rt.Visit(func(slot *types.WasmRef) {
		if *slot == 0x4000 {
			*slot = 0x10000
		}
	})
	got, ok := rt.Get(h1)
	if !ok || got != 0x10000 {
		t.Fatalf("Get(h1) = (%#x, %v), want (0x10000, true)", got, ok)
	}

	if !rt.Pop(h1, true) {
		t.Fatal("Pop(h1) failed")
	}
	if _, ok := rt.Get(h1); ok {
		t.Fatal("stale handle h1 should not resolve after Pop")
	}
	// Recycled slot must have bumped generation so old h1 stays invalid.
	h3 := rt.Push(0x20000, false)
	if h3.Index != h1.Index || h3.Gen == h1.Gen {
		t.Fatalf("expected recycled index with new gen: old=%+v new=%+v", h1, h3)
	}
	if _, ok := rt.Get(h1); ok {
		t.Fatal("stale handle h1 resolved after slot reuse")
	}
	if !rt.Pop(h2, false) || !rt.Pop(h3, false) || rt.Len() != 0 || rt.NurseryRootCount != 0 {
		t.Fatalf("cleanup mismatch: len=%d nursery=%d", rt.Len(), rt.NurseryRootCount)
	}
}

func TestExternValTableConcurrentMarkAndSweep(t *testing.T) {
	var tab ExternValTable
	const total = 5000 // crosses chunk boundary (4096)
	refs := make([]types.WasmRef, total)
	for i := 0; i < total; i++ {
		refs[i] = tab.Alloc(i, false)
	}
	if tab.LiveCount() != total {
		t.Fatalf("LiveCount = %d, want %d", tab.LiveCount(), total)
	}

	// Mark even indices concurrently while allocating new handles with markActive=true.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < total; i += 2 {
			tab.Mark(refs[i])
		}
	}()
	newMarked := make([]types.WasmRef, 200)
	for i := range newMarked {
		newMarked[i] = tab.Alloc("fresh", true)
	}
	wg.Wait()

	freed := tab.Sweep()
	if freed != total/2 {
		t.Fatalf("Sweep freed %d, want %d", freed, total/2)
	}
	if tab.LiveCount() != total/2+len(newMarked) {
		t.Fatalf("LiveCount after sweep = %d, want %d", tab.LiveCount(), total/2+len(newMarked))
	}
	for i := 0; i < total; i++ {
		v, ok := tab.Get(refs[i])
		if i%2 == 0 {
			if !ok || v != i {
				t.Fatalf("surviving ref %d got (%v, %v)", i, v, ok)
			}
		} else {
			if ok {
				t.Fatalf("unmarked ref %d should have been swept", i)
			}
		}
	}
	for _, r := range newMarked {
		if v, ok := tab.Get(r); !ok || v != "fresh" {
			t.Fatalf("markActive ref %#x did not survive sweep", r)
		}
	}
}
