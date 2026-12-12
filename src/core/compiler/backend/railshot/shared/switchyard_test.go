// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"testing"
	"unsafe"
)

func TestSwitchyardStructSizes(t *testing.T) {
	if got := unsafe.Sizeof(RegSnapshot{}); got != 144 {
		t.Fatalf("RegSnapshot size = %d, want 144", got)
	}
	if got := unsafe.Sizeof(EdgeEdit{}); got != 12 {
		t.Fatalf("EdgeEdit size = %d, want 12", got)
	}
}

func TestMachineEnvARM64AndAMD64(t *testing.T) {
	armGuard := ARM64MachineEnv(true, false, false, 0)
	if armGuard.CalleeSavedGP&(1<<27) == 0 {
		t.Fatalf("ARM64 guard mode should include X27 in CalleeSavedGP")
	}
	if armGuard.CalleeSavedForWidth(true, 16) != 0 {
		t.Fatalf("ARM64 AAPCS64 v128 must not use callee-saved D8..D14")
	}
	if armGuard.CalleeSavedForWidth(true, 8) == 0 {
		t.Fatalf("ARM64 scalar f64 should use callee-saved D8..D14")
	}

	armEHGC := ARM64MachineEnv(false, true, true, 0)
	if armEHGC.CalleeSavedGP&((1<<19)|(1<<20)|(1<<22)|(1<<24)|(1<<27)) != 0 {
		t.Fatalf("ARM64 EH+GC explicit bounds must reserve X19,X20,X22,X24,X27; got 0x%x", armEHGC.CalleeSavedGP)
	}
	if armEHGC.CalleeSavedGP&((1<<21)|(1<<23)|(1<<25)) != ((1 << 21) | (1 << 23) | (1 << 25)) {
		t.Fatalf("ARM64 EH+GC explicit bounds should retain X21,X23,X25; got 0x%x", armEHGC.CalleeSavedGP)
	}

	x64Guard := AMD64MachineEnv(true, false, false, 0)
	if x64Guard.CalleeSavedGP&(1<<15) == 0 {
		t.Fatalf("AMD64 guard mode should include R15 in CalleeSavedGP")
	}
	x64EHGC := AMD64MachineEnv(true, true, true, 0)
	if x64EHGC.CalleeSavedGP&((1<<5)|(1<<12)|(1<<13)|(1<<14)) != 0 {
		t.Fatalf("AMD64 EH+GC must reserve RBP,R12,R13,R14; got 0x%x", x64EHGC.CalleeSavedGP)
	}
}

func TestRegOwnerSparseRecoveryAndSafepointInvalidation(t *testing.T) {
	var o RegOwner
	o.Assign(PhysReg(19), 7, false)
	if _, spill := o.Evict(PhysReg(19)); !spill {
		t.Fatalf("fresh dirty assignment must require spill on eviction")
	}

	o.Assign(PhysReg(19), 7, false)
	o.MarkHomePublished(PhysReg(19))
	if _, spill := o.Evict(PhysReg(19)); spill {
		t.Fatalf("published clean register must elide spill on eviction")
	}

	// Relocating safepoint invalidation must dirty resident WasmRef homes.
	o.Assign(PhysReg(21), 9, true)
	o.InvalidateSafepointHomes(PhysReg(21).Bit())
	if _, spill := o.Evict(PhysReg(21)); !spill {
		t.Fatalf("relocating safepoint must invalidate homeValid and force spill on eviction")
	}

	// Join merge: homeValid intersects, dirty unions.
	var a, b RegOwner
	a.Assign(PhysReg(19), 5, true)  // clean
	b.Assign(PhysReg(19), 5, false) // dirty
	joined := MergeJoinSnapshots(a.Snapshot16(), b.Snapshot16())
	if joined.Owners[19] != 5 {
		t.Fatalf("joined owner mismatch: got %d", joined.Owners[19])
	}
	if joined.HomeValidMask&(1<<19) != 0 {
		t.Fatalf("joined homeValid must intersect to 0 when one predecessor is dirty")
	}
	if joined.DirtyMask&(1<<19) == 0 {
		t.Fatalf("joined dirty must union to 1 when one predecessor is dirty")
	}
}

func TestPackHomeHullsAndRailVerify(t *testing.T) {
	hulls := []HomeHull{
		{HomeID: 1, StartInst: 0, EndInst: 10, Width: 8},
		{HomeID: 2, StartInst: 5, EndInst: 15, Width: 8},
		{HomeID: 3, StartInst: 11, EndInst: 20, Width: 8},                 // can reuse HomeID 1's slot!
		{HomeID: 4, StartInst: 11, EndInst: 20, Width: 8, IsGCRoot: true}, // must NOT reuse non-GC slot
		{HomeID: 5, StartInst: 0, EndInst: 25, Width: 16},
	}
	slots, total := PackHomeHulls(hulls)
	if err := VerifyPackedHomeHulls(hulls, slots); err != nil {
		t.Fatalf("VerifyPackedHomeHulls failed: %v", err)
	}
	if slots[2].Offset != slots[0].Offset {
		t.Fatalf("disjoint non-GC hull 3 should reuse hull 1's slot (%d != %d)", slots[2].Offset, slots[0].Offset)
	}
	if slots[3].Offset == slots[0].Offset {
		t.Fatalf("GC-root hull 4 must not alias non-GC hull 1's slot")
	}
	if total%16 != 0 {
		t.Fatalf("total packed frame bytes %d not 16-byte aligned", total)
	}
}

func TestRecipeEncoderAuditAndOperandTimings(t *testing.T) {
	r := RecipeHeader{
		ID:         42,
		Flags:      RecipeClobberFlags,
		NumInputs:  2,
		NumOutputs: 1,
		Inputs: [3]OperandConstraint{
			{FixedReg: PhysRegNone, TiedTo: -1, Timing: TimingNormalUse, Width: 8},
			{FixedReg: PhysRegNone, TiedTo: -1, Timing: TimingLateUse, Width: 8},
		},
		Outputs: [2]OperandConstraint{
			{FixedReg: PhysRegNone, TiedTo: 0, Timing: TimingNormalDef, Width: 8},
		},
	}
	if err := VerifyOperandTimings(&r, []PhysReg{9, 10}, []PhysReg{9}); err != nil {
		t.Fatalf("valid tied assignment rejected: %v", err)
	}
	if err := VerifyOperandTimings(&r, []PhysReg{9, 9}, []PhysReg{9}); err == nil {
		t.Fatalf("aliasing LateUse input with output should fail verification")
	}
	if err := VerifyEncoderWriteAudit(&r, []PhysReg{9}, 1<<9, 0, true); err != nil {
		t.Fatalf("valid write audit failed: %v", err)
	}
	if err := VerifyEncoderWriteAudit(&r, []PhysReg{9}, (1<<9)|(1<<11), 0, true); err == nil {
		t.Fatalf("undeclared GP write should fail encoder audit")
	}
}
