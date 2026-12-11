// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"math/rand"
	"testing"

	"github.com/wago-org/wago/internal/gc/cage"
)

func TestSWARComputeTodoMatchesSIMD(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	for iter := 0; iter < 500; iter++ {
		var mark, s1, s2, t1, t2 [cage.BitmapWords]uint64
		for i := range mark {
			mark[i] = rng.Uint64()
			s1[i] = rng.Uint64()
			s2[i] = s1[i]
		}
		a1 := swarComputeTodo64(&t1, &mark, &s1)
		a2 := computeTodoSIMD(&t2, &mark, &s2)
		if (a1 != 0) != (a2 != 0) {
			t.Fatalf("iter %d: any mismatch swar=%x simd=%x", iter, a1, a2)
		}
		if t1 != t2 || s1 != s2 {
			t.Fatalf("iter %d: bitmap mismatch between SWAR and SIMD", iter)
		}
	}
}

func TestSWARCardOpsMatchScalar(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	for _, n := range []int{0, 1, 7, 8, 15, 31, 32, 33, 64, 65, 128, 257} {
		for iter := 0; iter < 40; iter++ {
			orig := make([]byte, n)
			for i := range orig {
				if rng.Intn(4) == 0 {
					orig[i] = byte(rng.Intn(4))
				}
			}

			// 1. swarHasMinorDirty
			wantHas := false
			for _, b := range orig {
				if b&cage.CardMinorDirty != 0 {
					wantHas = true
					break
				}
			}
			if got := swarHasMinorDirty(orig); got != wantHas {
				t.Fatalf("n=%d: swarHasMinorDirty=%v want=%v", n, got, wantHas)
			}

			// 2. swarCountCycleDirty
			wantCount := 0
			for _, b := range orig {
				if b&cage.CardCycleDirty != 0 {
					wantCount++
				}
			}
			if got := swarCountCycleDirty(orig); got != wantCount {
				t.Fatalf("n=%d: swarCountCycleDirty=%d want=%d", n, got, wantCount)
			}

			// 3. swarVisitMinorDirtyCards
			c1 := append([]byte(nil), orig...)
			c2 := append([]byte(nil), orig...)
			var gotIdx, wantIdx []int
			gotCycle := swarVisitMinorDirtyCards(c1, func(ci int) { gotIdx = append(gotIdx, ci) })
			wantCycle := false
			for ci, b := range c2 {
				if b&cage.CardMinorDirty != 0 {
					wantIdx = append(wantIdx, ci)
					c2[ci] = b &^ cage.CardMinorDirty
					if b&cage.CardCycleDirty != 0 {
						wantCycle = true
					}
				}
			}
			if gotCycle != wantCycle || len(gotIdx) != len(wantIdx) {
				t.Fatalf("n=%d: visitMinor mismatch gotCycle=%v wantCycle=%v got=%v want=%v", n, gotCycle, wantCycle, gotIdx, wantIdx)
			}
			for i := range gotIdx {
				if gotIdx[i] != wantIdx[i] {
					t.Fatalf("n=%d: visitMinor idx[%d]=%d want=%d", n, i, gotIdx[i], wantIdx[i])
				}
			}
			for i := range c1 {
				if c1[i] != c2[i] {
					t.Fatalf("n=%d: visitMinor card[%d]=%#x want=%#x", n, i, c1[i], c2[i])
				}
			}

			// 4. swarClearMinorAndCheckCycle
			c3 := append([]byte(nil), orig...)
			gotCycle2 := swarClearMinorAndCheckCycle(c3)
			if gotCycle2 != wantCycle {
				t.Fatalf("n=%d: clearMinor cycle=%v want=%v", n, gotCycle2, wantCycle)
			}
			for i := range c3 {
				if c3[i] != c2[i] {
					t.Fatalf("n=%d: clearMinor card[%d]=%#x want=%#x", n, i, c3[i], c2[i])
				}
			}

			// 5. swarVisitCycleDirtyCards + swarClearCycleDirty
			c4 := append([]byte(nil), orig...)
			var gotCycIdx, wantCycIdx []int
			swarVisitCycleDirtyCards(c4, func(ci int) { gotCycIdx = append(gotCycIdx, ci) })
			for ci, b := range orig {
				if b&cage.CardCycleDirty != 0 {
					wantCycIdx = append(wantCycIdx, ci)
				}
			}
			if len(gotCycIdx) != len(wantCycIdx) {
				t.Fatalf("n=%d: visitCycle len=%d want=%d", n, len(gotCycIdx), len(wantCycIdx))
			}
			for i := range gotCycIdx {
				if gotCycIdx[i] != wantCycIdx[i] {
					t.Fatalf("n=%d: visitCycle idx[%d]=%d want=%d", n, i, gotCycIdx[i], wantCycIdx[i])
				}
			}
			swarClearCycleDirty(c4)
			for i, b := range c4 {
				if b != orig[i]&^cage.CardCycleDirty {
					t.Fatalf("n=%d: clearCycle card[%d]=%#x want=%#x", n, i, b, orig[i]&^cage.CardCycleDirty)
				}
			}
		}
	}
}
