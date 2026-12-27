// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package installer

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/wago-org/wago/internal/actionartifact"
)

func TestInstallerMainVersionFallsBackToCanaryWhenReleaseCatalogFails(t *testing.T) {
	const canarySHA = "deadbee123456789012345678901234567890123"
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	t.Setenv("WAGO_VERSION", "main")
	t.Setenv("WAGO_RELEASES_API_URL", server.URL+"/releases")
	t.Setenv("WAGO_RELEASE_DOWNLOAD_BASE", server.URL)
	t.Setenv("WAGO_ACTIONS_ARTIFACT_API", server.URL+"/repos/wago-org/wago/actions/artifacts")

	previousLatest := latestInstallerCanaryCommit
	latestInstallerCanaryCommit = func(context.Context, actionartifact.Config, string) (string, error) {
		return canarySHA, nil
	}
	t.Cleanup(func() { latestInstallerCanaryCommit = previousLatest })

	previousDownload := downloadInstallerCanaryArtifact
	downloadInstallerCanaryArtifact = func(_ context.Context, _ actionartifact.Config, sha, _, _, dest string) error {
		if sha != canarySHA {
			t.Fatalf("canary sha = %q, want %q", sha, canarySHA)
		}
		return os.WriteFile(dest, []byte("canary-manager"), 0o755)
	}
	t.Cleanup(func() { downloadInstallerCanaryArtifact = previousDownload })

	inst, err := newInstaller(io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	inst.tmpDir = t.TempDir()
	target := filepath.Join(inst.tmpDir, executableName("wago"))
	if err := inst.downloadManager(target); err != nil {
		t.Fatalf("downloadManager(main) failed instead of falling back to canary artifact: %v", err)
	}
	if inst.managerTag != "canary@"+canarySHA {
		t.Fatalf("managerTag = %q, want canary@%s", inst.managerTag, canarySHA)
	}
}

func TestSafeRemoveRejectsUnsafePaths(t *testing.T) {
	home := t.TempDir()
	for _, bad := range []string{"", ".", "..", filepath.Join("..", "sibling"), home} {
		if err := safeRemove(bad, home); err == nil {
			t.Errorf("safeRemove(%q) unexpectedly succeeded", bad)
		}
	}
	if runtime.GOOS != "windows" {
		if err := safeRemove("/", home); err == nil {
			t.Error("safeRemove(/) unexpectedly succeeded")
		}
	}
}
