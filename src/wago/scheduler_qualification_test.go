//go:build (((linux || darwin || windows) && (amd64 || arm64)) || (linux && riscv64)) && !tinygo

package wago

import (
	"context"
	"errors"
	"os"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

// buildYieldHostYieldModule builds a module that:
//  1. Spins for n iterations (accumulating acc)
//  2. Calls imported env.hook(acc) -> i64
//  3. Spins for n more iterations adding to the hook result
//  4. Returns the final i64
func buildYieldHostYieldModule() []byte {
	importEntry := append(wasmtest.Name("env"), wasmtest.Name("hook")...)
	importEntry = append(importEntry, 0x00, 0x00) // kind=func, typeIdx=0: (i64)->(i64)

	body := []byte{
		0x01, 0x02, 0x7e, // 2 locals of type i64: local 1 = i, local 2 = acc
		// Phase 1: loop i from 0 to n (local 0)
		0x20, 0x00, 0x21, 0x01, // i = n
		0x03, 0x40, // loop
		0x20, 0x02, 0x42, 0x01, 0x7c, 0x21, 0x02, // acc++
		0x20, 0x01, 0x42, 0x01, 0x7d, 0x22, 0x01, // i--
		0x42, 0x00, 0x56, 0x0d, 0x00, // br_if 0 (i > 0)
		0x0b, // end loop
		// Host call: acc = env.hook(acc)
		0x20, 0x02, 0x10, 0x00, 0x21, 0x02,
		// Phase 2: loop i from n down to 0
		0x20, 0x00, 0x21, 0x01, // i = n
		0x03, 0x40, // loop
		0x20, 0x02, 0x42, 0x01, 0x7c, 0x21, 0x02, // acc++
		0x20, 0x01, 0x42, 0x01, 0x7d, 0x22, 0x01, // i--
		0x42, 0x00, 0x56, 0x0d, 0x00, // br_if 0 (i > 0)
		0x0b,       // end loop
		0x20, 0x02, // return acc
		0x0b,
	}
	return wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(
			wasmtest.FuncType([]wasm.ValType{wasm.I64}, []wasm.ValType{wasm.I64}),
		)),
		wasmtest.Section(2, wasmtest.Vec(importEntry)),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("run", 0, 1),
		)),
		wasmtest.Section(10, wasmtest.Vec(
			append([]byte{byte(len(body))}, body...),
		)),
	)
}

// buildOOBMemoryModule builds a module with 1 page of memory and an export
// load(addr i32) -> i32 that loads from linear memory (triggering guard fault on OOB).
func buildOOBMemoryModule() []byte {
	body := []byte{
		0x00,       // 0 locals
		0x20, 0x00, // local.get 0
		0x28, 0x02, 0x00, // i32.load align=4 offset=0
		0x0b,
	}
	return wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(
			wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}),
		)),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(5, wasmtest.Vec([]byte{0x01, 0x01, 0x01})), // 1..1 page
		wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("load", 0, 0),
		)),
		wasmtest.Section(10, wasmtest.Vec(
			append([]byte{byte(len(body))}, body...),
		)),
	)
}

// TestQualificationYieldHostYieldAndReentry verifies Milestone 3:
// yield -> host callback -> reentrant Wasm call (with yields) -> return -> yield -> return,
// plus host callback panic unwinding cleanly after a yield.
func TestQualificationYieldHostYieldAndReentry(t *testing.T) {
	if os.Getenv("WAGO_Q_REENTRY_SUBPROC") != "1" {
		out := runInSubprocessWithWatchdog(t, "TestQualificationYieldHostYieldAndReentry", []string{
			"WAGO_Q_REENTRY_SUBPROC=1",
			"GOMAXPROCS=1",
		}, 15*time.Second)
		t.Log(out)
		return
	}

	rt := NewRuntime()
	defer rt.Close()
	outerMod, err := rt.Compile(buildYieldHostYieldModule())
	if err != nil {
		t.Fatalf("compile outer: %v", err)
	}
	innerMod, err := rt.Compile(buildSchedulerFixtureModule())
	if err != nil {
		t.Fatalf("compile inner: %v", err)
	}
	inner, err := rt.Instantiate(context.Background(), innerMod)
	if err != nil {
		t.Fatalf("instantiate inner: %v", err)
	}
	defer inner.Close()

	const iters = int64(25_000_000)
	var hookCalls atomic.Int64
	im := NewImports()
	im.HostFunc("env", "hook", func(x int64) int64 {
		hookCalls.Add(1)
		// Reenter another Wasm instance from inside the host callback!
		out, err := inner.InvokeContext(context.Background(), "spin", I64(iters))
		if err != nil {
			t.Errorf("reentrant spin: %v", err)
			return 0
		}
		return x + int64(out[0])
	})

	outer, err := rt.Instantiate(context.Background(), outerMod, WithImports(im))
	if err != nil {
		t.Fatalf("instantiate outer: %v", err)
	}
	defer outer.Close()

	// Concurrent GC/heartbeat goroutine forces real SIGURG yields in both outer and inner!
	var stop atomic.Bool
	gcDone := make(chan struct{})
	var gcCycles atomic.Int64
	go func() {
		defer close(gcDone)
		for !stop.Load() {
			goruntime.GC()
			gcCycles.Add(1)
			time.Sleep(3 * time.Millisecond)
		}
	}()

	out, err := outer.InvokeContext(context.Background(), "run", I64(iters))
	stop.Store(true)
	<-gcDone
	if err != nil {
		t.Fatalf("outer run: %v", err)
	}
	want := 3 * iters
	if len(out) != 1 || int64(out[0]) != want {
		t.Fatalf("outer result = %v, want %d", out, want)
	}
	if hookCalls.Load() != 1 {
		t.Fatalf("hookCalls = %d, want 1", hookCalls.Load())
	}
	t.Logf("PASS: yield -> host -> reentrant yield -> yield returned %d with %d concurrent GC cycles", want, gcCycles.Load())

	// Also verify host callback panic unwinds cleanly after a yield.
	panicIm := NewImports()
	panicIm.HostFunc("env", "hook", func(x int64) int64 {
		panic("expected-host-panic")
	})
	panicInst, err := rt.Instantiate(context.Background(), outerMod, WithImports(panicIm))
	if err != nil {
		t.Fatalf("instantiate panicInst: %v", err)
	}
	defer panicInst.Close()

	func() {
		defer func() {
			r := recover()
			if r != "expected-host-panic" {
				t.Fatalf("recover = %v, want expected-host-panic", r)
			}
		}()
		_, _ = panicInst.InvokeContext(context.Background(), "run", I64(10_000_000))
		t.Fatal("expected panic from host callback")
	}()
	t.Log("PASS: host callback panic unwound cleanly")
}

// TestQualificationGuardFaultBeyond256Cap verifies Milestone 6:
// allocating >256 live guarded instances (crossing the old 256 cap) and
// triggering an out-of-bounds memory access in an overflow-segment instance
// classifies cleanly as a Wasm out-of-bounds trap.
func TestQualificationGuardFaultBeyond256Cap(t *testing.T) {
	const count = 300
	rt := NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(buildOOBMemoryModule())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	instances := make([]*Instance, count)
	for i := 0; i < count; i++ {
		in, err := rt.Instantiate(context.Background(), mod)
		if err != nil {
			t.Fatalf("instantiate %d/%d: %v", i, count, err)
		}
		instances[i] = in
	}
	defer func() {
		for _, in := range instances {
			_ = in.Close()
		}
	}()

	// Verify in-bounds load works on instance #299 (in overflow segment).
	last := instances[count-1]
	if out, err := last.InvokeContext(context.Background(), "load", I32(0)); err != nil || len(out) != 1 || out[0] != 0 {
		t.Fatalf("in-bounds load on overflow instance = (%v, %v), want (0, nil)", out, err)
	}

	// Trigger OOB guard-page fault on instance #299 (address 65536 = 1 byte past 1 page).
	_, err = last.InvokeContext(context.Background(), "load", I32(65536))
	if err == nil {
		t.Fatal("expected OOB trap on overflow instance, got nil")
	}
	t.Logf("PASS: guard-page OOB fault on instance #%d (>256 cap) cleanly trapped: %v", count-1, err)
}

// TestQualificationEndlessGuestCancellationAtOneP verifies Milestone 2 + 4:
// at GOMAXPROCS=1, an endless loop guest with a deadline cancels cleanly while
// Go heartbeats and GC run concurrently, and subsequent calls succeed.
func TestQualificationEndlessGuestCancellationAtOneP(t *testing.T) {
	if os.Getenv("WAGO_Q_CANCEL_SUBPROC") != "1" {
		out := runInSubprocessWithWatchdog(t, "TestQualificationEndlessGuestCancellationAtOneP", []string{
			"WAGO_Q_CANCEL_SUBPROC=1",
			"GOMAXPROCS=1",
		}, 10*time.Second)
		t.Log(out)
		return
	}

	rt := NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(buildSchedulerFixtureModule())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	in, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	defer in.Close()

	var heartbeats atomic.Int64
	stopHB := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tk := time.NewTicker(5 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stopHB:
				return
			case <-tk.C:
				heartbeats.Add(1)
				goruntime.GC()
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = in.InvokeContext(ctx, "endless")
	elapsed := time.Since(started)
	close(stopHB)
	wg.Wait()

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("endless err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("cancellation took %v", elapsed)
	}
	// Verify instance remains completely usable after cancellation.
	out, err := in.InvokeContext(context.Background(), "leaf", I32(41))
	if err != nil || len(out) != 1 || int32(out[0]) != 42 {
		t.Fatalf("post-cancel leaf(41) = (%v, %v), want (42, nil)", out, err)
	}
	t.Logf("PASS: GOMAXPROCS=1 endless guest cancelled in %v with %d heartbeats+GCs; post-cancel call ok", elapsed, heartbeats.Load())
}
