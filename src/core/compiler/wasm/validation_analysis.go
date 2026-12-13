// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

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

// ValidatedWithConfig reports whether validation used the same module, feature
// grammar and resource limits. Borrowed facts require immutable source storage.
func (a *ValidatedModuleAnalysis) ValidatedWithConfig(m *Module, features ValidationFeatures, limits ValidationLimits) bool {
	return a.ValidFor(m) && a.features == features && a.limits == normalizedValidationLimits(limits)
}

// FuncCount returns the number of local function summaries.
func (a *ValidatedModuleAnalysis) FuncCount() int { return len(a.funcs) }

// RebindForOptimizedCode returns a copy of a rebound to an optimized shallow
// copy of the module whose function bodies have been rewritten by semantics-
// preserving passes (scalar replacement, loop rotation, leaf inlining) that
// never introduce new call/EH/feature requirements.
// RebindForOptimizedCodeInPlace updates a in place after optM.Code was rewritten
// in place by semantics-preserving passes.
func (a *ValidatedModuleAnalysis) RebindForOptimizedCodeInPlace(optM *Module) {
	a.module = optM
	if len(optM.Code) > len(a.funcs) {
		for i := len(a.funcs); i < len(optM.Code); i++ {
			a.funcs = append(a.funcs, ValidatedFuncFacts{
				BodyBytes: uint32(len(optM.Code[i].BodyBytes)),
				Flags:     ValidatedFuncHasLoop,
			})
		}
	}
	if len(a.funcs) == len(optM.Code) {
		for i := range a.funcs {
			a.funcs[i].BodyBytes = uint32(len(optM.Code[i].BodyBytes))
		}
	}
}

func (a *ValidatedModuleAnalysis) RebindForOptimizedCode(optM *Module) ValidatedModuleAnalysis {
	out := *a
	out.module = optM
	if len(a.funcs) == len(optM.Code) {
		funcs := make([]ValidatedFuncFacts, len(a.funcs))
		copy(funcs, a.funcs)
		for i := range funcs {
			funcs[i].BodyBytes = uint32(len(optM.Code[i].BodyBytes))
		}
		out.funcs = funcs
	}
	return out
}

const validatedInstructionPayload ValidatedFuncFlags = 1 << 31

//go:generate go test -run ^TestValidatedInstructionTables$ -args -update-validated-instructions
