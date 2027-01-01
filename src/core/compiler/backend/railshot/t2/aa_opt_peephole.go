// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"math/bits"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
)

func (zr *zRareFunc) peepholeUmulh() {
	f := zr.Func
	nNodes := len(f.Nodes)
	if nNodes < 12 {
		return
	}
	isHi32 := func(v uint16) (uint16, bool) {
		if v == NoVal || int(v) >= nNodes {
			return 0, false
		}
		nd := &f.Nodes[v]
		if nd.Op == OpI64ShrU && nd.Arg1 != NoVal && int(nd.Arg1) < nNodes {
			c := &f.Nodes[nd.Arg1]
			if c.Op == OpConstI64 && (c.Imm64&63) == 32 {
				return nd.Arg0, true
			}
		}
		return 0, false
	}
	isLo32 := func(v uint16) (uint16, bool) {
		if v == NoVal || int(v) >= nNodes {
			return 0, false
		}
		nd := &f.Nodes[v]
		if nd.Op == OpI64And {
			if nd.Arg1 != NoVal && int(nd.Arg1) < nNodes && f.Nodes[nd.Arg1].Op == OpConstI64 && f.Nodes[nd.Arg1].Imm64 == 0xFFFFFFFF {
				return nd.Arg0, true
			}
			if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && f.Nodes[nd.Arg0].Op == OpConstI64 && f.Nodes[nd.Arg0].Imm64 == 0xFFFFFFFF {
				return nd.Arg1, true
			}
		}
		if nd.Op == OpI64ExtendI32U && nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
			w := &f.Nodes[nd.Arg0]
			if w.Op == OpI32WrapI64 {
				return w.Arg0, true
			}
		}
		return 0, false
	}
	// isZeroUpper32 reports whether i64 value v is provably in [0, 0xFFFFFFFF].
	isZeroUpper32 := func(v uint16) bool {
		if v == NoVal || int(v) >= nNodes {
			return false
		}
		nd := &f.Nodes[v]
		switch nd.Op {
		case OpConstI64:
			return nd.Imm64 <= 0xFFFFFFFF
		case OpI64ExtendI32U:
			return true
		case OpI64And:
			return (nd.Arg1 != NoVal && int(nd.Arg1) < nNodes && f.Nodes[nd.Arg1].Op == OpConstI64 && f.Nodes[nd.Arg1].Imm64 <= 0xFFFFFFFF) ||
				(nd.Arg0 != NoVal && int(nd.Arg0) < nNodes && f.Nodes[nd.Arg0].Op == OpConstI64 && f.Nodes[nd.Arg0].Imm64 <= 0xFFFFFFFF)
		case OpI64ShrU:
			return nd.Arg1 != NoVal && int(nd.Arg1) < nNodes && f.Nodes[nd.Arg1].Op == OpConstI64 && (f.Nodes[nd.Arg1].Imm64&63) >= 32
		}
		return false
	}
	isShl32 := func(v uint16) (uint16, bool) {
		if v == NoVal || int(v) >= nNodes {
			return 0, false
		}
		nd := &f.Nodes[v]
		if nd.Op == OpI64Shl && nd.Arg1 != NoVal && int(nd.Arg1) < nNodes {
			c := &f.Nodes[nd.Arg1]
			if c.Op == OpConstI64 && (c.Imm64&63) == 32 {
				return nd.Arg0, true
			}
		}
		return 0, false
	}
	matchHalfProd := func(v uint16) (ok bool, hi0 bool, x0 uint16, hi1 bool, x1 uint16) {
		if v == NoVal || int(v) >= nNodes {
			return false, false, 0, false, 0
		}
		nd := &f.Nodes[v]
		if nd.Op != OpI64Mul {
			return false, false, 0, false, 0
		}
		if a, y := isHi32(nd.Arg0); y {
			hi0, x0 = true, a
		} else if a, y := isLo32(nd.Arg0); y {
			hi0, x0 = false, a
		} else {
			return false, false, 0, false, 0
		}
		if b, y := isHi32(nd.Arg1); y {
			hi1, x1 = true, b
		} else if b, y := isLo32(nd.Arg1); y {
			hi1, x1 = false, b
		} else {
			return false, false, 0, false, 0
		}
		return true, hi0, x0, hi1, x1
	}
	isProdOf := func(v uint16, wantHiA bool, a uint16, wantHiB bool, b uint16) bool {
		ok, h0, x0, h1, x1 := matchHalfProd(v)
		if !ok {
			return false
		}
		return (h0 == wantHiA && x0 == a && h1 == wantHiB && x1 == b) ||
			(h0 == wantHiB && x0 == b && h1 == wantHiA && x1 == a)
	}
	var flattenAdd func(v uint16, out []uint16, maxT int) []uint16
	flattenAdd = func(v uint16, out []uint16, maxT int) []uint16 {
		if len(out) >= maxT || v == NoVal || int(v) >= nNodes {
			return append(out, v)
		}
		nd := &f.Nodes[v]
		if nd.Op == OpI64Add {
			out = flattenAdd(nd.Arg0, out, maxT)
			if len(out) >= maxT {
				return out
			}
			out = flattenAdd(nd.Arg1, out, maxT)
			return out
		}
		return append(out, v)
	}

	type loMatch struct {
		pLL, c, a, b uint16
	}
	var loMatches []loMatch

	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		loMatches = loMatches[:0]
		// Pass 1: Match larger 64x64->128 schoolbook idioms (3-term & 4-term) FIRST
		// so the smaller 64x32 matcher cannot cannibalize an inner `(t >> 32)` subexpression
		// (where `c = b & 0xFFFFFFFF` satisfies isZeroUpper32).
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op != OpI64Add {
				continue
			}
			var termsBuf [5]uint16
			terms := flattenAdd(nid, termsBuf[:0], 5)
			// 3-term schoolbook 64x64->128 high-half idiom:
			//   t  = pHL + (pLL >> 32)         [or pLH + (pLL >> 32)]
			//   u  = pLH + (t & 0xffffffff)    [or pHL + (t & 0xffffffff)]
			//   hi = pHH + (t >> 32) + (u >> 32)
			if len(terms) == 3 {
				pHHIdx := -1
				var aVal, bVal uint16
				for i, t := range terms {
					if ok, h0, x0, h1, x1 := matchHalfProd(t); ok && h0 && h1 {
						pHHIdx = i
						aVal, bVal = x0, x1
						break
					}
				}
				if pHHIdx >= 0 {
					var hiPair [2]uint16
					hiCnt := 0
					for i, t := range terms {
						if i == pHHIdx {
							continue
						}
						inner, ok := isHi32(t)
						if !ok {
							hiCnt = -1
							break
						}
						hiPair[hiCnt] = inner
						hiCnt++
					}
					if hiCnt == 2 {
						// Match (tID, uID) in either order:
						// tID = add(pCross1, pLL>>32), uID = add(pCross2, tID&0xffffffff)
						match3Term := func(tID, uID uint16) bool {
							if int(tID) >= nNodes || int(uID) >= nNodes {
								return false
							}
							tn, un := &f.Nodes[tID], &f.Nodes[uID]
							if tn.Dead || un.Dead || tn.Op != OpI64Add || un.Op != OpI64Add {
								return false
							}
							// Extract pCross1 and pLL from tID.
							var pCross1, pLL uint16 = NoVal, NoVal
							checkT := func(x, y uint16) bool {
								ll, ok := isHi32(y)
								if !ok || !isProdOf(ll, false, aVal, false, bVal) {
									return false
								}
								if isProdOf(x, true, aVal, false, bVal) || isProdOf(x, false, aVal, true, bVal) {
									pCross1, pLL = x, ll
									return true
								}
								return false
							}
							if !checkT(tn.Arg0, tn.Arg1) && !checkT(tn.Arg1, tn.Arg0) {
								return false
							}
							// Require pCross2 to be the OTHER cross product (or same when aVal == bVal).
							wantHiA := !isProdOf(pCross1, true, aVal, false, bVal)
							wantHiB := !wantHiA
							checkU := func(x, y uint16) bool {
								loT, ok := isLo32(y)
								if !ok || loT != tID {
									return false
								}
								return isProdOf(x, wantHiA, aVal, wantHiB, bVal)
							}
							if checkU(un.Arg0, un.Arg1) || checkU(un.Arg1, un.Arg0) {
								loMatches = append(loMatches, loMatch{pLL: pLL, c: uID, a: aVal, b: bVal})
								return true
							}
							return false
						}
						if match3Term(hiPair[0], hiPair[1]) || match3Term(hiPair[1], hiPair[0]) {
							nd.Op = OpI64Umulh
							nd.Arg0 = aVal
							nd.Arg1 = bVal
							continue
						}
					}
				}
			}
			if len(terms) == 4 {
				pHHIdx := -1
				var aVal, bVal uint16
				for i, t := range terms {
					if ok, h0, x0, h1, x1 := matchHalfProd(t); ok && h0 && h1 {
						pHHIdx = i
						aVal, bVal = x0, x1
						break
					}
				}
				if pHHIdx >= 0 {
					var pHL, pLH, carry uint16 = NoVal, NoVal, NoVal
					valid := true
					for i, t := range terms {
						if i == pHHIdx {
							continue
						}
						inner, ok := isHi32(t)
						if !ok {
							valid = false
							break
						}
						if pHL == NoVal && isProdOf(inner, true, aVal, false, bVal) {
							pHL = inner
						} else if pLH == NoVal && isProdOf(inner, false, aVal, true, bVal) {
							pLH = inner
						} else if carry == NoVal {
							carry = inner
						} else {
							valid = false
							break
						}
					}
					if valid && pHL != NoVal && pLH != NoVal && carry != NoVal {
						var cBuf [4]uint16
						cTerms := flattenAdd(carry, cBuf[:0], 4)
						if len(cTerms) == 3 {
							gotHL, gotLH := false, false
							pLL := NoVal
							cOK := true
							for _, ct := range cTerms {
								if lo, ok := isLo32(ct); ok {
									if !gotHL && lo == pHL {
										gotHL = true
										continue
									}
									if !gotLH && lo == pLH {
										gotLH = true
										continue
									}
								}
								if hi, ok := isHi32(ct); ok && pLL == NoVal && isProdOf(hi, false, aVal, false, bVal) {
									pLL = hi
									continue
								}
								cOK = false
								break
							}
							if cOK && gotHL && gotLH && pLL != NoVal {
								nd.Op = OpI64Umulh
								nd.Arg0 = aVal
								nd.Arg1 = bVal
								loMatches = append(loMatches, loMatch{pLL: pLL, c: carry, a: aVal, b: bVal})
								continue
							}
						}
					}
				}
			}
		}
		// Pass 2: Match standalone 64x32->128 high-half idioms (constant or dynamic 32-bit c):
		// ((a>>32)*c + (((a&0xffffffff)*c)>>32))>>32 == umulh(a, c) for 0 <= c <= 0xffffffff.
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op != OpI64ShrU || nd.Arg0 == NoVal || nd.Arg1 == NoVal || int(nd.Arg1) >= nNodes {
				continue
			}
			sh := &f.Nodes[nd.Arg1]
			if sh.Op != OpConstI64 || (sh.Imm64&63) != 32 || int(nd.Arg0) >= nNodes {
				continue
			}
			sum := &f.Nodes[nd.Arg0]
			if sum.Dead || sum.Op != OpI64Add {
				continue
			}
			match64x32 := func(hiProdID, loCarryID uint16) (uint16, uint16, bool) {
				if hiProdID == NoVal || loCarryID == NoVal || int(hiProdID) >= nNodes || int(loCarryID) >= nNodes {
					return 0, 0, false
				}
				hp := &f.Nodes[hiProdID]
				if hp.Dead || hp.Op != OpI64Mul {
					return 0, 0, false
				}
				var aVal, cVal uint16
				if a, ok := isHi32(hp.Arg0); ok && isZeroUpper32(hp.Arg1) {
					aVal, cVal = a, hp.Arg1
				} else if a, ok := isHi32(hp.Arg1); ok && isZeroUpper32(hp.Arg0) {
					aVal, cVal = a, hp.Arg0
				} else {
					return 0, 0, false
				}
				loProdID, ok := isHi32(loCarryID)
				if !ok || int(loProdID) >= nNodes {
					return 0, 0, false
				}
				lp := &f.Nodes[loProdID]
				if lp.Dead || lp.Op != OpI64Mul {
					return 0, 0, false
				}
				sameC := func(v uint16) bool {
					if v == cVal {
						return true
					}
					return v != NoVal && int(v) < nNodes &&
						f.Nodes[cVal].Op == OpConstI64 && f.Nodes[v].Op == OpConstI64 &&
						f.Nodes[v].Imm64 == f.Nodes[cVal].Imm64
				}
				if a0, ok := isLo32(lp.Arg0); ok && a0 == aVal && sameC(lp.Arg1) {
					return aVal, cVal, true
				}
				if a0, ok := isLo32(lp.Arg1); ok && a0 == aVal && sameC(lp.Arg0) {
					return aVal, cVal, true
				}
				return 0, 0, false
			}
			if aVal, cVal, ok := match64x32(sum.Arg0, sum.Arg1); ok {
				nd.Op = OpI64Umulh
				nd.Arg0 = aVal
				nd.Arg1 = cVal
				continue
			}
			if aVal, cVal, ok := match64x32(sum.Arg1, sum.Arg0); ok {
				nd.Op = OpI64Umulh
				nd.Arg0 = aVal
				nd.Arg1 = cVal
				continue
			}
		}
		if len(loMatches) > 0 {
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || (nd.Op != OpI64Or && nd.Op != OpI64Add) {
					continue
				}
				lo, okLo := isLo32(nd.Arg0)
				sh, okSh := isShl32(nd.Arg1)
				if !okLo || !okSh {
					lo, okLo = isLo32(nd.Arg1)
					sh, okSh = isShl32(nd.Arg0)
				}
				if !okLo || !okSh {
					continue
				}
				for _, lm := range loMatches {
					if lo == lm.pLL && sh == lm.c {
						nd.Op = OpI64Mul
						nd.Arg0 = lm.a
						nd.Arg1 = lm.b
						break
					}
				}
			}
		}
	}
}

// dedupConstants deduplicates identical non-remat constants (F32, F64, I64, I32)
// within block 0 and within each basic block (e.g. loop preheaders after LICM
// or unrolled copies), eliminating redundant constant loads and register pressure.

// peepholeMultiEqBitmask collapses 3+ way i32 equality OR chains against a
// common value `x` with span < 64 (e.g. `c == ' ' || c == '\t' || c == '\n' || c == '\r'`)
// into a single 64-bit bitmask test: `(x - base) <=u span && ((1ULL << (x - base)) & mask) != 0`.
// Cuts 10-18 instruction compare-and-or trees in JSON/XML/HTTP/Markdown/SQL lexers down to 5 instructions.
func (f *Func) peepholeMultiEqBitmask() bool {
	if len(f.Nodes) < 6 || len(f.Nodes) >= MaxNodes-32 {
		return false
	}
	changed := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if len(b.Nodes) < 4 {
			continue
		}
		// Identify OpI32Or nodes that feed another OpI32Or in this block so we
		// fold the outermost (root) equality OR-tree rather than prematurely
		// rewriting an inner sub-tree and stranding outer equality leaves.
		var innerOrBuf [16]uint16
		nInnerOr := 0
		isInnerOr := func(id uint16) bool {
			for i := 0; i < nInnerOr; i++ {
				if innerOrBuf[i] == id {
					return true
				}
			}
			return false
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op != OpI32Or {
				continue
			}
			if nd.Arg0 != NoVal && int(nd.Arg0) < len(f.Nodes) && f.Nodes[nd.Arg0].Op == OpI32Or && f.Nodes[nd.Arg0].Block == bid && nInnerOr < len(innerOrBuf) {
				innerOrBuf[nInnerOr] = nd.Arg0
				nInnerOr++
			}
			if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpI32Or && f.Nodes[nd.Arg1].Block == bid && nInnerOr < len(innerOrBuf) {
				innerOrBuf[nInnerOr] = nd.Arg1
				nInnerOr++
			}
		}
		var newNodes []uint16
		for ni, nid := range b.Nodes {
			if len(f.Nodes) >= MaxNodes-16 {
				if newNodes != nil {
					newNodes = SlabAppendSlice(f.Slab, newNodes, b.Nodes[ni:])
				}
				break
			}
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op != OpI32Or || nd.Arg0 == NoVal || nd.Arg1 == NoVal || (nInnerOr > 0 && isInnerOr(nid)) {
				if newNodes != nil {
					newNodes = SlabAppendOne(f.Slab, newNodes, nid)
				}
				continue
			}
			// Flatten OpI32Or tree up to 8 leaves into equality constraints on a common x.
			var work [8]uint16
			work[0], work[1] = nd.Arg0, nd.Arg1
			wLen := 2
			var commonX uint16 = NoVal
			var vals [16]uint32
			nVals := 0
			ok := true
			addVal := func(x uint16, v uint32) bool {
				if x == NoVal || int(x) >= len(f.Nodes) || f.Nodes[x].Op.IsConst() || f.Nodes[x].Typ != MtI32 {
					return false
				}
				if commonX == NoVal {
					commonX = x
				} else if commonX != x {
					return false
				}
				for i := 0; i < nVals; i++ {
					if vals[i] == v {
						return true
					}
				}
				if nVals >= len(vals) {
					return false
				}
				vals[nVals] = v
				nVals++
				return true
			}
			for wi := 0; wi < wLen; wi++ {
				vid := work[wi]
				if vid == NoVal || int(vid) >= len(f.Nodes) {
					ok = false
					break
				}
				vn := &f.Nodes[vid]
				if vn.Dead {
					ok = false
					break
				}
				if vn.Op == OpI32Or {
					if wLen+1 >= len(work) {
						ok = false
						break
					}
					work[wi] = vn.Arg0
					work[wLen] = vn.Arg1
					wLen++
					wi--
					continue
				}
				if vn.Op != OpI32Eq || vn.Arg0 == NoVal || vn.Arg1 == NoVal {
					ok = false
					break
				}
				a0, a1 := &f.Nodes[vn.Arg0], &f.Nodes[vn.Arg1]
				var lhs uint16
				var c uint32
				if a1.Op == OpConstI32 && !a0.Op.IsConst() {
					lhs, c = vn.Arg0, uint32(a1.Imm64)
				} else if a0.Op == OpConstI32 && !a1.Op.IsConst() {
					lhs, c = vn.Arg1, uint32(a0.Imm64)
				} else {
					ok = false
					break
				}
				ln := &f.Nodes[lhs]
				// Recognize `(x | (1<<k)) == c` where `(c & (1<<k)) != 0` as `x == c || x == (c &^ (1<<k))`.
				if ln.Op == OpI32Or && ln.Arg0 != NoVal && ln.Arg1 != NoVal {
					o0, o1 := &f.Nodes[ln.Arg0], &f.Nodes[ln.Arg1]
					var ox uint16
					var ob uint32
					if o1.Op == OpConstI32 && !o0.Op.IsConst() {
						ox, ob = ln.Arg0, uint32(o1.Imm64)
					} else if o0.Op == OpConstI32 && !o1.Op.IsConst() {
						ox, ob = ln.Arg1, uint32(o0.Imm64)
					}
					if ob != 0 && (ob&(ob-1)) == 0 && (c&ob) != 0 {
						if !addVal(ox, c) || !addVal(ox, c&^ob) {
							ok = false
							break
						}
						continue
					}
				}
				if !addVal(lhs, c) {
					ok = false
					break
				}
			}
			if !ok || nVals < 3 || commonX == NoVal {
				if newNodes != nil {
					newNodes = SlabAppendOne(f.Slab, newNodes, nid)
				}
				continue
			}
			minV, maxV := vals[0], vals[0]
			for i := 1; i < nVals; i++ {
				if vals[i] < minV {
					minV = vals[i]
				}
				if vals[i] > maxV {
					maxV = vals[i]
				}
			}
			if uint64(maxV)-uint64(minV) >= 64 {
				if newNodes != nil {
					newNodes = SlabAppendOne(f.Slab, newNodes, nid)
				}
				continue
			}
			base := minV
			if maxV < 64 {
				base = 0
			}
			span := maxV - base
			var mask uint64
			for i := 0; i < nVals; i++ {
				mask |= uint64(1) << (vals[i] - base)
			}
			if newNodes == nil {
				newNodes = SlabCap[uint16](f.Slab, len(b.Nodes)+12)
				newNodes = SlabAppendSlice(f.Slab, newNodes, b.Nodes[:ni])
			}
			addN := func(n Node) uint16 {
				id := uint16(len(f.Nodes))
				n.Block = bid
				n.PhysReg = RegNone
				n.HomeSlot = NoSlot
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, n)
				newNodes = SlabAppendOne(f.Slab, newNodes, id)
				return id
			}
			dID := commonX
			if base != 0 {
				cBase := addN(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(base), Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Remat: true})
				dID = addN(Node{Op: OpI32Sub, Typ: MtI32, Arg0: commonX, Arg1: cBase, Arg2: NoVal})
			}
			cSpan := addN(Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(span), Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Remat: true})
			inRange := addN(Node{Op: OpI32LeU, Typ: MtI32, Arg0: dID, Arg1: cSpan, Arg2: NoVal})
			d64 := addN(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: dID, Arg1: NoVal, Arg2: NoVal})
			cOne := addN(Node{Op: OpConstI64, Typ: MtI64, Imm64: 1, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Remat: true})
			bit := addN(Node{Op: OpI64Shl, Typ: MtI64, Arg0: cOne, Arg1: d64, Arg2: NoVal})
			cMask := addN(Node{Op: OpConstI64, Typ: MtI64, Imm64: mask, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Remat: true})
			masked := addN(Node{Op: OpI64And, Typ: MtI64, Arg0: bit, Arg1: cMask, Arg2: NoVal})
			cZero := addN(Node{Op: OpConstI64, Typ: MtI64, Imm64: 0, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Remat: true})
			hit := addN(Node{Op: OpI64Ne, Typ: MtI32, Arg0: masked, Arg1: cZero, Arg2: NoVal})
			// Rewrite nid in-place to OpI32And(inRange, hit).
			nd = &f.Nodes[nid]
			nd.Op = OpI32And
			nd.Arg0 = inRange
			nd.Arg1 = hit
			nd.Arg2 = NoVal
			f.OpFlags |= FlagBitwise | FlagShift
			newNodes = SlabAppendOne(f.Slab, newNodes, nid)
			changed = true
		}
		if newNodes != nil {
			b.Nodes = newNodes
		}
	}
	return changed
}

func (f *Func) peepholeRangeChecks() {
	nNodes := len(f.Nodes)
	if nNodes < 4 || nNodes >= MaxNodes-16 {
		return
	}
	f.peepholeMultiEqBitmask()

	type cmpBound struct {
		x      uint16
		is64   bool
		signed bool
		isLo   bool // true: x >= bound (for AND) or x < bound (for OR); false: x <= bound (AND) or x > bound (OR)
		val    uint64
	}

	// parseBound extracts a normalized inclusive bound for AND (`wantLoHi=true`:
	// x >= lo or x <= hi) or exclusive outside bound for OR (`wantLoHi=false`:
	// x < lo or x > hi).
	parseBound := func(cid uint16, wantInside bool) (cmpBound, bool) {
		if cid == NoVal || int(cid) >= len(f.Nodes) {
			return cmpBound{}, false
		}
		cn := &f.Nodes[cid]
		if cn.Dead || cn.Arg0 == NoVal || cn.Arg1 == NoVal ||
			int(cn.Arg0) >= len(f.Nodes) || int(cn.Arg1) >= len(f.Nodes) {
			return cmpBound{}, false
		}
		op := cn.Op
		var is64 bool
		switch op {
		case OpI32LtU, OpI32LeU, OpI32GtU, OpI32GeU, OpI32LtS, OpI32LeS, OpI32GtS, OpI32GeS:
			is64 = false
		case OpI64LtU, OpI64LeU, OpI64GtU, OpI64GeU, OpI64LtS, OpI64LeS, OpI64GtS, OpI64GeS:
			is64 = true
		default:
			return cmpBound{}, false
		}
		a0, a1 := &f.Nodes[cn.Arg0], &f.Nodes[cn.Arg1]
		var x uint16
		var c uint64
		swapped := false
		if !is64 && a1.Op == OpConstI32 && !a0.Op.IsConst() {
			x, c = cn.Arg0, uint64(uint32(a1.Imm64))
		} else if !is64 && a0.Op == OpConstI32 && !a1.Op.IsConst() {
			x, c, swapped = cn.Arg1, uint64(uint32(a0.Imm64)), true
		} else if is64 && a1.Op == OpConstI64 && !a0.Op.IsConst() {
			x, c = cn.Arg0, a1.Imm64
		} else if is64 && a0.Op == OpConstI64 && !a1.Op.IsConst() {
			x, c, swapped = cn.Arg1, a0.Imm64, true
		} else {
			return cmpBound{}, false
		}
		if swapped {
			switch op {
			case OpI32LtU:
				op = OpI32GtU
			case OpI32LeU:
				op = OpI32GeU
			case OpI32GtU:
				op = OpI32LtU
			case OpI32GeU:
				op = OpI32LeU
			case OpI32LtS:
				op = OpI32GtS
			case OpI32LeS:
				op = OpI32GeS
			case OpI32GtS:
				op = OpI32LtS
			case OpI32GeS:
				op = OpI32LeS
			case OpI64LtU:
				op = OpI64GtU
			case OpI64LeU:
				op = OpI64GeU
			case OpI64GtU:
				op = OpI64LtU
			case OpI64GeU:
				op = OpI64LeU
			case OpI64LtS:
				op = OpI64GtS
			case OpI64LeS:
				op = OpI64GeS
			case OpI64GtS:
				op = OpI64LtS
			case OpI64GeS:
				op = OpI64LeS
			}
		}
		if !is64 {
			switch op {
			case OpI32GeU:
				if wantInside {
					return cmpBound{x: x, isLo: true, val: c}, true
				}
				if uint32(c) == 0 {
					return cmpBound{}, false
				}
				return cmpBound{x: x, isLo: false, val: uint64(uint32(c) - 1)}, true
			case OpI32GtU:
				if wantInside {
					if uint32(c) == 0xFFFFFFFF {
						return cmpBound{}, false
					}
					return cmpBound{x: x, isLo: true, val: uint64(uint32(c) + 1)}, true
				}
				return cmpBound{x: x, isLo: false, val: c}, true
			case OpI32LeU:
				if wantInside {
					return cmpBound{x: x, isLo: false, val: c}, true
				}
				if uint32(c) == 0xFFFFFFFF {
					return cmpBound{}, false
				}
				return cmpBound{x: x, isLo: true, val: uint64(uint32(c) + 1)}, true
			case OpI32LtU:
				if wantInside {
					if uint32(c) == 0 {
						return cmpBound{}, false
					}
					return cmpBound{x: x, isLo: false, val: uint64(uint32(c) - 1)}, true
				}
				return cmpBound{x: x, isLo: true, val: c}, true
			case OpI32GeS:
				if wantInside {
					return cmpBound{x: x, signed: true, isLo: true, val: uint64(uint32(c))}, true
				}
				if int32(c) == -0x80000000 {
					return cmpBound{}, false
				}
				return cmpBound{x: x, signed: true, isLo: false, val: uint64(uint32(int32(c) - 1))}, true
			case OpI32GtS:
				if wantInside {
					if int32(c) == 0x7FFFFFFF {
						return cmpBound{}, false
					}
					return cmpBound{x: x, signed: true, isLo: true, val: uint64(uint32(int32(c) + 1))}, true
				}
				return cmpBound{x: x, signed: true, isLo: false, val: uint64(uint32(c))}, true
			case OpI32LeS:
				if wantInside {
					return cmpBound{x: x, signed: true, isLo: false, val: uint64(uint32(c))}, true
				}
				if int32(c) == 0x7FFFFFFF {
					return cmpBound{}, false
				}
				return cmpBound{x: x, signed: true, isLo: true, val: uint64(uint32(int32(c) + 1))}, true
			case OpI32LtS:
				if wantInside {
					if int32(c) == -0x80000000 {
						return cmpBound{}, false
					}
					return cmpBound{x: x, signed: true, isLo: false, val: uint64(uint32(int32(c) - 1))}, true
				}
				return cmpBound{x: x, signed: true, isLo: true, val: uint64(uint32(c))}, true
			}
			return cmpBound{}, false
		}
		// 64-bit
		switch op {
		case OpI64GeU:
			if wantInside {
				return cmpBound{x: x, is64: true, isLo: true, val: c}, true
			}
			if c == 0 {
				return cmpBound{}, false
			}
			return cmpBound{x: x, is64: true, isLo: false, val: c - 1}, true
		case OpI64GtU:
			if wantInside {
				if c == ^uint64(0) {
					return cmpBound{}, false
				}
				return cmpBound{x: x, is64: true, isLo: true, val: c + 1}, true
			}
			return cmpBound{x: x, is64: true, isLo: false, val: c}, true
		case OpI64LeU:
			if wantInside {
				return cmpBound{x: x, is64: true, isLo: false, val: c}, true
			}
			if c == ^uint64(0) {
				return cmpBound{}, false
			}
			return cmpBound{x: x, is64: true, isLo: true, val: c + 1}, true
		case OpI64LtU:
			if wantInside {
				if c == 0 {
					return cmpBound{}, false
				}
				return cmpBound{x: x, is64: true, isLo: false, val: c - 1}, true
			}
			return cmpBound{x: x, is64: true, isLo: true, val: c}, true
		case OpI64GeS:
			if wantInside {
				return cmpBound{x: x, is64: true, signed: true, isLo: true, val: c}, true
			}
			if int64(c) == -0x8000000000000000 {
				return cmpBound{}, false
			}
			return cmpBound{x: x, is64: true, signed: true, isLo: false, val: uint64(int64(c) - 1)}, true
		case OpI64GtS:
			if wantInside {
				if int64(c) == 0x7FFFFFFFFFFFFFFF {
					return cmpBound{}, false
				}
				return cmpBound{x: x, is64: true, signed: true, isLo: true, val: uint64(int64(c) + 1)}, true
			}
			return cmpBound{x: x, is64: true, signed: true, isLo: false, val: c}, true
		case OpI64LeS:
			if wantInside {
				return cmpBound{x: x, is64: true, signed: true, isLo: false, val: c}, true
			}
			if int64(c) == 0x7FFFFFFFFFFFFFFF {
				return cmpBound{}, false
			}
			return cmpBound{x: x, is64: true, signed: true, isLo: true, val: uint64(int64(c) + 1)}, true
		case OpI64LtS:
			if wantInside {
				if int64(c) == -0x8000000000000000 {
					return cmpBound{}, false
				}
				return cmpBound{x: x, is64: true, signed: true, isLo: false, val: uint64(int64(c) - 1)}, true
			}
			return cmpBound{x: x, is64: true, signed: true, isLo: true, val: c}, true
		}
		return cmpBound{}, false
	}

	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for idx := 0; idx < len(b.Nodes); idx++ {
			if len(f.Nodes) >= MaxNodes-8 {
				return
			}
			nid := b.Nodes[idx]
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpI32And && nd.Op != OpI32Or) {
				continue
			}
			wantInside := nd.Op == OpI32And
			b0, ok0 := parseBound(nd.Arg0, wantInside)
			if !ok0 {
				// Fold 2-value equality disjunction / inequality conjunction on same variable:
				//   (x == c1) | (x == c2)  ->  x <=u 1 (if {0,1}), (x | bit) == (c1 | bit) (if c1^c2 is pow2),
				//                              or (x - lo) <=u 1 (if adjacent).
				//   (x != c1) & (x != c2)  ->  x >u 1, (x | bit) != (c1 | bit), or (x - lo) >u 1.
				parseEqConst := func(cid uint16, wantEq bool) (uint16, uint64, bool, bool) {
					if cid == NoVal || int(cid) >= len(f.Nodes) {
						return 0, 0, false, false
					}
					cn := &f.Nodes[cid]
					if cn.Dead {
						return 0, 0, false, false
					}
					if wantEq && cn.Op == OpI32Eqz && cn.Arg0 != NoVal && !f.Nodes[cn.Arg0].Op.IsConst() {
						return cn.Arg0, 0, false, true
					}
					if wantEq && cn.Op == OpI64Eqz && cn.Arg0 != NoVal && !f.Nodes[cn.Arg0].Op.IsConst() {
						return cn.Arg0, 0, true, true
					}
					if cn.Arg0 == NoVal || cn.Arg1 == NoVal {
						return 0, 0, false, false
					}
					a0, a1 := &f.Nodes[cn.Arg0], &f.Nodes[cn.Arg1]
					if (wantEq && cn.Op == OpI32Eq) || (!wantEq && cn.Op == OpI32Ne) {
						if a1.Op == OpConstI32 && !a0.Op.IsConst() {
							return cn.Arg0, uint64(uint32(a1.Imm64)), false, true
						}
						if a0.Op == OpConstI32 && !a1.Op.IsConst() {
							return cn.Arg1, uint64(uint32(a0.Imm64)), false, true
						}
					} else if (wantEq && cn.Op == OpI64Eq) || (!wantEq && cn.Op == OpI64Ne) {
						if a1.Op == OpConstI64 && !a0.Op.IsConst() {
							return cn.Arg0, a1.Imm64, true, true
						}
						if a0.Op == OpConstI64 && !a1.Op.IsConst() {
							return cn.Arg1, a0.Imm64, true, true
						}
					}
					return 0, 0, false, false
				}
				wantEq := nd.Op == OpI32Or
				x0, c0, is64_0, eok0 := parseEqConst(nd.Arg0, wantEq)
				x1, c1, is64_1, eok1 := parseEqConst(nd.Arg1, wantEq)
				if eok0 && eok1 && x0 == x1 && is64_0 == is64_1 && c0 != c1 && len(f.Nodes) < MaxNodes-6 {
					constOp, typ := OpConstI32, MtI32
					orOp, subOp := OpI32Or, OpI32Sub
					eqOp, neOp, leUOp, gtUOp := OpI32Eq, OpI32Ne, OpI32LeU, OpI32GtU
					if is64_0 {
						constOp, typ = OpConstI64, MtI64
						orOp, subOp = OpI64Or, OpI64Sub
						eqOp, neOp, leUOp, gtUOp = OpI64Eq, OpI64Ne, OpI64LeU, OpI64GtU
					}
					lo, hi := c0, c1
					if lo > hi {
						lo, hi = hi, lo
					}
					diff := c0 ^ c1
					if lo == 0 && hi == 1 {
						cOne := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
							Op: constOp, Typ: typ, Imm64: 1, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
							Block: bid, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
						b.Nodes = SlabAppendOne(f.Slab, b.Nodes, 0)
						copy(b.Nodes[idx+1:], b.Nodes[idx:])
						b.Nodes[idx] = cOne
						idx++
						nd = &f.Nodes[nid]
						if wantEq {
							nd.Op = leUOp
						} else {
							nd.Op = gtUOp
						}
						nd.Arg0, nd.Arg1 = x0, cOne
					} else if diff != 0 && (diff&(diff-1)) == 0 {
						cBit := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
							Op: constOp, Typ: typ, Imm64: diff, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
							Block: bid, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
						orID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
							Op: orOp, Typ: typ, Arg0: x0, Arg1: cBit, Arg2: NoVal,
							Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
						})
						cTgt := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
							Op: constOp, Typ: typ, Imm64: c0 | diff, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
							Block: bid, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
						b.Nodes = SlabAppend(f.Slab, b.Nodes, 0, 0, 0)
						copy(b.Nodes[idx+3:], b.Nodes[idx:])
						b.Nodes[idx], b.Nodes[idx+1], b.Nodes[idx+2] = cBit, orID, cTgt
						idx += 3
						nd = &f.Nodes[nid]
						if wantEq {
							nd.Op = eqOp
						} else {
							nd.Op = neOp
						}
						nd.Arg0, nd.Arg1 = orID, cTgt
					} else if (!is64_0 && uint32(hi) == uint32(lo)+1) || (is64_0 && hi == lo+1) {
						cLo := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
							Op: constOp, Typ: typ, Imm64: lo, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
							Block: bid, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
						subID := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
							Op: subOp, Typ: typ, Arg0: x0, Arg1: cLo, Arg2: NoVal,
							Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
						})
						cOne := uint16(len(f.Nodes))
						f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
							Op: constOp, Typ: typ, Imm64: 1, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
							Block: bid, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
						})
						b.Nodes = SlabAppend(f.Slab, b.Nodes, 0, 0, 0)
						copy(b.Nodes[idx+3:], b.Nodes[idx:])
						b.Nodes[idx], b.Nodes[idx+1], b.Nodes[idx+2] = cLo, subID, cOne
						idx += 3
						nd = &f.Nodes[nid]
						if wantEq {
							nd.Op = leUOp
						} else {
							nd.Op = gtUOp
						}
						nd.Arg0, nd.Arg1 = subID, cOne
					}
				}
				continue
			}
			b1, ok1 := parseBound(nd.Arg1, wantInside)
			if !ok1 || b0.x != b1.x || b0.is64 != b1.is64 || b0.signed != b1.signed || b0.isLo == b1.isLo {
				continue
			}
			lo, hi := b0.val, b1.val
			if !b0.isLo {
				lo, hi = b1.val, b0.val
			}
			var span uint64
			if !b0.is64 {
				if b0.signed {
					if int32(lo) > int32(hi) {
						continue
					}
					span = uint64(uint32(int32(hi) - int32(lo)))
				} else {
					if uint32(lo) > uint32(hi) {
						continue
					}
					span = uint64(uint32(hi) - uint32(lo))
				}
				if span == 0xFFFFFFFF {
					continue
				}
			} else {
				if b0.signed {
					if int64(lo) > int64(hi) {
						continue
					}
					span = uint64(int64(hi) - int64(lo))
				} else {
					if lo > hi {
						continue
					}
					span = hi - lo
				}
				if span == ^uint64(0) {
					continue
				}
			}

			// Emit `sub = x - lo` (omitted when lo == 0) and `spanConst`, then rewrite nd.
			var lhsID uint16
			var inserted [3]uint16
			nIns := 0
			if (!b0.is64 && uint32(lo) == 0) || (b0.is64 && lo == 0) {
				lhsID = b0.x
			} else {
				loConstID := uint16(len(f.Nodes))
				if !b0.is64 {
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{Op: OpConstI32, Typ: MtI32, Imm64: uint64(uint32(lo)), Block: bid, PhysReg: RegNone, HomeSlot: NoSlot})
				} else {
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{Op: OpConstI64, Typ: MtI64, Imm64: lo, Block: bid, PhysReg: RegNone, HomeSlot: NoSlot})
				}
				subID := uint16(len(f.Nodes))
				if !b0.is64 {
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{Op: OpI32Sub, Typ: MtI32, Arg0: b0.x, Arg1: loConstID, Block: bid, PhysReg: RegNone, HomeSlot: NoSlot})
				} else {
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{Op: OpI64Sub, Typ: MtI64, Arg0: b0.x, Arg1: loConstID, Block: bid, PhysReg: RegNone, HomeSlot: NoSlot})
				}
				inserted[nIns] = loConstID
				nIns++
				inserted[nIns] = subID
				nIns++
				lhsID = subID
			}
			spanConstID := uint16(len(f.Nodes))
			if !b0.is64 {
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{Op: OpConstI32, Typ: MtI32, Imm64: span, Block: bid, PhysReg: RegNone, HomeSlot: NoSlot})
			} else {
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{Op: OpConstI64, Typ: MtI64, Imm64: span, Block: bid, PhysReg: RegNone, HomeSlot: NoSlot})
			}
			inserted[nIns] = spanConstID
			nIns++

			// Insert new nodes right before nd in b.Nodes.
			oldLen := len(b.Nodes)
			b.Nodes = SlabAppendSlice(f.Slab,

				b.Nodes, inserted[:nIns])
			copy(b.Nodes[idx+nIns:], b.Nodes[idx:oldLen])
			copy(b.Nodes[idx:idx+nIns], inserted[:nIns])
			idx += nIns

			nd = &f.Nodes[nid]
			if !b0.is64 {
				if wantInside {
					nd.Op = OpI32LeU
				} else {
					nd.Op = OpI32GtU
				}
			} else {
				if wantInside {
					nd.Op = OpI64LeU
				} else {
					nd.Op = OpI64GtU
				}
			}
			nd.Arg0 = lhsID
			nd.Arg1 = spanConstID
		}
	}
}

// peepholeMergeBitRanges merges pairs of equal-width unsigned range or equality
// tests OR'd together whose base constants differ by a single power-of-2 bit
// without carrying into that bit:
//
//	((x - A) <=u W) | ((x - (A^bit)) <=u W)  ->  ((x | bit) - (A | bit)) <=u W
//	(x == A) | (x == (A^bit))                ->  (x | bit) == (A | bit)
//
// Also matches 3-way OR chains `r0 | (r1 | r2)` and `(r0 | r1) | r2`, catching
// ASCII letter/hex checks like `('A'..'Z') || ('a'..'z') || ('0'..'9')` after
// if-conversion and boolean-select lowering.
func (f *Func) peepholeMergeBitRanges() bool {
	if len(f.Nodes) < 6 || len(f.Nodes) >= MaxNodes-16 {
		return false
	}
	isOrLike := func(nd *Node) (uint16, uint16, bool) {
		if nd.Dead {
			return NoVal, NoVal, false
		}
		if nd.Op == OpI32Or && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			return nd.Arg0, nd.Arg1, true
		}
		if nd.Op == OpSelect && nd.Typ == MtI32 && !nd.IsGCRef &&
			nd.Arg0 != NoVal && nd.Arg1 != NoVal && nd.Arg2 != NoVal &&
			f.Nodes[nd.Arg0].Op == OpConstI32 && uint32(f.Nodes[nd.Arg0].Imm64) == 1 {
			return nd.Arg2, nd.Arg1, true
		}
		return NoVal, NoVal, false
	}
	hasOr := false
	for _, bid := range f.RPO {
		for _, nid := range f.Blocks[bid].Nodes {
			if _, _, ok := isOrLike(&f.Nodes[nid]); ok {
				hasOr = true
				break
			}
		}
		if hasOr {
			break
		}
	}
	if !hasOr {
		return false
	}

	matchRange := func(id uint16) (x uint16, base, width uint32, ok bool) {
		if id == NoVal || int(id) >= len(f.Nodes) {
			return NoVal, 0, 0, false
		}
		n := &f.Nodes[id]
		if n.Dead || n.Arg0 == NoVal || n.Arg1 == NoVal {
			return NoVal, 0, 0, false
		}
		switch n.Op {
		case OpI32Eq:
			a0, a1 := &f.Nodes[n.Arg0], &f.Nodes[n.Arg1]
			if a1.Op == OpConstI32 && a0.Op != OpConstI32 {
				return n.Arg0, uint32(a1.Imm64), 0, true
			}
			if a0.Op == OpConstI32 && a1.Op != OpConstI32 {
				return n.Arg1, uint32(a0.Imm64), 0, true
			}
		case OpI32LeU, OpI32LtU:
			rn := &f.Nodes[n.Arg1]
			if rn.Op != OpConstI32 {
				return NoVal, 0, 0, false
			}
			w := uint32(rn.Imm64)
			if n.Op == OpI32LtU {
				if w == 0 {
					return NoVal, 0, 0, false
				}
				w--
			}
			if w == 0xFFFFFFFF {
				return NoVal, 0, 0, false
			}
			ln := &f.Nodes[n.Arg0]
			if ln.Dead {
				return NoVal, 0, 0, false
			}
			if ln.Op == OpI32Sub && ln.Arg0 != NoVal && ln.Arg1 != NoVal && f.Nodes[ln.Arg1].Op == OpConstI32 {
				return ln.Arg0, uint32(f.Nodes[ln.Arg1].Imm64), w, true
			}
			if ln.Op == OpI32Add && ln.Arg0 != NoVal && ln.Arg1 != NoVal {
				if f.Nodes[ln.Arg1].Op == OpConstI32 {
					return ln.Arg0, uint32(-int32(f.Nodes[ln.Arg1].Imm64)), w, true
				}
				if f.Nodes[ln.Arg0].Op == OpConstI32 {
					return ln.Arg1, uint32(-int32(f.Nodes[ln.Arg0].Imm64)), w, true
				}
			}
			return n.Arg0, 0, w, true
		}
		return NoVal, 0, 0, false
	}

	canMerge := func(x0 uint16, a0, w0 uint32, x1 uint16, a1, w1 uint32) (diff, hi uint32, ok bool) {
		if x0 != x1 || w0 != w1 {
			return 0, 0, false
		}
		diff = a0 ^ a1
		if diff == 0 || diff&(diff-1) != 0 {
			return 0, 0, false
		}
		lo := a0 &^ diff
		hi = a0 | diff
		if uint64(lo&(diff-1))+uint64(w0) >= uint64(diff) {
			return 0, 0, false
		}
		return diff, hi, true
	}

	changed := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if len(f.Nodes) >= MaxNodes-16 {
			break
		}
		for idx := 0; idx < len(b.Nodes); idx++ {
			if len(f.Nodes) >= MaxNodes-16 {
				break
			}
			nid := b.Nodes[idx]
			nd := &f.Nodes[nid]
			lhs, rhs, okOr := isOrLike(nd)
			if !okOr {
				continue
			}

			var x uint16
			var diff, hi, w uint32
			var other uint16 = NoVal
			matched := false

			x0, a0, w0, ok0 := matchRange(lhs)
			x1, a1, w1, ok1 := matchRange(rhs)
			if ok0 && ok1 {
				if d, h, ok := canMerge(x0, a0, w0, x1, a1, w1); ok {
					x, diff, hi, w, matched = x0, d, h, w0, true
				}
			}
			if !matched && ok0 {
				if r0, r1, okR := isOrLike(&f.Nodes[rhs]); okR {
					if rx, ra, rw, rok := matchRange(r0); rok {
						if d, h, ok := canMerge(x0, a0, w0, rx, ra, rw); ok {
							x, diff, hi, w, other, matched = x0, d, h, w0, r1, true
						}
					}
					if !matched {
						if rx, ra, rw, rok := matchRange(r1); rok {
							if d, h, ok := canMerge(x0, a0, w0, rx, ra, rw); ok {
								x, diff, hi, w, other, matched = x0, d, h, w0, r0, true
							}
						}
					}
				}
			}
			if !matched && ok1 {
				if l0, l1, okL := isOrLike(&f.Nodes[lhs]); okL {
					if lx, la, lw, lok := matchRange(l0); lok {
						if d, h, ok := canMerge(x1, a1, w1, lx, la, lw); ok {
							x, diff, hi, w, other, matched = x1, d, h, w1, l1, true
						}
					}
					if !matched {
						if lx, la, lw, lok := matchRange(l1); lok {
							if d, h, ok := canMerge(x1, a1, w1, lx, la, lw); ok {
								x, diff, hi, w, other, matched = x1, d, h, w1, l0, true
							}
						}
					}
				}
			}
			if !matched {
				continue
			}

			var ins [6]uint16
			nIns := 0
			emit := func(n Node) uint16 {
				id := uint16(len(f.Nodes))
				n.Block = bid
				n.PhysReg = RegNone
				n.HomeSlot = NoSlot
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, n)
				ins[nIns] = id
				nIns++
				return id
			}

			cDiff := emit(Node{Op: OpConstI32, Typ: MtI32, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: uint64(diff), Remat: true})
			orX := emit(Node{Op: OpI32Or, Typ: MtI32, Arg0: x, Arg1: cDiff, Arg2: NoVal})
			cHi := emit(Node{Op: OpConstI32, Typ: MtI32, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: uint64(hi), Remat: true})

			var cmpOp Op
			var cmpA0, cmpA1 uint16
			if w == 0 {
				cmpOp, cmpA0, cmpA1 = OpI32Eq, orX, cHi
			} else {
				subX := emit(Node{Op: OpI32Sub, Typ: MtI32, Arg0: orX, Arg1: cHi, Arg2: NoVal})
				cW := emit(Node{Op: OpConstI32, Typ: MtI32, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal, Imm64: uint64(w), Remat: true})
				cmpOp, cmpA0, cmpA1 = OpI32LeU, subX, cW
			}

			if other == NoVal {
				oldLen := len(b.Nodes)
				b.Nodes = SlabAppendSlice(f.Slab, b.Nodes, ins[:nIns])
				copy(b.Nodes[idx+nIns:], b.Nodes[idx:oldLen])
				copy(b.Nodes[idx:idx+nIns], ins[:nIns])
				idx += nIns
				nd = &f.Nodes[nid]
				nd.Op, nd.Arg0, nd.Arg1, nd.Arg2 = cmpOp, cmpA0, cmpA1, NoVal
			} else {
				merged := emit(Node{Op: cmpOp, Typ: MtI32, Arg0: cmpA0, Arg1: cmpA1, Arg2: NoVal})
				oldLen := len(b.Nodes)
				b.Nodes = SlabAppendSlice(f.Slab, b.Nodes, ins[:nIns])
				copy(b.Nodes[idx+nIns:], b.Nodes[idx:oldLen])
				copy(b.Nodes[idx:idx+nIns], ins[:nIns])
				idx += nIns
				nd = &f.Nodes[nid]
				if nd.Op == OpSelect {
					nd.Arg1, nd.Arg2 = other, merged
				} else {
					nd.Op, nd.Arg0, nd.Arg1, nd.Arg2 = OpI32Or, merged, other, NoVal
				}
			}
			f.OpFlags |= FlagBitwise
			changed = true
		}
	}
	return changed
}

// foldKnownBoundOffsets folds `load/store(i32.add(idx, K), off)` into
// `load/store(idx, off+K)` when `idx` has a statically proved upper bound
// (from leading zeros of `and`/`shr_u`/`load8_u`/`load16_u`/`wrap_i64`, or
// from a counted loop induction variable guarded by a constant upper bound,
// including `i32.shl(iv, s)`) so `maxVal(idx) + K <= 0xFFFFFFFF` (cannot wrap
// 32-bit unsigned). Running before runLICM lets LICM hoist `OpHostConstBase`
// and Rule E1 fuse scaled UXTW addressing out of loops.

func (zr *zRareFunc) peepholeBswap32() {
	f := zr.Func
	nNodes := len(f.Nodes)
	if nNodes < 5 {
		return
	}
	const32 := func(id uint16) (uint32, bool) {
		if id == NoVal || int(id) >= nNodes {
			return 0, false
		}
		nd := &f.Nodes[id]
		if nd.Op == OpConstI32 {
			return uint32(nd.Imm64), true
		}
		return 0, false
	}
	matchAndMask := func(id uint16) (uint16, uint32, bool) {
		if id == NoVal || int(id) >= nNodes {
			return 0, 0, false
		}
		nd := &f.Nodes[id]
		if nd.Dead || nd.Op != OpI32And {
			return 0, 0, false
		}
		if c, ok := const32(nd.Arg1); ok {
			return nd.Arg0, c, true
		}
		if c, ok := const32(nd.Arg0); ok {
			return nd.Arg1, c, true
		}
		return 0, 0, false
	}
	matchRotRight := func(id uint16) (uint16, uint32, bool) {
		if id == NoVal || int(id) >= nNodes {
			return 0, 0, false
		}
		nd := &f.Nodes[id]
		if nd.Dead || (nd.Op != OpI32Rotr && nd.Op != OpI32Rotl) {
			return 0, 0, false
		}
		k, ok := const32(nd.Arg1)
		if !ok {
			return 0, 0, false
		}
		k &= 31
		if nd.Op == OpI32Rotl {
			k = (32 - k) & 31
		}
		return nd.Arg0, k, true
	}
	matchBswapHalf := func(id uint16) (uint16, uint8) {
		if rArg, k, ok := matchRotRight(id); ok {
			if x, m, ok2 := matchAndMask(rArg); ok2 {
				if k == 8 && m == 0x00ff00ff {
					return x, 1
				}
				if k == 24 && m == 0xff00ff00 {
					return x, 2
				}
			}
		}
		if aArg, m, ok := matchAndMask(id); ok {
			if x, k, ok2 := matchRotRight(aArg); ok2 {
				if k == 8 && m == 0xff00ff00 {
					return x, 1
				}
				if k == 24 && m == 0x00ff00ff {
					return x, 2
				}
			}
		}
		return NoVal, 0
	}
	matchShiftByte := func(id uint16) (uint16, uint8) {
		if id == NoVal || int(id) >= nNodes {
			return NoVal, 0
		}
		nd := &f.Nodes[id]
		if nd.Dead {
			return NoVal, 0
		}
		switch nd.Op {
		case OpI32Shl:
			if k, ok := const32(nd.Arg1); ok {
				k &= 31
				if k == 24 {
					return nd.Arg0, 8
				}
				if k == 8 {
					if x, m, ok2 := matchAndMask(nd.Arg0); ok2 && m == 0x0000ff00 {
						return x, 4
					}
				}
			}
		case OpI32ShrU:
			if k, ok := const32(nd.Arg1); ok {
				k &= 31
				if k == 24 {
					return nd.Arg0, 1
				}
				if k == 8 {
					if x, m, ok2 := matchAndMask(nd.Arg0); ok2 && m == 0x00ff0000 {
						return x, 2
					}
				}
			}
		case OpI32And:
			if aArg, m, ok := matchAndMask(id); ok && int(aArg) < nNodes {
				an := &f.Nodes[aArg]
				if !an.Dead {
					if m == 0x00ff0000 && an.Op == OpI32Shl {
						if k, ok2 := const32(an.Arg1); ok2 && (k&31) == 8 {
							return an.Arg0, 4
						}
					} else if m == 0x0000ff00 && an.Op == OpI32ShrU {
						if k, ok2 := const32(an.Arg1); ok2 && (k&31) == 8 {
							return an.Arg0, 2
						}
					}
				}
			}
		}
		return NoVal, 0
	}

	var collectOrBytes func(id uint16, depth int) (uint16, uint8, bool)
	collectOrBytes = func(id uint16, depth int) (uint16, uint8, bool) {
		if depth > 4 || id == NoVal || int(id) >= nNodes {
			return NoVal, 0, false
		}
		if x, bm := matchShiftByte(id); bm != 0 {
			return x, bm, true
		}
		nd := &f.Nodes[id]
		if nd.Dead || nd.Op != OpI32Or {
			return NoVal, 0, false
		}
		x0, m0, ok0 := collectOrBytes(nd.Arg0, depth+1)
		if !ok0 {
			return NoVal, 0, false
		}
		x1, m1, ok1 := collectOrBytes(nd.Arg1, depth+1)
		if !ok1 || x0 != x1 || (m0&m1) != 0 {
			return NoVal, 0, false
		}
		return x0, m0 | m1, true
	}

	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op != OpI32Or {
				continue
			}
			x0, h0 := matchBswapHalf(nd.Arg0)
			if h0 != 0 {
				x1, h1 := matchBswapHalf(nd.Arg1)
				if h1 != 0 && x0 == x1 && (h0|h1) == 3 {
					nd.Op = OpI32Bswap
					nd.Arg0 = x0
					nd.Arg1 = NoVal
					nd.Arg2 = NoVal
					continue
				}
			}
			if x, mask, ok := collectOrBytes(nid, 0); ok && mask == 0xF {
				nd.Op = OpI32Bswap
				nd.Arg0 = x
				nd.Arg1 = NoVal
				nd.Arg2 = NoVal
			}
		}
	}

	// 64-bit byte-swap idioms -> single OpI64Bswap (REV Xd, Xn / BSWAP r64).
	hasI64Or := false
	for i := 0; i < nNodes; i++ {
		if !f.Nodes[i].Dead && f.Nodes[i].Op == OpI64Or {
			hasI64Or = true
			break
		}
	}
	if !hasI64Or {
		return
	}
	isConst64 := func(id uint16, want uint64) bool {
		return id != NoVal && int(id) < nNodes && f.Nodes[id].Op == OpConstI64 && f.Nodes[id].Imm64 == want
	}
	const64Shift := func(id uint16) (uint64, bool) {
		if id == NoVal || int(id) >= nNodes || f.Nodes[id].Op != OpConstI64 {
			return 0, false
		}
		return f.Nodes[id].Imm64 & 63, true
	}
	const64Mask := func(id uint16) (uint64, bool) {
		if id == NoVal || int(id) >= nNodes || f.Nodes[id].Op != OpConstI64 {
			return 0, false
		}
		return f.Nodes[id].Imm64, true
	}
	// Pattern A: 8-way shift+mask OR-tree.
	matchByte64 := func(id uint16) (uint16, uint8, bool) {
		if id == NoVal || int(id) >= nNodes {
			return NoVal, 0, false
		}
		nd := &f.Nodes[id]
		if nd.Dead || nd.Arg0 == NoVal || nd.Arg1 == NoVal {
			return NoVal, 0, false
		}
		switch nd.Op {
		case OpI64ShrU:
			sh, ok := const64Shift(nd.Arg1)
			if !ok {
				return NoVal, 0, false
			}
			if sh == 56 {
				return nd.Arg0, 1 << 0, true // src byte 7 -> dst byte 0
			}
			an := &f.Nodes[nd.Arg0]
			if !an.Dead && an.Op == OpI64And && an.Arg0 != NoVal && an.Arg1 != NoVal {
				var x uint16
				var m uint64
				if mv, okM := const64Mask(an.Arg1); okM {
					x, m = an.Arg0, mv
				} else if mv, okM := const64Mask(an.Arg0); okM {
					x, m = an.Arg1, mv
				} else {
					return NoVal, 0, false
				}
				for dst := uint64(0); dst < 4; dst++ {
					src := 7 - dst
					if sh == (src-dst)*8 && m == (uint64(0xFF)<<(src*8)) {
						return x, uint8(1) << dst, true
					}
				}
			}
		case OpI64Shl:
			sh, ok := const64Shift(nd.Arg1)
			if !ok {
				return NoVal, 0, false
			}
			if sh == 56 {
				return nd.Arg0, 1 << 7, true // src byte 0 -> dst byte 7
			}
			an := &f.Nodes[nd.Arg0]
			if !an.Dead && an.Op == OpI64And && an.Arg0 != NoVal && an.Arg1 != NoVal {
				var x uint16
				var m uint64
				if mv, okM := const64Mask(an.Arg1); okM {
					x, m = an.Arg0, mv
				} else if mv, okM := const64Mask(an.Arg0); okM {
					x, m = an.Arg1, mv
				} else {
					return NoVal, 0, false
				}
				for dst := uint64(4); dst < 8; dst++ {
					src := 7 - dst
					if sh == (dst-src)*8 && m == (uint64(0xFF)<<(src*8)) {
						return x, uint8(1) << dst, true
					}
				}
			}
		case OpI64And:
			var sID uint16
			var m uint64
			if mv, okM := const64Mask(nd.Arg1); okM {
				sID, m = nd.Arg0, mv
			} else if mv, okM := const64Mask(nd.Arg0); okM {
				sID, m = nd.Arg1, mv
			} else {
				return NoVal, 0, false
			}
			if sID == NoVal || int(sID) >= nNodes {
				return NoVal, 0, false
			}
			sn := &f.Nodes[sID]
			if sn.Dead || sn.Arg0 == NoVal || sn.Arg1 == NoVal {
				return NoVal, 0, false
			}
			sh, ok := const64Shift(sn.Arg1)
			if !ok {
				return NoVal, 0, false
			}
			if sn.Op == OpI64ShrU {
				for dst := uint64(0); dst < 4; dst++ {
					src := 7 - dst
					if sh == (src-dst)*8 && m == (uint64(0xFF)<<(dst*8)) {
						return sn.Arg0, uint8(1) << dst, true
					}
				}
			} else if sn.Op == OpI64Shl {
				for dst := uint64(4); dst < 8; dst++ {
					src := 7 - dst
					if sh == (dst-src)*8 && m == (uint64(0xFF)<<(dst*8)) {
						return sn.Arg0, uint8(1) << dst, true
					}
				}
			}
		}
		return NoVal, 0, false
	}
	var collectOrBytes64 func(id uint16, depth int) (uint16, uint8, bool)
	collectOrBytes64 = func(id uint16, depth int) (uint16, uint8, bool) {
		if depth > 8 || id == NoVal || int(id) >= nNodes {
			return NoVal, 0, false
		}
		nd := &f.Nodes[id]
		if nd.Dead {
			return NoVal, 0, false
		}
		if nd.Op == OpI64Or || nd.Op == OpI64Add {
			x0, m0, ok0 := collectOrBytes64(nd.Arg0, depth+1)
			if !ok0 {
				return NoVal, 0, false
			}
			x1, m1, ok1 := collectOrBytes64(nd.Arg1, depth+1)
			if !ok1 || x0 != x1 || (m0&m1) != 0 {
				return NoVal, 0, false
			}
			return x0, m0 | m1, true
		}
		return matchByte64(id)
	}
	// Pattern C: 3-step butterfly swap helper: ((v & hiMask) >> sh) | ((v & loMask) << sh)
	matchMaskedSwap := func(id uint16, sh uint64, loMask, hiMask uint64) (uint16, bool) {
		if id == NoVal || int(id) >= nNodes {
			return NoVal, false
		}
		nd := &f.Nodes[id]
		if nd.Dead || nd.Op != OpI64Or || nd.Arg0 == NoVal || nd.Arg1 == NoVal {
			return NoVal, false
		}
		matchHalf := func(hid uint16) (uint16, bool, bool) { // (src, isLeft, ok)
			if hid == NoVal || int(hid) >= nNodes {
				return NoVal, false, false
			}
			hn := &f.Nodes[hid]
			if hn.Dead || hn.Arg0 == NoVal || hn.Arg1 == NoVal {
				return NoVal, false, false
			}
			if hn.Op == OpI64Shl || hn.Op == OpI64ShrU {
				s, ok := const64Shift(hn.Arg1)
				if !ok || s != sh {
					return NoVal, false, false
				}
				an := &f.Nodes[hn.Arg0]
				if an.Dead || an.Op != OpI64And || an.Arg0 == NoVal || an.Arg1 == NoVal {
					return NoVal, false, false
				}
				want := loMask
				if hn.Op == OpI64ShrU {
					want = hiMask
				}
				if isConst64(an.Arg1, want) {
					return an.Arg0, hn.Op == OpI64Shl, true
				}
				if isConst64(an.Arg0, want) {
					return an.Arg1, hn.Op == OpI64Shl, true
				}
			} else if hn.Op == OpI64And {
				var sID uint16
				var m uint64
				if mv, ok := const64Mask(hn.Arg1); ok {
					sID, m = hn.Arg0, mv
				} else if mv, ok := const64Mask(hn.Arg0); ok {
					sID, m = hn.Arg1, mv
				} else {
					return NoVal, false, false
				}
				sn := &f.Nodes[sID]
				if sn.Dead || (sn.Op != OpI64Shl && sn.Op != OpI64ShrU) || sn.Arg0 == NoVal || sn.Arg1 == NoVal {
					return NoVal, false, false
				}
				s, ok := const64Shift(sn.Arg1)
				if !ok || s != sh {
					return NoVal, false, false
				}
				if sn.Op == OpI64Shl && m == hiMask {
					return sn.Arg0, true, true
				}
				if sn.Op == OpI64ShrU && m == loMask {
					return sn.Arg0, false, true
				}
			}
			return NoVal, false, false
		}
		x0, l0, ok0 := matchHalf(nd.Arg0)
		if !ok0 {
			return NoVal, false
		}
		x1, l1, ok1 := matchHalf(nd.Arg1)
		if !ok1 || x0 != x1 || l0 == l1 {
			return NoVal, false
		}
		return x0, true
	}
	matchSwap32 := func(id uint16) (uint16, bool) {
		if id == NoVal || int(id) >= nNodes {
			return NoVal, false
		}
		nd := &f.Nodes[id]
		if nd.Dead || nd.Arg0 == NoVal || nd.Arg1 == NoVal {
			return NoVal, false
		}
		if (nd.Op == OpI64Rotl || nd.Op == OpI64Rotr) && isConst64(nd.Arg1, 32) {
			return nd.Arg0, true
		}
		if nd.Op == OpI64Or {
			a0, a1 := &f.Nodes[nd.Arg0], &f.Nodes[nd.Arg1]
			if !a0.Dead && !a1.Dead {
				if a0.Op == OpI64Shl && a1.Op == OpI64ShrU && a0.Arg0 == a1.Arg0 && isConst64(a0.Arg1, 32) && isConst64(a1.Arg1, 32) {
					return a0.Arg0, true
				}
				if a1.Op == OpI64Shl && a0.Op == OpI64ShrU && a0.Arg0 == a1.Arg0 && isConst64(a0.Arg1, 32) && isConst64(a1.Arg1, 32) {
					return a0.Arg0, true
				}
			}
		}
		return NoVal, false
	}
	// Pattern B: (zext(bswap32(wrap(x))) << 32) | zext(bswap32(wrap(x >>u 32))).
	matchTwoBswap32 := func(aID, bID uint16) (uint16, bool) {
		if aID == NoVal || bID == NoVal || int(aID) >= nNodes || int(bID) >= nNodes {
			return NoVal, false
		}
		an, bn := &f.Nodes[aID], &f.Nodes[bID]
		if an.Dead || bn.Dead || an.Op != OpI64Shl || !isConst64(an.Arg1, 32) || bn.Op != OpI64ExtendI32U {
			return NoVal, false
		}
		if an.Arg0 == NoVal || f.Nodes[an.Arg0].Op != OpI64ExtendI32U {
			return NoVal, false
		}
		bsLo := &f.Nodes[f.Nodes[an.Arg0].Arg0]
		bsHi := &f.Nodes[bn.Arg0]
		if bsLo.Dead || bsHi.Dead || bsLo.Op != OpI32Bswap || bsHi.Op != OpI32Bswap {
			return NoVal, false
		}
		wLo := &f.Nodes[bsLo.Arg0]
		wHi := &f.Nodes[bsHi.Arg0]
		if wLo.Dead || wHi.Dead || wLo.Op != OpI32WrapI64 || wHi.Op != OpI32WrapI64 {
			return NoVal, false
		}
		shr := &f.Nodes[wHi.Arg0]
		if !shr.Dead && shr.Op == OpI64ShrU && shr.Arg0 == wLo.Arg0 && isConst64(shr.Arg1, 32) {
			return wLo.Arg0, true
		}
		return NoVal, false
	}

	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op != OpI64Or || nd.Arg0 == NoVal || nd.Arg1 == NoVal {
				continue
			}
			if x, ok := matchTwoBswap32(nd.Arg0, nd.Arg1); ok {
				nd.Op, nd.Arg0, nd.Arg1, nd.Arg2 = OpI64Bswap, x, NoVal, NoVal
				continue
			}
			if x, ok := matchTwoBswap32(nd.Arg1, nd.Arg0); ok {
				nd.Op, nd.Arg0, nd.Arg1, nd.Arg2 = OpI64Bswap, x, NoVal, NoVal
				continue
			}
			if mid, ok := matchMaskedSwap(nid, 8, 0x00FF00FF00FF00FF, 0xFF00FF00FF00FF00); ok {
				if sw32, ok2 := matchMaskedSwap(mid, 16, 0x0000FFFF0000FFFF, 0xFFFF0000FFFF0000); ok2 {
					if x, ok3 := matchSwap32(sw32); ok3 {
						nd.Op, nd.Arg0, nd.Arg1, nd.Arg2 = OpI64Bswap, x, NoVal, NoVal
						continue
					}
				}
			}
			if x, mask, ok := collectOrBytes64(nid, 0); ok && mask == 0xFF {
				nd.Op, nd.Arg0, nd.Arg1, nd.Arg2 = OpI64Bswap, x, NoVal, NoVal
			}
		}
	}
}

// runLocalCSE eliminates duplicate pure expressions within each basic block
// (resetting across calls so live ranges are never extended across call sites).

//go:noinline
func (zr *zColdFunc) peepholeKnownBits() bool {
	f := zr.Func
	nNodes := len(f.Nodes)
	if nNodes < 4 || len(f.Phis) == 0 || len(f.RPO) > 512 || f.OpFlags&(FlagBitwise|FlagShift) == 0 || nNodes >= MaxNodes-32 {
		return false
	}
	hasI32Phi := false
	for i := range f.Phis {
		p := &f.Phis[i]
		if p.Typ == MtI32 && p.ValID != NoVal && int(p.ValID) < nNodes && !f.Nodes[p.ValID].Dead {
			hasI32Phi = true
			break
		}
	}
	if !hasI32Phi {
		return false
	}

	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	ones := SlabMake[uint32](f.TmpSlab, nNodes)
	zeros := SlabMake[uint32](f.TmpSlab, nNodes)
	vis := SlabMake[uint8](f.TmpSlab, nNodes)

	for i := 0; i < nNodes; i++ {
		nd := &f.Nodes[i]
		if !nd.Dead && nd.Op == OpConstI32 {
			c := uint32(nd.Imm64)
			ones[i] = c
			zeros[i] = ^c
			vis[i] = 1
		} else if !nd.Dead && nd.Typ != MtI32 {
			// Non-i32 nodes (e.g. i64 values consumed directly by i32 ops after
			// wrap elision) are treated as conservatively unknown i32 bit patterns
			// so they never leave downstream i32 nodes unvisited (vis==0).
			vis[i] = 1
		}
	}

	maxPasses := 1
	if f.HasAnyLoop {
		maxPasses = 6
	}
	converged := false
	for pass := 0; pass < maxPasses; pass++ {
		changed := false
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			for _, pnid := range b.Phis {
				nd := &f.Nodes[pnid]
				if nd.Dead || nd.Typ != MtI32 {
					continue
				}
				p := &f.Phis[nd.Arg0]
				if p.InCount == 0 {
					continue
				}
				o := ^uint32(0)
				z := ^uint32(0)
				hasVis := false
				for k := uint16(0); k < p.InCount; k++ {
					iv := f.PhiInputs[p.InStart+uint32(k)].Val
					if iv == pnid {
						continue
					}
					if iv == NoVal || int(iv) >= nNodes {
						o, z = 0, 0
						hasVis = true
						break
					}
					if vis[iv] == 0 {
						continue
					}
					o &= ones[iv]
					z &= zeros[iv]
					hasVis = true
				}
				if hasVis && (vis[pnid] == 0 || ones[pnid] != o || zeros[pnid] != z) {
					vis[pnid] = 1
					ones[pnid] = o
					zeros[pnid] = z
					changed = true
				}
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Typ != MtI32 {
					continue
				}
				var o, z uint32
				ready := true
				switch nd.Op {
				case OpConstI32:
					c := uint32(nd.Imm64)
					o, z = c, ^c
				case OpCopy:
					if nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
						if vis[nd.Arg0] == 0 {
							ready = false
						} else {
							o, z = ones[nd.Arg0], zeros[nd.Arg0]
						}
					}
				case OpLoad, OpGCV6StructGet, OpGCV6ArrayLoad:
					switch nd.Sub &^ MemFlagMask {
					case MemI8U:
						z = 0xFFFFFF00
					case MemI16U:
						z = 0xFFFF0000
					}
				case OpCall:
					if nd.Sub == 0 && int(nd.Imm32) < len(f.CalleeReturnFacts) {
						rf := f.CalleeReturnFacts[nd.Imm32]
						if rf.Flags&analysis.ReturnFactKnownBits != 0 {
							o = uint32(rf.KnownOne)
							z = uint32(rf.KnownZero)
						}
						if rf.Flags&analysis.ReturnFactNonNegI32 != 0 {
							z |= 0x80000000
						}
					}
				case OpI32Or:
					if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
						if vis[nd.Arg0] == 0 || vis[nd.Arg1] == 0 {
							ready = false
						} else {
							o = ones[nd.Arg0] | ones[nd.Arg1]
							z = zeros[nd.Arg0] & zeros[nd.Arg1]
						}
					}
				case OpI32And:
					if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
						if vis[nd.Arg0] == 0 || vis[nd.Arg1] == 0 {
							ready = false
						} else {
							o = ones[nd.Arg0] & ones[nd.Arg1]
							z = zeros[nd.Arg0] | zeros[nd.Arg1]
						}
					}
				case OpI32Xor:
					if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
						if vis[nd.Arg0] == 0 || vis[nd.Arg1] == 0 {
							ready = false
						} else {
							o0, z0 := ones[nd.Arg0], zeros[nd.Arg0]
							o1, z1 := ones[nd.Arg1], zeros[nd.Arg1]
							o = (o0 & z1) | (z0 & o1)
							z = (o0 & o1) | (z0 & z1)
						}
					}
				case OpI32Rotl, OpI32Rotr:
					if nd.Arg0 != NoVal && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
						if vis[nd.Arg0] == 0 {
							ready = false
						} else {
							k := int(uint32(f.Nodes[nd.Arg1].Imm64) & 31)
							if nd.Op == OpI32Rotr {
								k = -k
							}
							o = bits.RotateLeft32(ones[nd.Arg0], k)
							z = bits.RotateLeft32(zeros[nd.Arg0], k)
						}
					}
				case OpI32Extend8S:
					if nd.Arg0 != NoVal {
						if vis[nd.Arg0] == 0 {
							ready = false
						} else {
							o0, z0 := ones[nd.Arg0], zeros[nd.Arg0]
							o = o0 & 0xFF
							z = z0 & 0xFF
							if o0&0x80 != 0 {
								o |= 0xFFFFFF00
							}
							if z0&0x80 != 0 {
								z |= 0xFFFFFF00
							}
						}
					}
				case OpI32Extend16S:
					if nd.Arg0 != NoVal {
						if vis[nd.Arg0] == 0 {
							ready = false
						} else {
							o0, z0 := ones[nd.Arg0], zeros[nd.Arg0]
							o = o0 & 0xFFFF
							z = z0 & 0xFFFF
							if o0&0x8000 != 0 {
								o |= 0xFFFF0000
							}
							if z0&0x8000 != 0 {
								z |= 0xFFFF0000
							}
						}
					}
				case OpI32RemU:
					if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
						d := uint32(f.Nodes[nd.Arg1].Imm64)
						if d > 0 {
							w := bits.Len32(d - 1)
							if w < 32 {
								z = ^uint32(0) << uint(w)
							}
						}
					}
				case OpI32DivU:
					if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
						d := uint32(f.Nodes[nd.Arg1].Imm64)
						if d > 1 {
							w := bits.Len32(0xFFFFFFFF / d)
							if w < 32 {
								z = ^uint32(0) << uint(w)
							}
						}
					}
				case OpI32Shl:
					if nd.Arg0 != NoVal && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
						if vis[nd.Arg0] == 0 {
							ready = false
						} else {
							k := uint32(f.Nodes[nd.Arg1].Imm64) & 31
							o = ones[nd.Arg0] << k
							z = (zeros[nd.Arg0] << k) | ((uint32(1) << k) - 1)
						}
					}
				case OpI32ShrU:
					if nd.Arg0 != NoVal && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
						if vis[nd.Arg0] == 0 {
							ready = false
						} else {
							k := uint32(f.Nodes[nd.Arg1].Imm64) & 31
							o = ones[nd.Arg0] >> k
							z = (zeros[nd.Arg0] >> k) | ^(^uint32(0) >> k)
						}
					}
				case OpI32ShrS:
					if nd.Arg0 != NoVal && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
						if vis[nd.Arg0] == 0 {
							ready = false
						} else {
							k := uint32(f.Nodes[nd.Arg1].Imm64) & 31
							o0, z0 := ones[nd.Arg0], zeros[nd.Arg0]
							topMask := ^(^uint32(0) >> k)
							o = o0 >> k
							if o0&(1<<31) != 0 {
								o |= topMask
							}
							z = z0 >> k
							if z0&(1<<31) != 0 {
								z |= topMask
							}
						}
					}
				case OpI32Add:
					if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
						if vis[nd.Arg0] == 0 || vis[nd.Arg1] == 0 {
							ready = false
						} else {
							o0, z0 := ones[nd.Arg0], zeros[nd.Arg0]
							o1, z1 := ones[nd.Arg1], zeros[nd.Arg1]
							k := bits.TrailingZeros32((^z0) & (^z1))
							var mask uint32
							if k >= 31 {
								mask = 0xFFFFFFFF
							} else {
								mask = (uint32(2) << uint(k)) - 1
							}
							o = ((o0 & z1) | (z0 & o1)) & mask
							z = ((o0 & o1) | (z0 & z1)) & mask
						}
					}
				case OpI32Sub:
					if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
						if vis[nd.Arg0] == 0 || vis[nd.Arg1] == 0 {
							ready = false
						} else {
							o0, z0 := ones[nd.Arg0], zeros[nd.Arg0]
							o1, z1 := ones[nd.Arg1], zeros[nd.Arg1]
							k := bits.TrailingZeros32((^o0) & (^z1))
							var mask uint32
							if k >= 31 {
								mask = 0xFFFFFFFF
							} else {
								mask = (uint32(2) << uint(k)) - 1
							}
							o = ((o0 & z1) | (z0 & o1)) & mask
							z = ((o0 & o1) | (z0 & z1)) & mask
						}
					}
				case OpI32Mul:
					if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
						if vis[nd.Arg0] == 0 || vis[nd.Arg1] == 0 {
							ready = false
						} else {
							o0, z0 := ones[nd.Arg0], zeros[nd.Arg0]
							o1, z1 := ones[nd.Arg1], zeros[nd.Arg1]
							if o0&o1&1 != 0 {
								o = 1
							}
							tz := bits.TrailingZeros32(^z0) + bits.TrailingZeros32(^z1)
							if tz >= 32 {
								z = 0xFFFFFFFF
							} else if tz > 0 {
								z = (uint32(1) << uint(tz)) - 1
							}
						}
					}
				case OpSelect:
					if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
						if vis[nd.Arg0] == 0 || vis[nd.Arg1] == 0 {
							ready = false
						} else if nd.Arg2 != NoVal && vis[nd.Arg2] != 0 && ones[nd.Arg2] != 0 {
							o, z = ones[nd.Arg0], zeros[nd.Arg0]
						} else if nd.Arg2 != NoVal && vis[nd.Arg2] != 0 && zeros[nd.Arg2] == 0xFFFFFFFF {
							o, z = ones[nd.Arg1], zeros[nd.Arg1]
						} else {
							o = ones[nd.Arg0] & ones[nd.Arg1]
							z = zeros[nd.Arg0] & zeros[nd.Arg1]
						}
					}
				case OpI32Eqz:
					if nd.Arg0 != NoVal && vis[nd.Arg0] != 0 {
						if ones[nd.Arg0] != 0 {
							o, z = 0, 0xFFFFFFFF
						} else if zeros[nd.Arg0] == 0xFFFFFFFF {
							o, z = 1, 0xFFFFFFFE
						} else {
							o, z = 0, 0xFFFFFFFE
						}
					} else {
						o, z = 0, 0xFFFFFFFE
					}
				case OpI32Eq:
					if nd.Arg0 != NoVal && nd.Arg1 != NoVal && vis[nd.Arg0] != 0 && vis[nd.Arg1] != 0 {
						o0, z0 := ones[nd.Arg0], zeros[nd.Arg0]
						o1, z1 := ones[nd.Arg1], zeros[nd.Arg1]
						if (o0&z1)|(z0&o1) != 0 {
							o, z = 0, 0xFFFFFFFF
						} else if o0 == o1 && z0 == z1 && (o0|z0) == 0xFFFFFFFF {
							o, z = 1, 0xFFFFFFFE
						} else {
							o, z = 0, 0xFFFFFFFE
						}
					} else {
						o, z = 0, 0xFFFFFFFE
					}
				case OpI32Ne:
					if nd.Arg0 != NoVal && nd.Arg1 != NoVal && vis[nd.Arg0] != 0 && vis[nd.Arg1] != 0 {
						o0, z0 := ones[nd.Arg0], zeros[nd.Arg0]
						o1, z1 := ones[nd.Arg1], zeros[nd.Arg1]
						if (o0&z1)|(z0&o1) != 0 {
							o, z = 1, 0xFFFFFFFE
						} else if o0 == o1 && z0 == z1 && (o0|z0) == 0xFFFFFFFF {
							o, z = 0, 0xFFFFFFFF
						} else {
							o, z = 0, 0xFFFFFFFE
						}
					} else {
						o, z = 0, 0xFFFFFFFE
					}
				case OpI32Clz, OpI32Ctz, OpI32Popcnt:
					z = 0xFFFFFFC0
				default:
					if nd.Op == OpI64Eqz || (nd.Op >= OpI32Eq && nd.Op <= OpI64GeU) || (nd.Op >= OpF32Eq && nd.Op <= OpF64Ge) {
						z = 0xFFFFFFFE
					}
				}
				if ready && (vis[nid] == 0 || ones[nid] != o || zeros[nid] != z) {
					vis[nid] = 1
					ones[nid] = o
					zeros[nid] = z
					changed = true
				}
			}
		}
		if !changed || !f.HasAnyLoop {
			converged = true
			break
		}
	}
	if !converged {
		return false
	}
	// Soundness barrier: never fold if any live i32 Phi still has an unvisited
	// non-self input (which would have been optimistically skipped above).
	for _, bid := range f.RPO {
		for _, pnid := range f.Blocks[bid].Phis {
			nd := &f.Nodes[pnid]
			if nd.Dead || nd.Typ != MtI32 {
				continue
			}
			p := &f.Phis[nd.Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				iv := f.PhiInputs[p.InStart+uint32(k)].Val
				if iv == pnid || iv == NoVal || int(iv) >= nNodes {
					continue
				}
				if vis[iv] == 0 {
					return false
				}
			}
		}
	}

	folded := false
	setConst := func(nd *Node, c uint32) {
		nd.Op = OpConstI32
		nd.Imm64 = uint64(c)
		nd.Arg0 = NoVal
		nd.Arg1 = NoVal
		nd.Arg2 = NoVal
		nd.Sub = 0
		folded = true
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op == OpConstI32 {
				continue
			}
			if nd.Typ == MtI32 && vis[nid] != 0 && (ones[nid]&zeros[nid]) == 0 && (ones[nid]|zeros[nid]) == 0xFFFFFFFF && nd.Op.IsPure() {
				setConst(nd, ones[nid])
				continue
			}
			switch nd.Op {
			case OpI32Eqz:
				if nd.Arg0 != NoVal && vis[nd.Arg0] != 0 && (ones[nd.Arg0]&zeros[nd.Arg0]) == 0 {
					if ones[nd.Arg0] != 0 {
						setConst(nd, 0)
					} else if zeros[nd.Arg0] == 0xFFFFFFFF {
						setConst(nd, 1)
					}
				}
			case OpI32Eq, OpI32Ne:
				if nd.Arg0 != NoVal && nd.Arg1 != NoVal && vis[nd.Arg0] != 0 && vis[nd.Arg1] != 0 &&
					(ones[nd.Arg0]&zeros[nd.Arg0]) == 0 && (ones[nd.Arg1]&zeros[nd.Arg1]) == 0 {
					o0, z0 := ones[nd.Arg0], zeros[nd.Arg0]
					o1, z1 := ones[nd.Arg1], zeros[nd.Arg1]
					if (o0&z1)|(z0&o1) != 0 {
						if nd.Op == OpI32Eq {
							setConst(nd, 0)
						} else {
							setConst(nd, 1)
						}
					} else if o0 == o1 && z0 == z1 && (o0|z0) == 0xFFFFFFFF {
						if nd.Op == OpI32Eq {
							setConst(nd, 1)
						} else {
							setConst(nd, 0)
						}
					}
				}
			case OpSelect:
				if nd.Arg2 != NoVal && vis[nd.Arg2] != 0 && (ones[nd.Arg2]&zeros[nd.Arg2]) == 0 {
					if ones[nd.Arg2] != 0 {
						nd.Op = OpCopy
						nd.Arg1 = NoVal
						nd.Arg2 = NoVal
						folded = true
					} else if zeros[nd.Arg2] == 0xFFFFFFFF {
						nd.Op = OpCopy
						nd.Arg0 = nd.Arg1
						nd.Arg1 = NoVal
						nd.Arg2 = NoVal
						folded = true
					}
				}
			case OpI32And:
				if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
					var other uint16 = NoVal
					var c uint32
					if f.Nodes[nd.Arg1].Op == OpConstI32 && vis[nd.Arg0] != 0 {
						other, c = nd.Arg0, uint32(f.Nodes[nd.Arg1].Imm64)
					} else if f.Nodes[nd.Arg0].Op == OpConstI32 && vis[nd.Arg1] != 0 {
						other, c = nd.Arg1, uint32(f.Nodes[nd.Arg0].Imm64)
					}
					if other != NoVal && (ones[other]&zeros[other]) == 0 && ((^c)&^zeros[other]) == 0 {
						nd.Op = OpCopy
						nd.Arg0 = other
						nd.Arg1 = NoVal
						folded = true
					} else if other != NoVal {
						// Fold ((a + c2) & c) -> a (or a & c) when (zeros[a] & c2) == c2
						// (so adding c2 cannot carry) and (c2 & c) == 0 (all bits of c2 masked off).
						on := &f.Nodes[other]
						if !on.Dead && on.Op == OpI32Add && on.Arg0 != NoVal && on.Arg1 != NoVal {
							var baseID uint16 = NoVal
							var c2 uint32
							if f.Nodes[on.Arg1].Op == OpConstI32 && vis[on.Arg0] != 0 {
								baseID, c2 = on.Arg0, uint32(f.Nodes[on.Arg1].Imm64)
							} else if f.Nodes[on.Arg0].Op == OpConstI32 && vis[on.Arg1] != 0 {
								baseID, c2 = on.Arg1, uint32(f.Nodes[on.Arg0].Imm64)
							}
							if baseID != NoVal && (ones[baseID]&zeros[baseID]) == 0 && (zeros[baseID]&c2) == c2 && (c2&c) == 0 {
								if ((^c) & ^zeros[baseID]) == 0 {
									nd.Op = OpCopy
									nd.Arg0 = baseID
									nd.Arg1 = NoVal
									folded = true
								} else if nd.Arg0 == other {
									nd.Arg0 = baseID
									folded = true
								} else {
									nd.Arg1 = baseID
									folded = true
								}
							}
						}
					}
				}
			case OpI32Or:
				if nd.Arg0 != NoVal && nd.Arg1 != NoVal {
					var other uint16 = NoVal
					var c uint32
					if f.Nodes[nd.Arg1].Op == OpConstI32 && vis[nd.Arg0] != 0 {
						other, c = nd.Arg0, uint32(f.Nodes[nd.Arg1].Imm64)
					} else if f.Nodes[nd.Arg0].Op == OpConstI32 && vis[nd.Arg1] != 0 {
						other, c = nd.Arg1, uint32(f.Nodes[nd.Arg0].Imm64)
					}
					if other != NoVal && (ones[other]&zeros[other]) == 0 && (c&^ones[other]) == 0 {
						nd.Op = OpCopy
						nd.Arg0 = other
						nd.Arg1 = NoVal
						folded = true
					}
				}
			case OpI32Extend8S:
				if nd.Arg0 != NoVal && vis[nd.Arg0] != 0 && (ones[nd.Arg0]&zeros[nd.Arg0]) == 0 && (zeros[nd.Arg0]&0xFFFFFF80) == 0xFFFFFF80 {
					nd.Op = OpCopy
					nd.Arg1 = NoVal
					folded = true
				}
			case OpI32Extend16S:
				if nd.Arg0 != NoVal && vis[nd.Arg0] != 0 && (ones[nd.Arg0]&zeros[nd.Arg0]) == 0 && (zeros[nd.Arg0]&0xFFFF8000) == 0xFFFF8000 {
					nd.Op = OpCopy
					nd.Arg1 = NoVal
					folded = true
				}
			case OpI32DivS, OpI32RemS:
				if nd.Arg0 != NoVal && nd.Arg1 != NoVal && vis[nd.Arg0] != 0 && vis[nd.Arg1] != 0 &&
					(ones[nd.Arg0]&zeros[nd.Arg0]) == 0 && (ones[nd.Arg1]&zeros[nd.Arg1]) == 0 &&
					(zeros[nd.Arg0]&0x80000000) != 0 && (zeros[nd.Arg1]&0x80000000) != 0 {
					if nd.Op == OpI32DivS {
						nd.Op = OpI32DivU
					} else {
						nd.Op = OpI32RemU
					}
					folded = true
				}
			case OpI64ExtendI32S:
				// When the i32 operand's sign bit (bit 31) is known 0,
				// signed extension == zero extension (often 0 instructions!).
				if nd.Arg0 != NoVal && vis[nd.Arg0] != 0 && (ones[nd.Arg0]&zeros[nd.Arg0]) == 0 && (zeros[nd.Arg0]&0x80000000) != 0 {
					nd.Op = OpI64ExtendI32U
					folded = true
				}
			case OpI32ShrS:
				// When bit 31 is known 0, arithmetic right shift == logical right shift.
				if nd.Arg0 != NoVal && vis[nd.Arg0] != 0 && (ones[nd.Arg0]&zeros[nd.Arg0]) == 0 && (zeros[nd.Arg0]&0x80000000) != 0 {
					nd.Op = OpI32ShrU
					folded = true
				}
			case OpI32LtS, OpI32LeS, OpI32GtS, OpI32GeS:
				// When both operands have bit 31 known 0, signed compare == unsigned compare.
				if nd.Arg0 != NoVal && nd.Arg1 != NoVal && vis[nd.Arg0] != 0 && vis[nd.Arg1] != 0 &&
					(ones[nd.Arg0]&zeros[nd.Arg0]) == 0 && (ones[nd.Arg1]&zeros[nd.Arg1]) == 0 &&
					(zeros[nd.Arg0]&0x80000000) != 0 && (zeros[nd.Arg1]&0x80000000) != 0 {
					switch nd.Op {
					case OpI32LtS:
						nd.Op = OpI32LtU
					case OpI32LeS:
						nd.Op = OpI32LeU
					case OpI32GtS:
						nd.Op = OpI32GtU
					case OpI32GeS:
						nd.Op = OpI32GeU
					}
					folded = true
				}
			}
		}
		if b.Term == TermBranch && b.TermCond != NoVal && int(b.TermCond) < nNodes &&
			f.Nodes[b.TermCond].Op != OpConstI32 && vis[b.TermCond] != 0 && (ones[b.TermCond]&zeros[b.TermCond]) == 0 &&
			len(f.Nodes) < MaxNodes {
			if ones[b.TermCond] != 0 || zeros[b.TermCond] == 0xFFFFFFFF {
				var cv uint64
				if ones[b.TermCond] != 0 {
					cv = 1
				}
				cid := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,

					f.Nodes, Node{
						Op: OpConstI32, Typ: MtI32, Imm64: cv,
						Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
						Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
					})
				b.Nodes = SlabAppendOne(f.Slab,

					b.Nodes, cid)
				b.TermCond = cid
				folded = true
			}
		}
	}
	return folded
}

// reassociateLoopAdds folds chained constant additions `(x + c1) + c2` -> `x + (c1 + c2)`.

func (zr *zRareFunc) peepholePrefixXor(allowPMULL bool) {
	f := zr.Func
	if !allowPMULL {
		return
	}
	nNodes := len(f.Nodes)
	if nNodes < 10 {
		return
	}
	const (
		wantMask64 = (uint64(1) << 1) | (uint64(1) << 2) | (uint64(1) << 4) | (uint64(1) << 8) | (uint64(1) << 16) | (uint64(1) << 32)
		wantMask32 = (uint64(1) << 1) | (uint64(1) << 2) | (uint64(1) << 4) | (uint64(1) << 8) | (uint64(1) << 16)
	)
	unwrapCopy := func(v uint16) uint16 {
		for hops := 0; hops < 4 && v != NoVal && int(v) < nNodes && f.Nodes[v].Op == OpCopy && f.Nodes[v].Arg0 != NoVal; hops++ {
			v = f.Nodes[v].Arg0
		}
		return v
	}
	matchXorShl := func(v uint16, is64 bool) (prev uint16, sh uint64, ok bool) {
		v = unwrapCopy(v)
		if v == NoVal || int(v) >= nNodes {
			return 0, 0, false
		}
		nd := &f.Nodes[v]
		xorOp, shlOp, constOp := OpI32Xor, OpI32Shl, OpConstI32
		shMask := uint64(31)
		if is64 {
			xorOp, shlOp, constOp = OpI64Xor, OpI64Shl, OpConstI64
			shMask = 63
		}
		if nd.Dead || nd.Op != xorOp || nd.Arg0 == NoVal || nd.Arg1 == NoVal {
			return 0, 0, false
		}
		tryPair := func(base, shifted uint16) (uint64, bool) {
			base = unwrapCopy(base)
			shifted = unwrapCopy(shifted)
			if int(shifted) >= nNodes {
				return 0, false
			}
			sn := &f.Nodes[shifted]
			if sn.Dead || sn.Op != shlOp || unwrapCopy(sn.Arg0) != base || sn.Arg1 == NoVal || int(sn.Arg1) >= nNodes {
				return 0, false
			}
			cn := &f.Nodes[sn.Arg1]
			if cn.Op != constOp {
				return 0, false
			}
			s := cn.Imm64 & shMask
			if s == 1 || s == 2 || s == 4 || s == 8 || s == 16 || (is64 && s == 32) {
				return s, true
			}
			return 0, false
		}
		if s, yes := tryPair(nd.Arg0, nd.Arg1); yes {
			return unwrapCopy(nd.Arg0), s, true
		}
		if s, yes := tryPair(nd.Arg1, nd.Arg0); yes {
			return unwrapCopy(nd.Arg1), s, true
		}
		return 0, 0, false
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpI64Xor && nd.Op != OpI32Xor) {
				continue
			}
			is64 := nd.Op == OpI64Xor
			steps := 5
			wantMask := wantMask32
			if is64 {
				steps = 6
				wantMask = wantMask64
			}
			var seen uint64
			cur := nid
			ok := true
			for step := 0; step < steps; step++ {
				prev, sh, matched := matchXorShl(cur, is64)
				if !matched || (seen&(uint64(1)<<sh)) != 0 {
					ok = false
					break
				}
				seen |= uint64(1) << sh
				cur = prev
			}
			if ok && seen == wantMask && !f.Nodes[cur].Op.IsConst() {
				nd.Op = OpPrefixXor
				nd.Arg0 = cur
				nd.Arg1 = NoVal
			}
		}
	}
}

func (f *Func) peepholeDeMorgan() {
	nNodes := len(f.Nodes)
	if nNodes < 4 || nNodes >= MaxNodes-8 {
		return
	}
	// Fast pre-check: skip allocation/scan unless the function contains a bitwise NOT (`xor ..., -1`).
	isAllOnesConst := func(v uint16, is64 bool) bool {
		if v == NoVal || int(v) >= nNodes {
			return false
		}
		cn := &f.Nodes[v]
		if is64 {
			return cn.Op == OpConstI64 && cn.Imm64 == ^uint64(0)
		}
		return cn.Op == OpConstI32 && uint32(cn.Imm64) == 0xFFFFFFFF
	}
	hasNot := false
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if nd.Dead {
			continue
		}
		if nd.Op == OpI64Xor && (isAllOnesConst(nd.Arg1, true) || isAllOnesConst(nd.Arg0, true)) {
			hasNot = true
			break
		}
		if nd.Op == OpI32Xor && (isAllOnesConst(nd.Arg1, false) || isAllOnesConst(nd.Arg0, false)) {
			hasNot = true
			break
		}
	}
	if !hasNot {
		return
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	useCount := SlabMake[uint16](f.TmpSlab, nNodes)
	inc := func(v uint16) {
		if v != NoVal && int(v) < nNodes {
			useCount[v]++
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		inc(b.TermCond)
		for _, pnid := range b.Phis {
			if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
				continue
			}
			p := &f.Phis[f.Nodes[pnid].Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				inc(f.PhiInputs[p.InStart+uint32(k)].Val)
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			args, n, extra := f.NodeArgs(nd)
			if extra != nil {
				for _, v := range extra {
					inc(v)
				}
			} else {
				for i := 0; i < n; i++ {
					inc(args[i])
				}
			}
		}
	}

	matchNotAny := func(v uint16, is64 bool, singleUseOnly bool) (src, negOne uint16, ok bool) {
		if v == NoVal || int(v) >= nNodes {
			return 0, 0, false
		}
		if singleUseOnly && useCount[v] != 1 {
			return 0, 0, false
		}
		xn := &f.Nodes[v]
		if xn.Dead {
			return 0, 0, false
		}
		wantXor := OpI32Xor
		if is64 {
			wantXor = OpI64Xor
		}
		if xn.Op == wantXor {
			if isAllOnesConst(xn.Arg1, is64) && !f.Nodes[xn.Arg0].Op.IsConst() {
				return xn.Arg0, xn.Arg1, true
			}
			if isAllOnesConst(xn.Arg0, is64) && !f.Nodes[xn.Arg1].Op.IsConst() {
				return xn.Arg1, xn.Arg0, true
			}
		}
		return 0, 0, false
	}

	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for i := 0; i < len(b.Nodes); i++ {
			nid := b.Nodes[i]
			nd := &f.Nodes[nid]
			if nd.Dead || len(f.Nodes) >= MaxNodes-2 {
				continue
			}
			if nd.Op == OpI64Xor || nd.Op == OpI32Xor {
				is64 := nd.Op == OpI64Xor
				// Double-NOT cancellation: ~(~x) -> OpCopy(x).
				if isAllOnesConst(nd.Arg1, is64) {
					if inner, _, ok := matchNotAny(nd.Arg0, is64, false); ok {
						nd.Op = OpCopy
						nd.Arg0 = inner
						nd.Arg1 = NoVal
						continue
					}
				} else if isAllOnesConst(nd.Arg0, is64) {
					if inner, _, ok := matchNotAny(nd.Arg1, is64, false); ok {
						nd.Op = OpCopy
						nd.Arg0 = inner
						nd.Arg1 = NoVal
						continue
					}
				}
				// XOR of two NOTs: (~a) ^ (~b) -> a ^ b.
				if a, _, ok0 := matchNotAny(nd.Arg0, is64, false); ok0 {
					if bVal, _, ok1 := matchNotAny(nd.Arg1, is64, false); ok1 {
						nd.Arg0 = a
						nd.Arg1 = bVal
						continue
					}
				}
				continue
			}
			var is64 bool
			var innerOp, xorOp Op
			var typ MachineType
			switch nd.Op {
			case OpI64And:
				is64, innerOp, xorOp, typ = true, OpI64Or, OpI64Xor, MtI64
			case OpI64Or:
				is64, innerOp, xorOp, typ = true, OpI64And, OpI64Xor, MtI64
			case OpI32And:
				is64, innerOp, xorOp, typ = false, OpI32Or, OpI32Xor, MtI32
			case OpI32Or:
				is64, innerOp, xorOp, typ = false, OpI32And, OpI32Xor, MtI32
			default:
				continue
			}
			a, neg1, ok0 := matchNotAny(nd.Arg0, is64, true)
			if !ok0 {
				continue
			}
			bVal, _, ok1 := matchNotAny(nd.Arg1, is64, true)
			if !ok1 {
				continue
			}
			// Insert innerOp(a, bVal) right before nid, and rewrite nid -> xorOp(innerID, -1).
			innerID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab,

				f.Nodes, Node{
					Op:       innerOp,
					Typ:      typ,
					Arg0:     a,
					Arg1:     bVal,
					Block:    bid,
					PhysReg:  RegNone,
					HomeSlot: NoSlot,
				})
			b.Nodes = SlabAppendOne(f.Slab,

				b.Nodes, 0)
			copy(b.Nodes[i+1:], b.Nodes[i:])
			b.Nodes[i] = innerID
			i++ // skip past newly inserted node
			nd = &f.Nodes[nid]
			nd.Op = xorOp
			nd.Arg0 = innerID
			nd.Arg1 = neg1
		}
	}
}

// fuseOverflowChecks recognizes signed add/sub overflow checks emitted by
// checked-arithmetic compilers (Swift, Rust, Zig, Pascal, Odin, MoonBit) and
// lowers them to hardware flag-setting ADDS/SUBS + B.VS (arm64) or ADD/SUB + JO (amd64)
// via Block.TermOvf and Node.SetNeedOF().
//
// Recognized bit-exact patterns (32-bit and 64-bit):
//  1. Add overflow: sum = a + b;
//     (b <s 0) ^ (sum <s a)  [or !=]
//     sum <s a               [when b is constant > 0]
//     sum >=s a              [when b is constant < 0]
//     ((sum ^ a) & (sum ^ b)) <s 0
//  2. Sub overflow: diff = a - b;
//     (b <s 0) ^ (a <s diff) [or !=]
//     a <s diff              [when b is constant > 0]
//     a >=s diff             [when b is constant < 0]
//
//go:noinline
func (f *Func) fuseOverflowChecks() bool {
	nNodes := len(f.Nodes)
	if nNodes < 3 {
		return false
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)
	var useCount []uint16
	ensureUses := func() {
		if useCount != nil {
			return
		}
		useCount = SlabMake[uint16](f.TmpSlab, nNodes)
		inc := func(v uint16) {
			if v != NoVal && int(v) < nNodes {
				useCount[v]++
			}
		}
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			inc(b.TermCond)
			for _, pnid := range b.Phis {
				if f.Nodes[pnid].Dead || f.Nodes[pnid].Op != OpPhi {
					continue
				}
				p := &f.Phis[f.Nodes[pnid].Arg0]
				for k := uint16(0); k < p.InCount; k++ {
					inc(f.PhiInputs[p.InStart+uint32(k)].Val)
				}
			}
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead || nd.Op.IsConst() {
					continue
				}
				f.VisitNodeArgs(nd, func(vp *uint16) { inc(*vp) })
			}
		}
	}

	isZeroConst := func(v uint16, is64 bool) bool {
		if v == NoVal || int(v) >= nNodes {
			return false
		}
		cn := &f.Nodes[v]
		if is64 {
			return cn.Op == OpConstI64 && cn.Imm64 == 0
		}
		return cn.Op == OpConstI32 && uint32(cn.Imm64) == 0
	}
	constSigned := func(v uint16, is64 bool) (int64, bool) {
		if v == NoVal || int(v) >= nNodes {
			return 0, false
		}
		cn := &f.Nodes[v]
		if is64 && cn.Op == OpConstI64 {
			return int64(cn.Imm64), true
		}
		if !is64 && cn.Op == OpConstI32 {
			return int64(int32(cn.Imm64)), true
		}
		return 0, false
	}
	// matchLtS matches `lhs <s rhs` (normalizing `rhs >s lhs`).
	matchLtS := func(id uint16) (lhs, rhs uint16, is64, ok bool) {
		if id == NoVal || int(id) >= nNodes {
			return NoVal, NoVal, false, false
		}
		cn := &f.Nodes[id]
		if cn.Dead || cn.Arg0 == NoVal || cn.Arg1 == NoVal {
			return NoVal, NoVal, false, false
		}
		switch cn.Op {
		case OpI32LtS:
			return cn.Arg0, cn.Arg1, false, true
		case OpI32GtS:
			return cn.Arg1, cn.Arg0, false, true
		case OpI64LtS:
			return cn.Arg0, cn.Arg1, true, true
		case OpI64GtS:
			return cn.Arg1, cn.Arg0, true, true
		}
		return NoVal, NoVal, false, false
	}
	matchGeS := func(id uint16) (lhs, rhs uint16, is64, ok bool) {
		if id == NoVal || int(id) >= nNodes {
			return NoVal, NoVal, false, false
		}
		cn := &f.Nodes[id]
		if cn.Dead || cn.Arg0 == NoVal || cn.Arg1 == NoVal {
			return NoVal, NoVal, false, false
		}
		switch cn.Op {
		case OpI32GeS:
			return cn.Arg0, cn.Arg1, false, true
		case OpI32LeS:
			return cn.Arg1, cn.Arg0, false, true
		case OpI64GeS:
			return cn.Arg0, cn.Arg1, true, true
		case OpI64LeS:
			return cn.Arg1, cn.Arg0, true, true
		}
		return NoVal, NoVal, false, false
	}

	changed := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.Term != TermBranch || b.TermCond == NoVal || b.TermOvf || len(b.Nodes) < 2 {
			continue
		}
		cndID := b.TermCond
		cnd := &f.Nodes[cndID]
		if cnd.Dead || cnd.Block != bid {
			continue
		}

		var aluID uint16 = NoVal
		invert := false
		var killNodes [4]uint16
		nKill := 0

		// Case 1: Signed add/sub overflow via XOR / NE / EQ of two signed comparisons:
		//   (b <s 0)  ^ (sum <s a)   |  (0 <s b)  ^ (a <s sum)   [add]
		//   (b <s 0)  ^ (a <s diff)  |  (0 <s b)  ^ (diff <s a)  [sub]
		//   (b >=s 0) ^ (sum >=s a)  |  (0 >=s b) ^ (a >=s sum)  [add]
		//   (b >=s 0) ^ (a >=s diff) |  (0 >=s b) ^ (diff >=s a) [sub]
		if (cnd.Op == OpI32Xor || cnd.Op == OpI32Ne || cnd.Op == OpI32Eq) && cnd.Arg0 != NoVal && cnd.Arg1 != NoVal {
			c0, c1 := cnd.Arg0, cnd.Arg1
			l0, r0, w0, ok0 := matchLtS(c0)
			l1, r1, w1, ok1 := matchLtS(c1)
			if !(ok0 && ok1 && w0 == w1) {
				l0, r0, w0, ok0 = matchGeS(c0)
				l1, r1, w1, ok1 = matchGeS(c1)
			}
			if ok0 && ok1 && w0 == w1 {
				// Identify which comparison tests `v <s 0` / `0 <s v` (or `>=s`).
				tryPair := func(zeroCmpL, zeroCmpR, otherL, otherR uint16, is64 bool) uint16 {
					addOp, subOp := OpI32Add, OpI32Sub
					if is64 {
						addOp, subOp = OpI64Add, OpI64Sub
					}
					if isZeroConst(zeroCmpR, is64) {
						v := zeroCmpL
						// Add: otherL == sum = add(a, v), otherR == a
						if otherL != NoVal && int(otherL) < nNodes {
							sn := &f.Nodes[otherL]
							if !sn.Dead && sn.Block == bid && sn.Op == addOp &&
								((sn.Arg0 == otherR && sn.Arg1 == v) || (sn.Arg1 == otherR && sn.Arg0 == v)) {
								return otherL
							}
						}
						// Sub: otherR == diff = sub(a, v), otherL == a
						if otherR != NoVal && int(otherR) < nNodes {
							dn := &f.Nodes[otherR]
							if !dn.Dead && dn.Block == bid && dn.Op == subOp && dn.Arg0 == otherL && dn.Arg1 == v {
								return otherR
							}
						}
					}
					if isZeroConst(zeroCmpL, is64) {
						v := zeroCmpR
						// Add: otherR == sum = add(a, v), otherL == a
						if otherR != NoVal && int(otherR) < nNodes {
							sn := &f.Nodes[otherR]
							if !sn.Dead && sn.Block == bid && sn.Op == addOp &&
								((sn.Arg0 == otherL && sn.Arg1 == v) || (sn.Arg1 == otherL && sn.Arg0 == v)) {
								return otherR
							}
						}
						// Sub: otherL == diff = sub(a, v), otherR == a
						if otherL != NoVal && int(otherL) < nNodes {
							dn := &f.Nodes[otherL]
							if !dn.Dead && dn.Block == bid && dn.Op == subOp && dn.Arg0 == otherR && dn.Arg1 == v {
								return otherL
							}
						}
					}
					return NoVal
				}
				if id := tryPair(l0, r0, l1, r1, w0); id != NoVal {
					aluID = id
					invert = cnd.Op == OpI32Eq
					killNodes = [4]uint16{cndID, c0, c1}
					nKill = 3
				} else if id := tryPair(l1, r1, l0, r0, w0); id != NoVal {
					aluID = id
					invert = cnd.Op == OpI32Eq
					killNodes = [4]uint16{cndID, c0, c1}
					nKill = 3
				}
			}
		}

		// Case 2: Constant-operand signed add/sub overflow:
		//   sum = add(a, +c) [c > 0] -> ovf iff sum <s a
		//   sum = add(a, -c) [c < 0] -> ovf iff sum >=s a
		//   diff = sub(a, +c) [c > 0] -> ovf iff a <s diff
		//   diff = sub(a, -c) [c < 0] -> ovf iff a >=s diff
		if aluID == NoVal {
			if l, r, is64, ok := matchLtS(cndID); ok {
				addOp, subOp := OpI32Add, OpI32Sub
				if is64 {
					addOp, subOp = OpI64Add, OpI64Sub
				}
				if l != NoVal && int(l) < nNodes {
					sn := &f.Nodes[l]
					if !sn.Dead && sn.Block == bid && sn.Op == addOp {
						if sn.Arg0 == r {
							if cv, okC := constSigned(sn.Arg1, is64); okC && cv > 0 {
								aluID = l
								killNodes = [4]uint16{cndID}
								nKill = 1
							}
						} else if sn.Arg1 == r {
							if cv, okC := constSigned(sn.Arg0, is64); okC && cv > 0 {
								aluID = l
								killNodes = [4]uint16{cndID}
								nKill = 1
							}
						}
					}
				}
				if aluID == NoVal && r != NoVal && int(r) < nNodes {
					dn := &f.Nodes[r]
					if !dn.Dead && dn.Block == bid && dn.Op == subOp && dn.Arg0 == l {
						if cv, okC := constSigned(dn.Arg1, is64); okC && cv > 0 {
							aluID = r
							killNodes = [4]uint16{cndID}
							nKill = 1
						}
					}
				}
			} else if l, r, is64, ok := matchGeS(cndID); ok {
				addOp, subOp := OpI32Add, OpI32Sub
				if is64 {
					addOp, subOp = OpI64Add, OpI64Sub
				}
				if l != NoVal && int(l) < nNodes {
					sn := &f.Nodes[l]
					if !sn.Dead && sn.Block == bid && sn.Op == addOp {
						if sn.Arg0 == r {
							if cv, okC := constSigned(sn.Arg1, is64); okC && cv < 0 {
								aluID = l
								killNodes = [4]uint16{cndID}
								nKill = 1
							}
						} else if sn.Arg1 == r {
							if cv, okC := constSigned(sn.Arg0, is64); okC && cv < 0 {
								aluID = l
								killNodes = [4]uint16{cndID}
								nKill = 1
							}
						}
					}
				}
				if aluID == NoVal && r != NoVal && int(r) < nNodes {
					dn := &f.Nodes[r]
					if !dn.Dead && dn.Block == bid && dn.Op == subOp && dn.Arg0 == l {
						if cv, okC := constSigned(dn.Arg1, is64); okC && cv < 0 {
							aluID = r
							killNodes = [4]uint16{cndID}
							nKill = 1
						}
					}
				}
			}
		}

		if aluID == NoVal {
			continue
		}
		ensureUses()
		// Verify all killNodes have single use (only used by this overflow check).
		isKill := func(id uint16) bool {
			for i := 0; i < nKill; i++ {
				if killNodes[i] == id {
					return true
				}
			}
			return false
		}
		okKill := true
		for i := 0; i < nKill; i++ {
			if useCount[killNodes[i]] != 1 {
				okKill = false
				break
			}
		}
		if !okKill {
			continue
		}
		// Verify aluID is in b.Nodes and every node after aluID in b.Nodes emits zero
		// instructions (dead, nop, remat const, or a killNode we are removing), so
		// hardware flags set by ADDS/SUBS / ADD/SUB survive directly to TermBranch.
		aluPos := -1
		for idx, nid := range b.Nodes {
			if nid == aluID {
				aluPos = idx
				break
			}
		}
		if aluPos < 0 {
			continue
		}
		flagsSafe := true
		for j := aluPos + 1; j < len(b.Nodes); j++ {
			mid := b.Nodes[j]
			if isKill(mid) {
				continue
			}
			mn := &f.Nodes[mid]
			if mn.Dead || mn.Op == OpNop || (mn.Op.IsConst() && mn.Remat) {
				continue
			}
			flagsSafe = false
			break
		}
		if !flagsSafe {
			continue
		}
		for i := 0; i < nKill; i++ {
			f.Nodes[killNodes[i]].Dead = true
		}
		f.Nodes[aluID].SetNeedOF()
		if invert {
			b.Succ0, b.Succ1 = b.Succ1, b.Succ0
		}
		b.TermCond = aluID
		b.TermOvf = true
		changed = true
	}
	return changed
}

// tryIfConvertSemiDiamond converts semi-diamonds (head -> jumpArm -> M,
// head -> branchArm -> (Exit | M)) where one arm is a tiny pure update and the
// other arm is pure + a single exit/continuation branch.
