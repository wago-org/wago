// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "testing"

func TestR2P3UnalignedLDURSTURAndBaseReuse(t *testing.T) {
	// Consecutive i32.store8 offset=3 + i32.store16 offset=1 to the same base must
	// emit 1 ADD X16, X26, X23 + STRB [X16, #3] + STURH [X16, #1] = 3 instructions (12 bytes)
	// instead of 5 instructions (20 bytes)!
	a := Asm{DenseIdxDisp: true, ReuseIndexedBase: true}
	a.StoreIdx(X26, X23, XZR, 3, 1)
	a.StoreIdx(X26, X23, XZR, 1, 2)
	if a.IndexedBaseReuses != 1 {
		t.Fatalf("unaligned STURH base reuse = %d hits, want 1 (bytes=%d)", a.IndexedBaseReuses, len(a.B))
	}
	if len(a.B) != 12 {
		t.Fatalf("expected 12 bytes (3 instructions: ADD + STRB + STURH), got %d bytes", len(a.B))
	}
	// Verify third word is STURH WZR, [X16, #1] = 0x7800121f
	if got, want := a.wordAt(8), uint32(0x7800121f); got != want {
		t.Fatalf("STURH word = 0x%08x, want 0x%08x", got, want)
	}

	// Consecutive unaligned LDUR W [X16, #2] + LDUR X [X16, #4] reuses X16!
	b := Asm{DenseIdxDisp: true, ReuseIndexedBase: true}
	b.LoadIdx(X0, X26, X20, 2, 4, false, false)
	b.LoadIdx(X1, X26, X20, 4, 8, false, true)
	if b.IndexedBaseReuses != 1 {
		t.Fatalf("unaligned LDUR base reuse = %d hits, want 1 (bytes=%d)", b.IndexedBaseReuses, len(b.B))
	}
	if len(b.B) != 12 {
		t.Fatalf("expected 12 bytes (ADD + LDUR W + LDUR X), got %d bytes", len(b.B))
	}
}
