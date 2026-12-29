// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64 || arm64

package wago

import (
	"encoding/binary"
	"math"
	"os"
	"testing"
)

// wasmBin is a minimal self-contained Wasm 1.0 binary encoder for differential
// tier tests and fuzzing (zero external tool dependencies).
type wasmBin struct{ b []byte }

func (w *wasmBin) u32(v uint32) {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			w.b = append(w.b, c|0x80)
		} else {
			w.b = append(w.b, c)
			return
		}
	}
}

func (w *wasmBin) s32(v int32) {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && c&0x40 == 0) || (v == -1 && c&0x40 != 0) {
			w.b = append(w.b, c)
			return
		}
		w.b = append(w.b, c|0x80)
	}
}

func (w *wasmBin) section(id byte, payload []byte) {
	w.b = append(w.b, id)
	w.u32(uint32(len(payload)))
	w.b = append(w.b, payload...)
}

func buildSingleFuncWasm(params []byte, result byte, extraI32Locals uint32, memPages uint32, body []byte) []byte {
	var mod wasmBin
	mod.b = append(mod.b, 0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00)

	// Type section (1 func type)
	var ts wasmBin
	ts.u32(1)
	ts.b = append(ts.b, 0x60)
	ts.u32(uint32(len(params)))
	ts.b = append(ts.b, params...)
	if result != 0 {
		ts.u32(1)
		ts.b = append(ts.b, result)
	} else {
		ts.u32(0)
	}
	mod.section(1, ts.b)

	// Function section
	mod.section(3, []byte{1, 0})

	// Memory section (optional)
	if memPages > 0 {
		var ms wasmBin
		ms.u32(1)
		ms.b = append(ms.b, 0x00)
		ms.u32(memPages)
		mod.section(5, ms.b)
	}

	// Export section: export "f" func 0
	var es wasmBin
	es.u32(1)
	es.u32(1)
	es.b = append(es.b, 'f', 0x00, 0x00)
	mod.section(7, es.b)

	// Code section
	var fn wasmBin
	if extraI32Locals > 0 {
		fn.u32(1)
		fn.u32(extraI32Locals)
		fn.b = append(fn.b, 0x7f)
	} else {
		fn.u32(0)
	}
	fn.b = append(fn.b, body...)
	fn.b = append(fn.b, 0x0b)

	var cs wasmBin
	cs.u32(1)
	cs.u32(uint32(len(fn.b)))
	cs.b = append(cs.b, fn.b...)
	mod.section(10, cs.b)
	return mod.b
}

func runModuleWithEnv(t *testing.T, wasmBytes []byte, args []uint64, guardPages bool, disableRailIR, forceRailIR bool) (uint64, bool, error) {
	t.Helper()
	prevDisable := os.Getenv("WAGO_RAILIR_DISABLE")
	prevForce := os.Getenv("WAGO_RAILIR_FORCE_ALL")
	if disableRailIR {
		_ = os.Setenv("WAGO_RAILIR_DISABLE", "1")
	} else {
		_ = os.Setenv("WAGO_RAILIR_DISABLE", "0")
	}
	if forceRailIR {
		_ = os.Setenv("WAGO_RAILIR_FORCE_ALL", "1")
	} else {
		_ = os.Setenv("WAGO_RAILIR_FORCE_ALL", "0")
	}
	defer func() {
		_ = os.Setenv("WAGO_RAILIR_DISABLE", prevDisable)
		_ = os.Setenv("WAGO_RAILIR_FORCE_ALL", prevForce)
	}()

	cfg := NewRuntimeConfig().WithLazyCompilation(false).WithFunctionWorkers(1)
	if guardPages && GuardPageSupported() {
		cfg = cfg.WithBoundsChecks(BoundsChecksSignalsBased)
	} else {
		cfg = cfg.WithBoundsChecks(BoundsChecksExplicit)
	}
	comp, err := Compile(cfg, wasmBytes)
	if err != nil {
		return 0, false, err
	}
	defer comp.Close()
	inst, err := Instantiate(comp)
	if err != nil {
		return 0, false, err
	}
	defer inst.Close()
	res, callErr := inst.Invoke("f", args...)
	if callErr != nil {
		return 0, true, nil
	}
	if len(res) == 0 {
		return 0, false, nil
	}
	return res[0], false, nil
}

func assertTiersAgree(t *testing.T, name string, wasmBytes []byte, argSets [][]uint64) {
	t.Helper()
	boundsModes := []bool{false}
	if GuardPageSupported() {
		boundsModes = append(boundsModes, true)
	}
	for _, guard := range boundsModes {
		for _, args := range argSets {
			v1, trap1, err1 := runModuleWithEnv(t, wasmBytes, args, guard, true, false)
			if err1 != nil {
				t.Fatalf("%s (T1 guard=%v): compile/inst error: %v", name, guard, err1)
			}
			v2, trap2, err2 := runModuleWithEnv(t, wasmBytes, args, guard, false, true)
			if err2 != nil {
				t.Fatalf("%s (T2/T3 guard=%v): compile/inst error: %v", name, guard, err2)
			}
			if trap1 != trap2 {
				t.Fatalf("%s (guard=%v args=%v): trap mismatch T1=%v T2/T3=%v", name, guard, args, trap1, trap2)
			}
			if !trap1 && v1 != v2 {
				t.Fatalf("%s (guard=%v args=%v): result mismatch T1=%#x T2/T3=%#x", name, guard, args, v1, v2)
			}
		}
	}
}

// TestTierDifferentialCorrectness verifies bit-exact equivalence between T1
// (Level 1 Valent Blocks) and T2/T3 (RailIR) across tricky compiler edge cases:
// flagsOnly + fused ABS, narrow memory stores/maps, div/rem traps, br_table,
// and counted vectorizable loops.
func TestTierDifferentialCorrectness(t *testing.T) {
	// 1. Flags-only compare spanning fused ABS ((x^(x>>31))-(x>>31)) and two selects.
	// Mirrors the bwdif-bob-weaver-deinterlace miscompile pattern.
	{
		var b wasmBin
		// local 0=a, 1=b, 2=x, 3=cmp, 4=s1, 5=sh, 6=ab
		// cmp = a <s b
		b.b = append(b.b, 0x20, 0, 0x20, 1, 0x48, 0x21, 3)
		// s1 = select(a, b, cmp)
		b.b = append(b.b, 0x20, 0, 0x20, 1, 0x20, 3, 0x1b, 0x21, 4)
		// sh = x >>s 31
		b.b = append(b.b, 0x20, 2, 0x41, 31, 0x75, 0x22, 5)
		// ab = (x ^ sh) - sh
		b.b = append(b.b, 0x20, 2, 0x73, 0x20, 5, 0x6b, 0x21, 6)
		// return select(ab + s1, ab - s1, cmp)
		b.b = append(b.b, 0x20, 6, 0x20, 4, 0x6a, 0x20, 6, 0x20, 4, 0x6b, 0x20, 3, 0x1b)
		mod := buildSingleFuncWasm([]byte{0x7f, 0x7f, 0x7f}, 0x7f, 4, 0, b.b)
		assertTiersAgree(t, "flagsOnly_fused_abs", mod, [][]uint64{
			{5, 10, uint64(uint32(0xFFFFFF9C))}, // a<b, x=-100
			{10, 5, uint64(uint32(0xFFFFFF9C))}, // a>b, x=-100
			{5, 10, 42},                         // a<b, x=+42
			{10, 5, 0x80000000},                 // a>b, x=INT32_MIN
			{0, 0, 0},
		})
	}

	// 2. Narrow byte-store map loop (exercises SIMD/NEON map + narrow store path).
	{
		var b wasmBin
		// local 0=n, 1=i, 2=sum
		// loop: mem8[i] = (i * 7 + 3) ^ 0x55; i++; br_if (i <u n)
		b.b = append(b.b,
			0x03, 0x40, // loop
			0x20, 1, // addr = i
			0x20, 1, 0x41, 7, 0x6c, 0x41, 3, 0x6a, 0x41, 0xd5, 0x00, 0x73, // (i*7+3)^0x55
			0x3a, 0x00, 0x00, // i32.store8 offset=0
			0x20, 1, 0x41, 1, 0x6a, 0x22, 1, // i = i + 1
			0x20, 0, 0x49, // i <u n
			0x0d, 0x00, // br_if 0
			0x0b, // end loop
			// sum loop: i = 0; sum += mem8_u[i] * (i + 1)
			0x41, 0, 0x21, 1,
			0x03, 0x40,
			0x20, 2,
			0x20, 1, 0x2d, 0x00, 0x00, // i32.load8_u
			0x20, 1, 0x41, 1, 0x6a, 0x6c, // * (i+1)
			0x6a, 0x21, 2,
			0x20, 1, 0x41, 1, 0x6a, 0x22, 1,
			0x20, 0, 0x49, 0x0d, 0x00,
			0x0b,
			0x20, 2,
		)
		mod := buildSingleFuncWasm([]byte{0x7f}, 0x7f, 2, 1, b.b)
		assertTiersAgree(t, "narrow_store_and_reduce_loop", mod, [][]uint64{
			{1}, {7}, {16}, {33}, {128}, {257},
		})
	}

	// 3. Loop constant div/rem + signed overflow trap edge cases.
	{
		var b wasmBin
		// local 0=a, 1=b -> (a /s b) + (a %s b) + (a /s 7) + (a %u 13)
		b.b = append(b.b,
			0x20, 0, 0x20, 1, 0x6d, // div_s
			0x20, 0, 0x20, 1, 0x6f, // rem_s
			0x6a,
			0x20, 0, 0x41, 7, 0x6d, // div_s 7
			0x6a,
			0x20, 0, 0x41, 13, 0x70, // rem_u 13
			0x6a,
		)
		mod := buildSingleFuncWasm([]byte{0x7f, 0x7f}, 0x7f, 0, 0, b.b)
		assertTiersAgree(t, "divrem_and_traps", mod, [][]uint64{
			{100, 3},
			{uint64(uint32(0xFFFFFF9C)), 3},
			{0x80000000, 0xFFFFFFFF}, // INT32_MIN / -1 -> trap
			{42, 0},                  // div by 0 -> trap
		})
	}

	// 4. Float arithmetic + NaN + min/max + trunc_sat.
	{
		var b wasmBin
		// param 0: f64, param 1: f64 -> result i32 = i32.trunc_sat_f64_s(min(a+b, max(a-b, a*b)))
		b.b = append(b.b,
			0x20, 0, 0x20, 1, 0xa0, // f64.add
			0x20, 0, 0x20, 1, 0xa1, // f64.sub
			0x20, 0, 0x20, 1, 0xa2, // f64.mul
			0xa5,       // f64.max
			0xa4,       // f64.min
			0xfc, 0x02, // i32.trunc_sat_f64_s
		)
		mod := buildSingleFuncWasm([]byte{0x7c, 0x7c}, 0x7f, 0, 0, b.b)
		assertTiersAgree(t, "float_minmax_truncsat", mod, [][]uint64{
			{math.Float64bits(3.5), math.Float64bits(-2.25)},
			{math.Float64bits(math.NaN()), math.Float64bits(1.0)},
			{math.Float64bits(math.Inf(1)), math.Float64bits(math.Copysign(0, -1))},
			{math.Float64bits(1e20), math.Float64bits(2.0)},
		})
	}
}

// FuzzTierDifferential generates valid bounded Wasm 1.0 functions (locals,
// arithmetic, bitwise, compares, selects, bounded loops, and linear memory
// loads/stores) from fuzz bytes and asserts bit-exact T1 == T2/T3 agreement.
func FuzzTierDifferential(f *testing.F) {
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, uint32(7), uint32(13))
	f.Add([]byte{0xff, 0x10, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0x01, 0x22, 0x33}, uint32(0x80000001), uint32(0x7fffffff))
	f.Add([]byte{0x55, 0xaa, 0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77}, uint32(0), uint32(0xffffffff))

	binOps := []byte{
		0x6a, // i32.add
		0x6b, // i32.sub
		0x6c, // i32.mul
		0x71, // i32.and
		0x72, // i32.or
		0x73, // i32.xor
		0x74, // i32.shl
		0x75, // i32.shr_s
		0x76, // i32.shr_u
		0x77, // i32.rotl
		0x78, // i32.rotr
		0x46, // i32.eq
		0x47, // i32.ne
		0x48, // i32.lt_s
		0x49, // i32.lt_u
		0x4a, // i32.gt_s
		0x4b, // i32.gt_u
		0x4c, // i32.le_s
		0x4d, // i32.le_u
		0x4e, // i32.ge_s
		0x4f, // i32.ge_u
	}

	f.Fuzz(func(t *testing.T, prog []byte, a, b uint32) {
		if len(prog) < 4 {
			return
		}
		if len(prog) > 64 {
			prog = prog[:64]
		}
		// Locals: 0=a, 1=b, 2=c, 3=d, 4=e, 5=loopCounter
		var body wasmBin
		// Initialize locals 2..4 from params + constants.
		body.b = append(body.b, 0x20, 0, 0x20, 1, 0x6a, 0x21, 2)
		body.b = append(body.b, 0x20, 0, 0x20, 1, 0x73, 0x21, 3)
		body.b = append(body.b, 0x41, byte(prog[0]&0x3f), 0x21, 4)

		// Bounded loop (1..16 iterations) exercising loop phis, selects, mem, ALU.
		trips := int32((prog[1] & 0x0f) + 1)
		body.b = append(body.b, 0x41)
		body.s32(trips)
		body.b = append(body.b, 0x21, 5)
		body.b = append(body.b, 0x03, 0x40) // loop

		for i := 2; i+2 < len(prog); i += 3 {
			kind := prog[i] % 5
			l0 := prog[i+1] % 5
			l1 := (prog[i+1] >> 3) % 5
			dst := prog[i+2] % 5
			switch kind {
			case 0, 1: // binary op
				op := binOps[int(prog[i+2]>>3)%len(binOps)]
				body.b = append(body.b, 0x20, l0, 0x20, l1, op, 0x21, dst)
			case 2: // select
				cond := (prog[i] >> 3) % 5
				body.b = append(body.b, 0x20, l0, 0x20, l1, 0x20, cond, 0x1b, 0x21, dst)
			case 3: // memory store + load within page 0 ([0..1020])
				addrOff := uint32(prog[i+2]&0x3f) * 4
				body.b = append(body.b, 0x20, l0, 0x41)
				body.s32(0xFC)
				body.b = append(body.b, 0x71, 0x20, l1, 0x36, 0x02)
				body.u32(addrOff)
				body.b = append(body.b, 0x20, l1, 0x41)
				body.s32(0xFC)
				body.b = append(body.b, 0x71, 0x28, 0x02)
				body.u32(addrOff)
				body.b = append(body.b, 0x21, dst)
			case 4: // if/else diamond
				body.b = append(body.b, 0x20, l0, 0x04, 0x7f)
				body.b = append(body.b, 0x20, l1, 0x41, 1, 0x6a)
				body.b = append(body.b, 0x05)
				body.b = append(body.b, 0x20, l1, 0x41, 3, 0x6b)
				body.b = append(body.b, 0x0b, 0x21, dst)
			}
		}

		// Decrement counter and branch back if > 0.
		body.b = append(body.b, 0x20, 5, 0x41, 1, 0x6b, 0x22, 5, 0x0d, 0x00, 0x0b)
		// Combine all 5 locals into return value.
		body.b = append(body.b,
			0x20, 0, 0x20, 1, 0x73,
			0x20, 2, 0x6a,
			0x20, 3, 0x73,
			0x20, 4, 0x6a,
		)

		mod := buildSingleFuncWasm([]byte{0x7f, 0x7f}, 0x7f, 4, 1, body.b)
		args := []uint64{uint64(a), uint64(b)}
		// Verify both explicit bounds and guard pages when supported.
		v1, trap1, err1 := runModuleWithEnv(t, mod, args, true, true, false)
		if err1 != nil {
			t.Fatalf("T1 compile failed: %v", err1)
		}
		v2, trap2, err2 := runModuleWithEnv(t, mod, args, true, false, true)
		if err2 != nil {
			t.Fatalf("T2/T3 compile failed: %v", err2)
		}
		if trap1 != trap2 || (!trap1 && v1 != v2) {
			t.Fatalf("T1 vs T2/T3 mismatch (a=%#x b=%#x): T1=(%#x,trap=%v) T2/T3=(%#x,trap=%v)",
				a, b, v1, trap1, v2, trap2)
		}
	})
}

var _ = binary.LittleEndian
