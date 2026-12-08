//go:build amd64 || arm64 || (linux && riscv64 && !tinygo && !wago_target_tinygo && !wago_standalone)

package wago

import (
	"bytes"
	"runtime"
	"testing"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestDeferredCompilerStagingLifecycle(t *testing.T) {
	t.Run("scalar", func(t *testing.T) { testDeferredCompilerStagingLifecycle(t, false) })
	if runtime.GOARCH == "riscv64" {
		t.Run("swar", func(t *testing.T) { testDeferredCompilerStagingLifecycle(t, true) })
	}
}

func testDeferredCompilerStagingLifecycle(t *testing.T, vector bool) {
	t.Helper()
	body := []byte{0x20, 0}
	for i := 0; i < 512; i++ {
		body = append(body, 0x41, 1, 0x6a)
	}
	body = append(body, 0x0b)
	funcs := make([][]byte, 64)
	codes := make([][]byte, 64)
	for i := range funcs {
		funcs[i] = wasmtest.ULEB(0)
		codes[i] = wasmtest.Code(body)
	}
	types := [][]byte{wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32})}
	if vector {
		types = append(types, wasmtest.FuncType([]wasm.ValType{wasm.V128}, nil))
	}
	module := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(types...)),
		wasmtest.Section(3, wasmtest.Vec(funcs...)),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(codes...)),
	)
	for _, activate := range []bool{false, true} {
		c, err := Compile(NewRuntimeConfig().WithBoundsChecks(BoundsChecksExplicit).WithFunctionWorkers(1).WithLazyCompilation(false), bytes.Clone(module))
		if err != nil {
			t.Fatal(err)
		}
		if c.codeCache.mem != nil || c.codeCache.base != 0 || c.codeCache.sealed {
			t.Fatal("compile mapped deferred code before instantiation")
		}
		snapshot := c.executionView()
		if len(c.code) == 0 || unsafe.SliceData(c.code) != unsafe.SliceData(snapshot.code) {
			t.Fatal("published views do not share staging")
		}
		var stagedBase *byte
		if compilerCodeStaging {
			mapping := c.stagingCodeMapping()
			if len(mapping) == 0 {
				t.Fatal("large deferred image did not use non-executable staging")
			}
			stagedBase = unsafe.SliceData(mapping)
			if unsafe.SliceData(c.code) != stagedBase {
				t.Fatal("compiled bytes are outside their staging mapping")
			}
		}
		if activate {
			in, err := Instantiate(c, InstantiateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if err := in.ensureMaterialized(); err != nil {
				t.Fatal(err)
			}
			if c.codeCache.mem == nil || c.codeCache.base == 0 || !c.codeCache.sealed {
				t.Fatal("activation did not map and seal deferred code")
			}
			if stagedBase != nil {
				if c.stagingCodeMapping() != nil {
					t.Fatal("activation retained its staging mapping")
				}
				if reused := unsafe.SliceData(c.codeCache.mem) == stagedBase; reused != (runtime.GOOS == "linux") {
					t.Fatal("activation used the wrong platform staging policy")
				}
			}
			if unsafe.SliceData(c.code) != unsafe.SliceData(c.codeCache.mem) || unsafe.SliceData(snapshot.code) != unsafe.SliceData(c.codeCache.mem) {
				t.Fatal("activation left a published view on heap staging")
			}
			got, err := in.Invoke("run", 7)
			if err != nil || len(got) != 1 || got[0] != 519 {
				t.Fatalf("run=%v/%v", got, err)
			}
			if err = in.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if err = c.Close(); err != nil {
			t.Fatal(err)
		}
		if c.stagingCodeMapping() != nil {
			t.Fatal("Close retained the non-executable staging mapping")
		}
		if c.codeCache.mem != nil || c.code != nil || snapshot.code != nil {
			t.Fatal("Close retained compiler storage")
		}
	}
}
