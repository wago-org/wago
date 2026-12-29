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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/wago-org/wago"
	"github.com/wago-org/wago/cli/internal/automation"
	managerplugin "github.com/wago-org/wago/cli/manager/internal/plugin"
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/internal/wagopaths"
)

// GoApeInstallPackage is the go install target used to install the go-ape CLI.
const GoApeInstallPackage = "github.com/JairusSW/go-ape/cmd/go-ape@latest"

// DefaultAPETargets returns the default multi-platform target matrix for APE
// standalone executables.
func DefaultAPETargets() []Target {
	return []Target{
		{OS: "windows", Arch: "amd64"},
		{OS: "windows", Arch: "arm64"},
		{OS: "linux", Arch: "amd64"},
		{OS: "linux", Arch: "arm64"},
		{OS: "darwin", Arch: "amd64"},
		{OS: "darwin", Arch: "arm64"},
	}
}

// ResolveAPETargets resolves --os / --arch selectors or an explicit --target
// list into Wago-supported APE targets and optional BIOS MBR support.
func ResolveAPETargets(osSpec, archSpec, targetsSpec string, tinygo bool) ([]Target, bool, error) {
	sel, err := ResolveTargets(osSpec, archSpec, targetsSpec, true, tinygo)
	if err != nil {
		return nil, false, err
	}
	return sel.Targets, sel.BIOS, nil
}

func parseAPECompression(spec string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(spec)) {
	case "", "cape":
		return "cape", nil
	case "zstd", "lzma", "gzip", "none":
		return strings.ToLower(strings.TrimSpace(spec)), nil
	default:
		return "", fmt.Errorf("unsupported APE compression %q (supported: cape, zstd, lzma, gzip, none)", spec)
	}
}

// FindGoApe locates an installed go-ape binary via WAGO_GO_APE_BIN, PATH,
// ~/.go-ape/bin, GOBIN, or GOPATH/bin.
func FindGoApe() (string, bool) {
	if explicit := strings.TrimSpace(os.Getenv("WAGO_GO_APE_BIN")); explicit != "" {
		if info, err := os.Stat(explicit); err == nil && !info.IsDir() {
			return explicit, true
		}
		return "", false
	}
	if path, err := findTool("go-ape"); err == nil {
		return path, true
	}
	exeName := "go-ape"
	if runtime.GOOS == "windows" {
		exeName = "go-ape.exe"
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidate := filepath.Join(home, ".go-ape", "bin", exeName)
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			return candidate, true
		}
	}
	// Check `go env GOBIN` and `go env GOPATH`/bin in case `go install` was run
	// without adding Go's bin directory to PATH.
	for _, envKey := range []string{"GOBIN", "GOPATH"} {
		out, err := exec.Command("go", "env", envKey).Output()
		if err != nil {
			continue
		}
		for _, entry := range filepath.SplitList(strings.TrimSpace(string(out))) {
			if entry == "" {
				continue
			}
			candidate := filepath.Join(entry, exeName)
			if envKey == "GOPATH" {
				candidate = filepath.Join(entry, "bin", exeName)
			}
			if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
				return candidate, true
			}
		}
	}
	return "", false
}

// InstallGoApe installs the go-ape CLI via `go install github.com/JairusSW/go-ape/cmd/go-ape@latest`
// and returns the installed binary path.
func InstallGoApe(verbose bool) (string, error) {
	if err := automation.RequireOnline("install go-ape"); err != nil {
		return "", err
	}
	if err := requireToolchain("go"); err != nil {
		return "", err
	}
	cmd := exec.Command("go", "install", GoApeInstallPackage)
	automation.ConfigureCommand(cmd)
	if verbose {
		cmd.Stdout = os.Stderr
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("go install %s: %w", GoApeInstallPackage, err)
		}
	} else if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("go install %s: %w\n%s", GoApeInstallPackage, err, bytes.TrimSpace(out))
	}
	path, ok := FindGoApe()
	if !ok {
		return "", fmt.Errorf("go-ape was installed with `go install %s` but could not be found in PATH, ~/.go-ape/bin, GOBIN, or GOPATH/bin", GoApeInstallPackage)
	}
	return path, nil
}

func resolveGoApeBinary() (string, error) {
	if path, ok := FindGoApe(); ok {
		return path, nil
	}
	return "", fmt.Errorf("go-ape is required for APE builds; install it with: go install %s", GoApeInstallPackage)
}

// ParseAPETargets parses a comma-separated list (or preset: default, unix, all)
// of Wago-supported targets for APE standalone builds.
func ParseAPETargets(spec string) ([]Target, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" || strings.EqualFold(spec, "default") {
		return DefaultAPETargets(), nil
	}
	if strings.EqualFold(spec, "all") {
		return []Target{
			{OS: "windows", Arch: "amd64"},
			{OS: "windows", Arch: "arm64"},
			{OS: "linux", Arch: "amd64"},
			{OS: "linux", Arch: "arm64"},
			{OS: "linux", Arch: "riscv64"},
			{OS: "darwin", Arch: "amd64"},
			{OS: "darwin", Arch: "arm64"},
		}, nil
	}
	targets, _, err := ResolveAPETargets("", "", spec, false)
	return targets, err
}

// DefaultAPEOutput returns the default .com output filename for an APE build.
func DefaultAPEOutput(input string) string {
	extension := filepath.Ext(input)
	output := strings.TrimSuffix(input, extension)
	base := filepath.Base(input)
	if extension == base || output == "" || strings.HasSuffix(output, string(filepath.Separator)) {
		output = input
	}
	return output + ".com"
}

type apeArchPlan struct {
	dir  string
	tags []string
	aot  bool
}

type compiledTargets struct {
	builtPaths []string
	plugins    int
	aotArches  int
	archCount  int
}

func validateTargetToolchainsAndCore(request Request, targets []Target, modeLabel string) error {
	if err := requireToolchain("go"); err != nil {
		return err
	}
	if request.TinyGo {
		if err := requireToolchain("tinygo"); err != nil {
			return err
		}
		for _, target := range targets {
			if !target.supportsTinyGo() {
				if !request.APE && len(targets) == 1 {
					return fmt.Errorf("TinyGo standalone executables are not supported for target %s", target)
				}
				return fmt.Errorf("TinyGo %s standalone executables do not support target %s (supported: linux/amd64, linux/arm64, darwin/arm64)", modeLabel, target)
			}
		}
	}
	if request.Core == 3 {
		var unsupported []string
		for _, target := range targets {
			if !target.supportsCore3() {
				unsupported = append(unsupported, target.String())
			}
		}
		if len(unsupported) != 0 {
			if !request.APE && len(targets) == 1 {
				return fmt.Errorf("WebAssembly Core 3 is not supported for target %s", unsupported[0])
			}
			return fmt.Errorf("WebAssembly Core 3 is not supported for target(s) %s; pass --target linux/amd64,linux/arm64,darwin/arm64 or omit --core 3", strings.Join(unsupported, ", "))
		}
	}
	return nil
}

func compileStandaloneTargets(
	request Request,
	source []byte,
	targets []Target,
	buildDir string,
	outPathFor func(Target) string,
) (compiledTargets, error) {
	// Probe plugin inputs once in a shared staging dir to check whether plugins are active.
	probeDir := filepath.Join(buildDir, "probe")
	if err := os.MkdirAll(probeDir, 0o755); err != nil {
		return compiledTargets{}, err
	}
	inputs, err := managerplugin.PrepareStandalone(probeDir, request.Verbose)
	if err != nil {
		return compiledTargets{}, fmt.Errorf("prepare plugins: %w", err)
	}
	var selections []byte
	var prunedTags []string
	var prunedFeatures wago.CoreFeatures
	var hasPrunedFeatures bool
	hasPlugins := len(inputs.Build.ProviderImports) != 0 || len(inputs.Build.Selections) != 0
	if hasPlugins {
		selections, err = json.Marshal(inputs.Build.Selections)
		if err != nil {
			return compiledTargets{}, fmt.Errorf("encode plugin configuration: %w", err)
		}
	} else {
		// Validate the module against configured Wasm features up front on the host
		// before launching multi-target compilation, and prune unused Wasm proposals
		// from all target binaries to minimize output size.
		required, err := validateBareAPEModule(source, request)
		if err != nil {
			return compiledTargets{}, err
		}
		prunedFeatures, prunedTags = pruneUnusedAPEFeatures(required)
		hasPrunedFeatures = true
	}

	// Group targets by architecture so we can generate one AOT image per arch
	// (omitting the entire Wago compiler for minimal binary size) whenever the
	// build host can execute that architecture's generator, falling back cleanly
	// to pruned embedded-Wasm execution for unrunnable cross-architectures.
	targetsByArch := map[string][]Target{}
	archOrder := make([]string, 0, 3)
	for _, t := range targets {
		if _, seen := targetsByArch[t.Arch]; !seen {
			archOrder = append(archOrder, t.Arch)
		}
		targetsByArch[t.Arch] = append(targetsByArch[t.Arch], t)
	}

	baseEnv := []string{"GOWORK=off"}
	archPlans := make(map[string]apeArchPlan, len(archOrder))
	aotArches := 0

	for _, arch := range archOrder {
		archTargets := targetsByArch[arch]
		archReq := request
		if hasPrunedFeatures {
			archReq.Core = 0
			archReq.Features = prunedFeatures
			archReq.FeaturesSet = true
		}
		archReq.Optimizations = targetOptimizationsFor(request, arch)
		archReq.CPUFeatures = targetCPUFeaturesFor(request, arch)
		archBaseTags := mergeUniqueTags(targetTagsFor(request, arch), prunedTags)

		// Attempt AOT standalone codegen in an isolated directory (omits compiler
		// completely -> ~4-6x smaller). Failed attempts clean up the AOT directory
		// so the embedded fallback never sees partial AOT files or edited go.mod.
		aotDir := filepath.Join(buildDir, "arch-"+arch+"-aot")
		if plan, ok := tryPrepareAPEAOTArch(aotDir, arch, archTargets, source, inputs.Build.ProviderImports, selections, archReq, archBaseTags, baseEnv, hasPlugins, prunedFeatures); ok {
			archPlans[arch] = plan
			aotArches++
			continue
		}

		// Fallback: embedded module.wasm with pruned Wago runtime/compiler.
		archDir := filepath.Join(buildDir, "arch-"+arch)
		if err := os.MkdirAll(archDir, 0o755); err != nil {
			return compiledTargets{}, err
		}
		if _, err := managerplugin.PrepareStandalone(archDir, request.Verbose); err != nil {
			return compiledTargets{}, fmt.Errorf("prepare plugins for %s: %w", arch, err)
		}
		if err := os.WriteFile(filepath.Join(archDir, "module.wasm"), source, 0o644); err != nil {
			return compiledTargets{}, err
		}
		for _, target := range archTargets {
			fileName := fmt.Sprintf("main_%s_%s.go", target.OS, target.Arch)
			body := apeMainSource(inputs.Build.ProviderImports, selections, archReq, target)
			if err := os.WriteFile(filepath.Join(archDir, fileName), body, 0o644); err != nil {
				return compiledTargets{}, err
			}
		}
		tidyEnv := envWithOverrides(os.Environ(), append([]string{"CGO_ENABLED=0"}, baseEnv...)...)
		if err := runGo(archDir, tidyEnv, request.Verbose, "mod", "tidy"); err != nil {
			return compiledTargets{}, err
		}
		archPlans[arch] = apeArchPlan{
			dir:  archDir,
			tags: archBaseTags,
			aot:  false,
		}
	}

	builtPaths := make([]string, len(targets))
	buildErrs := make([]error, len(targets))
	sem := make(chan struct{}, max(1, min(runtime.GOMAXPROCS(0), max(1, len(targets)))))
	var wg sync.WaitGroup
	for idx, target := range targets {
		wg.Add(1)
		go func(i int, t Target) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			plan, ok := archPlans[t.Arch]
			if !ok {
				buildErrs[i] = fmt.Errorf("missing build plan for arch %s", t.Arch)
				return
			}
			binPath := outPathFor(t)
			tEnv := envWithOverrides(os.Environ(), append([]string{
				"CGO_ENABLED=0",
				"GOOS=" + t.OS,
				"GOARCH=" + t.Arch,
			}, baseEnv...)...)
			if request.TinyGo {
				args := []string{"build", "-scheduler=tasks", "-opt=z", "-gc=conservative"}
				if !request.KeepSymbols {
					args = append(args, "-no-debug")
				}
				args = append(args, wagopaths.TinyGoTargetFlags(t.OS, t.Arch)...)
				if len(plan.tags) != 0 {
					args = append(args, "-tags="+strings.Join(plan.tags, ","))
				}
				args = append(args, "-o", binPath, ".")
				cmd := exec.Command("tinygo", args...)
				cmd.Dir = plan.dir
				cmd.Env = tEnv
				automation.ConfigureCommand(cmd)
				if request.Verbose {
					cmd.Stdout = os.Stderr
					cmd.Stderr = os.Stderr
					if err := cmd.Run(); err != nil {
						buildErrs[i] = fmt.Errorf("tinygo build %s: %w", t, err)
						return
					}
				} else if out, err := cmd.CombinedOutput(); err != nil {
					buildErrs[i] = fmt.Errorf("tinygo build %s: %w\n%s", t, err, bytes.TrimSpace(out))
					return
				}
			} else {
				args := []string{"build", "-buildvcs=false", "-trimpath"}
				if !request.KeepSymbols {
					args = append(args, "-ldflags=-s -w")
				}
				if len(plan.tags) != 0 {
					args = append(args, "-tags="+strings.Join(plan.tags, ","))
				}
				args = append(args, "-o", binPath, ".")
				if err := runGo(plan.dir, tEnv, request.Verbose, args...); err != nil {
					buildErrs[i] = fmt.Errorf("go build %s: %w", t, err)
					return
				}
			}
			builtPaths[i] = binPath
		}(idx, target)
	}
	wg.Wait()
	for _, berr := range buildErrs {
		if berr != nil {
			return compiledTargets{}, berr
		}
	}

	return compiledTargets{
		builtPaths: builtPaths,
		plugins:    len(inputs.Build.Selections),
		aotArches:  aotArches,
		archCount:  len(archOrder),
	}, nil
}

func buildMultiOrCross(request Request, source []byte, targets []Target) (Result, error) {
	if err := validateTargetToolchainsAndCore(request, targets, "cross-platform"); err != nil {
		return Result{}, err
	}
	input, err := filepath.Abs(request.Input)
	if err != nil {
		return Result{}, err
	}
	inInfo, err := os.Stat(input)
	if err != nil {
		return Result{}, err
	}

	if len(targets) == 1 {
		target := targets[0]
		out := request.Output
		if out == "" {
			out = DefaultOutput(request.Input, target)
		}
		output, err := filepath.Abs(out)
		if err != nil {
			return Result{}, err
		}
		if filepath.Clean(input) == filepath.Clean(output) {
			return Result{}, fmt.Errorf("output path must differ from input")
		}
		if outInfo, outErr := os.Stat(output); outErr == nil {
			if outInfo.IsDir() {
				return Result{}, fmt.Errorf("output path %q is a directory", out)
			}
			if os.SameFile(inInfo, outInfo) {
				return Result{}, fmt.Errorf("output path must differ from input")
			}
		}
		if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
			return Result{}, err
		}

		buildDir, err := os.MkdirTemp("", "wago-standalone-*")
		if err != nil {
			return Result{}, err
		}
		defer os.RemoveAll(buildDir)

		compiled, err := compileStandaloneTargets(request, source, targets, buildDir, func(Target) string {
			return output
		})
		if err != nil {
			return Result{}, err
		}
		return Result{
			Output:  output,
			Outputs: compiled.builtPaths,
			Target:  target,
			Targets: targets,
			Plugins: compiled.plugins,
		}, nil
	}

	// Multi-target non-APE build: output is a directory containing one binary per target.
	outDir := request.Output
	if outDir == "" {
		outDir = "."
	}
	outDirAbs, err := filepath.Abs(outDir)
	if err != nil {
		return Result{}, err
	}
	if info, statErr := os.Stat(outDirAbs); statErr == nil && !info.IsDir() {
		return Result{}, fmt.Errorf("output path %q is a file; multi-target builds require a directory", request.Output)
	}
	if err := os.MkdirAll(outDirAbs, 0o755); err != nil {
		return Result{}, err
	}

	outByTarget := make(map[Target]string, len(targets))
	for _, t := range targets {
		p := DefaultMultiTargetOutput(outDirAbs, request.Input, t)
		if filepath.Clean(input) == filepath.Clean(p) {
			return Result{}, fmt.Errorf("output path %q must differ from input", p)
		}
		if outInfo, outErr := os.Stat(p); outErr == nil && os.SameFile(inInfo, outInfo) {
			return Result{}, fmt.Errorf("output path %q must differ from input", p)
		}
		outByTarget[t] = p
	}

	buildDir, err := os.MkdirTemp("", "wago-standalone-*")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(buildDir)

	compiled, err := compileStandaloneTargets(request, source, targets, buildDir, func(t Target) string {
		return outByTarget[t]
	})
	if err != nil {
		return Result{}, err
	}
	return Result{
		Output:  outDirAbs,
		Outputs: compiled.builtPaths,
		Target:  Target{OS: "multi", Arch: "multi"},
		Targets: targets,
		Plugins: compiled.plugins,
	}, nil
}

func buildAPE(request Request, source []byte) (Result, error) {
	targets := request.Targets
	if len(targets) == 0 {
		targets = request.APETargets
	}
	if len(targets) == 0 && !request.APEBIOS {
		if request.TinyGo {
			targets = defaultTinyGoAPETargets()
		} else {
			targets = DefaultAPETargets()
		}
	}
	comp, err := parseAPECompression(request.APECompression)
	if err != nil {
		return Result{}, err
	}
	if err := validateTargetToolchainsAndCore(request, targets, "APE"); err != nil {
		return Result{}, err
	}
	goApeBin, err := resolveGoApeBinary()
	if err != nil {
		return Result{}, err
	}
	if request.Output == "" {
		request.Output = DefaultAPEOutput(request.Input)
	}
	input, err := filepath.Abs(request.Input)
	if err != nil {
		return Result{}, err
	}
	output, err := filepath.Abs(request.Output)
	if err != nil {
		return Result{}, err
	}
	if filepath.Clean(input) == filepath.Clean(output) {
		return Result{}, fmt.Errorf("output path must differ from input")
	}
	inInfo, err := os.Stat(input)
	if err != nil {
		return Result{}, err
	}
	if outInfo, outErr := os.Stat(output); outErr == nil {
		if outInfo.IsDir() {
			return Result{}, fmt.Errorf("output path %q is a directory", request.Output)
		}
		if os.SameFile(inInfo, outInfo) {
			return Result{}, fmt.Errorf("output path must differ from input")
		}
	}
	if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
		return Result{}, err
	}

	buildDir, err := os.MkdirTemp("", "wago-ape-*")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(buildDir)

	binDir := filepath.Join(buildDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return Result{}, err
	}

	compiled, err := compileStandaloneTargets(request, source, targets, buildDir, func(t Target) string {
		p := filepath.Join(binDir, t.OS+"-"+t.Arch)
		if t.OS == "windows" {
			p += ".exe"
		}
		return p
	})
	if err != nil {
		return Result{}, err
	}

	metadata := map[string]string{
		"generator": "wago",
		"input":     filepath.Base(request.Input),
		"plugins":   strconv.Itoa(compiled.plugins),
	}
	if compiled.aotArches == compiled.archCount {
		metadata["mode"] = "aot"
	} else if compiled.aotArches > 0 {
		metadata["mode"] = "hybrid"
	} else {
		metadata["mode"] = "embedded"
	}
	if request.Invoke != "" {
		metadata["invoke"] = request.Invoke
	}
	if request.TinyGo {
		metadata["toolchain"] = "tinygo"
	}

	packArgs := []string{"pack", "-o", output, "--compress", comp}
	if request.APEBIOS {
		packArgs = append(packArgs, "--bios")
	}
	metaKeys := make([]string, 0, len(metadata))
	for k := range metadata {
		metaKeys = append(metaKeys, k)
	}
	sort.Strings(metaKeys)
	for _, k := range metaKeys {
		packArgs = append(packArgs, "--metadata", k+"="+metadata[k])
	}
	for i, t := range targets {
		packArgs = append(packArgs, "--target", t.String()+"="+compiled.builtPaths[i])
	}

	packCmd := exec.Command(goApeBin, packArgs...)
	packCmd.Env = envWithOverrides(os.Environ(), "GOWORK=off")
	automation.ConfigureCommand(packCmd)
	if request.Verbose {
		packCmd.Stdout = os.Stderr
		packCmd.Stderr = os.Stderr
		if err := packCmd.Run(); err != nil {
			return Result{}, fmt.Errorf("go-ape pack: %w", err)
		}
	} else if packOut, err := packCmd.CombinedOutput(); err != nil {
		return Result{}, fmt.Errorf("go-ape pack: %w\n%s", err, bytes.TrimSpace(packOut))
	}

	if warn := APEWindowsExtensionWarning(output, targets); warn != "" {
		fmt.Fprintf(os.Stderr, "wago: warning: %s\n", warn)
	}

	return Result{
		Output:     output,
		Outputs:    []string{output},
		Target:     Target{OS: "ape", Arch: "multi"},
		Targets:    targets,
		APETargets: targets,
		Plugins:    compiled.plugins,
	}, nil
}

// tryPrepareAPEAOTArch generates an ahead-of-time compiled Wago image for arch
// (omitting the Wasm compiler from all binaries of that architecture). Returns
// false if the current build host cannot execute the generator for arch or if
// the module requires OS-specific Core 3 features unavailable on the generator host.
func tryPrepareAPEAOTArch(
	aotDir, arch string,
	archTargets []Target,
	source []byte,
	providerImports []string,
	selections []byte,
	archReq Request,
	archBaseTags []string,
	baseEnv []string,
	hasPlugins bool,
	prunedFeatures wago.CoreFeatures,
) (apeArchPlan, bool) {
	genHost, ok := apeGeneratorHostForArch(arch)
	if !ok {
		return apeArchPlan{}, false
	}
	// If the module requires Core 3 features (e.g. GC, exceptions) and our
	// cross-arch generator host (e.g. darwin/amd64 under Rosetta) only supports
	// Core 2, fall back so Linux/amd64 gets full Core 3 support.
	if !genHost.supportsCore3() {
		if archReq.Core == 3 || (!hasPlugins && prunedFeatures&^wago.CoreFeaturesV2 != 0) {
			return apeArchPlan{}, false
		}
	}

	succeeded := false
	defer func() {
		if !succeeded {
			_ = os.RemoveAll(aotDir)
		}
	}()
	if err := os.MkdirAll(aotDir, 0o755); err != nil {
		return apeArchPlan{}, false
	}
	if _, err := managerplugin.PrepareStandalone(aotDir, archReq.Verbose); err != nil {
		return apeArchPlan{}, false
	}
	if err := os.WriteFile(filepath.Join(aotDir, "module.wasm"), source, 0o644); err != nil {
		return apeArchPlan{}, false
	}

	// APE AOT machine code must run on every CPU of this architecture unless the
	// caller explicitly configured per-CPU overrides.
	genReq := archReq
	genTags := append([]string(nil), archBaseTags...)
	if len(genReq.CPUFeatures) == 0 {
		genReq.CPUBaseline = true
		genTags = mergeUniqueTags(genTags, []string{"wago_cpu_baseline"})
	}
	// Clamp generator features to what genHost supports (and Core 2 if any target
	// in archTargets is Core 2 only).
	if genReq.Core == 0 && genReq.FeaturesSet {
		if !genHost.supportsCore3() {
			genReq.Features &= wago.CoreFeaturesV2
		}
	}

	mainPath := filepath.Join(aotDir, "main.go")
	if err := os.WriteFile(mainPath, mainSource(providerImports, selections, genReq, generateModule), 0o644); err != nil {
		return apeArchPlan{}, false
	}
	genEnv := envWithOverrides(os.Environ(), append([]string{
		"CGO_ENABLED=0",
		"GOOS=" + genHost.OS,
		"GOARCH=" + genHost.Arch,
	}, baseEnv...)...)
	if err := runGo(aotDir, genEnv, archReq.Verbose, "mod", "tidy"); err != nil {
		return apeArchPlan{}, false
	}
	nativeRuntime, err := prepareNativeRuntime(aotDir, genEnv)
	if err != nil {
		return apeArchPlan{}, false
	}
	runTags := []string{"wago_standalone_generator"}
	if archReq.TinyGo {
		runTags = append(runTags, "wago_target_tinygo")
	}
	runTags = mergeUniqueTags(runTags, genTags)
	if err := runGo(aotDir, genEnv, archReq.Verbose, "run", "-trimpath", "-tags="+strings.Join(runTags, ","), "."); err != nil {
		return apeArchPlan{}, false
	}
	tagsForRuntime, err := linkStandaloneLauncher(aotDir, nativeRuntime, mainPath, providerImports, selections, genReq)
	if err != nil {
		return apeArchPlan{}, false
	}

	// When plugins are active, rewrite main.go into per-OS files so Core 2
	// targets (windows/amd64, darwin/amd64) clamp Features cleanly.
	if hasPlugins {
		_ = os.Remove(mainPath)
		for _, target := range archTargets {
			tReq := genReq
			tReq.Features, tReq.FeaturesSet = targetFeaturesFor(genReq, target)
			fileName := fmt.Sprintf("main_%s_%s.go", target.OS, target.Arch)
			body := append([]byte(fmt.Sprintf("//go:build %s && %s\n\n", target.OS, target.Arch)),
				mainSource(providerImports, selections, tReq, launchCompiled)...)
			if err := os.WriteFile(filepath.Join(aotDir, fileName), body, 0o644); err != nil {
				return apeArchPlan{}, false
			}
		}
	}

	// Keep link-time guardPageBuilt aligned with the AOT generator host across
	// all OS targets of this architecture so signal-based vs explicit bounds
	// check expectations always match.
	finalTags := mergeUniqueTags(tagsForRuntime, genTags)
	if !archReq.TinyGo {
		if targetHasGuardPageBuilt(genHost, genTags) {
			finalTags = mergeUniqueTags(finalTags, []string{"wago_guardpage"})
		} else {
			finalTags = mergeUniqueTags(finalTags, []string{"wago_no_guardpage"})
		}
	}

	succeeded = true
	return apeArchPlan{
		dir:  aotDir,
		tags: finalTags,
		aot:  true,
	}, true
}

func targetHasGuardPageBuilt(t Target, tags []string) bool {
	hasTag := func(want string) bool {
		for _, tag := range tags {
			if tag == want {
				return true
			}
		}
		return false
	}
	if hasTag("wago_guardpage") {
		return true
	}
	if hasTag("wago_no_guardpage") {
		return false
	}
	if t.OS == "darwin" && t.Arch == "arm64" {
		return true
	}
	if t.OS == "linux" && t.Arch == "amd64" {
		return true
	}
	return false
}

func apeGeneratorHostForArch(arch string) (Target, bool) {
	if arch == runtime.GOARCH {
		return Target{OS: runtime.GOOS, Arch: arch}, true
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" && arch == "amd64" {
		if err := exec.Command("arch", "-x86_64", "true").Run(); err == nil {
			return Target{OS: "darwin", Arch: "amd64"}, true
		}
	}
	return Target{}, false
}

func defaultTinyGoAPETargets() []Target {
	return []Target{
		{OS: "linux", Arch: "amd64"},
		{OS: "linux", Arch: "arm64"},
		{OS: "darwin", Arch: "arm64"},
	}
}

func validateBareAPEModule(source []byte, request Request) (wago.CoreFeatures, error) {
	config := wago.NewRuntimeConfig().
		WithDeferBoundsChecks(request.DeferredBoundsChecking).
		WithFunctionWorkers(request.FunctionWorkers)
	switch request.Core {
	case 0:
		if request.FeaturesSet {
			// Clamp to host-supported features so cross-target validation doesn't
			// reject Core 3 features on a Core 2 host or vice versa.
			supported := wago.NewRuntimeConfig().CoreFeatures()
			config = config.WithCoreFeatures(request.Features & supported)
		}
	case 2:
		config = config.WithCoreFeatures(wago.CoreFeaturesV2)
	case 3:
		config = config.WithCoreFeatures(wago.CoreFeaturesV3)
	}
	rt := wago.NewRuntime(wago.WithRuntimeConfig(config))
	defer func() { _ = rt.Close() }()
	mod, err := rt.Compile(source)
	if err != nil {
		return 0, err
	}
	required := mod.Compiled().RequiredFeatures()
	if err := mod.Close(); err != nil {
		return 0, err
	}
	return required, nil
}

// pruneUnusedAPEFeatures computes the closed feature mask required by the
// compiled module and returns wago_no_* build tags for every unused proposal.
func pruneUnusedAPEFeatures(required wago.CoreFeatures) (wago.CoreFeatures, []string) {
	kept := required
	if kept.IsEnabled(wago.CoreFeatureGC) {
		kept |= wago.CoreFeatureTypedFunctionReferences
	}
	if kept.IsEnabled(wago.CoreFeatureTypedFunctionReferences) {
		kept |= wago.CoreFeatureReferenceTypes
	}
	if kept.IsEnabled(wago.CoreFeatureExtendedConstExpressions) {
		kept |= wago.CoreFeatureExtendedConst
	}
	if kept.IsEnabled(wago.CoreFeatureExtendedConst) {
		kept |= wago.CoreFeatureExtendedConstExpressions
	}

	const relaxedSIMD = wago.CoreFeatures(buildfeatures.RelaxedSIMDBit)
	buildMask := kept
	if kept.IsEnabled(wago.CoreFeatureSIMD) {
		buildMask |= relaxedSIMD
	}

	infos := append(wago.FeatureInfos(), wago.FeatureInfo{Feature: relaxedSIMD, Name: "relaxed-simd"})
	var tags []string
	for _, info := range infos {
		if !buildMask.IsEnabled(info.Feature) {
			tags = append(tags, "wago_no_"+strings.ReplaceAll(info.Name, "-", "_"))
		}
	}
	sort.Strings(tags)
	return kept, tags
}

func mergeUniqueTags(lists ...[]string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, list := range lists {
		for _, t := range list {
			if t == "" {
				continue
			}
			if _, ok := seen[t]; !ok {
				seen[t] = struct{}{}
				out = append(out, t)
			}
		}
	}
	return out
}

func targetTagsFor(request Request, arch string) []string {
	if len(request.TargetBuildTags) != 0 {
		if tags, ok := request.TargetBuildTags[arch]; ok {
			return tags
		}
	}
	return request.BuildTags
}

func targetOptimizationsFor(request Request, arch string) map[string]bool {
	if len(request.TargetOptimizations) != 0 {
		if opts, ok := request.TargetOptimizations[arch]; ok {
			return opts
		}
	}
	return request.Optimizations
}

func targetCPUFeaturesFor(request Request, arch string) map[string]bool {
	if len(request.TargetCPUFeatures) != 0 {
		if feats, ok := request.TargetCPUFeatures[arch]; ok {
			return feats
		}
	}
	return request.CPUFeatures
}

func targetFeaturesFor(request Request, target Target) (wago.CoreFeatures, bool) {
	if request.Core != 0 {
		return 0, false
	}
	if !request.FeaturesSet {
		return 0, false
	}
	features := request.Features
	if !target.supportsCore3() {
		features &= wago.CoreFeaturesV2
	}
	return features, true
}

func apeMainSource(providerImports []string, selections []byte, request Request, target Target) []byte {
	providerImports = append([]string(nil), providerImports...)
	sort.Strings(providerImports)
	hasPlugins := len(providerImports) != 0 || len(selections) != 0
	features, featuresSet := targetFeaturesFor(request, target)
	optimizations := targetOptimizationsFor(request, target.Arch)
	cpuFeatures := targetCPUFeaturesFor(request, target.Arch)

	var source bytes.Buffer
	fmt.Fprintf(&source, "//go:build %s && %s\n\n", target.OS, target.Arch)
	source.WriteString("package main\n\nimport (\n\t_ \"embed\"\n\t\"os\"\n")
	if hasPlugins {
		source.WriteString("\t\"encoding/json\"\n")
	}
	source.WriteString("\n\twago \"github.com/wago-org/wago\"\n")
	source.WriteString("\t\"github.com/wago-org/wago/cli/standalone\"\n")
	for index, providerImport := range providerImports {
		fmt.Fprintf(&source, "\tprovider%d %q\n", index, providerImport)
	}
	source.WriteString(")\n\n")
	source.WriteString("//go:embed module.wasm\nvar module []byte\n\n")

	pluginSet := "wago.PluginSet{}"
	if hasPlugins {
		pluginSet = "pluginSet()"
		fmt.Fprintf(&source, "var selectionJSON = []byte(%q)\n\n", selections)
		source.WriteString("func pluginSet() wago.PluginSet {\n\tvar selections []wago.PluginSelection\n\tif err := json.Unmarshal(selectionJSON, &selections); err != nil { panic(err) }\n\tvar providers []wago.PluginProvider\n")
		for index := range providerImports {
			fmt.Fprintf(&source, "\tproviders = append(providers, provider%d.Providers()...)\n", index)
		}
		source.WriteString("\treturn wago.PluginSet{Providers: providers, Selections: selections}\n}\n\n")
	}

	fmt.Fprintf(&source, "var options = standalone.Options{Invoke: %q, Core: %d, DeferBoundsChecks: %t, FunctionWorkers: %d, Features: %d, FeaturesSet: %t, CPUBaseline: %t",
		request.Invoke, request.Core, request.DeferredBoundsChecking, request.FunctionWorkers, features, featuresSet, request.CPUBaseline)
	if len(optimizations) != 0 {
		source.WriteString(", OptimizationKnobs: map[string]bool{")
		names := make([]string, 0, len(optimizations))
		for name := range optimizations {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Fprintf(&source, "%q: %t, ", name, optimizations[name])
		}
		source.WriteString("}")
	}
	if len(cpuFeatures) != 0 {
		source.WriteString(", CPUFeatures: map[string]bool{")
		names := make([]string, 0, len(cpuFeatures))
		for name := range cpuFeatures {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Fprintf(&source, "%q: %t, ", name, cpuFeatures[name])
		}
		source.WriteString("}")
	}
	source.WriteString("}\n\n")
	fmt.Fprintf(&source, "func main() { os.Exit(standalone.Run(module, %s, options, os.Args)) }\n", pluginSet)
	return source.Bytes()
}
