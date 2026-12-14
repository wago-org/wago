// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (arm64 || amd64) && !windows

package wago

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"
)

type corpus200Entry struct {
	Name     string `json:"name"`
	File     string `json:"file"`
	Arg      int32  `json:"arg"`
	Compiler string `json:"compiler"`
	Expected int32  `json:"expected"`
	Kind     string `json:"-"` // "real" or "synthetic"
	Path     string `json:"-"`
}

func loadCorpus200(t *testing.T) []corpus200Entry {
	t.Helper()
	root := filepath.Join("..", "..", "tests", "corpus", "wasmgc", "corpus200")
	var all []corpus200Entry
	for _, kind := range []string{"real", "synthetic"} {
		dir := filepath.Join(root, kind)
		raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
		if err != nil {
			t.Fatalf("read %s manifest: %v", kind, err)
		}
		var entries []corpus200Entry
		if err := json.Unmarshal(raw, &entries); err != nil {
			t.Fatalf("unmarshal %s manifest: %v", kind, err)
		}
		for i := range entries {
			entries[i].Kind = kind
			entries[i].Path = filepath.Join(dir, entries[i].File)
		}
		all = append(all, entries...)
	}
	if len(all) != 200 {
		t.Fatalf("expected 200 corpus200 entries, got %d", len(all))
	}
	return all
}

// TestGCCorpus200Correctness verifies all 100 real-compiler (MoonBit + Binaryen)
// and 100 diverse synthetic WasmGC modules against V8's ground-truth outputs
// across SLUICE, DREDGE (concurrent), and BUMP.
func TestGCCorpus200Correctness(t *testing.T) {
	entries := loadCorpus200(t)
	cfg := NewRuntimeConfig().WithFeatures(
		CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences |
			CoreFeatureSignExtensionOps | CoreFeatureTailCall | CoreFeatureMultiValue |
			CoreFeatureBulkMemoryOperations | CoreFeatureNonTrappingFloatToIntConversion,
	)
	profiles := []struct {
		name    string
		profile GCProfile
		workers int
	}{
		{"sluice", GCProfileSluice, 0},
		{"dredge", GCProfileDredge, 2},
		{"bump", GCProfileBump, 0},
	}

	for _, e := range entries {
		e := e
		t.Run(e.Kind+"/"+e.Name, func(t *testing.T) {
			wasmBytes, err := os.ReadFile(e.Path)
			if err != nil {
				t.Fatalf("read %s: %v", e.Path, err)
			}
			compiled, err := Compile(cfg, wasmBytes)
			if err != nil {
				t.Fatalf("Compile %s: %v", e.Name, err)
			}
			defer compiled.Close()

			for _, p := range profiles {
				inst, err := Instantiate(compiled, InstantiateOptions{
					GC: GCConfig{
						Profile: p.profile,
					},
				})
				if err != nil {
					t.Fatalf("[%s] Instantiate %s: %v", p.name, e.Name, err)
				}
				// Run 3 times per profile to exercise clean-boundary resets,
				// persistent globals/tables, and cross-invocation GC state.
				for iter := 0; iter < 3; iter++ {
					res, err := inst.Invoke("run", uint64(uint32(e.Arg)))
					if err != nil {
						inst.Close()
						t.Fatalf("[%s] Invoke %s(%d) iter %d: %v", p.name, e.Name, e.Arg, iter, err)
					}
					if len(res) != 1 {
						inst.Close()
						t.Fatalf("[%s] %s returned %d values, want 1", p.name, e.Name, len(res))
					}
					got := int32(res[0])
					if got != e.Expected {
						inst.Close()
						t.Fatalf("[%s] %s(%d) iter %d = %d, want V8 %d", p.name, e.Name, e.Arg, iter, got, e.Expected)
					}
				}
				inst.Close()
			}
		})
	}
}

// TestGCCorpus200Scorecard benchmarks all 200 modules (100 real-compiler + 100 synthetic)
// when WAGO_CORPUS200_SCORECARD=1 is set.
func TestGCCorpus200Scorecard(t *testing.T) {
	if os.Getenv("WAGO_CORPUS200_SCORECARD") != "1" {
		t.Skip("set WAGO_CORPUS200_SCORECARD=1 to run 200-workload WasmGC scorecard")
	}
	entries := loadCorpus200(t)
	profile := GCProfileSluice
	profileLabel := "SLUICE"
	switch os.Getenv("WAGO_GC_PROFILE") {
	case "dredge":
		profile = GCProfileDredge
		profileLabel = "DREDGE"
	case "bump":
		profile = GCProfileBump
		profileLabel = "BUMP"
	}
	cfg := NewRuntimeConfig().WithFeatures(
		CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences |
			CoreFeatureSignExtensionOps | CoreFeatureTailCall | CoreFeatureMultiValue |
			CoreFeatureBulkMemoryOperations | CoreFeatureNonTrappingFloatToIntConversion,
	)

	// Neutral P-core warmup (50ms)
	for warmEnd := time.Now().Add(50 * time.Millisecond); time.Now().Before(warmEnd); {
		var sink uint64
		for i := uint64(0); i < 10000; i++ {
			sink += i * 3
		}
		_ = sink
	}

	type row struct {
		Name        string  `json:"name"`
		Kind        string  `json:"kind"`
		Compiler    string  `json:"compiler"`
		CompileUs   float64 `json:"compile_us"`
		CompileByte float64 `json:"compile_bytes"`
		ExecNs      float64 `json:"exec_ns"`
		PeakCageKB  uint64  `json:"peak_cage_kb"`
	}
	var rows []row
	var ms1, ms2 runtime.MemStats

	for _, e := range entries {
		wasmBytes, err := os.ReadFile(e.Path)
		if err != nil {
			t.Fatalf("read %s: %v", e.Path, err)
		}
		// Measure compile (median of 3)
		var compSamples [3]float64
		runtime.ReadMemStats(&ms1)
		var compiled *Compiled
		for c := 0; c < 3; c++ {
			if compiled != nil {
				compiled.Close()
			}
			t0 := time.Now()
			compiled, err = Compile(cfg, wasmBytes)
			dt := time.Since(t0)
			if err != nil {
				t.Fatalf("Compile %s: %v", e.Name, err)
			}
			compSamples[c] = float64(dt.Nanoseconds()) / 1e3
		}
		runtime.ReadMemStats(&ms2)
		sort.Float64s(compSamples[:])
		compUs := compSamples[1]
		compAlloc := float64(ms2.TotalAlloc-ms1.TotalAlloc) / 3.0

		inst, err := Instantiate(compiled, InstantiateOptions{
			GC: GCConfig{
				Profile: profile,
			},
		})
		if err != nil {
			compiled.Close()
			t.Fatalf("Instantiate %s: %v", e.Name, err)
		}
		// Warmup & verify
		res, err := inst.Invoke("run", uint64(uint32(e.Arg)))
		if err != nil {
			inst.Close()
			compiled.Close()
			t.Fatalf("Invoke %s: %v", e.Name, err)
		}
		if int32(res[0]) != e.Expected {
			inst.Close()
			compiled.Close()
			t.Fatalf("%s: got %d want %d", e.Name, int32(res[0]), e.Expected)
		}
		// Calibrate to ~4ms per workload
		tCal := time.Now()
		_, _ = inst.Invoke("run", uint64(uint32(e.Arg)))
		calNs := time.Since(tCal).Nanoseconds()
		if calNs < 200 {
			calNs = 200
		}
		iters := int(4_000_000 / calNs)
		if iters < 10 {
			iters = 10
		}
		if iters > 5000 {
			iters = 5000
		}
		t0 := time.Now()
		for i := 0; i < iters; i++ {
			_, err = inst.Invoke("run", uint64(uint32(e.Arg)))
			if err != nil {
				inst.Close()
				compiled.Close()
				t.Fatalf("Invoke %s: %v", e.Name, err)
			}
		}
		execNs := float64(time.Since(t0).Nanoseconds()) / float64(iters)
		var peakKB uint64
		if st := inst.gc.V6Store(); st != nil {
			peakKB = uint64(st.Engine.Cage.CommittedChunks() * 32)
		}
		inst.Close()
		compiled.Close()

		rows = append(rows, row{
			Name: e.Name, Kind: e.Kind, Compiler: e.Compiler,
			CompileUs: compUs, CompileByte: compAlloc, ExecNs: execNs, PeakCageKB: peakKB,
		})
	}

	if dumpPath := os.Getenv("WAGO_CORPUS200_DUMP_JSON"); dumpPath != "" {
		if b, err := json.MarshalIndent(rows, "", "  "); err == nil {
			_ = os.WriteFile(dumpPath, b, 0644)
		}
	}

	summarize := func(label string, filter string) {
		var compSum, execSum, compAllocSum float64
		var logComp, logExec float64
		var cnt int
		var sub []row
		for _, r := range rows {
			if filter != "" && r.Kind != filter {
				continue
			}
			sub = append(sub, r)
			compSum += r.CompileUs
			execSum += r.ExecNs
			compAllocSum += r.CompileByte
			logComp += math.Log(math.Max(r.CompileUs, 0.1))
			logExec += math.Log(math.Max(r.ExecNs, 1.0))
			cnt++
		}
		sort.Slice(sub, func(i, j int) bool { return sub[i].ExecNs > sub[j].ExecNs })
		if filter != "" {
			t.Logf("--- Top 15 slowest %s (%s) ---", label, profileLabel)
			limit := 15
			if len(sub) < limit {
				limit = len(sub)
			}
			for i := 0; i < limit; i++ {
				r := sub[i]
				t.Logf("  %-34s exec=%9.1f ns  compile=%6.1f us  cage=%5d KiB  [%s]",
					r.Name, r.ExecNs, r.CompileUs, r.PeakCageKB, r.Compiler)
			}
		}
		t.Logf("=== CORPUS200 %s %s (n=%d) ===", label, profileLabel, cnt)
		t.Logf("  COMPILE: geomean=%.2f us  sum=%.1f us  avgAlloc=%.0f B/compile",
			math.Exp(logComp/float64(cnt)), compSum, compAllocSum/float64(cnt))
		t.Logf("  EXEC:    geomean=%.1f ns  sum=%.1f us",
			math.Exp(logExec/float64(cnt)), execSum/1e3)
	}
	summarize("REAL", "real")
	summarize("SYNTHETIC", "synthetic")
	summarize("ALL-200", "")
}
