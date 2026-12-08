//go:build arm64

package arm64

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	encoder "github.com/wago-org/wago/src/core/encoder/arm64"
)

func TestDeferredNodeSourceEffects(t *testing.T) {
	for i := 0; i < 256; i++ {
		op := wOp(i)
		want := shared.SourceEffects(0)
		switch {
		case op == opNone || op > opFGe:
			want = shared.SourceUnknown
		case isDivRem(op):
			want = shared.SourceMayTrap
		}
		e := elem{st: deferredStorage(op, mtI32, 2, 3, 4, 0)}
		if got := e.deferredSourceEffects(); got != want || e.deferredOp() != op || e.deferredDepth() != 4 {
			t.Fatalf("op=%d effects=%#x want=%#x decoded=%d depth=%d", op, got, want, e.deferredOp(), e.deferredDepth())
		}
		e.setDeferredDepth(6)
		if e.deferredSourceEffects() != want || e.deferredDepth() != 6 {
			t.Fatalf("depth update changed effects for op=%d", op)
		}
		e.setDeferredOp(opAdd)
		if e.deferredSourceEffects() != 0 || e.deferredDepth() != 6 {
			t.Fatalf("pure replacement retained effects for op=%d", op)
		}
		e.setDeferredOp(opDivS)
		if e.deferredSourceEffects() != shared.SourceMayTrap || e.deferredDepth() != 6 {
			t.Fatalf("trapping replacement lost effects for op=%d", op)
		}
	}
	// Float compare lowering also clears an old opcode after converting the
	// node to a concrete value; its value payload must not acquire effect bits.
	e := elem{st: storage{kind: stReg, aux: 0xabcd0123}}
	e.setElemKind(ekValue)
	e.setDeferredOp(opNone)
	if e.st.aux != 0xabcd0100 {
		t.Fatalf("concrete value payload changed: %#x", e.st.aux)
	}
}

func TestDeferredMemoryReadCarriesBoundsProof(t *testing.T) {
	for _, st := range []storage{
		memRefStorage(X12, -8, 4, true, false, 3, 4).withMemUXTW(),
		fmemRefStorage(X13, 12, true, -1, 5),
	} {
		before := st
		if got := st.sourceMemoryAccess(); got.Effects != shared.SourceMemoryRead|shared.SourceMayTrap || got.Traps != shared.SourceBoundsTrap {
			t.Fatalf("unproved read=%+v", got)
		}
		st.markMemBoundsProven()
		if got := st.sourceMemoryAccess(); got.Effects != shared.SourceMemoryRead || got.Traps != 0 || got.RelativeOffset != int64(before.memDisp()) || got.Width != uint8(before.memSize()) {
			t.Fatalf("proved read=%+v", got)
		}
		if st.memBorrow() != before.memBorrow() || st.memAliasLocal() != before.memAliasLocal() || st.memFlags() != before.memFlags() {
			t.Fatalf("proof changed addressing: before=%+v after=%+v", before, st)
		}
	}
	// Unknown bounds must force the read before the next observable effect,
	// even if the function otherwise uses explicit bounds checks.
	f := &fn{a: &encoder.Asm{}, s: newStack(), sc: newScratch()}
	load := f.pushValue(memRefStorage(X12, 0, 4, false, false, -1, -1))
	f.materializePendingTraps()
	if load.st.kind != stReg {
		t.Fatalf("unproved read remained deferred: %+v", load.st)
	}
}

func TestPendingTrapsPreservePureAncestors(t *testing.T) {
	f := &fn{a: &encoder.Asm{}, s: newStack(), sc: newScratch()}
	f.pushValue(storage{kind: stLocalRef, typ: mtI32})
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: 1})
	f.pushBinOp(opAdd, mtI32)
	pure := f.s.back()
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: 7})
	f.pushValue(storage{kind: stConst, typ: mtI32})
	f.pushBinOp(opDivU, mtI32)
	trapping := f.s.back()
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: 3})
	f.pushBinOp(opAdd, mtI32)
	ancestor := f.s.back()
	loadStorage := memRefStorage(X12, 0, 4, false, false, -1, -1)
	loadStorage.markMemBoundsProven()
	load := f.pushValue(loadStorage)
	argument := f.pushValue(storage{kind: stSlot, typ: mtI32, aux: 0})
	f.materializePendingTraps()
	if !pure.isDeferred() || !ancestor.isDeferred() {
		t.Fatal("pure expression or ancestor was eagerly materialized")
	}
	if trapping.isDeferred() || trapping.st.kind != stReg {
		t.Fatalf("nested div was not materialized: %+v", trapping.st)
	}
	if argument.st.kind != stSlot || argument.st.aux != 0 {
		t.Fatal("slot-backed argument changed")
	}
	if load.st.kind != stMemRef {
		t.Fatal("explicitly bounds-checked load was eagerly materialized")
	}
	if f.depth() != 4 {
		t.Fatalf("operand depth changed: %d", f.depth())
	}
	f.guardMode = true
	f.materializePendingTraps()
	if load.st.kind != stReg {
		t.Fatal("guard-backed load was not materialized")
	}
}
