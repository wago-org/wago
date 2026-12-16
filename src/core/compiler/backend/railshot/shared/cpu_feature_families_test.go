// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "testing"

func TestAMD64FeaturesNormalize(t *testing.T) {
	if got := (AMD64AVX2 | AMD64FMA | AMD64AVX512).Normalize(); got != 0 {
		t.Fatalf("Normalize without AVX = %v, want 0", got)
	}
	if got := (AMD64AVX | AMD64AVX512).Normalize(); got != AMD64AVX {
		t.Fatalf("Normalize AVX+AVX512 without AVX2 = %v, want AVX", got)
	}
	if got := (AMD64AVX | AMD64AVX2 | AMD64AVX512).Normalize(); got != AMD64AVX|AMD64AVX2|AMD64AVX512 {
		t.Fatalf("Normalize full AVX chain = %v", got)
	}
	if got := AMD64Features(0).String(); got != "sse2" {
		t.Fatalf("String(0) = %q, want sse2", got)
	}
}

func TestApplyAMD64FamilyToggles(t *testing.T) {
	fullHost := AMD64KnownFeatures
	partialHost := AMD64SSSE3 | AMD64SSE41 | AMD64AVX | AMD64BMI1

	// Default preserves host capabilities.
	if got := ApplyAMD64FamilyToggles(partialHost, false, nil); got != partialHost {
		t.Fatalf("default partial host = %v, want %v", got, partialHost)
	}

	// Baseline clears all optional features.
	if got := ApplyAMD64FamilyToggles(fullHost, true, nil); got != 0 {
		t.Fatalf("baseline = %v, want 0", got)
	}

	// Baseline + avx2 promotes avx only if host supports both.
	if got := ApplyAMD64FamilyToggles(fullHost, true, map[string]bool{"avx2": true}); got != AMD64AVX|AMD64AVX2 {
		t.Fatalf("baseline + avx2 on full host = %v, want avx,avx2", got)
	}
	if got := ApplyAMD64FamilyToggles(partialHost, true, map[string]bool{"avx2": true}); got != AMD64AVX {
		t.Fatalf("baseline + avx2 on host without avx2 = %v, want avx", got)
	}
	if got := ApplyAMD64FamilyToggles(AMD64SSSE3, true, map[string]bool{"avx2": true}); got != 0 {
		t.Fatalf("baseline + avx2 on host without avx/avx2 = %v, want 0", got)
	}

	// Explicit disable of avx clears avx, avx2, fma, and avx512.
	if got := ApplyAMD64FamilyToggles(fullHost, false, map[string]bool{"avx": false}); got&(AMD64AVX|AMD64AVX2|AMD64FMA|AMD64AVX512) != 0 {
		t.Fatalf("disable avx left dependent bits: %v", got)
	}
	// Explicit disable beats prerequisite promotion.
	if got := ApplyAMD64FamilyToggles(fullHost, true, map[string]bool{"avx": false, "avx2": true}); got != 0 {
		t.Fatalf("avx=false + avx2=true = %v, want 0", got)
	}

	// Disabling SSE family clears SSSE3, SSE4.1, SSE4.2 only.
	if got := ApplyAMD64FamilyToggles(fullHost, false, map[string]bool{"sse": false}); got&AMD64FamilySSE != 0 || !got.Has(AMD64AVX2) {
		t.Fatalf("disable sse = %v", got)
	}
}

func TestApplyARM64FamilyToggles(t *testing.T) {
	fullHost := ARM64LSE | ARM64PMULL
	lseOnly := ARM64LSE

	if got := ApplyARM64FamilyToggles(fullHost, false, nil); got != fullHost {
		t.Fatalf("default full host = %v, want %v", got, fullHost)
	}
	if got := ApplyARM64FamilyToggles(fullHost, true, nil); got != 0 {
		t.Fatalf("baseline = %v, want 0", got)
	}
	// Enabling pmull on a host without pmull must not enable it.
	if got := ApplyARM64FamilyToggles(lseOnly, true, map[string]bool{"pmull": true}); got != 0 {
		t.Fatalf("enable unsupported pmull = %v, want 0", got)
	}
	if got := ApplyARM64FamilyToggles(fullHost, true, map[string]bool{"lse": true}); got != ARM64LSE {
		t.Fatalf("baseline + lse = %v, want lse", got)
	}
	if got := ApplyARM64FamilyToggles(fullHost, false, map[string]bool{"pmull": false}); got != ARM64LSE {
		t.Fatalf("disable pmull = %v, want lse", got)
	}
	if got := ARM64Features(0).String(); got != "armv8.0" {
		t.Fatalf("String(0) = %q, want armv8.0", got)
	}
}
