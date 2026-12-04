//go:build (linux || darwin || windows) && arm64

package arm64

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	rt "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestWordReducePreservesCounterAndSum(t *testing.T) {
	const seed = uint32(1<<32 - 26)
	mem := make([]byte, 65536)
	for i := range mem {
		mem[i] = byte(i*i + i*3 + 7)
	}
	for _, p := range []struct {
		first, limit, base, offset uint32
	}{
		{0, 0, 0, 0},
		{9, 8, 1, 0},
		{4, 7, 0, 0},
		{4, 8, 0, 4},
		{7, 72, 1023, 17},
		{0, 32, 65400, 8},
		{0, 33, 65400, 8},
		{1, 10, 1<<32 - 3, 0},
		{1 << 30, 1<<30 + 6, 0, 0},
	} {
		body := append([]byte{1, 2, 0x7f, 0x41}, wasmtest.SLEB32(int32(p.first))...)
		body = append(body, 0x21, 1, 0x41)
		body = append(body, wasmtest.SLEB32(-26)...)
		body = append(body, 0x21, 2, 0x02, 0x40, 0x03, 0x40, 0x20, 1, 0x20, 0, 0x4f, 0x0d, 1, 0x20, 2)
		if p.base != 0 {
			body = append(body, 0x41)
			body = append(body, wasmtest.SLEB32(int32(p.base))...)
		}
		body = append(body, 0x20, 1, 0x41, 2, 0x74)
		if p.base != 0 {
			body = append(body, 0x6a)
		}
		body = append(body, 0x28, 0)
		body = append(body, wasmtest.ULEB(p.offset)...)
		body = append(body, 0x6a, 0x21, 2, 0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0c, 0, 0x0b, 0x0b, 0x20, 2, 0x20, 1, 0x73, 0x0b)
		m := modMem(t, 1, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
		want, i := seed, p.first
		traps := false
		for ; i < p.limit; i++ {
			address := uint64(p.base+i*4) + uint64(p.offset)
			if address+4 > uint64(len(mem)) {
				traps = true
				break
			}
			want += binary.LittleEndian.Uint32(mem[address:])
		}
		want ^= i
		for _, interruptible := range []bool{false, true} {
			for _, enabled := range []bool{false, true} {
				var stats ModuleStats
				opts := CompileOptions{Interruptible: interruptible, Optimizations: map[string]bool{"byte-reduce-loop": enabled}}
				if diagnosticsEnabled {
					opts.Stats = &stats
				}
				got, err := runArm64WrapperMemWithOptions(t, m, opts, p.limit, func(dst []byte) { copy(dst, mem) })
				var trap *rt.TrapError
				if traps {
					if !errors.As(err, &trap) || trap.Code != rt.TrapLinMemOutOfBounds {
						t.Fatalf("plan=%+v interruptible=%t enabled=%t err=%v, want out-of-bounds trap", p, interruptible, enabled, err)
					}
				} else if err != nil || got != want {
					t.Fatalf("plan=%+v interruptible=%t enabled=%t got=%#x, %v, want %#x", p, interruptible, enabled, got, err, want)
				}
				if diagnosticsEnabled && (stats.Funcs[0].Peephole["word-reduce-loop"] == 1) != enabled {
					t.Fatalf("plan=%+v interruptible=%t enabled=%t peepholes=%v", p, interruptible, enabled, stats.Funcs[0].Peephole)
				}
			}
		}
	}
}
