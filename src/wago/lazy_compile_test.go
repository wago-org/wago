// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build ((darwin && (arm64 || amd64)) || (linux && (arm64 || amd64 || (riscv64 && !wago_target_tinygo)))) && !tinygo && !wago_standalone && !wago_standalone_generator && !wago_regalloccheck && !wago_profile

package wago

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

func TestLazyCompilationSelectiveAndCorrect(t *testing.T) {
	// Module with 4 functions:
	//   0: helper(x) = x + 10
	//   1: export "used"(x) = helper(x) * 2
	//   2: export "unused1"(x) = x * 3
	//   3: export "unused2"(x) = x * 5
	wasmBytes := watToWasm(t, `(module
		(func $helper (param i32) (result i32)
			local.get 0
			i32.const 10
			i32.add)
		(func (export "used") (param i32) (result i32)
			local.get 0
			call $helper
			i32.const 2
			i32.mul)
		(func (export "unused1") (param i32) (result i32)
			local.get 0
			i32.const 3
			i32.mul)
		(func (export "unused2") (param i32) (result i32)
			local.get 0
			i32.const 5
			i32.mul)
	)`)

	cfg := NewRuntimeConfig().WithLazyCompilation(true)
	c, err := Compile(cfg, wasmBytes)
	if err != nil {
		t.Fatalf("Compile(lazy): %v", err)
	}
	defer func() {
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	if c.CodeSize() != 0 || c.LazyCompiledFunctions() != 0 {
		t.Fatalf("expected 0 code / 0 funcs after lazy Compile, got %d bytes / %d funcs", c.CodeSize(), c.LazyCompiledFunctions())
	}

	in, err := Instantiate(c)
	if err != nil {
		t.Fatalf("Instantiate(lazy): %v", err)
	}
	defer in.Close()

	// Still 0 functions compiled before first call (no start, no table elements).
	if c.LazyCompiledFunctions() != 0 {
		t.Fatalf("expected 0 funcs after Instantiate, got %d", c.LazyCompiledFunctions())
	}

	got, err := in.Invoke("used", 11)
	if err != nil {
		t.Fatalf("Invoke(used): %v", err)
	}
	if len(got) != 1 || got[0] != 42 {
		t.Fatalf("used(11) = %v, want [42]", got)
	}
	if c.LazyCompiledFunctions() != 2 {
		t.Fatalf("expected exactly 2 compiled funcs (used + helper), got %d", c.LazyCompiledFunctions())
	}
	if c.CodeSize() == 0 {
		t.Fatalf("expected non-zero CodeSize after invoking used")
	}

	// Now invoke unused1 concurrently from multiple goroutines.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(v uint64) {
			defer wg.Done()
			in2, err := Instantiate(c)
			if err != nil {
				t.Errorf("concurrent Instantiate: %v", err)
				return
			}
			defer in2.Close()
			res, err := in2.Invoke("unused1", v)
			if err != nil {
				t.Errorf("concurrent Invoke(unused1): %v", err)
				return
			}
			if len(res) != 1 || res[0] != v*3 {
				t.Errorf("unused1(%d) = %v, want [%d]", v, res, v*3)
			}
		}(uint64(g + 7))
	}
	wg.Wait()

	if c.LazyCompiledFunctions() != 3 {
		t.Fatalf("expected 3 compiled funcs after unused1, got %d", c.LazyCompiledFunctions())
	}
}

func TestLazyCompilationIndirectCallAndStart(t *testing.T) {
	wasmBytes := watToWasm(t, `(module
		(type $fn (func (param i32) (result i32)))
		(table 2 funcref)
		(elem (i32.const 0) $f0 $f1)
		(global $started (mut i32) (i32.const 0))
		(func $init
			i32.const 100
			global.set $started)
		(start $init)
		(func $f0 (type $fn) (param i32) (result i32)
			local.get 0
			global.get $started
			i32.add)
		(func $f1 (type $fn) (param i32) (result i32)
			local.get 0
			i32.const 7
			i32.mul)
		(func (export "dispatch") (param i32 i32) (result i32)
			local.get 1
			local.get 0
			call_indirect (type $fn))
	)`)

	c, err := Compile(NewRuntimeConfig().WithLazyCompilation(true), wasmBytes)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer c.Close()

	in, err := Instantiate(c)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer in.Close()

	r0, err := in.Invoke("dispatch", 0, 23)
	if err != nil || len(r0) != 1 || r0[0] != 123 {
		t.Fatalf("dispatch(0, 23) = %v, err=%v, want [123]", r0, err)
	}
	r1, err := in.Invoke("dispatch", 1, 6)
	if err != nil || len(r1) != 1 || r1[0] != 42 {
		t.Fatalf("dispatch(1, 6) = %v, err=%v, want [42]", r1, err)
	}
}

func TestLazyCompilationManyFuncsWasmFyi(t *testing.T) {
	path := "/Users/work/Code/Web/wasm.fyi/corpora/wasm/micro/many-funcs.wasm"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("wasm.fyi many-funcs.wasm not present: %v", err)
	}
	cLazy, err := Compile(NewRuntimeConfig().WithLazyCompilation(true), raw)
	if err != nil {
		t.Fatalf("Compile(lazy many-funcs): %v", err)
	}
	defer cLazy.Close()

	if cLazy.CodeSize() != 0 || cLazy.LazyCompiledFunctions() != 0 {
		t.Fatalf("lazy Compile emitted eager code: %d bytes / %d funcs", cLazy.CodeSize(), cLazy.LazyCompiledFunctions())
	}

	cEager, err := Compile(NewRuntimeConfig().WithLazyCompilation(false), raw)
	if err != nil {
		t.Fatalf("Compile(eager many-funcs): %v", err)
	}
	defer cEager.Close()

	inLazy, err := Instantiate(cLazy)
	if err != nil {
		t.Fatalf("Instantiate(lazy): %v", err)
	}
	defer inLazy.Close()
	inEager, err := Instantiate(cEager)
	if err != nil {
		t.Fatalf("Instantiate(eager): %v", err)
	}
	defer inEager.Close()

	exports := cLazy.ExportedFunctions()
	if len(exports) == 0 {
		t.Fatalf("many-funcs has no exports")
	}
	// Call the first export and verify exact parity with eager execution.
	exp := exports[0]
	params, _, err := cLazy.Signature(exp)
	if err != nil {
		t.Fatalf("Signature(%s): %v", exp, err)
	}
	args := make([]uint64, len(params))
	for i := range args {
		args[i] = uint64(i + 1)
	}
	gotLazy, err := inLazy.Invoke(exp, args...)
	if err != nil {
		t.Fatalf("lazy Invoke(%s): %v", exp, err)
	}
	gotEager, err := inEager.Invoke(exp, args...)
	if err != nil {
		t.Fatalf("eager Invoke(%s): %v", exp, err)
	}
	if len(gotLazy) != len(gotEager) {
		t.Fatalf("result len mismatch: lazy=%v eager=%v", gotLazy, gotEager)
	}
	for i := range gotLazy {
		if gotLazy[i] != gotEager[i] {
			t.Fatalf("result[%d] mismatch: lazy=%d eager=%d", i, gotLazy[i], gotEager[i])
		}
	}
	t.Logf("many-funcs.wasm (%s): lazy compiled %d/%d funcs (%d bytes vs eager %d bytes = %.1f%% RX)",
		filepath.Base(path), cLazy.LazyCompiledFunctions(), len(cEager.Funcs),
		cLazy.CodeSize(), cEager.CodeSize(), 100*float64(cLazy.CodeSize())/float64(cEager.CodeSize()))
}

func TestLazyCompilationWasmFyi163OracleParity(t *testing.T) {
	const root = "/Users/work/Code/Web/wasm.fyi/corpora"
	manifestRaw, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if err != nil {
		t.Skipf("wasm.fyi manifest not present: %v", err)
	}
	var manifest struct {
		Workloads []struct {
			ID       string   `json:"id"`
			Wasm     string   `json:"wasm"`
			Imports  string   `json:"imports"`
			Export   string   `json:"export"`
			Args     []int64  `json:"args"`
			Expected []string `json:"expected"`
		} `json:"workloads"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}

	compiledOK := 0
	executedOK := 0
	totalLazyFuncs := 0
	totalEagerFuncs := 0
	totalLazyBytes := 0
	totalEagerBytes := 0

	for _, w := range manifest.Workloads {
		raw, err := os.ReadFile(filepath.Join(root, w.Wasm))
		if err != nil {
			t.Fatalf("%s: read %s: %v", w.ID, w.Wasm, err)
		}
		cLazy, err := Compile(NewRuntimeConfig().WithLazyCompilation(true), raw)
		if err != nil {
			t.Fatalf("%s: Compile(lazy): %v", w.ID, err)
		}
		if cLazy.CodeSize() != 0 || cLazy.LazyCompiledFunctions() != 0 {
			cLazy.Close()
			t.Fatalf("%s: lazy Compile emitted eager code (%d bytes, %d funcs)", w.ID, cLazy.CodeSize(), cLazy.LazyCompiledFunctions())
		}
		compiledOK++

		if w.Imports != "none" || w.Export == "" || len(w.Expected) == 0 {
			cLazy.Close()
			continue
		}

		in, err := Instantiate(cLazy)
		if err != nil {
			cLazy.Close()
			t.Fatalf("%s: Instantiate(lazy): %v", w.ID, err)
		}
		args := make([]uint64, len(w.Args))
		for i, a := range w.Args {
			args[i] = uint64(a)
		}
		got, err := in.Invoke(w.Export, args...)
		in.Close()
		if err != nil {
			cLazy.Close()
			t.Fatalf("%s: Invoke(%s): %v", w.ID, w.Export, err)
		}
		if len(got) != len(w.Expected) {
			cLazy.Close()
			t.Fatalf("%s: result len = %d, want %d", w.ID, len(got), len(w.Expected))
		}
		for i, expStr := range w.Expected {
			want, err := strconv.ParseUint(expStr, 10, 64)
			if err != nil {
				signed, serr := strconv.ParseInt(expStr, 10, 64)
				if serr != nil {
					cLazy.Close()
					t.Fatalf("%s: parse expected %q: %v", w.ID, expStr, err)
				}
				want = uint64(signed)
			}
			// Mask 32-bit results to low 32 bits for comparison with unsigned oracle values.
			gotVal := got[i]
			if want <= 0xFFFFFFFF && gotVal > 0xFFFFFFFF && uint32(gotVal) == uint32(want) {
				gotVal = uint64(uint32(gotVal))
			}
			if gotVal != want {
				cLazy.Close()
				t.Fatalf("%s: result[%d] = %d, want %d (raw expected %q)", w.ID, i, got[i], want, expStr)
			}
		}

		cEager, err := Compile(NewRuntimeConfig().WithLazyCompilation(false), raw)
		if err != nil {
			cLazy.Close()
			t.Fatalf("%s: Compile(eager): %v", w.ID, err)
		}
		totalLazyFuncs += cLazy.LazyCompiledFunctions()
		totalEagerFuncs += len(cEager.Funcs)
		totalLazyBytes += cLazy.CodeSize()
		totalEagerBytes += cEager.CodeSize()
		cEager.Close()
		cLazy.Close()
		executedOK++
	}

	t.Logf("wasm.fyi 163-workload oracle parity: %d compiled, %d executed+verified; lazy funcs=%d/%d (%.1f%%), lazy RX bytes=%d/%d (%.1f%%)",
		compiledOK, executedOK,
		totalLazyFuncs, totalEagerFuncs, 100*float64(totalLazyFuncs)/float64(max(1, totalEagerFuncs)),
		totalLazyBytes, totalEagerBytes, 100*float64(totalLazyBytes)/float64(max(1, totalEagerBytes)))
}
