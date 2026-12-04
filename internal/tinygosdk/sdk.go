// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package tinygosdk prepares Wago's TinyGo runtime for hosted ARM64 builds.
package tinygosdk

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

//go:embed arm64.patch
var arm64Patch []byte

const Version = "0.43.0"

func UsesARM64Runtime(goos, goarch string) bool {
	return goarch == "arm64" && (goos == "darwin" || goos == "linux")
}

// Prepare gives the compiler an immutable patched SDK for hosted ARM64.
// Other targets use the selected SDK directly.
func Prepare(ctx context.Context, compiler, dir string, env []string, goos, goarch string) ([]string, error) {
	if !UsesARM64Runtime(goos, goarch) {
		return env, nil
	}
	command := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, compiler, args...)
		cmd.Dir = dir
		cmd.Env = env
		return cmd.Output()
	}
	version, err := command("version")
	if err != nil {
		return nil, fmt.Errorf("check TinyGo version: %w", err)
	}
	if !strings.HasPrefix(string(version), "tinygo version "+Version+" ") {
		return nil, fmt.Errorf("building Wago for ARM64 requires TinyGo %s (got %q)", Version, bytes.TrimSpace(version))
	}
	root, err := command("env", "TINYGOROOT")
	if err != nil {
		return nil, fmt.Errorf("locate TinyGo SDK: %w", err)
	}
	source, err := filepath.EvalSymlinks(strings.TrimSpace(string(root)))
	if err != nil {
		return nil, fmt.Errorf("locate TinyGo SDK: %w", err)
	}
	sdk, err := cachedSDK(ctx, source)
	if err != nil {
		return nil, err
	}
	if env == nil {
		env = os.Environ()
	}
	return append(env, "TINYGOROOT="+sdk), nil
}

func cachedSDK(ctx context.Context, source string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	cache = filepath.Join(cache, "wago", "tinygo")
	key := sha256.Sum256(append([]byte(source+"\x00"), arm64Patch...))
	sdk := filepath.Join(cache, fmt.Sprintf("%x", key))
	if _, err := os.Stat(sdk); err == nil {
		return sdk, nil
	}
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(cache, ".prepare-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	if err := overlay(staging, source, ""); err != nil {
		return "", err
	}
	if err := apply(ctx, staging); err != nil {
		return "", err
	}
	if err := os.Rename(staging, sdk); err != nil {
		if _, statErr := os.Stat(sdk); statErr != nil {
			return "", err
		}
	}
	return sdk, nil
}

func overlay(sdk, source, relative string) error {
	entries, err := os.ReadDir(filepath.Join(source, relative))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		rel := filepath.Join(relative, entry.Name())
		from, to := filepath.Join(source, rel), filepath.Join(sdk, rel)
		// TinyGo merges selected source directories with the Go SDK using
		// DirEntry.IsDir, which does not follow directory symlinks.
		if entry.IsDir() && (relative != "" || rel == "src") {
			if err := os.Mkdir(to, 0o755); err != nil {
				return err
			}
			if err := overlay(sdk, source, rel); err != nil {
				return err
			}
			continue
		}
		switch rel {
		case "src/internal/task/task_stack.go", "src/internal/task/task_stack_alloc_default.go",
			"src/internal/task/task_stack_alloc_lazy.go", "src/runtime/gc_blocks.go",
			"src/runtime/gc_active_task_default.go", "src/runtime/gc_active_task_unix_arm64.go",
			"src/runtime/gc_task_stack_default.go", "src/runtime/gc_task_stack_unix_arm64.go":
			data, err := os.ReadFile(from)
			if err != nil {
				return err
			}
			if err := os.WriteFile(to, data, 0o644); err != nil {
				return err
			}
		default:
			if entry.Name() != ".git" {
				if err := os.Symlink(from, to); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func apply(ctx context.Context, sdk string) error {
	run := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"apply", "--whitespace=nowarn"}, args...)...)
		cmd.Dir = sdk
		cmd.Stdin = bytes.NewReader(arm64Patch)
		return cmd.CombinedOutput()
	}
	if _, err := run("--check", "--reverse"); err == nil {
		return nil
	}
	if output, err := run(); err != nil {
		return fmt.Errorf("prepare TinyGo ARM64 runtime: %w: %s", err, bytes.TrimSpace(output))
	}
	return nil
}
