// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestT1LocalLivenessLoopAwareAndSingleWriteDom(t *testing.T) {
	// Build minimal module with 1 callee (func 0: (i32)->(i32)) so classifier handles call 0.
	raw := []byte{
		0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00,
		0x01, 0x06, 0x01, 0x60, 0x01, 0x7f, 0x01, 0x7f, // type 0: (i32)->(i32)
		0x03, 0x02, 0x01, 0x00, // func 0: type 0
		0x0a, 0x06, 0x01, 0x04, 0x00, 0x20, 0x00, 0x0b, // code 0: local.get 0; end
	}
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatalf("DecodeModule: %v", err)
	}
	cls := wasm.NewModuleInstructionClassifier(m, true)

	// Body with 3 locals:
	//   local 0 (param): read before loop, never read inside or after loop -> DEAD at call inside loop!
	//   local 1 (declared): written once in entry block before any read -> SingleWriteDom & DeadAtEntry, read inside loop -> LIVE at call inside loop!
	//   local 2 (declared): read inside loop (default-zero on iter 0!) then written -> NOT DeadAtEntry, NOT SingleWriteDom, LIVE at call inside loop!
	body := []byte{
		0x41, 0x2a, // off 0: i32.const 42
		0x21, 0x01, // off 2: local.set 1
		0x20, 0x00, // off 4: local.get 0
		0x1a,       // off 6: drop
		0x03, 0x40, // off 7: loop
		0x20, 0x02, // off 9: local.get 2
		0x20, 0x01, // off 11: local.get 1
		0x6a,       // off 13: i32.add
		0x10, 0x00, // off 14: call 0   <-- local 0 dead, local 1 live (loop read!), local 2 live (loop read!)
		0x21, 0x02, // off 16: local.set 2
		0x20, 0x02, // off 18: local.get 2
		0x0d, 0x00, // off 20: br_if 0
		0x0b,       // off 22: end loop
		0x20, 0x02, // off 23: local.get 2
		0x10, 0x00, // off 25: call 0   <-- local 0, 1, 2 ALL dead after this call!
		0x0b,       // off 27: end func
	}

	var l T1LocalLiveness
	if !l.Compute(body, 1, 3, 0, &cls) {
		t.Fatalf("Compute returned false")
	}
	if !l.HasLoop {
		t.Fatalf("expected HasLoop=true")
	}
	// Soundness #2: local 0 (immutable param) and local 1 (single entry write before read) are SingleWriteDom;
	// local 2 (read before write inside loop) MUST NOT be SingleWriteDom!
	if l.SingleWriteDom&(1<<0) == 0 {
		t.Fatalf("expected param local 0 in SingleWriteDom, got %#x", l.SingleWriteDom)
	}
	if l.SingleWriteDom&(1<<1) == 0 {
		t.Fatalf("expected entry-written local 1 in SingleWriteDom, got %#x", l.SingleWriteDom)
	}
	if l.SingleWriteDom&(1<<2) != 0 {
		t.Fatalf("local 2 read before write in loop MUST NOT be in SingleWriteDom, got %#x", l.SingleWriteDom)
	}
	// DeadAtEntry: local 1 is overwritten before any read; local 2 is read before write (needs zero-init!).
	if !l.IsDeadAtEntry(1) {
		t.Fatalf("expected local 1 DeadAtEntry=true")
	}
	if l.IsDeadAtEntry(2) {
		t.Fatalf("expected local 2 DeadAtEntry=false (read before write in loop!)")
	}
	// At call inside loop (off 14): local 0 is dead, locals 1 & 2 MUST be live (read inside loop)!
	if !l.IsDeadAfter(14, 0) {
		t.Fatalf("expected local 0 dead after call at off 14")
	}
	if l.IsDeadAfter(14, 1) {
		t.Fatalf("SOUNDNESS BUG: local 1 read inside loop MUST be live at off 14")
	}
	if l.IsDeadAfter(14, 2) {
		t.Fatalf("SOUNDNESS BUG: local 2 read inside loop MUST be live at off 14")
	}
	// At call after loop (off 25): locals 0, 1, 2 are ALL dead!
	for x := 0; x < 3; x++ {
		if !l.IsDeadAfter(25, x) {
			t.Fatalf("expected local %d dead after call at off 25", x)
		}
	}
}

func TestT1LocalLivenessLoopExitsToOuterBlock(t *testing.T) {
	// Regression test: local 0 is never read inside the loop, only AFTER an outer
	// block exited via `br 1` from inside the loop, while the loop itself ends with
	// `br 0; end; unreachable`. local 0 MUST stay live at the call inside the loop!
	raw := []byte{
		0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00,
		0x01, 0x04, 0x01, 0x60, 0x00, 0x00, // type 0: ()->()
		0x03, 0x02, 0x01, 0x00,
		0x0a, 0x04, 0x01, 0x02, 0x00, 0x0b,
	}
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatalf("DecodeModule: %v", err)
	}
	cls := wasm.NewModuleInstructionClassifier(m, true)

	body := []byte{
		0x02, 0x40, // off 0: block $exit
		0x03, 0x40, // off 2: loop $L
		0x41, 0x01, // off 4: i32.const 1
		0x0d, 0x01, // off 6: br_if $exit
		0x10, 0x00, // off 8: call 0  <-- local 0 MUST be live here (live after $exit!)
		0x0c, 0x00, // off 10: br $L
		0x0b,       // off 12: end loop
		0x00,       // off 13: unreachable
		0x0b,       // off 14: end $exit
		0x20, 0x00, // off 15: local.get 0
		0x1a,       // off 17: drop
		0x0b,       // off 18: end func
	}
	var l T1LocalLiveness
	if !l.Compute(body, 1, 1, 0, &cls) {
		t.Fatalf("Compute returned false")
	}
	if l.IsDeadAfter(8, 0) {
		t.Fatalf("SOUNDNESS BUG: local 0 is live at outer block exit and MUST remain live at call inside loop (off 8)")
	}
}
