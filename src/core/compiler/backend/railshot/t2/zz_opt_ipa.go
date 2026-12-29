// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
)

// ExtractReturnFact summarizes sound interprocedural facts about f's single
// return value across all reachable TermReturn blocks in f.
func (f *Func) ExtractReturnFact() analysis.ReturnFact {
	if f.NumResults > 1 || (f.ResultType != MtI32 && f.ResultType != MtI64) || f.HasTailCall {
		return analysis.ReturnFact{}
	}
	hasRet := false
	var acc analysis.ReturnFact
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.Term == TermTailCall {
			return analysis.ReturnFact{}
		}
		if b.Term != TermReturn || b.TermCond == NoVal || int(b.TermCond) >= len(f.Nodes) {
			continue
		}
		rf := f.nodeReturnFact(b.TermCond)
		if !hasRet {
			acc = rf
			hasRet = true
		} else {
			acc = analysis.MergeReturnFacts(acc, rf)
		}
		if acc.Flags == 0 {
			return analysis.ReturnFact{}
		}
	}
	if !hasRet {
		return analysis.ReturnFact{}
	}
	return acc
}

func (f *Func) nodeReturnFact(nid uint16) analysis.ReturnFact {
	nd := &f.Nodes[nid]
	if nd.Dead {
		return analysis.ReturnFact{}
	}
	switch nd.Op {
	case OpConstI32:
		v := uint64(uint32(nd.Imm64))
		flags := analysis.ReturnFactConstI32 | analysis.ReturnFactKnownBits
		if v&(1<<31) == 0 {
			flags |= analysis.ReturnFactNonNegI32
		}
		return analysis.ReturnFact{
			Flags:     flags,
			ConstVal:  v,
			KnownZero: (^v) & 0xFFFFFFFF,
			KnownOne:  v,
		}
	case OpConstI64:
		v := nd.Imm64
		return analysis.ReturnFact{
			Flags:     analysis.ReturnFactConstI64 | analysis.ReturnFactKnownBits,
			ConstVal:  v,
			KnownZero: ^v,
			KnownOne:  v,
		}
	case OpI32Eqz, OpI64Eqz,
		OpI32Eq, OpI32Ne, OpI32LtS, OpI32LtU, OpI32GtS, OpI32GtU, OpI32LeS, OpI32LeU, OpI32GeS, OpI32GeU,
		OpI64Eq, OpI64Ne, OpI64LtS, OpI64LtU, OpI64GtS, OpI64GtU, OpI64LeS, OpI64LeU, OpI64GeS, OpI64GeU,
		OpF32Eq, OpF32Ne, OpF32Lt, OpF32Gt, OpF32Le, OpF32Ge,
		OpF64Eq, OpF64Ne, OpF64Lt, OpF64Gt, OpF64Le, OpF64Ge:
		return analysis.ReturnFact{
			Flags:     analysis.ReturnFactKnownBits | analysis.ReturnFactNonNegI32,
			KnownZero: ^uint64(1) & 0xFFFFFFFF,
		}
	case OpI32Clz, OpI32Ctz, OpI32Popcnt:
		return analysis.ReturnFact{
			Flags:     analysis.ReturnFactKnownBits | analysis.ReturnFactNonNegI32,
			KnownZero: ^uint64(63) & 0xFFFFFFFF,
		}
	case OpI32And:
		var c uint32
		hasC := false
		if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
			c, hasC = uint32(f.Nodes[nd.Arg1].Imm64), true
		} else if nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Op == OpConstI32 {
			c, hasC = uint32(f.Nodes[nd.Arg0].Imm64), true
		}
		if hasC {
			kz := (^uint64(c)) & 0xFFFFFFFF
			flags := analysis.ReturnFactKnownBits
			if c&(1<<31) == 0 {
				flags |= analysis.ReturnFactNonNegI32
			}
			return analysis.ReturnFact{Flags: flags, KnownZero: kz}
		}
	case OpI32ShrU:
		if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
			sh := uint32(f.Nodes[nd.Arg1].Imm64) & 31
			if sh > 0 {
				kz := (^uint64(uint32(0xFFFFFFFF) >> sh)) & 0xFFFFFFFF
				return analysis.ReturnFact{
					Flags:     analysis.ReturnFactKnownBits | analysis.ReturnFactNonNegI32,
					KnownZero: kz,
				}
			}
		}
	case OpLoad:
		sub := nd.Sub &^ MemFlagMask
		switch sub {
		case MemI8U:
			return analysis.ReturnFact{
				Flags:     analysis.ReturnFactKnownBits | analysis.ReturnFactNonNegI32,
				KnownZero: ^uint64(0xFF) & 0xFFFFFFFF,
			}
		case MemI16U:
			return analysis.ReturnFact{
				Flags:     analysis.ReturnFactKnownBits | analysis.ReturnFactNonNegI32,
				KnownZero: ^uint64(0xFFFF) & 0xFFFFFFFF,
			}
		}
	}
	return analysis.ReturnFact{}
}

// ApplyCalleeReturnFacts propagates proven interprocedural constant return
// values from completed SCC-wave callees to consumers of OpCall results in f.
// The OpCall itself is ALWAYS kept alive for any memory/global/trap side effects;
// only downstream uses of its return value are redirected to the proven constant.
func (f *Func) ApplyCalleeReturnFacts(facts []analysis.ReturnFact) bool {
	if !f.HasAnyCall || len(facts) == 0 || len(f.Nodes) > MaxNodes-16 {
		return false
	}
	var repl map[uint16]uint16
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op != OpCall {
				continue
			}
			tgt := int(nd.Imm32)
			if tgt < 0 || tgt >= len(facts) {
				continue
			}
			rf := facts[tgt]
			var cOp Op
			var cTyp MachineType
			if nd.Typ == MtI32 && rf.Flags&analysis.ReturnFactConstI32 != 0 {
				cOp, cTyp = OpConstI32, MtI32
			} else if nd.Typ == MtI64 && rf.Flags&analysis.ReturnFactConstI64 != 0 {
				cOp, cTyp = OpConstI64, MtI64
			} else {
				continue
			}
			if len(f.Nodes) >= MaxNodes-4 {
				break
			}
			cid := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op:       cOp,
					Typ:      cTyp,
					Block:    0,
					Arg0:     NoVal,
					Arg1:     NoVal,
					Arg2:     NoVal,
					Imm64:    rf.ConstVal,
					HomeSlot: NoSlot,
				})
			f.Blocks[0].Nodes = SlabPrependOneU16(f.Slab, cid, f.Blocks[0].Nodes)
			if repl == nil {
				repl = make(map[uint16]uint16)
			}
			repl[nid] = cid
		}
	}
	if len(repl) == 0 {
		return false
	}
	sub := func(v uint16) uint16 {
		if r, ok := repl[v]; ok {
			return r
		}
		return v
	}
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead || nd.Op == OpPhi {
			continue
		}
		f.RemapNodeArgs(nd, sub)
	}
	for pi := range f.Phis {
		p := &f.Phis[pi]
		if f.Nodes[p.ValID].Dead || f.Nodes[p.ValID].Op != OpPhi {
			continue
		}
		for k := uint16(0); k < p.InCount; k++ {
			inp := &f.PhiInputs[p.InStart+uint32(k)]
			inp.Val = sub(inp.Val)
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			b.TermCond = sub(b.TermCond)
		}
	}
	return true
}
