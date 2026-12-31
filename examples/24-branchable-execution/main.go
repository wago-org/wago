// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Example 24 demonstrates branchable execution ("Git for running programs"):
// initialize a Wasm program once, capture a content-addressed checkpoint, fork
// N isolated scenarios in parallel/sequence, commit incremental deltas, and
// compare the resulting states with structured memory/global diffs.
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/wago-org/wago"
)

// Minimal hand-assembled Wasm module with 1 page of memory, a mutable i32
// global counter, and an exported `apply(offset, value, delta)` function that
// writes `value` to memory[offset] and adds `delta` to the global counter.
var branchDemoWasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	// Type section: (i32, i32, i32) -> i32
	0x01, 0x08, 0x01, 0x60, 0x03, 0x7f, 0x7f, 0x7f, 0x01, 0x7f,
	// Function section: 1 func of type 0
	0x03, 0x02, 0x01, 0x00,
	// Memory section: 1 page min
	0x05, 0x03, 0x01, 0x00, 0x01,
	// Global section: mut i32 = 100
	0x06, 0x07, 0x01, 0x7f, 0x01, 0x41, 0xe4, 0x00, 0x0b,
	// Export section: "apply" -> func 0
	0x07, 0x09, 0x01, 0x05, 'a', 'p', 'p', 'l', 'y', 0x00, 0x00,
	// Code section: mem[arg0]=arg1; g0 += arg2; return g0
	0x0a, 0x14, 0x01, 0x12, 0x00,
	0x20, 0x00, 0x20, 0x01, 0x36, 0x02, 0x00,
	0x23, 0x00, 0x20, 0x02, 0x6a, 0x24, 0x00,
	0x23, 0x00, 0x0b,
}

func main() {
	ctx := context.Background()
	rt := wago.NewRuntime()
	defer rt.Close()

	mod, err := rt.Compile(branchDemoWasm)
	if err != nil {
		log.Fatal(err)
	}
	defer mod.Close()

	store := wago.NewCheckpointStore(mod)
	defer store.Close()

	// 1. Initialize once and capture base checkpoint.
	inst, err := rt.Instantiate(ctx, mod)
	if err != nil {
		log.Fatal(err)
	}
	defer inst.Close()

	base, err := store.Checkpoint("base", inst)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("base checkpoint: %s\n", base.ID.Short())

	// 2. Fork 3 independent scenarios from the exact same base state.
	type scenario struct {
		name  string
		off   int32
		val   int32
		delta int32
	}
	scenarios := []scenario{
		{"plan-a", 64, 1250, 10},
		{"plan-b", 64, 1050, 25},
		{"plan-c", 128, 1410, 5},
	}
	for _, sc := range scenarios {
		forked, err := store.Fork(ctx, "base")
		if err != nil {
			log.Fatal(err)
		}
		res, err := forked.InvokeValues(ctx, "apply", wago.ValueI32(sc.off), wago.ValueI32(sc.val), wago.ValueI32(sc.delta))
		if err != nil {
			_ = forked.Close()
			log.Fatal(err)
		}
		info, delta, err := store.CommitDelta(sc.name, "base", forked)
		_ = forked.Close()
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("  branch %-8s id=%s parent=%s result=%d dirty_bytes=%d\n",
			sc.name, info.ID.Short(), info.ParentID.Short(), res[0].I32(), delta.Stats().DirtyBytes)
	}

	// 3. Compare two branches directly.
	diff, err := store.Diff("plan-a", "plan-b")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("\n" + diff.String())
}
