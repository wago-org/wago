// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

// threadBrTableDispatchLoops performs indirect-branch tail duplication
// (threaded code / BTB splitting) for compact state-in-memory VM dispatch
// loops (`hdr.IsLoopHdr && hdr.Term == TermBrTable && len(hdr.Phis) == 0`).
//
// By duplicating the small fetch+dispatch tail of `hdr` directly into up to 16
// compact switch arms that jump back to `hdr`, each hot VM opcode gets its own
// indirect branch PC in the CPU's BTB/TAGE predictor.
//
//go:noinline
func (f *Func) threadBrTableDispatchLoops() bool {
	if !f.HasAnyLoop || f.OpFlags&FlagBrTable == 0 || len(f.RPO) < 4 || len(f.Nodes) >= MaxNodes-256 {
		return false
	}
	const (
		maxHdrNodes = 10
		maxArmNodes = 12
		maxArms     = 16
	)

	changed := false
	origRPO := make([]uint16, len(f.RPO))
	copy(origRPO, f.RPO)

	for _, hdrID := range origRPO {
		if len(f.Nodes) >= MaxNodes-256 {
			break
		}
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || hdr.Term != TermBrTable || hdr.TableCount < 4 || len(hdr.Phis) != 0 {
			continue
		}
		if hdr.TermCond == NoVal {
			continue
		}
		// Count live nodes in hdr and verify every node is pure or a simple load/global.get.
		var hdrLive [maxHdrNodes]uint16
		nHdr := 0
		hdrOK := true
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nHdr >= maxHdrNodes {
				hdrOK = false
				break
			}
			if !nd.Op.IsPure() && nd.Op != OpLoad && nd.Op != OpGlobalGet {
				hdrOK = false
				break
			}
			if nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpTailCall || nd.Op == OpThrow {
				hdrOK = false
				break
			}
			hdrLive[nHdr] = nid
			nHdr++
		}
		if !hdrOK || nHdr == 0 {
			continue
		}
		// Verify no target of hdr's br_table has Phis referencing hdr, and no node
		// defined in hdr is used outside hdr.
		targetsClean := true
		checkTarget := func(tid uint16) {
			if tid == NoBlock || int(tid) >= len(f.Blocks) {
				return
			}
			if len(f.Blocks[tid].Phis) != 0 {
				targetsClean = false
			}
		}
		checkTarget(hdr.Succ0)
		for k := uint32(0); k < hdr.TableCount && targetsClean; k++ {
			checkTarget(f.TableTargets[hdr.TableStart+k])
		}
		if !targetsClean {
			continue
		}

		// Ensure no node defined in hdr is referenced outside hdr.
		inHdr := make(map[uint16]bool, nHdr)
		for i := 0; i < nHdr; i++ {
			inHdr[hdrLive[i]] = true
		}
		usedOutside := false
		for i := range f.Nodes {
			nd := &f.Nodes[i]
			if nd.Dead || nd.Block == hdrID || nd.Op == OpPhi {
				continue
			}
			f.VisitNodeArgs(nd, func(arg *uint16) {
				if inHdr[*arg] {
					usedOutside = true
				}
			})
			if usedOutside {
				break
			}
		}
		if usedOutside {
			continue
		}

		// Collect compact single-jump back-edge arms to thread.
		threaded := 0
		for _, predID := range hdr.Preds {
			if threaded >= maxArms || len(f.Nodes)+nHdr+4 >= MaxNodes {
				break
			}
			if predID == hdrID || int(predID) >= len(f.Blocks) {
				continue
			}
			arm := &f.Blocks[predID]
			if arm.IsLoopHdr || arm.Term != TermJump || arm.Succ0 != hdrID || len(arm.Nodes) > maxArmNodes {
				continue
			}
			// Clone hdrLive into arm.
			var cloneMap [maxHdrNodes]uint16
			mapID := func(v uint16) uint16 {
				for i := 0; i < nHdr; i++ {
					if hdrLive[i] == v {
						return cloneMap[i]
					}
				}
				return v
			}
			for i := 0; i < nHdr; i++ {
				orig := f.Nodes[hdrLive[i]]
				orig.Block = predID
				orig.PhysReg = RegNone
				orig.HomeSlot = NoSlot
				f.RemapNodeArgs(&orig, mapID)
				newID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, orig)
				f.Blocks[predID].Nodes = SlabAppendOne(f.Slab, f.Blocks[predID].Nodes, newID)
				cloneMap[i] = newID
			}
			arm = &f.Blocks[predID]
			arm.Term = TermBrTable
			arm.TermCond = mapID(hdr.TermCond)
			arm.Succ0 = hdr.Succ0
			arm.Succ1 = NoBlock
			arm.TableStart = hdr.TableStart
			arm.TableCount = hdr.TableCount
			threaded++
			changed = true
		}
	}

	if changed {
		f.ComputeRPO()
		f.rebuildPredsAndPrunePhis()
	}
	return changed
}
