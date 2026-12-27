// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
)

// functionEmissionScratch is reused after each function image is committed.
// Both framed lowerers use the same expression storage.
type functionEmissionScratch struct {
	code         []byte
	savedCode    []byte
	borrowedCode bool
	tape         expressionScratch
	emitter      integerEmitter
}

func (s *functionEmissionScratch) startFunction(nlocals int, mode emissionMode) *integerEmitter {
	f := &s.emitter
	if mode.customInstructions != nil {
		// A full-access plugin can retain the raw encoder. Keep that encoder
		// scoped to its function while sharing the internal operand tape.
		f = new(integerEmitter)
	}
	s.tape.Reset()
	*f = integerEmitter{
		target:      target{nlocals: nlocals, mode: mode},
		expressions: &s.tape,
	}
	f.a.B = s.code
	return f
}

// Tape expressions execute only between barriers. At effects and control
// transfers, values that survive the instruction return to frame homes.
func (f *integerEmitter) startExpressionInstruction(op byte, spill func(int) int32, paired bool) {
	if !f.expressions.StartInstruction() || len(f.expressions.Roots()) != 0 && !tapeInstruction(op) {
		f.flushExpressions(spill, paired)
	}
}

func tapeInstruction(op byte) bool {
	switch op {
	case 0x01, 0x04, 0x0d, 0x0e, 0x1a, 0x20, 0x21, 0x22, 0x41, 0x42:
		return true
	case 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f,
		0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37,
		0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e:
		return true
	default:
		operation, _ := shared.DecodeIntegerOpcode(op)
		if operation != shared.IntNone {
			return !integerDivision(operation)
		}
		_, _, _, _, ok := integerConversionOpcode(op)
		return ok
	}
}

func integerDivision(op shared.IntOp) bool {
	return op >= shared.IntDivU && op <= shared.IntRemS
}

func (f *integerEmitter) pushExpression(slot int, kind shared.ExpressionKind, wide bool, bits int64) {
	id := f.expressions.Add(shared.Expression{Kind: kind, Wide: wide, Payload: bits})
	f.recordExpressionOrigin(id)
	f.expressions.Push(slot, id)
}

func (f *integerEmitter) applyExpression(op shared.IntOp, wide, unary, resultWide bool, slot int, spill func(int) int32, paired bool) {
	var right shared.OperandID
	if !unary {
		right = f.expressions.Take(slot + 1)
	}
	left := f.expressions.Take(slot)
	// Frame operands can be overwritten by the next push. Consume them
	// immediately rather than storing a reference to a reusable stack slot.
	if left == 0 || (!unary && right == 0) {
		if left != 0 {
			f.emitExpression(left, 0)
		} else {
			f.Load(5, spill(slot), wide)
		}
		if !unary {
			if right != 0 {
				f.emitExpressionRight(right, 1)
			} else {
				f.profileOpcode(f.sourcePC)
				f.Load(6, spill(slot+1), wide)
			}
		}
		f.profileOpcode(f.sourcePC)
		if unary {
			f.unaryOperation(op, 5, wide, resultWide)
		} else {
			f.pureBinaryOperation(op, 5, 6, wide)
		}
		f.storeExpression(spill(slot), resultWide, paired)
		return
	}
	id, depth := f.expressions.Apply(op, wide, resultWide, left, right)
	f.recordExpressionOrigin(id)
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
		f.emitExpressionOrigin(id)
		f.Load(reg, int32(v.Payload), v.Wide)
	case shared.ExpressionConstant:
		f.emitExpressionOrigin(id)
		f.Constant(reg, v.Payload, v.Wide)
	case shared.ExpressionOperation:
		left, right := shared.UnpackOperandPair(v.Payload)
		f.emitExpression(left, index)
		if right == 0 {
			f.emitExpressionOrigin(id)
			f.unaryOperation(v.Op, reg, v.InputWide, v.Wide)
			return
		}
		if rv := f.expressions.Value(right); rv.Kind == shared.ExpressionConstant && !profileEnabled && !f.mode.referenceFunctions {
			if f.tryPureBinaryImmediate(v.Op, reg, rv.Payload, v.InputWide) {
				f.emitExpressionOrigin(id)
				return
			}
		}
		f.emitExpressionRight(right, index+1)
		f.emitExpressionOrigin(id)
		f.pureBinaryOperation(v.Op, reg, expressionRegisters[index+1], v.InputWide)
	}
}

func (f *integerEmitter) tryPureBinaryImmediate(op shared.IntOp, reg uint8, payload int64, wide bool) bool {
	r := enc.Reg(reg)
	imm := payload
	if !wide {
		imm = int64(int32(payload))
	}
	switch op {
	case shared.IntAdd:
		if imm < -2048 || imm > 2047 {
			return false
		}
		if wide {
			f.a.Addi(r, r, int32(imm))
		} else {
			f.a.Addiw(r, r, int32(imm))
			f.NormalizeI32(reg)
		}
		return true
	case shared.IntSub:
		neg := -imm
		if neg < -2048 || neg > 2047 {
			return false
		}
		if wide {
			f.a.Addi(r, r, int32(neg))
		} else {
			f.a.Addiw(r, r, int32(neg))
			f.NormalizeI32(reg)
		}
		return true
	case shared.IntAnd:
		if imm < -2048 || imm > 2047 {
			return false
		}
		f.a.Andi(r, r, int32(imm))
		if !wide && imm < 0 {
			f.NormalizeI32(reg)
		}
		return true
	case shared.IntXor:
		if imm < -2048 || imm > 2047 {
			return false
		}
		f.a.Xori(r, r, int32(imm))
		if !wide && imm < 0 {
			f.NormalizeI32(reg)
		}
		return true
	case shared.IntShl:
		if wide {
			f.a.Slli(r, r, uint8(payload&63))
		} else {
			f.a.Slliw(r, r, uint8(payload&31))
			f.NormalizeI32(reg)
		}
		return true
	case shared.IntShrU:
		if wide {
			f.a.Srli(r, r, uint8(payload&63))
		} else {
			c := uint8(payload & 31)
			f.a.Srliw(r, r, c)
			if c == 0 {
				f.NormalizeI32(reg)
			}
		}
		return true
	case shared.IntShrS:
		if wide {
			f.a.Srai(r, r, uint8(payload&63))
		} else {
			f.a.Sraiw(r, r, uint8(payload&31))
			f.NormalizeI32(reg)
		}
		return true
	}
	return false
}

func (f *integerEmitter) writeExpression(home int32, id shared.OperandID, wide, paired bool) {
	f.emitExpression(id, 0)
	f.storeExpression(home, wide, paired)
	f.profileOpcode(f.sourcePC)
}

func (f *integerEmitter) storeExpression(home int32, wide, paired bool) {
	f.Store(home, 5, wide || paired)
	if paired {
		f.Store(home+8, uint8(enc.Zero), true)
	}
}

// Load the condition or table selector in X5, leaving branch operands in
// their canonical frame homes for either successor.
func (f *integerEmitter) controlExpression(slot int, spill func(int) int32, paired bool) {
	value := f.expressions.Take(slot)
	f.materializeExpressionRoots(spill, paired)
	if value == 0 {
		f.Load(5, spill(slot), false)
	} else {
		f.emitExpression(value, 0)
		f.profileOpcode(f.sourcePC)
	}
	f.expressions.Reset()
}

// memoryExpressions supplies X5 and, for stores, X6 at the bounds-check
// boundary. Values surviving the access are materialized before it can trap.
func (f *integerEmitter) memoryExpressions(slot int, address64, wide, store, paired bool, spill func(int) int32) {
	if len(f.expressions.Roots()) == 0 {
		if store {
			f.Load(6, spill(slot+1), wide)
		}
		f.Load(5, spill(slot), address64)
		return
	}
	var value shared.OperandID
	if store {
		value = f.expressions.Take(slot + 1)
	}
	address := f.expressions.Take(slot)
	f.materializeExpressionRoots(spill, paired)
	if address == 0 {
		f.Load(5, spill(slot), address64)
	} else {
		f.emitExpression(address, 0)
	}
	if store {
		if value == 0 {
			f.Load(6, spill(slot+1), wide)
		} else {
			f.emitExpressionRight(value, 1)
		}
	}
	f.profileOpcode(f.sourcePC)
	f.expressions.Reset()
}

// Store a deferred operand directly into a local. Older tape roots may still
// read that local's previous value, so materialize them before the store.
func (f *integerEmitter) storeLocalExpression(home int32, slot int, wide, paired, tee bool, spill func(int) int32) bool {
	value := f.expressions.Take(slot)
	f.materializeExpressionRoots(spill, paired)
	if value == 0 {
		f.expressions.Reset()
		return false
	}
	f.emitExpression(value, 0)
	f.profileOpcode(f.sourcePC)
	f.storeExpression(home, wide, paired)
	f.expressions.Reset()
	if tee {
		f.pushExpression(slot, shared.ExpressionFrame, wide, int64(home))
	}
	return true
}

func (f *integerEmitter) materializeExpressionRoots(spill func(int) int32, paired bool) {
	for _, root := range f.expressions.Roots() {
		f.writeExpression(spill(root.Slot), root.Value, f.expressions.Value(root.Value).Wide, paired)
	}
}

func (f *integerEmitter) flushExpressions(spill func(int) int32, paired bool) {
	f.materializeExpressionRoots(spill, paired)
	f.expressions.Reset()
}
