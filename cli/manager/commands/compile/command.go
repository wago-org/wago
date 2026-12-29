// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package compile defines wago compile.
package compile

import (
	"fmt"

	"github.com/wago-org/wago/cli/internal/command"
	internalparallel "github.com/wago-org/wago/cli/internal/parallel"
	"github.com/wago-org/wago/cli/internal/settings"
	"github.com/wago-org/wago/cli/internal/ui"
)

const (
	deferredBoundsCheckingFlag = "deferred-bounds-checking"
	cpuBaselineFlag            = "cpu-baseline"
)

type Options struct {
	Input, Output, Target, Invoke string
	OS, Arch                      string
	Core                          string
	Parallel                      string
	DeferredBoundsChecking        *bool
	Optimizations                 map[string]bool
	CPUBaseline                   bool
	CPUFeatures                   map[string]bool
	Global, Local, Bare           bool
	Verbose, TinyGo               bool
	APE                           bool
	Compression                   string
	Preinit                       bool
	PreinitFunc                   string
}

type Environment interface {
	Compile(Options)
}

func Command(environment Environment) *command.Cmd {
	knobs := compileKnobFlags()
	flags := []command.Flag{
		{Name: "output", Short: "o", Arg: "<path>", Help: "output file (or directory for multi-target builds)"},
		{Name: "target", Arg: "<os/arch,...|ape>", Help: "target platform(s) or 'ape'/'go-ape' (default: current platform)"},
		{Name: "os", Arg: "<list>", Help: "target OS(es): windows, darwin, linux, bios (presets: default, unix, all)"},
		{Name: "arch", Arg: "<list>", Help: "target architecture(s): amd64, arm64, riscv64 (presets: default, all)"},
		{Name: "ape", Bool: true, Help: "pack selected targets into one Actually Portable Executable (.com)"},
		{Name: "compress", Arg: "<mode>", Help: "payload compression for --ape: cape (default) | zstd | lzma | gzip | none"},
		{Name: "preinit", Bool: true, Help: "run module startup at compile time and bake post-init memory/globals into the build"},
		{Name: "preinit-func", Arg: "<name>", Help: "optional exported initializer function to run during --preinit"},
		{Name: "invoke", Short: "e", Arg: "<name>", Help: "exported function to call"},
		{Name: "core", Arg: "<version>", Help: "WebAssembly core feature set: 2 | 3 (default: best supported)"},
		{Name: cpuBaselineFlag, Bool: true, Help: "use only baseline CPU features (SSE2 on amd64; ARMv8.0+NEON on arm64)"},
		internalparallel.Flag(),
		{Name: "global", Short: "g", Bool: true, Help: "include shared user-wide plugins"},
		{Name: "local", Bool: true, Help: "include this project's plugins"},
		{Name: "bare", Bool: true, Help: "build without plugins"},
		{Name: "tinygo", Bool: true, Help: "build a standalone executable using TinyGo"},
		{Name: "verbose", Short: "v", Bool: true, Help: "show Go build output"},
	}
	parserFlags := append(append([]command.Flag(nil), flags...), knobs...)
	return &command.Cmd{
		Name:       "compile",
		Summary:    "build a standalone executable from a WebAssembly module",
		Args:       "<file>",
		Automation: command.DryRun,
		Flags:      flags,
		Knobs:      knobs,
		Normalize: func(args []string) ([]string, error) {
			return internalparallel.NormalizeArgs(args, parserFlags, false)
		},
		Run: func(context *command.Ctx) {
			if len(context.Args) != 1 {
				ui.Usage("compile: need exactly one <file>")
			}
			deferred, optimizations, cpuFeatures := compileKnobOverrides(context)
			environment.Compile(Options{
				Input: context.Args[0], Output: context.Str("output"), Target: context.Str("target"),
				OS: context.Str("os"), Arch: context.Str("arch"), Invoke: context.Str("invoke"),
				Core: context.Str("core"), Parallel: context.Str("parallel"), DeferredBoundsChecking: deferred, Optimizations: optimizations,
				CPUBaseline: context.Bool(cpuBaselineFlag), CPUFeatures: cpuFeatures,
				Global: context.Bool("global"), Local: context.Bool("local"), Bare: context.Bool("bare"),
				Verbose: context.Bool("verbose"), TinyGo: context.Bool("tinygo"),
				APE: context.Bool("ape"), Compression: context.Str("compress"),
				Preinit: context.Bool("preinit") || context.Str("preinit-func") != "", PreinitFunc: context.Str("preinit-func"),
			})
		},
	}
}

func compileKnobFlags() []command.Flag {
	configured, hasConfig, _ := settings.LoadConfigured()
	deferred := true
	if hasConfig {
		deferred = configured.Runtime.DeferredBoundsChecking
	}
	flags := pairedFlag(deferredBoundsCheckingFlag, deferred, "skip provably redundant explicit bounds checks")
	for _, knob := range settings.OptimizationCatalog() {
		name := knob.Name()
		on := knob.Default
		if hasConfig {
			on = knob.Value(configured)
		}
		flags = append(flags, pairedFlag(name, on, knob.Description)...)
	}
	for _, family := range settings.CPUFeatureCatalog() {
		on := family.Default
		if hasConfig {
			on = family.Value(configured)
		}
		flags = append(flags, pairedFlag("cpu-"+family.Name(), on, family.Description)...)
	}
	return flags
}

func pairedFlag(name string, on bool, description string) []command.Flag {
	state := "off"
	if on {
		state = "on"
	}
	return []command.Flag{
		{Name: name, Bool: true, Help: fmt.Sprintf("(default: %s) %s", state, description)},
		{Name: "no-" + name, Bool: true},
	}
}

func compileKnobOverrides(context *command.Ctx) (*bool, map[string]bool, map[string]bool) {
	var deferred *bool
	if value, set := pairedOverride(context, deferredBoundsCheckingFlag); set {
		deferred = &value
	}
	overrides := map[string]bool{}
	for _, knob := range settings.OptimizationCatalog() {
		name := knob.Name()
		if value, set := pairedOverride(context, name); set {
			overrides[name] = value
		}
	}
	var cpuOverrides map[string]bool
	for _, family := range settings.CPUFeatureCatalog() {
		name := family.Name()
		if value, set := pairedOverride(context, "cpu-"+name); set {
			if cpuOverrides == nil {
				cpuOverrides = map[string]bool{}
			}
			cpuOverrides[name] = value
		}
	}
	return deferred, overrides, cpuOverrides
}

func pairedOverride(context *command.Ctx, name string) (bool, bool) {
	on, off := context.Bool(name), context.Bool("no-"+name)
	if on && off {
		ui.Usage("compile: conflicting --%s and --no-%s", name, name)
	}
	if on {
		return true, true
	}
	if off {
		return false, true
	}
	return false, false
}
