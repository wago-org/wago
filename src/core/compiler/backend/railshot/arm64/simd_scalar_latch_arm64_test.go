//go:build (darwin || linux || windows) && arm64

package arm64

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestScalarLatchUnrollPreservesSaturatingVectorLanes(t *testing.T) {
	body := []byte{
		1, 1, 0x7f, // accumulator local
		0x03, 0x40, // loop
		0x20, 2, // local.get accumulator
		0x20, 0, 0xfd, 15, // i8x16.splat(index)
		0x41, 7, 0xfd, 15, // i8x16.splat(7)
		0xfd, 112, // i8x16.add_sat_u
		0xfd, 22, 9, // i8x16.extract_lane_u 9
		0x6a, 0x21, 2, // add to accumulator
		0x20, 0, 0x41, 1, 0x6a, 0x22, 0, // increment index
		0x20, 1, 0x49, 0x0d, 0, // branch below limit
		0x0b, 0x20, 2, 0x0b, // return accumulator
	}
	params, result := []wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}
	module := modFuncs(t, funcDef{params, result, body}, funcDef{params, result, []byte{0, 0x20, 0, 0x0b}})
	for _, bounds := range [][2]uint32{{0, 0}, {0, 1}, {0, 2}, {0, 3}, {0, 4}, {0, 5}, {0, 7}, {243, 523}, {^uint32(0), 4}} {
		var want uint32
		for i := bounds[0]; ; {
			want += min(uint32(uint8(i))+7, 255)
			i++
			if i >= bounds[1] {
				break
			}
		}
		for _, interruptible := range []bool{false, true} {
			for _, enabled := range []bool{false, true} {
				var stats ModuleStats
				opts := CompileOptions{Interruptible: interruptible, Optimizations: map[string]bool{"scalar-loop-unroll": enabled}}
				if diagnosticsEnabled {
					opts.Stats = &stats
				}
				got, err := runArm64WrapperWithOptions(t, module, opts, uint64(bounds[0]), uint64(bounds[1]))
				if err != nil || uint32(got) != want {
					t.Fatalf("bounds=%v poll=%t unroll=%t: got %d, %v, want %d", bounds, interruptible, enabled, got, err, want)
				}
				if diagnosticsEnabled && (stats.Funcs[0].Peephole["scalar-loop-unroll"] != 0) != (enabled && !profileEnabled) {
					t.Fatalf("bounds=%v poll=%t unroll=%t: unexpected lowering %v", bounds, interruptible, enabled, stats.Funcs[0].Peephole)
				}
				if diagnosticsEnabled && (stats.Funcs[0].Peephole["scalar-loop-unroll-guarded"] != 0) != (enabled && interruptible && !profileEnabled) {
					t.Fatalf("bounds=%v poll=%t unroll=%t: unexpected guarded lowering %v", bounds, interruptible, enabled, stats.Funcs[0].Peephole)
				}
			}
		}
	}
}
