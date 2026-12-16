// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package standalone

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestMainSourceBakesCPUFeatureOptions(t *testing.T) {
	request := Request{
		Invoke:      "add",
		CPUBaseline: true,
		CPUFeatures: map[string]bool{"avx2": true, "lse": false},
	}
	source := string(mainSource(nil, nil, request, generateModule))
	if !strings.Contains(source, `CPUBaseline: true`) {
		t.Fatalf("mainSource missing CPUBaseline: %s", source)
	}
	if !strings.Contains(source, `CPUFeatures: map[string]bool{"avx2": true, "lse": false, }`) {
		t.Fatalf("mainSource missing CPUFeatures: %s", source)
	}
}

func TestBuildStandaloneWithBaselineCPUFeatures(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "add.wasm")
	output := filepath.Join(dir, "add-bin")
	module := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec([]byte{0x60, 2, 0x7f, 0x7f, 1, 0x7f})),
		wasmtest.Section(3, wasmtest.Vec([]byte{0})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("add", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(wasmtest.Code([]byte{0x20, 0x00, 0x20, 0x01, 0x6a, 0x0b}))),
	)
	if err := os.WriteFile(input, module, 0o644); err != nil {
		t.Fatalf("write wasm: %v", err)
	}
	result, err := Build(Request{
		Input:       input,
		Output:      output,
		Invoke:      "add",
		CPUBaseline: true,
		BuildTags:   []string{"wago_cpu_baseline"},
	})
	if err != nil {
		t.Fatalf("Build baseline standalone: %v", err)
	}
	out, err := exec.Command(result.Output, "19", "23").CombinedOutput()
	if err != nil {
		t.Fatalf("run baseline standalone: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "42" {
		t.Fatalf("standalone output = %q, want 42", got)
	}
}
