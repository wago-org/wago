// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
)

func TestSLPVectorizeF32x4AddAndSoundAliasing(t *testing.T) {
	// Build a straight-line vec4 add: dst[0..3] = a[0..3] + b[0..3] (f32)
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetARM64
	f.NParams = 3
	f.ResultType = MtNone
	f.OpFlags = FlagMem
	// v0=dst, v1=a, v2=b
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, HomeSlot: NoSlot},
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 1, HomeSlot: NoSlot},
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 2, HomeSlot: NoSlot},
	}
	blkNodes := []uint16{0, 1, 2}
	var addIDs [4]uint16
	for lane := uint32(0); lane < 4; lane++ {
		off := lane * 4
		la := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpLoad, Typ: MtF32, Block: 0, Arg0: 1, Arg1: NoVal, Arg2: NoVal, Sub: MemF32, Imm32: off, HomeSlot: NoSlot})
		lb := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpLoad, Typ: MtF32, Block: 0, Arg0: 2, Arg1: NoVal, Arg2: NoVal, Sub: MemF32, Imm32: off, HomeSlot: NoSlot})
		ad := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpF32Add, Typ: MtF32, Block: 0, Arg0: la, Arg1: lb, Arg2: NoVal, HomeSlot: NoSlot})
		addIDs[lane] = ad
		blkNodes = append(blkNodes, la, lb, ad)
	}
	for lane := uint32(0); lane < 4; lane++ {
		st := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpStore, Typ: MtNone, Block: 0, Arg0: 0, Arg1: addIDs[lane], Arg2: NoVal, Sub: MemF32, Imm32: lane * 4, HomeSlot: NoSlot})
		blkNodes = append(blkNodes, st)
	}
	f.Blocks = []Block{{ID: 0, Nodes: blkNodes, Term: TermReturn, TermCond: NoVal, Succ0: NoBlock, Succ1: NoBlock}}
	f.ComputeRPO()

	if !(&zRareFunc{f}).runSLPVectorize(true) {
		t.Fatalf("expected SLP to vectorize straight-line f32x4 add")
	}
	f.runDCE()
	if err := f.Verify(); err != nil {
		t.Fatalf("post-SLP Verify failed: %v\n%s", err, f.String())
	}
	if !f.HasV128 {
		t.Fatalf("expected f.HasV128=true")
	}
	vLoads, vBin, vStores := 0, 0, 0
	for _, nid := range f.Blocks[0].Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		if nd.Op == OpLoad && nd.Sub == MemV128 {
			vLoads++
		} else if nd.Op == OpV128Binary && nd.Imm32 == 228 {
			vBin++
		} else if nd.Op == OpStore && nd.Sub == MemV128 {
			vStores++
		}
	}
	if vLoads != 2 || vBin != 1 || vStores != 1 {
		t.Fatalf("unexpected SLP output: vLoads=%d vBin=%d vStores=%d\n%s", vLoads, vBin, vStores, f.String())
	}
}

func TestSLPAliasSoundnessRejectsCrossStoreUnknownBase(t *testing.T) {
	// Interleaved load0; store0(dst); load1(src); store1(dst) where dst != src:
	// store0 could legally alias load1 in Wasm! SLP MUST decline.
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetARM64
	f.NParams = 2
	f.ResultType = MtNone
	f.OpFlags = FlagMem
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, HomeSlot: NoSlot}, // dst
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 1, HomeSlot: NoSlot}, // src
		{Op: OpLoad, Typ: MtF64, Block: 0, Arg0: 1, Arg1: NoVal, Arg2: NoVal, Sub: MemF64, Imm32: 0, HomeSlot: NoSlot},
		{Op: OpStore, Typ: MtNone, Block: 0, Arg0: 0, Arg1: 2, Arg2: NoVal, Sub: MemF64, Imm32: 0, HomeSlot: NoSlot},
		{Op: OpLoad, Typ: MtF64, Block: 0, Arg0: 1, Arg1: NoVal, Arg2: NoVal, Sub: MemF64, Imm32: 8, HomeSlot: NoSlot},
		{Op: OpStore, Typ: MtNone, Block: 0, Arg0: 0, Arg1: 4, Arg2: NoVal, Sub: MemF64, Imm32: 8, HomeSlot: NoSlot},
	}
	f.Blocks = []Block{{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4, 5}, Term: TermReturn, TermCond: NoVal, Succ0: NoBlock, Succ1: NoBlock}}
	f.ComputeRPO()

	if (&zRareFunc{f}).runSLPVectorize(true) {
		t.Fatalf("SOUNDNESS BUG: SLP vectorized interleaved load-after-store with distinct unknown bases!")
	}
}

func TestIPAReturnFactExtractionAndPropagation(t *testing.T) {
	// Callee f0 always returns i32.const 7.
	callee := AcquireFunc()
	defer ReleaseFunc(callee)
	callee.Target = &TargetARM64
	callee.ResultType = MtI32
	callee.Nodes = []Node{
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 7, HomeSlot: NoSlot},
	}
	callee.Blocks = []Block{{ID: 0, Nodes: []uint16{0}, Term: TermReturn, TermCond: 0, Succ0: NoBlock, Succ1: NoBlock}}
	callee.ComputeRPO()

	rf := callee.ExtractReturnFact()
	if rf.Flags&analysis.ReturnFactConstI32 == 0 || rf.ConstVal != 7 || rf.Flags&analysis.ReturnFactNonNegI32 == 0 {
		t.Fatalf("unexpected callee ReturnFact: %+v", rf)
	}

	// Caller calls f0 and adds 1 to its return value; call stays alive, add sees const 7.
	caller := AcquireFunc()
	defer ReleaseFunc(caller)
	caller.Target = &TargetARM64
	caller.ResultType = MtI32
	caller.HasAnyCall = true
	caller.Nodes = []Node{
		{Op: OpCall, Typ: MtI32, Block: 0, Arg0: 0, Arg1: 0, Arg2: NoVal, Imm32: 0, HomeSlot: NoSlot},
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 1, HomeSlot: NoSlot},
		{Op: OpI32Add, Typ: MtI32, Block: 0, Arg0: 0, Arg1: 1, Arg2: NoVal, HomeSlot: NoSlot},
	}
	caller.Blocks = []Block{{ID: 0, Nodes: []uint16{0, 1, 2}, Term: TermReturn, TermCond: 2, Succ0: NoBlock, Succ1: NoBlock}}
	caller.ComputeRPO()

	if !caller.ApplyCalleeReturnFacts([]analysis.ReturnFact{rf}) {
		t.Fatalf("expected ApplyCalleeReturnFacts to rewrite call consumer")
	}
	if err := caller.Verify(); err != nil {
		t.Fatalf("post-IPA Verify failed: %v\n%s", err, caller.String())
	}
	if caller.Nodes[0].Dead {
		t.Fatalf("SOUNDNESS BUG: OpCall must remain live for side effects!")
	}
	if caller.Nodes[2].Arg0 == 0 || caller.Nodes[caller.Nodes[2].Arg0].Op != OpConstI32 || caller.Nodes[caller.Nodes[2].Arg0].Imm64 != 7 {
		t.Fatalf("expected add arg0 rewritten to const 7, got:\n%s", caller.String())
	}
}
