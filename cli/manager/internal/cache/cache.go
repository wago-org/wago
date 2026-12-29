// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package cache owns inspection and cleanup of regenerable Wago state.
package cache

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wago-org/wago/cli/internal/project"
	"github.com/wago-org/wago/internal/wagopaths"
)

type Selection struct {
	Downloads bool
	Builds    bool
}

type Result struct {
	Removed int
	Bytes   int64
}

func DownloadDir(dirs wagopaths.Dirs) string { return filepath.Dir(dirs.Cache) }
func LocalBuildDir() string                  { return filepath.Join(".wago", "builds") }

func Paths(dirs wagopaths.Dirs, selection Selection) []string {
	var paths []string
	if selection.Downloads {
		paths = append(paths, DownloadDir(dirs))
	}
	if selection.Builds {
		paths = append(paths, LocalBuildDir())
	}
	return paths
}

func Measure(dirs wagopaths.Dirs, selection Selection) (int64, error) {
	total, err := Size(Paths(dirs, selection))
	if err != nil || !selection.Builds {
		return total, err
	}
	// Global build sizing uses the same handle-contained traversal as cleanup;
	// returning discovered path strings would reintroduce a validation/use race.
	plugins, err := sizePluginBuilds(dirs.Versions)
	return total + plugins, err
}

func Size(paths []string) (int64, error) {
	var total int64
	for _, root := range paths {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if entry.Type().IsRegular() {
				info, err := entry.Info()
				if err != nil {
					return err
				}
				total += info.Size()
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			return 0, err
		}
	}
	return total, nil
}

func Clean(dirs wagopaths.Dirs, selection Selection) (Result, error) {
	if selection.Builds {
		if err := checkLocalBuildRoot(); err != nil {
			return Result{}, err
		}
	}
	var paths []string
	if selection.Downloads {
		paths = append(paths, DownloadDir(dirs))
	}
	if selection.Builds {
		paths = append(paths, LocalBuildDir())
	}
	var result Result
	for _, path := range paths {
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return result, err
		}
		pathBytes, err := Size([]string{path})
		if err != nil {
			return result, err
		}
		if err := os.RemoveAll(path); err != nil {
			return result, err
		}
		result.Removed++
		result.Bytes += pathBytes
	}
	if selection.Builds {
		// Plugin publication holds the global project mutation lock while it
		// parks the prior build for rollback. Join that lock before opening the
		// versions tree so cleanup cannot erase a parked backup through an
		// already-open directory handle. WithMutation also recovers any
		// interrupted metadata journal before deleting derived build output.
		dataDir := dirs.Data
		if dataDir == "" {
			dataDir = filepath.Dir(dirs.Versions)
		}
		var plugins Result
		err := project.WithMutation(context.Background(), dataDir, func(*project.Mutation) error {
			var cleanErr error
			// Handle-relative traversal still protects against unrelated path
			// swaps outside the cooperating plugin publication protocol.
			plugins, cleanErr = cleanPluginBuilds(dirs.Versions)
			return cleanErr
		})
		// A later cleanup failure must not hide files already removed by the
		// handle-contained walker.
		result.Bytes += plugins.Bytes
		result.Removed += plugins.Removed
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

func Prune(dirs wagopaths.Dirs, olderThan time.Duration) (Result, error) {
	if err := checkLocalBuildRoot(); err != nil {
		return Result{}, err
	}
	cutoff := time.Now().Add(-olderThan)
	installed, err := installedNames(dirs.Versions)
	if err != nil {
		return Result{}, err
	}
	var candidates []string
	collectModuleArtifacts := func(cacheDir string) error {
		artifactRoot := filepath.Join(cacheDir, "modules")
		walkErr := filepath.WalkDir(artifactRoot, func(path string, entry fs.DirEntry, err error) error {
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), ".wago") {
				info, infoErr := entry.Info()
				if infoErr != nil {
					return infoErr
				}
				if info.ModTime().Before(cutoff) {
					candidates = append(candidates, path)
				}
			}
			return nil
		})
		if walkErr != nil && !os.IsNotExist(walkErr) {
			return walkErr
		}
		return nil
	}
	if err := collectModuleArtifacts(dirs.Cache); err != nil {
		return Result{}, err
	}
	entries, err := os.ReadDir(DownloadDir(dirs))
	if err != nil && !os.IsNotExist(err) {
		return Result{}, err
	}
	for _, entry := range entries {
		if entry.Name() == dirs.Version {
			continue
		}
		if installed[entry.Name()] {
			if err := collectModuleArtifacts(filepath.Join(DownloadDir(dirs), entry.Name())); err != nil {
				return Result{}, err
			}
			continue
		}
		if oldEntry(DownloadDir(dirs), entry, cutoff) {
			candidates = append(candidates, filepath.Join(DownloadDir(dirs), entry.Name()))
		}
	}
	localEntries, err := os.ReadDir(LocalBuildDir())
	if err != nil && !os.IsNotExist(err) {
		return Result{}, err
	}
	for _, entry := range localEntries {
		if entry.Name() != dirs.Version && !installed[entry.Name()] && oldEntry(LocalBuildDir(), entry, cutoff) {
			candidates = append(candidates, filepath.Join(LocalBuildDir(), entry.Name()))
		}
	}
	var result Result
	removeCandidate := func(candidate string) error {
		size, err := Size([]string{candidate})
		if err != nil {
			return err
		}
		if err := os.RemoveAll(candidate); err != nil {
			return err
		}
		result.Removed++
		result.Bytes += size
		return nil
	}
	for _, candidate := range candidates {
		if err := removeCandidate(candidate); err != nil {
			return result, err
		}
	}
	versionEntries, err := os.ReadDir(dirs.Versions)
	if err != nil && !os.IsNotExist(err) {
		return result, err
	}
	var versionCandidates []string
	for _, entry := range versionEntries {
		if strings.HasPrefix(entry.Name(), ".wago-") && oldEntry(dirs.Versions, entry, cutoff) {
			versionCandidates = append(versionCandidates, filepath.Join(dirs.Versions, entry.Name()))
		}
	}
	if len(versionCandidates) != 0 {
		dataDir := dirs.Data
		if dataDir == "" {
			dataDir = filepath.Dir(dirs.Versions)
		}
		err := project.WithMutation(context.Background(), dataDir, func(*project.Mutation) error {
			for _, candidate := range versionCandidates {
				if err := removeCandidate(candidate); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

func checkLocalBuildRoot() error {
	// Reject existing links. The later path-based cleanup still needs a
	// handle-bound traversal to resist concurrent replacement.
	for _, path := range [...]string{".wago", ".wago/builds"} {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("local build cache root %s is not a directory", path)
		}
	}
	return nil
}

func oldEntry(root string, entry fs.DirEntry, cutoff time.Time) bool {
	info, err := entry.Info()
	return err == nil && info.ModTime().Before(cutoff) && filepath.Clean(filepath.Join(root, entry.Name())) != filepath.Clean(root)
}

func installedNames(root string) (map[string]bool, error) {
	result := map[string]bool{}
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			result[entry.Name()] = true
		}
	}
	return result, nil
}

func FormatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	value, suffix := float64(bytes), "KiB"
	for _, candidate := range []string{"KiB", "MiB", "GiB", "TiB"} {
		suffix = candidate
		value /= unit
		if value < unit {
			break
		}
	}
	return fmt.Sprintf("%.1f %s", value, suffix)
}
