package config

import (
	"bytes"
	"strings"
	"testing"

	"github.com/wago-org/wago/cli/internal/settings"
)

func TestRootItemsExposeConfigSections(t *testing.T) {
	items := rootItems(settings.Default(), settings.ScopeGlobal)
	if len(items) != 6 || items[0].Value != "features" || items[1].Value != "cpu" || items[4].Value != "experimental" || items[5].Value != "reset" {
		t.Fatalf("root items = %#v", items)
	}
}

func TestLocalRootClearsOverrides(t *testing.T) {
	items := rootItems(settings.Default(), settings.ScopeLocal)
	if items[5].Label != "Clear local overrides" || !strings.Contains(items[5].Description, "inherit global") {
		t.Fatalf("local reset item = %#v", items[5])
	}
}

func TestCore3FeaturesAreStableAndThreadsRemainExperimental(t *testing.T) {
	stable := map[string]bool{}
	for _, setting := range settings.Features() {
		stable[setting.Key] = true
	}
	if !stable["features.gc"] || !stable["features.exception-handling"] {
		t.Fatalf("stable features = %v, want WasmGC and exception handling", stable)
	}
	for _, setting := range settings.Experimental() {
		if setting.Key == "features.threads" {
			return
		}
	}
	t.Fatal("threads preview is missing")
}

func TestPrintIncludesExperimentalSectionOnRequest(t *testing.T) {
	var output bytes.Buffer
	Print(&output, settings.Default(), true, settings.ScopeLocal, "./wago.json", []settings.Override{{Key: "features.simd", Base: "false", Value: "true"}})
	for _, want := range []string{"Wago configuration", "WebAssembly features", "CPU features", "Compiler optimizations", "Experimental preview", "threads", "override"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("output missing %q:\n%s", want, output.String())
		}
	}
}

func TestPrintDiffNamesInheritanceLayer(t *testing.T) {
	var output bytes.Buffer
	PrintDiff(&output, settings.ScopeLocal, []settings.Override{{Key: "features.simd", Base: "false", Value: "true"}})
	for _, want := range []string{"Wago configuration differences", "features.simd", "global false", "local true"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("diff missing %q:\n%s", want, output.String())
		}
	}
}
