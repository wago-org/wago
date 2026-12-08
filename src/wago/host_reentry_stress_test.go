//go:build (!tinygo && (amd64 || arm64)) || (linux && riscv64 && !tinygo && !wago_target_tinygo)

package wago

import (
	"context"
	"errors"
	gruntime "runtime"
	"sync"
	"testing"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	wruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

type crossInvocationRelayTestState struct {
	scope   *SameInvocationReentryScope
	parked  chan struct{}
	release chan struct{}
	outerID invocationID
}

func TestHostReentrySuspensionSwapsActivation(t *testing.T) {
	c := MustCompile(wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(wasmtest.Code([]byte{0x41, 0x2a, 0x0b}))),
	))
	defer c.Close()
	in, err := Instantiate(c, InstantiateOptions{forceSyncHost: true})
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()

	outerEngine := in.eng
	outerControl := offHeapSlicePtr(in.ctrl)
	outerResults := unsafe.SliceData(in.results)
	restore, err := in.prepareHostReentryState()
	if err != nil {
		t.Fatal(err)
	}
	nestedEngine := in.eng
	nestedControl := offHeapSlicePtr(in.ctrl)
	nestedResults := unsafe.SliceData(in.results)
	if nestedEngine == outerEngine || nestedResults == outerResults {
		restore()
		t.Fatal("host re-entry did not isolate its native activation")
	}
	in.jm.SetCustomCtx(nestedControl)

	caller := in.beginHostCallScope()
	suspension, err := SuspendHostReentry(caller)
	if err != nil {
		caller.scope.end(caller.generation, caller.parentGeneration)
		restore()
		t.Fatal(err)
	}
	if in.eng != outerEngine || unsafe.SliceData(in.results) != outerResults || in.jm.CaptureInstanceContext().CustomCtx != outerControl {
		caller.scope.end(caller.generation, caller.parentGeneration)
		restore()
		t.Fatal("suspension did not reinstall the outer activation")
	}
	in.results[0] = 42
	suspension.Resume()
	if in.eng != nestedEngine || unsafe.SliceData(in.results) != nestedResults || in.jm.CaptureInstanceContext().CustomCtx != nestedControl {
		caller.scope.end(caller.generation, caller.parentGeneration)
		restore()
		t.Fatal("resume did not reinstall the nested activation")
	}
	caller.scope.end(caller.generation, caller.parentGeneration)
	restore()
	if in.eng != outerEngine || unsafe.SliceData(in.results) != outerResults || in.results[0] != 42 || in.jm.CaptureInstanceContext().CustomCtx != outerControl {
		t.Fatal("final restore lost outer activation progress")
	}
}

func TestUnregisterHostControlClearsInvocationContext(t *testing.T) {
	c := MustCompile(benchReturningImportModule())
	defer c.Close()
	in, err := Instantiate(c, testImports("env.f", slotHostFunc(func(_ HostModule, args, results []uint64) {
		results[0] = args[0]
	})))
	if err != nil {
		t.Fatal(err)
	}
	ctrl := offHeapSlicePtr(in.ctrl)
	hostInvocationContexts.swap(ctrl, hostInvocationContext{id: newInvocationID()})
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := hostInvocationContexts.Load(ctrl); ok {
		t.Fatal("unregistered control frame retained a recyclable invocation identity")
	}
}

func TestHostReentryPrivateActivationPreservesI64HostResult(t *testing.T) {
	sig := wasmtest.FuncType(nil, []wasm.ValType{wasm.I64})
	importEntry := append(append(wasmtest.Name("env"), wasmtest.Name("value")...), 0x00, 0x00)
	c := MustCompile(wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(sig)),
		wasmtest.Section(2, wasmtest.Vec(importEntry)),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 1))),
		wasmtest.Section(10, wasmtest.Vec(wasmtest.Code([]byte{0x10, 0x00, 0x0b}))),
	))
	defer c.Close()
	imports := testImports("env.value", slotHostFunc(func(_ HostModule, _ []uint64, results []uint64) {
		results[0] = 0x300000002
	}))
	in, err := Instantiate(c, InstantiateOptions{Imports: imports, forceSyncHost: true})
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	for i := 0; i < 100; i++ {
		restore, err := in.prepareHostReentryState()
		if err != nil {
			t.Fatal(err)
		}
		got, callErr := in.Invoke("run")
		restore()
		if callErr != nil || len(got) != 1 || got[0] != 0x300000002 {
			t.Fatalf("iteration %d: result=%v err=%v", i, got, callErr)
		}
	}
}

func TestCrossInvocationRelayPreservesI64HostResult(t *testing.T) {
	voidSig := wasmtest.FuncType(nil, nil)
	i64Sig := wasmtest.FuncType(nil, []wasm.ValType{wasm.I64})
	waitImport := append(append(wasmtest.Name("env"), wasmtest.Name("wait")...), 0x00, 0x00)
	valueImport := append(append(wasmtest.Name("env"), wasmtest.Name("value")...), 0x00, 0x01)
	cfg := NewRuntimeConfig().WithOptimization("prepared-bounded-entry", false)
	calleeCode, err := Compile(cfg, wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(voidSig, i64Sig)),
		wasmtest.Section(2, wasmtest.Vec(waitImport, valueImport)),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(1))),
		wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("blocker", 0, 2),
			wasmtest.ExportEntry("unblocker", 0, 3),
		)),
		wasmtest.Section(10, wasmtest.Vec(
			wasmtest.Code([]byte{0x10, 0x00, 0x0b}),
			wasmtest.Code([]byte{0x10, 0x01, 0x0b}),
		)),
	))
	if err != nil {
		t.Fatal(err)
	}
	defer calleeCode.Close()

	callImport := append(append(wasmtest.Name("env"), wasmtest.Name("call")...), 0x00, 0x00)
	callerCode, err := Compile(cfg, wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(i64Sig)),
		wasmtest.Section(2, wasmtest.Vec(callImport)),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 1))),
		wasmtest.Section(10, wasmtest.Vec(wasmtest.Code([]byte{0x10, 0x00, 0x0b}))),
	))
	if err != nil {
		t.Fatal(err)
	}
	defer callerCode.Close()

	var stateMu sync.Mutex
	var state *crossInvocationRelayTestState
	var callee *Instance
	calleeImports := NewImports()
	calleeImports.HostFunc("env", "wait", CallerHostCallFunc(func(caller Caller, _ HostCall) {
		stateMu.Lock()
		current := state
		stateMu.Unlock()
		current.outerID = caller.instanceHostModule.invocationID
		current.scope.enable(current.outerID)
		unmarkNativeActiveID(callee, current.outerID)
		close(current.parked)
		<-current.release
		markNativeActiveID(callee, current.outerID)
	})).Params()
	calleeImports.HostFunc("env", "value", CallerHostCallFunc(func(_ Caller, call HostCall) {
		call.ResultSlots()[0] = 0x300000002
	})).Results(ValI64)
	callee, err = Instantiate(calleeCode, InstantiateOptions{Imports: calleeImports, forceSyncHost: true})
	if err != nil {
		t.Fatal(err)
	}
	defer callee.Close()

	callerImports := NewImports()
	callerImports.HostFunc("env", "call", CallerHostCallFunc(func(caller Caller, call HostCall) {
		stateMu.Lock()
		current := state
		stateMu.Unlock()
		current.scope.enable(caller.instanceHostModule.invocationID)
		caller.instanceHostModule.scope.bindReentryOwner(
			caller.instanceHostModule.generation, current.scope.Context(context.Background()), unsafe.Pointer(callee),
		)
		relayCaller := caller.instanceHostModule
		relayCaller.invocationID = current.outerID
		got, callErr := callee.InvokeFromHost(current.scope.Context(context.Background()), relayCaller, "unblocker")
		if callErr != nil {
			panic(HostTrap{Err: callErr})
		}
		call.ResultSlots()[0] = got[0]
	})).Results(ValI64)
	caller, err := Instantiate(callerCode, InstantiateOptions{Imports: callerImports, forceSyncHost: true})
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()

	for i := 0; i < 1_000; i++ {
		current := &crossInvocationRelayTestState{
			scope: NewSameInvocationReentryScope(), parked: make(chan struct{}), release: make(chan struct{}),
		}
		stateMu.Lock()
		state = current
		stateMu.Unlock()
		blockerDone := make(chan error, 1)
		go func() {
			_, callErr := callee.InvokeContext(current.scope.Context(context.Background()), "blocker")
			blockerDone <- callErr
		}()
		<-current.parked
		got, callErr := caller.InvokeContext(current.scope.Context(context.Background()), "run")
		close(current.release)
		blockerErr := <-blockerDone
		current.scope.Close()
		if blockerErr != nil || callErr != nil || len(got) != 1 || got[0] != 0x300000002 {
			t.Fatalf("iteration %d: blocker=%v result=%v err=%v", i, blockerErr, got, callErr)
		}
	}
}

func TestNestedHostReentryPreservesConfiguredNativeStack(t *testing.T) {
	sig := wasmtest.FuncType(nil, []wasm.ValType{wasm.I32})
	reenter := append(append(wasmtest.Name("env"), wasmtest.Name("reenter")...), 0x00, 0x00)
	observe := append(append(wasmtest.Name("env"), wasmtest.Name("observe")...), 0x00, 0x00)
	moduleBytes := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(sig)),
		wasmtest.Section(2, wasmtest.Vec(reenter, observe)),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("inner", 0, 2),
			wasmtest.ExportEntry("outer", 0, 3),
		)),
		wasmtest.Section(10, wasmtest.Vec(
			wasmtest.Code([]byte{0x10, 0x01, 0x0b}),
			wasmtest.Code([]byte{0x10, 0x00, 0x0b}),
		)),
	)
	const stackBytes = 8 << 20
	rt := NewRuntime(WithRuntimeConfig(NewRuntimeConfig().WithNativeStackBytes(stackBytes)))
	defer rt.Close()
	module, err := rt.Compile(moduleBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer module.Close()
	var in *Instance
	in, err = rt.Instantiate(context.Background(), module, WithImports(testImports("env.reenter", slotHostFunc(func(mod HostModule, _ []uint64, results []uint64) {
		got, callErr := in.InvokeFromHost(context.Background(), mod, "inner")
		if callErr != nil {
			panic(HostTrap{Err: callErr})
		}
		results[0] = got[0]
	}), "env.observe", slotHostFunc(func(_ HostModule, _ []uint64, results []uint64) {
		results[0] = in.eng.StackBytes()
	}))), WithSynchronousHostCalls(), WithInvokeCacheSlots(6))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	outerCache := in.pluginState.Load().invokeCacheExtra
	// Replace the observe import after instantiation is not supported, so inspect
	// the private re-entry engine directly while preserving the same state swap
	// used by InvokeFromHost.
	restore, err := in.prepareHostReentryState()
	if err != nil {
		t.Fatal(err)
	}
	if nestedCache := in.pluginState.Load().invokeCacheExtra; nestedCache == nil || nestedCache == outerCache || len(nestedCache.entries) != 2 {
		restore()
		t.Fatal("host reentry did not isolate configured invoke cache overflow")
	}
	if got := in.eng.StackBytes(); got != stackBytes || in.eng.StackTop()&15 != 0 {
		restore()
		t.Fatalf("nested host re-entry stack = %d bytes, top %#x", got, in.eng.StackTop())
	}
	restore()
	if in.pluginState.Load().invokeCacheExtra != outerCache {
		t.Fatal("host reentry did not restore configured invoke cache overflow")
	}
	if got := in.eng.StackBytes(); got != stackBytes {
		t.Fatalf("restored outer stack = %d bytes, want %d", got, uint64(stackBytes))
	}
	got, err := in.Invoke("outer")
	if err != nil || len(got) != 1 || got[0] != stackBytes {
		t.Fatalf("nested host-observed stack = %v, %v; want [%d]", got, err, uint64(stackBytes))
	}
}

func TestNestedHostReentryRestorePropagatesCloseInterrupt(t *testing.T) {
	c := MustCompile(wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, nil))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(wasmtest.Code([]byte{0x0b}))),
	))
	defer c.Close()
	in, err := Instantiate(c, InstantiateOptions{
		forceSyncHost: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if err := in.beginInvocation(); err != nil {
		t.Fatal(err)
	}
	defer in.endInvocation()

	outerTrap := in.trap
	restore, err := in.prepareHostReentryState()
	if err != nil {
		t.Fatal(err)
	}
	nestedTrap := in.trap
	if &nestedTrap[0] == &outerTrap[0] {
		restore()
		t.Fatal("host re-entry reused the parked outer trap cell")
	}
	if err := in.Close(); err != nil {
		restore()
		t.Fatal(err)
	}
	// Entry must preserve the published interrupt without help from retries.
	in.closeState.Load().interruptStop()
	if got := wruntime.PreparedIntTrapCode(nestedTrap); got != wruntime.TrapInterrupted {
		restore()
		t.Fatalf("nested trap after close = %v, want interrupted", got)
	}
	if err := in.c.ensureLazyCompiled(0); err != nil {
		restore()
		t.Fatal(err)
	}
	entry := in.base + uintptr(in.c.Entry[0])
	callErr := in.callNativeSyncWithTrapContext(entry, nestedTrap, nil)
	var trap *wruntime.TrapError
	if !errors.As(callErr, &trap) || trap.Code != wruntime.TrapInterrupted {
		restore()
		t.Fatalf("nested entry after close = %v, want interrupted", callErr)
	}
	restore()
	if got := wruntime.PreparedIntTrapCode(outerTrap); got != wruntime.TrapInterrupted {
		t.Fatalf("restored outer trap after close = %v, want interrupted", got)
	}
}

// TestNestedHostReentrySurvivesGCAndTrap exercises two live native activations
// for one instance: outer wasm -> Go host -> inner wasm. The inner trap must
// unwind only the nested activation; the host callback and outer wasm call then
// continue with intact control frames and foreign-stack state.
func TestNestedHostReentrySurvivesGCAndTrap(t *testing.T) {
	i32 := []wasm.ValType{wasm.I32}
	sig := wasmtest.FuncType(i32, i32)
	imp := append(append(wasmtest.Name("env"), wasmtest.Name("reenter")...), 0x00, 0x00)
	mod := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(sig)),
		wasmtest.Section(2, wasmtest.Vec(imp)),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("inner", 0, 1),
			wasmtest.ExportEntry("outer", 0, 2),
		)),
		wasmtest.Section(10, wasmtest.Vec(
			// inner(x): trap when x==0, otherwise x+1.
			wasmtest.Code([]byte{0x20, 0x00, 0x45, 0x04, 0x40, 0x00, 0x0b, 0x20, 0x00, 0x41, 0x01, 0x6a, 0x0b}),
			// outer(x): reenter(x)+2.
			wasmtest.Code([]byte{0x20, 0x00, 0x10, 0x00, 0x41, 0x02, 0x6a, 0x0b}),
		)),
	)
	c := MustCompile(mod)
	var in *Instance
	hostCalls, nestedTraps := 0, 0
	var err error
	in, err = Instantiate(c, InstantiateOptions{Imports: testImports("env.reenter", slotHostFunc(func(mod HostModule, p, r []uint64) {
		hostCalls++
		gruntime.GC()
		out, callErr := in.InvokeFromHost(context.Background(), mod, "inner", p[0])
		if callErr != nil {
			nestedTraps++
			r[0] = I32(40)
			return
		}
		r[0] = out[0]
	}))})
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	defer in.Close()

	for i := 0; i < 100; i++ {
		out, err := in.Invoke("outer", I32(5))
		if err != nil || AsI32(out[0]) != 8 {
			t.Fatalf("outer(5) iteration %d = %v, %v; want 8", i, out, err)
		}
		out, err = in.Invoke("outer", I32(0))
		if err != nil || AsI32(out[0]) != 42 {
			t.Fatalf("outer(0) iteration %d = %v, %v; want recovered 42", i, out, err)
		}
	}
	if hostCalls != 200 || nestedTraps != 100 {
		t.Fatalf("host calls/traps = %d/%d, want 200/100", hostCalls, nestedTraps)
	}
}
