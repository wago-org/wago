// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package explain implements wago explain for inspecting Railshot tier-routing,
// SSA/register-allocation telemetry, and routing-policy replay.
package explain

import (
	"fmt"
	"strings"

	"github.com/wago-org/wago/cli/internal/automation"
	"github.com/wago-org/wago/cli/internal/command"
	"github.com/wago-org/wago/cli/internal/ui"
	"github.com/wago-org/wago/cli/runtime/internal/modulefile"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// Command returns `wago explain`.
func Command() *command.Cmd {
	return &command.Cmd{
		Name:       "explain",
		Summary:    "explain Railshot tier routing, SSA optimization, and regalloc decisions",
		Args:       "<file.wasm>",
		Automation: command.JSONOutput,
		Flags: []command.Flag{
			{Name: "function", Short: "f", Arg: "<name|idx>", Help: "filter to a specific function name or index"},
			{Name: "arch", Arg: "<arm64|amd64|riscv64>", Help: "target architecture to inspect (defaults to host)"},
			{Name: "replay-tiers", Bool: true, Help: "replay tier-routing policy only without running SSA codegen"},
		},
		Run: run,
	}
}

func run(c *command.Ctx) {
	if len(c.Args) != 1 {
		ui.Usage("explain: need exactly one <file.wasm>")
	}
	src, err := modulefile.Read(c.Args[0])
	if err != nil {
		ui.Fatal("explain: %v", err)
	}
	m, err := wasm.DecodeModule(src)
	if err != nil {
		ui.Fatal("explain: decode: %v", err)
	}
	var arch t2.Arch
	switch strings.ToLower(strings.TrimSpace(c.Str("arch"))) {
	case "":
	case "arm64", "aarch64":
		arch = t2.ArchARM64
	case "amd64", "x86_64", "x64":
		arch = t2.ArchAMD64
	case "riscv64":
		arch = t2.ArchRISCV64
	default:
		ui.Usage("explain: unsupported --arch %q (want arm64, amd64, or riscv64)", c.Str("arch"))
	}

	var funcNames map[int]string
	if m.NameSec != nil && len(m.NameSec.FunctionNames) > 0 {
		funcNames = make(map[int]string, len(m.NameSec.FunctionNames))
		for _, assoc := range m.NameSec.FunctionNames {
			if assoc.Name != "" {
				funcNames[int(assoc.Index)] = assoc.Name
			}
		}
	}
	report, err := t2.ExplainModule(m, t2.ExplainOptions{
		Arch:       arch,
		ReplayOnly: c.Bool("replay-tiers"),
		FilterFunc: c.Str("function"),
		FuncNames:  funcNames,
	})
	if err != nil {
		ui.Fatal("explain: %v", err)
	}
	if automation.JSON() {
		ui.PrintJSON(report)
		return
	}
	printReport(c.Args[0], report)
}

func printReport(path string, r *t2.ModuleExplain) {
	fmt.Printf("Module %s (%s, %d funcs, %d bytes, small=%v)\n",
		path, r.Arch, r.TotalFuncs, r.TotalCodeBytes, r.SmallModule)
	fmt.Printf("  Tiers: T3=%d (%d B)  T2=%d (%d B)  T1=%d (%d B)\n",
		r.T3Funcs, r.T3Bytes, r.T2Funcs, r.T2Bytes, r.T1Funcs, r.T1Bytes)
	if len(r.Functions) == 0 {
		fmt.Println("  (no functions matched filter)")
		return
	}
	for _, fn := range r.Functions {
		label := fmt.Sprintf("Function %d", fn.FuncIndex)
		if fn.Name != "" {
			label += "  " + fn.Name
		}
		fmt.Printf("\n%s\n", label)
		fmt.Printf("  Body                 %d bytes (%d locals, %d call sites, score %d)\n",
			fn.BodyBytes, fn.Locals, fn.CallSites, fn.Score)
		if len(fn.Flags) > 0 {
			fmt.Printf("  Flags                %s\n", strings.Join(fn.Flags, ", "))
		}
		fmt.Printf("  T3                   %s\n", fn.T3Decision)
		fmt.Printf("  T2                   %s\n", fn.T2Decision)
		fmt.Printf("  T1                   %s\n", fn.T1Decision)
		if fn.SSAAnalyzed {
			fmt.Printf("  SSA                  %d blocks, %d live nodes, %d phis\n",
				fn.SSABlocks, fn.SSANodes, fn.SSAPhis)
			fmt.Printf("  Register spills      %d GP, %d FP (callee-saved: %d GP, %d FP)\n",
				fn.SpillsGP, fn.SpillsFP, fn.UsedCalleeSavedGP, fn.UsedCalleeSavedFP)
			fmt.Printf("  Memory ops           %d total (%d host-base folded)\n",
				fn.MemOps, fn.MemHostBaseFolded)
		} else if fn.SSAFallback != "" {
			fmt.Printf("  SSA fallback         %s\n", fn.SSAFallback)
		}
	}
}
