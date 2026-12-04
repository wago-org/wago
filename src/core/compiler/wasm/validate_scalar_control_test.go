package wasm

import (
	"reflect"
	"testing"
)

func TestScalarRunNestedControl(t *testing.T) {
	v := funcValidator{ctrls: []ctrlFrame{{kind: ctrlFunc}}}
	// Empty block, loop, i32.const 1, br_if to the block, br to the loop.
	r := reader{data: []byte{2, 0x40, 3, 0x40, 0x41, 1, 0x0d, 1, 0x0c, 0}}
	var facts ValidatedFuncFacts
	v.stepScalarRun(&r, nil, ValType{}, &facts)
	if r.pos != len(r.data) || len(v.vals) != 0 || len(v.ctrls) != 3 || v.top().kind != ctrlLoop || !v.top().unreachable {
		t.Fatalf("unexpected branch state at %d: stack %v, frames %v", r.pos, v.vals, v.ctrls)
	}
	var want ValidatedFuncFacts
	for _, kind := range []InstrKind{InstrBlock, InstrLoop, InstrBrIf, InstrBr} {
		want.observe(kind)
	}
	if facts != want {
		t.Fatalf("branch facts %+v, want %+v", facts, want)
	}

	v.initializedLocals = map[uint32]struct{}{7: {}}
	v.localInitLog = []uint32{7}
	r = reader{data: []byte{0x0b, 0x0b, 0x0b}}
	v.stepScalarRun(&r, nil, ValType{}, &facts)
	if r.pos != 2 || len(v.ctrls) != 1 || len(v.initializedLocals) != 0 || len(v.localInitLog) != 0 {
		t.Fatalf("unexpected state at function end: pc %d, frames %v, locals %v", r.pos, v.ctrls, v.localInitLog)
	}
}

func TestScalarRunControlFallback(t *testing.T) {
	for _, code := range [][]byte{{4, 0x40}, {2, 0x7f}, {0x0c, 1}, {0x0c, 0x80, 0}, {0x0d, 0}, {0x0b}} {
		// A result-producing label must be checked by the general validator.
		frame := ctrlFrame{kind: ctrlFunc, out: []ValType{I64}}
		v := funcValidator{ctrls: []ctrlFrame{frame}, vals: []val{{t: I64}}}
		r := reader{data: code}
		var facts ValidatedFuncFacts
		v.stepScalarRun(&r, nil, ValType{}, &facts)
		if r.pos != 0 || !reflect.DeepEqual(v.ctrls, []ctrlFrame{frame}) ||
			!reflect.DeepEqual(v.vals, []val{{t: I64}}) || facts != (ValidatedFuncFacts{}) {
			t.Fatalf("fallback changed state for %x", code)
		}
	}
}
