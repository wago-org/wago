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
)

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
