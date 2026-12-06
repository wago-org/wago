package shared

import "testing"

func TestPureIntegerDecodeMatchesSourceOrderGuard(t *testing.T) {
	if IntEqz >= integerMayTrap {
		t.Fatal("integer operation collides with effect bits")
	}
	for n := 0; n < 256; n++ {
		op := byte(n)
		old, oldWide := DecodeIntegerOpcode(op)
		got, gotWide := DecodePureIntegerOpcode(op)
		traps := old >= IntDivU && old <= IntRemS
		if old == IntNone || traps {
			if got != IntNone {
				t.Fatalf("opcode %#x: accepted %v", op, got)
			}
		} else if got != old || gotWide != oldWide {
			t.Fatalf("opcode %#x: got %v/%v, want %v/%v", op, got, gotWide, old, oldWide)
		}
		if old != IntNone && (OpcodeEffects(op)&SourceMayTrap != 0) != traps {
			t.Fatalf("opcode %#x: trap effect mismatch", op)
		}
	}
}

func TestSourceEffectsPreserveMemoryDependencyAfterBoundsProof(t *testing.T) {
	for op := byte(0x28); op <= 0x3e; op++ {
		got := OpcodeEffects(op)
		want := SourceMemoryRead
		if op >= 0x36 {
			want = SourceMemoryWrite
		}
		if got&SourceMayTrap == 0 || got&^SourceMayTrap != want {
			t.Fatalf("opcode %#x effects %#x", op, got)
		}
	}
	if OpcodeEffects(0x20) != SourceLocalRead || OpcodeEffects(0x21) != SourceLocalWrite {
		t.Fatal("mutable locals must retain their read/write dependencies")
	}
	if OpcodeEffects(0x25) != SourceTableRead|SourceMayTrap || OpcodeEffects(0x26) != SourceTableWrite|SourceMayTrap {
		t.Fatal("table reads and writes must retain their table and trap dependencies")
	}
	if SourceUnknown&(SourceTableRead|SourceTableWrite) != SourceTableRead|SourceTableWrite {
		t.Fatal("unknown instructions must conservatively include table effects")
	}
	for _, op := range []byte{0xfb, 0xfc, 0xfd, 0xfe, 0xff} {
		if OpcodeEffects(op) != SourceUnknown {
			t.Fatalf("unclassified opcode %#x is not conservative", op)
		}
	}
}

func TestIntegerTrapOpcodesKeepDecodedOperationAndWidth(t *testing.T) {
	for _, tc := range []struct {
		opcode byte
		op     IntOp
		wide   bool
	}{
		{0x6d, IntDivS, false}, {0x6e, IntDivU, false}, {0x6f, IntRemS, false}, {0x70, IntRemU, false},
		{0x7f, IntDivS, true}, {0x80, IntDivU, true}, {0x81, IntRemS, true}, {0x82, IntRemU, true},
	} {
		got, wide := DecodeIntegerOpcode(tc.opcode)
		if got != tc.op || wide != tc.wide {
			t.Fatalf("opcode %#x got %v/%v want %v/%v", tc.opcode, got, wide, tc.op, tc.wide)
		}
	}
}

func TestSourceMemoryAccessBoundsAndDisjointness(t *testing.T) {
	load := SourceMemoryAccess{MemoryIndex: 0, RelativeOffset: -8, Width: 4, Effects: SourceMemoryRead | SourceMayTrap, Traps: SourceBoundsTrap}
	proved := load.WithProvenBounds()
	if proved.Effects != SourceMemoryRead {
		t.Fatalf("bounds proof removed memory effect: %#x", proved.Effects)
	}
	other := load
	other.Traps |= SourceOtherMemoryTrap
	if other.WithProvenBounds().Effects&SourceMayTrap == 0 {
		t.Fatal("bounds proof removed a different trap")
	}
	unknown := load
	unknown.Traps = 0
	if unknown.WithProvenBounds().Effects&SourceMayTrap == 0 {
		t.Fatal("bounds proof removed an unclassified trap")
	}
	unknown.Effects, unknown.Traps = SourceUnknown, SourceBoundsTrap
	if got := unknown.WithProvenBounds(); got.Effects != SourceUnknown || got.Traps != 0 {
		t.Fatalf("bounds proof changed unknown effects: %+v", got)
	}
	call := load
	call.Effects |= SourceCall
	if call.WithProvenBounds().Effects&SourceMayTrap == 0 {
		t.Fatal("bounds proof removed a possible call trap")
	}
	store := SourceMemoryAccess{MemoryIndex: 0, RelativeOffset: -4, Width: 4, Effects: SourceMemoryWrite | SourceMayTrap}
	if !DisjointSourceMemoryAccesses(load, store, true) || DisjointSourceMemoryAccesses(load, store, false) {
		t.Fatal("base or adjacent range proof incorrect")
	}
	unclassified := store
	unclassified.Effects = 0
	if DisjointSourceMemoryAccesses(load, unclassified, true) || DisjointSourceMemoryAccesses(unclassified, load, true) {
		t.Fatal("an unclassified access must remain conservative")
	}
	for _, extra := range []SourceEffects{SourceCall, SourceSynchronize, SourceGC, SourceTableRead, SourceTableWrite, SourceUnknown} {
		other := store
		other.Effects |= extra
		if DisjointSourceMemoryAccesses(load, other, true) || DisjointSourceMemoryAccesses(other, load, true) {
			t.Fatalf("accepted a descriptor with unrelated effects %#x", extra)
		}
	}
	store.RelativeOffset = -5
	if DisjointSourceMemoryAccesses(load, store, true) {
		t.Fatal("overlap proved disjoint")
	}
	store.RelativeOffset, store.MemoryIndex = 4, 1
	if DisjointSourceMemoryAccesses(load, store, true) {
		t.Fatal("distinct imported memory indices may alias")
	}
	store.MemoryIndex, store.Width = 0, 0
	if DisjointSourceMemoryAccesses(load, store, true) {
		t.Fatal("unknown width proved disjoint")
	}
	store.Width, store.RelativeOffset = 8, int64(^uint64(0)>>1)-3
	if DisjointSourceMemoryAccesses(load, store, true) {
		t.Fatal("overflowing range proved disjoint")
	}
}

func TestSourceMemoryDisjointMatchesBoundedRelativeRanges(t *testing.T) {
	for a := int64(-16); a <= 16; a++ {
		for b := int64(-16); b <= 16; b++ {
			for _, aw := range []uint8{1, 2, 4, 8} {
				for _, bw := range []uint8{1, 2, 4, 8} {
					x := SourceMemoryAccess{RelativeOffset: a, Width: aw, Effects: SourceMemoryRead}
					y := SourceMemoryAccess{RelativeOffset: b, Width: bw, Effects: SourceMemoryWrite}
					want := a+int64(aw) <= b || b+int64(bw) <= a
					if got := DisjointSourceMemoryAccesses(x, y, true); got != want {
						t.Fatalf("%+v %+v: %v != %v", x, y, got, want)
					}
				}
			}
		}
	}
}
