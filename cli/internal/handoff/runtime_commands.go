// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package handoff

import (
	"fmt"
	"runtime"

	"github.com/wago-org/wago/cli/internal/command"
	internalparallel "github.com/wago-org/wago/cli/internal/parallel"
	"github.com/wago-org/wago/cli/internal/settings"
)

// RuntimeCommands describes the stable standard-runtime command surface used
// when no Active Runtime is available to describe its exact compiled profile.
// The manager owns no copy of this surface; routing, automation, completion,
// and fallback schema all consume this Runtime Handoff description.
func RuntimeCommands() []*command.Cmd {
	parallel := command.Flag{Name: "parallel", Short: "p", Arg: "[workers]", Help: "parallel function validation and compilation"}
	profileFlags := runtimeProfileFlags()
	knobs := runtimeCompilationKnobs()
	runFlags := []command.Flag{
		{Name: "invoke", Short: "e", Arg: "<name>", Help: "exported function to call; repeat to call multiple exports in order"},
	}
	runFlags = append(runFlags, runtimeWatchFlags()...)
	runFlags = append(runFlags,
		command.Flag{Name: "core", Arg: "<version>", Help: "WebAssembly core feature set: 2 | 3 (default: best supported)"},
		command.Flag{Name: "cpu-baseline", Bool: true, Help: "use only baseline CPU features (SSE2 on amd64; ARMv8.0+NEON on arm64)"},
		command.Flag{Name: "native-stack", Arg: "<size>", Help: "native execution stack capacity in bytes or KiB, MiB, GiB"},
		command.Flag{Name: "gc-heap", Arg: "<size>", Help: "throughput GC heap capacity in bytes or KiB, MiB, GiB"},
		command.Flag{Name: "gc-nursery", Arg: "<size>", Help: "throughput GC nursery capacity in bytes or KiB, MiB, GiB"},
		parallel,
	)
	runFlags = append(runFlags, profileFlags...)
	runCmd := &command.Cmd{Name: "run", Summary: "compile and execute a WebAssembly module (default)", Args: "<file> [args...]", Flags: runFlags, Knobs: cloneFlags(knobs), PassThrough: true}
	runCmd.Normalize = func(args []string) ([]string, error) {
		return internalparallel.NormalizeArgs(args, runCmd.AllFlags(), false)
	}
	validateCmd := &command.Cmd{Name: "validate", Aliases: []string{"check"}, Summary: "decode and validate a module", Args: "<file>", Flags: []command.Flag{parallel}, Automation: command.JSONOutput}
	validateCmd.Normalize = func(args []string) ([]string, error) {
		return internalparallel.NormalizeArgs(args, validateCmd.AllFlags(), false)
	}
	return []*command.Cmd{
		runCmd,
		{Name: "module", Aliases: []string{"mod"}, Summary: "inspect a module's imports, exports, and required capabilities", Children: []*command.Cmd{
			{Name: "imports", Summary: "list a module's imports", Args: "<file>", Automation: command.JSONOutput},
			{Name: "exports", Summary: "list a module's exports and types", Args: "<file>", Automation: command.JSONOutput},
			{Name: "capabilities", Aliases: []string{"caps"}, Summary: "list required capabilities", Args: "<file>", Automation: command.JSONOutput},
		}},
		validateCmd,
	}
}

func runtimeProfileFlags() []command.Flag {
	return []command.Flag{
		{Name: "local", Bool: true, Help: "use this project's plugins"},
		{Name: "global", Short: "g", Bool: true, Help: "use shared user-wide plugins"},
		{Name: "bare", Bool: true, Help: "run without plugins"},
	}
}

func runtimeCompilationKnobs() []command.Flag {
	configured, hasConfig, _ := settings.LoadConfigured()
	deferred := true
	if hasConfig {
		deferred = configured.Runtime.DeferredBoundsChecking
	}
	flags := pairedRuntimeFlag("deferred-bounds-checking", deferred, "skip provably redundant explicit bounds checks")
	for _, family := range settings.CPUFeaturesForArch(runtime.GOARCH) {
		on := family.Default
		if hasConfig {
			on = family.Value(configured)
		}
		flags = append(flags, pairedRuntimeFlag("cpu-"+family.Name(), on, family.Description)...)
	}
	for _, knob := range settings.OptimizationsForArch(runtime.GOARCH) {
		on := knob.Default
		if hasConfig {
			on = knob.Value(configured)
		}
		flags = append(flags, pairedRuntimeFlag(knob.Name(), on, knob.Description)...)
	}
	return flags
}

func pairedRuntimeFlag(name string, on bool, description string) []command.Flag {
	state := "off"
	if on {
		state = "on"
	}
	return []command.Flag{
		{Name: name, Bool: true, Help: fmt.Sprintf("(default: %s) %s", state, description)},
		{Name: "no-" + name, Bool: true},
	}
}

func cloneFlags(flags []command.Flag) []command.Flag { return append([]command.Flag(nil), flags...) }
