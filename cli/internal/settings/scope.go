// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"sort"
	"strings"

	"github.com/wago-org/wago/cli/internal/project"
	"github.com/wago-org/wago/internal/filelock"
)

const (
	ScopeGlobal = "global"
	ScopeLocal  = "local"
	localField  = "settings"
)

type localLayer struct {
	Build         *BuildProfile   `json:"build,omitempty"`
	Features      map[string]bool `json:"features,omitempty"`
	Optimizations map[string]bool `json:"optimizations,omitempty"`
	CPU           map[string]bool `json:"cpu,omitempty"`
	Runtime       *runtimeLayer   `json:"runtime,omitempty"`
}

type runtimeLayer struct {
	Parallel               *string `json:"parallel,omitempty"`
	DeferredBoundsChecking *bool   `json:"deferredBoundsChecking,omitempty"`
}

// Target hides whether settings are stored in the user configuration file or
// as sparse project overrides in wago.json.
type Target struct {
	scope      string
	path       string
	base       Config
	config     Config
	configured bool
	layer      localLayer
	opened     Config
}

type Override struct {
	Key   string `json:"key"`
	Base  string `json:"base"`
	Value string `json:"value"`
}

func Open(global, local bool) (*Target, error) {
	if global && local {
		return nil, errors.New("choose either --global or --local, not both")
	}
	globalConfig, globalConfigured, err := loadGlobalConfigured()
	if err != nil {
		return nil, err
	}
	_, statErr := os.Stat(project.Path("."))
	hasManifest := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	if local && !hasManifest {
		return nil, fmt.Errorf("no local manifest at %s; run 'wago init' or use --global", project.DisplayPath("."))
	}
	if global || (!local && !hasManifest) {
		return &Target{
			scope: ScopeGlobal, path: Path(), base: Default(), config: cloneConfig(globalConfig), configured: globalConfigured,
			opened: cloneConfig(globalConfig),
		}, nil
	}

	manifest, err := project.Read(".")
	if err != nil {
		return nil, err
	}
	layer, localConfigured, err := decodeLocalLayer(manifest[localField])
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", project.DisplayPath("."), localField, err)
	}
	config := cloneConfig(globalConfig)
	applyLayer(&config, layer)
	return &Target{
		scope: ScopeLocal, path: project.DisplayPath("."), base: cloneConfig(globalConfig), config: config,
		configured: globalConfigured || localConfigured, layer: layer,
	}, nil
}

func (target *Target) Scope() string     { return target.scope }
func (target *Target) Path() string      { return target.path }
func (target *Target) Configured() bool  { return target.configured }
func (target *Target) Config() Config    { return cloneConfig(target.config) }
func (target *Target) ResetBase() Config { return cloneConfig(target.base) }

func (target *Target) Set(key, value string, experimental bool) error {
	if value == "inherit" && strings.HasPrefix(CanonicalKey(key), "build.") {
		return target.Reset(key, experimental)
	}
	return Set(&target.config, key, value, experimental)
}

func (target *Target) Get(key string) (string, error) {
	return Get(target.config, key)
}

func (target *Target) Reset(key string, experimental bool) error {
	value, err := Get(target.base, key)
	if err != nil {
		return err
	}
	return Set(&target.config, key, value, experimental)
}

func (target *Target) ResetAll() { target.config = cloneConfig(target.base) }

func (target *Target) Overrides() []Override {
	keys := []string{"runtime.parallel", "runtime.deferred-bounds-checking", "build.core"}
	for _, feature := range buildFeatures() {
		keys = append(keys, "build.features."+feature.Name)
	}
	for _, setting := range AllBoolean() {
		keys = append(keys, setting.Key)
	}
	sort.Strings(keys)
	overrides := make([]Override, 0)
	for _, key := range keys {
		base, baseErr := Get(target.base, key)
		value, valueErr := Get(target.config, key)
		if baseErr == nil && valueErr == nil && base != value {
			overrides = append(overrides, Override{Key: key, Base: base, Value: value})
		}
	}
	return overrides
}

func (target *Target) Replace(config Config) error {
	if err := Validate(config); err != nil {
		return err
	}
	target.config = cloneConfig(config)
	return nil
}

func (target *Target) Save() error {
	if target.scope == ScopeGlobal {
		// Atomic replacement protects bytes, while this lock makes the complete
		// compare-and-save operation one cross-process config transaction.
		lock, err := filelock.Acquire(context.Background(), target.path+".lock")
		if err != nil {
			return err
		}
		current, operationErr := LoadFile(target.path)
		if operationErr == nil && !sameConfig(current, target.opened) {
			operationErr = fmt.Errorf("%s settings changed since opening; reopen and retry", target.path)
		}
		if operationErr == nil {
			operationErr = saveFileLocked(target.path, target.config)
		}
		if operationErr == nil {
			target.opened = cloneConfig(target.config)
		}
		return errors.Join(operationErr, lock.Close())
	}
	if err := target.config.Build.validate(); err != nil {
		return err
	}
	layer := diffLayer(target.config, target.base)
	return project.WithMutation(context.Background(), ".", func(mutation *project.Mutation) error {
		manifest, err := mutation.ReadManifest()
		if err != nil {
			return err
		}
		if !target.layer.matches(manifest[localField]) {
			return fmt.Errorf("%s settings changed since opening; reopen and retry", target.path)
		}
		if layerEmpty(layer) {
			delete(manifest, localField)
		} else {
			manifest[localField] = layer
		}
		project.EnsureMetadata(manifest)
		if err := mutation.PublishManifest(manifest); err != nil {
			return err
		}
		target.layer = layer
		return nil
	})
}

func sameConfig(left, right Config) bool {
	return left.Version == right.Version && left.Runtime == right.Runtime &&
		maps.Equal(left.Features, right.Features) && maps.Equal(left.Optimizations, right.Optimizations) &&
		maps.Equal(left.CPU, right.CPU) && sameBuildProfile(left.Build, right.Build)
}

// matches compares a snapshot with the current validated manifest settings.
func (layer localLayer) matches(value any) bool {
	current, _ := value.(map[string]any)
	build, _ := current["build"].(map[string]any)
	buildFeatures, _ := build["features"].(map[string]any)
	buildCore, _ := build["core"].(string)
	if buildCore != layer.Build.core() || !maps.EqualFunc(buildFeatures, layer.Build.features(), func(value any, expected bool) bool { return value == expected }) {
		return false
	}
	features, _ := current["features"].(map[string]any)
	optimizations, _ := current["optimizations"].(map[string]any)
	cpu, _ := current["cpu"].(map[string]any)
	equalBool := func(value any, expected bool) bool { return value == expected }
	if !maps.EqualFunc(features, layer.Features, equalBool) || !maps.EqualFunc(optimizations, layer.Optimizations, equalBool) || !maps.EqualFunc(cpu, layer.CPU, equalBool) {
		return false
	}
	runtime, _ := current["runtime"].(map[string]any)
	var parallel, deferred any
	if layer.Runtime != nil {
		if layer.Runtime.Parallel != nil {
			parallel = *layer.Runtime.Parallel
		}
		if layer.Runtime.DeferredBoundsChecking != nil {
			deferred = *layer.Runtime.DeferredBoundsChecking
		}
	}
	return runtime["parallel"] == parallel && runtime["deferredBoundsChecking"] == deferred
}

func decodeLocalLayer(value any) (localLayer, bool, error) {
	if value == nil {
		return localLayer{}, false, nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return localLayer{}, false, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var layer localLayer
	if err := decoder.Decode(&layer); err != nil {
		return localLayer{}, false, err
	}
	if err := ensureEOF(decoder); err != nil {
		return localLayer{}, false, err
	}
	if err := validateLayer(layer); err != nil {
		return localLayer{}, false, err
	}
	return layer, !layerEmpty(layer), nil
}

func validateLayer(layer localLayer) error {
	if err := layer.Build.validate(); err != nil {
		return err
	}
	if err := ValidateFeatureValues(layer.Features); err != nil {
		return err
	}
	if err := validateLocalOptimizationValues(layer.Optimizations); err != nil {
		return err
	}
	if err := ValidateCPUFeatureValues(layer.CPU); err != nil {
		return err
	}
	if layer.Runtime != nil && layer.Runtime.Parallel != nil {
		if err := ValidateParallel(*layer.Runtime.Parallel); err != nil {
			return err
		}
	}
	return nil
}

func validateLocalOptimizationValues(values map[string]bool) error {
	for name, enabled := range values {
		setting, ok := Lookup("optimizations." + name)
		if !ok || setting.kind != optimizationSettingKind {
			if project.IsRetiredOptimizationName(name) {
				continue
			}
			return fmt.Errorf("unknown optimization setting %q", name)
		}
		if enabled && !setting.Available {
			return fmt.Errorf("optimization setting %q is unavailable", name)
		}
	}
	return nil
}

func applyLayer(config *Config, layer localLayer) {
	if layer.Build != nil {
		config.Build = mergeBuildProfile(config.Build, layer.Build)
	}
	for name, value := range layer.Features {
		setting, _ := Lookup("features." + name)
		setting.SetValue(config, value)
	}
	for name, value := range layer.Optimizations {
		setting, ok := Lookup("optimizations." + name)
		if !ok { // Retired v1 names are accepted compatibility no-ops.
			continue
		}
		setting.SetValue(config, value)
	}
	for name, value := range layer.CPU {
		setting, _ := Lookup("cpu." + name)
		setting.SetValue(config, value)
	}
	if layer.Runtime == nil {
		return
	}
	if layer.Runtime.Parallel != nil {
		config.Runtime.Parallel = canonicalParallel(*layer.Runtime.Parallel)
	}
	if layer.Runtime.DeferredBoundsChecking != nil {
		config.Runtime.DeferredBoundsChecking = *layer.Runtime.DeferredBoundsChecking
	}
}

func diffLayer(config, base Config) localLayer {
	layer := localLayer{Build: diffBuildProfile(config.Build, base.Build)}
	for _, setting := range allKnownBoolean() {
		value := setting.Value(config)
		if value != setting.Value(base) {
			name := setting.Name()
			switch setting.kind {
			case featureSettingKind:
				if layer.Features == nil {
					layer.Features = map[string]bool{}
				}
				layer.Features[name] = value
			case cpuSettingKind:
				if layer.CPU == nil {
					layer.CPU = map[string]bool{}
				}
				layer.CPU[name] = value
			default:
				if layer.Optimizations == nil {
					layer.Optimizations = map[string]bool{}
				}
				layer.Optimizations[name] = value
			}
		}
	}
	if config.Runtime.Parallel != base.Runtime.Parallel || config.Runtime.DeferredBoundsChecking != base.Runtime.DeferredBoundsChecking {
		layer.Runtime = &runtimeLayer{}
		if config.Runtime.Parallel != base.Runtime.Parallel {
			value := config.Runtime.Parallel
			layer.Runtime.Parallel = &value
		}
		if config.Runtime.DeferredBoundsChecking != base.Runtime.DeferredBoundsChecking {
			value := config.Runtime.DeferredBoundsChecking
			layer.Runtime.DeferredBoundsChecking = &value
		}
	}
	return layer
}

func layerEmpty(layer localLayer) bool {
	return layer.Build.empty() && len(layer.Features) == 0 && len(layer.Optimizations) == 0 && len(layer.CPU) == 0 &&
		(layer.Runtime == nil || (layer.Runtime.Parallel == nil && layer.Runtime.DeferredBoundsChecking == nil))
}

func cloneConfig(config Config) Config {
	clone := config
	clone.Build = config.Build.clone()
	clone.Features = make(map[string]bool, len(config.Features))
	for name, value := range config.Features {
		clone.Features[name] = value
	}
	clone.Optimizations = make(map[string]bool, len(config.Optimizations))
	for name, value := range config.Optimizations {
		clone.Optimizations[name] = value
	}
	clone.CPU = make(map[string]bool, len(config.CPU))
	for name, value := range config.CPU {
		clone.CPU[name] = value
	}
	return clone
}

func Clone(config Config) Config { return cloneConfig(config) }
