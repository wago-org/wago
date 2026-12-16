// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "strings"

// AMD64Features is an immutable compile-time selection of optional ISA
// extensions. SSE2 is architectural and therefore needs no feature bit.
// AVX-family bits mean that the required OS XSAVE/XCR0 state is enabled too.
type AMD64Features uint32

const (
	AMD64SSSE3 AMD64Features = 1 << iota
	AMD64SSE41
	AMD64SSE42
	AMD64AVX
	AMD64AVX2
	AMD64BMI1
	AMD64BMI2
	AMD64LZCNT
	AMD64POPCNT
	AMD64FMA
	// AMD64AVX512 represents the plugin tier: AVX512F/DQ/BW/VL plus OS state.
	AMD64AVX512
)

// Feature family masks group optional AMD64 ISA extensions above baseline SSE2.
const (
	AMD64FamilySSE      = AMD64SSSE3 | AMD64SSE41 | AMD64SSE42
	AMD64FamilyBitCount = AMD64LZCNT | AMD64POPCNT
	AMD64FamilyBMI      = AMD64BMI1 | AMD64BMI2
	AMD64FamilyAVX      = AMD64AVX
	AMD64FamilyFMA      = AMD64FMA
	AMD64FamilyAVX2     = AMD64AVX2
	AMD64FamilyAVX512   = AMD64AVX512
)

// AMD64ModernBaseline names the historical optimization tier. It is no longer
// a native-admission requirement; AMD64 execution has an SSE2 baseline.
const AMD64ModernBaseline = AMD64SSSE3 | AMD64SSE41 | AMD64SSE42 | AMD64AVX

const AMD64KnownFeatures = AMD64ModernBaseline | AMD64AVX2 | AMD64BMI1 | AMD64BMI2 | AMD64LZCNT | AMD64POPCNT | AMD64FMA | AMD64AVX512

func (f AMD64Features) Has(required AMD64Features) bool { return f&required == required }

// Normalize drops unknown bits and clears extensions whose prerequisite ISA
// tiers are absent (AVX2/FMA require AVX; AVX-512 requires AVX and AVX2).
func (f AMD64Features) Normalize() AMD64Features {
	f &= AMD64KnownFeatures
	if !f.Has(AMD64AVX) {
		f &^= AMD64AVX2 | AMD64FMA | AMD64AVX512
	}
	if !f.Has(AMD64AVX2) {
		f &^= AMD64AVX512
	}
	return f
}

// String formats enabled optional AMD64 feature bits for diagnostics.
func (f AMD64Features) String() string {
	if f == 0 {
		return "sse2"
	}
	var names []string
	for _, entry := range [...]struct {
		bit  AMD64Features
		name string
	}{
		{AMD64SSSE3, "ssse3"},
		{AMD64SSE41, "sse4.1"},
		{AMD64SSE42, "sse4.2"},
		{AMD64POPCNT, "popcnt"},
		{AMD64LZCNT, "lzcnt"},
		{AMD64BMI1, "bmi1"},
		{AMD64BMI2, "bmi2"},
		{AMD64AVX, "avx"},
		{AMD64FMA, "fma"},
		{AMD64AVX2, "avx2"},
		{AMD64AVX512, "avx512"},
	} {
		if f.Has(entry.bit) {
			names = append(names, entry.name)
		}
	}
	return strings.Join(names, ",")
}

// AMD64BitCountCapabilities bridges the legacy three-bit selection vocabulary.
func (f AMD64Features) BitCountCapabilities() (bits uint8) {
	if f.Has(AMD64LZCNT) {
		bits |= BitCountLZCNT
	}
	if f.Has(AMD64BMI1) {
		bits |= BitCountTZCNT
	}
	if f.Has(AMD64POPCNT) {
		bits |= BitCountPOPCNT
	}
	return
}
func AMD64BitCountRequirements(bits uint8) (f AMD64Features) {
	if bits&BitCountLZCNT != 0 {
		f |= AMD64LZCNT
	}
	if bits&BitCountTZCNT != 0 {
		f |= AMD64BMI1
	}
	if bits&BitCountPOPCNT != 0 {
		f |= AMD64POPCNT
	}
	return
}
