// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package branch implements wago checkpoint, wago fork, and wago diff for
// branchable execution histories.
package branch

import (
	"context"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/wago-org/wago/cli/internal/automation"
	"github.com/wago-org/wago/cli/internal/command"
	"github.com/wago-org/wago/cli/internal/ui"
	"github.com/wago-org/wago/cli/runtime/internal/modulefile"
	impl "github.com/wago-org/wago/src/wago"
)

// CheckpointCommand returns `wago checkpoint`.
func CheckpointCommand() *command.Cmd {
	return &command.Cmd{
		Name:       "checkpoint",
		Summary:    "capture a portable .wags execution checkpoint",
		Args:       "<file.wasm>",
		Automation: command.JSONOutput,
		Flags: []command.Flag{
			{Name: "invoke", Arg: "<fn>", Help: "exported function to invoke before checkpointing"},
			{Name: "args", Arg: "<a,b,...>", Help: "comma-separated scalar arguments for --invoke"},
			{Name: "output", Short: "o", Arg: "<file.wags>", Help: "output .wags checkpoint path"},
		},
		Run: runCheckpoint,
	}
}

// ForkCommand returns `wago fork`.
func ForkCommand() *command.Cmd {
	return &command.Cmd{
		Name:       "fork",
		Summary:    "fork a .wags checkpoint, run a branch, and save .wags or .wagd",
		Args:       "<base.wags>",
		Automation: command.JSONOutput,
		Flags: []command.Flag{
			{Name: "wasm", Arg: "<file.wasm>", Help: "WebAssembly module matching the checkpoint"},
			{Name: "invoke", Arg: "<fn>", Help: "exported function to invoke on the fork"},
			{Name: "args", Arg: "<a,b,...>", Help: "comma-separated scalar arguments for --invoke"},
			{Name: "output", Short: "o", Arg: "<branch.wags>", Help: "write full forked checkpoint to .wags"},
			{Name: "delta", Arg: "<branch.wagd>", Help: "write incremental delta relative to base to .wagd"},
		},
		Run: runFork,
	}
}

// DiffCommand returns `wago diff`.
func DiffCommand() *command.Cmd {
	return &command.Cmd{
		Name:       "diff",
		Summary:    "compare two .wags execution checkpoints",
		Args:       "<a.wags> <b.wags>",
		Automation: command.JSONOutput,
		Run:        runDiff,
	}
}

func runCheckpoint(c *command.Ctx) {
	if len(c.Args) != 1 {
		ui.Usage("checkpoint: need exactly one <file.wasm>")
	}
	outPath := c.Str("output")
	if outPath == "" {
		ui.Usage("checkpoint: -o / --output <file.wags> is required")
	}
	src, err := modulefile.Read(c.Args[0])
	if err != nil {
		ui.Fatal("checkpoint: %v", err)
	}
	rt := impl.NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(src)
	if err != nil {
		ui.Fatal("checkpoint: compile: %v", err)
	}
	defer mod.Close()
	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		ui.Fatal("checkpoint: instantiate: %v", err)
	}
	defer inst.Close()

	var results []uint64
	if fn := c.Str("invoke"); fn != "" {
		vals, err := parseInvokeArgs(mod, fn, c.Str("args"))
		if err != nil {
			ui.Fatal("checkpoint: %v", err)
		}
		rawArgs := make([]uint64, len(vals))
		for i, v := range vals {
			rawArgs[i] = v.Bits()
		}
		results, err = inst.Invoke(fn, rawArgs...)
		if err != nil {
			ui.Fatal("checkpoint: invoke %q: %v", fn, err)
		}
	}

	snap, err := inst.Snapshot()
	if err != nil {
		ui.Fatal("checkpoint: snapshot: %v", err)
	}
	defer snap.Close()
	id, err := snap.StateID()
	if err != nil {
		ui.Fatal("checkpoint: state id: %v", err)
	}
	if err := snap.SaveFile(outPath); err != nil {
		ui.Fatal("checkpoint: save %s: %v", outPath, err)
	}
	st := snap.Stats()
	if automation.JSON() {
		ui.PrintJSON(map[string]any{
			"state_id":     id.String(),
			"short_id":     id.Short(),
			"output":       outPath,
			"memory_bytes": st.TotalMemoryBytes,
			"memories":     st.MemoryCount,
			"globals":      st.GlobalCount,
			"tables":       st.TableCount,
			"results":      formatValues(results),
		})
		return
	}
	fmt.Printf("checkpoint %s -> %s (%d B memory, %d globals, %d tables)\n",
		id.Short(), outPath, st.TotalMemoryBytes, st.GlobalCount, st.TableCount)
}

func runFork(c *command.Ctx) {
	if len(c.Args) != 1 {
		ui.Usage("fork: need exactly one <base.wags>")
	}
	wasmPath := c.Str("wasm")
	if wasmPath == "" {
		ui.Usage("fork: --wasm <file.wasm> is required")
	}
	outPath := c.Str("output")
	deltaPath := c.Str("delta")
	src, err := modulefile.Read(wasmPath)
	if err != nil {
		ui.Fatal("fork: %v", err)
	}
	rt := impl.NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(src)
	if err != nil {
		ui.Fatal("fork: compile: %v", err)
	}
	defer mod.Close()

	base, err := impl.LoadSnapshotFile(mod, c.Args[0])
	if err != nil {
		ui.Fatal("fork: load checkpoint %s: %v", c.Args[0], err)
	}
	defer base.Close()
	baseID, err := base.StateID()
	if err != nil {
		ui.Fatal("fork: base state id: %v", err)
	}

	inst, err := base.Fork(context.Background())
	if err != nil {
		ui.Fatal("fork: %v", err)
	}
	defer inst.Close()

	var results []uint64
	if fn := c.Str("invoke"); fn != "" {
		vals, err := parseInvokeArgs(mod, fn, c.Str("args"))
		if err != nil {
			ui.Fatal("fork: %v", err)
		}
		rawArgs := make([]uint64, len(vals))
		for i, v := range vals {
			rawArgs[i] = v.Bits()
		}
		results, err = inst.Invoke(fn, rawArgs...)
		if err != nil {
			ui.Fatal("fork: invoke %q: %v", fn, err)
		}
	}

	delta, err := base.Diff(inst)
	if err != nil {
		ui.Fatal("fork: diff: %v", err)
	}
	child, err := base.WithDelta(delta)
	if err != nil {
		ui.Fatal("fork: with delta: %v", err)
	}
	defer child.Close()
	childID, err := child.StateID()
	if err != nil {
		ui.Fatal("fork: child state id: %v", err)
	}
	if outPath != "" {
		if err := child.SaveFile(outPath); err != nil {
			ui.Fatal("fork: save %s: %v", outPath, err)
		}
	}
	if deltaPath != "" {
		if err := delta.SaveFile(deltaPath); err != nil {
			ui.Fatal("fork: save delta %s: %v", deltaPath, err)
		}
	}
	ds := delta.Stats()
	if automation.JSON() {
		ui.PrintJSON(map[string]any{
			"base_id":     baseID.String(),
			"state_id":    childID.String(),
			"short_id":    childID.Short(),
			"output":      outPath,
			"delta":       deltaPath,
			"dirty_pages": ds.DirtyPageCount,
			"dirty_bytes": ds.DirtyBytes,
			"results":     formatValues(results),
		})
		return
	}
	fmt.Printf("fork %s -> %s (dirty: %d page(s), %d B)\n",
		baseID.Short(), childID.Short(), ds.DirtyPageCount, ds.DirtyBytes)
}

func runDiff(c *command.Ctx) {
	if len(c.Args) != 2 {
		ui.Usage("diff: need <a.wags> <b.wags>")
	}
	diff, err := impl.CompareSnapshotFiles(c.Args[0], c.Args[1])
	if err != nil {
		ui.Fatal("diff: %v", err)
	}
	if automation.JSON() {
		ui.PrintJSON(map[string]any{
			"from_id":       diff.FromID.String(),
			"to_id":         diff.ToID.String(),
			"equal":         diff.Equal(),
			"changed_bytes": diff.TotalChangedBytes(),
			"memory_sizes":  diff.MemorySizes,
			"memory_runs":   diff.MemoryRuns,
			"globals":       diff.Globals,
			"tables":        diff.Tables,
			"passive":       diff.Passive,
		})
		return
	}
	fmt.Fprintln(os.Stdout, diff.String())
}

func parseInvokeArgs(mod *impl.Module, fn, raw string) ([]impl.Value, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	var paramTypes []impl.ValType
	for _, fnMeta := range mod.Metadata().Functions {
		for _, exp := range fnMeta.Exports {
			if exp == fn {
				paramTypes = fnMeta.Params
				break
			}
		}
		if paramTypes != nil {
			break
		}
	}
	out := make([]impl.Value, 0, len(parts))
	for i, p := range parts {
		p = strings.TrimSpace(p)
		typ := impl.ValI32
		if i < len(paramTypes) {
			typ = paramTypes[i]
		}
		switch typ {
		case impl.ValI64:
			v, err := strconv.ParseInt(p, 0, 64)
			if err != nil {
				return nil, fmt.Errorf("arg %d (%q): %w", i, p, err)
			}
			out = append(out, impl.ValueI64(v))
		case impl.ValF32:
			v, err := strconv.ParseFloat(p, 32)
			if err != nil {
				return nil, fmt.Errorf("arg %d (%q): %w", i, p, err)
			}
			out = append(out, impl.ValueF32(float32(v)))
		case impl.ValF64:
			v, err := strconv.ParseFloat(p, 64)
			if err != nil {
				return nil, fmt.Errorf("arg %d (%q): %w", i, p, err)
			}
			out = append(out, impl.ValueF64(v))
		default:
			v, err := strconv.ParseInt(p, 0, 32)
			if err != nil || v < math.MinInt32 || v > math.MaxInt32 {
				return nil, fmt.Errorf("arg %d (%q): invalid i32: %v", i, p, err)
			}
			out = append(out, impl.ValueI32(int32(v)))
		}
	}
	return out, nil
}

func formatValues(vals []uint64) []string {
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = fmt.Sprintf("%d", v)
	}
	return out
}
