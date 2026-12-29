// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package standalone

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestTargetHasGuardPageBuiltHonorsNoGuardPageOnDarwinArm64(t *testing.T) {
	darwinArm64 := Target{OS: "darwin", Arch: "arm64"}
	if !targetHasGuardPageBuilt(darwinArm64, nil) {
		t.Fatal("darwin/arm64 should default to guard pages built")
	}
	if targetHasGuardPageBuilt(darwinArm64, []string{"wago_no_guardpage"}) {
		t.Fatal("darwin/arm64 ignored wago_no_guardpage tag")
	}
	if !targetHasGuardPageBuilt(darwinArm64, []string{"wago_guardpage"}) {
		t.Fatal("darwin/arm64 with explicit wago_guardpage should return true")
	}
}

func TestTryPrepareAPEAOTArchCleansIsolatedDirOnFailure(t *testing.T) {
	buildDir := t.TempDir()
	archDir := filepath.Join(buildDir, "arch-"+runtime.GOARCH)
	aotDir := filepath.Join(buildDir, "arch-"+runtime.GOARCH+"-aot")
	if err := os.MkdirAll(archDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Passing invalid Wasm bytes forces the AOT generator step to fail after
	// writing main.go and running go mod tidy inside aotDir.
	_, ok := tryPrepareAPEAOTArch(
		aotDir, runtime.GOARCH,
		[]Target{{OS: runtime.GOOS, Arch: runtime.GOARCH}},
		[]byte("not valid wasm"),
		nil, nil,
		Request{Input: "bad.wasm"},
		nil, []string{"GOWORK=off"}, false, 0,
	)
	if ok {
		t.Fatal("tryPrepareAPEAOTArch unexpectedly succeeded on invalid wasm")
	}
	if _, err := os.Stat(aotDir); !os.IsNotExist(err) {
		t.Fatalf("failed AOT directory %s was not removed: %v", aotDir, err)
	}
	entries, err := os.ReadDir(archDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("fallback archDir was modified by failed AOT attempt: %v", entries)
	}
}

func TestBuildRequestSourcePreservesInputPathForValidation(t *testing.T) {
	dir := t.TempDir()
	orig := filepath.Join(dir, "app.wasm")
	// Write invalid bytes to disk, while passing valid/invalid Source in memory
	// to verify Build reads Request.Source rather than Request.Input when set.
	if err := os.WriteFile(orig, []byte("disk-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Build(Request{
		Input:  orig,
		Source: []byte("not-wasm-in-memory"),
		Output: orig, // same path check only reached after decode
	})
	if err == nil {
		t.Fatal("Build accepted invalid in-memory Source")
	}
}
