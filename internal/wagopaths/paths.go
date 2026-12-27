// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package wagopaths resolves Wago's manager, runner, configuration, and cache
// paths without importing the runtime.
package wagopaths

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type Profile string
type Build string

const (
	ProfileStandard Profile = "standard"
	ProfileMinimal  Profile = "minimal"

	BuildNormal Build = "normal"
	BuildTiny   Build = "tiny"
)

var Profiles = []Profile{ProfileStandard, ProfileMinimal}
var Builds = []Build{BuildNormal, BuildTiny}

func ParseProfile(value string) (Profile, error) {
	profile := Profile(strings.ToLower(strings.TrimSpace(value)))
	for _, candidate := range Profiles {
		if profile == candidate {
			return profile, nil
		}
	}
	return "", fmt.Errorf("unknown profile %q (want: standard or minimal)", value)
}

func (p Profile) Description() string {
	switch p {
	case ProfileStandard:
		return "Everything"
	case ProfileMinimal:
		return "Run only"
	default:
		return ""
	}
}

func ParseBuild(value string) (Build, error) {
	build := Build(strings.ToLower(strings.TrimSpace(value)))
	for _, candidate := range Builds {
		if build == candidate {
			return build, nil
		}
	}
	return "", fmt.Errorf("unknown build %q (want: normal or tiny)", value)
}

// ValidatePlatform rejects runtime builds without an implementation on the host.
func (b Build) ValidatePlatform(goos, goarch string) error {
	if b == BuildTiny && goos == "linux" && goarch == "riscv64" {
		return fmt.Errorf("TinyGo runtimes are not supported on linux/riscv64; use --build normal")
	}
	return nil
}

// TinyGoTargetFlags selects the collector and instruction features for the target.
func TinyGoTargetFlags(goos, goarch string) []string {
	switch {
	case goos == "linux" && goarch == "amd64":
		return []string{"-gc=precise"}
	case goos == "darwin" && goarch == "arm64":
		return []string{"-gc=conservative", "-llvm-features=+lse"}
	default:
		return []string{"-gc=conservative"}
	}
}

func (b Build) Description() string {
	switch b {
	case BuildNormal:
		return "Standard Go · fastest runtime"
	case BuildTiny:
		return "TinyGo · smaller binary"
	default:
		return ""
	}
}

type Dirs struct {
	Config   string
	Data     string
	Versions string
	Cache    string
	Version  string
}

func DirsFor(version string) Dirs {
	return dirsFor(version, runtime.GOOS)
}

func dirsFor(version, goos string) Dirs {
	if version == "" {
		version = "unknown"
	}
	if root := os.Getenv("WAGO_HOME"); root != "" {
		data := filepath.Join(root, "data")
		return Dirs{
			Config: filepath.Join(root, "config"), Data: data,
			Versions: filepath.Join(data, "versions"),
			Cache:    filepath.Join(root, "cache", version), Version: version,
		}
	}
	if goos == "darwin" || goos == "windows" {
		root := filepath.Join(homeDir(), ".wago")
		return Dirs{
			Config: filepath.Join(root, "config"), Data: root,
			Versions: filepath.Join(root, "versions"),
			Cache:    filepath.Join(root, "cache", version), Version: version,
		}
	}
	data := filepath.Join(xdgDir("XDG_DATA_HOME", ".local", "share"), "wago")
	return Dirs{
		Config: filepath.Join(xdgDir("XDG_CONFIG_HOME", ".config"), "wago"), Data: data,
		Versions: filepath.Join(data, "versions"),
		Cache:    filepath.Join(xdgDir("XDG_CACHE_HOME", ".cache"), "wago", version), Version: version,
	}
}

// VersionBinary is the legacy monolithic-binary location.
func (d Dirs) VersionBinary(version string) string {
	return filepath.Join(d.Versions, version, "wago")
}

// RuntimeBinary is the current profile/build-specific executable location.
func (d Dirs) RuntimeBinary(version, profile, build string) string {
	name := "wago-runtime"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(d.Versions, version, profile, build, name)
}

// RunnerBinary is the pre-build-variant executable location. It remains
// readable as the Normal build so existing installations keep working.
func (d Dirs) RunnerBinary(version, profile string) string {
	name := "wago-runtime"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(d.Versions, version, profile, name)
}

// LegacyRunnerBinary is the pre-runtime-rename executable location. It remains
// readable so existing installations keep working after a manager upgrade.
func (d Dirs) LegacyRunnerBinary(version, profile string) string {
	name := "wago-runner"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(d.Versions, version, profile, name)
}

func (d Dirs) ConfigFile(name string) string { return filepath.Join(d.Config, name) }

func (d Dirs) Ensure() error {
	for _, dir := range []string{d.Config, d.Cache, d.Versions} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return nil
}

func xdgDir(env string, fallback ...string) string {
	if value := os.Getenv(env); value != "" {
		return value
	}
	return filepath.Join(append([]string{homeDir()}, fallback...)...)
}

func homeDir() string {
	home := os.Getenv("HOME")
	if home == "" {
		if resolved, err := os.UserHomeDir(); err == nil {
			home = resolved
		}
	}
	if home == "" {
		return "."
	}
	return home
}

// FishCompletionPath is the shared installation and removal path for Fish.
func FishCompletionPath() (string, error) {
	root := os.Getenv("XDG_CONFIG_HOME")
	if root != "" {
		if !filepath.IsAbs(root) {
			return "", fmt.Errorf("XDG_CONFIG_HOME %q is not absolute", root)
		}
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve fish completion home: %w", err)
		}
		if !filepath.IsAbs(home) {
			return "", fmt.Errorf("fish completion home %q is not absolute", home)
		}
		root = filepath.Join(home, ".config")
	}
	return filepath.Join(root, "fish", "completions", "wago.fish"), nil
}
