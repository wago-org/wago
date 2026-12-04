// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"encoding/binary"
	"github.com/wago-org/wago/internal/buildfeatures"
)

// ValidatedFuncFlags are architecture-neutral facts gathered while a function
// body is being validated. They describe only successfully validated code.
type ValidatedFuncFlags uint32

const (
	ValidatedFuncHasControl ValidatedFuncFlags = 1 << iota
	ValidatedFuncHasLoop
	ValidatedFuncHasDirectCall
	ValidatedFuncHasIndirectCall
	ValidatedFuncHasCallRef
	ValidatedFuncHasTailCall
	ValidatedFuncTouchesMemory
	ValidatedFuncTouchesTable
	ValidatedFuncTouchesGlobal
	ValidatedFuncUsesSIMD
	ValidatedFuncUsesThreads
	ValidatedFuncUsesBulkMemory
	ValidatedFuncUsesSignExtension
	ValidatedFuncUsesSaturatingTrunc
	ValidatedFuncUsesReferenceTypes
	ValidatedFuncUsesTypedFunctionReferences
	ValidatedFuncUsesGC
	ValidatedFuncUsesExceptionHandling
	ValidatedFuncUsesMemoryGrow
	ValidatedFuncUsesTableGrow
	ValidatedFuncUsesRefFunc
	ValidatedFuncUsesAtomicWait
	ValidatedFuncMayAllocate
	ValidatedFuncMayCollect
	ValidatedFuncDynamicReferenceCall
	ValidatedFuncUsesNonAtomicMemory
	// ValidatedFuncNeedsDetailedRequirements marks an instruction whose exact
	// persisted feature or footprint facts need more than the fixed summary.
	ValidatedFuncNeedsDetailedRequirements
	// ValidatedFuncNeedsDetailedAdmission marks proposal/product code that must
	// still pass through the frontend's contextual body admission scanner.
	ValidatedFuncNeedsDetailedAdmission
	// Type-indexed block encodings require multi-value even with zero results.
	ValidatedFuncUsesMultiValue
	// The atomic wait family includes notify. This flag identifies waits
	// that need an additional timeout slot in a native helper.
	ValidatedFuncUsesAtomicWaitTimeout
)

// ValidatedFuncFacts is the fixed, always-present summary produced for one
// successfully validated local function. Variable-sized facts belong in
// module-owned sidecars rather than per-function slices.
type ValidatedFuncFacts struct {
	Flags     ValidatedFuncFlags
	BodyBytes uint32
}

// ValidatedModuleAnalysis owns transient facts gathered by validation. Storage
// is private; accessors return values. The compilation phase must keep Module
// and its nested storage immutable from validation through the last consumer.
// It is not retained by Module. Mutation requires fresh validation.
type ValidatedModuleAnalysis struct {
	funcs          []ValidatedFuncFacts
	flags          ValidatedFuncFlags
	elemStateCount uint32
	dataStateCount uint32
	module         *Module
	features       ValidationFeatures
	limits         ValidationLimits
	valid          bool
}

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

// ValidatedWithConfig reports whether validation used the same module, feature
// grammar and resource limits. Borrowed facts require immutable source storage.
func (a *ValidatedModuleAnalysis) ValidatedWithConfig(m *Module, features ValidationFeatures, limits ValidationLimits) bool {
	return a.ValidFor(m) && a.features == features && a.limits == normalizedValidationLimits(limits)
}

// FuncCount returns the number of local function summaries.
func (a *ValidatedModuleAnalysis) FuncCount() int { return len(a.funcs) }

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

func (v *funcValidator) observeValidatedDynamicCall(f *ValidatedFuncFacts, typeIndex uint32) {
	ft := v.funcTypeFromTypeIdx(TypeIdx{Index: typeIndex})
	if ft == nil {
		return
	}
	for _, typ := range ft.Params {
		if typ.Kind() == ValRef {
			f.Flags |= ValidatedFuncDynamicReferenceCall
			return
		}
	}
	for _, typ := range ft.Results {
		if typ.Kind() == ValRef {
			f.Flags |= ValidatedFuncDynamicReferenceCall
			return
		}
	}
}

const validatedInstructionPayload ValidatedFuncFlags = 1 << 31

//go:generate go test -run ^TestValidatedInstructionTables$ -args -update-validated-instructions

// The table holds the kind's fixed flags and its need for immediate inspection.
func instructionFacts(kind InstrKind) ValidatedFuncFlags {
	offset := int(kind) * 4
	return ValidatedFuncFlags(binary.LittleEndian.Uint32([]byte(validatedInstructionWords)[offset : offset+4]))
}

func (f *ValidatedFuncFacts) observe(kind InstrKind) {
	f.Flags |= instructionFacts(kind) &^ validatedInstructionPayload
}

func (f *ValidatedFuncFacts) observeValType(typ ValType) {
	switch typ.Kind() {
	case ValVec:
		f.Flags |= ValidatedFuncUsesSIMD
	case ValRef:
		f.Flags |= ValidatedFuncUsesReferenceTypes | ValidatedFuncNeedsDetailedRequirements | ValidatedFuncNeedsDetailedAdmission
	}
}

func (f *ValidatedFuncFacts) observeStructuredDirect(op *directOp) {
	if op.blockType.Kind == BlockTypeIndex {
		f.Flags |= ValidatedFuncUsesMultiValue
	}
	switch op.kind {
	case directBlock:
		f.observe(InstrBlock)
		if op.blockType.Kind == BlockVal {
			f.observeValType(op.blockType.Val)
		}
	case directLoop:
		f.observe(InstrLoop)
		if op.blockType.Kind == BlockVal {
			f.observeValType(op.blockType.Val)
		}
	case directIf:
		f.observe(InstrIf)
		if op.blockType.Kind == BlockVal {
			f.observeValType(op.blockType.Val)
		}
	case directTryTable:
		if buildfeatures.ExceptionHandling != 0 {
			f.observe(InstrTryTable)
			if op.blockType.Kind == BlockVal {
				f.observeValType(op.blockType.Val)
			}
		}
	}
}

func saturatingUint32(n int) uint32 {
	if uint64(n) >= uint64(^uint32(0)) {
		return ^uint32(0)
	}
	return uint32(n)
}
