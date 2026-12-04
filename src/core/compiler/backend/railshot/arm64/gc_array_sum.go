// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

type gcArraySumPlan struct {
	typeIndex, count uint32
	scale, bias      uint32
}

const (
	arraySumConstant = iota
	arraySumIndex
	arraySumAccumulator
	arraySumElement
	arraySumWeightedElement
)

// The five coefficients represent a polynomial over wrapping i32 values.
// A reference on the operand stack is tracked separately from arithmetic.
type arraySumExpr struct {
	coefficients [5]uint32
	reference    bool
}

func (a arraySumExpr) multiply(b arraySumExpr) (arraySumExpr, bool) {
	if a.coefficients == [5]uint32{a.coefficients[arraySumConstant]} {
		for i := range b.coefficients {
			b.coefficients[i] *= a.coefficients[arraySumConstant]
		}
		return b, true
	}
	if b.coefficients == [5]uint32{b.coefficients[arraySumConstant]} {
		return b.multiply(a)
	}
	if b.coefficients == [5]uint32{arraySumElement: 1} {
		a, b = b, a
	}
	if a.coefficients != [5]uint32{arraySumElement: 1} || b.coefficients[arraySumAccumulator] != 0 ||
		b.coefficients[arraySumElement] != 0 || b.coefficients[arraySumWeightedElement] != 0 {
		return arraySumExpr{}, false
	}
	return arraySumExpr{coefficients: [5]uint32{
		arraySumElement: b.coefficients[arraySumConstant], arraySumWeightedElement: b.coefficients[arraySumIndex],
	}}, true
}

// planGCArraySum proves a fixed-length affine-weighted sum over the leading
// i32 elements of a final GC array. It admits only a single read from the
// current index, a wrapping accumulator update, and a unit-stride backedge.
func (f *fn) planGCArraySum(code []byte) (gcArraySumPlan, bool) {
	var plan gcArraySumPlan
	if len(code) < 24 || len(code) > 112 || !f.opt(optLinearIntegerTree) || f.localBase != 0 ||
		f.nParams != 1 || f.ft.Params[0].Kind() != wasm.ValRef || len(f.ft.Results) != 1 || f.ft.Results[0] != wasm.I32 ||
		len(f.customInstructions) != 0 || f.moduleEH ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return plan, false
	}
	for i := range f.localType {
		reg, float, ok := f.pinReg(i)
		if ok && !float && maskOf(X9, X10, X16, X17).has(reg) {
			return plan, false
		}
	}
	type operand struct {
		op        byte
		immediate uint32
	}
	var instructions [32]operand
	r := wasm.ReaderFrom(code)
	var n int
	for n < len(instructions) {
		op, err := r.Byte()
		if err != nil || op == 0x21 {
			if err != nil {
				return plan, false
			}
			break
		}
		item := operand{op: op}
		switch op {
		case 0x20:
			item.immediate, err = r.U32()
		case 0x41:
			var v int32
			v, err = r.I32()
			item.immediate = uint32(v)
		case 0xfb:
			sub, e := r.U32()
			if e != nil || sub != 11 {
				return plan, false
			}
			item.immediate, err = r.U32()
		case 0x6a, 0x6b, 0x6c:
		default:
			return plan, false
		}
		if err != nil {
			return plan, false
		}
		instructions[n] = item
		n++
	}
	if n == len(instructions) {
		return plan, false
	}
	acc, err := r.U32()
	if err != nil || acc == 0 || uint64(acc) >= uint64(len(f.localType)) || f.localType[acc] != mtI32 {
		return plan, false
	}
	opIs := func(want byte) bool { op, err := r.Byte(); return err == nil && op == want }
	indexIs := func(want uint32) bool { v, err := r.U32(); return err == nil && v == want }
	if !opIs(0x20) {
		return plan, false
	}
	index, err := r.U32()
	if err != nil || index == 0 || index == acc || uint64(index) >= uint64(len(f.localType)) || f.localType[index] != mtI32 || !opIs(0x41) {
		return plan, false
	}
	inc, err := r.I32()
	if err != nil || inc != 1 || !opIs(0x6a) || !opIs(0x21) || !indexIs(index) || !opIs(0x20) || !indexIs(index) || !opIs(0x41) {
		return plan, false
	}
	count, err := r.I32()
	if err != nil || count < 4 || count > 256 || !opIs(0x49) || !opIs(0x0d) || !indexIs(0) ||
		!opIs(0x0b) || !opIs(0x20) || !indexIs(acc) || !opIs(0x0b) || r.HasNext() {
		return plan, false
	}
	var values [8]arraySumExpr
	var depth int
	var hasRead bool
	for _, item := range instructions[:n] {
		var term arraySumExpr
		switch item.op {
		case 0x20:
			switch item.immediate {
			case 0:
				term.reference = true
			case index:
				term.coefficients[arraySumIndex] = 1
			case acc:
				term.coefficients[arraySumAccumulator] = 1
			default:
				return plan, false
			}
		case 0x41:
			term.coefficients[arraySumConstant] = item.immediate
		default:
			if depth < 2 {
				return plan, false
			}
			a, b := values[depth-2], values[depth-1]
			depth -= 2
			switch item.op {
			case 0xfb:
				if hasRead || !a.reference || b.reference || b.coefficients != [5]uint32{arraySumIndex: 1} {
					return plan, false
				}
				layout, ok := f.gcTypeLayout(item.immediate, wasm.CompArray)
				if !ok || !layout.Type.Final || !layout.PointerFree || !layout.ElemLayout.DirectAccess ||
					layout.Type.Comp.Array.Storage().Val() != wasm.I32 {
					return plan, false
				}
				plan.typeIndex, hasRead = item.immediate, true
				term.coefficients[arraySumElement] = 1
			case 0x6a, 0x6b:
				if a.reference || b.reference {
					return plan, false
				}
				for i := range term.coefficients {
					if item.op == 0x6a {
						term.coefficients[i] = a.coefficients[i] + b.coefficients[i]
					} else {
						term.coefficients[i] = a.coefficients[i] - b.coefficients[i]
					}
				}
			case 0x6c:
				var ok bool
				if a.reference || b.reference {
					return plan, false
				}
				if term, ok = a.multiply(b); !ok {
					return plan, false
				}
			}
		}
		if depth == len(values) {
			return plan, false
		}
		values[depth] = term
		depth++
	}
	coef := values[0].coefficients
	if depth != 1 || !hasRead || coef[arraySumConstant] != 0 || coef[arraySumIndex] != 0 || coef[arraySumAccumulator] != 1 {
		return plan, false
	}
	plan.count, plan.scale, plan.bias = uint32(count), coef[arraySumWeightedElement], coef[arraySumElement]
	return plan, true
}

func (f *fn) emitGCArraySum(plan gcArraySumPlan) {
	// Keep the loop-entry cancellation check on cooperative hosts. The
	// successful path is bounded to 64 vector iterations with no blocking work.
	if f.loopInterruptible() {
		f.emitInterruptCheck(true)
	}
	if reg, _, ok := f.pinReg(0); ok {
		f.recoverLocal(0)
		f.a.MovReg64(X16, reg)
	} else {
		f.ld64(X16, SP, f.localOff(0))
	}
	var misses [10]int
	n := 0
	cold := func(site int) { misses[n] = site; n++ }
	f.resolveExactGCObject(plan.typeIndex, false, cold)
	f.ld32(X17, X10, 8)
	f.cmpImm(X17, plan.count, false)
	cold(f.a.Bcond(condB))
	f.a.AddImm64(X10, X10, gc.PayloadOffset)

	acc := f.allocFReg(0)
	data := f.allocFReg(maskOf(acc))
	weights := f.allocFReg(maskOf(acc, data))
	step := f.allocFReg(maskOf(acc, data, weights))
	f.a.NeonEor16b(acc, acc, acc)
	for lane := range byte(4) {
		f.a.MovImm32(X16, int32(plan.bias+uint32(lane)*plan.scale))
		if lane == 0 {
			f.a.NeonDupGprS(weights, X16)
		} else {
			f.a.NeonInsS(weights, X16, lane)
		}
	}
	f.a.MovImm32(X16, int32(4*plan.scale))
	f.a.NeonDupGprS(step, X16)
	f.a.MovImm32(X17, int32(plan.count/4))
	loop := f.a.Len()
	f.a.LdrQPost(data, X10, 16)
	f.a.NeonMlaS(acc, data, weights)
	if plan.scale != 0 {
		f.a.NeonAddS(weights, weights, step)
	}
	f.a.SubImm32(X17, X17, 1)
	f.patchBranch19(f.a.Cbnz32(X17), loop)
	f.a.NeonAddvS(acc, acc)
	f.a.NeonUmovS(X16, acc, 0)
	for i := uint32(0); i < plan.count%4; i++ {
		f.ld32(X17, X10, int32(i*4))
		index := (plan.count &^ 3) + i
		f.a.MovImm32(X9, int32(plan.bias+index*plan.scale))
		f.a.Madd32(X16, X17, X9, X16)
	}
	f.releaseF(step)
	f.releaseF(weights)
	f.releaseF(data)
	f.releaseF(acc)
	var writes regallocWriteMask
	if regallocCheckEnabled {
		writes = f.checkTerminalWrites()
	}
	if f.singleRegResult {
		f.a.MovReg32(X0, X16)
	} else {
		f.st64(SP, f.spillOff(0), X16)
	}
	f.appendReturnSite(f.a.Branch())
	if regallocCheckEnabled {
		f.checkRestoreWrites(writes)
	}
	// A failed guard reaches the original body before any general-purpose
	// argument or local is changed. It reports the original Wasm trap.
	for _, site := range misses[:n] {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-array-affine-sum")
}
