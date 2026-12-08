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

func (f *fn) planAffineTailSum(code []byte) (affineSumPlan, bool) {
	if !f.opt(optLinearIntegerTree) || f.localBase != 0 || len(f.customInstructions) != 0 ||
		!affineTailSignature(f.ft) ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return affineSumPlan{}, false
	}
	return inspectAffineTailSum(code, f.traceFuncIdx)
}

func affineTailSignature(ft *wasm.CompType) bool {
	return ft != nil && len(ft.Params) == 2 && ft.Params[0] == wasm.I32 && ft.Params[1] == wasm.I32 &&
		len(ft.Results) == 1 && ft.Results[0] == wasm.I32
}

// Recognize f(n, acc) = if n == 0 then acc else f(n-1, acc + scale*n + bias).
// Only nontrapping i32 arithmetic can contribute to the recursive arguments.
func inspectAffineTailSum(code []byte, self uint32) (affineSumPlan, bool) {
	if len(code) > 128 {
		return affineSumPlan{}, false
	}
	r := wasm.ReaderFrom(code)
	op, err := r.Byte()
	if err != nil || op != 0x20 {
		return affineSumPlan{}, false
	}
	index, err := r.U32()
	if err != nil || index != 0 {
		return affineSumPlan{}, false
	}
	op, err = r.Byte()
	if err != nil || op != 0x45 {
		return affineSumPlan{}, false
	}
	op, err = r.Byte()
	if err != nil || op != 0x04 {
		return affineSumPlan{}, false
	}
	blockType, err := r.Byte()
	if err != nil || blockType != 0x7f {
		return affineSumPlan{}, false
	}
	op, err = r.Byte()
	if err != nil || op != 0x20 {
		return affineSumPlan{}, false
	}
	index, err = r.U32()
	if err != nil || index != 1 {
		return affineSumPlan{}, false
	}
	op, err = r.Byte()
	if err != nil || op != 0x05 {
		return affineSumPlan{}, false
	}
	var stack [6]affineExpression
	top := 0
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			break
		}
		switch op {
		case 0x20:
			index, err := r.U32()
			if err != nil || index > 1 || top == len(stack) {
				return affineSumPlan{}, false
			}
			stack[top] = affineExpression{}
			stack[top].coefficients[index] = 1
			top++
		case 0x41:
			value, err := r.I32()
			if err != nil || top == len(stack) {
				return affineSumPlan{}, false
			}
			stack[top] = affineExpression{constant: uint32(value)}
			top++
		case 0x6a, 0x6b, 0x6c:
			if top < 2 {
				return affineSumPlan{}, false
			}
			top--
			value, ok := combineAffine(op, stack[top-1], stack[top])
			if !ok {
				return affineSumPlan{}, false
			}
			stack[top-1] = value
		case 0x12:
			target, err := r.U32()
			if err != nil || target != self || top != 2 ||
				stack[0] != (affineExpression{coefficients: [2]uint32{1, 0}, constant: ^uint32(0)}) ||
				stack[1].coefficients[1] != 1 {
				return affineSumPlan{}, false
			}
			endIf, err := r.Byte()
			if err != nil || endIf != 0x0b {
				return affineSumPlan{}, false
			}
			endFunction, err := r.Byte()
			if err != nil || endFunction != 0x0b || r.HasNext() {
				return affineSumPlan{}, false
			}
			// Convert the sum over [1, n] to the emitter's [0, n).
			scale := stack[1].coefficients[0]
			return affineSumPlan{scale: scale, bias: stack[1].constant + scale}, true
		default:
			return affineSumPlan{}, false
		}
	}
	return affineSumPlan{}, false
}
