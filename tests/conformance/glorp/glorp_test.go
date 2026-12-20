// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package glorp_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/wago-org/wago"
)

type workload struct {
	ID       string            `json:"id"`
	Wasm     string            `json:"wasm"`
	Export   string            `json:"export"`
	Args     []json.RawMessage `json:"args"`
	Expected []string          `json:"expected"`
}

func TestGlorp(t *testing.T) {
	manifestPath := os.Getenv("WAGO_GLORP_MANIFEST")
	if manifestPath == "" {
		t.Skip("set WAGO_GLORP_MANIFEST to a glorp tier manifest")
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Schema    int        `json:"schema"`
		Count     int        `json:"count"`
		Workloads []workload `json:"workloads"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Schema != 2 || manifest.Count == 0 || manifest.Count != len(manifest.Workloads) {
		t.Fatalf("invalid manifest: schema %d, count %d, %d workloads", manifest.Schema, manifest.Count, len(manifest.Workloads))
	}
	t.Logf("running %d glorp workloads", manifest.Count)

	for _, item := range manifest.Workloads {
		item := item
		t.Run(item.ID, func(t *testing.T) {
			t.Parallel()
			if item.ID == "" || !filepath.IsLocal(item.Wasm) || item.Export == "" || item.Args == nil ||
				len(item.Args) != 0 || len(item.Expected) != 1 {
				t.Fatalf("invalid workload metadata: %+v", item)
			}
			if _, err := strconv.ParseUint(item.Expected[0], 10, 64); err != nil {
				t.Fatalf("invalid expected checksum: %v", err)
			}
			// A separate process lets the parent stop stuck native code and
			// report crashes against the specific workload.
			const timeout = 3 * time.Minute
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGlorpWorkload$")
			cmd.Env = append(os.Environ(),
				"WAGO_GLORP_WASM="+filepath.Join(filepath.Dir(manifestPath), item.Wasm),
				"WAGO_GLORP_EXPORT="+item.Export,
				"WAGO_GLORP_EXPECTED="+item.Expected[0],
			)
			output, err := cmd.CombinedOutput()
			if ctx.Err() != nil {
				t.Fatalf("workload timed out after %s\n%s", timeout, output)
			}
			if err != nil {
				t.Fatalf("workload failed: %v\n%s", err, output)
			}
		})
	}
}

func TestGlorpWorkload(t *testing.T) {
	wasmPath := os.Getenv("WAGO_GLORP_WASM")
	if wasmPath == "" {
		t.Skip("workload subprocess")
	}
	source, err := os.ReadFile(wasmPath)
	if err != nil {
		t.Fatal(err)
	}
	config := wago.NewRuntimeConfig().WithBoundsChecks(wago.BoundsChecksExplicit)
	compiled, err := wago.Compile(config, source)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	defer compiled.Close()
	export := os.Getenv("WAGO_GLORP_EXPORT")
	params, results, err := compiled.Signature(export)
	if err != nil {
		t.Fatal(err)
	}
	if len(params) != 0 || len(results) != 1 || (results[0] != wago.ValI32 && results[0] != wago.ValI64) {
		t.Fatalf("expected a zero-argument integer checksum export, got %v -> %v", params, results)
	}
	instance, err := wago.Instantiate(compiled, wago.InstantiateOptions{})
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	defer instance.Close()

	expected := os.Getenv("WAGO_GLORP_EXPECTED")
	for call := 1; call <= 2; call++ {
		out, err := instance.Invoke(export)
		if err != nil {
			t.Fatalf("call %d: %v", call, err)
		}
		if len(out) != 1 {
			t.Fatalf("call %d: expected one result, got %v", call, out)
		}
		checksum := out[0]
		if results[0] == wago.ValI32 {
			checksum = uint64(uint32(checksum))
		}
		if got := strconv.FormatUint(checksum, 10); got != expected {
			t.Fatalf("call %d: checksum = %s, want %s", call, got, expected)
		}
	}
}
