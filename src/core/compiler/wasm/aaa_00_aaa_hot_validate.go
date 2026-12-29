// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"fmt"
	"runtime"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
)

func normalizedValidationLimits(l ValidationLimits) ValidationLimits {
	if l.MaxFunctionLocals == 0 {
		l.MaxFunctionLocals = DefaultMaxFunctionLocals
	}
	if l.MaxMemoriesPerModule == 0 {
		l.MaxMemoriesPerModule = DefaultMaxMemoriesPerModule
	}
	return l
}

// ValidateModuleWithAnalysis validates a module and gathers transient,
// architecture-neutral facts during the same function-body walk. analysis is
// cleared on failure. Callers must use ValidFor: successful tree validation
// does not produce complete facts. Keep the module immutable until all summary
// consumers finish; edits require a new validation.
func ValidateModuleWithAnalysis(m *Module, features ValidationFeatures, workers int, limits ValidationLimits, analysis *ValidatedModuleAnalysis) error {
	return validateModuleWithWorkersFeaturesAndLimitsAnalysis(m, nil, workers, features, limits, analysis)
}

func validateModuleWithWorkersFeaturesAndLimitsAnalysis(m *Module, direct *directValidationEnv, workers int, features ValidationFeatures, limits ValidationLimits, analysis *ValidatedModuleAnalysis) (err error) {
	// Every exported module validator converges here; reject nil before deriving
	// indexes or resetting analysis so invalid API input remains error-returning.
	if m == nil {
		if analysis != nil {
			*analysis = ValidatedModuleAnalysis{}
		}
		return &ValidationError{Code: ErrTypeMismatch, Func: -1, Detail: "nil module"}
	}
	m.invalidateTypeAnalysisCaches()
	if analysis != nil {
		analysis.reset(m)
	}
	limits = normalizedValidationLimits(limits)
	if limits.MaxFunctionLocals > MaximumFunctionLocals {
		if analysis != nil {
			*analysis = ValidatedModuleAnalysis{}
		}
		return &ValidationError{Code: ErrInvalidLimitRange, Func: -1, Detail: "configured function local limit exceeds 65535"}
	}
	if limits.MaxMemoriesPerModule > MaximumMemoriesPerModule {
		if analysis != nil {
			*analysis = ValidatedModuleAnalysis{}
		}
		return &ValidationError{Code: ErrInvalidLimitRange, Func: -1, Detail: "configured memory count limit exceeds 4096"}
	}
	// Keep the serial validation owner in this frame. TinyGo's conservative
	// collector can otherwise lose a short-lived heap validator while nested
	// decoding allocates, leaving its inline operand/control stacks reclaimed
	// during validation.
	v := moduleValidator{
		m:         m,
		funcIndex: -1,
		direct:    direct,
		features:  features,
		limits:    limits,
		analysis:  analysis,
	}
	v.ensureImportIndexes()
	// Validation already owns an index for every import kind. Asking the module
	// for this count would build a second directory just to read one length.
	v.analysisFuncBase = len(v.importIndexes[ExternFunc])
	if err := v.validateModule(); err != nil {
		if analysis != nil {
			*analysis = ValidatedModuleAnalysis{}
		}
		runtime.KeepAlive(m)
		runtime.KeepAlive(direct)
		return err
	}
	err = v.validateFunctions(workers)
	if err != nil {
		if analysis != nil {
			*analysis = ValidatedModuleAnalysis{}
		}
	} else if analysis != nil {
		analysis.features, analysis.limits = features, limits
		analysis.finish()
	}
	// TinyGo's conservative collector needs the metadata owners to remain live
	// while validators consume their nested byte slices and type views.
	runtime.KeepAlive(m)
	runtime.KeepAlive(direct)
	return err
}

func (v *moduleValidator) validateFunctions(workers int) error {
	if workers <= 1 || len(v.m.Code) <= 1 {
		return v.validateFunctionsSerial()
	}
	if workers > len(v.m.Code) {
		workers = len(v.m.Code)
	}
	v.freezeCompCache()
	return v.validateFunctionsParallel(workers)
}

func (v *moduleValidator) validateFunctionsSerial() error {
	importedFuncs := len(v.importsOfKind(ExternFunc))
	widths := moduleMemargWidths(v.m)
	var fv *funcValidator
	var scratch *scalarRunScratch
	var fastTables *fastValidateModuleTables
	claimedIdle := retainIdleValidatorControl && idleValidatorControl.claimed.CompareAndSwap(false, true)
	if claimedIdle {
		fv = &idleValidatorControl.fv
		*fv = funcValidator{
			moduleValidator: v,
			ctrls:           idleValidatorControl.frames,
		}
		idleValidatorControl.frames = nil
		scratch = &idleValidatorControl.scratch
		scratch.hasAddr = false
		scratch.addrEff = 0
		fastTables = &idleValidatorControl.fastTables
	} else {
		fastTables = acquireFastValidateTables()
	}
	var op directOp
	if fastTables != nil {
		v.prepareFastValidateTables(fastTables)
	}
	if scratch != nil {
		if properties, ok := v.memoryProperties(0); ok {
			scratch.hasAddr = true
			scratch.addrEff = effectI32
			if properties&externTypeAddr64 != 0 {
				scratch.addrEff = effectI64
			}
		}
	}
	var summary validationSegmentCounts
	var valErr error
	for i := range v.m.Code {
		counts, err := v.validateFunctionWithScratch(&fv, &op, &scratch, fastTables, i, importedFuncs, widths)
		if err != nil {
			valErr = err
			break
		}
		summary.merge(counts)
	}
	if claimedIdle {
		capacity := cap(fv.ctrls)
		if capacity > len(fv.ctrlBuf) && capacity <= idleValidatorControlBytes/int(unsafe.Sizeof(ctrlFrame{})) {
			clear(fv.ctrls[:capacity])
			idleValidatorControl.frames = fv.ctrls[:0]
		}
		*fv = funcValidator{}
		fastTables.release()
		idleValidatorControl.claimed.Store(false)
	} else if fastTables != nil {
		fastTables.release()
	}
	if valErr != nil {
		return valErr
	}
	if v.analysis != nil {
		v.analysis.elemStateCount = summary.elem
		v.analysis.dataStateCount = summary.data
	}
	return nil
}

func (v *moduleValidator) validateFunction(fv *funcValidator, op *directOp, localIndex, importedFuncs int, widths memargWidths) (counts validationSegmentCounts, err error) {
	var scratch scalarRunScratch
	if properties, ok := v.memoryProperties(0); ok {
		scratch.hasAddr = true
		scratch.addrEff = effectI32
		if properties&externTypeAddr64 != 0 {
			scratch.addrEff = effectI64
		}
	}
	sptr := &scratch
	return v.validateFunctionWithScratch(&fv, op, &sptr, nil, localIndex, importedFuncs, widths)
}

func (v *moduleValidator) validateFunctionWithScratch(fvp **funcValidator, op *directOp, scratchp **scalarRunScratch, fastTables *fastValidateModuleTables, localIndex, importedFuncs int, widths memargWidths) (counts validationSegmentCounts, err error) {
	fn := &v.m.Code[localIndex]
	abs := importedFuncs + localIndex
	ft, ok := v.funcType(uint32(abs))
	if !ok {
		return counts, v.err(ErrUnknownType, "function type")
	}
	if v.analysis != nil {
		v.analysis.funcs[localIndex] = ValidatedFuncFacts{BodyBytes: saturatingUint32(len(fn.BodyBytes))}
	}
	if len(fn.BodyBytes) != 0 && fastTables != nil {
		if flags, ok := v.tryValidateFuncFast(fn, ft, *scratchp, fastTables); ok {
			if v.analysis != nil {
				v.analysis.funcs[localIndex].Flags = flags
			}
			return counts, nil
		}
	}
	fv := *fvp
	if fv == nil {
		fv = &funcValidator{moduleValidator: v}
		*fvp = fv
	}
	scratch := *scratchp
	if scratch == nil {
		scratch = new(scalarRunScratch)
		if properties, ok := v.memoryProperties(0); ok {
			scratch.hasAddr = true
			scratch.addrEff = effectI32
			if properties&externTypeAddr64 != 0 {
				scratch.addrEff = effectI64
			}
		}
		*scratchp = scratch
	}
	fv.beginFunc(abs)
	if len(fn.BodyBytes) != 0 {
		err = fv.validateFuncDirect(directCodeBody{locals: fn.Locals, body: fn.BodyBytes}, ft, widths, v.features.MultiMemory, &counts, op, scratch)
	} else {
		err = fv.validateFunc(*fn, ft)
	}
	return counts, err
}

func (s *validationSegmentCounts) merge(other validationSegmentCounts) {
	s.elem = max(s.elem, other.elem)
	s.data = max(s.data, other.data)
}

// Initialize the instruction effects before validating bodies or starting workers.
func ensureValidationEffects() {
	ensureSIMDEffects()
}

func (v *moduleValidator) validateModule() error {
	if len(v.m.FuncTypes) != len(v.m.Code) {
		return v.err(ErrUnknownFunc, "function and code section counts differ")
	}
	if v.m.UsesCompactImports && (buildfeatures.CompactImports == 0 || !v.features.CompactImports) {
		return v.err(ErrUnsupportedFeature, "compact imports")
	}
	if buildfeatures.ReferenceSignatures {
		v.collectDeclaredFuncs()
	}
	if err := v.validateTypeGraph(); err != nil {
		return err
	}
	for _, im := range v.m.Imports {
		if err := v.validateExternType(im.Type); err != nil {
			return err
		}
	}
	for _, et := range v.m.emptyCompactImportTypes {
		if err := v.validateExternType(et); err != nil {
			return err
		}
	}
	for _, ti := range v.m.FuncTypes {
		if v.funcTypeFromTypeIdx(ti) == nil {
			return v.err(ErrUnknownType, "function section")
		}
	}
	for i, t := range v.m.Tables {
		if err := v.validateTableType(t.Type); err != nil {
			return err
		}
		if !buildfeatures.ReferenceSignatures {
			if t.Init != nil || v.direct != nil && i < len(v.direct.tableHasInit) && v.direct.tableHasInit[i] {
				return v.err(ErrUnsupportedFeature, "reference-types is disabled in this build")
			}
			continue
		}
		globalLimit := len(v.importsOfKind(ExternGlobal))
		hasInit := t.Init != nil
		if v.direct != nil {
			hasInit = i < len(v.direct.tableHasInit) && v.direct.tableHasInit[i]
			if hasInit {
				if err := v.validateConstExprDirectWithGlobalLimit(v.direct.tableInits[i], RefVal(t.Type.Ref), globalLimit); err != nil {
					return err
				}
			}
		} else if hasInit {
			if err := v.validateConstExprWithGlobalLimit(*t.Init, RefVal(t.Type.Ref), globalLimit); err != nil {
				return err
			}
		}
		if !hasInit && !t.Type.Ref.Nullable() {
			return v.err(ErrTypeMismatch, "non-defaultable table requires an initializer")
		}
	}
	for _, mem := range v.m.Memories {
		if err := v.validateMemType(mem); err != nil {
			return err
		}
	}
	if (len(v.importsOfKind(ExternMem))+len(v.m.Memories)) > 1 && (buildfeatures.MultiMemory == 0 || !v.features.MultiMemory) {
		return v.err(ErrUnsupportedFeature, "multiple memories")
	}
	if uint64((len(v.importsOfKind(ExternMem)) + len(v.m.Memories))) > uint64(v.limits.MaxMemoriesPerModule) {
		return v.err(ErrResourceLimitExceeded, fmt.Sprintf("memory count %d exceeds configured limit %d", (len(v.importsOfKind(ExternMem))+len(v.m.Memories)), v.limits.MaxMemoriesPerModule))
	}
	if buildfeatures.ExceptionHandling != 0 {
		for _, tag := range v.m.Tags {
			if err := v.validateTagType(tag, "tag"); err != nil {
				return err
			}
		}
	} else if len(v.m.Tags) != 0 {
		return v.err(ErrUnsupportedFeature, "exception-handling is disabled in this build")
	}
	for i, g := range v.m.Globals {
		if err := v.validateGlobalType(g.Type); err != nil {
			return err
		}
		globalLimit := len(v.importsOfKind(ExternGlobal)) + i
		if v.direct != nil {
			if i >= len(v.direct.globalInits) {
				return v.err(ErrTypeMismatch, "global init")
			}
			if err := v.validateConstExprDirectWithGlobalLimit(v.direct.globalInits[i], g.Type.Type, globalLimit); err != nil {
				return err
			}
		} else if err := v.validateConstExprWithGlobalLimit(g.Init, g.Type.Type, globalLimit); err != nil {
			return err
		}
	}
	if len(v.m.Exports) <= 8 {
		for i, ex := range v.m.Exports {
			for j := 0; j < i; j++ {
				if v.m.Exports[j].Name == ex.Name {
					return v.err(ErrDuplicateExport, ex.Name)
				}
			}
			if !v.validExternIdx(ex.Index) {
				return v.err(ErrUnknownFunc, "export index")
			}
		}
	} else {
		seenExports := make(map[string]bool, len(v.m.Exports))
		for _, ex := range v.m.Exports {
			if seenExports[ex.Name] {
				return v.err(ErrDuplicateExport, ex.Name)
			}
			seenExports[ex.Name] = true
			if !v.validExternIdx(ex.Index) {
				return v.err(ErrUnknownFunc, "export index")
			}
		}
	}
	if v.m.Start != nil {
		ft, ok := v.funcType(uint32(*v.m.Start))
		if !ok {
			return v.err(ErrUnknownFunc, "start")
		}
		if len(ft.Params) != 0 || len(ft.Results) != 0 {
			return v.err(ErrTypeMismatch, "start type")
		}
	}
	if v.direct != nil {
		for _, e := range v.direct.elements {
			if err := v.validateDirectElem(e); err != nil {
				return err
			}
		}
	} else {
		for _, e := range v.m.Elements {
			if err := v.validateElem(e); err != nil {
				return err
			}
		}
	}
	activeData := 0
	for i := 0; i < v.m.NumDataSegments(); i++ {
		d := v.m.DataSegment(i)
		if d.Mode.Kind == DataActive {
			activeData++
			flags, ok := v.memoryProperties(uint32(d.Mode.Mem))
			if !ok {
				return v.err(ErrUnknownMemory, "data")
			}
			want := I32
			if buildfeatures.Memory64 != 0 && flags&externTypeAddr64 != 0 {
				want = I64
			}
			if v.direct != nil {
				if len(d.Mode.Offset.BodyBytes) == 0 {
					return v.err(ErrTypeMismatch, "data offset")
				}
				if err := v.validateConstExprDirect(directConstExpr{body: d.Mode.Offset.BodyBytes}, want); err != nil {
					return err
				}
			} else if err := v.validateConstExpr(d.Mode.Offset, want); err != nil {
				return err
			}
		}
	}
	if v.m.DataCount != nil && int(*v.m.DataCount) != v.m.NumDataSegments() {
		return v.err(ErrInvalidDataCount, "")
	}
	_ = activeData
	return nil
}

func (v *moduleValidator) collectDeclaredFuncs() {
	for _, ex := range v.m.Exports {
		if ex.Index.Kind == ExternFunc {
			v.declareFunc(ex.Index.Index)
		}
	}
	for _, table := range v.m.Tables {
		if table.Init != nil {
			v.collectDeclaredFuncsInExpr(*table.Init)
		}
	}
	for _, global := range v.m.Globals {
		v.collectDeclaredFuncsInExpr(global.Init)
	}
	for _, elem := range v.m.Elements {
		switch elem.Kind.Kind {
		case ElemFuncs:
			for _, idx := range elem.Kind.Funcs {
				v.declareFunc(uint32(idx))
			}
		case ElemFuncExprs, ElemTypedExprs:
			for _, expr := range elem.Kind.Exprs {
				v.collectDeclaredFuncsInExpr(expr)
			}
		}
	}
}

func (v *moduleValidator) collectDeclaredFuncsInExpr(expr Expr) {
	if len(expr.BodyBytes) == 0 {
		for _, in := range expr.Instrs {
			if in.Kind == InstrRefFunc {
				v.declareFunc(in.Index)
			}
		}
		return
	}

	if _, ok := simpleNumericConstExpr(expr.BodyBytes); ok {
		return
	}
	fv := v.constFV
	if fv == nil {
		fv = &funcValidator{moduleValidator: v, funcIndex: -1, constOnly: true}
		v.constFV = fv
	}
	fv.rd.reset(expr.BodyBytes)
	var op directOp
	for fv.rd.has() {
		if err := fv.decodeDirectOp(&fv.rd, fixedMemargWidths(false), false, &op); err != nil {
			// The normal const-expression validation path reports malformed bytes;
			// declaration collection must not change validation error ordering.
			return
		}
		if op.kind == directInstr && op.instr.Kind == InstrRefFunc {
			v.declareFunc(op.instr.Index)
		}
	}
}

func (v *moduleValidator) declareFunc(idx uint32) {
	funcCount := (len(v.importsOfKind(ExternFunc)) + len(v.m.FuncTypes))
	if uint64(idx) >= uint64(funcCount) {
		return
	}
	if v.declaredFuncBits == nil {
		words := (uint64(funcCount) + 63) / 64
		if words == 1 {
			v.declaredFuncBits = v.declaredFuncBuf[:]
		} else {
			v.declaredFuncBits = make([]uint64, int(words))
		}
	}
	v.declaredFuncBits[idx/64] |= uint64(1) << (idx % 64)
}

func (v *moduleValidator) validateGlobalType(gt GlobalType) error {
	return v.validateValType(gt.Type)
}

func (v *moduleValidator) validateCompTypeInRecGroup(ct CompType, recGroup int) error {
	switch ct.Kind {
	case CompFunc:
		for _, t := range ct.Params {
			if err := v.validateValTypeInRecGroup(t, recGroup); err != nil {
				return err
			}
		}
		for _, t := range ct.Results {
			if err := v.validateValTypeInRecGroup(t, recGroup); err != nil {
				return err
			}
		}
	case CompStruct:
		if buildfeatures.GC == 0 {
			return v.err(ErrUnsupportedFeature, "gc is disabled in this build")
		}
		for _, f := range ct.Fields {
			if err := v.validateFieldTypeInRecGroup(f, recGroup); err != nil {
				return err
			}
		}
	case CompArray:
		if buildfeatures.GC == 0 {
			return v.err(ErrUnsupportedFeature, "gc is disabled in this build")
		}
		return v.validateFieldTypeInRecGroup(ct.Array, recGroup)
	case CompCont:
		if buildfeatures.StackSwitching == 0 || !v.features.StackSwitching {
			return v.err(ErrUnsupportedFeature, "stack-switching is disabled")
		}
		st, ok := v.subtypeByTypeIdxInRecGroup(ct.ContFuncTypeIdx(), recGroup)
		if !ok {
			return v.err(ErrUnknownType, "continuation function type")
		}
		if st.Comp.Kind != CompFunc {
			return v.err(ErrTypeMismatch, "continuation target must be a function type")
		}
		return nil
	default:
		return v.err(ErrUnknownType, "component type")
	}
	return nil
}

func (v *moduleValidator) validateValType(t ValType) error {
	return v.validateValTypeInRecGroup(t, -1)
}

func (v *moduleValidator) validateValTypeInRecGroup(t ValType, recGroup int) error {
	switch t.Kind() {
	case ValNum:
		if t == I32 || t == I64 || t == F32 || t == F64 {
			return nil
		}
	case ValVec:
		if t == V128 {
			return nil
		}
	case ValRef:
		if recGroup >= 0 {
			v.hasDeclarationRefs = true
		}
		if !buildfeatures.ReferenceSignatures {
			return v.err(ErrUnsupportedFeature, "reference-types is disabled in this build")
		}
		return v.validateRefTypeInRecGroup(t.Ref(), recGroup)
	}
	return v.err(ErrUnknownType, "value type")
}

func (v *moduleValidator) validateMemType(mt MemType) error {
	if buildfeatures.Memory64 == 0 && mt.Limits.Addr64 {
		return v.err(ErrUnsupportedFeature, "memory64 is disabled in this build")
	}
	if buildfeatures.Threads == 0 && mt.Shared {
		return v.err(ErrUnsupportedFeature, "threads is disabled in this build")
	}
	if mt.HasPageSize {
		if buildfeatures.CustomPageSizes == 0 || !v.features.CustomPageSizes {
			return v.err(ErrUnsupportedFeature, "custom-page-sizes is disabled")
		}
		if mt.PageSizeLog2 != 0 && mt.PageSizeLog2 != 16 {
			return v.err(ErrInvalidLimitRange, "invalid custom page size")
		}
	}
	if mt.Shared && !mt.Limits.HasMax {
		return v.err(ErrInvalidSharedMemory, "")
	}
	// The common Limits representation stores page counts as uint64. Both
	// address widths still have a bound derived from their address space and
	// page size: 2^(32 - pageSizeLog2) for memory32 and 2^(64 - pageSizeLog2)
	// for memory64.
	shift := mt.EffectivePageSizeLog2()
	var maxPages uint64
	limitDetail := "memory32 limit out of range"
	if buildfeatures.Memory64 != 0 && mt.Limits.Addr64 {
		limitDetail = "memory64 limit out of range"
		if shift == 0 {
			maxPages = ^uint64(0)
		} else {
			maxPages = uint64(1) << (64 - shift)
		}
	} else {
		maxPages = uint64(1) << (32 - shift)
	}
	if mt.Limits.Min > maxPages || mt.Limits.HasMax && mt.Limits.Max > maxPages {
		return v.err(ErrInvalidLimitRange, limitDetail)
	}
	if mt.Limits.HasMax && mt.Limits.Max < mt.Limits.Min {
		return v.err(ErrInvalidLimitRange, "memory max < min")
	}
	return nil
}

func (v *moduleValidator) funcType(idx uint32) (*CompType, bool) {
	indexes := v.importsOfKind(ExternFunc)
	n := uint32(len(indexes))
	if idx < n {
		im := &v.m.Imports[indexes[idx]]
		ft := v.funcTypeFromTypeIdx(im.Type.FuncType())
		return ft, ft != nil
	}
	local := int(idx - n)
	if local < 0 || local >= len(v.m.FuncTypes) {
		return nil, false
	}
	ft := v.funcTypeFromTypeIdx(v.m.FuncTypes[local])
	return ft, ft != nil
}

func (v *moduleValidator) memoryProperties(idx uint32) (uint8, bool) {
	indexes := v.importsOfKind(ExternMem)
	n := uint32(len(indexes))
	if idx < n {
		im := &v.m.Imports[indexes[idx]]
		return im.Type.flags, true
	}
	local := int(idx - n)
	if local < 0 || local >= len(v.m.Memories) {
		return 0, false
	}
	mt := v.m.Memories[local]
	var flags uint8
	if mt.Limits.Addr64 {
		flags |= externTypeAddr64
	}
	if mt.Shared {
		flags |= externTypeShared
	}
	return flags, true
}

func (v *moduleValidator) validExternIdx(x ExternIdx) bool {
	switch x.Kind {
	case ExternFunc:
		return uint(x.Index) < uint(len(v.importsOfKind(ExternFunc))+len(v.m.FuncTypes))
	case ExternTable:
		return uint(x.Index) < uint(len(v.importsOfKind(ExternTable))+len(v.m.Tables))
	case ExternMem:
		return uint(x.Index) < uint(len(v.importsOfKind(ExternMem))+len(v.m.Memories))
	case ExternGlobal:
		return uint(x.Index) < uint(len(v.importsOfKind(ExternGlobal))+len(v.m.Globals))
	case ExternTag:
		return uint(x.Index) < uint(len(v.importsOfKind(ExternTag))+len(v.m.Tags))
	}
	return false
}

func (v *moduleValidator) validateConstExprWithGlobalLimit(e Expr, want ValType, globalLimit int) error {
	if len(e.BodyBytes) != 0 {
		return v.validateConstExprDirectWithGlobalLimit(directConstExpr{body: e.BodyBytes}, want, globalLimit)
	}
	fv := &funcValidator{moduleValidator: v, funcIndex: -1, constOnly: true, constGlobalLimit: globalLimit}
	fv.resetStacks()
	fv.pushCtrl(ctrlFunc, nil, []ValType{want})
	for _, in := range e.Instrs {
		if err := fv.step(&in); err != nil {
			return err
		}
	}
	_, err := fv.popCtrl()
	return err
}

func (v val) unknown() bool { return v.t.lo&unknownValidationBit != 0 }

func (v *funcValidator) analysisFacts() *ValidatedFuncFacts {
	if v.moduleValidator == nil || v.analysis == nil {
		return nil
	}
	index := v.funcIndex - v.analysisFuncBase
	if index < 0 || index >= len(v.analysis.funcs) {
		return nil
	}
	return &v.analysis.funcs[index]
}

// beginFunc resets the per-function operand/control stacks so a single
// funcValidator can be reused across every function body in a module. Reusing
// the value and control slices keeps their capacity between functions, avoiding
// the append-from-nil regrowth that dominated validation allocations.
func (v *funcValidator) beginFunc(funcIndex int) {
	v.funcIndex = funcIndex
	v.constOnly = false
	v.resetStacks()
}

func (v *funcValidator) resetStacks() {
	if v.vals == nil {
		v.vals = v.valBuf[:0]
	} else {
		v.vals = v.vals[:0]
	}
	if v.ctrls == nil {
		v.ctrls = v.ctrlBuf[:0]
	} else {
		v.ctrls = v.ctrls[:0]
	}
}

func (v *funcValidator) top() *ctrlFrame { return &v.ctrls[len(v.ctrls)-1] }

func (v *funcValidator) push(t ValType) {
	v.vals = append(v.vals, val{t: t})
}

func (v *funcValidator) pushAll(ts []ValType) {
	for _, t := range ts {
		v.push(t)
	}
}

func (v *funcValidator) pop() (val, error) {
	f := v.top()
	if len(v.vals) == f.height {
		if f.unreachable {
			return val{t: ValType{lo: unknownValidationBit}}, nil
		}
		return val{}, v.verr(ErrTypeMismatch, "stack underflow")
	}
	x := v.vals[len(v.vals)-1]
	v.vals = v.vals[:len(v.vals)-1]
	return x, nil
}

func (v *funcValidator) popExpect(t ValType) error {
	x, err := v.pop()
	if err != nil {
		return err
	}
	if !x.unknown() && !v.subtype(x.t, t) {
		return v.verr(ErrTypeMismatch, x.t.String()+" is not "+t.String())
	}
	return nil
}

func (v *funcValidator) popAll(ts []ValType) error {
	for i := len(ts) - 1; i >= 0; i-- {
		if err := v.popExpect(ts[i]); err != nil {
			return err
		}
	}
	return nil
}

func (v *funcValidator) pushCtrl(k ctrlKind, in, out []ValType) error {
	if err := v.popAll(in); err != nil {
		return err
	}
	v.ctrls = append(v.ctrls, ctrlFrame{kind: k, in: in, out: out, height: len(v.vals), initHeight: len(v.localInitLog)})
	v.pushAll(in)
	return nil
}

func (v *funcValidator) popCtrl() (ctrlFrame, error) {
	if len(v.ctrls) == 0 {
		return ctrlFrame{}, v.verr(ErrTypeMismatch, "no control")
	}
	f := *v.top()
	if err := v.popAll(f.out); err != nil {
		return f, err
	}
	if len(v.vals) != f.height {
		return f, v.verr(ErrTypeMismatch, "leftover values")
	}
	v.restoreLocalInitialization(f.initHeight)
	v.ctrls = v.ctrls[:len(v.ctrls)-1]
	v.pushAll(f.out)
	return f, nil
}

func (v *funcValidator) unreachable() {
	f := v.top()
	v.vals = v.vals[:f.height]
	v.ctrls[len(v.ctrls)-1].unreachable = true
}

func (v *funcValidator) prepareLocalLookup() {
	if cap(v.localRunEnds) > smallLocalRunIndexCapacity && len(v.localRuns) < cap(v.localRunEnds)/4 {
		v.localRunEnds = nil
	} else {
		v.localRunEnds = v.localRunEnds[:0]
	}
	v.localLookupWork = 0
}

func (v *funcValidator) resetLocalInitialization() {
	if v.initializedLocals != nil {
		clear(v.initializedLocals)
	}
	v.localInitLog = v.localInitLog[:0]
}

func (v *funcValidator) restoreLocalInitialization(height int) {
	for len(v.localInitLog) > height {
		last := len(v.localInitLog) - 1
		delete(v.initializedLocals, v.localInitLog[last])
		v.localInitLog = v.localInitLog[:last]
	}
}

func (v *funcValidator) label(depth uint32) ([]ValType, error) {
	if uint(depth) >= uint(len(v.ctrls)) {
		return nil, v.verr(ErrUnknownLabel, "")
	}
	f := v.ctrls[len(v.ctrls)-1-int(depth)]
	if f.kind == ctrlLoop {
		return f.in, nil
	}
	return f.out, nil
}

func (v *funcValidator) subtype(a, b ValType) bool {
	if b.Kind() == ValBot || a.Kind() == ValBot {
		return true
	}
	if equalValType(a, b) {
		return true
	}
	if a.Kind() == ValRef && b.Kind() == ValRef {
		return v.refSubtype(a.Ref(), b.Ref())
	}
	return false
}
