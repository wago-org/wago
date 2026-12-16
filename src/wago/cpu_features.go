// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"fmt"
	"maps"
	"runtime"
	"strings"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

// CPUFeatureInfo describes one toggleable CPU ISA feature family above an
// architecture's baseline (SSE2 on amd64; ARMv8.0 + NEON on arm64).
type CPUFeatureInfo struct {
	Name        string
	Arch        string
	Label       string
	Description string
	Supported   bool // true when the current host CPU supports any feature in this family
	Built       bool // true when this binary was built with this feature family enabled
	Default     bool // true: enabled when supported by the host CPU
}

func buildAllowedAMD64Features() (f shared.AMD64Features) {
	if buildfeatures.CPUSSE != 0 {
		f |= shared.AMD64FamilySSE
	}
	if buildfeatures.CPUBitCount != 0 {
		f |= shared.AMD64FamilyBitCount
	}
	if buildfeatures.CPUBMI != 0 {
		f |= shared.AMD64FamilyBMI
	}
	if buildfeatures.CPUAVX != 0 {
		f |= shared.AMD64FamilyAVX
	}
	if buildfeatures.CPUFMA != 0 {
		f |= shared.AMD64FamilyFMA
	}
	if buildfeatures.CPUAVX2 != 0 {
		f |= shared.AMD64FamilyAVX2
	}
	if buildfeatures.CPUAVX512 != 0 {
		f |= shared.AMD64FamilyAVX512
	}
	return f.Normalize()
}

func buildAllowedARM64Features() (f shared.ARM64Features) {
	if buildfeatures.CPULSE != 0 {
		f |= shared.ARM64LSE
	}
	if buildfeatures.CPUPMULL != 0 {
		f |= shared.ARM64PMULL
	}
	return f.Normalize()
}

func selectedARM64CompileFeatures(host shared.ARM64Features) shared.ARM64Features {
	return host.Normalize() & buildAllowedARM64Features()
}

func resolveAMD64CompileFeatures(cfg *RuntimeConfig, host shared.AMD64Features) shared.AMD64Features {
	ceiling := selectedAMD64CompileFeatures(host)
	if cfg == nil {
		return ceiling
	}
	return shared.ApplyAMD64FamilyToggles(ceiling, cfg.cpuBaseline, cfg.cpuFeatures)
}

func resolveARM64CompileFeatures(cfg *RuntimeConfig, host shared.ARM64Features) shared.ARM64Features {
	ceiling := selectedARM64CompileFeatures(host)
	if cfg == nil {
		return ceiling
	}
	return shared.ApplyARM64FamilyToggles(ceiling, cfg.cpuBaseline, cfg.cpuFeatures)
}

func cpuFeatureInfoFromFamily(family shared.CPUFeatureFamily) CPUFeatureInfo {
	var supported, built bool
	switch family.Arch {
	case "amd64":
		built = buildAllowedAMD64Features()&family.AMD64Mask != 0
		if runtime.GOARCH == "amd64" {
			if host, ok := cachedAMD64CPUFeatures(); ok {
				supported = host&family.AMD64Mask != 0
			}
		}
	case "arm64":
		built = buildAllowedARM64Features()&family.ARM64Mask != 0
		if runtime.GOARCH == "arm64" {
			supported = shared.ARM64HostFeatures()&family.ARM64Mask != 0
		}
	}
	return CPUFeatureInfo{
		Name:        family.Name,
		Arch:        family.Arch,
		Label:       family.Label,
		Description: family.Description,
		Supported:   supported,
		Built:       built,
		Default:     true,
	}
}

// CPUFeatureInfos returns metadata for every registered optional CPU feature family.
func CPUFeatureInfos() []CPUFeatureInfo {
	families := shared.CPUFeatureFamilies()
	out := make([]CPUFeatureInfo, len(families))
	for i, family := range families {
		out[i] = cpuFeatureInfoFromFamily(family)
	}
	return out
}

// CPUFeatureInfosForArch returns optional CPU feature families for arch ("amd64" or "arm64").
func CPUFeatureInfosForArch(arch string) []CPUFeatureInfo {
	families := shared.CPUFeatureFamiliesForArch(arch)
	out := make([]CPUFeatureInfo, len(families))
	for i, family := range families {
		out[i] = cpuFeatureInfoFromFamily(family)
	}
	return out
}

// CPUFeatureInfoByName looks up one registered CPU feature family by canonical name.
func CPUFeatureInfoByName(name string) (CPUFeatureInfo, bool) {
	canonical := strings.ToLower(strings.TrimSpace(name))
	canonical = strings.ReplaceAll(canonical, "_", "-")
	family, ok := shared.LookupCPUFeatureFamily(canonical)
	if !ok {
		return CPUFeatureInfo{}, false
	}
	return cpuFeatureInfoFromFamily(family), true
}

// WithCPUFeatures merges per-family CPU feature toggles into the config.
// Enabled families are still gated by host CPU detection; features unsupported
// by the host CPU are never emitted.
func (c *RuntimeConfig) WithCPUFeatures(features map[string]bool) *RuntimeConfig {
	n := *c
	n.cpuFeatures = maps.Clone(c.cpuFeatures)
	if len(features) == 0 {
		return &n
	}
	if n.cpuFeatures == nil {
		n.cpuFeatures = make(map[string]bool, len(features))
	}
	for name, enabled := range features {
		canonical := strings.ToLower(strings.TrimSpace(name))
		canonical = strings.ReplaceAll(canonical, "_", "-")
		n.cpuFeatures[canonical] = enabled
	}
	return &n
}

// WithCPUFeature toggles a single CPU feature family ("sse", "bitcount", "bmi",
// "avx", "fma", "avx2", "avx512", "lse", "pmull").
func (c *RuntimeConfig) WithCPUFeature(name string, enabled bool) *RuntimeConfig {
	return c.WithCPUFeatures(map[string]bool{name: enabled})
}

// WithBaselineCPUFeatures disables all optional CPU features, restricting
// codegen to the architectural baseline (SSE2 on amd64; ARMv8.0 + NEON on arm64).
// Subsequent WithCPUFeature calls can selectively re-enable families when
// supported by the host CPU.
func (c *RuntimeConfig) WithBaselineCPUFeatures() *RuntimeConfig {
	n := *c
	n.cpuBaseline = true
	n.cpuFeatures = nil
	return &n
}

// CPUFeatures returns a copy of the explicit per-family CPU feature overrides.
func (c *RuntimeConfig) CPUFeatures() map[string]bool {
	return maps.Clone(c.cpuFeatures)
}

// BaselineCPUFeatures reports whether baseline-only CPU mode was selected.
func (c *RuntimeConfig) BaselineCPUFeatures() bool {
	return c.cpuBaseline
}

func (c *RuntimeConfig) validateCPUFeatures() error {
	for name := range c.cpuFeatures {
		if _, ok := shared.LookupCPUFeatureFamily(name); !ok {
			return fmt.Errorf("wago: unknown CPU feature family %q", name)
		}
	}
	return nil
}

func validateCompiledCPUFeatures(c *Compiled) error {
	switch runtime.GOARCH {
	case "amd64":
		if c.requiredAMD64Features == 0 {
			return nil
		}
		host, ok := cachedAMD64CPUFeatures()
		if !ok {
			return fmt.Errorf("wago: amd64 CPU capability detection failed (module requires %s)", c.requiredAMD64Features)
		}
		if missing := c.requiredAMD64Features &^ host; missing != 0 {
			return fmt.Errorf("wago: compiled module requires unsupported amd64 CPU feature(s): %s", missing)
		}
	case "arm64":
		required := c.requiredARM64Features
		if c.requiresARM64LSE {
			required |= shared.ARM64LSE
		}
		if required == 0 {
			return nil
		}
		host := shared.ARM64HostFeatures()
		if missing := required &^ host; missing != 0 {
			return fmt.Errorf("wago: compiled module requires unsupported arm64 CPU feature(s): %s", missing)
		}
	}
	return nil
}
