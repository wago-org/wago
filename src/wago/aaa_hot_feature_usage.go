// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/frontend"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

type moduleRequirements struct {
	features             CoreFeatures
	elemStateCount       int
	dataStateCount       int
	moduleFacts          *frontend.ModuleFacts
	factsStorage         frontend.ModuleFacts
	factBools            [4]bool
	atomicWaitHelpers    bool
	indexedFuncRefTest   bool
	indexedFuncRefCast   bool
	arm64GCRefTestHelper bool
}

// moduleRequiredFeatures records optional core features that remain execution
// dependencies of the compiled artifact. Codec version 4 and later store the
// full public CoreFeatures mask and reject unknown bits. Compile-time-only
// features such as extended constant expressions are folded into initializer
// metadata.
func moduleRequiredFeatures(m *wasm.Module) CoreFeatures {
	return analyzeModuleRequirements(m).features
}

func analyzeModuleRequirements(m *wasm.Module) moduleRequirements {
	return analyzeModuleRequirementsWithValidation(m, nil)
}

func analyzeModuleRequirementsWithValidation(m *wasm.Module, analysis *wasm.ValidatedModuleAnalysis) moduleRequirements {
	var req moduleRequirements
	analyzeModuleRequirementsWithValidationInto(m, analysis, &req)
	return req
}

//go:noinline
func analyzeModuleRequirementsWithValidationInto(m *wasm.Module, analysis *wasm.ValidatedModuleAnalysis, dst *moduleRequirements) {
	if m == nil {
		*dst = moduleRequirements{}
		return
	}
	var out CoreFeatures
	programmaticCode := false
	elemStateCount, dataStateCount := 0, 0
	tableCount, memCount := m.TableCount(), m.MemCount()
	var factBools []bool
	if 2*tableCount+2*memCount <= len(dst.factBools) {
		factBools = dst.factBools[:2*tableCount+2*memCount]
		clear(factBools)
	} else {
		factBools = make([]bool, 2*tableCount+2*memCount)
	}
	dst.factsStorage = frontend.ModuleFacts{
		TableGrowUsed:  factBools[0:tableCount:tableCount],
		TableExported:  factBools[tableCount : 2*tableCount : 2*tableCount],
		MemoryGrowUsed: factBools[2*tableCount : 2*tableCount+memCount : 2*tableCount+memCount],
		MemoryExported: factBools[2*tableCount+memCount : 2*tableCount+2*memCount : 2*tableCount+2*memCount],
	}
	moduleFacts := &dst.factsStorage
	atomicWaitHelpers := false
	indexedFuncRefTest, indexedFuncRefCast := false, false
	arm64GCRefTestHelper := false
	if m.TagCount() != 0 {
		out |= CoreFeatureExceptionHandling
	}

	for _, rec := range m.Types {
		if len(rec.SubTypes) != 1 {
			// Empty and multi-member rec groups use the standardized recursive
			// type-section grammar even when all members are plain functions.
			out |= CoreFeatureTypedFunctionReferences
		}
		for _, sub := range rec.SubTypes {
			if sub.HasPrefix || len(sub.Supers) != 0 {
				out |= CoreFeatureGC
			}
			out |= requiredFeaturesForCompositeType(sub.Comp)
		}
	}
	for _, im := range m.Imports {
		switch im.Type.Kind {
		case wasm.ExternGlobal:
			out |= requiredFeaturesForValType(im.Type.GlobalType().Type)
			if im.Type.GlobalType().Mutable {
				out |= CoreFeatureMutableGlobal
			}
		case wasm.ExternTable:
			table := im.Type.TableType()
			out |= requiredFeaturesForTableRef(table.Ref)
			if table.Limits.Addr64 {
				out |= CoreFeatureTable64
			}
		}
	}
	for _, g := range m.Globals {
		out |= requiredFeaturesForValType(g.Type.Type)
		features, usesRefFunc := analyzeConstExprRequirements(g.Init, m.ImportedGlobalCount())
		out |= features
		moduleFacts.UsesRefFunc = moduleFacts.UsesRefFunc || usesRefFunc
	}
	for _, ex := range m.Exports {
		switch ex.Index.Kind {
		case wasm.ExternGlobal:
			if gt, ok := m.GlobalTypeByIndex(uint32(ex.Index.Index)); ok && gt.Mutable {
				out |= CoreFeatureMutableGlobal
			}
		case wasm.ExternTable:
			if uint64(ex.Index.Index) < uint64(len(moduleFacts.TableExported)) {
				moduleFacts.TableExported[ex.Index.Index] = true
			}
		case wasm.ExternMem:
			if uint64(ex.Index.Index) < uint64(len(moduleFacts.MemoryExported)) {
				moduleFacts.MemoryExported[ex.Index.Index] = true
			}
		}
	}
	if m.TableCount() > 1 {
		out |= CoreFeatureReferenceTypes
	}
	if m.ImportedMemCount()+len(m.Memories) > 1 {
		out |= CoreFeatureMultiMemory
	}
	for _, im := range m.Imports {
		if im.Type.Kind == wasm.ExternMem {
			if im.Type.MemType().Limits.Addr64 {
				out |= CoreFeatureMemory64
			}
			if im.Type.MemType().Shared {
				out |= CoreFeatureThreads
			}
		}
	}
	for _, memory := range m.Memories {
		if memory.Limits.Addr64 {
			out |= CoreFeatureMemory64
		}
		if memory.Shared {
			out |= CoreFeatureThreads
		}
	}
	for _, table := range m.Tables {
		out |= requiredFeaturesForTableRef(table.Type.Ref)
		if table.Init != nil {
			out |= CoreFeatureReferenceTypes
		}
		if table.Init != nil {
			out |= requiredFeaturesForConstExpr(*table.Init, m.ImportedGlobalCount())
		}
		if table.Type.Limits.Addr64 {
			out |= CoreFeatureTable64
		}
	}
	for i, elem := range m.Elements {
		if elem.Mode.Kind == wasm.ElemActive {
			out |= requiredFeaturesForConstExpr(elem.Mode.Offset, m.ImportedGlobalCount())
		}
		if elem.Kind.Kind == wasm.ElemTypedExprs {
			out |= requiredFeaturesForValType(wasm.RefVal(elem.Kind.Ref))
		}
		for _, expr := range elem.Kind.Exprs {
			features, usesRefFunc := analyzeConstExprRequirements(expr, m.ImportedGlobalCount())
			out |= features
			moduleFacts.UsesRefFunc = moduleFacts.UsesRefFunc || elem.Mode.Kind != wasm.ElemDeclarative && usesRefFunc
		}
		// Legacy declarations have no runtime values. Keep their feature bits
		// below while avoiding an otherwise unused per-function descriptor arena.
		moduleFacts.UsesRefFunc = moduleFacts.UsesRefFunc || (elem.Mode.Kind != wasm.ElemDeclarative && elem.Kind.Kind == wasm.ElemFuncs && len(elem.Kind.Funcs) != 0)
		if elem.Mode.Kind != wasm.ElemActive {
			out |= CoreFeatureBulkMemoryOperations
		}
		if elem.Mode.Kind == wasm.ElemPassive {
			elemStateCount = i + 1
		}
		if elem.Kind.Kind != wasm.ElemFuncs {
			out |= CoreFeatureReferenceTypes
		}
	}
	for i := 0; i < m.NumDataSegments(); i++ {
		data := m.DataSegment(i)
		if data.Mode.Kind == wasm.DataActive {
			out |= requiredFeaturesForConstExpr(data.Mode.Offset, m.ImportedGlobalCount())
		}
		if data.Mode.Kind == wasm.DataPassive {
			out |= CoreFeatureBulkMemoryOperations
			dataStateCount = i + 1
		}
	}
	var bodyClassifier wasm.ModuleInstructionClassifier
	bodyClassifierReady := false
	validatedBodies := analysis.ValidFor(m)
	if validatedBodies {
		elemStateCount = max(elemStateCount, int(analysis.ElemStateCount()))
		dataStateCount = max(dataStateCount, int(analysis.DataStateCount()))
	}
	allFastValidated := validatedBodies && len(m.Code) != 0 &&
		analysis.Flags()&(wasm.ValidatedFuncNeedsDetailedRequirements|wasm.ValidatedFuncUsesTableGrow|wasm.ValidatedFuncUsesMemoryGrow) == 0
	if allFastValidated {
		for i := range m.Code {
			if len(m.Code[i].BodyBytes) == 0 || analysis.Func(i).BodyBytes != uint32(len(m.Code[i].BodyBytes)) {
				allFastValidated = false
				break
			}
		}
	}
	if allFastValidated {
		allFlags := analysis.Flags()
		out |= requiredFeaturesForValidatedFlags(allFlags)
		if allFlags&wasm.ValidatedFuncUsesRefFunc != 0 {
			moduleFacts.UsesRefFunc = true
		}
		if allFlags&wasm.ValidatedFuncHasCallRef != 0 {
			moduleFacts.UsesCallRef = true
		}
		if allFlags&wasm.ValidatedFuncUsesAtomicWait != 0 {
			atomicWaitHelpers = true
		}
	} else {
		for functionIndex, fn := range m.Code {
			for _, local := range fn.Locals.Runs {
				out |= requiredFeaturesForValType(local.Type)
			}
			if validatedBodies && len(fn.BodyBytes) != 0 && analysis.Func(functionIndex).BodyBytes == uint32(len(fn.BodyBytes)) {
				bodyFacts := analysis.Func(functionIndex)
				out |= requiredFeaturesForValidatedFlags(bodyFacts.Flags)
				if bodyFacts.Flags&wasm.ValidatedFuncUsesRefFunc != 0 {
					moduleFacts.UsesRefFunc = true
				}
				if bodyFacts.Flags&wasm.ValidatedFuncHasCallRef != 0 {
					moduleFacts.UsesCallRef = true
				}
				if bodyFacts.Flags&wasm.ValidatedFuncUsesAtomicWait != 0 {
					atomicWaitHelpers = true
				}
				needsExactScan := bodyFacts.Flags&wasm.ValidatedFuncNeedsDetailedRequirements != 0 ||
					(bodyFacts.Flags&wasm.ValidatedFuncUsesTableGrow != 0 && len(moduleFacts.TableGrowUsed) > 1) ||
					(bodyFacts.Flags&wasm.ValidatedFuncUsesMemoryGrow != 0 && len(moduleFacts.MemoryGrowUsed) > 1)
				if !needsExactScan {
					if bodyFacts.Flags&wasm.ValidatedFuncUsesTableGrow != 0 && len(moduleFacts.TableGrowUsed) == 1 {
						moduleFacts.TableGrowUsed[0] = true
					}
					if bodyFacts.Flags&wasm.ValidatedFuncUsesMemoryGrow != 0 && len(moduleFacts.MemoryGrowUsed) == 1 {
						moduleFacts.MemoryGrowUsed[0] = true
					}
					continue
				}
			}
			if len(fn.BodyBytes) != 0 {
				if !bodyClassifierReady {
					bodyClassifier = wasm.NewModuleInstructionClassifier(m, true)
					bodyClassifierReady = true
				}
				out |= requiredFeaturesAndSegmentCountsForBodyBytes(fn.BodyBytes, &elemStateCount, &dataStateCount, moduleFacts, &atomicWaitHelpers, m, &indexedFuncRefTest, &indexedFuncRefCast, &arm64GCRefTestHelper, &bodyClassifier)
			} else if len(fn.Body.Instrs) != 0 {
				programmaticCode = true
				instrsModuleRequirements(fn.Body.Instrs, &elemStateCount, &dataStateCount, moduleFacts, &atomicWaitHelpers)
			}
		}
	}
	if buildfeatures.SIMD != 0 && programmaticCode && frontend.ModuleRequiresSIMD(m) {
		out |= CoreFeatureSIMD
	}
	sharedMemoryGrowth := false
	for index, used := range moduleFacts.MemoryGrowUsed {
		if !used {
			continue
		}
		if mt, ok := m.MemoryType(uint32(index)); ok && mt.Shared {
			sharedMemoryGrowth = true
			break
		}
	}
	dst.features = out
	dst.elemStateCount = elemStateCount
	dst.dataStateCount = dataStateCount
	dst.moduleFacts = moduleFacts
	dst.atomicWaitHelpers = atomicWaitHelpers || sharedMemoryGrowth
	dst.indexedFuncRefTest = indexedFuncRefTest
	dst.indexedFuncRefCast = indexedFuncRefCast
	dst.arm64GCRefTestHelper = arm64GCRefTestHelper
}

func requiredFeaturesForValidatedFlags(flags wasm.ValidatedFuncFlags) CoreFeatures {
	var out CoreFeatures
	if flags&wasm.ValidatedFuncUsesMultiValue != 0 {
		out |= CoreFeatureMultiValue
	}
	if flags&wasm.ValidatedFuncUsesBulkMemory != 0 {
		out |= CoreFeatureBulkMemoryOperations
	}
	if flags&wasm.ValidatedFuncUsesSaturatingTrunc != 0 {
		out |= CoreFeatureNonTrappingFloatToIntConversion
	}
	if flags&wasm.ValidatedFuncUsesReferenceTypes != 0 {
		out |= CoreFeatureReferenceTypes
	}
	if flags&wasm.ValidatedFuncUsesSignExtension != 0 {
		out |= CoreFeatureSignExtensionOps
	}
	if flags&wasm.ValidatedFuncUsesSIMD != 0 {
		out |= CoreFeatureSIMD
	}
	if flags&wasm.ValidatedFuncHasTailCall != 0 {
		out |= CoreFeatureTailCall
	}
	if flags&wasm.ValidatedFuncUsesTypedFunctionReferences != 0 {
		out |= CoreFeatureTypedFunctionReferences
	}
	if flags&wasm.ValidatedFuncUsesGC != 0 {
		out |= CoreFeatureGC
	}
	if flags&wasm.ValidatedFuncUsesExceptionHandling != 0 {
		out |= CoreFeatureExceptionHandling
	}
	if flags&wasm.ValidatedFuncUsesThreads != 0 {
		out |= CoreFeatureThreads
	}
	return out
}

func requiredFeaturesForConstExpr(expr wasm.Expr, importedGlobals int) CoreFeatures {
	features, _ := analyzeConstExprRequirements(expr, importedGlobals)
	return features
}

func analyzeConstExprRequirements(expr wasm.Expr, importedGlobals int) (CoreFeatures, bool) {
	body := expr.BodyBytes
	if len(body) == 0 {
		encoded, err := wasm.EncodeExpr(expr)
		if err != nil {
			return 0, true
		}
		body = encoded
	}
	return analyzeConstExprBytes(body, importedGlobals)
}

func analyzeConstExprBytes(body []byte, importedGlobals int) (CoreFeatures, bool) {
	n := len(body)
	if n >= 3 && body[n-1] == 0x0b {
		switch body[0] {
		case 0x41, 0x42: // i32.const / i64.const <leb> end
			if n <= 12 && body[n-2] < 0x80 {
				allCont := true
				for i := 1; i < n-2; i++ {
					if body[i] < 0x80 {
						allCont = false
						break
					}
				}
				if allCont {
					return 0, false
				}
			}
		case 0x43: // f32.const <4 bytes> end
			if n == 6 {
				return 0, false
			}
		case 0x44: // f64.const <8 bytes> end
			if n == 10 {
				return 0, false
			}
		}
	}
	r := wasm.ReaderFrom(body)
	var out CoreFeatures
	var imm wasm.InstructionImmediate
	usesRefFunc := false
	usesArithmetic, usesPriorLocal := false, false
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return out, true
		}
		if op == 0xd0 {
			probe := r
			if _, heap, err := probe.RefHeapType(); err == nil {
				out |= requiredFeaturesForHeapImmediate(heap)
			}
		}
		if err := wasm.ClassifyInstructionImmediateInto(&r, op, &imm); err != nil {
			return out, true
		}
		out |= requiredFeaturesForInstructionKind(imm.Kind)
		switch imm.Kind {
		case wasm.InstrRefFunc:
			usesRefFunc = true
		case wasm.InstrStructNew, wasm.InstrArrayNew, wasm.InstrArrayNewDefault,
			wasm.InstrAnyConvertExtern, wasm.InstrExternConvertAny:
			out |= CoreFeatureReferenceTypes | CoreFeatureGC
		case wasm.InstrGlobalGet:
			if int(imm.Index) >= importedGlobals {
				usesPriorLocal = true
			}
		case wasm.InstrI32Add, wasm.InstrI32Sub, wasm.InstrI32Mul,
			wasm.InstrI64Add, wasm.InstrI64Sub, wasm.InstrI64Mul:
			usesArithmetic = true
		}
	}
	if usesPriorLocal {
		out |= CoreFeatureExtendedConstExpressions
	} else if usesArithmetic {
		out |= CoreFeatureExtendedConst
	}
	return out, usesRefFunc
}

func requiredFeaturesForValTypes(types []wasm.ValType) CoreFeatures {
	var out CoreFeatures
	for _, typ := range types {
		out |= requiredFeaturesForValType(typ)
	}
	return out
}

func requiredFeaturesForCompositeType(comp wasm.CompType) CoreFeatures {
	switch comp.Kind {
	case wasm.CompFunc:
		out := requiredFeaturesForValTypes(comp.Params) | requiredFeaturesForValTypes(comp.Results)
		if len(comp.Results) > 1 {
			out |= CoreFeatureMultiValue
		}
		return out
	case wasm.CompStruct:
		out := CoreFeatureGC
		for _, field := range comp.Fields {
			if storage := field.Storage(); !storage.Packed() {
				out |= requiredFeaturesForValType(storage.Val())
			}
		}
		return out
	case wasm.CompArray:
		out := CoreFeatureGC
		if storage := comp.Array.Storage(); !storage.Packed() {
			out |= requiredFeaturesForValType(storage.Val())
		}
		return out
	default:
		return 0
	}
}

func requiredFeaturesForTableRef(ref wasm.RefType) CoreFeatures {
	// A nullable funcref table is an MVP shape. Every other declared table
	// reference uses a post-MVP reference type and must survive artifact gating.
	if wasm.EqualValType(wasm.RefVal(ref), wasm.FuncRef) {
		return 0
	}
	return requiredFeaturesForValType(wasm.RefVal(ref))
}

func requiredFeaturesForValType(typ wasm.ValType) CoreFeatures {
	switch typ.Kind() {
	case wasm.ValRef:
		out := CoreFeatureReferenceTypes
		rt := typ.Ref()
		heap := rt.Heap()
		if heap.Kind() == wasm.HeapAbs {
			switch heap.Abs() {
			case wasm.HeapAny, wasm.HeapEq, wasm.HeapI31, wasm.HeapStruct, wasm.HeapArray, wasm.HeapNone:
				out |= CoreFeatureGC
			case wasm.HeapExn, wasm.HeapNoExn:
				out |= CoreFeatureExceptionHandling
			case wasm.HeapNoFunc, wasm.HeapNoExtern:
				out |= CoreFeatureGC
			}
		}
		if heap.Kind() == wasm.HeapTypeIndex || !rt.Nullable() || rt.Exact() {
			out |= CoreFeatureTypedFunctionReferences
		}
		return out
	case wasm.ValVec:
		if wasm.EqualValType(typ, wasm.V128) {
			return CoreFeatureSIMD
		}
	}
	return 0
}

func requiredFeaturesForBareValueTypeByte(encoded byte) (CoreFeatures, bool) {
	switch encoded {
	case 0x40, byte(wasm.NumI32), byte(wasm.NumI64), byte(wasm.NumF32), byte(wasm.NumF64):
		return 0, true
	case 0x7b:
		return CoreFeatureSIMD, true
	case byte(wasm.HeapExn), byte(wasm.HeapArray), byte(wasm.HeapStruct), byte(wasm.HeapI31),
		byte(wasm.HeapEq), byte(wasm.HeapAny), byte(wasm.HeapExtern), byte(wasm.HeapFunc),
		byte(wasm.HeapNone), byte(wasm.HeapNoExtern), byte(wasm.HeapNoFunc), byte(wasm.HeapNoExn):
		return requiredFeaturesForValType(wasm.RefVal(wasm.AbsRef(wasm.AbsHeapType(encoded)))), true
	default:
		return 0, false
	}
}

func requiredFeaturesForBodyBytes(body []byte) CoreFeatures {
	elemStateCount, dataStateCount := 0, 0
	return requiredFeaturesAndSegmentCountsForBodyBytes(body, &elemStateCount, &dataStateCount, nil, nil, nil, nil, nil, nil, nil)
}

func requiredFeaturesAndSegmentCountsForBodyBytes(body []byte, elemStateCount, dataStateCount *int, facts *frontend.ModuleFacts, atomicWaitHelpers *bool, m *wasm.Module, indexedFuncRefTest, indexedFuncRefCast, arm64GCRefTestHelper *bool, classifier *wasm.ModuleInstructionClassifier) CoreFeatures {
	var out CoreFeatures
	r := wasm.NewReader(body)
	if classifier == nil {
		local := wasm.NewModuleInstructionClassifier(m, true)
		classifier = &local
	}
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			break
		}
		if kind, ok := wasm.ImmediateFreeInstructionKind(op); ok {
			out |= requiredFeaturesForInstructionKind(kind)
			continue
		}
		// Scalar constants and one-index control/local/global operations dominate
		// ordinary function bodies. The requirement pass only needs to consume
		// their immediate (and, for proposal opcodes, set a feature bit), so avoid
		// the general classifier and its reader adaptation on this hot path.
		switch op {
		case 0x05, 0x0b: // else, end
			continue
		case 0x0c, 0x0d, 0x10, 0x20, 0x21, 0x22, 0x23, 0x24: // br*, call, local.*, global.*
			if _, err := r.U32(); err != nil {
				return out
			}
			continue
		case 0x08: // throw
			if _, err := r.U32(); err != nil {
				return out
			}
			out |= CoreFeatureExceptionHandling
			continue
		case 0x12: // return_call
			if _, err := r.U32(); err != nil {
				return out
			}
			out |= CoreFeatureTailCall
			continue
		case 0x14, 0xd5, 0xd6: // call_ref, br_on_null, br_on_non_null
			if _, err := r.U32(); err != nil {
				return out
			}
			out |= CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences
			if op == 0x14 && facts != nil {
				facts.UsesCallRef = true
			}
			continue
		case 0x15: // return_call_ref
			if _, err := r.U32(); err != nil {
				return out
			}
			out |= CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences | CoreFeatureTailCall
			if facts != nil {
				facts.UsesCallRef = true
			}
			continue
		case 0x25, 0x26, 0xd2: // table.get, table.set, ref.func
			if _, err := r.U32(); err != nil {
				return out
			}
			out |= CoreFeatureReferenceTypes
			if op == 0xd2 && facts != nil {
				facts.UsesRefFunc = true
			}
			continue
		case 0x41:
			if _, err := r.I32(); err != nil {
				return out
			}
			continue
		case 0x42:
			if _, err := r.I64(); err != nil {
				return out
			}
			continue
		case 0x43:
			if err := r.Step(4); err != nil {
				return out
			}
			continue
		case 0x44:
			if err := r.Step(8); err != nil {
				return out
			}
			continue
		}
		if op == 0xfd {
			out |= CoreFeatureSIMD
		}
		if op == 0x02 || op == 0x03 || op == 0x04 {
			first, err := r.Byte()
			if err != nil {
				break
			}
			if features, ok := requiredFeaturesForBareValueTypeByte(first); ok {
				out |= features
			} else if first == 0x63 || first == 0x64 {
				_, heap, readErr := r.RefHeapType()
				if readErr != nil {
					break
				}
				out |= requiredFeaturesForHeapImmediate(heap)
				if first == 0x64 {
					out |= CoreFeatureTypedFunctionReferences
				}
			} else {
				out |= CoreFeatureMultiValue
				for first&0x80 != 0 {
					first, err = r.Byte()
					if err != nil {
						break
					}
				}
			}
			continue
		}
		if op == 0xd0 {
			_, heap, readErr := r.RefHeapType()
			if readErr != nil {
				break
			}
			out |= requiredFeaturesForHeapImmediate(heap)
			continue
		}
		if op == 0x1c {
			n, readErr := r.U32()
			if readErr != nil {
				break
			}
			for i := uint32(0); i < n; i++ {
				b, readErr := r.Byte()
				if readErr != nil {
					break
				}
				if features, ok := requiredFeaturesForBareValueTypeByte(b); ok {
					out |= features
				} else if b == 0x63 || b == 0x64 {
					_, heap, heapErr := r.RefHeapType()
					if heapErr != nil {
						break
					}
					out |= requiredFeaturesForHeapImmediate(heap)
					if b == 0x64 {
						out |= CoreFeatureTypedFunctionReferences
					}
				}
			}
			continue
		}
		var probe wasm.Reader
		if op == 0xfb {
			probe = *r
		}
		var imm wasm.InstructionImmediate
		if err := classifier.ClassifyInto(r, op, &imm); err != nil {
			break
		}
		segmentStateCount(imm.Kind, imm.Index, imm.Index2, elemStateCount, dataStateCount)
		recordModuleRequirementFact(imm.Kind, imm.Index, facts, atomicWaitHelpers)
		if op == 0xfb {
			recordRefTypeRequirements(m, imm.Kind, &probe, indexedFuncRefTest, indexedFuncRefCast, arm64GCRefTestHelper)
		}
		out |= requiredFeaturesForInstructionKind(imm.Kind)
		if imm.Kind == wasm.InstrCallIndirect && imm.Index2 != 0 {
			out |= CoreFeatureReferenceTypes
		}
	}
	return out
}

func recordRefTypeRequirements(m *wasm.Module, kind wasm.InstrKind, probe *wasm.Reader, refTest, refCast, arm64GCRefTestHelper *bool) {
	if m == nil || (kind != wasm.InstrRefTest && kind != wasm.InstrRefCast) {
		return
	}
	subopcode, err := probe.U32()
	if err != nil || (subopcode != 20 && subopcode != 21 && subopcode != 22 && subopcode != 23) {
		return
	}
	_, heap, err := probe.RefHeapType()
	if err != nil {
		return
	}
	if kind == wasm.InstrRefTest && (subopcode == 20 || subopcode == 21) && arm64GCRefTestHelper != nil {
		if heap >= 0 {
			if _, isFunc := m.TypeFunc(uint32(heap)); !isFunc {
				*arm64GCRefTestHelper = true
			}
		} else {
			switch heap {
			case -16, -17, -13, -14:
			default:
				*arm64GCRefTestHelper = true
			}
		}
	}
	if heap < 0 {
		return
	}
	if _, ok := m.TypeFunc(uint32(heap)); !ok {
		return
	}
	if kind == wasm.InstrRefTest {
		if refTest != nil {
			*refTest = true
		}
	} else if refCast != nil {
		*refCast = true
	}
}

func instrsModuleRequirements(instrs []wasm.Instruction, elemCount, dataCount *int, facts *frontend.ModuleFacts, atomicWaitHelpers *bool) {
	for i := range instrs {
		in := &instrs[i]
		segmentStateCount(in.Kind, in.Index, in.Index2, elemCount, dataCount)
		recordModuleRequirementFact(in.Kind, in.Index, facts, atomicWaitHelpers)
		instrsModuleRequirements(in.Body().Instrs, elemCount, dataCount, facts, atomicWaitHelpers)
		instrsModuleRequirements(in.Then(), elemCount, dataCount, facts, atomicWaitHelpers)
		instrsModuleRequirements(in.Else(), elemCount, dataCount, facts, atomicWaitHelpers)
	}
}

func recordModuleRequirementFact(kind wasm.InstrKind, index uint32, facts *frontend.ModuleFacts, atomicWaitHelpers *bool) {
	if atomicWaitHelpers != nil {
		switch kind {
		case wasm.InstrMemoryAtomicNotify, wasm.InstrMemoryAtomicWait32, wasm.InstrMemoryAtomicWait64:
			*atomicWaitHelpers = true
		}
	}
	if facts == nil {
		return
	}
	switch kind {
	case wasm.InstrTableGrow:
		if uint64(index) < uint64(len(facts.TableGrowUsed)) {
			facts.TableGrowUsed[index] = true
		}
	case wasm.InstrMemoryGrow:
		if uint64(index) < uint64(len(facts.MemoryGrowUsed)) {
			facts.MemoryGrowUsed[index] = true
		}
	case wasm.InstrRefFunc:
		facts.UsesRefFunc = true
	case wasm.InstrCallRef, wasm.InstrReturnCallRef:
		facts.UsesCallRef = true
	}
}

func requiredFeaturesForInstructionKind(kind wasm.InstrKind) CoreFeatures {
	if kind >= wasm.InstrI64Add128 && kind <= wasm.InstrI64MulWideU {
		return CoreFeatureWideArithmetic
	}
	if wasm.IsCoreAtomicInstructionKind(kind) {
		return CoreFeatureThreads
	}
	switch kind {
	case wasm.InstrI32Extend8S, wasm.InstrI32Extend16S, wasm.InstrI64Extend8S, wasm.InstrI64Extend16S, wasm.InstrI64Extend32S:
		return CoreFeatureSignExtensionOps
	case wasm.InstrMemoryInit, wasm.InstrMemoryCopy, wasm.InstrMemoryFill, wasm.InstrDataDrop:
		return CoreFeatureBulkMemoryOperations
	case wasm.InstrTableInit, wasm.InstrElemDrop, wasm.InstrTableCopy:
		return CoreFeatureBulkMemoryOperations | CoreFeatureReferenceTypes
	case wasm.InstrTableGet, wasm.InstrTableSet, wasm.InstrTableGrow, wasm.InstrTableSize, wasm.InstrTableFill,
		wasm.InstrRefNull, wasm.InstrRefIsNull, wasm.InstrRefFunc, wasm.InstrRefEq:
		return CoreFeatureReferenceTypes
	case wasm.InstrCallRef, wasm.InstrRefAsNonNull, wasm.InstrBrOnNull, wasm.InstrBrOnNonNull:
		return CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences
	case wasm.InstrRefI31, wasm.InstrI31GetS, wasm.InstrI31GetU,
		wasm.InstrRefTest, wasm.InstrRefCast, wasm.InstrBrOnCast, wasm.InstrBrOnCastFail,
		wasm.InstrAnyConvertExtern, wasm.InstrExternConvertAny:
		return CoreFeatureReferenceTypes | CoreFeatureGC
	case wasm.InstrReturnCall, wasm.InstrReturnCallIndirect:
		return CoreFeatureTailCall
	case wasm.InstrReturnCallRef:
		return CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences | CoreFeatureTailCall
	case wasm.InstrThrow, wasm.InstrThrowRef, wasm.InstrTryTable:
		return CoreFeatureExceptionHandling
	case wasm.InstrI32TruncSatF32S, wasm.InstrI32TruncSatF32U, wasm.InstrI32TruncSatF64S, wasm.InstrI32TruncSatF64U,
		wasm.InstrI64TruncSatF32S, wasm.InstrI64TruncSatF32U, wasm.InstrI64TruncSatF64S, wasm.InstrI64TruncSatF64U:
		return CoreFeatureNonTrappingFloatToIntConversion
	default:
		return 0
	}
}

func requiredFeaturesForHeapImmediate(heap int64) CoreFeatures {
	out := CoreFeatureReferenceTypes
	switch heap {
	case -22, -21, -20, -19, -18, -15: // array / struct / i31 / eq / any / none
		out |= CoreFeatureGC
	case -23, -12: // exn / noexn
		out |= CoreFeatureExceptionHandling
	case -14, -13: // noextern / nofunc
		out |= CoreFeatureGC
	default:
		if heap >= 0 {
			out |= CoreFeatureTypedFunctionReferences
		}
	}
	return out
}

func compiledStructuralRequiredFeatures(c *Compiled) CoreFeatures {
	if c == nil {
		return 0
	}
	out := c.requiredFeatures
	for i := range c.Types {
		typ := &c.Types[i]
		if !typ.Final || len(typ.Supers) != 0 || typ.HasDescribes || typ.HasDescriptor || typ.Kind == CompositeTypeStruct || typ.Kind == CompositeTypeArray {
			out |= CoreFeatureGC
		}
		switch typ.Kind {
		case CompositeTypeFunction:
			out |= requiredFeaturesForTypeDescriptors(typ.Params)
			out |= requiredFeaturesForTypeDescriptors(typ.Results)
			if len(typ.Results) > 1 {
				out |= CoreFeatureMultiValue
			}
		case CompositeTypeStruct, CompositeTypeArray:
			if aggregateTypesForImage {
				out |= aggregateStorageRequiredFeatures(typ)
			}
		}
	}
	if hostFunctionImportsBuilt {
		for _, sig := range c.importFuncSigs {
			if len(sig.Results) > 1 {
				out |= CoreFeatureMultiValue
			}
			out |= requiredFeaturesForPublicValTypes(sig.Params)
			out |= requiredFeaturesForPublicValTypes(sig.Results)
		}
	}
	for _, sig := range c.Funcs {
		if len(sig.Results) > 1 {
			out |= CoreFeatureMultiValue
		}
		out |= requiredFeaturesForPublicValTypes(sig.Params)
		out |= requiredFeaturesForPublicValTypes(sig.Results)
	}
	if globalImportsForImage {
		for _, g := range c.GlobalImports {
			out |= requiredFeaturesForStoredType(c, g.Type, g.HasValueType, g.ValueTypeIndex, false)
			if g.Mutable {
				out |= CoreFeatureMutableGlobal
			}
		}
	}
	if globalsForImage {
		for _, g := range c.Globals {
			if globalInitExpressionsForImage {
				out |= requiredFeaturesForConstExprBytes(g.InitExpr, len(c.GlobalImports))
			}
			out |= requiredFeaturesForStoredType(c, g.Type, g.HasValueType, g.ValueTypeIndex, false)
			if g.HasInitGlobal && g.InitGlobal >= len(c.GlobalImports) {
				out |= CoreFeatureExtendedConstExpressions
			}
		}
		for _, index := range c.GlobalExports {
			if index >= 0 && index < len(c.Globals) && c.Globals[index].Mutable {
				out |= CoreFeatureMutableGlobal
			}
		}
	}
	if memoriesForImage && c.memoryDir != nil && len(c.memoryDir.defs) != 0 {
		if len(c.memoryDir.defs) > 1 {
			out |= CoreFeatureMultiMemory
		}
		for _, memory := range c.memoryDir.defs {
			if memory.Addr64 {
				out |= CoreFeatureMemory64
			}
			if memory.Shared {
				out |= CoreFeatureThreads
			}
		}
	}
	if tablesForImage && c.HasTable {
		if c.hasExternrefTable() || c.tableCount() > 1 {
			out |= CoreFeatureReferenceTypes
		}
		for i := 0; i < c.tableCount(); i++ {
			def := c.tableDef(i)
			out |= requiredFeaturesForStoredType(c, c.tableElementType(i), def.HasValueType, def.ValueTypeIndex, true)
			if def.Addr64 {
				out |= CoreFeatureTable64
			}
		}
	}
	if activeElementsForImage {
		for _, elem := range c.Elems {
			out |= compiledElementRequiredFeatures(c, elem)
			if elem.TableIndex != 0 {
				out |= CoreFeatureReferenceTypes
			}
		}
	}
	if passiveElementsForImage {
		for _, elem := range c.passiveElems {
			out |= compiledElementRequiredFeatures(c, elem)
			if elem.Mode != ElemModeActive {
				out |= CoreFeatureBulkMemoryOperations
			}
		}
	}
	if activeDataForImage && segmentOffsetExpressionsForImage && c.compactData == nil {
		for i := range c.Data {
			out |= requiredFeaturesForConstExprBytes(c.Data[i].Offset.Expr, len(c.GlobalImports))
		}
	}
	if passiveDataForImage && len(c.PassiveData) != 0 {
		out |= CoreFeatureBulkMemoryOperations
	}
	return out
}

func compiledElementRequiredFeatures(c *Compiled, elem ElemInit) CoreFeatures {
	out := requiredFeaturesForStoredType(c, normalizedElemRefType(elem.RefType), elem.HasValueType, elem.ValueTypeIndex, !elem.HasValueType)
	if elem.RefType == ValExternRef {
		out |= CoreFeatureReferenceTypes
	}
	if segmentOffsetExpressionsForImage {
		out |= requiredFeaturesForConstExprBytes(elem.Offset.Expr, len(c.GlobalImports))
	}
	if elementExpressionsForImage || elementGlobalsForImage {
		for _, value := range elem.Values {
			if elementExpressionsForImage {
				out |= requiredFeaturesForConstExprBytes(value.Expr, len(c.GlobalImports))
			}
			if elementGlobalsForImage && value.HasGlobal && int(value.GlobalIndex) >= len(c.GlobalImports) {
				out |= CoreFeatureExtendedConstExpressions
			}
		}
	}
	return out
}

func compiledAggregateStorageRequiredFeatures(c *Compiled) CoreFeatures {
	var out CoreFeatures
	for i := range c.Types {
		out |= aggregateStorageRequiredFeatures(&c.Types[i])
	}
	return out
}

func aggregateStorageRequiredFeatures(typ *DefinedTypeDescriptor) CoreFeatures {
	var out CoreFeatures
	switch typ.Kind {
	case CompositeTypeStruct:
		for _, field := range typ.Fields {
			if !field.Storage.Packed {
				out |= requiredFeaturesForTypeDescriptor(field.Storage.Value)
			}
		}
	case CompositeTypeArray:
		if !typ.Array.Storage.Packed {
			out |= requiredFeaturesForTypeDescriptor(typ.Array.Storage.Value)
		}
	}
	return out
}

func requiredFeaturesForStoredType(c *Compiled, abi ValType, hasExact bool, exactIndex uint32, mvpFuncref bool) CoreFeatures {
	if hasExact && uint64(exactIndex) < uint64(len(c.ValueTypes)) {
		exact := c.ValueTypes[exactIndex]
		if mvpFuncref && exact.Kind == ValueTypeReference && exact.Ref.Nullable && !exact.Ref.Exact && !exact.Ref.Heap.Defined && exact.Ref.Heap.Abstract == AbstractHeapFunc {
			return 0 // nullable funcref storage is an MVP shape
		}
		out := requiredFeaturesForTypeDescriptor(exact)
		// The compiled ABI also carries the global's vector storage shape.
		if abi == ValV128 {
			out |= CoreFeatureSIMD
		}
		return out
	}
	if mvpFuncref && abi == ValFuncRef {
		return 0
	}
	return requiredFeaturesForPublicValType(abi)
}

func requiredFeaturesForTypeDescriptors(types []ValueTypeDescriptor) CoreFeatures {
	var out CoreFeatures
	for _, typ := range types {
		out |= requiredFeaturesForTypeDescriptor(typ)
	}
	return out
}

func requiredFeaturesForTypeDescriptor(typ ValueTypeDescriptor) CoreFeatures {
	if typ.Kind == ValueTypeV128 {
		return CoreFeatureSIMD
	}
	if !referenceTypeDescriptorsForImage || typ.Kind != ValueTypeReference {
		return 0
	}
	out := CoreFeatureReferenceTypes
	if typ.Ref.Heap.Defined || !typ.Ref.Nullable || typ.Ref.Exact {
		out |= CoreFeatureTypedFunctionReferences
	}
	if !typ.Ref.Heap.Defined {
		switch typ.Ref.Heap.Abstract {
		case AbstractHeapAny, AbstractHeapEq, AbstractHeapI31, AbstractHeapStruct, AbstractHeapArray, AbstractHeapNone:
			out |= CoreFeatureGC
		case AbstractHeapExn, AbstractHeapNoExn:
			out |= CoreFeatureExceptionHandling
		case AbstractHeapNoFunc, AbstractHeapNoExtern:
			out |= CoreFeatureGC
		}
	}
	return out
}

func requiredFeaturesForPublicValTypes(types []ValType) CoreFeatures {
	var out CoreFeatures
	for _, typ := range types {
		out |= requiredFeaturesForPublicValType(typ)
	}
	return out
}

func requiredFeaturesForPublicValType(typ ValType) CoreFeatures {
	var out CoreFeatures
	if isReferenceValType(typ) {
		out |= CoreFeatureReferenceTypes
	}
	if typ == ValAnyRef || typ == ValI31Ref {
		out |= CoreFeatureGC
	}
	if typ == ValExnRef {
		out |= CoreFeatureExceptionHandling
	}
	if typ == ValV128 {
		out |= CoreFeatureSIMD
	}
	return out
}
