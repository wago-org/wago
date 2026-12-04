//go:build (linux || darwin) && arm64 && tinygo

package runtime

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"unsafe"

	"github.com/wago-org/wago/internal/runtimebridge"
)

func TestTinyGoPreparedHostContinuation(t *testing.T) {
	eng, jm, arena := fixture(t)
	code, err := mmapExec(stubHostRoundtrip(0, false))
	if err != nil {
		t.Fatal(err)
	}
	defer munmap(code)
	args, results, trap, ctrl := hostCallFixture(t, jm, arena)
	otherTrap := arena.Alloc(TrapBufferBytes)
	const argument = uint32(0x80000014)
	binary.LittleEndian.PutUint32(args, argument)
	access := runtimebridge.GrantHostScalarCall()
	prepared, err := eng.PrepareHostScalarFixedCall(access, slicePtr(code), args, jm, trap, results, ctrl, 1|1<<16)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.EnableBoundedSegments(access); err != nil {
		t.Fatal(err)
	}
	genericPark := binary.LittleEndian.Uint64(ctrl[hcTrampoline:])
	calls := 0
	dispatch := func(context unsafe.Pointer, arg, _ uint64) uint64 {
		if context != unsafe.Pointer(&calls) || arg != uint64(argument) {
			t.Fatalf("unexpected context or host argument %d", arg)
		}
		calls++
		if got := loadTrap(trap); got != 0 {
			t.Fatalf("park published a trap code %#x", got)
		}
		binary.LittleEndian.PutUint64(trap[16:], 0x1234)
		if calls == 2 {
			RequestInterrupt(trap)
		} else {
			// A callback can run a nested invocation which changes basedata.
			if err := jm.RebindTrapCell(otherTrap); err != nil {
				t.Fatal(err)
			}
			jm.SetStackFence(0)
		}
		return arg * uint64(calls)
	}
	fallback := func(a, b uint64) uint64 {
		t.Fatal("prepared continuation used the generic dispatcher")
		return 0
	}
	for call := 1; call <= 3; call++ {
		binary.LittleEndian.PutUint32(results, 0)
		err := prepared.CallFixedIntegerContext(access, unsafe.Pointer(&calls), dispatch, fallback)
		if got := binary.LittleEndian.Uint64(ctrl[hcTrampoline:]); got != genericPark {
			t.Fatalf("call %d left a prepared park entry installed: %#x", call, got)
		}
		if got := binary.LittleEndian.Uint64(trap[16:]); got != 0 {
			t.Fatalf("call %d left a stale trap payload %#x", call, got)
		}
		if call == 2 {
			var stopped *TrapError
			if !errors.As(err, &stopped) || stopped.Code != TrapInterrupted {
				t.Fatalf("callback cancellation returned %v", err)
			}
			if got := binary.LittleEndian.Uint32(results); got != 0 {
				t.Fatalf("cancelled continuation wrote a guest result %d", got)
			}
			storeTrap(trap, 0)
			continue
		}
		if got, want := binary.LittleEndian.Uint32(results), 111+argument*uint32(call); err != nil || got != want {
			t.Fatalf("call %d returned %d, %v, want %d", call, got, err, want)
		}
		if !jm.HasTrapCell(trap) || jm.StackFence() != eng.StackLimit() {
			t.Fatalf("call %d did not restore the invocation's trap cell and stack fence", call)
		}
	}
}

func TestTinyGoPreparedHostContinuationRejectsWrongImport(t *testing.T) {
	eng, jm, arena := fixture(t)
	code, err := mmapExec(stubHostRoundtrip(7, false))
	if err != nil {
		t.Fatal(err)
	}
	defer munmap(code)
	args, results, trap, ctrl := hostCallFixture(t, jm, arena)
	access := runtimebridge.GrantHostScalarCall()
	prepared, err := eng.PrepareHostScalarFixedCall(access, slicePtr(code), args, jm, trap, results, ctrl, 1|1<<16)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.EnableBoundedSegments(access); err != nil {
		t.Fatal(err)
	}
	var calls int
	dispatch := func(unsafe.Pointer, uint64, uint64) uint64 {
		calls++
		return 0
	}
	fallback := func(uint64, uint64) uint64 {
		calls++
		return 0
	}
	err = prepared.CallFixedIntegerContext(access, unsafe.Pointer(&calls), dispatch, fallback)
	if err == nil || !strings.Contains(err.Error(), "escaped its admitted import") || calls != 0 {
		t.Fatalf("wrong import returned %v and called the host %d times", err, calls)
	}
}

func TestTinyGoPreparedHostContinuationRejectsGenericPark(t *testing.T) {
	eng, jm, arena := fixture(t)
	code, err := mmapExec(stubHostRoundtrip(0, false))
	if err != nil {
		t.Fatal(err)
	}
	defer munmap(code)
	args, results, trap, ctrl := hostCallFixture(t, jm, arena)
	access := runtimebridge.GrantHostScalarCall()
	prepared, err := eng.PrepareHostScalarFixedCall(access, slicePtr(code), args, jm, trap, results, ctrl, 1|1<<16)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.EnableBoundedSegments(access); err != nil {
		t.Fatal(err)
	}
	foreign := arena.Alloc(ctrlFrameSize)
	if err := InitHostCtrlFrame(foreign); err != nil {
		t.Fatal(err)
	}
	jm.SetCustomCtx(slicePtr(foreign))
	calls := 0
	dispatch := func(unsafe.Pointer, uint64, uint64) uint64 {
		calls++
		return 0
	}
	fallback := func(uint64, uint64) uint64 {
		calls++
		return 0
	}
	err = prepared.CallFixedIntegerContext(access, unsafe.Pointer(&calls), dispatch, fallback)
	if err == nil || !strings.Contains(err.Error(), "escaped its admitted import") || calls != 0 {
		t.Fatalf("foreign control frame returned %v and called the host %d times", err, calls)
	}
}
