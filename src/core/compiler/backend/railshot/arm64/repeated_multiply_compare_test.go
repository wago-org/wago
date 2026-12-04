//go:build arm64

package arm64

import "testing"

func TestRepeatedMultiplyCompare(t *testing.T) {
	const mul = 0x1b007c00 | 19<<16 | 19<<5
	const cmp = 0x6b00001f | 20<<16
	code := [...]uint32{
		mul | 9,    // mul w9, w19, w19
		cmp | 9<<5, // cmp w9, w20
		0x54000148, // b.hi past the region
		0x34000153, // cbz w19 past the region
		0x1ac00800 | 19<<16 | 20<<5 | 10,
		0x1b008000 | 19<<16 | 20<<10 | 10<<5 | 9,
		0x35000089,  // cbnz w9 past the region
		mul | 10,    // mul w10, w19, w19
		cmp | 10<<5, // cmp w10, w20
		0x1a9f07e9,  // cset w9, ne
		nopWord,
		nopWord,
		nopWord,
	}
	for _, tc := range []struct {
		name          string
		index         int
		word          uint32
		target, entry int
		ok            bool
	}{
		{name: "reuse", index: -1, target: -1, entry: -1, ok: true},
		{name: "changed operand", index: 4, word: 0x11000673, target: -1, entry: -1},
		{name: "flags clobbered", index: 4, word: 0x7100027f, target: -1, entry: -1},
		{name: "register width changed", index: 7, word: mul | 10 | 1<<31, target: -1, entry: -1},
		{name: "incoming branch", index: -1, target: 16, entry: -1},
		{name: "incoming branch at comparison", index: -1, target: 32, entry: -1},
		{name: "entry at comparison", index: -1, target: -1, entry: 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := make([]byte, 4*len(code))
			for i, word := range code {
				wrWord(b, 4*i, word)
			}
			if tc.index >= 0 {
				wrWord(b, 4*tc.index, tc.word)
			}
			var targets [1]uint64
			branchTargetAdd(targets[:], tc.target, len(b))
			pc, ok := repeatedMultiplyCompare(b, 0, targets[:], []int{tc.entry})
			if ok != tc.ok || ok && pc != 32 {
				t.Fatalf("comparison = (%d, %v), want position 32 if eligible=%v", pc, ok, tc.ok)
			}
		})
	}
}

func TestFoldConditionalAccumulatorIncrement(t *testing.T) {
	const setNE uint32 = 0x1a9f07e9 // cset w9, ne
	const incTmp = 0x11000400 | 9<<5 | 9
	const addTmp = 0x0b000000 | 9<<16 | 21<<5 | 21
	for _, tc := range []struct {
		name   string
		target int
		next   uint32
		ok     bool
	}{
		{name: "overwritten temporary", target: -1, next: 0x52800009, ok: true},
		{name: "live temporary", target: -1, next: 0x2a0903e0},
		{name: "incoming branch", target: 8, next: 0x52800009},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := make([]byte, 16)
			for i, word := range []uint32{setNE, incTmp, addTmp, tc.next} {
				wrWord(b, i*4, word)
			}
			var targets [1]uint64
			branchTargetAdd(targets[:], tc.target, len(b))
			if got := foldConditionalAccumulatorIncrement(b, 0, targets[:], nil); got != tc.ok {
				t.Fatalf("fold = %t, want %t", got, tc.ok)
			}
			if tc.ok && (rdWord(b, 0) != 0x110006b5 || rdWord(b, 4) != 0x1a9506b5 || rdWord(b, 8) != nopWord) {
				t.Fatalf("folded instructions = %x", b[:12])
			}
		})
	}
}
