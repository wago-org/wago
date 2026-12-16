// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

// CPUFeatureFamily describes one user-toggleable CPU ISA feature family above
// an architecture's baseline (SSE2 on amd64; ARMv8.0 + NEON on arm64).
type CPUFeatureFamily struct {
	Name        string
	Arch        string
	Label       string
	Description string
	AMD64Mask   AMD64Features
	ARM64Mask   ARM64Features
}

var cpuFeatureFamilies = [...]CPUFeatureFamily{
	{
		Name:        "sse",
		Arch:        "amd64",
		Label:       "SSE4 / SSSE3",
		Description: "optional SSE extensions beyond SSE2 (SSSE3, SSE4.1, SSE4.2)",
		AMD64Mask:   AMD64FamilySSE,
	},
	{
		Name:        "bitcount",
		Arch:        "amd64",
		Label:       "BitCount",
		Description: "hardware bit-counting instructions (LZCNT, POPCNT)",
		AMD64Mask:   AMD64FamilyBitCount,
	},
	{
		Name:        "bmi",
		Arch:        "amd64",
		Label:       "BMI1 / BMI2",
		Description: "bit manipulation instructions (TZCNT, RORX, SHLX/SHRX/SARX)",
		AMD64Mask:   AMD64FamilyBMI,
	},
	{
		Name:        "avx",
		Arch:        "amd64",
		Label:       "AVX",
		Description: "AVX 128/256-bit VEX floating-point and vector instructions",
		AMD64Mask:   AMD64FamilyAVX,
	},
	{
		Name:        "fma",
		Arch:        "amd64",
		Label:       "FMA",
		Description: "fused multiply-add instructions (requires AVX)",
		AMD64Mask:   AMD64FamilyFMA,
	},
	{
		Name:        "avx2",
		Arch:        "amd64",
		Label:       "AVX2",
		Description: "AVX2 256-bit integer SIMD instructions (requires AVX)",
		AMD64Mask:   AMD64FamilyAVX2,
	},
	{
		Name:        "avx512",
		Arch:        "amd64",
		Label:       "AVX-512",
		Description: "AVX-512 F/DQ/BW/VL vector and ternary instructions (requires AVX2)",
		AMD64Mask:   AMD64FamilyAVX512,
	},
	{
		Name:        "lse",
		Arch:        "arm64",
		Label:       "LSE",
		Description: "ARMv8.1 LSE single-instruction atomics (LDADD, CAS, SWP)",
		ARM64Mask:   ARM64LSE,
	},
	{
		Name:        "pmull",
		Arch:        "arm64",
		Label:       "PMULL",
		Description: "ARM64 64x64->128 polynomial multiply (PMULL)",
		ARM64Mask:   ARM64PMULL,
	},
}

// CPUFeatureFamilies returns all registered optional CPU feature families.
func CPUFeatureFamilies() []CPUFeatureFamily {
	out := make([]CPUFeatureFamily, len(cpuFeatureFamilies))
	copy(out, cpuFeatureFamilies[:])
	return out
}

// CPUFeatureFamiliesForArch returns optional CPU feature families for arch.
func CPUFeatureFamiliesForArch(arch string) []CPUFeatureFamily {
	var out []CPUFeatureFamily
	for _, family := range cpuFeatureFamilies {
		if family.Arch == arch {
			out = append(out, family)
		}
	}
	return out
}

// LookupCPUFeatureFamily finds a registered CPU feature family by canonical name.
func LookupCPUFeatureFamily(name string) (CPUFeatureFamily, bool) {
	for _, family := range cpuFeatureFamilies {
		if family.Name == name {
			return family, true
		}
	}
	return CPUFeatureFamily{}, false
}

// ApplyAMD64FamilyToggles resolves effective AMD64 features from host CPU
// capabilities, optional baseline mode, and explicit per-family toggles.
// Features are only enabled when supported by host.
func ApplyAMD64FamilyToggles(host AMD64Features, baseline bool, toggles map[string]bool) AMD64Features {
	host = host.Normalize()
	var selected AMD64Features
	if !baseline {
		selected = host
	}
	for name, enabled := range toggles {
		if !enabled {
			continue
		}
		family, ok := LookupCPUFeatureFamily(name)
		if !ok || family.Arch != "amd64" {
			continue
		}
		mask := family.AMD64Mask
		// Enabling a dependent tier (e.g. --cpu-baseline --cpu-avx2) promotes its
		// ISA prerequisites unless those prerequisites were explicitly disabled.
		if mask.Has(AMD64AVX512) {
			mask |= AMD64AVX | AMD64AVX2
		} else if mask.Has(AMD64AVX2) || mask.Has(AMD64FMA) {
			mask |= AMD64AVX
		}
		selected |= host & mask
	}
	for name, enabled := range toggles {
		if enabled {
			continue
		}
		family, ok := LookupCPUFeatureFamily(name)
		if !ok || family.Arch != "amd64" {
			continue
		}
		selected &^= family.AMD64Mask
	}
	return selected.Normalize() & host
}

// ApplyARM64FamilyToggles resolves effective ARM64 features from host CPU
// capabilities, optional baseline mode, and explicit per-family toggles.
// Features are only enabled when supported by host.
func ApplyARM64FamilyToggles(host ARM64Features, baseline bool, toggles map[string]bool) ARM64Features {
	host = host.Normalize()
	var selected ARM64Features
	if !baseline {
		selected = host
	}
	for name, enabled := range toggles {
		family, ok := LookupCPUFeatureFamily(name)
		if !ok || family.Arch != "arm64" {
			continue
		}
		if enabled {
			selected |= host & family.ARM64Mask
		}
	}
	for name, enabled := range toggles {
		if enabled {
			continue
		}
		family, ok := LookupCPUFeatureFamily(name)
		if !ok || family.Arch != "arm64" {
			continue
		}
		selected &^= family.ARM64Mask
	}
	return selected.Normalize() & host
}
