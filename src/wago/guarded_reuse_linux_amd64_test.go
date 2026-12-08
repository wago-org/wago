//go:build linux && amd64 && (wago_guardpage || (!tinygo && !wago_target_tinygo && !wago_no_guardpage))

package wago

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestGuardedReuseResizesAndClearsMemory(t *testing.T) {
	module := func(pages byte) []byte {
		return wasmtest.Module(
			wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}))),
			wasmtest.Section(3, wasmtest.Vec([]byte{0}, []byte{0})),
			wasmtest.Section(5, wasmtest.Vec([]byte{1, pages, 2})),
			wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("load", 0, 0), wasmtest.ExportEntry("grow", 0, 1))),
			wasmtest.Section(10, wasmtest.Vec(wasmtest.Code([]byte{0x20, 0, 0x2d, 0, 0, 0x0b}), wasmtest.Code([]byte{0x20, 0, 0x40, 0, 0x0b}))),
		)
	}
	var base uintptr
	grown := false
	for _, pages := range []byte{2, 1, 1, 2, 0, 1, 1} {
		c, err := Compile(NewRuntimeConfig().WithBoundsChecks(BoundsChecksSignalsBased), module(pages))
		if err != nil {
			t.Fatal(err)
		}
		in, err := Instantiate(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := in.ensureMaterialized(); err != nil {
			t.Fatal(err)
		}
		if base != 0 && in.jm.LinMemBase() != base {
			t.Fatal("guard reservation was not reused")
		}
		base = in.jm.LinMemBase()
		if pages > 0 {
			got, err := in.Invoke("load", I32(0))
			if err != nil || AsI32(got[0]) != 0 {
				t.Fatalf("pages=%d initial byte=%v err=%v, want zero", pages, got, err)
			}
			in.Memory().UnsafeBytes()[0] = 0xab
		}
		if pages == 2 {
			got, err := in.Invoke("load", I32(65536))
			if err != nil || AsI32(got[0]) != 0 {
				t.Fatalf("reused second page=%v err=%v, want zero", got, err)
			}
		}
		if _, err := in.Invoke("load", I32(int32(pages)*65536)); err == nil {
			t.Fatalf("pages=%d out-of-bounds load succeeded", pages)
		}
		if pages == 1 && !grown {
			if _, err := in.Invoke("grow", I32(1)); err != nil {
				t.Fatal(err)
			}
			in.Memory().UnsafeBytes()[65536] = 0xcd
			grown = true
		}
		if err := in.Close(); err != nil {
			t.Fatal(err)
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
