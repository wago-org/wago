// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/wago-org/wago/src/wago"
)

// Minimal valid Wasm module exporting `sum(n: i32) -> i32` (loop summing 1..n).
var pgoCacheTestWasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	// Type section: (i32) -> (i32)
	0x01, 0x06, 0x01, 0x60, 0x01, 0x7f, 0x01, 0x7f,
	// Function section: 1 func of type 0
	0x03, 0x02, 0x01, 0x00,
	// Export section: "sum" -> func 0
	0x07, 0x07, 0x01, 0x03, 's', 'u', 'm', 0x00, 0x00,
	// Code section: local i32 acc=0; loop { acc += n; n -= 1; br_if 0 (n > 0) }; return acc
	0x0a, 0x1e, 0x01, 0x1c, 0x01, 0x01, 0x7f,
	0x03, 0x40, // loop
	0x20, 0x01, 0x20, 0x00, 0x6a, 0x21, 0x01, // acc = acc + n
	0x20, 0x00, 0x41, 0x01, 0x6b, 0x22, 0x00, // n = n - 1 (tee)
	0x41, 0x00, 0x4a, 0x0d, 0x00, // br_if 0 (n >_s 0)
	0x0b,       // end loop
	0x20, 0x01, // return acc
	0x0b, // end func
}

func TestOfflinePGOProfileCompileAndRun(t *testing.T) {
	prof, err := wago.ParsePGOProfile([]byte(`{
		"version": 1,
		"func_weights": {"0": 50000},
		"name_weights": {"sum": 25000}
	}`))
	if err != nil {
		t.Fatalf("ParsePGOProfile: %v", err)
	}
	cfg := wago.NewRuntimeConfig().WithFunctionWorkers(1).WithPGOProfile(prof)
	c, err := wago.Compile(cfg, pgoCacheTestWasm)
	if err != nil {
		t.Fatalf("Compile with PGO: %v", err)
	}
	defer c.Close()

	inst, err := wago.Instantiate(c)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	res, err := inst.Invoke("sum", 100)
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if len(res) != 1 || res[0] != 5050 {
		t.Fatalf("got %v, want [5050]", res)
	}
}

func TestPrecompiledCodeCacheMissHitAndTamperRecovery(t *testing.T) {
	if runtime.GOARCH != "arm64" && runtime.GOARCH != "amd64" {
		t.Skip("precompiled .wago code cache is enabled on arm64/amd64")
	}
	cacheDir := t.TempDir()
	cfg := wago.NewRuntimeConfig().WithFunctionWorkers(1).WithCodeCacheDir(cacheDir)

	// 1. Cold compile (cache miss -> populates .wago file).
	c1, err := wago.Compile(cfg, pgoCacheTestWasm)
	if err != nil {
		t.Fatalf("cold Compile: %v", err)
	}
	in1, err := wago.Instantiate(c1)
	if err != nil {
		c1.Close()
		t.Fatalf("cold Instantiate: %v", err)
	}
	r1, err := in1.Invoke("sum", 1000)
	in1.Close()
	c1.Close()
	if err != nil || len(r1) != 1 || r1[0] != 500500 {
		t.Fatalf("cold Invoke: res=%v err=%v", r1, err)
	}

	entries, err := filepath.Glob(filepath.Join(cacheDir, "*.wago"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 .wago cache artifact, got %v (err=%v)", entries, err)
	}

	// 2. Warm compile (cache hit -> loads page-aligned .wago artifact).
	c2, err := wago.Compile(cfg, pgoCacheTestWasm)
	if err != nil {
		t.Fatalf("warm Compile: %v", err)
	}
	in2, err := wago.Instantiate(c2)
	if err != nil {
		c2.Close()
		t.Fatalf("warm Instantiate: %v", err)
	}
	r2, err := in2.Invoke("sum", 1000)
	in2.Close()
	c2.Close()
	if err != nil || len(r2) != 1 || r2[0] != 500500 {
		t.Fatalf("warm Invoke: res=%v err=%v", r2, err)
	}

	// 3. Tampered .wago artifact must be rejected and safely recompiled.
	raw, err := os.ReadFile(entries[0])
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	raw[len(raw)-1] ^= 0xFF
	if err := os.WriteFile(entries[0], raw, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	c3, err := wago.Compile(cfg, pgoCacheTestWasm)
	if err != nil {
		t.Fatalf("tampered fallback Compile: %v", err)
	}
	in3, err := wago.Instantiate(c3)
	if err != nil {
		c3.Close()
		t.Fatalf("tampered fallback Instantiate: %v", err)
	}
	r3, err := in3.Invoke("sum", 1000)
	in3.Close()
	c3.Close()
	if err != nil || len(r3) != 1 || r3[0] != 500500 {
		t.Fatalf("tampered fallback Invoke: res=%v err=%v", r3, err)
	}
}
