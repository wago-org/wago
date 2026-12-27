// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Command explain compiles a wasm module through the railshot backend and prints
// its per-function CodegenStats dashboard — the counters
// every later optimization proves itself against: pins, flushes, condenses,
// forced deferred loads, bounds checks, calls by kind, and peephole hits.
//
// Usage:
//
//	go run -tags=wago_codegenstats ./cmd/explain [-guard] [-compact] [module.wasm]
//
// With no path it defaults to corpus/json-as.wasm. -guard selects guard-page
// (bounds-elided) mode instead of explicit bounds. Equivalent to setting
// WAGO_EXPLAIN=1 on any run that compiles the module, but standalone and
// corpus-aware.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	wasm "github.com/wago-org/wago/src/core/compiler/wasm"
)

func main() {
	guard := flag.Bool("guard", false, "guard-page (bounds-elided) mode instead of explicit bounds")
	compact := flag.Bool("compact", false, "enable bounded native compaction")
	flag.Parse()

	path := filepath.Join("corpus", "json-as.wasm")
	if flag.NArg() > 0 {
		path = flag.Arg(0)
	}

	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read module:", err)
		os.Exit(1)
	}
	stats, err := explainBytes(b, *guard, *compact)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	mode := "explicit-bounds"
	if *guard {
		mode = "guard-page"
	}
	fmt.Printf("# %s  (%s, compact=%t)\n", path, mode, *compact)
	fmt.Print(stats)
}

func explainBytes(b []byte, guard, compact bool) (string, error) {
	m, err := wasm.DecodeModule(b)
	if err != nil {
		return "", fmt.Errorf("decode: %w", err)
	}
	if err := wasm.ValidateModule(m); err != nil {
		return "", fmt.Errorf("validate: %w", err)
	}
	stats, err := compileExplain(m, guard, compact)
	if err != nil {
		return "", fmt.Errorf("compile: %w", err)
	}
	return stats, nil
}
