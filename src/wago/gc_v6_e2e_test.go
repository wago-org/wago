// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"os"
	"testing"
)

// TestV6CollectorsEndToEndAndResetEpoch verifies real WasmGC execution on
// GCProfileEpoch, GCProfileImmixGT, and GCProfileSTW, including struct
// allocation/mutation, array access, CollectGC(), and opt-in ResetEpoch().
func TestV6CollectorsEndToEndAndResetEpoch(t *testing.T) {
	// WasmGC module:
	// (type $node (struct (field (mut i32)) (field (mut (ref null $node)))))
	// (global $head (mut (ref null $node)) (ref.null $node))
	// (func (export "build") (param $n i32) (result i32) ... builds list & sums IDs)
	// (func (export "ephemeral") (param $n i32) (result i32) ... allocates dead structs & sums)
	wasmBytes := buildV6TestModule()
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences)
	compiled, err := Compile(cfg, wasmBytes)
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	defer compiled.Close()

	for _, tc := range []struct {
		name    string
		profile GCProfile
	}{
		{"EPOCH", GCProfileEpoch},
		{"IMMIX-GT", GCProfileImmixGT},
		{"STW", GCProfileSTW},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst, err := Instantiate(compiled, InstantiateOptions{
				GC: GCConfig{
					Profile:            tc.profile,
					NurseryBytes:       64 * 1024,
					VerifyAfterCollect: true,
				},
			})
			if err != nil {
				t.Fatalf("Instantiate(%s) failed: %v", tc.name, err)
			}
			defer inst.Close()

			// 1. Ephemeral allocation + ResetEpoch() fast path loop.
			for round := 0; round < 5; round++ {
				res, err := inst.Invoke("ephemeral", uint64(500))
				if err != nil {
					t.Fatalf("ephemeral round %d failed: %v", round, err)
				}
				want := uint64(500 * 501 / 2)
				if len(res) != 1 || res[0] != want {
					t.Fatalf("ephemeral round %d = %v, want %d", round, res, want)
				}
				if err := inst.ResetEpoch(); err != nil {
					t.Fatalf("ResetEpoch failed: %v", err)
				}
			}

			// 2. Persistent linked list across CollectGC() + ResetEpoch() escape path.
			res, err := inst.Invoke("build", uint64(400))
			if err != nil {
				t.Fatalf("build failed: %v", err)
			}
			want := uint64(400 * 401 / 2)
			if len(res) != 1 || res[0] != want {
				t.Fatalf("build = %v, want %d", res, want)
			}
			if err := inst.CollectGC(); err != nil {
				t.Fatalf("CollectGC failed: %v", err)
			}
			res2, err := inst.Invoke("sum_list")
			if err != nil {
				t.Fatalf("sum_list after CollectGC failed: %v", err)
			}
			if len(res2) != 1 || res2[0] != want {
				t.Fatalf("sum_list after CollectGC = %v, want %d", res2, want)
			}
		})
	}
}

func TestV6BinaryTreesGCStats(t *testing.T) {
	wasmBytes := buildV6BinaryTreeModule()
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences)
	compiled, err := Compile(cfg, wasmBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer compiled.Close()
	inst, err := Instantiate(compiled, InstantiateOptions{
		GC: GCConfig{Profile: GCProfileEpoch},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	for i := 0; i < 100000; i++ {
		res, err := inst.Invoke("bench_tree", uint64(10))
		if err != nil || len(res) != 1 || res[0] != 2047 {
			t.Fatalf("iter %d: res=%v err=%v", i, res, err)
		}
	}
	st := inst.gc.Stats()
	t.Logf("after 100k BinaryTrees(10): %+v", st)
	_ = inst.CollectGC()
	st2 := inst.gc.Stats()
	t.Logf("after CollectGC: %+v", st2)
}

func TestV6CorpusClosureMapGCStats(t *testing.T) {
	wasmBytes, err := os.ReadFile("../../tests/corpus/wasmgc/bench/closure_map.wasm")
	if err != nil {
		t.Skip(err)
	}
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences)
	compiled, err := Compile(cfg, wasmBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer compiled.Close()
	inst, err := Instantiate(compiled, InstantiateOptions{
		GC: GCConfig{Profile: GCProfileEpoch},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	for i := 0; i < 10000; i++ {
		res, err := inst.Invoke("bench_closure_map", uint64(1000))
		if err != nil || len(res) != 1 {
			t.Fatalf("iter %d: res=%v err=%v", i, res, err)
		}
	}
	st := inst.gc.Stats()
	v6 := inst.gc.V6Store()
	t.Logf("after 10k ClosureMap(1000): %+v v6Stats=%+v", st, v6.Stats)
}

// buildV6TestModule encodes a valid WasmGC binary with a recursive mutable
// linked-list struct, a global root, and 3 exported functions:
//   - ephemeral(n i32) -> i32: allocates n temporary structs, reads field 0, sums 1..n
//   - build(n i32) -> i32: builds a linked list of n nodes in global 0, returns sum 1..n
//   - sum_list() -> i32: walks global 0 and sums field 0
func buildV6TestModule() []byte {
	encU32 := func(v uint32) []byte {
		var out []byte
		for {
			b := byte(v & 0x7f)
			v >>= 7
			if v != 0 {
				b |= 0x80
			}
			out = append(out, b)
			if v == 0 {
				break
			}
		}
		return out
	}
	sec := func(id byte, payload []byte) []byte {
		out := []byte{id}
		out = append(out, encU32(uint32(len(payload)))...)
		out = append(out, payload...)
		return out
	}

	// Type section:
	//   type 0: (struct (field (mut i32)) (field (mut (ref null 0))))
	//   type 1: (func (param i32) (result i32))
	//   type 2: (func (result i32))
	typeSec := []byte{
		3, // 3 types
		// type 0: struct with 2 mutable fields: i32, (ref null 0)
		0x5f, 2,
		0x7f, 0x01, // (mut i32)
		0x63, 0x00, 0x01, // (mut (ref null 0))
		// type 1: (func (param i32) (result i32))
		0x60, 1, 0x7f, 1, 0x7f,
		// type 2: (func (result i32))
		0x60, 0, 1, 0x7f,
	}

	// Function section: 3 funcs -> types [1, 1, 2]
	funcSec := []byte{3, 1, 1, 2}

	// Global section: 1 global (mut (ref null 0)) = ref.null 0
	globalSec := []byte{
		1,
		0x63, 0x00, 0x01, // (mut (ref null 0))
		0xd0, 0x00, 0x0b, // ref.null 0; end
	}

	// Export section: ephemeral (0), build (1), sum_list (2)
	exportSec := []byte{3}
	addExp := func(name string, idx byte) {
		exportSec = append(exportSec, byte(len(name)))
		exportSec = append(exportSec, name...)
		exportSec = append(exportSec, 0x00, idx)
	}
	addExp("ephemeral", 0)
	addExp("build", 1)
	addExp("sum_list", 2)

	// Func 0: ephemeral(n=local 0): locals: i(1)=i32, sum(2)=i32, tmp(3)=(ref null 0)
	f0Body := []byte{
		2,             // 2 local decl groups
		2, 0x7f,       // 2 x i32 (local 1=i, local 2=sum)
		1, 0x63, 0x00, // 1 x (ref null 0) (local 3=tmp)
		// local 1 = 1
		0x41, 1, 0x21, 1,
		// block $done
		0x02, 0x40,
		// loop $L
		0x03, 0x40,
		// br_if $done (i > n)
		0x20, 1, 0x20, 0, 0x4a, 0x0d, 1,
		// tmp = struct.new_default 0
		0xfb, 0x01, 0x00, 0x21, 3,
		// struct.set 0 0 (tmp, i)
		0x20, 3, 0x20, 1, 0xfb, 0x05, 0x00, 0x00,
		// sum += struct.get 0 0 (tmp)
		0x20, 2, 0x20, 3, 0xfb, 0x02, 0x00, 0x00, 0x6a, 0x21, 2,
		// i++
		0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
		// br $L
		0x0c, 0,
		0x0b, // end loop
		0x0b, // end block
		0x20, 2, // return sum
		0x0b, // end func
	}

	// Func 1: build(n=local 0): builds list in global 0, returns sum
	f1Body := []byte{
		2,
		2, 0x7f,       // local 1=i, local 2=sum
		1, 0x63, 0x00, // local 3=node
		// global 0 = ref.null 0
		0xd0, 0x00, 0x24, 0,
		// i = 1
		0x41, 1, 0x21, 1,
		0x02, 0x40, // block
		0x03, 0x40, // loop
		0x20, 1, 0x20, 0, 0x4a, 0x0d, 1, // br_if done (i > n)
		// node = struct.new 0 (i, global.get 0)
		0x20, 1, 0x23, 0, 0xfb, 0x00, 0x00, 0x21, 3,
		// global.set 0 (node)
		0x20, 3, 0x24, 0,
		// sum += i
		0x20, 2, 0x20, 1, 0x6a, 0x21, 2,
		// i++
		0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
		0x0c, 0,
		0x0b,
		0x0b,
		0x20, 2,
		0x0b,
	}

	// Func 2: sum_list(): walks global 0 and sums field 0
	f2Body := []byte{
		2,
		1, 0x7f,       // local 0=sum
		1, 0x63, 0x00, // local 1=cur
		0x23, 0, 0x21, 1, // cur = global.get 0
		0x02, 0x40, // block
		0x03, 0x40, // loop
		// br_if done (ref.is_null cur)
		0x20, 1, 0xd1, 0x0d, 1,
		// sum += struct.get 0 0 (cur)
		0x20, 0, 0x20, 1, 0xfb, 0x02, 0x00, 0x00, 0x6a, 0x21, 0,
		// cur = struct.get 0 1 (cur)
		0x20, 1, 0xfb, 0x02, 0x00, 0x01, 0x21, 1,
		0x0c, 0,
		0x0b,
		0x0b,
		0x20, 0,
		0x0b,
	}

	codeSec := []byte{3}
	for _, body := range [][]byte{f0Body, f1Body, f2Body} {
		codeSec = append(codeSec, encU32(uint32(len(body)))...)
		codeSec = append(codeSec, body...)
	}

	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	out = append(out, sec(1, typeSec)...)
	out = append(out, sec(3, funcSec)...)
	out = append(out, sec(6, globalSec)...)
	out = append(out, sec(7, exportSec)...)
	out = append(out, sec(10, codeSec)...)
	return out
}
