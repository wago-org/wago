// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"strings"
	"testing"
)

func TestSlabGeometricGrowthAndRewind(t *testing.T) {
	main, tmp := AcquireSlabPair()
	defer ReleaseSlabPair(main, tmp)

	// Allocate small aligned slice and verify zero-initialization.
	a := SlabMake[uint64](main, 128)
	for i, v := range a {
		if v != 0 {
			t.Fatalf("SlabMake non-zero at %d: %d", i, v)
		}
		a[i] = uint64(i*7 + 3)
	}

	// Force geometric growth past initial 32 KiB slab and confirm earlier slice
	// remains intact (no dangling memory / overwrite).
	big := SlabMake[uint64](main, 16384) // 128 KiB
	big[0] = 0xDEADBEEF
	big[len(big)-1] = 0xCAFEBABE
	for i, v := range a {
		if want := uint64(i*7 + 3); v != want {
			t.Fatalf("earlier slice corrupted after geometric growth at %d: got %d want %d", i, v, want)
		}
	}

	// Verify LIFO Mark/Rewind reuses backing memory without growth.
	m := tmp.Mark()
	usedStart := tmp.Used()
	s1 := SlabMake[uint32](tmp, 256)
	s1[0] = 42
	if tmp.Used() <= usedStart {
		t.Fatalf("expected tmp.Used() > %d, got %d", usedStart, tmp.Used())
	}
	tmp.Rewind(m)
	if tmp.Used() != usedStart {
		t.Fatalf("expected Rewind to restore offset %d, got %d", usedStart, tmp.Used())
	}
	s2 := SlabMake[uint32](tmp, 256)
	if s2[0] != 0 {
		t.Fatalf("expected SlabMake after Rewind to zero memory, got %d", s2[0])
	}
}

func TestVerifyValidAndInvalidSSA(t *testing.T) {
	// Valid diamond with Phi.
	validFunc := func() *Func {
		f := AcquireFunc()
		f.NParams = 2
		f.ResultType = MtI32
		f.Nodes = []Node{
			{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, PhysReg: 0, HomeSlot: NoSlot},
			{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 1, PhysReg: 1, HomeSlot: NoSlot},
			{Op: OpI32Add, Typ: MtI32, Block: 1, Arg0: 0, Arg1: 1, PhysReg: 2, HomeSlot: NoSlot},
			{Op: OpI32Sub, Typ: MtI32, Block: 2, Arg0: 0, Arg1: 1, PhysReg: 2, HomeSlot: NoSlot},
			{Op: OpPhi, Typ: MtI32, Block: 3, Arg0: 0, PhysReg: 2, HomeSlot: NoSlot},
		}
		f.Phis = []PhiDesc{{ValID: 4, Block: 3, Typ: MtI32, InStart: 0, InCount: 2, InCap: 2}}
		f.PhiInputs = []PhiInput{{Pred: 1, Val: 2}, {Pred: 2, Val: 3}}
		f.Blocks = []Block{
			{ID: 0, Nodes: []uint16{0, 1}, Term: TermBranch, TermCond: 0, Succ0: 1, Succ1: 2},
			{ID: 1, Preds: []uint16{0}, Nodes: []uint16{2}, Term: TermJump, TermCond: NoVal, Succ0: 3, Succ1: NoBlock},
			{ID: 2, Preds: []uint16{0}, Nodes: []uint16{3}, Term: TermJump, TermCond: NoVal, Succ0: 3, Succ1: NoBlock},
			{ID: 3, Preds: []uint16{1, 2}, Phis: []uint16{4}, Term: TermReturn, TermCond: 4, Succ0: NoBlock, Succ1: NoBlock},
		}
		f.RPO = []uint16{0, 1, 2, 3}
		f.RegAllocated = true
		return f
	}

	f := validFunc()
	if err := f.Verify(); err != nil {
		t.Fatalf("valid IR failed Verify: %v", err)
	}
	dump := f.String()
	if !strings.Contains(dump, "v4:i32 = phi(b1:v2, b2:v3)") || !strings.Contains(dump, "ret v4") {
		t.Fatalf("unexpected IR dump:\n%s", dump)
	}
	ReleaseFunc(f)

	// 1. Catch dominance violation (b2 uses v2 defined in sibling b1).
	f = validFunc()
	f.Nodes[3].Arg0 = 2
	if err := f.Verify(); err == nil || !strings.Contains(err.Error(), "non-dominating") {
		t.Fatalf("expected dominance error, got %v", err)
	}
	ReleaseFunc(f)

	// 2. Catch dead operand reference.
	f = validFunc()
	f.Nodes[1].Dead = true
	if err := f.Verify(); err == nil || !strings.Contains(err.Error(), "dead node") {
		t.Fatalf("expected dead node error, got %v", err)
	}
	ReleaseFunc(f)

	// 3. Catch missing phi predecessor input.
	f = validFunc()
	f.Phis[0].InCount = 1
	if err := f.Verify(); err == nil || !strings.Contains(err.Error(), "missing input") {
		t.Fatalf("expected missing phi input error, got %v", err)
	}
	ReleaseFunc(f)

	// 4. Catch unallocated value after regalloc.
	f = validFunc()
	f.Nodes[4].PhysReg = RegNone
	if err := f.Verify(); err == nil || !strings.Contains(err.Error(), "no PhysReg") {
		t.Fatalf("expected unallocated regalloc error, got %v", err)
	}
	ReleaseFunc(f)
}

func TestTargetDescriptors(t *testing.T) {
	for _, tgt := range []*Target{&TargetAMD64, &TargetARM64, &TargetRISCV64} {
		if len(tgt.Regs.GPCallerOrder) == 0 || len(tgt.Regs.FPCallerOrder) == 0 {
			t.Fatalf("%s missing register orders", tgt.Arch)
		}
		if tgt.Regs.StackAlign != 16 {
			t.Fatalf("%s expected 16-byte stack align, got %d", tgt.Arch, tgt.Regs.StackAlign)
		}
	}
}
