// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package managedrelease

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPruneReleasesHandlesPublishedReleaseMissingLeaseFiles(t *testing.T) {
	root := t.TempDir()
	oldRelease := filepath.Join(root, releasesDir, "release-old")
	if err := os.MkdirAll(oldRelease, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldRelease, publishedFile), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	record := Record{Release: "release-current", Previous: "release-prev"}
	if err := pruneReleases(root, record); err != nil {
		t.Fatalf("pruneReleases failed when old published release had no lease file: %v", err)
	}
	if _, err := os.Stat(oldRelease); !os.IsNotExist(err) {
		t.Fatalf("old release without lease file was not pruned: %v", err)
	}
}
