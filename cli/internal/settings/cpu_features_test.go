// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package settings

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestCPUFeatureSettingsPersistenceAndConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	cfg := Default()
	if err := Set(&cfg, "cpu.avx2", "off", false); err != nil {
		t.Fatalf("Set cpu.avx2 off: %v", err)
	}
	if err := Set(&cfg, "cpu.lse", "false", false); err != nil {
		t.Fatalf("Set cpu.lse false: %v", err)
	}
	if err := SaveFile(path, cfg); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	loaded, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if got, err := Get(loaded, "cpu.avx2"); err != nil || got != "false" {
		t.Fatalf("Get cpu.avx2 = %q, %v; want false", got, err)
	}
	if got, err := Get(loaded, "cpu.lse"); err != nil || got != "false" {
		t.Fatalf("Get cpu.lse = %q, %v; want false", got, err)
	}
}

func TestResolveCompilationCPUFeaturePrecedenceAndTags(t *testing.T) {
	cfg := Default()
	cfg.CPU["avx2"] = false

	// Configured disable propagates to amd64 compilation and build tags.
	sel, err := ResolveCompilationFrom(cfg, true, CompilationRequest{Arch: "amd64"})
	if err != nil {
		t.Fatalf("ResolveCompilationFrom amd64: %v", err)
	}
	if sel.CPUFeatures["avx2"] {
		t.Fatal("expected cpu.avx2=false from config")
	}
	if got := sel.CPUBuildTags("amd64"); !slices.Equal(got, []string{"wago_no_cpu_avx2"}) {
		t.Fatalf("CPUBuildTags = %v, want [wago_no_cpu_avx2]", got)
	}

	// Baseline disables all optional features and emits wago_cpu_baseline.
	baseSel, err := ResolveCompilationFrom(cfg, true, CompilationRequest{Arch: "amd64", CPUBaseline: true})
	if err != nil {
		t.Fatalf("ResolveCompilationFrom baseline: %v", err)
	}
	if !baseSel.CPUBaseline {
		t.Fatal("expected CPUBaseline=true")
	}
	if got := baseSel.CPUBuildTags("amd64"); !slices.Equal(got, []string{"wago_cpu_baseline"}) {
		t.Fatalf("baseline CPUBuildTags = %v, want [wago_cpu_baseline]", got)
	}

	// Baseline + explicit re-enable emits per-family disable tags for everything else.
	armSel, err := ResolveCompilationFrom(cfg, true, CompilationRequest{
		Arch:        "arm64",
		CPUBaseline: true,
		CPUFeatures: map[string]bool{"lse": true},
	})
	if err != nil {
		t.Fatalf("ResolveCompilationFrom arm64 baseline+lse: %v", err)
	}
	if got := armSel.CPUBuildTags("arm64"); !slices.Equal(got, []string{"wago_no_cpu_pmull"}) {
		t.Fatalf("arm64 baseline+lse CPUBuildTags = %v, want [wago_no_cpu_pmull]", got)
	}

	// Rejecting wrong-arch CPU feature family.
	if _, err := ResolveCompilationFrom(cfg, true, CompilationRequest{
		Arch:        "arm64",
		CPUFeatures: map[string]bool{"avx2": true},
	}); err == nil {
		t.Fatal("expected error for amd64 CPU feature on arm64")
	}
}
