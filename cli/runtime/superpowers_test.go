// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !wago_minimal

package runtime

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/wago-org/wago/cli/internal/automation"
)

// minimalCounterWasm is a small valid Wasm module with 1 page of memory and an
// exported `store(addr: i32, val: i32) -> i32` function that writes val to
// memory[addr] and returns val + 1.
var minimalCounterWasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	// Type section: (param i32 i32) (result i32)
	0x01, 0x07, 0x01, 0x60, 0x02, 0x7f, 0x7f, 0x01, 0x7f,
	// Function section: 1 func of type 0
	0x03, 0x02, 0x01, 0x00,
	// Memory section: 1 page min
	0x05, 0x03, 0x01, 0x00, 0x01,
	// Export section: "memory" (mem 0), "store" (func 0)
	0x07, 0x12, 0x02,
	0x06, 'm', 'e', 'm', 'o', 'r', 'y', 0x02, 0x00,
	0x05, 's', 't', 'o', 'r', 'e', 0x00, 0x00,
	// Code section: local.get 0, local.get 1, i32.store align=2 offset=0, local.get 1, i32.const 1, i32.add, end
	0x0a, 0x10, 0x01, 0x0e, 0x00,
	0x20, 0x00, 0x20, 0x01, 0x36, 0x02, 0x00,
	0x20, 0x01, 0x41, 0x01, 0x6a,
	0x0b,
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = orig }()
	fn()
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestSuperpowersCLIEndToEnd(t *testing.T) {
	dir := t.TempDir()
	wasmPath := filepath.Join(dir, "counter.wasm")
	if err := os.WriteFile(wasmPath, minimalCounterWasm, 0o600); err != nil {
		t.Fatal(err)
	}

	automation.Configure(automation.Options{JSON: true})
	t.Cleanup(automation.Reset)

	// 1. wago explain --replay-tiers --arch arm64
	explainOut := captureStdout(t, func() {
		root.Dispatch("wago", []string{"explain", "--replay-tiers", "--arch", "arm64", wasmPath})
	})
	var explainPayload map[string]any
	if err := json.Unmarshal([]byte(explainOut), &explainPayload); err != nil {
		t.Fatalf("explain JSON invalid: %v\n%s", err, explainOut)
	}
	if explainPayload["arch"] != "arm64" {
		t.Fatalf("explain arch = %v, want arm64", explainPayload["arch"])
	}

	// 2. wago record + wago diagnose --emit-test
	casePath := filepath.Join(dir, "counter.wcase")
	testOutPath := filepath.Join(dir, "repro_test.go")
	_ = captureStdout(t, func() {
		root.Dispatch("wago", []string{"record", "-e", "store", "--args", "16,41", "-o", casePath, wasmPath})
	})
	diagOut := captureStdout(t, func() {
		root.Dispatch("wago", []string{"diagnose", "--emit-test", testOutPath, "--test-name", "TestCounterRepro", casePath})
	})
	var diagPayload map[string]any
	if err := json.Unmarshal([]byte(diagOut), &diagPayload); err != nil {
		t.Fatalf("diagnose JSON invalid: %v\n%s", err, diagOut)
	}
	if diagPayload["divergence_found"] != false {
		t.Fatalf("expected no divergence: %s", diagOut)
	}
	if _, err := os.Stat(testOutPath); err != nil {
		t.Fatalf("expected emitted test file at %s: %v", testOutPath, err)
	}

	// 3. wago checkpoint + wago fork + wago diff
	basePath := filepath.Join(dir, "base.wags")
	branchAPath := filepath.Join(dir, "branch-a.wags")
	branchBPath := filepath.Join(dir, "branch-b.wags")
	deltaPath := filepath.Join(dir, "branch-b.wagd")

	_ = captureStdout(t, func() {
		root.Dispatch("wago", []string{"checkpoint", "--invoke", "store", "--args", "0,10", "-o", basePath, wasmPath})
	})
	_ = captureStdout(t, func() {
		root.Dispatch("wago", []string{"fork", "--wasm", wasmPath, "--invoke", "store", "--args", "64,111", "-o", branchAPath, basePath})
	})
	_ = captureStdout(t, func() {
		root.Dispatch("wago", []string{"fork", "--wasm", wasmPath, "--invoke", "store", "--args", "64,222", "-o", branchBPath, "--delta", deltaPath, basePath})
	})
	if _, err := os.Stat(deltaPath); err != nil {
		t.Fatalf("expected delta file at %s: %v", deltaPath, err)
	}
	diffOut := captureStdout(t, func() {
		root.Dispatch("wago", []string{"diff", branchAPath, branchBPath})
	})
	var diffPayload map[string]any
	if err := json.Unmarshal([]byte(diffOut), &diffPayload); err != nil {
		t.Fatalf("diff JSON invalid: %v\n%s", err, diffOut)
	}
	if diffPayload["equal"] != false {
		t.Fatalf("expected branches to differ: %s", diffOut)
	}
}
