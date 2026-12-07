package shared

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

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

func TestDelayScalarReadPastWriteRequiresEffectsAndBounds(t *testing.T) {
	read := SourceMemoryAccess{RelativeOffset: 0, Width: 4, Effects: SourceMemoryRead | SourceMayTrap, Traps: SourceBoundsTrap}
	write := SourceMemoryAccess{RelativeOffset: 8, Width: 4, Effects: SourceMemoryWrite | SourceMayTrap, Traps: SourceBoundsTrap}
	proof := SourceReadMotionProof{SameBase: true, UnsharedMemory: true}
	if CanDelayScalarReadPastWrite(read, write, proof) {
		t.Fatal("a possibly trapping read moved past a store")
	}
	read = read.WithProvenBounds()
	proof.ReadNonTrapping = true
	if read.Effects != SourceMemoryRead || !CanDelayScalarReadPastWrite(read, write, proof) {
		t.Fatal("a proven nontrapping, disjoint read was not delayable")
	}
	proof.UnsharedMemory = false
	if CanDelayScalarReadPastWrite(read, write, proof) {
		t.Fatal("a read on potentially shared memory moved past a store")
	}
	for _, tc := range []struct {
		name              string
		r, w              SourceMemoryAccess
		base, nontrapping bool
	}{
		{"no base proof", read, write, false, true},
		{"no trap proof", read, write, true, false},
		{"overlap", read, SourceMemoryAccess{RelativeOffset: 3, Width: 4, Effects: SourceMemoryWrite}, true, true},
		{"different memory", read, SourceMemoryAccess{MemoryIndex: 1, RelativeOffset: 8, Width: 4, Effects: SourceMemoryWrite}, true, true},
		{"read synchronization", SourceMemoryAccess{Width: 4, Effects: SourceMemoryRead | SourceSynchronize}, write, true, true},
		{"trapping read", SourceMemoryAccess{Width: 4, Effects: SourceMemoryRead | SourceMayTrap}, write, true, true},
		{"unknown read", SourceMemoryAccess{Width: 4, Effects: SourceUnknown}, write, true, true},
		{"write synchronization", read, SourceMemoryAccess{RelativeOffset: 8, Width: 4, Effects: SourceMemoryWrite | SourceSynchronize}, true, true},
		{"unknown write", read, SourceMemoryAccess{RelativeOffset: 8, Width: 4, Effects: SourceUnknown}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proof := SourceReadMotionProof{SameBase: tc.base, ReadNonTrapping: tc.nontrapping, UnsharedMemory: true}
			if CanDelayScalarReadPastWrite(tc.r, tc.w, proof) {
				t.Fatal("unsafe delay accepted")
			}
		})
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

func TestSourceEffectsForNumericControlAndMemorySize(t *testing.T) {
	for _, op := range []byte{0x5b, 0x66, 0x8b, 0xa7, 0xac, 0xad, 0xb2, 0xbf, 0xc4} {
		if got := OpcodeEffects(op); got != 0 {
			t.Fatalf("opcode %#x: unexpected effects %#x", op, got)
		}
	}
	for _, op := range []byte{0xa8, 0xa9, 0xaa, 0xab, 0xae, 0xaf, 0xb0, 0xb1} {
		if got := OpcodeEffects(op); got != SourceMayTrap {
			t.Fatalf("opcode %#x: effects %#x", op, got)
		}
	}
	for _, op := range []byte{0x02, 0x03, 0x04, 0x05, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f} {
		if got := OpcodeEffects(op); got != SourceControl {
			t.Fatalf("opcode %#x: effects %#x", op, got)
		}
	}
	if OpcodeEffects(0x00) != SourceControl|SourceMayTrap {
		t.Fatal("unreachable lost its trap or control effect")
	}
	if OpcodeEffects(0x3f) != SourceMemoryRead|SourceSynchronize {
		t.Fatal("memory.size lost memory or synchronization dependency")
	}
	if OpcodeEffects(0x40)&(SourceMemoryRead|SourceMemoryWrite|SourceSynchronize) != SourceMemoryRead|SourceMemoryWrite|SourceSynchronize {
		t.Fatal("memory.grow lost memory or synchronization dependency")
	}
	for _, op := range []byte{0x06, 0x07, 0x08, 0x10, 0x1a, 0x1b, 0xd0, 0xff} {
		if OpcodeEffects(op) != SourceUnknown {
			t.Fatalf("opcode %#x must stay conservative", op)
		}
	}
}

func TestPrefixedSourceEffects(t *testing.T) {
	tests := []struct {
		prefix byte
		sub    uint32
		want   SourceEffects
	}{
		{0xfc, 0, 0}, {0xfc, 7, 0},
		{0xfc, 8, SourceSegmentRead | SourceMemoryWrite | SourceMayTrap},
		{0xfc, 9, SourceSegmentWrite},
		{0xfc, 10, SourceMemoryRead | SourceMemoryWrite | SourceMayTrap},
		{0xfc, 11, SourceMemoryWrite | SourceMayTrap},
		{0xfc, 12, SourceSegmentRead | SourceTableWrite | SourceMayTrap},
		{0xfc, 13, SourceSegmentWrite},
		{0xfc, 14, SourceTableRead | SourceTableWrite | SourceMayTrap},
		{0xfc, 15, SourceTableRead | SourceTableWrite | SourceGC | SourceMayTrap},
		{0xfc, 16, SourceTableRead}, {0xfc, 17, SourceTableWrite | SourceMayTrap},
		{0xfc, 18, SourceUnknown},
		{0xfe, 0, SourceMemoryRead | SourceMayTrap | SourceSynchronize},
		{0xfe, 2, SourceMemoryRead | SourceMayTrap | SourceSynchronize},
		{0xfe, 3, SourceSynchronize}, {0xfe, 4, SourceUnknown}, {0xfe, 15, SourceUnknown},
		{0xfe, 0x10, SourceMemoryRead | SourceMayTrap | SourceSynchronize},
		{0xfe, 0x16, SourceMemoryRead | SourceMayTrap | SourceSynchronize},
		{0xfe, 0x17, SourceMemoryWrite | SourceMayTrap | SourceSynchronize},
		{0xfe, 0x1d, SourceMemoryWrite | SourceMayTrap | SourceSynchronize},
		{0xfe, 0x1e, SourceMemoryRead | SourceMemoryWrite | SourceMayTrap | SourceSynchronize},
		{0xfe, 0x4e, SourceMemoryRead | SourceMemoryWrite | SourceMayTrap | SourceSynchronize},
		{0xfe, 0x4f, SourceUnknown}, {0xfd, 0xffff, SourceUnknown}, {0xfb, 0, SourceUnknown},
	}
	for _, tc := range tests {
		if got := PrefixedOpcodeEffects(tc.prefix, tc.sub); got != tc.want {
			t.Fatalf("%#x:%#x effects %#x, want %#x", tc.prefix, tc.sub, got, tc.want)
		}
	}
	if SourceUnknown&(SourceSegmentRead|SourceSegmentWrite) != SourceSegmentRead|SourceSegmentWrite {
		t.Fatal("unknown instructions must retain segment effects")
	}
}

func TestSIMDSourceEffects(t *testing.T) {
	for sub := uint32(0); sub < 512; sub++ {
		class := wasm.SIMDSubopcodeSourceClass(sub)
		want := SourceUnknown
		switch class {
		case wasm.SIMDSourcePure:
			want = 0
		case wasm.SIMDSourceLoad:
			want = SourceMemoryRead | SourceMayTrap
		case wasm.SIMDSourceStore:
			want = SourceMemoryWrite | SourceMayTrap
		}
		if got := PrefixedOpcodeEffects(0xfd, sub); got != want {
			t.Fatalf("SIMD subopcode %#x: got %#x, want %#x", sub, got, want)
		}
	}
	load := SourceMemoryAccess{Effects: PrefixedOpcodeEffects(0xfd, 0), Traps: SourceBoundsTrap}
	if load.Effects != SourceUnknown && load.WithProvenBounds().Effects != SourceMemoryRead {
		t.Fatal("bounds proof must preserve the SIMD load dependency")
	}
}
