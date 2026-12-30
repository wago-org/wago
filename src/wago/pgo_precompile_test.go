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

// Multi-function module with a table-0 call_indirect dispatching to func 0 (hot)
// and func 1 (cold), plus exported driver `dispatch(slot, n) -> i32` (func 2).
var pgoIndirectTestWasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	// Type section:
	//   type 0: (i32) -> (i32)
	//   type 1: (i32, i32) -> (i32)
	0x01, 0x0c, 0x02,
	0x60, 0x01, 0x7f, 0x01, 0x7f,
	0x60, 0x02, 0x7f, 0x7f, 0x01, 0x7f,
	// Function section: func 0 (type 0), func 1 (type 0), func 2 (type 1)
	0x03, 0x04, 0x03, 0x00, 0x00, 0x01,
	// Table section: table 0 funcref min 2
	0x04, 0x04, 0x01, 0x70, 0x00, 0x02,
	// Export section: "dispatch" -> func 2
	0x07, 0x0c, 0x01, 0x08, 'd', 'i', 's', 'p', 'a', 't', 'c', 'h', 0x00, 0x02,
	// Element section: table 0 offset 0 -> [func 0, func 1]
	0x09, 0x08, 0x01, 0x00, 0x41, 0x00, 0x0b, 0x02, 0x00, 0x01,
	// Code section:
	//   func 0: x + 3
	//   func 1: x * 5
	//   func 2: loop n times calling call_indirect(type 0, table 0)(acc, slot)
	0x0a, 0x30, 0x03,
	0x07, 0x00, 0x20, 0x00, 0x41, 0x03, 0x6a, 0x0b,
	0x07, 0x00, 0x20, 0x00, 0x41, 0x05, 0x6c, 0x0b,
	0x1e, 0x01, 0x01, 0x7f, // local 2: acc = 0
	0x03, 0x40, // loop
	0x20, 0x02, 0x20, 0x00, 0x11, 0x00, 0x00, 0x21, 0x02, // acc = call_indirect(acc, slot)
	0x20, 0x01, 0x41, 0x01, 0x6b, 0x22, 0x01, // n = n - 1
	0x41, 0x00, 0x4a, 0x0d, 0x00, // br_if 0 (n > 0)
	0x0b,       // end loop
	0x20, 0x02, // return acc
	0x0b,
}

func TestPGOCollectorLiveCountsRoundTripAndPIC(t *testing.T) {
	if runtime.GOARCH != "arm64" && runtime.GOARCH != "amd64" {
		t.Skip("PGOCollector runtime instrumentation is enabled on arm64/amd64")
	}
	cacheDir := t.TempDir()
	col := wago.NewPGOCollector()
	collectCfg := wago.NewRuntimeConfig().
		WithFunctionWorkers(1).
		WithCodeCacheDir(cacheDir).
		WithPGOCollector(col)

	c1, err := wago.Compile(collectCfg, pgoIndirectTestWasm)
	if err != nil {
		t.Fatalf("Compile with PGOCollector: %v", err)
	}
	defer c1.Close()

	// Instrumented profiling builds must never populate the .wago disk cache.
	if entries, _ := filepath.Glob(filepath.Join(cacheDir, "*.wago")); len(entries) != 0 {
		t.Fatalf("instrumented build unexpectedly wrote cache files: %v", entries)
	}

	in1, err := wago.Instantiate(c1)
	if err != nil {
		t.Fatalf("Instantiate collected: %v", err)
	}
	defer in1.Close()

	// Call slot 0 (func 0: +3) 100 times via call_indirect.
	r1, err := in1.Invoke("dispatch", 0, 100)
	if err != nil || len(r1) != 1 || r1[0] != 300 {
		t.Fatalf("collected dispatch(0, 100): res=%v err=%v", r1, err)
	}

	snap := col.Snapshot()
	if snap.ModuleSHA256 == "" {
		t.Fatalf("expected non-empty ModuleSHA256 in snapshot")
	}
	if snap.FuncWeights[0] != 100 {
		t.Fatalf("expected func 0 count=100, got %d", snap.FuncWeights[0])
	}
	if snap.FuncWeights[1] != 0 {
		t.Fatalf("expected cold func 1 count=0, got %d", snap.FuncWeights[1])
	}
	if snap.FuncWeights[2] != 1 || snap.NameWeights["dispatch"] != 1 {
		t.Fatalf("expected dispatch count=1, got func=%d name=%d", snap.FuncWeights[2], snap.NameWeights["dispatch"])
	}

	// Marshal -> ParsePGOProfile round-trip.
	encoded, err := snap.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	decoded, err := wago.ParsePGOProfile(encoded)
	if err != nil {
		t.Fatalf("ParsePGOProfile: %v (json=%s)", err, string(encoded))
	}
	if decoded.ModuleSHA256 != snap.ModuleSHA256 || decoded.FuncWeights[0] != 100 || decoded.NameWeights["dispatch"] != 1 {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", decoded, snap)
	}

	// Reset must clear live counters.
	col.Reset()
	if resetSnap := col.Snapshot(); len(resetSnap.FuncWeights) != 0 {
		t.Fatalf("expected empty weights after Reset, got %+v", resetSnap.FuncWeights)
	}

	// Recompile with the collected PGOProfile (activates speculative call_indirect
	// inline PIC for slot 0 -> func 0, while preserving slow-path slot 1 -> func 1).
	pgoCfg := wago.NewRuntimeConfig().WithFunctionWorkers(1).WithPGOProfile(decoded)
	c2, err := wago.Compile(pgoCfg, pgoIndirectTestWasm)
	if err != nil {
		t.Fatalf("Compile with collected PGOProfile: %v", err)
	}
	defer c2.Close()

	in2, err := wago.Instantiate(c2)
	if err != nil {
		t.Fatalf("Instantiate PGO: %v", err)
	}
	defer in2.Close()

	// Fast path (speculative PIC hit on slot 0).
	if rFast, err := in2.Invoke("dispatch", 0, 50); err != nil || len(rFast) != 1 || rFast[0] != 150 {
		t.Fatalf("PGO PIC fast path dispatch(0, 50): res=%v err=%v", rFast, err)
	}
	// Slow path (speculative PIC miss on slot 1: 0*5 = 0, still verifies no miscompile/trap).
	if rSlow, err := in2.Invoke("dispatch", 1, 5); err != nil || len(rSlow) != 1 || rSlow[0] != 0 {
		t.Fatalf("PGO PIC slow path dispatch(1, 5): res=%v err=%v", rSlow, err)
	}
	// Out-of-bounds slot must still trap cleanly on slow path.
	if _, err := in2.Invoke("dispatch", 99, 1); err == nil {
		t.Fatalf("expected trap on out-of-bounds call_indirect slot 99")
	}
}
