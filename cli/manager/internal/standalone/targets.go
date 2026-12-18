// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package standalone

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
)

// TargetSelection is the resolved set of compilation targets and output mode.
type TargetSelection struct {
	Targets []Target
	APE     bool
	BIOS    bool
}

// NormalizeOS maps user-supplied OS names and common synonyms to canonical GOOS names.
func NormalizeOS(value string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "windows", "win", "win32", "win64":
		return "windows", true
	case "darwin", "mac", "macos", "osx":
		return "darwin", true
	case "linux":
		return "linux", true
	case "bios":
		return "bios", true
	default:
		return "", false
	}
}

// NormalizeArch maps user-supplied architecture names and common synonyms to canonical GOARCH names.
func NormalizeArch(value string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "amd64", "x86_64", "x86-64", "x64":
		return "amd64", true
	case "arm64", "aarch64":
		return "arm64", true
	case "riscv64", "rv64":
		return "riscv64", true
	default:
		return "", false
	}
}

// ResolveTargets resolves unified --os, --arch, --target, and --ape selectors
// into a deduplicated, canonically named target list.
func ResolveTargets(osSpec, archSpec, targetSpec string, apeFlag, tinygo bool) (TargetSelection, error) {
	osSpec = strings.TrimSpace(osSpec)
	archSpec = strings.TrimSpace(archSpec)
	targetSpec = strings.TrimSpace(targetSpec)

	isAPE := apeFlag
	if strings.EqualFold(targetSpec, "ape") || strings.EqualFold(targetSpec, "gape") {
		isAPE = true
		targetSpec = ""
	}

	if targetSpec != "" && (osSpec != "" || archSpec != "") {
		return TargetSelection{}, fmt.Errorf("cannot combine --target with --os or --arch")
	}

	// No explicit target selectors: default to APE matrix when --ape is set,
	// or the host native target for ordinary standalone compilation.
	if osSpec == "" && archSpec == "" && targetSpec == "" {
		if isAPE {
			if tinygo {
				return TargetSelection{Targets: defaultTinyGoAPETargets(), APE: true}, nil
			}
			return TargetSelection{Targets: DefaultAPETargets(), APE: true}, nil
		}
		host, err := ParseTarget("")
		if err != nil {
			return TargetSelection{}, err
		}
		return TargetSelection{Targets: []Target{host}}, nil
	}

	if targetSpec != "" {
		targets, bios, err := parseTargetList(targetSpec, isAPE)
		if err != nil {
			return TargetSelection{}, err
		}
		return TargetSelection{Targets: targets, APE: isAPE, BIOS: bios}, nil
	}

	oses, bios, osPreset, err := parseOSSelector(osSpec, isAPE)
	if err != nil {
		return TargetSelection{}, err
	}
	if bios && !isAPE {
		return TargetSelection{}, fmt.Errorf("bios target requires --ape")
	}

	arches, archPreset, err := parseArchSelector(archSpec, isAPE, strings.EqualFold(osSpec, "all"))
	if err != nil {
		return TargetSelection{}, err
	}

	skipUnsupportedMatrixPairs := osPreset || archPreset || len(oses) > 1 || len(arches) > 1
	seen := map[Target]bool{}
	var targets []Target
	for _, osName := range oses {
		for _, archName := range arches {
			// In APE os x arch matrix selection, Windows uses windows/amd64 PE32+
			// at offset 0 (which runs natively on x64 and via Prism on ARM64 Windows).
			if isAPE && osName == "windows" && archName != "amd64" {
				if skipUnsupportedMatrixPairs {
					continue
				}
			}
			t, parseErr := ParseTarget(osName + "/" + archName)
			if parseErr != nil {
				if skipUnsupportedMatrixPairs {
					continue
				}
				return TargetSelection{}, fmt.Errorf("target %s/%s is not supported by Wago: %w", osName, archName, parseErr)
			}
			if !seen[t] {
				seen[t] = true
				targets = append(targets, t)
			}
		}
	}
	if len(targets) == 0 && !bios {
		return TargetSelection{}, fmt.Errorf("target selection produced no Wago-supported targets")
	}
	return TargetSelection{Targets: targets, APE: isAPE, BIOS: bios}, nil
}

func parseTargetList(spec string, isAPE bool) ([]Target, bool, error) {
	switch strings.ToLower(strings.TrimSpace(spec)) {
	case "default":
		if isAPE {
			return DefaultAPETargets(), false, nil
		}
		host, err := ParseTarget("")
		if err != nil {
			return nil, false, err
		}
		return []Target{host}, false, nil
	case "unix":
		return []Target{
			{OS: "linux", Arch: "amd64"},
			{OS: "linux", Arch: "arm64"},
			{OS: "darwin", Arch: "amd64"},
			{OS: "darwin", Arch: "arm64"},
		}, false, nil
	case "all":
		if isAPE {
			return []Target{
				{OS: "windows", Arch: "amd64"},
				{OS: "linux", Arch: "amd64"},
				{OS: "linux", Arch: "arm64"},
				{OS: "linux", Arch: "riscv64"},
				{OS: "darwin", Arch: "amd64"},
				{OS: "darwin", Arch: "arm64"},
			}, true, nil
		}
		return []Target{
			{OS: "windows", Arch: "amd64"},
			{OS: "windows", Arch: "arm64"},
			{OS: "linux", Arch: "amd64"},
			{OS: "linux", Arch: "arm64"},
			{OS: "linux", Arch: "riscv64"},
			{OS: "darwin", Arch: "amd64"},
			{OS: "darwin", Arch: "arm64"},
		}, false, nil
	}

	seen := map[Target]bool{}
	var targets []Target
	bios := false
	for _, raw := range strings.Split(spec, ",") {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			continue
		}
		if strings.EqualFold(tok, "bios") {
			if !isAPE {
				return nil, false, fmt.Errorf("bios target requires --ape")
			}
			bios = true
			continue
		}
		t, err := ParseTarget(tok)
		if err != nil {
			return nil, false, err
		}
		if !seen[t] {
			seen[t] = true
			targets = append(targets, t)
		}
	}
	if len(targets) == 0 && !bios {
		return nil, false, fmt.Errorf("target selection produced no Wago-supported targets")
	}
	return targets, bios, nil
}

func parseOSSelector(spec string, isAPE bool) (oses []string, bios bool, isPreset bool, err error) {
	switch strings.ToLower(strings.TrimSpace(spec)) {
	case "":
		if isAPE {
			return []string{"windows", "linux", "darwin"}, false, true, nil
		}
		return []string{runtime.GOOS}, false, true, nil
	case "default":
		return []string{"windows", "linux", "darwin"}, false, true, nil
	case "unix":
		return []string{"linux", "darwin"}, false, true, nil
	case "all":
		return []string{"windows", "linux", "darwin"}, isAPE, true, nil
	}
	seen := map[string]bool{}
	for _, raw := range strings.Split(spec, ",") {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			continue
		}
		norm, ok := NormalizeOS(tok)
		if !ok {
			switch strings.ToLower(tok) {
			case "freebsd", "netbsd", "openbsd":
				return nil, false, false, fmt.Errorf("OS %q is not supported by Wago (supported: windows, darwin, linux, bios)", tok)
			default:
				return nil, false, false, fmt.Errorf("unknown OS %q (supported: windows, darwin, linux, bios)", tok)
			}
		}
		if norm == "bios" {
			bios = true
			continue
		}
		if !seen[norm] {
			seen[norm] = true
			oses = append(oses, norm)
		}
	}
	return oses, bios, false, nil
}

func parseArchSelector(spec string, isAPE, osIsAll bool) (arches []string, isPreset bool, err error) {
	switch strings.ToLower(strings.TrimSpace(spec)) {
	case "":
		if isAPE {
			if osIsAll {
				return []string{"amd64", "arm64", "riscv64"}, true, nil
			}
			return []string{"amd64", "arm64"}, true, nil
		}
		return []string{runtime.GOARCH}, true, nil
	case "default":
		return []string{"amd64", "arm64"}, true, nil
	case "all":
		return []string{"amd64", "arm64", "riscv64"}, true, nil
	}
	seen := map[string]bool{}
	for _, raw := range strings.Split(spec, ",") {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			continue
		}
		norm, ok := NormalizeArch(tok)
		if !ok {
			return nil, false, fmt.Errorf("unknown arch %q (supported: amd64, arm64, riscv64)", tok)
		}
		if !seen[norm] {
			seen[norm] = true
			arches = append(arches, norm)
		}
	}
	return arches, false, nil
}

// DefaultMultiTargetOutput returns the canonical per-target output path inside dir
// for multi-platform non-APE builds: <dir>/<stem>-<os>-<arch>[.exe].
func DefaultMultiTargetOutput(dir, input string, target Target) string {
	base := filepath.Base(input)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if ext == base || stem == "" {
		stem = base
	}
	name := fmt.Sprintf("%s-%s-%s", stem, target.OS, target.Arch)
	if target.OS == "windows" {
		name += ".exe"
	}
	if dir == "" || dir == "." {
		return name
	}
	return filepath.Join(dir, name)
}

// HasWindowsTarget reports whether any target in the list targets Windows.
func HasWindowsTarget(targets []Target) bool {
	for _, t := range targets {
		if t.OS == "windows" {
			return true
		}
	}
	return false
}

// APEWindowsExtensionWarning returns a non-empty warning when an APE build
// includes Windows but the output filename does not end in .com or .exe.
func APEWindowsExtensionWarning(output string, targets []Target) string {
	if !HasWindowsTarget(targets) {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(output))
	if ext == ".com" || ext == ".exe" {
		return ""
	}
	suggested := output + ".com"
	return fmt.Sprintf("Windows requires a .com or .exe extension to run directly (consider -o %s)", filepath.Base(suggested))
}
