// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"encoding/binary"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestR2P1CallingLoopNoHotBrIfOrReadOnlyRespill(t *testing.T) {
	// Type 0: (i32) -> (i32)
	// Type 1: (i32, i32, i32, i32) -> (i32)
	typeSec := []byte{
		2,
		0x60, 1, 0x7f, 1, 0x7f,
		0x60, 4, 0x7f, 0x7f, 0x7f, 0x7f, 1, 0x7f,
	}
	funcSec := []byte{3, 0, 0, 1}

	// func 0: non-inlined integer helper (> T3 inline threshold, with a loop so it does not preserve caller pins)
	var helperCode []byte
	helperCode = append(helperCode, 0x03, 0x40)
	helperCode = append(helperCode, 0x20, 0x01, 0x20, 0x00, 0x6a)
	for i := 0; i < 160; i++ {
		helperCode = append(helperCode, 0x41, byte((i%30)+3), 0x6c, 0x41, byte((i%30)+7), 0x73)
	}
	helperCode = append(helperCode, 0x21, 0x01)
	helperCode = append(helperCode, 0x20, 0x00, 0x41, 0x01, 0x6b, 0x22, 0x00, 0x0d, 0x00)
	helperCode = append(helperCode, 0x0b, 0x20, 0x01, 0x0b)

	// func 1: calling loop with an inner bounds-check block + br_if.
	// Modifies 5 hot GP locals BEFORE the inner br_if so any eager flush at
	// br_if would emit 5 SP stores before the conditional branch; with cold-edge
	// br_if deferral, 0 SP stores appear before the first conditional branch!
	var boundsCode []byte
	boundsCode = append(boundsCode, 0x03, 0x40) // loop
	for k := 1; k <= 5; k++ {
		boundsCode = append(boundsCode, 0x20, byte(k), 0x41, 0x01, 0x6a, 0x21, byte(k))
	}
	boundsCode = append(boundsCode, 0x02, 0x40)                   // block (inner bounds check)
	boundsCode = append(boundsCode, 0x20, 0x01, 0x20, 0x00, 0x48) // i < n
	boundsCode = append(boundsCode, 0x0d, 0x00)                   // br_if 0 (cold!)
	boundsCode = append(boundsCode, 0x20, 0x01, 0x10, 0x00, 0x21, 0x01)
	boundsCode = append(boundsCode, 0x0b) // end block
	boundsCode = append(boundsCode, 0x20, 0x01, 0x20, 0x00, 0x48, 0x0d, 0x00)
	boundsCode = append(boundsCode, 0x0b, 0x20, 0x02, 0x0b)

	// func 2: calling loop with 3 read-only loop-invariant params (p1, p2, p3)
	// and 1 loop counter (p0) calling func 0 on every iteration.
	// Because calling loops converge eagerly to lsStackReg before the loop,
	// read-only pinned locals p1..p3 MUST NOT be re-spilled to [sp] inside the
	// loop body (at most 1 SP store for the mutated counter p0 / accumulator).
	var roLoopCode []byte
	roLoopCode = append(roLoopCode, 0x03, 0x40) // loop
	// Pass p0 + p1 + p2 + p3 to func 0; never mutate p1, p2, p3 inside loop!
	roLoopCode = append(roLoopCode,
		0x20, 0x00, 0x20, 0x01, 0x6a,
		0x20, 0x02, 0x6a,
		0x20, 0x03, 0x6a,
		0x10, 0x00, // call 0
		0x1a, // drop
	)
	roLoopCode = append(roLoopCode, 0x20, 0x00, 0x41, 0x01, 0x6b, 0x22, 0x00, 0x0d, 0x00)
	roLoopCode = append(roLoopCode, 0x0b, 0x20, 0x01, 0x20, 0x02, 0x6a, 0x20, 0x03, 0x6a, 0x0b)

	var codeSec []byte
	codeSec = encodeU32(codeSec, 3)
	codeSec = append(codeSec, wasmFuncBody([][2]uint32{{1, 0x7f}}, helperCode)...)
	codeSec = append(codeSec, wasmFuncBody([][2]uint32{{5, 0x7f}}, boundsCode)...)
	codeSec = append(codeSec, wasmFuncBody(nil, roLoopCode)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, wasmSection(1, typeSec)...)
	mod = append(mod, wasmSection(3, funcSec)...)
	mod = append(mod, wasmSection(10, codeSec)...)

	m, err := wasm.DecodeModule(mod)
	if err != nil {
		t.Fatalf("wasm.DecodeModule failed: %v", err)
	}
	cm, err := CompileModule(m)
	if err != nil {
		t.Fatalf("CompileModule failed: %v", err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}

	// Check func 1: 0 SP stores between loop start and the first conditional
	// branch (the inner br_if) — proving cold-edge br_if deferral!
	f1Start := cm.Entry[1]
	f1End := cm.Entry[2]
	l1Start, l1End, ok := findTightestBackBranchLoop(cm.Code, f1Start, f1End)
	if !ok {
		t.Fatalf("func 1: failed to find hot loop")
	}
	brIfOff := -1
	for off := l1Start; off < l1End; off += 4 {
		w := binary.LittleEndian.Uint32(cm.Code[off : off+4])
		// B.cond (0x54......), CBZ/CBNZ (0x34/0x35/0xb4/0xb5), TBZ/TBNZ (0x36/0x37/0xb6/0xb7)
		if (w&0xff000010) == 0x54000000 || (w&0x7e000000) == 0x34000000 || (w&0x7e000000) == 0x36000000 {
			brIfOff = off
			break
		}
	}
	if brIfOff < 0 {
		t.Fatalf("func 1: failed to locate inner br_if branch in loop [%d..%d]", l1Start, l1End)
	}
	spStoresBeforeBrIf := 0
	for off := l1Start; off < brIfOff; off += 4 {
		if isSPStore(binary.LittleEndian.Uint32(cm.Code[off : off+4])) {
			spStoresBeforeBrIf++
		}
	}
	if spStoresBeforeBrIf != 0 {
		t.Fatalf("func 1 (inner br_if in calling loop): expected 0 SP stores before br_if [%d..%d], got %d",
			l1Start, brIfOff, spStoresBeforeBrIf)
	}

	// Check func 2: read-only pinned params p1..p3 MUST NOT be re-spilled inside
	// the calling loop! Only p0 is mutated (at most 1 SP store in the loop).
	f2Start := cm.Entry[2]
	f2End := len(cm.Code)
	l2Start, l2End, ok := findTightestBackBranchLoop(cm.Code, f2Start, f2End)
	if !ok {
		t.Fatalf("func 2: failed to find calling loop")
	}
	f2SpStores := 0
	for off := l2Start; off <= l2End; off += 4 {
		w := binary.LittleEndian.Uint32(cm.Code[off : off+4])
		if isSPStore(w) {
			t.Logf("func 2 loop SP store at off=%d word=0x%08x", off, w)
			f2SpStores++
		}
	}
	if f2SpStores > 1 {
		t.Fatalf("func 2 (read-only pinned locals in calling loop): expected <= 1 SP store inside loop [%d..%d], got %d (read-only locals must stay lsStackReg and not re-spill on every call)",
			l2Start, l2End, f2SpStores)
	}
}
