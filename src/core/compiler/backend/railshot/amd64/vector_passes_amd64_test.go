// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (linux || darwin) && amd64

package amd64

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func runMemVectorWith(t *testing.T, m *wasm.Module, initial []byte, counter string) (uint32, []byte, error, int) {
	t.Helper()
	var opts CompileOptions
	var st ModuleStats
	if diagnosticsEnabled {
		opts.Stats = &st
	}
	res, mem, err := runMemAmd64WithOptions(t, m, opts, func(dst []byte) {
		copy(dst, initial)
	})
	hits := 0
	if diagnosticsEnabled && len(st.Funcs) > 0 && st.Funcs[0] != nil {
		hits = st.Funcs[0].Peephole[counter]
	}
	return uint32(res), mem, err, hits
}

func newtonSqrtFixtureAMD64(t testing.TB, steps int, returnPrevLocal bool) *wasm.Module {
	body := []byte{1, 1, 0x7c}
	half := make([]byte, 8)
	binary.LittleEndian.PutUint64(half, f64HalfBits)
	body = append(body, 0x20, 1)
	for k := 0; k < steps; k++ {
		body = append(body, 0x22, 2)
		body = append(body, 0x20, 0)
		body = append(body, 0x20, 2)
		body = append(body, 0xa3)
		body = append(body, 0xa0)
		body = append(body, 0x44)
		body = append(body, half...)
		body = append(body, 0xa2)
	}
	if returnPrevLocal {
		body = append(body, 0x1a, 0x20, 2)
	}
	body = append(body, 0x0b)
	return modMem(t, 0, []wasm.ValType{wasm.F64, wasm.F64}, []wasm.ValType{wasm.F64}, body)
}

func TestNewtonSqrtFoldBitExactAMD64(t *testing.T) {
	old := newtonSqrtFoldEnabled
	defer func() { newtonSqrtFoldEnabled = old }()

	cases := []struct{ x, y0 float64 }{
		{0.25, 1.0}, {1.0, 1.0}, {2.0, 1.0}, {3.0, 1.5}, {4.0, 2.0}, {100.0, 50.0},
		{1e-7, 1.0}, {1e7, 5e6}, {math.Pi, math.Pi * 0.5},
		{math.Nextafter(1.0, 2.0), 1.0}, {math.Nextafter(2.0, 0.0), 1.0},
		{math.Float64frombits(0x3ff0000000000003), 1.0},
		{math.Float64frombits(0x3fefffffffffffff), 1.0},
		{math.Ldexp(1.0, -28), 1.0}, {math.Ldexp(1.0, 28), math.Ldexp(1.0, 27)},
		{math.Ldexp(1.0, -29), 1.0}, {math.Ldexp(1.0, 29), math.Ldexp(1.0, 28)},
		{1e-200, 1.0}, {1e200, 5e199}, {math.SmallestNonzeroFloat64, 1.0}, {math.MaxFloat64, 1e154},
		{0.0, 1.0}, {math.Copysign(0.0, -1.0), 1.0}, {-1.0, 1.0}, {-4.0, 1.0},
		{math.Inf(1), 1.0}, {math.Inf(-1), 1.0}, {math.NaN(), 1.0},
		{2.0, 1e-100}, {2.0, 1e100}, {2.0, -1.0}, {2.0, 0.0}, {2.0, math.Inf(1)}, {2.0, math.NaN()},
	}

	for _, steps := range []int{6, 24} {
		for _, returnPrev := range []bool{false, true} {
			m := newtonSqrtFixtureAMD64(t, steps, returnPrev)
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
				want := runAmd64u(t, m, xb, yb)
				newtonSqrtFoldEnabled = true
				got := runAmd64u(t, m, xb, yb)
				if math.IsNaN(math.Float64frombits(want)) && math.IsNaN(math.Float64frombits(got)) {
					continue
				}
				if got != want {
					t.Fatalf("steps=%d prev=%v x=%g y0=%g: got %#x, want %#x", steps, returnPrev, tc.x, tc.y0, got, want)
				}
			}
		}
	}
}

func byteXorMaskFixtureAMD64(t testing.TB, bufAddr, keyAddr, length uint32) *wasm.Module {
	body := []byte{1, 1, 0x7f}
	c := func(v uint32) { body = append(body, 0x41); body = append(body, wasmtest.SLEB32(int32(v))...) }
	c(0)
	body = append(body, 0x21, 0)
	body = append(body, 0x03, 0x40)
	body = append(body, 0x20, 0)
	c(bufAddr)
	body = append(body, 0x6a, 0x20, 0)
	c(bufAddr)
	body = append(body, 0x6a, 0x2d, 0, 0, 0x20, 0)
	c(3)
	body = append(body, 0x71)
	c(keyAddr)
	body = append(body, 0x6a, 0x2d, 0, 0, 0x73, 0x3a, 0, 0)
	body = append(body, 0x20, 0)
	c(1)
	body = append(body, 0x6a, 0x22, 0)
	c(length)
	body = append(body, 0x47, 0x0d, 0, 0x0b, 0x20, 0, 0x0b)
	return modMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestByteXorMaskLoopAMD64(t *testing.T) {
	old := byteXorMaskEnabled
	defer func() { byteXorMaskEnabled = old }()

	initial := make([]byte, 65536)
	for i := range initial {
		initial[i] = byte(i*37 + 11)
	}
	for _, tc := range []struct {
		name             string
		buf, key, length uint32
	}{
		{"short", 1024, 64, 7},
		{"exact16", 1024, 64, 16},
		{"odd63", 1025, 64, 63},
		{"long257", 1027, 68, 257},
		{"aliasing_inside", 64, 80, 128},
		{"aliasing_same", 64, 64, 128},
		{"oob_trap", 65500, 64, 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := byteXorMaskFixtureAMD64(t, tc.buf, tc.key, tc.length)
			byteXorMaskEnabled = false
			want, wantMem, errOff, _ := runMemVectorWith(t, m, initial, "byte-xor-mask-vector")
			byteXorMaskEnabled = true
			got, gotMem, errOn, hits := runMemVectorWith(t, m, initial, "byte-xor-mask-vector")
			if got != want || !bytes.Equal(gotMem, wantMem) || fmt.Sprint(errOn) != fmt.Sprint(errOff) {
				t.Fatalf("mismatch got=%#x err=%v want=%#x err=%v", got, errOn, want, errOff)
			}
			if diagnosticsEnabled && hits == 0 {
				t.Fatalf("expected byte-xor-mask-vector hit")
			}
		})
	}
}

func constFillFixtureAMD64(t testing.TB, dest, count, val uint32) *wasm.Module {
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
	c(0xffffffff)
	body = append(body, 0x6a, 0x22, 1, 0x0d, 0, 0x0b, 0x20, 0, 0x0b)
	return modMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestConstFillLoopAMD64(t *testing.T) {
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
			m := constFillFixtureAMD64(t, tc.dest, tc.count, tc.val)
			constFillLoopEnabled = false
			want, wantMem, errOff, _ := runMemVectorWith(t, m, initial, "const-fill-vector")
			constFillLoopEnabled = true
			got, gotMem, errOn, hits := runMemVectorWith(t, m, initial, "const-fill-vector")
			if got != want || !bytes.Equal(gotMem, wantMem) || fmt.Sprint(errOn) != fmt.Sprint(errOff) {
				t.Fatalf("mismatch got=%#x err=%v want=%#x err=%v", got, errOn, want, errOff)
			}
			if diagnosticsEnabled && hits == 0 {
				t.Fatalf("expected const-fill-vector hit")
			}
		})
	}
}

func floatDotFixtureAMD64(t testing.TB, baseA, baseB, count uint32, sub bool) *wasm.Module {
	body := []byte{2, 3, 0x7f, 1, 0x7c}
	c := func(v uint32) { body = append(body, 0x41); body = append(body, wasmtest.SLEB32(int32(v))...) }
	c(0)
	body = append(body, 0x21, 0)
	c(count * 8)
	body = append(body, 0x21, 1)
	c(baseA)
	body = append(body, 0x21, 2)
	body = append(body, 0x44, 0, 0, 0, 0, 0, 0, 0xf0, 0x3f, 0x21, 3)
	accOp := byte(0xa0)
	if sub {
		accOp = 0xa1
	}
	body = append(body, 0x03, 0x40, 0x20, 3)
	for k := uint32(0); k < 4; k++ {
		body = append(body, 0x20, 2, 0x20, 0, 0x6a)
		if k > 0 {
			c(k * 8)
			body = append(body, 0x6a)
		}
		body = append(body, 0x2b, 3, 0, 0x20, 0)
		c(baseB + k*8)
		body = append(body, 0x6a, 0x2b, 3, 0, 0xa2, accOp)
	}
	body = append(body, 0x21, 3, 0x20, 1, 0x20, 0)
	c(32)
	body = append(body, 0x6a, 0x22, 0, 0x47, 0x0d, 0, 0x0b)
	body = append(body, 0x20, 3, 0xbd, 0x20, 3, 0xbd, 0x42, 32, 0x88, 0x85, 0xa7, 0x0b)
	return modMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestFloatDotLoopAMD64(t *testing.T) {
	old := floatDotLoopEnabled
	defer func() { floatDotLoopEnabled = old }()

	initial := make([]byte, 65536)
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
				m := floatDotFixtureAMD64(t, tc.baseA, 4096, tc.cnt, sub)
				floatDotLoopEnabled = false
				want, _, errOff, _ := runMemVectorWith(t, m, initial, "float-dot-vector")
				floatDotLoopEnabled = true
				got, _, errOn, hits := runMemVectorWith(t, m, initial, "float-dot-vector")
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

func minPlusBackwardFixtureAMD64(t testing.TB, count, weightWords, val uint32) *wasm.Module {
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

	body = append(body, 0x03, 0x40)
	body = append(body, 0x02, 0x40, 0x20, 0, 0x20, 2, 0x20, 1, 0x6a, 0x22, 4)
	c(1024)
	body = append(body, 0x6a, 0x28, 2, 0, 0x6a, 0x22, 5, 0x20, 1)
	c(1024)
	body = append(body, 0x6a, 0x22, 6, 0x28, 2, 0, 0x4d, 0x0d, 0, 0x20, 6, 0x20, 5, 0x36, 2, 0, 0x0b)
	body = append(body, 0x02, 0x40, 0x20, 0, 0x20, 4)
	c(1020)
	body = append(body, 0x6a, 0x28, 2, 0, 0x6a, 0x22, 4, 0x20, 1)
	c(1020)
	body = append(body, 0x6a, 0x22, 5, 0x28, 2, 0, 0x4d, 0x0d, 0, 0x20, 5, 0x20, 4, 0x36, 2, 0, 0x0b)
	body = append(body, 0x20, 3, 0x20, 1)
	c(0xfffffff8)
	body = append(body, 0x6a, 0x22, 1, 0x6a, 0x0d, 0, 0x0b, 0x20, 1, 0x0b)
	return modMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestMinPlusBranchLoopAMD64(t *testing.T) {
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
		{"nonoverlap_w4", 40, 4, 0x7fffffff},
		{"overlap_w2_fallback", 40, 2, 11},
		{"small_count", 10, 4, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := minPlusBackwardFixtureAMD64(t, tc.count, tc.weight, tc.val)
			minPlusBranchLoopEnabled = false
			want, wantMem, errOff, _ := runMemVectorWith(t, m, initial, "minplus-branch-vector")
			minPlusBranchLoopEnabled = true
			got, gotMem, errOn, hits := runMemVectorWith(t, m, initial, "minplus-branch-vector")
			if got != want || !bytes.Equal(gotMem, wantMem) || fmt.Sprint(errOn) != fmt.Sprint(errOff) {
				t.Fatalf("mismatch got=%#x err=%v want=%#x err=%v", got, errOn, want, errOff)
			}
			if diagnosticsEnabled && hits == 0 {
				t.Fatalf("expected minplus-branch-vector hit")
			}
		})
	}
}

func pureLaneLoadFixtureAMD64(t testing.TB, ptrStart, count, step uint32) *wasm.Module {
	body := []byte{1, 4, 0x7f}
	c := func(v uint32) { body = append(body, 0x41); body = append(body, wasmtest.SLEB32(int32(v))...) }
	c(ptrStart)
	body = append(body, 0x21, 0)
	c(count)
	body = append(body, 0x21, 1)
	c(0)
	body = append(body, 0x21, 2)
	body = append(body, 0x03, 0x40)
	body = append(body, 0x20, 0, 0x28, 2, 0, 0x22, 3)
	c(3)
	body = append(body, 0x6c, 0x20, 3)
	c(15)
	body = append(body, 0x71)
	c(1)
	body = append(body, 0x6a, 0x6e)
	body = append(body, 0x20, 2, 0x6a, 0x21, 2)
	body = append(body, 0x20, 0)
	c(step)
	body = append(body, 0x6a, 0x21, 0, 0x20, 1)
	c(0xffffffff)
	body = append(body, 0x6a, 0x22, 1, 0x0d, 0, 0x0b, 0x20, 2, 0x0b)
	return modMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestPureLaneLoopAMD64(t *testing.T) {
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
			m := pureLaneLoadFixtureAMD64(t, tc.start, tc.cnt, tc.step)
			pureLaneLoopEnabled = false
			want, _, errOff, _ := runMemVectorWith(t, m, initial, "pure-lane-load-vector")
			pureLaneLoopEnabled = true
			got, _, errOn, hits := runMemVectorWith(t, m, initial, "pure-lane-load-vector")
			if got != want || fmt.Sprint(errOn) != fmt.Sprint(errOff) {
				t.Fatalf("mismatch got=%#x err=%v want=%#x err=%v", got, errOn, want, errOff)
			}
			if diagnosticsEnabled && hits == 0 {
				t.Fatalf("expected pure-lane-load-vector hit")
			}
		})
	}
}
