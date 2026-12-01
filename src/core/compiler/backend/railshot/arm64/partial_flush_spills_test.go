//go:build arm64

package arm64

import (
	"bytes"
	"fmt"
	"testing"

	encoder "github.com/wago-org/wago/src/core/encoder/arm64"
)

func TestPartialFlushKeepsNewVectorSpillsAboveDestinations(t *testing.T) {
	for _, floor := range []int{0, 80} {
		t.Run(fmt.Sprint(floor), func(t *testing.T) {
			f := fn{a: &encoder.Asm{}, s: newStack(), spillFloor: floor, localSlot: []uint32{0}, nLocalSlots: 2}
			f.pushValue(storage{kind: stLocalRef, typ: mtV128})
			for reg := Reg(0); reg < 16; reg++ {
				f.fpinnedLocalMask = f.fpinnedLocalMask.add(reg)
			}
			for reg := Reg(16); reg < 32; reg++ {
				f.pushVReg(reg)
			}
			condition := f.pushValue(storage{kind: stConst, typ: mtI32, cval: 1})
			f.flushBelow(condition)
			slots := 2 * (1 + 32 - 16)
			var expected encoder.Asm
			expected.StrQ(SP, f.spillOff(max(floor, slots)), Reg(16))
			want := expected.B
			if !bytes.HasPrefix(f.a.B, want) {
				t.Fatalf("first spill = %x, want %x above canonical destinations", f.a.B[:len(want)], want)
			}
			if f.spillFloor != floor {
				t.Fatalf("spill floor=%d, want restored %d", f.spillFloor, floor)
			}
			if f.s.back() != condition || condition.st.kind != stConst || condition.st.cval != 1 {
				t.Fatal("partial flush changed condition")
			}
			roots := f.rootsBottomToTop()
			for i, id := range roots[:len(roots)-1] {
				root := f.s.node(id)
				if root.st.kind != stSlot || root.st.typ != mtV128 || root.st.aux != uint32(i*2) {
					t.Fatalf("root%d is not canonical: %+v", i, root.st)
				}
			}
		})
	}
}

// Sources above the boundary, including deferred children, are still live after
// the prefix has been stored. Their homes can overlap that prefix's destinations.
func TestPartialFlushPreservesLiveSuffix(t *testing.T) {
	for _, floor := range []int{0, 80} {
		t.Run(fmt.Sprint(floor), func(t *testing.T) {
			f := fn{a: &encoder.Asm{}, s: newStack(), spillFloor: floor, globalCellReg: regNone}
			prefix := f.pushValue(storage{kind: stConst, typ: mtI64, cval: 53})
			left := f.pushValue(storage{kind: stSlot, typ: mtI64, aux: 0})
			right := f.pushValue(storage{kind: stSlot, typ: mtI64, aux: 1})
			f.pushBinOp(opAdd, mtI64)
			boundary := f.s.back()
			vector := f.pushValue(storage{kind: stSlot, typ: mtV128, aux: 0})
			live := f.pushReg(X0, mtI64)
			f.pinned = maskOf(X0)
			left.st.setGCRoot(true)
			beforeBoundary, beforeRight, beforeLive := boundary.st, right.st, live.st
			if got := f.flushBelow(boundary); got != 1 {
				t.Fatalf("flushed %d roots, want 1", got)
			}
			if prefix.st.kind != stSlot || prefix.st.aux != 0 {
				t.Fatal("prefix was not canonicalized")
			}
			if left.st.aux < uint32(max(floor, 2)) || vector.st.aux <= left.st.aux {
				t.Fatalf("suffix sources not staged: scalar=%d vector=%d", left.st.aux, vector.st.aux)
			}
			if !left.st.hasGCRoot() || vector.st.typ != mtV128 || vector.st.kind != stSlot {
				t.Fatal("staging changed suffix metadata")
			}
			if boundary.st != beforeBoundary || right.st != beforeRight || live.st != beforeLive ||
				f.s.node(f.regUser[X0]) != live || f.pinned != maskOf(X0) || f.spillFloor != floor {
				t.Fatal("partial flush changed the live suffix or caller's floor")
			}
			if roots := f.rootsBottomToTop(); len(roots) != 4 || f.s.node(roots[1]) != boundary || f.s.node(roots[2]) != vector || f.s.node(roots[3]) != live {
				t.Fatal("partial flush changed the logical suffix")
			}
			if f.maxSpill < int(vector.st.aux)+2 {
				t.Fatal("frame does not cover the staged vector")
			}
		})
	}
}

func TestStageFlushCopiesToCanonicalSlotsBackwards(t *testing.T) {
	f := fn{a: &encoder.Asm{B: make([]byte, 0, 128)}, s: newStack(), spillFloor: 5, maxSpill: 10}
	prefix := f.pushValue(storage{kind: stConst, typ: mtI64, cval: 53})
	scalar := f.pushValue(storage{kind: stSlot, typ: mtF64, aux: 0})
	vector := f.pushValue(storage{kind: stSlot, typ: mtV128, aux: 1})
	tail := f.pushValue(storage{kind: stSlot, typ: mtI64, aux: 3})
	tail.st.setGCRoot(true)
	high := f.pushValue(storage{kind: stSlot, typ: mtI64, aux: 9})
	live := f.pushReg(X0, mtI64)
	f.pinned = maskOf(X0)
	roots := [...]*elem{prefix, scalar, vector, tail}
	ids := [...]nodeID{f.s.id(prefix), f.s.id(scalar), f.s.id(vector), f.s.id(tail)}
	original := [...]storage{prefix.st, scalar.st, vector.st, tail.st}
	allocs := testing.AllocsPerRun(100, func() {
		for i, e := range roots {
			e.st = original[i]
		}
		f.a.B = f.a.B[:0]
		f.maxSpill = 10
		f.stageFlushSpills(5, ids[:])
	})
	if allocs != 0 {
		t.Fatalf("direct copy allocations = %v, want zero", allocs)
	}
	wantSlots := [...]uint32{0, 1, 2, 4}
	for i, root := range roots {
		want := original[i]
		want.aux = wantSlots[i]
		if root.st != want {
			t.Fatalf("root %d storage = %+v, want %+v", i, root.st, want)
		}
	}
	if high.st.aux != 9 || f.s.node(f.regUser[X0]) != live || f.pinned != maskOf(X0) || f.spillFloor != 5 || f.maxSpill != 10 {
		t.Fatal("direct copy changed live suffix, register ownership, floor, or frame extent")
	}
	want := fn{a: &encoder.Asm{}}
	// The vector shifts right one slot, so its high half must move first too.
	for _, move := range [][2]int{{3, 4}, {2, 3}, {1, 2}, {0, 1}} {
		want.ld64(X16, SP, f.spillOff(move[0]))
		want.st64(SP, f.spillOff(move[1]), X16)
	}
	if !bytes.Equal(f.a.B, want.a.B) {
		t.Fatalf("direct copy code = %x, want backward moves %x", f.a.B, want.a.B)
	}
}

func TestStageFlushKeepsPermutedSourcesDisjoint(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack(), spillFloor: 2}
	left := f.pushValue(storage{kind: stSlot, typ: mtI64, aux: 1})
	right := f.pushValue(storage{kind: stSlot, typ: mtI64, aux: 0})
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: 1})
	f.stageFlushSpills(2, []nodeID{f.s.id(left), f.s.id(right)})
	if left.st.aux != 2 || right.st.aux != 2+1 || f.maxSpill != 2+2 {
		t.Fatalf("permuted sources were not staged disjointly: %d %d max=%d", left.st.aux, right.st.aux, f.maxSpill)
	}
}

func TestStageFlushDirectSkipsSafeSlots(t *testing.T) {
	f := fn{a: &encoder.Asm{}, s: newStack(), spillFloor: 4, maxSpill: 6}
	canonical := f.pushValue(storage{kind: stSlot, typ: mtI64, aux: 0})
	prefix := f.pushValue(storage{kind: stConst, typ: mtI64, cval: 53})
	moving := f.pushValue(storage{kind: stSlot, typ: mtI64, aux: 1})
	high := f.pushValue(storage{kind: stSlot, typ: mtI64, aux: 5})
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: 1})
	f.stageFlushSpills(4, []nodeID{f.s.id(canonical), f.s.id(prefix), f.s.id(moving), f.s.id(high)})
	if canonical.st.aux != 0 || moving.st.aux != 2 || high.st.aux != 5 || f.maxSpill != 6 {
		t.Fatal("direct copy changed a safe source or staged an unnecessary range")
	}
	want := fn{a: &encoder.Asm{}}
	want.ld64(X16, SP, f.spillOff(1))
	want.st64(SP, f.spillOff(2), X16)
	if !bytes.Equal(f.a.B, want.a.B) {
		t.Fatalf("copy code = %x, want only the unsafe source copied: %x", f.a.B, want.a.B)
	}
}
