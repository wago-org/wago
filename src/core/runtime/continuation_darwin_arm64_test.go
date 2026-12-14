//go:build darwin && arm64 && !tinygo && !wago_target_tinygo && !wago_standalone_no_plugins

package runtime

import (
	"bytes"
	"encoding/binary"
	goruntime "runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func encodeA64Words(words ...uint32) []byte {
	out := make([]byte, len(words)*4)
	for i, w := range words {
		binary.LittleEndian.PutUint32(out[i*4:], w)
	}
	return out
}

// Helper encoders for exact ARM64 instructions used in adversarial continuation tests.
func a64MovZ(rd uint32, imm16 uint16, shift uint32) uint32 {
	// MOVZ Xd, #imm16, LSL #(shift*16)
	return 0xd2800000 | (shift << 21) | (uint32(imm16) << 5) | (rd & 31)
}
func a64MovK(rd uint32, imm16 uint16, shift uint32) uint32 {
	// MOVK Xd, #imm16, LSL #(shift*16)
	return 0xf2800000 | (shift << 21) | (uint32(imm16) << 5) | (rd & 31)
}
func a64MovReg(rd, rm uint32) uint32 {
	// ORR Xd, XZR, Xm
	return 0xaa0003e0 | ((rm & 31) << 16) | (rd & 31)
}
func a64AddImm(rd, rn, imm12 uint32) uint32 {
	return 0x91000000 | ((imm12 & 0xfff) << 10) | ((rn & 31) << 5) | (rd & 31)
}
func a64SubsImm(rd, rn, imm12 uint32) uint32 {
	return 0xf1000000 | ((imm12 & 0xfff) << 10) | ((rn & 31) << 5) | (rd & 31)
}
func a64AddsReg(rd, rn, rm uint32) uint32 {
	return 0xab000000 | ((rm & 31) << 16) | ((rn & 31) << 5) | (rd & 31)
}
func a64AdcsReg(rd, rn, rm uint32) uint32 {
	return 0xba000000 | ((rm & 31) << 16) | ((rn & 31) << 5) | (rd & 31)
}
func a64EorReg(rd, rn, rm uint32) uint32 {
	return 0xca000000 | ((rm & 31) << 16) | ((rn & 31) << 5) | (rd & 31)
}
func a64AddReg(rd, rn, rm uint32) uint32 {
	return 0x8b000000 | ((rm & 31) << 16) | ((rn & 31) << 5) | (rd & 31)
}
func a64Str64(rt, rn, immScaled uint32) uint32 {
	// STR Xt, [Xn, #immScaled*8]
	return 0xf9000000 | ((immScaled & 0xfff) << 10) | ((rn & 31) << 5) | (rt & 31)
}
func a64Ldr64(rt, rn, immScaled uint32) uint32 {
	// LDR Xt, [Xn, #immScaled*8]
	return 0xf9400000 | ((immScaled & 0xfff) << 10) | ((rn & 31) << 5) | (rt & 31)
}
func a64StrQ(vt, rn, immScaled uint32) uint32 {
	// STR Qt, [Xn, #immScaled*16]
	return 0x3d800000 | ((immScaled & 0xfff) << 10) | ((rn & 31) << 5) | (vt & 31)
}
func a64LdrQ(vt, rn, immScaled uint32) uint32 {
	// LDR Qt, [Xn, #immScaled*16]
	return 0x3dc00000 | ((immScaled & 0xfff) << 10) | ((rn & 31) << 5) | (vt & 31)
}
func a64BCond(cond uint32, relInsns int32) uint32 {
	// B.cond rel19
	imm19 := uint32(relInsns) & 0x7ffff
	return 0x54000000 | (imm19 << 5) | (cond & 0xf)
}
func a64Cbnz(rt uint32, relInsns int32) uint32 {
	imm19 := uint32(relInsns) & 0x7ffff
	return 0xb5000000 | (imm19 << 5) | (rt & 31)
}
func a64StpPre(rt1, rt2, rn uint32, imm7 int32) uint32 {
	// STP Xt1, Xt2, [Xn, #(imm7*8)]!
	u7 := uint32(imm7) & 0x7f
	return 0xa9800000 | (u7 << 15) | ((rt2 & 31) << 10) | ((rn & 31) << 5) | (rt1 & 31)
}
func a64LdpPost(rt1, rt2, rn uint32, imm7 int32) uint32 {
	// LDP Xt1, Xt2, [Xn], #(imm7*8)
	u7 := uint32(imm7) & 0x7f
	return 0xa8c00000 | (u7 << 15) | ((rt2 & 31) << 10) | ((rn & 31) << 5) | (rt1 & 31)
}
func a64MovImm64(dst *[]uint32, rd uint32, val uint64) {
	*dst = append(*dst, a64MovZ(rd, uint16(val), 0))
	*dst = append(*dst, a64MovK(rd, uint16(val>>16), 1))
	*dst = append(*dst, a64MovK(rd, uint16(val>>32), 2))
	*dst = append(*dst, a64MovK(rd, uint16(val>>48), 3))
}

const a64Ret = uint32(0xd65f03c0)

// buildAdversarialGPRFlagsCode emits an ARM64 wrapper function (ABI: X0=serArgs,
// X1=linMem, X2=trap, X3=results) that:
//   - Pins X26 = X1 (linMem), saves X3 (results) on the foreign stack.
//   - Loads distinct 64-bit magic constants into EVERY allocatable GPR including
//     X16 and X17 (X4..X17, X19..X25, X27).
//   - Runs a long loop computing a 128-bit carry chain (ADDS/ADCS) in (X0, X1)
//     and branching on NZCV flags (CMP/B.NE) on every iteration, while keeping
//     all other GPRs live and untouched.
//   - After the loop, XOR-folds every single GPR (X0, X1, X4..X17, X19..X25, X27)
//     and writes the final 64-bit digest + carry high word to results[0..15].
func buildAdversarialGPRFlagsCode(iters uint64) []byte {
	var w []uint32
	// Save X29, X30 and X3 (results) on foreign stack.
	w = append(w, a64StpPre(29, 30, 31, -4)) // SP -= 32; [SP]=FP, [SP+8]=LR
	w = append(w, a64Str64(3, 31, 2))        // [SP+16] = results
	w = append(w, a64MovReg(26, 1))          // X26 = linMem (required by Wago ABI)

	// Load loop counter into X2, carry accumulator into (X0, X1).
	a64MovImm64(&w, 2, iters)
	a64MovImm64(&w, 0, 0x0123456789abcdef)
	a64MovImm64(&w, 1, 0xfedcba9876543210)
	a64MovImm64(&w, 3, 0x9e3779b97f4a7c15) // carry addend (large enough to trigger carries)

	// Populate X4..X17, X19..X25, X27 with distinct magic values.
	liveRegs := []uint32{4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 19, 20, 21, 22, 23, 24, 25, 27}
	for _, r := range liveRegs {
		magic := uint64(0x1111000000001111)*uint64(r+1) ^ 0xdeadbeefcafebabe
		a64MovImm64(&w, r, magic)
	}

	// Loop:
	//   ADDS X0, X0, X3   ; sets C flag!
	//   ADCS X1, X1, X16  ; consumes C flag AND reads X16!
	//   ADCS X0, X0, X17  ; consumes C flag AND reads X17!
	//   SUBS X2, X2, #1   ; sets Z flag!
	//   B.NE loop         ; consumes Z flag!
	loopIdx := len(w)
	w = append(w, a64AddsReg(0, 0, 3))
	w = append(w, a64AdcsReg(1, 1, 16))
	w = append(w, a64AdcsReg(0, 0, 17))
	w = append(w, a64SubsImm(2, 2, 1))
	w = append(w, a64BCond(1 /* NE */, int32(loopIdx-len(w))))

	// Fold all liveRegs into X0 via EOR so any clobbered register breaks the digest.
	for _, r := range liveRegs {
		w = append(w, a64EorReg(0, 0, r))
	}

	// Store X0 -> results[0], X1 -> results[8].
	w = append(w, a64Ldr64(3, 31, 2))
	w = append(w, a64Str64(0, 3, 0))
	w = append(w, a64Str64(1, 3, 1))
	w = append(w, a64LdpPost(29, 30, 31, 4))
	w = append(w, a64Ret)
	return encodeA64Words(w...)
}

// buildAdversarialNEONCode emits an ARM64 wrapper that loads all 32 128-bit NEON
// registers V0..V31 from serArgs (512 bytes), runs a long spin loop while
// V0..V31 are live, then stores all 32 128-bit NEON registers to results (512 bytes).
func buildAdversarialNEONCode(iters uint64) []byte {
	var w []uint32
	w = append(w, a64StpPre(29, 30, 31, -4))
	w = append(w, a64Str64(3, 31, 2)) // [SP+16] = results
	w = append(w, a64MovReg(26, 1))   // X26 = linMem

	// Load V0..V31 from serArgs (X0).
	for v := uint32(0); v < 32; v++ {
		w = append(w, a64LdrQ(v, 0, v))
	}

	// Spin loop (preserving all 32 V registers across hundreds of yields).
	a64MovImm64(&w, 2, iters)
	loopIdx := len(w)
	w = append(w, a64SubsImm(2, 2, 1))
	w = append(w, a64Cbnz(2, int32(loopIdx-len(w))))

	// Store V0..V31 to results (512 bytes).
	w = append(w, a64Ldr64(3, 31, 2))
	for v := uint32(0); v < 32; v++ {
		w = append(w, a64StrQ(v, 3, v))
	}

	w = append(w, a64LdpPost(29, 30, 31, 4))
	w = append(w, a64Ret)
	return encodeA64Words(w...)
}

func TestMilestone1FullContinuationGPRFlagsAndCarry(t *testing.T) {
	restore, err := installTestYieldSignal()
	if err != nil {
		t.Fatalf("installTestYieldSignal: %v", err)
	}
	defer restore()

	eng, jm, ar := fixture(t)
	const iters = uint64(40_000_000)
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
	wantResults := ar.Alloc(16)
	gotResults := ar.Alloc(16)

	// Reference run: uninterrupted.
	if err := eng.Call(slicePtr(code), args, jm.LinearMemory(), trap, wantResults); err != nil {
		t.Fatalf("reference call: %v", err)
	}

	// Interrupted run: lock this test goroutine to an OS thread so pthread_kill
	// reliably targets the thread running the native loop.
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	tid := darwinPthreadSelf()

	var stop atomic.Bool
	doneSig := make(chan struct{})
	go func() {
		defer close(doneSig)
		for !stop.Load() {
			darwinPthreadKill(tid, syscall.SIGUSR2)
			time.Sleep(150 * time.Microsecond)
		}
	}()

	var act nativeActivation
	err = eng.callResumableSyscall(&act, slicePtr(code), slicePtr(args), jm.LinMemBase(), slicePtr(trap), slicePtr(gotResults))
	stop.Store(true)
	<-doneSig
	if err != nil {
		t.Fatalf("resumable call: %v", err)
	}
	if act.yieldCount == 0 {
		t.Fatal("expected at least 1 yield capture during adversarial GPR/flags test, got 0")
	}
	if !bytes.Equal(wantResults, gotResults) {
		t.Fatalf("GPR/flags mismatch after %d yields:\nwant=%x\ngot =%x", act.yieldCount, wantResults, gotResults)
	}
	t.Logf("PASS: bit-identical GPR+X16/X17+NZCV+carry restoration across %d full-context yields", act.yieldCount)
}

func TestMilestone1FullContinuationAllNEONVectors(t *testing.T) {
	restore, err := installTestYieldSignal()
	if err != nil {
		t.Fatalf("installTestYieldSignal: %v", err)
	}
	defer restore()

	eng, jm, ar := fixture(t)
	const iters = uint64(40_000_000)
	code, err := mmapExec(buildAdversarialNEONCode(iters))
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
		binary.LittleEndian.PutUint64(inVecs[i*8:], uint64(0xa5a55a5a00000001)+uint64(i)*uint64(0x0102030405060708))
	}
	trap := ar.Alloc(TrapBufferBytes)
	wantResults := ar.Alloc(512)
	gotResults := ar.Alloc(512)

	if err := eng.Call(slicePtr(code), inVecs, jm.LinearMemory(), trap, wantResults); err != nil {
		t.Fatalf("reference NEON call: %v", err)
	}
	if !bytes.Equal(inVecs, wantResults) {
		t.Fatal("reference NEON copy mismatch")
	}

	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	tid := darwinPthreadSelf()

	var stop atomic.Bool
	doneSig := make(chan struct{})
	go func() {
		defer close(doneSig)
		for !stop.Load() {
			darwinPthreadKill(tid, syscall.SIGUSR2)
			time.Sleep(150 * time.Microsecond)
		}
	}()

	var act nativeActivation
	err = eng.callResumableSyscall(&act, slicePtr(code), slicePtr(inVecs), jm.LinMemBase(), slicePtr(trap), slicePtr(gotResults))
	stop.Store(true)
	<-doneSig
	if err != nil {
		t.Fatalf("resumable NEON call: %v", err)
	}
	if act.yieldCount == 0 {
		t.Fatal("expected at least 1 yield capture during NEON test, got 0")
	}
	if !bytes.Equal(wantResults, gotResults) {
		t.Fatalf("NEON V0..V31 mismatch after %d yields", act.yieldCount)
	}
	t.Logf("PASS: bit-identical V0..V31 (all 512 bytes) restoration across %d full-context yields", act.yieldCount)
}

//go:noinline
func forceGoStackGrowth(depth int, sink *int) int {
	var buf [512]byte
	buf[0] = byte(depth)
	if depth <= 0 {
		*sink += int(buf[0])
		return 1
	}
	return 1 + forceGoStackGrowth(depth-1, sink)
}

func TestMilestone1GoStackMovementDuringYield(t *testing.T) {
	restore, err := installTestYieldSignal()
	if err != nil {
		t.Fatalf("installTestYieldSignal: %v", err)
	}
	defer restore()

	eng, jm, ar := fixture(t)
	const iters = uint64(30_000_000)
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
	wantResults := ar.Alloc(16)
	gotResults := ar.Alloc(16)
	if err := eng.Call(slicePtr(code), args, jm.LinearMemory(), trap, wantResults); err != nil {
		t.Fatal(err)
	}

	// Custom yield loop that forces Go stack reallocation + GC on every yield!
	if err := ensureResumeTrigger(); err != nil {
		t.Fatal(err)
	}
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	tid := darwinPthreadSelf()

	var stop atomic.Bool
	doneSig := make(chan struct{})
	go func() {
		defer close(doneSig)
		for !stop.Load() {
			darwinPthreadKill(tid, syscall.SIGUSR2)
			time.Sleep(250 * time.Microsecond)
		}
	}()

	act := (*nativeActivation)(offHeapPointer(eng.stackTop))
	act.linMem = jm.LinMemBase()
	act.trapPtr = slicePtr(trap)
	act.yieldCount = 0
	act.state = actStateNative

	var stackGrowSink int
	var grownCount int
	enterNative(slicePtr(code), slicePtr(args), jm.LinMemBase(), slicePtr(trap), slicePtr(gotResults), eng.stackTop)
	for act.state == actStateYielded {
		// Force Go stack growth (moves the Go stack!) and Go GC!
		forceGoStackGrowth(48, &stackGrowSink)
		goruntime.GC()
		grownCount++
		resumeNativeFullSyscall(act, eng.stackTop, jm.LinMemBase())
	}
	act.state = actStateIdle
	stop.Store(true)
	<-doneSig
	goruntime.KeepAlive(eng)
	goruntime.KeepAlive(unsafe.SliceData(gotResults))

	if grownCount == 0 {
		t.Fatal("expected at least 1 yield with Go stack growth + GC")
	}
	if !bytes.Equal(wantResults, gotResults) {
		t.Fatalf("mismatch after %d yields with Go stack growth + GC", grownCount)
	}
	t.Logf("PASS: bit-identical result across %d yields with Go stack movement + GC", grownCount)
}
