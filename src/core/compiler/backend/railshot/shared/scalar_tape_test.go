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
	if size := unsafe.Sizeof(scalarInstruction{}); size != 16 {
		t.Fatalf("instruction size = %d, want 16", size)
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
	if !summary.Eligible || !slices.Equal(worker.tape, want) {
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
	if worker.PrepareScalarFunction(fn, ft).Eligible || len(worker.tape) != 0 {
		t.Fatal("rejected preparation retained a previous tape")
	}
	worker.FinishWorker()
	if worker.Memory() != 0 {
		t.Fatal("worker finished with retained storage")
	}
}
