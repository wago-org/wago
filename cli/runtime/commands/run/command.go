// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package run implements wago run.
package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/wago-org/wago"
	"github.com/wago-org/wago/cli/internal/command"
	"github.com/wago-org/wago/cli/internal/settings"
	"github.com/wago-org/wago/cli/internal/ui"
	"github.com/wago-org/wago/cli/internal/wasmcall"
	"github.com/wago-org/wago/cli/runtime/internal/modulefile"
)

// Environment supplies only profile-specific flags, optimization knobs, and
// runtime construction. All command behavior remains in this package.
type Environment interface {
	ProfileFlags() []command.Flag
	LoadRuntime(*wago.RuntimeConfig, []string) *wago.Runtime
}

func Command(environment Environment) *command.Cmd {
	flags := []command.Flag{
		{Name: "invoke", Short: "e", Arg: "<name>", Help: "exported function to call; repeat to call multiple exports in order"},
	}
	flags = append(flags, watchFlags()...)
	flags = append(flags,
		command.Flag{Name: "core", Arg: "<version>", Help: "WebAssembly core feature set: 2 | 3 (default: best supported)"},
		command.Flag{Name: cpuBaselineFlag, Bool: true, Help: "use only baseline CPU features (SSE2 on amd64; ARMv8.0+NEON on arm64)"},
		command.Flag{Name: "native-stack", Arg: "<size>", Help: "native execution stack capacity in bytes or KiB, MiB, GiB"},
	)
	flags = append(flags, gcFlags()...)
	flags = append(flags, ParallelFlag())
	flags = append(flags, environment.ProfileFlags()...)
	knobs := append(DeferredBoundsCheckingFlags(), CPUFeatureFlags()...)
	knobs = append(knobs, OptimizationFlags()...)
	parserFlags := append(append([]command.Flag(nil), flags...), knobs...)
	implementation := implementation{environment: environment}
	return &command.Cmd{
		Name: "run", Summary: "compile and execute a WebAssembly module (default)",
		Args: "<file> [args...]", Flags: flags, Knobs: knobs, PassThrough: true,
		Normalize: func(args []string) ([]string, error) {
			return NormalizeParallelArgs(args, parserFlags, false)
		},
		Long: "<file> is raw .wasm. Args after the file are typed by the\n" +
			"signature; override per-arg with a suffix:  42   7:i64   3.5:f64\n" +
			"Repeated --invoke flags share one instance and consume positional values by function arity;\n" +
			"remaining values are not passed as function parameters.\n" +
			"Wago flags may appear before or after <file>; use -- before colliding guest flags.\n" +
			"Selected Core 3 features default on where supported; use --core 2 for strict Release 2\n" +
			"or --core 3 for the complete release. Use -p for\n" +
			"adaptive validation/compile parallelism, or -p8 / -p 8 / --parallel=8 to force a\n" +
			"worker maximum. " + gcLongHelp() +
			"Advanced compiler controls are listed in `wago run --help-optimizations`.",
		Run: implementation.Run,
	}
}

type componentEnvironment interface {
	RunComponent(context.Context, *wago.RuntimeConfig, []string, []byte) (uint32, error)
}

type implementation struct {
	environment Environment
}

func (cmd implementation) Run(ctx *command.Ctx) {
	if runWatch(ctx) {
		return
	}
	deferredBoundsChecking, err := DeferredBoundsOverride(ctx)
	if err != nil {
		ui.Usage("run: %v", err)
	}
	positionals := ctx.Args
	if len(positionals) == 0 {
		ui.Usage("run: need a <file>")
	}
	optimizations, err := OptimizationOverrides(ctx)
	if err != nil {
		ui.Usage("run: %v", err)
	}
	cpuFeatures, err := CPUFeatureOverrides(ctx)
	if err != nil {
		ui.Usage("run: %v", err)
	}
	selection, err := settings.ResolveCompilation(settings.CompilationRequest{
		Arch: runtime.GOARCH, Core: ctx.Str("core"), Parallel: ctx.Str("parallel"),
		DeferredBoundsChecking: deferredBoundsChecking, Optimizations: optimizations,
		CPUBaseline: ctx.Bool(cpuBaselineFlag), CPUFeatures: cpuFeatures,
	})
	if err != nil {
		if settings.IsCompilationSettingsError(err) {
			ui.Fatal("run: %v", err)
		}
		ui.Usage("run: %v", err)
	}
	gc, configuredGC, err := gcConfiguration(ctx)
	if err != nil {
		ui.Usage("run: %v", err)
	}
	config := selection.RuntimeConfig()
	if raw := ctx.Str("native-stack"); raw != "" {
		stackBytes, err := parseNativeStackBytes(raw)
		if err != nil {
			ui.Usage("run: --native-stack: %v", err)
		}
		config = config.WithNativeStackBytes(stackBytes)
		if err := config.Validate(); err != nil {
			ui.Usage("run: --native-stack: %v", err)
		}
	}
	source, err := modulefile.Read(positionals[0])
	if err != nil {
		ui.Fatal("%v", err)
	}
	if bytes.HasPrefix(source, []byte("\x00asm\x0d\x00\x01\x00")) {
		if len(ctx.Strings("invoke")) != 0 || configuredGC {
			ui.Usage("run: Component Model commands do not accept --invoke or core GC flags")
		}
		runner, ok := cmd.environment.(componentEnvironment)
		if !ok {
			ui.Fatal("run: component command support is unavailable")
		}
		code, err := runner.RunComponent(context.Background(), config, positionals, source)
		if err != nil {
			ui.Fatal("run: %v", err)
		}
		if code != 0 {
			os.Exit(int(code))
		}
		return
	}
	runtime := cmd.environment.LoadRuntime(config, positionals)
	module, err := runtime.Compile(source)
	if err != nil {
		_ = runtime.CloseContext(context.Background())
		ui.Fatal("%v", err)
	}
	var instance *wago.Instance
	// Teardown order is part of the plugin lifecycle contract: instances release
	// module uses, modules notify close observers, then Runtime.CloseContext waits
	// for runtime observers and plugin Stop before main can exit.
	finish := func() error {
		var instanceErr error
		if instance != nil {
			instanceErr = instance.Close()
		}
		return errors.Join(instanceErr, module.Close(), runtime.CloseContext(context.Background()))
	}
	fatal := func(format string, args ...any) {
		_ = finish()
		ui.Fatal(format, args...)
	}
	compiled := module.Compiled()
	exports := ctx.Strings("invoke")
	if len(exports) == 0 {
		export, err := wasmcall.ResolveExport(compiled, "")
		if err != nil {
			fatal("%v", err)
		}
		exports = []string{export}
	} else {
		for index, export := range exports {
			resolved, err := wasmcall.ResolveExport(compiled, export)
			if err != nil {
				fatal("%v", err)
			}
			exports[index] = resolved
		}
	}
	type invocation struct {
		export  string
		params  []wago.ValType
		values  []uint64
		results []wago.ValType
	}
	invocations := make([]invocation, 0, len(exports))
	arguments := positionals[1:]
	for _, export := range exports {
		params, results, err := compiled.Signature(export)
		if err != nil {
			fatal("run: %v", err)
		}
		if export == "_start" && (len(params) != 0 || len(results) != 0) {
			fatal("run: _start must have signature () -> ()")
		}
		if err := wasmcall.ValidateSignature(params, results); err != nil {
			fatal("run: %s: %v", export, err)
		}
		count := len(params)
		if len(arguments) < count {
			fatal("run: %s: expected %d arg(s), got %d", export, count, len(arguments))
		}
		values, err := wasmcall.ParseArgs(arguments[:count], params)
		if err != nil {
			fatal("%v", err)
		}
		invocations = append(invocations, invocation{
			export: export, params: params, values: values, results: results,
		})
		arguments = arguments[count:]
	}
	handleGuestExit := func(err error) {
		var exit *wago.ExitError
		if !errors.As(err, &exit) {
			return
		}
		teardownErr := finish()
		// A zero-code guest exit is success only when teardown also
		// succeeds; otherwise os.Exit(0) would hide plugin Stop errors.
		if exit.Code == 0 && teardownErr != nil {
			ui.Fatal("run: teardown: %v", teardownErr)
		}
		os.Exit(int(exit.Code))
	}
	instance, err = instantiate(runtime, module, gc, configuredGC)
	if err != nil {
		handleGuestExit(err)
		fatal("%v", friendlyInstantiationError(err))
	}
	for _, invocation := range invocations {
		typedArgs := make([]wago.Value, len(invocation.values))
		for i, bits := range invocation.values {
			typedArgs[i] = wago.ValueOf(invocation.params[i], bits)
		}
		//lint:ignore SA1019 InvokeValues is required to dispatch Runtime invoke hooks.
		typedResults, err := instance.InvokeValues(context.Background(), invocation.export, typedArgs...)
		if err != nil {
			handleGuestExit(err)
			fatal("%s %s", ui.Red("trap:"), trapReason(err))
		}
		result := make([]uint64, len(typedResults))
		for i, value := range typedResults {
			result[i] = value.Bits()
		}
		if output := format(result, invocation.results); output != "" {
			fmt.Println(output)
		}
	}
	if err := finish(); err != nil {
		ui.Fatal("run: teardown: %v", err)
	}
}

func friendlyInstantiationError(err error) error {
	if !errors.Is(err, wago.ErrMissingImport) {
		return err
	}
	const prefix = `module imports "`
	message := err.Error()
	start := strings.Index(message, prefix)
	if start < 0 {
		return err
	}
	importName := message[start+len(prefix):]
	end := strings.IndexByte(importName, '"')
	if end < 0 {
		return err
	}
	return fmt.Errorf("no installed plugin provides this host import\n\n  %s\n\nAdd a plugin that provides it", importName[:end])
}

func parseNativeStackBytes(raw string) (uint64, error) {
	value := raw
	multiplier := uint64(1)
	switch {
	case strings.HasSuffix(value, "GiB"):
		value, multiplier = value[:len(value)-3], 1<<30
	case strings.HasSuffix(value, "MiB"):
		value, multiplier = value[:len(value)-3], 1<<20
	case strings.HasSuffix(value, "KiB"):
		value, multiplier = value[:len(value)-3], 1<<10
	case strings.HasSuffix(value, "B"):
		value = value[:len(value)-1]
	}
	if value == "" {
		return 0, errors.New("size is empty")
	}
	limit := wago.MaxNativeStackBytes / multiplier
	var count uint64
	for i := 0; i < len(value); i++ {
		digit := value[i]
		if digit < '0' || digit > '9' {
			return 0, fmt.Errorf("invalid size %q", raw)
		}
		digit -= '0'
		if uint64(digit) > limit || count > (limit-uint64(digit))/10 {
			return 0, fmt.Errorf("size %q exceeds %d bytes", raw, wago.MaxNativeStackBytes)
		}
		count = count*10 + uint64(digit)
	}
	bytes := count * multiplier
	if bytes < wago.MinNativeStackBytes {
		return 0, fmt.Errorf("size must be at least %d bytes", wago.MinNativeStackBytes)
	}
	if bytes&15 != 0 {
		return 0, fmt.Errorf("size must be 16-byte aligned, got %d bytes", bytes)
	}
	return bytes, nil
}

func trapReason(err error) string {
	var trap *wago.TrapError
	if errors.As(err, &trap) {
		return strings.TrimPrefix(trap.Error(), "wasm trap: ")
	}
	return err.Error()
}
