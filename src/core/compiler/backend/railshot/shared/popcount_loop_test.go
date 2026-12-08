// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestInspectPopcountLoopGeneral(t *testing.T) {
	isI32 := func(idx uint32) bool { return idx < 8 }

	// Arbitrary affine updates (loc0 += 1, loc2 -= 3, loc3 += 7) + x &= (x - 1) using i32.sub
	body := []byte{
		0x20, 0x00, 0x41, 0x01, 0x6a, 0x21, 0x00, // loc0 += 1
		0x20, 0x02, 0x41, 0x03, 0x6b, 0x21, 0x02, // loc2 -= 3
		0x41, 0x07, 0x20, 0x03, 0x6a, 0x21, 0x03, // loc3 = 7 + loc3 (commuted)
		0x20, 0x01, 0x20, 0x01, 0x41, 0x01, 0x6b, 0x71, 0x22, 0x01, // loc1 &= (loc1 - 1)
		0x0d, 0x00, 0x0b,
	}
	var p PopcountLoopPlan
	if !InspectPopcountLoop(wasm.NewReader(body), isI32, &p) {
		t.Fatal("expected general popcount loop with arbitrary affine updates to match")
	}
	if p.Pop < 0 || p.Cells[p.Pop].Index != 1 {
		t.Fatalf("unexpected pop cell: %+v", p)
	}
	got := map[uint32]uint32{}
	for i := 0; i < p.N; i++ {
		if p.Cells[i].Written && !p.Cells[i].Pop {
			got[p.Cells[i].Index] = p.Cells[i].Delta
		}
	}
	if got[0] != 1 || got[2] != ^uint32(2) || got[3] != 7 {
		t.Fatalf("unexpected affine deltas: %+v", got)
	}

	// Reject cross-local dependency: loc0 += loc2
	crossDep := []byte{
		0x20, 0x00, 0x20, 0x02, 0x6a, 0x21, 0x00,
		0x20, 0x01, 0x41, 0x7f, 0x6a, 0x20, 0x01, 0x71, 0x22, 0x01,
		0x0d, 0x00, 0x0b,
	}
	if InspectPopcountLoop(wasm.NewReader(crossDep), isI32, &p) {
		t.Fatal("expected cross-local dependency to be rejected")
	}
}
