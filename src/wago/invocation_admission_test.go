package wago

import (
	"context"
	"errors"
	"fmt"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/tests/support/wasmtest"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCallCancellationWhileWaitingForAdmission(t *testing.T) {
	c := MustCompile(benchAddOneModule())
	defer c.Close()
	in, err := Instantiate(c, InstantiateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	state := in.lockInvocation(0)
	released := false
	defer func() {
		if !released {
			state.unlockInvocation()
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := in.InvokeValues(ctx, "f", ValueI32(41)); done <- err }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Call = %v, want canceled", err)
		}
	case <-time.After(time.Second):
		state.unlockInvocation()
		released = true
		<-done
		t.Fatal("canceled Call remained blocked on invocation admission")
	}
	state.unlockInvocation()
	released = true
	out, err := in.InvokeValues(context.Background(), "f", ValueI32(41))
	if err != nil || len(out) != 1 || out[0].I32() != 42 {
		t.Fatalf("next Call = %v, %v", out, err)
	}
}

func TestInvocationGateOwnedBy(t *testing.T) {
	var in Instance
	state := in.ensurePluginState()
	id := newInvocationID()
	state.invokeMu.Lock()
	state.setInvocationIdentity(id)

	if !invocationGateOwnedBy(&in, id) {
		t.Fatal("active gate owner was not recognized")
	}
	if invocationGateOwnedBy(&in, id+1) {
		t.Fatal("unrelated invocation was recognized as gate owner")
	}

	state.setInvocationIdentity(0)
	state.invokeMu.Unlock()
	if invocationGateOwnedBy(&in, id) {
		t.Fatal("released gate owner remained recognized")
	}
}

func TestSameInvocationRelayReentry(t *testing.T) {
	var in Instance
	state := in.ensurePluginState()
	id := newInvocationID()
	state.invokeMu.Lock()
	state.setInvocationIdentity(id)
	defer func() {
		state.setInvocationIdentity(0)
		state.invokeMu.Unlock()
	}()

	t.Run("retained scope enables at self-owned gate", func(t *testing.T) {
		scope := NewSameInvocationReentryScope()
		defer scope.Close()
		admit, isolate := sameInvocationRelayReentry(&in, id, false, false, scope)
		if !admit || isolate {
			t.Fatal("retained scheduler scope did not admit its inactive relay")
		}
		if sameInvocationReentryScope(id) != scope {
			t.Fatal("retained scheduler scope was not enabled for the invocation")
		}
	})

	for _, test := range []struct {
		name         string
		requestedID  invocationID
		gateHeld     bool
		nativeActive bool
		closed       bool
	}{
		{name: "unrelated invocation", requestedID: id + 1},
		{name: "caller already holds gate", requestedID: id, gateHeld: true},
		{name: "live native activation", requestedID: id, nativeActive: true},
		{name: "closed scope", requestedID: id, closed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			scope := NewSameInvocationReentryScope()
			if test.closed {
				scope.Close()
			} else {
				defer scope.Close()
			}
			if admit, isolate := sameInvocationRelayReentry(&in, test.requestedID, test.gateHeld, test.nativeActive, scope); admit || isolate {
				t.Fatal("unsafe relay reentry was admitted")
			}
			if got := sameInvocationReentryScope(test.requestedID); got != nil {
				t.Fatalf("scope was enabled for rejected relay: %p", got)
			}
		})
	}

	t.Run("cross invocation isolates parked activation", func(t *testing.T) {
		scope := NewSameInvocationReentryScope()
		defer scope.Close()
		other := newInvocationID()
		scope.enable(other)
		admit, isolate := sameInvocationRelayReentry(&in, id, false, false, scope)
		if !admit || !isolate {
			t.Fatalf("cross-invocation relay = (%v, %v), want admitted and isolated", admit, isolate)
		}
	})
}

func TestHostRelayScratchIsolatedAndRestored(t *testing.T) {
	in := &Instance{
		serArgs:    []byte{1, 2, 3},
		results:    []byte{4, 5},
		trap:       []byte{6},
		resultVals: make([]uint64, 1, 3),
	}
	in.resultVals[0] = 7
	in.ic[0] = invokeCache{export: "outer", valid: true}
	in.icNext = 1
	state := in.ensurePluginState()
	state.hostInvokeCache = []*WasmFunc{{export: "outer"}}
	state.invokeCacheExtra = &invokeCacheOverflow{entries: []invokeCache{{export: "extra", valid: true}}}
	serArgs, results, trap := &in.serArgs[0], &in.results[0], &in.trap[0]
	resultVals := &in.resultVals[0]
	hostInvokeCache, invokeCacheExtra := state.hostInvokeCache, state.invokeCacheExtra
	hostInvokeCacheEntry := &hostInvokeCache[0]

	restore := in.prepareHostRelayScratch()
	if &in.serArgs[0] == serArgs || &in.results[0] == results || &in.trap[0] == trap || &in.resultVals[0] == resultVals {
		restore()
		t.Fatal("relay reused parked activation scratch")
	}
	if in.serArgs[0] != 0 || in.results[0] != 0 || in.trap[0] != 0 || in.resultVals[0] != 0 {
		restore()
		t.Fatal("relay scratch was not zero initialized")
	}
	if in.ic[0].valid || in.icNext != 0 || state.hostInvokeCache != nil || state.invokeCacheExtra == invokeCacheExtra || len(state.invokeCacheExtra.entries) != 1 || state.invokeCacheExtra.entries[0].valid {
		restore()
		t.Fatal("relay reused parked activation caches")
	}
	in.serArgs[0], in.results[0], in.trap[0], in.resultVals[0] = 8, 9, 10, 11
	in.ic[0] = invokeCache{export: "nested", valid: true}
	in.icNext = 2
	state.hostInvokeCache = []*WasmFunc{{export: "nested"}}
	state.invokeCacheExtra.entries[0] = invokeCache{export: "nested-extra", valid: true}
	restore()

	if &in.serArgs[0] != serArgs || &in.results[0] != results || &in.trap[0] != trap || &in.resultVals[0] != resultVals {
		t.Fatal("parked activation scratch was not reinstalled")
	}
	if in.serArgs[0] != 1 || in.results[0] != 4 || in.trap[0] != 6 || in.resultVals[0] != 7 {
		t.Fatal("relay overwrote parked activation scratch")
	}
	if in.ic[0].export != "outer" || in.icNext != 1 || &state.hostInvokeCache[0] != hostInvokeCacheEntry || state.invokeCacheExtra != invokeCacheExtra || state.invokeCacheExtra.entries[0].export != "extra" {
		t.Fatal("parked activation caches were not reinstalled")
	}
}

func TestHostRelayEngineBindsAndRestoresNativeControl(t *testing.T) {
	jm, err := coreruntime.NewJobMemoryGrowable(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer jm.Close()
	outerEngine, err := coreruntime.AcquireEngineWithStackBytes(coreruntime.DefaultNativeStackBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer coreruntime.ReleaseEngine(outerEngine)
	outerTrap := make([]byte, coreruntime.TrapBufferBytes)
	activeTrap := make([]byte, coreruntime.TrapBufferBytes)
	if err := jm.BindTrapCell(outerTrap); err != nil {
		t.Fatal(err)
	}
	jm.SetStackFence(outerEngine.StackLimit())
	ctrl := make([]byte, coreruntime.HostCtrlFrameBytes)
	if err := coreruntime.InitHostCtrlFrame(ctrl); err != nil {
		t.Fatal(err)
	}
	in := &Instance{eng: outerEngine, jm: jm, ctrl: ctrl}
	beforeCtrl := append([]byte(nil), ctrl...)

	restore, err := in.prepareHostRelayEngine(activeTrap, outerTrap)
	if err != nil {
		t.Fatal(err)
	}
	if in.eng == outerEngine || jm.StackFence() != in.eng.StackLimit() || !jm.HasTrapCell(activeTrap) {
		restore()
		t.Fatal("relay engine did not bind its stack fence and trap cell")
	}
	in.ctrl[0] ^= 0xff
	restore()

	if in.eng != outerEngine || jm.StackFence() != outerEngine.StackLimit() || !jm.HasTrapCell(outerTrap) {
		t.Fatal("parked engine native control was not restored")
	}
	if string(in.ctrl) != string(beforeCtrl) {
		t.Fatal("parked control frame was not restored")
	}
}

// admissionContext reports when a waiter reaches the cancellable wait.
type admissionContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *admissionContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestInvocationGateCanceledWaiters(t *testing.T) {
	for _, count := range []int{1, 64} {
		var gate invocationGate
		gate.Lock()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, count)
		for i := 0; i < count; i++ {
			waiter := &admissionContext{Context: ctx, waiting: make(chan struct{})}
			go func() { done <- gate.lockContext(waiter) }()
			<-waiter.waiting
		}
		cancel()
		for i := 0; i < count; i++ {
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("waiter = %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("waiter did not return")
			}
		}
		gate.Unlock()
		gate.Lock()
		gate.Unlock()
	}
}

func TestInvocationGateCancellationAtAdmission(t *testing.T) {
	for i := 0; i < 100; i++ {
		var gate invocationGate
		gate.Lock()
		base, cancel := context.WithCancel(context.Background())
		ctx := &admissionContext{Context: base, waiting: make(chan struct{})}
		done := make(chan error, 1)
		go func() { done <- gate.lockContext(ctx) }()
		<-ctx.waiting
		cancel()
		gate.Unlock()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("admission = %v", err)
		}
		gate.Lock()
		gate.Unlock()
	}
}

func TestCallDeadlineWhileCallbackOwnsAdmission(t *testing.T) {
	sig := wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32})
	c := MustCompile(returningImportModule(sig, []byte{0, 0x20, 0, 0x10, 0, 0x0b}))
	defer c.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	in, err := Instantiate(c, InstantiateOptions{Imports: testImports("env.f", func(v int32) int32 {
		once.Do(func() { close(entered); <-release })
		return v + 1
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	done := make(chan error, 1)
	go func() {
		out, err := in.InvokeValues(context.Background(), "g", ValueI32(41))
		if err == nil && (len(out) != 1 || out[0].I32() != 42) {
			err = fmt.Errorf("first call = %v", out)
		}
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("callback did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	waiter := make(chan error, 1)
	go func() { _, err := in.InvokeValues(ctx, "g", ValueI32(9)); waiter <- err }()
	select {
	case err := <-waiter:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("waiter = %v", err)
		}
	case <-time.After(time.Second):
		close(release)
		<-done
		<-waiter
		t.Fatal("deadline did not cancel admission")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	out, err := in.InvokeValues(context.Background(), "g", ValueI32(41))
	if err != nil || len(out) != 1 || out[0].I32() != 42 {
		t.Fatalf("next call = %v, %v", out, err)
	}
}

func BenchmarkCallAdmission(b *testing.B) {
	c := MustCompile(benchAddOneModule())
	defer c.Close()
	in, err := Instantiate(c, InstantiateOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer in.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := in.InvokeValues(context.Background(), "f", ValueI32(41)); err != nil {
			b.Fatal(err)
		}
	}
}

func TestInvocationGateUncontendedAllocations(t *testing.T) {
	var gate invocationGate
	allocations := testing.AllocsPerRun(100, func() {
		if err := gate.lockContext(context.Background()); err != nil {
			panic(err)
		}
		gate.Unlock()
	})
	if allocations != 0 {
		t.Fatalf("uncontended gate allocations = %v, want 0", allocations)
	}
}

func TestContextEntryCancellationWhileWaiting(t *testing.T) {
	for _, entry := range []string{"invoke", "host-token"} {
		t.Run(entry, func(t *testing.T) {
			in := &Instance{}
			state := in.lockInvocation(0)
			ctx, cancel := context.WithCancel(context.Background())
			contexts := invocationContextSetFor(ctx)
			cancel()
			done := make(chan error, 1)
			go func() {
				var err error
				if entry == "invoke" {
					_, err = in.invokeEntry("unused", nil, contexts, false, false)
				} else {
					_, err = in.invokeWithToken("unused", nil, contexts, newInvocationID(), false, false, nil)
				}
				done <- err
			}()
			select {
			case err := <-done:
				state.unlockInvocation()
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("entry = %v", err)
				}
			case <-time.After(time.Second):
				state.unlockInvocation()
				<-done
				t.Fatal("canceled context entry waited for admission")
			}
		})
	}
}

func TestInvocationGateConcurrentOwners(t *testing.T) {
	var gate invocationGate
	var owners atomic.Int32
	var workers sync.WaitGroup
	for i := 0; i < 16; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for j := 0; j < 100; j++ {
				gate.Lock()
				if owners.Add(1) != 1 {
					t.Error("multiple invocation owners")
				}
				goruntime.Gosched()
				if owners.Add(-1) != 0 {
					t.Error("invocation ownership changed")
				}
				gate.Unlock()
			}
		}()
	}
	done := make(chan struct{})
	go func() { workers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("invocation owner lost its wakeup")
	}
}
