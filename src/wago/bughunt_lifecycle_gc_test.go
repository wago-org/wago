// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime/abi"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func bhlMod(sections ...[]byte) []byte {
	return wasmtest.Module(sections...)
}

func bhlRequireFeatures(t *testing.T, features CoreFeatures) {
	t.Helper()
	if err := NewRuntimeConfig().WithCoreFeatures(features).Validate(); err != nil {
		t.Skipf("required features %s unsupported on this build: %v", features, err)
	}
}

func bhlStructModule() []byte {
	// Type 0: (struct (field i32))
	// Type 1: () -> (ref null 0)
	// Type 2: ((ref null 0)) -> i32
	typeSec := wasmtest.Section(1, wasmtest.Vec(
		[]byte{0x5f, 0x01, 0x7f, 0x00}, // struct (field (const i32))
		[]byte{0x60, 0x00, 0x01, 0x63, 0x00},
		[]byte{0x60, 0x01, 0x63, 0x00, 0x01, 0x7f},
	))
	funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(1), wasmtest.ULEB(2)))
	exportSec := wasmtest.Section(7, wasmtest.Vec(
		wasmtest.ExportEntry("make", 0, 0),
		wasmtest.ExportEntry("read", 0, 1),
	))
	// make: i32.const 42; struct.new 0
	b0 := []byte{0x00, 0x41, 42, 0xfb, 0x00, 0x00, 0x0b}
	// read: local.get 0; struct.get 0 0
	b1 := []byte{0x00, 0x20, 0x00, 0xfb, 0x02, 0x00, 0x00, 0x0b}
	codeSec := wasmtest.Section(10, wasmtest.Vec(
		append([]byte{byte(len(b0))}, b0...),
		append([]byte{byte(len(b1))}, b1...),
	))
	return bhlMod(typeSec, funcSec, exportSec, codeSec)
}

func TestBugHuntLifecycleGC(t *testing.T) {
	t.Run("DYN1_SharedDomainCloseRace", func(t *testing.T) {
		bhlRequireFeatures(t, CoreFeatureGC|CoreFeatureReferenceTypes|CoreFeatureTypedFunctionReferences)
		cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3).WithBoundsChecks(BoundsChecksExplicit)
		rt := NewRuntime(WithRuntimeConfig(cfg))
		defer rt.Close()

		mod, err := rt.Compile(bhlStructModule())
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer mod.Close()

		const workers = 4
		insts := make([]*Instance, workers)
		refs := make([]GCRef, workers)
		for i := range insts {
			in, err := rt.Instantiate(context.Background(), mod, WithGC(GCConfig{Profile: GCProfileDredge}))
			if err != nil {
				t.Fatalf("instantiate %d: %v", i, err)
			}
			out, err := in.Invoke("make")
			if err != nil || len(out) != 1 || out[0] == 0 {
				t.Fatalf("make %d: %v, %v", i, out, err)
			}
			insts[i] = in
			refs[i] = ValueOf(ValAnyRef, out[0]).GCRef()
		}
		for i, in := range insts {
			if err := in.Close(); err != nil {
				t.Fatalf("close %d: %v", i, err)
			}
		}
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for i := range insts {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				if err := insts[idx].ReleaseGCRef(refs[idx]); err != nil {
					errCh <- err
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("ReleaseGCRef: %v", err)
		}
	})

	t.Run("WAGO1_SyncModeExportedTableCallRefGlobal", func(t *testing.T) {
		// 1) Exported funcref table without imports must enable syncMode and
		// support calling a HostFuncRef written into it by another importer.
		typeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32})))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0)))
		tableSec := wasmtest.Section(4, wasmtest.Vec([]byte{0x70, 0x00, 0x02})) // funcref min=2
		exportSec := wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("tbl", 1, 0),
			wasmtest.ExportEntry("call", 0, 0),
		))
		body := []byte{0x00, 0x41, 0x00, 0x11, 0x00, 0x00, 0x0b} // call_indirect type 0 table 0
		codeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body))}, body...)))
		cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeatureReferenceTypes)
		rt := NewRuntime(WithRuntimeConfig(cfg))
		defer rt.Close()

		mod, err := rt.Compile(bhlMod(typeSec, funcSec, tableSec, exportSec, codeSec))
		if err != nil {
			t.Fatalf("compile exported-table module: %v", err)
		}
		defer mod.Close()
		in, err := rt.Instantiate(context.Background(), mod)
		if err != nil {
			t.Fatalf("instantiate exported-table module: %v", err)
		}
		defer in.Close()
		if !in.syncMode {
			t.Fatalf("exported funcref table instance did not enable syncMode")
		}
		hfr, err := rt.NewHostFuncRef(callerSlotHostFunc(func(_ Caller, _ []uint64, res []uint64) {
			res[0] = I32(77)
		}), FuncSig{Results: []ValType{ValI32}})
		if err != nil {
			t.Fatalf("NewHostFuncRef: %v", err)
		}
		defer hfr.Close()
		tbl, err := in.ExportedTable("tbl")
		if err != nil {
			t.Fatalf("ExportedTable: %v", err)
		}
		// Helper module imports env.tbl and env.h and initializes tbl[0] = env.h via active elem.
		wTypeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32})))
		wImportSec := wasmtest.Section(2, wasmtest.Vec(
			append(append(wasmtest.Name("env"), wasmtest.Name("h")...), 0x00, 0x00),
			append(append(wasmtest.Name("env"), wasmtest.Name("tbl")...), 0x01, 0x70, 0x00, 0x02),
		))
		wElemSec := wasmtest.Section(9, wasmtest.Vec([]byte{0x00, 0x41, 0x00, 0x0b, 0x01, 0x00}))
		wMod, err := rt.Compile(bhlMod(wTypeSec, wImportSec, wElemSec))
		if err != nil {
			t.Fatalf("compile table writer: %v", err)
		}
		defer wMod.Close()
		wIn, err := rt.Instantiate(context.Background(), wMod, WithImports(
			NewImports().Function("env", "h", hfr).Table("env", "tbl", tbl),
		))
		if err != nil {
			t.Fatalf("instantiate table writer: %v", err)
		}
		defer wIn.Close()
		out, err := in.Invoke("call")
		if err != nil || len(out) != 1 || AsI32(out[0]) != 77 {
			t.Fatalf("call_indirect host funcref via exported table = %v, %v; want 77", out, err)
		}

		// 3) Funcref global without table or imports must enable syncMode.
		typeSec3 := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, nil)))
		funcSec3 := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0)))
		globalSec3 := wasmtest.Section(6, wasmtest.Vec([]byte{0x70, 0x01, 0xd0, 0x70, 0x0b})) // mut funcref = ref.null func
		exportSec3 := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("g", 3, 0), wasmtest.ExportEntry("noop", 0, 0)))
		body3 := []byte{0x00, 0x0b}
		codeSec3 := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body3))}, body3...)))
		mod3, err := rt.Compile(bhlMod(typeSec3, funcSec3, globalSec3, exportSec3, codeSec3))
		if err != nil {
			t.Fatalf("compile funcref-global module: %v", err)
		}
		defer mod3.Close()
		in3, err := rt.Instantiate(context.Background(), mod3)
		if err != nil {
			t.Fatalf("instantiate funcref-global module: %v", err)
		}
		defer in3.Close()
		if !in3.syncMode {
			t.Fatalf("funcref-global instance did not enable syncMode")
		}

		// 2) Table-free call_ref taking a funcref param must enable syncMode (requires Core 3 typed funcrefs).
		if NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3).Validate() == nil {
			rt3 := NewRuntime(WithRuntimeConfig(NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3)))
			defer rt3.Close()
			typeSec2 := wasmtest.Section(1, wasmtest.Vec(
				wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}),
				[]byte{0x60, 0x01, 0x63, 0x00, 0x01, 0x7f}, // (param (ref null 0)) (result i32)
			))
			funcSec2 := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(1)))
			exportSec2 := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0)))
			body2 := []byte{0x00, 0x20, 0x00, 0x14, 0x00, 0x0b} // local.get 0; call_ref 0
			codeSec2 := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body2))}, body2...)))
			mod2, err := rt3.Compile(bhlMod(typeSec2, funcSec2, exportSec2, codeSec2))
			if err != nil {
				t.Fatalf("compile call_ref module: %v", err)
			}
			defer mod2.Close()
			in2, err := rt3.Instantiate(context.Background(), mod2)
			if err != nil {
				t.Fatalf("instantiate call_ref module: %v", err)
			}
			defer in2.Close()
			if !in2.syncMode {
				t.Fatalf("table-free call_ref instance did not enable syncMode")
			}
		}
	})

	t.Run("WAGO3_PREP6_CodeMappingFailedSealAndRelease", func(t *testing.T) {
		typeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32})))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0)))
		exportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("f", 0, 0)))
		body := []byte{0x00, 0x41, 0x01, 0x0b}
		codeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body))}, body...)))
		c, err := Compile(NewRuntimeConfig().WithLazyCompilation(false), bhlMod(typeSec, funcSec, exportSec, codeSec))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		sealErr := errors.New("injected seal failure")
		c.ensureCompileIndexes().sealCode = func([]byte) error { return sealErr }

		if err := c.retainCodeRef(); err != nil {
			t.Fatalf("retainCodeRef 1: %v", err)
		}
		if err := c.retainCodeRef(); err != nil {
			t.Fatalf("retainCodeRef 2: %v", err)
		}
		if _, err := c.materializeCodeRef(); !errors.Is(err, sealErr) {
			t.Fatalf("first materializeCodeRef err = %v, want %v", err, sealErr)
		}
		// Second materializeCodeRef MUST reject the failed-seal state (cc.mem != nil && cc.base == 0).
		if base, err := c.materializeCodeRef(); err == nil || base != 0 {
			t.Fatalf("second materializeCodeRef = (%#x, %v), want (0, error)", base, err)
		}
		c.releaseCode()
		c.releaseCode()
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("WAGO4_ModuleCloseUnregistersDWARF", func(t *testing.T) {
		rt := NewRuntime()
		defer rt.Close()
		mod, err := rt.Compile(buildDWARFTrappingModule("src/leak_check.rs", 19))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		if file, line, _, ok := mod.Compiled().LookupSourceLocation(0); !ok || file != "src/leak_check.rs" || line != 19 {
			t.Fatalf("LookupSourceLocation before Close = (%q, %d, %v)", file, line, ok)
		}
		if err := mod.Close(); err != nil {
			t.Fatalf("mod.Close: %v", err)
		}
		if file, line, _, ok := mod.Compiled().LookupSourceLocation(0); ok {
			t.Fatalf("LookupSourceLocation after mod.Close still hit (%q:%d); DWARF entry leaked", file, line)
		}
	})

	t.Run("WAGO5_NilGCGuard", func(t *testing.T) {
		store := newReferenceStore(true)
		in := &Instance{c: &Compiled{}}
		if _, err := store.issueGCRef(in, gc.Ref(2), ValueTypeDescriptor{Kind: ValueTypeReference}); err == nil {
			t.Fatalf("expected error for nil source.gc in issueGCRef")
		}
	})

	t.Run("WAGO6_PREP2_LazyMaterializeFailureRollback", func(t *testing.T) {
		typeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, nil)))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0)))
		startSec := wasmtest.Section(8, wasmtest.ULEB(0))
		exportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("f", 0, 0)))
		body := []byte{0x00, 0x00, 0x0b} // unreachable
		codeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body))}, body...)))
		c, err := Compile(NewRuntimeConfig(), bhlMod(typeSec, funcSec, exportSec, startSec, codeSec))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()

		rt := NewRuntime()
		defer rt.Close()
		if err := c.retainCodeRef(); err != nil {
			t.Fatalf("retainCodeRef: %v", err)
		}
		in := &Instance{c: c.executionView(), ownsMem: true, rt: rt}
		lb := &lazyInstanceBacking{
			mappingOwner: c,
			opts:         InstantiateOptions{store: rt.references(), runtime: rt},
		}
		in.setLazyBacking(lb)
		if err := in.ensureMaterialized(); err == nil {
			t.Fatalf("expected start trap error from ensureMaterialized")
		}
		in.lifeMu.Lock()
		leaked := in.trap != nil || in.jm != nil || in.ar != nil || in.eng != nil || in.ctrl != nil || in.refStore != nil
		in.lifeMu.Unlock()
		if leaked {
			t.Fatalf("failed lazy materialization left published fields non-nil")
		}
		rt.references().mu.Lock()
		_, stillRegistered := rt.references().instances[in]
		rt.references().mu.Unlock()
		if stillRegistered {
			t.Fatalf("failed lazy materialization left instance registered in referenceStore")
		}
		if err := in.Close(); err != nil {
			t.Fatalf("Close after failed materialization: %v", err)
		}
	})

	t.Run("WAGO_PREP3_RollbackPreparedStateAbortsStore", func(t *testing.T) {
		store := newReferenceStore(false)
		in := &Instance{c: &Compiled{}, refStore: store}
		if err := store.registerInstance(in); err != nil {
			t.Fatalf("registerInstance: %v", err)
		}
		b := instanceBuilder{registeredInstance: in}
		b.rollbackPreparedState()
		store.mu.Lock()
		_, stillThere := store.instances[in]
		live := store.liveInstances
		store.mu.Unlock()
		if stillThere || live != 0 {
			t.Fatalf("rollbackPreparedState leaked store entry: stillThere=%v live=%d", stillThere, live)
		}
	})

	t.Run("WAGO_PREP4_ExtraTablesLazyInitFunc", func(t *testing.T) {
		bhlRequireFeatures(t, CoreFeatureTypedFunctionReferences|CoreFeatureReferenceTypes)
		// Two tables; table 1 has an init func referencing local func 1.
		typeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32})))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(0)))
		tableSec := wasmtest.Section(4, wasmtest.Vec(
			[]byte{0x70, 0x00, 0x01},
			[]byte{0x40, 0x00, 0x70, 0x00, 0x01, 0xd2, 0x01, 0x0b},
		))
		elemSec := wasmtest.Section(9, wasmtest.Vec([]byte{0x03, 0x00, 0x01, 0x01}))
		exportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("call1", 0, 0)))
		b0 := []byte{0x00, 0x41, 0x00, 0x11, 0x00, 0x01, 0x0b}
		b1 := []byte{0x00, 0x41, 33, 0x0b}
		codeSec := wasmtest.Section(10, wasmtest.Vec(
			append([]byte{byte(len(b0))}, b0...),
			append([]byte{byte(len(b1))}, b1...),
		))
		cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3).WithLazyCompilation(true)
		c, err := Compile(cfg, bhlMod(typeSec, funcSec, tableSec, exportSec, elemSec, codeSec))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		in, err := Instantiate(c)
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer in.Close()
		out, err := in.Invoke("call1")
		if err != nil || len(out) != 1 || AsI32(out[0]) != 33 {
			t.Fatalf("call1 = %v, %v; want 33", out, err)
		}
	})

	t.Run("WAGO_PREP5_GuardedGrowInsideLease", func(t *testing.T) {
		typeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32})))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0)))
		memSec := wasmtest.Section(5, wasmtest.Vec([]byte{0x01, 0x01, 0x04}))
		exportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("grow", 0, 0)))
		body := []byte{0x00, 0x41, 0x01, 0x40, 0x00, 0x0b}
		codeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body))}, body...)))
		c, err := Compile(NewRuntimeConfig(), bhlMod(typeSec, funcSec, memSec, exportSec, codeSec))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		in, err := Instantiate(c)
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer in.Close()
		fn, err := in.WasmFunc("grow")
		if err != nil {
			t.Fatalf("WasmFunc: %v", err)
		}
		out, err := fn.Invoke()
		if err != nil || len(out) != 1 || AsI32(out[0]) != 1 {
			t.Fatalf("WasmFunc grow = %v, %v; want 1", out, err)
		}
		sess, err := fn.OpenSession()
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		out, err = sess.Invoke0()
		if err != nil || len(out) != 1 || AsI32(out[0]) != 2 {
			t.Fatalf("PreparedSession grow = %v, %v; want 2", out, err)
		}
		sess.Close()
	})

	t.Run("WAGO7_PREP8_CustomPageSizeMemoryDir", func(t *testing.T) {
		bhlRequireFeatures(t, CoreFeatureMultiMemory|CoreFeatureCustomPageSizes)
		typeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32})))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0)))
		memSec := wasmtest.Section(5, wasmtest.Vec(
			[]byte{0x00, 0x01},       // mem 0: default 64KiB page, min=1
			[]byte{0x08, 0x10, 0x00}, // mem 1: hasPageSize(0x08), min=16, pageSizeLog2=0
		))
		exportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("sz", 0, 0)))
		body := []byte{0x00, 0x3f, 0x01, 0x0b}
		codeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body))}, body...)))
		cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeatureMultiMemory | CoreFeatureCustomPageSizes)
		c, err := Compile(cfg, bhlMod(typeSec, funcSec, memSec, exportSec, codeSec))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		in, err := Instantiate(c)
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer in.Close()
		if in.memoryDir == nil || len(in.memoryDir.native) < 2*abi.MemoryDirEntryBytes {
			t.Fatalf("expected populated multi-memory directory")
		}
		entry1 := in.memoryDir.native[abi.MemoryDirEntryBytes:]
		gotBytes := binary.LittleEndian.Uint64(entry1[abi.MemoryDirCurrentBytesOffset:])
		if gotBytes != 16 {
			t.Fatalf("initial MemoryDirCurrentBytesOffset for 16x1B pages = %d, want 16", gotBytes)
		}
		unlock := in.lockInstanceNativeStateForHostAccess()
		err = in.refreshMemoryDirectory()
		unlock()
		if err != nil {
			t.Fatalf("refreshMemoryDirectory: %v", err)
		}
		gotBytes = binary.LittleEndian.Uint64(entry1[abi.MemoryDirCurrentBytesOffset:])
		if gotBytes != 16 {
			t.Fatalf("refreshed MemoryDirCurrentBytesOffset for 16x1B pages = %d, want 16", gotBytes)
		}
	})

	t.Run("WAGO_PREP9_SkipStartHonoredOnLazy", func(t *testing.T) {
		if isZeroInstantiateOptions(&InstantiateOptions{skipStart: true}) {
			t.Fatalf("isZeroInstantiateOptions returned true when skipStart=true")
		}
		typeSec := wasmtest.Section(1, wasmtest.Vec(
			wasmtest.FuncType(nil, nil),
			wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}),
		))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(1)))
		globalSec := wasmtest.Section(6, wasmtest.Vec([]byte{0x7f, 0x01, 0x41, 0x00, 0x0b}))
		exportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("get", 0, 1)))
		startSec := wasmtest.Section(8, wasmtest.ULEB(0))
		b0 := []byte{0x00, 0x41, 99, 0x24, 0x00, 0x0b}
		b1 := []byte{0x00, 0x23, 0x00, 0x0b}
		codeSec := wasmtest.Section(10, wasmtest.Vec(
			append([]byte{byte(len(b0))}, b0...),
			append([]byte{byte(len(b1))}, b1...),
		))
		c, err := Compile(NewRuntimeConfig(), bhlMod(typeSec, funcSec, globalSec, exportSec, startSec, codeSec))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		in, err := instantiateCore(c, InstantiateOptions{skipStart: true})
		if err != nil {
			t.Fatalf("instantiate with skipStart: %v", err)
		}
		defer in.Close()
		out, err := in.Invoke("get")
		if err != nil || len(out) != 1 || AsI32(out[0]) != 0 {
			t.Fatalf("get with skipStart=true = %v, %v; want 0 (start must not run)", out, err)
		}
	})

	t.Run("WAGO8_9_10_ValidationBoundsNilGuards", func(t *testing.T) {
		// WAGO-8: validateVoidTableEntry must reject non-funcref table 0.
		typeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, nil)))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0)))
		tableSec := wasmtest.Section(4, wasmtest.Vec([]byte{0x6f, 0x00, 0x01})) // externref table
		exportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("f", 0, 0)))
		body := []byte{0x00, 0x0b}
		codeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body))}, body...)))
		c, err := Compile(NewRuntimeConfig(), bhlMod(typeSec, funcSec, tableSec, exportSec, codeSec))
		if err != nil {
			t.Fatalf("compile externref-table: %v", err)
		}
		defer c.Close()
		in, err := Instantiate(c)
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer in.Close()
		if err := validateVoidTableEntry(in, 0); err == nil {
			t.Fatalf("expected validateVoidTableEntry to reject externref table 0")
		}

		// WAGO-10: nil *Compiled methods and zero-value Global.Set/SetV128 must not panic.
		var nilCompiled *Compiled
		if got := nilCompiled.ExportedFunctions(); got != nil {
			t.Fatalf("nil.ExportedFunctions = %v, want nil", got)
		}
		if got := nilCompiled.ExportedGlobals(); got != nil {
			t.Fatalf("nil.ExportedGlobals = %v, want nil", got)
		}
		if got := nilCompiled.ImportedGlobalCount(); got != 0 {
			t.Fatalf("nil.ImportedGlobalCount = %d, want 0", got)
		}
		if got := nilCompiled.LocalGlobalCount(); got != 0 {
			t.Fatalf("nil.LocalGlobalCount = %d, want 0", got)
		}
		if _, ok := nilCompiled.ExportedGlobal("x"); ok {
			t.Fatalf("nil.ExportedGlobal ok=true, want false")
		}
		zeroG := &Global{Type: ValI32, Mutable: true}
		if err := zeroG.Set(1); err == nil {
			t.Fatalf("expected error from zero-value Global.Set")
		}
		zeroV := &Global{Type: ValV128, Mutable: true}
		if err := zeroV.SetV128(V128{}); err == nil {
			t.Fatalf("expected error from zero-value Global.SetV128")
		}
	})

	t.Run("WAGO_LINK1_ForeignHostFuncRefGCTypes", func(t *testing.T) {
		bhlRequireFeatures(t, CoreFeatureGC|CoreFeatureReferenceTypes|CoreFeatureTypedFunctionReferences)
		cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3).WithBoundsChecks(BoundsChecksExplicit)
		rt := NewRuntime(WithRuntimeConfig(cfg))
		defer rt.Close()

		hfr, err := rt.NewGCHostFuncRef(
			callerSlotHostFunc(func(_ Caller, args, res []uint64) {
				res[0] = args[0]
			}),
			FuncSig{Params: []ValType{ValAnyRef}, Results: []ValType{ValAnyRef}},
		)
		if err != nil {
			t.Fatalf("NewGCHostFuncRef: %v", err)
		}
		defer hfr.Close()

		// Module B binds hfr first with type 0 = struct { i64 }, type 1 = struct { i32 }
		// (opposite index order from Module A so both share one Runtime GC domain while
		// hfr's exact signature uses index 0 = struct { i64 } whereas Module A has index 0 = struct { i32 }!).
		bTypeSec := wasmtest.Section(1, wasmtest.Vec(
			[]byte{0x5f, 0x01, 0x7e, 0x00},                   // 0: struct { i64 }
			[]byte{0x5f, 0x01, 0x7f, 0x00},                   // 1: struct { i32 }
			[]byte{0x60, 0x01, 0x63, 0x00, 0x01, 0x63, 0x00}, // 2: ((ref null 0)) -> (ref null 0)
			wasmtest.FuncType(nil, nil),                      // 3: () -> ()
		))
		bImportSec := wasmtest.Section(2, wasmtest.Vec(
			append(append(wasmtest.Name("env"), wasmtest.Name("id")...), 0x00, 0x02),
		))
		bFuncSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(3)))
		bExportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("touch", 0, 1)))
		// Allocate both types so both enter the shared domain's canonical type table.
		bBody := []byte{0x00, 0x42, 0x01, 0xfb, 0x00, 0x00, 0x1a, 0x41, 0x01, 0xfb, 0x00, 0x01, 0x1a, 0x0b}
		bCodeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(bBody))}, bBody...)))
		modB, err := rt.Compile(bhlMod(bTypeSec, bImportSec, bFuncSec, bExportSec, bCodeSec))
		if err != nil {
			t.Fatalf("compile modB: %v", err)
		}
		defer modB.Close()
		inB, err := rt.Instantiate(context.Background(), modB,
			WithGC(GCConfig{Profile: GCProfileDredge}),
			WithImports(NewImports().Function("env", "id", hfr)),
		)
		if err != nil {
			t.Fatalf("instantiate modB: %v", err)
		}
		defer inB.Close()

		// Module A has type 0 = struct { i32 }, type 1 = struct { i64 } (different index from hfr's type 0!).
		aTypeSec := wasmtest.Section(1, wasmtest.Vec(
			[]byte{0x5f, 0x01, 0x7f, 0x00},
			[]byte{0x5f, 0x01, 0x7e, 0x00},
			[]byte{0x60, 0x01, 0x63, 0x01, 0x01, 0x63, 0x01},
			wasmtest.FuncType(nil, []wasm.ValType{wasm.I64}),
		))
		aImportSec := wasmtest.Section(2, wasmtest.Vec(
			append(append(wasmtest.Name("env"), wasmtest.Name("id")...), 0x00, 0x02),
		))
		aFuncSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(3)))
		aExportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 1)))
		// i64.const 12345 (SLEB: 0xb9, 0xe0, 0x00); struct.new 1; call 0; struct.get 1 0
		aBody := []byte{0x00, 0x42, 0xb9, 0xe0, 0x00, 0xfb, 0x00, 0x01, 0x10, 0x00, 0xfb, 0x02, 0x01, 0x00, 0x0b}
		aCodeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(aBody))}, aBody...)))

		modA, err := rt.Compile(bhlMod(aTypeSec, aImportSec, aFuncSec, aExportSec, aCodeSec))
		if err != nil {
			t.Fatalf("compile modA: %v", err)
		}
		defer modA.Close()
		inA, err := rt.Instantiate(context.Background(), modA,
			WithGC(GCConfig{Profile: GCProfileDredge}),
			WithImports(NewImports().Function("env", "id", hfr)),
		)
		if err != nil {
			t.Fatalf("instantiate modA: %v", err)
		}
		defer inA.Close()
		out, err := inA.Invoke("run")
		if err != nil || len(out) != 1 || AsI64(out[0]) != 12345 {
			t.Fatalf("run with foreign HostFuncRef type index = %v, %v; want 12345", out, err)
		}
	})

	t.Run("WAGO_LINK3_DredgeGlobalTableInspection", func(t *testing.T) {
		bhlRequireFeatures(t, CoreFeatureGC|CoreFeatureReferenceTypes|CoreFeatureTypedFunctionReferences)
		cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3).WithBoundsChecks(BoundsChecksExplicit)
		rt := NewRuntime(WithRuntimeConfig(cfg))
		defer rt.Close()

		typeSec := wasmtest.Section(1, wasmtest.Vec(
			[]byte{0x5f, 0x01, 0x7f, 0x00},
			wasmtest.FuncType(nil, nil),
		))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(1)))
		globalSec := wasmtest.Section(6, wasmtest.Vec([]byte{0x63, 0x00, 0x01, 0xd0, 0x00, 0x0b}))
		exportSec := wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("init", 0, 0),
			wasmtest.ExportEntry("g", 3, 0),
		))
		body := []byte{0x00, 0x41, 55, 0xfb, 0x00, 0x00, 0x24, 0x00, 0x0b}
		codeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body))}, body...)))
		mod, err := rt.Compile(bhlMod(typeSec, funcSec, globalSec, exportSec, codeSec))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer mod.Close()
		in, err := rt.Instantiate(context.Background(), mod, WithGC(GCConfig{Profile: GCProfileDredge}))
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer in.Close()
		if in.gc == nil || in.gc.V6Store() == nil {
			t.Skip("requires v6 GC ExternVal store")
		}
		if _, err := in.Invoke("init"); err != nil {
			t.Fatalf("init: %v", err)
		}
		val, err := in.GlobalValue("g")
		if err != nil || val.GCRef().IsNull() {
			t.Fatalf("GlobalValue(g) = %v, %v", val, err)
		}
		if err := in.ReleaseGCRef(val.GCRef()); err != nil {
			t.Fatalf("ReleaseGCRef: %v", err)
		}
		gObj, err := in.ExportedGlobalObject("g")
		if err != nil {
			t.Fatalf("ExportedGlobalObject: %v", err)
		}
		val2, err := gObj.GetValue()
		if err != nil || val2.GCRef().IsNull() {
			t.Fatalf("Global.GetValue = %v, %v", val2, err)
		}
		if err := gObj.ReleaseGCRef(val2.GCRef()); err != nil {
			t.Fatalf("Global.ReleaseGCRef: %v", err)
		}
	})

	t.Run("WAGO2_1_ForeignExternValCastTrap", func(t *testing.T) {
		bhlRequireFeatures(t, CoreFeatureGC|CoreFeatureReferenceTypes|CoreFeatureTypedFunctionReferences)
		typeSec := wasmtest.Section(1, wasmtest.Vec(
			[]byte{0x5f, 0x01, 0x7f, 0x00},       // 0: struct { i32 }
			[]byte{0x5e, 0x7f, 0x00},             // 1: array i32
			[]byte{0x60, 0x01, 0x6f, 0x01, 0x7f}, // 2: (externref) -> i32
		))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(2), wasmtest.ULEB(2)))
		exportSec := wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("cast_struct", 0, 0),
			wasmtest.ExportEntry("cast_array", 0, 1),
		))
		b0 := []byte{0x00, 0x20, 0x00, 0xfb, 26, 0xfb, 22, 0x00, 0xfb, 0x02, 0x00, 0x00, 0x0b}
		b1 := []byte{0x00, 0x20, 0x00, 0xfb, 26, 0xfb, 22, 0x01, 0xfb, 15, 0x0b}
		codeSec := wasmtest.Section(10, wasmtest.Vec(
			append([]byte{byte(len(b0))}, b0...),
			append([]byte{byte(len(b1))}, b1...),
		))
		cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3).WithBoundsChecks(BoundsChecksExplicit)
		rt := NewRuntime(WithRuntimeConfig(cfg))
		defer rt.Close()
		mod, err := rt.Compile(bhlMod(typeSec, funcSec, exportSec, codeSec))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer mod.Close()
		in, err := rt.Instantiate(context.Background(), mod, WithGC(GCConfig{Profile: GCProfileDredge}))
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer in.Close()
		if in.gc == nil || in.gc.V6Store() == nil {
			t.Skip("requires v6 GC ExternVal store")
		}
		ext, err := in.NewExternRef("foreign-host-obj")
		if err != nil {
			t.Fatalf("NewExternRef: %v", err)
		}
		for _, name := range []string{"cast_struct", "cast_array"} {
			_, err := in.InvokeValues(context.Background(), name, ValueExternRef(ext))
			var trap *TrapError
			if !errors.As(err, &trap) || trap.Code != TrapCastFailure {
				t.Fatalf("%s on foreign ExternVal: err = %v, want TrapCastFailure", name, err)
			}
		}
	})

	t.Run("WAGO2_2_3_RefTestTableImportedAndGrow", func(t *testing.T) {
		collector, err := gc.NewCollector(gc.Config{}, nil)
		if err != nil {
			t.Fatalf("NewCollector: %v", err)
		}
		defer collector.Close()

		importedDesc := make([]byte, 8+4*8)
		binary.LittleEndian.PutUint32(importedDesc[0:4], 2)
		binary.LittleEndian.PutUint32(importedDesc[4:8], 4)
		i31Val := uint64(gc.I31New(7))
		binary.LittleEndian.PutUint64(importedDesc[8:16], i31Val)
		binary.LittleEndian.PutUint64(importedDesc[16:24], i31Val)

		localDesc := make([]byte, 8+3*8)
		binary.LittleEndian.PutUint32(localDesc[0:4], 1)
		binary.LittleEndian.PutUint32(localDesc[4:8], 3)

		st, err := newGCRefTestTableStateFor(collector, []gcRefTestTableSpec{
			{Descriptor: importedDesc, EntryBytes: 8, Kind: gcRefTableRoot, Imported: true},
			{Descriptor: localDesc, EntryBytes: 8, Kind: gcRefTableRoot, Imported: false},
		}, nil)
		if err != nil {
			t.Fatalf("newGCRefTestTableStateFor: %v", err)
		}

		// Simulate table.grow on local table 1 from size 1 to size 3.
		binary.LittleEndian.PutUint32(localDesc[0:4], 3)
		if err := st.setTable(collector, 1, 2, i31Val); err != nil {
			t.Fatalf("setTable on grown slot 2: %v", err)
		}
		if got := binary.LittleEndian.Uint64(localDesc[8+2*8:]); got != i31Val {
			t.Fatalf("grown slot 2 = %#x, want %#x", got, i31Val)
		}

		// drop(collector) MUST preserve importedDesc entries and clear localDesc entries.
		st.drop(collector)
		if got := binary.LittleEndian.Uint64(importedDesc[8:16]); got != i31Val {
			t.Fatalf("drop wiped imported table slot 0: got %#x, want %#x", got, i31Val)
		}
		if got := binary.LittleEndian.Uint64(localDesc[8+2*8:]); got != 0 {
			t.Fatalf("drop did not clear local table slot 2: got %#x, want 0", got)
		}
	})

	t.Run("WAGO2_4_5_ReferenceStoreNoDeadlock", func(t *testing.T) {
		typeSec := wasmtest.Section(1, wasmtest.Vec(
			wasmtest.FuncType(nil, nil),
			wasmtest.FuncType(nil, []wasm.ValType{wasm.FuncRef}),
		))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(1)))
		elemSec := wasmtest.Section(9, wasmtest.Vec([]byte{0x03, 0x00, 0x01, 0x00}))
		exportSec := wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("f", 0, 0),
			wasmtest.ExportEntry("get_f", 0, 1),
		))
		b0 := []byte{0x00, 0x0b}
		b1 := []byte{0x00, 0xd2, 0x00, 0x0b}
		codeSec := wasmtest.Section(10, wasmtest.Vec(
			append([]byte{byte(len(b0))}, b0...),
			append([]byte{byte(len(b1))}, b1...),
		))
		cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeatureReferenceTypes)
		rt := NewRuntime(WithRuntimeConfig(cfg))
		defer rt.Close()
		mod, err := rt.Compile(bhlMod(typeSec, funcSec, exportSec, elemSec, codeSec))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer mod.Close()
		in, err := rt.Instantiate(context.Background(), mod)
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer in.Close()
		out, err := in.Invoke("get_f")
		if err != nil || len(out) != 1 || out[0] == 0 {
			t.Fatalf("get_f = %v, %v", out, err)
		}
		ref := ValueOf(ValFuncRef, out[0]).FuncRef()
		done := make(chan struct{})
		go func() {
			defer close(done)
			var wg sync.WaitGroup
			for g := 0; g < 4; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; i < 100; i++ {
						if !in.FuncRefMatchesFunction(ref, 0) {
							t.Errorf("FuncRefMatchesFunction returned false")
							return
						}
					}
				}()
			}
			wg.Wait()
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("deadlock in FuncRefMatchesFunction / referenceStore")
		}
	})

	t.Run("WAGO2_7_CompoundConstExprNullExternConvert", func(t *testing.T) {
		bhlRequireFeatures(t, CoreFeatureGC|CoreFeatureReferenceTypes|CoreFeatureTypedFunctionReferences)
		typeSec := wasmtest.Section(1, wasmtest.Vec(
			[]byte{0x5f, 0x01, 0x6f, 0x00}, // 0: struct (field externref)
			wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}),
		))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(1)))
		globalSec := wasmtest.Section(6, wasmtest.Vec(
			[]byte{0x64, 0x00, 0x00, 0xd0, 0x6e, 0xfb, 27, 0xfb, 0x00, 0x00, 0x0b},
		))
		exportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("is_null", 0, 0)))
		body := []byte{0x00, 0x23, 0x00, 0xfb, 0x02, 0x00, 0x00, 0xd1, 0x0b}
		codeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body))}, body...)))
		cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3).WithBoundsChecks(BoundsChecksExplicit)
		c, err := Compile(cfg, bhlMod(typeSec, funcSec, globalSec, exportSec, codeSec))
		if err != nil {
			t.Fatalf("compile compound const expr: %v", err)
		}
		defer c.Close()
		in, err := Instantiate(c)
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer in.Close()
		out, err := in.Invoke("is_null")
		if err != nil || len(out) != 1 || AsI32(out[0]) != 1 {
			t.Fatalf("is_null = %v, %v; want 1", out, err)
		}
	})

	t.Run("WAGO3_1_4_ExternConversionTypeAndReplace", func(t *testing.T) {
		collector, err := gc.NewCollector(gc.Config{}, nil)
		if err != nil {
			t.Fatalf("NewCollector: %v", err)
		}
		defer collector.Close()
		store := newReferenceStore(true)
		conv, err := newGCExternConversionState(store, collector)
		if err != nil {
			t.Fatalf("newGCExternConversionState: %v", err)
		}
		defer conv.close()

		// WAGO3-4: replaceExtern overwriting a table slot must NOT destroy live entry.
		extWord, err := conv.externFromAny(uint64(gc.I31New(9)))
		if err != nil {
			t.Fatalf("externFromAny: %v", err)
		}
		if err := conv.replaceExtern(0, extWord); err != nil {
			t.Fatalf("replaceExtern insert: %v", err)
		}
		if err := conv.replaceExtern(extWord, 0); err != nil {
			t.Fatalf("replaceExtern clear: %v", err)
		}
		anyWord, err := conv.anyFromExtern(extWord)
		if err != nil || anyWord != uint64(gc.I31New(9)) {
			t.Fatalf("anyFromExtern after replaceExtern clear = (%#x, %v), want i31(9)", anyWord, err)
		}

		// WAGO3-1: stageExternConversionAnyArgument must enforce type and null checks.
		extTok, err := store.issueExternref("host-val")
		if err != nil {
			t.Fatalf("issueExternref: %v", err)
		}
		in := &Instance{gc: collector, refStore: store}
		nonNullAny := ValueTypeDescriptor{Kind: ValueTypeReference, Ref: ReferenceTypeDescriptor{Nullable: false, Heap: HeapTypeDescriptor{Abstract: AbstractHeapAny}}}
		if _, err := in.stageExternConversionAnyArgument(conv, 0, nonNullAny, 0); err == nil {
			t.Fatalf("expected error passing null for non-null anyref")
		}
		eqReq := ValueTypeDescriptor{Kind: ValueTypeReference, Ref: ReferenceTypeDescriptor{Nullable: true, Heap: HeapTypeDescriptor{Abstract: AbstractHeapEq}}}
		if _, err := in.stageExternConversionAnyArgument(conv, extTok, eqReq, 0); err == nil {
			t.Fatalf("expected error passing foreign externref for eqref param")
		}
		anyReq := ValueTypeDescriptor{Kind: ValueTypeReference, Ref: ReferenceTypeDescriptor{Nullable: true, Heap: HeapTypeDescriptor{Abstract: AbstractHeapAny}}}
		if _, err := in.stageExternConversionAnyArgument(conv, extTok, anyReq, 0); err != nil {
			t.Fatalf("expected foreign externref to satisfy anyref param, got: %v", err)
		}
	})

	t.Run("RT6_RangeSuspendedRootsSkipsClearedHole", func(t *testing.T) {
		state := &gcPublicState{}
		state.hostRootPlan = &compiledGCFrameRoots{}
		state.hostActivationCount = 1
		state.hostActivations[0] = gcHostActivation{callsite: 999, stack: nil, noFrame: false}
		var roots gcNativeFrameRoots
		if ok := roots.rangeSuspendedRoots(nil, state, func(gc.RootSlot) bool { return true }, nil); !ok {
			t.Fatalf("rangeSuspendedRoots returned false on cleared hole")
		}
	})

	t.Run("WAGO4_1_RuntimeCloseClosesUnreleasedGCDomain", func(t *testing.T) {
		bhlRequireFeatures(t, CoreFeatureGC|CoreFeatureReferenceTypes|CoreFeatureTypedFunctionReferences)
		cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3).WithBoundsChecks(BoundsChecksExplicit)
		rt := NewRuntime(WithRuntimeConfig(cfg))
		mod, err := rt.Compile(bhlStructModule())
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer mod.Close()
		in, err := rt.Instantiate(context.Background(), mod, WithGC(GCConfig{Profile: GCProfileDredge}))
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		out, err := in.Invoke("make")
		if err != nil || len(out) != 1 || out[0] == 0 {
			t.Fatalf("make: %v, %v", out, err)
		}
		if err := rt.Close(); err != nil {
			t.Fatalf("rt.Close: %v", err)
		}
		if err := rt.WaitClosed(context.Background()); err != nil {
			t.Fatalf("rt.WaitClosed: %v", err)
		}
		if in.referenceLifetime().snapshot().PhysicalResources {
			t.Fatalf("instance still retains physical resources after Runtime.Close with unreleased GCRef")
		}
		store := rt.referencesIfInitialized()
		store.mu.Lock()
		remainingTokens := len(store.objectTokensLocked())
		topo := store.gcTopologyLocked()
		remainingDomains := 0
		if topo != nil {
			remainingDomains = topo.n
		}
		store.mu.Unlock()
		if remainingTokens != 0 || remainingDomains != 0 {
			t.Fatalf("Runtime.Close leaked GC state: tokens=%d domains=%d", remainingTokens, remainingDomains)
		}
	})

	t.Run("WAGO4_3_NewFuncRefGlobalRevokesIndependent", func(t *testing.T) {
		typeSec := wasmtest.Section(1, wasmtest.Vec(
			wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}),
			wasmtest.FuncType(nil, []wasm.ValType{wasm.FuncRef}),
		))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(1)))
		elemSec := wasmtest.Section(9, wasmtest.Vec([]byte{0x03, 0x00, 0x01, 0x00}))
		exportSec := wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("f", 0, 0),
			wasmtest.ExportEntry("get_f", 0, 1),
		))
		b0 := []byte{0x00, 0x41, 7, 0x0b}
		b1 := []byte{0x00, 0xd2, 0x00, 0x0b}
		codeSec := wasmtest.Section(10, wasmtest.Vec(
			append([]byte{byte(len(b0))}, b0...),
			append([]byte{byte(len(b1))}, b1...),
		))
		cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeatureReferenceTypes).WithIndependentInstanceExecution(true)
		rt := NewRuntime(WithRuntimeConfig(cfg))
		defer rt.Close()
		mod, err := rt.Compile(bhlMod(typeSec, funcSec, exportSec, elemSec, codeSec))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer mod.Close()
		in, err := rt.Instantiate(context.Background(), mod)
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		out, err := in.Invoke("get_f")
		if err != nil || len(out) != 1 || out[0] == 0 {
			t.Fatalf("get_f = %v, %v", out, err)
		}
		ref := ValueOf(ValFuncRef, out[0]).FuncRef()
		// Even if we reset executionFlagNativeControlShared before NewFuncRefGlobal,
		// NewFuncRefGlobal itself must set it and retain owner physically.
		in.executionFlags.Store(executionFlagIndependent)
		g, err := rt.NewFuncRefGlobal(ref, false)
		if err != nil {
			t.Fatalf("NewFuncRefGlobal: %v", err)
		}
		if !in.nativeControlIsShared() {
			t.Fatalf("NewFuncRefGlobal did not revoke executionFlagIndependent on owner")
		}
		if err := in.Close(); err != nil {
			t.Fatalf("in.Close: %v", err)
		}
		if !in.referenceLifetime().snapshot().PhysicalResources {
			t.Fatalf("owner physically released while retained by NewFuncRefGlobal")
		}
		if err := g.Close(); err != nil {
			t.Fatalf("g.Close: %v", err)
		}
	})

	t.Run("WAGO4_9_CloseRacesEnsureMaterialized", func(t *testing.T) {
		typeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32})))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0)))
		exportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("f", 0, 0)))
		body := []byte{0x00, 0x41, 11, 0x0b}
		codeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body))}, body...)))
		c, err := Compile(NewRuntimeConfig(), bhlMod(typeSec, funcSec, exportSec, codeSec))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()

		for iter := 0; iter < 20; iter++ {
			in, err := Instantiate(c)
			if err != nil {
				t.Fatalf("instantiate %d: %v", iter, err)
			}
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = in.Invoke("f")
			}()
			go func() {
				defer wg.Done()
				_ = in.Close()
			}()
			wg.Wait()
			_ = in.Close()
		}
	})

	t.Run("GC2_2_3_GuestStorageAndNewGCArrayResultDredge", func(t *testing.T) {
		bhlRequireFeatures(t, CoreFeatureGC|CoreFeatureReferenceTypes|CoreFeatureTypedFunctionReferences)
		cfg := NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3).WithBoundsChecks(BoundsChecksExplicit)
		rt := NewRuntime(WithRuntimeConfig(cfg))
		defer rt.Close()

		typeSec := wasmtest.Section(1, wasmtest.Vec(
			[]byte{0x5e, 0x78, 0x01},                         // array (mut i8)
			[]byte{0x60, 0x01, 0x63, 0x00, 0x01, 0x63, 0x00}, // (param (ref null 0)) (result (ref null 0))
			wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}),
		))
		importSec := wasmtest.Section(2, wasmtest.Vec(
			append(append(wasmtest.Name("env"), wasmtest.Name("bounce")...), 0x00, 0x01),
		))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(2)))
		exportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 1)))
		body := []byte{0x00, 0x41, 0x04, 0xfb, 0x07, 0x00, 0x10, 0x00, 0x41, 0x00, 0xfb, 0x0d, 0x00, 0x0b}
		codeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body))}, body...)))

		hfr, err := rt.NewGCHostFuncRef(
			callerSlotHostFunc(func(caller Caller, args, res []uint64) {
				if err := caller.WithGuestStorage(func(s GuestStorage) error {
					ref, err := s.GCRef(args[0])
					if err != nil {
						return err
					}
					bs, info, err := s.GCArrayBytes(ref, GuestStorageWrite)
					if err != nil {
						return err
					}
					if info.Length != 4 || len(bs) != 4 {
						return fmt.Errorf("unexpected array len %d/%d", info.Length, len(bs))
					}
					bs[0] = 9
					return nil
				}); err != nil {
					panic(HostTrap{Err: err})
				}
				tok, err := caller.NewGCArrayResult(0, 4, func(dst []byte, info GuestGCArrayInfo) error {
					dst[0] = 88
					return nil
				})
				if err != nil {
					panic(HostTrap{Err: err})
				}
				res[0] = tok
			}),
			FuncSig{Params: []ValType{ValAnyRef}, Results: []ValType{ValAnyRef}},
		)
		if err != nil {
			t.Fatalf("NewGCHostFuncRef: %v", err)
		}
		defer hfr.Close()

		mod, err := rt.Compile(bhlMod(typeSec, importSec, funcSec, exportSec, codeSec))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer mod.Close()
		in, err := rt.Instantiate(context.Background(), mod,
			WithGC(GCConfig{Profile: GCProfileDredge}),
			WithImports(NewImports().Function("env", "bounce", hfr)),
		)
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer in.Close()
		out, err := in.Invoke("run")
		if err != nil || len(out) != 1 || AsI32(out[0]) != 88 {
			t.Fatalf("run = %v, %v; want 88", out, err)
		}
	})

	t.Run("PROF_DWARF2_MultiFuncTrapPC", func(t *testing.T) {
		typeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, nil)))
		funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(0)))
		exportSec := wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("ok", 0, 0),
			wasmtest.ExportEntry("boom", 0, 1),
		))
		b0 := []byte{0x00, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x0b}
		b1 := []byte{0x00, 0x00, 0x0b}
		codePayload := wasmtest.Vec(
			append([]byte{byte(len(b0))}, b0...),
			append([]byte{byte(len(b1))}, b1...),
		)
		codeSec := wasmtest.Section(10, codePayload)

		abbrev := []byte{0x01, 0x11, 0x00, 0x10, 0x17, 0x00, 0x00, 0x00}
		var infoBuf bytes.Buffer
		_ = binary.Write(&infoBuf, binary.LittleEndian, uint32(2+4+1+1+4))
		_ = binary.Write(&infoBuf, binary.LittleEndian, uint16(4))
		_ = binary.Write(&infoBuf, binary.LittleEndian, uint32(0))
		infoBuf.WriteByte(4)
		infoBuf.WriteByte(1)
		_ = binary.Write(&infoBuf, binary.LittleEndian, uint32(0))

		var hdr bytes.Buffer
		hdr.WriteByte(1)
		hdr.WriteByte(1)
		hdr.WriteByte(1)
		hdr.WriteByte(0)
		hdr.WriteByte(1)
		hdr.WriteByte(13)
		hdr.Write([]byte{0, 1, 1, 1, 1, 0, 0, 0, 1, 0, 0, 1})
		hdr.WriteByte(0)
		hdr.WriteString("file0.rs")
		hdr.Write([]byte{0, 0, 0, 0})
		hdr.WriteString("file1.rs")
		hdr.Write([]byte{0, 0, 0, 0})
		hdr.WriteByte(0)

		writeSLEB := func(buf *bytes.Buffer, v int64) {
			for {
				b := byte(v & 0x7f)
				v >>= 7
				if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
					buf.WriteByte(b)
					return
				}
				buf.WriteByte(b | 0x80)
			}
		}
		var prog bytes.Buffer
		// Sequence 1: pc=2..10 -> file0.rs:10
		prog.Write([]byte{0x00, 0x05, 0x02, 0x02, 0x00, 0x00, 0x00})
		prog.WriteByte(0x03)
		writeSLEB(&prog, 10-1)
		prog.WriteByte(0x01)
		prog.Write([]byte{0x02, 8})
		prog.Write([]byte{0x00, 0x01, 0x01})
		// Sequence 2: pc=11..14 -> file1.rs:55
		prog.Write([]byte{0x00, 0x05, 0x02, 0x0b, 0x00, 0x00, 0x00})
		prog.Write([]byte{0x04, 0x02})
		prog.WriteByte(0x03)
		writeSLEB(&prog, 55-1)
		prog.WriteByte(0x01)
		prog.Write([]byte{0x02, 3})
		prog.Write([]byte{0x00, 0x01, 0x01})

		var lb bytes.Buffer
		unitLen := uint32(2 + 4 + hdr.Len() + prog.Len())
		_ = binary.Write(&lb, binary.LittleEndian, unitLen)
		_ = binary.Write(&lb, binary.LittleEndian, uint16(4))
		_ = binary.Write(&lb, binary.LittleEndian, uint32(hdr.Len()))
		lb.Write(hdr.Bytes())
		lb.Write(prog.Bytes())

		wasmBytes := bhlMod(
			typeSec, funcSec, exportSec, codeSec,
			customSection(".debug_abbrev", abbrev),
			customSection(".debug_info", infoBuf.Bytes()),
			customSection(".debug_line", lb.Bytes()),
		)
		rt := NewRuntime()
		defer rt.Close()
		mod, err := rt.Compile(wasmBytes)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer mod.Close()
		in, err := rt.Instantiate(context.Background(), mod)
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer in.Close()
		_, err = in.Invoke("boom")
		var trap *TrapError
		if !errors.As(err, &trap) || len(trap.Frames) == 0 {
			t.Fatalf("expected *TrapError with frames, got %v", err)
		}
		if trap.Frames[0].File != "file1.rs" || trap.Frames[0].Line != 55 {
			t.Fatalf("multi-func trap frame[0] = %+v, want file1.rs:55", trap.Frames[0])
		}
	})
}
