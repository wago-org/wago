// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build wago_profile

package profcapture

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPerfMapBackendDoesNotLeakTmpPerfMapFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "capture")
	w := Workload{ID: "test", Calls: []Call{{Export: "identity", Args: []uint64{37}, Want: []uint64{37}}}}
	o := Options{Out: dir, Backend: "perf-map", Phase: "execute", Mode: "public", Iterations: 2, Warmup: 0, Bounds: "explicit", Rate: 99}
	if err := Run(o, w, fixtureModule()); err != nil {
		t.Fatalf("Run(perf-map): %v", err)
	}
	tempDir := os.TempDir()
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		tempDir = "/tmp"
	}
	leaked := filepath.Join(tempDir, fmt.Sprintf("perf-%d.map", os.Getpid()))
	if _, err := os.Stat(leaked); !os.IsNotExist(err) {
		_ = os.Remove(leaked)
		t.Fatalf("perf-map backend leaked %s", leaked)
	}
	if _, err := os.Stat(filepath.Join(dir, "symbols.map")); err != nil {
		t.Fatalf("bundle symbols.map missing: %v", err)
	}
}
