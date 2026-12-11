// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "github.com/wago-org/wago/src/core/compiler/wasm"

// Keep float operands through an immediate branch or select, which can consume FCMP's
// NaN-correct flags directly instead of a CSET followed by an integer compare.
// memAddr reconciles earlier trapping operands before introducing a load, including
// comparison loads that will be materialized before a float/vector select fallback.
func (f *fn) fcmpNext(r *wasm.Reader, kind wOp, f64 bool) {
	if f.opt(optSTFlags) {
		look := *r
		next, ok := look.Peek()
		if ok && next == 0x45 {
			_, _ = look.Byte()
			next, ok = look.Peek()
		}
		if ok && (next == 0x04 || next == 0x0d || next == 0x1b || next == 0x1c) {
			var op wOp
			switch kind {
			case opEq:
				op = opFEq
			case opNe:
				op = opFNe
			case opLtS:
				op = opFLt
			case opGtS:
				op = opFGt
			case opLeS:
				op = opFLe
			case opGeS:
				op = opFGe
			}
			f.boundPendingPacket()
			rightID := f.s.head.prev
			leftID := f.s.baseOfValentBlock(f.s.node(rightID)).prev
			id, node := f.s.alloc()
			node.st.typ = mtI32
			node.setElemKind(ekDeferred)
			node.setDeferredOp(op)
			node.setChildren(leftID, rightID)
			node.setDeferredDepth(1)
			if f.opt(optValueFacts) {
				node.st.setValueFacts(deferredResultFacts(op, mtI32))
			}
			if profileEnabled && f.stats != nil && f.stats.RecordSources {
				f.rememberProfileNode(node)
			}
			f.s.push(id, node)
			f.stats.peep("float-branch-defer")
			return
		}
	}
	f.fcmp(kind, f64)
}

func isFloatZeroConst(e *elem, f64 bool) bool {
	if e == nil || e.elemKind() != ekValue || e.st.kind != stConst {
		return false
	}
	if f64 {
		return uint64(e.st.cval)&^(uint64(1)<<63) == 0
	}
	return uint32(e.st.cval)&^(uint32(1)<<31) == 0
}

// floatZeroCompareCond maps a float relational op (deferred opF* or eager op*)
// against #0.0 to its NaN-exact ARM64 condition code. When swapped is true,
// the original comparison was `0.0 op x`, which is lowered as `FCMP x, #0.0`.
func floatZeroCompareCond(op wOp, swapped bool) Cond {
	switch op {
	case opFEq, opEq:
		return condE
	case opFNe, opNe:
		return condNE
	case opFLt, opLtS:
		if swapped {
			return condG // 0 < x <=> x > 0
		}
		return condS
	case opFLe, opLeS:
		if swapped {
			return condGE // 0 <= x <=> x >= 0
		}
		return condBE
	case opFGt, opGtS:
		if swapped {
			return condS // 0 > x <=> x < 0
		}
		return condG
	case opFGe, opGeS:
		if swapped {
			return condBE // 0 >= x <=> x <= 0
		}
		return condGE
	default:
		panic("arm64: invalid float comparison op")
	}
}

// Reconciliation runs before this final flag producer. No GP scratch is needed.
func (f *fn) emitFloatCompareFlags(node *elem) Cond {
	return f.emitFloatCompareFlagsWithKnown(node, floatSelectOperandKey{}, regNone, floatSelectOperandKey{}, regNone)
}

func (f *fn) emitFloatCompareFlagsWithKnown(node *elem, knownA floatSelectOperandKey, regA Reg, knownB floatSelectOperandKey, regB Reg) Cond {
	left, right := f.s.arg0(node), f.s.arg1(node)
	f64 := left.st.typ == mtF64
	op := node.deferredOp()
	resolveOperand := func(e *elem) (Reg, bool) {
		if k := makeFloatSelectOperandKey(e); k.valid {
			if knownA.valid && k == knownA {
				f.stats.peep("select-float-operand-dedup")
				return regA, false
			}
			if knownB.valid && k == knownB {
				f.stats.peep("select-float-operand-dedup")
				return regB, false
			}
		}
		return f.operandRegF(e)
	}
	if isFloatZeroConst(right, f64) || isFloatZeroConst(left, f64) {
		swapped := !isFloatZeroConst(right, f64)
		val := left
		if swapped {
			val = right
		}
		xr, own := resolveOperand(val)
		f.a.FcmpZero(xr, f64)
		if own {
			f.releaseF(xr)
		}
		f.consumeBlockBelow(node)
		f.stats.peep("float-compare-zero")
		return floatZeroCompareCond(op, swapped)
	}
	xa, ownA := resolveOperand(left)
	saved := f.fpinned
	f.fpinned = saved.add(xa)
	xb, ownB := resolveOperand(right)
	f.fpinned = saved
	var cc Cond
	cmpA, cmpB := xa, xb
	switch op {
	case opFEq:
		cc = condE
	case opFNe:
		cc = condNE
	case opFLt:
		cmpA, cmpB = xb, xa
		cc = condG
	case opFGt:
		cc = condG
	case opFLe:
		cmpA, cmpB = xb, xa
		cc = condGE
	case opFGe:
		cc = condGE
	default:
		panic("arm64: invalid deferred float comparison")
	}
	f.a.Fcmp(cmpA, cmpB, f64)
	if ownA {
		f.releaseF(xa)
	}
	if ownB {
		f.releaseF(xb)
	}
	f.consumeBlockBelow(node)
	return cc
}

func (f *fn) condenseFloatCompare(node *elem, dest Reg) Reg {
	if dest == regNone {
		dest = f.allocReg(0)
	}
	saved := f.reserved
	f.reserved = saved.add(dest)
	cc := f.emitFloatCompareFlags(node)
	f.reserved = saved
	f.a.Cset32(dest, cc)
	f.occupy(node, dest)
	node.setDeferredOp(opNone)
	f.stats.peep("float-branch-materialize")
	return dest
}
