//go:build linux && amd64

package amd64

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
	"golang.org/x/sys/cpu"
)

func absReduceModule(t testing.TB, lanes int, reverse, localStride bool, src, dst, rows, index, stride uint32) *wasm.Module {
	body := []byte{1, 9, 0x7f}
	constant := func(x uint32) { body = append(body, 0x41); body = append(body, wasmtest.SLEB32(int32(x))...) }
	for i, x := range []uint32{src, dst, rows, index, 0x87654321} {
		constant(x)
		body = append(body, 0x21, byte(i))
	}
	constant(stride)
	body = append(body, 0x21, 8)
	constant(123)
	body = append(body, 0x03, 0x40)
	for i := 0; i < lanes; i++ {
		off := uint32(i * 4)
		if reverse {
			off = uint32((lanes - 1 - i) * 4)
		}
		for base := byte(0); base < 2; base++ {
			body = append(body, 0x20, base, 0x20, 3, 0x6a)
			constant(off)
			body = append(body, 0x6a, 0x22, 5+base, 0x28, 2, 0)
		}
		body = append(body, 0x6b, 0x22, 7, 0x20, 7)
		constant(31)
		body = append(body, 0x75, 0x22, 7, 0x73, 0x20, 7, 0x6b)
	}
	body = append(body, 0x20, 4)
	for i := 0; i < lanes; i++ {
		body = append(body, 0x6a)
	}
	body = append(body, 0x21, 4, 0x20, 3)
	if localStride {
		body = append(body, 0x20, 8)
	} else {
		constant(stride)
	}
	body = append(body, 0x6a, 0x21, 3, 0x20, 2)
	constant(0xffffffff)
	body = append(body, 0x6a, 0x22, 2, 0x0d, 0, 0x0b)
	for _, local := range []byte{2, 3, 4, 5, 6, 7} {
		body = append(body, 0x20, local, 0x73)
	}
	body = append(body, 0x0b)
	return modMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestAbsReduceVectorMatchesScalar(t *testing.T) {
	if !cpu.X86.HasSSSE3 {
		t.Skip("SSSE3 required")
	}
	saved := absReduceLoopEnabled
	defer func() { absReduceLoopEnabled = saved }()
	initial := make([]byte, 65536)
	values := []uint32{0, 1, 0xffffffff, 0x80000000, 0x7fffffff, 0x12345678, 0x87654321}
	for i := 0; i < len(initial)/4; i++ {
		binary.LittleEndian.PutUint32(initial[4*i:], values[i%len(values)])
	}
	for _, lanes := range []int{4, 8} {
		for _, reverse := range []bool{false, true} {
			for _, localStride := range []bool{false, true} {
				for _, rows := range []uint32{1, 2, 8} {
					for _, stride := range []uint32{0, 32, 192, 0xfffffffc} {
						for _, layout := range [][3]uint32{{0, 4096, 0}, {1, 4097, 0}, {0, 0, 0}, {65504, 0, 0}, {0xfffffff0, 4096, 0}, {64, 128, 0xfffffff0}} {
							m := absReduceModule(t, lanes, reverse, localStride, layout[0], layout[1], rows, layout[2], stride)
							opts := CompileOptions{AMD64FeaturesSet: true, AMD64Features: shared.AMD64ModernBaseline}
							setup := func(mem []byte) { copy(mem, initial) }
							absReduceLoopEnabled = false
							want, wantMem, wantErr := runMemAmd64WithOptions(t, m, opts, setup)
							absReduceLoopEnabled = true
							got, gotMem, gotErr := runMemAmd64WithOptions(t, m, opts, setup)
							if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) || got != want || !bytes.Equal(gotMem, wantMem) {
								t.Fatalf("lanes=%d reverse=%t localStride=%t rows=%d stride=%x layout=%x got=%x/%v want=%x/%v", lanes, reverse, localStride, rows, stride, layout, got, gotErr, want, wantErr)
							}
						}
					}
				}
			}
		}
	}
}

func TestAbsReduceVectorAdmission(t *testing.T) {
	requireCompilerDiagnostics(t)
	saved := absReduceLoopEnabled
	defer func() { absReduceLoopEnabled = saved }()
	for _, enabled := range []bool{false, true} {
		absReduceLoopEnabled = enabled
		var stats ModuleStats
		cm, err := CompileModuleWith(absReduceModule(t, 8, true, true, 0, 4096, 8, 0, 192), CompileOptions{Stats: &stats, AMD64FeaturesSet: true, AMD64Features: shared.AMD64ModernBaseline})
		if err != nil {
			t.Fatal(err)
		}
		cm.CodeImage.Close()
		hits := stats.Funcs[0].Peephole["abs-reduce-loop-vector"]
		if (hits != 0) != enabled {
			t.Fatalf("enabled=%t hits=%d stats=%v", enabled, hits, stats.Funcs[0].Peephole)
		}
	}
}

func TestAbsReduceWithoutSSSE3(t *testing.T) {
	requireCompilerDiagnostics(t)
	saved := absReduceLoopEnabled
	defer func() { absReduceLoopEnabled = saved }()
	absReduceLoopEnabled = true
	var stats ModuleStats
	cm, err := CompileModuleWith(absReduceModule(t, 8, true, true, 0, 4096, 8, 0, 192), CompileOptions{Stats: &stats, AMD64FeaturesSet: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cm.CodeImage.Close()
	if hits := stats.Funcs[0].Peephole["abs-reduce-loop-vector"]; hits != 0 {
		t.Fatalf("SSSE3-disabled compilation emitted %d vector reductions", hits)
	}
}
