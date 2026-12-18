package compile

import (
	"reflect"
	"strings"
	"testing"

	"github.com/wago-org/wago/cli/internal/command"
	"github.com/wago-org/wago/cli/internal/settings"
)

type testEnvironment struct{ options Options }

func (environment *testEnvironment) Compile(options Options) { environment.options = options }

func TestCommandPassesStandaloneOptions(t *testing.T) {
	environment := &testEnvironment{}
	Command(environment).Run(command.NewContext(
		[]string{"app.wasm"},
		map[string]string{"output": "app", "target": "linux/arm64", "invoke": "main"},
		map[string]bool{"local": true, "verbose": true, "tinygo": true},
	))
	want := Options{Input: "app.wasm", Output: "app", Target: "linux/arm64", Invoke: "main", Optimizations: map[string]bool{}, Local: true, Verbose: true, TinyGo: true}
	if !reflect.DeepEqual(environment.options, want) {
		t.Fatalf("compile options = %#v, want %#v", environment.options, want)
	}
}

func TestCommandCarriesRuntimeKnobOverrides(t *testing.T) {
	environment := &testEnvironment{}
	Command(environment).Run(command.NewContext(
		[]string{"app.wasm"}, nil,
		map[string]bool{"deferred-bounds-checking": true, "no-inline": true},
	))
	if environment.options.DeferredBoundsChecking == nil || !*environment.options.DeferredBoundsChecking {
		t.Fatalf("deferred bounds override = %v", environment.options.DeferredBoundsChecking)
	}
	if enabled, ok := environment.options.Optimizations["inline"]; !ok || enabled {
		t.Fatalf("inline override = %v, %v", enabled, ok)
	}
}

func TestCommandCarriesCPUFeatureOverrides(t *testing.T) {
	environment := &testEnvironment{}
	Command(environment).Run(command.NewContext(
		[]string{"app.wasm"}, nil,
		map[string]bool{"cpu-baseline": true, "cpu-avx2": true, "no-cpu-lse": true},
	))
	if !environment.options.CPUBaseline {
		t.Fatal("expected CPUBaseline=true")
	}
	if !environment.options.CPUFeatures["avx2"] {
		t.Fatalf("expected avx2=true, got %#v", environment.options.CPUFeatures)
	}
	if enabled, ok := environment.options.CPUFeatures["lse"]; !ok || enabled {
		t.Fatalf("expected lse=false, got %#v", environment.options.CPUFeatures)
	}
}

func TestCommandExposesEveryTargetOptimizationKnob(t *testing.T) {
	command := Command(&testEnvironment{})
	have := map[string]bool{}
	for _, flag := range command.Knobs {
		have[flag.Name] = true
	}
	for _, knob := range settings.OptimizationCatalog() {
		name := strings.TrimPrefix(knob.Key, "optimizations.")
		if !have[name] || !have["no-"+name] {
			t.Errorf("compile knobs omit --%s pair", name)
		}
	}
}

func TestCommandAcceptsGlobalShortAndLongFlags(t *testing.T) {
	for _, flag := range []string{"-g", "--global"} {
		environment := &testEnvironment{}
		Command(environment).Dispatch("wago compile", []string{flag, "app.wasm"})
		if !environment.options.Global {
			t.Fatalf("compile %s did not select global plugins", flag)
		}
	}
}

func TestCommandAcceptsCoreFeatureSet(t *testing.T) {
	environment := &testEnvironment{}
	Command(environment).Dispatch("wago compile", []string{"--core", "3", "app.wasm"})
	if environment.options.Core != "3" {
		t.Fatalf("compile core = %q, want 3", environment.options.Core)
	}
}

func TestCommandAcceptsRunParallelForms(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
	}{
		{args: []string{"-p", "app.wasm"}, want: "auto"},
		{args: []string{"-p8", "app.wasm"}, want: "8"},
		{args: []string{"-p", "8", "app.wasm"}, want: "8"},
		{args: []string{"--parallel", "app.wasm"}, want: "auto"},
		{args: []string{"--parallel=8", "app.wasm"}, want: "8"},
	} {
		environment := &testEnvironment{}
		Command(environment).Dispatch("wago compile", test.args)
		if environment.options.Parallel != test.want {
			t.Errorf("compile %v parallel = %q, want %q", test.args, environment.options.Parallel, test.want)
		}
	}
}

func TestCommandAcceptsAPEFlags(t *testing.T) {
	environment := &testEnvironment{}
	Command(environment).Dispatch("wago compile", []string{
		"--ape", "--target", "linux/amd64,darwin/arm64,windows/amd64",
		"--compress", "none", "-o", "app.com", "app.wasm",
	})
	if !environment.options.APE {
		t.Fatal("expected APE=true")
	}
	if environment.options.Target != "linux/amd64,darwin/arm64,windows/amd64" {
		t.Fatalf("Target = %q", environment.options.Target)
	}
	if environment.options.Compression != "none" {
		t.Fatalf("Compression = %q", environment.options.Compression)
	}
	if environment.options.Output != "app.com" {
		t.Fatalf("Output = %q", environment.options.Output)
	}
}

func TestCommandAcceptsTargetAPEAndUnifiedOSArch(t *testing.T) {
	environment := &testEnvironment{}
	Command(environment).Dispatch("wago compile", []string{"--target", "ape", "--os", "win,linux,mac,bios", "--arch", "x64,aarch64", "app.wasm"})
	if environment.options.Target != "ape" {
		t.Fatalf("Target = %q, want ape", environment.options.Target)
	}
	if environment.options.OS != "win,linux,mac,bios" {
		t.Fatalf("OS = %q", environment.options.OS)
	}
	if environment.options.Arch != "x64,aarch64" {
		t.Fatalf("Arch = %q", environment.options.Arch)
	}
}

func TestCommandAcceptsMultiPlatformFolderOutput(t *testing.T) {
	environment := &testEnvironment{}
	Command(environment).Dispatch("wago compile", []string{
		"--os", "windows,darwin,linux", "--arch", "amd64,arm64,riscv64", "-o", "./dist", "app.wasm",
	})
	if environment.options.APE {
		t.Fatal("expected APE=false")
	}
	if environment.options.OS != "windows,darwin,linux" {
		t.Fatalf("OS = %q", environment.options.OS)
	}
	if environment.options.Arch != "amd64,arm64,riscv64" {
		t.Fatalf("Arch = %q", environment.options.Arch)
	}
	if environment.options.Output != "./dist" {
		t.Fatalf("Output = %q", environment.options.Output)
	}
}

func TestCommandHelpOmitsLongFooter(t *testing.T) {
	cmd := Command(&testEnvironment{})
	if cmd.Long != "" {
		t.Fatalf("expected empty Long footer on compile command, got %q", cmd.Long)
	}
}
