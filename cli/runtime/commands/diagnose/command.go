// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package diagnose implements wago record and wago diagnose for portable
// .wcase failure captures and differential compiler bisection.
package diagnose

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/wago-org/wago/cli/internal/automation"
	"github.com/wago-org/wago/cli/internal/command"
	"github.com/wago-org/wago/cli/internal/ui"
	"github.com/wago-org/wago/cli/runtime/internal/modulefile"
	impl "github.com/wago-org/wago/src/wago"
)

// RecordCommand returns `wago record`.
func RecordCommand() *command.Cmd {
	return &command.Cmd{
		Name:       "record",
		Summary:    "record a portable .wcase compiler failure reproducer bundle",
		Args:       "<file.wasm>",
		Automation: command.JSONOutput,
		Flags: []command.Flag{
			{Name: "export", Short: "e", Arg: "<fn>", Help: "exported function to invoke (default: main or first export)"},
			{Name: "args", Arg: "<a,b,...>", Help: "comma-separated scalar arguments"},
			{Name: "case", Short: "o", Arg: "<failure.wcase>", Help: "output .wcase file path"},
		},
		Run: runRecord,
	}
}

// DiagnoseCommand returns `wago diagnose`.
func DiagnoseCommand() *command.Cmd {
	return &command.Cmd{
		Name:       "diagnose",
		Summary:    "run differential T1 vs T2/T3 execution and bisect compiler divergences",
		Args:       "<case.wcase>",
		Automation: command.JSONOutput,
		Flags: []command.Flag{
			{Name: "emit-test", Arg: "<file_test.go>", Help: "emit a self-contained Go regression test to file"},
			{Name: "test-name", Arg: "<TestName>", Help: "Go test function name for --emit-test"},
		},
		Run: runDiagnose,
	}
}

func runRecord(c *command.Ctx) {
	if len(c.Args) != 1 {
		ui.Usage("record: need exactly one <file.wasm>")
	}
	outPath := c.Str("case")
	if outPath == "" {
		ui.Usage("record: --case / -o <failure.wcase> is required")
	}
	src, err := modulefile.Read(c.Args[0])
	if err != nil {
		ui.Fatal("record: %v", err)
	}
	exportName := c.Str("export")
	rt := impl.NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(src)
	if err != nil {
		ui.Fatal("record: compile: %v", err)
	}
	defer mod.Close()
	if exportName == "" {
		exports := mod.Exports()
		if len(exports) > 0 {
			exportName = exports[0]
		}
	}
	if exportName == "" {
		ui.Usage("record: no exported function found; specify --export <fn>")
	}
	args, err := parseCaseArgs(mod, exportName, c.Str("args"))
	if err != nil {
		ui.Fatal("record: %v", err)
	}
	fc, err := impl.RecordCase(filepath.Base(c.Args[0]), src, exportName, args)
	if err != nil {
		ui.Fatal("record: %v", err)
	}
	if err := fc.SaveCaseFile(outPath); err != nil {
		ui.Fatal("record: save %s: %v", outPath, err)
	}
	if automation.JSON() {
		ui.PrintJSON(map[string]any{
			"case":             outPath,
			"module":           fc.ModuleName,
			"export":           fc.Export,
			"wasm_bytes":       len(fc.WasmBytes),
			"expected_results": fc.ExpectedResults,
			"expected_trap":    fc.ExpectedTrap,
		})
		return
	}
	fmt.Printf("recorded %s (%s:%s, %d B wasm)\n", outPath, fc.ModuleName, fc.Export, len(fc.WasmBytes))
}

func runDiagnose(c *command.Ctx) {
	if len(c.Args) != 1 {
		ui.Usage("diagnose: need exactly one <case.wcase>")
	}
	fc, err := impl.LoadCaseFile(c.Args[0])
	if err != nil {
		ui.Fatal("diagnose: %v", err)
	}
	report, err := impl.DiagnoseCase(fc)
	if err != nil {
		ui.Fatal("diagnose: %v", err)
	}
	emitPath := c.Str("emit-test")
	if emitPath != "" {
		testSrc := impl.EmitRegressionTest(c.Str("test-name"), fc, report)
		if err := os.WriteFile(emitPath, []byte(testSrc), 0o600); err != nil {
			ui.Fatal("diagnose: write test %s: %v", emitPath, err)
		}
	}
	if automation.JSON() {
		ui.PrintJSON(report)
		return
	}
	if !report.DivergenceFound {
		fmt.Printf("No divergence found (%s:%s, %s)\n", report.ModuleName, report.Export, report.Arch)
		return
	}
	fmt.Println("Divergence found")
	fmt.Printf("  Kind               %s\n", report.DivergenceKind)
	fmt.Printf("  Summary            %s\n", report.Summary)
	if report.ResponsibleFunc >= 0 {
		name := report.ResponsibleFuncName
		if name == "" {
			name = fmt.Sprintf("func_%d", report.ResponsibleFunc)
		}
		fmt.Printf("  Function           %d (%s)\n", report.ResponsibleFunc, name)
	}
	if report.ResponsiblePass != "" {
		fmt.Printf("  Optimization       %s\n", report.ResponsiblePass)
	}
	if report.FirstMemoryDiff != nil {
		fmt.Printf("  First difference   mem[%d]+0x%06x (expected %x, actual %x)\n",
			report.FirstMemoryDiff.MemoryIndex, report.FirstMemoryDiff.Offset,
			report.FirstMemoryDiff.Before, report.FirstMemoryDiff.After)
	}
	fmt.Printf("  Bisection steps    %d\n", report.BisectionSteps)
	if emitPath != "" {
		fmt.Printf("  Regression test    %s\n", emitPath)
	}
}

func parseCaseArgs(mod *impl.Module, fn, raw string) ([]impl.Value, error) {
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
