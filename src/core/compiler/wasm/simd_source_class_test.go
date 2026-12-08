// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"testing"

	"github.com/wago-org/wago/internal/buildfeatures"
)

func TestSIMDSourceClassMatchesDecoderTables(t *testing.T) {
	ensureSIMDEffects()
	for sub := uint32(0); sub < 512; sub++ {
		want := SIMDSourceUnknown
		if buildfeatures.SIMD != 0 {
			if sub == 12 || sub == 13 {
				want = SIMDSourcePure
			} else if _, ok := lookupSIMDNoImmediate(sub); ok {
				want = SIMDSourcePure
			} else if _, ok := lookupPrefixKind(fdLane[:], sub); ok {
				want = SIMDSourcePure
			} else if kind, ok := lookupPrefixKind(fdMem[:], sub); ok {
				switch simdOpEffect(kind).cat {
				case simdEffLoad, simdEffMemLoadLane:
					want = SIMDSourceLoad
				case simdEffStore, simdEffMemStoreLane:
					want = SIMDSourceStore
				default:
					t.Fatalf("memory subopcode %#x has unsupported validator category", sub)
				}
			}
		}
		if got := SIMDSubopcodeSourceClass(sub); got != want {
			t.Fatalf("subopcode %#x: got %v, want %v", sub, got, want)
		}
	}
}
