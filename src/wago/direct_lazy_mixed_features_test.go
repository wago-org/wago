// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !wago_standalone

package wago

import (
	"context"
	"encoding/binary"
	"testing"
)

// TestMVPFastMixedFeaturesSIMDAndImports verifies that:
//  1. A module containing a SIMD (v128/0xfd) function AND a pure-MVP function
//     compiles and runs both accurately even after the SIMD export triggers full Railshot.
//  2. A module with host imports still compiles pure-MVP local functions cleanly.
//  3. A function containing BOTH a SIMD (0xfd) instruction AND a scalar loop
//     recognized by mvpEmitVecDispatch executes accurately through full Railshot's
//     tryEmitMVPVecLoop bridge.
func TestMVPFastMixedFeaturesSIMDAndImports(t *testing.T) {
	ctx := context.Background()
	cfg := NewRuntimeConfig().WithDeferBoundsChecks(true)
	if GuardPageSupported() {
		cfg = cfg.WithBoundsChecks(BoundsChecksSignalsBased)
	}
	rt := NewRuntime(WithRuntimeConfig(cfg))
	defer rt.Close()

	// 1. Module with both a SIMD export (func 0: i32x4.splat + i32x4.add + extract_lane)
	//    and a pure-MVP export (func 1: i32.add).
	simdAndMVP := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		// Type section: 1 type (i32, i32) -> i32
		0x01, 0x07, 0x01, 0x60, 0x02, 0x7f, 0x7f, 0x01, 0x7f,
		// Function section: 2 funcs of type 0
		0x03, 0x03, 0x02, 0x00, 0x00,
		// Export section: "simd_add" -> 0, "mvp_add" -> 1
		0x07, 0x16, 0x02,
		0x08, 's', 'i', 'm', 'd', '_', 'a', 'd', 'd', 0x00, 0x00,
		0x07, 'm', 'v', 'p', '_', 'a', 'd', 'd', 0x00, 0x01,
		// Code section:
		0x0a, 0x1a, 0x02,
		// func 0: local.get 0; i32x4.splat; local.get 1; i32x4.splat; i32x4.add; i32x4.extract_lane 0; end
		0x10, 0x00,
		0x20, 0x00, 0xfd, 0x11,
		0x20, 0x01, 0xfd, 0x11,
		0xfd, 0xae, 0x01,
		0xfd, 0x1b, 0x00,
		0x0b,
		// func 1: local.get 0; local.get 1; i32.add; end
		0x07, 0x00,
		0x20, 0x00, 0x20, 0x01, 0x6a, 0x0b,
	}
	mod1, err := rt.Compile(simdAndMVP)
	if err != nil {
		t.Fatalf("compile simdAndMVP: %v", err)
	}
	inst1, err := rt.Instantiate(ctx, mod1)
	if err != nil {
		t.Fatalf("instantiate simdAndMVP: %v", err)
	}
	// Trigger full Railshot on SIMD export first, then invoke pure-MVP export.
	if got, err := inst1.Invoke("simd_add", 17, 25); err != nil || len(got) != 1 || got[0] != 42 {
		t.Fatalf("simd_add(17, 25) = %v, %v; want [42]", got, err)
	}
	if got, err := inst1.Invoke("mvp_add", 100, 23); err != nil || len(got) != 1 || got[0] != 123 {
		t.Fatalf("mvp_add(100, 23) = %v, %v; want [123]", got, err)
	}

	// 2. Module with a host import (func 0) + local caller of import (func 1) +
	//    pure-MVP local function calling another pure-MVP local function (func 2 -> func 3).
	withImport := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		// Type section: (i32) -> i32
		0x01, 0x06, 0x01, 0x60, 0x01, 0x7f, 0x01, 0x7f,
		// Import section: env.bump -> func 0 (type 0)
		0x02, 0x0c, 0x01, 0x03, 'e', 'n', 'v', 0x04, 'b', 'u', 'm', 'p', 0x00, 0x00,
		// Function section: 3 local funcs (indices 1, 2, 3)
		0x03, 0x04, 0x03, 0x00, 0x00, 0x00,
		// Export section: "via_host" -> 1, "pure_mvp" -> 2
		0x07, 0x17, 0x02,
		0x08, 'v', 'i', 'a', '_', 'h', 'o', 's', 't', 0x00, 0x01,
		0x08, 'p', 'u', 'r', 'e', '_', 'm', 'v', 'p', 0x00, 0x02,
		// Code section:
		0x0a, 0x1a, 0x03,
		// func 1: local.get 0; call 0 (host); end
		0x06, 0x00, 0x20, 0x00, 0x10, 0x00, 0x0b,
		// func 2: local.get 0; call 3 (local); i32.const 1; i32.add; end
		0x09, 0x00, 0x20, 0x00, 0x10, 0x03, 0x41, 0x01, 0x6a, 0x0b,
		// func 3: local.get 0; i32.const 10; i32.add; end
		0x07, 0x00, 0x20, 0x00, 0x41, 0x0a, 0x6a, 0x0b,
	}
	imports := testImports("env.bump", slotHostFunc(func(_ HostModule, args, results []uint64) {
		results[0] = uint64(uint32(args[0]) + 7)
	}))
	mod2, err := rt.Compile(withImport)
	if err != nil {
		t.Fatalf("compile withImport: %v", err)
	}
	inst2, err := rt.Instantiate(ctx, mod2, WithImports(imports))
	if err != nil {
		t.Fatalf("instantiate withImport: %v", err)
	}
	if got, err := inst2.Invoke("pure_mvp", 5); err != nil || len(got) != 1 || got[0] != 16 {
		t.Fatalf("pure_mvp(5) = %v, %v; want [16]", got, err)
	}
	if got, err := inst2.Invoke("via_host", 5); err != nil || len(got) != 1 || got[0] != 12 {
		t.Fatalf("via_host(5) = %v, %v; want [12]", got, err)
	}

	// 3. Single function containing BOTH a SIMD (0xfd) instruction AND a memory-sum
	//    i64 reduction loop recognized by mvpEmitMemSum64 via tryEmitMVPVecLoop.
	simdWithLoop := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		// Type: (i32) -> i64
		0x01, 0x06, 0x01, 0x60, 0x01, 0x7f, 0x01, 0x7e,
		// Func: 1 func of type 0
		0x03, 0x02, 0x01, 0x00,
		// Memory: 1 page
		0x05, 0x03, 0x01, 0x00, 0x01,
		// Export: "memory", "sum"
		0x07, 0x10, 0x02,
		0x06, 'm', 'e', 'm', 'o', 'r', 'y', 0x02, 0x00,
		0x03, 's', 'u', 'm', 0x00, 0x00,
		// Code:
		0x0a, 0x3c, 0x01,
		0x3a,
		0x02, 0x01, 0x7f, 0x01, 0x7e, // 2 local runs: 1 i32, 1 i64
		0x20, 0x00, 0xfd, 0x11, 0xfd, 0x1b, 0x00, 0x21, 0x00,
		0x42, 0x00, 0x21, 0x02,
		0x02, 0x40,
		0x03, 0x40,
		0x20, 0x00, 0x45, 0x0d, 0x01,
		0x20, 0x02, 0x20, 0x01, 0x29, 0x03, 0x00, 0x7c, 0x21, 0x02,
		0x20, 0x01, 0x41, 0x08, 0x6a, 0x21, 0x01,
		0x20, 0x00, 0x41, 0x01, 0x6b, 0x21, 0x00,
		0x0c, 0x00,
		0x0b,
		0x0b,
		0x20, 0x02,
		0x0b,
	}
	mod3, err := rt.Compile(simdWithLoop)
	if err != nil {
		t.Fatalf("compile simdWithLoop: %v", err)
	}
	inst3, err := rt.Instantiate(ctx, mod3)
	if err != nil {
		t.Fatalf("instantiate simdWithLoop: %v", err)
	}
	mem := inst3.Memory().UnsafeBytes()
	const n = 25
	var want uint64
	for i := 0; i < n; i++ {
		v := uint64(i*7 + 3)
		want += v
		binary.LittleEndian.PutUint64(mem[i*8:], v)
	}
	if got, err := inst3.Invoke("sum", n); err != nil || len(got) != 1 || got[0] != want {
		t.Fatalf("sum(%d) = %v, %v; want [%d]", n, got, err, want)
	}
}
