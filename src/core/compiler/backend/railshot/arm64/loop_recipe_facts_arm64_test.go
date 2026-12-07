//go:build arm64

package arm64

import (
	"testing"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestLoopRecipeFactsRespectBoundariesAndImmediates(t *testing.T) {
	classifier := wasm.NewModuleInstructionClassifier(nil, true)
	// Opcode-shaped bytes in immediates must not become facts. Nested loop
	// instructions do count; instructions after the matching end do not.
	body := []byte{0x43, 0x28, 0x36, 0x75, 0x0b, 0x03, 0x40,
		0x28, 0, 0, 0x36, 0, 0, 0x75, 0x0b, 0x0b,
		0x28, 0, 0, 0x36, 0, 0}
	r := wasm.ReaderFrom(body)
	var facts loopRecipeFacts
	locals, calls := scanLoopSetLocalsFacts(&r, classifier, nil, nil, &facts)
	if locals == nil || calls || r.Offset() != 0 || !facts.complete || facts.loads != 1 || facts.stores != 1 || !facts.signedShift {
		t.Fatalf("locals=%v calls=%v offset=%d facts=%+v", locals, calls, r.Offset(), facts)
	}
	want := shared.SourceMemoryRead | shared.SourceMemoryWrite | shared.SourceMayTrap | shared.SourceControl
	if facts.effects&want != want || facts.mayHaveEffect(shared.SourceGC) {
		t.Fatalf("effects=%#x, want at least %#x and no GC", facts.effects, want)
	}
}

func TestLoopSourceEffectsConservative(t *testing.T) {
	classifier := wasm.NewModuleInstructionClassifier(nil, true)
	for _, tc := range []struct {
		name      string
		body      []byte
		want      shared.SourceEffects
		wantGC    bool
		wantCalls bool
	}{
		{"pure local", []byte{0x20, 0, 0x41, 1, 0x6a, 0x0b}, shared.SourceLocalRead | shared.SourceControl, false, false},
		{"trapping division", []byte{0x6d, 0x0b}, shared.SourceMayTrap | shared.SourceControl, false, false},
		{"memory", []byte{0x28, 0, 0, 0x36, 0, 4, 0x0b}, shared.SourceMemoryRead | shared.SourceMemoryWrite | shared.SourceMayTrap, false, false},
		{"call unknown", []byte{0x10, 0, 0x0b}, shared.SourceUnknown, true, true},
		{"unclassified opcode", []byte{0x1a, 0x0b}, shared.SourceUnknown, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := wasm.ReaderFrom(tc.body)
			var facts loopRecipeFacts
			_, calls := scanLoopSetLocalsFacts(&r, classifier, nil, nil, &facts)
			if !facts.complete || calls != tc.wantCalls || facts.effects&tc.want != tc.want || facts.mayHaveEffect(shared.SourceGC) != tc.wantGC {
				t.Fatalf("calls=%v facts=%+v want=%#x GC=%v", calls, facts, tc.want, tc.wantGC)
			}
		})
	}
	// Reuse must discard a previous complete proof before a truncated scan.
	facts := loopRecipeFacts{complete: true}
	r := wasm.ReaderFrom([]byte{0x28})
	scanLoopSetLocalsFacts(&r, classifier, nil, nil, &facts)
	if !facts.mayHaveEffect(shared.SourceGC) {
		t.Fatalf("incomplete scan proved GC absent: %+v", facts)
	}
	if buildfeatures.GC != 0 {
		r = wasm.ReaderFrom([]byte{0xfb, 11, 0, 0x0b}) // array.get type 0
		scanLoopSetLocalsFacts(&r, classifier, nil, nil, &facts)
		if !facts.complete || !facts.mayHaveEffect(shared.SourceGC) {
			t.Fatalf("GC opcode was not preserved: %+v", facts)
		}
	}
	// A decoded saturating conversion is pure; its prefix is not itself an
	// unknown instruction, and the subopcode byte is not a separate opcode.
	r = wasm.ReaderFrom([]byte{0xfc, 0, 0x0b})
	scanLoopSetLocalsFacts(&r, classifier, nil, nil, &facts)
	if !facts.complete || facts.mayHaveEffect(shared.SourceGC) {
		t.Fatalf("pure prefixed opcode stayed unknown: %+v", facts)
	}
	if buildfeatures.SIMD != 0 {
		// A v128 load retains both the memory and trap dependencies; a pure
		// vector constant must not acquire an unknown GC effect.
		r = wasm.ReaderFrom([]byte{0xfd, 0, 0, 0, 0x0b})
		scanLoopSetLocalsFacts(&r, classifier, nil, nil, &facts)
		want := shared.SourceMemoryRead | shared.SourceMayTrap
		if !facts.complete || facts.effects&want != want || facts.mayHaveEffect(shared.SourceGC) {
			t.Fatalf("SIMD load effects=%+v, want %#x and no GC", facts, want)
		}
		constant := append([]byte{0xfd, 12}, make([]byte, 16)...)
		constant = append(constant, 0x0b)
		r = wasm.ReaderFrom(constant)
		scanLoopSetLocalsFacts(&r, classifier, nil, nil, &facts)
		if !facts.complete || facts.mayHaveEffect(shared.SourceGC|shared.SourceMemoryRead|shared.SourceMemoryWrite) {
			t.Fatalf("pure SIMD constant effects=%+v", facts)
		}
	}
}

func TestLoopRecipeFactsSaturateAndFailClosed(t *testing.T) {
	classifier := wasm.NewModuleInstructionClassifier(nil, true)
	var body []byte
	for i := 0; i < 9; i++ {
		body = append(body, 0x28, 0, 0, 0x36, 0, 0)
	}
	body = append(body, 0x0b)
	r := wasm.ReaderFrom(body)
	var facts loopRecipeFacts
	if _, calls := scanLoopSetLocalsFacts(&r, classifier, nil, nil, &facts); calls || !facts.complete || facts.loads != 6 || facts.stores != 2 {
		t.Fatalf("calls=%v facts=%+v", calls, facts)
	}
	for _, invalid := range [][]byte{{0x28}, {0x28, 0}, {0x75}, {0x21, 0x80}} {
		r := wasm.ReaderFrom(invalid)
		facts = loopRecipeFacts{}
		if _, calls := scanLoopSetLocalsFacts(&r, classifier, nil, nil, &facts); !calls || facts.complete {
			t.Fatalf("incomplete body %x: calls=%v facts=%+v", invalid, calls, facts)
		}
	}
	work := uint16(scopedLoopConstWorkLimit)
	uses := scopedLoopConstUses{work: &work}
	r = wasm.ReaderFrom(body)
	facts = loopRecipeFacts{}
	if _, calls := scanLoopSetLocalsFacts(&r, classifier, nil, &uses, &facts); !calls || facts.complete {
		t.Fatalf("exhausted budget: calls=%v facts=%+v", calls, facts)
	}
}
