// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

// InstructionImmediate is the allocation-free classification returned while
// consuming an instruction's encoded immediates.
type InstructionImmediate struct {
	Kind           InstrKind
	Prefix         byte
	Subopcode      uint32
	Index          uint32
	Index2         uint32
	HasMemIndex    bool
	MemIndex       uint32
	MemAlign       uint32
	MemOffset      uint64
	TouchesMemory  bool
	UsesBulkMemory bool
	HasHeapType    bool
	HeapType       HeapType
	HasHeapType2   bool
	HeapType2      HeapType
	Cast           CastOp
}

// ModuleInstructionClassifier caches one module's memarg-width classification
// for allocation-free bytecode walks. Construct it once per walk rather than
// rescanning imported memories for every instruction.
type ModuleInstructionClassifier struct {
	widths      memargWidths
	multiMemory bool
}

// ClassifyInstructionImmediateIntoWithModuleFeatures selects each memarg offset
// width from the memory index encoded by that instruction. It is intended for
// one-shot classification; repeated walks should cache NewModuleInstructionClassifier.
func ClassifyInstructionImmediateIntoWithModuleFeatures(r *Reader, op byte, imm *InstructionImmediate, m *Module, multiMemory bool) error {
	classifier := NewModuleInstructionClassifier(m, multiMemory)
	return classifier.ClassifyInto(r, op, imm)
}

// SkipScalarMemoryImmediate consumes an ordinary scalar load/store memarg when
// a validated body walker needs only its extent, not a decoded instruction.
// It retains the classifier's memory-index grammar and per-memory offset width.
