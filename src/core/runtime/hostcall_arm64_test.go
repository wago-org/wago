//go:build (linux || darwin || windows) && arm64

package runtime

import (
	"encoding/binary"
	"errors"
	"testing"

	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

func hostCallFixture(t *testing.T, jm *JobMemory, ar *Arena) (serArgs, results, trap, ctrl []byte) {
	t.Helper()
	serArgs = ar.Alloc(16)
	results = ar.Alloc(16 + 8*8)
	trap = ar.Alloc(TrapBufferBytes)
	ctrl = ar.Alloc(ctrlFrameSize)
	jm.SetCustomCtx(slicePtr(ctrl))
	return
}

func stubHostRoundtrip(importIndex uint32, preserveFP bool) []byte {
	return stubHostRoundtripWithTrap(importIndex, preserveFP, TrapNone)
}

func stubHostRoundtripWithTrap(importIndex uint32, preserveFP bool, beforePark TrapCode) []byte {
	var a a64.Asm
	a.MovReg64(a64.X26, a64.X1) // linMem invariant expected by hostCallStub.
	a.MovReg64(a64.X19, a64.X3) // results pointer must survive the host round trip.
	a.MovImm64(a64.X20, 111)
	a.StpPre(a64.LR, a64.X20, a64.SP, -16)
	if preserveFP {
		for lane := 0; lane < 8; lane++ {
			a.MovImm64(a64.X11, fpHostSentinel(lane))
			a.FmovFromGpr(a64.Reg(8+lane), a64.X11, true)
		}
	}

	a.SubImm64(a64.X10, a64.X26, offCustomCtx)
	must(a.Load64(a64.X10, a64.X10, 0))
	must(a.Load32(a64.X11, a64.X0, 0))
	must(a.Store64(a64.X11, a64.X10, hcArgs))
	a.MovImm64(a64.X11, uint64(importIndex))
	must(a.Store32(a64.X11, a64.X10, hcImportIdx))
	a.MovImm64(a64.X11, 1|(1<<16)) // hcNArgs: low16=1 param slot, high16=1 result slot
	must(a.Store32(a64.X11, a64.X10, hcNArgs))
	if beforePark != TrapNone {
		a.Ldur64(a64.X9, a64.X26, -abi.TrapCellPtrOffset)
		a.MovImm64(a64.X11, uint64(beforePark))
		a.Stlr(a64.X11, a64.X9, 4)
	}
	must(a.Load64(a64.X16, a64.X10, hcTrampoline))
	a.Blr(a64.X16)

	a.SubImm64(a64.X10, a64.X26, offCustomCtx)
	must(a.Load64(a64.X10, a64.X10, 0))
	must(a.Load32(a64.X11, a64.X10, hcResults))
	must(a.Load32(a64.X12, a64.SP, 8))
	a.Add32(a64.X11, a64.X11, a64.X12)
	must(a.Store32(a64.X11, a64.X19, 0))
	if preserveFP {
		for lane := 0; lane < 8; lane++ {
			a.StrF(a64.X19, int32(16+lane*8), a64.Reg(8+lane), true)
		}
	}
	a.LdpPost(a64.LR, a64.X20, a64.SP, 16)
	a.Ret()
	return a.B
}

func TestHostParkPreservesInterrupt(t *testing.T) {
	eng, jm, ar := fixture(t)
	code, err := mmapExec(stubHostRoundtripWithTrap(0, false, TrapInterrupted))
	if err != nil {
		t.Fatal(err)
	}
	defer munmap(code)
	args, results, trap, ctrl := hostCallFixture(t, jm, ar)
	calls := 0
	err = eng.CallWithHost(slicePtr(code), args, jm.LinearMemory(), trap, results, ctrl, func(_ uintptr, _ uint32, _, _ []uint64) {
		calls++
	})
	var interrupted *TrapError
	if !errors.As(err, &interrupted) || interrupted.Code != TrapInterrupted || calls != 0 {
		t.Fatalf("park returned %v and ran %d host callbacks, want interruption without a callback", err, calls)
	}
}

func fpHostSentinel(lane int) uint64 { return 0x1234567800000000 | uint64(lane+1) }

func TestHostCallRoundtrip(t *testing.T) {
	eng, jm, ar := fixture(t)
	stub := stubHostRoundtrip(7, true)
	code, err := mmapExec(stub)
	if err != nil {
		t.Skipf("exec mapping denied: %v", err)
	}
	defer munmap(code)

	serArgs, results, trap, ctrl := hostCallFixture(t, jm, ar)
	binary.LittleEndian.PutUint32(serArgs, 20)

	calls := 0
	var sawImport uint32
	var sawArg uint64
	host := func(_ uintptr, imp uint32, args, res []uint64) {
		calls++
		sawImport = imp
		sawArg = args[0]
		res[0] = args[0] * 2
	}

	if err := eng.CallWithHost(slicePtr(code), serArgs, jm.LinearMemory(), trap, results, ctrl, host); err != nil {
		t.Fatalf("CallWithHost: %v", err)
	}
	if calls != 1 {
		t.Fatalf("host fn invoked %d times, want 1", calls)
	}
	if sawImport != 7 || sawArg != 20 {
		t.Fatalf("host saw importIdx=%d arg=%d, want 7 and 20", sawImport, sawArg)
	}
	if got := binary.LittleEndian.Uint32(results); got != 151 {
		t.Fatalf("round-trip result = %d, want 151 (double(20)+111 sentinel)", got)
	}
	for lane := 0; lane < 8; lane++ {
		if got, want := binary.LittleEndian.Uint64(results[16+lane*8:]), fpHostSentinel(lane); got != want {
			t.Fatalf("D%d after host call = %#x, want %#x", 8+lane, got, want)
		}
	}
}
