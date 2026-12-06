package loopsummary

import "testing"

func TestNestedFactsAndOverflow(t *testing.T) {
	var b Builder
	b.Begin(10)
	b.WriteLocal(1)
	b.Begin(20)
	b.WriteLocal(2)
	c := Constant{Value: 42, Type: 1, Consumer: 0x6a}
	b.AddConstant(c)
	b.AddConstant(c)
	call := Call{Opcode: 0x11, TypeIndex: 2}
	b.AddCall(call)
	b.End()
	b.End()
	s := b.Summaries()
	if len(s) != 2 || !s[0].Complete || !s[1].Complete || s[0].Locals != 6 || s[1].Locals != 4 || s[0].ConstantCount != 1 || s[1].Constants[0] != c || s[0].Calls[0] != call {
		t.Fatalf("nested summaries: %+v", s)
	}
	b.Reset()
	b.Begin(0)
	for i := 0; i < maxConstants+1; i++ {
		b.AddConstant(Constant{Value: int64(i)})
	}
	b.End()
	if b.Summaries()[0].Complete {
		t.Fatal("constant overflow must fall back")
	}
	b.Reset()
	for i := 0; i < maxDepth+1; i++ {
		b.Begin(uint32(i))
	}
	for i := 0; i < maxDepth+1; i++ {
		b.End()
	}
	for _, s := range b.Summaries() {
		if s.Complete {
			t.Fatal("nesting overflow must invalidate every enclosing loop")
		}
	}
	b.Reset()
	b.Begin(0)
	b.WriteLocal(64)
	b.End()
	if b.Summaries()[0].Complete {
		t.Fatal("wide local must fall back")
	}
}

func TestReuseAndUnknownEffects(t *testing.T) {
	var b Builder
	b.Begin(1)
	b.Begin(2)
	b.Block()
	b.Unsupported()
	b.End()
	b.End()
	for _, s := range b.Summaries() {
		if s.Complete || !s.Barrier {
			t.Fatalf("unknown effect or barrier lost: %+v", s)
		}
	}
	b.Reset()
	b.Begin(3)
	b.End()
	if got := b.Summaries(); len(got) != 1 || !got[0].Complete || got[0].Offset != 3 || got[0].Barrier {
		t.Fatalf("stale facts after reset: %+v", got)
	}
}
