// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"math/bits"

	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
)

func (f *Func) lowerLoopConstDivRem() bool {
	if !f.HasAnyLoop || len(f.Nodes) >= MaxNodes-64 {
		return false
	}
	type divKey struct {
		is64   bool
		signed bool
		x      uint16
		d      uint64
	}
	var remap map[uint16]uint16
	changed := false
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
		if b.LoopDepth == 0 || len(b.Nodes) == 0 {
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
				hasCand = true
				break
			}
			if (nd.Op == OpI32DivS || nd.Op == OpI32RemS || nd.Op == OpI32DivU || nd.Op == OpI32RemU) &&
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
		newNodes := make([]uint16, 0, len(b.Nodes)+8)
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || len(f.Nodes) >= MaxNodes-16 {
				newNodes = append(newNodes, nid)
				continue
			}
			if (nd.Op == OpI32DivU || nd.Op == OpI32RemU) && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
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
								f.Nodes = append(f.Nodes, Node{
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
								f.Nodes = append(f.Nodes, Node{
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
								f.Nodes = append(f.Nodes, Node{
									Op: OpConstI64, Typ: MtI64, Imm64: mag64, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
								})
								x64 := uint16(len(f.Nodes))
								f.Nodes = append(f.Nodes, Node{
									Op: OpI64ExtendI32U, Typ: MtI64, Arg0: x, Arg1: NoVal, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
								q64 := uint16(len(f.Nodes))
								f.Nodes = append(f.Nodes, Node{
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
								f.Nodes = append(f.Nodes, Node{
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
						f.Nodes = append(f.Nodes, Node{
							Op: OpConstI32, Typ: MtI32, Imm64: uint64(d), Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
						})
						newNodes = append(newNodes, cD)
						prodID := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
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
			} else if (nd.Op == OpI64DivU || nd.Op == OpI64RemU) && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 {
				d := f.Nodes[nd.Arg1].Imm64
				if d >= 3 && (d&(d-1)) != 0 {
					if magic, shift, add := railcore.MagicU(d, 64); !add && shift < 64 {
						x := nd.Arg0
						isRem := nd.Op == OpI64RemU
						key := divKey{is64: true, x: x, d: d}
						if qCache == nil {
							qCache = make(map[divKey]uint16, 4)
						}
						qID, haveQ := qCache[key]
						if !haveQ {
							cMag := uint16(len(f.Nodes))
							f.Nodes = append(f.Nodes, Node{
								Op: OpConstI64, Typ: MtI64, Imm64: magic, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
							})
							newNodes = append(newNodes, cMag)
							if !isRem && shift == 0 {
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
							f.Nodes = append(f.Nodes, Node{
								Op: OpI64Umulh, Typ: MtI64, Arg0: x, Arg1: cMag, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
							newNodes = append(newNodes, hiID)
							qID = hiID
							if shift > 0 {
								cSh := uint16(len(f.Nodes))
								f.Nodes = append(f.Nodes, Node{
									Op: OpConstI64, Typ: MtI64, Imm64: uint64(shift), Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
								})
								newNodes = append(newNodes, cSh)
								if !isRem {
									nd = &f.Nodes[nid]
									nd.Op = OpI64ShrU
									nd.Arg0 = hiID
									nd.Arg1 = cSh
									qCache[key] = nid
									newNodes = append(newNodes, nid)
									changed = true
									continue
								}
								qID = uint16(len(f.Nodes))
								f.Nodes = append(f.Nodes, Node{
									Op: OpI64ShrU, Typ: MtI64, Arg0: hiID, Arg1: cSh, Block: bid,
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
						f.Nodes = append(f.Nodes, Node{
							Op: OpConstI64, Typ: MtI64, Imm64: d, Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
						})
						newNodes = append(newNodes, cD)
						prodID := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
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
			} else if (nd.Op == OpI32DivS || nd.Op == OpI32RemS) && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
				sc32 := int32(f.Nodes[nd.Arg1].Imm64)
				neg := sc32 < 0
				ad := uint64(sc32)
				if neg && sc32 != -2147483648 {
					ad = uint64(-int64(sc32))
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
								f.Nodes = append(f.Nodes, Node{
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
								f.Nodes = append(f.Nodes, Node{
									Op: OpI32Umulh, Typ: MtI32, Sub: uint8(shift), Arg0: x, Arg1: cMag, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
								newNodes = append(newNodes, qPos)
								qCache[key] = qPos
							} else {
								mag64 := (^uint64(0))/uint64(d32) + 1
								cMag64 := uint16(len(f.Nodes))
								f.Nodes = append(f.Nodes, Node{
									Op: OpConstI64, Typ: MtI64, Imm64: mag64, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
								})
								x64 := uint16(len(f.Nodes))
								f.Nodes = append(f.Nodes, Node{
									Op: OpI64ExtendI32U, Typ: MtI64, Arg0: x, Arg1: NoVal, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
								q64 := uint16(len(f.Nodes))
								f.Nodes = append(f.Nodes, Node{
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
								f.Nodes = append(f.Nodes, Node{
									Op: OpI32WrapI64, Typ: MtI32, Arg0: q64, Arg1: NoVal, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
								newNodes = append(newNodes, qPos)
								qCache[key] = qPos
							}
						} else {
							magic, shift, addN := railcore.MagicS(ad, 32)
							cMag := uint16(len(f.Nodes))
							f.Nodes = append(f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: uint64(uint32(int32(magic))), Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
							})
							newNodes = append(newNodes, cMag)
							var hiID uint16
							if !addN && shift < 32 {
								hiID = uint16(len(f.Nodes))
								f.Nodes = append(f.Nodes, Node{
									Op: OpI32Smulh, Typ: MtI32, Sub: uint8(shift), Arg0: x, Arg1: cMag, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
								newNodes = append(newNodes, hiID)
							} else {
								hi0 := uint16(len(f.Nodes))
								f.Nodes = append(f.Nodes, Node{
									Op: OpI32Smulh, Typ: MtI32, Sub: 0, Arg0: x, Arg1: cMag, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
								sumID := uint16(len(f.Nodes))
								f.Nodes = append(f.Nodes, Node{
									Op: OpI32Add, Typ: MtI32, Arg0: hi0, Arg1: x, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
								newNodes = append(newNodes, hi0, sumID)
								hiID = sumID
								if shift > 0 {
									cSh := uint16(len(f.Nodes))
									f.Nodes = append(f.Nodes, Node{
										Op: OpConstI32, Typ: MtI32, Imm64: uint64(shift), Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
									})
									hiID = uint16(len(f.Nodes))
									f.Nodes = append(f.Nodes, Node{
										Op: OpI32ShrS, Typ: MtI32, Arg0: sumID, Arg1: cSh, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot,
									})
									newNodes = append(newNodes, cSh, hiID)
								}
							}
							c31 := uint16(len(f.Nodes))
							f.Nodes = append(f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: 31, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
							})
							sgnID := uint16(len(f.Nodes))
							f.Nodes = append(f.Nodes, Node{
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
							f.Nodes = append(f.Nodes, Node{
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
						f.Nodes = append(f.Nodes, Node{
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
					f.Nodes = append(f.Nodes, Node{
						Op: OpConstI32, Typ: MtI32, Imm64: ad, Block: bid,
						PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
					})
					prodID := uint16(len(f.Nodes))
					f.Nodes = append(f.Nodes, Node{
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
			} else if (nd.Op == OpI64DivS || nd.Op == OpI64RemS) && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 {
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
						f.Nodes = append(f.Nodes, Node{
							Op: OpConstI64, Typ: MtI64, Imm64: uint64(magic), Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
						})
						newNodes = append(newNodes, cMag)
						var hiID uint16
						if !addN && shift < 64 {
							hiID = uint16(len(f.Nodes))
							f.Nodes = append(f.Nodes, Node{
								Op: OpI64Smulh, Typ: MtI64, Sub: uint8(shift), Arg0: x, Arg1: cMag, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
							newNodes = append(newNodes, hiID)
						} else {
							hi0 := uint16(len(f.Nodes))
							f.Nodes = append(f.Nodes, Node{
								Op: OpI64Smulh, Typ: MtI64, Sub: 0, Arg0: x, Arg1: cMag, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
							sumID := uint16(len(f.Nodes))
							f.Nodes = append(f.Nodes, Node{
								Op: OpI64Add, Typ: MtI64, Arg0: hi0, Arg1: x, Block: bid,
								PhysReg: RegNone, HomeSlot: NoSlot,
							})
							newNodes = append(newNodes, hi0, sumID)
							hiID = sumID
							if shift > 0 {
								cSh := uint16(len(f.Nodes))
								f.Nodes = append(f.Nodes, Node{
									Op: OpConstI64, Typ: MtI64, Imm64: uint64(shift), Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
								})
								hiID = uint16(len(f.Nodes))
								f.Nodes = append(f.Nodes, Node{
									Op: OpI64ShrS, Typ: MtI64, Arg0: sumID, Arg1: cSh, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
								newNodes = append(newNodes, cSh, hiID)
							}
						}
						c63 := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
							Op: OpConstI64, Typ: MtI64, Imm64: 63, Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
						sgnID := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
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
						f.Nodes = append(f.Nodes, Node{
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
						f.Nodes = append(f.Nodes, Node{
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
					f.Nodes = append(f.Nodes, Node{
						Op: OpConstI64, Typ: MtI64, Imm64: ad, Block: bid,
						PhysReg: RegNone, HomeSlot: NoSlot, Remat: false,
					})
					prodID := uint16(len(f.Nodes))
					f.Nodes = append(f.Nodes, Node{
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
						f.Nodes = append(f.Nodes, Node{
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
						f.Nodes = append(f.Nodes, Node{
							Op: OpConstI32, Typ: MtI32, Imm64: 1, Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
						newNodes = append(newNodes, c1)
						m := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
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
						f.Nodes = append(f.Nodes, Node{
							Op: OpConstI32, Typ: MtI32, Imm64: 31, Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
						newNodes = append(newNodes, c31)
						sgn := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
							Op: OpI32ShrS, Typ: MtI32, Arg0: x, Arg1: c31, Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot,
						})
						newNodes = append(newNodes, sgn)
						bias := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
							Op: OpI32And, Typ: MtI32, Arg0: sgn, Arg1: mask, Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot,
						})
						newNodes = append(newNodes, bias)
						adj := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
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
						f.Nodes = append(f.Nodes, Node{
							Op: OpI32ShrS, Typ: MtI32, Arg0: adj, Arg1: sh, Block: bid,
							PhysReg: RegNone, HomeSlot: NoSlot,
						})
						newNodes = append(newNodes, qSrc)
						prod := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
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
		b.Nodes = newNodes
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

func (f *Func) markNonTrappingDivs() {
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
			if walkDomProves(nd.Arg1, signed, is64) {
				nd.Sub = 1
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

// splitColdTrapOrBranches splits cold trap-guarded OR-branches
// (`if (a | b) trap else cont`) into sequential short-circuit checks
// (`if (a) trap; if (b) trap; cont`), sinking single-use pure operands of `b`
// so cset/orr/cbnz chains become direct flag-fused branches.
