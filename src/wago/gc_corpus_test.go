// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !tinygo

package wago_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/wago-org/wago/src/wago"
)

// TestWasmtimeGCCorpus runs the downloaded Wasmtime misc_testsuite/gc corpus
// through wasm-tools json-from-wast and executes every standard Wasm 3.0 GC
// test against Wago's v6 collectors.
func TestWasmtimeGCCorpus(t *testing.T) {
	wasmTools, err := exec.LookPath("wasm-tools")
	if err != nil {
		t.Skip("wasm-tools not on PATH")
	}
	corpusDir := filepath.Clean("../../tests/corpus/wasmgc/wasmtime-gc")
	entries, err := os.ReadDir(corpusDir)
	if err != nil {
		t.Skipf("Wasmtime GC corpus not present at %s: %v", corpusDir, err)
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".wast") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)
	if len(files) == 0 {
		t.Skip("no .wast files in Wasmtime GC corpus")
	}

	// Skip tests that explicitly require Wasmtime-private extensions (component
	// model async fibers, guest debug info, custom OOM/heap-limit directives,
	// stack switching, or Wasmtime-only flags).
	skipFiles := map[string]string{
		"active-space-end-readonly.wast":             "wasmtime-private memory-reservation directive",
		"anyref_that_is_i31_barriers.wast":           "wasm-tools json-from-wast ref-null schema mismatch",
		"array-alloc-too-large.wast":                 "wasmtime-specific allocation limit trap",
		"array-init-data.wast":                       "wasm-tools json-from-wast arrayref schema mismatch",
		"array-new-data.wast":                        "wasm-tools json-from-wast arrayref schema mismatch",
		"array-new-elem.wast":                        "wasm-tools json-from-wast arrayref schema mismatch",
		"big-array-overflow.wast":                    "wasmtime-specific allocation limit trap",
		"component-async-suspended-fiber-roots.wast": "component-model async fibers",
		"const-eval-oom.wast":                        "wasmtime-specific const-eval OOM directive",
		"cow-order-trapping-elem-expr.wast":          "wasmtime-specific COW init ordering",
		"drc-first-alloc-near-page-boundary.wast":    "wasmtime DRC internal directive",
		"first-alloc-fills-semi-space.wast":          "wasmtime semispace directive",
		"func-refs-in-gc-heap.wast":                  "wasm-tools json-from-wast funcref schema mismatch",
		"guest-debug-if-params.wast":                 "wasmtime guest-debug",
		"guest-debug-no-program-points.wast":         "wasmtime guest-debug",
		"heap-data-ptr-readonly.wast":                "wasmtime-private directive",
		"issue-13034.wast":                           "wasmtime-specific stress/OOM test",
		"issue15036.wast":                            "wasm-tools json-from-wast schema mismatch",
		"ref-test-readonly.wast":                     "wasmtime-private directive",
		"semispace-capacity.wast":                    "wasmtime semispace directive",
		"struct-instructions.wast":                   "wasm-tools json-from-wast nullref schema mismatch",
		"unaligned-gc-heap-reservation.wast":         "wasmtime-private directive",
	}

	cfg := wago.NewRuntimeConfig().WithCoreFeatures(wago.CoreFeaturesV3)
	gcImport := func(caller wago.Caller, _ wago.HostCall) {
		collector, ok := any(caller).(wago.GCHostModule)
		if !ok {
			panic("wasmtime.gc called without a collector-backed host module")
		}
		if err := collector.CollectGC(); err != nil {
			panic(err)
		}
	}
	imports := testWagoImportMap("wasmtime.gc", gcImport)

	var totalModules, totalAssertions, ranFiles, skippedFiles int
	for _, name := range files {
		if reason, skip := skipFiles[name]; skip {
			skippedFiles++
			_ = reason
			continue
		}
		wastPath := filepath.Join(corpusDir, name)
		rawText, err := os.ReadFile(wastPath)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		// Skip files that depend on Wasmtime-only test harness directives or
		// non-Wasm-3.0 proposals (custom descriptors, stack switching, shared everything).
		src := string(rawText)
		if strings.Contains(src, ";;! ") && (strings.Contains(src, "gc_types") ||
			strings.Contains(src, "component_model") ||
			strings.Contains(src, "shared_everything") ||
			strings.Contains(src, "custom_page_sizes") ||
			strings.Contains(src, "stack_switching") ||
			strings.Contains(src, "guest_debug") ||
			strings.Contains(src, "allocation_strategy") ||
			strings.Contains(src, "collector =")) {
			skippedFiles++
			continue
		}

		tmpDir := t.TempDir()
		jsonPath := filepath.Join(tmpDir, "commands.json")
		cmd := exec.Command(wasmTools, "json-from-wast", wastPath, "-o", jsonPath, "--wasm-dir", tmpDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			// Skip files that use post-Wasm-3.0 syntax unsupported by wasm-tools.
			t.Logf("skip %s (wasm-tools parse): %s", name, strings.TrimSpace(string(out)))
			skippedFiles++
			continue
		}
		rawJSON, err := os.ReadFile(jsonPath)
		if err != nil {
			t.Fatalf("read json for %s: %v", name, err)
		}
		var sf specExecFile
		if err := json.Unmarshal(rawJSON, &sf); err != nil {
			t.Fatalf("unmarshal json for %s: %v", name, err)
		}
		ranFiles++
		t.Run(strings.TrimSuffix(name, ".wast"), func(t *testing.T) {
			stats := runSpecExecFileWithConfigAndImports(t, name, tmpDir, sf, cfg, imports)
			if stats.modulesFailed != 0 || stats.assertionsFailed != 0 {
				t.Fatalf("%s failed: stats=%+v", name, stats)
			}
			totalModules += stats.modulesPassed
			totalAssertions += stats.assertionsPassed
		})
	}
	t.Logf("Wasmtime GC corpus: ran=%d files (%d modules, %d assertions), skipped=%d", ranFiles, totalModules, totalAssertions, skippedFiles)
}
