// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors


package wasm

import (
	"encoding/binary"
)

func (a *ValidatedModuleAnalysis) reset(m *Module) {
	*a = ValidatedModuleAnalysis{funcs: make([]ValidatedFuncFacts, len(m.Code)), module: m}
}

func (a *ValidatedModuleAnalysis) finish() {
	for i := range a.funcs {
		facts := &a.funcs[i]
		// Tree validation does not gather instruction facts. Refuse the whole
		// analysis, including mixed modules, so every consumer uses its fallback.
		if facts.BodyBytes == 0 {
			return
		}
		a.flags |= facts.Flags
	}
	a.valid = true
}

// ValidFor reports whether a successful validation produced this analysis for
// m. Consumers must retain their exact scanner when the identity does not
// match; fixed summaries are proof artifacts, not caller assertions.
func (a *ValidatedModuleAnalysis) ValidFor(m *Module) bool {
	return a != nil && a.valid && a.module == m && len(a.funcs) == len(m.Code)
}

// Func returns a copy of one local function's facts. Use only after ValidFor.
func (a *ValidatedModuleAnalysis) Func(index int) ValidatedFuncFacts { return a.funcs[index] }

// Flags returns the union of all function flags. Use only after ValidFor.
func (a *ValidatedModuleAnalysis) Flags() ValidatedFuncFlags { return a.flags }

// ElemStateCount returns the required element-state slots after ValidFor.
func (a *ValidatedModuleAnalysis) ElemStateCount() uint32 { return a.elemStateCount }

// DataStateCount returns the required data-state slots after ValidFor.
func (a *ValidatedModuleAnalysis) DataStateCount() uint32 { return a.dataStateCount }

func (v *funcValidator) observeValidatedInstruction(f *ValidatedFuncFacts, in *Instruction, segmentCounts *validationSegmentCounts) {
	word := instructionFacts(in.Kind)
	f.Flags |= word &^ validatedInstructionPayload
	if word&validatedInstructionPayload != 0 {
		v.observeValidatedInstructionPayload(f, in, segmentCounts)
	}
}

// observeValidatedInstructionPayload records the uncommon facts that depend on
// an instruction immediate rather than only its kind. The byte-backed validator
// calls this only for kinds whose instruction facts mark the payload.
func (v *funcValidator) observeValidatedInstructionPayload(f *ValidatedFuncFacts, in *Instruction, segmentCounts *validationSegmentCounts) {
	for _, typ := range in.ValTypes() {
		f.observeValType(typ)
	}
	switch in.Kind {
	case InstrMemoryInit, InstrDataDrop:
		segmentCounts.data = max(segmentCounts.data, segmentStateCount(in.Index))
	case InstrTableInit, InstrElemDrop:
		segmentCounts.elem = max(segmentCounts.elem, segmentStateCount(in.Index))
	case InstrCallIndirect, InstrReturnCallIndirect:
		if in.Index2 != 0 {
			f.Flags |= ValidatedFuncUsesReferenceTypes
		}
		v.observeValidatedDynamicCall(f, in.Index)
	case InstrCallRef, InstrReturnCallRef:
		v.observeValidatedDynamicCall(f, in.Index)
	case InstrRefNull, InstrRefTest, InstrRefCast, InstrBrOnCast, InstrBrOnCastFail:
		// The heap immediate distinguishes typed function, GC, and exception
		// references. Keep the fixed summary compact and let these uncommon
		// functions use the exact existing scanner until a sparse heap sidecar
		// is justified by measurements.
		f.Flags |= ValidatedFuncNeedsDetailedRequirements | ValidatedFuncNeedsDetailedAdmission
	}
}

// The table holds the kind's fixed flags and its need for immediate inspection.
func instructionFacts(kind InstrKind) ValidatedFuncFlags {
	offset := int(kind) * 4
	return ValidatedFuncFlags(binary.LittleEndian.Uint32([]byte(validatedInstructionWords)[offset : offset+4]))
}

func (f *ValidatedFuncFacts) observe(kind InstrKind) {
	f.Flags |= instructionFacts(kind) &^ validatedInstructionPayload
}

func saturatingUint32(n int) uint32 {
	if uint64(n) >= uint64(^uint32(0)) {
		return ^uint32(0)
	}
	return uint32(n)
}
