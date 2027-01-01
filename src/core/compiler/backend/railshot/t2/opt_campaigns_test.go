// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import "testing"

func TestSLPWideningLoadsI16x4AndI8x4(t *testing.T) {
	// Test 4x MemI16U load + i32 add -> MemV128Load16x4U + i32x4.add + MemV128 store.
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetARM64
	f.NParams = 3
	f.ResultType = MtNone
	f.OpFlags = FlagMem
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, HomeSlot: NoSlot}, // dst
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 1, HomeSlot: NoSlot}, // a (u16*)
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 2, HomeSlot: NoSlot}, // b (u8*)
	}
	blkNodes := []uint16{0, 1, 2}
	var addIDs [4]uint16
	for lane := uint32(0); lane < 4; lane++ {
		la := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpLoad, Typ: MtI32, Block: 0, Arg0: 1, Arg1: NoVal, Arg2: NoVal, Sub: MemI16U, Imm32: lane * 2, HomeSlot: NoSlot})
		lb := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpLoad, Typ: MtI32, Block: 0, Arg0: 2, Arg1: NoVal, Arg2: NoVal, Sub: MemI8U, Imm32: lane, HomeSlot: NoSlot})
		ad := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpI32Add, Typ: MtI32, Block: 0, Arg0: la, Arg1: lb, Arg2: NoVal, HomeSlot: NoSlot})
		addIDs[lane] = ad
		blkNodes = append(blkNodes, la, lb, ad)
	}
	for lane := uint32(0); lane < 4; lane++ {
		st := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpStore, Typ: MtNone, Block: 0, Arg0: 0, Arg1: addIDs[lane], Arg2: NoVal, Sub: MemI32, Imm32: lane * 4, HomeSlot: NoSlot})
		blkNodes = append(blkNodes, st)
	}
	f.Blocks = []Block{{ID: 0, Nodes: blkNodes, Term: TermReturn, TermCond: NoVal, Succ0: NoBlock, Succ1: NoBlock}}
	f.ComputeRPO()

	if !(&zRareFunc{f}).runSLPVectorize(true) {
		t.Fatalf("expected SLP to vectorize widening i16u + i8u -> i32x4")
	}
	f.runDCE()
	if err := f.Verify(); err != nil {
		t.Fatalf("post-SLP Verify failed: %v\n%s", err, f.String())
	}
	saw16x4U, saw32Zero, sawExt8U, sawExt16U, sawStore := false, false, false, false, false
	for _, nid := range f.Blocks[0].Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		if nd.Op == OpLoad && nd.Sub == MemV128Load16x4U {
			saw16x4U = true
		} else if nd.Op == OpLoad && nd.Sub == MemV128Load32Zero {
			saw32Zero = true
		} else if nd.Op == OpV128Unary && nd.Imm32 == 137 {
			sawExt8U = true
		} else if nd.Op == OpV128Unary && nd.Imm32 == 169 {
			sawExt16U = true
		} else if nd.Op == OpStore && nd.Sub == MemV128 {
			sawStore = true
		}
	}
	if !saw16x4U || !saw32Zero || !sawExt8U || !sawExt16U || !sawStore {
		t.Fatalf("missing expected widening SLP ops: 16x4U=%v 32Zero=%v ext8U=%v ext16U=%v store=%v\n%s",
			saw16x4U, saw32Zero, sawExt8U, sawExt16U, sawStore, f.String())
	}
}

func TestForwardDominatedLoadsV128AndSignedNarrow(t *testing.T) {
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.NParams = 3
	f.ResultType = MtI32
	f.OpFlags = FlagMem
	// p0=addr, p1=v128Val, p2=i32Val
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, HomeSlot: NoSlot},
		{Op: OpParam, Typ: MtV128, Block: 0, Imm32: 1, HomeSlot: NoSlot},
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 2, HomeSlot: NoSlot},
		// Store v128 at [p0+0], then reload v128 at [p0+0]
		{Op: OpStore, Typ: MtNone, Block: 0, Arg0: 0, Arg1: 1, Arg2: NoVal, Sub: MemV128, Imm32: 0, HomeSlot: NoSlot},
		{Op: OpLoad, Typ: MtV128, Block: 0, Arg0: 0, Arg1: NoVal, Arg2: NoVal, Sub: MemV128, Imm32: 0, HomeSlot: NoSlot},
		// Store i8 at [p0+16], then reload i8s at [p0+16]
		{Op: OpStore, Typ: MtNone, Block: 0, Arg0: 0, Arg1: 2, Arg2: NoVal, Sub: MemI8U, Imm32: 16, HomeSlot: NoSlot},
		{Op: OpLoad, Typ: MtI32, Block: 0, Arg0: 0, Arg1: NoVal, Arg2: NoVal, Sub: MemI8S, Imm32: 16, HomeSlot: NoSlot},
	}
	f.Blocks = []Block{{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4, 5, 6}, Term: TermReturn, TermCond: 6, Succ0: NoBlock, Succ1: NoBlock}}
	f.ComputeRPO()

	f.forwardDominatedLoads()
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v\n%s", err, f.String())
	}
	if f.Nodes[4].Op != OpCopy || f.Nodes[4].Arg0 != 1 {
		t.Fatalf("expected MemV128 load to forward to OpCopy(1), got %v", f.Nodes[4])
	}
	if f.Nodes[6].Op != OpI32Extend8S || f.Nodes[6].Arg0 != 2 {
		t.Fatalf("expected MemI8S load after MemI8U store to become OpI32Extend8S(2), got %v", f.Nodes[6])
	}
}

func TestCombineAdjacentByteLoadsBE4B(t *testing.T) {
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.NParams = 1
	f.ResultType = MtI32
	f.OpFlags = FlagMem | FlagShift
	// (ld[p+0]<<24) | (ld[p+1]<<16) | (ld[p+2]<<8) | ld[p+3]
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, HomeSlot: NoSlot},                                                         // 0: p
		{Op: OpLoad, Typ: MtI32, Block: 0, Arg0: 0, Arg1: NoVal, Arg2: NoVal, Sub: MemI8U, Imm32: 0, HomeSlot: NoSlot},          // 1: b0
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 24, Remat: true, HomeSlot: NoSlot}, // 2
		{Op: OpI32Shl, Typ: MtI32, Block: 0, Arg0: 1, Arg1: 2, Arg2: NoVal, HomeSlot: NoSlot},                                   // 3: b0<<24
		{Op: OpLoad, Typ: MtI32, Block: 0, Arg0: 0, Arg1: NoVal, Arg2: NoVal, Sub: MemI8U, Imm32: 1, HomeSlot: NoSlot},          // 4: b1
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 16, Remat: true, HomeSlot: NoSlot}, // 5
		{Op: OpI32Shl, Typ: MtI32, Block: 0, Arg0: 4, Arg1: 5, Arg2: NoVal, HomeSlot: NoSlot},                                   // 6: b1<<16
		{Op: OpI32Or, Typ: MtI32, Block: 0, Arg0: 3, Arg1: 6, Arg2: NoVal, HomeSlot: NoSlot},                                    // 7
		{Op: OpLoad, Typ: MtI32, Block: 0, Arg0: 0, Arg1: NoVal, Arg2: NoVal, Sub: MemI8U, Imm32: 2, HomeSlot: NoSlot},          // 8: b2
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 8, Remat: true, HomeSlot: NoSlot},  // 9
		{Op: OpI32Shl, Typ: MtI32, Block: 0, Arg0: 8, Arg1: 9, Arg2: NoVal, HomeSlot: NoSlot},                                   // 10: b2<<8
		{Op: OpI32Or, Typ: MtI32, Block: 0, Arg0: 7, Arg1: 10, Arg2: NoVal, HomeSlot: NoSlot},                                   // 11
		{Op: OpLoad, Typ: MtI32, Block: 0, Arg0: 0, Arg1: NoVal, Arg2: NoVal, Sub: MemI8U, Imm32: 3, HomeSlot: NoSlot},          // 12: b3
		{Op: OpI32Or, Typ: MtI32, Block: 0, Arg0: 11, Arg1: 12, Arg2: NoVal, HomeSlot: NoSlot},                                  // 13
	}
	f.Blocks = []Block{{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13}, Term: TermReturn, TermCond: 13, Succ0: NoBlock, Succ1: NoBlock}}
	f.ComputeRPO()

	(&zRareFunc{f}).combineAdjacentByteLoads()
	f.runDCE()
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v\n%s", err, f.String())
	}
	sawLoad32, sawBswap32 := false, false
	for _, nid := range f.Blocks[0].Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		if nd.Op == OpLoad && nd.Sub == MemI32 && nd.Imm32 == 0 {
			sawLoad32 = true
		} else if nd.Op == OpI32Bswap {
			sawBswap32 = true
		}
	}
	if !sawLoad32 || !sawBswap32 {
		t.Fatalf("expected MemI32 load + OpI32Bswap, sawLoad32=%v sawBswap32=%v\n%s", sawLoad32, sawBswap32, f.String())
	}
}

func TestFoldExactDivisibility(t *testing.T) {
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.NParams = 1
	f.ResultType = MtI32
	f.OpFlags = FlagDivRem
	// (x %u 3) == 0 -> (x * 0xAAAAAAAB) <=u 0x55555555
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, HomeSlot: NoSlot},
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 3, Remat: true, HomeSlot: NoSlot},
		{Op: OpI32RemU, Typ: MtI32, Block: 0, Arg0: 0, Arg1: 1, Arg2: NoVal, HomeSlot: NoSlot},
		{Op: OpI32Eqz, Typ: MtI32, Block: 0, Arg0: 2, Arg1: NoVal, Arg2: NoVal, HomeSlot: NoSlot},
	}
	f.Blocks = []Block{{ID: 0, Nodes: []uint16{0, 1, 2, 3}, Term: TermReturn, TermCond: 3, Succ0: NoBlock, Succ1: NoBlock}}
	f.ComputeRPO()

	if !(&zRareFunc{f}).foldExactDivisibility() {
		t.Fatalf("expected foldExactDivisibility to fold (x %%u 3) == 0")
	}
	f.runDCE()
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v\n%s", err, f.String())
	}
	sawMul, sawLeU := false, false
	for _, nid := range f.Blocks[0].Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		if nd.Op == OpI32RemU {
			t.Fatalf("OpI32RemU should have been eliminated:\n%s", f.String())
		}
		if nd.Op == OpI32Mul {
			sawMul = true
		} else if nd.Op == OpI32LeU {
			sawLeU = true
		}
	}
	if !sawMul || !sawLeU {
		t.Fatalf("expected OpI32Mul + OpI32LeU, got:\n%s", f.String())
	}
}

func TestCombineAdjacentByteStoresBE4B(t *testing.T) {
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.NParams = 2
	f.ResultType = MtNone
	f.OpFlags = FlagMem | FlagStore | FlagShift
	// store8[p+0]=x>>24; store8[p+1]=x>>16; store8[p+2]=x>>8; store8[p+3]=x
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, HomeSlot: NoSlot},                                                         // 0: p
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 1, HomeSlot: NoSlot},                                                         // 1: x
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 24, Remat: true, HomeSlot: NoSlot}, // 2
		{Op: OpI32ShrU, Typ: MtI32, Block: 0, Arg0: 1, Arg1: 2, Arg2: NoVal, HomeSlot: NoSlot},                                  // 3
		{Op: OpStore, Typ: MtNone, Block: 0, Arg0: 0, Arg1: 3, Arg2: NoVal, Sub: MemI8U, Imm32: 0, HomeSlot: NoSlot},            // 4
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 16, Remat: true, HomeSlot: NoSlot}, // 5
		{Op: OpI32ShrU, Typ: MtI32, Block: 0, Arg0: 1, Arg1: 5, Arg2: NoVal, HomeSlot: NoSlot},                                  // 6
		{Op: OpStore, Typ: MtNone, Block: 0, Arg0: 0, Arg1: 6, Arg2: NoVal, Sub: MemI8U, Imm32: 1, HomeSlot: NoSlot},            // 7
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 8, Remat: true, HomeSlot: NoSlot},  // 8
		{Op: OpI32ShrU, Typ: MtI32, Block: 0, Arg0: 1, Arg1: 8, Arg2: NoVal, HomeSlot: NoSlot},                                  // 9
		{Op: OpStore, Typ: MtNone, Block: 0, Arg0: 0, Arg1: 9, Arg2: NoVal, Sub: MemI8U, Imm32: 2, HomeSlot: NoSlot},            // 10
		{Op: OpStore, Typ: MtNone, Block: 0, Arg0: 0, Arg1: 1, Arg2: NoVal, Sub: MemI8U, Imm32: 3, HomeSlot: NoSlot},            // 11
	}
	f.Blocks = []Block{{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}, Term: TermReturn, TermCond: NoVal, Succ0: NoBlock, Succ1: NoBlock}}
	f.ComputeRPO()

	if !(&zRareFunc{f}).combineAdjacentByteStores() {
		t.Fatalf("expected combineAdjacentByteStores to fold 4B BE store")
	}
	f.runDCE()
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v\n%s", err, f.String())
	}
	sawStore32, sawBswap32 := false, false
	for _, nid := range f.Blocks[0].Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		if nd.Op == OpStore && nd.Sub == MemI32 && nd.Imm32 == 0 {
			sawStore32 = true
		} else if nd.Op == OpI32Bswap {
			sawBswap32 = true
		}
	}
	if !sawStore32 || !sawBswap32 {
		t.Fatalf("expected MemI32 store + OpI32Bswap, sawStore32=%v sawBswap32=%v\n%s", sawStore32, sawBswap32, f.String())
	}
}

func TestSLPBalancedTreeF32Dot4(t *testing.T) {
	// (a[0]*b[0] + a[1]*b[1]) + (a[2]*b[2] + a[3]*b[3]) -> v128.load*2 + f32x4.mul + shuffle+f32x4.add + extract + f32.add
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.NParams = 2
	f.ResultType = MtF32
	f.OpFlags = FlagMem
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, HomeSlot: NoSlot},
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 1, HomeSlot: NoSlot},
	}
	blkNodes := []uint16{0, 1}
	var prod [4]uint16
	for lane := uint32(0); lane < 4; lane++ {
		la := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpLoad, Typ: MtF32, Block: 0, Arg0: 0, Arg1: NoVal, Arg2: NoVal, Sub: MemF32, Imm32: lane * 4, HomeSlot: NoSlot})
		lb := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpLoad, Typ: MtF32, Block: 0, Arg0: 1, Arg1: NoVal, Arg2: NoVal, Sub: MemF32, Imm32: lane * 4, HomeSlot: NoSlot})
		mu := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpF32Mul, Typ: MtF32, Block: 0, Arg0: la, Arg1: lb, Arg2: NoVal, HomeSlot: NoSlot})
		prod[lane] = mu
		blkNodes = append(blkNodes, la, lb, mu)
	}
	add01 := uint16(len(f.Nodes))
	f.Nodes = append(f.Nodes, Node{Op: OpF32Add, Typ: MtF32, Block: 0, Arg0: prod[0], Arg1: prod[1], Arg2: NoVal, HomeSlot: NoSlot})
	add23 := uint16(len(f.Nodes))
	f.Nodes = append(f.Nodes, Node{Op: OpF32Add, Typ: MtF32, Block: 0, Arg0: prod[2], Arg1: prod[3], Arg2: NoVal, HomeSlot: NoSlot})
	root := uint16(len(f.Nodes))
	f.Nodes = append(f.Nodes, Node{Op: OpF32Add, Typ: MtF32, Block: 0, Arg0: add01, Arg1: add23, Arg2: NoVal, HomeSlot: NoSlot})
	blkNodes = append(blkNodes, add01, add23, root)
	f.Blocks = []Block{{ID: 0, Nodes: blkNodes, Term: TermReturn, TermCond: root, Succ0: NoBlock, Succ1: NoBlock}}
	f.ComputeRPO()

	if !(&zRareFunc{f}).runSLPVectorize(true) {
		t.Fatalf("expected SLP to vectorize balanced f32 dot4 tree")
	}
	f.runDCE()
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v\n%s", err, f.String())
	}
	sawVecMul, sawVecAdd := false, false
	for _, nid := range f.Blocks[0].Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		if nd.Op == OpV128Binary && nd.Imm32 == 230 {
			sawVecMul = true
		} else if nd.Op == OpV128Binary && nd.Imm32 == 228 {
			sawVecAdd = true
		}
	}
	if !sawVecMul || !sawVecAdd {
		t.Fatalf("expected f32x4.mul + f32x4.add, sawVecMul=%v sawVecAdd=%v\n%s", sawVecMul, sawVecAdd, f.String())
	}
}

func TestFoldAlgebraicCampaigns(t *testing.T) {
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.NParams = 2
	f.ResultType = MtI32
	// Build:
	// v2 = (p0 * 3) * 5       -> p0 * 15
	// v5 = eqz(v2 ^ p1)       -> eq(v2, p1)
	// v7 = (p0 & 0xFF) << 24  -> p0 << 24
	// v9 = (v7 >>u 24) & 0xFF -> v7 >>u 24
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, HomeSlot: NoSlot},                                                           // 0: p0
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 1, HomeSlot: NoSlot},                                                           // 1: p1
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 3, Remat: true, HomeSlot: NoSlot},    // 2
		{Op: OpI32Mul, Typ: MtI32, Block: 0, Arg0: 0, Arg1: 2, Arg2: NoVal, HomeSlot: NoSlot},                                     // 3: p0*3
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 5, Remat: true, HomeSlot: NoSlot},    // 4
		{Op: OpI32Mul, Typ: MtI32, Block: 0, Arg0: 3, Arg1: 4, Arg2: NoVal, HomeSlot: NoSlot},                                     // 5: (p0*3)*5
		{Op: OpI32Xor, Typ: MtI32, Block: 0, Arg0: 5, Arg1: 1, Arg2: NoVal, HomeSlot: NoSlot},                                     // 6
		{Op: OpI32Eqz, Typ: MtI32, Block: 0, Arg0: 6, Arg1: NoVal, Arg2: NoVal, HomeSlot: NoSlot},                                 // 7: eqz(v5^p1)
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 0xFF, Remat: true, HomeSlot: NoSlot}, // 8
		{Op: OpI32And, Typ: MtI32, Block: 0, Arg0: 0, Arg1: 8, Arg2: NoVal, HomeSlot: NoSlot},                                     // 9: p0&0xFF
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 24, Remat: true, HomeSlot: NoSlot},   // 10
		{Op: OpI32Shl, Typ: MtI32, Block: 0, Arg0: 9, Arg1: 10, Arg2: NoVal, HomeSlot: NoSlot},                                    // 11: (p0&0xFF)<<24
		{Op: OpI32ShrU, Typ: MtI32, Block: 0, Arg0: 11, Arg1: 10, Arg2: NoVal, HomeSlot: NoSlot},                                  // 12: v11>>u24
		{Op: OpI32And, Typ: MtI32, Block: 0, Arg0: 12, Arg1: 8, Arg2: NoVal, HomeSlot: NoSlot},                                    // 13: (v11>>u24)&0xFF
		{Op: OpI32Add, Typ: MtI32, Block: 0, Arg0: 7, Arg1: 13, Arg2: NoVal, HomeSlot: NoSlot},                                    // 14
	}
	f.Blocks = []Block{{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14}, Term: TermReturn, TermCond: 14, Succ0: NoBlock, Succ1: NoBlock}}
	f.ComputeRPO()

	f.runLocalCSE()
	f.runDCE()
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v\n%s", err, f.String())
	}
	if f.Nodes[5].Op != OpI32Mul || f.Nodes[5].Arg0 != 0 || f.Nodes[f.Nodes[5].Arg1].Imm64 != 15 {
		t.Fatalf("expected (p0*3)*5 -> p0*15, got %v\n%s", f.Nodes[5], f.String())
	}
	if f.Nodes[7].Op != OpI32Eq || f.Nodes[7].Arg0 != 5 || f.Nodes[7].Arg1 != 1 {
		t.Fatalf("expected eqz(v5^p1) -> eq(v5,p1), got %v\n%s", f.Nodes[7], f.String())
	}
	if f.Nodes[11].Arg0 != 0 {
		t.Fatalf("expected (p0&0xFF)<<24 -> p0<<24, got %v\n%s", f.Nodes[11], f.String())
	}
	if !f.Nodes[13].Dead {
		t.Fatalf("expected redundant (v11>>u24)&0xFF to be eliminated\n%s", f.String())
	}
}

func TestFoldSwitchChainBitmask(t *testing.T) {
	// Whitespace chain: c == 9 || c == 10 || c == 13 || c == 32 -> single-branch 64-bit bitmask.
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.NParams = 1
	f.ResultType = MtI32
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, HomeSlot: NoSlot},                                                         // 0: c
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 9, Remat: true, HomeSlot: NoSlot},  // 1
		{Op: OpI32Eq, Typ: MtI32, Block: 0, Arg0: 0, Arg1: 1, Arg2: NoVal, HomeSlot: NoSlot},                                    // 2
		{Op: OpConstI32, Typ: MtI32, Block: 1, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 10, Remat: true, HomeSlot: NoSlot}, // 3
		{Op: OpI32Eq, Typ: MtI32, Block: 1, Arg0: 0, Arg1: 3, Arg2: NoVal, HomeSlot: NoSlot},                                    // 4
		{Op: OpConstI32, Typ: MtI32, Block: 2, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 13, Remat: true, HomeSlot: NoSlot}, // 5
		{Op: OpI32Eq, Typ: MtI32, Block: 2, Arg0: 0, Arg1: 5, Arg2: NoVal, HomeSlot: NoSlot},                                    // 6
		{Op: OpConstI32, Typ: MtI32, Block: 3, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 32, Remat: true, HomeSlot: NoSlot}, // 7
		{Op: OpI32Eq, Typ: MtI32, Block: 3, Arg0: 0, Arg1: 7, Arg2: NoVal, HomeSlot: NoSlot},                                    // 8
		{Op: OpConstI32, Typ: MtI32, Block: 4, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 1, Remat: true, HomeSlot: NoSlot},  // 9
		{Op: OpConstI32, Typ: MtI32, Block: 5, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 0, Remat: true, HomeSlot: NoSlot},  // 10
	}
	f.Blocks = []Block{
		{ID: 0, Nodes: []uint16{0, 1, 2}, Term: TermBranch, TermCond: 2, Succ0: 4, Succ1: 1},
		{ID: 1, Preds: []uint16{0}, Nodes: []uint16{3, 4}, Term: TermBranch, TermCond: 4, Succ0: 4, Succ1: 2},
		{ID: 2, Preds: []uint16{1}, Nodes: []uint16{5, 6}, Term: TermBranch, TermCond: 6, Succ0: 4, Succ1: 3},
		{ID: 3, Preds: []uint16{2}, Nodes: []uint16{7, 8}, Term: TermBranch, TermCond: 8, Succ0: 4, Succ1: 5},
		{ID: 4, Preds: []uint16{0, 1, 2, 3}, Nodes: []uint16{9}, Term: TermReturn, TermCond: 9, Succ0: NoBlock, Succ1: NoBlock},
		{ID: 5, Preds: []uint16{3}, Nodes: []uint16{10}, Term: TermReturn, TermCond: 10, Succ0: NoBlock, Succ1: NoBlock},
	}
	f.ComputeRPO()

	if !(&zColdFunc{f}).foldSwitchChainsToBrTable() {
		t.Fatalf("expected foldSwitchChainsToBrTable to fold 4-case whitespace chain to bitmask")
	}
	f.runDCE()
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v\n%s", err, f.String())
	}
	if f.Blocks[0].Term != TermBranch || f.Blocks[0].Succ0 != 4 || f.Blocks[0].Succ1 != 5 {
		t.Fatalf("expected single branch 0 -> {4, 5}, got term=%v succ0=%d succ1=%d\n%s",
			f.Blocks[0].Term, f.Blocks[0].Succ0, f.Blocks[0].Succ1, f.String())
	}
}

func TestRotateAndKnownBitsCampaigns(t *testing.T) {
	// (x << 7) | (x >>u 25) -> OpI32Rotl(x, 7), and i64.extend_i32_s(x & 0xFF) -> OpI64ExtendI32U
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.NParams = 1
	f.ResultType = MtI64
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, HomeSlot: NoSlot},                                                           // 0: x
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 7, Remat: true, HomeSlot: NoSlot},    // 1: 7
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 25, Remat: true, HomeSlot: NoSlot},   // 2: 25
		{Op: OpI32Shl, Typ: MtI32, Block: 0, Arg0: 0, Arg1: 1, Arg2: NoVal, HomeSlot: NoSlot},                                     // 3
		{Op: OpI32ShrU, Typ: MtI32, Block: 0, Arg0: 0, Arg1: 2, Arg2: NoVal, HomeSlot: NoSlot},                                    // 4
		{Op: OpI32Or, Typ: MtI32, Block: 0, Arg0: 3, Arg1: 4, Arg2: NoVal, HomeSlot: NoSlot},                                      // 5 -> rotl(0, 1)
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 0xFF, Remat: true, HomeSlot: NoSlot}, // 6
		{Op: OpI32And, Typ: MtI32, Block: 0, Arg0: 5, Arg1: 6, Arg2: NoVal, HomeSlot: NoSlot},                                     // 7
		{Op: OpI64ExtendI32S, Typ: MtI64, Block: 0, Arg0: 7, Arg1: NoVal, Arg2: NoVal, HomeSlot: NoSlot},                          // 8 -> OpI64ExtendI32U
	}
	f.Blocks = []Block{{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8}, Term: TermReturn, TermCond: 8, Succ0: NoBlock, Succ1: NoBlock}}
	f.ComputeRPO()
	f.runLocalCSE()
	(&zColdFunc{f}).peepholeKnownBits()
	f.runDCE()
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v\n%s", err, f.String())
	}
	if f.Nodes[5].Op != OpI32Rotl {
		t.Fatalf("expected node 5 to fold to OpI32Rotl, got %v", f.Nodes[5].Op)
	}
	if f.Nodes[8].Op != OpI64ExtendI32U {
		t.Fatalf("expected node 8 to fold to OpI64ExtendI32U, got %v", f.Nodes[8].Op)
	}
}

func TestGCConstIndexArrayFoldCampaign83(t *testing.T) {
	// array.new(4) -> decode -> payload=decode+8 -> array.bounds_check(2, len) + array.get(payload, 2)
	// Should fold bounds check dead, array.len -> 4, and array.get -> OpGCV6StructGet(decode, 16, FlagGCArrayAccess).
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.ResultType = MtI32
	f.Nodes = []Node{
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 4, Remat: true, HomeSlot: NoSlot},     // 0: len=4
		{Op: OpGCV6ArrayAlloc, Typ: MtI64, Block: 0, Arg0: 0, Arg1: NoVal, Arg2: NoVal, Imm64: 4, IsGCRef: true, HomeSlot: NoSlot}, // 1: arr
		{Op: OpGCV6Decode, Typ: MtI64, Block: 0, Arg0: 1, Arg1: NoVal, Arg2: NoVal, HomeSlot: NoSlot},                              // 2: decode
		{Op: OpGCV6ArrayLen, Typ: MtI32, Block: 0, Arg0: 2, Arg1: NoVal, Arg2: NoVal, HomeSlot: NoSlot},                            // 3: len -> 0
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 2, Remat: true, HomeSlot: NoSlot},     // 4: idx=2
		{Op: OpGCV6BoundsCheck, Typ: MtNone, Block: 0, Arg0: 4, Arg1: 3, Arg2: NoVal, HomeSlot: NoSlot},                            // 5: dead
		{Op: OpConstI64, Typ: MtI64, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 8, Remat: true, HomeSlot: NoSlot},     // 6: 8
		{Op: OpI64Add, Typ: MtI64, Block: 0, Arg0: 2, Arg1: 6, Arg2: NoVal, HomeSlot: NoSlot},                                      // 7: payload
		{Op: OpGCV6ArrayLoad, Typ: MtI32, Block: 0, Arg0: 7, Arg1: 4, Arg2: NoVal, Sub: MemI32, HomeSlot: NoSlot},                  // 8 -> StructGet(2, 16)
	}
	f.Blocks = []Block{{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8}, Term: TermReturn, TermCond: 8, Succ0: NoBlock, Succ1: NoBlock}}
	f.ComputeRPO()
	f.runLocalCSE()
	f.runDCE()
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v\n%s", err, f.String())
	}
	if !f.Nodes[5].Dead {
		t.Fatalf("expected constant OpGCV6BoundsCheck to be eliminated")
	}
	if f.Nodes[8].Op != OpGCV6StructGet || f.Nodes[8].Arg0 != 2 || f.Nodes[8].Imm32 != 16 || f.Nodes[8].Flags&FlagGCArrayAccess == 0 {
		t.Fatalf("expected node 8 to fold to OpGCV6StructGet(2, 16, FlagGCArrayAccess), got op=%v arg0=%d imm32=%d flags=%v",
			f.Nodes[8].Op, f.Nodes[8].Arg0, f.Nodes[8].Imm32, f.Nodes[8].Flags)
	}
}

func TestIfConvertGCStructGetDiamondCampaign87(t *testing.T) {
	// BST step: head loads cur.val, compares key < cur.val; then loads cur.left; else loads cur.right; merge phi.
	// Should if-convert into branchless OpSelect(cur.left, cur.right, cmp)!
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.NParams = 2
	f.ResultType = MtI64
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI64, Block: 0, Imm32: 0, IsGCRef: true, HomeSlot: NoSlot},                                                          // 0: cur ref
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 1, HomeSlot: NoSlot},                                                                         // 1: key
		{Op: OpGCV6Decode, Typ: MtI64, Block: 0, Arg0: 0, Arg1: NoVal, Arg2: NoVal, HomeSlot: NoSlot},                                           // 2: addr
		{Op: OpGCV6StructGet, Typ: MtI32, Block: 0, Arg0: 2, Arg1: NoVal, Arg2: NoVal, Sub: MemI32, Imm32: 4, HomeSlot: NoSlot},                 // 3: cur.val
		{Op: OpI32LtS, Typ: MtI32, Block: 0, Arg0: 1, Arg1: 3, Arg2: NoVal, HomeSlot: NoSlot},                                                   // 4: key < cur.val
		{Op: OpGCV6StructGet, Typ: MtI64, Block: 1, Arg0: 2, Arg1: NoVal, Arg2: NoVal, Sub: MemI64, Imm32: 8, IsGCRef: true, HomeSlot: NoSlot},  // 5: cur.left
		{Op: OpGCV6StructGet, Typ: MtI64, Block: 2, Arg0: 2, Arg1: NoVal, Arg2: NoVal, Sub: MemI64, Imm32: 16, IsGCRef: true, HomeSlot: NoSlot}, // 6: cur.right
		{Op: OpPhi, Typ: MtI64, Block: 3, Arg0: 0, Arg1: NoVal, Arg2: NoVal, IsGCRef: true, HomeSlot: NoSlot},                                   // 7: phi
	}
	f.Phis = []PhiDesc{{ValID: 7, Block: 3, Typ: MtI64, InStart: 0, InCount: 2}}
	f.PhiInputs = []PhiInput{{Pred: 1, Val: 5}, {Pred: 2, Val: 6}}
	f.Blocks = []Block{
		{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4}, Term: TermBranch, TermCond: 4, Succ0: 1, Succ1: 2},
		{ID: 1, Preds: []uint16{0}, Nodes: []uint16{5}, Term: TermJump, TermCond: NoVal, Succ0: 3, Succ1: NoBlock},
		{ID: 2, Preds: []uint16{0}, Nodes: []uint16{6}, Term: TermJump, TermCond: NoVal, Succ0: 3, Succ1: NoBlock},
		{ID: 3, Preds: []uint16{1, 2}, Phis: []uint16{7}, Term: TermReturn, TermCond: 7, Succ0: NoBlock, Succ1: NoBlock},
	}
	f.ComputeRPO()
	if !f.ifConvertDiamonds(true) {
		t.Fatalf("expected ifConvertDiamonds to convert GC struct.get BST diamond")
	}
	f.mergeSinglePredBlocks()
	f.runDCE()
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v\n%s", err, f.String())
	}
	if len(f.RPO) != 1 {
		t.Fatalf("expected single branchless block after if-conversion, got %d blocks\n%s", len(f.RPO), f.String())
	}
}

func TestSLPReinterpretBitHackCampaign91(t *testing.T) {
	// dst[i] = f32.reinterpret_i32(i32.reinterpret_f32(src[i]) ^ 0x80000000) for i=0..3
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.NParams = 2
	f.ResultType = MtNone
	f.OpFlags = FlagMem | FlagStore | FlagBitwise
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, HomeSlot: NoSlot},                                                                 // 0: src
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 1, HomeSlot: NoSlot},                                                                 // 1: dst
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 0x80000000, Remat: true, HomeSlot: NoSlot}, // 2: mask
	}
	blkNodes := []uint16{0, 1, 2}
	for lane := uint32(0); lane < 4; lane++ {
		ld := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpLoad, Typ: MtF32, Block: 0, Arg0: 0, Arg1: NoVal, Arg2: NoVal, Sub: MemF32, Imm32: lane * 4, HomeSlot: NoSlot})
		ri := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpI32ReinterpretF32, Typ: MtI32, Block: 0, Arg0: ld, Arg1: NoVal, Arg2: NoVal, HomeSlot: NoSlot})
		xr := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpI32Xor, Typ: MtI32, Block: 0, Arg0: ri, Arg1: 2, Arg2: NoVal, HomeSlot: NoSlot})
		rf := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpF32ReinterpretI32, Typ: MtF32, Block: 0, Arg0: xr, Arg1: NoVal, Arg2: NoVal, HomeSlot: NoSlot})
		st := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpStore, Typ: MtNone, Block: 0, Arg0: 0, Arg1: rf, Arg2: NoVal, Sub: MemF32, Imm32: lane * 4, HomeSlot: NoSlot})
		blkNodes = append(blkNodes, ld, ri, xr, rf, st)
	}
	f.Blocks = []Block{{ID: 0, Nodes: blkNodes, Term: TermReturn, TermCond: NoVal, Succ0: NoBlock, Succ1: NoBlock}}
	f.ComputeRPO()
	if !(&zRareFunc{f}).runSLPVectorize(true) {
		t.Fatalf("expected SLP to vectorize f32<->i32 reinterpret bit-hack")
	}
	f.runDCE()
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v\n%s", err, f.String())
	}
	sawVecXor := false
	for _, nid := range f.Blocks[0].Nodes {
		nd := &f.Nodes[nid]
		if !nd.Dead && nd.Op == OpV128Binary && nd.Imm32 == 81 {
			sawVecXor = true
		}
	}
	if !sawVecXor {
		t.Fatalf("expected v128.xor (81) after SLP vectorization\n%s", f.String())
	}
}

func TestPeepholeTwoValEqOrCampaign108(t *testing.T) {
	// (ch == 'E') | (ch == 'e') -> (ch | 0x20) == 'e'
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.NParams = 1
	f.ResultType = MtI32
	f.OpFlags = FlagBitwise
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, HomeSlot: NoSlot},                                                          // 0: ch
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 'E', Remat: true, HomeSlot: NoSlot}, // 1: 'E' (0x45)
		{Op: OpI32Eq, Typ: MtI32, Block: 0, Arg0: 0, Arg1: 1, Arg2: NoVal, HomeSlot: NoSlot},                                     // 2
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 'e', Remat: true, HomeSlot: NoSlot}, // 3: 'e' (0x65)
		{Op: OpI32Eq, Typ: MtI32, Block: 0, Arg0: 0, Arg1: 3, Arg2: NoVal, HomeSlot: NoSlot},                                     // 4
		{Op: OpI32Or, Typ: MtI32, Block: 0, Arg0: 2, Arg1: 4, Arg2: NoVal, HomeSlot: NoSlot},                                     // 5 -> (ch | 0x20) == 'e'
	}
	f.Blocks = []Block{{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4, 5}, Term: TermReturn, TermCond: 5, Succ0: NoBlock, Succ1: NoBlock}}
	f.ComputeRPO()
	f.peepholeRangeChecks()
	f.runDCE()
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v\n%s", err, f.String())
	}
	if f.Nodes[5].Op != OpI32Eq {
		t.Fatalf("expected node 5 to fold to OpI32Eq((ch|0x20), 'e'), got %v\n%s", f.Nodes[5].Op, f.String())
	}
	if f.Nodes[f.Nodes[5].Arg0].Op != OpI32Or || f.Nodes[f.Nodes[5].Arg1].Imm64 != 'e' {
		t.Fatalf("unexpected folded operands: %s", f.String())
	}
}

func TestFloatDivPow2AndNegCmpCampaign113(t *testing.T) {
	// x / 4.0 -> x * 0.25, and (-a) < (-b) -> b < a
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetARM64
	f.NParams = 2
	f.ResultType = MtI32
	f.OpFlags = FlagFloat
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtF64, Block: 0, Imm32: 0, HomeSlot: NoSlot},                                                                         // 0: x
		{Op: OpParam, Typ: MtF64, Block: 0, Imm32: 1, HomeSlot: NoSlot},                                                                         // 1: y
		{Op: OpConstF64, Typ: MtF64, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 0x4010000000000000, Remat: true, HomeSlot: NoSlot}, // 2: 4.0
		{Op: OpF64Div, Typ: MtF64, Block: 0, Arg0: 0, Arg1: 2, Arg2: NoVal, HomeSlot: NoSlot},                                                   // 3: x / 4.0 -> x * 0.25
		{Op: OpF64Neg, Typ: MtF64, Block: 0, Arg0: 3, Arg1: NoVal, Arg2: NoVal, HomeSlot: NoSlot},                                               // 4: -(x * 0.25)
		{Op: OpF64Neg, Typ: MtF64, Block: 0, Arg0: 1, Arg1: NoVal, Arg2: NoVal, HomeSlot: NoSlot},                                               // 5: -y
		{Op: OpF64Lt, Typ: MtI32, Block: 0, Arg0: 4, Arg1: 5, Arg2: NoVal, HomeSlot: NoSlot},                                                    // 6: -(x*0.25) < -y -> y < x*0.25
	}
	f.Blocks = []Block{{ID: 0, Nodes: []uint16{0, 1, 2, 3, 4, 5, 6}, Term: TermReturn, TermCond: 6, Succ0: NoBlock, Succ1: NoBlock}}
	f.ComputeRPO()
	f.runLocalCSE()
	f.runDCE()
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v\n%s", err, f.String())
	}
	if f.Nodes[3].Op != OpF64Mul {
		t.Fatalf("expected x / 4.0 to fold to OpF64Mul, got %v\n%s", f.Nodes[3].Op, f.String())
	}
	if f.Nodes[6].Op != OpF64Lt || f.Nodes[6].Arg0 != 1 || f.Nodes[6].Arg1 != 3 {
		t.Fatalf("expected (-a) < (-b) to fold to b < a, got %s", f.String())
	}
}

func TestSimplifyCFGPreservesTermTrapCode(t *testing.T) {
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetARM64
	f.ResultType = MtNone
	f.Blocks = []Block{
		{ID: 0, Term: TermJump, TermCond: NoVal, Succ0: 1, Succ1: NoBlock, LoopEndBlk: NoBlock},
		{ID: 1, Preds: []uint16{0}, Term: TermTrap, TermTrapCode: TrapCastFailure, TermCond: NoVal, Succ0: NoBlock, Succ1: NoBlock, LoopEndBlk: NoBlock},
	}
	f.ComputeRPO()
	f.mergeSinglePredBlocks()
	if f.Blocks[0].Term != TermTrap {
		t.Fatalf("expected b0 to merge into TermTrap, got %v", f.Blocks[0].Term)
	}
	if f.Blocks[0].TermTrapCode != TrapCastFailure {
		t.Fatalf("expected TermTrapCode=TrapCastFailure (%d), got %d", TrapCastFailure, f.Blocks[0].TermTrapCode)
	}
}

func TestCountedLoopPhiCmpPreserved(t *testing.T) {
	// (phi + 1) != 100 must NOT be rewritten to phi != 99, preserving counted-loop exit form.
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.ResultType = MtI32
	f.HasAnyLoop = true
	f.Phis = []PhiDesc{{ValID: 2, Block: 1, InStart: 0, InCount: 2, InCap: 2}}
	f.PhiInputs = []PhiInput{{Pred: 0, Val: 0}, {Pred: 1, Val: 3}}
	f.Nodes = []Node{
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 0, Remat: true, HomeSlot: NoSlot},   // 0: 0
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 1, Remat: true, HomeSlot: NoSlot},   // 1: 1
		{Op: OpPhi, Typ: MtI32, Block: 1, Arg0: 0, Arg1: NoVal, Arg2: NoVal, HomeSlot: NoSlot},                                   // 2: i
		{Op: OpI32Add, Typ: MtI32, Block: 1, Arg0: 2, Arg1: 1, Arg2: NoVal, HomeSlot: NoSlot},                                    // 3: i + 1
		{Op: OpConstI32, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: 100, Remat: true, HomeSlot: NoSlot}, // 4: 100
		{Op: OpI32Ne, Typ: MtI32, Block: 1, Arg0: 3, Arg1: 4, Arg2: NoVal, HomeSlot: NoSlot},                                     // 5: (i + 1) != 100
	}
	f.Blocks = []Block{
		{ID: 0, Nodes: []uint16{0, 1, 4}, Term: TermJump, TermCond: NoVal, Succ0: 1, Succ1: NoBlock, LoopEndBlk: NoBlock},
		{ID: 1, Preds: []uint16{0, 1}, Phis: []uint16{2}, Nodes: []uint16{3, 5}, Term: TermBranch, TermCond: 5, Succ0: 1, Succ1: 2, IsLoopHdr: true, LoopDepth: 1, LoopEndBlk: NoBlock},
		{ID: 2, Preds: []uint16{1}, Term: TermReturn, TermCond: 3, Succ0: NoBlock, Succ1: NoBlock, LoopEndBlk: NoBlock},
	}
	f.ComputeRPO()
	f.runLocalCSE()
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v\n%s", err, f.String())
	}
	if f.Nodes[5].Op != OpI32Ne || f.Nodes[5].Arg0 != 3 || f.Nodes[5].Arg1 != 4 {
		t.Fatalf("expected (phi+1) != 100 to stay intact, got %s", f.String())
	}
}

func TestCrossCallV128ClobbersCalleeSavedFP(t *testing.T) {
	// With HasCrossCallV128=true and a callee clobber summary that stripped calleeSavedFP,
	// CallSites[0].ClobFP must still include calleeSavedFP so upper 64 bits are not clobbered.
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.ResultType = MtV128
	f.HasV128 = true
	f.HasAnyCall = true
	f.V128Consts = [][2]uint64{{1, 2}}
	f.Nodes = []Node{
		{Op: OpConstV128, Typ: MtV128, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm32: 0, HomeSlot: NoSlot}, // 0: v128 live across call
		{Op: OpCall, Typ: MtNone, Block: 0, Arg0: 0, Arg1: 0, Arg2: NoVal, Imm32: 0, HomeSlot: NoSlot},              // 1: call f0
	}
	f.Blocks = []Block{
		{ID: 0, Nodes: []uint16{0, 1}, Term: TermReturn, TermCond: 0, Succ0: NoBlock, Succ1: NoBlock, LoopEndBlk: NoBlock},
	}
	f.ComputeRPO()
	csGP := RegMask(0xF000)
	csFP := RegMask(0xF000)
	clobbers := []CalleeClobber{{GP: 0x0FE7, FP: 0x0FFF, Valid: true}}
	if err := f.RunRegAlloc(csGP, csFP, 0, clobbers, true, nil, true, false); err != nil {
		t.Fatalf("RunRegAlloc failed: %v", err)
	}
	if !f.HasCrossCallV128 {
		t.Fatalf("expected HasCrossCallV128=true")
	}
	if len(f.CallSites) != 1 {
		t.Fatalf("expected 1 callsite, got %d", len(f.CallSites))
	}
	if f.CallSites[0].ClobFP&csFP != csFP {
		t.Fatalf("expected CallSites[0].ClobFP (%#x) to include calleeSavedFP (%#x)", uint32(f.CallSites[0].ClobFP), uint32(csFP))
	}
}

func TestMultiEqBitmaskSlabInvariant(t *testing.T) {
	// Verify peepholeMultiEqBitmask allocates all new nodes/block slices in f.Slab
	// with PhysReg=RegNone, HomeSlot=NoSlot (required for TinyGo precise GC + coreArena).
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetARM64
	f.NParams = 1
	f.ResultType = MtI32
	f.OpFlags = FlagBitwise
	add := func(n Node) uint16 {
		id := uint16(len(f.Nodes))
		n.PhysReg = RegNone
		n.HomeSlot = NoSlot
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, n)
		return id
	}
	p0 := add(Node{Op: OpParam, Typ: MtI32, Block: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal})
	c20 := add(Node{Op: OpConstI32, Typ: MtI32, Block: 0, Imm64: 0x20, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Remat: true})
	c0a := add(Node{Op: OpConstI32, Typ: MtI32, Block: 0, Imm64: 0x0a, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Remat: true})
	c04 := add(Node{Op: OpConstI32, Typ: MtI32, Block: 0, Imm64: 0x04, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Remat: true})
	c0d := add(Node{Op: OpConstI32, Typ: MtI32, Block: 0, Imm64: 0x0d, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Remat: true})
	eq1 := add(Node{Op: OpI32Eq, Typ: MtI32, Block: 0, Arg0: p0, Arg1: c20, Arg2: NoVal})
	eq2 := add(Node{Op: OpI32Eq, Typ: MtI32, Block: 0, Arg0: p0, Arg1: c0a, Arg2: NoVal})
	or4 := add(Node{Op: OpI32Or, Typ: MtI32, Block: 0, Arg0: p0, Arg1: c04, Arg2: NoVal})
	eq3 := add(Node{Op: OpI32Eq, Typ: MtI32, Block: 0, Arg0: or4, Arg1: c0d, Arg2: NoVal})
	or1 := add(Node{Op: OpI32Or, Typ: MtI32, Block: 0, Arg0: eq2, Arg1: eq3, Arg2: NoVal})
	or2 := add(Node{Op: OpI32Or, Typ: MtI32, Block: 0, Arg0: eq1, Arg1: or1, Arg2: NoVal})
	nodes := SlabAppend(f.Slab, nil, p0, c20, c0a, c04, c0d, eq1, eq2, or4, eq3, or1, or2)
	f.Blocks = SlabAppendOne(f.Slab, f.Blocks, Block{ID: 0, Nodes: nodes, Term: TermReturn, TermCond: or2, Succ0: NoBlock, Succ1: NoBlock, LoopEndBlk: NoBlock})
	f.ComputeRPO()
	if !f.peepholeMultiEqBitmask() {
		t.Fatalf("expected peepholeMultiEqBitmask to fold 4-way whitespace check")
	}
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	for i := range f.Nodes {
		if f.Nodes[i].PhysReg != RegNone || f.Nodes[i].HomeSlot != NoSlot {
			t.Fatalf("node %d has uninitialized PhysReg=%v HomeSlot=%v", i, f.Nodes[i].PhysReg, f.Nodes[i].HomeSlot)
		}
	}
}
