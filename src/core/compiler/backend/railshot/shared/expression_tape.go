// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

// ExpressionTape holds pending values of an operand stack. Roots
// stay in stack order and reference records in a bounded, pointer-free slab.
// Storage outside the tape remains in the caller's canonical operand homes.
type ExpressionTape struct {
	values                [64]Expression
	roots                 [32]ExpressionRoot
	valuesUsed, rootsUsed int
}

type ExpressionRoot struct {
	Slot  int
	Value OperandID
}

type Expression struct {
	Kind    ExpressionKind
	Wide    bool
	Op      IntOp
	Depth   uint8
	Payload int64
}

type ExpressionKind uint8

const (
	ExpressionFrame ExpressionKind = iota
	ExpressionConstant
	ExpressionBinary
)

// StartInstruction clears unreachable records when the tape has no live roots.
// It reports whether there is room for one more expression.
func (t *ExpressionTape) StartInstruction() bool {
	if t.rootsUsed == 0 {
		t.valuesUsed = 0
	}
	return t.rootsUsed < len(t.roots) && t.valuesUsed < len(t.values)
}

func (t *ExpressionTape) Add(v Expression) OperandID {
	id := NewOperandID(0, t.valuesUsed)
	t.values[t.valuesUsed] = v
	t.valuesUsed++
	return id
}

// Join appends a pure binary expression over already deferred operands.
func (t *ExpressionTape) Join(op IntOp, wide bool, left, right OperandID) (OperandID, uint8) {
	depth := 1 + max(t.Value(left).Depth, t.Value(right).Depth)
	payload := PackOperandPair(left, right)
	return t.Add(Expression{Kind: ExpressionBinary, Wide: wide, Op: op, Depth: depth, Payload: payload}), depth
}

func (t *ExpressionTape) Push(slot int, id OperandID) {
	t.roots[t.rootsUsed] = ExpressionRoot{Slot: slot, Value: id}
	t.rootsUsed++
}

// Take removes the top deferred value if the given stack slot has one.
func (t *ExpressionTape) Take(slot int) OperandID {
	if t.rootsUsed == 0 || t.roots[t.rootsUsed-1].Slot != slot {
		return 0
	}
	t.rootsUsed--
	return t.roots[t.rootsUsed].Value
}

func (t *ExpressionTape) Value(id OperandID) Expression { return t.values[id.Slot()] }
func (t *ExpressionTape) Roots() []ExpressionRoot       { return t.roots[:t.rootsUsed] }
func (t *ExpressionTape) Reset()                        { t.valuesUsed, t.rootsUsed = 0, 0 }
