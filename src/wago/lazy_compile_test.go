// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"math"
	"sync"
	"testing"
)

func appendLazyULEB(dst []byte, v uint32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		dst = append(dst, b)
		if v == 0 {
			break
		}
	}
	return dst
}

func buildLazyTestCode(bodies ...[]byte) []byte {
	out := appendLazyULEB(nil, uint32(len(bodies)))
	for _, b := range bodies {
		out = appendLazyULEB(out, uint32(len(b)+1))
		out = append(out, 0)
		out = append(out, b...)
	}
	return buildFastLazyTestSection(10, out)
}

func buildDeepBranchLazyModule() []byte {
	// Type 0: (i32) -> i32
	// Func 0 (exported "entry"):
	//   if arg0 == 0 -> call 1 (shallow_helper, branchDepth=1)
	//   else -> 8 nested ifs calling func 2 (deep_cold, branchDepth=8 > 6)
	// Func 1 (shallow_helper): returns arg0 + 10
	// Func 2 (deep_cold): calls func 3 (deep_cold_leaf) + 100
	// Func 3 (deep_cold_leaf): returns arg0 * 3
	// Func 4 (table_target): returns arg0 + 777 (only in table 0)
	// Func 5 (dead_func): unreachable helper, returns 999
	// Func 6 (exported "dispatch_tbl"): call_indirect table[0](arg0)
	var entryBody []byte
	entryBody = append(entryBody,
		0x20, 0x00, // local.get 0
		0x45,       // i32.eqz
		0x04, 0x40, // if void
		0x41, 0x05, // i32.const 5
		0x10, 0x01, // call 1 (shallow_helper)
		0x0f, // return
		0x0b, // end if
	)
	for i := 0; i < 8; i++ {
		entryBody = append(entryBody,
			0x20, 0x00, // local.get 0
			0x04, 0x40, // if void
		)
	}
	entryBody = append(entryBody,
		0x20, 0x00, // local.get 0
		0x10, 0x02, // call 2 (deep_cold)
		0x0f, // return
	)
	for i := 0; i < 8; i++ {
		entryBody = append(entryBody, 0x0b)
	}
	entryBody = append(entryBody, 0x41, 0x00, 0x0b)

	shallowBody := []byte{0x20, 0x00, 0x41, 10, 0x6a, 0x0b}
	// Pad deepColdBody with a tiny loop (1 iter) so the compiler emits a real
	// direct call to func 2 (exercising the immutable lazy-compile stub) instead
	// of inlining it into entry.
	deepColdBody := []byte{
		0x03, 0x40, // loop void
		0x0b, // end loop
		0x20, 0x00, 0x10, 0x03, 0x41, 0xe4, 0x00, 0x6a, 0x0b,
	}
	deepLeafBody := []byte{0x20, 0x00, 0x41, 3, 0x6c, 0x0b}
	tableTargetBody := []byte{0x20, 0x00, 0x41, 0x89, 0x06, 0x6a, 0x0b}
	deadBody := []byte{0x41, 0xe7, 0x07, 0x0b}
	dispatchTblBody := []byte{
		0x20, 0x00,
		0x41, 0x00,
		0x11, 0x00, 0x00,
		0x0b,
	}

	return buildFastLazyTestModule(
		buildFastLazyTestSection(1, []byte{1, 0x60, 1, 0x7f, 1, 0x7f}),
		buildFastLazyTestSection(3, []byte{7, 0, 0, 0, 0, 0, 0, 0}),
		buildFastLazyTestSection(4, []byte{1, 0x70, 0x00, 1}),
		buildFastLazyTestSection(7, []byte{
			2,
			5, 'e', 'n', 't', 'r', 'y', 0x00, 0,
			12, 'd', 'i', 's', 'p', 'a', 't', 'c', 'h', '_', 't', 'b', 'l', 0x00, 6,
		}),
		buildFastLazyTestSection(9, []byte{1, 0x00, 0x41, 0x00, 0x0b, 1, 4}),
		buildLazyTestCode(entryBody, shallowBody, deepColdBody, deepLeafBody, tableTargetBody, deadBody, dispatchTblBody),
	)
}

func TestLazyCompilationDefaultOff(t *testing.T) {
	t.Setenv("WAGO_LAZY_COMPILE", "")
	cfg := NewRuntimeConfig()
	if cfg.LazyCompilation() {
		t.Fatalf("expected LazyCompilation() to default to false")
	}
	c, err := CompileWithConfig(cfg, buildDeepBranchLazyModule())
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer c.Close()
	if c.isLazy() {
		t.Fatalf("expected eager compilation when toggle is off")
	}
	if got := c.LazyCompiledFunctions(); got != 7 {
		t.Fatalf("eager compiled count = %d, want 7", got)
	}
}

func TestLazyCompilationExportFrontierBranchPruningAndOnDemand(t *testing.T) {
	if !lazyCompilationSupported {
		t.Skip("lazy compilation not supported on this target")
	}
	c, err := CompileWithConfig(NewRuntimeConfig().WithLazyCompilation(true), buildDeepBranchLazyModule())
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer c.Close()

	if !c.isLazy() {
		t.Fatalf("expected lazy compilation to be active")
	}
	if !c.hasLazyStubs() {
		t.Fatalf("expected deferred functions to have dispatch stubs")
	}
	// At Compile time: exported funcs (0, 6) + shallow callee (1) = 3 compiled.
	// Deep cold (2, 3), table target (4), and dead func (5) must remain deferred.
	if got := c.LazyCompiledFunctions(); got != 3 {
		t.Fatalf("initial LazyCompiledFunctions = %d, want 3 (entry, shallow_helper, dispatch_tbl)", got)
	}

	inst, err := Instantiate(c)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	if got := c.LazyCompiledFunctions(); got != 3 {
		t.Fatalf("post-Instantiate LazyCompiledFunctions = %d, want 3", got)
	}

	// 1. Shallow path: entry(0) -> shallow_helper(5) = 15, no new compilations.
	res, err := inst.Invoke("entry", uint64(0))
	if err != nil {
		t.Fatalf("entry(0): %v", err)
	}
	if got := int32(res[0]); got != 15 {
		t.Fatalf("entry(0) = %d, want 15", got)
	}
	if got := c.LazyCompiledFunctions(); got != 3 {
		t.Fatalf("after shallow call LazyCompiledFunctions = %d, want 3", got)
	}

	// 2. Deep branch path: entry(7) -> deep_cold(7) -> deep_cold_leaf(7)+100 = 121.
	res, err = inst.Invoke("entry", uint64(7))
	if err != nil {
		t.Fatalf("entry(7): %v", err)
	}
	if got := int32(res[0]); got != 121 {
		t.Fatalf("entry(7) = %d, want 121", got)
	}
	if got := c.LazyCompiledFunctions(); got != 5 {
		t.Fatalf("after deep call LazyCompiledFunctions = %d, want 5", got)
	}

	// 3. Second deep call hits fast path in shared_lazy_dispatch without recompiling.
	res, err = inst.Invoke("entry", uint64(9))
	if err != nil {
		t.Fatalf("entry(9): %v", err)
	}
	if got := int32(res[0]); got != 127 {
		t.Fatalf("entry(9) = %d, want 127", got)
	}
	if got := c.LazyCompiledFunctions(); got != 5 {
		t.Fatalf("after second deep call LazyCompiledFunctions = %d, want 5", got)
	}

	// 4. Indirect call through table to deferred func 4: 23 + 777 = 800.
	res, err = inst.Invoke("dispatch_tbl", uint64(23))
	if err != nil {
		t.Fatalf("dispatch_tbl(23): %v", err)
	}
	if got := int32(res[0]); got != 800 {
		t.Fatalf("dispatch_tbl(23) = %d, want 800", got)
	}
	// Dead func 5 is still never compiled!
	if got := c.LazyCompiledFunctions(); got != 6 {
		t.Fatalf("after indirect call LazyCompiledFunctions = %d, want 6 (dead func still deferred)", got)
	}
}

func TestLazyCompilationMultiArgGPFPAndStackPreservation(t *testing.T) {
	if !lazyCompilationSupported {
		t.Skip("lazy compilation not supported on this target")
	}
	var typeSec []byte
	typeSec = append(typeSec, 2)
	typeSec = append(typeSec, 0x60, 1, 0x7f, 1, 0x7c)
	typeSec = append(typeSec, 0x60, 20)
	for i := 0; i < 10; i++ {
		typeSec = append(typeSec, 0x7e)
	}
	for i := 0; i < 10; i++ {
		typeSec = append(typeSec, 0x7c)
	}
	typeSec = append(typeSec, 1, 0x7c)

	var entryBody []byte
	for i := 0; i < 8; i++ {
		entryBody = append(entryBody, 0x20, 0x00, 0x04, 0x40)
	}
	for i := 1; i <= 10; i++ {
		entryBody = append(entryBody, 0x42, byte(i))
	}
	for i := 0; i < 10; i++ {
		bits := math.Float64bits(float64(10+i) + 0.5)
		entryBody = append(entryBody, 0x44,
			byte(bits), byte(bits>>8), byte(bits>>16), byte(bits>>24),
			byte(bits>>32), byte(bits>>40), byte(bits>>48), byte(bits>>56),
		)
	}
	entryBody = append(entryBody, 0x10, 0x01, 0x0f)
	for i := 0; i < 8; i++ {
		entryBody = append(entryBody, 0x0b)
	}
	entryBody = append(entryBody, 0x44, 0, 0, 0, 0, 0, 0, 0, 0, 0x0b)

	var sumBody []byte
	// Self-recursive guard (never taken since local 0 == 1) prevents inlining so
	// func 1 genuinely traverses the immutable lazy stub with all 20 GP+FP+stack args.
	sumBody = append(sumBody,
		0x20, 0x00, // local.get 0 (i64 == 1)
		0x50,       // i64.eqz (0)
		0x04, 0x40, // if void
	)
	for i := 0; i < 20; i++ {
		sumBody = append(sumBody, 0x20, byte(i))
	}
	sumBody = append(sumBody, 0x10, 0x01, 0x0f, 0x0b) // call 1; return; end if
	sumBody = append(sumBody, 0x20, 0x00, 0xb9)
	for i := 1; i < 10; i++ {
		sumBody = append(sumBody, 0x20, byte(i), 0xb9, 0xa0)
	}
	for i := 10; i < 20; i++ {
		sumBody = append(sumBody, 0x20, byte(i), 0xa0)
	}
	sumBody = append(sumBody, 0x0b)

	wasmBytes := buildFastLazyTestModule(
		buildFastLazyTestSection(1, typeSec),
		buildFastLazyTestSection(3, []byte{2, 0, 1}),
		buildFastLazyTestSection(7, []byte{1, 3, 'r', 'u', 'n', 0x00, 0}),
		buildLazyTestCode(entryBody, sumBody),
	)

	c, err := CompileWithConfig(NewRuntimeConfig().WithLazyCompilation(true), wasmBytes)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer c.Close()
	if got := c.LazyCompiledFunctions(); got != 1 {
		t.Fatalf("initial compiled = %d, want 1", got)
	}

	inst, err := Instantiate(c)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	// Sum(1..10) = 55; Sum(10.5..19.5) = 150.0 -> total = 205.0
	for iter := 0; iter < 2; iter++ {
		res, err := inst.Invoke("run", uint64(1))
		if err != nil {
			t.Fatalf("iter %d run(1): %v", iter, err)
		}
		got := math.Float64frombits(res[0])
		if got != 205.0 {
			t.Fatalf("iter %d run(1) = %v, want 205.0", iter, got)
		}
	}
	if got := c.LazyCompiledFunctions(); got != 2 {
		t.Fatalf("post-call compiled = %d, want 2", got)
	}
}

func TestLazyCompilationConcurrentInstances(t *testing.T) {
	if !lazyCompilationSupported {
		t.Skip("lazy compilation not supported on this target")
	}
	c, err := CompileWithConfig(NewRuntimeConfig().WithLazyCompilation(true), buildDeepBranchLazyModule())
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer c.Close()

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			inst, err := Instantiate(c)
			if err != nil {
				errs <- err
				return
			}
			defer inst.Close()
			res, err := inst.Invoke("entry", uint64(id+1))
			if err != nil {
				errs <- err
				return
			}
			want := int32((id+1)*3 + 100)
			if got := int32(res[0]); got != want {
				t.Errorf("worker %d: got %d, want %d", id, got, want)
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent lazy call failed: %v", err)
	}
}
