//go:build arm64 && wago_regalloccheck

package arm64

import (
	"fmt"
	"github.com/wago-org/wago/internal/regalloccheck"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	encoder "github.com/wago-org/wago/src/core/encoder/arm64"
	"strings"
	"testing"
)

func requireAllocationFailure(t *testing.T, part string, action func()) {
	t.Helper()
	defer func() {
		failure := recover()
		if failure == nil || !strings.Contains(fmt.Sprint(failure), "regalloccheck:") || !strings.Contains(fmt.Sprint(failure), part) {
			t.Fatalf("expected %q checker failure, got %v", part, failure)
		}
	}()
	action()
}

func TestRegallocCheckRejectsWrongReloadDespiteMatchingOwner(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack()}
	a := f.pushValue(storage{kind: stSlot, typ: mtI64, aux: 3})
	b := f.pushValue(storage{kind: stSlot, typ: mtI64, aux: 4})
	f.checkBeginFlush([]nodeID{f.s.id(a), f.s.id(b)})
	// Model the bug at the machine-effect seam: metadata names a, but the load
	// reads b's slot. Matching allocator ownership must not bless that value.
	f.ld64(X8, SP, f.spillOff(4))
	f.regUser[X8] = f.s.id(a)
	requireAllocationFailure(t, "materialize transfer", func() { f.occupy(a, X8) })
	f.a.ObserveRegalloc(nil)
}

func TestRegallocCheckRejectsCanonicalOverwrite(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack()}
	a := f.pushReg(X8, mtI64)
	b := f.pushValue(storage{kind: stSlot, typ: mtI64, aux: 0})
	f.checkBeginFlush([]nodeID{f.s.id(a), f.s.id(b)})
	// The old canonicalization family wrote an earlier root over a later root's
	// spill. Neither root's allocator metadata changes at this machine store.
	f.st64(SP, f.spillOff(0), X8)
	requireAllocationFailure(t, "materialize input", func() { f.materialize(b) })
	f.a.ObserveRegalloc(nil)
}

func TestRegallocCheckRejectsCallClobberedPreload(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack()}
	f.preloadFloatConst(storage{kind: stConst, typ: mtF64, cval: 0x3ff0000000000000})
	// Fault injection reproduces incorrectly admitting an immutable cache in a
	// function that later emits a physical call. The identity was made at preload.
	requireAllocationFailure(t, "immutable cache across physical call", func() { f.emitRegisterCallVia(&wasm.CompType{}, -1, false, 0, regNone) })
}

func TestRegallocCheckModelsPinPreservingCall(t *testing.T) {
	t.Run("safe lease survives only the call", func(t *testing.T) {
		f := fn{a: &encoder.Asm{}, s: newStack()}
		f.checkImmutable(X25, false, 8)
		f.emitRegisterCallVia(&wasm.CompType{}, -1, true, 0, regNone)
		requireAllocationFailure(t, "immutable GP reservation overwritten", func() { f.a.MovImm64(X25, 0) })
	})
	t.Run("unsafe lease is rejected", func(t *testing.T) {
		f := fn{a: &encoder.Asm{}, s: newStack()}
		f.checkImmutable(X13, false, 8)
		requireAllocationFailure(t, "pin-preserving physical call", func() {
			f.emitRegisterCallVia(&wasm.CompType{}, -1, true, 0, regNone)
		})
	})
}

func TestRegallocCheckAcceptsFlushAndEdgeMoves(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack()}
	for i := 0; i < 12; i++ {
		f.pushValue(storage{kind: stConst, typ: mtI64, cval: int64(i + 1)})
	}
	f.flush()
	f.moveSlots(4, 0, 8)
}

func TestRegallocCheckRejectsOverlappingForwardEdgeCopy(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack()}
	// Existing callers copy downwards. A future caller requesting an overlapping
	// upwards parallel assignment must not silently use the forward-only loop.
	requireAllocationFailure(t, "control-edge slot copy", func() { f.moveSlots(0, 1, 3) })
}

func TestRegallocCheckStagedCopyDoesNotReseed(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack()}
	a := f.pushReg(X8, mtI64)
	b := f.pushReg(X9, mtI64)
	f.checkBeginFlush([]nodeID{f.s.id(a), f.s.id(b)})
	f.st64(SP, f.spillOff(10), X8)
	f.st64(SP, f.spillOff(11), X8) // controlled fault: second staging slot receives a, not b
	f.moveSlots(10, 0, 2)
	// The edge-copy seam must retain the enclosing window's original identities.
	requireAllocationFailure(t, "canonical stack", func() { f.checkEndFlush() })
}

func TestRegallocCheckProtectsSuffixAtWindowExit(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack()}
	prefix := f.pushReg(X8, mtI64)
	f.pushReg(X0, mtI64)
	f.checkBeginFlush([]nodeID{f.s.id(prefix)})
	f.st64(SP, f.spillOff(0), X8)
	f.ld64(X0, SP, f.spillOff(0)) // fault: scratch reuses the still-live condition register without restoring it
	requireAllocationFailure(t, "live suffix", func() { f.checkEndFlush() })
}

func TestHostSyncHomesRejectsRegisterOperand(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack()}
	f.pushReg(X19, mtI64)
	requireAllocationFailure(t, "host sync operand", func() { f.checkHostSyncHomes(^regMask(0), ^regMask(0)) })
}

func TestHostSyncHomesRejectsDirtyPin(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack(), usesCalls: true, locals: []localDef{{reg: X19, state: lsReg}}}
	requireAllocationFailure(t, "host sync dirty pinned local", func() { f.checkHostSyncHomes(^regMask(0), ^regMask(0)) })
}

func TestHostSyncHomesAcceptsPreservedDirtyPin(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack(), usesCalls: true, locals: []localDef{{reg: X19, state: lsReg}}}
	f.checkHostSyncHomes(maskOf(X20), ^regMask(0))
}

func TestHostSyncHomesRejectsPersistentConstant(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack(), fconsts: []floatConstReg{{reg: 8, typ: mtF64}}}
	requireAllocationFailure(t, "host sync persistent constant cache", func() { f.checkHostSyncHomes(^regMask(0), ^regMask(0)) })
}

func TestHostSyncHomesAcceptsHomedWideOperands(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack(), usesCalls: true, locals: []localDef{{reg: X19, state: lsMem}, {reg: 9, isFloat: true, state: lsConstZero}}}
	f.pushValue(storage{kind: stSlot, typ: mtV128, aux: 0})
	f.pushValue(storage{kind: stSlot, typ: mtI64, aux: 2})
	f.checkHostSyncHomes(^regMask(0), ^regMask(0))
}

// An outer emission journal must see each effect exactly once inside a nested
// window, and be restored when the window closes or unwinds.
func TestRegallocWindowsForwardPhysicalEffects(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack()}
	var observed []regalloccheck.Effect
	f.a.ObserveRegalloc(func(e regalloccheck.Effect) { observed = append(observed, e) })
	closeSlots := f.checkBeginSlots(0, 0, 1)
	f.ld64(X8, SP, f.spillOff(0))
	if len(observed) != 1 || observed[0].Kind != regalloccheck.Copy {
		t.Fatalf("slot observer swallowed effect: %+v", observed)
	}
	closeSlots()
	observed = nil
	func() {
		f.checkBeginFlush(nil)
		defer f.checkEndFlush()
		f.ld64(X8, SP, f.spillOff(0))

		f.a.Blr(X9)
	}()
	if observed[len(observed)-1].Kind != regalloccheck.Call {
		t.Fatalf("flush observer swallowed call: %+v", observed)
	}
	n := len(observed)
	f.a.Blr(X9)
	if len(observed) != n+1 {
		t.Fatal("outer observer not restored")
	}
	observed = nil
	func() {
		defer func() {
			if recover() != "controlled unwind" {
				t.Fatal("lost original panic")
			}
		}()
		f.checkBeginFlush(nil)
		defer f.checkEndFlush()
		panic("controlled unwind")
	}()
	f.a.Blr(X9)
	if len(observed) != 1 || observed[0].Kind != regalloccheck.Call {
		t.Fatalf("outer observer not restored on panic: %+v", observed)
	}
}

func TestRegallocCheckSeedsProvenFrameForwardAlias(t *testing.T) {
	for _, dst := range []Reg{X9, X10} {
		f := fn{a: &encoder.Asm{}, s: newStack(), policy: currentCodegenPolicy(), localSlot: []uint32{0}}
		offset := f.localOff(0)
		f.a.Store64(X9, SP, uint32(offset))
		f.frameForwardEnd = uint32(f.a.Len())
		f.frameForwardOff = offset
		f.frameForwardReg = X9
		e := f.pushValue(storage{kind: stLocalRef, typ: mtI64, aux: 0})
		f.checkBeginFlush(nil)
		f.ld64(dst, SP, offset)
		f.checkOccupy(e, dst, false)
		f.checkEndFlush()
	}
}
