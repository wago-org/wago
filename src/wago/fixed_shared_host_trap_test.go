//go:build (linux || darwin || windows) && (amd64 || arm64)

package wago

import (
	"errors"
	"runtime"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func fixedSharedHostLoopModule(trap bool) []byte {
	body := []byte{
		0x03, 0x40,
		0x41, 0, 0x20, 2, 0x36, 2, 0,
		0x20, 1, 0x41, 0, 0x28, 2, 0, 0x10, 0, 0x6a, 0x21, 1,
		0x20, 2, 0x41, 1, 0x6a, 0x22, 2, 0x20, 0, 0x49, 0x0d, 0,
		0x0b, 0x20, 1, 0x0b,
	}
	if trap {
		body = []byte{0x20, 0, 0x10, 0, 0x1a, 0x41, 0x7f, 0x28, 2, 0, 0x0b}
	}
	raw := append([]byte{1, 2, 0x7f}, body...)
	code := append(wasmtest.ULEB(uint32(len(raw))), raw...)
	return wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(2, wasmtest.Vec(importEntry("env", "step", 0, 0))),
		wasmtest.Section(3, wasmtest.Vec([]byte{0}, []byte{0})),
		wasmtest.Section(5, wasmtest.Vec([]byte{3, 1, 1})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 2), wasmtest.ExportEntry("memory", 2, 0))),
		wasmtest.Section(10, wasmtest.Vec(code, wasmtest.Code([]byte{0x20, 0, 0x10, 1, 0x0b}))),
	)
}

func TestFixedSharedHostSegmentsTrapAfterCallback(t *testing.T) {
	if !SupportedFeatures().IsEnabled(CoreFeatureThreads) {
		t.Skip("requires WebAssembly threads")
	}
	cfg := NewRuntimeConfig().WithFeature(CoreFeatureThreads, true).WithBoundsChecks(BoundsChecksExplicit)
	c, err := Compile(cfg, fixedSharedHostLoopModule(true))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	calls := 0
	hostErr := errors.New("callback aborted")
	var in *Instance
	in, err = Instantiate(c, testImports("env.step", func(v int32) int32 {
		calls++
		runtime.GC()
		in.ensurePluginState().nativeContextVersion.Add(1)
		if calls == 1 {
			panic(HostTrap{Err: hostErr})
		}
		if calls == 2 {
			panic(HostExit{Code: 17})
		}
		return v
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if !in.boundedFixedSharedHostPortal() {
		t.Fatal("trap fixture rejected")
	}
	if !c.fixedSharedHostInteger {
		t.Fatal("trap fixture rejected by integer register proof")
	}
	fn, err := in.WasmFunc("run")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fn.Invoke(7); !errors.Is(err, hostErr) {
		t.Fatalf("host trap=%v", err)
	}
	if !codeProfileEnabled && fn.hostPrepared == nil {
		t.Fatal("trap fixture did not reach the prepared host path")
	}
	if _, err := fn.Invoke(7); err == nil {
		t.Fatal("missing host exit")
	} else {
		var exit *ExitError
		if !errors.As(err, &exit) || exit.Code != 17 {
			t.Fatalf("host exit=%v", err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := fn.Invoke(7); err == nil {
			t.Fatal("missing bounds trap")
		}
	}
	if calls != 4 {
		t.Fatalf("calls=%d", calls)
	}
}
