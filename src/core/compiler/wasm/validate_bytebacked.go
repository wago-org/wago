// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"runtime"

	"github.com/wago-org/wago/internal/buildfeatures"
)

// directCodeBody is the part of a code-section function body the byte-backed
// validator keeps: compact local runs plus raw expression bytes. This matches
// DecodeModule's no-body instruction representation for decoded function bodies.
type directCodeBody struct {
	locals Locals
	body   []byte
}

type directConstExpr struct {
	body []byte
}

type directElem struct {
	modeKind ElemModeKind
	table    TableIdx
	offset   directConstExpr
	kind     ElemKindKind
	ref      RefType
	hasFuncs bool
	maxFunc  FuncIdx
	funcs    []FuncIdx
	elemLen  uint32
	exprs    []directConstExpr
}

type directValidationEnv struct {
	tableHasInit []bool
	tableInits   []directConstExpr
	globalInits  []directConstExpr
	elements     []directElem
}

type directModule struct {
	m                  Module
	direct             directValidationEnv
	seenName           bool
	seenBranchHints    bool
	seenCode           bool
	usesDataCountInstr bool
}

// DecodedByteBackedModule is a WebAssembly module decoded without materializing
// structured function-body Expr/Instruction trees. Module contains compact
// section metadata plus raw function BodyBytes; the unexported validation state
// keeps remaining const-expression summaries for ValidateDecodedByteBackedModule.
// Active data offsets live directly in Module.Data as byte-backed expressions.
type DecodedByteBackedModule struct {
	Module *Module
	direct directValidationEnv
}

// ValidateByteBackedModule validates data through the byte-backed no-body decode
// path. It is a convenience for benchmarks and internal tests that need a
// single call around explicit decode then validate phases.
func ValidateByteBackedModule(data []byte) error {
	return validateByteBackedModule(data, 1, ValidationFeatures{}, defaultValidationLimits)
}

// ValidateByteBackedModuleWithWorkers is ValidateByteBackedModule with bounded
// parallel function-body validation. workers <= 1 retains serial behavior.
func ValidateByteBackedModuleWithWorkers(data []byte, workers int) error {
	return validateByteBackedModule(data, workers, ValidationFeatures{}, defaultValidationLimits)
}

// ValidateByteBackedModuleWithFeatures is the explicit-feature variant of
// ValidateByteBackedModule.
func ValidateByteBackedModuleWithFeatures(data []byte, features ValidationFeatures) error {
	return validateByteBackedModule(data, 1, features, defaultValidationLimits)
}

// ValidateByteBackedModuleWithConfig is the explicit feature, worker, and
// resource-limit variant of ValidateByteBackedModule.
func ValidateByteBackedModuleWithConfig(data []byte, features ValidationFeatures, workers int, limits ValidationLimits) error {
	return validateByteBackedModule(data, workers, features, limits)
}

func validateByteBackedModule(data []byte, workers int, features ValidationFeatures, limits ValidationLimits) error {
	dm, err := DecodeModuleByteBackedWithFeatures(data, features)
	if err != nil {
		return err
	}
	return validateDecodedByteBackedModule(dm, workers, features, limits)
}

// DecodeModuleByteBacked decodes data without materializing the structured
// Expr/Instruction tree for function bodies. Function Code entries carry Locals
// and BodyBytes, while Body is left empty. Call ValidateDecodedByteBackedModule
// before handing the module to lowering or execution paths.
func DecodeModuleByteBacked(data []byte) (*DecodedByteBackedModule, error) {
	return DecodeModuleByteBackedWithFeatures(data, ValidationFeatures{MultiMemory: true})
}

// DecodeModuleByteBackedWithFeatures selects wire grammar from explicit features.
func DecodeModuleByteBackedWithFeatures(data []byte, features ValidationFeatures) (*DecodedByteBackedModule, error) {
	return DecodeModuleByteBackedWithLimits(data, features, DecodeLimits{})
}

// DecodeModuleByteBackedWithLimits selects wire features and metadata limits.
func DecodeModuleByteBackedWithLimits(data []byte, features ValidationFeatures, limits DecodeLimits) (*DecodedByteBackedModule, error) {
	dm, err := decodeDirectModuleLimited(data, features, limits)
	if err != nil {
		return nil, err
	}
	dm.populateCodeBodies()
	if err := validateBranchHints(&dm.m); err != nil {
		return nil, err
	}
	return &DecodedByteBackedModule{Module: &dm.m, direct: dm.direct}, nil
}

// ValidateDecodedByteBackedModule validates a module produced by
// DecodeModuleByteBacked without requiring a structured function-body
// instruction tree.
func ValidateDecodedByteBackedModule(dm *DecodedByteBackedModule) error {
	return validateDecodedByteBackedModule(dm, 1, ValidationFeatures{}, defaultValidationLimits)
}

// ValidateDecodedByteBackedModuleWithWorkers is
// ValidateDecodedByteBackedModule with bounded parallel function-body
// validation. Errors remain ordered by function index.
func ValidateDecodedByteBackedModuleWithWorkers(dm *DecodedByteBackedModule, workers int) error {
	return validateDecodedByteBackedModule(dm, workers, ValidationFeatures{}, defaultValidationLimits)
}

// ValidateDecodedByteBackedModuleWithFeatures validates a decoded compact module
// under explicitly staged release features.
func ValidateDecodedByteBackedModuleWithFeatures(dm *DecodedByteBackedModule, features ValidationFeatures) error {
	return validateDecodedByteBackedModule(dm, 1, features, defaultValidationLimits)
}

// ValidateDecodedByteBackedModuleWithConfig validates decoded byte-backed
// metadata with explicit feature, worker, and resource-limit policy.
func ValidateDecodedByteBackedModuleWithConfig(dm *DecodedByteBackedModule, features ValidationFeatures, workers int, limits ValidationLimits) error {
	return validateDecodedByteBackedModule(dm, workers, features, limits)
}

func validateDecodedByteBackedModule(dm *DecodedByteBackedModule, workers int, features ValidationFeatures, limits ValidationLimits) error {
	if dm == nil || dm.Module == nil {
		return &ValidationError{Code: ErrTypeMismatch, Func: -1, Detail: "nil byte-backed module"}
	}
	return validateModuleWithWorkersFeaturesAndLimits(dm.Module, &dm.direct, workers, features, limits)
}

func decodeDirectModuleLimited(data []byte, features ValidationFeatures, limits DecodeLimits) (*directModule, error) {
	dm, err := decodeDirectModuleInnerLimits(data, features, limits)
	runtime.KeepAlive(data)
	return dm, err
}

func decodeDirectModuleInnerLimits(data []byte, features ValidationFeatures, limits DecodeLimits) (*directModule, error) {
	return decodeDirectModuleInnerLimitsMode(data, features, limits, false, nil, copyCustomPayloads, false)
}

type customPayloadMode uint8

const (
	copyCustomPayloads customPayloadMode = iota
	borrowCustomPayloads
	omitCustomPayloads
)

// Nested readers report offsets within their own byte slice. Move a decode
// error to the containing section before the outer decoder adds the file base.
func rebaseDecodeError(err error, base int) error {
	if de, ok := err.(*DecodeError); ok {
		de.Offset += base
	}
	return err
}

func decodeDirectDataSection(dm *directModule, r *reader) error {
	return decodeDirectDataSectionInto(dm, r, nil, false)
}

func readElemKind(r *reader) error {
	b, err := r.byte()
	if err != nil {
		return err
	}
	if b != 0 {
		return &DecodeError{Code: ErrInvalidType, Offset: r.off() - 1}
	}
	return nil
}

func decodeDirectReferenceElem(r *reader, flags uint32, de *directElem) error {
	switch flags {
	case 4:
		de.modeKind, de.kind = ElemActive, ElemFuncExprs
	case 5:
		de.modeKind, de.kind = ElemPassive, ElemTypedExprs
	case 6:
		table, err := r.u32()
		if err != nil {
			return err
		}
		de.modeKind, de.kind, de.table = ElemActive, ElemTypedExprs, TableIdx(table)
	case 7:
		de.modeKind, de.kind = ElemDeclarative, ElemTypedExprs
	default:
		return &DecodeError{Code: ErrInvalidSection, Offset: r.off()}
	}
	if de.modeKind == ElemActive {
		offset, err := readDirectConstExprBytes(r)
		if err != nil {
			return err
		}
		de.offset = offset
	}
	if de.kind == ElemTypedExprs {
		ref, err := decodeRefType(r)
		if err != nil {
			return err
		}
		de.ref = ref
	}
	exprs, err := readDirectConstExprVec(r)
	if err != nil {
		return err
	}
	de.elemLen = uint32(len(exprs))
	de.exprs = exprs
	return nil
}

func readDirectConstExprVec(r *reader) ([]directConstExpr, error) {
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	if err := reserveDecodedSlice[Expr](r, n); err != nil {
		return nil, err
	}
	capHint := boundedVecCap(n, r.left())
	exprs := make([]directConstExpr, 0, capHint)
	for i := uint32(0); i < n; i++ {
		e, err := readDirectConstExprBytes(r)
		if err != nil {
			return nil, err
		}
		exprs = append(exprs, e)
	}
	return exprs, nil
}

func decodeDirectCodeSection(r *reader, memarg64, multiMemory bool) ([]Func, bool, error) {
	return decodeDirectCodeSectionWithWidths(r, fixedMemargWidths(memarg64), multiMemory)
}

func decodeDirectCodeSectionWithModule(r *reader, m *Module, multiMemory bool) ([]Func, bool, error) {
	return decodeDirectCodeSectionWithWidths(r, moduleMemargWidths(m), multiMemory)
}

func decodeDirectCodeSectionWithWidths(r *reader, widths memargWidths, multiMemory bool) ([]Func, bool, error) {
	n, err := r.u32()
	if err != nil {
		return nil, false, err
	}
	if err := reserveDecodedSlice[Func](r, n); err != nil {
		return nil, false, err
	}
	capHint := boundedVecCap(n, r.left())
	out := make([]Func, 0, capHint)
	sub := reader{budget: r.budget}
	if err := r.reserve(uint64(min(r.left(), maxInstructionNestingDepth)), 32); err != nil {
		return nil, false, err
	}
	var frames []exprSkipFrame
	usesDataCountInstr := false
	for i := uint32(0); i < n; i++ {
		size, err := r.u32()
		if err != nil {
			return nil, false, err
		}
		body, err := r.bytes(int(size))
		if err != nil {
			return nil, false, err
		}
		bodyStart := r.off() - len(body)
		sub.reset(body)
		locals, err := decodeLocals(&sub)
		if err != nil {
			return nil, false, rebaseDecodeError(err, bodyStart)
		}
		var exprBytes []byte
		var bodyUsesDataCount bool
		exprBytes, frames, bodyUsesDataCount, err = readDirectFuncExprBytes(&sub, frames, widths, multiMemory)
		if err != nil {
			return nil, false, rebaseDecodeError(err, bodyStart)
		}
		usesDataCountInstr = usesDataCountInstr || bodyUsesDataCount
		if sub.has() {
			return nil, false, &DecodeError{Code: ErrSectionSizeMismatch, Offset: bodyStart + sub.off()}
		}
		out = append(out, Func{Locals: locals, LocalDeclBytes: uint32(sub.off() - len(exprBytes)), BodyBytes: exprBytes})
	}
	return out, usesDataCountInstr, nil
}

type exprSkipFrame struct {
	kind     directOpKind
	seenElse bool
}

// readDirectFuncExprBytes returns the raw expression bytes of one function body
// and the (possibly grown) frame buffer so the caller can reuse it across every
// function in the code section instead of allocating a nesting stack per body.
func readDirectFuncExprBytes(r *reader, stack []exprSkipFrame, widths memargWidths, multiMemory bool) ([]byte, []exprSkipFrame, bool, error) {
	start := r.off()
	stack = stack[:0]
	usesDataCountInstr := false
	var imm InstructionImmediate
	for {
		if !r.has() {
			return nil, stack, false, &DecodeError{Code: ErrSectionSizeMismatch, Offset: r.off()}
		}
		opcode, err := r.byte()
		if err != nil {
			return nil, stack, false, err
		}
		imm = InstructionImmediate{}
		op, err := classifyExprOpAfterOpcodeWithWidths(r, opcode, &imm, widths, multiMemory)
		if err != nil {
			return nil, stack, false, err
		}
		if imm.Kind == InstrMemoryInit || imm.Kind == InstrDataDrop || imm.Kind == InstrArrayNewData || imm.Kind == InstrArrayInitData {
			usesDataCountInstr = true
		}
		switch op {
		case directBlock, directLoop, directIf, directTryTable:
			if len(stack) >= maxInstructionNestingDepth {
				return nil, stack, false, &DecodeError{Code: ErrInstructionNestingLimitExceeded, Offset: r.off()}
			}
			stack = append(stack, exprSkipFrame{kind: op})
		case directElse:
			if len(stack) == 0 {
				return nil, stack, false, &DecodeError{Code: ErrInvalidInstruction, Offset: r.off() - 1}
			}
			top := &stack[len(stack)-1]
			if top.kind != directIf || top.seenElse {
				return nil, stack, false, &DecodeError{Code: ErrInvalidInstruction, Offset: r.off() - 1}
			}
			top.seenElse = true
		case directEnd:
			if len(stack) == 0 {
				return r.data[start:r.off()], stack, usesDataCountInstr, nil
			}
			stack = stack[:len(stack)-1]
		}
	}
}

func (v *moduleValidator) validateConstExprDirect(e directConstExpr, want ValType) error {
	return v.validateConstExprDirectWithGlobalLimit(e, want, len(v.importsOfKind(ExternGlobal))+len(v.m.Globals))
}

func (v *moduleValidator) validateDirectElem(e directElem) error {
	elemRef, err := v.validateDirectElemPayload(e)
	if err != nil {
		return err
	}
	if e.modeKind == ElemActive {
		tt, ok := v.tableType(uint32(e.table))
		if !ok {
			return v.err(ErrUnknownTable, "elem")
		}
		if err := v.validateConstExprDirect(e.offset, tableAddrType(tt)); err != nil {
			return err
		}
		if buildfeatures.ReferenceSignatures && !v.refSubtype(elemRef, tt.Ref) {
			return v.err(ErrTypeMismatch, "element type does not match table")
		}
	}
	return nil
}

func (v *moduleValidator) validateDirectElemPayload(e directElem) (RefType, error) {
	switch e.kind {
	case ElemFuncs:
		if e.hasFuncs && uint(e.maxFunc) >= uint(len(v.importsOfKind(ExternFunc))+len(v.m.FuncTypes)) {
			return RefType{}, v.err(ErrUnknownFunc, "elem")
		}
		return Ref(false, AbsHeap(HeapFunc), false), nil
	case ElemFuncExprs:
		if !buildfeatures.ReferenceSignatures {
			return RefType{}, v.err(ErrUnsupportedFeature, "reference-types is disabled in this build")
		}
		for _, ex := range e.exprs {
			if err := v.validateConstExprDirect(ex, FuncRef); err != nil {
				return RefType{}, err
			}
		}
		return FuncRef.Ref(), nil
	case ElemTypedExprs:
		if !buildfeatures.ReferenceSignatures {
			return RefType{}, v.err(ErrUnsupportedFeature, "reference-types is disabled in this build")
		}
		if err := v.validateRefType(e.ref); err != nil {
			return RefType{}, err
		}
		for _, ex := range e.exprs {
			if err := v.validateConstExprDirect(ex, RefVal(e.ref)); err != nil {
				return RefType{}, err
			}
		}
		return e.ref, nil
	default:
		return RefType{}, v.err(ErrTypeMismatch, "unknown element kind")
	}
}

// directElemRefType is the byte-backed table.init metadata lookup. Direct
// initializer bytes were already validated serially by validateDirectElem.
func (v *funcValidator) directElemRefType(index uint32) (RefType, error) {
	if uint64(index) >= uint64(len(v.direct.elements)) {
		return RefType{}, v.verr(ErrUnknownTable, "table.init elem")
	}
	e := &v.direct.elements[index]
	switch e.kind {
	case ElemFuncs:
		return Ref(false, AbsHeap(HeapFunc), false), nil
	case ElemFuncExprs:
		return FuncRef.Ref(), nil
	case ElemTypedExprs:
		return e.ref, nil
	default:
		return RefType{}, v.verr(ErrTypeMismatch, "unknown element kind")
	}
}

func segmentStateCount(index uint32) uint32 {
	if index == ^uint32(0) {
		return index
	}
	return index + 1
}

type directOpKind uint8

const (
	directInstr directOpKind = iota
	directBlock
	directLoop
	directIf
	directTryTable
	directElse
	directEnd
)

type directOp struct {
	kind      directOpKind
	instr     Instruction
	blockType BlockType
	catches   []Catch
}

func (v *funcValidator) directStartTryTable(bt BlockType, catches []Catch) error {
	ins, outs, err := v.blockSig(bt)
	if err != nil {
		return err
	}
	for _, c := range catches {
		if err := v.validateCatchPayload(c); err != nil {
			return err
		}
	}
	return v.directPushCtrl(ctrlTry, ins, outs)
}

// DecodeModuleForValidationWithFeatures decodes section metadata and bounds each
// code body, leaving its instruction syntax to the mandatory subsequent
// ValidateModule call. Unlike DecodeModule, this is not a standalone syntax
// checker. It is the first half of the compiler's fused decode/validate path.
// Raw bodies and custom section payloads may borrow data. Keep it immutable
// while using the returned module.
func DecodeModuleForValidationWithFeatures(data []byte, features ValidationFeatures) (*Module, error) {
	return (*CompilerDecodeScratch)(nil).decodeForValidation(data, features, borrowCustomPayloads)
}

// DecodeModuleForLinkValidation validates a core module and returns the
// declarations needed to check its links. It validates recognized custom
// sections without retaining copies of raw custom payloads.
func DecodeModuleForLinkValidation(data []byte, features ValidationFeatures) (*Module, error) {
	m, err := (*CompilerDecodeScratch)(nil).decodeForValidation(data, features, omitCustomPayloads)
	if err != nil {
		return nil, err
	}
	if err := ValidateModuleWithFeatures(m, features); err != nil {
		return nil, err
	}
	return m, nil
}

// CompilerDecodeScratch owns the descriptor arrays borrowed by one compiler
// decode. The returned module may use them until Reset. Callers must finish
// every use of the module before releasing or reusing this scratch.
type CompilerDecodeScratch struct {
	code        []Func
	data        []Data
	compactData []compactDataRecord
}

// DecodeForValidation may borrow both scratch descriptors and custom payloads
// from data. The input must remain immutable and live until compilation ends.
// The result has the same syntax and validation requirements as
// DecodeModuleForValidationWithFeatures.
func (s *CompilerDecodeScratch) DecodeForValidation(data []byte, features ValidationFeatures) (*Module, error) {
	return s.decodeForValidation(data, features, borrowCustomPayloads)
}

func (s *CompilerDecodeScratch) decodeForValidation(data []byte, features ValidationFeatures, customPayloads customPayloadMode) (*Module, error) {
	return s.decodeForValidationMode(data, features, customPayloads, false)
}

// Compiler local declarations contain no pointers. Allocate neighboring
// functions' short run vectors from the same backing array and expose only
// each function's own capacity. Larger vectors retain bounded growth.
type compilerLocalRuns struct {
	free []LocalRun
	hint int
}

// coalesceCompilerLocalRuns gives the compiler a compact local declaration
// view while LocalDeclBytes continues to identify the original wire offset.
// Zero-count declarations remain present: their types still need validation.
