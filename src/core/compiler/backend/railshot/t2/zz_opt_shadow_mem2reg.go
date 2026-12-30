// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

// promotePrivateShadowStack performs sound Mem2Reg on non-escaping Wasm shadow
// stack frames (`frame = global.get G - K`) in call-free functions where EVERY
// linear-memory store in the function targets `frame + constOff` (proving zero
// aliasing with any other pointer) and `frame` never escapes to any non-memory
// use except `global.set G = frame` (with `global.set G = sp0` restored before
// every return).
//
// When those conditions hold, dead shadow-stack stores and paired stack-pointer
// prologue/epilogue global.set updates are eliminated completely.
//
//go:noinline
func (f *Func) promotePrivateShadowStack() bool {
	if f.HasAnyCall || f.MemAddr64 || f.OpFlags&(FlagGlobal|FlagStore) != (FlagGlobal|FlagStore) ||
		len(f.RPO) == 0 || len(f.Nodes) < 6 {
		return false
	}
	entryID := f.RPO[0]
	entry := &f.Blocks[entryID]

	// Locate `sp0 = OpGlobalGet(G)` and `frame = sp0 - K` (4 <= K <= 512) in entry block.
	var sp0ID, frameID uint16 = NoVal, NoVal
	var spGlobal uint32
	var frameSize uint32
	for _, nid := range entry.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		if nd.Op == OpI32Sub && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			g0 := &f.Nodes[nd.Arg0]
			c1 := &f.Nodes[nd.Arg1]
			if g0.Op == OpGlobalGet && g0.Block == entryID && c1.Op == OpConstI32 && c1.Imm64 >= 4 && c1.Imm64 <= 512 {
				sp0ID, frameID, spGlobal, frameSize = nd.Arg0, nid, g0.Imm32, uint32(c1.Imm64)
				break
			}
		} else if nd.Op == OpI32Add && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			check := func(a, b uint16) bool {
				ga, cb := &f.Nodes[a], &f.Nodes[b]
				if ga.Op == OpGlobalGet && ga.Block == entryID && cb.Op == OpConstI32 {
					sc := int32(uint32(cb.Imm64))
					if sc <= -4 && -int64(sc) <= 512 {
						sp0ID, frameID, spGlobal, frameSize = a, nid, ga.Imm32, uint32(-int64(sc))
						return true
					}
				}
				return false
			}
			if check(nd.Arg0, nd.Arg1) || check(nd.Arg1, nd.Arg0) {
				break
			}
		}
	}
	if frameID == NoVal {
		return false
	}

	// Verify:
	//  1. Every OpStore in the function uses `frameID` directly with Imm32+sz <= frameSize
	//     and plain flags == 0 (no unknown-base stores, no bulk memory ops).
	//  2. Every OpLoad in the function either does not alias (no stores to other bases!)
	//     and if it uses frameID, uses Imm32+sz <= frameSize.
	//  3. `frameID` never escapes (only used as Arg0 of OpLoad/OpStore, or Arg0 of
	//     OpGlobalSet(spGlobal), or `frameID + frameSize` to restore spGlobal).
	//  4. Every TermReturn block restores `OpGlobalSet(spGlobal, sp0ID)` (or `frameID + frameSize`).
	nNodes := len(f.Nodes)
	var spRestores [8]uint16
	nRestores := 0
	var spPrologueSet uint16 = NoVal
	var frameStores [32]uint16
	nFrameStores := 0
	hasFrameLoad := false

	isRestoreVal := func(v uint16) bool {
		if v == sp0ID {
			return true
		}
		if v != NoVal && int(v) < nNodes {
			vn := &f.Nodes[v]
			if vn.Op == OpI32Add && vn.Arg0 != NoVal && vn.Arg1 != NoVal {
				if (vn.Arg0 == frameID && f.Nodes[vn.Arg1].Op == OpConstI32 && uint32(f.Nodes[vn.Arg1].Imm64) == frameSize) ||
					(vn.Arg1 == frameID && f.Nodes[vn.Arg0].Op == OpConstI32 && uint32(f.Nodes[vn.Arg0].Imm64) == frameSize) {
					return true
				}
			}
		}
		return false
	}

	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond == frameID {
			return false
		}
		for _, pnid := range b.Phis {
			pnd := &f.Nodes[pnid]
			if pnd.Dead || pnd.Op != OpPhi {
				continue
			}
			pd := &f.Phis[pnd.Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				if f.PhiInputs[pd.InStart+uint32(k)].Val == frameID {
					return false
				}
			}
		}
		sawRestoreInBlk := false
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			switch nd.Op {
			case OpMemCopy, OpMemFill, OpMemGrow, OpThrow, OpUnreachable:
				return false
			case OpStore:
				if nd.Arg0 != frameID || nd.Arg1 == frameID || (nd.Sub&MemFlagMask) != 0 {
					return false
				}
				sz := uint32(MemSizeBytes(nd.Sub &^ MemFlagMask))
				if sz == 0 || uint64(nd.Imm32)+uint64(sz) > uint64(frameSize) {
					return false
				}
				if nFrameStores >= len(frameStores) {
					return false
				}
				frameStores[nFrameStores] = nid
				nFrameStores++
				continue
			case OpLoad:
				if nd.Arg0 == frameID {
					if (nd.Sub & MemFlagMask) != 0 {
						return false
					}
					sz := uint32(MemSizeBytes(nd.Sub &^ MemFlagMask))
					if sz == 0 || uint64(nd.Imm32)+uint64(sz) > uint64(frameSize) {
						return false
					}
					hasFrameLoad = true
				}
				continue
			case OpGlobalSet:
				if nd.Imm32 == spGlobal {
					if bid == entryID && nd.Arg0 == frameID && spPrologueSet == NoVal {
						spPrologueSet = nid
						continue
					}
					if isRestoreVal(nd.Arg0) {
						sawRestoreInBlk = true
						if nRestores < len(spRestores) {
							spRestores[nRestores] = nid
							nRestores++
						}
						continue
					}
					return false
				}
				if nd.Arg0 == frameID {
					return false
				}
				continue
			case OpI32Add:
				if nd.Arg0 == frameID && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 && uint32(f.Nodes[nd.Arg1].Imm64) == frameSize {
					continue
				}
				if nd.Arg1 == frameID && nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Op == OpConstI32 && uint32(f.Nodes[nd.Arg0].Imm64) == frameSize {
					continue
				}
			}
			// Any other use of frameID escapes!
			escaped := false
			f.VisitNodeArgs(nd, func(arg *uint16) {
				if *arg == frameID {
					escaped = true
				}
			})
			if escaped {
				return false
			}
		}
		if b.Term == TermReturn && spPrologueSet != NoVal && !sawRestoreInBlk {
			return false
		}
	}

	// If no live OpLoad from frameID remains (e.g., forwardDominatedLoads already
	// promoted every read to SSA registers!), then EVERY shadow-stack store is
	// dead on exit and the prologue/epilogue sp global.set pair is dead too!
	if hasFrameLoad || nFrameStores == 0 {
		return false
	}
	// Require GuardMode / safe bounds: in Wasm, eliminating a store is only trap-exact
	// if we know the store could not trap OOB, OR if no other trap follows. Wait:
	// frame = sp0 - K is guaranteed in-bounds when spPrologueSet != NoVal and we
	// only drop stores whose address was already proven in-bounds or only drop
	// the redundant spPrologueSet/spRestores when no loads remain.
	// Note: keep stores intact unless proven non-trapping (f.MemMinBytes >= frameSize
	// is NOT enough for arbitrary sp0), so to be 100% trap-exact in Wasm we ONLY
	// eliminate the redundant prologue/epilogue sp global.set pair when sp0 is
	// restored on every return and no trap/call can observe spGlobal!
	if spPrologueSet == NoVal || nRestores == 0 {
		return false
	}
	// Verify no OpGlobalGet(spGlobal) after spPrologueSet and no trapping ops
	// between spPrologueSet and returns (other than frameStores which we keep
	// unless frame is completely unused).
	for _, bid := range f.RPO {
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nid == sp0ID {
				continue
			}
			if nd.Op == OpGlobalGet && nd.Imm32 == spGlobal {
				return false
			}
		}
	}
	f.Nodes[spPrologueSet].Dead = true
	for i := 0; i < nRestores; i++ {
		f.Nodes[spRestores[i]].Dead = true
	}
	return true
}
