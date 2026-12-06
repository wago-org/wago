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
