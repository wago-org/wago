//go:build arm64

package arm64

import (
	"encoding/binary"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestFixedSharedStoreForwardBoundaries(t *testing.T) {
	requireCompilerDiagnostics(t)
	if profileEnabled {
		t.Skip("profiling retains individual memory accesses")
	}
	for _, barrier := range []string{"none", "local-write", "fence", "growable", "different-address", "different-offset", "load8", "atomic-load"} {
		t.Run(barrier, func(t *testing.T) {
			body := []byte{0, 0x20, 0, 0x20, 1, 0x41, 5, 0x6a, 0x36, 2, 0}
			if barrier == "local-write" {
				body = append(body, 0x41, 16, 0x21, 0)
			}
			if barrier == "fence" {
				body = append(body, 0xfe, 3, 0)
			}
			address := byte(0)
			if barrier == "different-address" {
				address = 1
			}
			body = append(body, 0x20, address)
			switch barrier {
			case "different-offset":
				body = append(body, 0x28, 2, 4)
			case "load8":
				body = append(body, 0x2d, 0, 0)
			case "atomic-load":
				body = append(body, 0xfe, 0x10, 2, 0)
			default:
				body = append(body, 0x28, 2, 0)
			}
			body = append(body, 0x0b)
			m := modMem(t, 1, []wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}, body)
			m.Memories[0].Shared = true
			m.Memories[0].Limits.HasMax = true
			m.Memories[0].Limits.Max = 1
			if barrier == "growable" {
				m.Memories[0].Limits.Max = 2
			}
			for _, on := range []bool{false, true} {
				var stats ModuleStats
				cm, err := CompileModuleWith(m, CompileOptions{Stats: &stats, Optimizations: map[string]bool{"store-forward": on}})
				if err != nil {
					t.Fatal(err)
				}
				if barrier == "none" {
					loads, stores := 0, 0
					const regs = uint32(31<<16 | 31<<5 | 31)
					for i := 0; i+4 <= len(cm.Code); i += 4 {
						word := binary.LittleEndian.Uint32(cm.Code[i:]) &^ regs
						if word == 0xb8606800 {
							loads++
						}
						if word == 0xb8206800 {
							stores++
						}
					}
					wantLoads := 1
					if on {
						wantLoads = 0
					}
					if stores != 1 || loads != wantLoads {
						t.Fatalf("on=%t actual stores=%d loads=%d want1,%d", on, stores, loads, wantLoads)
					}
				}
				cm.CodeImage.Close()
				want := 0
				if on && barrier == "none" {
					want = 1
				}
				if got := stats.Funcs[0].Peephole["fixed-shared-store-load-fwd"]; got != want {
					t.Fatalf("on=%t hits=%d want=%d", on, got, want)
				}
			}
		})
	}
}

func TestPrivateIndexedStoreForwardRequiresSameMemory(t *testing.T) {
	requireCompilerDiagnostics(t)
	for _, test := range []struct {
		memory byte
		shared bool
		want   int
	}{{0, false, 0}, {1, false, 1}, {1, true, 0}} {
		body := []byte{0,
			0x20, 0, 0x41, 12, 0x6a, 0x20, 1, 0x36, 0x42, 1, 8,
			0x20, 0, 0x41, 12, 0x6a, 0x28, 0x42, test.memory, 8,
			0x0b}
		data := wasmtest.Module(
			wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}))),
			wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
			wasmtest.Section(5, wasmtest.Vec([]byte{0, 1}, []byte{0, 1})),
			wasmtest.Section(10, wasmtest.Vec(append(wasmtest.ULEB(uint32(len(body))), body...))),
		)
		mod, err := wasm.DecodeModule(data)
		if err != nil {
			t.Fatal(err)
		}
		if test.shared {
			mod.Memories[0].Shared = true
			mod.Memories[0].Limits.HasMax = true
			mod.Memories[0].Limits.Max = 1
		}
		var stats ModuleStats
		compiled, err := CompileModuleWith(mod, CompileOptions{Stats: &stats, Optimizations: map[string]bool{"store-forward": true}})
		if err != nil {
			t.Fatal(err)
		}
		compiled.CodeImage.Close()
		if got := stats.Funcs[0].Peephole["indexed-store-load-fwd"]; got != test.want {
			t.Fatalf("memory %d, shared primary=%t: indexed store forwarding count = %d, want %d", test.memory, test.shared, got, test.want)
		}
	}
}

func TestPrivateMemory64StoreForward(t *testing.T) {
	requireCompilerDiagnostics(t)
	for _, extension := range []byte{0xad, 0xac} {
		body := []byte{0,
			0x20, 0, 0xad, 0x20, 1, 0x36, 2, 0,
			0x20, 0, extension, 0x28, 2, 0,
			0x0b}
		wasmBytes := wasmtest.Module(
			wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}))),
			wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
			wasmtest.Section(5, wasmtest.Vec([]byte{4, 1})),
			wasmtest.Section(10, wasmtest.Vec(append(wasmtest.ULEB(uint32(len(body))), body...))),
		)
		mod, err := wasm.DecodeModule(wasmBytes)
		if err != nil {
			t.Fatal(err)
		}
		var stats ModuleStats
		opts := CompileOptions{Stats: &stats, Optimizations: map[string]bool{"store-forward": true}}
		got, err := runArm64WrapperWithOptions(t, mod, opts, 32, 0xdeadbeef)
		if err != nil || got != 0xdeadbeef {
			t.Fatalf("extend %#x: got %#x, %v, want %#x", extension, got, err, uint64(0xdeadbeef))
		}
		wantHits := 0
		if extension == 0xad {
			wantHits = 1
		}
		if hits := stats.Funcs[0].Peephole["memory64-store-load-fwd"]; hits != wantHits {
			t.Fatalf("extend %#x: forwarding count = %d, want %d", extension, hits, wantHits)
		}
		if _, err := runArm64WrapperWithOptions(t, mod, opts, 65534, 0xdeadbeef); err == nil {
			t.Fatal("out-of-bounds store did not trap")
		}
	}
}
