// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !(tinygo && wago_lean)

package t2

import (
	"fmt"
	"unsafe"
)

// Verify checks structural, SSA dominance, phi-predecessor, dead-operand,
// terminator, and (when RegAllocated) register-allocation invariants on f.
// Designed to run between optimization passes in tests and under
// -tags=wago_regalloccheck with zero release overhead.
func (f *Func) Verify() error {
	nBlks := len(f.Blocks)
	nNodes := len(f.Nodes)
	if nBlks == 0 {
		return fmt.Errorf("t2.Verify: function has 0 blocks")
	}
	if len(f.RPO) == 0 {
		return fmt.Errorf("t2.Verify: empty RPO")
	}
	// When Blocks live in off-heap mmap memory, every Block slice header must
	// also point into off-heap Slab memory (never the Go/TinyGo GC heap).
	if f.Slab != nil && f.Slab.arena != nil && cap(f.Blocks) > 0 {
		bp := uintptr(unsafe.Pointer(&f.Blocks[0]))
		inSlab := false
		raw := f.Slab.arena.RawBytes()
		var lo, hi uintptr
		if len(raw) > 0 {
			lo = uintptr(unsafe.Pointer(&raw[0]))
			hi = lo + uintptr(len(raw))
			if bp >= lo && bp < hi {
				inSlab = true
			}
		}
		if !inSlab && f.Slab.core != nil {
			craw := f.Slab.core.RawBytes()
			if len(craw) > 0 {
				clo := uintptr(unsafe.Pointer(&craw[0]))
				chi := clo + uintptr(len(craw))
				if bp >= clo && bp < chi {
					inSlab = true
				}
			}
		}
		if inSlab && len(raw) > 0 {
			checkOffHeap := func(bid int, name string, s []uint16) error {
				if cap(s) == 0 {
					return nil
				}
				p := uintptr(unsafe.Pointer(unsafe.SliceData(s)))
				if p < lo || p >= hi {
					return fmt.Errorf("t2.Verify: b%d.%s points to Go heap (%#x outside slab [%#x,%#x))", bid, name, p, lo, hi)
				}
				return nil
			}
			for bi := range f.Blocks {
				if err := checkOffHeap(bi, "Preds", f.Blocks[bi].Preds); err != nil {
					return err
				}
				if err := checkOffHeap(bi, "Nodes", f.Blocks[bi].Nodes); err != nil {
					return err
				}
				if err := checkOffHeap(bi, "Phis", f.Blocks[bi].Phis); err != nil {
					return err
				}
			}
		}
	}

	// 1. Validate RPO membership and uniqueness.
	rpoIdx := make([]int, nBlks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for ri, bid := range f.RPO {
		if int(bid) >= nBlks {
			return fmt.Errorf("t2.Verify: RPO[%d]=b%d out of range (%d blocks)", ri, bid, nBlks)
		}
		if rpoIdx[bid] >= 0 {
			return fmt.Errorf("t2.Verify: duplicate block b%d in RPO", bid)
		}
		rpoIdx[bid] = ri
	}

	// 2. Compute exact Cooper-Harvey-Kennedy immediate dominators on reachable RPO.
	nRPO := len(f.RPO)
	idom := make([]int, nRPO)
	for i := range idom {
		idom[i] = -1
	}
	idom[0] = 0
	intersect := func(a, b int) int {
		for a != b {
			for a > b {
				a = idom[a]
			}
			for b > a {
				b = idom[b]
			}
		}
		return a
	}
	for changed := true; changed; {
		changed = false
		for ri := 1; ri < nRPO; ri++ {
			b := &f.Blocks[f.RPO[ri]]
			newDom := -1
			for _, pid := range b.Preds {
				if int(pid) >= nBlks || rpoIdx[pid] < 0 {
					continue
				}
				pri := rpoIdx[pid]
				if idom[pri] < 0 {
					continue
				}
				if newDom < 0 {
					newDom = pri
				} else {
					newDom = intersect(pri, newDom)
				}
			}
			if newDom >= 0 && idom[ri] != newDom {
				idom[ri] = newDom
				changed = true
			}
		}
	}
	dominates := func(domBlk, useBlk uint16) bool {
		dr := rpoIdx[domBlk]
		ur := rpoIdx[useBlk]
		if dr < 0 || ur < 0 {
			return false
		}
		cur := ur
		for cur > dr {
			next := idom[cur]
			if next < 0 || next == cur {
				break
			}
			cur = next
		}
		return cur == dr
	}

	// 3. Validate node placement, unique definitions, and block positions.
	defPosInBlk := make([]int32, nNodes)
	defBlk := make([]uint16, nNodes)
	for i := range defPosInBlk {
		defPosInBlk[i] = -1
		defBlk[i] = NoBlock
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for pi, nid := range b.Phis {
			if int(nid) >= nNodes {
				return fmt.Errorf("t2.Verify: b%d phi[%d]=v%d out of range (%d nodes)", bid, pi, nid, nNodes)
			}
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op != OpPhi {
				return fmt.Errorf("t2.Verify: b%d phi list contains non-phi v%d (%s)", bid, nid, nd.Op)
			}
			if nd.Block != bid {
				return fmt.Errorf("t2.Verify: phi v%d has Block=b%d but lives in b%d", nid, nd.Block, bid)
			}
			if defBlk[nid] != NoBlock {
				return fmt.Errorf("t2.Verify: v%d defined multiple times (b%d and b%d)", nid, defBlk[nid], bid)
			}
			defBlk[nid] = bid
			defPosInBlk[nid] = -2 // phis precede all body nodes
		}
		for ni, nid := range b.Nodes {
			if int(nid) >= nNodes {
				return fmt.Errorf("t2.Verify: b%d node[%d]=v%d out of range (%d nodes)", bid, ni, nid, nNodes)
			}
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpPhi {
				return fmt.Errorf("t2.Verify: b%d body list contains OpPhi v%d", bid, nid)
			}
			if nd.Block != bid {
				return fmt.Errorf("t2.Verify: v%d has Block=b%d but lives in b%d", nid, nd.Block, bid)
			}
			if defBlk[nid] != NoBlock {
				return fmt.Errorf("t2.Verify: v%d defined multiple times (b%d and b%d)", nid, defBlk[nid], bid)
			}
			defBlk[nid] = bid
			defPosInBlk[nid] = int32(ni)
		}
	}

	// 4. Validate terminators, edges, phis, operand liveness & strict SSA dominance.
	checkUse := func(useBlk uint16, usePos int32, v uint16, ctx string) error {
		if v == NoVal {
			return nil
		}
		if int(v) >= nNodes {
			return fmt.Errorf("t2.Verify: %s references out-of-range v%d", ctx, v)
		}
		vn := &f.Nodes[v]
		if vn.Dead {
			return fmt.Errorf("t2.Verify: %s references dead node v%d (%s)", ctx, v, vn.Op)
		}
		if vn.Op.IsConst() && vn.Remat {
			return nil
		}
		db := defBlk[v]
		if db == NoBlock {
			// Constants may live in entry block even if not listed in b.Nodes during early passes.
			if vn.Op.IsConst() || vn.Op == OpParam {
				return nil
			}
			return fmt.Errorf("t2.Verify: %s references v%d (%s) not present in any reachable block", ctx, v, vn.Op)
		}
		if db == useBlk {
			if usePos >= 0 && defPosInBlk[v] >= usePos {
				return fmt.Errorf("t2.Verify: %s uses v%d defined later in same block b%d (def=%d use=%d)", ctx, v, useBlk, defPosInBlk[v], usePos)
			}
			return nil
		}
		if !dominates(db, useBlk) {
			return fmt.Errorf("t2.Verify: %s in b%d uses v%d (%s) defined in non-dominating b%d", ctx, useBlk, v, vn.Op, db)
		}
		return nil
	}

	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		// Check terminator target validity and predecessor reciprocity.
		checkSucc := func(s uint16, label string) error {
			if int(s) >= nBlks {
				return fmt.Errorf("t2.Verify: b%d %s=b%d out of range", bid, label, s)
			}
			found := false
			for _, p := range f.Blocks[s].Preds {
				if p == bid {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("t2.Verify: b%d -> b%d (%s) missing from b%d.Preds", bid, s, label, s)
			}
			return nil
		}
		switch b.Term {
		case TermJump:
			if err := checkSucc(b.Succ0, "succ0"); err != nil {
				return err
			}
		case TermBranch:
			if b.TermCond == NoVal {
				return fmt.Errorf("t2.Verify: b%d TermBranch missing TermCond", bid)
			}
			if err := checkUse(bid, int32(len(b.Nodes)), b.TermCond, fmt.Sprintf("b%d.termCond", bid)); err != nil {
				return err
			}
			if err := checkSucc(b.Succ0, "succ0"); err != nil {
				return err
			}
			if err := checkSucc(b.Succ1, "succ1"); err != nil {
				return err
			}
		case TermBrTable:
			if b.TermCond == NoVal {
				return fmt.Errorf("t2.Verify: b%d TermBrTable missing TermCond", bid)
			}
			if err := checkUse(bid, int32(len(b.Nodes)), b.TermCond, fmt.Sprintf("b%d.brTableCond", bid)); err != nil {
				return err
			}
			if err := checkSucc(b.Succ0, "default"); err != nil {
				return err
			}
			if int(b.TableStart+b.TableCount) > len(f.TableTargets) {
				return fmt.Errorf("t2.Verify: b%d TableTargets slice out of range", bid)
			}
			for k := uint32(0); k < b.TableCount; k++ {
				if err := checkSucc(f.TableTargets[b.TableStart+k], "tableTarget"); err != nil {
					return err
				}
			}
		case TermReturn:
			if b.TermCond != NoVal {
				if err := checkUse(bid, int32(len(b.Nodes)), b.TermCond, fmt.Sprintf("b%d.return", bid)); err != nil {
					return err
				}
			}
		case TermTrap, TermTailCall:
		default:
			return fmt.Errorf("t2.Verify: b%d has invalid terminator %d", bid, b.Term)
		}

		// Validate phi incoming edges and dominance at predecessor block exits.
		for _, nid := range b.Phis {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if int(nd.Arg0) >= len(f.Phis) {
				return fmt.Errorf("t2.Verify: phi v%d has invalid PhiDesc idx %d", nid, nd.Arg0)
			}
			pd := &f.Phis[nd.Arg0]
			if pd.ValID != nid || pd.Block != bid {
				return fmt.Errorf("t2.Verify: phi desc %d mismatch (ValID=v%d Block=b%d vs v%d b%d)", nd.Arg0, pd.ValID, pd.Block, nid, bid)
			}
			if int(pd.InStart)+int(pd.InCount) > len(f.PhiInputs) {
				return fmt.Errorf("t2.Verify: phi v%d inputs out of bounds", nid)
			}
			// Every reachable predecessor of b must have an incoming value for pd.
			for _, pred := range b.Preds {
				if int(pred) >= nBlks || rpoIdx[pred] < 0 {
					continue
				}
				found := false
				for k := uint16(0); k < pd.InCount; k++ {
					in := f.PhiInputs[pd.InStart+uint32(k)]
					if in.Pred == pred {
						found = true
						if err := checkUse(pred, int32(len(f.Blocks[pred].Nodes)), in.Val, fmt.Sprintf("phi v%d<-b%d", nid, pred)); err != nil {
							return err
						}
						break
					}
				}
				if !found {
					return fmt.Errorf("t2.Verify: phi v%d in b%d missing input for reachable pred b%d", nid, bid, pred)
				}
			}
		}

		// Validate all body node operands.
		for ni, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() || nd.Op == OpParam {
				continue
			}
			args, n, extra := f.NodeArgs(nd)
			for i := 0; i < n; i++ {
				if err := checkUse(bid, int32(ni), args[i], fmt.Sprintf("b%d:v%d(%s).arg%d", bid, nid, nd.Op, i)); err != nil {
					return err
				}
			}
			for i, ev := range extra {
				if err := checkUse(bid, int32(ni), ev, fmt.Sprintf("b%d:v%d(%s).extra%d", bid, nid, nd.Op, i)); err != nil {
					return err
				}
			}
		}
	}

	// 5. Post-regalloc invariants: every live, non-dead, non-remat, non-fused
	// result-producing node must have a PhysReg, HomeSlot, or AltHome.
	if f.RegAllocated {
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			checkAlloc := func(nid uint16) error {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Remat || !nd.Op.HasResult() || nd.Typ == MtNone {
					return nil
				}
				if int(nid) < len(f.Fused) && f.Fused[nid] {
					return nil
				}
				if nd.PhysReg == RegNone && nd.HomeSlot == NoSlot && f.AltHomeOf(nid).Kind == AltNone {
					return fmt.Errorf("t2.Verify: post-regalloc v%d (%s) in b%d has no PhysReg, HomeSlot, or AltHome", nid, nd.Op, bid)
				}
				return nil
			}
			for _, nid := range b.Phis {
				if err := checkAlloc(nid); err != nil {
					return err
				}
				if f.Target != nil && f.Target.Arch != ArchARM64 && !f.Nodes[nid].Dead {
					p := &f.Phis[f.Nodes[nid].Arg0]
					for k := uint16(0); k < p.InCount; k++ {
						inV := f.PhiInputs[p.InStart+uint32(k)].Val
						if inV != NoVal && int(inV) < len(f.Nodes) {
							inNd := &f.Nodes[inV]
							if inNd.Remat && !inNd.Op.IsConst() && inNd.PhysReg == RegNone && inNd.HomeSlot == NoSlot {
								return fmt.Errorf("t2.Verify: post-regalloc phi v%d input v%d (%s) is non-const Remat without PhysReg/HomeSlot on %s", nid, inV, inNd.Op, f.Target.Arch)
							}
						}
					}
				}
			}
			for _, nid := range b.Nodes {
				if err := checkAlloc(nid); err != nil {
					return err
				}
				nd := &f.Nodes[nid]
				if f.Target != nil && f.Target.Arch != ArchARM64 && !nd.Dead && (nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpTailCall || nd.Op == OpThrow || nd.Op == OpReturn) {
					for k := uint16(0); k < nd.Arg1; k++ {
						av := f.ExtraArgs[nd.Arg0+k]
						if av != NoVal && int(av) < len(f.Nodes) {
							aNd := &f.Nodes[av]
							if aNd.Remat && !aNd.Op.IsConst() && aNd.PhysReg == RegNone && aNd.HomeSlot == NoSlot {
								return fmt.Errorf("t2.Verify: post-regalloc call v%d arg v%d (%s) is non-const Remat without PhysReg/HomeSlot on %s", nid, av, aNd.Op, f.Target.Arch)
							}
						}
					}
				}
			}
		}
	}

	return nil
}
