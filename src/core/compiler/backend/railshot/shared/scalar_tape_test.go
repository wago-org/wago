// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"slices"
	"testing"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

type scalarTapeTarget struct {
	scalarTestTarget
	constant int64
	wide     bool
}

func (t *scalarTapeTarget) Constant(_ uint8, value int64, wide bool) {
	t.constant, t.wide = value, wide
}

func TestScalarTapeReusesDecodedInstructions(t *testing.T) {
	if size := unsafe.Sizeof(scalarTapeEntry{}); size != 8 {
		t.Fatalf("instruction size = %d, want 8", size)
	}
	ft := &wasm.CompType{Results: []wasm.ValType{wasm.I64}}
	fn := &wasm.Func{BodyBytes: []byte{0x42, 0x80, 0x7f, 0x42, 0x01, 0x7c, 0x0b}}
	var worker ScalarState
	summary := worker.PrepareScalarFunction(fn, ft)
	want := []scalarInstruction{
		{opcode: 0x42, immediate: -128, pc: 0},
		{opcode: 0x42, immediate: 1, pc: 3},
		{opcode: 0x7c, pc: 5},
		{opcode: 0x0b, pc: 6},
	}
	decoded := make([]scalarInstruction, len(worker.tape.entries))
	for i := range decoded {
		decoded[i] = worker.tape.instruction(i)
	}
	if !summary.Eligible || !slices.Equal(decoded, want) {
		t.Fatalf("preparation = %+v, %+v", summary, worker.tape)
	}
	target := &scalarTapeTarget{}
	if _, err := worker.CompilePreparedScalar(summary, nil, 0, target); err != nil {
		t.Fatal(err)
	}
	if target.constant != -127 || !target.wide {
		t.Fatalf("emitted constant = %d (wide=%v)", target.constant, target.wide)
	}
	if _, err := worker.CompilePreparedScalar(summary, nil, 0, target); err == nil {
		t.Fatal("consumed tape was reused")
	}
	if !worker.PrepareScalarFunction(fn, ft).Eligible {
		t.Fatal("second preparation failed")
	}
	fn.BodyBytes = []byte{0x42, 0x00, 0x7f, 0x0b} // i64.div_s requires a trap check.
	if worker.PrepareScalarFunction(fn, ft).Eligible || len(worker.tape.entries) != 0 {
		t.Fatal("rejected preparation retained a previous tape")
	}
	fn.BodyBytes = []byte{0x42, 0x80, 0x80, 0x80, 0x80, 0x80, 0x20, 0x0b}
	summary = worker.PrepareScalarFunction(fn, ft)
	if !summary.Eligible || worker.tape.instruction(0).immediate != 1<<40 || len(worker.tape.literals) != 1 {
		t.Fatal("wide constant did not round-trip through the literal table")
	}
	if _, err := worker.CompilePreparedScalar(summary, nil, 0, target); err != nil || target.constant != 1<<40 {
		t.Fatalf("wide literal = %d, %v", target.constant, err)
	}
	worker.FinishWorker()
	if worker.Memory() != 0 {
		t.Fatal("worker finished with retained storage")
	}
}

func TestScalarTapeResumesAtOriginalInstructionBoundary(t *testing.T) {
	ft := &wasm.CompType{Results: []wasm.ValType{wasm.I64}}
	wideConstant := []byte{0x42, 0x80, 0x80, 0x80, 0x80, 0x80, 0x20}
	var body []byte
	for i := 0; i < scalarTapeCapacity/2-1; i++ {
		body = append(body, wideConstant...)
		body = append(body, 0x1a) // drop
	}
	body = append(body, 0x01) // nop, so the wide literal is the last cached instruction.
	body = append(body, wideConstant...)
	body = append(body, wideConstant...)
	body = append(body, 0x7c, 0x0b) // i64.add, end

	var worker ScalarState
	summary := worker.PrepareScalarFunction(&wasm.Func{BodyBytes: body}, ft)
	if !summary.Eligible || len(worker.tape.entries) != scalarTapeCapacity {
		t.Fatalf("admission = %+v, cached %d instructions", summary, len(worker.tape.entries))
	}
	if got := worker.tape.resumePC; got != len(body)-len(wideConstant)-2 {
		t.Fatalf("source resume offset = %d", got)
	}
	target := &scalarTapeTarget{}
	if _, err := worker.CompilePreparedScalar(summary, nil, 0, target); err != nil {
		t.Fatal(err)
	}
	if target.constant != 1<<41 || !target.wide {
		t.Fatalf("emitted constant = %d (wide=%v)", target.constant, target.wide)
	}
	if worker.tape.source != nil || worker.tape.resumePC != 0 {
		t.Fatal("consumed tape retained its source")
	}
	var sourceWorker ScalarState
	sourceTarget := &scalarTapeTarget{}
	if _, err := sourceWorker.CompileScalar(body, summary, nil, 0, sourceTarget); err != nil {
		t.Fatal(err)
	}
	if sourceTarget.constant != target.constant || sourceTarget.wide != target.wide {
		t.Fatalf("source-backed tape emitted %d (wide=%v)", sourceTarget.constant, sourceTarget.wide)
	}
	if sourceWorker.tape.source != nil || cap(sourceWorker.tape.entries) != 0 || cap(sourceWorker.tape.literals) != 0 {
		t.Fatal("source-backed tape retained source or decoded backing")
	}
}
