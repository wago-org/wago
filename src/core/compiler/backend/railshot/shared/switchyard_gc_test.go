// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "testing"

func TestFullFootprintNullGuard(t *testing.T) {
	if !FullFootprintNullGuardOK(65520, 16) {
		t.Fatalf("v128 at offset 65520 (end=65536) should fit within 64 KiB guard")
	}
	if FullFootprintNullGuardOK(65528, 16) {
		t.Fatalf("v128 at offset 65528 (end=65544) straddles 64 KiB guard and MUST NOT elide null check")
	}
	if FullFootprintNullGuardOK(65532, 8) {
		t.Fatalf("i64 at offset 65532 (end=65540) straddles 64 KiB guard and MUST NOT elide null check")
	}
	if !FullFootprintNullGuardOK(65532, 4) {
		t.Fatalf("i32 at offset 65532 (end=65536) fits within 64 KiB guard")
	}
}

func TestFreshNurseryAndSATBCardSeparation(t *testing.T) {
	if !FreshNurseryEligible(8192) {
		t.Fatalf("8192B object should be nursery-eligible")
	}
	if FreshNurseryEligible(8193) {
		t.Fatalf(">8 KiB LOS object MUST NOT be stamped FactFreshNursery")
	}

	// Fresh nursery initializing store elides both card and SATB.
	pInit := PlanGCWriteBarrier(true, true, true, false)
	if pInit.EmitCardMark || pInit.EmitSATB {
		t.Fatalf("fresh nursery init store should elide both barriers, got %+v", pInit)
	}

	// Overwriting store with same-epoch card coalescing MUST still emit SATB when active!
	pOverwrite := PlanGCWriteBarrier(false, false, true, true)
	if pOverwrite.EmitCardMark {
		t.Fatalf("same-epoch card mark should be coalesced")
	}
	if !pOverwrite.EmitSATB {
		t.Fatalf("SATB pre-write barrier MUST be preserved even when card mark is coalesced")
	}
}

func TestBasePlusDeltaDerivedPtrRelocation(t *testing.T) {
	const cageBase uintptr = 0x0000_1000_0000_0000
	const oldRef uint32 = 0x100
	const newRef uint32 = 0x480
	const headerOff int64 = 16 // array payload interior offset

	oldPtr := cageBase + uintptr(oldRef<<2) + uintptr(headerOff)
	delta := ComputeDerivedDelta(cageBase, oldRef, oldPtr)
	if delta != headerOff {
		t.Fatalf("delta = %d, want %d", delta, headerOff)
	}
	newPtr := RederiveDerivedPtr(cageBase, newRef, delta)
	wantNew := cageBase + uintptr(newRef<<2) + uintptr(headerOff)
	if newPtr != wantNew {
		t.Fatalf("rederived ptr = 0x%x, want 0x%x", newPtr, wantNew)
	}
}
