// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !(tinygo && wago_lean)

package t2

import (
	"math/bits"

	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
)

// simplifyPow2DivParityLoops collapses single-block Fenwick/radix lowest-set-bit
// loops of the form `v = 1; while ((x / v) & 1) == 0 { v <<= 1 }` into a direct
// `if x == 0 { trap(DivZero) }; v = x & -x`.
// Because `v` divides `x` on every iteration (invariant: base `1 | x`; inductive
// step `2^k | x` and `(x / 2^k)` even => `2^(k+1) | x`), the loop always
// terminates with `v = x & -x` for every non-zero int32 `x` (including negative
// values and INT32_MIN), and traps with TrapDivZero iff `x == 0`.
//
//go:noinline
func (f *zRareFunc) simplifyPow2DivParityLoops() bool {
	if !f.HasAnyLoop || len(f.Nodes) >= MaxNodes-32 || len(f.Blocks) >= MaxBlocks-2 {
		return false
	}
	changed := false
	origLen := len(f.RPO)
	for ri := 0; ri < origLen; ri++ {
		if len(f.Nodes) >= MaxNodes-32 || len(f.Blocks) >= MaxBlocks-2 {
			break
		}
		hdrID := f.RPO[ri]
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || hdr.Term != TermBranch || hdr.TermCond == NoVal || len(hdr.Preds) != 2 {
			continue
		}
		var exitID uint16
		var condTrueLoops bool
		if hdr.Succ0 == hdrID && hdr.Succ1 != hdrID && hdr.Succ1 != NoBlock {
			exitID = hdr.Succ1
			condTrueLoops = true
		} else if hdr.Succ1 == hdrID && hdr.Succ0 != hdrID && hdr.Succ0 != NoBlock {
			exitID = hdr.Succ0
			condTrueLoops = false
		} else {
			continue
		}
		var preID uint16 = NoBlock
		if hdr.Preds[0] == hdrID && hdr.Preds[1] != hdrID {
			preID = hdr.Preds[1]
		} else if hdr.Preds[1] == hdrID && hdr.Preds[0] != hdrID {
			preID = hdr.Preds[0]
		} else {
			continue
		}
		// Require exactly 1 live Phi: v = Phi(init=1, back=v<<1).
		var vPhi uint16 = NoVal
		var vNext uint16 = NoVal
		okPhi := true
		for _, pnid := range hdr.Phis {
			pn := &f.Nodes[pnid]
			if pn.Dead {
				continue
			}
			if vPhi != NoVal || pn.Op != OpPhi || pn.Typ != MtI32 {
				okPhi = false
				break
			}
			pd := &f.Phis[pn.Arg0]
			if pd.InCount != 2 {
				okPhi = false
				break
			}
			var initV, backV uint16 = NoVal, NoVal
			for k := uint16(0); k < 2; k++ {
				in := f.PhiInputs[pd.InStart+uint32(k)]
				if in.Pred == preID {
					initV = in.Val
				} else if in.Pred == hdrID {
					backV = in.Val
				}
			}
			if initV == NoVal || backV == NoVal || f.Nodes[initV].Op != OpConstI32 || uint32(f.Nodes[initV].Imm64) != 1 {
				okPhi = false
				break
			}
			bn := &f.Nodes[backV]
			if bn.Dead || bn.Block != hdrID {
				okPhi = false
				break
			}
			isShift1 := (bn.Op == OpI32Shl && bn.Arg0 == pnid && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op == OpConstI32 && (uint32(f.Nodes[bn.Arg1].Imm64)&31) == 1) ||
				(bn.Op == OpI32Add && bn.Arg0 == pnid && bn.Arg1 == pnid) ||
				(bn.Op == OpI32Mul && ((bn.Arg0 == pnid && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op == OpConstI32 && uint32(f.Nodes[bn.Arg1].Imm64) == 2) ||
					(bn.Arg1 == pnid && bn.Arg0 != NoVal && f.Nodes[bn.Arg0].Op == OpConstI32 && uint32(f.Nodes[bn.Arg0].Imm64) == 2)))
			if !isShift1 {
				okPhi = false
				break
			}
			vPhi = pnid
			vNext = backV
		}
		if !okPhi || vPhi == NoVal {
			continue
		}
		// Match condition: loop continues iff ((x / vPhi) & 1) == 0.
		cond := hdr.TermCond
		loopsWhenNonZero := condTrueLoops
		for hops := 0; hops < 2 && cond != NoVal; hops++ {
			cn := &f.Nodes[cond]
			if cn.Dead {
				cond = NoVal
				break
			}
			if cn.Op == OpI32Eqz {
				cond = cn.Arg0
				loopsWhenNonZero = !loopsWhenNonZero
			} else if cn.Op == OpI32Eq && cn.Arg1 != NoVal && f.Nodes[cn.Arg1].Op == OpConstI32 && uint32(f.Nodes[cn.Arg1].Imm64) == 0 {
				cond = cn.Arg0
				loopsWhenNonZero = !loopsWhenNonZero
			} else if cn.Op == OpI32Ne && cn.Arg1 != NoVal && f.Nodes[cn.Arg1].Op == OpConstI32 && uint32(f.Nodes[cn.Arg1].Imm64) == 0 {
				cond = cn.Arg0
			} else {
				break
			}
		}
		if cond == NoVal || loopsWhenNonZero {
			continue
		}
		// cond must be `(divNode & 1)` (or `divNode % 2`).
		cn := &f.Nodes[cond]
		var divID uint16 = NoVal
		if cn.Op == OpI32And {
			if cn.Arg0 != NoVal && cn.Arg1 != NoVal && f.Nodes[cn.Arg1].Op == OpConstI32 && uint32(f.Nodes[cn.Arg1].Imm64) == 1 {
				divID = cn.Arg0
			} else if cn.Arg0 != NoVal && cn.Arg1 != NoVal && f.Nodes[cn.Arg0].Op == OpConstI32 && uint32(f.Nodes[cn.Arg0].Imm64) == 1 {
				divID = cn.Arg1
			}
		} else if (cn.Op == OpI32RemS || cn.Op == OpI32RemU) && cn.Arg0 != NoVal && cn.Arg1 != NoVal &&
			f.Nodes[cn.Arg1].Op == OpConstI32 && uint32(f.Nodes[cn.Arg1].Imm64) == 2 {
			divID = cn.Arg0
		}
		if divID == NoVal {
			continue
		}
		dn := &f.Nodes[divID]
		if dn.Dead || dn.Block != hdrID || (dn.Op != OpI32DivS && dn.Op != OpI32DivU) || dn.Arg1 != vPhi || dn.Arg0 == NoVal {
			continue
		}
		xID := dn.Arg0
		if f.Nodes[xID].Block == hdrID || f.Nodes[xID].Typ != MtI32 {
			continue
		}
		// Ensure hdr has NO side effects other than divID (no stores, calls, traps, other divs).
		bodyOK := true
		for _, nid := range hdr.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nid == divID {
				continue
			}
			if !nd.Op.IsPure() {
				bodyOK = false
				break
			}
		}
		if !bodyOK {
			continue
		}
		// Ensure no node outside hdrID uses anything defined in hdrID except vPhi or vNext.
		outsideOK := true
		for _, bid := range f.RPO {
			if bid == hdrID {
				continue
			}
			b := &f.Blocks[bid]
			chk := func(v uint16) {
				if v != NoVal && int(v) < len(f.Nodes) && f.Nodes[v].Block == hdrID && v != vPhi && v != vNext {
					outsideOK = false
				}
			}
			chk(b.TermCond)
			for _, pnid := range b.Phis {
				pn := &f.Nodes[pnid]
				if pn.Dead {
					continue
				}
				pd := &f.Phis[pn.Arg0]
				for k := uint16(0); k < pd.InCount; k++ {
					chk(f.PhiInputs[pd.InStart+uint32(k)].Val)
				}
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					continue
				}
				f.VisitNodeArgs(nd, func(vp *uint16) { chk(*vp) })
			}
			if !outsideOK {
				break
			}
		}
		if !outsideOK {
			continue
		}

		// Rewrite hdrID into straight-line:
		//   if x == 0 -> trap(TrapDivZero)
		//   vPhi = x & (0 - x)
		//   vNext = vPhi << 1
		//   -> exitID
		trapID := uint16(len(f.Blocks))
		f.AppendBlock(Block{
			ID:           trapID,
			LoopDepth:    f.Blocks[preID].LoopDepth,
			Preds:        SlabAppendOne(f.Slab, nil, hdrID),
			Term:         TermTrap,
			TermTrapCode: TrapDivZero,
			TermCond:     NoVal,
			Succ0:        NoBlock,
			Succ1:        NoBlock,
		})
		hdr = &f.Blocks[hdrID]
		// Kill old body nodes (except vNext which we keep if used).
		for _, nid := range hdr.Nodes {
			if nid != vNext {
				f.Nodes[nid].Dead = true
			}
		}
		c0 := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op: OpConstI32, Typ: MtI32, Imm64: 0, Block: hdrID,
			PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
		})
		negX := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
			Op: OpI32Sub, Typ: MtI32, Arg0: c0, Arg1: xID, Block: hdrID,
			PhysReg: RegNone, HomeSlot: NoSlot,
		})
		// Convert vPhi in-place from OpPhi to OpI32And(xID, negX)!
		vn := &f.Nodes[vPhi]
		vn.Op = OpI32And
		vn.Arg0 = xID
		vn.Arg1 = negX
		vn.Arg2 = NoVal
		vn.Sub = 0
		vn.Imm32 = 0
		vn.Imm64 = 0
		// Rebuild hdr.Nodes: c0, negX, vPhi, (vNext).
		newNodes := SlabCap[uint16](f.Slab, 6)
		newNodes = SlabAppendOne(f.Slab, newNodes, c0)
		newNodes = SlabAppendOne(f.Slab, newNodes, negX)
		newNodes = SlabAppendOne(f.Slab, newNodes, vPhi)
		if vNext != NoVal {
			// If vNext was OpI32Shl(vPhi, c1), make sure its const arg is still alive!
			bn := &f.Nodes[vNext]
			if bn.Op == OpI32Shl && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Block == hdrID {
				f.Nodes[bn.Arg1].Dead = false
				newNodes = SlabAppendOne(f.Slab, newNodes, bn.Arg1)
			} else if bn.Op == OpI32Mul {
				if bn.Arg0 != vPhi && bn.Arg0 != NoVal && f.Nodes[bn.Arg0].Block == hdrID {
					f.Nodes[bn.Arg0].Dead = false
					newNodes = SlabAppendOne(f.Slab, newNodes, bn.Arg0)
				}
				if bn.Arg1 != vPhi && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Block == hdrID {
					f.Nodes[bn.Arg1].Dead = false
					newNodes = SlabAppendOne(f.Slab, newNodes, bn.Arg1)
				}
			}
			newNodes = SlabAppendOne(f.Slab, newNodes, vNext)
		}
		hdr.Phis = hdr.Phis[:0]
		hdr.Nodes = newNodes
		hdr.IsLoopHdr = false
		hdr.LoopDepth = f.Blocks[preID].LoopDepth
		hdr.Preds = SlabAppendOne(f.Slab, nil, preID)
		hdr.Term = TermBranch
		hdr.TermCond = xID
		hdr.Succ0 = exitID
		hdr.Succ1 = trapID
		f.OpFlags |= FlagBitwise
		changed = true
	}
	if changed {
		f.ComputeRPO()
	}
	return changed
}

//go:noinline
func (f *Func) irKnownNonNeg64(v uint16, depth int) bool {
	if depth > 4 || v == NoVal || int(v) >= len(f.Nodes) {
		return false
	}
	nd := &f.Nodes[v]
	if nd.Dead {
		return false
	}
	switch nd.Op {
	case OpCopy:
		return f.irKnownNonNeg64(nd.Arg0, depth+1)
	case OpConstI64:
		return int64(nd.Imm64) >= 0
	case OpI64ExtendI32U, OpI64Clz, OpI64Ctz, OpI64Popcnt:
		return true
	case OpI64ExtendI32S:
		return f.irKnownLZ32(nd.Arg0) >= 1
	case OpI64And:
		if (nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 && int64(f.Nodes[nd.Arg1].Imm64) >= 0) ||
			(nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Op == OpConstI64 && int64(f.Nodes[nd.Arg0].Imm64) >= 0) {
			return true
		}
		return f.irKnownNonNeg64(nd.Arg0, depth+1) || f.irKnownNonNeg64(nd.Arg1, depth+1)
	case OpI64Or, OpI64Xor:
		return f.irKnownNonNeg64(nd.Arg0, depth+1) && f.irKnownNonNeg64(nd.Arg1, depth+1)
	case OpI64DivU:
		if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 && f.Nodes[nd.Arg1].Imm64 >= 2 {
			return true
		}
	case OpI64RemU:
		if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 && int64(f.Nodes[nd.Arg1].Imm64) > 0 {
			return true
		}
	case OpI64DivS, OpI64RemS:
		if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 && int64(f.Nodes[nd.Arg1].Imm64) > 0 {
			return f.irKnownNonNeg64(nd.Arg0, depth+1)
		}
	case OpI64ShrU:
		if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 && (f.Nodes[nd.Arg1].Imm64&63) >= 1 {
			return true
		}
		return f.irKnownNonNeg64(nd.Arg0, depth+1)
	case OpI64ShrS:
		return f.irKnownNonNeg64(nd.Arg0, depth+1)
	case OpLoad, OpGCV6StructGet, OpGCV6ArrayLoad:
		sub := nd.Sub &^ MemFlagMask
		return sub == MemI8U || sub == MemI16U || sub == MemI32U
	case OpSelect:
		return f.irKnownNonNeg64(nd.Arg0, depth+1) && f.irKnownNonNeg64(nd.Arg1, depth+1)
	}
	return false
}

// foldExactDivisibility lowers single-use constant-divisor remainder zero tests
// `(x % C) == 0` / `(x % C) != 0` into Granlund-Montgomery / Lemire exact
// multiplicative checks:
//   - Unsigned (or proven non-negative signed) C = d * 2^k (d >= 3 odd):
//     rotr(x * inv(d), k) <=u floor(MaxUint / C)
//   - Arbitrary signed odd C >= 3:
//     (x * inv(C) + limit) <=u 2*limit, where limit = floor(MaxInt / C)
//
// Replacing a 20-40 cycle div/rem or 2-multiply magic sequence with 1 multiply
// (+ optional 1 rotate/add) + 1 unsigned compare.
//
//go:noinline
func (f *zRareFunc) foldExactDivisibility() bool {
	if len(f.Nodes) >= MaxNodes-32 {
		return false
	}
	hasConstRem := false
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead || nd.Arg1 == NoVal {
			continue
		}
		if (nd.Op == OpI32RemU || nd.Op == OpI32RemS || nd.Op == OpI64RemU || nd.Op == OpI64RemS) &&
			f.Nodes[nd.Arg1].Op.IsConst() {
			hasConstRem = true
			break
		}
	}
	if !hasConstRem {
		return false
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	uses := SlabMake[uint16](f.TmpSlab, len(f.Nodes))
	incUse := func(v uint16) {
		if v != NoVal && int(v) < len(uses) {
			uses[v]++
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.TermCond != NoVal {
			incUse(b.TermCond)
		}
		for _, pnid := range b.Phis {
			if f.Nodes[pnid].Dead {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				incUse(f.PhiInputs[p.InStart+uint32(k)].Val)
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			f.VisitNodeArgs(nd, func(vp *uint16) { incUse(*vp) })
		}
	}

	modInv32 := func(d uint32) uint32 {
		inv := d
		inv *= 2 - d*inv
		inv *= 2 - d*inv
		inv *= 2 - d*inv
		inv *= 2 - d*inv
		return inv
	}
	modInv64 := func(d uint64) uint64 {
		inv := d
		inv *= 2 - d*inv
		inv *= 2 - d*inv
		inv *= 2 - d*inv
		inv *= 2 - d*inv
		inv *= 2 - d*inv
		return inv
	}

	changed := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if len(b.Nodes) < 2 {
			continue
		}
		var newNodes []uint16
		for ni, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || len(f.Nodes) >= MaxNodes-12 {
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			var remID uint16 = NoVal
			var eqZero bool
			var is64 bool
			switch nd.Op {
			case OpI32Eqz:
				remID, eqZero = nd.Arg0, true
			case OpI32Eq, OpI32Ne:
				if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
					if f.Nodes[nd.Arg1].Op == OpConstI32 && uint32(f.Nodes[nd.Arg1].Imm64) == 0 {
						remID, eqZero = nd.Arg0, nd.Op == OpI32Eq
					} else if f.Nodes[nd.Arg0].Op == OpConstI32 && uint32(f.Nodes[nd.Arg0].Imm64) == 0 {
						remID, eqZero = nd.Arg1, nd.Op == OpI32Eq
					}
				}
			case OpI64Eqz:
				remID, eqZero, is64 = nd.Arg0, true, true
			case OpI64Eq, OpI64Ne:
				if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
					if f.Nodes[nd.Arg1].Op == OpConstI64 && f.Nodes[nd.Arg1].Imm64 == 0 {
						remID, eqZero, is64 = nd.Arg0, nd.Op == OpI64Eq, true
					} else if f.Nodes[nd.Arg0].Op == OpConstI64 && f.Nodes[nd.Arg0].Imm64 == 0 {
						remID, eqZero, is64 = nd.Arg1, nd.Op == OpI64Eq, true
					}
				}
			}
			if remID == NoVal || int(remID) >= len(uses) || uses[remID] != 1 {
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			rn := &f.Nodes[remID]
			if rn.Dead || rn.Block != bid || rn.Arg0 == NoVal || rn.Arg1 == NoVal {
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			matched := false
			if !is64 && (rn.Op == OpI32RemU || rn.Op == OpI32RemS) && f.Nodes[rn.Arg1].Op == OpConstI32 {
				c := uint32(f.Nodes[rn.Arg1].Imm64)
				isSigned := rn.Op == OpI32RemS
				if c >= 3 && (c&(c-1)) != 0 && (!isSigned || int32(c) >= 3) {
					treatUnsigned := !isSigned || f.irKnownLZ32(rn.Arg0) > 0
					if treatUnsigned || (c&1) != 0 {
						if newNodes == nil {
							newNodes = SlabCap[uint16](f.Slab, len(b.Nodes)+8)
							newNodes = append(newNodes, b.Nodes[:ni]...)
						}
						addN := func(n Node) uint16 {
							id := uint16(len(f.Nodes))
							n.Block = bid
							n.PhysReg = RegNone
							n.HomeSlot = NoSlot
							f.Nodes = SlabAppendOne(f.Slab, f.Nodes, n)
							newNodes = append(newNodes, id)
							return id
						}
						x := rn.Arg0
						var lhs uint16
						var lim uint32
						if treatUnsigned {
							k := uint32(bits.TrailingZeros32(c))
							inv := modInv32(c >> k)
							lim = 0xFFFFFFFF / c
							invC := addN(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(inv), Remat: true})
							mul := addN(Node{Op: OpI32Mul, Typ: MtI32, Arg0: x, Arg1: invC})
							lhs = mul
							if k > 0 {
								kC := addN(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(k), Remat: true})
								lhs = addN(Node{Op: OpI32Rotr, Typ: MtI32, Arg0: mul, Arg1: kC})
							}
						} else {
							inv := modInv32(c)
							halfLim := 0x7FFFFFFF / c
							lim = halfLim * 2
							invC := addN(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(inv), Remat: true})
							mul := addN(Node{Op: OpI32Mul, Typ: MtI32, Arg0: x, Arg1: invC})
							biasC := addN(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(halfLim), Remat: true})
							lhs = addN(Node{Op: OpI32Add, Typ: MtI32, Arg0: mul, Arg1: biasC})
						}
						limC := addN(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(lim), Remat: true})
						nd = &f.Nodes[nid]
						if eqZero {
							nd.Op = OpI32LeU
						} else {
							nd.Op = OpI32GtU
						}
						nd.Typ = MtI32
						nd.Arg0 = lhs
						nd.Arg1 = limC
						nd.Arg2 = NoVal
						f.Nodes[remID].Dead = true
						newNodes = append(newNodes, nid)
						changed = true
						matched = true
					}
				}
			} else if is64 && (rn.Op == OpI64RemU || rn.Op == OpI64RemS) && f.Nodes[rn.Arg1].Op == OpConstI64 {
				c := f.Nodes[rn.Arg1].Imm64
				isSigned := rn.Op == OpI64RemS
				if c >= 3 && (c&(c-1)) != 0 && (!isSigned || int64(c) >= 3) {
					treatUnsigned := !isSigned || f.irKnownNonNeg64(rn.Arg0, 0)
					if treatUnsigned || (c&1) != 0 {
						if newNodes == nil {
							newNodes = SlabCap[uint16](f.Slab, len(b.Nodes)+8)
							newNodes = append(newNodes, b.Nodes[:ni]...)
						}
						addN := func(n Node) uint16 {
							id := uint16(len(f.Nodes))
							n.Block = bid
							n.PhysReg = RegNone
							n.HomeSlot = NoSlot
							f.Nodes = SlabAppendOne(f.Slab, f.Nodes, n)
							newNodes = append(newNodes, id)
							return id
						}
						x := rn.Arg0
						var lhs uint16
						var lim uint64
						if treatUnsigned {
							k := uint64(bits.TrailingZeros64(c))
							inv := modInv64(c >> k)
							lim = ^uint64(0) / c
							invC := addN(Node{Op: OpConstI64, Typ: MtI64, Imm64: inv, Remat: true})
							mul := addN(Node{Op: OpI64Mul, Typ: MtI64, Arg0: x, Arg1: invC})
							lhs = mul
							if k > 0 {
								kC := addN(Node{Op: OpConstI64, Typ: MtI64, Imm64: k, Remat: true})
								lhs = addN(Node{Op: OpI64Rotr, Typ: MtI64, Arg0: mul, Arg1: kC})
							}
						} else {
							inv := modInv64(c)
							halfLim := uint64(0x7FFFFFFFFFFFFFFF) / c
							lim = halfLim * 2
							invC := addN(Node{Op: OpConstI64, Typ: MtI64, Imm64: inv, Remat: true})
							mul := addN(Node{Op: OpI64Mul, Typ: MtI64, Arg0: x, Arg1: invC})
							biasC := addN(Node{Op: OpConstI64, Typ: MtI64, Imm64: halfLim, Remat: true})
							lhs = addN(Node{Op: OpI64Add, Typ: MtI64, Arg0: mul, Arg1: biasC})
						}
						limC := addN(Node{Op: OpConstI64, Typ: MtI64, Imm64: lim, Remat: true})
						nd = &f.Nodes[nid]
						if eqZero {
							nd.Op = OpI64LeU
						} else {
							nd.Op = OpI64GtU
						}
						nd.Typ = MtI32
						nd.Arg0 = lhs
						nd.Arg1 = limC
						nd.Arg2 = NoVal
						f.Nodes[remID].Dead = true
						newNodes = append(newNodes, nid)
						changed = true
						matched = true
					}
				}
			}
			if !matched && newNodes != nil {
				newNodes = append(newNodes, nid)
			}
		}
		if newNodes != nil {
			b.Nodes = newNodes
		}
		// Also handle direct branch on `(x % C)` (`br_if` branches when rem != 0).
		if b.Term == TermBranch && b.TermCond != NoVal && int(b.TermCond) < len(uses) && uses[b.TermCond] == 1 && len(f.Nodes) < MaxNodes-12 {
			remID := b.TermCond
			rn := &f.Nodes[remID]
			if !rn.Dead && rn.Block == bid && rn.Arg0 != NoVal && rn.Arg1 != NoVal &&
				(rn.Op == OpI32RemU || rn.Op == OpI32RemS) && f.Nodes[rn.Arg1].Op == OpConstI32 {
				c := uint32(f.Nodes[rn.Arg1].Imm64)
				isSigned := rn.Op == OpI32RemS
				if c >= 3 && (c&(c-1)) != 0 && (!isSigned || int32(c) >= 3) {
					treatUnsigned := !isSigned || f.irKnownLZ32(rn.Arg0) > 0
					if treatUnsigned || (c&1) != 0 {
						addEnd := func(n Node) uint16 {
							id := uint16(len(f.Nodes))
							n.Block = bid
							n.PhysReg = RegNone
							n.HomeSlot = NoSlot
							f.Nodes = SlabAppendOne(f.Slab, f.Nodes, n)
							b.Nodes = SlabAppendOne(f.Slab, b.Nodes, id)
							return id
						}
						x := rn.Arg0
						var lhs uint16
						var lim uint32
						if treatUnsigned {
							k := uint32(bits.TrailingZeros32(c))
							inv := modInv32(c >> k)
							lim = 0xFFFFFFFF / c
							invC := addEnd(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(inv), Remat: true})
							mul := addEnd(Node{Op: OpI32Mul, Typ: MtI32, Arg0: x, Arg1: invC})
							lhs = mul
							if k > 0 {
								kC := addEnd(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(k), Remat: true})
								lhs = addEnd(Node{Op: OpI32Rotr, Typ: MtI32, Arg0: mul, Arg1: kC})
							}
						} else {
							inv := modInv32(c)
							halfLim := 0x7FFFFFFF / c
							lim = halfLim * 2
							invC := addEnd(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(inv), Remat: true})
							mul := addEnd(Node{Op: OpI32Mul, Typ: MtI32, Arg0: x, Arg1: invC})
							biasC := addEnd(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(halfLim), Remat: true})
							lhs = addEnd(Node{Op: OpI32Add, Typ: MtI32, Arg0: mul, Arg1: biasC})
						}
						limC := addEnd(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(lim), Remat: true})
						cmpID := addEnd(Node{Op: OpI32GtU, Typ: MtI32, Arg0: lhs, Arg1: limC})
						b.TermCond = cmpID
						f.Nodes[remID].Dead = true
						changed = true
					}
				}
			}
		}
	}
	return changed
}

func (f *zRareFunc) lowerLoopConstDivRem() bool {
	if len(f.Nodes) >= MaxNodes-64 {
		return false
	}
	changed := f.foldExactDivisibility()
	// Count repeated non-loop constant divisors so straight-line helper functions
	// with >= 2 divisions by the same constant (e.g. 6x `/24`) also lower and
	// deduplicate their magic multiplier via dedupConstants + markConstRemat.
	var nonLoopDivK [16]uint64
	var nonLoopDivC [16]uint16
	nNonLoopDiv := 0
	hasRepeatedNonLoopDiv := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.LoopDepth > 0 {
			continue
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Arg1 == NoVal {
				continue
			}
			if (nd.Op == OpI32DivU || nd.Op == OpI32RemU || nd.Op == OpI32DivS || nd.Op == OpI32RemS ||
				nd.Op == OpI64DivU || nd.Op == OpI64RemU || nd.Op == OpI64DivS || nd.Op == OpI64RemS) && f.Nodes[nd.Arg1].Op.IsConst() {
				d := f.Nodes[nd.Arg1].Imm64
				if d == 0 || (d&(d-1)) == 0 {
					continue
				}
				found := false
				for i := 0; i < nNonLoopDiv; i++ {
					if nonLoopDivK[i] == d {
						nonLoopDivC[i]++
						if nonLoopDivC[i] >= 2 {
							hasRepeatedNonLoopDiv = true
						}
						found = true
						break
					}
				}
				if !found && nNonLoopDiv < len(nonLoopDivK) {
					nonLoopDivK[nNonLoopDiv] = d
					nonLoopDivC[nNonLoopDiv] = 1
					nNonLoopDiv++
				}
			}
		}
	}
	compactNonLoopDiv := len(f.Nodes) <= 256 && nNonLoopDiv > 0
	if compactNonLoopDiv {
		hasRepeatedNonLoopDiv = true
	}
	if !f.HasAnyLoop && !hasRepeatedNonLoopDiv {
		return changed
	}
	isRepeatedNonLoopDiv := func(d uint64) bool {
		if compactNonLoopDiv {
			return true
		}
		for i := 0; i < nNonLoopDiv; i++ {
			if nonLoopDivK[i] == d {
				return nonLoopDivC[i] >= 2
			}
		}
		return false
	}
	if f.HasAnyLoop {
		if f.simplifyPow2DivParityLoops() {
			changed = true
		}
	}
	type divKey struct {
		is64   bool
		signed bool
		x      uint16
		d      uint64
	}
	var remap map[uint16]uint16
	domReady := false
	var idomArr []int
	var rpoIdxArr []int
	ensureDom := func() {
		if domReady {
			return
		}
		domReady = true
		nBlks := len(f.Blocks)
		rpoIdxArr = make([]int, nBlks)
		for i := range rpoIdxArr {
			rpoIdxArr[i] = -1
		}
		for i, b0 := range f.RPO {
			rpoIdxArr[b0] = i
		}
		idomArr = make([]int, nBlks)
		for i := range idomArr {
			idomArr[i] = -1
		}
		idomArr[f.RPO[0]] = 0
		intersect := func(b1, b2 int) int {
			for b1 != b2 {
				for b1 > b2 {
					b1 = idomArr[f.RPO[b1]]
				}
				for b2 > b1 {
					b2 = idomArr[f.RPO[b2]]
				}
			}
			return b1
		}
		for ch := true; ch; {
			ch = false
			for i := 1; i < len(f.RPO); i++ {
				b0 := f.RPO[i]
				newIdom := -1
				for _, p := range f.Blocks[b0].Preds {
					if int(p) < nBlks && rpoIdxArr[p] >= 0 && idomArr[p] >= 0 {
						if newIdom < 0 {
							newIdom = rpoIdxArr[p]
						} else {
							newIdom = intersect(rpoIdxArr[p], newIdom)
						}
					}
				}
				if newIdom >= 0 && idomArr[b0] != newIdom {
					idomArr[b0] = newIdom
					ch = true
				}
			}
		}
	}
	dominates := func(a, b uint16) bool {
		if a == b {
			return true
		}
		aRPO := rpoIdxArr[a]
		if aRPO < 0 || rpoIdxArr[b] < 0 {
			return false
		}
		cur := b
		for steps := 0; steps <= len(f.RPO); steps++ {
			pr := idomArr[cur]
			if pr < 0 || pr < aRPO {
				return false
			}
			if pr == aRPO {
				return true
			}
			next := f.RPO[pr]
			if next == cur {
				return false
			}
			cur = next
		}
		return false
	}
	var pow2Ranges map[uint16][2]uint32
	var provenPosPow2Range func(v, useBlk uint16, depth int) (bool, uint32, uint32)
	provenPosPow2Range = func(v, useBlk uint16, depth int) (bool, uint32, uint32) {
		if depth > 6 || v == NoVal || int(v) >= len(f.Nodes) {
			return false, 0, 0
		}
		if r, ok := pow2Ranges[v]; ok {
			return true, r[0], r[1]
		}
		vn := &f.Nodes[v]
		if vn.Dead {
			return false, 0, 0
		}
		switch vn.Op {
		case OpConstI32:
			c := uint32(vn.Imm64)
			if c >= 1 && c <= 0x4000_0000 && (c&(c-1)) == 0 {
				return true, c, c
			}
		case OpCopy:
			return provenPosPow2Range(vn.Arg0, useBlk, depth+1)
		case OpSelect:
			ok0, lo0, hi0 := provenPosPow2Range(vn.Arg0, useBlk, depth+1)
			if !ok0 {
				return false, 0, 0
			}
			ok1, lo1, hi1 := provenPosPow2Range(vn.Arg1, useBlk, depth+1)
			if !ok1 {
				return false, 0, 0
			}
			if lo1 < lo0 {
				lo0 = lo1
			}
			if hi1 > hi0 {
				hi0 = hi1
			}
			return true, lo0, hi0
		case OpPhi:
			if int(vn.Block) < len(f.Blocks) && !f.Blocks[vn.Block].IsLoopHdr {
				pd := &f.Phis[vn.Arg0]
				if pd.InCount >= 1 && pd.InCount <= 4 {
					var lo, hi uint32 = 0x7FFF_FFFF, 0
					for k := uint16(0); k < pd.InCount; k++ {
						inp := f.PhiInputs[pd.InStart+uint32(k)]
						okI, loI, hiI := provenPosPow2Range(inp.Val, useBlk, depth+1)
						if !okI {
							return false, 0, 0
						}
						if loI < lo {
							lo = loI
						}
						if hiI > hi {
							hi = hiI
						}
					}
					if lo <= hi {
						return true, lo, hi
					}
				}
			}
		case OpI32DivS, OpI32DivU:
			if vn.Arg0 != NoVal && int(vn.Arg0) < len(f.Nodes) && f.Nodes[vn.Arg0].Op == OpConstI32 {
				c := uint32(f.Nodes[vn.Arg0].Imm64)
				if c >= 1 && c <= 0x4000_0000 && (c&(c-1)) == 0 {
					if ok1, lo1, hi1 := provenPosPow2Range(vn.Arg1, useBlk, depth+1); ok1 && hi1 <= c {
						return true, c / hi1, c / lo1
					}
				}
			}
		case OpI32ShrU:
			if vn.Arg0 != NoVal && int(vn.Arg0) < len(f.Nodes) && f.Nodes[vn.Arg0].Op == OpConstI32 &&
				vn.Arg1 != NoVal && int(vn.Arg1) < len(f.Nodes) && f.Nodes[vn.Arg1].Op == OpI32Ctz {
				c := uint32(f.Nodes[vn.Arg0].Imm64)
				if c >= 1 && c <= 0x4000_0000 && (c&(c-1)) == 0 {
					if ok1, lo1, hi1 := provenPosPow2Range(f.Nodes[vn.Arg1].Arg0, useBlk, depth+1); ok1 && hi1 <= c {
						return true, c / hi1, c / lo1
					}
				}
			}
			if vn.Arg1 != NoVal && int(vn.Arg1) < len(f.Nodes) && f.Nodes[vn.Arg1].Op == OpConstI32 {
				sh := uint32(f.Nodes[vn.Arg1].Imm64) & 31
				if ok0, lo0, hi0 := provenPosPow2Range(vn.Arg0, useBlk, depth+1); ok0 && (lo0>>sh) >= 1 {
					return true, lo0 >> sh, hi0 >> sh
				}
			}
		case OpI32Shl:
			if vn.Arg0 != NoVal && vn.Arg1 != NoVal &&
				f.Nodes[vn.Arg0].Op == OpConstI32 && uint32(f.Nodes[vn.Arg0].Imm64) == 1 {
				shn := &f.Nodes[vn.Arg1]
				if !shn.Dead && shn.Op == OpI32And {
					if shn.Arg1 != NoVal && f.Nodes[shn.Arg1].Op == OpConstI32 && uint32(f.Nodes[shn.Arg1].Imm64) <= 30 {
						return true, 1, uint32(1) << uint32(f.Nodes[shn.Arg1].Imm64)
					}
					if shn.Arg0 != NoVal && f.Nodes[shn.Arg0].Op == OpConstI32 && uint32(f.Nodes[shn.Arg0].Imm64) <= 30 {
						return true, 1, uint32(1) << uint32(f.Nodes[shn.Arg0].Imm64)
					}
				}
			}
			if vn.Arg1 != NoVal && int(vn.Arg1) < len(f.Nodes) && f.Nodes[vn.Arg1].Op == OpConstI32 {
				sh := uint32(f.Nodes[vn.Arg1].Imm64) & 31
				if ok0, lo0, hi0 := provenPosPow2Range(vn.Arg0, useBlk, depth+1); ok0 && (uint64(hi0)<<sh) <= 0x4000_0000 {
					return true, lo0 << sh, hi0 << sh
				}
			}
		}
		return false, 0, 0
	}
	provenPosPow2 := func(d, useBlk uint16) (ok bool, shiftNode uint16) {
		if d == NoVal || int(d) >= len(f.Nodes) {
			return false, NoVal
		}
		dn := &f.Nodes[d]
		if dn.Dead {
			return false, NoVal
		}
		if dn.Op == OpI32Shl && dn.Arg0 != NoVal && dn.Arg1 != NoVal &&
			f.Nodes[dn.Arg0].Op == OpConstI32 && uint32(f.Nodes[dn.Arg0].Imm64) == 1 {
			sh := dn.Arg1
			shn := &f.Nodes[sh]
			if !shn.Dead && shn.Op == OpI32And && shn.Arg1 != NoVal && f.Nodes[shn.Arg1].Op == OpConstI32 && uint32(f.Nodes[shn.Arg1].Imm64) <= 30 {
				return true, sh
			}
			if !shn.Dead && shn.Op == OpI32And && shn.Arg0 != NoVal && f.Nodes[shn.Arg0].Op == OpConstI32 && uint32(f.Nodes[shn.Arg0].Imm64) <= 30 {
				return true, sh
			}
		}
		if okR, _, _ := provenPosPow2Range(d, useBlk, 0); okR {
			return true, NoVal
		}
		if dn.Op != OpPhi {
			return false, NoVal
		}
		hdrID := dn.Block
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || hdr.Term != TermBranch || hdr.TermCond == NoVal ||
			hdr.Succ0 == NoBlock || hdr.Succ1 == NoBlock || hdr.Succ0 == hdr.Succ1 {
			return false, NoVal
		}
		pd := &f.Phis[dn.Arg0]
		if pd.InCount != 2 {
			return false, NoVal
		}
		var initVal, backVal, backPred uint16 = NoVal, NoVal, NoBlock
		for k := uint16(0); k < 2; k++ {
			inp := f.PhiInputs[pd.InStart+uint32(k)]
			if inp.Val != NoVal && int(inp.Val) < len(f.Nodes) && f.Nodes[inp.Val].Op == OpConstI32 && initVal == NoVal {
				initVal = inp.Val
			} else {
				backVal = inp.Val
				backPred = inp.Pred
			}
		}
		if initVal == NoVal || backVal == NoVal || backPred == NoBlock {
			return false, NoVal
		}
		c0 := uint32(f.Nodes[initVal].Imm64)
		if c0 == 0 || c0 > 0x4000_0000 || (c0&(c0-1)) != 0 {
			return false, NoVal
		}
		bn := &f.Nodes[backVal]
		if bn.Dead {
			return false, NoVal
		}
		var stepK uint32
		if bn.Op == OpI32Shl && bn.Arg0 == d && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op == OpConstI32 {
			stepK = uint32(f.Nodes[bn.Arg1].Imm64) & 31
		} else if bn.Op == OpI32Mul {
			var mulC uint32
			if bn.Arg0 == d && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op == OpConstI32 {
				mulC = uint32(f.Nodes[bn.Arg1].Imm64)
			} else if bn.Arg1 == d && bn.Arg0 != NoVal && f.Nodes[bn.Arg0].Op == OpConstI32 {
				mulC = uint32(f.Nodes[bn.Arg0].Imm64)
			}
			if mulC >= 2 && mulC <= 0x4000_0000 && (mulC&(mulC-1)) == 0 {
				stepK = uint32(bits.TrailingZeros32(mulC))
			}
		}
		if stepK == 0 || stepK > 30 {
			return false, NoVal
		}
		ensureDom()
		var bodySucc uint16 = NoBlock
		bodyIsTrue := false
		for edge := 0; edge < 2; edge++ {
			s := hdr.Succ0
			if edge == 1 {
				s = hdr.Succ1
			}
			sb := &f.Blocks[s]
			if len(sb.Preds) == 1 && sb.Preds[0] == hdrID && dominates(s, useBlk) && dominates(s, backPred) {
				bodySucc = s
				bodyIsTrue = edge == 0
				break
			}
		}
		if bodySucc == NoBlock {
			return false, NoVal
		}
		cond := hdr.TermCond
		isTrue := bodyIsTrue
		for hops := 0; hops < 2 && cond != NoVal && int(cond) < len(f.Nodes) && f.Nodes[cond].Op == OpI32Eqz; hops++ {
			cond = f.Nodes[cond].Arg0
			isTrue = !isTrue
		}
		if cond == NoVal || int(cond) >= len(f.Nodes) || f.Nodes[cond].Dead {
			return false, NoVal
		}
		cn := &f.Nodes[cond]
		op := cn.Op
		if op < OpI32Eq || op > OpI32GeU {
			return false, NoVal
		}
		if !isTrue {
			op = InvertIntCmpOp(op)
		}
		var limC uint16 = NoVal
		if cn.Arg0 == d {
			limC = cn.Arg1
		} else if cn.Arg1 == d {
			limC = cn.Arg0
			op = SwapIntCmpOp(op)
		}
		if limC == NoVal || int(limC) >= len(f.Nodes) || f.Nodes[limC].Op != OpConstI32 {
			return false, NoVal
		}
		var maxBodyVal int64
		switch op {
		case OpI32LeS:
			maxBodyVal = int64(int32(f.Nodes[limC].Imm64))
		case OpI32LtS:
			maxBodyVal = int64(int32(f.Nodes[limC].Imm64)) - 1
		case OpI32LeU:
			u := uint32(f.Nodes[limC].Imm64)
			if u > 0x4000_0000 {
				return false, NoVal
			}
			maxBodyVal = int64(u)
		case OpI32LtU:
			u := uint32(f.Nodes[limC].Imm64)
			if u == 0 || u-1 > 0x4000_0000 {
				return false, NoVal
			}
			maxBodyVal = int64(u - 1)
		default:
			return false, NoVal
		}
		if maxBodyVal <= 0 || maxBodyVal > 0x4000_0000 {
			return false, NoVal
		}
		if (uint64(maxBodyVal) << stepK) >= 0x8000_0000 {
			return false, NoVal
		}
		return true, NoVal
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if len(b.Nodes) == 0 || (b.LoopDepth == 0 && !hasRepeatedNonLoopDiv) {
			continue
		}
		hasCand := false
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Arg1 == NoVal {
				continue
			}
			if (nd.Op == OpI32DivU || nd.Op == OpI32RemU || nd.Op == OpI64DivU || nd.Op == OpI64RemU ||
				nd.Op == OpI32DivS || nd.Op == OpI32RemS || nd.Op == OpI64DivS || nd.Op == OpI64RemS) && f.Nodes[nd.Arg1].Op.IsConst() {
				if b.LoopDepth > 0 || isRepeatedNonLoopDiv(f.Nodes[nd.Arg1].Imm64) {
					hasCand = true
					break
				}
			}
			if b.LoopDepth > 0 && (nd.Op == OpI32DivS || nd.Op == OpI32RemS || nd.Op == OpI32DivU || nd.Op == OpI32RemU) &&
				!f.Nodes[nd.Arg1].Op.IsConst() {
				switch f.Nodes[nd.Arg1].Op {
				case OpPhi, OpI32Shl, OpSelect, OpCopy, OpI32DivS, OpI32DivU, OpI32ShrU:
					hasCand = true
				}
				if hasCand {
					break
				}
			}
		}
		if !hasCand {
			continue
		}
		var qCache map[divKey]uint16
		var pow2Sh map[uint16]uint16
		var pow2Mask map[uint16]uint16
		newNodes := SlabCap[uint16](f.Slab, len(b.Nodes)+8)
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || len(f.Nodes) >= MaxNodes-16 {
				newNodes = append(newNodes, nid)
				continue
			}
			// Ring-buffer induction modulo: `phi = (phi + c) % d` where `0 <= phi_init < d`
			// and `1 <= c <= d` collapses from UDIV/magic-mul to `t = phi + c; select(t-d, t, t >=u d)`.
			if (nd.Op == OpI32RemU || nd.Op == OpI32RemS) && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
				an := &f.Nodes[nd.Arg0]
				dn := &f.Nodes[nd.Arg1]
				if !an.Dead && !dn.Dead && an.Op == OpI32Add && an.Arg0 != NoVal && an.Arg1 != NoVal {
					var phiID uint16 = NoVal
					var cVal uint32
					if f.Nodes[an.Arg0].Op == OpPhi && f.Nodes[an.Arg1].Op == OpConstI32 {
						phiID, cVal = an.Arg0, uint32(f.Nodes[an.Arg1].Imm64)
					} else if f.Nodes[an.Arg1].Op == OpPhi && f.Nodes[an.Arg0].Op == OpConstI32 {
						phiID, cVal = an.Arg1, uint32(f.Nodes[an.Arg0].Imm64)
					}
					if phiID != NoVal && cVal >= 1 && cVal <= 0x3FFF_FFFF {
						pnd := &f.Nodes[phiID]
						hdr := &f.Blocks[pnd.Block]
						pd := &f.Phis[pnd.Arg0]
						if !pnd.Dead && hdr.IsLoopHdr && pd.InCount == 2 {
							var initV uint16 = NoVal
							hasSelf := false
							for k := uint16(0); k < 2; k++ {
								v := f.PhiInputs[pd.InStart+uint32(k)].Val
								if v == nid {
									hasSelf = true
								} else {
									initV = v
								}
							}
							if hasSelf && initV != NoVal && int(initV) < len(f.Nodes) {
								inNd := &f.Nodes[initV]
								okRing := false
								if dn.Op == OpConstI32 {
									d := uint32(dn.Imm64)
									maxD := uint32(0x7FFF_FFFF)
									if nd.Op == OpI32RemS {
										maxD = 0x3FFF_FFFF
									}
									if d >= 3 && (d&(d-1)) != 0 && d <= maxD && cVal <= d {
										if inNd.Op == OpConstI32 && uint32(inNd.Imm64) < d {
											okRing = true
										} else if inNd.Op == OpI32RemU && inNd.Arg1 != NoVal && f.Nodes[inNd.Arg1].Op == OpConstI32 && uint32(f.Nodes[inNd.Arg1].Imm64) == d {
											okRing = true
										}
									}
								} else if nd.Op == OpI32RemU && cVal == 1 && inNd.Op == OpConstI32 && inNd.Imm64 == 0 && dn.Block != bid && dn.Block != pnd.Block {
									// Dynamic loop-invariant d with init=0, c=1: safe iff d != 0 is dominated.
									ensureDom()
									if dominates(dn.Block, pnd.Block) {
										// Check if any dominating edge proves d != 0 (d > 0, x <u d, d != 0).
										cur := pnd.Block
										for steps := 0; steps < 8 && cur != NoBlock; steps++ {
											if len(f.Blocks[cur].Preds) == 1 {
												pr := f.Blocks[cur].Preds[0]
												pb := &f.Blocks[pr]
												if pb.Term == TermBranch && pb.TermCond != NoVal {
													cn := &f.Nodes[pb.TermCond]
													isT := pb.Succ0 == cur
													if !cn.Dead {
														if (cn.Op == OpI32Ne && isT || cn.Op == OpI32Eq && !isT) &&
															((cn.Arg0 == nd.Arg1 && f.Nodes[cn.Arg1].Op == OpConstI32 && f.Nodes[cn.Arg1].Imm64 == 0) ||
																(cn.Arg1 == nd.Arg1 && f.Nodes[cn.Arg0].Op == OpConstI32 && f.Nodes[cn.Arg0].Imm64 == 0)) {
															okRing = true
															break
														}
														if cn.Op == OpI32Eqz && !isT && cn.Arg0 == nd.Arg1 {
															okRing = true
															break
														}
														if ((cn.Op == OpI32GtS || cn.Op == OpI32GtU) && isT || (cn.Op == OpI32LeS || cn.Op == OpI32LeU) && !isT) &&
															cn.Arg0 == nd.Arg1 && f.Nodes[cn.Arg1].Op == OpConstI32 && int32(f.Nodes[cn.Arg1].Imm64) >= 0 {
															okRing = true
															break
														}
														if ((cn.Op == OpI32LtS || cn.Op == OpI32LtU) && isT || (cn.Op == OpI32GeS || cn.Op == OpI32GeU) && !isT) &&
															cn.Arg1 == nd.Arg1 && f.Nodes[cn.Arg0].Op == OpConstI32 && int32(f.Nodes[cn.Arg0].Imm64) >= 0 {
															okRing = true
															break
														}
														if (cn.Op == OpI32LtU && isT || cn.Op == OpI32GeU && !isT) && cn.Arg1 == nd.Arg1 {
															okRing = true
															break
														}
													}
												}
												cur = pr
												continue
											}
											break
										}
									}
								}
								if okRing {
									tID := nd.Arg0
									dID := nd.Arg1
									subID := uint16(len(f.Nodes))
									f.Nodes = SlabAppendOne(f.Slab,

										f.Nodes, Node{
											Op: OpI32Sub, Typ: MtI32, Arg0: tID, Arg1: dID, Block: bid,
											PhysReg: RegNone, HomeSlot: NoSlot,
										})
									cmpID := uint16(len(f.Nodes))
									f.Nodes = SlabAppendOne(f.Slab,

										f.Nodes, Node{
											Op: OpI32GeU, Typ: MtI32, Arg0: tID, Arg1: dID, Block: bid,
											PhysReg: RegNone, HomeSlot: NoSlot,
										})
									newNodes = append(newNodes, subID, cmpID, nid)
									nd = &f.Nodes[nid]
									nd.Op = OpSelect
									nd.Arg0 = subID
									nd.Arg1 = tID
									nd.Arg2 = cmpID
									nd.Sub = 0
									changed = true
									continue
								}
							}
						}
					}
				}
			}
			if (nd.Op == OpI32DivU || nd.Op == OpI32RemU) && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 && (b.LoopDepth > 0 || isRepeatedNonLoopDiv(f.Nodes[nd.Arg1].Imm64)) {
				d := uint32(f.Nodes[nd.Arg1].Imm64)
				if d >= 3 && (d&(d-1)) != 0 {
					magic, shift, add := railcore.MagicU(uint64(d), 32)
					use64Magic := add || shift >= 32
					if use64Magic {
						if lz := f.irKnownLZ32(nd.Arg0); lz >= 1 {
							maxX := uint64((uint32(1) << (32 - lz)) - 1)
							m := ((uint64(1) << 32) + uint64(d) - 1) / uint64(d)
							err := m*uint64(d) - (uint64(1) << 32)
							if m <= 0xFFFFFFFF && (err == 0 || maxX < (uint64(1)<<32)/err) {
								magic, shift, use64Magic = m, 0, false
							}
						}
					}
					if !use64Magic || len(f.Nodes) < MaxNodes-24 {
						x := nd.Arg0
						isRem := nd.Op == OpI32RemU
						key := divKey{is64: false, x: x, d: uint64(d)}
						if qCache == nil {
							qCache = make(map[divKey]uint16, 4)
						}
						qID, haveQ := qCache[key]
						if !haveQ {
							if !use64Magic {
								cMag := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpConstI32, Typ: MtI32, Imm64: magic, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
									})
								newNodes = append(newNodes, cMag)
								if !isRem {
									nd = &f.Nodes[nid]
									nd.Op = OpI32Umulh
									nd.Sub = uint8(shift)
									nd.Arg0 = x
									nd.Arg1 = cMag
									qCache[key] = nid
									newNodes = append(newNodes, nid)
									changed = true
									continue
								}
								qID = uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI32Umulh, Typ: MtI32, Sub: uint8(shift), Arg0: x, Arg1: cMag, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								newNodes = append(newNodes, qID)
								qCache[key] = qID
							} else {
								// Exact 64-bit UMULH quotient for any non-pow2 uint32 d >= 3:
								// floor(uint64(x) * (floor((2^64-1)/d) + 1) / 2^64) == x / d.
								// Emitting cMag64 as an SSA OpConstI64 lets LICM hoist the 4x MOVZ/MOVK
								// out of the loop instead of rematerializing it on every iteration!
								mag64 := (^uint64(0))/uint64(d) + 1
								cMag64 := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpConstI64, Typ: MtI64, Imm64: mag64, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
									})
								x64 := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI64ExtendI32U, Typ: MtI64, Arg0: x, Arg1: NoVal, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								q64 := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI64Umulh, Typ: MtI64, Arg0: x64, Arg1: cMag64, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								newNodes = append(newNodes, cMag64, x64, q64)
								if !isRem {
									nd = &f.Nodes[nid]
									nd.Op = OpI32WrapI64
									nd.Arg0 = q64
									nd.Arg1 = NoVal
									qCache[key] = nid
									newNodes = append(newNodes, nid)
									changed = true
									continue
								}
								qID = uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI32WrapI64, Typ: MtI32, Arg0: q64, Arg1: NoVal, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								newNodes = append(newNodes, qID)
								qCache[key] = qID
							}
						} else if !isRem {
							if remap == nil {
								remap = make(map[uint16]uint16, 4)
							}
							remap[nid] = qID
							f.Nodes[nid].Dead = true
							changed = true
							continue
						}
						// Emit rem = x - (q * d) -> fuses into MSUB!
						cD := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: uint64(d), Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
							})
						newNodes = append(newNodes, cD)
						prodID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpI32Mul, Typ: MtI32, Arg0: qID, Arg1: cD, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						newNodes = append(newNodes, prodID)
						nd = &f.Nodes[nid]
						nd.Op = OpI32Sub
						nd.Arg0 = x
						nd.Arg1 = prodID
						newNodes = append(newNodes, nid)
						changed = true
						continue
					}
				}
			} else if (nd.Op == OpI64DivU || nd.Op == OpI64RemU ||
				((nd.Op == OpI64DivS || nd.Op == OpI64RemS) && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 && int64(f.Nodes[nd.Arg1].Imm64) >= 2 && f.irKnownNonNeg64(nd.Arg0, 0))) &&
				nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 && (b.LoopDepth > 0 || isRepeatedNonLoopDiv(f.Nodes[nd.Arg1].Imm64)) {
				d := f.Nodes[nd.Arg1].Imm64
				if (nd.Op == OpI64DivS || nd.Op == OpI64RemS) && (d&(d-1)) == 0 {
					cID := uint16(len(f.Nodes))
					var newOp Op
					var cVal uint64
					if nd.Op == OpI64DivS {
						newOp, cVal = OpI64ShrU, uint64(bits.TrailingZeros64(d))
					} else {
						newOp, cVal = OpI64And, d-1
					}
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpConstI64, Typ: MtI64, Imm64: cVal, Block: bid,
						PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
					})
					newNodes = append(newNodes, cID)
					nd = &f.Nodes[nid]
					nd.Op = newOp
					nd.Arg1 = cID
					newNodes = append(newNodes, nid)
					changed = true
					continue
				}
				if nd.Op == OpI64DivS {
					nd.Op = OpI64DivU
				} else if nd.Op == OpI64RemS {
					nd.Op = OpI64RemU
				}
				if d >= 3 && (d&(d-1)) != 0 {
					if magic, shift, add := railcore.MagicU(d, 64); shift < 64 && (!add || len(f.Nodes) < MaxNodes-24) {
						x := nd.Arg0
						isRem := nd.Op == OpI64RemU
						key := divKey{is64: true, x: x, d: d}
						if qCache == nil {
							qCache = make(map[divKey]uint16, 4)
						}
						qID, haveQ := qCache[key]
						if !haveQ {
							cMag := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpConstI64, Typ: MtI64, Imm64: magic, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
								})
							newNodes = append(newNodes, cMag)
							if !isRem && !add && shift == 0 {
								nd = &f.Nodes[nid]
								nd.Op = OpI64Umulh
								nd.Arg0 = x
								nd.Arg1 = cMag
								qCache[key] = nid
								newNodes = append(newNodes, nid)
								changed = true
								continue
							}
							hiID := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpI64Umulh, Typ: MtI64, Arg0: x, Arg1: cMag, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
							newNodes = append(newNodes, hiID)
							qID = hiID
							if add {
								// Exact Warren/Granlund add-overflow fixup:
								// t = ((x - hi) >> 1) + hi; q = t >> shift
								diffID := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI64Sub, Typ: MtI64, Arg0: x, Arg1: hiID, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								cOne := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpConstI64, Typ: MtI64, Imm64: 1, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
									})
								halfID := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI64ShrU, Typ: MtI64, Arg0: diffID, Arg1: cOne, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								newNodes = append(newNodes, diffID, cOne, halfID)
								if !isRem && shift == 0 {
									nd = &f.Nodes[nid]
									nd.Op = OpI64Add
									nd.Arg0 = hiID
									nd.Arg1 = halfID
									qCache[key] = nid
									newNodes = append(newNodes, nid)
									changed = true
									continue
								}
								sumID := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI64Add, Typ: MtI64, Arg0: hiID, Arg1: halfID, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								newNodes = append(newNodes, sumID)
								qID = sumID
							}
							if shift > 0 {
								cSh := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpConstI64, Typ: MtI64, Imm64: uint64(shift), Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
									})
								newNodes = append(newNodes, cSh)
								if !isRem {
									nd = &f.Nodes[nid]
									nd.Op = OpI64ShrU
									nd.Arg0 = qID
									nd.Arg1 = cSh
									qCache[key] = nid
									newNodes = append(newNodes, nid)
									changed = true
									continue
								}
								inQ := qID
								qID = uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI64ShrU, Typ: MtI64, Arg0: inQ, Arg1: cSh, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								newNodes = append(newNodes, qID)
							}
							qCache[key] = qID
						} else if !isRem {
							if remap == nil {
								remap = make(map[uint16]uint16, 4)
							}
							remap[nid] = qID
							f.Nodes[nid].Dead = true
							changed = true
							continue
						}
						cD := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI64, Typ: MtI64, Imm64: d, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
							})
						newNodes = append(newNodes, cD)
						prodID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpI64Mul, Typ: MtI64, Arg0: qID, Arg1: cD, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						newNodes = append(newNodes, prodID)
						nd = &f.Nodes[nid]
						nd.Op = OpI64Sub
						nd.Arg0 = x
						nd.Arg1 = prodID
						newNodes = append(newNodes, nid)
						changed = true
						continue
					}
				}
			} else if (nd.Op == OpI32DivS || nd.Op == OpI32RemS) && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 && (b.LoopDepth > 0 || isRepeatedNonLoopDiv(f.Nodes[nd.Arg1].Imm64)) {
				sc32 := int32(f.Nodes[nd.Arg1].Imm64)
				neg := sc32 < 0
				ad := uint64(sc32)
				if neg && sc32 != -2147483648 {
					ad = uint64(-int64(sc32))
				}
				if sc32 != -2147483648 && ad >= 2 && (ad&(ad-1)) == 0 && len(f.Nodes) < MaxNodes-16 {
					// When dividend is proven non-negative, signed div/rem by ±2^k
					// collapses to a single ShrU / And with zero IR bloat. For
					// possibly-negative values, leave OpI32DivS/RemS intact so
					// loop unrolling isn't penalized and the backend emits its
					// compact native 2-3 instruction sequence.
					x := nd.Arg0
					isRem := nd.Op == OpI32RemS
					nonNeg := f.irKnownLZ32(x) >= 1
					k := uint64(bits.TrailingZeros64(ad))
					if nonNeg {
						if isRem {
							cMask := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpConstI32, Typ: MtI32, Imm64: ad - 1, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
								})
							newNodes = append(newNodes, cMask)
							nd = &f.Nodes[nid]
							nd.Op = OpI32And
							nd.Arg0 = x
							nd.Arg1 = cMask
							newNodes = append(newNodes, nid)
							changed = true
							continue
						}
						cSh := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: k, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
							})
						newNodes = append(newNodes, cSh)
						if !neg {
							nd = &f.Nodes[nid]
							nd.Op = OpI32ShrU
							nd.Arg0 = x
							nd.Arg1 = cSh
							newNodes = append(newNodes, nid)
							changed = true
							continue
						}
						qPos := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpI32ShrU, Typ: MtI32, Arg0: x, Arg1: cSh, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						cZero := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: 0, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
							})
						newNodes = append(newNodes, qPos, cZero)
						nd = &f.Nodes[nid]
						nd.Op = OpI32Sub
						nd.Arg0 = cZero
						nd.Arg1 = qPos
						newNodes = append(newNodes, nid)
						changed = true
						continue
					}
				}
				if sc32 != -2147483648 && ad >= 3 && (ad&(ad-1)) != 0 && len(f.Nodes) < MaxNodes-24 {
					x := nd.Arg0
					isRem := nd.Op == OpI32RemS
					nonNeg := f.irKnownLZ32(x) >= 1
					key := divKey{is64: false, signed: !nonNeg, x: x, d: ad}
					if qCache == nil {
						qCache = make(map[divKey]uint16, 4)
					}
					qPos, haveQ := qCache[key]
					if !haveQ {
						if nonNeg {
							// x >= 0: trunc(x / ad) == uint32(x) / uint32(ad), skip sign adjustment!
							d32 := uint32(ad)
							magic, shift, add := railcore.MagicU(ad, 32)
							use64Magic := add || shift >= 32
							if use64Magic {
								lz := f.irKnownLZ32(x)
								maxX := uint64((uint32(1) << (32 - lz)) - 1)
								m := ((uint64(1) << 32) + ad - 1) / ad
								err := m*ad - (uint64(1) << 32)
								if m <= 0xFFFFFFFF && (err == 0 || maxX < (uint64(1)<<32)/err) {
									magic, shift, use64Magic = m, 0, false
								}
							}
							if !use64Magic {
								cMag := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpConstI32, Typ: MtI32, Imm64: magic, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
									})
								newNodes = append(newNodes, cMag)
								if !isRem && !neg {
									nd = &f.Nodes[nid]
									nd.Op = OpI32Umulh
									nd.Sub = uint8(shift)
									nd.Arg0 = x
									nd.Arg1 = cMag
									qCache[key] = nid
									newNodes = append(newNodes, nid)
									changed = true
									continue
								}
								qPos = uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI32Umulh, Typ: MtI32, Sub: uint8(shift), Arg0: x, Arg1: cMag, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								newNodes = append(newNodes, qPos)
								qCache[key] = qPos
							} else {
								mag64 := (^uint64(0))/uint64(d32) + 1
								cMag64 := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpConstI64, Typ: MtI64, Imm64: mag64, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
									})
								x64 := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI64ExtendI32U, Typ: MtI64, Arg0: x, Arg1: NoVal, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								q64 := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI64Umulh, Typ: MtI64, Arg0: x64, Arg1: cMag64, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								newNodes = append(newNodes, cMag64, x64, q64)
								if !isRem && !neg {
									nd = &f.Nodes[nid]
									nd.Op = OpI32WrapI64
									nd.Arg0 = q64
									nd.Arg1 = NoVal
									qCache[key] = nid
									newNodes = append(newNodes, nid)
									changed = true
									continue
								}
								qPos = uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI32WrapI64, Typ: MtI32, Arg0: q64, Arg1: NoVal, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								newNodes = append(newNodes, qPos)
								qCache[key] = qPos
							}
						} else {
							magic, shift, addN := railcore.MagicS(ad, 32)
							cMag := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpConstI32, Typ: MtI32, Imm64: uint64(uint32(int32(magic))), Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
								})
							newNodes = append(newNodes, cMag)
							var hiID uint16
							if !addN && shift < 32 {
								hiID = uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI32Smulh, Typ: MtI32, Sub: uint8(shift), Arg0: x, Arg1: cMag, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								newNodes = append(newNodes, hiID)
							} else {
								hi0 := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI32Smulh, Typ: MtI32, Sub: 0, Arg0: x, Arg1: cMag, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								sumID := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI32Add, Typ: MtI32, Arg0: hi0, Arg1: x, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								newNodes = append(newNodes, hi0, sumID)
								hiID = sumID
								if shift > 0 {
									cSh := uint16(len(f.Nodes))
									f.Nodes = SlabAppendOne(f.Slab,

										f.Nodes, Node{
											Op: OpConstI32, Typ: MtI32, Imm64: uint64(shift), Block: bid,
											PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
										})
									hiID = uint16(len(f.Nodes))
									f.Nodes = SlabAppendOne(f.Slab,

										f.Nodes, Node{
											Op: OpI32ShrS, Typ: MtI32, Arg0: sumID, Arg1: cSh, Block: bid,
											PhysReg: RegNone, HomeSlot: NoSlot,
										})
									newNodes = append(newNodes, cSh, hiID)
								}
							}
							c31 := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpConstI32, Typ: MtI32, Imm64: 31, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
								})
							sgnID := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpI32ShrU, Typ: MtI32, Arg0: hiID, Arg1: c31, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
							newNodes = append(newNodes, c31, sgnID)
							if !isRem && !neg {
								nd = &f.Nodes[nid]
								nd.Op = OpI32Add
								nd.Arg0 = hiID
								nd.Arg1 = sgnID
								qCache[key] = nid
								newNodes = append(newNodes, nid)
								changed = true
								continue
							}
							qPos = uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpI32Add, Typ: MtI32, Arg0: hiID, Arg1: sgnID, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
							newNodes = append(newNodes, qPos)
							qCache[key] = qPos
						}
					} else if !isRem && !neg {
						if remap == nil {
							remap = make(map[uint16]uint16, 4)
						}
						remap[nid] = qPos
						f.Nodes[nid].Dead = true
						changed = true
						continue
					}
					if !isRem {
						// neg == true: q = 0 - qPos
						c0 := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: 0, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
							})
						newNodes = append(newNodes, c0)
						nd = &f.Nodes[nid]
						nd.Op = OpI32Sub
						nd.Arg0 = c0
						nd.Arg1 = qPos
						newNodes = append(newNodes, nid)
						changed = true
						continue
					}
					// rem = x - qPos * ad (identical for +ad and -ad) -> fuses into MSUB32!
					cD := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpConstI32, Typ: MtI32, Imm64: ad, Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
						})
					prodID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpI32Mul, Typ: MtI32, Arg0: qPos, Arg1: cD, Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot,
						})
					newNodes = append(newNodes, cD, prodID)
					nd = &f.Nodes[nid]
					nd.Op = OpI32Sub
					nd.Arg0 = x
					nd.Arg1 = prodID
					newNodes = append(newNodes, nid)
					changed = true
					continue
				}
			} else if (nd.Op == OpI64DivS || nd.Op == OpI64RemS) && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 && (b.LoopDepth > 0 || isRepeatedNonLoopDiv(f.Nodes[nd.Arg1].Imm64)) {
				sc64 := int64(f.Nodes[nd.Arg1].Imm64)
				neg := sc64 < 0
				ad := uint64(sc64)
				if neg && sc64 != -1<<63 {
					ad = uint64(-sc64)
				}
				if sc64 != -1<<63 && ad >= 3 && (ad&(ad-1)) != 0 && len(f.Nodes) < MaxNodes-24 {
					x := nd.Arg0
					isRem := nd.Op == OpI64RemS
					key := divKey{is64: true, signed: true, x: x, d: ad}
					if qCache == nil {
						qCache = make(map[divKey]uint16, 4)
					}
					qPos, haveQ := qCache[key]
					if !haveQ {
						magic, shift, addN := railcore.MagicS(ad, 64)
						cMag := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI64, Typ: MtI64, Imm64: uint64(magic), Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
							})
						newNodes = append(newNodes, cMag)
						var hiID uint16
						if !addN && shift < 64 {
							hiID = uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpI64Smulh, Typ: MtI64, Sub: uint8(shift), Arg0: x, Arg1: cMag, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
							newNodes = append(newNodes, hiID)
						} else {
							hi0 := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpI64Smulh, Typ: MtI64, Sub: 0, Arg0: x, Arg1: cMag, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
							sumID := uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab,

								f.Nodes, Node{
									Op: OpI64Add, Typ: MtI64, Arg0: hi0, Arg1: x, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
							newNodes = append(newNodes, hi0, sumID)
							hiID = sumID
							if shift > 0 {
								cSh := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpConstI64, Typ: MtI64, Imm64: uint64(shift), Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
									})
								hiID = uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab,

									f.Nodes, Node{
										Op: OpI64ShrS, Typ: MtI64, Arg0: sumID, Arg1: cSh, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
								newNodes = append(newNodes, cSh, hiID)
							}
						}
						c63 := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI64, Typ: MtI64, Imm64: 63, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
							})
						sgnID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpI64ShrU, Typ: MtI64, Arg0: hiID, Arg1: c63, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						newNodes = append(newNodes, c63, sgnID)
						if !isRem && !neg {
							nd = &f.Nodes[nid]
							nd.Op = OpI64Add
							nd.Arg0 = hiID
							nd.Arg1 = sgnID
							qCache[key] = nid
							newNodes = append(newNodes, nid)
							changed = true
							continue
						}
						qPos = uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpI64Add, Typ: MtI64, Arg0: hiID, Arg1: sgnID, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						newNodes = append(newNodes, qPos)
						qCache[key] = qPos
					} else if !isRem && !neg {
						if remap == nil {
							remap = make(map[uint16]uint16, 4)
						}
						remap[nid] = qPos
						f.Nodes[nid].Dead = true
						changed = true
						continue
					}
					if !isRem {
						c0 := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI64, Typ: MtI64, Imm64: 0, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
							})
						newNodes = append(newNodes, c0)
						nd = &f.Nodes[nid]
						nd.Op = OpI64Sub
						nd.Arg0 = c0
						nd.Arg1 = qPos
						newNodes = append(newNodes, nid)
						changed = true
						continue
					}
					cD := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpConstI64, Typ: MtI64, Imm64: ad, Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
						})
					prodID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
							Op: OpI64Mul, Typ: MtI64, Arg0: qPos, Arg1: cD, Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot,
						})
					newNodes = append(newNodes, cD, prodID)
					nd = &f.Nodes[nid]
					nd.Op = OpI64Sub
					nd.Arg0 = x
					nd.Arg1 = prodID
					newNodes = append(newNodes, nid)
					changed = true
					continue
				}
			} else if (nd.Op == OpI32DivS || nd.Op == OpI32RemS || nd.Op == OpI32DivU || nd.Op == OpI32RemU) &&
				nd.Arg0 != NoVal && nd.Arg1 != NoVal && !f.Nodes[nd.Arg1].Op.IsConst() {
				dID := nd.Arg1
				if okP2, knownSh := provenPosPow2(dID, bid); okP2 {
					x := nd.Arg0
					if (nd.Op == OpI32DivU || nd.Op == OpI32DivS) && f.Nodes[x].Op == OpConstI32 {
						cx := uint32(f.Nodes[x].Imm64)
						if cx >= 1 && cx <= 0x4000_0000 && (cx&(cx-1)) == 0 {
							if okR, loR, hiR := provenPosPow2Range(dID, bid, 0); okR && hiR <= cx {
								if pow2Ranges == nil {
									pow2Ranges = make(map[uint16][2]uint32, 4)
								}
								pow2Ranges[nid] = [2]uint32{cx / hiR, cx / loR}
							}
						}
					}
					getSh := func() uint16 {
						if knownSh != NoVal {
							return knownSh
						}
						if s, ok := pow2Sh[dID]; ok {
							return s
						}
						if pow2Sh == nil {
							pow2Sh = make(map[uint16]uint16, 2)
						}
						s := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpI32Ctz, Typ: MtI32, Arg0: dID, Arg1: NoVal, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						newNodes = append(newNodes, s)
						pow2Sh[dID] = s
						return s
					}
					getMask := func() uint16 {
						if m, ok := pow2Mask[dID]; ok {
							return m
						}
						if pow2Mask == nil {
							pow2Mask = make(map[uint16]uint16, 2)
						}
						c1 := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: 1, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
							})
						newNodes = append(newNodes, c1)
						m := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpI32Sub, Typ: MtI32, Arg0: dID, Arg1: c1, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						newNodes = append(newNodes, m)
						pow2Mask[dID] = m
						return m
					}
					switch nd.Op {
					case OpI32DivU:
						sh := getSh()
						nd = &f.Nodes[nid]
						nd.Op = OpI32ShrU
						nd.Arg0 = x
						nd.Arg1 = sh
						newNodes = append(newNodes, nid)
						changed = true
						continue
					case OpI32RemU:
						mask := getMask()
						nd = &f.Nodes[nid]
						nd.Op = OpI32And
						nd.Arg0 = x
						nd.Arg1 = mask
						newNodes = append(newNodes, nid)
						changed = true
						continue
					case OpI32DivS, OpI32RemS:
						isRem := nd.Op == OpI32RemS
						sh := getSh()
						var qSrc uint16
						if f.irKnownLZ32(x) >= 1 {
							if !isRem {
								nd = &f.Nodes[nid]
								nd.Op = OpI32ShrU
								nd.Arg0 = x
								nd.Arg1 = sh
								newNodes = append(newNodes, nid)
								changed = true
								continue
							}
							mask := getMask()
							nd = &f.Nodes[nid]
							nd.Op = OpI32And
							nd.Arg0 = x
							nd.Arg1 = mask
							newNodes = append(newNodes, nid)
							changed = true
							continue
						}
						mask := getMask()
						c31 := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: 31, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
							})
						newNodes = append(newNodes, c31)
						sgn := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpI32ShrS, Typ: MtI32, Arg0: x, Arg1: c31, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						newNodes = append(newNodes, sgn)
						bias := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpI32And, Typ: MtI32, Arg0: sgn, Arg1: mask, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						newNodes = append(newNodes, bias)
						adj := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpI32Add, Typ: MtI32, Arg0: x, Arg1: bias, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						newNodes = append(newNodes, adj)
						if !isRem {
							nd = &f.Nodes[nid]
							nd.Op = OpI32ShrS
							nd.Arg0 = adj
							nd.Arg1 = sh
							newNodes = append(newNodes, nid)
							changed = true
							continue
						}
						qSrc = uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpI32ShrS, Typ: MtI32, Arg0: adj, Arg1: sh, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						newNodes = append(newNodes, qSrc)
						prod := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpI32Shl, Typ: MtI32, Arg0: qSrc, Arg1: sh, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
						newNodes = append(newNodes, prod)
						nd = &f.Nodes[nid]
						nd.Op = OpI32Sub
						nd.Arg0 = x
						nd.Arg1 = prod
						newNodes = append(newNodes, nid)
						changed = true
						continue
					}
				}
			}
			newNodes = append(newNodes, nid)
		}
		b.Nodes = SlabAppendSlice(f.Slab, nil, newNodes)
	}
	if len(remap) > 0 {
		sub := func(v uint16) uint16 {
			if nv, ok := remap[v]; ok {
				return nv
			}
			return v
		}
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if b.TermCond != NoVal {
				b.TermCond = sub(b.TermCond)
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() || nd.Op == OpParam || nd.Op == OpPhi || nd.Op == OpNop {
					continue
				}
				f.RemapNodeArgs(nd, sub)
			}
		}
		for pi := range f.Phis {
			p := &f.Phis[pi]
			if f.Nodes[p.ValID].Dead {
				continue
			}
			for k := uint16(0); k < p.InCount; k++ {
				inp := &f.PhiInputs[p.InStart+uint32(k)]
				inp.Val = sub(inp.Val)
			}
		}
	}
	return changed
}

//go:noinline
func (f *zRareFunc) markNonTrappingDivs() {
	provesSafe := func(condID, divArg uint16, condTrue, signed, is64 bool) bool {
		if condID == NoVal || int(condID) >= len(f.Nodes) {
			return false
		}
		cn := &f.Nodes[condID]
		if cn.Dead {
			return false
		}
		if !is64 {
			if !signed {
				if condID == divArg && condTrue {
					return true
				}
				if cn.Op == OpI32Eqz && cn.Arg0 == divArg && !condTrue {
					return true
				}
				if cn.Arg0 == NoVal || cn.Arg1 == NoVal {
					return false
				}
				op := cn.Op
				lhs, rhs := cn.Arg0, cn.Arg1
				if rhs == divArg && f.Nodes[lhs].Op == OpConstI32 {
					lhs, rhs = rhs, lhs
					op = SwapIntCmpOp(op)
				}
				if lhs != divArg || f.Nodes[rhs].Op != OpConstI32 {
					return false
				}
				c := uint32(f.Nodes[rhs].Imm64)
				sc := int32(c)
				if condTrue {
					switch op {
					case OpI32Ne:
						return c == 0
					case OpI32GtU:
						return true
					case OpI32GeU:
						return c >= 1
					case OpI32GtS:
						return sc >= 0
					case OpI32GeS:
						return sc >= 1
					}
				} else {
					switch op {
					case OpI32Eq:
						return c == 0
					case OpI32LeU:
						return true
					case OpI32LtU:
						return c >= 1
					case OpI32LeS:
						return sc >= 0
					case OpI32LtS:
						return sc >= 1
					}
				}
				return false
			}
			if cn.Arg0 == NoVal || cn.Arg1 == NoVal {
				return false
			}
			op := cn.Op
			lhs, rhs := cn.Arg0, cn.Arg1
			if rhs == divArg && f.Nodes[lhs].Op == OpConstI32 {
				lhs, rhs = rhs, lhs
				op = SwapIntCmpOp(op)
			}
			if lhs != divArg || f.Nodes[rhs].Op != OpConstI32 {
				return false
			}
			sc := int32(f.Nodes[rhs].Imm64)
			if condTrue {
				return (op == OpI32GtS && sc >= 0) || (op == OpI32GeS && sc >= 1)
			}
			return (op == OpI32LeS && sc >= 0) || (op == OpI32LtS && sc >= 1)
		}
		if !signed && ((condID == divArg && condTrue) || (cn.Op == OpI64Eqz && cn.Arg0 == divArg && !condTrue)) {
			return true
		}
		if cn.Arg0 == NoVal || cn.Arg1 == NoVal {
			return false
		}
		op := cn.Op
		lhs, rhs := cn.Arg0, cn.Arg1
		if rhs == divArg && f.Nodes[lhs].Op == OpConstI64 {
			lhs, rhs = rhs, lhs
			op = SwapIntCmpOp(op)
		}
		if lhs != divArg || f.Nodes[rhs].Op != OpConstI64 {
			return false
		}
		c := f.Nodes[rhs].Imm64
		sc := int64(c)
		if !signed {
			if condTrue {
				return (op == OpI64Ne && c == 0) || op == OpI64GtU || (op == OpI64GeU && c >= 1) ||
					(op == OpI64GtS && sc >= 0) || (op == OpI64GeS && sc >= 1)
			}
			return (op == OpI64Eq && c == 0) || op == OpI64LeU || (op == OpI64LtU && c >= 1) ||
				(op == OpI64LeS && sc >= 0) || (op == OpI64LtS && sc >= 1)
		}
		if condTrue {
			return (op == OpI64GtS && sc >= 0) || (op == OpI64GeS && sc >= 1)
		}
		return (op == OpI64LeS && sc >= 0) || (op == OpI64LtS && sc >= 1)
	}

	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Arg1 == NoVal {
				continue
			}
			var signed, is64 bool
			switch nd.Op {
			case OpI32DivS, OpI32RemS:
				if f.Nodes[nd.Arg1].Op == OpConstI32 {
					continue
				}
				signed, is64 = true, false
			case OpI32DivU, OpI32RemU:
				if f.Nodes[nd.Arg1].Op == OpConstI32 {
					continue
				}
				signed, is64 = false, false
			case OpI64DivS, OpI64RemS:
				if f.Nodes[nd.Arg1].Op == OpConstI64 {
					continue
				}
				signed, is64 = true, true
			case OpI64DivU, OpI64RemU:
				if f.Nodes[nd.Arg1].Op == OpConstI64 {
					continue
				}
				signed, is64 = false, true
			default:
				continue
			}
			walkDomProves := func(target uint16, reqSigned, targetIs64 bool) bool {
				cur := bid
				for hop := 0; hop < 8; hop++ {
					cb := &f.Blocks[cur]
					if len(cb.Preds) == 1 {
						p := cb.Preds[0]
						if p == cur {
							break
						}
						pb := &f.Blocks[p]
						if pb.Term == TermBranch && pb.Succ0 != pb.Succ1 {
							if pb.Succ0 == cur && provesSafe(pb.TermCond, target, true, reqSigned, targetIs64) {
								return true
							}
							if pb.Succ1 == cur && provesSafe(pb.TermCond, target, false, reqSigned, targetIs64) {
								return true
							}
						}
						cur = p
					} else if len(cb.Preds) == 2 {
						p0, p1 := cb.Preds[0], cb.Preds[1]
						if p0 != cur && p1 != cur &&
							len(f.Blocks[p0].Preds) == 1 && len(f.Blocks[p1].Preds) == 1 &&
							f.Blocks[p0].Preds[0] == f.Blocks[p1].Preds[0] {
							cur = f.Blocks[p0].Preds[0]
							continue
						}
						break
					} else {
						break
					}
				}
				return false
			}
			ovfImpossible := false
			if signed {
				if !is64 {
					ovfImpossible = f.irKnownLZ32(nd.Arg0) >= 1 || f.irKnownLZ32(nd.Arg1) >= 1
				} else {
					ovfImpossible = f.irKnownNonNeg64(nd.Arg0, 0) || f.irKnownNonNeg64(nd.Arg1, 0)
				}
			}
			divNonZero := false
			if dn := &f.Nodes[nd.Arg1]; !dn.Dead {
				if !is64 && dn.Op == OpI32Or && dn.Arg0 != NoVal && dn.Arg1 != NoVal {
					divNonZero = (f.Nodes[dn.Arg1].Op == OpConstI32 && uint32(f.Nodes[dn.Arg1].Imm64) != 0) ||
						(f.Nodes[dn.Arg0].Op == OpConstI32 && uint32(f.Nodes[dn.Arg0].Imm64) != 0)
				} else if is64 && dn.Op == OpI64Or && dn.Arg0 != NoVal && dn.Arg1 != NoVal {
					divNonZero = (f.Nodes[dn.Arg1].Op == OpConstI64 && f.Nodes[dn.Arg1].Imm64 != 0) ||
						(f.Nodes[dn.Arg0].Op == OpConstI64 && f.Nodes[dn.Arg0].Imm64 != 0)
				}
			}
			reqSigned := signed && !ovfImpossible
			if divNonZero && !reqSigned {
				nd.Sub = 1
			} else if walkDomProves(nd.Arg1, reqSigned, is64) {
				nd.Sub = 1
			} else if ovfImpossible {
				nd.Sub = 2
			}
			if nd.Sub == 0 {
				dn := &f.Nodes[nd.Arg1]
				if is64 && dn.Op == OpI64ExtendI32U && dn.Arg0 != NoVal {
					if walkDomProves(dn.Arg0, false, false) {
						nd.Sub = 1
					} else if signed {
						nd.Sub = 2
					}
				} else if is64 && dn.Op == OpI64ExtendI32S && dn.Arg0 != NoVal {
					if walkDomProves(dn.Arg0, signed, false) {
						nd.Sub = 1
					}
				} else if signed && dn.Op == OpSelect && dn.Arg0 != NoVal && dn.Arg1 != NoVal && dn.Arg2 != NoVal {
					checkGuard := func(cID, vID, condID uint16, wantEq bool) {
						cn := &f.Nodes[cID]
						if is64 {
							if cn.Op != OpConstI64 || int64(cn.Imm64) == -1 {
								return
							}
						} else {
							if cn.Op != OpConstI32 || int32(cn.Imm64) == -1 {
								return
							}
						}
						cond := &f.Nodes[condID]
						if cond.Dead || cond.Arg0 == NoVal || cond.Arg1 == NoVal {
							return
						}
						var xID uint16 = NoVal
						var xIs64 bool
						if (wantEq && cond.Op == OpI32Eq) || (!wantEq && cond.Op == OpI32Ne) {
							if f.Nodes[cond.Arg1].Op == OpConstI32 && int32(f.Nodes[cond.Arg1].Imm64) == -1 {
								xID = cond.Arg0
							} else if f.Nodes[cond.Arg0].Op == OpConstI32 && int32(f.Nodes[cond.Arg0].Imm64) == -1 {
								xID = cond.Arg1
							}
						} else if (wantEq && cond.Op == OpI64Eq) || (!wantEq && cond.Op == OpI64Ne) {
							xIs64 = true
							if f.Nodes[cond.Arg1].Op == OpConstI64 && int64(f.Nodes[cond.Arg1].Imm64) == -1 {
								xID = cond.Arg0
							} else if f.Nodes[cond.Arg0].Op == OpConstI64 && int64(f.Nodes[cond.Arg0].Imm64) == -1 {
								xID = cond.Arg1
							}
						}
						if xID == NoVal {
							return
						}
						matchesVal := vID == xID
						if !matchesVal && is64 && !xIs64 {
							vn := &f.Nodes[vID]
							matchesVal = (vn.Op == OpI64ExtendI32S || vn.Op == OpI64ExtendI32U) && vn.Arg0 == xID
						}
						if !matchesVal {
							return
						}
						cNonZero := cn.Imm64 != 0
						if !is64 {
							cNonZero = uint32(cn.Imm64) != 0
						}
						if cNonZero && walkDomProves(xID, false, xIs64) {
							nd.Sub = 1
						} else {
							nd.Sub = 2
						}
					}
					checkGuard(dn.Arg0, dn.Arg1, dn.Arg2, true)
					if nd.Sub == 0 {
						checkGuard(dn.Arg1, dn.Arg0, dn.Arg2, false)
					}
				}
			}
			if nd.Sub == 0 && signed {
				dn := &f.Nodes[nd.Arg1]
				if !is64 {
					if f.irKnownTZ32(nd.Arg1, 0) >= 1 {
						nd.Sub = 2
					}
					if nd.Sub == 0 {
						switch dn.Op {
						case OpI32Shl, OpI32ShrU:
							if dn.Arg1 != NoVal && f.Nodes[dn.Arg1].Op == OpConstI32 && (uint32(f.Nodes[dn.Arg1].Imm64)&31) != 0 {
								nd.Sub = 2
							}
						case OpI32And:
							if (dn.Arg1 != NoVal && f.Nodes[dn.Arg1].Op == OpConstI32 && uint32(f.Nodes[dn.Arg1].Imm64) != 0xFFFFFFFF) ||
								(dn.Arg0 != NoVal && f.Nodes[dn.Arg0].Op == OpConstI32 && uint32(f.Nodes[dn.Arg0].Imm64) != 0xFFFFFFFF) {
								nd.Sub = 2
							}
						}
					}
				} else {
					switch dn.Op {
					case OpI64Add:
						if dn.Arg0 == dn.Arg1 {
							nd.Sub = 2
						}
					case OpI64Shl, OpI64ShrU:
						if dn.Arg1 != NoVal && f.Nodes[dn.Arg1].Op == OpConstI64 && (f.Nodes[dn.Arg1].Imm64&63) != 0 {
							nd.Sub = 2
						}
					case OpI64And:
						if (dn.Arg1 != NoVal && f.Nodes[dn.Arg1].Op == OpConstI64 && f.Nodes[dn.Arg1].Imm64 != ^uint64(0)) ||
							(dn.Arg0 != NoVal && f.Nodes[dn.Arg0].Op == OpConstI64 && f.Nodes[dn.Arg0].Imm64 != ^uint64(0)) {
							nd.Sub = 2
						}
					}
				}
				if nd.Sub == 2 && walkDomProves(nd.Arg1, false, is64) {
					nd.Sub = 1
				}
			}
		}
	}
}

// hoistLoopInvDivRem strength-reduces loop-invariant non-constant 32-bit integer
// division and remainder inside loops by hoisting the 64-bit exact reciprocal
// `magic = (^uint64(0) / uint64(dSafe)) + 1` into the loop preheader and replacing
// each 12-cycle `udiv`/`sdiv` in the loop body with 3-cycle `OpI64Umulh` (+ `msub`
// for remainder). Bit-exact for all uint32/int32 dividends including INT32_MIN.
//
//go:noinline
func (f *zRareFunc) hoistLoopInvDivRem() bool {
	if !f.HasAnyLoop || len(f.Nodes) >= MaxNodes-64 || len(f.Blocks) >= MaxBlocks-8 {
		return false
	}
	nBlks := len(f.Blocks)
	if nBlks < 2 || len(f.RPO) < 2 {
		return false
	}
	// Quick scan for any non-const i32 div/rem inside a loop before building dominators.
	hasCand := false
	for _, bid := range f.RPO {
		if f.Blocks[bid].LoopDepth == 0 {
			continue
		}
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			switch nd.Op {
			case OpI32DivU, OpI32RemU, OpI32DivS, OpI32RemS:
				if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && !f.Nodes[nd.Arg1].Op.IsConst() {
					hasCand = true
				}
			}
			if hasCand {
				break
			}
		}
		if hasCand {
			break
		}
	}
	if !hasCand {
		return false
	}

	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)

	rpoIdx := SlabMakeNoZero[int](f.TmpSlab, nBlks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}
	idom := SlabMakeNoZero[int](f.TmpSlab, nBlks)
	for i := range idom {
		idom[i] = -1
	}
	idom[f.RPO[0]] = 0
	intersect := func(b1, b2 int) int {
		for b1 != b2 {
			for b1 > b2 {
				b1 = idom[f.RPO[b1]]
			}
			for b2 > b1 {
				b2 = idom[f.RPO[b2]]
			}
		}
		return b1
	}
	for ch := true; ch; {
		ch = false
		for i := 1; i < len(f.RPO); i++ {
			bid := f.RPO[i]
			newIdom := -1
			for _, p := range f.Blocks[bid].Preds {
				if int(p) < nBlks && rpoIdx[p] >= 0 && idom[p] >= 0 {
					if newIdom < 0 {
						newIdom = rpoIdx[p]
					} else {
						newIdom = intersect(rpoIdx[p], newIdom)
					}
				}
			}
			if newIdom >= 0 && idom[bid] != newIdom {
				idom[bid] = newIdom
				ch = true
			}
		}
	}
	dominates := func(a, b uint16) bool {
		if a == b {
			return true
		}
		if int(a) >= len(rpoIdx) || int(b) >= len(rpoIdx) {
			return false
		}
		aRPO := rpoIdx[a]
		if aRPO < 0 || rpoIdx[b] < 0 {
			return false
		}
		cur := b
		for steps := 0; steps <= len(f.RPO); steps++ {
			pr := idom[cur]
			if pr < 0 || pr < aRPO {
				return false
			}
			if pr == aRPO {
				return true
			}
			next := f.RPO[pr]
			if next == cur {
				return false
			}
			cur = next
		}
		return false
	}

	// Map each loop block to its innermost enclosing loop header.
	inLoopEpoch := SlabMake[uint32](f.TmpSlab, nBlks)
	var curEpoch uint32
	bfsQ := SlabCap[uint16](f.TmpSlab, 32)
	loopBlks := SlabCap[uint16](f.TmpSlab, 32)

	appendNodeToBlk := func(bid uint16, nd Node) uint16 {
		id := uint16(len(f.Nodes))
		nd.Block = bid
		nd.PhysReg = RegNone
		nd.HomeSlot = NoSlot
		f.Nodes = SlabAppendOne(f.Slab, f.Nodes, nd)
		f.Blocks[bid].Nodes = SlabAppendOne(f.Slab, f.Blocks[bid].Nodes, id)
		return id
	}

	changed := false
	splitAny := false

	for _, hdrID := range f.RPO {
		hdr := &f.Blocks[hdrID]
		if !hdr.IsLoopHdr || len(hdr.Preds) != 2 {
			continue
		}
		if len(f.Nodes) >= MaxNodes-64 || len(f.Blocks) >= MaxBlocks-4 {
			break
		}
		var preID, backID uint16 = NoBlock, NoBlock
		p0, p1 := hdr.Preds[0], hdr.Preds[1]
		if rpoIdx[p0] >= 0 && rpoIdx[p1] >= 0 {
			if dominates(hdrID, p0) && !dominates(hdrID, p1) {
				backID, preID = p0, p1
			} else if dominates(hdrID, p1) && !dominates(hdrID, p0) {
				backID, preID = p1, p0
			}
		}
		if preID == NoBlock || backID == NoBlock || !dominates(preID, hdrID) {
			continue
		}
		if f.Blocks[preID].Term != TermJump || f.Blocks[preID].Succ0 != hdrID {
			continue
		}

		// Collect blocks in this loop.
		curEpoch++
		loopBlks = loopBlks[:0]
		bfsQ = bfsQ[:0]
		inLoopEpoch[hdrID] = curEpoch
		loopBlks = SlabAppendOne(f.TmpSlab, loopBlks, hdrID)
		if backID != hdrID {
			inLoopEpoch[backID] = curEpoch
			loopBlks = SlabAppendOne(f.TmpSlab, loopBlks, backID)
			bfsQ = SlabAppendOne(f.TmpSlab, bfsQ, backID)
		}
		for head := 0; head < len(bfsQ); head++ {
			cur := bfsQ[head]
			for _, pr := range f.Blocks[cur].Preds {
				if inLoopEpoch[pr] != curEpoch && rpoIdx[pr] >= 0 && dominates(hdrID, pr) {
					inLoopEpoch[pr] = curEpoch
					loopBlks = SlabAppendOne(f.TmpSlab, loopBlks, pr)
					bfsQ = SlabAppendOne(f.TmpSlab, bfsQ, pr)
				}
			}
		}

		type magicKey struct {
			d      uint16
			signed bool
		}
		type magicVal struct {
			magicID uint16
			isGe2ID uint16
		}
		var magicCache [8]struct {
			k magicKey
			v magicVal
		}
		nMagic := 0

		// Track original preheader for dominance queries even if preID is split
		// into a newly-appended preCont block (which is outside rpoIdx/inLoopEpoch).
		domPreID := preID
		// Track divisors already checked != 0 in preID for this loop.
		var checkedNonZero [8]uint16
		nChecked := 0
		isCheckedNZ := func(d uint16) bool {
			for i := 0; i < nChecked; i++ {
				if checkedNonZero[i] == d {
					return true
				}
			}
			return false
		}

		// Track whether we saw any side effect before the current node in hdrID.
		for _, bid := range loopBlks {
			if f.Blocks[bid].LoopDepth != f.Blocks[hdrID].LoopDepth {
				continue
			}
			type qKey struct {
				x      uint16
				d      uint16
				signed bool
			}
			var qCache [8]struct {
				k   qKey
				qID uint16
			}
			nQ := 0
			sideEffectInHdr := false
			origNodes := SlabMakeNoZero[uint16](f.TmpSlab, len(f.Blocks[bid].Nodes))
			copy(origNodes, f.Blocks[bid].Nodes)
			newNodes := SlabCap[uint16](f.Slab, len(origNodes)+16)
			blkChanged := false

			for _, nid := range origNodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					newNodes = SlabAppendOne(f.Slab, newNodes, nid)
					continue
				}
				isDivOp := nd.Op == OpI32DivU || nd.Op == OpI32RemU || nd.Op == OpI32DivS || nd.Op == OpI32RemS
				if !isDivOp {
					if bid == hdrID && !nd.Op.IsPure() {
						sideEffectInHdr = true
					}
					newNodes = SlabAppendOne(f.Slab, newNodes, nid)
					continue
				}
				if len(f.Nodes) >= MaxNodes-32 || len(f.Blocks) >= MaxBlocks-4 {
					newNodes = SlabAppendOne(f.Slab, newNodes, nid)
					continue
				}
				signed := nd.Op == OpI32DivS || nd.Op == OpI32RemS
				wantRem := nd.Op == OpI32RemU || nd.Op == OpI32RemS
				xID, dID := nd.Arg0, nd.Arg1
				if xID == NoVal || dID == NoVal || int(dID) >= len(f.Nodes) {
					newNodes = SlabAppendOne(f.Slab, newNodes, nid)
					continue
				}
				dn := &f.Nodes[dID]
				if dn.Dead || dn.Op.IsConst() || int(dn.Block) >= len(inLoopEpoch) || inLoopEpoch[dn.Block] == curEpoch || !dominates(dn.Block, domPreID) {
					if bid == hdrID {
						sideEffectInHdr = true
					}
					newNodes = SlabAppendOne(f.Slab, newNodes, nid)
					continue
				}

				// Safety check:
				// - nd.Sub == 1: divisor already proven != 0 (and != -1 for signed).
				// - Unsigned nd.Sub == 0 in hdrID before any side effect: hoist a single
				//   `if d == 0 -> trap` guard into preID (observational equivalence!).
				// - Signed nd.Sub == 2 (d != -1) in hdrID before any side effect: same!
				safe := nd.Sub == 1 || (!signed && isCheckedNZ(dID))
				if !safe && bid == hdrID && !sideEffectInHdr && (!signed || nd.Sub == 2) && nChecked < len(checkedNonZero) {
					// Split preID -> (d == 0 ? trapBlk : preCont -> hdrID).
					trapBlk := uint16(len(f.Blocks))
					preCont := trapBlk + 1
					if int(preCont) >= MaxBlocks {
						newNodes = SlabAppendOne(f.Slab, newNodes, nid)
						continue
					}
					cZero := appendNodeToBlk(preID, Node{Op: OpConstI32, Typ: MtI32, Imm64: 0, Remat: true})
					isZero := appendNodeToBlk(preID, Node{Op: OpI32Eq, Typ: MtI32, Arg0: dID, Arg1: cZero})
					preLoopDepth := f.Blocks[preID].LoopDepth
					f.AppendBlock(Block{
						ID: trapBlk, LoopDepth: preLoopDepth, Idom: preID,
						Preds: SlabAppendOne(f.Slab, SlabCap[uint16](f.Slab, 1), preID),
						Nodes: SlabCap[uint16](f.Slab, 1),
						Term:  TermTrap, TermTrapCode: TrapDivZero, TermCond: NoVal,
						Succ0: NoBlock, Succ1: NoBlock, LoopEndBlk: NoBlock,
					})
					f.AppendBlock(Block{
						ID: preCont, LoopDepth: preLoopDepth, Idom: preID,
						Preds: SlabAppendOne(f.Slab, SlabCap[uint16](f.Slab, 1), preID),
						Nodes: SlabCap[uint16](f.Slab, 8),
						Term:  TermJump, TermCond: NoVal,
						Succ0: hdrID, Succ1: NoBlock, LoopEndBlk: NoBlock,
					})
					f.Blocks[preID].Term = TermBranch
					f.Blocks[preID].TermCond = isZero
					f.Blocks[preID].Succ0 = trapBlk
					f.Blocks[preID].Succ1 = preCont
					// Retarget hdrID's predecessor and Phi inputs from preID to preCont.
					for pi, p := range f.Blocks[hdrID].Preds {
						if p == preID {
							f.Blocks[hdrID].Preds[pi] = preCont
						}
					}
					for _, pnid := range f.Blocks[hdrID].Phis {
						if f.Nodes[pnid].Dead {
							continue
						}
						pd := &f.Phis[f.Nodes[pnid].Arg0]
						for k := uint16(0); k < pd.InCount; k++ {
							if f.PhiInputs[pd.InStart+uint32(k)].Pred == preID {
								f.PhiInputs[pd.InStart+uint32(k)].Pred = preCont
							}
						}
					}
					// preCont is now the guarded preheader; update preID for hoisted magic.
					preID = preCont
					checkedNonZero[nChecked] = dID
					nChecked++
					safe = true
					splitAny = true
				}
				if !safe {
					if bid == hdrID {
						sideEffectInHdr = true
					}
					newNodes = SlabAppendOne(f.Slab, newNodes, nid)
					continue
				}

				// Lookup or hoist (magicID, isGe2ID) into preID.
				mk := magicKey{d: dID, signed: signed}
				var mv magicVal
				foundM := false
				for i := 0; i < nMagic; i++ {
					if magicCache[i].k == mk {
						mv = magicCache[i].v
						foundM = true
						break
					}
				}
				if !foundM {
					var absD uint16 = dID
					if signed {
						c0 := appendNodeToBlk(preID, Node{Op: OpConstI32, Typ: MtI32, Imm64: 0, Remat: true})
						dNeg := appendNodeToBlk(preID, Node{Op: OpI32LtS, Typ: MtI32, Arg0: dID, Arg1: c0})
						negD := appendNodeToBlk(preID, Node{Op: OpI32Sub, Typ: MtI32, Arg0: c0, Arg1: dID})
						absD = appendNodeToBlk(preID, Node{Op: OpSelect, Typ: MtI32, Arg0: negD, Arg1: dID, Arg2: dNeg})
					}
					c2 := appendNodeToBlk(preID, Node{Op: OpConstI32, Typ: MtI32, Imm64: 2, Remat: true})
					isGe2 := appendNodeToBlk(preID, Node{Op: OpI32GeU, Typ: MtI32, Arg0: absD, Arg1: c2})
					dSafe := appendNodeToBlk(preID, Node{Op: OpSelect, Typ: MtI32, Arg0: absD, Arg1: c2, Arg2: isGe2})
					dSafe64 := appendNodeToBlk(preID, Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: dSafe})
					cAllOnes := appendNodeToBlk(preID, Node{Op: OpConstI64, Typ: MtI64, Imm64: ^uint64(0), Remat: true})
					qMax := appendNodeToBlk(preID, Node{Op: OpI64DivU, Typ: MtI64, Sub: 1, Arg0: cAllOnes, Arg1: dSafe64})
					cOne64 := appendNodeToBlk(preID, Node{Op: OpConstI64, Typ: MtI64, Imm64: 1, Remat: true})
					magic := appendNodeToBlk(preID, Node{Op: OpI64Add, Typ: MtI64, Arg0: qMax, Arg1: cOne64})
					mv = magicVal{magicID: magic, isGe2ID: isGe2}
					if nMagic < len(magicCache) {
						magicCache[nMagic].k = mk
						magicCache[nMagic].v = mv
						nMagic++
					}
				}

				// Helper to emit a node into newNodes right before nid.
				emitLocal := func(n Node) uint16 {
					id := uint16(len(f.Nodes))
					n.Block = bid
					n.PhysReg = RegNone
					n.HomeSlot = NoSlot
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, n)
					newNodes = SlabAppendOne(f.Slab, newNodes, id)
					return id
				}

				// Check if q = x / d was already computed in this block.
				qk := qKey{x: xID, d: dID, signed: signed}
				qID := NoVal
				for i := 0; i < nQ; i++ {
					if qCache[i].k == qk {
						qID = qCache[i].qID
						break
					}
				}
				if !wantRem {
					if qID != NoVal {
						nd = &f.Nodes[nid]
						nd.Op = OpCopy
						nd.Arg0 = qID
						nd.Arg1 = NoVal
						nd.Arg2 = NoVal
						nd.Sub = 0
						newNodes = SlabAppendOne(f.Slab, newNodes, nid)
					} else {
						var qFast uint16
						if !signed {
							x64 := emitLocal(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: xID})
							hi := emitLocal(Node{Op: OpI64Umulh, Typ: MtI64, Arg0: x64, Arg1: mv.magicID})
							qFast = emitLocal(Node{Op: OpI32WrapI64, Typ: MtI32, Arg0: hi})
						} else {
							c0 := emitLocal(Node{Op: OpConstI32, Typ: MtI32, Imm64: 0, Remat: true})
							xNeg := emitLocal(Node{Op: OpI32LtS, Typ: MtI32, Arg0: xID, Arg1: c0})
							negX := emitLocal(Node{Op: OpI32Sub, Typ: MtI32, Arg0: c0, Arg1: xID})
							absX := emitLocal(Node{Op: OpSelect, Typ: MtI32, Arg0: negX, Arg1: xID, Arg2: xNeg})
							x64 := emitLocal(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: absX})
							hi := emitLocal(Node{Op: OpI64Umulh, Typ: MtI64, Arg0: x64, Arg1: mv.magicID})
							absQ := emitLocal(Node{Op: OpI32WrapI64, Typ: MtI32, Arg0: hi})
							xd := emitLocal(Node{Op: OpI32Xor, Typ: MtI32, Arg0: xID, Arg1: dID})
							qSign := emitLocal(Node{Op: OpI32LtS, Typ: MtI32, Arg0: xd, Arg1: c0})
							negQ := emitLocal(Node{Op: OpI32Sub, Typ: MtI32, Arg0: c0, Arg1: absQ})
							qFast = emitLocal(Node{Op: OpSelect, Typ: MtI32, Arg0: negQ, Arg1: absQ, Arg2: qSign})
						}
						nd = &f.Nodes[nid]
						nd.Op = OpSelect
						nd.Arg0 = qFast
						nd.Arg1 = xID
						nd.Arg2 = mv.isGe2ID
						nd.Sub = 0
						newNodes = SlabAppendOne(f.Slab, newNodes, nid)
						if nQ < len(qCache) {
							qCache[nQ].k = qk
							qCache[nQ].qID = nid
							nQ++
						}
					}
				} else {
					if qID == NoVal {
						var qFast uint16
						if !signed {
							x64 := emitLocal(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: xID})
							hi := emitLocal(Node{Op: OpI64Umulh, Typ: MtI64, Arg0: x64, Arg1: mv.magicID})
							qFast = emitLocal(Node{Op: OpI32WrapI64, Typ: MtI32, Arg0: hi})
						} else {
							c0 := emitLocal(Node{Op: OpConstI32, Typ: MtI32, Imm64: 0, Remat: true})
							xNeg := emitLocal(Node{Op: OpI32LtS, Typ: MtI32, Arg0: xID, Arg1: c0})
							negX := emitLocal(Node{Op: OpI32Sub, Typ: MtI32, Arg0: c0, Arg1: xID})
							absX := emitLocal(Node{Op: OpSelect, Typ: MtI32, Arg0: negX, Arg1: xID, Arg2: xNeg})
							x64 := emitLocal(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: absX})
							hi := emitLocal(Node{Op: OpI64Umulh, Typ: MtI64, Arg0: x64, Arg1: mv.magicID})
							absQ := emitLocal(Node{Op: OpI32WrapI64, Typ: MtI32, Arg0: hi})
							xd := emitLocal(Node{Op: OpI32Xor, Typ: MtI32, Arg0: xID, Arg1: dID})
							qSign := emitLocal(Node{Op: OpI32LtS, Typ: MtI32, Arg0: xd, Arg1: c0})
							negQ := emitLocal(Node{Op: OpI32Sub, Typ: MtI32, Arg0: c0, Arg1: absQ})
							qFast = emitLocal(Node{Op: OpSelect, Typ: MtI32, Arg0: negQ, Arg1: absQ, Arg2: qSign})
						}
						qID = emitLocal(Node{Op: OpSelect, Typ: MtI32, Arg0: qFast, Arg1: xID, Arg2: mv.isGe2ID})
						if nQ < len(qCache) {
							qCache[nQ].k = qk
							qCache[nQ].qID = qID
							nQ++
						}
					}
					prod := emitLocal(Node{Op: OpI32Mul, Typ: MtI32, Arg0: qID, Arg1: dID})
					nd = &f.Nodes[nid]
					nd.Op = OpI32Sub
					nd.Arg0 = xID
					nd.Arg1 = prod
					nd.Arg2 = NoVal
					nd.Sub = 0
					newNodes = SlabAppendOne(f.Slab, newNodes, nid)
				}
				f.OpFlags |= FlagSelect
				blkChanged = true
				changed = true
			}
			if blkChanged {
				f.Blocks[bid].Nodes = SlabOwnU16(f.Slab, newNodes)
			}
		}
	}
	if splitAny {
		f.ComputeRPO()
	}
	return changed
}

// splitColdTrapOrBranches splits cold trap-guarded OR-branches
// (`if (a | b) trap else cont`) into sequential short-circuit checks
// (`if (a) trap; if (b) trap; cont`), sinking single-use pure operands of `b`
// so cset/orr/cbnz chains become direct flag-fused branches.
