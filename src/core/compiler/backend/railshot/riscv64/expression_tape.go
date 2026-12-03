// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo

package riscv64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
)

// Tape expressions execute only between barriers. Local writes, frame exits,
// effects, traps and control transfers first restore the canonical stack homes.
func (f *integerEmitter) startExpressionInstruction(op byte, spill func(int) int32, paired bool) {
	if !f.expressions.StartInstruction() || len(f.expressions.Roots()) != 0 && !tapeInstruction(op) {
		f.flushExpressions(spill, paired)
	}
}

func tapeInstruction(op byte) bool {
	switch op {
	case 0x01, 0x1a, 0x20, 0x41, 0x42:
		return true
	default:
		_, _, ok := shared.ScalarOpcode(op)
		return ok
	}
}

func (f *integerEmitter) pushExpression(slot int, kind shared.ExpressionKind, wide bool, bits int64) {
	f.expressions.Push(slot, f.expressions.Add(shared.Expression{Kind: kind, Wide: wide, Payload: bits}))
}

func (f *integerEmitter) binaryExpression(op shared.IntOp, wide, resultWide bool, slot int, spill func(int) int32, paired bool) {
	right := f.expressions.Take(slot + 1)
	left := f.expressions.Take(slot)
	// Frame operands can be overwritten by the next push. Consume them
	// immediately rather than storing a reference to a reusable stack slot.
	if left == 0 || right == 0 {
		if left != 0 {
			f.emitExpression(left, 0)
		} else {
			f.Load(5, spill(slot), wide)
		}
		if right != 0 {
			f.emitExpressionRight(right, 1)
		} else {
			f.Load(6, spill(slot+1), wide)
		}
		f.Binary(op, wide, 5, 5, shared.ScalarOperand{Kind: shared.ScalarRegister, Reg: 6})
		f.storeExpression(spill(slot), resultWide, paired)
		return
	}
	id, depth := f.expressions.Join(op, wide, left, right)
	// Leave one register available when a deferred tree is the right operand.
	if int(depth) >= len(expressionRegisters)-1 {
		f.writeExpression(spill(slot), id, resultWide, paired)
		return
	}
	f.expressions.Push(slot, id)
}

var expressionRegisters = [...]uint8{5, 6, 7, 9, 10}

func (f *integerEmitter) emitExpressionRight(id shared.OperandID, index int) {
	if regallocCheckEnabled {
		saved := f.checkProtectRead(expressionRegisters[index-1], false)
		f.emitExpression(id, index)
		f.checkRestoreRead(saved)
	} else {
		f.emitExpression(id, index)
	}
}

func (f *integerEmitter) emitExpression(id shared.OperandID, index int) {
	v := f.expressions.Value(id)
	reg := expressionRegisters[index]
	switch v.Kind {
	case shared.ExpressionFrame:
		f.Load(reg, int32(v.Payload), v.Wide)
	case shared.ExpressionConstant:
		f.Constant(reg, v.Payload, v.Wide)
	case shared.ExpressionBinary:
		left, right := shared.UnpackOperandPair(v.Payload)
		f.emitExpression(left, index)
		f.emitExpressionRight(right, index+1)
		f.Binary(v.Op, v.Wide, reg, reg, shared.ScalarOperand{Kind: shared.ScalarRegister, Reg: expressionRegisters[index+1]})
	}
}

func (f *integerEmitter) writeExpression(home int32, id shared.OperandID, wide, paired bool) {
	f.emitExpression(id, 0)
	f.storeExpression(home, wide, paired)
}

func (f *integerEmitter) storeExpression(home int32, wide, paired bool) {
	f.Store(home, 5, wide || paired)
	if paired {
		f.Store(home+8, uint8(enc.Zero), true)
	}
}

func (f *integerEmitter) flushExpressions(spill func(int) int32, paired bool) {
	for _, root := range f.expressions.Roots() {
		v := f.expressions.Value(root.Value)
		wide := v.Wide && !(v.Kind == shared.ExpressionBinary && v.Op >= shared.IntEq && v.Op <= shared.IntGeU)
		f.writeExpression(spill(root.Slot), root.Value, wide, paired)
	}
	f.expressions.Reset()
}
