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
	goruntime "runtime"
	"sort"
	"testing"
	"time"
)

type corpus50Entry struct {
	Name string `json:"name"`
	File string `json:"file"`
	Arg  uint64 `json:"arg"`
	Want uint64 `json:"want"`
}

func loadCorpus50(t *testing.T) (string, []corpus50Entry) {
	t.Helper()
	dir := filepath.Join("..", "..", "tests", "corpus", "wasmgc", "corpus50")
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Skipf("corpus50 manifest unavailable: %v", err)
	}
	var entries []corpus50Entry
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("parse corpus50 manifest: %v", err)
	}
	return dir, entries
}

func TestGCCorpus50Correctness(t *testing.T) {
	dir, entries := loadCorpus50(t)
	profile := GCProfileSluice
	if os.Getenv("WAGO_GC_PROFILE") == "dredge" {
		profile = GCProfileDredge
	}
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences | CoreFeatureSignExtensionOps)
	for _, e := range entries {
		e := e
		t.Run(e.Name, func(t *testing.T) {
			wasmBytes, err := os.ReadFile(filepath.Join(dir, e.File))
			if err != nil {
				t.Fatal(err)
			}
			compiled, err := Compile(cfg, wasmBytes)
			if err != nil {
				t.Fatalf("compile %s: %v", e.Name, err)
			}
			defer compiled.Close()
			inst, err := Instantiate(compiled, InstantiateOptions{
				GC: GCConfig{Profile: profile},
			})
			if err != nil {
				t.Fatalf("instantiate %s: %v", e.Name, err)
			}
			defer inst.Close()
			for iter := 0; iter < 5; iter++ {
				res, err := inst.Invoke("run", e.Arg)
				if err != nil || len(res) != 1 || uint32(res[0]) != uint32(e.Want) {
					t.Fatalf("%s iter %d: got=%v err=%v want=%d", e.Name, iter, res, err, e.Want)
				}
			}
		})
	}
}

func TestGCCorpus50Scorecard(t *testing.T) {
	if os.Getenv("WAGO_CORPUS50_SCORECARD") != "1" {
		t.Skip("set WAGO_CORPUS50_SCORECARD=1 to run 50-workload EPOCH scorecard")
		return
	}
	dir, entries := loadCorpus50(t)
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
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences | CoreFeatureSignExtensionOps)

	// Neutral P-core frequency/QoS warmup (50ms) so the first 3 workloads in a
	// fresh Go test binary run on the same P-core tier as Node/V8 (which spends
	// ~45ms initializing before workload 01).
	for warmEnd := time.Now().Add(50 * time.Millisecond); time.Now().Before(warmEnd); {
		var sink uint64
		for i := uint64(0); i < 10000; i++ {
			sink += i * 3
		}
		_ = sink
	}

	var (
		compileSumUS   float64
		compileLogSum  float64
		compileAllocB  uint64
		execSumNS      float64
		execLogSum     float64
		execGoAllocSum float64
		peakCageSumB   int64
		count          int
	)

	type row struct {
		name      string
		compileUS float64
		execNS    float64
		cageKiB   int64
		goAllocB  float64
	}
	rows := make([]row, 0, len(entries))

	filter := os.Getenv("WAGO_CORPUS50_FILTER")
	for _, e := range entries {
		if filter != "" && e.Name != filter {
			continue
		}
		wasmBytes, err := os.ReadFile(filepath.Join(dir, e.File))
		if err != nil {
			t.Fatal(err)
		}

		// 1. Compile time (median of 15 after 3 warmups) + compile heap allocs
		for i := 0; i < 3; i++ {
			c, err := Compile(cfg, wasmBytes)
			if err != nil {
				t.Fatalf("compile %s: %v", e.Name, err)
			}
			c.Close()
		}
		var ms0, ms1 goruntime.MemStats
		goruntime.ReadMemStats(&ms0)
		const cRuns = 15
		cDurs := make([]time.Duration, cRuns)
		var compiled *Compiled
		for i := 0; i < cRuns; i++ {
			t0 := time.Now()
			c, err := Compile(cfg, wasmBytes)
			cDurs[i] = time.Since(t0)
			if err != nil {
				t.Fatalf("compile %s: %v", e.Name, err)
			}
			if i == cRuns-1 {
				compiled = c
			} else {
				c.Close()
			}
		}
		goruntime.ReadMemStats(&ms1)
		sort.Slice(cDurs, func(i, j int) bool { return cDurs[i] < cDurs[j] })
		cMedUS := float64(cDurs[cRuns/2].Nanoseconds()) / 1000.0
		cAllocPerCompile := (ms1.TotalAlloc - ms0.TotalAlloc) / cRuns

		// 2. Execution latency + Peak cage heap + Go heap allocs/op
		inst, err := Instantiate(compiled, InstantiateOptions{
			GC: GCConfig{Profile: profile},
		})
		if err != nil {
			compiled.Close()
			t.Fatalf("instantiate %s: %v", e.Name, err)
		}
		// Warmup & verify checksum
		res, err := inst.Invoke("run", e.Arg)
		if err != nil || len(res) != 1 || uint32(res[0]) != uint32(e.Want) {
			inst.Close()
			compiled.Close()
			t.Fatalf("%s warmup: got=%v err=%v want=%d", e.Name, res, err, e.Want)
		}

		// Calibrate iteration count to ~8ms per sample (3 samples, take median)
		tCal := time.Now()
		for i := 0; i < 20; i++ {
			if _, err := inst.Invoke("run", e.Arg); err != nil {
				t.Fatalf("%s cal: %v", e.Name, err)
			}
		}
		perCall := time.Since(tCal) / 20
		iters := 200
		if perCall > 0 {
			iters = int((8 * time.Millisecond) / perCall)
			if iters < 20 {
				iters = 20
			}
			if iters > 10000 {
				iters = 10000
			}
		}

		var eSamples [3]float64
		var em0, em1 goruntime.MemStats
		goruntime.ReadMemStats(&em0)
		for s := 0; s < 3; s++ {
			t0 := time.Now()
			for i := 0; i < iters; i++ {
				res, err := inst.Invoke("run", e.Arg)
				if err != nil || uint32(res[0]) != uint32(e.Want) {
					t.Fatalf("%s exec: got=%v err=%v want=%d", e.Name, res, err, e.Want)
				}
			}
			eSamples[s] = float64(time.Since(t0).Nanoseconds()) / float64(iters)
		}
		goruntime.ReadMemStats(&em1)
		sort.Float64s(eSamples[:])
		eMedNS := eSamples[1]
		goAllocPerOp := float64(em1.TotalAlloc-em0.TotalAlloc) / float64(3*iters)

		var cageB int64
		if inst.gc != nil && inst.gc.V6Store() != nil {
			cageB = inst.gc.V6Store().Engine.Cage.CommittedChunks() * 32768
		}
		inst.Close()
		compiled.Close()

		compileSumUS += cMedUS
		compileLogSum += math.Log(math.Max(cMedUS, 0.1))
		compileAllocB += cAllocPerCompile
		execSumNS += eMedNS
		execLogSum += math.Log(math.Max(eMedNS, 1.0))
		execGoAllocSum += goAllocPerOp
		peakCageSumB += cageB
		count++
		rows = append(rows, row{
			name:      e.Name,
			compileUS: cMedUS,
			execNS:    eMedNS,
			cageKiB:   cageB / 1024,
			goAllocB:  goAllocPerOp,
		})
	}

	// Print slowest 25 workloads (or all 50 when WAGO_CORPUS50_ALL=1) so we know exact hotspots
	byExec := append([]row(nil), rows...)
	sort.Slice(byExec, func(i, j int) bool { return byExec[i].execNS > byExec[j].execNS })
	limit := 25
	if os.Getenv("WAGO_CORPUS50_ALL") == "1" {
		limit = len(byExec)
	}
	t.Logf("--- Top %d slowest workloads (%s) ---", limit, profileLabel)
	for i := 0; i < limit && i < len(byExec); i++ {
		r := byExec[i]
		t.Logf("  %-28s exec=%8.1f ns  compile=%6.1f us  cage=%4d KiB  goAlloc=%6.1f B/op",
			r.name, r.execNS, r.compileUS, r.cageKiB, r.goAllocB)
	}
	byCompile := append([]row(nil), rows...)
	sort.Slice(byCompile, func(i, j int) bool { return byCompile[i].compileUS > byCompile[j].compileUS })
	t.Logf("--- Top 10 slowest compiles (%s) ---", profileLabel)
	for i := 0; i < 10 && i < len(byCompile); i++ {
		r := byCompile[i]
		t.Logf("  %-28s compile=%6.1f us  exec=%8.1f ns", r.name, r.compileUS, r.execNS)
	}

	t.Logf("=== CORPUS50 %s SCORECARD (n=%d) ===", profileLabel, count)
	t.Logf("COMPILE: geomean=%.2f us  sum=%.1f us  avgAlloc=%d B/compile",
		math.Exp(compileLogSum/float64(count)), compileSumUS, compileAllocB/uint64(count))
	t.Logf("EXEC:    geomean=%.1f ns  sum=%.1f us  avgGoAlloc=%.1f B/op",
		math.Exp(execLogSum/float64(count)), execSumNS/1000.0, execGoAllocSum/float64(count))
	t.Logf("HEAP:    avgPeakCage=%.1f KiB  totalPeakCage=%.2f MiB",
		float64(peakCageSumB)/(1024.0*float64(count)), float64(peakCageSumB)/(1024.0*1024.0))
}

func BenchmarkGCCorpus50Compile(b *testing.B) {
	dir := filepath.Join("..", "..", "tests", "corpus", "wasmgc", "corpus50")
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		b.Skipf("corpus50 manifest unavailable: %v", err)
	}
	var entries []corpus50Entry
	if err := json.Unmarshal(raw, &entries); err != nil {
		b.Fatal(err)
	}
	mods := make([][]byte, len(entries))
	for i, e := range entries {
		bs, err := os.ReadFile(filepath.Join(dir, e.File))
		if err != nil {
			b.Fatal(err)
		}
		mods[i] = bs
	}
	cfg := NewRuntimeConfig().WithFeatures(CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences | CoreFeatureSignExtensionOps)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, bs := range mods {
			c, err := Compile(cfg, bs)
			if err != nil {
				b.Fatal(err)
			}
			c.Close()
		}
	}
}
