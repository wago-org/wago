//go:build arm64

package arm64

import (
	"encoding/binary"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestMemoryMinimumBoundsExpressionProof(t *testing.T) {
	requireCompilerDiagnostics(t)
	for _, wide := range []bool{false, true} {
		typ, c, and, shl, add := wasm.I32, byte(0x41), byte(0x71), byte(0x74), byte(0x6a)
		if wide {
			typ, c, and, shl, add = wasm.I64, 0x42, 0x83, 0x86, 0x7c
		}
		body := []byte{0, 0x20, 0, c, 0xff, 0x3f, and, c, 2, shl, c, 1, add, 0x28, 0, 0, 0x0b}
		for _, shared := range []bool{false, true} {
			m := modMem(t, 1, []wasm.ValType{typ}, []wasm.ValType{wasm.I32}, body)
			m.Memories[0].Shared = shared
			m.Memories[0].Limits.Addr64 = wide
			m.Memories[0].Limits.HasMax = true
			m.Memories[0].Limits.Max = 2
			for _, enabled := range []bool{false, true} {
				var stats ModuleStats
				cm, err := CompileModuleWith(m, CompileOptions{Stats: &stats, Optimizations: map[string]bool{"memory-min-bounds": enabled, "bounds-facts": false}})
				if err != nil {
					t.Fatal(err)
				}
				cm.CodeImage.Close()
				want := 0
				if enabled {
					want = 1
				}
				if got := stats.Funcs[0].Peephole["memory-min-bounds"]; got != want {
					t.Fatalf("wide=%t shared=%t enabled=%t: proofs=%d want=%d", wide, shared, enabled, got, want)
				}
			}
			m.Memories[0].Limits.Min = 0
			var stats ModuleStats
			cm, err := CompileModuleWith(m, CompileOptions{Stats: &stats})
			if err != nil {
				t.Fatal(err)
			}
			cm.CodeImage.Close()
			if stats.Funcs[0].Peephole["memory-min-bounds"] != 0 {
				t.Fatal("zero-minimum access received proof")
			}
		}
	}
}

func TestAtomicWidthExtensionAndAlignmentProof(t *testing.T) {
	requireCompilerDiagnostics(t)
	for _, wide := range []bool{false, true} {
		for _, parameters := range []struct {
			shift, offset byte
			alignment     int
		}{{2, 0, 1}, {2, 1, 0}, {32, 0, 0}} {
			// (address & 8191) << shift, optionally widened before i32.atomic.load.
			body := []byte{0, 0x20, 0, 0x41, 0xff, 0x3f, 0x71, 0x41, parameters.shift, 0x74}
			if wide {
				body = append(body, 0xad)
			}
			body = append(body, 0xfe, 0x10, 2, parameters.offset, 0x0b)
			m := modMem(t, 1, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
			mt := &m.Memories[0]
			mt.Shared, mt.Limits.HasMax, mt.Limits.Addr64, mt.Limits.Max = true, true, wide, 2
			var stats ModuleStats
			cm, err := CompileModuleWith(m, CompileOptions{Stats: &stats})
			if err != nil {
				t.Fatal(err)
			}
			cm.CodeImage.Close()
			hits := stats.Funcs[0].Peephole
			if hits["memory-min-bounds"] != 1 || hits["atomic-static-alignment"] != parameters.alignment {
				t.Fatalf("memory64=%t shift=%d offset=%d: proofs = %v", wide, parameters.shift, parameters.offset, hits)
			}
		}
	}
}

func TestAtomicStoreLoadReusesAddressAndRetainsBothAccesses(t *testing.T) {
	requireCompilerDiagnostics(t)
	for _, tc := range []struct {
		name                   string
		loadLocal, offset      byte
		narrow, enabled, reuse bool
	}{
		{name: "identical", enabled: true, reuse: true},
		{name: "disabled"},
		{name: "different local", loadLocal: 1, enabled: true},
		{name: "different offset", offset: 4, enabled: true},
		{name: "different width", narrow: true, enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loadSub, align := byte(0x10), byte(2)
			loadOpcode := uint32(0x88dffc00) // LDAR Wt, [Xn]
			if tc.narrow {
				loadSub, align = 0x12, 0
				loadOpcode = 0x08dffc00 // LDARB Wt, [Xn]
			}
			body := []byte{
				0, 0x20, 0, 0x41, 1, 0xfe, 0x17, 2, 0,
				0x20, tc.loadLocal, 0xfe, loadSub, align, tc.offset, 0x0b,
			}
			m := modMem(t, 1, []wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}, body)
			m.Memories[0].Shared = true
			m.Memories[0].Limits.HasMax = true
			m.Memories[0].Limits.Max = 2
			var stats ModuleStats
			c, err := CompileModuleWith(m, CompileOptions{
				Stats: &stats, Profile: profileEnabled, SourceMaps: profileEnabled,
				Optimizations: map[string]bool{"atomic-static-bounds": tc.enabled},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer c.CodeImage.Close()
			hit := stats.Funcs[0].Peephole["atomic-store-load-address"]
			if hit > 1 || (hit == 1) != tc.reuse {
				t.Fatalf("address reuse count = %d, want reuse %t", hit, tc.reuse)
			}
			stores, loads := 0, 0
			var storeAddress, loadAddress uint32
			for i := 0; i+4 <= len(c.Code); i += 4 {
				word := binary.LittleEndian.Uint32(c.Code[i:])
				switch word & 0xfffffc00 {
				case 0x889ffc00: // STLR Wt, [Xn]
					stores++
					storeAddress = word >> 5 & 31
				case loadOpcode:
					loads++
					loadAddress = word >> 5 & 31
				}
			}
			if stores != 1 || loads != 1 || tc.reuse && storeAddress != loadAddress {
				t.Fatalf("stores=%d loads=%d address registers=%d/%d", stores, loads, storeAddress, loadAddress)
			}
		})
	}
}

func TestMemoryMinimumBoundsConstantFill(t *testing.T) {
	requireCompilerDiagnostics(t)
	for _, shared := range []bool{false, true} {
		for _, enabled := range []bool{false, true} {
			body := []byte{0, 0x20, 0, 0x41, 0xff, 0x3f, 0x71, 0x41, 2, 0x74, 0x41, 1, 0x6a, 0x41, 7, 0x41, 33, 0xfc, 11, 0, 0x41, 42, 0x0b}
			m := modMem(t, 1, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
			m.Memories[0].Shared = shared
			m.Memories[0].Limits.HasMax = true
			m.Memories[0].Limits.Max = 2
			var stats ModuleStats
			cm, err := CompileModuleWith(m, CompileOptions{Stats: &stats, Optimizations: map[string]bool{"memory-min-bounds": enabled}})
			if err != nil {
				t.Fatal(err)
			}
			cm.CodeImage.Close()
			want := 0
			if enabled {
				want = 1
			}
			if got := stats.Funcs[0].Peephole["memory-min-bounds"]; got != want {
				t.Fatalf("shared=%t enabled=%t: fill proofs=%d want=%d", shared, enabled, got, want)
			}
		}
	}
}

func TestMemoryMinimumBoundsConstantCopy(t *testing.T) {
	requireCompilerDiagnostics(t)
	for _, wide := range []bool{false, true} {
		typ, c, and, shl := wasm.I32, byte(0x41), byte(0x71), byte(0x74)
		if wide {
			typ, c, and, shl = wasm.I64, 0x42, 0x83, 0x86
		}
		for _, n := range []byte{0, 4, 33, 63} {
			for _, mins := range [][2]uint64{{1, 1}, {0, 1}, {1, 0}, {0, 0}} {
				for _, enabled := range []bool{false, true} {
					body := []byte{0, 0x20, 0, c, 0xff, 0x3f, and, c, 2, shl, c, 1, 0x6a}
					if wide {
						body[len(body)-1] = 0x7c
					}
					body = append(body, 0x20, 1, c, 0xff, 0x3f, and, c, 2, shl, c, 1)
					if wide {
						body = append(body, 0x7c)
					} else {
						body = append(body, 0x6a)
					}
					body = append(body, c, n, 0xfc, 10, 1, 0, 0x41, 42, 0x0b)
					m := modMem(t, 1, []wasm.ValType{typ, typ}, []wasm.ValType{wasm.I32}, body)
					m.Memories = append(m.Memories, m.Memories[0])
					for i := range m.Memories {
						m.Memories[i].Limits.Min = mins[i]
						m.Memories[i].Limits.HasMax = true
						m.Memories[i].Limits.Max = 2
						m.Memories[i].Limits.Addr64 = wide
					}
					m.Memories[0].Shared = true
					var stats ModuleStats
					cm, err := CompileModuleWith(m, CompileOptions{Stats: &stats, Optimizations: map[string]bool{"memory-min-bounds": enabled}})
					if err != nil {
						t.Fatal(err)
					}
					cm.CodeImage.Close()
					want := int(mins[0] + mins[1])
					if !enabled || n == 0 || wide {
						want = 0
					}
					if got := stats.Funcs[0].Peephole["memory-min-bounds"]; got != want {
						t.Fatalf("wide=%t n=%d minima=%v enabled=%t proofs=%d want=%d", wide, n, mins, enabled, got, want)
					}
				}
			}
		}
	}
}
