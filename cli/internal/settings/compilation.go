// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package settings

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/wago-org/wago"
	internalparallel "github.com/wago-org/wago/cli/internal/parallel"
)

// CompilationRequest contains the explicit choices that override configured
// runtime defaults for one compilation.
type CompilationRequest struct {
	Arch                   string
	Core                   string
	Parallel               string
	DeferredBoundsChecking *bool
	Optimizations          map[string]bool
	CPUBaseline            bool
	CPUFeatures            map[string]bool
}

// CompilationSelection is the immutable, architecture-filtered result of
// settings precedence for one runtime compilation configuration.
type CompilationSelection struct {
	Build                  *BuildProfile
	Core                   int
	FunctionWorkers        int
	DeferredBoundsChecking bool
	Features               map[string]bool
	Optimizations          map[string]bool
	CPUBaseline            bool
	CPUFeatures            map[string]bool
}

// CompilationSettingsError distinguishes an unreadable settings source from
// invalid explicit command choices, which remain usage errors at CLI seams.
type CompilationSettingsError struct{ Err error }

func (err *CompilationSettingsError) Error() string { return "load Wago settings: " + err.Err.Error() }
func (err *CompilationSettingsError) Unwrap() error { return err.Err }

func IsCompilationSettingsError(err error) bool {
	var target *CompilationSettingsError
	return errors.As(err, &target)
}

// ResolveCompilation loads the effective settings snapshot once and resolves
// it with explicit choices. Run, build, and standalone compilation share this
// interface so precedence and target filtering cannot drift between callers.
func ResolveCompilation(request CompilationRequest) (CompilationSelection, error) {
	config, configured, err := LoadConfigured()
	if err != nil {
		return CompilationSelection{}, &CompilationSettingsError{Err: err}
	}
	return ResolveCompilationFrom(config, configured, request)
}

// ResolveCompilationFrom resolves a supplied settings snapshot. It is the test
// surface for precedence; production callers normally use ResolveCompilation.
func ResolveCompilationFrom(config Config, configured bool, request CompilationRequest) (CompilationSelection, error) {
	core, err := resolveCore(request.Core)
	if err != nil {
		return CompilationSelection{}, err
	}
	parallel := request.Parallel
	if parallel == "" && configured {
		parallel = config.Runtime.Parallel
	}
	workers, err := internalparallel.Policy(parallel)
	if err != nil {
		return CompilationSelection{}, err
	}
	deferred := true
	if configured {
		deferred = config.Runtime.DeferredBoundsChecking
	}
	if request.DeferredBoundsChecking != nil {
		deferred = *request.DeferredBoundsChecking
	}

	supported := make(map[string]BoolSetting)
	for _, setting := range OptimizationsForArch(request.Arch) {
		supported[setting.Name()] = setting
	}
	optimizations := make(map[string]bool, len(supported))
	if configured {
		for name, enabled := range config.Optimizations {
			if _, ok := supported[name]; ok {
				optimizations[name] = enabled
			}
		}
	}
	for name, enabled := range request.Optimizations {
		if _, ok := supported[name]; !ok {
			return CompilationSelection{}, fmt.Errorf("optimization %q is unavailable on %s", name, request.Arch)
		}
		optimizations[name] = enabled
	}
	supportedCPU := make(map[string]BoolSetting)
	for _, setting := range CPUFeaturesForArch(request.Arch) {
		supportedCPU[setting.Name()] = setting
	}
	cpuFeatures := make(map[string]bool, len(supportedCPU))
	if configured && !request.CPUBaseline {
		for name, enabled := range config.CPU {
			if _, ok := supportedCPU[name]; ok {
				cpuFeatures[name] = enabled
			}
		}
	}
	for name, enabled := range request.CPUFeatures {
		if _, ok := supportedCPU[name]; !ok {
			return CompilationSelection{}, fmt.Errorf("CPU feature family %q is unavailable on %s", name, request.Arch)
		}
		cpuFeatures[name] = enabled
	}
	// An explicit release profile replaces stored feature defaults.
	features := map[string]bool{}
	if configured && core == 0 {
		for name, enabled := range config.Features {
			features[name] = enabled
		}
	}
	return CompilationSelection{
		Core: core, FunctionWorkers: workers, DeferredBoundsChecking: deferred, Build: config.Build.clone(),
		Features: features, Optimizations: optimizations, CPUBaseline: request.CPUBaseline, CPUFeatures: cpuFeatures,
	}, nil
}

// RuntimeConfig materializes the public immutable runtime configuration after
// all precedence and architecture filtering have completed.
func (selection CompilationSelection) RuntimeConfig() *wago.RuntimeConfig {
	config := wago.NewRuntimeConfig().
		WithDeferBoundsChecks(selection.DeferredBoundsChecking).
		WithFunctionWorkers(selection.FunctionWorkers).
		WithOptimizations(selection.Optimizations)
	if selection.CPUBaseline {
		config = config.WithBaselineCPUFeatures()
	}
	if len(selection.CPUFeatures) != 0 {
		config = config.WithCPUFeatures(selection.CPUFeatures)
	}
	return config.WithCoreFeatures(selection.CoreFeatures())
}

// CPUBuildTags returns Go/TinyGo build tags matching disabled CPU feature
// families for standalone compilation on arch.
func (selection CompilationSelection) CPUBuildTags(arch string) []string {
	families := CPUFeaturesForArch(arch)
	if len(families) == 0 {
		return nil
	}
	var disabled []string
	for _, family := range families {
		enabled := !selection.CPUBaseline
		if explicit, ok := selection.CPUFeatures[family.Name()]; ok {
			enabled = explicit
		}
		if !enabled {
			disabled = append(disabled, "wago_no_cpu_"+strings.ReplaceAll(family.Name(), "-", "_"))
		}
	}
	if len(disabled) == len(families) {
		return []string{"wago_cpu_baseline"}
	}
	sort.Strings(disabled)
	return disabled
}

// CoreFeatures resolves the selected feature settings to a self-contained mask.
func (selection CompilationSelection) CoreFeatures() wago.CoreFeatures {
	config := *wago.NewRuntimeConfig()
	switch selection.Core {
	case 2:
		config = *config.WithCoreFeatures(wago.CoreFeaturesV2)
	case 3:
		config = *config.WithCoreFeatures(wago.CoreFeaturesV3)
	}
	// Apply disables last: an explicit legacy extended-constant disable also
	// disables the umbrella feature, independent of map iteration order.
	for _, pass := range []bool{true, false} {
		for name, enabled := range selection.Features {
			if enabled != pass {
				continue
			}
			if feature, ok := wago.FeatureInfoByName(name); ok && feature.Available {
				config = *config.WithFeature(feature.Feature, enabled)
			}
		}
	}
	return config.CoreFeatures()
}

func resolveCore(value string) (int, error) {
	switch value {
	case "":
		return 0, nil
	case "2":
		return 2, nil
	case "3":
		return 3, nil
	default:
		return 0, fmt.Errorf("unknown --core %q (want: 2, 3)", value)
	}
}
