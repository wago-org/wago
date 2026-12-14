//go:build (((linux || darwin || windows) && (amd64 || arm64)) || (linux && riscv64)) && !tinygo

package wago

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	goruntime "runtime"
	"runtime/pprof"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

// buildSpinModule builds a minimal private numeric module with:
//   - spin(iters i64) -> i64: pure register countdown loop (no memory, no imports)
//   - endless(): infinite loop (loop { br 0 })
//   - leaf(x i32) -> i32: bounded straight-line leaf (x + 1)
func buildSchedulerFixtureModule() []byte {
	// spin(n i64) -> i64:
	//   local.get 0
	//   loop (param i64) (result i64) -> simpler: use local 0 as counter, local 1 as acc
	//   (loop
	//     (local.set 1 (i64.add (local.get 1) (i64.const 1)))
	//     (local.set 0 (i64.sub (local.get 0) (i64.const 1)))
	//     (br_if 0 (i64.gt_u (local.get 0) (i64.const 0))))
	//   (local.get 1)
	spinBody := []byte{
		0x01, 0x01, 0x7e, // 1 local of type i64 (local 1 = acc)
		0x03, 0x40, // loop
		0x20, 0x01, // local.get 1
		0x42, 0x01, // i64.const 1
		0x7c,       // i64.add
		0x21, 0x01, // local.set 1
		0x20, 0x00, // local.get 0
		0x42, 0x01, // i64.const 1
		0x7d,       // i64.sub
		0x22, 0x00, // local.tee 0
		0x42, 0x00, // i64.const 0
		0x56,       // i64.gt_u
		0x0d, 0x00, // br_if 0
		0x0b,       // end loop
		0x20, 0x01, // local.get 1
		0x0b, // end func
	}
	endlessBody := []byte{
		0x00,       // 0 locals
		0x03, 0x40, // loop
		0x0c, 0x00, // br 0
		0x0b, // end loop
		0x0b, // end func
	}
	leafBody := []byte{
		0x00,       // 0 locals
		0x20, 0x00, // local.get 0
		0x41, 0x01, // i32.const 1
		0x6a, // i32.add
		0x0b, // end func
	}
	return wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(
			wasmtest.FuncType([]wasm.ValType{wasm.I64}, []wasm.ValType{wasm.I64}),
			wasmtest.FuncType(nil, nil),
			wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}),
		)),
		wasmtest.Section(3, wasmtest.Vec(
			wasmtest.ULEB(0),
			wasmtest.ULEB(1),
			wasmtest.ULEB(2),
		)),
		wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("spin", 0, 0),
			wasmtest.ExportEntry("endless", 0, 1),
			wasmtest.ExportEntry("leaf", 0, 2),
		)),
		wasmtest.Section(10, wasmtest.Vec(
			append([]byte{byte(len(spinBody))}, spinBody...),
			append([]byte{byte(len(endlessBody))}, endlessBody...),
			append([]byte{byte(len(leafBody))}, leafBody...),
		)),
	)
}

// buildProgressModule builds a private numeric module with 1 page of linear memory
// and a function step(iters i64) that increments mem[0] (u64) every 1024 iterations,
// allowing external observation of actual guest progress separate from raw-loop tests.
func buildProgressFixtureModule() []byte {
	// loop:
	//   acc++
	//   if (acc & 1023) == 0 { mem[0] = acc }
	//   n--
	//   br_if 0 (n > 0)
	// return acc
	stepBody := []byte{
		0x01, 0x01, 0x7e, // 1 local of type i64 (local 1 = acc)
		0x03, 0x40, // loop
		0x20, 0x01, 0x42, 0x01, 0x7c, 0x22, 0x01, // local.tee 1 (acc + 1)
		0x42, 0xff, 0x07, // i64.const 1023 (SLEB128: 0xff 0x07)
		0x83,       // i64.and
		0x50,       // i64.eqz
		0x04, 0x40, // if
		0x41, 0x00, // i32.const 0
		0x20, 0x01, // local.get 1
		0x37, 0x03, 0x00, // i64.store align=8 offset=0
		0x0b,                                     // end if
		0x20, 0x00, 0x42, 0x01, 0x7d, 0x22, 0x00, // local.tee 0 (n - 1)
		0x42, 0x00, 0x56, // i64.gt_u 0
		0x0d, 0x00, // br_if 0
		0x0b,       // end loop
		0x20, 0x01, // local.get 1
		0x0b, // end func
	}
	return wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(
			wasmtest.FuncType([]wasm.ValType{wasm.I64}, []wasm.ValType{wasm.I64}),
		)),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(5, wasmtest.Vec([]byte{0x01, 0x01, 0x01})), // 1..1 page memory
		wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("step", 0, 0),
			wasmtest.ExportEntry("memory", 2, 0),
		)),
		wasmtest.Section(10, wasmtest.Vec(
			append([]byte{byte(len(stepBody))}, stepBody...),
		)),
	)
}

// buildSleepingHostModule builds a module that imports env.sleep() and calls it.
func buildSleepingHostModule() []byte {
	body := []byte{
		0x00,       // 0 locals
		0x10, 0x00, // call 0 (env.sleep)
		0x0b, // end
	}
	importEntry := append(wasmtest.Name("env"), wasmtest.Name("sleep")...)
	importEntry = append(importEntry, 0x00, 0x00) // kind=func, typeIdx=0
	return wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(
			wasmtest.FuncType(nil, nil),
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

func currentThreadCreateCount() int {
	p := pprof.Lookup("threadcreate")
	if p == nil {
		return -1
	}
	return p.Count()
}

// runInSubprocessWithWatchdog executes a named test function in a disposable
// child process with an external watchdog deadline independent of the child's Ps.
func runInSubprocessWithWatchdog(t *testing.T, testName string, env []string, timeout time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+testName+"$", "-test.v")
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("subprocess %s wedged and exceeded watchdog %v:\n%s", testName, timeout, string(out))
	}
	if err != nil {
		t.Fatalf("subprocess %s failed (%v):\n%s", testName, err, string(out))
	}
	return string(out)
}

// TestBaselineCPUFanOutThreads reproduces CPU-bound fan-out at fixed GOMAXPROCS
// and records OS thread creation growth + competing Go heartbeat behavior.
func TestBaselineCPUFanOutThreads(t *testing.T) {
	if os.Getenv("WAGO_BASELINE_SUBPROC") != "1" {
		for _, procs := range []int{1, 4} {
			t.Run(fmt.Sprintf("GOMAXPROCS=%d", procs), func(t *testing.T) {
				out := runInSubprocessWithWatchdog(t, "TestBaselineCPUFanOutThreads", []string{
					"WAGO_BASELINE_SUBPROC=1",
					fmt.Sprintf("GOMAXPROCS=%d", procs),
				}, 15*time.Second)
				t.Log(out)
			})
		}
		return
	}

	rt := NewRuntime()
	defer rt.Close()
	modBytes := buildSchedulerFixtureModule()
	compiled, err := rt.Compile(modBytes)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	iters := int64(30_000_000) // ~10-20ms per guest on Apple Silicon
	if goruntime.GOARCH == "riscv64" {
		iters = 1_500_000 // keep 1/8/32/64 fan-out well inside the 15s watchdog on in-order RV64 runners
	}
	for _, n := range []int{1, 8, 32, 64} {
		instances := make([]*Instance, n)
		for i := 0; i < n; i++ {
			in, err := rt.Instantiate(context.Background(), compiled)
			if err != nil {
				t.Fatalf("instantiate %d/%d: %v", i, n, err)
			}
			instances[i] = in
		}

		threadsBefore := currentThreadCreateCount()
		var heartbeats atomic.Int64
		stopHB := make(chan struct{})
		hbDone := make(chan struct{})
		go func() {
			defer close(hbDone)
			tick := time.NewTicker(2 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-stopHB:
					return
				case <-tick.C:
					heartbeats.Add(1)
				}
			}
		}()

		start := time.Now()
		var wg sync.WaitGroup
		wg.Add(n)
		for i := 0; i < n; i++ {
			go func(in *Instance) {
				defer wg.Done()
				out, err := in.InvokeContext(context.Background(), "spin", I64(iters))
				if err != nil {
					t.Errorf("spin: %v", err)
					return
				}
				if len(out) != 1 || int64(out[0]) != iters {
					t.Errorf("spin result = %v, want %d", out, iters)
				}
			}(instances[i])
		}
		wg.Wait()
		elapsed := time.Since(start)
		close(stopHB)
		<-hbDone
		threadsAfter := currentThreadCreateCount()

		for _, in := range instances {
			_ = in.Close()
		}
		t.Logf("GOMAXPROCS=%d fanout=%d elapsed=%v threads_before=%d threads_after=%d delta=%d heartbeats=%d",
			goruntime.GOMAXPROCS(0), n, elapsed, threadsBefore, threadsAfter, threadsAfter-threadsBefore, heartbeats.Load())
	}
}

// TestBaselineObservableProgressAndGC verifies forced Go GC and observable guest
// progress under GOMAXPROCS=1 in a watchdog-protected subprocess.
func TestBaselineObservableProgressAndGC(t *testing.T) {
	if os.Getenv("WAGO_BASELINE_GC_SUBPROC") != "1" {
		out := runInSubprocessWithWatchdog(t, "TestBaselineObservableProgressAndGC", []string{
			"WAGO_BASELINE_GC_SUBPROC=1",
			"GOMAXPROCS=1",
		}, 15*time.Second)
		t.Log(out)
		return
	}

	rt := NewRuntime()
	defer rt.Close()
	compiled, err := rt.Compile(buildProgressFixtureModule())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	in, err := rt.Instantiate(context.Background(), compiled)
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	defer in.Close()

	var gcCount atomic.Int64
	stopGC := make(chan struct{})
	gcDone := make(chan struct{})
	go func() {
		defer close(gcDone)
		for {
			select {
			case <-stopGC:
				return
			default:
				goruntime.GC()
				gcCount.Add(1)
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()

	const iters = int64(80_000_000)
	out, err := in.InvokeContext(context.Background(), "step", I64(iters))
	close(stopGC)
	<-gcDone
	if err != nil {
		t.Fatalf("step: %v", err)
	}
	if len(out) != 1 || int64(out[0]) != iters {
		t.Fatalf("step result = %v, want %d", out, iters)
	}
	mem := in.Memory()
	if mem == nil {
		t.Fatal("missing memory")
	}
	raw := mem.UnsafeBytes()
	if len(raw) < 8 {
		t.Fatalf("memory too short: %d", len(raw))
	}
	observed := binary.LittleEndian.Uint64(raw[:8])
	t.Logf("GOMAXPROCS=1 observed_progress=%d gc_cycles=%d threads=%d",
		observed, gcCount.Load(), currentThreadCreateCount())
}

// TestBaseline1000SleepingDeadlineCallbacks tests 1,000 simultaneous sleeping
// host callbacks with deadlines to establish the baseline scaling behavior.
func TestBaseline1000SleepingDeadlineCallbacks(t *testing.T) {
	if goruntime.GOOS == "linux" {
		t.Skip("Linux SetInterruptDeadline retains the 64-slot kernel timer pool until Milestone 4 Linux port")
	}
	if os.Getenv("WAGO_BASELINE_DL_SUBPROC") != "1" {
		out := runInSubprocessWithWatchdog(t, "TestBaseline1000SleepingDeadlineCallbacks", []string{
			"WAGO_BASELINE_DL_SUBPROC=1",
		}, 20*time.Second)
		t.Log(out)
		return
	}

	const count = 1000
	rt := NewRuntime()
	defer rt.Close()
	compiled, err := rt.Compile(buildSleepingHostModule())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	release := make(chan struct{})
	var entered atomic.Int64
	im := NewImports()
	im.HostFunc("env", "sleep", func() {
		entered.Add(1)
		<-release
	})

	threadsBefore := currentThreadCreateCount()
	instances := make([]*Instance, count)
	for i := 0; i < count; i++ {
		in, err := rt.Instantiate(context.Background(), compiled, WithImports(im))
		if err != nil {
			t.Fatalf("instantiate %d/%d: %v", i, count, err)
		}
		instances[i] = in
	}

	var wg sync.WaitGroup
	var errs atomic.Int64
	wg.Add(count)
	for i := 0; i < count; i++ {
		go func(in *Instance) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := in.InvokeValues(ctx, "run"); err != nil {
				errs.Add(1)
			}
		}(instances[i])
	}

	deadline := time.Now().Add(5 * time.Second)
	for entered.Load() < count && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	threadsDuring := currentThreadCreateCount()
	close(release)
	wg.Wait()
	for _, in := range instances {
		_ = in.Close()
	}
	t.Logf("callbacks=%d entered=%d errors=%d threads_before=%d threads_during=%d delta=%d",
		count, entered.Load(), errs.Load(), threadsBefore, threadsDuring, threadsDuring-threadsBefore)
	if entered.Load() != count || errs.Load() != 0 {
		t.Fatalf("entered=%d errors=%d", entered.Load(), errs.Load())
	}
}

func BenchmarkBaselineCallBoundary(b *testing.B) {
	rt := NewRuntime()
	defer rt.Close()
	compiled, err := rt.Compile(buildSchedulerFixtureModule())
	if err != nil {
		b.Fatal(err)
	}
	in, err := rt.Instantiate(context.Background(), compiled)
	if err != nil {
		b.Fatal(err)
	}
	defer in.Close()

	b.Run("PublicLeaf", func(b *testing.B) {
		ctx := context.Background()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, err := in.InvokeContext(ctx, "leaf", I32(int32(i)))
			if err != nil || int32(out[0]) != int32(i)+1 {
				b.Fatalf("leaf failed: %v %v", out, err)
			}
		}
	})

	b.Run("PublicSpin1", func(b *testing.B) {
		ctx := context.Background()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, err := in.InvokeContext(ctx, "spin", I64(1))
			if err != nil || int64(out[0]) != 1 {
				b.Fatalf("spin(1) failed: %v %v", out, err)
			}
		}
	})
}
