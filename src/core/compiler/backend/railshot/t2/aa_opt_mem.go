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

func (f *Func) irKnownLZ32(v uint16) int {
	return f.irKnownLZ32Depth(v, 0)
}

// KnownMaxU64 returns a sound static upper bound on the unsigned value of SSA
// node v (for both i32 zero-extended and i64 values), using overflow-checked
// interval arithmetic up to depth. Used by ARM64/AMD64 Memory64 emitters to
// elide bounds checks when maxAddr + offset + size <= mem64MinBytes.
func (f *Func) KnownMaxU64(v uint16, depth int) (uint64, bool) {
	if depth < 0 || v == NoVal || int(v) >= len(f.Nodes) {
		return 0, false
	}
	nd := &f.Nodes[v]
	if nd.Dead {
		return 0, false
	}
	switch nd.Op {
	case OpCopy:
		return f.KnownMaxU64(nd.Arg0, depth-1)
	case OpConstI64:
		return nd.Imm64, true
	case OpConstI32:
		return uint64(uint32(nd.Imm64)), true
	case OpLoad, OpGCV6StructGet, OpGCV6ArrayLoad:
		switch nd.Sub &^ MemFlagMask {
		case MemI8U:
			return 0xFF, true
		case MemI16U:
			return 0xFFFF, true
		case MemI32U:
			return 0xFFFF_FFFF, true
		}
	case OpI64And:
		m0, ok0 := f.KnownMaxU64(nd.Arg0, depth-1)
		m1, ok1 := f.KnownMaxU64(nd.Arg1, depth-1)
		if ok0 && ok1 {
			if m0 < m1 {
				return m0, true
			}
			return m1, true
		}
		if ok0 {
			return m0, true
		}
		if ok1 {
			return m1, true
		}
	case OpI32And:
		m0, ok0 := f.KnownMaxU64(nd.Arg0, depth-1)
		m1, ok1 := f.KnownMaxU64(nd.Arg1, depth-1)
		if ok0 {
			m0 &= 0xFFFF_FFFF
		}
		if ok1 {
			m1 &= 0xFFFF_FFFF
		}
		if ok0 && ok1 {
			if m0 < m1 {
				return m0, true
			}
			return m1, true
		}
		if ok0 {
			return m0, true
		}
		if ok1 {
			return m1, true
		}
	case OpI64ShrU:
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI64 {
			sh := uint(f.Nodes[nd.Arg1].Imm64 & 63)
			if m0, ok0 := f.KnownMaxU64(nd.Arg0, depth-1); ok0 {
				return m0 >> sh, true
			}
			return ^uint64(0) >> sh, true
		}
	case OpI32ShrU:
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI32 {
			sh := uint(f.Nodes[nd.Arg1].Imm64 & 31)
			if m0, ok0 := f.KnownMaxU64(nd.Arg0, depth-1); ok0 {
				return (m0 & 0xFFFF_FFFF) >> sh, true
			}
			return uint64(uint32(0xFFFF_FFFF) >> sh), true
		}
	case OpI64Shl:
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI64 {
			sh := uint(f.Nodes[nd.Arg1].Imm64 & 63)
			if m0, ok0 := f.KnownMaxU64(nd.Arg0, depth-1); ok0 {
				if sh == 0 || m0 <= (^uint64(0)>>sh) {
					return m0 << sh, true
				}
			}
		}
	case OpI32Shl:
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI32 {
			sh := uint(f.Nodes[nd.Arg1].Imm64 & 31)
			if m0, ok0 := f.KnownMaxU64(nd.Arg0, depth-1); ok0 {
				m0 &= 0xFFFF_FFFF
				if sh == 0 || m0 <= uint64(uint32(0xFFFF_FFFF)>>sh) {
					return m0 << sh, true
				}
			}
		}
	case OpI64Add:
		if m0, ok0 := f.KnownMaxU64(nd.Arg0, depth-1); ok0 {
			if m1, ok1 := f.KnownMaxU64(nd.Arg1, depth-1); ok1 {
				if sum, carry := bits.Add64(m0, m1, 0); carry == 0 {
					return sum, true
				}
			}
		}
	case OpI32Add:
		if m0, ok0 := f.KnownMaxU64(nd.Arg0, depth-1); ok0 {
			if m1, ok1 := f.KnownMaxU64(nd.Arg1, depth-1); ok1 {
				sum := (m0 & 0xFFFF_FFFF) + (m1 & 0xFFFF_FFFF)
				if sum <= 0xFFFF_FFFF {
					return sum, true
				}
			}
		}
	case OpI64Or, OpI64Xor:
		if m0, ok0 := f.KnownMaxU64(nd.Arg0, depth-1); ok0 {
			if m1, ok1 := f.KnownMaxU64(nd.Arg1, depth-1); ok1 {
				l := bits.Len64(m0 | m1)
				if l == 0 {
					return 0, true
				}
				if l < 64 {
					return (uint64(1) << uint(l)) - 1, true
				}
			}
		}
	case OpI32Or, OpI32Xor:
		if m0, ok0 := f.KnownMaxU64(nd.Arg0, depth-1); ok0 {
			if m1, ok1 := f.KnownMaxU64(nd.Arg1, depth-1); ok1 {
				l := bits.Len32(uint32(m0) | uint32(m1))
				if l == 0 {
					return 0, true
				}
				return (uint64(1) << uint(l)) - 1, true
			}
		}
	case OpI64Mul:
		if m0, ok0 := f.KnownMaxU64(nd.Arg0, depth-1); ok0 {
			if m1, ok1 := f.KnownMaxU64(nd.Arg1, depth-1); ok1 {
				if hi, lo := bits.Mul64(m0, m1); hi == 0 {
					return lo, true
				}
			}
		}
	case OpI64RemU:
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI64 && f.Nodes[nd.Arg1].Imm64 > 0 {
			return f.Nodes[nd.Arg1].Imm64 - 1, true
		}
	case OpI32RemU:
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI32 && uint32(f.Nodes[nd.Arg1].Imm64) > 0 {
			return uint64(uint32(f.Nodes[nd.Arg1].Imm64) - 1), true
		}
	case OpI64DivU:
		if nd.Arg1 != NoVal && int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpConstI64 && f.Nodes[nd.Arg1].Imm64 > 0 {
			d := f.Nodes[nd.Arg1].Imm64
			if m0, ok0 := f.KnownMaxU64(nd.Arg0, depth-1); ok0 {
				return m0 / d, true
			}
			return ^uint64(0) / d, true
		}
	case OpI64ExtendI32U:
		if m0, ok0 := f.KnownMaxU64(nd.Arg0, depth-1); ok0 {
			return m0 & 0xFFFF_FFFF, true
		}
		return 0xFFFF_FFFF, true
	case OpSelect:
		if nd.Typ == MtI64 || nd.Typ == MtI32 {
			if m0, ok0 := f.KnownMaxU64(nd.Arg0, depth-1); ok0 {
				if m1, ok1 := f.KnownMaxU64(nd.Arg1, depth-1); ok1 {
					if m0 > m1 {
						return m0, true
					}
					return m1, true
				}
			}
		}
	}
	return 0, false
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
	case OpCall:
		if nd.Sub == 0 && int(nd.Imm32) < len(f.CalleeReturnFacts) {
			rf := f.CalleeReturnFacts[nd.Imm32]
			if rf.Flags&analysis.ReturnFactKnownBits != 0 {
				return bits.LeadingZeros32(^uint32(rf.KnownZero))
			}
			if rf.Flags&analysis.ReturnFactNonNegI32 != 0 {
				return 1
			}
		}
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
			} else {
				lz0 := f.irKnownLZ32Depth(nd.Arg0, depth+1)
				lz1 := f.irKnownLZ32Depth(nd.Arg1, depth+1)
				if lz0 >= 2 && lz1 >= 2 {
					sum := (uint64(0xFFFF_FFFF) >> uint(lz0)) + (uint64(0xFFFF_FFFF) >> uint(lz1))
					if sum <= 0xFFFF_FFFF {
						return bits.LeadingZeros32(uint32(sum))
					}
				}
			}
		}
	case OpI32Mul:
		if depth < 3 && nd.Arg0 != NoVal && nd.Arg1 != NoVal && int(nd.Arg0) < len(f.Nodes) && int(nd.Arg1) < len(f.Nodes) {
			var x uint16
			var c uint32
			ok := false
			if f.Nodes[nd.Arg1].Op == OpConstI32 {
				x, c, ok = nd.Arg0, uint32(f.Nodes[nd.Arg1].Imm64), true
			} else if f.Nodes[nd.Arg0].Op == OpConstI32 {
				x, c, ok = nd.Arg1, uint32(f.Nodes[nd.Arg0].Imm64), true
			}
			if ok && c > 0 {
				if lz := f.irKnownLZ32Depth(x, depth+1); lz >= 2 {
					prod := (uint64(0xFFFF_FFFF) >> uint(lz)) * uint64(c)
					if prod <= 0xFFFF_FFFF {
						return bits.LeadingZeros32(uint32(prod))
					}
				}
			}
		}
	case OpI32Or, OpI32Xor:
		if depth < 3 {
			lz0 := f.irKnownLZ32Depth(nd.Arg0, depth+1)
			if lz0 > 0 {
				lz1 := f.irKnownLZ32Depth(nd.Arg1, depth+1)
				if lz1 < lz0 {
					return lz1
				}
				return lz0
			}
		}
	case OpSelect:
		if depth < 3 {
			lz0 := f.irKnownLZ32Depth(nd.Arg0, depth+1)
			if lz0 > 0 {
				lz1 := f.irKnownLZ32Depth(nd.Arg1, depth+1)
				if lz1 < lz0 {
					return lz1
				}
				return lz0
			}
		}
	case OpPhi:
		if lz := f.irKnownLZ32CountedPhi(v); lz > 0 {
			return lz
		}
		if depth < 2 && int(nd.Arg0) < len(f.Phis) {
			pd := &f.Phis[nd.Arg0]
			if pd.InCount >= 2 && pd.InCount <= 4 && int(pd.Block) < len(f.Blocks) && !f.Blocks[pd.Block].IsLoopHdr {
				minLZ := 32
				for k := uint16(0); k < pd.InCount; k++ {
					iv := f.PhiInputs[pd.InStart+uint32(k)].Val
					if iv == v {
						minLZ = 0
						break
					}
					lz := f.irKnownLZ32Depth(iv, depth+1)
					if lz < minLZ {
						minLZ = lz
						if minLZ == 0 {
							break
						}
					}
				}
				return minLZ
			}
		}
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
	// Also match count-down loop Phis: phi(initC, phi - step) where initC >= 0,
	// step > 0, and latch guarantees loop stops before underflow (backV >s 0,
	// backV >=s 0, phi >s 0, or backV != 0 with initC % step == 0) -> 0 <= phi <= initC.
	matchDownStep := func(v uint16) (uint32, bool) {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return 0, false
		}
		sn := &f.Nodes[v]
		if sn.Op == OpI32Sub && sn.Arg0 == phiID && sn.Arg1 != NoVal && f.Nodes[sn.Arg1].Op == OpConstI32 {
			st := int32(f.Nodes[sn.Arg1].Imm64)
			if st > 0 && st <= 0x10000 {
				return uint32(st), true
			}
		} else if sn.Op == OpI32Add && sn.Arg0 != NoVal && sn.Arg1 != NoVal {
			var cArg uint16 = NoVal
			if sn.Arg0 == phiID {
				cArg = sn.Arg1
			} else if sn.Arg1 == phiID {
				cArg = sn.Arg0
			}
			if cArg != NoVal && f.Nodes[cArg].Op == OpConstI32 {
				st := int32(f.Nodes[cArg].Imm64)
				if st < 0 && st >= -0x10000 {
					return uint32(-st), true
				}
			}
		}
		return 0, false
	}
	if st, ok := matchStep(in1.Val); ok {
		extV, backPred, backV, step = in0.Val, in1.Pred, in1.Val, st
	} else if st, ok := matchStep(in0.Val); ok {
		extV, backPred, backV, step = in1.Val, in0.Pred, in0.Val, st
	} else if dst, ok := matchDownStep(in1.Val); ok {
		extV, backPred, backV, step = in0.Val, in1.Pred, in1.Val, dst
		goto checkDown
	} else if dst, ok := matchDownStep(in0.Val); ok {
		extV, backPred, backV, step = in1.Val, in0.Pred, in0.Val, dst
		goto checkDown
	} else {
		return 0
	}
	goto checkUp

checkDown:
	if extV == NoVal || int(extV) >= len(f.Nodes) || int(backPred) >= len(f.Blocks) {
		return 0
	}
	{
		lzInit := f.irKnownLZ32Depth(extV, 2)
		isConstInit := f.Nodes[extV].Op == OpConstI32
		initC := uint32(0)
		if isConstInit {
			initC = uint32(f.Nodes[extV].Imm64)
			lzInit = bits.LeadingZeros32(initC)
		}
		if lzInit < 1 {
			return 0
		}
		backBlk := &f.Blocks[backPred]
		if backBlk.Term == TermBranch && backBlk.TermCond != NoVal && int(backBlk.TermCond) < len(f.Nodes) &&
			(backBlk.Succ0 == hdrID || backBlk.Succ1 == hdrID) {
			stayTrue := backBlk.Succ0 == hdrID
			cnd := &f.Nodes[backBlk.TermCond]
			if backBlk.TermCond == backV && stayTrue && isConstInit && initC > 0 && initC%step == 0 {
				return lzInit
			}
			if cnd.Op == OpI32Eqz && cnd.Arg0 == backV && !stayTrue && isConstInit && initC > 0 && initC%step == 0 {
				return lzInit
			}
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
			if rhs != NoVal && int(rhs) < len(f.Nodes) && f.Nodes[rhs].Op == OpConstI32 {
				limC := int32(f.Nodes[rhs].Imm64)
				if lhs == backV {
					if (op == OpI32GtS && limC >= -1) || (op == OpI32GeS && limC >= 0) ||
						(op == OpI32GtU && uint32(limC) == 0 && step == 1) ||
						(op == OpI32Ne && limC == 0 && isConstInit && initC > 0 && initC%step == 0) {
						return lzInit
					}
				} else if lhs == phiID {
					if (op == OpI32GtS && limC >= int32(step)-1) || (op == OpI32GeS && limC >= int32(step)) {
						return lzInit
					}
				}
			}
		}
		return 0
	}

checkUp:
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
			} else if op == OpI32LtU || op == OpI32LeU {
				if lzR := f.irKnownLZ32Depth(rhs, 2); lzR >= 1 {
					lzI := bits.LeadingZeros32(initC)
					if lzI < lzR {
						return lzI
					}
					return lzR
				}
			} else if op == OpI32LtS && (step == 1 || f.irKnownLZ32Depth(rhs, 2) >= 2) && uint64(initC)+uint64(step) <= 0x7FFF_FFFF {
				lzR := f.irKnownLZ32Depth(rhs, 2)
				if lzR < 1 {
					lzR = 1 // step==1 and signed backV < rhs guarantees phi <= 0x7FFF_FFFE (0x7FFF_FFFF < rhs is always false)
				}
				lzI := bits.LeadingZeros32(initC)
				if lzI < lzR {
					return lzI
				}
				return lzR
			} else if op == OpI32LeS && uint64(initC)+uint64(step) <= 0x7FFF_FFFF {
				if lzR := f.irKnownLZ32Depth(rhs, 2); lzR >= 2 {
					lzI := bits.LeadingZeros32(initC)
					if lzI < lzR {
						return lzI
					}
					return lzR
				}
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
	case OpCall:
		if nd.Sub == 0 && int(nd.Imm32) < len(f.CalleeReturnFacts) {
			rf := f.CalleeReturnFacts[nd.Imm32]
			if rf.Flags&analysis.ReturnFactKnownBits != 0 {
				return bits.TrailingZeros32(^uint32(rf.KnownZero))
			}
		}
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
// canonicalizeStackFrameSubOffsets rewrites shadow-stack frame slot addresses
// `i32.sub(sp, K)` into `i32.add(baseSlot, maxK - K)` when entry block 0
// defines `baseSlot = i32.sub(sp, maxK)` (dereferenced in block 0) and >= 2
// smaller subtractions `i32.sub(sp, K)` (`0 < K < maxK <= 4096`) exist.
// Mathematically exact mod 2^32; collapses N frame-slot pointers into 1 base
// register and unlocks foldSafeAddOffsets, promoteBlockHostBases, and LDP/STP.
func (f *Func) canonicalizeStackFrameSubOffsets() bool {
	if len(f.RPO) == 0 || len(f.Nodes) < 6 || len(f.Nodes) >= MaxNodes-64 {
		return false
	}
	mark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(mark)

	entryID := f.RPO[0]
	entry := &f.Blocks[entryID]
	type subCand struct {
		sp         uint16
		baseID     uint16
		baseIdx    int
		maxK       uint32
		maxAnyK    uint32
		maxAnyID   uint16
		maxAnyInB0 bool
		count      int
		derefCount int
	}
	var cands [4]subCand
	nCands := 0
	// Track which nodes are directly dereferenced (Imm32 == 0) in entry block 0.
	var derefInEntry []bool
	for _, nid := range entry.Nodes {
		nd := &f.Nodes[nid]
		if nd.Dead {
			continue
		}
		if (nd.Op == OpLoad || nd.Op == OpStore) && nd.Sub&MemFlagMask == 0 && nd.Imm32 == 0 && nd.Arg0 != NoVal {
			if derefInEntry == nil {
				derefInEntry = SlabMake[bool](f.TmpSlab, len(f.Nodes))
			}
			if int(nd.Arg0) < len(derefInEntry) {
				derefInEntry[nd.Arg0] = true
			}
		}
	}
	// Helper matching both `OpI32Sub(sp, K)` and `OpI32Add(sp, -K)` with `0 < K <= 4096`.
	matchNegOff := func(nd *Node) (uint16, uint32, bool) {
		if nd.Dead || nd.Arg0 == NoVal || nd.Arg1 == NoVal {
			return NoVal, 0, false
		}
		if nd.Op == OpI32Sub && f.Nodes[nd.Arg1].Op == OpConstI32 && !f.Nodes[nd.Arg0].Op.IsConst() {
			k := uint32(f.Nodes[nd.Arg1].Imm64)
			if k > 0 && k <= 4096 {
				return nd.Arg0, k, true
			}
		} else if nd.Op == OpI32Add {
			if f.Nodes[nd.Arg1].Op == OpConstI32 && !f.Nodes[nd.Arg0].Op.IsConst() {
				if sc := int32(f.Nodes[nd.Arg1].Imm64); sc < 0 && -int64(sc) <= 4096 {
					return nd.Arg0, uint32(-int64(sc)), true
				}
			} else if f.Nodes[nd.Arg0].Op == OpConstI32 && !f.Nodes[nd.Arg1].Op.IsConst() {
				if sc := int32(f.Nodes[nd.Arg0].Imm64); sc < 0 && -int64(sc) <= 4096 {
					return nd.Arg1, uint32(-int64(sc)), true
				}
			}
		}
		return NoVal, 0, false
	}

	// Scan ALL blocks for `sub(sp, K)` / `add(sp, -K)` where `sp` is defined in
	// entry block 0 (e.g. shadow stack pointer `global.get 0`) and `0 < K <= 4096`.
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for idx, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			sp, k, ok := matchNegOff(nd)
			if !ok || f.Nodes[sp].Block != entryID {
				continue
			}
			ci := -1
			for i := 0; i < nCands; i++ {
				if cands[i].sp == sp {
					ci = i
					break
				}
			}
			if ci < 0 {
				if nCands >= len(cands) {
					continue
				}
				ci = nCands
				nCands++
				cands[ci] = subCand{sp: sp, baseID: NoVal, maxAnyID: NoVal}
			}
			cands[ci].count++
			if bid == entryID && derefInEntry != nil && int(nid) < len(derefInEntry) && derefInEntry[nid] {
				cands[ci].derefCount++
				if k > cands[ci].maxK {
					cands[ci].maxK = k
					cands[ci].baseID = nid
					cands[ci].baseIdx = idx
				}
			}
			if k > cands[ci].maxAnyK || (k == cands[ci].maxAnyK && bid == entryID && !cands[ci].maxAnyInB0) {
				cands[ci].maxAnyK = k
				cands[ci].maxAnyID = nid
				cands[ci].maxAnyInB0 = bid == entryID
			}
		}
	}
	if nCands > 0 {
		// For each sp with >= 3 subtractions:
		// - Prefer largest entry-dereferenced sub(sp, K) if it covers >= 3 subtractions
		//   (proves base < memSize so foldSafeAddOffsets can fold [base, #diff] directly).
		// - Otherwise materialize/reuse base = sub(sp, maxAnyK) in entry block 0 right
		//   after sp is defined, freeing N-1 GP registers from holding N separate `sp - K_i`.
		validCands := 0
		for ci := 0; ci < nCands; ci++ {
			c := &cands[ci]
			if c.count < 3 {
				c.maxK = 0
				continue
			}
			if c.baseID != NoVal && c.maxK > 0 {
				covered := 0
				for _, bid := range f.RPO {
					for _, nid := range f.Blocks[bid].Nodes {
						if sp, k, ok := matchNegOff(&f.Nodes[nid]); ok && sp == c.sp && k <= c.maxK {
							covered++
						}
					}
				}
				if covered >= 3 {
					validCands++
					continue
				}
			}
			// Fallback: use maxAnyK (place base = sub(sp, maxAnyK) in entry block 0).
			if c.maxAnyK == 0 || len(f.Nodes) >= MaxNodes-8 {
				c.maxK = 0
				continue
			}
			if c.maxAnyInB0 {
				c.maxK = c.maxAnyK
				c.baseID = c.maxAnyID
				for idx, nid := range entry.Nodes {
					if nid == c.baseID {
						c.baseIdx = idx
						break
					}
				}
				validCands++
				continue
			}
			// Insert cMaxK and base = sub(sp, cMaxK) immediately after sp in entry.Nodes.
			spPos := -1
			if f.Nodes[c.sp].Op == OpParam {
				spPos = -1
			} else {
				for idx, nid := range entry.Nodes {
					if nid == c.sp {
						spPos = idx
						break
					}
				}
				if spPos < 0 {
					c.maxK = 0
					continue
				}
			}
			cMaxID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
				Op: OpConstI32, Typ: MtI32, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
				Imm64: uint64(c.maxAnyK), Block: entryID, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
			})
			baseID := uint16(len(f.Nodes))
			f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
				Op: OpI32Sub, Typ: MtI32, Arg0: c.sp, Arg1: cMaxID, Arg2: NoVal,
				Block: entryID, PhysReg: RegNone, HomeSlot: NoSlot,
			})
			ins := spPos + 1
			entry.Nodes = SlabAppendOne(f.Slab, entry.Nodes, 0)
			entry.Nodes = SlabAppendOne(f.Slab, entry.Nodes, 0)
			copy(entry.Nodes[ins+2:], entry.Nodes[ins:])
			entry.Nodes[ins] = cMaxID
			entry.Nodes[ins+1] = baseID
			c.maxK = c.maxAnyK
			c.baseID = baseID
			c.baseIdx = ins + 1
			validCands++
		}
		if validCands > 0 {
			changed := false
			for _, bid := range f.RPO {
				b := &f.Blocks[bid]
				var newNodes []uint16
				for idx, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if sp, k, ok := matchNegOff(nd); ok && len(f.Nodes) < MaxNodes-4 {
						for ci := 0; ci < nCands; ci++ {
							c := &cands[ci]
							if c.maxK == 0 || sp != c.sp || nid == c.baseID || k == 0 || k > c.maxK {
								continue
							}
							// In entry block 0, only rewrite nodes appearing after c.baseID.
							if bid == entryID && idx <= c.baseIdx {
								continue
							}
							diff := c.maxK - k
							if diff == 0 {
								nd.Op = OpCopy
								nd.Arg0 = c.baseID
								nd.Arg1 = NoVal
							} else {
								if newNodes == nil {
									newNodes = SlabCap[uint16](f.Slab, len(b.Nodes)+8)
									newNodes = append(newNodes, b.Nodes[:idx]...)
								}
								cID := uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
									Op: OpConstI32, Typ: MtI32, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
									Imm64: uint64(diff), Block: bid, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
								})
								newNodes = SlabAppendOne(f.Slab, newNodes, cID)
								nd = &f.Nodes[nid]
								nd.Op = OpI32Add
								nd.Arg0 = c.baseID
								nd.Arg1 = cID
							}
							changed = true
							break
						}
					}
					if newNodes != nil {
						newNodes = SlabAppendOne(f.Slab, newNodes, nid)
					}
				}
				if newNodes != nil {
					b.Nodes = newNodes
				}
			}
			if changed {
				return true
			}
		}
	}

	// Positive-offset rebasing: when an entry-block base pointer p (e.g. shadow
	// stack frame `sp' = sp - 64` or struct pointer) is NOT dereferenced at +0,
	// but `baseID = add(p, minK)` IS dereferenced in entry block 0 (0 < minK <= 4096)
	// and >= 2 other `add(p, K)` with `minK < K <= minK + 4096` exist, rebase
	// `add(p, K)` -> `add(baseID, K - minK)` (exact algebraic identity mod 2^32!).
	// That lets foldSafeAddOffsets fold `K - minK` straight into load/store Imm32,
	// frees all dead address registers, and unlocks OpHostBase + LDP/STP.
	if derefInEntry == nil {
		return false
	}
	matchPosOff := func(nd *Node) (uint16, uint32, bool) {
		if nd.Dead || nd.Op != OpI32Add || nd.Arg0 == NoVal || nd.Arg1 == NoVal {
			return NoVal, 0, false
		}
		if f.Nodes[nd.Arg1].Op == OpConstI32 && !f.Nodes[nd.Arg0].Op.IsConst() {
			k := uint32(f.Nodes[nd.Arg1].Imm64)
			if k > 0 && k <= 4096 {
				return nd.Arg0, k, true
			}
		} else if f.Nodes[nd.Arg0].Op == OpConstI32 && !f.Nodes[nd.Arg1].Op.IsConst() {
			k := uint32(f.Nodes[nd.Arg0].Imm64)
			if k > 0 && k <= 4096 {
				return nd.Arg1, k, true
			}
		}
		return NoVal, 0, false
	}
	type posCand struct {
		p       uint16
		baseID  uint16
		baseIdx int
		minK    uint32
		count   int
	}
	var pcands [4]posCand
	nPC := 0
	for idx, nid := range entry.Nodes {
		if int(nid) >= len(derefInEntry) || !derefInEntry[nid] {
			continue
		}
		p, k, ok := matchPosOff(&f.Nodes[nid])
		if !ok || f.Nodes[p].Block != entryID || (int(p) < len(derefInEntry) && derefInEntry[p]) {
			continue
		}
		ci := -1
		for i := 0; i < nPC; i++ {
			if pcands[i].p == p {
				ci = i
				break
			}
		}
		if ci < 0 {
			if nPC >= len(pcands) {
				continue
			}
			pcands[nPC] = posCand{p: p, baseID: nid, baseIdx: idx, minK: k}
			nPC++
		} else if k < pcands[ci].minK {
			pcands[ci].minK = k
			pcands[ci].baseID = nid
			pcands[ci].baseIdx = idx
		}
	}
	if nPC == 0 {
		return false
	}
	validPC := 0
	for _, bid := range f.RPO {
		for _, nid := range f.Blocks[bid].Nodes {
			if p, k, ok := matchPosOff(&f.Nodes[nid]); ok {
				for ci := 0; ci < nPC; ci++ {
					if pcands[ci].p == p && k > pcands[ci].minK && k-pcands[ci].minK <= 4096 {
						pcands[ci].count++
						break
					}
				}
			}
		}
	}
	for ci := 0; ci < nPC; ci++ {
		if pcands[ci].count >= 2 {
			validPC++
		} else {
			pcands[ci].baseID = NoVal
		}
	}
	if validPC == 0 {
		return false
	}
	pChanged := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		var newNodes []uint16
		for idx, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if p, k, ok := matchPosOff(nd); ok && len(f.Nodes) < MaxNodes-4 {
				for ci := 0; ci < nPC; ci++ {
					c := &pcands[ci]
					if c.baseID == NoVal || p != c.p || nid == c.baseID || k <= c.minK || k-c.minK > 4096 {
						continue
					}
					if bid == entryID && idx <= c.baseIdx {
						continue
					}
					diff := k - c.minK
					if newNodes == nil {
						newNodes = SlabCap[uint16](f.Slab, len(b.Nodes)+8)
						newNodes = append(newNodes, b.Nodes[:idx]...)
					}
					cID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpConstI32, Typ: MtI32, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
						Imm64: uint64(diff), Block: bid, PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
					})
					newNodes = SlabAppendOne(f.Slab, newNodes, cID)
					nd = &f.Nodes[nid]
					nd.Op = OpI32Add
					nd.Arg0 = c.baseID
					nd.Arg1 = cID
					pChanged = true
					break
				}
			}
			if newNodes != nil {
				newNodes = SlabAppendOne(f.Slab, newNodes, nid)
			}
		}
		if newNodes != nil {
			b.Nodes = newNodes
		}
	}
	return pChanged
}

func (zc *zColdFunc) foldSafeAddOffsets(guardMode, memBelow4GiB, memBelow2GiB bool) bool {
	f := zc.Func
	if !guardMode || len(f.Blocks) == 0 {
		return false
	}
	fMark := f.TmpSlab.Mark()
	defer f.TmpSlab.Rewind(fMark)
	// Track the highest proven non-trapping access end for each base value across
	// dominating blocks (using idom in RPO order), so a dominating dereference of
	// `base` proves `base < memSize` in all dominated blocks (e.g. shadow-stack
	// frames and struct pointers inside loops).
	nBlocks := len(f.Blocks)
	nNodes := len(f.Nodes)
	var domIn, domOut []int32
	if nBlocks > 1 && nBlocks <= 4096 {
		rpoIdx := SlabMake[int](f.TmpSlab, nBlocks)
		for i := range rpoIdx {
			rpoIdx[i] = -1
		}
		for i, bid := range f.RPO {
			rpoIdx[bid] = i
		}
		domIn, domOut = f.buildDomEuler(rpoIdx)
	}
	var accessedBlk []uint16 // 1-indexed block ID of dominating dereference (0 = none)
	var maxAccessedEnd []uint32
	dominates := func(a, b uint16) bool {
		if a == b {
			return true
		}
		if domIn == nil {
			return false
		}
		return domIn[a] > 0 && domIn[a] <= domIn[b] && domOut[b] <= domOut[a]
	}
	changed := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Sub&MemFlagMask != 0 {
				continue
			}
			addrV := nd.Arg0
			if addrV != NoVal && int(addrV) < nNodes {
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
						allowOff := (newOff <= 0xFFFF && f.target().OffEncodable(nd.Sub, uint32(newOff))) ||
							(b.LoopDepth > 0 && newOff <= 0x7FFF_FFFF && (f.target().AddrModes.HasRegRegDisp || cVal > 4095 || f.Nodes[baseV].Op == OpI32Shl))
						if allowOff {
							noWrap := false
							if cVal < 0x80000000 && f.irKnownLZ32(baseV) >= 1 {
								noWrap = true
							} else if tz := f.irKnownTZ32(baseV, 0); tz >= 32 || (tz >= 1 && cVal < (uint32(1)<<uint(tz))) {
								noWrap = true
							} else if accessedBlk != nil && int(baseV) < len(accessedBlk) && accessedBlk[baseV] != 0 && dominates(accessedBlk[baseV]-1, bid) {
								if (memBelow2GiB && cVal < 0x80000000) || (memBelow4GiB && cVal < 65536) || cVal < maxAccessedEnd[baseV] {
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
					if accessedBlk == nil {
						accessedBlk = SlabMake[uint16](f.TmpSlab, nNodes)
						maxAccessedEnd = SlabMake[uint32](f.TmpSlab, nNodes)
					}
					if int(addrV) < len(accessedBlk) {
						prev := accessedBlk[addrV]
						if prev == 0 || !dominates(prev-1, bid) {
							accessedBlk[addrV] = bid + 1
							maxAccessedEnd[addrV] = uint32(endOff)
						} else if prev-1 == bid && uint32(endOff) > maxAccessedEnd[addrV] {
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
		var loopMemUses [12]int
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
				if f.IsVectorizableLoop(bid) {
					continue
				}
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
								if b.LoopDepth > 0 {
									loopMemUses[pi]++
								}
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
								if b.LoopDepth > 0 {
									loopMemUses[pi]++
								}
							} else if nd.Sub&MemFlagMask == 0 && nd.Imm32 == 0 {
								zeroUses[pi]++
							} else {
								otherUses[pi]++
							}
						}
						if pi := findParam(nd.Arg1); pi >= 0 {
							otherUses[pi]++
						}
					case OpCall, OpCallIndirect, OpTailCall, OpThrow, OpReturn:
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
			for pass := 0; pass < 4 && len(f.Nodes) < MaxNodes-1; pass++ {
				bestI, bestScore := -1, 0
				for i := 0; i < nParams; i++ {
					if promoted[i] != 0 {
						continue
					}
					if (memUses[i] >= 4 && (!f.HasAnyCall || otherUses[i] == 0)) || (f.targetArch() == ArchARM64 && ((memUses[i] >= 6 && memUses[i] >= 2*otherUses[i]) || memUses[i] >= 12)) {
						sc := memUses[i] + 3*loopMemUses[i]
						if sc > bestScore {
							bestScore = sc
							bestI = i
						}
					}
				}
				if bestI < 0 {
					break
				}
				hbID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab,
					f.Nodes, Node{
						Op: OpHostBase, Typ: MtI64, Arg0: paramIDs[bestI], Arg1: NoVal,
						Block: 0, PhysReg: RegNone, HomeSlot: NoSlot,
					})
				promoted[bestI] = hbID
				nProm++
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
				newEntry := SlabCap[uint16](f.Slab, len(entry.Nodes)+nProm)
				var paramHBs [4]uint16
				nParamHBs := 0
				for idx, nid := range entry.Nodes {
					newEntry = SlabAppendOne(f.Slab, newEntry, nid)
					if f.Nodes[nid].Op == OpParam {
						if pi := findParam(nid); pi >= 0 && promoted[pi] != 0 {
							paramHBs[nParamHBs] = promoted[pi]
							nParamHBs++
						}
						if idx == lastParamIdx {
							for k := 0; k < nParamHBs; k++ {
								newEntry = SlabAppendOne(f.Slab, newEntry, paramHBs[k])
							}
						}
					} else if pi := findParam(nid); pi >= 0 && promoted[pi] != 0 {
						newEntry = SlabAppendOne(f.Slab, newEntry, promoted[pi])
					}
				}
				entry.Nodes = newEntry
				// Rewrite all matching offset (and zero-offset) loads/stores across the function.
				for _, bid := range f.RPO {
					if f.IsVectorizableLoop(bid) {
						continue
					}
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
		// 1b. Entry-block OpHostConstBase promotion for repeated non-encodable
		// static data/rodata base offsets (e.g. LLVM 0x100000) used >= 3 times
		// (or >= 4 times when function has calls). Enables single-insn scaled
		// indexing [X_base, W_idx, UXTW #s] in non-loop helper functions too.
		if !f.hasRegRegDisp() && len(f.Nodes) < MaxNodes-4 {
			var cbKeys [32]uint32
			var cbCnts [32]int
			nCB := 0
			for _, bid := range f.RPO {
				if f.IsVectorizableLoop(bid) {
					continue
				}
				b := &f.Blocks[bid]
				w := 1
				if b.LoopDepth > 0 {
					w = 4
				}
				for _, nid := range b.Nodes {
					nd := &f.Nodes[nid]
					if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Sub&MemFlagMask != 0 || nd.Imm32 == 0 {
						continue
					}
					if f.Nodes[nd.Arg0].Op.IsConst() {
						continue
					}
					if f.target().OffEncodable(nd.Sub, nd.Imm32) {
						continue
					}
					found := false
					for ci := 0; ci < nCB; ci++ {
						if cbKeys[ci] == nd.Imm32 {
							cbCnts[ci] += w
							found = true
							break
						}
					}
					if !found && nCB < len(cbKeys) {
						cbKeys[nCB] = nd.Imm32
						cbCnts[nCB] = w
						nCB++
					}
				}
			}
			minUses := 3
			if f.HasAnyCall {
				minUses = 4
			}
			maxPromCB := 2
			if f.targetArch() == ArchARM64 {
				maxPromCB = 4
			}
			var promCBK [4]uint32
			var promCBV [4]uint16
			nPromCB := 0
			for pass := 0; pass < maxPromCB; pass++ {
				bestI, bestC := -1, minUses-1
				for ci := 0; ci < nCB; ci++ {
					if cbCnts[ci] > bestC {
						bestC = cbCnts[ci]
						bestI = ci
					}
				}
				if bestI < 0 || len(f.Nodes) >= MaxNodes-1 {
					break
				}
				cbID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: OpHostConstBase, Typ: MtI64, Arg0: NoVal, Arg1: NoVal, Imm32: cbKeys[bestI],
					Block: 0, PhysReg: RegNone, HomeSlot: NoSlot,
				})
				promCBK[nPromCB] = cbKeys[bestI]
				promCBV[nPromCB] = cbID
				nPromCB++
				cbCnts[bestI] = 0
			}
			if nPromCB > 0 {
				lastParamIdx := -1
				for idx, nid := range entry.Nodes {
					if f.Nodes[nid].Op == OpParam {
						lastParamIdx = idx
					}
				}
				newEntry := SlabCap[uint16](f.Slab, len(entry.Nodes)+nPromCB)
				if lastParamIdx < 0 {
					for k := 0; k < nPromCB; k++ {
						newEntry = SlabAppendOne(f.Slab, newEntry, promCBV[k])
					}
					newEntry = SlabAppendSlice(f.Slab, newEntry, entry.Nodes)
				} else {
					for idx, nid := range entry.Nodes {
						newEntry = SlabAppendOne(f.Slab, newEntry, nid)
						if idx == lastParamIdx {
							for k := 0; k < nPromCB; k++ {
								newEntry = SlabAppendOne(f.Slab, newEntry, promCBV[k])
							}
						}
					}
				}
				entry.Nodes = newEntry
				for _, bid := range f.RPO {
					if f.IsVectorizableLoop(bid) {
						continue
					}
					b := &f.Blocks[bid]
					for _, nid := range b.Nodes {
						nd := &f.Nodes[nid]
						if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Sub&MemFlagMask != 0 || nd.Imm32 == 0 {
							continue
						}
						if f.Nodes[nd.Arg0].Op.IsConst() {
							continue
						}
						for k := 0; k < nPromCB; k++ {
							if promCBK[k] == nd.Imm32 {
								nd.Arg2 = promCBV[k]
								nd.Sub |= MemConstBaseFlag
								break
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
		if f.IsVectorizableLoop(bid) {
			continue
		}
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
					f.Nodes = SlabAppendOne(f.Slab,

						f.Nodes, Node{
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
	var ivMaxVal []uint64
	var ivMaxHas []bool
	setIVMax := func(v uint16, m uint64) {
		if ivMaxVal == nil {
			ivMaxVal = SlabMakeNoZero[uint64](f.TmpSlab, nNodes)
			ivMaxHas = SlabMake[bool](f.TmpSlab, nNodes)
		}
		ivMaxVal[v] = m
		ivMaxHas[v] = true
	}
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
		candIVs := SlabCap[linIV](f.TmpSlab, 16)
		var hdrMaxIters []uint64
		var hdrBackBlk []uint16
		var hdrHasIters []bool
		setHdrIters := func(hdrBlk, backBlk uint16, iters uint64) {
			if hdrMaxIters == nil {
				hdrMaxIters = SlabMakeNoZero[uint64](f.TmpSlab, len(f.Blocks))
				hdrBackBlk = SlabMakeNoZero[uint16](f.TmpSlab, len(f.Blocks))
				hdrHasIters = SlabMake[bool](f.TmpSlab, len(f.Blocks))
			}
			if !hdrHasIters[hdrBlk] || iters < hdrMaxIters[hdrBlk] {
				hdrMaxIters[hdrBlk] = iters
				hdrBackBlk[hdrBlk] = backBlk
				hdrHasIters[hdrBlk] = true
			}
		}
		var visEpoch []uint32
		var visGen uint32
		var queueBuf [64]uint16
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
				setIVMax(pd.ValID, maxU)
				iters := (maxU - preU) / step
				setHdrIters(pd.Block, backBlk, iters)
			} else if hdr.Term == TermBranch && hdr.Succ0 != hdr.Succ1 &&
				hdr.Succ0 != NoBlock && hdr.Succ1 != NoBlock &&
				backBlk != pd.Block {
				if visEpoch == nil {
					visEpoch = SlabMake[uint32](f.TmpSlab, len(f.Blocks))
				}
				visGen++
				visEpoch[backBlk] = visGen
				queue := append(queueBuf[:0], backBlk)
				tooBig := false
				for qi := 0; qi < len(queue); qi++ {
					cur := queue[qi]
					for _, p := range f.Blocks[cur].Preds {
						if p == pd.Block || visEpoch[p] == visGen {
							continue
						}
						if len(queue) >= 64 {
							tooBig = true
							break
						}
						visEpoch[p] = visGen
						queue = append(queue, p)
					}
					if tooBig {
						break
					}
				}
				var bodySucc uint16 = NoBlock
				if !tooBig {
					in0 := visEpoch[hdr.Succ0] == visGen
					in1 := visEpoch[hdr.Succ1] == visGen
					if in0 && !in1 {
						bodySucc = hdr.Succ0
					} else if in1 && !in0 {
						bodySucc = hdr.Succ1
					}
				}
				if bodySucc != NoBlock {
					if maxU, ok := extractUpperBound(pd.Block, pd.ValID, backVal, preU, step, bodySucc); ok {
						setIVMax(pd.ValID, maxU)
						iters := (maxU - preU) / step
						setHdrIters(pd.Block, backBlk, iters)
						continue
					}
				}
				candIVs = SlabAppendOne(f.TmpSlab, candIVs, linIV{
					phiID: pd.ValID, hdrBlk: pd.Block, backBlk: backBlk, preU: preU, step: step,
				})
			} else {
				candIVs = SlabAppendOne(f.TmpSlab, candIVs, linIV{
					phiID: pd.ValID, hdrBlk: pd.Block, backBlk: backBlk, preU: preU, step: step,
				})
			}
		}
		if hdrHasIters != nil {
			for _, iv := range candIVs {
				if !hdrHasIters[iv.hdrBlk] || hdrBackBlk[iv.hdrBlk] != iv.backBlk {
					continue
				}
				iters := hdrMaxIters[iv.hdrBlk]
				if iters <= (uint64(0xFFFFFFFF)-iv.preU)/iv.step {
					setIVMax(iv.phiID, iv.preU+iters*iv.step)
				}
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
		if ivMaxHas != nil && ivMaxHas[v] {
			return ivMaxVal[v], true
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
			if ivMaxHas != nil && ivMaxHas[pd.ValID] {
				continue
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
				setIVMax(pd.ValID, preMax)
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
						f.Nodes = SlabAppendOne(f.Slab,

							f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Imm64: cVal,
								Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
								Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
							})
						b.Nodes = SlabAppendOne(f.Slab,

							b.Nodes, 0)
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

//go:noinline
func (zr *zRareFunc) combineAdjacentByteLoads() bool {
	f := zr.Func
	if f.OpFlags&FlagShift == 0 || len(f.Nodes) > MaxNodes-64 {
		return false
	}
	nNodes := len(f.Nodes)
	hasByteLoad, hasHalfLoad, hasI32Load, hasI32Or, hasI64Or := false, false, false, false, false
	for i := 0; i < nNodes; i++ {
		nd := &f.Nodes[i]
		if nd.Dead {
			continue
		}
		if nd.Op == OpLoad && nd.Typ == MtI32 {
			switch nd.Sub &^ MemFlagMask {
			case MemI8U:
				hasByteLoad = true
			case MemI16U:
				hasHalfLoad = true
			case MemI32:
				hasI32Load = true
			}
		} else if nd.Op == OpI32Or {
			hasI32Or = true
		} else if nd.Op == OpI64Or {
			hasI64Or = true
		}
	}
	doPhase1 := hasByteLoad && hasI32Or
	doPhase2 := (hasByteLoad || hasHalfLoad) && hasI32Or
	doPhase3 := hasI32Load && hasI64Or
	if !doPhase1 && !doPhase2 && !doPhase3 {
		return false
	}
	tgt := f.target()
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
	loadEpoch := SlabMake[int32](f.TmpSlab, nNodes+64)
	var epoch int32
	changed := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if len(b.Nodes) < 3 {
			continue
		}
		// Phase 1: 4-byte LE/BE combining (before 2-byte combining rewrites sub-trees).
		var newNodes []uint16
		if doPhase1 {
			epoch++
			for i, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					continue
				}
				if nd.Op == OpLoad {
					raw := nd.Sub &^ MemFlagMask
					fl := nd.Sub & MemFlagMask
					if nd.Typ == MtI32 && raw == MemI8U && nd.Arg0 != NoVal &&
						(fl == 0 || fl == MemHostBaseFlag || fl == MemConstBaseFlag) {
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
					type byteLeaf struct {
						ldID uint16
						lane uint8 // 0, 1, 2, 3 (shift / 8)
					}
					var leaves [4]byteLeaf
					nLeaves := 0
					ok4 := true
					var collect4 func(v uint16, depth int)
					collect4 = func(v uint16, depth int) {
						if !ok4 || v == NoVal || int(v) >= nNodes || depth > 4 {
							ok4 = false
							return
						}
						vn := &f.Nodes[v]
						if vn.Dead {
							ok4 = false
							return
						}
						if (vn.Op == OpI32Or || vn.Op == OpI32Add) && vn.Block == bid && vn.Arg0 != NoVal && vn.Arg1 != NoVal {
							collect4(vn.Arg0, depth+1)
							collect4(vn.Arg1, depth+1)
							return
						}
						if nLeaves >= 4 {
							ok4 = false
							return
						}
						if vn.Op == OpLoad && loadEpoch[v] == epoch && (vn.Sub&^MemFlagMask) == MemI8U {
							leaves[nLeaves] = byteLeaf{ldID: v, lane: 0}
							nLeaves++
							return
						}
						if vn.Op == OpI32Shl && vn.Block == bid && vn.Arg0 != NoVal && int(vn.Arg0) < nNodes &&
							vn.Arg1 != NoVal && f.Nodes[vn.Arg1].Op == OpConstI32 {
							sh := uint32(f.Nodes[vn.Arg1].Imm64) & 31
							if (sh == 8 || sh == 16 || sh == 24) && loadEpoch[vn.Arg0] == epoch && (f.Nodes[vn.Arg0].Sub&^MemFlagMask) == MemI8U {
								leaves[nLeaves] = byteLeaf{ldID: vn.Arg0, lane: uint8(sh / 8)}
								nLeaves++
								return
							}
						}
						ok4 = false
					}
					collect4(nid, 0)
					if ok4 && nLeaves == 4 {
						var byLane [4]uint16
						var seenMask uint8
						for k := 0; k < 4; k++ {
							seenMask |= 1 << leaves[k].lane
							byLane[leaves[k].lane] = leaves[k].ldID
						}
						if seenMask == 0x0F {
							l0, l1, l2, l3 := &f.Nodes[byLane[0]], &f.Nodes[byLane[1]], &f.Nodes[byLane[2]], &f.Nodes[byLane[3]]
							fl := l0.Sub & MemFlagMask
							sameBase := l1.Sub == l0.Sub && l2.Sub == l0.Sub && l3.Sub == l0.Sub &&
								l1.Arg0 == l0.Arg0 && l2.Arg0 == l0.Arg0 && l3.Arg0 == l0.Arg0 &&
								(fl != MemConstBaseFlag || (l1.Arg2 == l0.Arg2 && l2.Arg2 == l0.Arg2 && l3.Arg2 == l0.Arg2))
							if sameBase {
								isLE := l0.Imm32 <= 0xFFFF_FFFC &&
									l1.Imm32 == l0.Imm32+1 && l2.Imm32 == l0.Imm32+2 && l3.Imm32 == l0.Imm32+3
								isBE := l3.Imm32 <= 0xFFFF_FFFC &&
									l2.Imm32 == l3.Imm32+1 && l1.Imm32 == l3.Imm32+2 && l0.Imm32 == l3.Imm32+3
								if isLE && (fl != MemHostBaseFlag || tgt.OffEncodable(MemI32, l0.Imm32)) {
									nd.Op = OpLoad
									nd.Sub = MemI32 | fl
									nd.Arg0 = l0.Arg0
									nd.Arg1 = NoVal
									nd.Arg2 = l0.Arg2
									nd.Imm32 = l0.Imm32
									if newNodes != nil {
										newNodes = append(newNodes, nid)
									}
									changed = true
									continue
								}
								if isBE && tgt.Caps.SupportsBswap32 && (fl != MemHostBaseFlag || tgt.OffEncodable(MemI32, l3.Imm32)) {
									wID := uint16(len(f.Nodes))
									f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
										Op: OpLoad, Typ: MtI32, Sub: MemI32 | fl,
										Arg0: l3.Arg0, Arg1: NoVal, Arg2: l3.Arg2,
										Imm32: l3.Imm32, Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
									})
									nd = &f.Nodes[nid]
									nd.Op = OpI32Bswap
									nd.Arg0 = wID
									nd.Arg1 = NoVal
									nd.Arg2 = NoVal
									if newNodes == nil {
										newNodes = SlabCap[uint16](f.Slab, len(b.Nodes)+8)
										newNodes = SlabAppendSlice(f.Slab, newNodes, b.Nodes[:i])
									}
									newNodes = SlabAppend(f.Slab, newNodes, wID, nid)
									changed = true
									continue
								}
							}
						}
					}
				}
				if newNodes != nil {
					newNodes = SlabAppendOne(f.Slab, newNodes, nid)
				}
			}
			if newNodes != nil {
				b.Nodes = SlabOwnU16(f.Slab, newNodes)
				newNodes = nil
			}
		}

		// Phase 2: 2-element combining (2x MemI8U -> MemI16U LE/BE, 2x MemI16U -> MemI32 LE).
		if doPhase2 {
			epoch++
			for i, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					continue
				}
				if nd.Op == OpLoad {
					raw := nd.Sub &^ MemFlagMask
					fl := nd.Sub & MemFlagMask
					if int(nid) < nNodes && nd.Typ == MtI32 && (raw == MemI8U || raw == MemI16U) && nd.Arg0 != NoVal &&
						(fl == 0 || fl == MemHostBaseFlag || fl == MemConstBaseFlag) {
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
							shlNd.Arg1 != NoVal && f.Nodes[shlNd.Arg1].Op == OpConstI32 {
							shAmt := uint32(f.Nodes[shlNd.Arg1].Imm64) & 31
							ldHiShift := shlNd.Arg0
							ldLoByte := otherID
							if (shAmt == 8 || shAmt == 16) && loadEpoch[ldHiShift] == epoch && loadEpoch[ldLoByte] == epoch {
								nHi := &f.Nodes[ldHiShift]
								nLo := &f.Nodes[ldLoByte]
								fl := nLo.Sub & MemFlagMask
								raw := nLo.Sub &^ MemFlagMask
								sameBase := nHi.Sub == nLo.Sub && nHi.Arg0 == nLo.Arg0 &&
									(fl != MemConstBaseFlag || nHi.Arg2 == nLo.Arg2)
								if sameBase && shAmt == 16 && raw == MemI16U &&
									nHi.Imm32 == nLo.Imm32+2 && nLo.Imm32 <= 0xFFFF_FFFD &&
									(fl != MemHostBaseFlag || tgt.OffEncodable(MemI32, nLo.Imm32)) {
									nd.Op = OpLoad
									nd.Sub = MemI32 | fl
									nd.Arg0 = nLo.Arg0
									nd.Arg1 = NoVal
									nd.Arg2 = nLo.Arg2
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
								}
								if sameBase && shAmt == 8 && raw == MemI8U {
									if nHi.Imm32 == nLo.Imm32+1 && nLo.Imm32 < 0xFFFFFFFF &&
										(fl != MemHostBaseFlag || tgt.OffEncodable(MemI16U, nLo.Imm32)) {
										nd.Op = OpLoad
										nd.Sub = MemI16U | fl
										nd.Arg0 = nLo.Arg0
										nd.Arg1 = NoVal
										nd.Arg2 = nLo.Arg2
										nd.Imm32 = nLo.Imm32
										if int(nid) < nNodes {
											loadEpoch[nid] = epoch
										}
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
									} else if nLo.Imm32 == nHi.Imm32+1 && nHi.Imm32 < 0xFFFFFFFF && fl == 0 {
										wID := uint16(len(f.Nodes))
										f.Nodes = SlabAppendOne(f.Slab,

											f.Nodes, Node{
												Op: OpLoad, Typ: MtI32, Sub: MemI16U,
												Arg0: nHi.Arg0, Arg1: NoVal, Arg2: NoVal,
												Imm32: nHi.Imm32, Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
											})
										cFF := uint16(len(f.Nodes))
										f.Nodes = SlabAppendOne(f.Slab,

											f.Nodes, Node{
												Op: OpConstI32, Typ: MtI32, Imm64: 0xFF, Block: bid,
												PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
											})
										c8 := uint16(len(f.Nodes))
										f.Nodes = SlabAppendOne(f.Slab,

											f.Nodes, Node{
												Op: OpConstI32, Typ: MtI32, Imm64: 8, Block: bid,
												PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
											})
										loID := uint16(len(f.Nodes))
										f.Nodes = SlabAppendOne(f.Slab,

											f.Nodes, Node{
												Op: OpI32And, Typ: MtI32, Arg0: wID, Arg1: cFF, Arg2: NoVal,
												Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
											})
										hiID := uint16(len(f.Nodes))
										f.Nodes = SlabAppendOne(f.Slab,

											f.Nodes, Node{
												Op: OpI32Shl, Typ: MtI32, Arg0: loID, Arg1: c8, Arg2: NoVal,
												Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
											})
										shrID := uint16(len(f.Nodes))
										f.Nodes = SlabAppendOne(f.Slab,

											f.Nodes, Node{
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
											newNodes = SlabCap[uint16](f.Slab, len(b.Nodes)+8)
											newNodes = SlabAppendSlice(f.Slab, newNodes, b.Nodes[:i])
										}
										newNodes = SlabAppend(f.Slab, newNodes, wID, cFF, c8, loID, hiID, shrID, nid)
										changed = true
										continue
									}
								}
							}
						}
					}
				}
				if newNodes != nil {
					newNodes = SlabAppendOne(f.Slab, newNodes, nid)
				}
			}
			if newNodes != nil {
				b.Nodes = SlabOwnU16(f.Slab, newNodes)
				newNodes = nil
			}
		}

		// Phase 3: 8-byte combining (2x MemI32 -> MemI64 LE, or 2x bswap32(MemI32) -> MemI64 + OpI64Bswap BE).
		if doPhase3 || (doPhase1 && hasI64Or) {
			epoch++
			for i, nid := range b.Nodes {
				nd := &f.Nodes[nid]
				if nd.Dead {
					if newNodes != nil {
						newNodes = append(newNodes, nid)
					}
					continue
				}
				if nd.Op == OpLoad {
					raw := nd.Sub &^ MemFlagMask
					fl := nd.Sub & MemFlagMask
					if int(nid) < len(loadEpoch) && nd.Typ == MtI32 && raw == MemI32 && nd.Arg0 != NoVal &&
						(fl == 0 || fl == MemHostBaseFlag || fl == MemConstBaseFlag) {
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
				if (nd.Op == OpI64Or || nd.Op == OpI64Add) && nd.Typ == MtI64 &&
					nd.Arg0 != NoVal && nd.Arg1 != NoVal && len(f.Nodes) < MaxNodes-8 {
					var shlID, otherID uint16
					if int(nd.Arg0) < len(f.Nodes) && f.Nodes[nd.Arg0].Op == OpI64Shl && f.Nodes[nd.Arg0].Block == bid {
						shlID, otherID = nd.Arg0, nd.Arg1
					} else if int(nd.Arg1) < len(f.Nodes) && f.Nodes[nd.Arg1].Op == OpI64Shl && f.Nodes[nd.Arg1].Block == bid {
						shlID, otherID = nd.Arg1, nd.Arg0
					}
					if shlID != 0 && int(otherID) < len(f.Nodes) {
						shlNd := &f.Nodes[shlID]
						if shlNd.Arg0 != NoVal && shlNd.Arg1 != NoVal && f.Nodes[shlNd.Arg1].Op == OpConstI64 &&
							(f.Nodes[shlNd.Arg1].Imm64&63) == 32 {
							extHi := &f.Nodes[shlNd.Arg0]
							extLo := &f.Nodes[otherID]
							if !extHi.Dead && !extLo.Dead && extHi.Op == OpI64ExtendI32U && extLo.Op == OpI64ExtendI32U &&
								extHi.Arg0 != NoVal && extLo.Arg0 != NoVal {
								hiSrc, loSrc := extHi.Arg0, extLo.Arg0
								// Case A: LE 2x MemI32 -> MemI64.
								if int(hiSrc) < len(loadEpoch) && int(loSrc) < len(loadEpoch) &&
									loadEpoch[hiSrc] == epoch && loadEpoch[loSrc] == epoch {
									nHi, nLo := &f.Nodes[hiSrc], &f.Nodes[loSrc]
									fl := nLo.Sub & MemFlagMask
									if nHi.Sub == nLo.Sub && nHi.Arg0 == nLo.Arg0 &&
										(fl != MemConstBaseFlag || nHi.Arg2 == nLo.Arg2) &&
										nHi.Imm32 == nLo.Imm32+4 && nLo.Imm32 <= 0xFFFF_FFF8 &&
										(fl != MemHostBaseFlag || tgt.OffEncodable(MemI64, nLo.Imm32)) {
										nd.Op = OpLoad
										nd.Sub = MemI64 | fl
										nd.Arg0 = nLo.Arg0
										nd.Arg1 = NoVal
										nd.Arg2 = nLo.Arg2
										nd.Imm32 = nLo.Imm32
										if newNodes != nil {
											newNodes = append(newNodes, nid)
										}
										changed = true
										continue
									}
								}
								// Case B: BE 2x bswap32(MemI32) -> MemI64 + OpI64Bswap.
								if tgt.Caps.SupportsBswap32 {
									bsHi, bsLo := &f.Nodes[hiSrc], &f.Nodes[loSrc]
									if !bsHi.Dead && !bsLo.Dead && bsHi.Op == OpI32Bswap && bsLo.Op == OpI32Bswap &&
										int(bsHi.Arg0) < len(loadEpoch) && int(bsLo.Arg0) < len(loadEpoch) &&
										loadEpoch[bsHi.Arg0] == epoch && loadEpoch[bsLo.Arg0] == epoch {
										nHi, nLo := &f.Nodes[bsHi.Arg0], &f.Nodes[bsLo.Arg0]
										fl := nHi.Sub & MemFlagMask
										if nHi.Sub == nLo.Sub && nHi.Arg0 == nLo.Arg0 &&
											(fl != MemConstBaseFlag || nHi.Arg2 == nLo.Arg2) &&
											nLo.Imm32 == nHi.Imm32+4 && nHi.Imm32 <= 0xFFFF_FFF8 &&
											(fl != MemHostBaseFlag || tgt.OffEncodable(MemI64, nHi.Imm32)) {
											wID := uint16(len(f.Nodes))
											f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
												Op: OpLoad, Typ: MtI64, Sub: MemI64 | fl,
												Arg0: nHi.Arg0, Arg1: NoVal, Arg2: nHi.Arg2,
												Imm32: nHi.Imm32, Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
											})
											nd = &f.Nodes[nid]
											nd.Op = OpI64Bswap
											nd.Arg0 = wID
											nd.Arg1 = NoVal
											nd.Arg2 = NoVal
											if newNodes == nil {
												newNodes = SlabCap[uint16](f.Slab, len(b.Nodes)+8)
												newNodes = SlabAppendSlice(f.Slab, newNodes, b.Nodes[:i])
											}
											newNodes = SlabAppend(f.Slab, newNodes, wID, nid)
											changed = true
											continue
										}
									}
								}
							}
						}
					}
				}
				if newNodes != nil {
					newNodes = SlabAppendOne(f.Slab, newNodes, nid)
				}
			}
			if newNodes != nil {
				b.Nodes = SlabOwnU16(f.Slab, newNodes)
			}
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
	f.foldSafeLoadOffsetsMem(false)
}

func (f *Func) foldSafeLoadOffsetsMem(memBelow4GiB64K bool) {
	nNodes := len(f.Nodes)
	if nNodes == 0 {
		return
	}
	type baseMax struct {
		base uint16
		off  uint64
	}
	var maxBuf [16]baseMax
	isBarrier := func(op Op) bool {
		if op.IsPure() {
			return false
		}
		switch op {
		case OpLoad, OpGlobalGet, OpMemSize:
			return false
		}
		return true
	}
	// When memBelow4GiB64K is true (standard 64 KiB pages, max memory <= 4 GiB - 64 KiB),
	// any executed load/store at (base, off) proves uint32(base) < 0xFFFF_0000, so
	// i32.add(base, k) with k <= 0xFFFF cannot wrap uint32. Track proven bases across
	// each basic block so dominated stores also fold cleanly.
	var provenBuf [16]uint16
	for _, bid := range f.RPO {
		if memBelow4GiB64K && f.Blocks[bid].IsLoopHdr && (f.VecPlanFor(bid) != nil || (f.VecLoopMatcher != nil && f.VecLoopMatcher(f, bid))) {
			continue
		}
		nodes := f.Blocks[bid].Nodes
		nProven := 0
		recordProven := func(base uint16) {
			if !memBelow4GiB64K || base == NoVal {
				return
			}
			for i := 0; i < nProven; i++ {
				if provenBuf[i] == base {
					return
				}
			}
			if nProven < len(provenBuf) {
				provenBuf[nProven] = base
				nProven++
			}
		}
		isProven := func(base uint16) bool {
			for i := 0; i < nProven; i++ {
				if provenBuf[i] == base {
					return true
				}
			}
			return false
		}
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
				nBases := 0
				for i := segStart; i < segEnd; i++ {
					nd := &f.Nodes[nodes[i]]
					if nd.Dead || nd.Op != OpLoad || (nd.Sub&MemFlagMask) != 0 || nd.Arg0 == NoVal {
						continue
					}
					off := uint64(nd.Imm32)
					found := false
					for bi := 0; bi < nBases; bi++ {
						if maxBuf[bi].base == nd.Arg0 {
							if off > maxBuf[bi].off {
								maxBuf[bi].off = off
							}
							found = true
							break
						}
					}
					if !found && nBases < len(maxBuf) {
						maxBuf[nBases] = baseMax{base: nd.Arg0, off: off}
						nBases++
					}
					recordProven(nd.Arg0)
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
					folded := false
					for bi := 0; bi < nBases; bi++ {
						if maxBuf[bi].base == base {
							if comb <= maxBuf[bi].off || (memBelow4GiB64K && k <= 0xFFFF) {
								nd.Arg0 = base
								nd.Imm32 = uint32(comb)
								folded = true
							}
							break
						}
					}
					if !folded && memBelow4GiB64K && k <= 0xFFFF && isProven(base) {
						nd.Arg0 = base
						nd.Imm32 = uint32(comb)
					}
				}
			} else if memBelow4GiB64K {
				for i := segStart; i < segEnd; i++ {
					nd := &f.Nodes[nodes[i]]
					if nd.Dead || nd.Op != OpLoad || (nd.Sub&MemFlagMask) != 0 || nd.Arg0 == NoVal || int(nd.Arg0) >= nNodes {
						continue
					}
					an := &f.Nodes[nd.Arg0]
					if !an.Dead && an.Op == OpI32Add && an.Arg0 != NoVal && an.Arg1 != NoVal {
						var base uint16
						var k uint64
						if f.Nodes[an.Arg1].Op == OpConstI32 && !f.Nodes[an.Arg0].Op.IsConst() {
							base, k = an.Arg0, uint64(uint32(f.Nodes[an.Arg1].Imm64))
						} else if f.Nodes[an.Arg0].Op == OpConstI32 && !f.Nodes[an.Arg1].Op.IsConst() {
							base, k = an.Arg1, uint64(uint32(f.Nodes[an.Arg0].Imm64))
						}
						if k > 0 && k <= 0xFFFF && isProven(base) {
							comb := k + uint64(nd.Imm32)
							if comb <= 0xFFFFFFFF && f.target().OffEncodable(nd.Sub, uint32(comb)) {
								nd.Arg0 = base
								nd.Imm32 = uint32(comb)
								continue
							}
						}
					}
					recordProven(nd.Arg0)
				}
			}
			// Check barrier node at segEnd: if it's a Store on an already-proven base,
			// fold i32.add(base, k) into the store offset, then record its base as proven.
			if memBelow4GiB64K && segEnd < len(nodes) {
				nd := &f.Nodes[nodes[segEnd]]
				if !nd.Dead && nd.Op == OpStore && (nd.Sub&MemFlagMask) == 0 && nd.Arg0 != NoVal && int(nd.Arg0) < nNodes {
					an := &f.Nodes[nd.Arg0]
					folded := false
					if !an.Dead && an.Op == OpI32Add && an.Arg0 != NoVal && an.Arg1 != NoVal {
						var base uint16
						var k uint64
						if f.Nodes[an.Arg1].Op == OpConstI32 && !f.Nodes[an.Arg0].Op.IsConst() {
							base, k = an.Arg0, uint64(uint32(f.Nodes[an.Arg1].Imm64))
						} else if f.Nodes[an.Arg0].Op == OpConstI32 && !f.Nodes[an.Arg1].Op.IsConst() {
							base, k = an.Arg1, uint64(uint32(f.Nodes[an.Arg0].Imm64))
						}
						if k > 0 && k <= 0xFFFF && isProven(base) {
							comb := k + uint64(nd.Imm32)
							if comb <= 0xFFFFFFFF && f.target().OffEncodable(nd.Sub, uint32(comb)) {
								nd.Arg0 = base
								nd.Imm32 = uint32(comb)
								folded = true
							}
						}
					}
					if !folded {
						recordProven(nd.Arg0)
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
	directChanged := false
	// Fast direct pass: fold load/store [idx << s + constBase] -> [constBase, idx, uxtw #s]
	// whenever irKnownLZ32(idx) >= s proves (idx << s) does not overflow 32 bits.
	// Collapses static global array accesses (e.g. arr[i] at 0x10000 + i*4) into 1 instruction!
	hasRegRegDisp := f.hasRegRegDisp()
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if b.LoopDepth == 0 {
			continue
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpLoad && nd.Op != OpStore) || nd.Arg0 == NoVal || int(nd.Arg0) >= len(f.Nodes) {
				continue
			}
			fl := nd.Sub & MemFlagMask
			if fl == MemConstBaseFlag {
				// On ARM64, Arg2 is OpHostConstBase (or OpHostBase) with disp already folded;
				// on AMD64, require disp <= 0x7FFF_FFFF for SIB encoding.
				if nd.Imm32 > 0x7FFF_FFFF {
					continue
				}
			} else if fl == 0 {
				if nd.Imm32 != 0 && (!hasRegRegDisp || nd.Imm32 > 0x7FFF_FFFF) {
					continue
				}
			} else {
				continue
			}
			sk := nd.Sub &^ MemFlagMask
			if sk >= MemV128 {
				continue
			}
			sz := MemSizeBytes(sk)
			var wantSh uint64
			switch sz {
			case 2:
				wantSh = 1
			case 4:
				wantSh = 2
			case 8:
				wantSh = 3
			default:
				continue
			}
			shNd := &f.Nodes[nd.Arg0]
			if shNd.Dead || shNd.Op != OpI32Shl || shNd.Arg0 == NoVal || shNd.Arg1 == NoVal {
				continue
			}
			cNd := &f.Nodes[shNd.Arg1]
			if cNd.Op != OpConstI32 || (cNd.Imm64&31) != wantSh {
				continue
			}
			idx := shNd.Arg0
			if f.irKnownLZ32(idx) >= int(wantSh) {
				nd.Arg0 = idx
				nd.SetMemScale(uint8(wantSh))
				directChanged = true
			}
		}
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
		return directChanged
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
	type hbNode struct {
		base uint16
		hid  uint16
		next int32
	}
	hbHead := SlabMakeNoZero[int32](f.TmpSlab, nBlocks)
	for i := range hbHead {
		hbHead[i] = -1
	}
	hbPool := SlabCap[hbNode](f.TmpSlab, 32)
	setHostBase := func(blk, base, hid uint16) {
		for idx := hbHead[blk]; idx >= 0; idx = hbPool[idx].next {
			if hbPool[idx].base == base {
				hbPool[idx].hid = hid
				return
			}
		}
		ni := int32(len(hbPool))
		hbPool = SlabAppendOne(f.TmpSlab, hbPool, hbNode{base: base, hid: hid, next: hbHead[blk]})
		hbHead[blk] = ni
	}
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
				setHostBase(bid, base, nd.Arg0)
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
				blkEndPool = SlabAppendOne(f.TmpSlab, blkEndPool, blkEndNode{base: base, next: blkEndHead[bid], end: end})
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
		for idx := hbHead[domBlk]; idx >= 0; idx = hbPool[idx].next {
			if hbPool[idx].base == base {
				return hbPool[idx].hid
			}
		}
		// Insert OpHostBase(base) right after base's def if in domBlk, else at start of domBlk.
		hid := uint16(len(f.Nodes))
		f.Nodes = SlabAppendOne(f.Slab,

			f.Nodes, Node{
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
		db.Nodes = SlabAppendOne(f.Slab,

			db.Nodes, 0)
		copy(db.Nodes[insIdx+1:], db.Nodes[insIdx:])
		db.Nodes[insIdx] = hid
		setHostBase(domBlk, base, hid)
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
			isAMD64 := f.targetArch() == ArchAMD64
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
				if !sn.Op.IsConst() && sn.Typ == MtI32 {
					return v, 0, true
				}
				return 0, 0, false
			}
			tryBaseIdx := func(base, idx uint16, shift uint64) (uint16, bool) {
				if f.Nodes[base].Op.IsConst() {
					return NoBlock, false
				}
				maxIdx, okBound := maxIdxBound(bid, idx, 3)
				if okBound && maxIdx <= 0x1FFFFFFF {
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
				}
				// Zero-overhead non-wrapping proof for loop-invariant base + (idx << shift):
				// if base < 2^31 and (idx << shift) < 2^31, then base + (idx << shift) < 2^32
				// cannot wrap mod 2^32, so OpHostBase(base) + scaled idx is 100% sound.
				if f.Blocks[bid].LoopDepth > 0 && f.irKnownLZ32(base) >= 1 &&
					(f.irKnownLZ32(idx) >= int(shift)+1 || (okBound && maxIdx < (uint64(1)<<(31-shift)))) {
					baseBlk := f.Nodes[base].Block
					if rpoIdx[baseBlk] >= 0 {
						// Walk up idom to enclosing loop header's preheader (if dominated by baseBlk).
						cur := bid
						var hdr uint16 = NoBlock
						for steps := 0; steps < 16; steps++ {
							if f.Blocks[cur].IsLoopHdr {
								hdr = cur
								break
							}
							if cur == f.RPO[0] || idom[cur] < 0 {
								break
							}
							cur = f.RPO[idom[cur]]
						}
						if hdr != NoBlock && hdr != baseBlk && rpoIdx[baseBlk] < rpoIdx[hdr] {
							var pre uint16 = NoBlock
							for _, p := range f.Blocks[hdr].Preds {
								if rpoIdx[p] >= 0 && rpoIdx[p] < rpoIdx[hdr] {
									if pre != NoBlock {
										pre = NoBlock
										break
									}
									pre = p
								}
							}
							if pre != NoBlock && rpoIdx[baseBlk] <= rpoIdx[pre] {
								// Confirm baseBlk dominates pre.
								c2 := pre
								dom := false
								for st := 0; st < 32; st++ {
									if c2 == baseBlk {
										dom = true
										break
									}
									if c2 == f.RPO[0] || idom[c2] < 0 || rpoIdx[c2] < rpoIdx[baseBlk] {
										break
									}
									c2 = f.RPO[idom[c2]]
								}
								if dom && noCallBetween(pre, bid) {
									return pre, true
								}
							}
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
				if f.targetArch() == ArchAMD64 {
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

// coalesceAdjacentConstStores merges adjacent constant stores (`MemI8` -> `MemI16`,
// `MemI16` -> `MemI32`, `MemI32` -> `MemI64`) on the same base address within a
// basic block when separated only by pure ops or non-overlapping stores to the
// same base. Runs iteratively up to 3 rounds so 8x zero/const byte stores collapse
// to a single 64-bit store on both ARM64 and AMD64.
//
// combineAdjacentByteStores folds contiguous byte-by-byte integer serialization
// sequences (e.g. buf[0]=x; buf[1]=x>>8; buf[2]=x>>16; buf[3]=x>>24, or the
// big-endian / 64-bit / 16-bit equivalents) into a single wide OpStore (plus
// OpI32Bswap / OpI64Bswap for big-endian).
//
//go:noinline
func (zr *zRareFunc) combineAdjacentByteStores() bool {
	f := zr.Func
	if f.MemAddr64 || f.OpFlags&FlagMem == 0 || f.OpFlags&FlagStore == 0 || f.OpFlags&FlagShift == 0 || len(f.Nodes) >= MaxNodes-32 {
		return false
	}
	tgt := f.target()
	canBswap := tgt.Caps.SupportsBswap32

	extractByteShift := func(v uint16, lowMask uint64) (src uint16, shift uint32, ok bool) {
		if v == NoVal || int(v) >= len(f.Nodes) {
			return NoVal, 0, false
		}
		for steps := 0; steps < 4; steps++ {
			nd := &f.Nodes[v]
			if nd.Dead {
				return NoVal, 0, false
			}
			if nd.Op == OpCopy && nd.Arg0 != NoVal {
				v = nd.Arg0
				continue
			}
			if nd.Op == OpI32WrapI64 && nd.Arg0 != NoVal {
				v = nd.Arg0
				continue
			}
			if nd.Op == OpI32And && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
				if f.Nodes[nd.Arg1].Op == OpConstI32 && (uint64(uint32(f.Nodes[nd.Arg1].Imm64))&lowMask) == lowMask {
					v = nd.Arg0
					continue
				}
				if f.Nodes[nd.Arg0].Op == OpConstI32 && (uint64(uint32(f.Nodes[nd.Arg0].Imm64))&lowMask) == lowMask {
					v = nd.Arg1
					continue
				}
			}
			if nd.Op == OpI64And && nd.Arg0 != NoVal && nd.Arg1 != NoVal {
				if f.Nodes[nd.Arg1].Op == OpConstI64 && (f.Nodes[nd.Arg1].Imm64&lowMask) == lowMask {
					v = nd.Arg0
					continue
				}
				if f.Nodes[nd.Arg0].Op == OpConstI64 && (f.Nodes[nd.Arg0].Imm64&lowMask) == lowMask {
					v = nd.Arg1
					continue
				}
			}
			break
		}
		nd := &f.Nodes[v]
		if nd.Dead || nd.Op.IsConst() {
			return NoVal, 0, false
		}
		switch nd.Op {
		case OpI32ShrU, OpI32ShrS:
			if nd.Arg0 != NoVal && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI32 {
				sh := uint32(f.Nodes[nd.Arg1].Imm64) & 31
				if sh == 8 || sh == 16 || sh == 24 {
					s := nd.Arg0
					for f.Nodes[s].Op == OpCopy && f.Nodes[s].Arg0 != NoVal {
						s = f.Nodes[s].Arg0
					}
					if !f.Nodes[s].Dead && f.Nodes[s].Typ == MtI32 {
						return s, sh, true
					}
				}
			}
		case OpI64ShrU, OpI64ShrS:
			if nd.Arg0 != NoVal && nd.Arg1 != NoVal && f.Nodes[nd.Arg1].Op == OpConstI64 {
				sh := uint32(f.Nodes[nd.Arg1].Imm64 & 63)
				if sh == 8 || sh == 16 || sh == 24 || sh == 32 || sh == 40 || sh == 48 || sh == 56 {
					s := nd.Arg0
					for f.Nodes[s].Op == OpCopy && f.Nodes[s].Arg0 != NoVal {
						s = f.Nodes[s].Arg0
					}
					if !f.Nodes[s].Dead && f.Nodes[s].Typ == MtI64 {
						return s, sh, true
					}
				}
			}
		}
		if nd.Typ == MtI32 || nd.Typ == MtI64 {
			return v, 0, true
		}
		return NoVal, 0, false
	}

	anyChanged := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if len(b.Nodes) < 2 {
			continue
		}
		narrowStoreCnt := 0
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && nd.Op == OpStore && nd.Arg1 != NoVal {
				raw := nd.Sub &^ MemFlagMask
				if raw == MemI8U || raw == MemI8S || raw == MemI16U || raw == MemI16S ||
					((raw == MemI32 || raw == MemI32U || raw == MemI32S) && f.Nodes[nd.Arg1].Op == OpI32WrapI64) {
					narrowStoreCnt++
				}
			}
		}
		if narrowStoreCnt < 2 {
			continue
		}
		type bStore struct {
			pos   int
			nid   uint16
			off   uint32
			shift uint32
		}
		for ni := 0; ni < len(b.Nodes); ni++ {
			if len(f.Nodes) >= MaxNodes-8 {
				break
			}
			nid0 := b.Nodes[ni]
			n0 := &f.Nodes[nid0]
			if n0.Dead || n0.Op != OpStore || n0.Arg0 == NoVal || n0.Arg1 == NoVal {
				continue
			}
			flags := n0.Sub & MemFlagMask
			if flags != 0 && flags != MemHostBaseFlag {
				continue
			}
			raw0 := n0.Sub &^ MemFlagMask
			var elemBytes uint32
			switch raw0 {
			case MemI8U, MemI8S:
				elemBytes = 1
			case MemI16U, MemI16S:
				elemBytes = 2
			case MemI32, MemI32U, MemI32S:
				if f.Nodes[n0.Arg1].Op != OpI32WrapI64 {
					continue
				}
				elemBytes = 4
			default:
				continue
			}
			lowMask := (uint64(1) << (elemBytes * 8)) - 1
			src0, sh0, ok0 := extractByteShift(n0.Arg1, lowMask)
			if !ok0 {
				continue
			}
			srcTyp := f.Nodes[src0].Typ
			var maxN int
			switch elemBytes {
			case 1:
				if srcTyp == MtI64 {
					maxN = 8
				} else {
					maxN = 4
				}
			case 2:
				if srcTyp != MtI32 {
					continue
				}
				maxN = 2
			case 4:
				if srcTyp != MtI64 {
					continue
				}
				maxN = 2
			}
			var grp [8]bStore
			grp[0] = bStore{pos: ni, nid: nid0, off: n0.Imm32, shift: sh0}
			nGrp := 1
			minOff, maxOff := n0.Imm32, n0.Imm32
			for nj := ni + 1; nj < len(b.Nodes) && nGrp < maxN; nj++ {
				nidj := b.Nodes[nj]
				njNode := &f.Nodes[nidj]
				if njNode.Dead {
					continue
				}
				if njNode.Op == OpStore {
					rawj := njNode.Sub &^ MemFlagMask
					var ej uint32
					switch rawj {
					case MemI8U, MemI8S:
						ej = 1
					case MemI16U, MemI16S:
						ej = 2
					case MemI32, MemI32U, MemI32S:
						ej = 4
					}
					if (njNode.Sub&MemFlagMask) != flags || njNode.Arg0 != n0.Arg0 || ej != elemBytes {
						break
					}
					srcj, shj, okj := extractByteShift(njNode.Arg1, lowMask)
					if !okj || srcj != src0 {
						break
					}
					// Reject duplicate offsets within the group.
					dup := false
					for k := 0; k < nGrp; k++ {
						if grp[k].off == njNode.Imm32 {
							dup = true
							break
						}
					}
					if dup {
						break
					}
					grp[nGrp] = bStore{pos: nj, nid: nidj, off: njNode.Imm32, shift: shj}
					nGrp++
					if njNode.Imm32 < minOff {
						minOff = njNode.Imm32
					}
					if njNode.Imm32 > maxOff {
						maxOff = njNode.Imm32
					}
					continue
				}
				if !njNode.Op.IsPure() {
					break
				}
			}
			// Check for valid contiguous group: 8x1B/2x4B (MtI64), 4x1B/2x2B (MtI32), or 2x1B (MtI32).
			var wantN int
			var wideSub uint8
			switch {
			case elemBytes == 1 && nGrp == 8 && srcTyp == MtI64:
				wantN, wideSub = 8, MemI64
			case elemBytes == 1 && nGrp == 4 && srcTyp == MtI32:
				wantN, wideSub = 4, MemI32
			case elemBytes == 1 && nGrp == 2 && srcTyp == MtI32:
				wantN, wideSub = 2, MemI16U
			case elemBytes == 2 && nGrp == 2 && srcTyp == MtI32:
				wantN, wideSub = 2, MemI32
			case elemBytes == 4 && nGrp == 2 && srcTyp == MtI64:
				wantN, wideSub = 2, MemI64
			default:
				continue
			}
			totalBytes := uint64(wantN) * uint64(elemBytes)
			if uint64(maxOff)-uint64(minOff) != uint64(wantN-1)*uint64(elemBytes) || uint64(minOff)+totalBytes > 0xFFFF_FFFF {
				continue
			}
			if flags == MemHostBaseFlag && !tgt.OffEncodable(wideSub, minOff) {
				continue
			}
			elemBits := elemBytes * 8
			isLE, isBE := true, elemBytes == 1
			for k := 0; k < wantN; k++ {
				diff := grp[k].off - minOff
				if diff%elemBytes != 0 {
					isLE, isBE = false, false
					break
				}
				lane := diff / elemBytes
				if grp[k].shift != lane*elemBits {
					isLE = false
				}
				if isBE && grp[k].shift != (uint32(wantN-1)-lane)*8 {
					isBE = false
				}
			}
			if !isLE && !(isBE && canBswap && (wantN == 4 || wantN == 8)) {
				continue
			}
			lastPos := grp[wantN-1].pos
			lastNID := grp[wantN-1].nid
			storeVal := src0
			if isBE {
				bswapOp := OpI32Bswap
				if wantN == 8 {
					bswapOp = OpI64Bswap
				}
				bsID := uint16(len(f.Nodes))
				f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
					Op: bswapOp, Typ: srcTyp, Arg0: src0, Arg1: NoVal, Arg2: NoVal,
					Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
				})
				oldLen := len(b.Nodes)
				b.Nodes = SlabAppendOne(f.Slab, b.Nodes, bsID)
				copy(b.Nodes[lastPos+1:], b.Nodes[lastPos:oldLen])
				b.Nodes[lastPos] = bsID
				lastPos++
				storeVal = bsID
			}
			st := &f.Nodes[lastNID]
			st.Sub = wideSub | flags
			st.Imm32 = minOff
			st.Arg1 = storeVal
			for k := 0; k < wantN-1; k++ {
				f.Nodes[grp[k].nid].Dead = true
			}
			ni = lastPos
			anyChanged = true
		}
	}
	return anyChanged
}

func (zr *zRareFunc) coalesceAdjacentConstStores() bool {
	f := zr.Func
	if len(f.Nodes) >= MaxNodes-64 {
		return false
	}
	tgt := f.target()
	canV128Zero := tgt.Caps.SupportsV128 || tgt.Arch == ArchAMD64
	zeroV128Idx := ^uint32(0)
	anyChanged := false
	for round := 0; round < 4; round++ {
		roundChanged := false
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if len(b.Nodes) < 2 {
				continue
			}
			for ni := 0; ni < len(b.Nodes); ni++ {
				if len(f.Nodes) >= MaxNodes-16 {
					break
				}
				nid := b.Nodes[ni]
				n1 := &f.Nodes[nid]
				if n1.Dead || n1.Op != OpStore || n1.Arg0 == NoVal || n1.Arg1 == NoVal {
					continue
				}
				flags := n1.Sub & MemFlagMask
				if flags != 0 && flags != MemHostBaseFlag {
					continue
				}
				rawSub := n1.Sub &^ MemFlagMask
				var w uint32
				var wideRaw uint8
				switch rawSub {
				case MemI8U, MemI8S:
					w, wideRaw = 1, MemI16U
				case MemI16U, MemI16S:
					w, wideRaw = 2, MemI32
				case MemI32, MemI32U, MemI32S, MemF32:
					w, wideRaw = 4, MemI64
				case MemI64, MemF64:
					if !canV128Zero {
						continue
					}
					w, wideRaw = 8, MemV128
				default:
					continue
				}
				v1 := &f.Nodes[n1.Arg1]
				if v1.Dead || !v1.Op.IsConst() {
					continue
				}
				if w == 8 && v1.Imm64 != 0 && !f.HasV128 && b.LoopDepth == 0 {
					continue
				}
				type span struct{ off, end uint32 }
				var inter [16]span
				nInter := 0
				off1 := n1.Imm32
				end1 := off1 + w
				if end1 < off1 {
					continue
				}
				limit := ni + 28
				if limit > len(b.Nodes) {
					limit = len(b.Nodes)
				}
				for nk := ni + 1; nk < limit; nk++ {
					cid := b.Nodes[nk]
					cn := &f.Nodes[cid]
					if cn.Dead || cn.Op == OpNop || cn.Op == OpParam || cn.Op == OpPhi {
						continue
					}
					if cn.Op == OpStore && cn.Arg0 == n1.Arg0 {
						if (cn.Sub & MemFlagMask) != flags {
							break
						}
						cRaw := cn.Sub &^ MemFlagMask
						cw := uint32(MemSubWidth(cRaw))
						cOff := cn.Imm32
						cEnd := cOff + cw
						if cEnd < cOff {
							break
						}
						if cn.Sub == n1.Sub && (cOff == end1 || cEnd == off1) &&
							(!f.MemAddr64 || nInter == 0) &&
							cn.Arg1 != NoVal && !f.Nodes[cn.Arg1].Dead &&
							f.Nodes[cn.Arg1].Op.IsConst() && (w != 8 || f.HasV128 || b.LoopDepth > 0 || f.Nodes[cn.Arg1].Imm64 == 0) {
							// Check cn does not overlap any intervening same-base store.
							blocked := false
							for j := 0; j < nInter; j++ {
								if cOff < inter[j].end && inter[j].off < cEnd {
									blocked = true
									break
								}
							}
							if blocked {
								break
							}
							minOff := off1
							cLo, cHi := v1.Imm64, f.Nodes[cn.Arg1].Imm64
							if cOff < off1 {
								minOff = cOff
								cLo, cHi = cHi, cLo
							}
							wideW := w * 2
							if uint64(minOff)+uint64(wideW) > 0xFFFF_FFFF {
								break
							}
							wideSub := wideRaw | flags
							if flags == MemHostBaseFlag && !tgt.OffEncodable(wideRaw, minOff) {
								break
							}
							// Avoid widening two narrow stores into a single wider store when a
							// narrower load in this block or an immediate successor reads from
							// [minOff, minOff+wideW) on the same base (prevents 15-cycle partial
							// store-to-load forwarding stalls on ARM64 and x86-64).
							narrowRead := false
							checkBlkNarrow := func(cbID uint16, startIdx int) {
								if cbID == NoBlock || int(cbID) >= len(f.Blocks) {
									return
								}
								cb := &f.Blocks[cbID]
								for li := startIdx; li < len(cb.Nodes); li++ {
									ln := &f.Nodes[cb.Nodes[li]]
									if !ln.Dead && ln.Op == OpLoad && ln.Arg0 == n1.Arg0 && (ln.Sub&MemFlagMask) == flags {
										lw := uint32(MemSubWidth(ln.Sub &^ MemFlagMask))
										if lw < wideW && ln.Imm32 < minOff+wideW && ln.Imm32+lw > minOff {
											narrowRead = true
											return
										}
									}
								}
							}
							checkBlkNarrow(bid, nk+1)
							if !narrowRead && b.Succ0 != NoBlock {
								checkBlkNarrow(b.Succ0, 0)
								if !narrowRead {
									s0 := &f.Blocks[b.Succ0]
									if s0.IsLoopHdr {
										checkBlkNarrow(s0.Succ0, 0)
										if !narrowRead {
											checkBlkNarrow(s0.Succ1, 0)
										}
									}
								}
							}
							if !narrowRead && b.Succ1 != NoBlock && b.Succ1 != b.Succ0 {
								checkBlkNarrow(b.Succ1, 0)
							}
							if narrowRead {
								break
							}
							var combined uint64
							var cOp Op
							var cTyp MachineType
							switch w {
							case 1:
								combined = (cLo & 0xFF) | ((cHi & 0xFF) << 8)
								cOp, cTyp = OpConstI32, MtI32
							case 2:
								combined = (cLo & 0xFFFF) | ((cHi & 0xFFFF) << 16)
								cOp, cTyp = OpConstI32, MtI32
							case 4:
								combined = uint64(uint32(cLo)) | (uint64(uint32(cHi)) << 32)
								cOp, cTyp = OpConstI64, MtI64
								// Avoid multi-insn 64-bit constant materialization outside loops.
								if combined != 0 && combined != ^uint64(0) && (combined>>16) != 0 && b.LoopDepth == 0 {
									break
								}
							}
							var valID uint16
							if w == 8 {
								var cIdx uint32
								if cLo == 0 && cHi == 0 {
									if zeroV128Idx == ^uint32(0) {
										zeroV128Idx = uint32(len(f.V128Consts))
										f.V128Consts = append(f.V128Consts, [2]uint64{0, 0})
									}
									cIdx = zeroV128Idx
								} else {
									cIdx = uint32(len(f.V128Consts))
									f.V128Consts = append(f.V128Consts, [2]uint64{cLo, cHi})
								}
								f.HasV128 = true
								valID = uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
									Op: OpConstV128, Typ: MtV128, Imm32: cIdx, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot,
								})
								b.Nodes = SlabAppendOne(f.Slab, b.Nodes, 0)
								copy(b.Nodes[ni+1:], b.Nodes[ni:])
								b.Nodes[ni] = valID
								ni++
							} else if v1.Op == cOp && v1.Imm64 == combined {
								valID = n1.Arg1
							} else {
								valID = uint16(len(f.Nodes))
								f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
									Op: cOp, Typ: cTyp, Imm64: combined, Block: bid,
									PhysReg: RegNone, HomeSlot: NoSlot, Remat: true,
								})
								b.Nodes = SlabAppendOne(f.Slab, b.Nodes, 0)
								copy(b.Nodes[ni+1:], b.Nodes[ni:])
								b.Nodes[ni] = valID
								ni++
							}
							n1 = &f.Nodes[nid]
							n1.Sub = wideSub
							n1.Imm32 = minOff
							n1.Arg1 = valID
							f.Nodes[cid].Dead = true
							roundChanged = true
							anyChanged = true
							break
						}
						// Non-adjacent store to same base: stop if it overlaps n1.
						if cOff < end1 && off1 < cEnd {
							break
						}
						if nInter >= len(inter) {
							break
						}
						inter[nInter] = span{off: cOff, end: cEnd}
						nInter++
						continue
					}
					if !cn.Op.IsPure() {
						break
					}
				}
			}
		}
		if !roundChanged {
			break
		}
	}
	return anyChanged
}

// clusterAdjacentMemOps reorders independent adjacent-offset OpLoad and OpStore
// pairs inside loop blocks (e.g. from 2x/4x unrolling) so they become contiguous
// in block order. On ARM64 this unlocks LDP/STP pair fusion; on both ARM64 and
// AMD64 hoisting the paired load earlier hides L1D load-to-use latency.
func (f *Func) clusterAdjacentMemOps() {
	if f.targetArch() != ArchARM64 {
		return
	}
	pairWidth := func(sub uint8) uint32 {
		switch sub &^ MemFlagMask {
		case MemI32, MemI32U, MemF32:
			return 4
		case MemI64, MemF64:
			return 8
		case MemV128:
			return 16
		default:
			return 0
		}
	}
	pairEligible := func(nd *Node, wantOp Op) (uint32, bool) {
		if nd.Dead || nd.Op != wantOp {
			return 0, false
		}
		fl := nd.Sub & MemFlagMask
		if fl != 0 && fl != MemHostBaseFlag && fl != MemConstBaseFlag {
			return 0, false
		}
		if fl == 0 && f.Nodes[nd.Arg0].Op.IsConst() {
			return 0, false
		}
		sz := pairWidth(nd.Sub)
		return sz, sz != 0
	}
	pairMatch := func(a, b *Node, sz uint32) bool {
		if a.Op != b.Op || a.Arg0 != b.Arg0 || a.Sub != b.Sub {
			return false
		}
		if a.Sub&MemFlagMask == MemConstBaseFlag && a.Arg2 != b.Arg2 {
			return false
		}
		var lo uint32
		if a.Imm32+sz == b.Imm32 {
			lo = a.Imm32
		} else if b.Imm32+sz == a.Imm32 {
			lo = b.Imm32
		} else {
			return false
		}
		return lo%sz == 0 && lo <= 63*sz
	}
	var paired [128]bool
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		n := len(b.Nodes)
		if b.LoopDepth == 0 || n < 4 || n > len(paired) {
			continue
		}
		nodes := b.Nodes
		// Pass 1: Hoist paired OpLoad up next to its partner across pure ops & loads.
		clear(paired[:n])
		for i := 0; i < n-1; i++ {
			if paired[i] {
				continue
			}
			n1 := &f.Nodes[nodes[i]]
			sz, ok := pairEligible(n1, OpLoad)
			if !ok {
				continue
			}
			for j := i + 1; j < n && j <= i+6; j++ {
				nj := &f.Nodes[nodes[j]]
				if nj.Dead {
					continue
				}
				if !paired[j] && pairMatch(n1, nj, sz) {
					if j > i+1 {
						id := nodes[j]
						copy(nodes[i+2:j+1], nodes[i+1:j])
						nodes[i+1] = id
						copy(paired[i+2:j+1], paired[i+1:j])
					}
					paired[i], paired[i+1] = true, true
					i++
					break
				}
				if !nj.Op.IsPure() && nj.Op != OpLoad {
					break
				}
			}
		}
		// Pass 2: Sink paired OpStore down right before its partner across pure ops.
		clear(paired[:n])
		for i := 0; i < n-1; i++ {
			if paired[i] {
				continue
			}
			n1 := &f.Nodes[nodes[i]]
			sz, ok := pairEligible(n1, OpStore)
			if !ok {
				continue
			}
			for j := i + 1; j < n && j <= i+6; j++ {
				nj := &f.Nodes[nodes[j]]
				if nj.Dead {
					continue
				}
				if !paired[j] && pairMatch(n1, nj, sz) {
					if j > i+1 {
						id := nodes[i]
						copy(nodes[i:j-1], nodes[i+1:j])
						nodes[j-1] = id
						copy(paired[i:j-1], paired[i+1:j])
						paired[j-1], paired[j] = true, true
						i--
					} else {
						paired[i], paired[i+1] = true, true
						i++
					}
					break
				}
				if !nj.Op.IsPure() {
					break
				}
			}
		}
	}
}

// sinkColdExitPureNodes sinks pure, non-trapping nodes inside a loop block whose
// ONLY uses lie inside a single dedicated loop-exit successor block E
// (len(E.Preds) == 1 && (E.LoopDepth < b.LoopDepth || E returns)). Removing
// exit-only arithmetic from hot inner loops before unrolling cuts loop body
// instructions and register pressure.
