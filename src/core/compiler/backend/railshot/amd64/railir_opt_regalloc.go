// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"math/bits"
	"sort"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

func (f *irFunc) computeRPO() {
	n := len(f.blocks)
	prunedAny := false
	for i := 0; i < n; i++ {
		b := &f.blocks[i]
		if b.term == irTermBranch && b.termCond != railIRNoVal && f.nodes[b.termCond].op == irConstI32 {
			if uint32(f.nodes[b.termCond].imm64) == 0 {
				b.succ0 = b.succ1
			}
			b.succ1 = railIRNoBlock
			b.term = irTermJump
			b.termCond = railIRNoVal
			prunedAny = true
		}
	}
	visited := make([]bool, n)
	post := make([]uint16, 0, n)
	type frame struct {
		blk uint16
		idx int
	}
	stack := []frame{{blk: 0, idx: 0}}
	visited[0] = true
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		b := &f.blocks[top.blk]
		var next uint16 = railIRNoBlock
		switch b.term {
		case irTermJump:
			if top.idx == 0 {
				top.idx = 1
				next = b.succ0
			}
		case irTermBranch:
			if top.idx == 0 {
				top.idx = 1
				next = b.succ1 // visit fallthrough/else second in RPO -> push first
			} else if top.idx == 1 {
				top.idx = 2
				next = b.succ0
			}
		case irTermBrTable:
			if top.idx == 0 {
				top.idx = 1
				next = b.succ0
			} else if uint32(top.idx-1) < b.tableCount {
				next = f.tableTargets[b.tableStart+uint32(top.idx-1)]
				top.idx++
			}
		}
		if next != railIRNoBlock {
			if !visited[next] {
				visited[next] = true
				stack = append(stack, frame{blk: next, idx: 0})
			}
			continue
		}
		post = append(post, top.blk)
		stack = stack[:len(stack)-1]
	}
	f.rpo = f.rpo[:0]
	for i := len(post) - 1; i >= 0; i-- {
		f.rpo = append(f.rpo, post[i])
	}
	if prunedAny {
		hasEdge := func(p, tgt uint16) bool {
			if !visited[p] {
				return false
			}
			pb := &f.blocks[p]
			switch pb.term {
			case irTermJump:
				return pb.succ0 == tgt
			case irTermBranch:
				return pb.succ0 == tgt || pb.succ1 == tgt
			case irTermBrTable:
				if pb.succ0 == tgt {
					return true
				}
				for k := uint32(0); k < pb.tableCount; k++ {
					if f.tableTargets[pb.tableStart+k] == tgt {
						return true
					}
				}
			}
			return false
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			w := 0
			for _, p := range b.preds {
				if hasEdge(p, bid) {
					b.preds[w] = p
					w++
				}
			}
			b.preds = b.preds[:w]
			for _, pnid := range b.phis {
				phi := &f.phis[f.nodes[pnid].arg0]
				pw := uint16(0)
				for k := uint16(0); k < phi.inCount; k++ {
					in := f.phiInputs[phi.inStart+uint32(k)]
					if hasEdge(in.pred, bid) {
						f.phiInputs[phi.inStart+uint32(pw)] = in
						pw++
					}
				}
				phi.inCount = pw
			}
		}
	}
}

// runLocalGVNAndCSE performs fast single-pass algebraic simplification,
// same-block redundant load elimination (Load-CSE), same-block global
// store-to-load forwarding & Global-CSE, and same-block pure-op CSE
// (cleared across calls so live ranges are never stretched across calls).
func (f *irFunc) runLocalGVNAndCSE() {
	nNodes := len(f.nodes)
	if nNodes < 4 {
		return
	}
	repl := make([]uint16, nNodes)
	for i := range repl {
		repl[i] = uint16(i)
	}
	resolve := func(v uint16) uint16 {
		if v == railIRNoVal || int(v) >= nNodes {
			return v
		}
		r := v
		for repl[r] != r {
			r = repl[r]
		}
		for v != r {
			next := repl[v]
			repl[v] = r
			v = next
		}
		return r
	}

	type loadKey struct {
		sub  uint8
		typ  machineType
		base uint16
		off  uint32
	}
	type pureKey struct {
		op    irOp
		typ   machineType
		a0    uint16
		a1    uint16
		a2    uint16
		imm32 uint32
	}
	blkLoads := make(map[loadKey]uint16, 16)
	blkGlobals := make(map[uint32]uint16, 8)
	blkPure := make(map[pureKey]uint16, 32)
	type shortStore struct {
		valid   bool
		sub     uint8
		typ     machineType
		base    uint16
		off     uint32
		sz      uint32
		val     uint16
		nodeIdx int
	}
	var recentStores [2]shortStore

	isCommutative := func(op irOp) bool {
		switch op {
		case irI32Add, irI32Mul, irI32And, irI32Or, irI32Xor, irI32Eq, irI32Ne,
			irI64Add, irI64Mul, irI64And, irI64Or, irI64Xor, irI64Eq, irI64Ne,
			irF32Add, irF32Mul, irF32Eq, irF32Ne,
			irF64Add, irF64Mul, irF64Eq, irF64Ne:
			return true
		}
		return false
	}
	makeZeroConst := func(bid uint16, typ machineType) uint16 {
		if len(f.nodes) >= railIRMaxNodes {
			return railIRNoVal
		}
		op := irConstI32
		if typ == mtI64 {
			op = irConstI64
		}
		id := uint16(len(f.nodes))
		f.nodes = append(f.nodes, irNode{
			op: op, typ: typ, remat: true, arg0: railIRNoVal, arg1: railIRNoVal,
			block: bid, physReg: regNone, homeSlot: railIRNoSlot,
		})
		repl = append(repl, id)
		nNodes = len(f.nodes)
		return id
	}

	anyChanged := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		clear(blkLoads)
		clear(blkGlobals)
		clear(blkPure)
		recentStores = [2]shortStore{}

		for nIdx, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for i := uint16(0); i < nd.arg1; i++ {
					f.extraArgs[nd.arg0+i] = resolve(f.extraArgs[nd.arg0+i])
				}
				clear(blkLoads)
				clear(blkGlobals)
				clear(blkPure)
				recentStores = [2]shortStore{}
				continue
			case irSelect:
				nd.arg0 = resolve(nd.arg0)
				nd.arg1 = resolve(nd.arg1)
				nd.arg2 = resolve(nd.arg2)
			case irMemCopy, irMemFill:
				nd.arg0 = resolve(nd.arg0)
				nd.arg1 = resolve(nd.arg1)
				nd.arg2 = resolve(nd.arg2)
				clear(blkLoads)
				recentStores = [2]shortStore{}
				continue
			case irStore:
				nd.arg0 = resolve(nd.arg0)
				nd.arg1 = resolve(nd.arg1)
				clear(blkLoads)
				stSub := nd.sub &^ irMemFlagMask
				stSz := uint32(irMemSizeBytes(stSub))
				stStart := uint64(nd.imm32)
				stEnd := stStart + uint64(stSz)
				for si := range recentStores {
					rs := &recentStores[si]
					if !rs.valid {
						continue
					}
					if rs.base != nd.arg0 {
						rs.valid = false
						continue
					}
					rStart := uint64(rs.off)
					rEnd := rStart + uint64(rs.sz)
					if !(stEnd <= rStart || rEnd <= stStart) {
						rs.valid = false
					}
				}
				if nd.sub&irMemFlagMask == 0 && (stSub == irMemI32 || stSub == irMemI64 || stSub == irMemF32 || stSub == irMemF64) {
					vTyp := f.nodes[nd.arg1].typ
					if (stSub == irMemI32 && vTyp == mtI32) || (stSub == irMemI64 && vTyp == mtI64) ||
						(stSub == irMemF32 && vTyp == mtF32) || (stSub == irMemF64 && vTyp == mtF64) {
						recentStores[1] = recentStores[0]
						recentStores[0] = shortStore{
							valid: true, sub: stSub, typ: vTyp,
							base: nd.arg0, off: nd.imm32, sz: stSz,
							val: nd.arg1, nodeIdx: nIdx,
						}
					}
				}
				continue
			case irGlobalSet:
				nd.arg0 = resolve(nd.arg0)
				blkGlobals[nd.imm32] = nd.arg0
				continue
			case irParam, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
				continue
			case irGlobalGet:
				if prev, ok := blkGlobals[nd.imm32]; ok && f.nodes[prev].typ == nd.typ {
					repl[nid] = prev
					nd.dead = true
					anyChanged = true
					continue
				}
				blkGlobals[nd.imm32] = nid
				continue
			case irLoad:
				nd.arg0 = resolve(nd.arg0)
				if nd.sub&irMemFlagMask == 0 {
					for si := range recentStores {
						rs := &recentStores[si]
						if rs.valid && nIdx-rs.nodeIdx <= 6 && rs.sub == nd.sub && rs.typ == nd.typ && rs.base == nd.arg0 && rs.off == nd.imm32 {
							repl[nid] = rs.val
							nd.dead = true
							anyChanged = true
							break
						}
					}
					if nd.dead {
						continue
					}
				}
				lk := loadKey{sub: nd.sub, typ: nd.typ, base: nd.arg0, off: nd.imm32}
				if prev, ok := blkLoads[lk]; ok {
					repl[nid] = prev
					nd.dead = true
					anyChanged = true
					continue
				}
				blkLoads[lk] = nid
				continue
			case irCopy:
				nd.arg0 = resolve(nd.arg0)
				repl[nid] = nd.arg0
				nd.dead = true
				anyChanged = true
				continue
			case irHostBase, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt,
				irI64Clz, irI64Ctz, irI64Popcnt,
				irF32Abs, irF32Neg, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Sqrt,
				irF64Abs, irF64Neg, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Sqrt,
				irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
				irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
				irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
				irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
				irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
				irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
				irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
				irF32DemoteF64, irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
				irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64:
				nd.arg0 = resolve(nd.arg0)
			default:
				nd.arg0 = resolve(nd.arg0)
				if nd.arg1 != railIRNoVal {
					nd.arg1 = resolve(nd.arg1)
				}
			}

			if nd.op == irSelect {
				if nd.arg0 == nd.arg1 {
					repl[nid] = nd.arg0
					nd.dead = true
					anyChanged = true
					continue
				}
				if cNd := &f.nodes[nd.arg2]; cNd.op == irConstI32 {
					if uint32(cNd.imm64) != 0 {
						repl[nid] = nd.arg0
					} else {
						repl[nid] = nd.arg1
					}
					nd.dead = true
					anyChanged = true
					continue
				}
			} else if nd.arg1 != railIRNoVal && (nd.typ == mtI32 || nd.typ == mtI64) {
				is64 := nd.typ == mtI64
				aNd := &f.nodes[nd.arg0]
				bNd := &f.nodes[nd.arg1]
				if isCommutative(nd.op) && aNd.op.isConst() && !bNd.op.isConst() {
					nd.arg0, nd.arg1 = nd.arg1, nd.arg0
					aNd, bNd = bNd, aNd
				}
				simplified := false
				if bNd.op == irConstI32 || bNd.op == irConstI64 {
					imm := bNd.imm64
					if !is64 {
						imm = uint64(uint32(imm))
					}
					switch nd.op {
					case irI32Add, irI64Add, irI32Sub, irI64Sub, irI32Or, irI64Or, irI32Xor, irI64Xor:
						if imm == 0 {
							repl[nid] = nd.arg0
							nd.dead = true
							simplified = true
						}
					case irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr:
						if (imm & 31) == 0 {
							repl[nid] = nd.arg0
							nd.dead = true
							simplified = true
						}
					case irI64Shl, irI64ShrS, irI64ShrU, irI64Rotl, irI64Rotr:
						if (imm & 63) == 0 {
							repl[nid] = nd.arg0
							nd.dead = true
							simplified = true
						}
					case irI32Mul, irI64Mul:
						if imm == 1 {
							repl[nid] = nd.arg0
							nd.dead = true
							simplified = true
						} else if imm == 0 {
							if z := makeZeroConst(bid, nd.typ); z != railIRNoVal {
								repl[nid] = z
								nd.dead = true
								simplified = true
							}
						}
					case irI32And:
						if imm == 0xFFFF_FFFF {
							repl[nid] = nd.arg0
							nd.dead = true
							simplified = true
						} else if imm == 0 {
							if z := makeZeroConst(bid, mtI32); z != railIRNoVal {
								repl[nid] = z
								nd.dead = true
								simplified = true
							}
						}
					case irI64And:
						if imm == ^uint64(0) {
							repl[nid] = nd.arg0
							nd.dead = true
							simplified = true
						} else if imm == 0 {
							if z := makeZeroConst(bid, mtI64); z != railIRNoVal {
								repl[nid] = z
								nd.dead = true
								simplified = true
							}
						}
					}
				} else if nd.arg0 == nd.arg1 {
					switch nd.op {
					case irI32And, irI64And, irI32Or, irI64Or:
						repl[nid] = nd.arg0
						nd.dead = true
						simplified = true
					case irI32Sub, irI64Sub, irI32Xor, irI64Xor:
						if z := makeZeroConst(bid, nd.typ); z != railIRNoVal {
							repl[nid] = z
							nd.dead = true
							simplified = true
						}
					}
				}
				if simplified {
					anyChanged = true
					continue
				}
			}

			if nd.op.isPure() && !nd.op.isCompare() && nd.op != irPhi && nd.op != irParam {
				a0, a1, a2 := nd.arg0, nd.arg1, nd.arg2
				if isCommutative(nd.op) && a0 > a1 {
					a0, a1 = a1, a0
				}
				if nd.op != irSelect {
					a2 = railIRNoVal
				}
				pk := pureKey{op: nd.op, typ: nd.typ, a0: a0, a1: a1, a2: a2, imm32: nd.imm32}
				if prev, ok := blkPure[pk]; ok {
					repl[nid] = prev
					nd.dead = true
					anyChanged = true
					continue
				}
				blkPure[pk] = nid
			}
		}
		if b.termCond != railIRNoVal {
			b.termCond = resolve(b.termCond)
		}
	}

	if anyChanged {
		for pi := range f.phis {
			p := &f.phis[pi]
			if f.nodes[p.valID].dead {
				continue
			}
			for i := uint16(0); i < p.inCount; i++ {
				inp := &f.phiInputs[p.inStart+uint32(i)]
				inp.val = resolve(inp.val)
			}
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				b.termCond = resolve(b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for i := uint16(0); i < nd.arg1; i++ {
						f.extraArgs[nd.arg0+i] = resolve(f.extraArgs[nd.arg0+i])
					}
				case irSelect, irMemCopy, irMemFill:
					nd.arg0 = resolve(nd.arg0)
					nd.arg1 = resolve(nd.arg1)
					nd.arg2 = resolve(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
				case irLoad, irGlobalSet, irCopy, irHostBase, irSpillGap:
					nd.arg0 = resolve(nd.arg0)
				case irStore:
					nd.arg0 = resolve(nd.arg0)
					nd.arg1 = resolve(nd.arg1)
				default:
					nd.arg0 = resolve(nd.arg0)
					if nd.arg1 != railIRNoVal {
						nd.arg1 = resolve(nd.arg1)
					}
				}
			}
		}
	}
}

func (f *irFunc) runDCE() {
	n := len(f.nodes)
	live := make([]bool, n)
	work := make([]uint16, 0, n/2)
	mark := func(v uint16) {
		if v == railIRNoVal || int(v) >= n || live[v] {
			return
		}
		live[v] = true
		work = append(work, v)
	}

	// Mark all roots in reachable blocks.
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.termCond != railIRNoVal {
			mark(b.termCond)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if !nd.op.isPure() && nd.op != irLoad && nd.op != irGlobalGet && nd.op != irMemSize {
				mark(nid)
			} else if nd.op == irLoad {
				// Linear-memory loads may trap OOB; keep them live for exact trap semantics.
				mark(nid)
			}
		}
	}

	for len(work) > 0 {
		v := work[len(work)-1]
		work = work[:len(work)-1]
		nd := &f.nodes[v]
		switch nd.op {
		case irPhi:
			p := &f.phis[nd.arg0]
			for i := uint16(0); i < p.inCount; i++ {
				mark(f.phiInputs[p.inStart+uint32(i)].val)
			}
		case irCall, irCallIndirect:
			for i := uint16(0); i < nd.arg1; i++ {
				mark(f.extraArgs[nd.arg0+i])
			}
		case irSelect, irMemCopy, irMemFill:
			mark(nd.arg0)
			mark(nd.arg1)
			mark(nd.arg2)
		case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
		case irLoad:
			mark(nd.arg0)
			if nd.sub&irMemConstBaseFlag != 0 {
				mark(nd.arg2)
			}
		case irStore:
			mark(nd.arg0)
			mark(nd.arg1)
			if nd.sub&irMemConstBaseFlag != 0 {
				mark(nd.arg2)
			}
		case irCopy, irHostBase, irGlobalSet, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt,
			irI64Clz, irI64Ctz, irI64Popcnt,
			irF32Abs, irF32Neg, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Sqrt,
			irF64Abs, irF64Neg, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Sqrt,
			irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
			irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
			irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
			irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
			irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
			irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
			irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
			irF32DemoteF64, irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
			irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64:
			mark(nd.arg0)
		default:
			mark(nd.arg0)
			mark(nd.arg1)
		}
	}

	for i := range f.nodes {
		nd := &f.nodes[i]
		nd.dead = !live[i]
		if nd.op.isConst() {
			nd.remat = true
		}
	}

	// Mark multi-word i64 constants and non-zero float constants used inside
	// loops (or >= 2 times) as register-allocatable (remat=false) so LICM hoists
	// them out of loops instead of emitting 4x MOVZ/MOVK per iteration!
	constUses := make([]uint16, n)
	constInLoop := make([]bool, n)
	countUse := func(v uint16, inLoop bool) {
		if v == railIRNoVal || int(v) >= n || !f.nodes[v].op.isConst() {
			return
		}
		constUses[v]++
		if inLoop {
			constInLoop[v] = true
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		inLoop := b.loopDepth > 0
		if b.termCond != railIRNoVal {
			countUse(b.termCond, inLoop)
		}
		for _, nid := range b.phis {
			if f.nodes[nid].dead {
				continue
			}
			p := &f.phis[f.nodes[nid].arg0]
			for i := uint16(0); i < p.inCount; i++ {
				inp := f.phiInputs[p.inStart+uint32(i)]
				if inp.pred != railIRNoBlock {
					countUse(inp.val, f.blocks[inp.pred].loopDepth > 0)
				}
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for i := uint16(0); i < nd.arg1; i++ {
					countUse(f.extraArgs[nd.arg0+i], inLoop)
				}
			case irSelect, irMemCopy, irMemFill:
				countUse(nd.arg0, inLoop)
				countUse(nd.arg1, inLoop)
				countUse(nd.arg2, inLoop)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
			default:
				countUse(nd.arg0, inLoop)
				if nd.arg1 != railIRNoVal && nd.op != irLoad && nd.op != irGlobalSet && nd.op != irSpillGap {
					countUse(nd.arg1, inLoop)
				}
				if (nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0 {
					countUse(nd.arg2, inLoop)
				}
			}
		}
	}
	for i := range f.nodes {
		nd := &f.nodes[i]
		if nd.dead || !nd.op.isConst() {
			continue
		}
		if !constInLoop[i] && constUses[i] < 2 {
			continue
		}
		switch nd.op {
		case irConstI64:
			// Multi-word 64-bit constant (needs >= 2 MOVZ/MOVK insns): hoist & allocate,
			// EXCEPT 0xFFFFFFFF / single-bit / contiguous bitmasks which fold into AND/ORR/EOR imm!
			v := nd.imm64
			if v > 0xFFFF && ^v > 0xFFFF && v != 0xFFFFFFFF && (v&(v+1)) != 0 && (v&(v-1)) != 0 {
				nd.remat = false
			}
		case irConstF32:
			if (nd.imm64 & 0x7FFFFFFF) != 0 {
				nd.remat = false
			}
		case irConstF64:
			if (nd.imm64 & 0x7FFFFFFFFFFFFFFF) != 0 {
				nd.remat = false
			}
		}
	}
}

func (f *irFunc) runLICM(guardMode bool) {
	// Map block ID -> RPO index for dominance/preheader checks.
	rpoIdx := make([]int, len(f.blocks))
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}

	// Compute exact immediate dominators (Cooper-Harvey-Kennedy over RPO).
	if cap(f.raIdom) < len(f.blocks) {
		f.raIdom = make([]int, len(f.blocks))
	} else {
		f.raIdom = f.raIdom[:len(f.blocks)]
	}
	idom := f.raIdom
	for i := range idom {
		idom[i] = -1
	}
	if len(f.rpo) > 0 {
		idom[f.rpo[0]] = int(f.rpo[0])
		intersect := func(b1, b2 int) int {
			for b1 != b2 {
				for rpoIdx[b1] > rpoIdx[b2] {
					b1 = idom[b1]
				}
				for rpoIdx[b2] > rpoIdx[b1] {
					b2 = idom[b2]
				}
			}
			return b1
		}
		for {
			changed := false
			for _, bid := range f.rpo[1:] {
				newIDom := -1
				for _, p := range f.blocks[bid].preds {
					if rpoIdx[p] >= 0 && idom[p] >= 0 {
						if newIDom < 0 {
							newIDom = int(p)
						} else {
							newIDom = intersect(int(p), newIDom)
						}
					}
				}
				if newIDom >= 0 && idom[bid] != newIDom {
					idom[bid] = newIDom
					changed = true
				}
			}
			if !changed {
				break
			}
		}
	}
	dominates := func(a, b uint16) bool {
		cur := int(b)
		for cur >= 0 {
			if cur == int(a) {
				return true
			}
			nxt := idom[cur]
			if nxt == cur {
				break
			}
			cur = nxt
		}
		return false
	}

	// Compute alwaysTraps: blocks that can only reach irTermTrap (including
	// multi-block panic/abort diamonds).
	alwaysTraps := make([]bool, len(f.blocks))
	for ri := len(f.rpo) - 1; ri >= 0; ri-- {
		bid := f.rpo[ri]
		b := &f.blocks[bid]
		switch b.term {
		case irTermTrap:
			alwaysTraps[bid] = true
		case irTermJump:
			if b.succ0 != railIRNoBlock && alwaysTraps[b.succ0] {
				alwaysTraps[bid] = true
			}
		case irTermBranch:
			if b.succ0 != railIRNoBlock && b.succ1 != railIRNoBlock && alwaysTraps[b.succ0] && alwaysTraps[b.succ1] {
				alwaysTraps[bid] = true
			}
		}
	}

	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr || hdr.loopEndBlk == railIRNoBlock {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		endRPO := hdrRPO
		for _, p := range hdr.preds {
			if rpoIdx[p] > endRPO {
				endRPO = rpoIdx[p]
			}
		}
		if hdr.loopEndBlk != railIRNoBlock && rpoIdx[hdr.loopEndBlk] > endRPO {
			endRPO = rpoIdx[hdr.loopEndBlk]
		}
		if hdrRPO <= 0 {
			continue
		}
		// Find unique preheader (single predecessor before hdrRPO).
		var preID uint16 = railIRNoBlock
		preCount := 0
		for _, p := range hdr.preds {
			if rpoIdx[p] >= 0 && rpoIdx[p] < hdrRPO {
				preID = p
				preCount++
			}
		}
		if preCount != 1 || preID == railIRNoBlock {
			continue
		}
		// Check if loop body has any store, call, or global.set.
		type loopStoreInfo struct {
			base uint16
			off  uint32
			sz   uint32
		}
		var loopStores [8]loopStoreInfo
		loopStoreCount := 0
		loopHasUnknownStore := false
		loopHasCall := false
		var loopWrittenGlobals uint64 // bitmask for globals 0..63
		loopWritesHighGlobal := false
		for ri := hdrRPO; ri <= endRPO; ri++ {
			bid := f.rpo[ri]
			b := &f.blocks[bid]
			if alwaysTraps[bid] {
				continue
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irCall || nd.op == irCallIndirect {
					loopHasCall = true
				} else if nd.op == irStore {
					if loopStoreCount < len(loopStores) {
						loopStores[loopStoreCount] = loopStoreInfo{
							base: nd.arg0,
							off:  nd.imm32,
							sz:   uint32(irMemSizeBytes(nd.sub &^ irMemFlagMask)),
						}
						loopStoreCount++
					} else {
						loopHasUnknownStore = true
					}
				} else if nd.op == irMemCopy || nd.op == irMemFill {
					loopHasUnknownStore = true
				} else if nd.op == irGlobalSet {
					if nd.imm32 < 64 {
						loopWrittenGlobals |= 1 << nd.imm32
					} else {
						loopWritesHighGlobal = true
					}
				}
			}
		}
		loadUnaliased := func(ld *irNode) bool {
			if loopHasCall || loopHasUnknownStore {
				return false
			}
			if loopStoreCount == 0 {
				return true
			}
			ldStart := uint64(ld.imm32)
			ldEnd := ldStart + uint64(irMemSizeBytes(ld.sub&^irMemFlagMask))
			for i := 0; i < loopStoreCount; i++ {
				st := loopStores[i]
				if st.base != ld.arg0 {
					return false
				}
				stStart := uint64(st.off)
				stEnd := stStart + uint64(st.sz)
				if !(stEnd <= ldStart || ldEnd <= stStart) {
					return false
				}
			}
			return true
		}
		isInvariant := func(v uint16) bool {
			if v == railIRNoVal {
				return true
			}
			defBlk := f.nodes[v].block
			return defBlk != hdrID && dominates(defBlk, preID)
		}

		// Hoist invariant pure ops, non-remat constants, and (if read-only loop) invariant loads from hdrID.
		// Hoisting from hdrID alone guarantees unconditional first-iteration execution
		// (5-part LICM safety without speculating past any branch or trap!).
		kept := hdr.nodes[:0]
		sawEffectOrTrap := false
		for _, nid := range hdr.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			canHoist := false
			if nd.op.isConst() && !nd.remat {
				canHoist = true
			} else if nd.op.isPure() && nd.op != irPhi && nd.op != irParam && !nd.op.isConst() {
				switch nd.op {
				case irSelect:
					canHoist = isInvariant(nd.arg0) && isInvariant(nd.arg1) && isInvariant(nd.arg2)
				default:
					if nd.arg1 == railIRNoVal || nd.op == irI32Eqz || nd.op == irI64Eqz {
						canHoist = isInvariant(nd.arg0)
					} else {
						canHoist = isInvariant(nd.arg0) && isInvariant(nd.arg1)
					}
				}
			} else if nd.op == irLoad && !sawEffectOrTrap && loadUnaliased(nd) {
				canHoist = isInvariant(nd.arg0)
			} else if nd.op == irGlobalGet && !loopHasCall {
				if nd.imm32 < 64 {
					canHoist = (loopWrittenGlobals & (1 << nd.imm32)) == 0
				} else {
					canHoist = !loopWritesHighGlobal
				}
			}
			if canHoist {
				nd.block = preID
				f.blocks[preID].nodes = append(f.blocks[preID].nodes, nid)
				continue
			}
			if !nd.op.isPure() {
				sawEffectOrTrap = true
			}
			kept = append(kept, nid)
		}
		hdr.nodes = kept
		// Also hoist non-remat constants from all inner blocks dominated by hdrID
		// to preID (constants are pure and never trap; avoid hoisting arbitrary
		// cold-arm pure ops that extend live ranges and inflate loop pressure).
		for ri := hdrRPO + 1; ri <= endRPO; ri++ {
			bid := f.rpo[ri]
			b := &f.blocks[bid]
			if b.loopDepth < hdr.loopDepth || !dominates(hdrID, bid) {
				continue
			}
			bk := b.nodes[:0]
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if !nd.dead && nd.op.isConst() && !nd.remat {
					nd.block = preID
					f.blocks[preID].nodes = append(f.blocks[preID].nodes, nid)
					continue
				}
				bk = append(bk, nid)
			}
			b.nodes = bk
		}
		// Hoist loop-invariant host base addresses (X26 + UXTW(addr)) and static table
		// bases (X26 + offset) ONLY in call-free loops (a call may execute memory.grow
		// and relocate X26!).
		if false && guardMode && !loopHasCall && f.blocks[preID].term == irTermJump {
			baseUses := make(map[uint16]int)
			for ri := hdrRPO; ri <= endRPO; ri++ {
				bid := f.rpo[ri]
				b := &f.blocks[bid]
				if b.loopDepth < hdr.loopDepth || !dominates(hdrID, bid) {
					continue
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.sub&irMemHostBaseFlag != 0 {
						continue
					}
					if nd.imm32 == 0 || !isInvariant(nd.arg0) || f.nodes[nd.arg0].op.isConst() {
						continue
					}
					sz := uint32(irMemSizeBytes(nd.sub &^ irMemFlagMask))
					if nd.imm32%sz == 0 && nd.imm32/sz <= 4095 {
						baseUses[nd.arg0]++
					}
				}
			}
			hoistedBase := make(map[uint16]uint16)
			hoistCount := 0
			for addrV, cnt := range baseUses {
				if cnt >= 2 && hoistCount < 4 && len(f.nodes) < railIRMaxNodes-1 {
					hbID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irHostBase, typ: mtI64, arg0: addrV, arg1: railIRNoVal,
						block: preID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					f.blocks[preID].nodes = append(f.blocks[preID].nodes, hbID)
					hoistedBase[addrV] = hbID
					hoistCount++
				}
			}
			if hoistCount > 0 {
				for ri := hdrRPO; ri <= endRPO; ri++ {
					bid := f.rpo[ri]
					b := &f.blocks[bid]
					if b.loopDepth < hdr.loopDepth || !dominates(hdrID, bid) {
						continue
					}
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.sub&irMemFlagMask != 0 || nd.imm32 == 0 {
							continue
						}
						if hbID, ok := hoistedBase[nd.arg0]; ok {
							sz := uint32(irMemSizeBytes(nd.sub &^ irMemFlagMask))
							if nd.imm32%sz == 0 && nd.imm32/sz <= 4095 {
								nd.arg0 = hbID
								nd.sub |= irMemHostBaseFlag
							}
						}
					}
				}
			}
			// Hoist static table bases X_table = X26 + uint64(offset) for loads/stores
			// with unencodable or large constant offsets (collapsing 5 insns -> 1 LDR/STR!).
			constOffUses := make(map[uint32]int)
			for ri := hdrRPO; ri <= endRPO; ri++ {
				bid := f.rpo[ri]
				b := &f.blocks[bid]
				if b.loopDepth < hdr.loopDepth || !dominates(hdrID, bid) {
					continue
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.sub&irMemFlagMask != 0 || nd.imm32 == 0 {
						continue
					}
					if f.nodes[nd.arg0].op.isConst() {
						continue
					}
					sz := uint32(irMemSizeBytes(nd.sub &^ irMemFlagMask))
					if nd.imm32 > 4095 || nd.imm32%sz != 0 || nd.imm32/sz > 4095 {
						constOffUses[nd.imm32]++
					}
				}
			}
			hoistedConst := make(map[uint32]uint16)
			constCount := 0
			for off, cnt := range constOffUses {
				if cnt >= 1 && constCount < 4 && len(f.nodes) < railIRMaxNodes-1 {
					cbID := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irHostConstBase, typ: mtI64, arg0: railIRNoVal, arg1: railIRNoVal, imm32: off,
						block: preID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					f.blocks[preID].nodes = append(f.blocks[preID].nodes, cbID)
					hoistedConst[off] = cbID
					constCount++
				}
			}
			if constCount > 0 {
				for ri := hdrRPO; ri <= endRPO; ri++ {
					bid := f.rpo[ri]
					b := &f.blocks[bid]
					if b.loopDepth < hdr.loopDepth || !dominates(hdrID, bid) {
						continue
					}
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if nd.dead || (nd.op != irLoad && nd.op != irStore) || nd.sub&irMemFlagMask != 0 || nd.imm32 == 0 {
							continue
						}
						if f.nodes[nd.arg0].op.isConst() {
							continue
						}
						if cbID, ok := hoistedConst[nd.imm32]; ok {
							nd.arg2 = cbID
							nd.sub |= irMemConstBaseFlag
						}
					}
				}
			}
		}
	}
}

// splitCallFreeLoopExits inserts an irCopy at the unique exit block of any
// call-free loop (in a function that has calls elsewhere) for loop-defined
// values that are used outside the loop. This breaks their live ranges at the
// loop exit so they stay in caller-saved registers inside the hot loop instead
// of being forced into the small callee-saved pool or spilled!
func (f *irFunc) splitCallFreeLoopExits() {
	if !f.hasAnyCall {
		return
	}
	rpoIdx := make([]int, len(f.blocks))
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}
	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		endRPO := hdrRPO
		for _, p := range hdr.preds {
			if rpoIdx[p] > endRPO {
				endRPO = rpoIdx[p]
			}
		}
		if hdr.loopEndBlk != railIRNoBlock && rpoIdx[hdr.loopEndBlk] > endRPO {
			endRPO = rpoIdx[hdr.loopEndBlk]
		}
		if hdrRPO <= 0 {
			continue
		}
		// Check if loop body is call-free and find its unique exit block.
		hasCall := false
		var exitBlk uint16 = railIRNoBlock
		multiExit := false
		checkSucc := func(s uint16) {
			if s == railIRNoBlock || rpoIdx[s] < 0 {
				return
			}
			sr := rpoIdx[s]
			if sr < hdrRPO || sr > endRPO {
				if exitBlk == railIRNoBlock {
					exitBlk = s
				} else if exitBlk != s {
					multiExit = true
				}
			}
		}
		for ri := hdrRPO; ri <= endRPO; ri++ {
			b := &f.blocks[f.rpo[ri]]
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if !nd.dead && (nd.op == irCall || nd.op == irCallIndirect) {
					hasCall = true
					break
				}
			}
			if hasCall {
				break
			}
			switch b.term {
			case irTermJump:
				checkSucc(b.succ0)
			case irTermBranch:
				checkSucc(b.succ0)
				checkSucc(b.succ1)
			case irTermBrTable:
				checkSucc(b.succ0)
				for k := uint32(0); k < b.tableCount; k++ {
					checkSucc(f.tableTargets[b.tableStart+k])
				}
			}
		}
		if hasCall || multiExit || exitBlk == railIRNoBlock {
			continue
		}
		// Verify exitBlk's predecessors are ALL inside [hdrRPO..endRPO] so exitBlk dominates all post-loop uses!
		eb := &f.blocks[exitBlk]
		allFromLoop := true
		for _, p := range eb.preds {
			if rpoIdx[p] >= 0 && (rpoIdx[p] < hdrRPO || rpoIdx[p] > endRPO) {
				allFromLoop = false
				break
			}
		}
		if !allFromLoop {
			continue
		}
		// Part A: If the call-free loop has a unique preheader `preID`, split any
		// loop-invariant value (defined before hdrRPO) that is used >= 2 times
		// inside the loop into a preheader irCopy, so it gets a caller-saved reg
		// inside the loop even if its outer live range crosses a call!
		var preID uint16 = railIRNoBlock
		preCount := 0
		for _, p := range hdr.preds {
			if rpoIdx[p] >= 0 && rpoIdx[p] < hdrRPO {
				preID = p
				preCount++
			}
		}
		if preCount == 1 && preID != railIRNoBlock && f.blocks[preID].term == irTermJump {
			inLoopUses := make(map[uint16]int)
			countInv := func(v uint16) {
				if v == railIRNoVal || int(v) >= len(f.nodes) {
					return
				}
				nd := &f.nodes[v]
				if nd.dead || (nd.op.isConst() && nd.remat) || !nd.op.hasResult() {
					return
				}
				if nd.block == 0 || nd.block == preID {
					inLoopUses[v]++
				}
			}
			for ri := hdrRPO; ri <= endRPO; ri++ {
				b := &f.blocks[f.rpo[ri]]
				if b.termCond != railIRNoVal {
					countInv(b.termCond)
				}
				for _, nid := range b.nodes {
					nd := &f.nodes[nid]
					if nd.dead || nd.op.isConst() {
						continue
					}
					switch nd.op {
					case irCall, irCallIndirect:
						for i := uint16(0); i < nd.arg1; i++ {
							countInv(f.extraArgs[nd.arg0+i])
						}
					case irSelect, irMemCopy, irMemFill:
						countInv(nd.arg0)
						countInv(nd.arg1)
						countInv(nd.arg2)
					case irParam, irGlobalGet, irMemSize, irReloadGap, irUnreachable, irNop:
					default:
						countInv(nd.arg0)
						if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irLoad && nd.op != irGlobalSet {
							countInv(nd.arg1)
						}
					}
				}
			}
			invCopy := make(map[uint16]uint16)
			for v, cnt := range inLoopUses {
				if cnt >= 2 && len(f.nodes) < railIRMaxNodes-1 {
					cid := uint16(len(f.nodes))
					f.nodes = append(f.nodes, irNode{
						op: irCopy, typ: f.nodes[v].typ, arg0: v, arg1: railIRNoVal,
						block: preID, physReg: regNone, homeSlot: railIRNoSlot,
					})
					f.blocks[preID].nodes = append(f.blocks[preID].nodes, cid)
					invCopy[v] = cid
				}
			}
			if len(invCopy) > 0 {
				remapInv := func(v *uint16) {
					if c, ok := invCopy[*v]; ok {
						*v = c
					}
				}
				for ri := hdrRPO; ri <= endRPO; ri++ {
					b := &f.blocks[f.rpo[ri]]
					if b.termCond != railIRNoVal {
						remapInv(&b.termCond)
					}
					for _, nid := range b.nodes {
						nd := &f.nodes[nid]
						if nd.dead || nd.op.isConst() {
							continue
						}
						switch nd.op {
						case irCall, irCallIndirect:
							for i := uint16(0); i < nd.arg1; i++ {
								remapInv(&f.extraArgs[nd.arg0+i])
							}
						case irSelect, irMemCopy, irMemFill:
							remapInv(&nd.arg0)
							remapInv(&nd.arg1)
							remapInv(&nd.arg2)
						case irParam, irGlobalGet, irMemSize, irReloadGap, irUnreachable, irNop:
						default:
							remapInv(&nd.arg0)
							if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irLoad && nd.op != irGlobalSet {
								remapInv(&nd.arg1)
							}
						}
					}
				}
			}
		}

		// Part B: Collect loop-header Phis and loop-body defs that are used outside [hdrRPO..endRPO].
		inLoopDef := make(map[uint16]uint16) // oldVal -> newCopyVal
		needCopy := make([]uint16, 0, 16)
		markOutsideUse := func(v uint16) {
			if v == railIRNoVal || int(v) >= len(f.nodes) {
				return
			}
			nd := &f.nodes[v]
			if nd.dead || nd.op.isConst() || !nd.op.hasResult() {
				return
			}
			dr := rpoIdx[nd.block]
			if dr >= hdrRPO && dr <= endRPO {
				if _, ok := inLoopDef[v]; !ok {
					inLoopDef[v] = railIRNoVal
					needCopy = append(needCopy, v)
				}
			}
		}
		for ri, bid := range f.rpo {
			if ri >= hdrRPO && ri <= endRPO {
				continue
			}
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				markOutsideUse(b.termCond)
			}
			for _, nid := range b.phis {
				if f.nodes[nid].dead {
					continue
				}
				p := &f.phis[f.nodes[nid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					inp := f.phiInputs[p.inStart+uint32(i)]
					if inp.pred != railIRNoBlock && (rpoIdx[inp.pred] < hdrRPO || rpoIdx[inp.pred] > endRPO) {
						markOutsideUse(inp.val)
					}
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for i := uint16(0); i < nd.arg1; i++ {
						markOutsideUse(f.extraArgs[nd.arg0+i])
					}
				case irSelect, irMemCopy, irMemFill:
					markOutsideUse(nd.arg0)
					markOutsideUse(nd.arg1)
					markOutsideUse(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irReloadGap, irUnreachable, irNop:
				default:
					markOutsideUse(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irLoad && nd.op != irGlobalSet {
						markOutsideUse(nd.arg1)
					}
				}
			}
		}
		if len(needCopy) == 0 || len(f.nodes)+len(needCopy) >= railIRMaxNodes {
			continue
		}
		// Insert irCopy nodes at the beginning of exitBlk.nodes.
		copies := make([]uint16, 0, len(needCopy))
		for _, v := range needCopy {
			cid := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irCopy, typ: f.nodes[v].typ, arg0: v, arg1: railIRNoVal,
				block: exitBlk, physReg: regNone, homeSlot: railIRNoSlot,
			})
			inLoopDef[v] = cid
			copies = append(copies, cid)
		}
		eb.nodes = append(copies, eb.nodes...)
		// Rewrite all outside uses of v to inLoopDef[v].
		remap := func(v *uint16) {
			if c, ok := inLoopDef[*v]; ok && c != railIRNoVal {
				*v = c
			}
		}
		for ri, bid := range f.rpo {
			if ri >= hdrRPO && ri <= endRPO {
				continue
			}
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				remap(&b.termCond)
			}
			for _, nid := range b.phis {
				if f.nodes[nid].dead {
					continue
				}
				p := &f.phis[f.nodes[nid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					inp := &f.phiInputs[p.inStart+uint32(i)]
					if inp.pred != railIRNoBlock && (rpoIdx[inp.pred] < hdrRPO || rpoIdx[inp.pred] > endRPO) {
						remap(&inp.val)
					}
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() || (bid == exitBlk && nd.op == irCopy && inLoopDef[nd.arg0] == nid) {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for i := uint16(0); i < nd.arg1; i++ {
						remap(&f.extraArgs[nd.arg0+i])
					}
				case irSelect, irMemCopy, irMemFill:
					remap(&nd.arg0)
					remap(&nd.arg1)
					remap(&nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
				default:
					remap(&nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irLoad && nd.op != irGlobalSet {
						remap(&nd.arg1)
					}
					if (nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0 {
						remap(&nd.arg2)
					}
				}
			}
		}
	}
}

// splitOuterLoopGaps implements Switchyard Section 2.3 outer-loop use-gap
// lending (LiveIn(L) \ UsedIn(L)): when a loop L has high register pressure
// and outer values are live across L with zero uses inside L, spill them once
// in L's dominating preheader (irSpillGap) and reload them once at L's
// dominating exit block (irReloadGap), freeing their registers for L's body.
func (f *irFunc) splitOuterLoopGaps() {
	nBlocks := len(f.blocks)
	if nBlocks < 4 || len(f.rpo) < 4 {
		return
	}
	rpoIdx := make([]int, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}
	reach := make([]bool, nBlocks)
	notDom := make([]bool, nBlocks)
	bfsQ := make([]uint16, 0, nBlocks)

	for _, hdrID := range f.rpo {
		hdr := &f.blocks[hdrID]
		if !hdr.isLoopHdr {
			continue
		}
		hdrRPO := rpoIdx[hdrID]
		if hdrRPO <= 0 {
			continue
		}
		endRPO := hdrRPO
		var preID uint16 = railIRNoBlock
		preCount := 0
		for _, p := range hdr.preds {
			pr := rpoIdx[p]
			if pr < 0 {
				continue
			}
			if pr >= hdrRPO {
				if pr > endRPO {
					endRPO = pr
				}
			} else {
				preID = p
				preCount++
			}
		}
		if hdr.loopEndBlk != railIRNoBlock && rpoIdx[hdr.loopEndBlk] > endRPO {
			endRPO = rpoIdx[hdr.loopEndBlk]
		}
		if preCount != 1 || preID == railIRNoBlock || f.blocks[preID].term != irTermJump {
			continue
		}
		clear(notDom)
		bfsQ = bfsQ[:0]
		if hdrID != 0 {
			notDom[0] = true
			bfsQ = append(bfsQ, 0)
		}
		for qi := 0; qi < len(bfsQ); qi++ {
			b := &f.blocks[bfsQ[qi]]
			pushS := func(s uint16) {
				if s != railIRNoBlock && s != hdrID && rpoIdx[s] >= 0 && !notDom[s] {
					notDom[s] = true
					bfsQ = append(bfsQ, s)
				}
			}
			switch b.term {
			case irTermJump:
				pushS(b.succ0)
			case irTermBranch:
				pushS(b.succ0)
				pushS(b.succ1)
			case irTermBrTable:
				pushS(b.succ0)
				for k := uint32(0); k < b.tableCount; k++ {
					pushS(f.tableTargets[b.tableStart+k])
				}
			}
		}
		var exitBlk uint16 = railIRNoBlock
		badExit := false
		checkSucc := func(s uint16) {
			if s == railIRNoBlock || rpoIdx[s] < 0 {
				return
			}
			sr := rpoIdx[s]
			if sr < hdrRPO {
				badExit = true
			} else if sr > endRPO || notDom[s] {
				if exitBlk == railIRNoBlock {
					exitBlk = s
				} else if exitBlk != s {
					badExit = true
				}
			}
		}
		for ri := hdrRPO; ri <= endRPO && !badExit; ri++ {
			bid := f.rpo[ri]
			if notDom[bid] {
				continue
			}
			b := &f.blocks[bid]
			switch b.term {
			case irTermJump:
				checkSucc(b.succ0)
			case irTermBranch:
				checkSucc(b.succ0)
				checkSucc(b.succ1)
			case irTermBrTable:
				checkSucc(b.succ0)
				for k := uint32(0); k < b.tableCount; k++ {
					checkSucc(f.tableTargets[b.tableStart+k])
				}
			}
		}
		if badExit || exitBlk == railIRNoBlock {
			continue
		}
		eb := &f.blocks[exitBlk]
		validPreds := true
		for _, p := range eb.preds {
			pr := rpoIdx[p]
			if pr < 0 {
				continue
			}
			if pr < hdrRPO || pr > endRPO || notDom[p] {
				validPreds = false
				break
			}
		}
		if !validPreds {
			continue
		}

		clear(reach)
		bfsQ = bfsQ[:0]
		reach[exitBlk] = true
		bfsQ = append(bfsQ, exitBlk)
		for qi := 0; qi < len(bfsQ); qi++ {
			b := &f.blocks[bfsQ[qi]]
			pushS := func(s uint16) {
				if s != railIRNoBlock && rpoIdx[s] >= 0 && !reach[s] {
					reach[s] = true
					bfsQ = append(bfsQ, s)
				}
			}
			switch b.term {
			case irTermJump:
				pushS(b.succ0)
			case irTermBranch:
				pushS(b.succ0)
				pushS(b.succ1)
			case irTermBrTable:
				pushS(b.succ0)
				for k := uint32(0); k < b.tableCount; k++ {
					pushS(f.tableTargets[b.tableStart+k])
				}
			}
		}
		clear(notDom)
		bfsQ = bfsQ[:0]
		if exitBlk != 0 {
			notDom[0] = true
			bfsQ = append(bfsQ, 0)
		}
		for qi := 0; qi < len(bfsQ); qi++ {
			b := &f.blocks[bfsQ[qi]]
			pushS := func(s uint16) {
				if s != railIRNoBlock && s != exitBlk && rpoIdx[s] >= 0 && !notDom[s] {
					notDom[s] = true
					bfsQ = append(bfsQ, s)
				}
			}
			switch b.term {
			case irTermJump:
				pushS(b.succ0)
			case irTermBranch:
				pushS(b.succ0)
				pushS(b.succ1)
			case irTermBrTable:
				pushS(b.succ0)
				for k := uint32(0); k < b.tableCount; k++ {
					pushS(f.tableTargets[b.tableStart+k])
				}
			}
		}

		nNodes := len(f.nodes)
		inLoop := make([]bool, nNodes)
		usedOuter := make([]bool, nNodes)
		loopGPPhis, loopFPPhis := 0, 0
		usedOuterGP, usedOuterFP := 0, 0
		preRPO := rpoIdx[preID]
		markInLoop := func(v uint16) {
			if v == railIRNoVal || int(v) >= nNodes {
				return
			}
			inLoop[v] = true
			if !usedOuter[v] {
				nd := &f.nodes[v]
				if !nd.dead && !nd.op.isConst() && nd.op.hasResult() && rpoIdx[nd.block] >= 0 && rpoIdx[nd.block] <= preRPO {
					usedOuter[v] = true
					if nd.typ.isFloat() {
						usedOuterFP++
					} else {
						usedOuterGP++
					}
				}
			}
		}
		for ri := hdrRPO; ri <= endRPO; ri++ {
			b := &f.blocks[f.rpo[ri]]
			if b.termCond != railIRNoVal {
				markInLoop(b.termCond)
			}
			for _, nid := range b.phis {
				if f.nodes[nid].dead {
					continue
				}
				inLoop[nid] = true
				if ri == hdrRPO {
					if f.nodes[nid].typ.isFloat() {
						loopFPPhis++
					} else {
						loopGPPhis++
					}
				}
				p := &f.phis[f.nodes[nid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					markInLoop(f.phiInputs[p.inStart+uint32(i)].val)
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				if nd.op.hasResult() {
					inLoop[nid] = true
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for i := uint16(0); i < nd.arg1; i++ {
						markInLoop(f.extraArgs[nd.arg0+i])
					}
				case irSelect, irMemCopy, irMemFill:
					markInLoop(nd.arg0)
					markInLoop(nd.arg1)
					markInLoop(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
				case irLoad:
					markInLoop(nd.arg0)
				case irStore:
					markInLoop(nd.arg0)
					markInLoop(nd.arg1)
				default:
					markInLoop(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap {
						markInLoop(nd.arg1)
					}
				}
			}
		}

		cand := make([]bool, nNodes)
		blocked := make([]bool, nNodes)
		noteReachUse := func(u uint16, v uint16) {
			if v == railIRNoVal || int(v) >= nNodes || inLoop[v] {
				return
			}
			nd := &f.nodes[v]
			if nd.dead || nd.op.isConst() || !nd.op.hasResult() || nd.op == irHostConstBase {
				return
			}
			vr := rpoIdx[nd.block]
			if vr < 0 || vr > preRPO {
				return
			}
			if notDom[u] {
				blocked[v] = true
			} else {
				cand[v] = true
			}
		}
		for _, bid := range f.rpo {
			if !reach[bid] {
				continue
			}
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				noteReachUse(bid, b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for i := uint16(0); i < nd.arg1; i++ {
						noteReachUse(bid, f.extraArgs[nd.arg0+i])
					}
				case irSelect, irMemCopy, irMemFill:
					noteReachUse(bid, nd.arg0)
					noteReachUse(bid, nd.arg1)
					noteReachUse(bid, nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
				case irLoad:
					noteReachUse(bid, nd.arg0)
				case irStore:
					noteReachUse(bid, nd.arg0)
					noteReachUse(bid, nd.arg1)
				default:
					noteReachUse(bid, nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap {
						noteReachUse(bid, nd.arg1)
					}
				}
			}
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			for _, nid := range b.phis {
				if f.nodes[nid].dead {
					continue
				}
				p := &f.phis[f.nodes[nid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					inp := f.phiInputs[p.inStart+uint32(i)]
					if inp.pred != railIRNoBlock && reach[inp.pred] {
						noteReachUse(inp.pred, inp.val)
					}
				}
			}
		}

		var gpCands, fpCands []uint16
		for v := 0; v < nNodes; v++ {
			if cand[v] && !blocked[v] {
				if f.nodes[v].typ.isFloat() {
					fpCands = append(fpCands, uint16(v))
				} else {
					gpCands = append(gpCands, uint16(v))
				}
			}
		}
		var toSplit []uint16
		// On amd64 (11 allocatable GP, 14 allocatable FP), shed unused outer
		// values whenever simultaneous live values across L exceed 8 GP / 10 FP.
		if len(gpCands) > 0 && loopGPPhis+usedOuterGP+len(gpCands) > 8 {
			toSplit = append(toSplit, gpCands...)
		}
		if len(fpCands) > 0 && loopFPPhis+usedOuterFP+len(fpCands) > 10 {
			toSplit = append(toSplit, fpCands...)
		}
		if len(toSplit) == 0 {
			continue
		}
		if len(toSplit) > 32 {
			toSplit = toSplit[:32]
		}
		if len(f.nodes)+2*len(toSplit) >= railIRMaxNodes || f.numGapSlots+len(toSplit) > 256 {
			continue
		}

		remapVal := make(map[uint16]uint16, len(toSplit))
		reloads := make([]uint16, 0, len(toSplit))
		for _, v := range toSplit {
			slot := uint32(f.numGapSlots)
			f.numGapSlots++
			spillID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irSpillGap, typ: f.nodes[v].typ, arg0: v, arg1: railIRNoVal,
				imm32: slot, block: preID, physReg: regNone, homeSlot: railIRNoSlot,
			})
			f.blocks[preID].nodes = append(f.blocks[preID].nodes, spillID)

			reloadID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irReloadGap, typ: f.nodes[v].typ, arg0: railIRNoVal, arg1: railIRNoVal,
				imm32: slot, block: exitBlk, physReg: regNone, homeSlot: railIRNoSlot,
			})
			reloads = append(reloads, reloadID)
			remapVal[v] = reloadID
		}
		eb.nodes = append(reloads, eb.nodes...)

		remap := func(v *uint16) {
			if nv, ok := remapVal[*v]; ok {
				*v = nv
			}
		}
		for _, bid := range f.rpo {
			if !reach[bid] || notDom[bid] {
				continue
			}
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				remap(&b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() || nd.op == irReloadGap {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for i := uint16(0); i < nd.arg1; i++ {
						remap(&f.extraArgs[nd.arg0+i])
					}
				case irSelect, irMemCopy, irMemFill:
					remap(&nd.arg0)
					remap(&nd.arg1)
					remap(&nd.arg2)
				case irParam, irGlobalGet, irMemSize, irHostConstBase, irUnreachable, irNop:
				case irLoad:
					remap(&nd.arg0)
				case irStore:
					remap(&nd.arg0)
					remap(&nd.arg1)
				default:
					remap(&nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap {
						remap(&nd.arg1)
					}
				}
			}
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			for _, nid := range b.phis {
				if f.nodes[nid].dead {
					continue
				}
				p := &f.phis[f.nodes[nid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					inp := &f.phiInputs[p.inStart+uint32(i)]
					if inp.pred != railIRNoBlock && reach[inp.pred] && !notDom[inp.pred] {
						remap(&inp.val)
					}
				}
			}
		}
	}
}

func (f *irFunc) runRegAlloc(calleeSavedGP, calleeSavedFP, excludeGP regMask, calleeClobbers []irCalleeClobber, calleeSavedABI bool) error {
	// 1. Assign linear program positions in RPO order.
	rpoIdx := make([]int, len(f.blocks))
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.rpo {
		rpoIdx[bid] = i
	}

	pos := int32(2)
	f.callSites = f.callSites[:0]
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		b.startPos = pos
		for _, nid := range b.phis {
			f.nodes[nid].pos = pos
		}
		pos += 2
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op.isConst() && nd.remat) {
				nd.pos = pos
				continue
			}
			nd.pos = pos
			if nd.op == irCall || nd.op == irCallIndirect {
				cgp := ^regMask(0)
				cfp := ^regMask(0)
				if nd.op == irCall && int(nd.imm32) < len(calleeClobbers) && calleeClobbers[nd.imm32].valid {
					var argGP, argFP regMask
					nGP, nFP := 0, 0
					for ai := uint16(0); ai < nd.arg1; ai++ {
						if f.nodes[f.extraArgs[nd.arg0+ai]].typ.isFloat() {
							if nFP < len(fpArgRegs) {
								argFP = argFP.add(fpArgRegs[nFP])
							}
							nFP++
						} else {
							if nGP < len(intArgRegs) {
								argGP = argGP.add(intArgRegs[nGP])
							}
							nGP++
						}
					}
					if nd.typ != mtNone {
						if nd.typ.isFloat() {
							argFP = argFP.add(fpArgRegs[0])
						} else {
							argGP = argGP.add(intArgRegs[0])
						}
					}
					cgp = calleeClobbers[nd.imm32].gp | argGP
					cfp = calleeClobbers[nd.imm32].fp | argFP
				}
				if calleeSavedABI {
					cgp &^= calleeSavedGP
					cfp &^= calleeSavedFP
				}
				f.callSites = append(f.callSites, irCallSitePos{
					nodeID: nid, loopDepth: b.loopDepth, pos: pos, clobGP: cgp, clobFP: cfp,
				})
			}
			pos += 2
		}
		b.endPos = pos
		pos += 2
	}

	// 2. Exact backward dataflow liveness over RPO blocks -> conservative live intervals [start, end].
	nNodes := len(f.nodes)
	nBlocks := len(f.blocks)
	words := (nNodes + 63) / 64
	bsLen := nBlocks * words
	allocU64 := func(buf *[]uint64, n int) []uint64 {
		if cap(*buf) < n {
			*buf = make([]uint64, n)
		} else {
			*buf = (*buf)[:n]
			clear(*buf)
		}
		return *buf
	}
	liveIn := allocU64(&f.raLiveIn, bsLen)
	liveOut := allocU64(&f.raLiveOut, bsLen)
	// Per-block gen (use-before-def) and kill (defs in block) sets.
	blkUse := allocU64(&f.raUse, bsLen)
	blkDef := allocU64(&f.raDef, bsLen)
	setBit := func(arr []uint64, bid uint16, v uint16) {
		if v == railIRNoVal || int(v) >= nNodes {
			return
		}
		nd := &f.nodes[v]
		if nd.dead || !nd.op.hasResult() || (nd.op.isConst() && nd.remat) || rpoIdx[nd.block] < 0 {
			return
		}
		arr[int(bid)*words+int(v)/64] |= 1 << (v & 63)
	}
	testBit := func(arr []uint64, bid uint16, v uint16) bool {
		return arr[int(bid)*words+int(v)/64]&(1<<(v&63)) != 0
	}
	markUse := func(bid uint16, v uint16) {
		if v == railIRNoVal || int(v) >= nNodes {
			return
		}
		if !testBit(blkDef, bid, v) {
			setBit(blkUse, bid, v)
		}
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, nid := range b.phis {
			if !f.nodes[nid].dead {
				setBit(blkDef, bid, nid)
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for i := uint16(0); i < nd.arg1; i++ {
					markUse(bid, f.extraArgs[nd.arg0+i])
				}
			case irSelect, irMemCopy, irMemFill:
				markUse(bid, nd.arg0)
				markUse(bid, nd.arg1)
				markUse(bid, nd.arg2)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
			case irLoad:
				markUse(bid, nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					markUse(bid, nd.arg2)
				}
			case irStore:
				markUse(bid, nd.arg0)
				markUse(bid, nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					markUse(bid, nd.arg2)
				}
			case irCopy, irHostBase, irGlobalSet, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt,
				irI64Clz, irI64Ctz, irI64Popcnt,
				irF32Abs, irF32Neg, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Sqrt,
				irF64Abs, irF64Neg, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Sqrt,
				irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
				irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
				irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
				irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
				irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
				irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
				irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
				irF32DemoteF64, irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
				irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64:
				markUse(bid, nd.arg0)
			default:
				markUse(bid, nd.arg0)
				if nd.arg1 != railIRNoVal {
					markUse(bid, nd.arg1)
				}
			}
			if nd.op.hasResult() {
				setBit(blkDef, bid, nid)
			}
		}
		if b.termCond != railIRNoVal {
			markUse(bid, b.termCond)
		}
	}

	// Pre-populate liveOut[pred] with Phi inputs on edges pred -> succ.
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, nid := range b.phis {
			if f.nodes[nid].dead {
				continue
			}
			p := &f.phis[f.nodes[nid].arg0]
			for i := uint16(0); i < p.inCount; i++ {
				inp := f.phiInputs[p.inStart+uint32(i)]
				if inp.pred != railIRNoBlock && rpoIdx[inp.pred] >= 0 {
					setBit(liveOut, inp.pred, inp.val)
				}
			}
		}
	}

	// Fixed-point backward liveness in reverse RPO order.
	for iter := 0; iter < 32; iter++ {
		changed := false
		for ri := len(f.rpo) - 1; ri >= 0; ri-- {
			bid := f.rpo[ri]
			b := &f.blocks[bid]
			bo := int(bid) * words
			addSucc := func(succ uint16) {
				if succ == railIRNoBlock || rpoIdx[succ] < 0 {
					return
				}
				so := int(succ) * words
				for w := 0; w < words; w++ {
					nv := liveOut[bo+w] | liveIn[so+w]
					if nv != liveOut[bo+w] {
						liveOut[bo+w] = nv
						changed = true
					}
				}
			}
			switch b.term {
			case irTermJump:
				addSucc(b.succ0)
			case irTermBranch:
				addSucc(b.succ0)
				addSucc(b.succ1)
			case irTermBrTable:
				addSucc(b.succ0)
				for k := uint32(0); k < b.tableCount; k++ {
					addSucc(f.tableTargets[b.tableStart+k])
				}
			}
			for w := 0; w < words; w++ {
				inW := blkUse[bo+w] | (liveOut[bo+w] &^ blkDef[bo+w])
				if inW != liveIn[bo+w] {
					liveIn[bo+w] = inW
					changed = true
				}
			}
		}
		if !changed {
			break
		}
	}

	// Build exact conservative live intervals [ivStart, ivEnd].
	if cap(f.raStart) < nNodes {
		f.raStart = make([]int32, nNodes)
		f.raEnd = make([]int32, nNodes)
	} else {
		f.raStart = f.raStart[:nNodes]
		f.raEnd = f.raEnd[:nNodes]
	}
	ivStart := f.raStart
	ivEnd := f.raEnd
	for i := range f.nodes {
		nd := &f.nodes[i]
		if nd.dead || !nd.op.hasResult() || (nd.op.isConst() && nd.remat) || rpoIdx[nd.block] < 0 {
			ivStart[i] = -1
			continue
		}
		if nd.op == irParam {
			ivStart[i] = 0
		} else {
			ivStart[i] = nd.pos
		}
		ivEnd[i] = nd.pos
	}
	extend := func(v uint16, p int32) {
		if v == railIRNoVal || int(v) >= nNodes || ivStart[v] < 0 {
			return
		}
		if p > ivEnd[v] {
			ivEnd[v] = p
		}
	}
	extendStart := func(v uint16, p int32) {
		if v == railIRNoVal || int(v) >= nNodes || ivStart[v] < 0 {
			return
		}
		if p < ivStart[v] {
			ivStart[v] = p
		}
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		bo := int(bid) * words
		// Any value in liveOut[b] is live through b.endPos; any value in liveIn[b] is live at b.startPos.
		for w := 0; w < words; w++ {
			for m := liveOut[bo+w]; m != 0; m &= m - 1 {
				v := uint16(w*64 + bits.TrailingZeros64(m))
				extend(v, b.endPos)
			}
			for m := liveIn[bo+w]; m != 0; m &= m - 1 {
				v := uint16(w*64 + bits.TrailingZeros64(m))
				extendStart(v, b.startPos)
				extend(v, b.startPos)
			}
		}
		if b.termCond != railIRNoVal {
			extend(b.termCond, b.endPos)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			usePos := nd.pos
			switch nd.op {
			case irCall, irCallIndirect:
				for i := uint16(0); i < nd.arg1; i++ {
					extend(f.extraArgs[nd.arg0+i], usePos)
				}
			case irSelect, irMemCopy, irMemFill:
				extend(nd.arg0, usePos)
				extend(nd.arg1, usePos)
				extend(nd.arg2, usePos)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
			case irLoad:
				extend(nd.arg0, usePos)
				if nd.sub&irMemConstBaseFlag != 0 {
					extend(nd.arg2, usePos)
				}
			case irStore:
				extend(nd.arg0, usePos)
				extend(nd.arg1, usePos)
				if nd.sub&irMemConstBaseFlag != 0 {
					extend(nd.arg2, usePos)
				}
			case irCopy, irHostBase, irGlobalSet, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt,
				irI64Clz, irI64Ctz, irI64Popcnt,
				irF32Abs, irF32Neg, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Sqrt,
				irF64Abs, irF64Neg, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Sqrt,
				irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
				irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
				irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
				irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
				irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
				irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
				irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
				irF32DemoteF64, irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
				irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64:
				extend(nd.arg0, usePos)
			default:
				extend(nd.arg0, usePos)
				if nd.arg1 != railIRNoVal {
					extend(nd.arg1, usePos)
				}
			}
		}
	}

	// Compute loop-depth-weighted use/def frequency for each value so linear-scan
	// eviction keeps hot inner-loop values in registers and spills cold outer values.
	depthWeight := func(d uint8) uint64 {
		if d > 6 {
			d = 6
		}
		return uint64(1) << (5 * uint(d)) // 1, 32, 1024, 32768, 1M, 33M, 1B (never overflows uint64!)
	}
	if cap(f.raWeight) < nNodes {
		f.raWeight = make([]uint64, nNodes)
	} else {
		f.raWeight = f.raWeight[:nNodes]
		clear(f.raWeight)
	}
	valWeight := f.raWeight
	addW := func(v uint16, w uint64) {
		if v != railIRNoVal && int(v) < nNodes {
			valWeight[v] += w
		}
	}
	if cap(f.raLastUse) < nNodes {
		f.raLastUse = make([]int32, nNodes)
	} else {
		f.raLastUse = f.raLastUse[:nNodes]
	}
	lastRealUse := f.raLastUse
	for i := range lastRealUse {
		lastRealUse[i] = -1
	}
	noteUse := func(v uint16, pos int32) {
		if v != railIRNoVal && int(v) < nNodes && pos > lastRealUse[v] {
			lastRealUse[v] = pos
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		w := depthWeight(b.loopDepth)
		for _, nid := range b.phis {
			if !f.nodes[nid].dead {
				addW(nid, w*2)
				p := &f.phis[f.nodes[nid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					inp := f.phiInputs[p.inStart+uint32(i)]
					if inp.pred != railIRNoBlock && rpoIdx[inp.pred] >= 0 {
						addW(inp.val, depthWeight(f.blocks[inp.pred].loopDepth))
						noteUse(inp.val, f.blocks[inp.pred].endPos)
					}
				}
			}
		}
		if b.termCond != railIRNoVal {
			addW(b.termCond, w)
			noteUse(b.termCond, b.endPos)
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op.isConst() && nd.remat) {
				continue
			}
			addW(nid, w)
			upos := nd.pos
			switch nd.op {
			case irCall, irCallIndirect:
				for i := uint16(0); i < nd.arg1; i++ {
					av := f.extraArgs[nd.arg0+i]
					addW(av, w)
					noteUse(av, upos)
				}
			case irSelect, irMemCopy, irMemFill:
				addW(nd.arg0, w)
				addW(nd.arg1, w)
				addW(nd.arg2, w)
				noteUse(nd.arg0, upos)
				noteUse(nd.arg1, upos)
				noteUse(nd.arg2, upos)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop,
				irConstI32, irConstI64, irConstF32, irConstF64:
			default:
				addW(nd.arg0, w)
				noteUse(nd.arg0, upos)
				if nd.arg1 != railIRNoVal && nd.op != irLoad && nd.op != irGlobalSet && nd.op != irSpillGap {
					addW(nd.arg1, w)
					noteUse(nd.arg1, upos)
				}
				if (nd.op == irLoad || nd.op == irStore) && nd.sub&irMemConstBaseFlag != 0 {
					addW(nd.arg2, w)
					noteUse(nd.arg2, upos)
				}
			}
		}
	}

	// Build ABI register hints for incoming params (X2..X7 / V2..V7) and call arguments
	// to eliminate unnecessary entry/call-staging MOV instructions.
	if cap(f.raHintReg) < nNodes {
		f.raHintReg = make([]Reg, nNodes)
	} else {
		f.raHintReg = f.raHintReg[:nNodes]
	}
	hintRegOf := f.raHintReg
	for i := range hintRegOf {
		hintRegOf[i] = regNone
	}
	gpP, fpP := 0, 0
	for i := 0; i < nNodes && i < f.nParams; i++ {
		nd := &f.nodes[i]
		if nd.op != irParam {
			break
		}
		if nd.typ.isFloat() {
			if fpP >= 2 && fpP < len(fpArgRegs) {
				hintRegOf[i] = fpArgRegs[fpP]
			}
			fpP++
		} else {
			if gpP >= 3 && gpP < len(intArgRegs) {
				hintRegOf[i] = intArgRegs[gpP]
			}
			gpP++
		}
	}
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irCall && nd.op != irCallIndirect) {
				continue
			}
			nArgs := nd.arg1
			if nd.op == irCallIndirect {
				nArgs--
			}
			gpA, fpA := 0, 0
			for j := uint16(0); j < nArgs; j++ {
				av := f.extraArgs[nd.arg0+j]
				if int(av) >= nNodes || f.nodes[av].op.isConst() {
					if int(av) < nNodes && f.nodes[av].typ.isFloat() {
						fpA++
					} else {
						gpA++
					}
					continue
				}
				if f.nodes[av].typ.isFloat() {
					if fpA >= 2 && fpA < len(fpArgRegs) && hintRegOf[av] == regNone {
						hintRegOf[av] = fpArgRegs[fpA]
					}
					fpA++
				} else {
					if gpA >= 3 && gpA < len(intArgRegs) && hintRegOf[av] == regNone {
						hintRegOf[av] = intArgRegs[gpA]
					}
					gpA++
				}
			}
		}
	}

	// Compute exact per-callsite live-across bitsets by walking each call-containing
	// block backwards from liveOut[bid] (+ termCond).
	var csLive []uint64
	if len(f.callSites) > 0 {
		csLive = make([]uint64, len(f.callSites)*words)
		csByNode := make(map[uint16]int, len(f.callSites))
		for ci := range f.callSites {
			csByNode[f.callSites[ci].nodeID] = ci
		}
		curLive := make([]uint64, words)
		setCur := func(v uint16) {
			if v == railIRNoVal || int(v) >= nNodes || ivStart[v] < 0 {
				return
			}
			curLive[int(v)/64] |= 1 << (v & 63)
		}
		clrCur := func(v uint16) {
			if v == railIRNoVal || int(v) >= nNodes {
				return
			}
			curLive[int(v)/64] &^= 1 << (v & 63)
		}
		visitedBlk := make(map[uint16]bool, len(f.callSites))
		for ci := range f.callSites {
			bid := f.nodes[f.callSites[ci].nodeID].block
			if visitedBlk[bid] {
				continue
			}
			visitedBlk[bid] = true
			b := &f.blocks[bid]
			copy(curLive, liveOut[int(bid)*words:int(bid)*words+words])
			if b.termCond != railIRNoVal {
				setCur(b.termCond)
			}
			for j := len(b.nodes) - 1; j >= 0; j-- {
				nid := b.nodes[j]
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				clrCur(nid)
				if nd.op == irCall || nd.op == irCallIndirect {
					if idx, ok := csByNode[nid]; ok {
						copy(csLive[idx*words:idx*words+words], curLive)
					}
					for k := uint16(0); k < nd.arg1; k++ {
						setCur(f.extraArgs[nd.arg0+k])
					}
					continue
				}
				switch nd.op {
				case irSelect, irMemCopy, irMemFill:
					setCur(nd.arg0)
					setCur(nd.arg1)
					setCur(nd.arg2)
				case irParam, irGlobalGet, irMemSize, irReloadGap, irUnreachable, irNop:
				case irLoad:
					setCur(nd.arg0)
				case irStore:
					setCur(nd.arg0)
					setCur(nd.arg1)
				case irCopy, irGlobalSet, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt,
					irI64Clz, irI64Ctz, irI64Popcnt,
					irF32Abs, irF32Neg, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Sqrt,
					irF64Abs, irF64Neg, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Sqrt,
					irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
					irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
					irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
					irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
					irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
					irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
					irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
					irF32DemoteF64, irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
					irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64:
					setCur(nd.arg0)
				default:
					setCur(nd.arg0)
					if nd.arg1 != railIRNoVal {
						setCur(nd.arg1)
					}
				}
			}
		}
	}

	// Build sorted intervals list and tag exact call crossings.
	f.intervals = f.intervals[:0]
	for v := 0; v < nNodes; v++ {
		if ivStart[v] < 0 {
			continue
		}
		nd := &f.nodes[v]
		w := valWeight[v]
		if nd.op.isConst() {
			// Constants are slightly cheaper to rematerialize than spilling a mutable value.
			w = (w + 1) / 2
		}
		if w == 0 {
			w = 1
		}
		// Chaitin-Briggs / Wimmer-Franz spill-cost density in uint64 (no wraparound!).
		span := uint64(ivEnd[v] - ivStart[v] + 4)
		density := (w * 1024) / span
		if density == 0 {
			density = 1
		}
		iv := irInterval{
			val:     uint16(v),
			start:   ivStart[v],
			end:     ivEnd[v],
			weight:  density,
			isFloat: nd.typ.isFloat(),
			isConst: nd.op.isConst(),
			hintReg: hintRegOf[v],
		}
		for ci, cs := range f.callSites {
			if csLive[ci*words+v/64]&(1<<(uint(v)&63)) != 0 {
				iv.crossCall = true
				iv.clobGP |= cs.clobGP
				iv.clobFP |= cs.clobFP
			}
		}
		f.intervals = append(f.intervals, iv)
	}
	sort.Slice(f.intervals, func(i, j int) bool {
		if f.intervals[i].start != f.intervals[j].start {
			return f.intervals[i].start < f.intervals[j].start
		}
		return f.intervals[i].end < f.intervals[j].end
	})

	// 3. Linear-scan allocation for GP and FP banks independently.
	rawGPCaller := []Reg{RDI, RSI, RBP, R8, R9, R10, R11, RCX}
	gpCalleeRegs := []Reg{R12, R13, R14, R15}
	fpCallerRegs := []Reg{2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	fpCalleeRegs := []Reg{12, 13, 14, 15}

	gpCallerRegs := make([]Reg, 0, len(rawGPCaller)+len(gpCalleeRegs))
	for _, r := range rawGPCaller {
		if !excludeGP.has(r) {
			gpCallerRegs = append(gpCallerRegs, r)
		}
	}
	// Put registers in csGP iff calleeSavedABI && calleeSavedGP.has(r); otherwise
	// they are free caller-saved regs (saved at the Go->Wasm trampoline boundary).
	var csGP, csFP []Reg
	if calleeSavedABI {
		for _, r := range gpCalleeRegs {
			if excludeGP.has(r) {
				continue
			}
			if calleeSavedGP.has(r) {
				csGP = append(csGP, r)
			} else {
				gpCallerRegs = append(gpCallerRegs, r)
			}
		}
		for _, r := range fpCalleeRegs {
			if calleeSavedFP.has(r) {
				csFP = append(csFP, r)
			} else {
				fpCallerRegs = append(fpCallerRegs, r)
			}
		}
	} else {
		for _, r := range gpCalleeRegs {
			if !excludeGP.has(r) {
				gpCallerRegs = append(gpCallerRegs, r)
			}
		}
		fpCallerRegs = append(fpCallerRegs, fpCalleeRegs...)
	}

	// Build bidirectional Phi coalescing hints:
	// - phiTargetOf[src] = phiVal (backedge/merge input -> Phi reg)
	// - phiSourceOf[phiVal] = first non-const incoming value (Phi -> entry input reg)
	if cap(f.raPhiTgt) < nNodes {
		f.raPhiTgt = make([]uint16, nNodes)
		f.raPhiSrc = make([]uint16, nNodes)
	} else {
		f.raPhiTgt = f.raPhiTgt[:nNodes]
		f.raPhiSrc = f.raPhiSrc[:nNodes]
	}
	phiTargetOf := f.raPhiTgt
	phiSourceOf := f.raPhiSrc
	for i := range phiTargetOf {
		phiTargetOf[i] = railIRNoVal
		phiSourceOf[i] = railIRNoVal
	}
	for pi := range f.phis {
		p := &f.phis[pi]
		if f.nodes[p.valID].dead {
			continue
		}
		for i := uint16(0); i < p.inCount; i++ {
			src := f.phiInputs[p.inStart+uint32(i)].val
			if src != railIRNoVal && int(src) < nNodes && !f.nodes[src].op.isConst() {
				if phiTargetOf[src] == railIRNoVal {
					phiTargetOf[src] = p.valID
				}
				if phiSourceOf[p.valID] == railIRNoVal {
					phiSourceOf[p.valID] = src
				}
			}
		}
	}

	var gpSpills, fpSpills []shared.HomeHull
	var gpSpillVals, fpSpillVals []uint16

	allocateBank := func(isFloat bool, callerPool, calleePool []Reg) {
		type activeItem struct {
			ivIdx  int
			val    uint16
			end    int32
			weight uint64
			reg    Reg
		}
		active := make([]activeItem, 0, 32)
		var usedMask regMask

		for idx := range f.intervals {
			iv := &f.intervals[idx]
			if iv.isFloat != isFloat {
				continue
			}
			// Expire finished intervals (<= allows dest to reuse dead operand reg & coalesce Phi backedges!).
			w := 0
			for _, a := range active {
				if a.end <= iv.start {
					usedMask = usedMask.remove(a.reg)
					continue
				}
				active[w] = a
				w++
			}
			active = active[:w]

			// Choose an available register honoring call clobbers.
			clob := iv.clobGP
			if isFloat {
				clob = iv.clobFP
			}
			pick := regNone
			// Try bidirectional Phi coalescing hint first.
			if tgt := phiTargetOf[iv.val]; tgt != railIRNoVal {
				if hr := f.nodes[tgt].physReg; hr != regNone && (!iv.crossCall || !clob.has(hr)) {
					if !usedMask.has(hr) {
						pick = hr
					} else if f.nodes[tgt].op == irPhi && lastRealUse[tgt] <= iv.start {
						// Zero-move loop backedge Phi coalescing: tgt's last real use is at or
						// before iv.start (e.g. i_next = phi_i + 1) and tgt is not live-out of
						// iv's block. Reuse tgt's register directly!
						ivBlk := f.nodes[iv.val].block
						if (liveOut[int(ivBlk)*words+int(tgt>>6)] & (uint64(1) << (tgt & 63))) == 0 {
							for ai := range active {
								if active[ai].val == tgt && active[ai].reg == hr {
									f.nodes[iv.val].physReg = hr
									// Shrink tgt's interval end to iv.start so a call at iv.start
									// does not treat dead tgt as live across the call!
									f.intervals[active[ai].ivIdx].end = iv.start
									if iv.end > active[ai].end {
										active[ai].end = iv.end
									}
									// Pin coalesced Phi register against eviction: tgt still holds hr,
									// so evicting iv.val and reassigning hr to another interval would clobber tgt!
									active[ai].weight = ^uint64(0)
									active[ai].val = iv.val
									active[ai].ivIdx = idx
									pick = hr
									break
								}
							}
							if pick != regNone {
								continue
							}
						}
					}
				}
			}
			if pick == regNone {
				if src := phiSourceOf[iv.val]; src != railIRNoVal {
					if hr := f.nodes[src].physReg; hr != regNone && !usedMask.has(hr) && (!iv.crossCall || !clob.has(hr)) {
						pick = hr
					}
				}
			}
			if pick == regNone && iv.hintReg != regNone && !usedMask.has(iv.hintReg) && (!iv.crossCall || !clob.has(iv.hintReg)) {
				if isFloat || !excludeGP.has(iv.hintReg) {
					pick = iv.hintReg
				}
			}
			// Dead-operand register reuse: if arg0 just expired at iv.start, reuse its
			// register to minimize distinct register footprint and prologue/epilogue saves.
			if pick == regNone {
				nd := &f.nodes[iv.val]
				if nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes && nd.op != irPhi && nd.op != irCall && nd.op != irCallIndirect && nd.op != irParam && !nd.op.isConst() {
					if a0 := &f.nodes[nd.arg0]; a0.typ.isFloat() == isFloat && a0.physReg != regNone && !usedMask.has(a0.physReg) && (!iv.crossCall || !clob.has(a0.physReg)) {
						if isFloat || !excludeGP.has(a0.physReg) {
							pick = a0.physReg
						}
					}
				}
			}
			tryPool := func(pool []Reg) Reg {
				for _, r := range pool {
					if !usedMask.has(r) && (!iv.crossCall || !clob.has(r)) {
						return r
					}
				}
				return regNone
			}
			if pick == regNone {
				pick = tryPool(callerPool)
				if pick == regNone {
					pick = tryPool(calleePool)
				}
			}

			// Call-site caller-save: pick the free caller-saved reg with the lowest
			// weighted save/restore cost across the specific calls that clobber it.
			allowCallerSave := false
			if pick == regNone && iv.crossCall && !iv.isConst {
				bestReg := regNone
				bestCost := valWeight[iv.val]
				for _, r := range callerPool {
					if usedMask.has(r) {
						continue
					}
					var cost uint64
					for ci, cs := range f.callSites {
						if csLive[ci*words+int(iv.val)/64]&(1<<(iv.val&63)) != 0 {
							cMask := cs.clobGP
							if isFloat {
								cMask = cs.clobFP
							}
							if cMask.has(r) {
								cost += 2 * depthWeight(cs.loopDepth)
								if cost >= bestCost {
									break
								}
							}
						}
					}
					if cost < bestCost {
						bestCost = cost
						bestReg = r
					}
				}
				if bestReg != regNone {
					allowCallerSave = true
					pick = bestReg
				}
			}

			if pick != regNone {
				f.nodes[iv.val].physReg = pick
				usedMask = usedMask.add(pick)
				active = append(active, activeItem{ivIdx: idx, val: iv.val, end: iv.end, weight: iv.weight, reg: pick})
				if isFloat {
					if calleeSavedFP.has(pick) {
						f.usedCSFP = f.usedCSFP.add(pick)
					}
				} else {
					if calleeSavedGP.has(pick) {
						f.usedCSGP = f.usedCSGP.add(pick)
					}
				}
				continue
			}

			// Evict lowest-weight compatible active interval (tie-break by furthest end).
			bestVictim := -1
			for ai, a := range active {
				if iv.crossCall && !allowCallerSave && clob.has(a.reg) {
					continue
				}
				if a.weight < iv.weight || (a.weight == iv.weight && a.end > iv.end) {
					if bestVictim < 0 || a.weight < active[bestVictim].weight ||
						(a.weight == active[bestVictim].weight && a.end > active[bestVictim].end) {
						bestVictim = ai
					}
				}
			}
			if bestVictim >= 0 {
				vItem := active[bestVictim]
				reg := vItem.reg
				f.nodes[vItem.val].physReg = regNone
				vIV := f.intervals[vItem.ivIdx]
				if vIV.isConst {
					// Evicted constant falls back to zero-spill-slot rematerialization!
					f.nodes[vItem.val].remat = true
				} else if isFloat {
					fpSpills = append(fpSpills, shared.HomeHull{HomeID: uint16(len(fpSpillVals)), StartInst: uint32(vIV.start), EndInst: uint32(vIV.end + 1), Width: 8})
					fpSpillVals = append(fpSpillVals, vItem.val)
				} else {
					gpSpills = append(gpSpills, shared.HomeHull{HomeID: uint16(len(gpSpillVals)), StartInst: uint32(vIV.start), EndInst: uint32(vIV.end + 1), Width: 8})
					gpSpillVals = append(gpSpillVals, vItem.val)
				}
				f.nodes[iv.val].physReg = reg
				active[bestVictim] = activeItem{ivIdx: idx, val: iv.val, end: iv.end, weight: iv.weight, reg: reg}
				continue
			}

			// Spill current interval (or rematerialize if constant).
			f.nodes[iv.val].physReg = regNone
			if iv.isConst {
				f.nodes[iv.val].remat = true
			} else if isFloat {
				fpSpills = append(fpSpills, shared.HomeHull{HomeID: uint16(len(fpSpillVals)), StartInst: uint32(iv.start), EndInst: uint32(iv.end + 1), Width: 8})
				fpSpillVals = append(fpSpillVals, iv.val)
			} else {
				gpSpills = append(gpSpills, shared.HomeHull{HomeID: uint16(len(gpSpillVals)), StartInst: uint32(iv.start), EndInst: uint32(iv.end + 1), Width: 8})
				gpSpillVals = append(gpSpillVals, iv.val)
			}
		}
	}

	allocateBank(false, gpCallerRegs, csGP)
	allocateBank(true, fpCallerRegs, csFP)

	// Record live caller-saved registers that must be saved/restored around each call site.
	if len(f.callSites) > 0 {
		for ci := range f.callSites {
			cs := &f.callSites[ci]
			callNd := &f.nodes[cs.nodeID]
			for idx := range f.intervals {
				iv := &f.intervals[idx]
				if csLive[ci*words+int(iv.val)/64]&(1<<(iv.val&63)) == 0 {
					continue
				}
				r := f.nodes[iv.val].physReg
				if r == regNone {
					continue
				}
				if callNd.physReg == r && callNd.typ.isFloat() == iv.isFloat {
					continue
				}
				if iv.isFloat {
					if cs.clobFP.has(r) {
						cs.saveFP = cs.saveFP.add(r)
					}
				} else {
					if cs.clobGP.has(r) {
						cs.saveGP = cs.saveGP.add(r)
					}
				}
			}
			n := cs.saveGP.count() + cs.saveFP.count()
			if n > 0 {
				if n > f.callSaveSlots {
					f.callSaveSlots = n
				}
				if f.callSiteOf == nil {
					f.callSiteOf = make(map[uint16]int, len(f.callSites))
				}
				f.callSiteOf[cs.nodeID] = ci
			}
		}
	}

	// Pack spill slots via O(H log H) Switchyard PackHomeHulls!
	if len(gpSpills) > 0 {
		slots, totalBytes := shared.PackHomeHulls(gpSpills)
		f.numSpillGP = int(totalBytes / 8)
		for i, s := range slots {
			f.nodes[gpSpillVals[i]].homeSlot = int16(s.Offset / 8)
		}
	}
	if len(fpSpills) > 0 {
		slots, totalBytes := shared.PackHomeHulls(fpSpills)
		f.numSpillFP = int(totalBytes / 8)
		for i, s := range slots {
			f.nodes[fpSpillVals[i]].homeSlot = int16(f.numSpillGP + int(s.Offset/8))
		}
	}

	// Post-regalloc backedge/merge Phi-def coalescing to eliminate edge MOVs.
	f.coalesceEdgePhiDefs(liveIn, words, rpoIdx)
	return nil
}

func (f *irFunc) coalesceEdgePhiDefs(liveIn []uint64, words int, rpoIdx []int) {
	nNodes := len(f.nodes)
	testLiveIn := func(bid, v uint16) bool {
		if bid == railIRNoBlock || rpoIdx[bid] < 0 || v == railIRNoVal || int(v) >= nNodes {
			return false
		}
		return liveIn[int(bid)*words+int(v)/64]&(1<<(v&63)) != 0
	}
	liveInRegs := func(bid uint16) (gp, fp regMask) {
		if bid == railIRNoBlock || rpoIdx[bid] < 0 {
			return 0, 0
		}
		bo := int(bid) * words
		for w := 0; w < words; w++ {
			for m := liveIn[bo+w]; m != 0; m &= m - 1 {
				v := w*64 + bits.TrailingZeros64(m)
				if v >= nNodes {
					continue
				}
				nd := &f.nodes[v]
				if nd.physReg != regNone {
					if nd.typ.isFloat() {
						fp = fp.add(nd.physReg)
					} else {
						gp = gp.add(nd.physReg)
					}
				}
			}
		}
		return gp, fp
	}

	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if len(b.nodes) == 0 {
			continue
		}
		var targetSucc, otherSucc uint16 = railIRNoBlock, railIRNoBlock
		switch b.term {
		case irTermJump:
			targetSucc = b.succ0
		case irTermBranch:
			if b.succ0 != railIRNoBlock && f.blocks[b.succ0].isLoopHdr {
				targetSucc, otherSucc = b.succ0, b.succ1
			} else if b.succ1 != railIRNoBlock && f.blocks[b.succ1].isLoopHdr {
				targetSucc, otherSucc = b.succ1, b.succ0
			} else if b.succ0 != railIRNoBlock && len(f.blocks[b.succ0].phis) > 0 {
				targetSucc, otherSucc = b.succ0, b.succ1
			} else if b.succ1 != railIRNoBlock && len(f.blocks[b.succ1].phis) > 0 {
				targetSucc, otherSucc = b.succ1, b.succ0
			}
		default:
			continue
		}
		if targetSucc == railIRNoBlock || rpoIdx[targetSucc] < 0 || len(f.blocks[targetSucc].phis) == 0 {
			continue
		}
		sb := &f.blocks[targetSucc]

		var phiSrcMap map[uint16]uint16
		var multiFeed map[uint16]bool
		for _, pnid := range sb.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.physReg == regNone {
				continue
			}
			p := &f.phis[pnd.arg0]
			for i := uint16(0); i < p.inCount; i++ {
				inp := f.phiInputs[p.inStart+uint32(i)]
				if inp.pred != bid || inp.val == railIRNoVal || int(inp.val) >= nNodes {
					continue
				}
				src := &f.nodes[inp.val]
				if src.dead || src.block != bid || src.physReg == regNone || src.physReg == pnd.physReg {
					continue
				}
				if src.op.isConst() || src.op == irParam || src.op == irPhi || src.op == irCall || src.op == irCallIndirect {
					continue
				}
				if phiSrcMap == nil {
					phiSrcMap = make(map[uint16]uint16, 4)
				}
				if _, dup := phiSrcMap[inp.val]; dup {
					if multiFeed == nil {
						multiFeed = make(map[uint16]bool, 2)
					}
					multiFeed[inp.val] = true
				} else {
					phiSrcMap[inp.val] = pnid
				}
			}
		}
		if len(phiSrcMap) == 0 {
			continue
		}

		forbGP, forbFP := liveInRegs(targetSucc)
		if otherSucc != railIRNoBlock && rpoIdx[otherSucc] >= 0 {
			ogp, ofp := liveInRegs(otherSucc)
			forbGP |= ogp
			forbFP |= ofp
			for _, pnid := range f.blocks[otherSucc].phis {
				if f.nodes[pnid].dead {
					continue
				}
				p := &f.phis[f.nodes[pnid].arg0]
				for i := uint16(0); i < p.inCount; i++ {
					inp := f.phiInputs[p.inStart+uint32(i)]
					if inp.pred == bid && inp.val != railIRNoVal && int(inp.val) < nNodes {
						sn := &f.nodes[inp.val]
						if sn.physReg != regNone {
							if sn.typ.isFloat() {
								forbFP = forbFP.add(sn.physReg)
							} else {
								forbGP = forbGP.add(sn.physReg)
							}
						}
						delete(phiSrcMap, inp.val)
					}
				}
			}
		}
		if len(phiSrcMap) == 0 {
			continue
		}

		var afterGP, afterFP regMask
		var noteValReg func(v uint16, depth int)
		noteValReg = func(v uint16, depth int) {
			if v == railIRNoVal || int(v) >= nNodes {
				return
			}
			vn := &f.nodes[v]
			if vn.physReg != regNone {
				if vn.typ.isFloat() {
					afterFP = afterFP.add(vn.physReg)
				} else {
					afterGP = afterGP.add(vn.physReg)
				}
			}
			if depth == 0 && vn.block == bid && (vn.op.isCompare() || vn.op == irI32Shl || vn.op == irI64Shl) {
				noteValReg(vn.arg0, 1)
				if vn.arg1 != railIRNoVal && vn.op != irI32Eqz && vn.op != irI64Eqz {
					noteValReg(vn.arg1, 1)
				}
			}
		}
		if b.termCond != railIRNoVal {
			noteValReg(b.termCond, 0)
		}

		for j := len(b.nodes) - 1; j >= 0; j-- {
			nid := b.nodes[j]
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() {
				continue
			}
			if nd.op == irCall || nd.op == irCallIndirect {
				break
			}
			if pnid, ok := phiSrcMap[nid]; ok && !multiFeed[nid] && !testLiveIn(targetSucc, nid) && !testLiveIn(otherSucc, nid) {
				targetReg := f.nodes[pnid].physReg
				isFP := nd.typ.isFloat()
				conflict := false
				if isFP {
					conflict = forbFP.has(targetReg) || afterFP.has(targetReg)
				} else {
					conflict = forbGP.has(targetReg) || afterGP.has(targetReg)
				}
				if !conflict {
					for _, opn := range sb.phis {
						if opn == pnid || f.nodes[opn].dead {
							continue
						}
						op := &f.phis[f.nodes[opn].arg0]
						for i := uint16(0); i < op.inCount; i++ {
							inp := f.phiInputs[op.inStart+uint32(i)]
							if inp.pred == bid && inp.val != railIRNoVal && int(inp.val) < nNodes {
								sn := &f.nodes[inp.val]
								if sn.physReg == targetReg && sn.typ.isFloat() == isFP {
									conflict = true
									break
								}
							}
						}
						if conflict {
							break
						}
					}
				}
				if !conflict {
					nd.physReg = targetReg
				}
			}
			if nd.physReg != regNone {
				if nd.typ.isFloat() {
					afterFP = afterFP.add(nd.physReg)
				} else {
					afterGP = afterGP.add(nd.physReg)
				}
			}
			switch nd.op {
			case irSelect, irMemCopy, irMemFill:
				noteValReg(nd.arg0, 0)
				noteValReg(nd.arg1, 0)
				noteValReg(nd.arg2, 0)
			case irParam, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop:
			case irLoad:
				noteValReg(nd.arg0, 0)
			case irStore:
				noteValReg(nd.arg0, 0)
				noteValReg(nd.arg1, 0)
			default:
				noteValReg(nd.arg0, 0)
				if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap {
					noteValReg(nd.arg1, 0)
				}
			}
		}
	}
}
