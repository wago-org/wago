// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !windows

package wago

import (
	"os"
	"path/filepath"
	"testing"
)

func TestARM64Memory64MergeResultWithExplicitBounds(t *testing.T) {
	wasmBytes, err := os.ReadFile(filepath.Join("..", "..", "tests", "corpus", "glorp", "memory64_merge_result.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3).WithBoundsChecks(BoundsChecksExplicit)
	compiled, err := Compile(cfg, wasmBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer compiled.Close()
	inst, err := Instantiate(compiled, InstantiateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	for i := 0; i < 2; i++ {
		got, err := inst.Invoke("benchmark")
		if err != nil || len(got) != 1 || uint32(got[0]) != 4 {
			t.Fatalf("call %d: got %v, err %v; want 4", i, got, err)
		}
	}
}

func TestARM64Memory64GPPressure(t *testing.T) {
	wasmBytes, err := os.ReadFile(filepath.Join("..", "..", "tests", "corpus", "glorp", "memory64_gp_pressure.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3)
	compiled, err := Compile(cfg, wasmBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer compiled.Close()
	inst, err := Instantiate(compiled, InstantiateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	for i := 0; i < 2; i++ {
		got, err := inst.Invoke("benchmark")
		if err != nil || len(got) != 1 || got[0] != 0 {
			t.Fatalf("call %d: got %v, err %v; want 0", i, got, err)
		}
	}
}
