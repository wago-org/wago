// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package project

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestValidateManifestAcceptsCPUSettingsAndRejectsUnknown(t *testing.T) {
	manifest := map[string]any{
		"$schema": SchemaURI,
		"plugins": map[string]any{},
		"settings": map[string]any{
			"cpu": map[string]any{
				"avx2": false,
				"lse":  true,
			},
		},
	}
	if err := ValidateManifest(manifest); err != nil {
		t.Fatalf("ValidateManifest rejected valid settings.cpu: %v", err)
	}

	manifest["settings"].(map[string]any)["cpu"] = map[string]any{"not-a-cpu-feature": true}
	if err := ValidateManifest(manifest); err == nil {
		t.Fatal("ValidateManifest accepted unknown settings.cpu key")
	}
}

func TestDisplayFilePathDoesNotDuplicateManifestFilename(t *testing.T) {
	dir := t.TempDir()
	got := displayFilePath(LockPath(dir))
	if strings.Contains(got, File+string(filepath.Separator)+LockFile) {
		t.Fatalf("displayFilePath(LockPath) = %q, unexpectedly joined onto %s", got, File)
	}
	if !strings.HasSuffix(got, string(filepath.Separator)+LockFile) {
		t.Fatalf("displayFilePath(LockPath) = %q, want suffix %s", got, LockFile)
	}
}

func TestDeleteRequirementTrimsPluginID(t *testing.T) {
	manifest := map[string]any{
		"plugins": map[string]any{
			"github.com/acme/plugin": "^1.0.0",
		},
	}
	removed, err := DeleteRequirement(manifest, "  github.com/acme/plugin  ")
	if err != nil {
		t.Fatalf("DeleteRequirement error: %v", err)
	}
	if !removed {
		t.Fatal("DeleteRequirement did not remove trimmed plugin ID")
	}
	if len(manifest["plugins"].(map[string]any)) != 0 {
		t.Fatalf("plugins map still contains entries: %#v", manifest["plugins"])
	}
}

func TestResolveScopeDoesNotSwallowNonENOENTStatError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows maps file-as-directory stat to ERROR_PATH_NOT_FOUND (ErrNotExist) rather than ENOTDIR")
	}
	t.Setenv(BareEnv, "")
	t.Setenv(GlobalEnv, "")
	t.Setenv(LocalEnv, "")

	// A regular file as localDir makes os.Stat(filepath.Join(file, "wago.json"))
	// fail with ENOTDIR (not ENOENT). ResolveScope must surface the error
	// instead of silently falling back to global scope.
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveScope(notADir, t.TempDir()); err == nil {
		t.Fatal("ResolveScope swallowed non-ENOENT stat error and fell back to global")
	}
}
