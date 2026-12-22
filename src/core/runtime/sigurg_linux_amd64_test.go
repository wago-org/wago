// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && amd64 && !tinygo && !wago_target_tinygo && !wago_standalone_no_plugins

package runtime

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	goruntime "runtime"
	"runtime/pprof"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func runLinuxRuntimeSubproc(t *testing.T, testName string, env []string, timeout time.Duration) string {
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

// buildEndlessAMD64Loop emits a pure tight infinite loop with zero polling:
//
//	mov rbx, rsi   ; 48 89 f3 (pin linMem)
//	loop: jmp loop ; eb fe    (infinite branch to self, 0 polling)
func buildEndlessAMD64Loop() []byte {
	return []byte{0x48, 0x89, 0xf3, 0xeb, 0xfe}
}

// buildAdversarialAMD64GPRFlagsAndXMMCode exercises RAX..R15 (preserving RSP),
// carry flag (ADD/ADC chain), and XMM0..XMM3 (PADDQ) for `iters` iterations,
// writing 48 bytes (2 x uint64 GPR sums + 2 x 16-byte XMM sums) to results (RCX).
//
// Entry System V ABI from enterNativeRaw:
//
//	RDI = serArgs (points to 32 bytes of XMM seeds)
//	RSI = linMem
//	RDX = trap
//	RCX = results (48 bytes)
func buildAdversarialAMD64GPRFlagsAndXMMCode(iters uint64) []byte {
	var b []byte
	emit := func(xs ...byte) { b = append(b, xs...) }
	emitU64 := func(v uint64) {
		var tmp [8]byte
		binary.LittleEndian.PutUint64(tmp[:], v)
		b = append(b, tmp[:]...)
	}

	// mov rbx, rsi (pin linMem)
	emit(0x48, 0x89, 0xf3)
	// mov r15, rcx (save results ptr)
	emit(0x49, 0x89, 0xcf)
	// movdqu xmm0, [rdi+0]
	emit(0xf3, 0x0f, 0x6f, 0x07)
	// movdqu xmm1, [rdi+16]
	emit(0xf3, 0x0f, 0x6f, 0x4f, 0x10)
	// movdqa xmm2, xmm0 ; movdqa xmm3, xmm1 (increments)
	emit(0x66, 0x0f, 0x6f, 0xd0)
	emit(0x66, 0x0f, 0x6f, 0xd9)

	// Load distinct seeds across R8..R14, RAX, RDX, RBP
	// mov r8, iters
	emit(0x49, 0xb8)
	emitU64(iters)
	// mov rax, 0x0123456789abcdef
	emit(0x48, 0xb8)
	emitU64(0x0123456789abcdef)
	// mov rdx, 0xfedcba9876543210
	emit(0x48, 0xba)
	emitU64(0xfedcba9876543210)
	// mov r9, 0x1111222233334444
	emit(0x49, 0xb9)
	emitU64(0x1111222233334444)
	// mov r10, 0x5555666677778888
	emit(0x49, 0xba)
	emitU64(0x5555666677778888)
	// mov r11, 0x9999aaaabbbbcccc
	emit(0x49, 0xbb)
	emitU64(0x9999aaaabbbbcccc)
	// mov r12, 0xddddeeeeffff0001
	emit(0x49, 0xbc)
	emitU64(0xddddeeeeffff0001)
	// mov r13, 0x13579bdf2468ace0
	emit(0x49, 0xbd)
	emitU64(0x13579bdf2468ace0)
	// mov r14, 0x0fedcba987654321 (exercises R14 = Go g on amd64!)
	emit(0x49, 0xbe)
	emitU64(0x0fedcba987654321)
	// mov rbp, 0x2468ace013579bdf
	emit(0x48, 0xbd)
	emitU64(0x2468ace013579bdf)

	loopOff := len(b)
	// Carry-flag dependent chain: add rax, r9 ; adc rdx, r10 ; add r11, r12 ; adc r13, r14 ; xor rbp, rax
	emit(0x4c, 0x01, 0xc8) // add rax, r9
	emit(0x4c, 0x11, 0xd2) // adc rdx, r10
	emit(0x4d, 0x01, 0xe3) // add r11, r12
	emit(0x4d, 0x11, 0xf5) // adc r13, r14
	emit(0x48, 0x31, 0xc5) // xor rbp, rax
	emit(0x49, 0x01, 0xee) // add r14, rbp
	// XMM vector ops: paddq xmm0, xmm2 ; paddq xmm1, xmm3
	emit(0x66, 0x0f, 0xd4, 0xc2)
	emit(0x66, 0x0f, 0xd4, 0xcb)
	// dec r8 ; jnz loop
	emit(0x49, 0xff, 0xc8)
	rel := loopOff - (len(b) + 2)
	emit(0x75, byte(int8(rel)))

	// Fold all GPRs into RAX and RDX and store to [r15+0], [r15+8].
	emit(0x4c, 0x31, 0xd8)       // xor rax, r11
	emit(0x4c, 0x31, 0xe8)       // xor rax, r13
	emit(0x48, 0x31, 0xe8)       // xor rax, rbp
	emit(0x4c, 0x31, 0xf2)       // xor rdx, r14
	emit(0x49, 0x89, 0x07)       // mov [r15+0], rax
	emit(0x49, 0x89, 0x57, 0x08) // mov [r15+8], rdx
	// Store XMM0, XMM1 to [r15+16], [r15+32].
	emit(0xf3, 0x41, 0x0f, 0x7f, 0x47, 0x10) // movdqu [r15+16], xmm0
	emit(0xf3, 0x41, 0x0f, 0x7f, 0x4f, 0x20) // movdqu [r15+32], xmm1
	// ret
	emit(0xc3)
	return b
}

func TestLinuxAMD64EndlessGuestOnePHeartbeatAndGC(t *testing.T) {
	if os.Getenv("WAGO_LINUX_M2_ENDLESS") != "1" {
		out := runLinuxRuntimeSubproc(t, "TestLinuxAMD64EndlessGuestOnePHeartbeatAndGC", []string{
			"WAGO_LINUX_M2_ENDLESS=1",
			"GOMAXPROCS=1",
		}, 10*time.Second)
		t.Log(out)
		return
	}

	eng, jm, ar := fixture(t)
	code, err := mmapExec(buildEndlessAMD64Loop())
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
	t.Logf("PASS: linux/amd64 GOMAXPROCS=1 endless guest coexisted with %d heartbeats + %d forced GCs across %d real SIGURG yields",
		heartbeats, gcCycles, act.yieldCount)
}

func TestLinuxAMD64AdversarialGPRFlagsAndXMM(t *testing.T) {
	if os.Getenv("WAGO_LINUX_M2_ADV") != "1" {
		out := runLinuxRuntimeSubproc(t, "TestLinuxAMD64AdversarialGPRFlagsAndXMM", []string{
			"WAGO_LINUX_M2_ADV=1",
			"GOMAXPROCS=1",
		}, 10*time.Second)
		t.Log(out)
		return
	}

	eng, jm, ar := fixture(t)
	const iters = uint64(80_000_000)
	code, err := mmapExec(buildAdversarialAMD64GPRFlagsAndXMMCode(iters))
	if err != nil {
		t.Fatal(err)
	}
	defer munmap(code)
	if err := registerExecutableCode(code); err != nil {
		t.Fatal(err)
	}
	defer unregisterExecutableCode(code)

	seeds := ar.Alloc(32)
	for i := 0; i < 4; i++ {
		binary.LittleEndian.PutUint64(seeds[i*8:], 0x13579bdf00000001+uint64(i)*0x0101010101010101)
	}
	trap := ar.Alloc(TrapBufferBytes)
	want := ar.Alloc(48)
	got := ar.Alloc(48)

	// Uninterrupted baseline.
	if err := eng.Call(slicePtr(code), seeds, jm.LinearMemory(), trap, want); err != nil {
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
	err = eng.callResumableP(&act, slicePtr(code), slicePtr(seeds), jm.LinMemBase(), slicePtr(trap), slicePtr(got))
	stop.Store(true)
	<-gcDone
	if err != nil {
		t.Fatal(err)
	}
	if act.yieldCount == 0 {
		t.Fatal("expected >= 1 real SIGURG yield")
	}
	if !bytes.Equal(want, got) {
		t.Fatalf("state mismatch after %d SIGURG yields:\nwant=%x\ngot =%x", act.yieldCount, want, got)
	}
	t.Logf("PASS: linux/amd64 bit-identical GPR(incl R14)+RFLAGS+XMM across %d real SIGURG yields", act.yieldCount)
}

func TestLinuxAMD64MultiGuestNoThreadExplosion(t *testing.T) {
	if os.Getenv("WAGO_LINUX_M2_FANOUT") != "1" {
		out := runLinuxRuntimeSubproc(t, "TestLinuxAMD64MultiGuestNoThreadExplosion", []string{
			"WAGO_LINUX_M2_FANOUT=1",
			"GOMAXPROCS=2",
		}, 15*time.Second)
		t.Log(out)
		return
	}

	const guests = 24
	const iters = uint64(40_000_000)
	code, err := mmapExec(buildAdversarialAMD64GPRFlagsAndXMMCode(iters))
	if err != nil {
		t.Fatal(err)
	}
	defer munmap(code)
	if err := registerExecutableCode(code); err != nil {
		t.Fatal(err)
	}
	defer unregisterExecutableCode(code)

	baseThreads := pprof.Lookup("threadcreate").Count()
	var peakThreads atomic.Int64
	var totalYields atomic.Uint64
	var wg sync.WaitGroup
	wg.Add(guests)
	for g := 0; g < guests; g++ {
		go func() {
			defer wg.Done()
			eng, err := NewEngine()
			if err != nil {
				t.Errorf("NewEngine: %v", err)
				return
			}
			defer eng.Close()
			jm, err := NewJobMemory(64 << 10)
			if err != nil {
				t.Errorf("NewJobMemory: %v", err)
				return
			}
			defer jm.Close()
			ar, err := NewArena(4096)
			if err != nil {
				t.Errorf("NewArena: %v", err)
				return
			}
			defer ar.Close()
			seeds := ar.Alloc(32)
			trap := ar.Alloc(TrapBufferBytes)
			res := ar.Alloc(48)
			var act nativeActivation
			if err := eng.callResumableP(&act, slicePtr(code), slicePtr(seeds), jm.LinMemBase(), slicePtr(trap), slicePtr(res)); err != nil {
				t.Errorf("callResumableP: %v", err)
				return
			}
			totalYields.Add(act.yieldCount)
			cur := int64(pprof.Lookup("threadcreate").Count())
			for {
				prev := peakThreads.Load()
				if cur <= prev || peakThreads.CompareAndSwap(prev, cur) {
					break
				}
			}
		}()
	}
	wg.Wait()
	delta := int(peakThreads.Load()) - baseThreads
	t.Logf("PASS: %d concurrent guests on GOMAXPROCS=2: totalYields=%d, threadDelta=%d (base=%d peak=%d)",
		guests, totalYields.Load(), delta, baseThreads, peakThreads.Load())
	if delta > 8 {
		t.Fatalf("unexpected thread growth under P-retaining scheduler: delta=%d", delta)
	}
}

func TestLinuxAMD64ActiveNativeLimitShrinksAfterBurst(t *testing.T) {
	baseLimit := atomic.LoadUint32(&activeNativeLimit)
	engines := make([]*Engine, 32)
	for i := range engines {
		e, err := NewEngine()
		if err != nil {
			t.Fatal(err)
		}
		engines[i] = e
	}
	peakLimit := atomic.LoadUint32(&activeNativeLimit)
	if peakLimit < baseLimit+32 {
		t.Fatalf("expected activeNativeLimit >= %d during burst, got %d", baseLimit+32, peakLimit)
	}
	for _, e := range engines {
		e.Close()
	}
	afterLimit := atomic.LoadUint32(&activeNativeLimit)
	if afterLimit > baseLimit {
		t.Fatalf("activeNativeLimit did not shrink after burst: base=%d peak=%d after=%d", baseLimit, peakLimit, afterLimit)
	}
	t.Logf("PASS: activeNativeLimit shrank %d -> %d -> %d", baseLimit, peakLimit, afterLimit)
}

func BenchmarkLinuxAMD64NativeEntryBoundary(b *testing.B) {
	eng, err := NewEngine()
	if err != nil {
		b.Fatal(err)
	}
	defer eng.Close()
	jm, err := NewJobMemory(64 << 10)
	if err != nil {
		b.Fatal(err)
	}
	defer jm.Close()
	ar, err := NewArena(4096)
	if err != nil {
		b.Fatal(err)
	}
	defer ar.Close()
	// Minimal leaf function: xor eax, eax; ret
	code, err := mmapExec([]byte{0x31, 0xc0, 0xc3})
	if err != nil {
		b.Fatal(err)
	}
	defer munmap(code)
	args := ar.Alloc(16)
	trap := ar.Alloc(TrapBufferBytes)
	res := ar.Alloc(16)
	codePtr := slicePtr(code)
	linMem := jm.LinMemBase()
	if err := eng.Call(codePtr, args, jm.LinearMemory(), trap, res); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := eng.CallPrepared(codePtr, args, linMem, trap, res); err != nil {
			b.Fatal(err)
		}
	}
}
