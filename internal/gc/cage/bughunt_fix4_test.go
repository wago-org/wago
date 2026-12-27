// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package cage

import (
	"errors"
	"math"
	"testing"
)

// Regression test for [GC-CORE-5]: AllocNurserySlab uint32 addition overflow.
func TestAllocNurserySlabOverflowRejected(t *testing.T) {
	c, err := New()
	if err != nil {
		t.Fatalf("cage.New failed: %v", err)
	}
	defer func() {
		if err := c.Close(); err != nil {
			t.Fatalf("cage.Close failed: %v", err)
		}
	}()

	for _, n := range []uint32{HeapEndChunk + 1, math.MaxUint32 - 1, math.MaxUint32} {
		if _, _, _, err := c.AllocNurserySlab(0, n); !errors.Is(err, ErrCageExhausted) {
			t.Fatalf("AllocNurserySlab(0, %#x) err = %v, want ErrCageExhausted", n, err)
		}
	}
}
