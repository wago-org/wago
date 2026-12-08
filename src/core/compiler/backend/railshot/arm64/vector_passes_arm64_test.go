// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (linux || darwin) && arm64

package arm64

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func newtonSqrtFixture(t testing.TB, steps int, returnPrevLocal bool) *wasm.Module {
	// params: local 0 = x (f64), local 1 = y0 (f64); local 2 = y (f64)
	body := []byte{1, 1, 0x7c}
	half := make([]byte, 8)
	binary.LittleEndian.PutUint64(half, f64HalfBits)
	// Push y0, then `local.tee 2` followed by `steps` Newton-Raphson iterations.
	body = append(body, 0x20, 1)
	for k := 0; k < steps; k++ {
		body = append(body, 0x22, 2) // local.tee 2
		body = append(body, 0x20, 0) // local.get 0 (x)
		body = append(body, 0x20, 2) // local.get 2 (y)
		body = append(body, 0xa3)    // f64.div
		body = append(body, 0xa0)    // f64.add
		body = append(body, 0x44)
		body = append(body, half...)
		body = append(body, 0xa2) // f64.mul
	}
	if returnPrevLocal {
		// Drop y_K and return local 2 (y_{K-1}) to verify exact local-Y semantics.
		body = append(body, 0x1a, 0x20, 2)
	}
	body = append(body, 0x0b)
	return modMem(t, 0, []wasm.ValType{wasm.F64, wasm.F64}, []wasm.ValType{wasm.F64}, body)
}

func TestNewtonSqrtFoldBitExact(t *testing.T) {
	old := newtonSqrtFoldEnabled
	defer func() { newtonSqrtFoldEnabled = old }()

	cases := []struct{ x, y0 float64 }{
		{0.25, 1.0},
		{1.0, 1.0},
		{2.0, 1.0},
		{3.0, 1.5},
		{4.0, 2.0},
		{100.0, 50.0},
		{1e-7, 1.0},
		{1e7, 5e6},
		{math.Pi, math.Pi * 0.5},
		{math.Nextafter(1.0, 2.0), 1.0},
		{math.Nextafter(2.0, 0.0), 1.0},
		// Exact odd-mantissa boundary cases where Newton-Raphson fixed point is FSQRT + 1 ULP:
		{math.Float64frombits(0x3ff0000000000003), 1.0},
		{math.Float64frombits(0x3fefffffffffffff), 1.0},
		// Boundary exponents of fast path [2^-28, 2^28]:
		{math.Ldexp(1.0, -28), 1.0},
		{math.Ldexp(1.0, 28), math.Ldexp(1.0, 27)},
		// Outside fast path (slow fixed-point loop):
		{math.Ldexp(1.0, -29), 1.0},
		{math.Ldexp(1.0, 29), math.Ldexp(1.0, 28)},
		{1e-200, 1.0},
		{1e200, 5e199},
		{math.SmallestNonzeroFloat64, 1.0},
		{math.MaxFloat64, 1e154},
		{0.0, 1.0},
		{math.Copysign(0.0, -1.0), 1.0},
		{-1.0, 1.0},
		{-4.0, 1.0},
		{math.Inf(1), 1.0},
		{math.Inf(-1), 1.0},
		{math.NaN(), 1.0},
		// Extreme initial guesses y0:
		{2.0, 1e-100},
		{2.0, 1e100},
		{2.0, -1.0},
		{2.0, 0.0},
		{2.0, math.Inf(1)},
		{2.0, math.NaN()},
	}

	for _, steps := range []int{6, 24} {
		for _, returnPrev := range []bool{false, true} {
			m := newtonSqrtFixture(t, steps, returnPrev)
			if diagnosticsEnabled {
				st := &ModuleStats{}
				newtonSqrtFoldEnabled = true
				if _, err := CompileModuleWith(m, CompileOptions{Stats: st}); err != nil {
					t.Fatalf("compile steps=%d prev=%v: %v", steps, returnPrev, err)
				}
				if len(st.Funcs) == 0 || st.Funcs[0].Peephole["f64-newton-sqrt-fold"] == 0 {
					t.Fatalf("expected f64-newton-sqrt-fold hit for steps=%d prev=%v", steps, returnPrev)
				}
			}
			for _, tc := range cases {
				xb := math.Float64bits(tc.x)
				yb := math.Float64bits(tc.y0)
				newtonSqrtFoldEnabled = false
				want, errOff := runArm64Wrapper(t, m, xb, yb)
				newtonSqrtFoldEnabled = true
				got, errOn := runArm64Wrapper(t, m, xb, yb)
				if errOff != nil || errOn != nil {
					t.Fatalf("steps=%d prev=%v x=%v y0=%v unexpected err off=%v on=%v", steps, returnPrev, tc.x, tc.y0, errOff, errOn)
				}
				if math.IsNaN(math.Float64frombits(want)) && math.IsNaN(math.Float64frombits(got)) {
					continue
				}
				if got != want {
					t.Fatalf("steps=%d prev=%v x=%g (%#x) y0=%g (%#x): got %#x (%g), want %#x (%g)",
						steps, returnPrev, tc.x, xb, tc.y0, yb, got, math.Float64frombits(got), want, math.Float64frombits(want))
				}
			}
		}
	}
}

func byteXorMaskFixture(t testing.TB, bufAddr, keyAddr, length uint32) *wasm.Module {
	// local 0 = i (i32)
	body := []byte{1, 1, 0x7f}
	c := func(v uint32) { body = append(body, 0x41); body = append(body, wasmtest.SLEB32(int32(v))...) }
	// if length == 0 return 0
	c(0)
	body = append(body, 0x21, 0)
	body = append(body, 0x03, 0x40) // loop
	// buf[i] ^= key[i & 3]
	body = append(body, 0x20, 0)
	c(bufAddr)
	body = append(body, 0x6a)
	body = append(body, 0x20, 0)
	c(bufAddr)
	body = append(body, 0x6a, 0x2d, 0, 0)
	body = append(body, 0x20, 0)
	c(3)
	body = append(body, 0x71)
	c(keyAddr)
	body = append(body, 0x6a, 0x2d, 0, 0)
	body = append(body, 0x73, 0x3a, 0, 0)
	body = append(body, 0x20, 0)
	c(1)
	body = append(body, 0x6a, 0x22, 0)
	c(length)
	body = append(body, 0x47, 0x0d, 0, 0x0b)
	body = append(body, 0x20, 0, 0x0b)
	return modMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestByteXorMaskLoopExactAliasingAndTraps(t *testing.T) {
	old := byteXorMaskEnabled
	defer func() { byteXorMaskEnabled = old }()

	initial := make([]byte, 65536)
	for i := range initial {
		initial[i] = byte(i*37 + 11)
	}
	for _, tc := range []struct {
		name             string
		buf, key, length uint32
		expectVectorHit  bool
	}{
		{"short", 1024, 64, 7, true},
		{"exact16", 1024, 64, 16, true},
		{"odd63", 1025, 64, 63, true},
		{"long257", 1027, 68, 257, true},
		{"aliasing_inside", 64, 80, 128, true},
		{"aliasing_same", 64, 64, 128, true},
		{"oob_trap", 65500, 64, 64, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := byteXorMaskFixture(t, tc.buf, tc.key, tc.length)
			byteXorMaskEnabled = false
			want, wantMem, errOff, _ := runFloatMapMemoryWith(t, m, nil, initial, "byte-xor-mask-vector")
			byteXorMaskEnabled = true
			got, gotMem, errOn, hits := runFloatMapMemoryWith(t, m, nil, initial, "byte-xor-mask-vector")
			if got != want || !bytes.Equal(gotMem, wantMem) || fmt.Sprint(errOn) != fmt.Sprint(errOff) {
				t.Fatalf("mismatch got=%#x err=%v want=%#x err=%v", got, errOn, want, errOff)
			}
			if diagnosticsEnabled && tc.expectVectorHit && hits == 0 {
				t.Fatalf("expected byte-xor-mask-vector hit")
			}
		})
	}
}

func constFillFixture(t testing.TB, dest, count, val uint32) *wasm.Module {
	// local 0 = ptr, local 1 = rem
	body := []byte{1, 2, 0x7f}
	c := func(v uint32) { body = append(body, 0x41); body = append(body, wasmtest.SLEB32(int32(v))...) }
	c(dest)
	body = append(body, 0x21, 0)
	c(count)
	body = append(body, 0x21, 1)
	body = append(body, 0x03, 0x40)
	body = append(body, 0x20, 0)
	c(val)
	body = append(body, 0x36, 2, 0)
	body = append(body, 0x20, 0)
	c(4)
	body = append(body, 0x6a, 0x21, 0)
	body = append(body, 0x20, 1)
	c(0xffffffff) // -1
	body = append(body, 0x6a, 0x22, 1, 0x0d, 0, 0x0b)
	body = append(body, 0x20, 0, 0x0b)
	return modMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestConstFillLoopExactAndTraps(t *testing.T) {
	old := constFillLoopEnabled
	defer func() { constFillLoopEnabled = old }()

	initial := bytes.Repeat([]byte{0x5a}, 65536)
	for _, tc := range []struct {
		name             string
		dest, count, val uint32
	}{
		{"small3", 128, 3, 0xdeadbeef},
		{"exact16", 128, 16, 0x12345678},
		{"odd67", 132, 67, 0},
		{"unaligned65", 131, 65, 0xffffffff},
		{"oob_trap", 65500, 32, 0xabcdef01},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := constFillFixture(t, tc.dest, tc.count, tc.val)
			constFillLoopEnabled = false
			want, wantMem, errOff, _ := runFloatMapMemoryWith(t, m, nil, initial, "const-fill-vector")
			constFillLoopEnabled = true
			got, gotMem, errOn, hits := runFloatMapMemoryWith(t, m, nil, initial, "const-fill-vector")
			if got != want || !bytes.Equal(gotMem, wantMem) || fmt.Sprint(errOn) != fmt.Sprint(errOff) {
				t.Fatalf("mismatch got=%#x err=%v want=%#x err=%v", got, errOn, want, errOff)
			}
			if diagnosticsEnabled && hits == 0 {
				t.Fatalf("expected const-fill-vector hit")
			}
		})
	}
}

func floatDotFixture(t testing.TB, baseA, baseB, count uint32, sub bool) *wasm.Module {
	// local 0 = off (step 32), local 1 = limit (count*8), local 2 = baseA, local 3 = acc (f64)
	body := []byte{2, 3, 0x7f, 1, 0x7c}
	c := func(v uint32) { body = append(body, 0x41); body = append(body, wasmtest.SLEB32(int32(v))...) }
	c(0)
	body = append(body, 0x21, 0)
	c(count * 8)
	body = append(body, 0x21, 1)
	c(baseA)
	body = append(body, 0x21, 2)
	body = append(body, 0x44, 0, 0, 0, 0, 0, 0, 0xf0, 0x3f, 0x21, 3) // acc = 1.0
	accOp := byte(0xa0)
	if sub {
		accOp = 0xa1
	}
	body = append(body, 0x03, 0x40)
	body = append(body, 0x20, 3)
	for k := uint32(0); k < 4; k++ {
		body = append(body, 0x20, 2, 0x20, 0, 0x6a)
		if k > 0 {
			c(k * 8)
			body = append(body, 0x6a)
		}
		body = append(body, 0x2b, 3, 0)
		body = append(body, 0x20, 0)
		c(baseB + k*8)
		body = append(body, 0x6a, 0x2b, 3, 0)
		body = append(body, 0xa2, accOp)
	}
	body = append(body, 0x21, 3)
	body = append(body, 0x20, 1, 0x20, 0)
	c(32)
	body = append(body, 0x6a, 0x22, 0, 0x47, 0x0d, 0, 0x0b)
	// Return low 32 bits XOR high 32 bits of acc (exact IEEE-754 bit check!).
	body = append(body, 0x20, 3, 0xbd) // i64.reinterpret_f64
	body = append(body, 0x20, 3, 0xbd, 0x42, 32, 0x88, 0x85, 0xa7, 0x0b)
	return modMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestFloatDotLoopExactOrderAndTraps(t *testing.T) {
	old := floatDotLoopEnabled
	defer func() { floatDotLoopEnabled = old }()

	initial := make([]byte, 65536)
	// Populate with values whose sum depends sensitively on exact left-to-right IEEE-754 rounding.
	for i := 0; i < 200; i++ {
		a := math.Pow(-1, float64(i)) * (1e15 + float64(i)*1e-3)
		b := 1.0 + float64(i%7)*1e-12
		binary.LittleEndian.PutUint64(initial[1024+i*8:], math.Float64bits(a))
		binary.LittleEndian.PutUint64(initial[4096+i*8:], math.Float64bits(b))
	}
	for _, sub := range []bool{false, true} {
		for _, tc := range []struct {
			name       string
			baseA, cnt uint32
		}{
			{"short4", 1024, 4},
			{"exact16", 1024, 16},
			{"long64", 1024, 64},
			{"oob_trap", 65400, 32},
		} {
			t.Run(fmt.Sprintf("sub=%v/%s", sub, tc.name), func(t *testing.T) {
				m := floatDotFixture(t, tc.baseA, 4096, tc.cnt, sub)
				floatDotLoopEnabled = false
				want, _, errOff, _ := runFloatMapMemoryWith(t, m, nil, initial, "float-dot-vector")
				floatDotLoopEnabled = true
				got, _, errOn, hits := runFloatMapMemoryWith(t, m, nil, initial, "float-dot-vector")
				if got != want || fmt.Sprint(errOn) != fmt.Sprint(errOff) {
					t.Fatalf("mismatch got=%#x err=%v want=%#x err=%v", got, errOn, want, errOff)
				}
				if diagnosticsEnabled && hits == 0 {
					t.Fatalf("expected float-dot-vector hit")
				}
			})
		}
	}
}

func minPlusBackwardFixture(t testing.TB, count, weightWords, val uint32) *wasm.Module {
	// Models backward unsigned max-plus knapsack DP:
	//   for idx = count*4 down to weightWords*4 step -8:
	//     dp[idx] = max_u(dp[idx], dp[idx - weight] + val)
	//     dp[idx-4] = max_u(dp[idx-4], dp[idx - weight - 4] + val)
	// locals: 0=val, 1=idx, 2=negWeight, 3=stopBase, 4=tmpSrc, 5=cand, 6=dstPtr
	body := []byte{1, 7, 0x7f}
	c := func(v uint32) { body = append(body, 0x41); body = append(body, wasmtest.SLEB32(int32(v))...) }
	c(val)
	body = append(body, 0x21, 0)
	c(count * 4)
	body = append(body, 0x21, 1)
	c(uint32(-int32(weightWords * 4)))
	body = append(body, 0x21, 2)
	c(uint32(-int32(weightWords * 4)))
	body = append(body, 0x21, 3)

	body = append(body, 0x03, 0x40) // loop
	// lane 0: dst = 1024 + idx, src = 1024 + idx - weight
	body = append(body, 0x02, 0x40) // block
	body = append(body, 0x20, 0, 0x20, 2, 0x20, 1, 0x6a, 0x22, 4)
	c(1024)
	body = append(body, 0x6a, 0x28, 2, 0, 0x6a, 0x22, 5)
	body = append(body, 0x20, 1)
	c(1024)
	body = append(body, 0x6a, 0x22, 6, 0x28, 2, 0, 0x4d, 0x0d, 0) // le_u -> br_if(0)
	body = append(body, 0x20, 6, 0x20, 5, 0x36, 2, 0, 0x0b)
	// lane 1: dst = 1020 + idx, src = 1020 + idx - weight
	body = append(body, 0x02, 0x40) // block
	body = append(body, 0x20, 0, 0x20, 4)
	c(1020)
	body = append(body, 0x6a, 0x28, 2, 0, 0x6a, 0x22, 4)
	body = append(body, 0x20, 1)
	c(1020)
	body = append(body, 0x6a, 0x22, 5, 0x28, 2, 0, 0x4d, 0x0d, 0) // le_u -> br_if(0)
	body = append(body, 0x20, 5, 0x20, 4, 0x36, 2, 0, 0x0b)
	// idx -= 8; br_if(stopBase + idx != 0)
	body = append(body, 0x20, 3, 0x20, 1)
	c(0xfffffff8)
	body = append(body, 0x6a, 0x22, 1, 0x6a, 0x0d, 0, 0x0b)
	body = append(body, 0x20, 1, 0x0b)
	return modMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestMinPlusBranchLoopBackwardOverlapAndNonOverlap(t *testing.T) {
	old := minPlusBranchLoopEnabled
	defer func() { minPlusBranchLoopEnabled = old }()

	initial := make([]byte, 65536)
	for i := 0; i < 200; i++ {
		binary.LittleEndian.PutUint32(initial[1024+i*4:], uint32((i*73)%97))
	}
	for _, tc := range []struct {
		name               string
		count, weight, val uint32
	}{
		{"nonoverlap_w8", 64, 8, 19},
		{"nonoverlap_w4", 40, 4, 0x7fffffff}, // unsigned wrap / high-bit test
		{"overlap_w2_fallback", 40, 2, 11},   // runtime overlap guard -> scalar!
		{"small_count", 10, 4, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := minPlusBackwardFixture(t, tc.count, tc.weight, tc.val)
			minPlusBranchLoopEnabled = false
			want, wantMem, errOff, _ := runFloatMapMemoryWith(t, m, nil, initial, "minplus-branch-vector")
			minPlusBranchLoopEnabled = true
			got, gotMem, errOn, hits := runFloatMapMemoryWith(t, m, nil, initial, "minplus-branch-vector")
			if got != want || !bytes.Equal(gotMem, wantMem) || fmt.Sprint(errOn) != fmt.Sprint(errOff) {
				t.Fatalf("mismatch got=%#x err=%v want=%#x err=%v", got, errOn, want, errOff)
			}
			if diagnosticsEnabled && hits == 0 {
				t.Fatalf("expected minplus-branch-vector hit")
			}
		})
	}
}

func pureLaneLoadFixture(t testing.TB, ptrStart, count, step uint32) *wasm.Module {
	// local 0 = ptr (step 4 or 8), local 1 = rem (countdown), local 2 = sum, local 3 = tmp
	body := []byte{1, 4, 0x7f}
	c := func(v uint32) { body = append(body, 0x41); body = append(body, wasmtest.SLEB32(int32(v))...) }
	c(ptrStart)
	body = append(body, 0x21, 0)
	c(count)
	body = append(body, 0x21, 1)
	c(0)
	body = append(body, 0x21, 2)
	body = append(body, 0x03, 0x40) // loop
	// tmp = mem[ptr]
	body = append(body, 0x20, 0, 0x28, 2, 0, 0x22, 3)
	// sum += (tmp * 3) / ((tmp & 15) + 1)
	c(3)
	body = append(body, 0x6c, 0x20, 3)
	c(15)
	body = append(body, 0x71)
	c(1)
	body = append(body, 0x6a, 0x6e) // div_u with proven divisor in [1, 16]
	body = append(body, 0x20, 2, 0x6a, 0x21, 2)
	body = append(body, 0x20, 0)
	c(step)
	body = append(body, 0x6a, 0x21, 0)
	body = append(body, 0x20, 1)
	c(0xffffffff)
	body = append(body, 0x6a, 0x22, 1, 0x0d, 0, 0x0b)
	body = append(body, 0x20, 2, 0x0b)
	return modMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestPureLaneLoadAndVarDivExactAndTraps(t *testing.T) {
	old := pureLaneLoopEnabled
	defer func() { pureLaneLoopEnabled = old }()

	initial := make([]byte, 65536)
	for i := 0; i < 16384; i++ {
		binary.LittleEndian.PutUint32(initial[i*4:], uint32(i*0x9e3779b1+17))
	}
	for _, tc := range []struct {
		name             string
		start, cnt, step uint32
	}{
		{"step4_short3", 256, 3, 4},
		{"step4_exact16", 256, 16, 4},
		{"step4_odd37", 256, 37, 4},
		{"step8_odd29", 256, 29, 8},
		{"step4_oob_trap", 65500, 16, 4},
		{"step8_oob_trap", 65480, 16, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := pureLaneLoadFixture(t, tc.start, tc.cnt, tc.step)
			pureLaneLoopEnabled = false
			want, _, errOff, _ := runFloatMapMemoryWith(t, m, nil, initial, "pure-lane-load-vector")
			pureLaneLoopEnabled = true
			got, _, errOn, hits := runFloatMapMemoryWith(t, m, nil, initial, "pure-lane-load-vector")
			if got != want || fmt.Sprint(errOn) != fmt.Sprint(errOff) {
				t.Fatalf("mismatch got=%#x err=%v want=%#x err=%v", got, errOn, want, errOff)
			}
			if diagnosticsEnabled && hits == 0 {
				t.Fatalf("expected pure-lane-load-vector hit")
			}
		})
	}
}
