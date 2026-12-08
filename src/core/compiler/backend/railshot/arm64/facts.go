// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// valueFacts is bounded semantic provenance carried directly by a Valent node.
// It shares one metadata byte with GC/EH root state, so facts neither allocate
// nor enlarge the operand-stack arena. Facts describe the value, not its current
// register or slot, and therefore survive materialization and spills.
type valueFacts uint8

const (
	factUpper32Zero valueFacts = 1 << iota
	factBoolean
	storageGCRoot
	storageEHRoot
	factNonZero
	valueFactMask      = factUpper32Zero | factBoolean | factNonZero
	localFactEpochStep = valueFacts(1 << 5)
	localFactEpochMask = valueFacts(7 << 5)
)

func (st *storage) setEHRoot(root bool) {
	if root {
		st.meta |= uint8(storageEHRoot)
	} else {
		st.meta &^= uint8(storageEHRoot)
	}
}

const deferredFactI32Only valueFacts = 1 << 7

// Unknown operations retain no facts. The extra table bit restricts ordinary
// integer results to W-register lowering and never enters operand metadata.
var deferredOpFacts = [256]valueFacts{
	opAdd:    factUpper32Zero | deferredFactI32Only,
	opSub:    factUpper32Zero | deferredFactI32Only,
	opAnd:    factUpper32Zero | deferredFactI32Only,
	opOr:     factUpper32Zero | deferredFactI32Only,
	opXor:    factUpper32Zero | deferredFactI32Only,
	opShl:    factUpper32Zero | deferredFactI32Only,
	opShrU:   factUpper32Zero | deferredFactI32Only,
	opShrS:   factUpper32Zero | deferredFactI32Only,
	opRotl:   factUpper32Zero | deferredFactI32Only,
	opRotr:   factUpper32Zero | deferredFactI32Only,
	opMul:    factUpper32Zero | deferredFactI32Only,
	opDivU:   factUpper32Zero | deferredFactI32Only,
	opDivS:   factUpper32Zero | deferredFactI32Only,
	opRemU:   factUpper32Zero | deferredFactI32Only,
	opRemS:   factUpper32Zero | deferredFactI32Only,
	opClz:    factUpper32Zero | deferredFactI32Only,
	opCtz:    factUpper32Zero | deferredFactI32Only,
	opPopcnt: factUpper32Zero | deferredFactI32Only,
	opWrap:   factUpper32Zero,
	opZExt32: factUpper32Zero,
	opEq:     factUpper32Zero | factBoolean,
	opNe:     factUpper32Zero | factBoolean,
	opLtS:    factUpper32Zero | factBoolean,
	opLtU:    factUpper32Zero | factBoolean,
	opGtS:    factUpper32Zero | factBoolean,
	opGtU:    factUpper32Zero | factBoolean,
	opLeS:    factUpper32Zero | factBoolean,
	opLeU:    factUpper32Zero | factBoolean,
	opGeS:    factUpper32Zero | factBoolean,
	opGeU:    factUpper32Zero | factBoolean,
	opEqz:    factUpper32Zero | factBoolean,
	opFEq:    factUpper32Zero | factBoolean,
	opFNe:    factUpper32Zero | factBoolean,
	opFLt:    factUpper32Zero | factBoolean,
	opFGt:    factUpper32Zero | factBoolean,
	opFLe:    factUpper32Zero | factBoolean,
	opFGe:    factUpper32Zero | factBoolean,
}
