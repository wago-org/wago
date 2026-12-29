// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package manager

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/wago-org/wago"
	"github.com/wago-org/wago/cli/internal/automation"
	"github.com/wago-org/wago/cli/internal/project"
	"github.com/wago-org/wago/cli/internal/settings"
	"github.com/wago-org/wago/cli/internal/tui"
	"github.com/wago-org/wago/cli/internal/ui"
	authlogin "github.com/wago-org/wago/cli/manager/commands/auth/login"
	cacheclean "github.com/wago-org/wago/cli/manager/commands/cache/clean"
	cacheoptions "github.com/wago-org/wago/cli/manager/commands/cache/options"
	cacheprune "github.com/wago-org/wago/cli/manager/commands/cache/prune"
	compilecmd "github.com/wago-org/wago/cli/manager/commands/compile"
	configcompletions "github.com/wago-org/wago/cli/manager/commands/config/completions"
	configoptions "github.com/wago-org/wago/cli/manager/commands/config/options"
	pluginadd "github.com/wago-org/wago/cli/manager/commands/plugin/add"
	plugincatalog "github.com/wago-org/wago/cli/manager/commands/plugin/catalog"
	pluginconfig "github.com/wago-org/wago/cli/manager/commands/plugin/config"
	"github.com/wago-org/wago/cli/manager/commands/plugin/deprecate"
	"github.com/wago-org/wago/cli/manager/commands/plugin/grant"
	pluginoutdated "github.com/wago-org/wago/cli/manager/commands/plugin/outdated"
	"github.com/wago-org/wago/cli/manager/commands/plugin/publish"
	pluginrebuild "github.com/wago-org/wago/cli/manager/commands/plugin/rebuild"
	pluginremove "github.com/wago-org/wago/cli/manager/commands/plugin/remove"
	pluginTree "github.com/wago-org/wago/cli/manager/commands/plugin/tree"
	"github.com/wago-org/wago/cli/manager/commands/plugin/unpublish"
	pluginupdate "github.com/wago-org/wago/cli/manager/commands/plugin/update"
	updatecmd "github.com/wago-org/wago/cli/manager/commands/update"
	versioninstall "github.com/wago-org/wago/cli/manager/commands/version/install"
	managercache "github.com/wago-org/wago/cli/manager/internal/cache"
	managerconfig "github.com/wago-org/wago/cli/manager/internal/config"
	managerplugin "github.com/wago-org/wago/cli/manager/internal/plugin"
	managerprogress "github.com/wago-org/wago/cli/manager/internal/progress"
	"github.com/wago-org/wago/cli/manager/internal/registry"
	managerself "github.com/wago-org/wago/cli/manager/internal/self"
	managerstandalone "github.com/wago-org/wago/cli/manager/internal/standalone"
	managerstatus "github.com/wago-org/wago/cli/manager/internal/status"
	managerversion "github.com/wago-org/wago/cli/manager/internal/version"
	"github.com/wago-org/wago/internal/wagopaths"
)

// commandEnvironment adapts manager-owned domain modules to command packages.
// Parsing, validation, and command-level orchestration stay in command.go.
type commandEnvironment struct{ ctx context.Context }

func (e commandEnvironment) context() context.Context {
	if e.ctx != nil {
		return e.ctx
	}
	return context.Background()
}

func (commandEnvironment) Compile(options compilecmd.Options) {
	var preinited []byte
	if options.Preinit && !automation.DryRun() {
		raw, err := os.ReadFile(options.Input)
		if err != nil {
			fatal("compile: --preinit read %q: %v", options.Input, err)
		}
		preinited, err = wago.Preinit(raw, options.PreinitFunc)
		if err != nil {
			fatal("compile: --preinit: %v", err)
		}
	}
	if err := managerplugin.Select(options.Global, options.Local, options.Bare); err != nil {
		fatal("compile: %v", err)
	}
	targetSel, err := managerstandalone.ResolveTargets(options.OS, options.Arch, options.Target, options.APE, options.TinyGo)
	if err != nil {
		fatal("compile: %v", err)
	}
	if options.Compression != "" && !targetSel.APE {
		fatal("compile: --compress requires --ape (or --target ape)")
	}
	if targetSel.APE {
		compileAPE(options, targetSel, preinited)
		return
	}
	host := managerstandalone.Target{OS: runtime.GOOS, Arch: runtime.GOARCH}
	if len(targetSel.Targets) > 1 || targetSel.Targets[0] != host {
		compileMultiOrCross(options, targetSel, preinited)
		return
	}
	target := targetSel.Targets[0]
	output := options.Output
	if output == "" {
		output = managerstandalone.DefaultOutput(options.Input, target)
	}
	selection, err := settings.ResolveCompilation(settings.CompilationRequest{
		Arch: target.Arch, Core: options.Core, Parallel: options.Parallel,
		DeferredBoundsChecking: options.DeferredBoundsChecking, Optimizations: options.Optimizations,
		CPUBaseline: options.CPUBaseline, CPUFeatures: options.CPUFeatures,
	})
	if err != nil {
		fatal("compile: %v", err)
	}
	features := selection.CoreFeatures()
	builtFeatures, err := selection.Build.FeaturesMask()
	if err != nil {
		fatal("compile: %v", err)
	}
	if missing := features &^ builtFeatures; selection.Core != 0 && missing != 0 {
		fatal("compile: core %d requires features excluded by the build profile: %s", selection.Core, missing)
	}
	tags, err := selection.Build.Tags()
	if err != nil {
		fatal("compile: %v", err)
	}
	tags = append(tags, selection.CPUBuildTags(target.Arch)...)
	if automation.DryRun() {
		var core any = selection.Core
		if selection.Core == 0 {
			core = "auto"
		}
		plan := map[string]any{
			"input": options.Input, "output": output, "target": target.String(), "core": core,
			"functionWorkers": selection.FunctionWorkers, "deferredBoundsChecking": selection.DeferredBoundsChecking,
		}
		if len(tags) != 0 {
			plan["buildTags"] = tags
		}
		if options.TinyGo {
			plan["toolchain"] = "tinygo"
		}
		if options.Invoke != "" {
			plan["invoke"] = options.Invoke
		}
		if len(selection.Optimizations) != 0 {
			plan["optimizations"] = selection.Optimizations
		}
		if selection.CPUBaseline {
			plan["cpuBaseline"] = true
		}
		if len(selection.CPUFeatures) != 0 {
			plan["cpuFeatures"] = selection.CPUFeatures
		}
		automation.PrintPlan("build standalone executable", plan)
		return
	}
	progress := managerprogress.NewProgress(os.Stderr)
	if options.Verbose {
		progress.DisableAnimation()
	}
	progress.Title("Compiling " + filepath.Base(options.Input))
	progress.Begin("Building " + target.String())
	result, err := managerstandalone.Build(managerstandalone.Request{
		Input: options.Input, Source: preinited, Output: output, Target: target, Invoke: options.Invoke, Core: selection.Core, Verbose: options.Verbose,
		DeferredBoundsChecking: selection.DeferredBoundsChecking, FunctionWorkers: selection.FunctionWorkers, Optimizations: selection.Optimizations,
		CPUBaseline: selection.CPUBaseline, CPUFeatures: selection.CPUFeatures,
		Features: features & builtFeatures, FeaturesSet: true, BuildTags: tags, TinyGo: options.TinyGo,
	})
	if err != nil {
		progress.Fail("Standalone build failed")
		fatal("compile: %v", err)
	}
	progress.Finish("Built standalone executable")
	fmt.Printf("\n%s\n", displayPath(result.Output))
}

func resolveMultiArchCompilation(options compilecmd.Options, targets []managerstandalone.Target) (
	firstSelection settings.CompilationSelection,
	baseTags []string,
	targetBuildTags map[string][]string,
	targetOpts map[string]map[string]bool,
	targetCPUs map[string]map[string]bool,
) {
	archOrder := make([]string, 0, 3)
	archSeen := map[string]bool{}
	for _, t := range targets {
		if !archSeen[t.Arch] {
			archSeen[t.Arch] = true
			archOrder = append(archOrder, t.Arch)
		}
	}
	if len(archOrder) == 0 {
		archOrder = []string{runtime.GOARCH}
	}

	validOptAny := map[string]bool{}
	validCPUAny := map[string]bool{}
	optByArch := map[string]map[string]bool{}
	cpuByArch := map[string]map[string]bool{}
	for _, arch := range archOrder {
		optByArch[arch] = map[string]bool{}
		for _, s := range settings.OptimizationsForArch(arch) {
			optByArch[arch][s.Name()] = true
			validOptAny[s.Name()] = true
		}
		cpuByArch[arch] = map[string]bool{}
		for _, s := range settings.CPUFeaturesForArch(arch) {
			cpuByArch[arch][s.Name()] = true
			validCPUAny[s.Name()] = true
		}
	}
	for name := range options.Optimizations {
		if !validOptAny[name] {
			fatal("compile: optimization %q is unavailable on targets (%s)", name, strings.Join(archOrder, ", "))
		}
	}
	for name := range options.CPUFeatures {
		if !validCPUAny[name] {
			fatal("compile: CPU feature family %q is unavailable on targets (%s)", name, strings.Join(archOrder, ", "))
		}
	}

	targetBuildTags = make(map[string][]string, len(archOrder))
	targetOpts = make(map[string]map[string]bool, len(archOrder))
	targetCPUs = make(map[string]map[string]bool, len(archOrder))

	for i, arch := range archOrder {
		archOptOverrides := map[string]bool{}
		for name, on := range options.Optimizations {
			if optByArch[arch][name] {
				archOptOverrides[name] = on
			}
		}
		archCPUOverrides := map[string]bool{}
		for name, on := range options.CPUFeatures {
			if cpuByArch[arch][name] {
				archCPUOverrides[name] = on
			}
		}
		sel, err := settings.ResolveCompilation(settings.CompilationRequest{
			Arch: arch, Core: options.Core, Parallel: options.Parallel,
			DeferredBoundsChecking: options.DeferredBoundsChecking, Optimizations: archOptOverrides,
			CPUBaseline: options.CPUBaseline, CPUFeatures: archCPUOverrides,
		})
		if err != nil {
			fatal("compile: %v", err)
		}
		tags, err := sel.Build.Tags()
		if err != nil {
			fatal("compile: %v", err)
		}
		if i == 0 {
			firstSelection = sel
			baseTags = append([]string(nil), tags...)
		}
		targetBuildTags[arch] = append(tags, sel.CPUBuildTags(arch)...)
		targetOpts[arch] = sel.Optimizations
		targetCPUs[arch] = sel.CPUFeatures
	}

	features := firstSelection.CoreFeatures()
	builtFeatures, err := firstSelection.Build.FeaturesMask()
	if err != nil {
		fatal("compile: %v", err)
	}
	if missing := features &^ builtFeatures; firstSelection.Core != 0 && missing != 0 {
		fatal("compile: core %d requires features excluded by the build profile: %s", firstSelection.Core, missing)
	}
	return firstSelection, baseTags, targetBuildTags, targetOpts, targetCPUs
}

func compileMultiOrCross(options compilecmd.Options, targetSel managerstandalone.TargetSelection, source []byte) {
	targets := targetSel.Targets
	firstSelection, baseTags, targetBuildTags, targetOpts, targetCPUs := resolveMultiArchCompilation(options, targets)
	features := firstSelection.CoreFeatures()
	builtFeatures, err := firstSelection.Build.FeaturesMask()
	if err != nil {
		fatal("compile: %v", err)
	}

	isMulti := len(targets) > 1
	output := options.Output
	if isMulti {
		if output == "" {
			output = "."
		}
	} else if output == "" {
		output = managerstandalone.DefaultOutput(options.Input, targets[0])
	}

	if automation.DryRun() {
		var core any = firstSelection.Core
		if firstSelection.Core == 0 {
			core = "auto"
		}
		if isMulti {
			targetStrings := make([]string, len(targets))
			plannedOutputs := make([]string, len(targets))
			for i, t := range targets {
				targetStrings[i] = t.String()
				plannedOutputs[i] = managerstandalone.DefaultMultiTargetOutput(output, options.Input, t)
			}
			plan := map[string]any{
				"input": options.Input, "outputDir": output, "outputs": plannedOutputs, "targets": targetStrings,
				"core": core, "functionWorkers": firstSelection.FunctionWorkers,
				"deferredBoundsChecking": firstSelection.DeferredBoundsChecking,
			}
			if len(baseTags) != 0 {
				plan["buildTags"] = baseTags
			}
			if options.TinyGo {
				plan["toolchain"] = "tinygo"
			}
			if options.Invoke != "" {
				plan["invoke"] = options.Invoke
			}
			if firstSelection.CPUBaseline {
				plan["cpuBaseline"] = true
			}
			automation.PrintPlan("build standalone executables", plan)
			return
		}
		t := targets[0]
		plan := map[string]any{
			"input": options.Input, "output": output, "target": t.String(), "core": core,
			"functionWorkers": firstSelection.FunctionWorkers, "deferredBoundsChecking": firstSelection.DeferredBoundsChecking,
		}
		if tags := targetBuildTags[t.Arch]; len(tags) != 0 {
			plan["buildTags"] = tags
		}
		if options.TinyGo {
			plan["toolchain"] = "tinygo"
		}
		if options.Invoke != "" {
			plan["invoke"] = options.Invoke
		}
		if opts := targetOpts[t.Arch]; len(opts) != 0 {
			plan["optimizations"] = opts
		}
		if firstSelection.CPUBaseline {
			plan["cpuBaseline"] = true
		}
		if cpus := targetCPUs[t.Arch]; len(cpus) != 0 {
			plan["cpuFeatures"] = cpus
		}
		automation.PrintPlan("build standalone executable", plan)
		return
	}

	progress := managerprogress.NewProgress(os.Stderr)
	if options.Verbose {
		progress.DisableAnimation()
	}
	progress.Title("Compiling " + filepath.Base(options.Input))
	if isMulti {
		progress.Begin(fmt.Sprintf("Building %d targets", len(targets)))
	} else {
		progress.Begin("Building " + targets[0].String())
	}
	req := managerstandalone.Request{
		Input: options.Input, Source: source, Output: output, Targets: targets, Invoke: options.Invoke, Core: firstSelection.Core, Verbose: options.Verbose,
		DeferredBoundsChecking: firstSelection.DeferredBoundsChecking, FunctionWorkers: firstSelection.FunctionWorkers,
		CPUBaseline: firstSelection.CPUBaseline,
		Features:    features & builtFeatures, FeaturesSet: true,
		BuildTags: baseTags, TargetBuildTags: targetBuildTags,
		TargetOptimizations: targetOpts, TargetCPUFeatures: targetCPUs,
		TinyGo: options.TinyGo,
	}
	if !isMulti {
		req.Target = targets[0]
	}
	result, err := managerstandalone.Build(req)
	if err != nil {
		progress.Fail("Standalone build failed")
		fatal("compile: %v", err)
	}
	if isMulti {
		progress.Finish(fmt.Sprintf("Built %d standalone executables", len(result.Outputs)))
		fmt.Println()
		for _, out := range result.Outputs {
			fmt.Println(displayPath(out))
		}
		return
	}
	progress.Finish("Built standalone executable")
	fmt.Printf("\n%s\n", displayPath(result.Output))
}

func compileAPE(options compilecmd.Options, targetSel managerstandalone.TargetSelection, source []byte) {
	apeTargets := targetSel.Targets
	apeBIOS := targetSel.BIOS
	output := options.Output
	if output == "" {
		output = managerstandalone.DefaultAPEOutput(options.Input)
	}

	firstSelection, baseTags, targetBuildTags, targetOpts, targetCPUs := resolveMultiArchCompilation(options, apeTargets)
	features := firstSelection.CoreFeatures()
	builtFeatures, err := firstSelection.Build.FeaturesMask()
	if err != nil {
		fatal("compile: %v", err)
	}

	if automation.DryRun() {
		var core any = firstSelection.Core
		if firstSelection.Core == 0 {
			core = "auto"
		}
		targetStrings := make([]string, len(apeTargets))
		for i, t := range apeTargets {
			targetStrings[i] = t.String()
		}
		compression := options.Compression
		if compression == "" {
			compression = "cape"
		}
		plan := map[string]any{
			"input": options.Input, "output": output, "format": "ape", "targets": targetStrings,
			"compression": compression, "core": core,
			"functionWorkers": firstSelection.FunctionWorkers, "deferredBoundsChecking": firstSelection.DeferredBoundsChecking,
		}
		if len(baseTags) != 0 {
			plan["buildTags"] = baseTags
		}
		if apeBIOS {
			plan["bios"] = true
		}
		if options.TinyGo {
			plan["toolchain"] = "tinygo"
		}
		if options.Invoke != "" {
			plan["invoke"] = options.Invoke
		}
		if firstSelection.CPUBaseline {
			plan["cpuBaseline"] = true
		}
		automation.PrintPlan("build APE standalone executable", plan)
		return
	}

	if err := ensureGoApeInstalled(options.Verbose); err != nil {
		fatal("compile: %v", err)
	}

	progress := managerprogress.NewProgress(os.Stderr)
	if options.Verbose {
		progress.DisableAnimation()
	}
	progress.Title("Compiling " + filepath.Base(options.Input))
	progress.Begin(fmt.Sprintf("Building APE (%d targets)", len(apeTargets)))
	result, err := managerstandalone.Build(managerstandalone.Request{
		Input: options.Input, Source: source, Output: output, Invoke: options.Invoke, Core: firstSelection.Core, Verbose: options.Verbose,
		DeferredBoundsChecking: firstSelection.DeferredBoundsChecking, FunctionWorkers: firstSelection.FunctionWorkers,
		CPUBaseline: firstSelection.CPUBaseline,
		Features:    features & builtFeatures, FeaturesSet: true,
		BuildTags: baseTags, TargetBuildTags: targetBuildTags,
		TargetOptimizations: targetOpts, TargetCPUFeatures: targetCPUs,
		APE: true, Targets: apeTargets, APETargets: apeTargets, APEBIOS: apeBIOS, APECompression: options.Compression, TinyGo: options.TinyGo,
	})
	if err != nil {
		progress.Fail("APE standalone build failed")
		fatal("compile: %v", err)
	}
	progress.Finish("Built APE standalone executable")
	fmt.Printf("\n%s\n", displayPath(result.Output))
}

var (
	findGoApeTool      = managerstandalone.FindGoApe
	installGoApeTool   = managerstandalone.InstallGoApe
	goApeStdinIsTTY    = tui.StdinIsTTY
	promptInstallGoApe = func() bool {
		p := goApeInstallPicker()
		submitted, cancelled := tui.Run(p)
		return submitted && !cancelled && p.Selected() == "yes"
	}
)

func goApeInstallPicker() *tui.Picker {
	return tui.NewPicker("go-ape is required for APE builds. Install it now?", []tui.Item{
		{Label: "Yes", Value: "yes", Description: "go install " + managerstandalone.GoApeInstallPackage},
		{Label: "No", Value: "no"},
	})
}

func ensureGoApeInstalled(verbose bool) error {
	if _, ok := findGoApeTool(); ok {
		return nil
	}
	if automation.NoInput() || automation.JSON() || !goApeStdinIsTTY() {
		return fmt.Errorf("go-ape is not installed; install it with: go install %s", managerstandalone.GoApeInstallPackage)
	}
	if !promptInstallGoApe() {
		return fmt.Errorf("go-ape is required for APE builds; install it anytime with: go install %s", managerstandalone.GoApeInstallPackage)
	}
	progress := managerprogress.NewProgress(os.Stderr)
	if verbose {
		progress.DisableAnimation()
	}
	progress.Title("Installing go-ape")
	progress.Begin("Running go install " + managerstandalone.GoApeInstallPackage)
	if _, err := installGoApeTool(verbose); err != nil {
		progress.Fail("Failed to install go-ape")
		return err
	}
	progress.Finish("Installed go-ape")
	return nil
}

func (e commandEnvironment) Status() {
	report, err := managerstatus.Inspect(e.dirs(), versionString(), executablePath())
	if err != nil {
		fatal("status: %v", err)
	}
	managerstatus.Print(os.Stdout, report)
}

func (commandEnvironment) Completions(options configcompletions.Options) {
	if automation.DryRun() {
		automation.PrintPlan("configure shell completions", map[string]any{"shell": options.Shell, "install": options.Install, "output": options.Output, "rc": options.RC})
		return
	}
	if options.Install || options.Output != "" {
		path, err := managerconfig.InstallCompletion(options.Shell, options.Output, options.RC)
		if err != nil {
			fatal("config completions: %v", err)
		}
		fmt.Printf("%s\n", displayPath(path))
		return
	}
	script, err := managerconfig.Completion(options.Shell)
	if err != nil {
		fatal("config completions: %v", err)
	}
	fmt.Print(script)
}

func (commandEnvironment) Configure(request configoptions.Request) {
	target, err := settings.Open(request.Global, request.Local)
	if err != nil {
		fatal("config: %v", err)
	}
	config := target.Config()
	scope, path := target.Scope(), displayPath(target.Path())
	switch request.Action {
	case configoptions.BuildTags:
		tags, err := config.Build.Tags()
		if err != nil {
			fatal("config build-tags: %v", err)
		}
		fmt.Println(strings.Join(tags, ","))
	case configoptions.Interactive:
		updated, changed, err := managerconfig.Interactive(config, target.ResetBase(), scope, request.Experimental)
		if err != nil {
			fatal("config: %v", err)
		}
		if changed {
			if err := target.Replace(updated); err != nil {
				fatal("config: %v", err)
			}
			if automation.DryRun() {
				automation.PrintPlan("change Wago configuration", map[string]any{"scope": scope, "path": target.Path(), "settings": updated})
				return
			}
			if err := target.Save(); err != nil {
				fatal("config: %v", err)
			}
			fmt.Printf("%s Saved Wago %s configuration to %s\n", ui.Cyan("✓"), scope, path)
		}
	case configoptions.List:
		if automation.JSON() {
			output := map[string]any{"scope": scope, "path": target.Path(), "settings": config}
			if request.Experimental {
				output["experimental"] = settings.Experimental()
			}
			ui.PrintJSON(output)
			return
		}
		managerconfig.Print(os.Stdout, config, request.Experimental, scope, path, target.Overrides())
	case configoptions.Diff:
		overrides := target.Overrides()
		if automation.JSON() {
			ui.PrintJSON(map[string]any{"scope": scope, "path": target.Path(), "overrides": overrides})
			return
		}
		managerconfig.PrintDiff(os.Stdout, scope, overrides)
	case configoptions.Get:
		value, err := target.Get(request.Key)
		if err != nil {
			ui.FatalHint("wago config list", "config get: %v", err)
		}
		if automation.JSON() {
			ui.PrintJSON(map[string]any{"scope": scope, "key": settings.CanonicalKey(request.Key), "value": value})
			return
		}
		fmt.Println(value)
	case configoptions.Set:
		key := settings.CanonicalKey(request.Key)
		if err := target.Set(key, request.Value, request.Experimental); err != nil {
			ui.FatalHint("wago config list", "config set: %v", err)
		}
		if automation.DryRun() {
			automation.PrintPlan("change Wago default", map[string]any{"scope": scope, "path": target.Path(), "key": key, "value": request.Value})
			return
		}
		if err := target.Save(); err != nil {
			fatal("config set: %v", err)
		}
		value, _ := target.Get(key)
		if automation.JSON() {
			ui.PrintJSON(map[string]any{"scope": scope, "key": key, "value": value, "path": target.Path()})
			return
		}
		fmt.Printf("%s Set %s = %s (%s)\n", ui.Cyan("✓"), key, value, scope)
	case configoptions.Reset:
		if !request.All {
			if err := target.Reset(request.Key, request.Experimental); err != nil {
				ui.FatalHint("wago config list", "config reset: %v", err)
			}
		}
		if automation.DryRun() {
			automation.PrintPlan("reset Wago defaults", map[string]any{"scope": scope, "path": target.Path(), "key": request.Key, "all": request.All})
			return
		}
		if request.All {
			target.ResetAll()
		}
		if err := target.Save(); err != nil {
			fatal("config reset: %v", err)
		}
		if automation.JSON() {
			ui.PrintJSON(map[string]any{"scope": scope, "key": settings.CanonicalKey(request.Key), "all": request.All, "path": target.Path()})
			return
		}
		if request.All {
			if scope == settings.ScopeLocal {
				fmt.Printf("%s Cleared all local Wago overrides\n", ui.Cyan("✓"))
			} else {
				fmt.Printf("%s Restored all global Wago defaults\n", ui.Cyan("✓"))
			}
		} else {
			verb := "Restored"
			if scope == settings.ScopeLocal {
				verb = "Cleared override for"
			}
			fmt.Printf("%s %s %s\n", ui.Cyan("✓"), verb, settings.CanonicalKey(request.Key))
		}
	}
}

func (e commandEnvironment) CacheDir() {
	path := managercache.DownloadDir(e.dirs())
	if automation.JSON() {
		ui.PrintJSON(map[string]string{"path": path})
		return
	}
	fmt.Println(displayPath(path))
}
func cacheSelection(selection cacheoptions.Selection) managercache.Selection {
	return managercache.Selection{Downloads: selection.Downloads, Builds: selection.Builds}
}
func (e commandEnvironment) CacheSize(selection cacheoptions.Selection) {
	bytes, err := managercache.Measure(e.dirs(), cacheSelection(selection))
	if err != nil {
		fatal("cache size: %v", err)
	}
	if automation.JSON() {
		ui.PrintJSON(map[string]any{
			"bytes": bytes, "formatted": managercache.FormatBytes(bytes),
			"downloads": selection.Downloads, "builds": selection.Builds,
		})
		return
	}
	fmt.Println(managercache.FormatBytes(bytes))
}
func (e commandEnvironment) CacheClean(options cacheclean.Options) {
	selection := cacheSelection(options.Selection)
	if !selection.Downloads && !selection.Builds {
		var submitted bool
		var err error
		selection, submitted, err = managercache.ChooseClean(e.dirs())
		if err != nil {
			fatal("cache clean: %v", err)
		}
		if !submitted {
			fmt.Println("Cancelled.")
			return
		}
		if !selection.Downloads && !selection.Builds {
			fmt.Println("No caches selected.")
			return
		}
	}
	if automation.DryRun() {
		automation.PrintPlan("clean cache", map[string]any{"downloads": selection.Downloads, "builds": selection.Builds})
		return
	}
	result, err := managercache.Clean(e.dirs(), selection)
	if err != nil {
		fatal("cache clean: %v", err)
	}
	suffix := "s"
	if result.Removed == 1 {
		suffix = ""
	}
	fmt.Printf("Cleaned %d cache location%s (%s)\n", result.Removed, suffix, managercache.FormatBytes(result.Bytes))
}
func (e commandEnvironment) CachePrune(options cacheprune.Options) {
	if automation.DryRun() {
		automation.PrintPlan("prune cache", map[string]any{"minimumAgeDays": options.Days})
		return
	}
	result, err := managercache.Prune(e.dirs(), time.Duration(options.Days)*24*time.Hour)
	if err != nil {
		fatal("cache prune: %v", err)
	}
	noun := "entries"
	if result.Removed == 1 {
		noun = "entry"
	}
	fmt.Printf("Pruned %d old cache %s (%s)\n", result.Removed, noun, managercache.FormatBytes(result.Bytes))
}

func (e commandEnvironment) Login(options authlogin.Options) {
	if automation.DryRun() {
		method := "interactive"
		switch {
		case options.Link:
			method = "link"
		case options.Code:
			method = "code"
		case options.Token != "":
			method = "token"
		case options.WithToken:
			method = "stdin-token"
		}
		automation.PrintPlan("log in", map[string]any{"registry": "plugins.wago.sh", "method": method})
		return
	}
	registry.LoginContext(e.context(), registry.LoginRequest{
		Link: options.Link, Code: options.Code, WithToken: options.WithToken, Token: options.Token,
	})
}

func (e commandEnvironment) Logout() {
	if automation.DryRun() {
		automation.PrintPlan("log out", map[string]any{"registry": "plugins.wago.sh"})
		return
	}
	registry.LogoutContext(e.context())
}
func (e commandEnvironment) Whoami() { registry.WhoamiContext(e.context()) }

func (e commandEnvironment) Add(options pluginadd.Options) {
	requireUnlocked("add plugins")
	if automation.DryRun() {
		automation.PrintPlan("add plugins", map[string]any{"packages": options.Modules, "scope": scopeName(options.Global, options.Local), "force": options.Force, "authorities": options.Authorities, "allowAll": options.GrantAll, "denyAll": options.DenyAll, "grantScopes": options.Scopes, "acceptContracts": options.AcceptContracts})
		return
	}
	managerplugin.Add(managerplugin.AddRequest{
		Context: e.context(), Modules: options.Modules, Global: options.Global, Local: options.Local,
		Force: options.Force, Verbose: options.Verbose,
		Authorities: options.Authorities, GrantAll: options.GrantAll, DenyAll: options.DenyAll,
		Scopes:          options.Scopes,
		AcceptContracts: options.AcceptContracts,
	})
}

func (e commandEnvironment) Remove(options pluginremove.Options) {
	requireUnlocked("remove a plugin")
	if automation.DryRun() {
		automation.PrintPlan("remove plugin", map[string]any{
			"package": options.Name, "scope": scopeName(options.Global, options.Local),
			"acceptContracts": options.AcceptContracts,
		})
		return
	}
	managerplugin.Remove(managerplugin.MutationRequest{
		Context: e.context(), Name: options.Name, Global: options.Global, Local: options.Local,
		AcceptContracts: options.AcceptContracts,
	})
}

func (e commandEnvironment) Grant(options grant.Options) {
	requireUnlocked("change plugin grants")
	if automation.DryRun() {
		automation.PrintPlan("change plugin grants", map[string]any{"plugin": options.Name, "scope": scopeName(options.Global, options.Local), "authorities": options.Authorities, "all": options.All, "denyAll": options.DenyAll, "grantScopes": options.Scopes})
		return
	}
	managerplugin.Grant(managerplugin.MutationRequest{
		Context: e.context(), Name: options.Name, Global: options.Global, Local: options.Local,
		Authorities: options.Authorities, GrantAll: options.All, DenyAll: options.DenyAll,
		Scopes: options.Scopes,
	})
}

func (e commandEnvironment) ConfigurePlugin(options pluginconfig.Options) {
	requireUnlocked("configure a plugin")
	if automation.DryRun() {
		automation.PrintPlan("configure plugin", map[string]any{"plugin": options.ID, "scope": scopeName(options.Global, options.Local), "config": string(options.JSON)})
		return
	}
	if err := managerplugin.Configure(managerplugin.ConfigRequest{
		Context: e.context(), ID: options.ID, Config: options.JSON, Global: options.Global, Local: options.Local,
	}); err != nil {
		fatal("plugin config: %v", err)
	}
	fmt.Printf("%s configured %s\n", ui.Cyan("✓"), options.ID)
}

func (e commandEnvironment) UpdatePlugins(options pluginupdate.Options) {
	requireUnlocked("update plugins")
	if automation.DryRun() {
		automation.PrintPlan("update plugins", map[string]any{"package": options.Module, "scope": scopeName(options.Global, options.Local), "force": options.Force, "authorities": options.Authorities, "allowAll": options.GrantAll, "denyAll": options.DenyAll, "grantScopes": options.Scopes, "acceptContracts": options.AcceptContracts})
		return
	}
	managerplugin.Update(managerplugin.MutationRequest{
		Context: e.context(), Name: options.Module, Global: options.Global, Local: options.Local,
		Force: options.Force, Verbose: options.Verbose,
		Authorities: options.Authorities, GrantAll: options.GrantAll, DenyAll: options.DenyAll,
		Scopes:          options.Scopes,
		AcceptContracts: options.AcceptContracts,
	})
}

func maintenanceRequest(name string, global, local, verbose bool) managerplugin.MaintenanceRequest {
	return managerplugin.MaintenanceRequest{Name: name, Global: global, Local: local, Verbose: verbose}
}
func (commandEnvironment) OutdatedPlugins(options pluginoutdated.Options) {
	managerplugin.CheckOutdated(maintenanceRequest("", options.Global, options.Local, false))
}
func (commandEnvironment) PluginTree(options pluginTree.Options) {
	managerplugin.ShowTree(maintenanceRequest("", options.Global, options.Local, false))
}
func (commandEnvironment) RebuildPlugins(options pluginrebuild.Options) {
	if automation.DryRun() {
		automation.PrintPlan("rebuild plugin runtime", map[string]any{"scope": scopeName(options.Global, options.Local)})
		return
	}
	managerplugin.RebuildRuntime(maintenanceRequest("", options.Global, options.Local, options.Verbose))
}

func (e commandEnvironment) Publish(options publish.Options) {
	if automation.DryRun() {
		manifest, err := registry.ValidatePublishPlan(e.context(), options.Manifest)
		if err != nil {
			fatal("publish: %v", err)
		}
		automation.PrintPlan("publish plugin", map[string]any{"manifest": manifest})
		return
	}
	registry.PublishContext(e.context(), registry.PublishRequest{
		Manifest: options.Manifest, Notes: options.Notes,
	})
}

func (e commandEnvironment) Catalog(options plugincatalog.Options) {
	if automation.DryRun() {
		manifest, err := registry.ValidateCatalogPlan(e.context(), registry.CatalogRequest{Manifest: options.Manifest, Check: options.Check})
		if err != nil {
			fatal("catalog: %v", err)
		}
		automation.PrintPlan("generate plugin provider catalog", map[string]any{"manifest": manifest, "check": options.Check})
		return
	}
	registry.CatalogContext(e.context(), registry.CatalogRequest{Manifest: options.Manifest, Check: options.Check})
}

func (e commandEnvironment) Unpublish(options unpublish.Options) {
	if automation.DryRun() {
		automation.PrintPlan("unpublish plugin", map[string]any{"target": options.Target})
		return
	}
	registry.UnpublishContext(e.context(), registry.UnpublishRequest{Target: options.Target, Yes: options.Yes})
}

func (e commandEnvironment) Deprecate(options deprecate.Options) {
	if automation.DryRun() {
		automation.PrintPlan("change plugin deprecation", map[string]any{"target": options.Target, "message": options.Message, "undo": options.Undo})
		return
	}
	registry.DeprecateContext(e.context(), registry.DeprecateRequest{
		Target: options.Target, Message: options.Message, Undo: options.Undo,
	})
}

func (commandEnvironment) SelectScope(global, local, bare bool) error {
	return managerplugin.Select(global, local, bare)
}

func (commandEnvironment) RuntimeBinary() (string, bool, error) {
	return managerplugin.RuntimeBinary()
}

func (commandEnvironment) ScopeLabel() string {
	return managerplugin.ScopeLabel()
}

func (commandEnvironment) dirs() wagopaths.Dirs {
	return wagopaths.DirsFor(versionString())
}

func (e commandEnvironment) toolchain() managerversion.Toolchain {
	return managerversion.Toolchain{Dirs: e.dirs(), Context: e.context()}
}

func (e commandEnvironment) List()    { e.toolchain().List() }
func (e commandEnvironment) Current() { e.toolchain().Current() }
func (e commandEnvironment) Which()   { e.toolchain().Which() }
func (e commandEnvironment) Switch(version, profile, build string) {
	if automation.DryRun() {
		automation.PrintPlan("switch runtime", map[string]any{"version": version, "profile": profile, "build": build, "installIfMissing": true})
		return
	}
	e.toolchain().Switch(version, profile, build)
}
func (e commandEnvironment) InstallRequested(options versioninstall.Options) {
	if automation.DryRun() {
		automation.PrintPlan("install runtime", map[string]any{"versions": options.Versions, "latest": options.Latest, "beta": options.Beta, "canary": options.Canary, "profile": options.Profile, "build": options.Build, "use": options.Use})
		return
	}
	e.toolchain().Install(managerversion.InstallRequest{
		Versions: options.Versions, Latest: options.Latest, Beta: options.Beta, Canary: options.Canary,
		Profile: options.Profile, Build: options.Build,
		Use: options.Use,
	})
}
func (e commandEnvironment) UpdateVersion(args []string, beta, canary, force bool, profile, build, use string) {
	if automation.DryRun() {
		automation.PrintPlan("update runtime", map[string]any{"versions": args, "beta": beta, "canary": canary, "force": force, "profile": profile, "build": build, "use": use})
		return
	}
	e.toolchain().Update(managerversion.UpdateRequest{
		Args: args, Beta: beta, Canary: canary, Force: force, Profile: profile, Build: build, Use: use,
	})
}
func (e commandEnvironment) UninstallVersions(versions []string) {
	if automation.DryRun() {
		automation.PrintPlan("uninstall runtimes", map[string]any{"versions": versions})
		return
	}
	e.toolchain().Uninstall(versions)
}
func (e commandEnvironment) UninstallAllVersions() {
	if automation.DryRun() {
		automation.PrintPlan("uninstall runtimes", map[string]any{"all": true})
		return
	}
	e.toolchain().UninstallAll()
}

func (e commandEnvironment) Update(force bool) {
	if automation.DryRun() {
		automation.PrintPlan("update Wago", map[string]any{"component": "manager", "force": force})
		return
	}
	managerself.UpdateContext(e.context(), versionString(), managerself.ExecutablePath(), force)
}

func (e commandEnvironment) UpdateEverything(options updatecmd.Options) {
	if options.Plugins {
		requireUnlocked("update plugins")
	}
	if automation.DryRun() {
		automation.PrintPlan("update Wago", map[string]any{"manager": options.Manager, "runtime": options.Runtime, "plugins": options.Plugins, "channel": options.Channel, "profile": options.Profile, "build": options.Build, "scope": scopeName(options.Global, options.Local), "force": options.Force, "use": options.Use})
		return
	}
	activeRuntime := managerversion.ActiveVersion(e.dirs())
	if options.Manager {
		managerChannel := options.Channel
		if managerChannel == "" && (activeRuntime == "canary" || activeRuntime == "beta") {
			managerChannel = activeRuntime
		}
		managerself.UpdateChannelContext(e.context(), versionString(), managerChannel, managerself.ExecutablePath(), options.Force)
	}
	if options.Runtime {
		channel := options.Channel
		if channel == "" {
			channel = activeRuntime
		}
		if channel == "canary" || channel == "beta" {
			e.toolchain().Update(managerversion.UpdateRequest{Args: []string{channel}, Profile: options.Profile, Build: options.Build, Use: options.Use, Force: options.Force})
		} else {
			fmt.Fprintln(os.Stdout, dim("runtime is pinned; skipping channel update"))
		}
	}
	if options.Plugins {
		global, local, source, err := resolvePluginUpdateScope(options.Global, options.Local, ".", e.dirs().Data)
		if err != nil {
			fatal("update: %v", err)
		}
		dependencies, err := project.Dependencies(source)
		if err != nil {
			fatal("update: %v", err)
		}
		if len(dependencies) == 0 {
			fmt.Fprintln(os.Stdout, dim("no plugins enabled; skipping plugin update"))
		} else {
			managerplugin.Update(managerplugin.MutationRequest{Context: e.context(), Global: global, Local: local, Verbose: options.Verbose, Force: options.Force})
		}
	}
}

func (commandEnvironment) RequestedMode(value string, yes bool) (string, bool) {
	mode, ok := managerself.RequestedMode(value, yes)
	return string(mode), ok
}

func (commandEnvironment) Cancelled() {
	fmt.Fprintln(os.Stdout, "Cancelled.")
}

func (commandEnvironment) UninstallSelf(mode string, yes bool) {
	if automation.DryRun() {
		automation.PrintPlan("uninstall Wago", map[string]any{"mode": mode, "confirmed": yes})
		return
	}
	managerself.Uninstall(
		wagopaths.DirsFor(versionString()),
		managerself.ExecutablePath(),
		managerself.Mode(mode),
		yes,
		os.Stdin,
		os.Stdout,
	)
}

func resolvePluginUpdateScope(global, local bool, localDir, globalDir string) (useGlobal, useLocal bool, source string, err error) {
	if global && local {
		return false, false, "", fmt.Errorf("choose either --global or --local, not both")
	}
	if global {
		return true, false, globalDir, nil
	}
	_, statErr := os.Stat(project.Path(localDir))
	if statErr != nil && !os.IsNotExist(statErr) {
		return false, false, "", statErr
	}
	if local {
		if os.IsNotExist(statErr) {
			return false, false, "", fmt.Errorf("no local manifest at %s; run 'wago init' or omit --local to use global plugins", project.DisplayPath(localDir))
		}
		return false, true, localDir, nil
	}
	if os.IsNotExist(statErr) {
		return true, false, globalDir, nil
	}
	return false, false, localDir, nil
}

func scopeName(global, local bool) string {
	if global {
		return "global"
	}
	if local {
		return "local"
	}
	return "auto"
}

func requireUnlocked(action string) {
	if automation.Locked() && !automation.DryRun() {
		ui.Fatal("--locked prevents %s because it changes wago.json or wago-lock.json", action)
	}
}
