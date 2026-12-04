//go:build arm64

package arm64

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

func TestInlineExpressionFramesAndWorkerOverflow(t *testing.T) {
	var scanner byteBodyScanner
	eligibility := newGlobalEligibilityTracker(1)
	var globals shared.GlobalHintAccumulator
	for _, depth := range []int{8, 12, 2, 12} {
		body := make([]byte, 0, 3*depth+5)
		for i := 0; i < depth-1; i++ {
			body = append(body, 0x02, 0x40) // block
		}
		body = append(body, 0x04, 0x40, 0x23, 0x00, 0x1a, 0x05, 0x01) // if and else
		for i := 0; i < depth+1; i++ {
			body = append(body, 0x0b)
		}
		globals.Reset(1)
		hints := newFuncHints(0, 1)
		hints, err := scanner.scanBodyBytesIntoModule(body, 0, 0, 1, 0, nil, hints, &eligibility, nil, nil, nil, nil, 0, &globals, true, false)
		if err != nil {
			t.Fatal(err)
		}
		if int(hints.maxControlDepth) != depth {
			t.Fatalf("depth %d tracked as %d", depth, hints.maxControlDepth)
		}
		wantOverflow := 4
		if depth == 8 {
			wantOverflow = 0
		}
		if len(scanner.exprParentOverflow) != wantOverflow {
			t.Fatalf("depth %d retained %d overflow frames, want %d", depth, len(scanner.exprParentOverflow), wantOverflow)
		}
	}
}
