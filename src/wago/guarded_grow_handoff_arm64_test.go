//go:build arm64 && !wago_standalone

package wago

import (
	"os"
	"reflect"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/arm64"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestGuardedGrowHandoffMatchesScanner(t *testing.T) {
	for _, name := range []string{"semantic/pcre2/pcre2.wasm", "applications/sqlite3/sqlite3.wasm", "applications/esbuild/esbuild.wasm"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile("../../corpus/workloads/" + name)
			if err != nil {
				t.Fatal(err)
			}
			m, err := wasm.DecodeModuleForValidationWithFeatures(data, wasm.ValidationFeatures{})
			if err != nil {
				t.Fatal(err)
			}
			var analysis wasm.ValidatedModuleAnalysis
			if err := wasm.ValidateModuleWithAnalysis(m, wasm.ValidationFeatures{}, 1, wasm.ValidationLimits{}, &analysis); err != nil {
				t.Fatal(err)
			}
			summary := shared.NewGrowCallSummary(m)
			cm, err := arm64.CompileModuleWith(m, arm64.CompileOptions{Workers: 1, DeferCodeMapping: true, GrowCalls: summary})
			if err != nil {
				t.Fatal(err)
			}
			if cm.CodeImage != nil {
				defer cm.CodeImage.Close()
			}
			got, ok := summary.GrowingFunctions(m, &analysis)
			want := guardedMemoryGrowFunctions(m, &analysis, 0)
			if !ok || !reflect.DeepEqual(got, want) {
				t.Fatalf("grow handoff differs from scanner; available=%t", ok)
			}
		})
	}
}
