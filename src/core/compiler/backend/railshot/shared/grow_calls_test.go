package shared

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestGrowCallSummaryOverflowFallsBack(t *testing.T) {
	m := &wasm.Module{Code: []wasm.Func{{}}}
	summary := NewGrowCallSummary(m)
	for range maxGrowCallEdges + 1 {
		summary.Record(0, 0)
	}
	summary.Finish(m)
	if _, ok := summary.GrowingFunctions(m, nil); ok {
		t.Fatal("overflowing summary was published")
	}
	if summary.edgeCount != maxGrowCallEdges || len(summary.edges) != maxGrowCallEdges/growCallChunk {
		t.Fatalf("unbounded grow scratch: edges=%d chunks=%d", summary.edgeCount, len(summary.edges))
	}
}

func TestGrowCallSummaryRejectsIncompleteAndOtherModules(t *testing.T) {
	m := &wasm.Module{Code: []wasm.Func{{}}}
	summary := NewGrowCallSummary(m)
	if _, ok := summary.GrowingFunctions(m, nil); ok {
		t.Fatal("unfinished summary was published")
	}
	summary.Record(0, 0)
	summary.Finish(m)
	if _, ok := summary.GrowingFunctions(&wasm.Module{}, nil); ok {
		t.Fatal("summary was reused for another module")
	}
	if got := summary.ScratchBytes(); got < growCallChunk*8 {
		t.Fatalf("scratch accounting omitted edge storage: %d", got)
	}
	summary.Release()
	if got := summary.ScratchBytes(); got == 0 {
		t.Fatal("summary header must remain accounted for after release")
	}
	if len(summary.edges) != 0 || len(summary.heads) != 0 {
		t.Fatal("release retained graph backing")
	}
}
