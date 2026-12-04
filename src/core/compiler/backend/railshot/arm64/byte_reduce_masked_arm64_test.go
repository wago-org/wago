//go:build (linux || darwin || windows) && arm64

package arm64

import (
	"errors"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	rt "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestMaskedByteReducePreservesCounterAndSum(t *testing.T) {
	for _, p := range []struct {
		first, limit, mask, stride, offset uint32
	}{
		{0, 0, 255, 37, 0},
		{9, 8, 255, 37, 0},
		{0, 1, 7, 3, 65528},
		{0, 4, 7, 3, 65528},
		{7, 72, 255, 37, 23},
		{1<<32 - 9, 1<<32 - 1, 255, 37, 0},
		{1<<32 - 9, 1<<32 - 1, 31, 1023, 624},
		{0, 4, 7, 3, 65536},
	} {
		body := []byte{1, 2, 0x7f, 0x41}
		body = append(body, wasmtest.SLEB32(int32(p.first))...)
		body = append(body, 0x21, 1, 0x41)
		const seed = uint32(1<<32 - 26)
		body = append(body, wasmtest.SLEB32(-26)...)
		body = append(body, 0x21, 2,
			0x02, 0x40, 0x03, 0x40, 0x20, 1, 0x20, 0, 0x4f, 0x0d, 1,
			0x20, 2, 0x20, 1, 0x41)
		body = append(body, wasmtest.SLEB32(int32(p.stride))...)
		body = append(body, 0x6c, 0x41)
		body = append(body, wasmtest.SLEB32(int32(p.mask))...)
		body = append(body, 0x71, 0x2d, 0)
		body = append(body, wasmtest.ULEB(p.offset)...)
		body = append(body, 0x6a, 0x21, 2, 0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0c, 0, 0x0b, 0x0b, 0x20, 2, 0x20, 1, 0x73, 0x0b)
		m := modMem(t, 1, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
		pattern := func(i uint32) byte { return byte(i*i + i*3 + 7) }
		want, i := seed, p.first
		traps := false
		for ; i < p.limit; i++ {
			address := p.offset + ((i * p.stride) & p.mask)
			if address >= 65536 {
				traps = true
				break
			}
			want += uint32(pattern(address))
		}
		want ^= i
		for _, opts := range []CompileOptions{
			{Optimizations: map[string]bool{"byte-reduce-loop": false}},
			{Optimizations: map[string]bool{"byte-reduce-loop": true}},
			{Optimizations: map[string]bool{"byte-reduce-loop": true}, Interruptible: true},
		} {
			enabled := opts.Optimizations["byte-reduce-loop"]
			var stats ModuleStats
			if diagnosticsEnabled {
				opts.Stats = &stats
			}
			got, err := runArm64WrapperMemWithOptions(t, m, opts, p.limit, func(mem []byte) {
				for j := range mem {
					mem[j] = pattern(uint32(j))
				}
			})
			var trap *rt.TrapError
			if traps {
				if !errors.As(err, &trap) || trap.Code != rt.TrapLinMemOutOfBounds {
					t.Fatalf("plan=%+v enabled=%t err=%v, want out-of-bounds trap", p, enabled, err)
				}
			} else if err != nil || got != want {
				t.Fatalf("plan=%+v enabled=%t got=%#x, %v, want %#x", p, enabled, got, err, want)
			}
			if diagnosticsEnabled && (stats.Funcs[0].Peephole["masked-byte-reduce-loop"] == 1) != (enabled && !traps) {
				t.Fatalf("plan=%+v enabled=%t peepholes=%v", p, enabled, stats.Funcs[0].Peephole)
			}
		}
	}
}
