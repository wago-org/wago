// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package validate implements wago validate.
package validate

import (
	"fmt"
	"runtime"

	"github.com/wago-org/wago/cli/internal/automation"
	"github.com/wago-org/wago/cli/internal/command"
	"github.com/wago-org/wago/cli/internal/settings"
	"github.com/wago-org/wago/cli/internal/ui"
	runcmd "github.com/wago-org/wago/cli/runtime/commands/run"
	"github.com/wago-org/wago/cli/runtime/internal/modulefile"
	"github.com/wago-org/wago/internal/functionworkers"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func Command() *command.Cmd {
	flags := []command.Flag{runcmd.ParallelFlag()}
	return &command.Cmd{
		Name: "validate", Aliases: []string{"check"}, Summary: "decode and validate a module",
		Args: "<file>", Flags: flags,
		Automation: command.JSONOutput,
		Normalize: func(args []string) ([]string, error) {
			return runcmd.NormalizeParallelArgs(args, flags, false)
		},
		Long: "Use -p for adaptive parallel function validation, or -p8 / -p 8 / --parallel=8 to force a worker maximum.",
		Run:  run,
	}
}

func run(c *command.Ctx) {
	if len(c.Args) != 1 {
		ui.Usage("validate: need exactly one <file>")
	}
	src, err := modulefile.Read(c.Args[0])
	if err != nil {
		ui.Fatal("%v", err)
	}
	selection, err := settings.ResolveCompilation(settings.CompilationRequest{Arch: runtime.GOARCH, Parallel: c.Str("parallel")})
	if err != nil {
		if settings.IsCompilationSettingsError(err) {
			ui.Fatal("validate: %v", err)
		}
		ui.Usage("validate: %v", err)
	}
	if err := ModuleBytesWithPolicy(src, selection.FunctionWorkers); err != nil {
		ui.Fatal("%v", err)
	}
	if automation.JSON() {
		ui.PrintJSON(map[string]any{"valid": true, "file": c.Args[0], "bytes": len(src), "workers": selection.FunctionWorkers})
		return
	}
	fmt.Printf("%s %s is valid\n", ui.Cyan("✓"), c.Args[0])
}

func ModuleBytes(src []byte) error {
	return ModuleBytesWithPolicy(src, 1)
}

func ModuleBytesWithPolicy(src []byte, policy int) error {
	features := wasm.ValidationFeatures{
		CompactImports:       true,
		MultiMemory:          true,
		ExtendedConstGlobals: true,
		GCConstExpr:          true,
	}
	// The validator checks instruction syntax while walking raw bodies. On the
	// success path, defer the separate syntax walk. The ordinary decoder
	// remains authoritative for errors, including section and byte offsets.
	m, err := wasm.DecodeModuleForValidationWithFeatures(src, features)
	if err == nil && validateWithPolicy(m, features, policy) == nil {
		return nil
	}
	m, err = wasm.DecodeModuleWithFeatures(src, features)
	if err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	if err := validateWithPolicy(m, features, policy); err != nil {
		return fmt.Errorf("validate: %w", err)
	}
	return nil
}

func validateWithPolicy(m *wasm.Module, features wasm.ValidationFeatures, policy int) error {
	bodyBytes := 0
	if policy == 0 {
		for i := range m.Code {
			bodyBytes += len(m.Code[i].BodyBytes)
		}
	}
	workers := functionworkers.Resolve(policy, len(m.Code), bodyBytes)
	return wasm.ValidateModuleWithFeaturesAndWorkers(m, features, workers)
}
