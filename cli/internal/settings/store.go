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
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/wago-org/wago/cli/internal/project"
	"github.com/wago-org/wago/internal/atomicfile"
	"github.com/wago-org/wago/internal/filelock"
	"github.com/wago-org/wago/internal/jsonstrict"
	"github.com/wago-org/wago/internal/wagopaths"
)

const Version = 1

type Config struct {
	Version       int             `json:"version"`
	Features      map[string]bool `json:"features"`
	Optimizations map[string]bool `json:"optimizations"`
	CPU           map[string]bool `json:"cpu,omitempty"`
	Runtime       RuntimeDefaults `json:"runtime"`
	Build         *BuildProfile   `json:"build,omitempty"`
}

type RuntimeDefaults struct {
	Parallel               string `json:"parallel"`
	DeferredBoundsChecking bool   `json:"deferredBoundsChecking"`
}

type storedConfig struct {
	Build         *BuildProfile   `json:"build"`
	Version       int             `json:"version"`
	Features      map[string]bool `json:"features"`
	Optimizations map[string]bool `json:"optimizations"`
	CPU           map[string]bool `json:"cpu"`
	Runtime       struct {
		Parallel               string `json:"parallel"`
		DeferredBoundsChecking *bool  `json:"deferredBoundsChecking"`
	} `json:"runtime"`
}

func Default() Config {
	config := Config{
		Version: Version, Features: map[string]bool{}, Optimizations: map[string]bool{}, CPU: map[string]bool{},
		Runtime: RuntimeDefaults{Parallel: "1", DeferredBoundsChecking: true},
	}
	for _, setting := range Features() {
		setting.SetValue(&config, setting.Default)
	}
	for _, setting := range Optimizations() {
		setting.SetValue(&config, setting.Default)
	}
	for _, setting := range CPUFeatures() {
		setting.SetValue(&config, setting.Default)
	}
	return config
}

func Path() string {
	if path := strings.TrimSpace(os.Getenv("WAGO_CONFIG")); path != "" {
		return path
	}
	return wagopaths.DirsFor("config").ConfigFile("settings.json")
}

func Load() (Config, error) { return LoadFile(Path()) }

func loadGlobalConfigured() (Config, bool, error) {
	path := Path()
	_, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return Default(), false, nil
	}
	if err != nil {
		return Config{}, false, err
	}
	config, err := LoadFile(path)
	return config, true, err
}

func LoadConfigured() (Config, bool, error) {
	target, err := Open(project.Truthy(project.GlobalEnv), project.Truthy(project.LocalEnv))
	if err != nil {
		return Config{}, false, err
	}
	return target.Config(), target.Configured(), nil
}

func LoadFile(path string) (Config, error) {
	config := Default()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return config, nil
	}
	if err != nil {
		return Config{}, err
	}
	if err := jsonstrict.ValidateTypedJSON(data, &storedConfig{}); err != nil {
		return Config{}, fmt.Errorf("decode %s: %w", path, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var stored storedConfig
	if err := decoder.Decode(&stored); err != nil {
		return Config{}, fmt.Errorf("decode %s: %w", path, err)
	}
	if err := ensureEOF(decoder); err != nil {
		return Config{}, fmt.Errorf("decode %s: %w", path, err)
	}
	if err := stored.Build.validate(); err != nil {
		return Config{}, err
	}
	config.Build = stored.Build
	if stored.Version != Version {
		return Config{}, fmt.Errorf("unsupported settings version %d (want %d)", stored.Version, Version)
	}
	featureNames := make(map[string]string, len(stored.Features))
	for name, value := range stored.Features {
		setting, ok := Lookup("features." + name)
		if !ok {
			return Config{}, fmt.Errorf("unknown feature setting %q", name)
		}
		if err := recordCanonicalSetting(featureNames, setting.Key, name, "feature"); err != nil {
			return Config{}, err
		}
		if value && !setting.Available && !buildOmittedFeature(setting) {
			return Config{}, fmt.Errorf("feature setting %q is unavailable", name)
		}
		setting.SetValue(&config, value)
	}
	optimizationNames := make(map[string]string, len(stored.Optimizations))
	for name, value := range stored.Optimizations {
		if project.IsRetiredOptimizationName(name) {
			continue
		}
		if setting, ok := Lookup("optimizations." + name); !ok || !setting.Available {
			return Config{}, fmt.Errorf("unknown optimization setting %q for %s", name, filepath.Base(path))
		} else {
			if err := recordCanonicalSetting(optimizationNames, setting.Key, name, "optimization"); err != nil {
				return Config{}, err
			}
			setting.SetValue(&config, value)
		}
	}
	cpuNames := make(map[string]string, len(stored.CPU))
	for name, value := range stored.CPU {
		setting, ok := Lookup("cpu." + name)
		if !ok || setting.kind != cpuSettingKind {
			return Config{}, fmt.Errorf("unknown CPU feature setting %q for %s", name, filepath.Base(path))
		}
		if err := recordCanonicalSetting(cpuNames, setting.Key, name, "CPU feature"); err != nil {
			return Config{}, err
		}
		setting.SetValue(&config, value)
	}
	if stored.Runtime.Parallel != "" {
		if err := ValidateParallel(stored.Runtime.Parallel); err != nil {
			return Config{}, err
		}
		config.Runtime.Parallel = canonicalParallel(stored.Runtime.Parallel)
	}
	if stored.Runtime.DeferredBoundsChecking != nil {
		config.Runtime.DeferredBoundsChecking = *stored.Runtime.DeferredBoundsChecking
	}
	return config, nil
}

func Save(config Config) error { return SaveFile(Path(), config) }

var replaceSettingsFile = atomicfile.ReplaceFileWithMode

func SaveFile(path string, config Config) error {
	lock, err := filelock.Acquire(context.Background(), path+".lock")
	if err != nil {
		return err
	}
	return errors.Join(saveFileLocked(path, config), lock.Close())
}

func saveFileLocked(path string, config Config) error {
	if err := Validate(config); err != nil {
		return err
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return replaceSettingsFile(path, atomicfile.Options{Mode: 0o644}, func(writer io.Writer) error {
		_, err := writer.Write(data)
		return err
	})
}

func Validate(config Config) error {
	if err := config.Build.validate(); err != nil {
		return err
	}
	if config.Version != Version {
		return fmt.Errorf("settings version must be %d", Version)
	}
	if err := ValidateParallel(config.Runtime.Parallel); err != nil {
		return err
	}
	if err := ValidateFeatureValues(config.Features); err != nil {
		return err
	}
	if err := ValidateOptimizationValues(config.Optimizations); err != nil {
		return err
	}
	if err := ValidateCPUFeatureValues(config.CPU); err != nil {
		return err
	}
	return nil
}

func ValidateParallel(value string) error {
	value = canonicalParallel(value)
	if value == "auto" {
		return nil
	}
	workers, err := strconv.Atoi(value)
	if err != nil || workers < 0 {
		return fmt.Errorf("invalid runtime.parallel %q (want: auto or a non-negative worker count)", value)
	}
	return nil
}

func Set(config *Config, key, value string, experimental bool) error {
	key = CanonicalKey(key)
	if strings.HasPrefix(key, "build.") {
		return setBuildProfile(config, key, value)
	}
	switch key {
	case "runtime.parallel":
		if err := ValidateParallel(value); err != nil {
			return err
		}
		config.Runtime.Parallel = canonicalParallel(value)
		return nil
	case "runtime.deferred-bounds-checking":
		enabled, err := ParseBool(value)
		if err != nil {
			return err
		}
		config.Runtime.DeferredBoundsChecking = enabled
		return nil
	}
	setting, ok := Lookup(key)
	if !ok {
		return fmt.Errorf("unknown setting %q", key)
	}
	if !setting.Available {
		return fmt.Errorf("%s is not available in this build", key)
	}
	if setting.Experimental && !experimental {
		return fmt.Errorf("%s is experimental; pass --experimental to change it", key)
	}
	enabled, err := ParseBool(value)
	if err != nil {
		return err
	}
	setting.SetValue(config, enabled)
	return nil
}

func Get(config Config, key string) (string, error) {
	key = CanonicalKey(key)
	if strings.HasPrefix(key, "build.") {
		return getBuildProfile(config.Build, key)
	}
	switch key {
	case "runtime.parallel":
		return config.Runtime.Parallel, nil
	case "runtime.deferred-bounds-checking":
		return strconv.FormatBool(config.Runtime.DeferredBoundsChecking), nil
	}
	setting, ok := Lookup(key)
	if !ok {
		return "", fmt.Errorf("unknown setting %q", key)
	}
	if !setting.Available {
		return "unavailable", nil
	}
	return strconv.FormatBool(setting.Value(config)), nil
}

func Reset(config *Config, key string, experimental bool) error {
	key = CanonicalKey(key)
	defaults := Default()
	value, err := Get(defaults, key)
	if err != nil {
		return err
	}
	return Set(config, key, value, experimental)
}

func canonicalParallel(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "serial" {
		return "1"
	}
	return value
}

func ensureEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); errors.Is(err, io.EOF) {
		return nil
	} else if err != nil {
		return err
	}
	return fmt.Errorf("multiple JSON values")
}
