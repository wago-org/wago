// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && riscv64 && !tinygo && !wago_target_tinygo

package riscv64

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func rvUleb32(v uint32) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		out = append(out, b)
		if v == 0 {
			return out
		}
	}
}

func rvModMem(t testing.TB, pages uint32, params, results []wasm.ValType, body []byte) *wasm.Module {
	t.Helper()
	var sections [][]byte
	sections = append(sections, wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(params, results))))
	sections = append(sections, wasmtest.Section(3, []byte{1, 0}))
	if pages > 0 {
		sections = append(sections, wasmtest.Section(5, wasmtest.Vec([]byte{0x00, byte(pages)})))
	}
	sections = append(sections, wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("f", 0, 0))))
	codeEntry := append(rvUleb32(uint32(len(body))), body...)
	sections = append(sections, wasmtest.Section(10, wasmtest.Vec(codeEntry)))
	raw := wasmtest.Module(sections...)
	decoded, err := wasm.DecodeModuleByteBackedWithLimits(raw, wasm.ValidationFeatures{}, wasm.DecodeLimits{})
	if err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	return decoded.Module
}

func runRV64Fixture(t *testing.T, m *wasm.Module, pages uint32, initial []byte, argsVals []uint64, interruptible bool) (uint64, []byte, int, error) {
	t.Helper()
	c, err := CompileModuleWith(m, CompileOptions{
		Interruptible:     interruptible,
		InvocationContext: true,
		DeferCodeMapping:  true,
	})
	if err != nil {
		t.Fatalf("CompileModuleWith: %v", err)
	}
	codeLen := len(c.Code)
	mapping, entry, err := coreruntime.MapCode(c.Code)
	if err != nil {
		t.Fatalf("MapCode: %v", err)
	}
	defer coreruntime.Unmap(mapping)

	e, err := coreruntime.NewEngineWithStackBytes(coreruntime.MinNativeStackBytes)
	if err != nil {
		t.Fatalf("NewEngineWithStackBytes: %v", err)
	}
	defer e.Close()

	j, err := coreruntime.NewJobMemory(int(pages) * 65536)
	if err != nil {
		t.Fatalf("NewJobMemory: %v", err)
	}
	defer j.Close()

	if pages > 0 && len(initial) > 0 {
		copy(j.CurrentBytes(), initial)
	}

	arena, err := coreruntime.NewArena(4096)
	if err != nil {
		t.Fatalf("NewArena: %v", err)
	}
	defer arena.Close()

	argBytes := len(argsVals) * 8
	if argBytes == 0 {
		argBytes = 8
	}
	args := arena.Alloc(argBytes)
	for i, v := range argsVals {
		binary.LittleEndian.PutUint64(args[i*8:], v)
	}
	results := arena.Alloc(8)
	trap := arena.Alloc(coreruntime.TrapBufferBytes)
	if err := j.BindTrapCell(trap); err != nil {
		t.Fatalf("BindTrapCell: %v", err)
	}
	j.SetStackFence(e.StackLimit())
	j.SetRV64InvocationView(e.RV64InvocationViewPointer())

	callErr := e.CallPrepared(entry, args, j.LinMemBase(), trap, results)
	var memCopy []byte
	if pages > 0 {
		memCopy = bytes.Clone(j.CurrentBytes())
	}
	return binary.LittleEndian.Uint64(results), memCopy, codeLen, callErr
}

func newtonSqrtFixtureRV64(t testing.TB, steps int, returnPrevLocal bool) *wasm.Module {
	body := []byte{1, 1, 0x7c}
	half := make([]byte, 8)
	binary.LittleEndian.PutUint64(half, rvF64HalfBits)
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
	return rvModMem(t, 0, []wasm.ValType{wasm.F64, wasm.F64}, []wasm.ValType{wasm.F64}, body)
}

func TestNewtonSqrtFoldBitExactRV64(t *testing.T) {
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
			m := newtonSqrtFixtureRV64(t, steps, returnPrev)
			newtonSqrtFoldEnabled = false
			cOff, err := CompileModuleWith(m, CompileOptions{Interruptible: true, InvocationContext: true, DeferCodeMapping: true})
			if err != nil {
				t.Fatalf("compile off steps=%d prev=%v: %v", steps, returnPrev, err)
			}
			newtonSqrtFoldEnabled = true
			cOn, err := CompileModuleWith(m, CompileOptions{Interruptible: true, InvocationContext: true, DeferCodeMapping: true})
			if err != nil {
				t.Fatalf("compile on steps=%d prev=%v: %v", steps, returnPrev, err)
			}
			if bytes.Equal(cOff.Code, cOn.Code) {
				t.Fatalf("expected newton sqrt fold to change emitted code for steps=%d prev=%v", steps, returnPrev)
			}
			for _, tc := range cases {
				args := []uint64{math.Float64bits(tc.x), math.Float64bits(tc.y0)}
				newtonSqrtFoldEnabled = false
				want, _, _, errOff := runRV64Fixture(t, m, 0, nil, args, true)
				newtonSqrtFoldEnabled = true
				got, _, _, errOn := runRV64Fixture(t, m, 0, nil, args, true)
				if errOff != nil || errOn != nil {
					t.Fatalf("unexpected trap steps=%d prev=%v x=%g y0=%g: off=%v on=%v", steps, returnPrev, tc.x, tc.y0, errOff, errOn)
				}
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

func byteXorMaskFixtureRV64(t testing.TB, bufAddr, keyAddr, length uint32) *wasm.Module {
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
	return rvModMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestByteXorMaskLoopRV64(t *testing.T) {
	old := rvByteXorMaskEnabled
	defer func() { rvByteXorMaskEnabled = old }()

	initial := make([]byte, 65536)
	for i := range initial {
		initial[i] = byte(i*37 + 11)
	}
	for _, tc := range []struct {
		name             string
		buf, key, length uint32
	}{
		{"short", 1024, 64, 7},
		{"aligned64", 1024, 64, 64},
		{"odd127", 1025, 64, 127},
		{"long320", 1024, 68, 320},
		{"unaligned_key", 1024, 65, 128},
		{"aliasing_inside", 64, 80, 128},
		{"aliasing_same", 64, 64, 128},
		{"oob_trap", 65500, 64, 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := byteXorMaskFixtureRV64(t, tc.buf, tc.key, tc.length)
			rvByteXorMaskEnabled = false
			want, wantMem, lenOff, errOff := runRV64Fixture(t, m, 1, initial, nil, true)
			rvByteXorMaskEnabled = true
			got, gotMem, lenOn, errOn := runRV64Fixture(t, m, 1, initial, nil, true)
			if uint32(got) != uint32(want) || !bytes.Equal(gotMem, wantMem) || fmt.Sprint(errOn) != fmt.Sprint(errOff) {
				t.Fatalf("mismatch got=%#x err=%v want=%#x err=%v", uint32(got), errOn, uint32(want), errOff)
			}
			if lenOn <= lenOff {
				t.Fatalf("expected byte-xor preheader emission: lenOn=%d <= lenOff=%d", lenOn, lenOff)
			}
		})
	}
}

func constFillFixtureRV64(t testing.TB, dest, count, val uint32) *wasm.Module {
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
	return rvModMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestConstFillLoopRV64(t *testing.T) {
	old := rvConstFillEnabled
	defer func() { rvConstFillEnabled = old }()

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
			m := constFillFixtureRV64(t, tc.dest, tc.count, tc.val)
			rvConstFillEnabled = false
			want, wantMem, lenOff, errOff := runRV64Fixture(t, m, 1, initial, nil, true)
			rvConstFillEnabled = true
			got, gotMem, lenOn, errOn := runRV64Fixture(t, m, 1, initial, nil, true)
			if uint32(got) != uint32(want) || !bytes.Equal(gotMem, wantMem) || fmt.Sprint(errOn) != fmt.Sprint(errOff) {
				t.Fatalf("mismatch got=%#x err=%v want=%#x err=%v", uint32(got), errOn, uint32(want), errOff)
			}
			if lenOn <= lenOff {
				t.Fatalf("expected const-fill preheader emission: lenOn=%d <= lenOff=%d", lenOn, lenOff)
			}
		})
	}
}

func floatDotFixtureRV64(t testing.TB, baseA, baseB, count uint32, sub bool) *wasm.Module {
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
	return rvModMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestFloatDotLoopRV64(t *testing.T) {
	old := rvFloatDotEnabled
	defer func() { rvFloatDotEnabled = old }()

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
			{"unaligned", 1028, 32},
			{"oob_trap", 65400, 32},
		} {
			t.Run(fmt.Sprintf("sub=%v/%s", sub, tc.name), func(t *testing.T) {
				m := floatDotFixtureRV64(t, tc.baseA, 4096, tc.cnt, sub)
				rvFloatDotEnabled = false
				want, _, lenOff, errOff := runRV64Fixture(t, m, 1, initial, nil, true)
				rvFloatDotEnabled = true
				got, _, lenOn, errOn := runRV64Fixture(t, m, 1, initial, nil, true)
				if uint32(got) != uint32(want) || fmt.Sprint(errOn) != fmt.Sprint(errOff) {
					t.Fatalf("mismatch got=%#x err=%v want=%#x err=%v", uint32(got), errOn, uint32(want), errOff)
				}
				if lenOn <= lenOff {
					t.Fatalf("expected float-dot preheader emission: lenOn=%d <= lenOff=%d", lenOn, lenOff)
				}
			})
		}
	}
}

func minPlusBackwardFixtureRV64(t testing.TB, count, weightWords, val uint32) *wasm.Module {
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
	return rvModMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestMinPlusBranchLoopRV64(t *testing.T) {
	old := rvMinPlusBranchEnabled
	defer func() { rvMinPlusBranchEnabled = old }()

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
			m := minPlusBackwardFixtureRV64(t, tc.count, tc.weight, tc.val)
			rvMinPlusBranchEnabled = false
			want, wantMem, lenOff, errOff := runRV64Fixture(t, m, 1, initial, nil, true)
			rvMinPlusBranchEnabled = true
			got, gotMem, lenOn, errOn := runRV64Fixture(t, m, 1, initial, nil, true)
			if uint32(got) != uint32(want) || !bytes.Equal(gotMem, wantMem) || fmt.Sprint(errOn) != fmt.Sprint(errOff) {
				t.Fatalf("mismatch got=%#x err=%v want=%#x err=%v", uint32(got), errOn, uint32(want), errOff)
			}
			if lenOn <= lenOff {
				t.Fatalf("expected minplus-branch preheader emission: lenOn=%d <= lenOff=%d", lenOn, lenOff)
			}
		})
	}
}

func pureLaneLoadFixtureRV64(t testing.TB, ptrStart, count, step uint32) *wasm.Module {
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
	return rvModMem(t, 1, nil, []wasm.ValType{wasm.I32}, body)
}

func TestPureLaneLoopRV64(t *testing.T) {
	old := rvPureLaneEnabled
	defer func() { rvPureLaneEnabled = old }()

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
		{"step4_unaligned", 258, 24, 4},
		{"step4_oob_trap", 65500, 16, 4},
		{"step8_oob_trap", 65480, 16, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := pureLaneLoadFixtureRV64(t, tc.start, tc.cnt, tc.step)
			rvPureLaneEnabled = false
			want, _, lenOff, errOff := runRV64Fixture(t, m, 1, initial, nil, true)
			rvPureLaneEnabled = true
			got, _, lenOn, errOn := runRV64Fixture(t, m, 1, initial, nil, true)
			if uint32(got) != uint32(want) || fmt.Sprint(errOn) != fmt.Sprint(errOff) {
				t.Fatalf("mismatch got=%#x err=%v want=%#x err=%v", uint32(got), errOn, uint32(want), errOff)
			}
			if lenOn <= lenOff {
				t.Fatalf("expected pure-lane preheader emission: lenOn=%d <= lenOff=%d", lenOn, lenOff)
			}
		})
	}
}
