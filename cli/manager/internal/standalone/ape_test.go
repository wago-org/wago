// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package standalone

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/wago-org/wago"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

type goApeInspectManifest struct {
	HasWindowsPE bool              `json:"has_windows_pe"`
	CapeVersion  int               `json:"cape_version"`
	Entries      []json.RawMessage `json:"entries"`
	Metadata     map[string]string `json:"metadata"`
}

func verifyAndInspectAPE(t *testing.T, path string) goApeInspectManifest {
	t.Helper()
	goApeBin, err := resolveGoApeBinary()
	if err != nil {
		t.Fatalf("resolveGoApeBinary: %v", err)
	}
	if out, err := exec.Command(goApeBin, "verify", path).CombinedOutput(); err != nil {
		t.Fatalf("go-ape verify(%s): %v\n%s", path, err, out)
	}
	inspectOut, err := exec.Command(goApeBin, "inspect", "--json", path).CombinedOutput()
	if err != nil {
		t.Fatalf("go-ape inspect --json(%s): %v\n%s", path, err, inspectOut)
	}
	var manifest goApeInspectManifest
	if err := json.Unmarshal(inspectOut, &manifest); err != nil {
		t.Fatalf("decode go-ape inspect output: %v\n%s", err, inspectOut)
	}
	return manifest
}

func TestParseAPECompression(t *testing.T) {
	cases := map[string]string{
		"":     "cape",
		"cape": "cape",
		"CAPE": "cape",
		"zstd": "zstd",
		"lzma": "lzma",
		"gzip": "gzip",
		"none": "none",
	}
	for input, want := range cases {
		got, err := parseAPECompression(input)
		if err != nil || got != want {
			t.Errorf("parseAPECompression(%q) = (%q, %v), want (%q, nil)", input, got, err, want)
		}
	}
	if _, err := parseAPECompression("brotli"); err == nil {
		t.Fatal("expected error for unsupported compression mode")
	}
}

func TestParseAPETargetsAndDefaultAPEOutput(t *testing.T) {
	defaults, err := ParseAPETargets("")
	if err != nil {
		t.Fatalf("ParseAPETargets default: %v", err)
	}
	if len(defaults) != 6 {
		t.Fatalf("default APE targets = %v, want 6", defaults)
	}
	unix, err := ParseAPETargets("unix")
	if err != nil || len(unix) != 4 {
		t.Fatalf("ParseAPETargets unix = %v, %v", unix, err)
	}
	all, err := ParseAPETargets("all")
	if err != nil || len(all) != 7 {
		t.Fatalf("ParseAPETargets all = %v, %v", all, err)
	}
	if _, err := ParseAPETargets("plan9/amd64"); err == nil {
		t.Fatal("expected error for unsupported APE target")
	}
	if got := DefaultAPEOutput("fib.wasm"); got != "fib.com" {
		t.Fatalf("DefaultAPEOutput(fib.wasm) = %q, want fib.com", got)
	}
	if got := DefaultAPEOutput("myprog"); got != "myprog.com" {
		t.Fatalf("DefaultAPEOutput(myprog) = %q, want myprog.com", got)
	}

	targets, bios, err := ResolveAPETargets("windows,darwin,linux,bios", "amd64,arm64", "", false)
	if err != nil || !bios || len(targets) != 6 {
		t.Fatalf("ResolveAPETargets(windows,darwin,linux,bios / amd64,arm64) = %v, bios=%v, err=%v", targets, bios, err)
	}
	unixOnly, biosUnix, err := ResolveAPETargets("linux,darwin", "arm64", "", false)
	if err != nil || biosUnix || len(unixOnly) != 2 {
		t.Fatalf("ResolveAPETargets(linux,darwin / arm64) = %v, bios=%v, err=%v", unixOnly, biosUnix, err)
	}
}

func TestAPEMainSourceClampsFeaturesPerTarget(t *testing.T) {
	req := Request{
		Invoke:      "fib",
		Features:    wago.CoreFeaturesV3,
		FeaturesSet: true,
	}
	winSrc := string(apeMainSource(nil, nil, req, Target{OS: "windows", Arch: "amd64"}))
	if !strings.Contains(winSrc, "//go:build windows && amd64") {
		t.Fatalf("missing build tag in windows source:\n%s", winSrc)
	}
	if !strings.Contains(winSrc, "standalone.Run(module, wago.PluginSet{}, options, os.Args)") {
		t.Fatalf("missing standalone.Run call:\n%s", winSrc)
	}
	wantWinFeatures, _ := targetFeaturesFor(req, Target{OS: "windows", Arch: "amd64"})
	if wantWinFeatures != wago.CoreFeaturesV2 {
		t.Fatalf("windows/amd64 clamped features = %v, want CoreFeaturesV2", wantWinFeatures)
	}
	wantLinuxFeatures, _ := targetFeaturesFor(req, Target{OS: "linux", Arch: "amd64"})
	if wantLinuxFeatures != wago.CoreFeaturesV3 {
		t.Fatalf("linux/amd64 features = %v, want CoreFeaturesV3", wantLinuxFeatures)
	}
}

func TestBuildAPECore3ValidationRejectsUnsupportedTargets(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "add.wasm")
	module := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec([]byte{0x60, 2, 0x7f, 0x7f, 1, 0x7f})),
		wasmtest.Section(3, wasmtest.Vec([]byte{0})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("add", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(wasmtest.Code([]byte{0x20, 0x00, 0x20, 0x01, 0x6a, 0x0b}))),
	)
	if err := os.WriteFile(input, module, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Build(Request{
		Input:      input,
		Output:     filepath.Join(dir, "add.com"),
		Core:       3,
		APE:        true,
		APETargets: DefaultAPETargets(),
	})
	if err == nil || !strings.Contains(err.Error(), "windows/amd64") {
		t.Fatalf("expected Core 3 rejection mentioning windows/amd64, got: %v", err)
	}
}

func requireGoApeForTest(t *testing.T) {
	t.Helper()
	if _, ok := FindGoApe(); !ok {
		if os.Getenv("CI") != "" {
			t.Fatalf("go-ape is not installed in CI; install with: go install %s", GoApeInstallPackage)
		}
		t.Skipf("go-ape is not installed; install with: go install %s", GoApeInstallPackage)
	}
}

func TestBuildAPEFullMatrixAndExecute(t *testing.T) {
	requireGoApeForTest(t)
	root, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(root, "tests", "fixtures", "wasm", "fib.wasm")
	outDir := t.TempDir()
	output := filepath.Join(outDir, "fib.com")

	t.Setenv("WAGO_SRC", root)
	t.Setenv("WAGO_HOME", t.TempDir())
	t.Setenv("WAGO_BARE", "1")

	res, err := Build(Request{
		Input:  input,
		Output: output,
		Invoke: "fib",
		APE:    true,
	})
	if err != nil {
		t.Fatalf("Build APE: %v", err)
	}
	if res.Output != output {
		t.Fatalf("res.Output = %q, want %q", res.Output, output)
	}
	if len(res.APETargets) != 6 {
		t.Fatalf("res.APETargets = %v, want 6", res.APETargets)
	}

	manifest := verifyAndInspectAPE(t, output)
	if !manifest.HasWindowsPE || len(manifest.Entries) != 6 {
		t.Fatalf("unexpected APE manifest: %+v", manifest)
	}
	if manifest.CapeVersion == 0 {
		t.Fatalf("expected CAPE compression in APE manifest: %+v", manifest)
	}
	if manifest.Metadata["generator"] != "wago" || manifest.Metadata["invoke"] != "fib" {
		t.Fatalf("unexpected APE metadata: %#v", manifest.Metadata)
	}
	if manifest.Metadata["mode"] != "aot" && runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		t.Fatalf("expected AOT mode on darwin/arm64, got %q", manifest.Metadata["mode"])
	}
	if info, err := os.Stat(output); err != nil {
		t.Fatal(err)
	} else if manifest.Metadata["mode"] == "aot" && info.Size() > 10<<20 {
		t.Fatalf("AOT 6-platform APE fib.com unexpectedly large: %d bytes (want <= 10 MiB)", info.Size())
	}

	cacheDir := filepath.Join(t.TempDir(), "cache")
	env := append(os.Environ(), "GOAPE_CACHE_DIR="+cacheDir)

	if runtime.GOOS != "windows" {
		// Execute fib(20) == 6765 on native Unix host via POSIX shell.
		cmd := exec.Command("/bin/sh", output, "20")
		cmd.Env = env
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("run APE fib(20): %v\nstderr=%s", err, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr: %q", stderr.String())
		}
		if got := strings.TrimSpace(stdout.String()); got != "6765" {
			t.Fatalf("APE fib(20) = %q, want 6765", got)
		}

		// Verify error message preserves program basename (fib.com).
		bad := exec.Command("/bin/sh", output, "notanumber")
		bad.Env = env
		badOut, badErr := bad.CombinedOutput()
		if badErr == nil || !strings.Contains(string(badOut), "fib.com:") {
			t.Fatalf("expected fib.com diagnostic for bad arg, got err=%v out=%q", badErr, badOut)
		}

		// Verify --assimilate works on a copy.
		copyPath := filepath.Join(t.TempDir(), "fib-native.com")
		raw, err := os.ReadFile(output)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(copyPath, raw, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("/bin/sh", copyPath, "--assimilate").CombinedOutput(); err != nil {
			t.Fatalf("--assimilate: %v\n%s", err, out)
		}
		directOut, err := exec.Command(copyPath, "10").CombinedOutput()
		if err != nil || strings.TrimSpace(string(directOut)) != "55" {
			t.Fatalf("assimilated direct fib(10) = %q, %v (want 55)", directOut, err)
		}
	} else {
		// On Windows, execute the native PE32+ APE directly.
		cmd := exec.Command(output, "20")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("run Windows APE fib(20): %v\nstderr=%s", err, stderr.String())
		}
		if got := strings.TrimSpace(stdout.String()); got != "6765" {
			t.Fatalf("Windows APE fib(20) = %q, want 6765", got)
		}
	}

	// Test Rosetta 2 (darwin/amd64) on Apple Silicon if available.
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		if err := exec.Command("arch", "-x86_64", "true").Run(); err == nil {
			cmd := exec.Command("arch", "-x86_64", "/bin/sh", output, "20")
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != "6765" {
				t.Fatalf("Rosetta darwin/amd64 fib(20) = %q, %v (want 6765)", out, err)
			}
		}
	}

	// Test native Windows PE32+ directly under Wine if available.
	if _, err := exec.LookPath("wine"); err == nil {
		cmd := exec.Command("wine", output, "20")
		cmd.Env = append(os.Environ(), "WINEDEBUG=-all", "MVK_CONFIG_LOG_LEVEL=0", "GOAPE_NO_WINE_ESCAPE=1")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil || strings.TrimSpace(stdout.String()) != "6765" {
			t.Fatalf("Wine windows/amd64 fib(20) = %q (stderr=%q), %v (want 6765)", stdout.String(), stderr.String(), err)
		}
	}
}

func TestPruneUnusedAPEFeatures(t *testing.T) {
	kept, tags := pruneUnusedAPEFeatures(0)
	if kept != 0 {
		t.Fatalf("kept = %v, want 0", kept)
	}
	joined := strings.Join(tags, ",")
	for _, want := range []string{"wago_no_gc", "wago_no_simd", "wago_no_relaxed_simd", "wago_no_threads", "wago_no_exception_handling"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("pruned tags missing %q: %v", want, tags)
		}
	}

	keptSIMD, tagsSIMD := pruneUnusedAPEFeatures(wago.CoreFeatureSIMD)
	if !keptSIMD.IsEnabled(wago.CoreFeatureSIMD) {
		t.Fatalf("expected SIMD kept: %v", keptSIMD)
	}
	joinedSIMD := strings.Join(tagsSIMD, ",")
	if strings.Contains(joinedSIMD, "wago_no_simd") || strings.Contains(joinedSIMD, "wago_no_relaxed_simd") {
		t.Fatalf("SIMD tags should not be pruned when module uses SIMD: %v", tagsSIMD)
	}
	if !strings.Contains(joinedSIMD, "wago_no_gc") {
		t.Fatalf("expected unused GC pruned for SIMD module: %v", tagsSIMD)
	}
}

func TestBuildAPESIMDModuleAndExecute(t *testing.T) {
	requireGoApeForTest(t)
	root, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	input := filepath.Join(dir, "simd.wasm")
	// (module (func (export "main") (result i32) v128.const i32x4 0 0 0 0 drop i32.const 7))
	simdWasm := []byte{
		0, 'a', 's', 'm', 1, 0, 0, 0,
		1, 5, 1, 0x60, 0, 1, 0x7f,
		3, 2, 1, 0,
		7, 8, 1, 4, 'm', 'a', 'i', 'n', 0, 0,
		10, 25, 1, 23, 0, 0xfd, 0x0c,
		0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0,
		0x1a, 0x41, 7, 0x0b,
	}
	if err := os.WriteFile(input, simdWasm, 0o644); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "simd.com")
	t.Setenv("WAGO_SRC", root)
	t.Setenv("WAGO_HOME", t.TempDir())
	t.Setenv("WAGO_BARE", "1")

	if _, err := Build(Request{
		Input:  input,
		Output: output,
		APE:    true,
	}); err != nil {
		t.Fatalf("Build SIMD APE: %v", err)
	}
	_ = verifyAndInspectAPE(t, output)
	if runtime.GOOS != "windows" {
		cmd := exec.Command("/bin/sh", output)
		cmd.Env = append(os.Environ(), "GOAPE_CACHE_DIR="+filepath.Join(t.TempDir(), "cache"))
		out, err := cmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "7" {
			t.Fatalf("SIMD APE run = %q, %v (want 7)", out, err)
		}
	} else {
		out, err := exec.Command(output).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "7" {
			t.Fatalf("Windows SIMD APE run = %q, %v (want 7)", out, err)
		}
	}
}
