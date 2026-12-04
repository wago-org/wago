// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "github.com/wago-org/wago/src/core/compiler/wasm"

type affineSumPlan struct {
	scale, bias       uint32
	oddScale, oddBias uint32 // adjustments on odd counter values
}

type affineExpression struct {
	coefficients [2]uint32
	constant     uint32
}

func (v affineExpression) isConstant() bool {
	return v.coefficients == [2]uint32{}
}

func (v affineExpression) times(scale uint32) affineExpression {
	return affineExpression{
		coefficients: [2]uint32{v.coefficients[0] * scale, v.coefficients[1] * scale},
		constant:     v.constant * scale,
	}
}

func combineAffine(op byte, a, b affineExpression) (affineExpression, bool) {
	if op == 0x6c {
		if a.isConstant() {
			a, b = b, a
		}
		if !b.isConstant() {
			return affineExpression{}, false
		}
		return a.times(b.constant), true
	}
	if op == 0x6b {
		b = b.times(^uint32(0))
	}
	return affineExpression{
		coefficients: [2]uint32{a.coefficients[0] + b.coefficients[0], a.coefficients[1] + b.coefficients[1]},
		constant:     a.constant + b.constant,
	}, true
}

// planAffineSum proves the entire function computes a modular affine sum
// starting at zero. Only local reads, constants and nontrapping arithmetic
// may occur before the two recognized local writes and conditional backedge.
func (f *fn) planAffineSum(code []byte) (affineSumPlan, bool) {
	if len(code) < 22 || len(code) > 128 || !f.opt(optLinearIntegerTree) ||
		f.localBase != 0 || len(f.customInstructions) != 0 ||
		f.nParams != 1 || f.ft.Params[0] != wasm.I32 ||
		len(f.ft.Results) != 1 || f.ft.Results[0] != wasm.I32 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return affineSumPlan{}, false
	}
	r := wasm.ReaderFrom(code)
	var stack [6]affineExpression
	var locals [2]uint32
	top := 0
	for {
		op, err := r.Byte()
		if err != nil {
			return affineSumPlan{}, false
		}
		switch op {
		case 0x20: // local.get
			index, err := r.U32()
			if err != nil || index == 0 || uint64(index) >= uint64(len(f.localType)) || f.localType[index] != mtI32 || top == len(stack) {
				return affineSumPlan{}, false
			}
			slot := 0
			if locals[0] != 0 && locals[0] != index {
				slot++
			}
			if locals[slot] != 0 && locals[slot] != index {
				return affineSumPlan{}, false
			}
			locals[slot] = index
			stack[top] = affineExpression{}
			stack[top].coefficients[slot] = 1
			top++
		case 0x23: // global.get
			index, err := r.U32()
			if err != nil || top == len(stack) {
				return affineSumPlan{}, false
			}
			value, ok := f.immutableGlobalValue(index)
			if !ok || value.typ != mtI32 {
				return affineSumPlan{}, false
			}
			stack[top] = affineExpression{constant: uint32(value.cval)}
			top++
		case 0x41: // i32.const
			value, err := r.I32()
			if err != nil || top == len(stack) {
				return affineSumPlan{}, false
			}
			stack[top] = affineExpression{constant: uint32(value)}
			top++
		case 0x6a, 0x6b, 0x6c: // add, sub, mul
			if top < 2 {
				return affineSumPlan{}, false
			}
			top--
			value, ok := combineAffine(op, stack[top-1], stack[top])
			if !ok {
				return affineSumPlan{}, false
			}
			stack[top-1] = value
		case 0x71: // and may introduce a parity-controlled affine term
			return f.planParityAffineSum(code)
		case 0x21: // local.set
			accumulator, err := r.U32()
			if err != nil || top != 1 || accumulator == 0 {
				return affineSumPlan{}, false
			}
			counter, ok := f.readAffineSumLatch(&r, accumulator)
			if !ok {
				return affineSumPlan{}, false
			}
			expression := stack[0]
			var scale, accum uint32
			for slot, index := range locals {
				switch index {
				case 0:
				case accumulator:
					accum = expression.coefficients[slot]
				case counter:
					scale = expression.coefficients[slot]
				default:
					return affineSumPlan{}, false
				}
			}
			if accum != 1 {
				return affineSumPlan{}, false
			}
			return affineSumPlan{scale: scale, bias: expression.constant}, true
		default:
			return affineSumPlan{}, false
		}
	}
}

// planParityAffineSum matches acc += (i&1 != 0 ? odd(i) : even(i)). Arms
// may read the induction local and apply wrapping constant arithmetic.
func (f *fn) planParityAffineSum(code []byte) (affineSumPlan, bool) {
	r := wasm.ReaderFrom(code)
	opIs := func(want byte) bool { op, err := r.Byte(); return err == nil && op == want }
	localGet := func() (uint32, bool) {
		if !opIs(0x20) {
			return 0, false
		}
		index, err := r.U32()
		return index, err == nil && index != 0 && uint64(index) < uint64(len(f.localType)) && f.localType[index] == mtI32
	}
	acc, ok := localGet()
	if !ok {
		return affineSumPlan{}, false
	}
	index, ok := localGet()
	if !ok || index == acc || !opIs(0x41) {
		return affineSumPlan{}, false
	}
	mask, err := r.I32()
	if err != nil || mask != 1 || !opIs(0x71) || !opIs(0x04) || !opIs(0x7f) {
		return affineSumPlan{}, false
	}
	odd, ok := readParityAffineArm(&r, index, 0x05)
	if !ok {
		return affineSumPlan{}, false
	}
	even, ok := readParityAffineArm(&r, index, 0x0b)
	if !ok || !opIs(0x6a) || !opIs(0x21) {
		return affineSumPlan{}, false
	}
	written, err := r.U32()
	if err != nil || written != acc {
		return affineSumPlan{}, false
	}
	counter, ok := f.readAffineSumLatch(&r, acc)
	if !ok || counter != index {
		return affineSumPlan{}, false
	}
	return affineSumPlan{
		scale: even.coefficients[0], bias: even.constant,
		oddScale: odd.coefficients[0] - even.coefficients[0], oddBias: odd.constant - even.constant,
	}, true
}

func readParityAffineArm(r *wasm.Reader, index uint32, end byte) (affineExpression, bool) {
	var stack [6]affineExpression
	depth := 0
	for {
		op, err := r.Byte()
		if err != nil {
			return affineExpression{}, false
		}
		if op == end {
			return stack[0], depth == 1
		}
		switch op {
		case 0x20:
			local, err := r.U32()
			if err != nil || local != index || depth == len(stack) {
				return affineExpression{}, false
			}
			stack[depth] = affineExpression{coefficients: [2]uint32{1}}
			depth++
		case 0x41:
			constant, err := r.I32()
			if err != nil || depth == len(stack) {
				return affineExpression{}, false
			}
			stack[depth] = affineExpression{constant: uint32(constant)}
			depth++
		case 0x6a, 0x6b, 0x6c:
			if depth < 2 {
				return affineExpression{}, false
			}
			depth--
			result, ok := combineAffine(op, stack[depth-1], stack[depth])
			if !ok {
				return affineExpression{}, false
			}
			stack[depth-1] = result
		default:
			return affineExpression{}, false
		}
	}
}

func (f *fn) readAffineSumLatch(r *wasm.Reader, accumulator uint32) (uint32, bool) {
	opIs := func(want byte) bool { op, err := r.Byte(); return err == nil && op == want }
	immIs := func(want uint32) bool { value, err := r.U32(); return err == nil && value == want }
	if !opIs(0x20) {
		return 0, false
	}
	counter, err := r.U32()
	if err != nil || counter == 0 || counter == accumulator || uint64(counter) >= uint64(len(f.localType)) || f.localType[counter] != mtI32 {
		return 0, false
	}
	if !opIs(0x41) {
		return 0, false
	}
	step, err := r.I32()
	if err != nil || step != 1 || !opIs(0x6a) {
		return 0, false
	}
	assignment, err := r.Byte()
	if err != nil || !immIs(counter) {
		return 0, false
	}
	switch assignment {
	case 0x21: // local.set followed by local.get
		if !opIs(0x20) || !immIs(counter) {
			return 0, false
		}
	case 0x22: // local.tee
	default:
		return 0, false
	}
	return counter, opIs(0x20) && immIs(0) && opIs(0x49) &&
		opIs(0x0d) && immIs(0) && opIs(0x0b) &&
		opIs(0x20) && immIs(accumulator) && opIs(0x0b) && !r.HasNext()
}

func (f *fn) affineSumInput(index uint32) Reg {
	input := storage{kind: stLocalRef, typ: mtI32, idx: index}
	if reg, _, ok := f.pinReg(int(index)); ok {
		f.recoverLocal(int(index))
		input.kind, input.reg = stLocalReg, reg
	}
	f.pushValue(input)
	return f.materialize(f.popValue())
}

func (f *fn) emitAffineSum(plan affineSumPlan, tail bool) error {
	// The entry retains its ordinary cancellation check. This replacement
	// executes a bounded instruction sequence with no loop or side effects.
	count := f.affineSumInput(0)
	if tail {
		f.a.MovReg32(count, count)
	} else {
		// The recognized loop body runs once even if the bound is zero.
		f.cmpImm(count, 0, false)
		f.a.Csinc32(count, count, ZR, condNE)
	}

	// The product for the triangular number fits for every nonzero u32.
	// At zero, multiplying by zero also gives the right value.
	sum := f.allocReg(maskOf(count))
	if plan.scale == 0 {
		f.a.MovImm32(sum, 0)
	} else {
		f.a.SubImm64(sum, count, 1)
		f.a.Mul64(sum, sum, count)
		f.a.LsrImm(sum, sum, 1, false)
		if plan.scale != 1 {
			scale := f.allocReg(maskOf(count) | maskOf(sum))
			f.a.MovImm32(scale, int32(plan.scale))
			f.a.Mul32(sum, sum, scale)
			f.release(scale)
		}
	}
	if plan.bias != 0 {
		bias := f.allocReg(maskOf(count) | maskOf(sum))
		f.a.MovImm32(bias, int32(plan.bias))
		f.a.Madd32(sum, count, bias, sum)
		f.release(bias)
	}
	if plan.oddScale != 0 || plan.oddBias != 0 {
		// The first m odd numbers sum to m², where m = floor(count/2).
		f.a.LsrImm32(count, count, 1)
		coefficient := f.allocReg(maskOf(count, sum))
		if plan.oddScale != 0 {
			square := f.allocReg(maskOf(count, sum, coefficient))
			f.a.Mul32(square, count, count)
			f.a.MovImm32(coefficient, int32(plan.oddScale))
			f.a.Madd32(sum, square, coefficient, sum)
			f.release(square)
		}
		if plan.oddBias != 0 {
			f.a.MovImm32(coefficient, int32(plan.oddBias))
			f.a.Madd32(sum, count, coefficient, sum)
		}
		f.release(coefficient)
		f.stats.peep("parity-affine-sum-loop")
	}
	f.a.MovReg32(sum, sum)
	f.release(count)
	if tail {
		f.pinned = f.pinned.add(sum)
		initial := f.affineSumInput(1)
		f.a.Add32(sum, sum, initial)
		f.release(initial)
		f.pinned = f.pinned.remove(sum)
		f.stats.peep("affine-sum-tail")
	} else {
		f.stats.peep("affine-sum-loop")
	}
	f.pushReg(sum, mtI32)
	end := wasm.ReaderFrom([]byte{0x0b})
	return f.bodyLoop(&end, 0)
}
