// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (darwin || linux) && arm64 && !wago_standalone && !wago_standalone_generator && (!tinygo || !wago_minimal)

package wago

import "testing"

func tierUpSec(id byte, body []byte) []byte {
	out := []byte{id}
	n := len(body)
	for {
		b := byte(n & 0x7f)
		n >>= 7
		if n != 0 {
			b |= 0x80
		}
		out = append(out, b)
		if n == 0 {
			break
		}
	}
	return append(out, body...)
}

func tierUpFuncBody(locals []byte, code []byte) []byte {
	body := append([]byte(nil), locals...)
	body = append(body, code...)
	out := []byte{}
	n := len(body)
	for {
		b := byte(n & 0x7f)
		n >>= 7
		if n != 0 {
			b |= 0x80
		}
		out = append(out, b)
		if n == 0 {
			break
		}
	}
	return append(out, body...)
}

func TestTierUpMonomorphicICAndFallback(t *testing.T) {
	if !tierUpCompilationSupported {
		t.Skip("tier-up compilation not supported on this target")
	}
	// Module with 4-entry immutable table 0 of identical (i32)->i32 signature
	// so static closed-table PIC (>2 targets) does not apply, exercising T0
	// runtime call_indirect IC recording -> T3 guarded devirtualization + fallback.
	typeSec := tierUpSec(1, []byte{
		2,                      // 2 types
		0x60, 1, 0x7f, 1, 0x7f, // type 0: (i32) -> i32
		0x60, 2, 0x7f, 0x7f, 1, 0x7f, // type 1: (i32, i32) -> i32
	})
	funcSec := tierUpSec(3, []byte{
		5,          // 5 funcs
		0, 0, 0, 0, // funcs 0..3: type 0
		1, // func 4: type 1
	})
	tableSec := tierUpSec(4, []byte{
		1,          // 1 table
		0x70,       // funcref
		0x01, 4, 4, // min=4, max=4
	})
	expName := []byte("dispatch")
	expBody := append([]byte{1, byte(len(expName))}, expName...)
	expBody = append(expBody, 0x00, 4) // func 4
	exportSec := tierUpSec(7, expBody)
	elemSec := tierUpSec(9, []byte{
		1,          // 1 active elem
		0,          // table 0
		0x41, 0, 0x0b, // i32.const 0; end
		4, 0, 1, 2, 3, // funcs 0..3
	})
	codeBody := []byte{5} // 5 bodies
	for k := byte(0); k < 4; k++ {
		codeBody = append(codeBody, tierUpFuncBody([]byte{0}, []byte{
			0x20, 0x00, // local.get 0
			0x41, (k + 1) * 10, // i32.const (k+1)*10
			0x6a, // i32.add
			0x0b, // end
		})...)
	}
	// func 4: (param slot i32, n i32) (result i32) (local acc i32, i i32)
	codeBody = append(codeBody, tierUpFuncBody([]byte{1, 2, 0x7f}, []byte{
		0x03, 0x40, // loop
		0x20, 0x03, // local.get i
		0x20, 0x01, // local.get n
		0x48,       // i32.lt_s
		0x04, 0x40, // if
		0x20, 0x02, // local.get acc
		0x20, 0x00, // local.get slot
		0x11, 0x00, 0x00, // call_indirect (type 0) (table 0)
		0x21, 0x02, // local.set acc
		0x20, 0x03, // local.get i
		0x41, 0x01, // i32.const 1
		0x6a,       // i32.add
		0x21, 0x03, // local.set i
		0x0c, 0x01, // br 1 (loop)
		0x0b,       // end if
		0x0b,       // end loop
		0x20, 0x02, // local.get acc
		0x0b, // end func
	})...)
	codeSec := tierUpSec(10, codeBody)

	wasmBytes := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	wasmBytes = append(wasmBytes, typeSec...)
	wasmBytes = append(wasmBytes, funcSec...)
	wasmBytes = append(wasmBytes, tableSec...)
	wasmBytes = append(wasmBytes, exportSec...)
	wasmBytes = append(wasmBytes, elemSec...)
	wasmBytes = append(wasmBytes, codeSec...)

	c, err := CompileWithConfig(NewRuntimeConfig().WithTierUp(true), wasmBytes)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer c.Close()

	inst, err := Instantiate(c)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	// Call #1 runs in T0 and records monomorphic IC slot=1 (+20 per iter).
	// Call #2 triggers tier-up to T3 with guarded IC for slot=1.
	// Call #3 runs T3 guarded fast path for slot=1.
	for iter := 1; iter <= 3; iter++ {
		res, err := inst.Invoke("dispatch", uint64(1), uint64(5))
		if err != nil {
			t.Fatalf("call #%d (slot=1): %v", iter, err)
		}
		if got := uint32(res[0]); got != 100 {
			t.Fatalf("call #%d (slot=1): got %d, want 100", iter, got)
		}
	}
	// Call #4 exercises the T3 IC miss fallback (slot=3, +40 per iter).
	res, err := inst.Invoke("dispatch", uint64(3), uint64(5))
	if err != nil {
		t.Fatalf("call #4 (slot=3 fallback): %v", err)
	}
	if got := uint32(res[0]); got != 200 {
		t.Fatalf("call #4 (slot=3 fallback): got %d, want 200", got)
	}
}

func TestOptimizationLevelModes(t *testing.T) {
	// Sum 1..n in a loop so all tiers (T0, T1, T2, T3) execute a real loop body.
	typeSec := tierUpSec(1, []byte{1, 0x60, 1, 0x7f, 1, 0x7f})
	funcSec := tierUpSec(3, []byte{1, 0})
	expName := []byte("sum")
	expBody := append([]byte{1, byte(len(expName))}, expName...)
	expBody = append(expBody, 0x00, 0)
	exportSec := tierUpSec(7, expBody)
	// (param n i32) (result i32) (local acc i32, i i32)
	codeSec := tierUpSec(10, append([]byte{1}, tierUpFuncBody([]byte{1, 2, 0x7f}, []byte{
		0x03, 0x40, // loop
		0x20, 0x02, // local.get i
		0x20, 0x00, // local.get n
		0x4c,       // i32.le_s
		0x04, 0x40, // if
		0x20, 0x01, // local.get acc
		0x20, 0x02, // local.get i
		0x6a,       // i32.add
		0x21, 0x01, // local.set acc
		0x20, 0x02, // local.get i
		0x41, 0x01, // i32.const 1
		0x6a,       // i32.add
		0x21, 0x02, // local.set i
		0x0c, 0x01, // br 1
		0x0b,       // end if
		0x0b,       // end loop
		0x20, 0x01, // local.get acc
		0x0b,
	})...))
	wasmBytes := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	wasmBytes = append(wasmBytes, typeSec...)
	wasmBytes = append(wasmBytes, funcSec...)
	wasmBytes = append(wasmBytes, exportSec...)
	wasmBytes = append(wasmBytes, codeSec...)

	levels := []OptLevel{OptAuto, OptNone, OptFastCompile, OptBalanced, OptMaxSpeed}
	for _, lvl := range levels {
		for _, mode := range []string{"eager", "lazy", "tierup"} {
			t.Run(lvl.String()+"/"+mode, func(t *testing.T) {
				cfg := NewRuntimeConfig().WithOptLevel(lvl)
				switch mode {
				case "lazy":
					cfg = cfg.WithLazyCompilation(true)
				case "tierup":
					cfg = cfg.WithTierUp(true)
				}
				if cfg.OptLevel() != lvl {
					t.Fatalf("OptLevel() = %v, want %v", cfg.OptLevel(), lvl)
				}
				c, err := CompileWithConfig(cfg, wasmBytes)
				if err != nil {
					t.Fatalf("Compile: %v", err)
				}
				defer c.Close()
				inst, err := Instantiate(c)
				if err != nil {
					t.Fatalf("Instantiate: %v", err)
				}
				defer inst.Close()
				for call := 0; call < 3; call++ {
					res, err := inst.Invoke("sum", uint64(100))
					if err != nil {
						t.Fatalf("call %d: %v", call, err)
					}
					if got := uint32(res[0]); got != 5050 {
						t.Fatalf("call %d: got %d, want 5050", call, got)
					}
				}
			})
		}
	}

	if err := NewRuntimeConfig().WithOptLevel(OptLevel(99)).Validate(); err == nil {
		t.Fatal("expected invalid optimization level to fail Validate()")
	}
}
