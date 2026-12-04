// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Command tinygo-build runs TinyGo with Wago's default ARM64 SDK.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/wago-org/wago/internal/tinygosdk"
)

func main() {
	if err := run(); err != nil {
		var child *exec.ExitError
		if errors.As(err, &child) {
			os.Exit(child.ExitCode())
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) < 7 {
		return fmt.Errorf("usage: tinygo-build GOOS GOARCH DIRECTORY GOWORK COMPILER COMMAND [ARGS...]")
	}
	goos, arch := os.Args[1], os.Args[2]
	if goos == "" {
		goos = runtime.GOOS
	}
	if arch == "" {
		arch = runtime.GOARCH
	}
	dir, work, compiler := os.Args[3], os.Args[4], os.Args[5]
	env := append(os.Environ(), "GOOS="+goos, "GOARCH="+arch, "GOWORK="+work)
	env, err := tinygosdk.Prepare(context.Background(), compiler, dir, env, goos, arch)
	if err != nil {
		return err
	}
	args := os.Args[6:]
	if tinygosdk.UsesARM64Runtime(goos, arch) && (args[0] == "build" || args[0] == "test") {
		hasStackSize := false
		for _, arg := range args[1:] {
			if arg == "-stack-size" || strings.HasPrefix(arg, "-stack-size=") {
				hasStackSize = true
				break
			}
		}
		if !hasStackSize {
			args = append([]string{args[0], "-stack-size=128KB"}, args[1:]...)
		}
	}
	cmd := exec.Command(compiler, args...)
	cmd.Dir = dir
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
