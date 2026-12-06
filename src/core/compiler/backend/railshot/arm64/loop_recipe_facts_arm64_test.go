//go:build arm64

package arm64

import (
	"testing"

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
