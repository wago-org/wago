// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"math/bits"
)

func (f *Func) irKnownLZ32(v uint16) int {
	return f.irKnownLZ32Depth(v, 0)
}

func (f *Func) irKnownLZ32Depth(v uint16, depth int) int {
	if depth > 4 || v == NoVal || int(v) >= len(f.Nodes) {
		return 0
	}
	nd := &f.Nodes[v]
	switch nd.Op {
	case OpCopy:
		return f.irKnownLZ32Depth(nd.Arg0, depth+1)
	case OpConstI32:
		return bits.LeadingZeros32(uint32(nd.Imm64))
	case OpI32And:
		if int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI32 {
			return bits.LeadingZeros32(uint32(f.Nodes[nd.Arg1].Imm64))
		}
		if int(nd.Arg0) < len(f.Nodes) && f.Nodes[nd.Arg0].Op == OpConstI32 {
			return bits.LeadingZeros32(uint32(f.Nodes[nd.Arg0].Imm64))
		}
		lz0 := f.irKnownLZ32Depth(nd.Arg0, depth+1)
		lz1 := f.irKnownLZ32Depth(nd.Arg1, depth+1)
		if lz1 > lz0 {
			return lz1
		}
		return lz0
	case OpI32ShrU:
		lz0 := f.irKnownLZ32Depth(nd.Arg0, depth+1)
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI32 {
			lz := lz0 + int(f.Nodes[nd.Arg1].Imm64&31)
			if lz > 32 {
				return 32
			}
			return lz
		}
		return lz0
	case OpI32ShrS:
		if lz0 := f.irKnownLZ32Depth(nd.Arg0, depth+1); lz0 >= 1 {
			if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI32 {
				lz := lz0 + int(f.Nodes[nd.Arg1].Imm64&31)
				if lz > 32 {
					return 32
				}
				return lz
			}
			return lz0
		}
	case OpI32Shl:
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI32 {
			sh := int(f.Nodes[nd.Arg1].Imm64 & 31)
			if sh == 0 {
				return f.irKnownLZ32Depth(nd.Arg0, depth+1)
			}
			if lz := f.irKnownLZ32Depth(nd.Arg0, depth+1); lz > sh {
				return lz - sh
			}
		}
	case OpI32Add:
		if depth < 3 && nd.Arg0 != NoVal && nd.Arg1 != NoVal && int(nd.Arg0) < len(f.Nodes) && int(nd.Arg1) < len(f.Nodes) {
			var x uint16
			var c uint32
			ok := false
			if f.Nodes[nd.Arg1].Op == OpConstI32 {
				x, c, ok = nd.Arg0, uint32(f.Nodes[nd.Arg1].Imm64), true
			} else if f.Nodes[nd.Arg0].Op == OpConstI32 {
				x, c, ok = nd.Arg1, uint32(f.Nodes[nd.Arg0].Imm64), true
			}
			if ok {
				if lz := f.irKnownLZ32Depth(x, depth+1); lz >= 2 {
					maxX := uint64(0xFFFF_FFFF) >> uint(lz)
					if sum := maxX + uint64(c); sum <= 0xFFFF_FFFF {
						return bits.LeadingZeros32(uint32(sum))
					}
				}
			}
		}
	case OpPhi:
		return f.irKnownLZ32CountedPhi(v)
	case OpI32Umulh:
		if nd.Sub > 0 && nd.Sub < 32 {
			return int(nd.Sub)
		}
	case OpI32DivU:
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI32 {
			if d := uint32(f.Nodes[nd.Arg1].Imm64); d >= 2 {
				return bits.LeadingZeros32(0xFFFF_FFFF / d)
			}
		}
	case OpI32DivS:
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI32 {
			if d := int32(f.Nodes[nd.Arg1].Imm64); d >= 1 {
				if lz0 := f.irKnownLZ32Depth(nd.Arg0, depth+1); lz0 >= 1 {
					maxX := uint32(0xFFFF_FFFF) >> uint(lz0)
					return bits.LeadingZeros32(maxX / uint32(d))
				}
			}
		}
	case OpI32RemU:
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI32 {
			if d := uint32(f.Nodes[nd.Arg1].Imm64); d >= 1 {
				return bits.LeadingZeros32(d - 1)
			}
		}
	case OpI32RemS:
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI32 {
			if d := int32(f.Nodes[nd.Arg1].Imm64); d >= 1 {
				if f.irKnownLZ32Depth(nd.Arg0, depth+1) >= 1 {
					return bits.LeadingZeros32(uint32(d - 1))
				}
			}
		}
	case OpI32Clz, OpI32Ctz, OpI32Popcnt:
		return 26 // range [0, 32]
	case OpI32WrapI64:
		if nd.Arg0 != NoVal && int(nd.Arg0) < len(f.Nodes) {
			sn := &f.Nodes[nd.Arg0]
			if sn.Op == OpI64ShrU && sn.Arg1 != NoVal && int(sn.Arg1) < len(f.Nodes) && f.Nodes[sn.Arg1].Op == OpConstI64 {
				if sh := int(f.Nodes[sn.Arg1].Imm64 & 63); sh >= 33 {
					return sh - 32
				}
			}
		}
	case OpLoad:
		switch nd.Sub &^ MemFlagMask {
		case MemI8U:
			return 24
		case MemI16U:
			return 16
		}
	default:
		if nd.Op.IsCompare() {
			return 31
		}
	}
	return 0
}

// irKnownLZ32CountedPhi derives a conservative leading-zero lower bound for a
// counted loop induction variable Phi in a 2-predecessor loop header.
func (f *Func) irKnownLZ32CountedPhi(phiID uint16) int {
	nd := &f.Nodes[phiID]
	if nd.Op != OpPhi || nd.Typ != MtI32 || int(nd.Arg0) >= len(f.Phis) {
		return 0
	}
	pd := &f.Phis[nd.Arg0]
	if pd.InCount != 2 || int(pd.Block) >= len(f.Blocks) {
		return 0
	}
	hdrID := pd.Block
	hdr := &f.Blocks[hdrID]
	if !hdr.IsLoopHdr {
		return 0
	}
	in0 := f.PhiInputs[pd.InStart]
	in1 := f.PhiInputs[pd.InStart+1]
	// Identify (extV, backPred, backV) where backV = phiID + positive step.
	var extV, backV, backPred uint16
	var step uint32
	matchStep := func(v uint16) (uint32, bool) {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return 0, false
		}
		sn := &f.Nodes[v]
		if sn.Op != OpI32Add || sn.Arg0 == NoVal || sn.Arg1 == NoVal {
			return 0, false
		}
		if sn.Arg0 == phiID && f.Nodes[sn.Arg1].Op == OpConstI32 {
			st := int32(f.Nodes[sn.Arg1].Imm64)
			if st > 0 && st <= 0x10000 {
				return uint32(st), true
			}
		} else if sn.Arg1 == phiID && f.Nodes[sn.Arg0].Op == OpConstI32 {
			st := int32(f.Nodes[sn.Arg0].Imm64)
			if st > 0 && st <= 0x10000 {
				return uint32(st), true
			}
		}
		return 0, false
	}
	if st, ok := matchStep(in1.Val); ok {
		extV, backPred, backV, step = in0.Val, in1.Pred, in1.Val, st
	} else if st, ok := matchStep(in0.Val); ok {
		extV, backPred, backV, step = in1.Val, in0.Pred, in0.Val, st
	} else {
		return 0
	}
	if extV == NoVal || int(extV) >= len(f.Nodes) || f.Nodes[extV].Op != OpConstI32 {
		return 0
	}
	initC := uint32(f.Nodes[extV].Imm64)
	if initC >= 0x8000_0000 {
		return 0
	}
	if int(backPred) >= len(f.Blocks) {
		return 0
	}
	// Check bottom-tested latch branch (backPred -> hdrID).
	backBlk := &f.Blocks[backPred]
	if backBlk.Term == TermBranch && backBlk.TermCond != NoVal && int(backBlk.TermCond) < len(f.Nodes) &&
		(backBlk.Succ0 == hdrID || backBlk.Succ1 == hdrID) {
		stayTrue := backBlk.Succ0 == hdrID
		cnd := &f.Nodes[backBlk.TermCond]
		op := cnd.Op
		var lhs, rhs uint16
		if cnd.Arg0 == backV || cnd.Arg0 == phiID {
			lhs, rhs = cnd.Arg0, cnd.Arg1
		} else if cnd.Arg1 == backV || cnd.Arg1 == phiID {
			lhs, rhs = cnd.Arg1, cnd.Arg0
			switch op {
			case OpI32LtS:
				op = OpI32GtS
			case OpI32LeS:
				op = OpI32GeS
			case OpI32GtS:
				op = OpI32LtS
			case OpI32GeS:
				op = OpI32LeS
			case OpI32LtU:
				op = OpI32GtU
			case OpI32LeU:
				op = OpI32GeU
			case OpI32GtU:
				op = OpI32LtU
			case OpI32GeU:
				op = OpI32LeU
			}
		}
		if lhs == backV && rhs != NoVal && int(rhs) < len(f.Nodes) {
			if !stayTrue {
				switch op {
				case OpI32LtS:
					op = OpI32GeS
				case OpI32LeS:
					op = OpI32GtS
				case OpI32GtS:
					op = OpI32LeS
				case OpI32GeS:
					op = OpI32LtS
				case OpI32LtU:
					op = OpI32GeU
				case OpI32LeU:
					op = OpI32GtU
				case OpI32GtU:
					op = OpI32LeU
				case OpI32GeU:
					op = OpI32LtU
				case OpI32Eq:
					op = OpI32Ne
				case OpI32Ne:
					op = OpI32Eq
				default:
					op = OpNop
				}
			}
			if f.Nodes[rhs].Op == OpConstI32 {
				limC := uint32(f.Nodes[rhs].Imm64)
				switch op {
				case OpI32LtS:
					if int32(limC) > 0 && uint64(initC)+uint64(step) <= 0x7FFF_FFFF && uint64(limC)+uint64(step) <= 0x7FFF_FFFF {
						maxV := initC
						if limC-1 > maxV {
							maxV = limC - 1
						}
						return bits.LeadingZeros32(maxV)
					}
				case OpI32LeS:
					if int32(limC) >= 0 && uint64(initC)+uint64(step) <= 0x7FFF_FFFF && uint64(limC)+uint64(step) <= 0x7FFF_FFFF {
						maxV := initC
						if limC > maxV {
							maxV = limC
						}
						return bits.LeadingZeros32(maxV)
					}
				case OpI32LtU:
					if limC > 0 {
						maxV := initC
						if limC-1 > maxV {
							maxV = limC - 1
						}
						return bits.LeadingZeros32(maxV)
					}
				case OpI32LeU:
					maxV := initC
					if limC > maxV {
						maxV = limC
					}
					return bits.LeadingZeros32(maxV)
				case OpI32Ne:
					if limC > initC && (limC-initC)%step == 0 {
						return bits.LeadingZeros32(limC - step)
					}
				}
			} else if op == OpI32LtU && f.irKnownLZ32Depth(rhs, 2) >= 1 {
				return 1
			}
		}
	}
	// Check top-tested header branch (hdrID -> body / exit) comparing phiID against a constant.
	if hdr.Term == TermBranch && hdr.TermCond != NoVal && int(hdr.TermCond) < len(f.Nodes) &&
		hdr.Succ0 != NoBlock && hdr.Succ1 != NoBlock &&
		int(hdr.Succ0) < len(f.Blocks) && int(hdr.Succ1) < len(f.Blocks) {
		s0In := f.Blocks[hdr.Succ0].LoopDepth >= hdr.LoopDepth
		s1In := f.Blocks[hdr.Succ1].LoopDepth >= hdr.LoopDepth
		if s0In != s1In {
			stayTrue := s0In
			cnd := &f.Nodes[hdr.TermCond]
			op := cnd.Op
			var lhs, rhs uint16
			if cnd.Arg0 == phiID {
				lhs, rhs = cnd.Arg0, cnd.Arg1
			} else if cnd.Arg1 == phiID {
				lhs, rhs = cnd.Arg1, cnd.Arg0
				switch op {
				case OpI32LtS:
					op = OpI32GtS
				case OpI32LeS:
					op = OpI32GeS
				case OpI32GtS:
					op = OpI32LtS
				case OpI32GeS:
					op = OpI32LeS
				case OpI32LtU:
					op = OpI32GtU
				case OpI32LeU:
					op = OpI32GeU
				case OpI32GtU:
					op = OpI32LtU
				case OpI32GeU:
					op = OpI32LeU
				}
			}
			if lhs == phiID && rhs != NoVal && int(rhs) < len(f.Nodes) && f.Nodes[rhs].Op == OpConstI32 {
				if !stayTrue {
					switch op {
					case OpI32LtS:
						op = OpI32GeS
					case OpI32LeS:
						op = OpI32GtS
					case OpI32GtS:
						op = OpI32LeS
					case OpI32GeS:
						op = OpI32LtS
					case OpI32LtU:
						op = OpI32GeU
					case OpI32LeU:
						op = OpI32GtU
					case OpI32GtU:
						op = OpI32LeU
					case OpI32GeU:
						op = OpI32LtU
					case OpI32Eq:
						op = OpI32Ne
					case OpI32Ne:
						op = OpI32Eq
					default:
						op = OpNop
					}
				}
				limC := uint32(f.Nodes[rhs].Imm64)
				switch op {
				case OpI32LtS:
					if int32(limC) > 0 && uint64(limC)+uint64(step)-1 <= 0x7FFF_FFFF {
						maxV := initC
						if limC+step-1 > maxV {
							maxV = limC + step - 1
						}
						return bits.LeadingZeros32(maxV)
					}
				case OpI32LeS:
					if int32(limC) >= 0 && uint64(limC)+uint64(step) <= 0x7FFF_FFFF {
						maxV := initC
						if limC+step > maxV {
							maxV = limC + step
						}
						return bits.LeadingZeros32(maxV)
					}
				case OpI32LtU:
					if limC > 0 && uint64(limC)+uint64(step)-1 <= 0xFFFF_FFFF {
						maxV := initC
						if limC+step-1 > maxV {
							maxV = limC + step - 1
						}
						return bits.LeadingZeros32(maxV)
					}
				case OpI32LeU:
					if uint64(limC)+uint64(step) <= 0xFFFF_FFFF {
						maxV := initC
						if limC+step > maxV {
							maxV = limC + step
						}
						return bits.LeadingZeros32(maxV)
					}
				case OpI32Ne:
					if limC >= initC && (limC-initC)%step == 0 {
						return bits.LeadingZeros32(limC)
					}
				}
			}
		}
	}
	return 0
}

// irKnownTZ32 returns a conservative lower bound on trailing zero bits of a 32-bit
// SSA value (used to prove uint32(base) + C cannot wrap when C < (1 << tz)).
func (f *Func) irKnownTZ32(v uint16, depth int) int {
	if v == NoVal || int(v) >= len(f.Nodes) || depth > 3 {
		return 0
	}
	nd := &f.Nodes[v]
	switch nd.Op {
	case OpConstI32:
		return bits.TrailingZeros32(uint32(nd.Imm64))
	case OpI32Shl:
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI32 {
			return int(f.Nodes[nd.Arg1].Imm64 & 31)
		}
	case OpI32And:
		tz := 0
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI32 {
			tz = bits.TrailingZeros32(uint32(f.Nodes[nd.Arg1].Imm64))
		}
		if nd.Arg0 != NoVal && int(nd.Arg0) < len(f.Nodes) && f.Nodes[nd.Arg0].Op == OpConstI32 {
			if t := bits.TrailingZeros32(uint32(f.Nodes[nd.Arg0].Imm64)); t > tz {
				tz = t
			}
		}
		return tz
	case OpI32Mul:
		tz := 0
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI32 {
			tz = bits.TrailingZeros32(uint32(f.Nodes[nd.Arg1].Imm64))
		}
		if nd.Arg0 != NoVal && int(nd.Arg0) < len(f.Nodes) && f.Nodes[nd.Arg0].Op == OpConstI32 {
			if t := bits.TrailingZeros32(uint32(f.Nodes[nd.Arg0].Imm64)); t > tz {
				tz = t
			}
		}
		return tz
	case OpI32Add, OpI32Sub:
		if nd.Op == OpI32Add && nd.Arg0 == nd.Arg1 {
			t := f.irKnownTZ32(nd.Arg0, depth+1) + 1
			if t > 32 {
				t = 32
			}
			return t
		}
		t0 := f.irKnownTZ32(nd.Arg0, depth+1)
		if t0 == 0 {
			return 0
		}
		t1 := f.irKnownTZ32(nd.Arg1, depth+1)
		if t1 < t0 {
			return t1
		}
		return t0
	case OpPhi:
		if depth > 0 || int(nd.Arg0) >= len(f.Phis) {
			return 0
		}
		p := &f.Phis[nd.Arg0]
		if p.InCount == 0 {
			return 0
		}
		minTZ := 32
		for k := uint16(0); k < p.InCount; k++ {
			iv := f.PhiInputs[p.InStart+uint32(k)].Val
			if iv == v {
				continue
			}
			inNd := &f.Nodes[iv]
			// Handle IV backedge phi + const or phi - const.
			if (inNd.Op == OpI32Add || inNd.Op == OpI32Sub) && inNd.Arg0 == v {
				t := f.irKnownTZ32(inNd.Arg1, depth+1)
				if t < minTZ {
					minTZ = t
				}
			} else if inNd.Op == OpI32Add && inNd.Arg1 == v {
				t := f.irKnownTZ32(inNd.Arg0, depth+1)
				if t < minTZ {
					minTZ = t
				}
			} else {
				t := f.irKnownTZ32(iv, depth+1)
				if t < minTZ {
					minTZ = t
				}
			}
			if minTZ == 0 {
				return 0
			}
		}
		return minTZ
	}
	return 0
}

// foldSafeAddOffsets folds load/store(i32.add(base, C), off) -> load/store(base, off+C)
// whenever uint32(base)+C is mathematically proven not to wrap 2^32 (via KnownLZ32,
// KnownTZ32 no-carry, or a prior same-block access at base under memBelow4GiB).
// This eliminates redundant ADD instructions and unlocks LDP/STP pairing and host-base sharing.
func (f *Func) foldSafeAddOffsets(guardMode, memBelow4GiB bool) bool {
	if !guardMode || len(f.Blocks) == 0 {
		return false
	}
	fMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(fMark)
	var accessedEpoch []uint32
	var maxAccessedEnd []uint32
	var curEpoch uint32
	changed := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		curEpoch++
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Sub&MemFlagMask != 0 {
				continue
			}
			addrV := nd.Arg0
			if addrV != NoVal && int(addrV) < len(f.Nodes) {
				aNd := &f.Nodes[addrV]
				if aNd.Op == OpI32Add && aNd.Arg0 != NoVal && aNd.Arg1 != NoVal {
					var baseV uint16
					var cVal uint32
					okAdd := false
					if f.Nodes[aNd.Arg1].Op == OpConstI32 {
						baseV = aNd.Arg0
						cVal = uint32(f.Nodes[aNd.Arg1].Imm64)
						okAdd = true
					} else if f.Nodes[aNd.Arg0].Op == OpConstI32 {
						baseV = aNd.Arg1
						cVal = uint32(f.Nodes[aNd.Arg0].Imm64)
						okAdd = true
					}
					if okAdd && cVal > 0 && !f.Nodes[baseV].Op.IsConst() {
						newOff := uint64(nd.Imm32) + uint64(cVal)
						if newOff <= 0xFFFF && f.target().OffEncodable(nd.Sub, uint32(newOff)) {
							noWrap := false
							if cVal < 0x80000000 && f.irKnownLZ32(baseV) >= 1 {
								noWrap = true
							} else if tz := f.irKnownTZ32(baseV, 0); tz >= 32 || (tz >= 1 && cVal < (uint32(1)<<uint(tz))) {
								noWrap = true
							} else if accessedEpoch != nil && int(baseV) < len(accessedEpoch) && accessedEpoch[baseV] == curEpoch {
								if (memBelow4GiB && cVal < 65536) || cVal < maxAccessedEnd[baseV] {
									noWrap = true
								}
							}
							if noWrap {
								nd.Arg0 = baseV
								nd.Imm32 = uint32(newOff)
								addrV = baseV
								changed = true
							}
						}
					}
				}
			}
			if addrV != NoVal && !f.Nodes[addrV].Op.IsConst() {
				endOff := uint64(nd.Imm32) + uint64(MemSizeBytes(nd.Sub))
				if endOff <= 0xFFFF_FFFF && (memBelow4GiB && nd.Imm32 <= 4096 || endOff > 0) {
					if accessedEpoch == nil {
						accessedEpoch = SlabMake[uint32](f.TmpSlab, len(f.Nodes))
						maxAccessedEnd = SlabMake[uint32](f.TmpSlab, len(f.Nodes))
					}
					if int(addrV) < len(accessedEpoch) {
						if accessedEpoch[addrV] != curEpoch {
							accessedEpoch[addrV] = curEpoch
							maxAccessedEnd[addrV] = uint32(endOff)
						} else if uint32(endOff) > maxAccessedEnd[addrV] {
							maxAccessedEnd[addrV] = uint32(endOff)
						}
					}
				}
			}
		}
	}
	return changed
}

// foldDominatedBranches propagates known branch-condition facts down the
// dominator tree and folds implied dominated branches (e.g., redundant bounds
// checks `i >= len` inside `for i < len` loops), eliminating dead trap/panic
// calls and unlocking call-free LICM and host-pointer IV promotion.

func (f *Func) promoteBlockHostBases(guardMode bool) {
	if !guardMode {
		return
	}
	// 1. Entry-block OpHostBase promotion for i32 base pointers (OpParam, shadow-stack
	// pointer OpI32Sub/OpI32Add, OpGlobalGet, OpLoad) used >= 4 times with encodable
	// non-zero offsets across the function. Rewrites both non-zero and zero-offset uses
	// so the original i32 pointer dies immediately in block 0 when it has no other uses.
	if len(f.Blocks) > 0 {
		entry := &f.Blocks[0]
		var paramIDs [12]uint16
		var memUses [12]int
		var zeroUses [12]int
		var otherUses [12]int
		nParams := 0
		var minParamID uint16 = NoVal
		var maxParamID uint16
		for _, nid := range entry.Nodes {
			nd := &f.Nodes[nid]
			if nd.Typ == MtI32 && !nd.Dead && nParams < len(paramIDs) &&
				(nd.Op == OpParam || nd.Op == OpI32Sub || nd.Op == OpI32Add || nd.Op == OpGlobalGet || nd.Op == OpLoad) {
				paramIDs[nParams] = nid
				if nid < minParamID {
					minParamID = nid
				}
				if nid > maxParamID {
					maxParamID = nid
				}
				nParams++
			}
		}
		if nParams > 0 {
			findParam := func(v uint16) int {
				if v < minParamID || v > maxParamID {
					return -1
				}
				for i := 0; i < nParams; i++ {
					if paramIDs[i] == v {
						return i
					}
				}
				return -1
			}
			for _, bid := range f.RPO {
				b := &f.Blocks[bid]
				if b.TermCond != NoVal {
					if pi := findParam(b.TermCond); pi >= 0 {
						otherUses[pi]++
					}
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead || nd.Op.IsConst() || nd.Op == OpParam || nd.Op == OpPhi || nd.Op == OpNop {
						continue
					}
					switch nd.Op {
					case OpLoad:
						if pi := findParam(nd.Arg0); pi >= 0 {
							if nd.Sub&MemFlagMask == 0 && nd.Imm32 > 0 && f.target().OffEncodable(nd.Sub, nd.Imm32) {
								memUses[pi]++
							} else if nd.Sub&MemFlagMask == 0 && nd.Imm32 == 0 {
								zeroUses[pi]++
							} else {
								otherUses[pi]++
							}
						}
					case OpStore:
						if pi := findParam(nd.Arg0); pi >= 0 {
							if nd.Sub&MemFlagMask == 0 && nd.Imm32 > 0 && f.target().OffEncodable(nd.Sub, nd.Imm32) {
								memUses[pi]++
							} else if nd.Sub&MemFlagMask == 0 && nd.Imm32 == 0 {
								zeroUses[pi]++
							} else {
								otherUses[pi]++
							}
						}
						if pi := findParam(nd.Arg1); pi >= 0 {
							otherUses[pi]++
						}
					case OpCall, OpCallIndirect:
						for k := uint16(0); k < nd.Arg1; k++ {
							if pi := findParam(f.ExtraArgs[nd.Arg0+k]); pi >= 0 {
								otherUses[pi]++
							}
						}
					case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
						if pi := findParam(nd.Arg0); pi >= 0 {
							otherUses[pi]++
						}
						if pi := findParam(nd.Arg1); pi >= 0 {
							otherUses[pi]++
						}
						if pi := findParam(nd.Arg2); pi >= 0 {
							otherUses[pi]++
						}
					default:
						if pi := findParam(nd.Arg0); pi >= 0 {
							otherUses[pi]++
						}
						if nd.Arg1 != NoVal && nd.Op != OpCopy && nd.Op != OpHostBase && nd.Op != OpGlobalSet && nd.Op != OpSpillGap && nd.Op != OpI32Eqz && nd.Op != OpI64Eqz {
							if pi := findParam(nd.Arg1); pi >= 0 {
								otherUses[pi]++
							}
						}
					}
				}
			}
			for pi := range f.Phis {
				p := &f.Phis[pi]
				if f.Nodes[p.ValID].Dead {
					continue
				}
				for k := uint16(0); k < p.InCount; k++ {
					if idx := findParam(f.PhiInputs[p.InStart+uint32(k)].Val); idx >= 0 {
						otherUses[idx]++
					}
				}
			}
			var promoted [12]uint16
			nProm := 0
			for i := 0; i < nParams; i++ {
				if memUses[i] >= 4 && (!f.HasAnyCall || otherUses[i] == 0) && nProm < 4 && len(f.Nodes) < MaxNodes-1 {
					hbID := uint16(len(f.Nodes))
					f.Nodes = append(f.Nodes, Node{
						Op: OpHostBase, Typ: MtI64, Arg0: paramIDs[i], Arg1: NoVal,
						Block: 0, PhysReg: RegNone, HomeSlot: NoSlot,
					})
					promoted[i] = hbID
					nProm++
				}
			}
			if nProm > 0 {
				// Insert each OpHostBase immediately after its defining node in block 0,
				// EXCEPT for OpParam nodes: all OpParam nodes are materialized together
				// in emitStandardEntry before any block-0 instruction runs, so placing an
				// OpHostBase between two irParams would let linear-scan regalloc expire an
				// earlier OpParam before a later OpParam and assign them the same register.
				// Defer OpParam host-bases until right after the last OpParam in entry.Nodes.
				lastParamIdx := -1
				for idx, nid := range entry.Nodes {
					if f.Nodes[nid].Op == OpParam {
						lastParamIdx = idx
					}
				}
				newEntry := make([]uint16, 0, len(entry.Nodes)+nProm)
				var paramHBs [4]uint16
				nParamHBs := 0
				for idx, nid := range entry.Nodes {
					newEntry = append(newEntry, nid)
					if f.Nodes[nid].Op == OpParam {
						if pi := findParam(nid); pi >= 0 && promoted[pi] != 0 {
							paramHBs[nParamHBs] = promoted[pi]
							nParamHBs++
						}
						if idx == lastParamIdx {
							for k := 0; k < nParamHBs; k++ {
								newEntry = append(newEntry, paramHBs[k])
							}
						}
					} else if pi := findParam(nid); pi >= 0 && promoted[pi] != 0 {
						newEntry = append(newEntry, promoted[pi])
					}
				}
				entry.Nodes = newEntry
				// Rewrite all matching offset (and zero-offset) loads/stores across the function.
				for _, bid := range f.RPO {
					b := &f.Blocks[bid]
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if !nd.Dead && (nd.Op == OpLoad || nd.Op == OpStore) && nd.Sub&MemFlagMask == 0 && (nd.Imm32 == 0 || f.target().OffEncodable(nd.Sub, nd.Imm32)) {
							if pi := findParam(nd.Arg0); pi >= 0 && promoted[pi] != 0 {
								nd.Arg0 = promoted[pi]
								nd.Sub |= MemHostBaseFlag
							}
						}
					}
				}
			}
		}
	}
	type ptrTrack struct {
		addrV       uint16
		firstIdx    int
		uses        int
		interleaved bool
	}
	type promoteCand struct {
		addrV    uint16
		firstIdx int
		hbID     uint16
	}
	pbMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(pbMark)
	tracked := SlabCap[ptrTrack](f.TmpSlab, 16)
	cands := SlabCap[promoteCand](f.TmpSlab, 4)
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		// Materializing extra host bases in very large blocks creates
		// overlapping GP live ranges with hundreds of memory operations.
		if (f.HasAnyLoop && b.LoopDepth == 0) || len(b.Nodes) < 3 || len(b.Nodes) > 256 {
			continue
		}
		tracked = tracked[:0]
		curX16 := NoVal
		if !guardMode {
			hasCall := false
			for _, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if !nd.Dead && (nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpGCV6StructAlloc || nd.Op == OpGCV6ArrayAlloc) {
					hasCall = true
					break
				}
			}
			if hasCall {
				// Without guardMode, a call may execute memory.grow and relocate linMemReg (X26).
				continue
			}
		}
		for idx, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if (nd.Op == OpLoad || nd.Op == OpStore) && nd.Sub&MemFlagMask == 0 && nd.Imm32 > 0 && !f.Nodes[nd.Arg0].Op.IsConst() {
				if f.target().OffEncodable(nd.Sub, nd.Imm32) {
					var pt *ptrTrack
					for ti := range tracked {
						if tracked[ti].addrV == nd.Arg0 {
							pt = &tracked[ti]
							break
						}
					}
					if pt == nil {
						tracked = append(tracked, ptrTrack{addrV: nd.Arg0, firstIdx: idx, uses: 1})
					} else {
						pt.uses++
						if curX16 != nd.Arg0 {
							pt.interleaved = true
						}
					}
					curX16 = nd.Arg0
					continue
				}
			}
			// Ops that clobber X16 in the emitter break contiguity.
			switch nd.Op {
			case OpCall, OpCallIndirect, OpGlobalGet, OpGlobalSet, OpMemCopy, OpMemFill,
				OpI32DivS, OpI32DivU, OpI32RemS, OpI32RemU,
				OpI64DivS, OpI64DivU, OpI64RemS, OpI64RemU:
				curX16 = NoVal
			}
		}
		if len(tracked) == 0 {
			continue
		}
		// Pick up to 4 interleaved pointers in deterministic block order.
		cands = cands[:0]
		for ti := range tracked {
			pt := &tracked[ti]
			if pt.uses >= 2 && pt.interleaved {
				if len(cands) < 4 && len(f.Nodes) < MaxNodes-1 {
					hbID := uint16(len(f.Nodes))
					f.Nodes = append(f.Nodes, Node{
						Op: OpHostBase, Typ: MtI64, Arg0: pt.addrV, Arg1: NoVal,
						Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
					})
					cands = append(cands, promoteCand{addrV: pt.addrV, firstIdx: pt.firstIdx, hbID: hbID})
				}
			}
		}
		if len(cands) == 0 {
			continue
		}
		newNodes := SlabCap[uint16](f.Slab, len(b.Nodes)+len(cands))
		ci := 0
		for idx, nid := range b.Nodes {
			if ci < len(cands) && cands[ci].firstIdx == idx {
				newNodes = append(newNodes, cands[ci].hbID)
				ci++
			}
			nd := &f.Nodes[nid]
			if !nd.Dead && (nd.Op == OpLoad || nd.Op == OpStore) && nd.Sub&MemFlagMask == 0 && nd.Imm32 > 0 {
				for _, c := range cands {
					if c.addrV == nd.Arg0 {
						if f.target().OffEncodable(nd.Sub, nd.Imm32) {
							nd.Arg0 = c.hbID
							nd.Sub |= MemHostBaseFlag
						}
						break
					}
				}
			}
			newNodes = append(newNodes, nid)
		}
		b.Nodes = newNodes
	}
}

// irOutUseIndex maps each non-constant SSA node v -> blocks bid != f.Nodes[v].block
// that reference v (in b.TermCond, b.Nodes, or b.Phis). Built in O(N) on tmpArena.

func (f *Func) foldKnownBoundOffsets() {
	nNodes := len(f.Nodes)
	if nNodes == 0 {
		return
	}
	kMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(kMark)
	rpoIdx := SlabMakeNoZero[int](f.TmpSlab, len(f.Blocks))
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}

	// Collect upper bounds for counted i32 loop induction phis:
	//   phi(pre: const >= 0, back: phi + step) with 1 <= step <= 4096
	// guarded by `phi/back <u/<=u/s boundConst` (with pre <= boundConst and
	// boundConst + step <= 0xFFFFFFFF).
	var ivMax map[uint16]uint64
	extractUpperBound := func(blkID, target, backVal uint16, preVal uint64, step uint64, wantTargetSucc uint16) (uint64, bool) {
		b := &f.Blocks[blkID]
		if b.Term != TermBranch || b.TermCond == NoVal || int(b.TermCond) >= nNodes {
			return 0, false
		}
		cn := &f.Nodes[b.TermCond]
		if cn.Dead || cn.Arg0 == NoVal || cn.Arg1 == NoVal {
			return 0, false
		}
		var lhs, rhs uint16
		var op Op
		if b.Succ0 == wantTargetSucc {
			lhs, rhs, op = cn.Arg0, cn.Arg1, cn.Op
		} else if b.Succ1 == wantTargetSucc {
			// Inverted condition must hold on edge to wantTargetSucc.
			lhs, rhs = cn.Arg0, cn.Arg1
			switch cn.Op {
			case OpI32GeU:
				op = OpI32LtU
			case OpI32GtU:
				op = OpI32LeU
			case OpI32LeU:
				op = OpI32GtU
			case OpI32LtU:
				op = OpI32GeU
			case OpI32GeS:
				op = OpI32LtS
			case OpI32GtS:
				op = OpI32LeS
			case OpI32LeS:
				op = OpI32GtS
			case OpI32LtS:
				op = OpI32GeS
			case OpI32Eq:
				op = OpI32Ne
			case OpI32Ne:
				op = OpI32Eq
			default:
				return 0, false
			}
		} else {
			// Dynamic upper bound: if step == 1 and guard is `v <s dynBound` (or `dynBound >s v`),
			// since preVal >= 0 and step == 1, v can never exceed 0x7FFFFFFF (always non-negative!).
			if step == 1 && preVal <= 0x7FFFFFFE {
				if (lhs == target || lhs == backVal) && op == OpI32LtS {
					return 0x7FFFFFFF, true
				}
				if (rhs == target || rhs == backVal) && op == OpI32GtS {
					return 0x7FFFFFFF, true
				}
			}
			return 0, false
		}
		// Normalize so variable is on lhs and constant on rhs.
		var v uint16
		var c uint32
		if f.Nodes[rhs].Op == OpConstI32 && (lhs == target || lhs == backVal) {
			v, c = lhs, uint32(f.Nodes[rhs].Imm64)
		} else if f.Nodes[lhs].Op == OpConstI32 && (rhs == target || rhs == backVal) {
			v, c = rhs, uint32(f.Nodes[lhs].Imm64)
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
			}
		} else {
			// Dynamic upper bound: if step == 1 and guard is `v <s dynBound` (or `dynBound >s v`),
			// since preVal >= 0 and step == 1, v can never exceed 0x7FFFFFFF (always non-negative!).
			if step == 1 && preVal <= 0x7FFFFFFE {
				if (lhs == target || lhs == backVal) && op == OpI32LtS {
					return 0x7FFFFFFF, true
				}
				if (rhs == target || rhs == backVal) && op == OpI32GtS {
					return 0x7FFFFFFF, true
				}
			}
			return 0, false
		}
		var maxU uint64
		signedGuard := false
		switch op {
		case OpI32LtU:
			if c == 0 {
				return 0, false
			}
			maxU = uint64(c - 1)
		case OpI32LeU:
			maxU = uint64(c)
		case OpI32LtS:
			if int32(c) <= 0 {
				return 0, false
			}
			maxU = uint64(uint32(int32(c) - 1))
			signedGuard = true
		case OpI32LeS:
			if int32(c) < 0 {
				return 0, false
			}
			maxU = uint64(c)
			signedGuard = true
		case OpI32Ne:
			if uint64(c) <= preVal || (uint64(c)-preVal)%step != 0 {
				return 0, false
			}
			if v == backVal {
				return uint64(c) - step, true
			}
			return uint64(c), true
		default:
			return 0, false
		}
		limit := uint64(0xFFFFFFFF)
		if signedGuard {
			limit = 0x7FFFFFFF
		}
		if maxU+step > limit {
			return 0, false
		}
		if v == target {
			// Guard tested `phi` (not `backVal`), so taking the backedge feeds
			// `backVal = phi + step` (up to maxU + step) into the next iteration.
			maxU += step
		}
		if preVal > maxU {
			return 0, false
		}
		return maxU, true
	}

	if f.HasAnyLoop {
		type linIV struct {
			phiID   uint16
			hdrBlk  uint16
			backBlk uint16
			preU    uint64
			step    uint64
		}
		var candIVs []linIV
		var hdrMaxIters map[uint16]uint64
		var hdrBackBlk map[uint16]uint16
		for pi := range f.Phis {
			pd := &f.Phis[pi]
			if pd.Typ != MtI32 || f.Nodes[pd.ValID].Dead || pd.InCount != 2 {
				continue
			}
			hdr := &f.Blocks[pd.Block]
			if !hdr.IsLoopHdr {
				continue
			}
			in0 := f.PhiInputs[pd.InStart]
			in1 := f.PhiInputs[pd.InStart+1]
			var preVal, backVal, backBlk uint16
			if rpoIdx[in0.Pred] >= 0 && rpoIdx[in1.Pred] >= 0 {
				if rpoIdx[in0.Pred] < rpoIdx[pd.Block] && rpoIdx[in1.Pred] >= rpoIdx[pd.Block] {
					preVal, backVal, backBlk = in0.Val, in1.Val, in1.Pred
				} else if rpoIdx[in1.Pred] < rpoIdx[pd.Block] && rpoIdx[in0.Pred] >= rpoIdx[pd.Block] {
					preVal, backVal, backBlk = in1.Val, in0.Val, in0.Pred
				} else {
					continue
				}
			} else {
				continue
			}
			if preVal == NoVal || backVal == NoVal || int(preVal) >= nNodes || int(backVal) >= nNodes {
				continue
			}
			if f.Nodes[preVal].Op != OpConstI32 || int32(f.Nodes[preVal].Imm64) < 0 {
				continue
			}
			preU := uint64(uint32(f.Nodes[preVal].Imm64))
			bn := &f.Nodes[backVal]
			if bn.Op != OpI32Add || bn.Arg0 == NoVal || bn.Arg1 == NoVal {
				continue
			}
			var step uint64
			if bn.Arg0 == pd.ValID && f.Nodes[bn.Arg1].Op == OpConstI32 {
				step = uint64(uint32(f.Nodes[bn.Arg1].Imm64))
			} else if bn.Arg1 == pd.ValID && f.Nodes[bn.Arg0].Op == OpConstI32 {
				step = uint64(uint32(f.Nodes[bn.Arg0].Imm64))
			} else {
				continue
			}
			if step == 0 || step > 4096 {
				continue
			}
			if maxU, ok := extractUpperBound(backBlk, pd.ValID, backVal, preU, step, pd.Block); ok {
				if ivMax == nil {
					ivMax = make(map[uint16]uint64, 8)
				}
				ivMax[pd.ValID] = maxU
				iters := (maxU - preU) / step
				if hdrMaxIters == nil {
					hdrMaxIters = make(map[uint16]uint64, 4)
					hdrBackBlk = make(map[uint16]uint16, 4)
				}
				if prev, okH := hdrMaxIters[pd.Block]; !okH || iters < prev {
					hdrMaxIters[pd.Block] = iters
					hdrBackBlk[pd.Block] = backBlk
				}
			} else if hdr.Term == TermBranch && hdr.Succ0 != hdr.Succ1 &&
				hdr.Succ0 != NoBlock && hdr.Succ1 != NoBlock &&
				backBlk != pd.Block {
				vis := map[uint16]bool{backBlk: true}
				queue := []uint16{backBlk}
				tooBig := false
				for qi := 0; qi < len(queue); qi++ {
					cur := queue[qi]
					for _, p := range f.Blocks[cur].Preds {
						if p == pd.Block || vis[p] {
							continue
						}
						if len(vis) >= 64 {
							tooBig = true
							break
						}
						vis[p] = true
						queue = append(queue, p)
					}
					if tooBig {
						break
					}
				}
				var bodySucc uint16 = NoBlock
				if !tooBig {
					in0 := vis[hdr.Succ0]
					in1 := vis[hdr.Succ1]
					if in0 && !in1 {
						bodySucc = hdr.Succ0
					} else if in1 && !in0 {
						bodySucc = hdr.Succ1
					}
				}
				if bodySucc != NoBlock {
					if maxU, ok := extractUpperBound(pd.Block, pd.ValID, backVal, preU, step, bodySucc); ok {
						if ivMax == nil {
							ivMax = make(map[uint16]uint64, 8)
						}
						ivMax[pd.ValID] = maxU
						iters := (maxU - preU) / step
						if hdrMaxIters == nil {
							hdrMaxIters = make(map[uint16]uint64, 4)
							hdrBackBlk = make(map[uint16]uint16, 4)
						}
						if prev, okH := hdrMaxIters[pd.Block]; !okH || iters < prev {
							hdrMaxIters[pd.Block] = iters
							hdrBackBlk[pd.Block] = backBlk
						}
						continue
					}
				}
				candIVs = append(candIVs, linIV{
					phiID: pd.ValID, hdrBlk: pd.Block, backBlk: backBlk, preU: preU, step: step,
				})
			} else {
				candIVs = append(candIVs, linIV{
					phiID: pd.ValID, hdrBlk: pd.Block, backBlk: backBlk, preU: preU, step: step,
				})
			}
		}
		for _, iv := range candIVs {
			iters, okH := hdrMaxIters[iv.hdrBlk]
			if !okH || hdrBackBlk[iv.hdrBlk] != iv.backBlk {
				continue
			}
			if iters <= (uint64(0xFFFFFFFF)-iv.preU)/iv.step {
				ivMax[iv.phiID] = iv.preU + iters*iv.step
			}
		}
	}

	var knownMaxVal func(v uint16, depth int) (uint64, bool)
	knownMaxVal = func(v uint16, depth int) (uint64, bool) {
		if depth > 5 || v == NoVal || int(v) >= nNodes {
			return 0, false
		}
		if lz := f.irKnownLZ32(v); lz > 0 {
			return uint64(0xFFFFFFFF) >> uint(lz), true
		}
		if ivMax != nil {
			if m, ok := ivMax[v]; ok {
				return m, true
			}
		}
		nd := &f.Nodes[v]
		if nd.Op == OpConstI32 {
			return uint64(uint32(nd.Imm64)), true
		}
		if nd.Op == OpI32Shl && nd.Arg0 != NoVal && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
			sh := uint32(f.Nodes[nd.Arg1].Imm64) & 31
			if sh >= 1 && sh <= 12 {
				if m, ok := knownMaxVal(nd.Arg0, depth+1); ok && m <= (uint64(0xFFFFFFFF)>>sh) {
					return m << sh, true
				}
			}
		}
		if nd.Op == OpI32Mul && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			if f.Nodes[nd.Arg1].Op == OpConstI32 {
				c := uint64(uint32(f.Nodes[nd.Arg1].Imm64))
				if c > 0 && c <= 65536 {
					if m, ok := knownMaxVal(nd.Arg0, depth+1); ok && m <= uint64(0xFFFFFFFF)/c {
						return m * c, true
					}
				}
			} else if f.Nodes[nd.Arg0].Op == OpConstI32 {
				c := uint64(uint32(f.Nodes[nd.Arg0].Imm64))
				if c > 0 && c <= 65536 {
					if m, ok := knownMaxVal(nd.Arg1, depth+1); ok && m <= uint64(0xFFFFFFFF)/c {
						return m * c, true
					}
				}
			}
		}
		if nd.Op == OpI32Add && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			if m0, ok0 := knownMaxVal(nd.Arg0, depth+1); ok0 {
				if m1, ok1 := knownMaxVal(nd.Arg1, depth+1); ok1 && m0 <= uint64(0xFFFFFFFF)-m1 {
					return m0 + m1, true
				}
			}
		}
		if nd.Op == OpI32RemU && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
			c := uint64(uint32(f.Nodes[nd.Arg1].Imm64))
			if c > 0 {
				return c - 1, true
			}
		}
		if nd.Op == OpI32DivU && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
			c := uint64(uint32(f.Nodes[nd.Arg1].Imm64))
			if c > 1 {
				if m0, ok0 := knownMaxVal(nd.Arg0, depth+1); ok0 {
					return m0 / c, true
				}
				return uint64(0xFFFFFFFF) / c, true
			}
		}
		if nd.Op == OpI32RemS && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
			d := int32(f.Nodes[nd.Arg1].Imm64)
			if d >= 2 {
				if m0, ok0 := knownMaxVal(nd.Arg0, depth+1); ok0 && m0 <= 0x7FFFFFFF {
					res := uint64(d - 1)
					if m0 < res {
						res = m0
					}
					return res, true
				}
			}
		}
		if nd.Op == OpI32DivS && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
			d := int32(f.Nodes[nd.Arg1].Imm64)
			if d >= 2 {
				if m0, ok0 := knownMaxVal(nd.Arg0, depth+1); ok0 && m0 <= 0x7FFFFFFF {
					return m0 / uint64(d), true
				}
			}
		}
		if nd.Op == OpI32ShrS && nd.Arg0 != NoVal && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
			sh := uint32(f.Nodes[nd.Arg1].Imm64) & 31
			if m0, ok0 := knownMaxVal(nd.Arg0, depth+1); ok0 && m0 <= 0x7FFFFFFF {
				return m0 >> sh, true
			}
		}
		if nd.Op == OpSelect && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
			if m0, ok0 := knownMaxVal(nd.Arg0, depth+1); ok0 {
				if m1, ok1 := knownMaxVal(nd.Arg1, depth+1); ok1 {
					if m1 > m0 {
						m0 = m1
					}
					return m0, true
				}
			}
		}
		if nd.Op == OpI32WrapI64 && nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
			src := &f.Nodes[nd.Arg0]
			switch src.Op {
			case OpI64ShrU:
				if src.Arg1 != NoVal && f.Nodes[src.Arg1].Op == OpConstI64 {
					sh := int(f.Nodes[src.Arg1].Imm64 & 63)
					if sh >= 33 {
						return uint64(0xFFFFFFFF) >> uint(sh-32), true
					}
				}
			case OpI64And:
				if src.Arg1 != NoVal && f.Nodes[src.Arg1].Op == OpConstI64 {
					if lz := bits.LeadingZeros32(uint32(f.Nodes[src.Arg1].Imm64)); lz > 0 {
						return uint64(0xFFFFFFFF) >> uint(lz), true
					}
				}
				if src.Arg0 != NoVal && f.Nodes[src.Arg0].Op == OpConstI64 {
					if lz := bits.LeadingZeros32(uint32(f.Nodes[src.Arg0].Imm64)); lz > 0 {
						return uint64(0xFFFFFFFF) >> uint(lz), true
					}
				}
			}
		}
		return 0, false
	}

	if f.HasAnyLoop {
		for pi := range f.Phis {
			pd := &f.Phis[pi]
			if pd.Typ != MtI32 || f.Nodes[pd.ValID].Dead || pd.InCount != 2 {
				continue
			}
			if ivMax != nil {
				if _, exists := ivMax[pd.ValID]; exists {
					continue
				}
			}
			if !f.Blocks[pd.Block].IsLoopHdr {
				continue
			}
			in0 := f.PhiInputs[pd.InStart]
			in1 := f.PhiInputs[pd.InStart+1]
			var preVal, backVal uint16
			if rpoIdx[in0.Pred] >= 0 && rpoIdx[in1.Pred] >= 0 {
				if rpoIdx[in0.Pred] < rpoIdx[pd.Block] && rpoIdx[in1.Pred] >= rpoIdx[pd.Block] {
					preVal, backVal = in0.Val, in1.Val
				} else if rpoIdx[in1.Pred] < rpoIdx[pd.Block] && rpoIdx[in0.Pred] >= rpoIdx[pd.Block] {
					preVal, backVal = in1.Val, in0.Val
				} else {
					continue
				}
			} else {
				continue
			}
			if preVal == NoVal || backVal == NoVal || int(preVal) >= nNodes || int(backVal) >= nNodes {
				continue
			}
			bn := &f.Nodes[backVal]
			shrinking := false
			switch bn.Op {
			case OpI32DivS:
				if bn.Arg0 == pd.ValID && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op == OpConstI32 && int32(f.Nodes[bn.Arg1].Imm64) >= 2 {
					shrinking = true
				}
			case OpI32DivU:
				if bn.Arg0 == pd.ValID && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op == OpConstI32 && uint32(f.Nodes[bn.Arg1].Imm64) >= 2 {
					shrinking = true
				}
			case OpI32ShrS, OpI32ShrU:
				if bn.Arg0 == pd.ValID && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op == OpConstI32 && (uint32(f.Nodes[bn.Arg1].Imm64)&31) >= 1 {
					shrinking = true
				}
			case OpI32And:
				if (bn.Arg0 == pd.ValID && bn.Arg1 != NoVal && f.Nodes[bn.Arg1].Op == OpConstI32 && int32(f.Nodes[bn.Arg1].Imm64) >= 0) ||
					(bn.Arg1 == pd.ValID && bn.Arg0 != NoVal && f.Nodes[bn.Arg0].Op == OpConstI32 && int32(f.Nodes[bn.Arg0].Imm64) >= 0) {
					shrinking = true
				}
			}
			if !shrinking {
				continue
			}
			if preMax, ok := knownMaxVal(preVal, 0); ok && preMax <= 0x7FFFFFFF {
				if ivMax == nil {
					ivMax = make(map[uint16]uint64, 4)
				}
				ivMax[pd.ValID] = preMax
			}
		}
	}

	foldedConstBranch := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for ni := 0; ni < len(b.Nodes); ni++ {
			nid := b.Nodes[ni]
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			// Eliminate redundant signed-zero bounds checks on provably non-negative i32 values:
			//   (x <s 0) -> 0, (0 >s x) -> 0, (x >=s 0) -> 1, (0 <=s x) -> 1.
			if (nd.Op == OpI32LtS || nd.Op == OpI32GeS || nd.Op == OpI32GtS || nd.Op == OpI32LeS) &&
				nd.Arg0 != NoVal && nd.Arg1 != NoVal &&
				int(nd.Arg0) < nNodes && int(nd.Arg1) < nNodes {
				var x uint16 = NoVal
				var constRes uint64
				if (nd.Op == OpI32LtS || nd.Op == OpI32GeS) && f.Nodes[nd.Arg1].Op == OpConstI32 && uint32(f.Nodes[nd.Arg1].Imm64) == 0 {
					x = nd.Arg0
					if nd.Op == OpI32GeS {
						constRes = 1
					}
				} else if (nd.Op == OpI32GtS || nd.Op == OpI32LeS) && f.Nodes[nd.Arg0].Op == OpConstI32 && uint32(f.Nodes[nd.Arg0].Imm64) == 0 {
					x = nd.Arg1
					if nd.Op == OpI32LeS {
						constRes = 1
					}
				}
				if x != NoVal {
					if maxX, ok := knownMaxVal(x, 0); ok && maxX <= 0x7FFFFFFF {
						nd.Op = OpConstI32
						nd.Imm64 = constRes
						nd.Arg0 = NoVal
						nd.Arg1 = NoVal
						nd.Remat = true
						foldedConstBranch = true
						continue
					}
				}
			}
			if (nd.Op == OpI32DivS || nd.Op == OpI32RemS) &&
				nd.Arg0 != NoVal && nd.Arg1 != NoVal &&
				int(nd.Arg0) < nNodes && int(nd.Arg1) < nNodes &&
				f.Nodes[nd.Arg1].Op == OpConstI32 {
				d := int32(f.Nodes[nd.Arg1].Imm64)
				if d >= 2 && d&(d-1) == 0 && len(f.Nodes) < MaxNodes-1 {
					if maxX, ok := knownMaxVal(nd.Arg0, 0); ok && maxX <= 0x7FFFFFFF {
						cVal := uint64(bits.TrailingZeros32(uint32(d)))
						newOp := OpI32ShrU
						if nd.Op == OpI32RemS {
							cVal = uint64(uint32(d - 1))
							newOp = OpI32And
						}
						cID := uint16(len(f.Nodes))
						f.Nodes = append(f.Nodes, Node{
							Op: OpConstI32, Typ: MtI32, Imm64: cVal,
							Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
							Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
						})
						b.Nodes = append(b.Nodes, 0)
						copy(b.Nodes[ni+1:], b.Nodes[ni:])
						b.Nodes[ni] = cID
						ni++
						nd = &f.Nodes[nid]
						nd.Op = newOp
						nd.Arg1 = cID
						continue
					}
				}
			}
			if (nd.Op != OpLoad && nd.Op != OpStore) || (nd.Sub&MemFlagMask) != 0 ||
				nd.Arg0 == NoVal || int(nd.Arg0) >= nNodes {
				continue
			}
			an := &f.Nodes[nd.Arg0]
			if an.Dead || an.Op != OpI32Add || an.Arg0 == NoVal || an.Arg1 == NoVal {
				continue
			}
			var idx uint16
			var k uint64
			if f.Nodes[an.Arg1].Op == OpConstI32 && !f.Nodes[an.Arg0].Op.IsConst() {
				idx, k = an.Arg0, uint64(uint32(f.Nodes[an.Arg1].Imm64))
			} else if f.Nodes[an.Arg0].Op == OpConstI32 && !f.Nodes[an.Arg1].Op.IsConst() {
				idx, k = an.Arg1, uint64(uint32(f.Nodes[an.Arg0].Imm64))
			} else {
				continue
			}
			if k == 0 {
				continue
			}
			maxIdx, ok := knownMaxVal(idx, 0)
			if !ok || maxIdx+k > 0xFFFFFFFF {
				continue
			}
			comb := k + uint64(nd.Imm32)
			if comb > 0xFFFFFFFF {
				continue
			}
			nd.Arg0 = idx
			nd.Imm32 = uint32(comb)
		}
	}
	if foldedConstBranch {
		f.ComputeRPO()
	}
}

// forwardDominatedLoads eliminates redundant loads and forwards exact-match
// stores or wider loads across store-free single-predecessor block chains
// (up to 4 ancestor blocks). Because any matching dominating load/store of
// width >= narrowWidth already proved the address is in-bounds, forwarding is
// trap-preserving and requires zero alias analysis.

func (f *Func) combineAdjacentByteLoads() bool {
	if len(f.Nodes) > MaxNodes-64 {
		return false
	}
	nNodes := len(f.Nodes)
	hasByteLoad, hasOr := false, false
	for i := 0; i < nNodes; i++ {
		nd := &f.Nodes[i]
		if nd.Dead {
			continue
		}
		if nd.Op == OpLoad && nd.Typ == MtI32 && nd.Sub == MemI8U {
			hasByteLoad = true
		} else if nd.Op == OpI32Or {
			hasOr = true
		}
		if hasByteLoad && hasOr {
			break
		}
	}
	if !hasByteLoad || !hasOr {
		return false
	}
	cMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(cMark)
	useCnt := SlabMake[uint16](f.TmpSlab, nNodes)
	incUse := func(v uint16) {
		if v != NoVal && int(v) < nNodes && useCnt[v] < 0xFFFF {
			useCnt[v]++
		}
	}
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		incUse(b.TermCond)
		for _, pnid := range b.Phis {
			pnd := &f.Nodes[pnid]
			if pnd.Dead || pnd.Op != OpPhi {
				continue
			}
			pd := &f.Phis[pnd.Arg0]
			for k := uint16(0); k < pd.InCount; k++ {
				incUse(f.PhiInputs[pd.InStart+uint32(k)].Val)
			}
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || nd.Op.IsConst() {
				continue
			}
			args, nA, extra := f.NodeArgs(nd)
			for i := 0; i < nA; i++ {
				incUse(args[i])
			}
			for _, v := range extra {
				incUse(v)
			}
		}
	}
	loadEpoch := SlabMake[int32](f.TmpSlab, nNodes)
	changed := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if len(b.Nodes) < 4 {
			continue
		}
		var epoch int32 = 1
		var newNodes []uint16
		for i, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			if nd.Op == OpLoad {
				if nd.Typ == MtI32 && nd.Sub == MemI8U && nd.Arg0 != NoVal {
					loadEpoch[nid] = epoch
				}
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			if !nd.Op.IsPure() {
				epoch++
				if newNodes != nil {
					newNodes = append(newNodes, nid)
				}
				continue
			}
			if (nd.Op == OpI32Or || nd.Op == OpI32Add) && nd.Typ == MtI32 &&
				nd.Arg0 != NoVal && nd.Arg1 != NoVal && len(f.Nodes) < MaxNodes-16 {
				var shlID, otherID uint16
				if int(nd.Arg0) < nNodes && f.Nodes[nd.Arg0].Op == OpI32Shl && f.Nodes[nd.Arg0].Block == bid {
					shlID, otherID = nd.Arg0, nd.Arg1
				} else if int(nd.Arg1) < nNodes && f.Nodes[nd.Arg1].Op == OpI32Shl && f.Nodes[nd.Arg1].Block == bid {
					shlID, otherID = nd.Arg1, nd.Arg0
				}
				if shlID != 0 && int(otherID) < nNodes {
					shlNd := &f.Nodes[shlID]
					if shlNd.Arg0 != NoVal && int(shlNd.Arg0) < nNodes &&
						shlNd.Arg1 != NoVal && f.Nodes[shlNd.Arg1].Op == OpConstI32 &&
						(uint32(f.Nodes[shlNd.Arg1].Imm64)&31) == 8 {
						ldHiShift := shlNd.Arg0
						ldLoByte := otherID
						if loadEpoch[ldHiShift] == epoch && loadEpoch[ldLoByte] == epoch {
							nHi := &f.Nodes[ldHiShift]
							nLo := &f.Nodes[ldLoByte]
							if nHi.Arg0 == nLo.Arg0 {
								if nHi.Imm32 == nLo.Imm32+1 && nLo.Imm32 < 0xFFFFFFFF {
									nd.Op = OpLoad
									nd.Sub = MemI16U
									nd.Arg0 = nLo.Arg0
									nd.Arg1 = NoVal
									nd.Arg2 = NoVal
									nd.Imm32 = nLo.Imm32
									if useCnt[shlID] == 1 && useCnt[ldHiShift] == 1 {
										f.Nodes[shlID].Dead = true
										f.Nodes[ldHiShift].Dead = true
									}
									if useCnt[ldLoByte] == 1 {
										f.Nodes[ldLoByte].Dead = true
									}
									if newNodes != nil {
										newNodes = append(newNodes, nid)
									}
									changed = true
									continue
								} else if nLo.Imm32 == nHi.Imm32+1 && nHi.Imm32 < 0xFFFFFFFF {
									wID := uint16(len(f.Nodes))
									f.Nodes = append(f.Nodes, Node{
										Op: OpLoad, Typ: MtI32, Sub: MemI16U,
										Arg0: nHi.Arg0, Arg1: NoVal, Arg2: NoVal,
										Imm32: nHi.Imm32, Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
									})
									cFF := uint16(len(f.Nodes))
									f.Nodes = append(f.Nodes, Node{
										Op: OpConstI32, Typ: MtI32, Imm64: 0xFF, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
									})
									c8 := uint16(len(f.Nodes))
									f.Nodes = append(f.Nodes, Node{
										Op: OpConstI32, Typ: MtI32, Imm64: 8, Block: bid,
										PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
									})
									loID := uint16(len(f.Nodes))
									f.Nodes = append(f.Nodes, Node{
										Op: OpI32And, Typ: MtI32, Arg0: wID, Arg1: cFF, Arg2: NoVal,
										Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
									})
									hiID := uint16(len(f.Nodes))
									f.Nodes = append(f.Nodes, Node{
										Op: OpI32Shl, Typ: MtI32, Arg0: loID, Arg1: c8, Arg2: NoVal,
										Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
									})
									shrID := uint16(len(f.Nodes))
									f.Nodes = append(f.Nodes, Node{
										Op: OpI32ShrU, Typ: MtI32, Arg0: wID, Arg1: c8, Arg2: NoVal,
										Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
									})
									nd = &f.Nodes[nid]
									nd.Op = OpI32Or
									nd.Arg0 = hiID
									nd.Arg1 = shrID
									nd.Arg2 = NoVal
									if useCnt[shlID] == 1 && useCnt[ldHiShift] == 1 {
										f.Nodes[shlID].Dead = true
										f.Nodes[ldHiShift].Dead = true
									}
									if useCnt[ldLoByte] == 1 {
										f.Nodes[ldLoByte].Dead = true
									}
									if newNodes == nil {
										newNodes = make([]uint16, 0, len(b.Nodes)+8)
										newNodes = append(newNodes, b.Nodes[:i]...)
									}
									newNodes = append(newNodes, wID, cFF, c8, loID, hiID, shrID, nid)
									changed = true
									continue
								}
							}
						}
					}
				}
			}
			if newNodes != nil {
				newNodes = append(newNodes, nid)
			}
		}
		if newNodes != nil {
			b.Nodes = newNodes
		}
	}
	return changed
}

// peepholeKnownBits performs an O(N) optimistic fixed-point known-bits analysis
// over sealed i32 SSA values (including loop Phis, e.g., odd tagged ints
// `phi(1, phi + 2)` or aligned pointers `phi(0, phi + 8)`). Once a true fixed
// point is reached, it folds provably constant bitwise/compare/eqz/select ops
// and constant branch conditions.

func (f *Func) foldSafeLoadOffsets() {
	nNodes := len(f.Nodes)
	if nNodes == 0 {
		return
	}
	var maxOff map[uint16]uint64
	isBarrier := func(op Op) bool {
		switch op {
		case OpStore, OpCall, OpCallIndirect, OpGlobalSet, OpMemCopy, OpMemFill, OpMemGrow, OpUnreachable:
			return true
		}
		return false
	}
	for _, bid := range f.RPO {
		nodes := f.Blocks[bid].Nodes
		segStart := 0
		for segStart < len(nodes) {
			segEnd := segStart
			nLoads := 0
			for segEnd < len(nodes) {
				nd := &f.Nodes[nodes[segEnd]]
				if !nd.Dead {
					if isBarrier(nd.Op) {
						break
					}
					if nd.Op == OpLoad {
						nLoads++
					}
				}
				segEnd++
			}
			if nLoads >= 2 {
				if maxOff == nil {
					maxOff = make(map[uint16]uint64, 8)
				} else {
					clear(maxOff)
				}
				for i := segStart; i < segEnd; i++ {
					nd := &f.Nodes[nodes[i]]
					if nd.Dead || nd.Op != OpLoad || (nd.Sub&MemFlagMask) != 0 || nd.Arg0 == NoVal {
						continue
					}
					off := uint64(nd.Imm32)
					if off > maxOff[nd.Arg0] {
						maxOff[nd.Arg0] = off
					}
				}
				for i := segStart; i < segEnd; i++ {
					nd := &f.Nodes[nodes[i]]
					if nd.Dead || nd.Op != OpLoad || (nd.Sub&MemFlagMask) != 0 || nd.Arg0 == NoVal || int(nd.Arg0) >= nNodes {
						continue
					}
					an := &f.Nodes[nd.Arg0]
					if an.Dead || (an.Op != OpI32Add && an.Op != OpI32Sub) || an.Arg0 == NoVal || an.Arg1 == NoVal {
						continue
					}
					var base uint16
					var k uint64
					if an.Op == OpI32Add {
						if f.Nodes[an.Arg1].Op == OpConstI32 && !f.Nodes[an.Arg0].Op.IsConst() {
							base, k = an.Arg0, uint64(uint32(f.Nodes[an.Arg1].Imm64))
						} else if f.Nodes[an.Arg0].Op == OpConstI32 && !f.Nodes[an.Arg1].Op.IsConst() {
							base, k = an.Arg1, uint64(uint32(f.Nodes[an.Arg0].Imm64))
						} else {
							continue
						}
					} else {
						// i32.sub(base, -K) == i32.add(base, +K) (common in Binaryen LEB128 encoding).
						if f.Nodes[an.Arg1].Op == OpConstI32 && !f.Nodes[an.Arg0].Op.IsConst() {
							c := int32(f.Nodes[an.Arg1].Imm64)
							if c >= 0 || c == -0x80000000 {
								continue
							}
							base, k = an.Arg0, uint64(uint32(-c))
						} else {
							continue
						}
					}
					if k == 0 {
						continue
					}
					comb := k + uint64(nd.Imm32)
					if comb > 0xFFFFFFFF || !f.target().OffEncodable(nd.Sub, uint32(comb)) {
						continue
					}
					if maxM, ok := maxOff[base]; ok && comb <= maxM {
						nd.Arg0 = base
						nd.Imm32 = uint32(comb)
					}
				}
			}
			segStart = segEnd + 1
		}
	}
}

// foldSafeScaledLoads folds `load/store(i32.add(base, i32.shl(idx, log2(size))), 0)`
// into scaled host-base addressing `[hostBase(base), idx, UXTW #log2(size)]`
// when a dominating load `load(base, M, W)` proves `[base .. base+M+W)` did not
// wrap 32-bit unsigned and `idx` has a statically proved upper bound
// `(maxIdx << shift) + size <= M + W` (so `base + (idx << shift)` cannot wrap).
// Only runs in guardMode; when f.HasAnyCall or OpMemGrow is present, requires
// every path from domBlk to the use block (including loop backedges) to be free
// of calls and memory.grow so X26 never moves while hostBase is live.
func (f *Func) foldSafeScaledLoads(memBelow4GiB bool) bool {
	if !f.target().AddrModes.HasScaledIndex || len(f.Blocks) < 2 || len(f.Nodes) >= MaxNodes-32 {
		return false
	}
	sMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(sMark)
	// Fast pre-check: record call/memgrow blocks and require at least one candidate load/store in a loop.
	hasCand := false
	hasCallOrGrow := f.HasAnyCall
	var blkHasCall []bool
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			if nd.Op == OpCall || nd.Op == OpCallIndirect || nd.Op == OpMemGrow {
				hasCallOrGrow = true
				if blkHasCall == nil {
					blkHasCall = SlabMake[bool](f.TmpSlab, len(f.Blocks))
				}
				blkHasCall[bid] = true
			}
			if !hasCand && b.LoopDepth > 0 && (nd.Op == OpLoad || nd.Op == OpStore) && (nd.Sub&MemFlagMask) == 0 && nd.Imm32 == 0 &&
				nd.Arg0 != NoVal && int(nd.Arg0) < len(f.Nodes) && f.Nodes[nd.Arg0].Op == OpI32Add {
				an := &f.Nodes[nd.Arg0]
				if (an.Arg0 != NoVal && int(an.Arg0) < len(f.Nodes) && f.Nodes[an.Arg0].Op == OpI32Shl) ||
					(an.Arg1 != NoVal && int(an.Arg1) < len(f.Nodes) && f.Nodes[an.Arg1].Op == OpI32Shl) {
					hasCand = true
				}
			}
		}
	}
	if !hasCand {
		return false
	}
	nBlocks := len(f.Blocks)
	nNodes := len(f.Nodes)
	rpoIdx := SlabMakeNoZero[int](f.TmpSlab, nBlocks)
	for i := range rpoIdx {
		rpoIdx[i] = -1
	}
	for i, bid := range f.RPO {
		rpoIdx[bid] = i
	}
	// Compute immediate dominators (Cooper-Harvey-Kennedy).
	idom := SlabMakeNoZero[int](f.TmpSlab, nBlocks)
	for i := range idom {
		idom[i] = -1
	}
	idom[f.RPO[0]] = 0
	intersect := func(a, b int) int {
		for a != b {
			for a > b {
				a = idom[f.RPO[a]]
			}
			for b > a {
				b = idom[f.RPO[b]]
			}
		}
		return a
	}
	for changed := true; changed; {
		changed = false
		for ri := 1; ri < len(f.RPO); ri++ {
			bid := f.RPO[ri]
			newIdom := -1
			for _, p := range f.Blocks[bid].Preds {
				pr := rpoIdx[p]
				if pr < 0 || idom[p] < 0 {
					continue
				}
				if newIdom < 0 {
					newIdom = pr
				} else {
					newIdom = intersect(pr, newIdom)
				}
			}
			if newIdom >= 0 && idom[bid] != newIdom {
				idom[bid] = newIdom
				changed = true
			}
		}
	}

	// For each block, collect max (off + width) of direct loads on each base ValueID
	// using a flat tmpArena-backed linked list per block (zero Go map allocations).
	type hbKey struct{ blk, base uint16 }
	var hostBases map[hbKey]uint16
	type blkEndNode struct {
		base uint16
		next int32
		end  uint64
	}
	blkEndHead := SlabMakeNoZero[int32](f.TmpSlab, nBlocks)
	for i := range blkEndHead {
		blkEndHead[i] = -1
	}
	blkEndPool := SlabCap[blkEndNode](f.TmpSlab, max(64, nNodes/4))
	for _, bid := range f.RPO {
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Arg0 == NoVal {
				continue
			}
			var base uint16
			if (nd.Sub & MemFlagMask) == 0 {
				base = nd.Arg0
			} else if (nd.Sub&MemFlagMask) == MemHostBaseFlag && f.Nodes[nd.Arg0].Op == OpHostBase && f.Nodes[nd.Arg0].Arg0 != NoVal {
				base = f.Nodes[nd.Arg0].Arg0
				if hostBases == nil {
					hostBases = make(map[hbKey]uint16, 4)
				}
				hostBases[hbKey{blk: bid, base: base}] = nd.Arg0
			} else {
				continue
			}
			end := uint64(nd.Imm32) + uint64(MemSizeBytes(nd.Sub&^MemFlagMask))
			found := false
			for idx := blkEndHead[bid]; idx >= 0; idx = blkEndPool[idx].next {
				if blkEndPool[idx].base == base {
					if end > blkEndPool[idx].end {
						blkEndPool[idx].end = end
					}
					found = true
					break
				}
			}
			if !found {
				ni := int32(len(blkEndPool))
				blkEndPool = append(blkEndPool, blkEndNode{base: base, next: blkEndHead[bid], end: end})
				blkEndHead[bid] = ni
			}
		}
	}

	unwrapCopy := func(v uint16) uint16 {
		for hops := 0; hops < 4 && v != NoVal && int(v) < nNodes && f.Nodes[v].Op == OpCopy && f.Nodes[v].Arg0 != NoVal; hops++ {
			v = f.Nodes[v].Arg0
		}
		return v
	}

	// Check whether edge pred -> succ guarantees `val != 0` (walking back through
	// single-predecessor jump preheaders, e.g. created by loop rotation).
	edgeProvesNonZero := func(pred, succ, val uint16) bool {
		val = unwrapCopy(val)
		for hops := 0; hops < 3; hops++ {
			pb := &f.Blocks[pred]
			if pb.Term == TermJump && pb.Succ0 == succ && len(pb.Preds) == 1 {
				succ = pred
				pred = pb.Preds[0]
				continue
			}
			if pb.Term != TermBranch || pb.TermCond == NoVal || int(pb.TermCond) >= nNodes {
				return false
			}
			if unwrapCopy(pb.TermCond) == val && pb.Succ0 == succ {
				return true
			}
			cn := &f.Nodes[pb.TermCond]
			if cn.Dead {
				return false
			}
			switch cn.Op {
			case OpI32Eqz, OpI64Eqz:
				return unwrapCopy(cn.Arg0) == val && pb.Succ1 == succ
			case OpI32Ne, OpI64Ne:
				if unwrapCopy(cn.Arg0) == val && cn.Arg1 != NoVal && f.Nodes[cn.Arg1].Op.IsConst() && f.Nodes[cn.Arg1].Imm64 == 0 {
					return pb.Succ0 == succ
				}
				if unwrapCopy(cn.Arg1) == val && cn.Arg0 != NoVal && f.Nodes[cn.Arg0].Op.IsConst() && f.Nodes[cn.Arg0].Imm64 == 0 {
					return pb.Succ0 == succ
				}
			case OpI32Eq, OpI64Eq:
				if unwrapCopy(cn.Arg0) == val && cn.Arg1 != NoVal && f.Nodes[cn.Arg1].Op.IsConst() && f.Nodes[cn.Arg1].Imm64 == 0 {
					return pb.Succ1 == succ
				}
				if unwrapCopy(cn.Arg1) == val && cn.Arg0 != NoVal && f.Nodes[cn.Arg0].Op.IsConst() && f.Nodes[cn.Arg0].Imm64 == 0 {
					return pb.Succ1 == succ
				}
			}
			return false
		}
		return false
	}

	// Check whether val is provably non-zero at block bid.
	isNonZeroAt := func(bid, val uint16) bool {
		if val == NoVal || int(val) >= nNodes {
			return false
		}
		vn := &f.Nodes[val]
		if vn.Op == OpPhi {
			pblk := vn.Block
			// Only check when bid == pblk or pblk dominates bid (true for SSA defs).
			if len(f.Blocks[pblk].Preds) == 0 {
				return false
			}
			p := &f.Phis[vn.Arg0]
			for k := uint16(0); k < p.InCount; k++ {
				inp := f.PhiInputs[p.InStart+uint32(k)]
				if inp.Pred == NoBlock || rpoIdx[inp.Pred] < 0 {
					continue
				}
				if !edgeProvesNonZero(inp.Pred, pblk, inp.Val) {
					return false
				}
			}
			return true
		}
		// Walk immediate dominators checking if a single-pred entry edge proved val != 0.
		cur := bid
		for steps := 0; steps < 8; steps++ {
			if len(f.Blocks[cur].Preds) == 1 && edgeProvesNonZero(f.Blocks[cur].Preds[0], cur, val) {
				return true
			}
			if cur == f.RPO[0] || idom[cur] < 0 {
				break
			}
			cur = f.RPO[idom[cur]]
		}
		return false
	}

	// Compute provable upper bound on unsigned 32-bit index value at block bid.
	var maxIdxBound func(bid, idx uint16, depth int) (uint64, bool)
	maxIdxBound = func(bid, idx uint16, depth int) (uint64, bool) {
		if depth <= 0 || idx == NoVal || int(idx) >= nNodes {
			return 0, false
		}
		cur := unwrapCopy(idx)
		if f.Nodes[cur].Op == OpI32WrapI64 && f.Nodes[cur].Arg0 != NoVal {
			cur = unwrapCopy(f.Nodes[cur].Arg0)
		}
		nd := &f.Nodes[cur]
		switch nd.Op {
		case OpConstI32:
			return uint64(uint32(nd.Imm64)), true
		case OpConstI64:
			return uint64(uint32(nd.Imm64)), true
		case OpI64Ctz, OpI64Clz:
			if isNonZeroAt(bid, nd.Arg0) {
				return 63, true
			}
			return 64, true
		case OpI32Ctz, OpI32Clz:
			if isNonZeroAt(bid, nd.Arg0) {
				return 31, true
			}
			return 32, true
		case OpI64Popcnt:
			return 64, true
		case OpI32Popcnt:
			return 32, true
		case OpI32And:
			if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
				return uint64(uint32(f.Nodes[nd.Arg1].Imm64)), true
			}
			if nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Op == OpConstI32 {
				return uint64(uint32(f.Nodes[nd.Arg0].Imm64)), true
			}
		case OpI64And:
			if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 {
				return uint64(uint32(f.Nodes[nd.Arg1].Imm64)), true
			}
			if nd.Arg0 != NoVal && f.Nodes[nd.Arg0].Op == OpConstI64 {
				return uint64(uint32(f.Nodes[nd.Arg0].Imm64)), true
			}
		case OpI32ShrU:
			if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
				s := uint32(f.Nodes[nd.Arg1].Imm64) & 31
				if s >= 1 {
					return (uint64(1) << (32 - s)) - 1, true
				}
			}
		case OpI64ShrU:
			if nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 {
				s := uint32(f.Nodes[nd.Arg1].Imm64) & 63
				if s >= 33 {
					return (uint64(1) << (64 - s)) - 1, true
				}
			}
		case OpLoad:
			switch nd.Sub &^ MemFlagMask {
			case MemI8U:
				return 0xFF, true
			case MemI16U:
				return 0xFFFF, true
			}
		case OpSelect:
			b0, ok0 := maxIdxBound(bid, nd.Arg0, depth-1)
			b1, ok1 := maxIdxBound(bid, nd.Arg1, depth-1)
			if ok0 && ok1 {
				if b1 > b0 {
					return b1, true
				}
				return b0, true
			}
		}
		return 0, false
	}

	// Track materialized OpHostBase(base) per (domBlk, base) so we reuse one per chunk.
	getOrInsertHostBase := func(domBlk, base uint16) uint16 {
		k := hbKey{blk: domBlk, base: base}
		if hid, ok := hostBases[k]; ok {
			return hid
		}
		// Insert OpHostBase(base) right after base's def if in domBlk, else at start of domBlk.
		hid := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{
			Op:       OpHostBase,
			Typ:      MtI64,
			Arg0:     base,
			Block:    domBlk,
			PhysReg:  RegNone,
			HomeSlot: NoSlot,
		})
		db := &f.Blocks[domBlk]
		insIdx := 0
		if f.Nodes[base].Block == domBlk && f.Nodes[base].Op != OpPhi && f.Nodes[base].Op != OpParam {
			for i, nid := range db.Nodes {
				if nid == base {
					insIdx = i + 1
					break
				}
			}
		}
		db.Nodes = append(db.Nodes, 0)
		copy(db.Nodes[insIdx+1:], db.Nodes[insIdx:])
		db.Nodes[insIdx] = hid
		if hostBases == nil {
			hostBases = make(map[hbKey]uint16, 4)
		}
		hostBases[k] = hid
		return hid
	}

	var bfsSeen []uint32
	var bfsEpoch uint32
	var bfsQueue []uint16
	noCallBetween := func(domBlk, useBlk uint16) bool {
		if !hasCallOrGrow {
			return true
		}
		if blkHasCall != nil && (blkHasCall[domBlk] || blkHasCall[useBlk]) {
			return false
		}
		if bfsSeen == nil {
			bfsSeen = SlabMake[uint32](f.TmpSlab, nBlocks)
		}
		bfsEpoch++
		bfsSeen[useBlk] = bfsEpoch
		bfsQueue = append(bfsQueue[:0], useBlk)
		for head := 0; head < len(bfsQueue); head++ {
			v := bfsQueue[head]
			for _, p := range f.Blocks[v].Preds {
				if p == domBlk || rpoIdx[p] < 0 || bfsSeen[p] == bfsEpoch {
					continue
				}
				if blkHasCall != nil && blkHasCall[p] {
					return false
				}
				bfsSeen[p] = bfsEpoch
				bfsQueue = append(bfsQueue, p)
			}
		}
		return true
	}

	changed := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.LoopDepth == 0 || (blkHasCall != nil && blkHasCall[bid]) {
			continue
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || (nd.Sub&MemFlagMask) != 0 || nd.Imm32 != 0 || nd.Arg0 == NoVal || int(nd.Arg0) >= nNodes {
				continue
			}
			if len(f.Nodes) >= MaxNodes-8 {
				break
			}
			sz := MemSizeBytes(nd.Sub &^ MemFlagMask)
			isAMD64 := f.target().Arch == ArchAMD64
			var fixedShift uint64
			if !isAMD64 {
				switch sz {
				case 1:
					fixedShift = 0
				case 2:
					fixedShift = 1
				case 4:
					fixedShift = 2
				case 8:
					fixedShift = 3
				default:
					continue
				}
			}
			an := &f.Nodes[nd.Arg0]
			if an.Dead || an.Op != OpI32Add || an.Arg0 == NoVal || an.Arg1 == NoVal {
				continue
			}
			matchShl := func(v uint16) (uint16, uint64, bool) {
				if v == NoVal || int(v) >= nNodes {
					return 0, 0, false
				}
				sn := &f.Nodes[v]
				if sn.Dead {
					return 0, 0, false
				}
				if sn.Op == OpI32Shl && sn.Arg1 != NoVal && f.Nodes[sn.Arg1].Op == OpConstI32 {
					sh := f.Nodes[sn.Arg1].Imm64 & 31
					if ((isAMD64 && sh >= 1 && sh <= 3) || (!isAMD64 && sh == fixedShift && fixedShift > 0)) && sn.Arg0 != NoVal && !f.Nodes[sn.Arg0].Op.IsConst() && (!isAMD64 || f.Nodes[sn.Arg0].Typ == MtI32) {
						return sn.Arg0, sh, true
					}
				}
				if !isAMD64 && sn.Op == OpI32WrapI64 && sn.Arg0 != NoVal && int(sn.Arg0) < nNodes {
					sh64 := &f.Nodes[sn.Arg0]
					if !sh64.Dead && sh64.Op == OpI64Shl && sh64.Arg1 != NoVal && f.Nodes[sh64.Arg1].Op == OpConstI64 {
						sh := sh64.Arg1
						shAmt := f.Nodes[sh].Imm64 & 63
						if shAmt == fixedShift && fixedShift > 0 && sh64.Arg0 != NoVal && !f.Nodes[sh64.Arg0].Op.IsConst() {
							return sh64.Arg0, shAmt, true
						}
					}
				}
				if (!isAMD64 && fixedShift == 0) || isAMD64 {
					if !sn.Op.IsConst() && (!isAMD64 || sn.Typ == MtI32) {
						return v, 0, true
					}
				}
				return 0, 0, false
			}
			tryBaseIdx := func(base, idx uint16, shift uint64) (uint16, bool) {
				if f.Nodes[base].Op.IsConst() {
					return NoBlock, false
				}
				maxIdx, okBound := maxIdxBound(bid, idx, 3)
				if !okBound || maxIdx > 0x1FFFFFFF {
					return NoBlock, false
				}
				maxByteOff := maxIdx << shift
				needEnd := maxByteOff + uint64(sz)
				cur := bid
				for steps := 0; steps < 16; steps++ {
					if cur == f.RPO[0] || idom[cur] < 0 {
						break
					}
					cur = f.RPO[idom[cur]]
					for ei := blkEndHead[cur]; ei >= 0; ei = blkEndPool[ei].next {
						if blkEndPool[ei].base == base {
							domEnd := blkEndPool[ei].end
							if domEnd >= needEnd && (maxByteOff < domEnd || memBelow4GiB) && noCallBetween(cur, bid) {
								return cur, true
							}
							break
						}
					}
				}
				return NoBlock, false
			}
			var base, idx, domBlk uint16 = NoVal, NoVal, NoBlock
			var shift uint64
			if iv, sh, ok := matchShl(an.Arg1); ok {
				if db, okD := tryBaseIdx(an.Arg0, iv, sh); okD {
					base, idx, shift, domBlk = an.Arg0, iv, sh, db
				}
			}
			if domBlk == NoBlock {
				if iv, sh, ok := matchShl(an.Arg0); ok {
					if db, okD := tryBaseIdx(an.Arg1, iv, sh); okD {
						base, idx, shift, domBlk = an.Arg1, iv, sh, db
					}
				}
			}
			if domBlk == NoBlock {
				continue
			}
			hbID := getOrInsertHostBase(domBlk, base)
			nd = &f.Nodes[nid]
			nd.Arg0 = idx
			nd.Arg2 = hbID
			if shift > 0 {
				if f.target().Arch == ArchAMD64 {
					nd.Sub |= MemConstBaseFlag
					nd.SetMemScale(uint8(shift))
				} else {
					nd.Sub |= MemConstBaseFlag | MemScaledIdxFlag
				}
			} else {
				nd.Sub |= MemConstBaseFlag
			}
			// Reuse hbID on domBlk's own direct loads on base that appear after hbID
			// and have an ARM64-encodable offset so domBlk avoids a duplicate address add.
			seenHB := false
			for _, dnid := range f.Blocks[domBlk].Nodes {
				if dnid == hbID {
					seenHB = true
					continue
				}
				if !seenHB {
					continue
				}
				dn := &f.Nodes[dnid]
				if !dn.Dead && dn.Op == OpLoad && (dn.Sub&MemFlagMask) == 0 && dn.Arg0 == base && f.target().OffEncodable(dn.Sub, dn.Imm32) {
					dn.Arg0 = hbID
					dn.Sub |= MemHostBaseFlag
				}
			}
			changed = true
		}
	}
	return changed
}

// sinkColdExitPureNodes sinks pure, non-trapping nodes inside a loop block whose
// ONLY uses lie inside a single dedicated loop-exit successor block E
// (len(E.Preds) == 1 && (E.LoopDepth < b.LoopDepth || E returns)). Removing
// exit-only arithmetic from hot inner loops before unrolling cuts loop body
// instructions and register pressure.
