// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package cache

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/wago-org/wago/internal/wagopaths"
)

func TestPruneRemovesOldModuleArtifactsAcrossInstalledVersions(t *testing.T) {
	root := t.TempDir()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })

	dirs := wagopaths.Dirs{
		Data:     filepath.Join(root, "data"),
		Versions: filepath.Join(root, "data", "versions"),
		Cache:    filepath.Join(root, "cache", "v2.0.0"),
		Version:  "v2.0.0",
	}
	// Mark v1.0.0 as installed so Prune keeps its version cache directory, while
	// still pruning old .wago artifacts inside its modules/ subdir.
	if err := os.MkdirAll(filepath.Join(dirs.Versions, "v1.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldArtifact := filepath.Join(DownloadDir(dirs), "v1.0.0", "modules", "stale.wago")
	if err := os.MkdirAll(filepath.Dir(oldArtifact), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldArtifact, []byte("compiled-module"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(oldArtifact, old, old); err != nil {
		t.Fatal(err)
	}

	result, err := Prune(dirs, 24*time.Hour)
	if err != nil {
		t.Fatalf("Prune error: %v", err)
	}
	if result.Removed != 1 || result.Bytes != int64(len("compiled-module")) {
		t.Fatalf("Prune result = %+v, want 1 removed / %d bytes", result, len("compiled-module"))
	}
	if _, err := os.Stat(oldArtifact); !os.IsNotExist(err) {
		t.Fatalf("stale .wago artifact in other installed version cache survived Prune: %v", err)
	}
}

func TestPrunePropagatesReadDirErrorsOnVersionsDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows maps file-as-directory ReadDir to ErrNotExist rather than POSIX ENOTDIR")
	}
	root := t.TempDir()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })

	// Using a regular file as Versions causes ReadDir to fail with ENOTDIR,
	// which must not be swallowed (swallowing it would treat all versions as
	// uninstalled and delete active caches).
	versionsFile := filepath.Join(root, "versions-file")
	if err := os.WriteFile(versionsFile, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirs := wagopaths.Dirs{
		Versions: versionsFile,
		Cache:    filepath.Join(root, "cache", "v1.0.0"),
		Version:  "v1.0.0",
	}
	if _, err := Prune(dirs, time.Hour); err == nil {
		t.Fatal("Prune swallowed ReadDir error on Versions directory")
	}
}
