package spectest

import (
	"math"
	"testing"

	"github.com/wago-org/wago"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func encodeSLEB32(v int32) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			out = append(out, b)
			return out
		}
		out = append(out, b|0x80)
	}
}

func encodeSLEB64(v int64) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			out = append(out, b)
			return out
		}
		out = append(out, b|0x80)
	}
}

func TestRailIRLoopSignedConstDivRem(t *testing.T) {
	divisors32 := []int32{3, -3, 7, -7, 10, -10, 1000003, -1000003}
	inputs32 := []int32{
		math.MinInt32, math.MinInt32 + 1, -1000004, -1000003, -1000002,
		-11, -10, -9, -8, -7, -6, -4, -3, -2, -1,
		0, 1, 2, 3, 4, 6, 7, 8, 9, 10, 11,
		1000002, 1000003, 1000004, math.MaxInt32 - 1, math.MaxInt32,
	}

	var funcTypes [][]byte
	var typeIdxs [][]byte
	var exports [][]byte
	var bodies [][]byte

	sig32 := wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32})
	funcTypes = append(funcTypes, sig32)
	sig64 := wasmtest.FuncType([]wasm.ValType{wasm.I64, wasm.I64, wasm.I32}, []wasm.ValType{wasm.I64})
	funcTypes = append(funcTypes, sig64)

	addBody := func(raw []byte) {
		bodies = append(bodies, append(wasmtest.ULEB(uint32(len(raw))), raw...))
	}

	funcIdx := uint32(0)
	for _, d := range divisors32 {
		for _, nonNeg := range []bool{false, true} {
			// locals: param 0=x, param 1=step, param 2=n; local 3=acc, local 4=i, local 5=cur
			var b []byte
			b = append(b, 1, 3, 0x7f) // 1 local run: 3x i32
			b = append(b, 0x03, 0x40) // loop
			b = append(b, 0x20, 0)
			if nonNeg {
				b = append(b, 0x41)
				b = append(b, encodeSLEB32(0x7fffffff)...)
				b = append(b, 0x71) // i32.and
			}
			b = append(b, 0x22, 5) // local.tee cur
			b = append(b, 0x41)
			b = append(b, encodeSLEB32(d)...)
			b = append(b, 0x6d) // i32.div_s
			b = append(b, 0x41, 31, 0x6c)
			b = append(b, 0x20, 5, 0x41)
			b = append(b, encodeSLEB32(d)...)
			b = append(b, 0x6f) // i32.rem_s
			b = append(b, 0x73) // xor
			b = append(b, 0x20, 3, 0x41)
			b = append(b, encodeSLEB32(131)...)
			b = append(b, 0x6c, 0x73, 0x21, 3)
			b = append(b, 0x20, 0, 0x20, 1, 0x6a, 0x21, 0)
			b = append(b, 0x20, 4, 0x41, 1, 0x6a, 0x22, 4, 0x20, 2, 0x48, 0x0d, 0)
			b = append(b, 0x0b, 0x20, 3, 0x0b)

			typeIdxs = append(typeIdxs, wasmtest.ULEB(0))
			exports = append(exports, wasmtest.ExportEntry(funcName32(d, nonNeg), 0, funcIdx))
			addBody(b)
			funcIdx++
		}
	}

	divisors64 := []int64{3, -3, 7, -7, 1000000007, -1000000007}
	for _, d := range divisors64 {
		// params: 0=x(i64), 1=step(i64), 2=n(i32); locals: 3=acc(i64), 4=i(i32)
		var b []byte
		b = append(b, 2, 1, 0x7e, 1, 0x7f)
		b = append(b, 0x03, 0x40)
		b = append(b, 0x20, 0, 0x42)
		b = append(b, encodeSLEB64(d)...)
		b = append(b, 0x7f) // i64.div_s
		b = append(b, 0x42, 31, 0x7e)
		b = append(b, 0x20, 0, 0x42)
		b = append(b, encodeSLEB64(d)...)
		b = append(b, 0x81) // i64.rem_s
		b = append(b, 0x85) // i64.xor
		b = append(b, 0x20, 3, 0x42)
		b = append(b, encodeSLEB64(131)...)
		b = append(b, 0x7e, 0x85, 0x21, 3)
		b = append(b, 0x20, 0, 0x20, 1, 0x7c, 0x21, 0)
		b = append(b, 0x20, 4, 0x41, 1, 0x6a, 0x22, 4, 0x20, 2, 0x48, 0x0d, 0)
		b = append(b, 0x0b, 0x20, 3, 0x0b)

		typeIdxs = append(typeIdxs, wasmtest.ULEB(1))
		exports = append(exports, wasmtest.ExportEntry(funcName64(d), 0, funcIdx))
		addBody(b)
		funcIdx++
	}

	modBytes := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(funcTypes...)),
		wasmtest.Section(3, wasmtest.Vec(typeIdxs...)),
		wasmtest.Section(7, wasmtest.Vec(exports...)),
		wasmtest.Section(10, wasmtest.Vec(bodies...)),
	)
	compiled, err := wago.Compile(modBytes)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	inst, err := wago.Instantiate(compiled, wago.InstantiateOptions{})
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	defer inst.Close()

	for _, d := range divisors32 {
		for _, nonNeg := range []bool{false, true} {
			fn, err := inst.WasmFunc(funcName32(d, nonNeg))
			if err != nil {
				t.Fatalf("export %s: %v", funcName32(d, nonNeg), err)
			}
			for _, x0 := range inputs32 {
				const step int32 = 17
				const n int32 = 4
				got, err := fn.Invoke(uint64(uint32(x0)), uint64(uint32(step)), uint64(uint32(n)))
				if err != nil {
					t.Fatalf("d=%d nonNeg=%v x0=%d: %v", d, nonNeg, x0, err)
				}
				var want, x int32 = 0, x0
				for i := int32(0); i < n; i++ {
					cur := x
					if nonNeg {
						cur &= 0x7fffffff
					}
					q := cur / d
					r := cur % d
					want = (want * 131) ^ (q * 31) ^ r
					x += step
				}
				if int32(got[0]) != want {
					t.Fatalf("i32 d=%d nonNeg=%v x0=%d: got %d, want %d", d, nonNeg, x0, int32(got[0]), want)
				}
			}
		}
	}

	inputs64 := []int64{
		math.MinInt64, math.MinInt64 + 1, -1000000008, -1000000007, -1000000006,
		-8, -7, -6, -4, -3, -2, -1, 0, 1, 2, 3, 4, 6, 7, 8,
		1000000006, 1000000007, 1000000008, math.MaxInt64 - 1, math.MaxInt64,
	}
	for _, d := range divisors64 {
		fn, err := inst.WasmFunc(funcName64(d))
		if err != nil {
			t.Fatalf("export %s: %v", funcName64(d), err)
		}
		for _, x0 := range inputs64 {
			const step int64 = 19
			const n int32 = 4
			got, err := fn.Invoke(uint64(x0), uint64(step), uint64(uint32(n)))
			if err != nil {
				t.Fatalf("i64 d=%d x0=%d: %v", d, x0, err)
			}
			var want, x int64 = 0, x0
			for i := int32(0); i < n; i++ {
				q := x / d
				r := x % d
				want = (want * 131) ^ (q * 31) ^ r
				x += step
			}
			if int64(got[0]) != want {
				t.Fatalf("i64 d=%d x0=%d: got %d, want %d", d, x0, int64(got[0]), want)
			}
		}
	}
}

func TestRailIRLoopSelectPow2DivRem(t *testing.T) {
	// params: 0=x(i32), 1=n(i32); locals: 2=acc, 3=i, 4=d1, 5=d2
	var b []byte
	b = append(b, 1, 4, 0x7f) // locals 2,3,4,5 (i32)
	b = append(b, 0x03, 0x40) // loop
	// d1 = select(select(16, 64, (i&3)==2), 32, (i&1)!=0)
	b = append(b, 0x41, 16, 0x41)
	b = append(b, encodeSLEB32(64)...)
	b = append(b, 0x20, 3, 0x41, 3, 0x71, 0x41, 2, 0x46, 0x1b)
	b = append(b, 0x41, 32)
	b = append(b, 0x20, 3, 0x41, 1, 0x71, 0x1b)
	b = append(b, 0x21, 4) // local.set d1
	// d2 = 64 /s d1
	b = append(b, 0x41)
	b = append(b, encodeSLEB32(64)...)
	b = append(b, 0x20, 4, 0x6d, 0x21, 5) // local.set d2
	// u = (x & 0x7fff) /s d2
	b = append(b, 0x20, 0, 0x41)
	b = append(b, encodeSLEB32(0x7fff)...)
	b = append(b, 0x71, 0x20, 5, 0x6d)
	// r1 = ((u /s 64) + 1) %s d1
	b = append(b, 0x20, 0, 0x41)
	b = append(b, encodeSLEB32(0x7fff)...)
	b = append(b, 0x71, 0x20, 5, 0x6d)
	b = append(b, 0x41)
	b = append(b, encodeSLEB32(64)...)
	b = append(b, 0x6d, 0x41, 1, 0x6a, 0x20, 4, 0x6f)
	b = append(b, 0x73) // u ^ r1
	// q2 = x /s d1; r2 = x %s d1
	b = append(b, 0x20, 0, 0x20, 4, 0x6d, 0x73)
	b = append(b, 0x20, 0, 0x20, 4, 0x6f, 0x73)
	// acc = (acc * 31) ^ ...
	b = append(b, 0x20, 2, 0x41, 31, 0x6c, 0x73, 0x21, 2)
	// x += 37; i++; br_if 0 (i < n)
	b = append(b, 0x20, 0, 0x41, 37, 0x6a, 0x21, 0)
	b = append(b, 0x20, 3, 0x41, 1, 0x6a, 0x22, 3, 0x20, 1, 0x48, 0x0d, 0)
	b = append(b, 0x0b, 0x20, 2, 0x0b)

	sig := wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32})
	modBytes := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(sig)),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(append(wasmtest.ULEB(uint32(len(b))), b...))),
	)
	compiled, err := wago.Compile(modBytes)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	inst, err := wago.Instantiate(compiled, wago.InstantiateOptions{})
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	defer inst.Close()
	fn, err := inst.WasmFunc("run")
	if err != nil {
		t.Fatalf("export run: %v", err)
	}

	for _, x0 := range []int32{math.MinInt32, -1025, -65, -64, -33, -17, -1, 0, 1, 63, 64, 12345, math.MaxInt32 - 500} {
		const n int32 = 32
		got, err := fn.Invoke(uint64(uint32(x0)), uint64(uint32(n)))
		if err != nil {
			t.Fatalf("x0=%d: %v", x0, err)
		}
		var acc, x int32 = 0, x0
		for i := int32(0); i < n; i++ {
			var d0 int32 = 64
			if (i & 3) == 2 {
				d0 = 16
			}
			var d1 int32 = 32
			if (i & 1) != 0 {
				d1 = d0
			}
			d2 := int32(64) / d1
			u := (x & 0x7fff) / d2
			r1 := (u/64 + 1) % d1
			q2 := x / d1
			r2 := x % d1
			acc = (acc * 31) ^ u ^ r1 ^ q2 ^ r2
			x += 37
		}
		if int32(got[0]) != acc {
			t.Fatalf("select pow2 x0=%d: got %d, want %d", x0, int32(got[0]), acc)
		}
	}
}

func funcName32(d int32, nonNeg bool) string {
	s := "div32_"
	if d < 0 {
		s += "n"
		d = -d
	} else {
		s += "p"
	}
	if nonNeg {
		s += "u_"
	}
	return s + itoa64(int64(d))
}

func funcName64(d int64) string {
	s := "div64_"
	if d < 0 {
		s += "n"
		d = -d
	} else {
		s += "p"
	}
	return s + itoa64(d)
}

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
