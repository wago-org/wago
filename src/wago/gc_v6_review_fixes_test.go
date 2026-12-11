// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (arm64 || amd64) && !windows

package wago

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestV6RecursiveLeafInlinerPreservesFactorialAndLocals(t *testing.T) {
	// Build a Wasm module with factorial(n) declaring 6 extra i32 locals
	// (so it falls through inlineSelfRecursiveOneLevel to inlineRecursiveLeafFunc):
	//   if (n == 0) return 1
	//   return n * factorial(n - 1)
	wasmBytes := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		// Type section: 1 func type (i32) -> (i32)
		0x01, 0x06, 0x01, 0x60, 0x01, 0x7f, 0x01, 0x7f,
		// Function section: func 0 -> type 0
		0x03, 0x02, 0x01, 0x00,
		// Export section: "fact" -> func 0
		0x07, 0x08, 0x01, 0x04, 'f', 'a', 'c', 't', 0x00, 0x00,
		// Code section: 1 body (23 bytes)
		0x0a, 0x19, 0x01, 0x17,
		0x01, 0x06, 0x7f, // 6 i32 locals
		0x20, 0x00, // local.get 0
		0x45,       // i32.eqz
		0x04, 0x40, // if (void)
		0x41, 0x01, // i32.const 1
		0x0f,       // return
		0x0b,       // end
		0x20, 0x00, // local.get 0
		0x20, 0x00, // local.get 0
		0x41, 0x01, // i32.const 1
		0x6b,       // i32.sub
		0x10, 0x00, // call 0
		0x6c, // i32.mul
		0x0b, // end
	}
	m, err := wasm.DecodeModule(wasmBytes)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = shared.OptimizeWasmGCModule(m)

	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences)
	compiled, err := Compile(cfg, wasmBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer compiled.Close()
	inst, err := Instantiate(compiled, InstantiateOptions{GC: GCConfig{Profile: GCProfileSluice}})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()

	for _, tc := range []struct {
		n, want uint64
	}{
		{0, 1}, {1, 1}, {2, 2}, {3, 6}, {5, 120},
	} {
		res, err := inst.Invoke("fact", tc.n)
		if err != nil || len(res) != 1 || res[0] != tc.want {
			t.Fatalf("fact(%d) = %v (err=%v), want %d", tc.n, res, err, tc.want)
		}
	}
}

func TestV6CachedInvokeTrapRecoveryAndCleanup(t *testing.T) {
	// Module with (type 0 (struct (field (mut i32)))) and func "run"(i32)->i32:
	// when arg == 0, dereferences ref.null 0 via struct.get 0 0 (must trap as error,
	// never panic, and leave instance usable for subsequent calls).
	wasmBytes := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		// Type section: type 0 = struct { mut i32 }, type 1 = func (i32) -> (i32)
		0x01, 0x0a, 0x02,
		0x5f, 0x01, 0x7f, 0x01,
		0x60, 0x01, 0x7f, 0x01, 0x7f,
		// Function section
		0x03, 0x02, 0x01, 0x01,
		// Export section: "run" -> func 0
		0x07, 0x07, 0x01, 0x03, 'r', 'u', 'n', 0x00, 0x00,
		// Code section (24 bytes)
		0x0a, 0x1a, 0x01, 0x18,
		0x00,       // 0 locals
		0x20, 0x00, // local.get 0
		0x45,       // i32.eqz
		0x04, 0x7f, // if (result i32)
		0xd0, 0x00, // ref.null 0
		0xfb, 0x02, 0x00, 0x00, // struct.get 0 0
		0x05,       // else
		0x20, 0x00, // local.get 0
		0xfb, 0x00, 0x00, // struct.new 0
		0xfb, 0x02, 0x00, 0x00, // struct.get 0 0
		0x0b, // end
		0x0b, // end
	}
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences)
	compiled, err := Compile(cfg, wasmBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer compiled.Close()
	inst, err := Instantiate(compiled, InstantiateOptions{GC: GCConfig{Profile: GCProfileDredge}})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()

	// Warm up cached invoke path with a valid call first.
	res, err := inst.Invoke("run", 42)
	if err != nil || len(res) != 1 || res[0] != 42 {
		t.Fatalf("warm run(42) = %v (err=%v), want 42", res, err)
	}
	// Trigger null trap -> must return error (no panic!).
	if _, err := inst.Invoke("run", 0); err == nil {
		t.Fatal("expected null-reference trap error for run(0), got nil")
	}
	// Instance must remain usable (admission cleared, store left native).
	res, err = inst.Invoke("run", 99)
	if err != nil || len(res) != 1 || res[0] != 99 {
		t.Fatalf("post-trap run(99) = %v (err=%v), want 99", res, err)
	}
}
