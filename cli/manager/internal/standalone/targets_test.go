// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package standalone

import (
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestNormalizeOSAndArchSynonyms(t *testing.T) {
	osCases := map[string]string{
		"windows": "windows", "win": "windows", "WIN32": "windows", "win64": "windows",
		"darwin": "darwin", "mac": "darwin", "macOS": "darwin", "osx": "darwin",
		"linux": "linux", "LINUX": "linux",
		"bios": "bios",
	}
	for input, want := range osCases {
		got, ok := NormalizeOS(input)
		if !ok || got != want {
			t.Errorf("NormalizeOS(%q) = (%q, %v), want (%q, true)", input, got, ok, want)
		}
	}
	if _, ok := NormalizeOS("freebsd"); ok {
		t.Error("expected NormalizeOS(freebsd) to be false")
	}

	archCases := map[string]string{
		"amd64": "amd64", "x86_64": "amd64", "x86-64": "amd64", "X64": "amd64",
		"arm64": "arm64", "aarch64": "arm64",
		"riscv64": "riscv64", "rv64": "riscv64",
	}
	for input, want := range archCases {
		got, ok := NormalizeArch(input)
		if !ok || got != want {
			t.Errorf("NormalizeArch(%q) = (%q, %v), want (%q, true)", input, got, ok, want)
		}
	}
	if _, ok := NormalizeArch("386"); ok {
		t.Error("expected NormalizeArch(386) to be false")
	}
}

func TestParseTargetNormalizesSynonyms(t *testing.T) {
	cases := map[string]Target{
		"win/x64":       {OS: "windows", Arch: "amd64"},
		"win64/x86_64":  {OS: "windows", Arch: "amd64"},
		"mac/aarch64":   {OS: "darwin", Arch: "arm64"},
		"macos/x86-64":  {OS: "darwin", Arch: "amd64"},
		"osx/arm64":     {OS: "darwin", Arch: "arm64"},
		"linux/rv64":    {OS: "linux", Arch: "riscv64"},
		"linux/aarch64": {OS: "linux", Arch: "arm64"},
	}
	for input, want := range cases {
		got, err := ParseTarget(input)
		if err != nil {
			t.Fatalf("ParseTarget(%q): %v", input, err)
		}
		if got != want {
			t.Errorf("ParseTarget(%q) = %v, want %v", input, got, want)
		}
	}
	for _, bad := range []string{"mac/rv64", "win/riscv64", "bios/amd64", "plan9/amd64", "linux"} {
		if _, err := ParseTarget(bad); err == nil {
			t.Errorf("expected ParseTarget(%q) to fail", bad)
		}
	}
}

func TestResolveTargetsUnifiedSelectors(t *testing.T) {
	host := Target{OS: runtime.GOOS, Arch: runtime.GOARCH}

	// Default non-APE -> host.
	sel, err := ResolveTargets("", "", "", false, false)
	if err != nil || sel.APE || !reflect.DeepEqual(sel.Targets, []Target{host}) {
		t.Fatalf("default non-APE = %+v, %v", sel, err)
	}

	// Synonym deduplication in --os and --arch.
	sel, err = ResolveTargets("mac,darwin,macos", "x86_64,amd64,x64", "", false, false)
	want := []Target{{OS: "darwin", Arch: "amd64"}}
	if err != nil || sel.APE || !reflect.DeepEqual(sel.Targets, want) {
		t.Fatalf("dedup synonyms = %+v, %v (want %v)", sel, err, want)
	}

	// Multi-platform non-APE matrix skips unsupported windows/riscv64 and darwin/riscv64.
	sel, err = ResolveTargets("win,mac,linux", "x64,aarch64,rv64", "", false, false)
	wantMatrix := []Target{
		{OS: "windows", Arch: "amd64"},
		{OS: "windows", Arch: "arm64"},
		{OS: "darwin", Arch: "amd64"},
		{OS: "darwin", Arch: "arm64"},
		{OS: "linux", Arch: "amd64"},
		{OS: "linux", Arch: "arm64"},
		{OS: "linux", Arch: "riscv64"},
	}
	if err != nil || sel.APE || !reflect.DeepEqual(sel.Targets, wantMatrix) {
		t.Fatalf("multi matrix = %+v, %v (want %v)", sel, err, wantMatrix)
	}

	// Explicit single unsupported pair errors.
	if _, err := ResolveTargets("mac", "rv64", "", false, false); err == nil {
		t.Fatal("expected explicit mac/rv64 to fail")
	}

	// BIOS requires --ape.
	if _, err := ResolveTargets("linux,bios", "amd64", "", false, false); err == nil || !strings.Contains(err.Error(), "--ape") {
		t.Fatalf("expected bios without --ape error, got %v", err)
	}
	if _, err := ResolveTargets("", "", "linux/amd64,bios", false, false); err == nil || !strings.Contains(err.Error(), "--ape") {
		t.Fatalf("expected --target bios without --ape error, got %v", err)
	}

	// --target ape / go-ape combines with --os / --arch.
	for _, alias := range []string{"ape", "go-ape"} {
		sel, err = ResolveTargets("win,linux,bios", "x64,aarch64", alias, false, false)
		wantAPE := []Target{
			{OS: "windows", Arch: "amd64"},
			{OS: "windows", Arch: "arm64"},
			{OS: "linux", Arch: "amd64"},
			{OS: "linux", Arch: "arm64"},
		}
		if err != nil || !sel.APE || !sel.BIOS || !reflect.DeepEqual(sel.Targets, wantAPE) {
			t.Fatalf("--target %s + --os/--arch = %+v, %v", alias, sel, err)
		}
	}

	// --ape combines with explicit comma-separated --target list.
	sel, err = ResolveTargets("", "", "win/x64,mac/aarch64,linux/rv64", true, false)
	wantExplicit := []Target{
		{OS: "windows", Arch: "amd64"},
		{OS: "darwin", Arch: "arm64"},
		{OS: "linux", Arch: "riscv64"},
	}
	if err != nil || !sel.APE || !reflect.DeepEqual(sel.Targets, wantExplicit) {
		t.Fatalf("--ape + --target list = %+v, %v", sel, err)
	}

	// --target os/arch cannot combine with --os or --arch.
	if _, err := ResolveTargets("linux", "", "darwin/arm64", false, false); err == nil {
		t.Fatal("expected error combining --target with --os")
	}
}

func TestDefaultMultiTargetOutputAndWindowsWarning(t *testing.T) {
	got := DefaultMultiTargetOutput("dist", "/tmp/fib.wasm", Target{OS: "linux", Arch: "amd64"})
	if got != filepath.Join("dist", "fib-linux-amd64") {
		t.Fatalf("DefaultMultiTargetOutput linux = %q", got)
	}
	gotWin := DefaultMultiTargetOutput("dist", "/tmp/fib.wasm", Target{OS: "windows", Arch: "amd64"})
	if gotWin != filepath.Join("dist", "fib-windows-amd64.exe") {
		t.Fatalf("DefaultMultiTargetOutput windows = %q", gotWin)
	}
	gotDot := DefaultMultiTargetOutput(".", "fib.wasm", Target{OS: "darwin", Arch: "arm64"})
	if gotDot != "fib-darwin-arm64" {
		t.Fatalf("DefaultMultiTargetOutput dot = %q", gotDot)
	}

	withWin := []Target{{OS: "windows", Arch: "amd64"}, {OS: "linux", Arch: "amd64"}}
	unixOnly := []Target{{OS: "linux", Arch: "amd64"}, {OS: "darwin", Arch: "arm64"}}

	if w := APEWindowsExtensionWarning("fib.com", withWin); w != "" {
		t.Errorf("unexpected warning for .com: %q", w)
	}
	if w := APEWindowsExtensionWarning("fib.EXE", withWin); w != "" {
		t.Errorf("unexpected warning for .EXE: %q", w)
	}
	if w := APEWindowsExtensionWarning("fib", unixOnly); w != "" {
		t.Errorf("unexpected warning without Windows target: %q", w)
	}
	if w := APEWindowsExtensionWarning("fib", withWin); !strings.Contains(w, ".com or .exe") {
		t.Errorf("expected Windows extension warning, got %q", w)
	}
}
