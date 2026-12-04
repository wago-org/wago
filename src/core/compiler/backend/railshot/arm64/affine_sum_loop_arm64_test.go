//go:build (darwin || linux || windows) && arm64

package arm64

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func affineSumModule(t *testing.T, scale, bias int32, tee, signed bool) *wasm.Module {
	t.Helper()
	body := []byte{1, 2, 0x7f, 0x03, 0x40, 0x20, 2, 0x41}
	body = append(body, wasmtest.SLEB32(scale)...)
	body = append(body, 0x20, 1, 0x6c, 0x41)
	body = append(body, wasmtest.SLEB32(bias)...)
	body = append(body, 0x6a, 0x6a, 0x21, 2, 0x20, 1, 0x41, 1, 0x6a)
	if tee {
		body = append(body, 0x22, 1)
	} else {
		body = append(body, 0x21, 1, 0x20, 1)
	}
	body = append(body, 0x20, 0)
	if signed {
		body = append(body, 0x48)
	} else {
		body = append(body, 0x49)
	}
	body = append(body, 0x0d, 0, 0x0b, 0x20, 2, 0x0b)
	data := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(10, wasmtest.Vec(append(wasmtest.ULEB(uint32(len(body))), body...))),
	)
	m, err := wasm.DecodeModule(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := wasm.ValidateModule(m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAffineSumLoop(t *testing.T) {
	for _, c := range []struct{ scale, bias int32 }{{0, -3}, {1, 0}, {17, 3}, {-2, 61}, {0x7fffffff, -2147483648}} {
		for _, tee := range []bool{false, true} {
			m := affineSumModule(t, c.scale, c.bias, tee, false)
			for _, arg := range []uint64{0, 1, 2, 33, 257, 0x1_0000_0011} {
				var want uint32
				for i := range max(uint32(arg), 1) {
					want += i*uint32(c.scale) + uint32(c.bias)
				}
				opts := CompileOptions{Optimizations: map[string]bool{"linear-integer-tree": true}}
				got, err := runArm64WrapperWithOptions(t, m, opts, arg)
				if err != nil || got != uint64(want) {
					t.Fatalf("scale=%d bias=%d tee=%v arg=%#x: got %#x, %v, want %#x", c.scale, c.bias, tee, arg, got, err, want)
				}
			}
		}
	}
}

func TestAffineSumAcceptsFullUnsignedBound(t *testing.T) {
	m := affineSumModule(t, -3, 2, true, false)
	for _, interruptible := range []bool{false, true} {
		opts := CompileOptions{Interruptible: interruptible, Optimizations: map[string]bool{"linear-integer-tree": true}}
		// For n=2^32-1, the sum of the indexes is 0x80000001 modulo 2^32.
		got, err := runArm64WrapperWithOptions(t, m, opts, 0xffffffff)
		if want := uint64(0x7ffffffb); err != nil || got != want {
			t.Fatalf("interruptible=%v: got %#x, %v, want %#x", interruptible, got, err, want)
		}
	}
}

func TestAffineSumPreservesSignedLatch(t *testing.T) {
	m := affineSumModule(t, 17, 3, false, true)
	got, err := runArm64Wrapper(t, m, 0x80000002)
	if err != nil || got != 3 {
		t.Fatalf("got %#x, %v, want 3", got, err)
	}
}

func TestParityAffineSumLoop(t *testing.T) {
	for _, p := range []struct {
		oddScale, oddBias, evenScale, evenBias int32
	}{
		{3, 0, 1, 7},
		{-5, 13, 0, -29},
		{-2147483648, -1, 0x7fffffff, 1},
	} {
		body := []byte{1, 2, 0x7f, 0x03, 0x40, 0x20, 2, 0x20, 1, 0x41, 1, 0x71, 0x04, 0x7f}
		for _, arm := range []struct {
			scale, bias int32
			end         byte
		}{{p.oddScale, p.oddBias, 0x05}, {p.evenScale, p.evenBias, 0x0b}} {
			body = append(body, 0x20, 1, 0x41)
			body = append(body, wasmtest.SLEB32(arm.scale)...)
			body = append(body, 0x6c, 0x41)
			body = append(body, wasmtest.SLEB32(arm.bias)...)
			body = append(body, 0x6a, arm.end)
		}
		body = append(body, 0x6a, 0x21, 2, 0x20, 1, 0x41, 1, 0x6a, 0x22, 1,
			0x20, 0, 0x49, 0x0d, 0, 0x0b, 0x20, 2, 0x0b)
		m := mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
		for _, enabled := range []bool{false, true} {
			args := []uint64{0, 1, 2, 33, 257, 0x1_0000_0011}
			if enabled && diagnosticsEnabled {
				args = append(args, 0xffff_ffff)
			}
			for _, arg := range args {
				count := uint64(max(uint32(arg), 1))
				oddCount, evenCount := count/2, (count+1)/2
				want := uint32(p.oddScale)*uint32(oddCount*oddCount) + uint32(p.oddBias)*uint32(oddCount) +
					uint32(p.evenScale)*uint32(evenCount*(evenCount-1)) + uint32(p.evenBias)*uint32(evenCount)
				var stats ModuleStats
				opts := CompileOptions{Optimizations: map[string]bool{"linear-integer-tree": enabled}}
				if diagnosticsEnabled {
					opts.Stats = &stats
				}
				if arg == 0xffff_ffff {
					if !diagnosticsEnabled {
						// Without checking the lowering, a regression here could
						// run the scalar loop for the full u32 range.
						continue
					}
					compiled, err := CompileModuleWith(m, opts)
					if err != nil {
						t.Fatal(err)
					}
					compiled.CodeImage.Close()
					if stats.Funcs[0].Peephole["parity-affine-sum-loop"] != 1 {
						t.Fatal("full-range test requires the parity sum lowering")
					}
					stats = ModuleStats{}
				}
				got, err := runArm64WrapperWithOptions(t, m, opts, arg)
				if err != nil || got != uint64(want) {
					t.Fatalf("plan=%+v enabled=%v arg=%#x: got %#x, %v, want %#x", p, enabled, arg, got, err, want)
				}
				if diagnosticsEnabled && (stats.Funcs[0].Peephole["parity-affine-sum-loop"] == 1) != enabled {
					t.Fatalf("enabled=%v peepholes=%v", enabled, stats.Funcs[0].Peephole)
				}
			}
		}
	}
}

func TestAffineTailSum(t *testing.T) {
	for _, c := range []struct{ scale, bias int32 }{{0, -3}, {1, -1}, {-7, 21}, {-2147483648, 2147483647}} {
		// f(n, acc) = if n == 0 then acc else
		//   return_call f(n - 1, acc + scale*n + bias).
		body := []byte{0, 0x20, 0, 0x45, 0x04, 0x7f, 0x20, 1, 0x05,
			0x20, 0, 0x41, 1, 0x6b, 0x20, 1, 0x20, 0, 0x41}
		body = append(body, wasmtest.SLEB32(c.scale)...)
		body = append(body, 0x6c, 0x41)
		body = append(body, wasmtest.SLEB32(c.bias)...)
		body = append(body, 0x6a, 0x6a, 0x12, 0, 0x0b, 0x0b)
		data := wasmtest.Module(
			wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}))),
			wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
			wasmtest.Section(10, wasmtest.Vec(append(wasmtest.ULEB(uint32(len(body))), body...))),
		)
		m, err := wasm.DecodeModule(data)
		if err != nil {
			t.Fatal(err)
		}
		if err := wasm.ValidateModule(m); err != nil {
			t.Fatal(err)
		}
		const initial = 0x0fed_cba9
		for _, interruptible := range []bool{false, true} {
			opts := CompileOptions{Interruptible: interruptible, Optimizations: map[string]bool{"linear-integer-tree": true}}
			for _, arg := range []uint64{0, 1, 2, 17, 0x1_0000_0011, 0xffff_ffff} {
				n := uint64(uint32(arg))
				want := initial + uint32(c.scale)*uint32(n*(n+1)/2) + uint32(c.bias)*uint32(n)
				got, err := runArm64WrapperWithOptions(t, m, opts, arg, initial)
				if err != nil || got != uint64(want) {
					t.Fatalf("scale=%d bias=%d interruptible=%v n=%#x: got %#x, %v, want %#x", c.scale, c.bias, interruptible, arg, got, err, want)
				}
			}
		}
	}
}

func TestAffineTailSummaryPreferredOverLoopInline(t *testing.T) {
	requireCompilerDiagnostics(t)
	i32 := []wasm.ValType{wasm.I32}
	m := modFuncs(t,
		funcDef{i32, i32, []byte{0, 0x20, 0, 0x41, 0, 0x10, 1, 0x0b}},
		funcDef{[]wasm.ValType{wasm.I32, wasm.I32}, i32, []byte{0,
			0x20, 0, 0x45, 0x04, 0x7f, 0x20, 1, 0x05,
			0x20, 0, 0x41, 1, 0x6b, 0x20, 1, 0x20, 0, 0x6a,
			0x12, 1, 0x0b, 0x0b}},
	)
	var stats ModuleStats
	opts := CompileOptions{Stats: &stats, Optimizations: map[string]bool{
		"linear-integer-tree": true, "tail-loop-inline": true,
	}}
	got, err := runArm64WrapperWithOptions(t, m, opts, 0xffff_ffff)
	if err != nil || got != 0x8000_0000 {
		t.Fatalf("got %#x, %v, want %#x", got, err, uint64(0x8000_0000))
	}
	if hits := stats.Funcs[0].Peephole["inline-tail-loop"]; hits != 0 {
		t.Fatalf("caller reintroduced the optimized tail loop %d times", hits)
	}
}
