// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"context"
	"encoding/binary"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLazyInstantiateDoesNotRetainCanceledStartContext(t *testing.T) {
	// Module with an infallible (start 0) setting a mutable i32 global to 42
	// and exporting func "get" () -> i32.
	wasmBytes := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		// Type section: 0: ()->(), 1: ()->i32
		0x01, 0x08, 0x02,
		0x60, 0x00, 0x00,
		0x60, 0x00, 0x01, 0x7f,
		// Function section: func 0 type 0 (start), func 1 type 1 (get)
		0x03, 0x03, 0x02, 0x00, 0x01,
		// Global section: global 0 mut i32 = 0
		0x06, 0x06, 0x01, 0x7f, 0x01, 0x41, 0x00, 0x0b,
		// Export section: "get" -> func 1
		0x07, 0x07, 0x01, 0x03, 'g', 'e', 't', 0x00, 0x01,
		// Start section: func 0
		0x08, 0x01, 0x00,
		// Code section: 1 (count) + 7 (func 0) + 5 (func 1) = 13 (0x0d)
		0x0a, 0x0d, 0x02,
		// func 0: i32.const 42; global.set 0; end
		0x06, 0x00, 0x41, 0x2a, 0x24, 0x00, 0x0b,
		// func 1: global.get 0; end
		0x04, 0x00, 0x23, 0x00, 0x0b,
	}

	rt := NewRuntime()
	defer rt.Close()

	mod, err := rt.Compile(wasmBytes)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer mod.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	inst, err := rt.Instantiate(ctx, mod)
	cancel()
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	out, err := inst.Invoke("get")
	if err != nil {
		t.Fatalf("Invoke after Instantiate ctx cancel failed: %v", err)
	}
	if len(out) != 1 || out[0] != 42 {
		t.Fatalf("Invoke(get) = %v, want [42]", out)
	}
}

func TestExternRefConcurrentAccessAndCloseRaceFree(t *testing.T) {
	wasmBytes := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x04, 0x01, 0x60, 0x00, 0x00,
		0x03, 0x02, 0x01, 0x00,
		0x07, 0x08, 0x01, 0x04, 'n', 'o', 'o', 'p', 0x00, 0x00,
		0x0a, 0x04, 0x01, 0x02, 0x00, 0x0b,
	}
	c, err := Compile(wasmBytes)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer c.Close()

	for i := 0; i < 8; i++ {
		inst, err := Instantiate(c)
		if err != nil {
			t.Fatalf("Instantiate: %v", err)
		}
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			if ref, err := inst.NewExternRef("v"); err == nil {
				_, _ = inst.ExternRefValue(ref)
				_ = inst.ReleaseExternRef(ref)
			}
		}()
		go func() {
			defer wg.Done()
			_, _ = inst.ExternRefValue(ExternRef{token: 1})
			_ = inst.ReleaseExternRef(ExternRef{token: 1})
		}()
		go func() {
			defer wg.Done()
			_ = inst.Close()
		}()
		wg.Wait()
	}
}

func TestInvocationContextPreservesSameInvocationReentryWithoutDone(t *testing.T) {
	scope := NewSameInvocationReentryScope()
	defer scope.Close()

	ctx := scope.Context(context.Background())
	if ctx.Done() != nil {
		t.Fatalf("expected Done() == nil")
	}
	cs := invocationContextSetFor(ctx)
	if cs.callback != ctx {
		t.Fatalf("invocationContextSetFor dropped callback context carrying SameInvocationReentryScope")
	}
	if cs.interrupt != nil {
		t.Fatalf("expected interrupt context to remain nil when Done() == nil")
	}
}

func TestNilReceiversOptionsAndZeroValueImports(t *testing.T) {
	rt := NewRuntime(nil)
	defer rt.Close()

	var nilRT *Runtime
	if got := nilRT.Capabilities(); got != nil {
		t.Fatalf("nil Runtime.Capabilities() = %v", got)
	}
	if got := nilRT.Plugins(); got != nil {
		t.Fatalf("nil Runtime.Plugins() = %v", got)
	}
	if got := nilRT.ProvidedImports(); got != nil {
		t.Fatalf("nil Runtime.ProvidedImports() = %v", got)
	}

	var nilMod *Module
	if nilMod.Compiled() != nil || nilMod.Exports() != nil || nilMod.HasFunctionExport("x") || nilMod.Imports() != nil || nilMod.RequiredCapabilities() != nil {
		t.Fatalf("nil Module accessors returned non-zero values")
	}

	var nilInst *Instance
	if nilInst.Imports() != nil {
		t.Fatalf("nil Instance.Imports() != nil")
	}
	if base, entries := nilInst.CodeBase(); base != 0 || entries != nil {
		t.Fatalf("nil Instance.CodeBase() = (%v, %v)", base, entries)
	}

	var nilTFR *TableFunctionReference
	if nilTFR.ParamTypes() != nil || nilTFR.ResultTypes() != nil {
		t.Fatalf("nil TableFunctionReference accessors != nil")
	}

	var nilMI *ManagedInstance
	if err := nilMI.InvokeVoidTable(context.Background(), 0); err == nil {
		t.Fatalf("nil ManagedInstance.InvokeVoidTable succeeded")
	}

	var zeroImports Imports
	zeroImports.HostFunc("env", "f", func() {})
	if _, err := zeroImports.snapshot(); err != nil {
		t.Fatalf("zero-value Imports.snapshot: %v", err)
	}

	badEvent := NewImports()
	badEvent.I32Event("env", "log", func(int32) {}).Params(ValI64).Results(ValI32)
	if _, err := badEvent.snapshot(); err == nil {
		t.Fatalf("expected I32Event signature mismatch error")
	}
}

func TestReturnCallIndirectMismatchedSignatureUnderV6GC(t *testing.T) {
	if goruntime.GOARCH == "riscv64" || !platformCoreFeatures().IsEnabled(CoreFeatureGC|CoreFeatureTailCall) {
		t.Skip("platform does not enable v6 GC + tail-call")
	}
	// Core 3 module using a GC struct type (activates v6 GC ABI) where
	// "run" executes return_call_indirect with type 2 ()->i32 against
	// table[0] holding func 0 of type 1 (i32)->i32. Must trap on type mismatch.
	wasmBytes := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		// Type section: type 0 = struct(i32), type 1 = (i32)->i32, type 2 = ()->i32
		0x01, 0x0e, 0x03,
		0x5f, 0x01, 0x7f, 0x00,
		0x60, 0x01, 0x7f, 0x01, 0x7f,
		0x60, 0x00, 0x01, 0x7f,
		// Function section: func 0 -> type 1, func 1 -> type 2
		0x03, 0x03, 0x02, 0x01, 0x02,
		// Table section: table 0 funcref min 1
		0x04, 0x04, 0x01, 0x70, 0x00, 0x01,
		// Export section: "run" -> func 1
		0x07, 0x07, 0x01, 0x03, 'r', 'u', 'n', 0x00, 0x01,
		// Element section: table 0 offset 0 = [func 0]
		0x09, 0x07, 0x01, 0x00, 0x41, 0x00, 0x0b, 0x01, 0x00,
		// Code section
		0x0a, 0x0e, 0x02,
		0x04, 0x00, 0x20, 0x00, 0x0b,
		0x07, 0x00, 0x41, 0x00, 0x13, 0x02, 0x00, 0x0b,
	}
	rt := NewRuntime(WithRuntimeConfig(NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3)))
	defer rt.Close()

	mod, err := rt.Compile(wasmBytes)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer mod.Close()

	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	_, err = inst.Invoke("run")
	if err == nil || !strings.Contains(err.Error(), "indirect call with wrong signature") {
		t.Fatalf("Invoke(run) error = %v, want indirect call with wrong signature trap", err)
	}
}

func TestNewSharedMemoryRejectsMixedSharedAndUnsharedImporters(t *testing.T) {
	if !platformCoreFeatures().IsEnabled(CoreFeatureThreads) {
		t.Skip("platform does not enable threads")
	}
	sharedImporter := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x02, 0x0d, 0x01,
		0x03, 'e', 'n', 'v', 0x03, 'm', 'e', 'm', 0x02, 0x03, 0x01, 0x02,
	}
	unsharedImporter := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x02, 0x0d, 0x01,
		0x03, 'e', 'n', 'v', 0x03, 'm', 'e', 'm', 0x02, 0x01, 0x01, 0x02,
	}

	rt := NewRuntime(WithRuntimeConfig(
		NewRuntimeConfig().
			WithCoreFeatures(CoreFeaturesV2 | CoreFeatureThreads).
			WithBoundsChecks(BoundsChecksExplicit),
	))
	defer rt.Close()

	mShared, err := rt.Compile(sharedImporter)
	if err != nil {
		t.Fatalf("Compile sharedImporter: %v", err)
	}
	defer mShared.Close()
	mUnshared, err := rt.Compile(unsharedImporter)
	if err != nil {
		t.Fatalf("Compile unsharedImporter: %v", err)
	}
	defer mUnshared.Close()

	t.Run("shared_then_unshared", func(t *testing.T) {
		mem, err := NewSharedMemory(1, 2)
		if err != nil {
			t.Fatalf("NewSharedMemory: %v", err)
		}
		imp := NewImports()
		imp.Memory("env", "mem", mem)

		inst1, err := rt.Instantiate(context.Background(), mShared, WithImports(imp))
		if err != nil {
			t.Fatalf("shared Instantiate: %v", err)
		}
		defer inst1.Close()

		inst2, err := rt.Instantiate(context.Background(), mUnshared, WithImports(imp))
		if err == nil {
			_ = inst2.Close()
			t.Fatal("expected unshared import of memory already pinned as shared to fail")
		}
	})

	t.Run("unshared_then_shared", func(t *testing.T) {
		mem, err := NewSharedMemory(1, 2)
		if err != nil {
			t.Fatalf("NewSharedMemory: %v", err)
		}
		imp := NewImports()
		imp.Memory("env", "mem", mem)

		inst1, err := rt.Instantiate(context.Background(), mUnshared, WithImports(imp))
		if err != nil {
			t.Fatalf("unshared Instantiate: %v", err)
		}
		defer inst1.Close()

		inst2, err := rt.Instantiate(context.Background(), mShared, WithImports(imp))
		if err == nil {
			_ = inst2.Close()
			t.Fatal("expected shared import of memory already pinned as unshared to fail")
		}
	})
}

func TestMemoryGrowConcurrentHostRead(t *testing.T) {
	// Memory min=1 max=8, export "memory", export "grow" ()->i32, export "poke" (i32,i32)->()
	wasmBytes := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		// Type section: 0: ()->i32, 1: (i32,i32)->()
		0x01, 0x0a, 0x02,
		0x60, 0x00, 0x01, 0x7f,
		0x60, 0x02, 0x7f, 0x7f, 0x00,
		// Function section
		0x03, 0x03, 0x02, 0x00, 0x01,
		// Memory section: 1 mem, hasMax=1, min=1, max=8
		0x05, 0x04, 0x01, 0x01, 0x01, 0x08,
		// Export section: "memory"->mem 0, "grow"->func 0, "poke"->func 1
		0x07, 0x18, 0x03,
		0x06, 'm', 'e', 'm', 'o', 'r', 'y', 0x02, 0x00,
		0x04, 'g', 'r', 'o', 'w', 0x00, 0x00,
		0x04, 'p', 'o', 'k', 'e', 0x00, 0x01,
		// Code section:
		// func 0: i32.const 1; memory.grow 0; end (len 6)
		// func 1: local.get 0; local.get 1; i32.store align=2 offset=0; end (len 9)
		0x0a, 0x12, 0x02,
		0x06, 0x00, 0x41, 0x01, 0x40, 0x00, 0x0b,
		0x09, 0x00, 0x20, 0x00, 0x20, 0x01, 0x36, 0x02, 0x00, 0x0b,
	}
	c, err := Compile(wasmBytes)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer c.Close()

	inst, err := Instantiate(c)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	mem := inst.Memory()
	if mem == nil {
		t.Fatal("expected exported memory")
	}
	jm := mem.jobMemory()
	if jm == nil {
		t.Fatal("expected jobMemory")
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if b, err := jm.HostBytesChecked(); err == nil && len(b) >= 4 {
					_ = binary.LittleEndian.Uint32(b[:4])
				}
			}
		}
	}()

	for page := uint32(1); page < 8; page++ {
		out, err := inst.Invoke("grow")
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("grow %d: %v", page, err)
		}
		if len(out) != 1 || uint32(out[0]) != page {
			close(stop)
			wg.Wait()
			t.Fatalf("grow %d = %v, want %d", page, out, page)
		}
		off := page * 65536
		if _, err := inst.Invoke("poke", uint64(off), 0x12345678); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("poke %d: %v", page, err)
		}
		b, err := jm.HostBytesChecked()
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("HostBytesChecked %d: %v", page, err)
		}
		if got := binary.LittleEndian.Uint32(b[off : off+4]); got != 0x12345678 {
			close(stop)
			wg.Wait()
			t.Fatalf("mem[%d] = 0x%x, want 0x12345678", off, got)
		}
	}
	close(stop)
	wg.Wait()
}
