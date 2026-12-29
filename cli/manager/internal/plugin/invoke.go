// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Invocation routing selects plugin scope and runtime artifacts for a
// forwarded runtime command.
package plugin

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/wago-org/wago/cli/internal/handoff"
	"github.com/wago-org/wago/internal/wagopaths"
)

type Environment interface {
	SelectScope(global, local, bare bool) error
	RuntimeBinary() (path string, configured bool, err error)
}

func Resolve(base string, profile wagopaths.Profile, args []string, environment Environment) (string, error) {
	if profile != wagopaths.ProfileStandard {
		return base, nil
	}
	if err := ApplyScope(args, environment); err != nil {
		return "", err
	}
	path, configured, err := environment.RuntimeBinary()
	if err != nil {
		return "", err
	}
	if configured {
		return path, nil
	}
	return base, nil
}

func ApplyScope(args []string, environment Environment) error {
	if len(args) == 0 {
		return nil
	}
	if args[0] == "plugin" || args[0] == "plugins" {
		// Use the handoff router as the single alias list so every forwarded
		// inspection command selects its plugin scope before runtime launch.
		if len(args) < 2 || !handoff.RuntimeOwnsPluginCommand(args[1:]) {
			return nil
		}
		if err := environment.SelectScope(
			hasBoolFlag(args[2:], nil, "--global", "-g"),
			hasBoolFlag(args[2:], nil, "--local", "-l"),
			false,
		); err != nil {
			return fmt.Errorf("plugin %s: %w", args[1], err)
		}
		return nil
	}
	if args[0] == "build" {
		buildValueFlags := map[string]bool{
			"--output": true, "-o": true, "--core": true, "--target": true,
			"--os": true, "--arch": true, "--invoke": true, "-e": true,
		}
		if err := environment.SelectScope(
			hasBoolFlag(args[1:], buildValueFlags, "--global", "-g"),
			hasBoolFlag(args[1:], buildValueFlags, "--local"),
			hasBoolFlag(args[1:], buildValueFlags, "--bare"),
		); err != nil {
			return fmt.Errorf("build: %w", err)
		}
		return nil
	}
	return applyRunScope(args, environment)
}

func applyRunScope(args []string, environment Environment) error {
	if len(args) == 0 {
		return nil
	}
	if args[0] == "run" {
		args = args[1:]
	} else if !handoff.LooksLikeRuntimeTarget(args[0]) && !strings.HasPrefix(args[0], "-") {
		return nil
	}
	global, local, bare := false, false, false
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "--" {
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			continue
		}
		name, _, inline := strings.Cut(arg, "=")
		switch name {
		case "--global", "-g":
			global = true
		case "--local":
			local = true
		case "--bare":
			bare = true
		case "--invoke", "-e", "--core", "--watch-interval", "--native-stack", "--gc-heap", "--gc-nursery":
			if !inline && index+1 < len(args) {
				index++
			}
		case "--parallel", "-p":
			if !inline && index+1 < len(args) {
				if _, err := strconv.Atoi(args[index+1]); err == nil {
					index++
				}
			}
		}
	}
	if err := environment.SelectScope(global, local, bare); err != nil {
		return fmt.Errorf("run: %w", err)
	}
	return nil
}

func hasBoolFlag(args []string, valueFlags map[string]bool, names ...string) bool {
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "--" {
			return false
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			continue
		}
		flagName, _, inline := strings.Cut(arg, "=")
		if valueFlags[flagName] {
			if !inline && index+1 < len(args) {
				index++
			}
			continue
		}
		if flagName == "--parallel" || flagName == "-p" {
			if !inline && index+1 < len(args) {
				if _, err := strconv.Atoi(args[index+1]); err == nil {
					index++
				}
			}
			continue
		}
		for _, name := range names {
			if arg == name {
				return true
			}
		}
	}
	return false
}
