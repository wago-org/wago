// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "testing"

func TestScalarLoopExtendedAddRegisters(t *testing.T) {
	for _, word := range []uint32{
		0x0b238294, // add w20, w20, w3, sxtb
		0x0b23a294, // add w20, w20, w3, sxth
		0x8b23c294, // add x20, x20, w3, sxtw
		0x8b234294, // add x20, x20, w3, uxtw
	} {
		if rd, ok := scalarLoopWord(word); !ok || rd != 20 {
			t.Fatalf("scalarLoopWord(%#08x) = %d, %t", word, rd, ok)
		}
		want := (word &^ (31 << 16)) | 6<<16
		if got := renameScalarLoopReads(word, 3, 6); got != want {
			t.Fatalf("rename read in %#08x = %#08x, want %#08x", word, got, want)
		}
	}
	for _, word := range []uint32{
		0x8b23c3f4, // add x20, sp, w3, sxtw
		0x0b23a29f, // add wsp, w20, w3, sxth
		0x0b23a694, // add w20, w20, w3, sxth #1
	} {
		if _, ok := scalarLoopWord(word); ok {
			t.Fatalf("scalarLoopWord(%#08x) unexpectedly accepted", word)
		}
	}
}
