//go:build darwin && arm64 && !tinygo && !wago_target_tinygo && !wago_standalone_no_plugins

package runtime

import (
	"bytes"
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
)

func runRuntimeSubproc(t *testing.T, testName string, env []string, timeout time.Duration) string {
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

// buildEndlessNativeLoop emits a pure tight infinite loop with zero polling:
//
//	MOV X26, X1     ; pin linMem
//	loop: B loop    ; infinite branch to self
func buildEndlessNativeLoop() []byte {
	w := []uint32{
		a64MovReg(26, 1), // X26 = linMem
		0x14000000,       // B . (branch to self, 0 polling!)
	}
	return encodeA64Words(w...)
}

// TestMilestone2EndlessGuestOnePHeartbeatAndGC verifies the core Milestone 2
// exit gate: with GOMAXPROCS=1, an endless zero-poll native guest running on
// the Go P coexists with Go heartbeat work, allocation, and repeated forced GC,
// and terminates cleanly when cancelled.
func TestMilestone2EndlessGuestOnePHeartbeatAndGC(t *testing.T) {
	if os.Getenv("WAGO_M2_ENDLESS_SUBPROC") != "1" {
		out := runRuntimeSubproc(t, "TestMilestone2EndlessGuestOnePHeartbeatAndGC", []string{
			"WAGO_M2_ENDLESS_SUBPROC=1",
			"GOMAXPROCS=1",
		}, 10*time.Second)
		t.Log(out)
		return
	}

	eng, jm, ar := fixture(t)
	code, err := mmapExec(buildEndlessNativeLoop())
	if err != nil {
		t.Fatal(err)
	}
	defer munmap(code)
	if err := registerExecutableCode(code); err != nil {
		t.Fatal(err)
	}
	defer unregisterExecutableCode(code)

	args := ar.Alloc(16)
	trap := ar.Alloc(TrapBufferBytes)
	results := ar.Alloc(16)
	storeTrap(trap, 0)

	var act nativeActivation
	guestDone := make(chan error, 1)
	go func() {
		guestDone <- eng.callResumableP(&act, slicePtr(code), slicePtr(args), jm.LinMemBase(), slicePtr(trap), slicePtr(results))
	}()

	// Compete on the single P with allocations, heartbeats, and forced GC!
	var heartbeats, gcCycles int
	var junk [][]byte
	for i := 0; i < 8; i++ {
		time.Sleep(15 * time.Millisecond)
		heartbeats++
		junk = append(junk, make([]byte, 64<<10))
		goruntime.GC()
		gcCycles++
	}
	_ = junk

	// Cancel the endless guest via trap cell; next SIGURG yield observes it and exits!
	storeTrap(trap, uint32(TrapInterrupted))
	select {
	case err := <-guestDone:
		if err != nil {
			t.Fatalf("callResumableP: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("endless guest did not exit after cancellation")
	}
	if act.yieldCount < 3 {
		t.Fatalf("expected >= 3 SIGURG yields, got %d", act.yieldCount)
	}
	t.Logf("PASS: GOMAXPROCS=1 endless guest coexisted with %d heartbeats + %d forced GCs across %d real SIGURG yields",
		heartbeats, gcCycles, act.yieldCount)
}

// TestMilestone2RealSigurgAdversarialState verifies bit-identical GPR+X16/X17+
// NZCV+carry and NEON V0..V31 restoration under real Go SIGURG preemption (no SIGUSR2).
func TestMilestone2RealSigurgAdversarialState(t *testing.T) {
	if os.Getenv("WAGO_M2_ADV_SUBPROC") != "1" {
		out := runRuntimeSubproc(t, "TestMilestone2RealSigurgAdversarialState", []string{
			"WAGO_M2_ADV_SUBPROC=1",
			"GOMAXPROCS=1",
		}, 10*time.Second)
		t.Log(out)
		return
	}

	eng, jm, ar := fixture(t)
	const iters = uint64(80_000_000)

	t.Run("GPRFlagsCarry", func(t *testing.T) {
		code, err := mmapExec(buildAdversarialGPRFlagsCode(iters))
		if err != nil {
			t.Fatal(err)
		}
		defer munmap(code)
		if err := registerExecutableCode(code); err != nil {
			t.Fatal(err)
		}
		defer unregisterExecutableCode(code)

		args := ar.Alloc(16)
		trap := ar.Alloc(TrapBufferBytes)
		want := ar.Alloc(16)
		got := ar.Alloc(16)
		if err := eng.Call(slicePtr(code), args, jm.LinearMemory(), trap, want); err != nil {
			t.Fatal(err)
		}

		var stop atomic.Bool
		gcDone := make(chan struct{})
		go func() {
			defer close(gcDone)
			for !stop.Load() {
				goruntime.GC()
				time.Sleep(2 * time.Millisecond)
			}
		}()

		var act nativeActivation
		err = eng.callResumableP(&act, slicePtr(code), slicePtr(args), jm.LinMemBase(), slicePtr(trap), slicePtr(got))
		stop.Store(true)
		<-gcDone
		if err != nil {
			t.Fatal(err)
		}
		if act.yieldCount == 0 {
			t.Fatal("expected >= 1 real SIGURG yield")
		}
		if !bytes.Equal(want, got) {
			t.Fatalf("GPR/flags mismatch after %d SIGURG yields", act.yieldCount)
		}
		t.Logf("PASS: bit-identical GPR/flags across %d real SIGURG yields", act.yieldCount)
	})

	t.Run("NEON", func(t *testing.T) {
		code, err := mmapExec(buildAdversarialNEONCode(iters * 4))
		if err != nil {
			t.Fatal(err)
		}
		defer munmap(code)
		if err := registerExecutableCode(code); err != nil {
			t.Fatal(err)
		}
		defer unregisterExecutableCode(code)

		inVecs := ar.Alloc(512)
		for i := 0; i < 64; i++ {
			binary.LittleEndian.PutUint64(inVecs[i*8:], uint64(0x13579bdf00000001)+uint64(i)*uint64(0x0101010101010101))
		}
		trap := ar.Alloc(TrapBufferBytes)
		got := ar.Alloc(512)

		var stop atomic.Bool
		gcDone := make(chan struct{})
		go func() {
			defer close(gcDone)
			for !stop.Load() {
				goruntime.GC()
				time.Sleep(2 * time.Millisecond)
			}
		}()

		var act nativeActivation
		err = eng.callResumableP(&act, slicePtr(code), slicePtr(inVecs), jm.LinMemBase(), slicePtr(trap), slicePtr(got))
		stop.Store(true)
		<-gcDone
		if err != nil {
			t.Fatal(err)
		}
		if act.yieldCount == 0 {
			t.Fatal("expected >= 1 real SIGURG yield")
		}
		if !bytes.Equal(inVecs, got) {
			t.Fatalf("NEON V0..V31 mismatch after %d SIGURG yields", act.yieldCount)
		}
		t.Logf("PASS: bit-identical V0..V31 across %d real SIGURG yields", act.yieldCount)
	})
}

// TestMilestone2HighFanOutBoundedThreads verifies that 64 concurrent CPU-bound
// native guests running via callResumableP do NOT cause OS thread proliferation.
func TestMilestone2HighFanOutBoundedThreads(t *testing.T) {
	if os.Getenv("WAGO_M2_FANOUT_SUBPROC") != "1" {
		for _, procs := range []int{1, 4} {
			t.Run(fmt.Sprintf("GOMAXPROCS=%d", procs), func(t *testing.T) {
				out := runRuntimeSubproc(t, "TestMilestone2HighFanOutBoundedThreads", []string{
					"WAGO_M2_FANOUT_SUBPROC=1",
					fmt.Sprintf("GOMAXPROCS=%d", procs),
				}, 15*time.Second)
				t.Log(out)
			})
		}
		return
	}

	const n = 64
	const iters = uint64(25_000_000)
	code, err := mmapExec(buildAdversarialGPRFlagsCode(iters))
	if err != nil {
		t.Fatal(err)
	}
	defer munmap(code)
	if err := registerExecutableCode(code); err != nil {
		t.Fatal(err)
	}
	defer unregisterExecutableCode(code)

	// Reference result.
	refEng, refJM, refAr := fixture(t)
	refArgs, refTrap, want := refAr.Alloc(16), refAr.Alloc(TrapBufferBytes), refAr.Alloc(16)
	if err := refEng.Call(slicePtr(code), refArgs, refJM.LinearMemory(), refTrap, want); err != nil {
		t.Fatal(err)
	}

	// Pre-create N independent engines & job memories (un-guarded small memory so
	// we test scheduling independently of the 256-slot guard registry).
	type worker struct {
		eng     *Engine
		jm      *JobMemory
		ar      *Arena
		args    []byte
		trap    []byte
		results []byte
		act     nativeActivation
	}
	workers := make([]*worker, n)
	for i := 0; i < n; i++ {
		eng, err := NewEngine()
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		jm, err := NewJobMemory(65536)
		if err != nil {
			t.Fatal(err)
		}
		defer jm.Close()
		ar, err := NewArena(4096)
		if err != nil {
			t.Fatal(err)
		}
		defer ar.Close()
		workers[i] = &worker{
			eng:     eng,
			jm:      jm,
			ar:      ar,
			args:    ar.Alloc(16),
			trap:    ar.Alloc(TrapBufferBytes),
			results: ar.Alloc(16),
		}
	}

	// Warm up SIGURG handler before measuring thread delta.
	if err := InstallSigurgYieldHandler(); err != nil {
		t.Fatal(err)
	}
	threadsBefore := pprof.Lookup("threadcreate").Count()

	var heartbeats atomic.Int64
	stopHB := make(chan struct{})
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		tk := time.NewTicker(2 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stopHB:
				return
			case <-tk.C:
				heartbeats.Add(1)
			}
		}
	}()

	var wg sync.WaitGroup
	wg.Add(n)
	var totalYields atomic.Uint64
	for i := 0; i < n; i++ {
		go func(w *worker) {
			defer wg.Done()
			if err := w.eng.callResumableP(&w.act, slicePtr(code), slicePtr(w.args), w.jm.LinMemBase(), slicePtr(w.trap), slicePtr(w.results)); err != nil {
				t.Errorf("worker callResumableP: %v", err)
				return
			}
			totalYields.Add(w.act.yieldCount)
			if !bytes.Equal(want, w.results) {
				t.Errorf("worker result mismatch")
			}
		}(workers[i])
	}
	wg.Wait()
	close(stopHB)
	<-hbDone
	threadsAfter := pprof.Lookup("threadcreate").Count()
	delta := threadsAfter - threadsBefore
	t.Logf("GOMAXPROCS=%d fanout=%d threads_before=%d threads_after=%d delta=%d total_yields=%d heartbeats=%d",
		goruntime.GOMAXPROCS(0), n, threadsBefore, threadsAfter, delta, totalYields.Load(), heartbeats.Load())
	// At fixed GOMAXPROCS, 64 concurrent CPU-bound guests should NOT spawn
	// threads proportional to N (compare baseline: +21 threads at GOMAXPROCS=1).
	if delta > goruntime.GOMAXPROCS(0)+4 {
		t.Fatalf("unexpected thread proliferation: delta=%d (GOMAXPROCS=%d)", delta, goruntime.GOMAXPROCS(0))
	}
}

func TestMilestone2CapabilityFallbackAsyncPreemptOff(t *testing.T) {
	if os.Getenv("WAGO_M2_CAP_SUBPROC") != "1" {
		out := runRuntimeSubproc(t, "TestMilestone2CapabilityFallbackAsyncPreemptOff", []string{
			"WAGO_M2_CAP_SUBPROC=1",
			"GODEBUG=asyncpreemptoff=1",
		}, 10*time.Second)
		t.Log(out)
		return
	}
	if asyncPreemptCapableDarwin() {
		t.Fatal("expected asyncPreemptCapableDarwin() == false under GODEBUG=asyncpreemptoff=1")
	}
	eng, jm, ar := fixture(t)
	code, err := mmapExec(buildAdversarialGPRFlagsCode(1000))
	if err != nil {
		t.Fatal(err)
	}
	defer munmap(code)
	args, trap, got := ar.Alloc(16), ar.Alloc(TrapBufferBytes), ar.Alloc(16)
	var act nativeActivation
	if err := eng.callResumableP(&act, slicePtr(code), slicePtr(args), jm.LinMemBase(), slicePtr(trap), slicePtr(got)); err != nil {
		t.Fatal(err)
	}
	if act.yieldCount != 0 {
		t.Fatalf("expected fallback syscall path with 0 yields, got %d", act.yieldCount)
	}
	t.Log("PASS: GODEBUG=asyncpreemptoff=1 selected safe syscall fallback before entry")
}

// TestMilestone3ZeroAllocHotCallBoundaries verifies that P-retaining entry
// adds zero Go heap allocations to prepared and integer hot call paths.
func TestMilestone3ZeroAllocHotCallBoundaries(t *testing.T) {
	eng, jm, ar := fixture(t)
	// Tiny no-op ARM64 function: RET
	code, err := mmapExec(encodeA64Words(a64Ret))
	if err != nil {
		t.Fatal(err)
	}
	defer munmap(code)
	args := ar.Alloc(16)
	trap := ar.Alloc(TrapBufferBytes)
	results := ar.Alloc(16)
	if err := jm.BindTrapCell(trap); err != nil {
		t.Fatal(err)
	}
	// Warm up sync.Once handler init.
	if err := eng.CallPrepared(slicePtr(code), args, jm.LinMemBase(), trap, results); err != nil {
		t.Fatal(err)
	}
	if allocs := testing.AllocsPerRun(200, func() {
		if err := eng.CallPrepared(slicePtr(code), args, jm.LinMemBase(), trap, results); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("CallPrepared allocated %g times/op, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(200, func() {
		if _, err := eng.EnterPreparedInt(slicePtr(code), jm.LinMemBase(), 1, 2, 3, 4); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("EnterPreparedInt allocated %g times/op, want 0", allocs)
	}
	t.Log("PASS: CallPrepared and EnterPreparedInt are 0 allocs/op under P-retaining scheduler")
}

func BenchmarkCallBoundary(b *testing.B) {
	eng, err := NewEngine()
	if err != nil {
		b.Fatal(err)
	}
	defer eng.Close()
	jm, err := NewJobMemory(65536)
	if err != nil {
		b.Fatal(err)
	}
	defer jm.Close()
	ar, err := NewArena(4096)
	if err != nil {
		b.Fatal(err)
	}
	defer ar.Close()
	code, err := mmapExec(encodeA64Words(a64Ret))
	if err != nil {
		b.Fatal(err)
	}
	defer munmap(code)
	args := ar.Alloc(16)
	trap := ar.Alloc(TrapBufferBytes)
	results := ar.Alloc(16)
	if err := jm.BindTrapCell(trap); err != nil {
		b.Fatal(err)
	}
	codePtr := slicePtr(code)
	linBase := jm.LinMemBase()

	b.Run("CallPrepared", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := eng.CallPrepared(codePtr, args, linBase, trap, results); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("CallPreparedBounded", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := eng.CallPreparedBounded(codePtr, args, linBase, trap, results); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("EnterPreparedInt", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := eng.EnterPreparedInt(codePtr, linBase, 1, 2, 3, 4); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("EnterPreparedIntBounded", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := eng.EnterPreparedIntBounded(codePtr, linBase, 1, 2, 3, 4); err != nil {
				b.Fatal(err)
			}
		}
	})
}
