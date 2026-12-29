// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build windows

package installer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

func platformDirs(home, wagoRoot string, explicitHome bool) (data, config, cache string) {
	if explicitHome {
		return filepath.Join(wagoRoot, "data"), filepath.Join(wagoRoot, "config"), filepath.Join(wagoRoot, "cache")
	}
	return wagoRoot, filepath.Join(wagoRoot, "config"), filepath.Join(wagoRoot, "cache")
}

func pathTargets(home string) []pathTarget {
	return []pathTarget{{label: "Command Prompt", description: "User PATH", shell: "cmd", current: true}}
}

func pathSetupQuestion() string { return "Add Wago to PATH?" }

func pathSetupItems(targets []pathTarget) []radioItem {
	return []radioItem{{"Yes", "", "0", ""}, {"No", "", "none", ""}}
}

func pathSetupSelectionQuestion(target pathTarget, home string) string { return pathSetupQuestion() }

var (
	readUserPath  = readUserRegistryPath
	writeUserPath = writeUserRegistryPath
)

func readUserRegistryPath() (string, uint32, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, `Environment`, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return "", registry.EXPAND_SZ, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("read user PATH: %w", err)
	}
	defer key.Close()
	value, valueType, err := key.GetStringValue("Path")
	if errors.Is(err, registry.ErrNotExist) {
		return "", registry.EXPAND_SZ, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("read user PATH: %w", err)
	}
	if valueType != registry.SZ && valueType != registry.EXPAND_SZ {
		valueType = registry.EXPAND_SZ
	}
	return value, valueType, nil
}

func writeUserRegistryPath(newPath string, valueType uint32) error {
	key, _, err := registry.CreateKey(registry.CURRENT_USER, `Environment`, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("update user PATH: %w", err)
	}
	defer key.Close()
	if valueType == registry.SZ {
		if err := key.SetStringValue("Path", newPath); err != nil {
			return fmt.Errorf("update user PATH: %w", err)
		}
		return nil
	}
	if err := key.SetExpandStringValue("Path", newPath); err != nil {
		return fmt.Errorf("update user PATH: %w", err)
	}
	return nil
}

func addPath(binDir, configFile, shellName string) (bool, error) {
	userPath, pathType := os.Getenv("WAGO_TEST_USER_PATH"), uint32(registry.EXPAND_SZ)
	if userPath == "" {
		var err error
		userPath, pathType, err = readUserPath()
		if err != nil {
			return false, err
		}
	}
	for _, path := range filepath.SplitList(userPath) {
		if strings.EqualFold(filepath.Clean(path), filepath.Clean(binDir)) {
			return true, nil
		}
	}
	newPath := binDir
	if userPath != "" {
		newPath += ";" + userPath
	}
	if os.Getenv("WAGO_TEST_USER_PATH") == "" {
		if err := writeUserPath(newPath, pathType); err != nil {
			return false, err
		}
	}
	_ = os.Setenv("PATH", binDir+";"+os.Getenv("PATH"))
	return false, nil
}

func cleanPlatformInstall(mode, home, binDir, srcDir, dataDir, configDir, cacheDir string) error {
	if mode == "minimal" {
		return nil
	}
	paths := []string{filepath.Join(binDir, "wago.exe"), filepath.Join(dataDir, "versions"), configDir, cacheDir, srcDir}
	if mode == "full" {
		paths = append(paths, dataDir, filepath.Join(home, ".wago"))
		if filepath.Base(dataDir) == "data" && filepath.Dir(configDir) == filepath.Dir(dataDir) && filepath.Dir(cacheDir) == filepath.Dir(dataDir) {
			paths = append(paths, filepath.Dir(dataDir))
		}
	}
	for _, path := range uniquePaths(paths) {
		if err := safeRemove(path, home); err != nil {
			return err
		}
	}
	return nil
}

func safeRemove(path, home string) error {
	raw := strings.TrimSpace(path)
	if raw == "" || strings.HasPrefix(raw, `\\`) {
		return fmt.Errorf("refusing to remove unsafe path %q", path)
	}
	path = filepath.Clean(raw)
	volume := filepath.VolumeName(path)
	if path == "." || path == ".." || strings.HasPrefix(path, `..\`) || path == `\` ||
		strings.HasPrefix(path, `\\`) ||
		(home != "" && strings.EqualFold(path, filepath.Clean(home))) ||
		(volume != "" && (strings.EqualFold(path, volume) || strings.EqualFold(path, volume+`\`))) {
		return fmt.Errorf("refusing to remove unsafe path %q", path)
	}
	if err := os.RemoveAll(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func uniquePaths(paths []string) []string {
	seen := map[string]bool{}
	result := make([]string, 0, len(paths))
	for _, path := range paths {
		key := strings.ToLower(filepath.Clean(path))
		if key != "." && !seen[key] {
			seen[key] = true
			result = append(result, filepath.Clean(path))
		}
	}
	return result
}

func pathContains(binDir string) bool {
	for _, path := range filepath.SplitList(os.Getenv("PATH")) {
		if strings.EqualFold(filepath.Clean(path), filepath.Clean(binDir)) {
			return true
		}
	}
	return false
}

func shellFromConfig(configFile string) string { return "" }
func sourceCommand(configFile string) string   { return "" }
