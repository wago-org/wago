// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (arm64 || amd64) && !windows

package wago

import (
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	v6gc "github.com/wago-org/wago/internal/gc"
)

func BenchmarkCageVsLegacyEphemeral(b *testing.B) {
	wasmBytes := buildV6TestModule()
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences)
	compiled, err := Compile(cfg, wasmBytes)
	if err != nil {
		b.Fatal(err)
	}
	defer compiled.Close()

	for _, tc := range []struct {
		name       string
		profile    GCProfile
		resetEpoch bool
	}{
		{"LegacyThroughput", GCProfileThroughput, false},
		{"LegacyTiny", GCProfileTiny, false},
		{"V6_SLUICE", GCProfileSluice, false},
		{"V6_SLUICE_ResetEpoch", GCProfileSluice, true},
		{"V6_DREDGE", GCProfileDredge, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			inst, err := Instantiate(compiled, InstantiateOptions{
				GC: GCConfig{Profile: tc.profile},
			})
			if err != nil {
				b.Fatal(err)
			}
			defer inst.Close()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := inst.Invoke("ephemeral", uint64(2000))
				if err != nil || len(res) != 1 || res[0] != 2000*2001/2 {
					b.Fatalf("ephemeral failed: res=%v err=%v", res, err)
				}
				if tc.resetEpoch {
					_ = inst.ResetEpoch()
				}
			}
		})
	}
}

func BenchmarkCageVsLegacyPersistentList(b *testing.B) {
	wasmBytes := buildV6TestModule()
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences)
	compiled, err := Compile(cfg, wasmBytes)
	if err != nil {
		b.Fatal(err)
	}
	defer compiled.Close()

	for _, tc := range []struct {
		name    string
		profile GCProfile
	}{
		{"LegacyThroughput", GCProfileThroughput},
		{"LegacyTiny", GCProfileTiny},
		{"V6_SLUICE", GCProfileSluice},
		{"V6_DREDGE", GCProfileDredge},
	} {
		b.Run(tc.name, func(b *testing.B) {
			inst, err := Instantiate(compiled, InstantiateOptions{
				GC: GCConfig{Profile: tc.profile},
			})
			if err != nil {
				b.Fatal(err)
			}
			defer inst.Close()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := inst.Invoke("build", uint64(2000)); err != nil {
					b.Fatal(err)
				}
				res, err := inst.Invoke("sum_list")
				if err != nil || len(res) != 1 || res[0] != 2000*2001/2 {
					b.Fatalf("sum_list failed: res=%v err=%v", res, err)
				}
			}
		})
	}
}

func BenchmarkGCColdStart1000Stores(b *testing.B) {
	eng, err := v6gc.NewEngine(v6gc.Config{Mode: v6gc.ModeSluice})
	if err != nil {
		b.Fatal(err)
	}
	defer eng.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		stores := make([]*v6gc.Store, 1000)
		for j := range stores {
			st, err := eng.NewStore(v6gc.Config{Mode: v6gc.ModeSluice})
			if err != nil {
				b.Fatal(err)
			}
			stores[j] = st
		}
		for _, st := range stores {
			st.Close()
		}
	}
}

// buildV6BinaryTreeModule builds a WasmGC module implementing recursive
// BinaryTrees:
//
//	type 0: (struct (field i32) (field (ref null 0)) (field (ref null 0)))
//	bench_tree(depth i32) -> i32: allocates 2^(depth+1)-1 nodes and sums field 0
func buildV6BinaryTreeModule() []byte {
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

	// Types:
	//   0: (struct (field i32) (field (ref null 0)) (field (ref null 0)))
	//   1: (func (param i32) (result (ref null 0)))   -- make_tree
	//   2: (func (param (ref null 0)) (result i32))   -- check_tree
	//   3: (func (param i32) (result i32))            -- bench_tree
	typeSec := []byte{
		4,
		0x5f, 3, 0x7f, 0x00, 0x63, 0x00, 0x00, 0x63, 0x00, 0x00,
		0x60, 1, 0x7f, 1, 0x63, 0x00,
		0x60, 1, 0x63, 0x00, 1, 0x7f,
		0x60, 1, 0x7f, 1, 0x7f,
	}
	funcSec := []byte{3, 1, 2, 3}
	exportSec := []byte{1}
	name := "bench_tree"
	exportSec = append(exportSec, byte(len(name)))
	exportSec = append(exportSec, name...)
	exportSec = append(exportSec, 0x00, 2)

	// f0: make_tree(depth=local 0) -> (ref null 0)
	f0 := []byte{
		0,             // no extra locals
		0x20, 0, 0x45, // local.get 0; i32.eqz
		0x04, 0x40, // if (void)
		0x41, 1, 0xd0, 0x00, 0xd0, 0x00, 0xfb, 0x00, 0x00, 0x0f, // struct.new 0 (1, null, null); return
		0x0b, // end if
		0x41, 1,
		0x20, 0, 0x41, 1, 0x6b, 0x10, 0, // call make_tree(depth-1)
		0x20, 0, 0x41, 1, 0x6b, 0x10, 0, // call make_tree(depth-1)
		0xfb, 0x00, 0x00, // struct.new 0
		0x0b,
	}
	// f1: check_tree(n=local 0) -> i32
	f1 := []byte{
		0,
		0x20, 0, 0xd1, // ref.is_null n
		0x04, 0x40,
		0x41, 0, 0x0f, // return 0
		0x0b,
		0x20, 0, 0xfb, 0x02, 0x00, 0x00, // struct.get 0 0 n
		0x20, 0, 0xfb, 0x02, 0x00, 0x01, 0x10, 1, 0x6a, // + check_tree(n.left)
		0x20, 0, 0xfb, 0x02, 0x00, 0x02, 0x10, 1, 0x6a, // + check_tree(n.right)
		0x0b,
	}
	// f2: bench_tree(depth=local 0) -> i32
	f2 := []byte{
		0,
		0x20, 0, 0x10, 0, 0x10, 1,
		0x0b,
	}
	codeSec := []byte{3}
	for _, body := range [][]byte{f0, f1, f2} {
		codeSec = append(codeSec, encU32(uint32(len(body)))...)
		codeSec = append(codeSec, body...)
	}
	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	out = append(out, sec(1, typeSec)...)
	out = append(out, sec(3, funcSec)...)
	out = append(out, sec(7, exportSec)...)
	out = append(out, sec(10, codeSec)...)
	return out
}

// buildV6ArrayModule builds a WasmGC module allocating (array (mut i32)),
// filling arr[i] = i+1 via array.set, then summing via array.len + array.get.
func buildV6ArrayModule() []byte {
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
	typeSec := []byte{
		2,
		0x5e, 0x7f, 0x01, // type 0: (array (mut i32))
		0x60, 1, 0x7f, 1, 0x7f, // type 1: (func (param i32) (result i32))
	}
	funcSec := []byte{1, 1}
	exportSec := []byte{1}
	name := "array_sum"
	exportSec = append(exportSec, byte(len(name)))
	exportSec = append(exportSec, name...)
	exportSec = append(exportSec, 0x00, 0)

	// f0: array_sum(n=local 0): locals: i(1)=i32, sum(2)=i32, len(3)=i32, arr(4)=(ref null 0)
	f0 := []byte{
		2,
		3, 0x7f,
		1, 0x63, 0x00,
		// arr = array.new_default 0 (n)
		0x20, 0, 0xfb, 0x07, 0x00, 0x21, 4,
		// len = array.len arr
		0x20, 4, 0xfb, 0x0f, 0x21, 3,
		// Fill loop: for i = 0; i < len; i++ { arr[i] = i + 1 }
		0x41, 0, 0x21, 1,
		0x02, 0x40, 0x03, 0x40,
		0x20, 1, 0x20, 3, 0x4e, 0x0d, 1, // br_if done (i >= len)
		0x20, 4, 0x20, 1, 0x20, 1, 0x41, 1, 0x6a, 0xfb, 0x0e, 0x00, // array.set 0 (arr, i, i+1)
		0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
		0x0c, 0, 0x0b, 0x0b,
		// Sum loop: for i = 0; i < len; i++ { sum += arr[i] }
		0x41, 0, 0x21, 1,
		0x02, 0x40, 0x03, 0x40,
		0x20, 1, 0x20, 3, 0x4e, 0x0d, 1,
		0x20, 2, 0x20, 4, 0x20, 1, 0xfb, 0x0b, 0x00, 0x6a, 0x21, 2, // sum += array.get 0 (arr, i)
		0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
		0x0c, 0, 0x0b, 0x0b,
		0x20, 2,
		0x0b,
	}
	codeSec := []byte{1}
	codeSec = append(codeSec, encU32(uint32(len(f0)))...)
	codeSec = append(codeSec, f0...)
	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	out = append(out, sec(1, typeSec)...)
	out = append(out, sec(3, funcSec)...)
	out = append(out, sec(7, exportSec)...)
	out = append(out, sec(10, codeSec)...)
	return out
}

func BenchmarkGCBinaryTrees(b *testing.B) {
	wasmBytes := buildV6BinaryTreeModule()
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences)
	compiled, err := Compile(cfg, wasmBytes)
	if err != nil {
		b.Fatal(err)
	}
	defer compiled.Close()
	for _, tc := range []struct {
		name    string
		profile GCProfile
	}{
		{"V6_SLUICE", GCProfileSluice},
		{"V6_DREDGE", GCProfileDredge},
	} {
		b.Run(tc.name, func(b *testing.B) {
			inst, err := Instantiate(compiled, InstantiateOptions{
				GC: GCConfig{Profile: tc.profile},
			})
			if err != nil {
				b.Fatal(err)
			}
			defer inst.Close()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := inst.Invoke("bench_tree", uint64(10))
				if err != nil || len(res) != 1 || res[0] != 2047 {
					b.Fatalf("bench_tree failed: res=%v err=%v", res, err)
				}
			}
		})
	}
}

func BenchmarkGCArraySum(b *testing.B) {
	wasmBytes := buildV6ArrayModule()
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences)
	compiled, err := Compile(cfg, wasmBytes)
	if err != nil {
		b.Fatal(err)
	}
	defer compiled.Close()
	for _, tc := range []struct {
		name    string
		profile GCProfile
	}{
		{"V6_SLUICE", GCProfileSluice},
		{"V6_DREDGE", GCProfileDredge},
	} {
		b.Run(tc.name, func(b *testing.B) {
			inst, err := Instantiate(compiled, InstantiateOptions{
				GC: GCConfig{Profile: tc.profile},
			})
			if err != nil {
				b.Fatal(err)
			}
			defer inst.Close()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := inst.Invoke("array_sum", uint64(1024))
				if err != nil || len(res) != 1 || res[0] != 1024*1025/2 {
					b.Fatalf("array_sum failed: res=%v err=%v", res, err)
				}
			}
		})
	}
}

func benchmarkV6CorpusFile(b *testing.B, file, export string, arg, wantVal uint64) {
	b.Helper()
	wasmBytes, err := os.ReadFile(filepath.Join("../../tests/corpus/wasmgc/bench", file))
	if err != nil {
		b.Skipf("corpus file %s unavailable: %v", file, err)
	}
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences)
	compiled, err := Compile(cfg, wasmBytes)
	if err != nil {
		b.Fatal(err)
	}
	defer compiled.Close()
	for _, tc := range []struct {
		name    string
		profile GCProfile
	}{
		{"V6_SLUICE", GCProfileSluice},
		{"V6_DREDGE", GCProfileDredge},
	} {
		b.Run(tc.name, func(b *testing.B) {
			inst, err := Instantiate(compiled, InstantiateOptions{
				GC: GCConfig{Profile: tc.profile},
			})
			if err != nil {
				b.Fatal(err)
			}
			defer inst.Close()
			want, err := inst.Invoke(export, arg)
			if err != nil || len(want) != 1 || want[0] != wantVal {
				b.Fatalf("%s warmup failed: res=%v want=%d err=%v", export, want, wantVal, err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := inst.Invoke(export, arg)
				if err != nil || len(res) != 1 || res[0] != wantVal {
					b.Fatalf("%s failed: res=%v want=%d err=%v", export, res, wantVal, err)
				}
			}
		})
	}
}

func BenchmarkGCCorpusBST(b *testing.B) {
	benchmarkV6CorpusFile(b, "splay_tree.wasm", "bench_bst", 256, 8630406)
}

func BenchmarkGCCorpusClosureMap(b *testing.B) {
	benchmarkV6CorpusFile(b, "closure_map.wasm", "bench_closure_map", 1000, 1502500)
}

func BenchmarkGCCorpusByteArrayHash(b *testing.B) {
	benchmarkV6CorpusFile(b, "byte_array_hash.wasm", "bench_byte_hash", 2048, 918388165)
}

func BenchmarkGCCompile(b *testing.B) {
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences)
	bstBytes, _ := os.ReadFile("../../tests/corpus/wasmgc/bench/splay_tree.wasm")
	for _, tc := range []struct {
		name  string
		bytes []byte
	}{
		{"BinaryTrees", buildV6BinaryTreeModule()},
		{"CorpusBST", bstBytes},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				c, err := Compile(cfg, tc.bytes)
				if err != nil {
					b.Fatal(err)
				}
				c.Close()
			}
		})
	}
}

func TestGCCompileAndRSSReport(t *testing.T) {
	if os.Getenv("WAGO_RUN_RSS_REPORT") != "1" {
		t.Skip("set WAGO_RUN_RSS_REPORT=1 to run compile-time & RSS report")
		return
	}
	readRSSKiB := func() int64 {
		out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
		if err != nil {
			return -1
		}
		v, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		return v
	}

	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences)
	bstBytes, _ := os.ReadFile("../../tests/corpus/wasmgc/bench/splay_tree.wasm")
	cmBytes, _ := os.ReadFile("../../tests/corpus/wasmgc/bench/closure_map.wasm")
	bahBytes, _ := os.ReadFile("../../tests/corpus/wasmgc/bench/byte_array_hash.wasm")

	modules := []struct {
		name  string
		bytes []byte
	}{
		{"Ephemeral/PersistentList", buildV6TestModule()},
		{"BinaryTrees", buildV6BinaryTreeModule()},
		{"ArraySum", buildV6ArrayModule()},
		{"CorpusBST", bstBytes},
		{"CorpusClosureMap", cmBytes},
		{"CorpusByteArrayHash", bahBytes},
	}

	// 1. Compile time (median of 50 compiles after 5 warmups)
	for _, m := range modules {
		if len(m.bytes) == 0 {
			continue
		}
		for i := 0; i < 5; i++ {
			c, err := Compile(cfg, m.bytes)
			if err != nil {
				t.Fatalf("compile %s: %v", m.name, err)
			}
			c.Close()
		}
		const runs = 50
		durs := make([]time.Duration, runs)
		var codeBytes int
		for i := 0; i < runs; i++ {
			t0 := time.Now()
			c, err := Compile(cfg, m.bytes)
			durs[i] = time.Since(t0)
			if err != nil {
				t.Fatalf("compile %s: %v", m.name, err)
			}
			codeBytes = len(c.code)
			c.Close()
		}
		sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
		t.Logf("COMPILE %-26s wasm=%4dB  jit=%5dB  median=%8.1f us  p95=%8.1f us",
			m.name, len(m.bytes), codeBytes,
			float64(durs[runs/2].Nanoseconds())/1000.0,
			float64(durs[(runs*95)/100].Nanoseconds())/1000.0)
	}

	// 2. RSS: baseline -> 1000 cold Stores -> steady-state BinaryTrees peak -> post-CollectGC + decay
	goruntime.GC()
	baseRSS := readRSSKiB()
	t.Logf("RSS baseline (Go test process): %.2f MiB", float64(baseRSS)/1024.0)

	eng, err := v6gc.NewEngine(v6gc.Config{Mode: v6gc.ModeSluice})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	stores := make([]*v6gc.Store, 1000)
	for i := range stores {
		st, err := eng.NewStore(v6gc.Config{Mode: v6gc.ModeSluice})
		if err != nil {
			t.Fatal(err)
		}
		stores[i] = st
	}
	coldDur := time.Since(t0)
	cold1000RSS := readRSSKiB()
	t.Logf("RSS +1000 cold EPOCH Stores (16 GiB virtual cage): %.2f MiB (delta +%.2f MiB, %.2f KiB/store, init=%.2f ms)",
		float64(cold1000RSS)/1024.0, float64(cold1000RSS-baseRSS)/1024.0, float64(cold1000RSS-baseRSS)/1000.0, float64(coldDur.Microseconds())/1000.0)
	for _, st := range stores {
		st.Close()
	}
	eng.Close()

	// Steady-state BinaryTrees(10) peak RSS & post-CollectGC + decay RSS
	cBT, err := Compile(cfg, buildV6BinaryTreeModule())
	if err != nil {
		t.Fatal(err)
	}
	defer cBT.Close()
	for _, tc := range []struct {
		name    string
		profile GCProfile
	}{
		{"SLUICE", GCProfileSluice},
		{"DREDGE", GCProfileDredge},
	} {
		goruntime.GC()
		beforeRSS := readRSSKiB()
		inst, err := Instantiate(cBT, InstantiateOptions{GC: GCConfig{Profile: tc.profile}})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 10000; i++ {
			if _, err := inst.Invoke("bench_tree", uint64(10)); err != nil {
				t.Fatal(err)
			}
		}
		peakRSS := readRSSKiB()
		_ = inst.CollectGC()
		v6st := inst.gc.V6Store()
		committedBeforeDecay := v6st.Engine.Cage.CommittedChunks() * 32768
		// Trigger decay past the default 500ms window.
		time.Sleep(600 * time.Millisecond)
		v6st.ResetEpoch()
		committedAfterDecay := v6st.Engine.Cage.CommittedChunks() * 32768
		postDecayRSS := readRSSKiB()
		t.Logf("RSS %-8s BinaryTrees(10)x10k: before=%.2f MiB  peak=%.2f MiB (+%.2f MiB)  post-decay=%.2f MiB  cageCommitted: %.2f MiB -> %.2f MiB",
			tc.name,
			float64(beforeRSS)/1024.0,
			float64(peakRSS)/1024.0, float64(peakRSS-beforeRSS)/1024.0,
			float64(postDecayRSS)/1024.0,
			float64(committedBeforeDecay)/(1024*1024),
			float64(committedAfterDecay)/(1024*1024))
		inst.Close()
	}
}

// buildV6PersistentRetainedHeapModule constructs a WasmGC module representing a
// persistent/long-running service heap:
//   - global 0 holds an array<ref null $node> of N slots (live retained working set)
//   - init(slots, chainLen): populates all slots with chains of chainLen nodes
//   - churn(slotIdx, replaceCount, chainLen): replaces replaceCount slots with fresh
//     chains and returns a checksum (forcing continuous Minor + Major GC cycles
//     over a large live tenured graph where DREDGE's concurrent Green-Tea SIMD
//     marking & sweeping runs off-thread vs SLUICE's inline mutator-thread marking).
func buildV6PersistentRetainedHeapModule() []byte {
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
	// Types:
	//   0: (struct (field (mut i32)) (field (mut (ref null 0))))
	//   1: (array (mut (ref null 0)))
	//   2: (func (param i32 i32) (result i32))          ;; init(slots, chainLen)
	//   3: (func (param i32 i32 i32) (result i32))      ;; churn(startSlot, replaceCount, chainLen)
	typeSec := []byte{
		4,
		0x5f, 2, 0x7f, 0x01, 0x63, 0x00, 0x01,
		0x5e, 0x63, 0x00, 0x01,
		0x60, 2, 0x7f, 0x7f, 1, 0x7f,
		0x60, 3, 0x7f, 0x7f, 0x7f, 1, 0x7f,
	}
	funcSec := []byte{2, 2, 3}
	globalSec := []byte{
		1,
		0x63, 0x01, 0x01, // (mut (ref null 1))
		0xd0, 0x01, 0x0b, // ref.null 1; end
	}
	exportSec := []byte{2}
	addExp := func(name string, idx byte) {
		exportSec = append(exportSec, byte(len(name)))
		exportSec = append(exportSec, name...)
		exportSec = append(exportSec, 0x00, idx)
	}
	addExp("init", 0)
	addExp("churn", 1)

	// func 0: init(slots:0, chainLen:1) -> i32
	// locals: arr(2): (ref null 1), i(3): i32, j(4): i32, head(5): (ref null 0)
	initBody := []byte{
		3,             // 3 local runs
		1, 0x63, 0x01, // local 2: (ref null 1)
		2, 0x7f, // local 3, 4: i32
		1, 0x63, 0x00, // local 5: (ref null 0)
		// arr = array.new_default 1 (slots)
		0x20, 0, 0xfb, 7, 1, 0x22, 2, 0x24, 0, // global.set 0
		// i = 0
		0x02, 0x40,
		0x03, 0x40,
		0x20, 3, 0x20, 0, 0x4e, 0x0d, 1, // br_if 1 (i >= slots)
		// head = null; j = 0
		0xd0, 0x00, 0x21, 5,
		0x41, 0, 0x21, 4,
		0x02, 0x40,
		0x03, 0x40,
		0x20, 4, 0x20, 1, 0x4e, 0x0d, 1, // br_if 1 (j >= chainLen)
		// head = struct.new 0 (i+j, head)
		0x20, 3, 0x20, 4, 0x6a, 0x20, 5, 0xfb, 0, 0, 0x21, 5,
		0x20, 4, 0x41, 1, 0x6a, 0x21, 4,
		0x0c, 0,
		0x0b, 0x0b,
		// array.set 1 (arr, i, head)
		0x20, 2, 0x20, 3, 0x20, 5, 0xfb, 14, 1,
		0x20, 3, 0x41, 1, 0x6a, 0x21, 3,
		0x0c, 0,
		0x0b, 0x0b,
		0x20, 0,
		0x0b,
	}

	// func 1: churn(startSlot:0, replaceCount:1, chainLen:2) -> i32
	// locals: arr(3): (ref null 1), len(4): i32, i(5): i32, j(6): i32, idx(7): i32, sum(8): i32, head(9): (ref null 0)
	churnBody := []byte{
		3,
		1, 0x63, 0x01, // local 3: arr
		5, 0x7f, // locals 4..8: len, i, j, idx, sum
		1, 0x63, 0x00, // local 9: head
		// arr = global.get 0; len = array.len arr
		0x23, 0, 0x22, 3, 0xfb, 15, 0x21, 4,
		0x02, 0x40,
		0x03, 0x40,
		0x20, 5, 0x20, 1, 0x4e, 0x0d, 1, // br_if 1 (i >= replaceCount)
		// head = null; j = 0
		0xd0, 0x00, 0x21, 9,
		0x41, 0, 0x21, 6,
		0x02, 0x40,
		0x03, 0x40,
		0x20, 6, 0x20, 2, 0x4e, 0x0d, 1, // br_if 1 (j >= chainLen)
		0x20, 0, 0x20, 5, 0x6a, 0x20, 6, 0x6a, 0x20, 9, 0xfb, 0, 0, 0x21, 9,
		0x20, 6, 0x41, 1, 0x6a, 0x21, 6,
		0x0c, 0,
		0x0b, 0x0b,
		// idx = (startSlot + i) & (len - 1)
		0x20, 0, 0x20, 5, 0x6a, 0x20, 4, 0x41, 1, 0x6b, 0x71, 0x21, 7,
		// sum += struct.get 0 0 (array.get 1 arr idx)
		0x20, 8, 0x20, 3, 0x20, 7, 0xfb, 11, 1, 0xfb, 2, 0, 0, 0x6a, 0x21, 8,
		// array.set 1 (arr, idx, head)
		0x20, 3, 0x20, 7, 0x20, 9, 0xfb, 14, 1,
		0x20, 5, 0x41, 1, 0x6a, 0x21, 5,
		0x0c, 0,
		0x0b, 0x0b,
		0x20, 8,
		0x0b,
	}

	codeSec := []byte{2}
	codeSec = append(codeSec, encU32(uint32(len(initBody)))...)
	codeSec = append(codeSec, initBody...)
	codeSec = append(codeSec, encU32(uint32(len(churnBody)))...)
	codeSec = append(codeSec, churnBody...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, sec(1, typeSec)...)
	mod = append(mod, sec(3, funcSec)...)
	mod = append(mod, sec(6, globalSec)...)
	mod = append(mod, sec(7, exportSec)...)
	mod = append(mod, sec(10, codeSec)...)
	return mod
}

func BenchmarkGCPersistentRetainedHeap(b *testing.B) {
	wasmBytes := buildV6PersistentRetainedHeapModule()
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences)
	compiled, err := Compile(cfg, wasmBytes)
	if err != nil {
		b.Fatal(err)
	}
	defer compiled.Close()

	const (
		slots        = 4096 // 4096 * 16 = 65,536 live objects (~1.05 MiB retained tenured heap)
		chainLen     = 16
		replaceCount = 128 // 2,048 new objects (32 KiB churn) per op
	)
	for _, tc := range []struct {
		name    string
		profile GCProfile
	}{
		{"V6_SLUICE", GCProfileSluice},
		{"V6_DREDGE", GCProfileDredge},
	} {
		b.Run(tc.name, func(b *testing.B) {
			inst, err := Instantiate(compiled, InstantiateOptions{
				GC: GCConfig{Profile: tc.profile},
			})
			if err != nil {
				b.Fatal(err)
			}
			defer inst.Close()
			if _, err := inst.Invoke("init", uint64(slots), uint64(chainLen)); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := inst.Invoke("churn", uint64((i*replaceCount)&(slots-1)), uint64(replaceCount), uint64(chainLen)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkGCPersistentLargeRetainedHeap(b *testing.B) {
	wasmBytes := buildV6PersistentRetainedHeapModule()
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences)
	compiled, err := Compile(cfg, wasmBytes)
	if err != nil {
		b.Fatal(err)
	}
	defer compiled.Close()

	const (
		slots        = 16384 // 16384 * 16 = 262,144 live objects (~4.2 MiB retained tenured heap)
		chainLen     = 16
		replaceCount = 128 // 2,048 new objects (32 KiB churn) per op
	)
	for _, tc := range []struct {
		name    string
		profile GCProfile
	}{
		{"V6_SLUICE", GCProfileSluice},
		{"V6_DREDGE", GCProfileDredge},
	} {
		b.Run(tc.name, func(b *testing.B) {
			inst, err := Instantiate(compiled, InstantiateOptions{
				GC: GCConfig{Profile: tc.profile},
			})
			if err != nil {
				b.Fatal(err)
			}
			defer inst.Close()
			if _, err := inst.Invoke("init", uint64(slots), uint64(chainLen)); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := inst.Invoke("churn", uint64((i*replaceCount)&(slots-1)), uint64(replaceCount), uint64(chainLen)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
