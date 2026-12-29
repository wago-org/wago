// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"errors"
	"fmt"
	goruntime "runtime"

	"github.com/wago-org/wago/src/core/compiler/frontend"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func stagedTwoLocalTableOperation(k wasm.InstrKind) (allowed bool, tableOperation bool) {
	switch k {
	case wasm.InstrTableCopy, wasm.InstrTableGet, wasm.InstrTableSet, wasm.InstrTableSize,
		wasm.InstrTableGrow, wasm.InstrTableFill, wasm.InstrTableInit, wasm.InstrElemDrop:
		return true, true
	case wasm.InstrCallIndirect, wasm.InstrReturnCallIndirect:
		return false, true
	default:
		return false, false
	}
}

func stagedTableInstrsAllowed(instrs []wasm.Instruction, allowed func(wasm.InstrKind) bool) (bool, error) {
	found := false
	for i := range instrs {
		in := &instrs[i]
		if _, tableOperation := stagedTwoLocalTableOperation(in.Kind); tableOperation {
			if !allowed(in.Kind) {
				return false, fmt.Errorf("instruction %s is outside the exact table operation slice", in.Kind.String())
			}
			found = true
		}
		for _, nested := range [][]wasm.Instruction{in.Body().Instrs, in.Then(), in.Else()} {
			nestedFound, err := stagedTableInstrsAllowed(nested, allowed)
			if err != nil {
				return false, err
			}
			found = found || nestedFound
		}
	}
	return found, nil
}

func stagedTableBodyAllowed(body wasm.Expr, allowed func(wasm.InstrKind) bool, classifier *wasm.ModuleInstructionClassifier) (bool, error) {
	if len(body.BodyBytes) == 0 {
		return stagedTableInstrsAllowed(body.Instrs, allowed)
	}
	found := false
	r := wasm.NewReader(body.BodyBytes)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false, err
		}
		var imm wasm.InstructionImmediate
		if err := classifier.ClassifyInto(r, op, &imm); err != nil {
			return false, err
		}
		if _, tableOperation := stagedTwoLocalTableOperation(imm.Kind); tableOperation {
			if !allowed(imm.Kind) {
				return false, fmt.Errorf("instruction %s is outside the exact table operation slice", imm.Kind.String())
			}
			found = true
		}
	}
	return found, nil
}

func stagedTwoLocalExternrefReadWriteShape(m *wasm.Module) bool {
	return m.ImportedTableCount() == 0 && len(m.Tables) == 2 &&
		m.Tables[0].Type.Limits.Addr64 && m.Tables[1].Type.Limits.Addr64 &&
		!m.Tables[0].Type.Limits.HasMax && !m.Tables[1].Type.Limits.HasMax &&
		wasm.EqualValType(wasm.RefVal(m.Tables[0].Type.Ref), wasm.ExternRef) &&
		wasm.EqualValType(wasm.RefVal(m.Tables[1].Type.Ref), wasm.FuncRef)
}

func stagedTwoLocalExternrefFillShape(m *wasm.Module) bool {
	return m.ImportedTableCount() == 0 && len(m.Tables) == 2 &&
		!m.Tables[0].Type.Limits.Addr64 && m.Tables[1].Type.Limits.Addr64 &&
		!m.Tables[0].Type.Limits.HasMax && !m.Tables[1].Type.Limits.HasMax &&
		wasm.EqualValType(wasm.RefVal(m.Tables[0].Type.Ref), wasm.ExternRef) &&
		wasm.EqualValType(wasm.RefVal(m.Tables[1].Type.Ref), wasm.ExternRef)
}

func stagedExactTableOperationShape(m *wasm.Module, label string, allowed func(wasm.InstrKind) bool) error {
	found := false
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	for i := range m.Code {
		bodyFound, err := stagedTableBodyAllowed(wasm.Expr{Instrs: m.Code[i].Body.Instrs, BodyBytes: m.Code[i].BodyBytes}, allowed, &classifier)
		if err != nil {
			return fmt.Errorf("function %d: %w", i, err)
		}
		found = found || bodyFound
	}
	if !found {
		return fmt.Errorf("the %s requires a table operation", label)
	}
	return nil
}

func stagedSoleExternrefGrowShape(m *wasm.Module) bool {
	return m.ImportedTableCount() == 0 && len(m.Tables) == 1 &&
		m.Tables[0].Type.Limits.Addr64 && !m.Tables[0].Type.Limits.HasMax &&
		wasm.EqualValType(wasm.RefVal(m.Tables[0].Type.Ref), wasm.ExternRef)
}

func stagedTwoLocalNoMaxTable64DeclarationShape(m *wasm.Module) bool {
	if m.ImportedTableCount() != 0 || len(m.Tables) != 2 || len(m.Code) != 0 || len(m.Elements) != 0 || len(m.Exports) != 0 {
		return false
	}
	for i := range m.Tables {
		t := &m.Tables[i]
		if t.Init != nil || !t.Type.Limits.Addr64 || t.Type.Limits.Min != 0 || t.Type.Limits.HasMax ||
			!wasm.EqualValType(wasm.RefVal(t.Type.Ref), wasm.FuncRef) {
			return false
		}
	}
	return true
}

func stagedImportedLocalNoMaxTable64DeclarationShape(m *wasm.Module) bool {
	if m.ImportedTableCount() != 1 || len(m.Tables) != 1 || m.TableCount() != 2 || len(m.Code) != 0 || len(m.Elements) != 0 || len(m.Exports) != 0 {
		return false
	}
	var imported *wasm.Import
	for i := range m.Imports {
		if m.Imports[i].Type.Kind == wasm.ExternTable {
			if imported != nil {
				return false
			}
			imported = &m.Imports[i]
		} else {
			return false
		}
	}
	if imported == nil || imported.Module != "spectest" || imported.Name != "table64" {
		return false
	}
	for _, tt := range []wasm.TableType{imported.Type.TableType(), m.Tables[0].Type} {
		if !tt.Limits.Addr64 || tt.Limits.Min != 0 || tt.Limits.HasMax ||
			!wasm.EqualValType(wasm.RefVal(tt.Ref), wasm.FuncRef) {
			return false
		}
	}
	return m.Tables[0].Init == nil
}

func stagedInertOversizedTable64Shape(m *wasm.Module) bool {
	if m.ImportedTableCount() != 0 || len(m.Tables) != 1 || len(m.Code) != 0 || len(m.Elements) != 0 {
		return false
	}
	t := &m.Tables[0]
	if t.Init != nil || !t.Type.Limits.Addr64 || !t.Type.Limits.HasMax ||
		t.Type.Limits.Min > frontend.StagedTable64Max() || t.Type.Limits.Max <= frontend.StagedTable64Max() ||
		!wasm.EqualValType(wasm.RefVal(t.Type.Ref), wasm.FuncRef) {
		return false
	}
	for i := range m.Exports {
		if m.Exports[i].Index.Kind == wasm.ExternTable {
			return false
		}
	}
	return true
}

func stagedFourLocalExternrefSizeGrowShape(m *wasm.Module) bool {
	if m.ImportedTableCount() != 0 || len(m.Tables) != 4 {
		return false
	}
	for i := range m.Tables {
		if !m.Tables[i].Type.Limits.Addr64 || !wasm.EqualValType(wasm.RefVal(m.Tables[i].Type.Ref), wasm.ExternRef) {
			return false
		}
	}
	return true
}

func stagedThreeLocalTableInit64Instruction(in wasm.Instruction) (bool, error) {
	switch in.Kind {
	case wasm.InstrTableInit:
		if in.Index2 != 2 {
			return false, fmt.Errorf("table.init targets table %d, want table64 index 2", in.Index2)
		}
		return true, nil
	case wasm.InstrTableCopy:
		if in.Index != 2 || in.Index2 != 2 {
			return false, fmt.Errorf("table.copy indexes %d,%d, want table64 index 2", in.Index, in.Index2)
		}
		return true, nil
	case wasm.InstrCallIndirect:
		if in.Index2 != 2 {
			return false, fmt.Errorf("call_indirect targets table %d, want table64 index 2", in.Index2)
		}
		return true, nil
	case wasm.InstrElemDrop:
		return true, nil
	default:
		if _, tableOperation := stagedTwoLocalTableOperation(in.Kind); tableOperation {
			return false, fmt.Errorf("instruction %s is outside the exact three-local table.init64 slice", in.Kind.String())
		}
		return false, nil
	}
}

func stagedThreeLocalTableInit64Instrs(instrs []wasm.Instruction) (foundInit, foundIndirect bool, err error) {
	for i := range instrs {
		in := &instrs[i]
		found, checkErr := stagedThreeLocalTableInit64Instruction(*in)
		if checkErr != nil {
			return false, false, checkErr
		}
		foundInit = foundInit || (found && in.Kind == wasm.InstrTableInit)
		foundIndirect = foundIndirect || (found && in.Kind == wasm.InstrCallIndirect)
		for _, nested := range [][]wasm.Instruction{in.Body().Instrs, in.Then(), in.Else()} {
			nestedInit, nestedIndirect, nestedErr := stagedThreeLocalTableInit64Instrs(nested)
			if nestedErr != nil {
				return false, false, nestedErr
			}
			foundInit = foundInit || nestedInit
			foundIndirect = foundIndirect || nestedIndirect
		}
	}
	return foundInit, foundIndirect, nil
}

func stagedThreeLocalTableInit64Body(body wasm.Expr, classifier *wasm.ModuleInstructionClassifier) (foundInit, foundIndirect bool, err error) {
	if len(body.BodyBytes) == 0 {
		return stagedThreeLocalTableInit64Instrs(body.Instrs)
	}
	r := wasm.NewReader(body.BodyBytes)
	for r.HasNext() {
		op, readErr := r.Byte()
		if readErr != nil {
			return false, false, readErr
		}
		var imm wasm.InstructionImmediate
		if classifyErr := classifier.ClassifyInto(r, op, &imm); classifyErr != nil {
			return false, false, classifyErr
		}
		found, checkErr := stagedThreeLocalTableInit64Instruction(wasm.Instruction{Kind: imm.Kind, Index: uint32(imm.Index), Index2: uint32(imm.Index2)})
		if checkErr != nil {
			return false, false, checkErr
		}
		foundInit = foundInit || (found && imm.Kind == wasm.InstrTableInit)
		foundIndirect = foundIndirect || (found && imm.Kind == wasm.InstrCallIndirect)
	}
	return foundInit, foundIndirect, nil
}

func stagedThreeLocalTableInit64Shape(m *wasm.Module) error {
	if m.ImportedTableCount() != 0 || len(m.Tables) != 3 {
		return errors.New("the exact three-local table.init64 slice requires three local tables and no table imports")
	}
	if m.ImportedFuncCount() == 0 {
		return errors.New("the exact three-local table.init64 slice requires retained function imports")
	}
	for i := range m.Tables {
		t := &m.Tables[i]
		if !wasm.EqualValType(wasm.RefVal(t.Type.Ref), wasm.FuncRef) {
			return fmt.Errorf("table %d is not funcref in the exact three-local table.init64 slice", i)
		}
		if t.Init != nil {
			return fmt.Errorf("table %d initializer expression is outside the exact three-local table.init64 slice", i)
		}
		if !t.Type.Limits.HasMax {
			return fmt.Errorf("table %d requires an explicit maximum in the exact three-local table.init64 slice", i)
		}
		wantAddr64 := i == 2
		if t.Type.Limits.Addr64 != wantAddr64 {
			return fmt.Errorf("table %d address form does not match the exact table32/table32/table64 slice", i)
		}
	}
	for i := range m.Elements {
		e := &m.Elements[i]
		if e.Mode.Kind == wasm.ElemActive && e.Mode.Table != 2 {
			return fmt.Errorf("active element segment %d targets table %d, want table64 index 2", i, e.Mode.Table)
		}
	}
	foundInit, foundIndirect := false, false
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	for i := range m.Code {
		bodyInit, bodyIndirect, err := stagedThreeLocalTableInit64Body(wasm.Expr{Instrs: m.Code[i].Body.Instrs, BodyBytes: m.Code[i].BodyBytes}, &classifier)
		if err != nil {
			return fmt.Errorf("function %d: %w", i, err)
		}
		foundInit = foundInit || bodyInit
		foundIndirect = foundIndirect || bodyIndirect
	}
	if !foundInit || !foundIndirect {
		return errors.New("the exact three-local table.init64 slice requires table.init and call_indirect on table 2")
	}
	return nil
}

func stagedTwoLocalTableShape(m *wasm.Module) error {
	if m.ImportedTableCount() != 0 || len(m.Tables) != 2 {
		return errors.New("the exact two-local-table slice requires two local tables and no table imports")
	}
	for i := range m.Tables {
		if m.Tables[i].Init != nil {
			return fmt.Errorf("table %d initializer expression is outside the exact two-local-table slice", i)
		}
	}
	exactExternrefReadWrite := stagedTwoLocalExternrefReadWriteShape(m)
	exactExternrefFill := stagedTwoLocalExternrefFillShape(m)
	exactIndexedIndirect := goruntime.GOOS == "linux" && goruntime.GOARCH == "riscv64" && (stagedOwnedTwoTable32IndirectShape(m) || stagedOwnedTwoTable64IndirectCallShape(m))
	exactIndexedTail := goruntime.GOOS == "linux" && goruntime.GOARCH == "riscv64" && stagedOwnedTwoTable64IndirectTailShape(m)
	if !exactExternrefReadWrite && !exactExternrefFill {
		for i := range m.Tables {
			if !m.Tables[i].Type.Limits.HasMax {
				return fmt.Errorf("table %d requires an explicit maximum in the exact two-local-table slice", i)
			}
		}
	}
	allowed := func(k wasm.InstrKind) bool {
		if exactExternrefReadWrite {
			return k == wasm.InstrTableGet || k == wasm.InstrTableSet
		}
		if exactExternrefFill {
			return k == wasm.InstrTableGet || k == wasm.InstrTableFill
		}
		if exactIndexedIndirect && k == wasm.InstrCallIndirect {
			return true
		}
		if exactIndexedTail && k == wasm.InstrReturnCallIndirect {
			return true
		}
		if supportsCompleteCore3Backend(goruntime.GOOS, goruntime.GOARCH) &&
			(k == wasm.InstrCallIndirect || k == wasm.InstrReturnCallIndirect) {
			return true
		}
		ok, _ := stagedTwoLocalTableOperation(k)
		return ok
	}
	return stagedExactTableOperationShape(m, "exact two-local-table slice", allowed)
}

func stagedTagFuncType(m *wasm.Module, index uint32, dst *wasm.CompType) bool {
	for i := range m.Imports {
		im := &m.Imports[i]
		if im.Type.Kind != wasm.ExternTag {
			continue
		}
		if index == 0 {
			return m.ResolveTypeFunc(im.Type.TagType().Type.Index, dst)
		}
		index--
	}
	if int(index) >= len(m.Tags) {
		return false
	}
	return m.ResolveTypeFunc(m.Tags[index].Type.Index, dst)
}

func stagedLocalFuncrefExceptionPayload(m *wasm.Module) (funcIndex uint32, typeIndex uint32, ok bool, err error) {
	for tag := uint32(0); tag < uint32(m.TagCount()); tag++ {
		var ft wasm.CompType
		if !stagedTagFuncType(m, tag, &ft) {
			return 0, 0, false, fmt.Errorf("bounded exception handling tag %d signature is unavailable", tag)
		}
		for _, typ := range ft.Params {
			if wasm.EqualValType(typ, wasm.I32) || wasm.EqualValType(typ, wasm.I64) || wasm.EqualValType(typ, wasm.F32) || wasm.EqualValType(typ, wasm.F64) {
				continue
			}
			if ok {
				return 0, 0, false, errors.New("bounded exception handling admits only one reference tag payload")
			}
			rt := typ.Ref()
			heap := rt.Heap()
			if m.TagCount() != 1 || len(ft.Params) != 1 || typ.Kind() != wasm.ValRef || rt.Nullable() || rt.Exact() || heap.Kind() != wasm.HeapTypeIndex {
				return 0, 0, false, errors.New("bounded exception handling admits only one local non-null indexed-function tag payload")
			}
			var payloadFunc wasm.CompType
			if !m.ResolveTypeFunc(heap.Type().Index, &payloadFunc) || len(payloadFunc.Params) != 0 || len(payloadFunc.Results) != 0 {
				return 0, 0, false, errors.New("bounded exception handling indexed-function payload must have type () -> ()")
			}
			typeIndex, ok = heap.Type().Index, true
		}
	}
	if !ok {
		return 0, 0, false, nil
	}
	if m.ImportedFuncCount() != 0 || m.ImportedTagCount() != 0 || m.Start != nil {
		return 0, 0, false, errors.New("bounded exception handling reference payload requires local functions, a local tag, and no start")
	}
	if len(m.Elements) != 1 || m.Elements[0].Mode.Kind != wasm.ElemDeclarative || m.Elements[0].Kind.Kind != wasm.ElemFuncs || len(m.Elements[0].Kind.Funcs) != 1 {
		return 0, 0, false, errors.New("bounded exception handling reference payload requires one declarative local function element")
	}
	funcIndex = uint32(m.Elements[0].Kind.Funcs[0])
	if int(funcIndex) >= m.FuncCount() || int(funcIndex) < m.ImportedFuncCount() {
		return 0, 0, false, errors.New("bounded exception handling reference payload element must name one local function")
	}
	declaredType, found := m.FuncTypeIndex(funcIndex)
	if !found || declaredType.Index != typeIndex {
		return 0, 0, false, errors.New("bounded exception handling reference payload function must have the exact indexed type")
	}
	return funcIndex, typeIndex, true, nil
}

func stagedExceptionHandlingShape(m *wasm.Module, exceptionReferences, tailCalls bool) error {
	if railshotExceptionHandlingSource(m) {
		return nil
	}
	const maxLocalTags = 9
	const maxTryTables = 24
	const maxCatches = 8
	if m.TagCount() == 0 || m.TagCount() > maxLocalTags {
		return fmt.Errorf("bounded exception handling requires one to %d total tags", maxLocalTags)
	}
	payloadFunc, payloadType, hasFuncrefPayload, err := stagedLocalFuncrefExceptionPayload(m)
	if err != nil {
		return err
	}
	exactTailTable := tailCalls && m.TableCount() == 1 && m.ImportedTableCount() == 0 && len(m.Elements) == 1
	if m.MemCount() != 0 || m.GlobalCount() != 0 || m.NumDataSegments() != 0 || (m.TableCount() != 0 && !exactTailTable) || (len(m.Elements) != 0 && !exactTailTable && !hasFuncrefPayload) {
		return errors.New("bounded exception handling requires functions without memory/global/data state and only the exact immutable local tail table")
	}
	for _, ex := range m.Exports {
		if ex.Index.Kind == wasm.ExternTable {
			return errors.New("bounded exception handling rejects exported tables")
		}
		if ex.Index.Kind == wasm.ExternFunc {
			ft, ok := m.FuncSignature(ex.Index.Index)
			if !ok {
				return fmt.Errorf("bounded exception handling export %q has no function signature", ex.Name)
			}
			if hasFuncrefPayload {
				if len(ft.Params) != 0 || len(ft.Results) > 1 {
					return errors.New("bounded exception handling reference-payload exports must be () -> () or return the sole nullable indexed function")
				}
				if len(ft.Results) == 1 {
					result := ft.Results[0]
					rt := result.Ref()
					heap := rt.Heap()
					if result.Kind() != wasm.ValRef || !rt.Nullable() || rt.Exact() || heap.Kind() != wasm.HeapTypeIndex || heap.Type().Index != payloadType {
						return fmt.Errorf("bounded exception handling reference-payload export %q has an unsupported result", ex.Name)
					}
				}
			}
			for _, typ := range append(append([]wasm.ValType(nil), ft.Params...), ft.Results...) {
				if typ.Kind() == wasm.ValRef && typ.Ref().Heap().Kind() == wasm.HeapAbs && (typ.Ref().Heap().Abs() == wasm.HeapExn || typ.Ref().Heap().Abs() == wasm.HeapNoExn) {
					return fmt.Errorf("bounded exception handling rejects exported exception-reference ABI in %q", ex.Name)
				}
			}
		}
	}
	for i := 0; i < m.ImportedFuncCount(); i++ {
		ft, ok := m.FuncSignature(uint32(i))
		if !ok || len(ft.Params) != 0 || len(ft.Results) != 0 {
			return fmt.Errorf("bounded exception handling imported function %d requires the exact () -> () transfer ABI", i)
		}
	}
	for i := uint32(0); i < uint32(m.TagCount()); i++ {
		var ft wasm.CompType
		if !stagedTagFuncType(m, i, &ft) || len(ft.Results) != 0 || len(ft.Params) > maxStagedEHTagParams {
			return fmt.Errorf("bounded exception handling tag %d requires at most %d scalar payloads and no results", i, maxStagedEHTagParams)
		}
		for _, typ := range ft.Params {
			if !wasm.EqualValType(typ, wasm.I32) && !wasm.EqualValType(typ, wasm.I64) && !wasm.EqualValType(typ, wasm.F32) && !wasm.EqualValType(typ, wasm.F64) && !hasFuncrefPayload {
				return fmt.Errorf("bounded exception handling tag %d payloads must be i32/i64/f32/f64", i)
			}
		}
	}
	tryCount, throwCount, refFuncCount := 0, 0, 0
	for i := range m.Code {
		rootCount := 0
		body := m.Code[i].BodyBytes
		r := wasm.NewReader(body)
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				return err
			}
			switch op {
			case 0x08:
				tag, err := r.U32()
				if err != nil || int(tag) >= m.TagCount() || (hasFuncrefPayload && tag != 0) {
					return errors.New("bounded exception handling throw must target a declared tag")
				}
				throwCount++
			case 0xd2:
				function, err := r.U32()
				if err != nil {
					return err
				}
				if !hasFuncrefPayload || function != payloadFunc {
					return errors.New("bounded exception handling ref.func must name the exact local payload function")
				}
				refFuncCount++
			case 0x0a:
				if !exceptionReferences {
					return errors.New("bounded exception handling rejects throw_ref")
				}
			case 0x12:
				if hasFuncrefPayload {
					return errors.New("bounded exception handling reference payload rejects tail calls")
				}
				if !tailCalls {
					return errors.New("bounded exception handling rejects tail calls before handler transfer is proven")
				}
				if _, err := r.U32(); err != nil {
					return err
				}
			case 0x13:
				if hasFuncrefPayload {
					return errors.New("bounded exception handling reference payload rejects tail calls")
				}
				if !tailCalls {
					return errors.New("bounded exception handling rejects tail calls before handler transfer is proven")
				}
				if _, err := r.U32(); err != nil {
					return err
				}
				if _, err := r.U32(); err != nil {
					return err
				}
			case 0x14:
				if _, err := r.U32(); err != nil {
					return err
				}
				if hasFuncrefPayload {
					return errors.New("bounded exception handling reference payload rejects call_ref")
				}
			case 0x15:
				if _, err := r.U32(); err != nil {
					return err
				}
				return fmt.Errorf("bounded exception handling function %d rejects reference tail calls", i)
			case 0x1f:
				tryCount++
				if tryCount > maxTryTables {
					return fmt.Errorf("bounded exception handling admits at most %d try_table constructs per module", maxTryTables)
				}
				if _, err := r.S33(); err != nil {
					return err
				}
				n, err := r.U32()
				if err != nil || n > maxCatches {
					return fmt.Errorf("bounded exception handling admits at most %d catches per try_table", maxCatches)
				}
				for j := uint32(0); j < n; j++ {
					kind, err := r.Byte()
					if err != nil {
						return err
					}
					switch wasm.CatchKind(kind) {
					case wasm.CatchTag, wasm.CatchRef:
						tag, err := r.U32()
						if err != nil || int(tag) >= m.TagCount() {
							return errors.New("bounded exception handling catch must target a declared tag")
						}
						if wasm.CatchKind(kind) == wasm.CatchRef {
							if !exceptionReferences {
								return errors.New("bounded exception handling rejects exception-reference catches")
							}
							rootCount++
						}
					case wasm.CatchAll:
					case wasm.CatchAllRef:
						if !exceptionReferences {
							return errors.New("bounded exception handling rejects exception-reference catches")
						}
						rootCount++
					default:
						return fmt.Errorf("bounded exception handling rejects unknown catch kind %d", kind)
					}
					if rootCount > 4 {
						return errors.New("bounded exception handling admits at most 4 rooted exception values per function")
					}
					if _, err := r.U32(); err != nil {
						return err
					}
				}
			default:
				if _, err := wasm.ClassifyInstructionImmediate(r, op); err != nil {
					return err
				}
			}
		}
		if hasFuncrefPayload && rootCount != 0 {
			if rootCount != 1 || len(body) < 3 || body[len(body)-3] != 0x0b || body[len(body)-2] != 0x1a || body[len(body)-1] != 0x0b {
				return errors.New("bounded exception handling reference catches must expose one rooted exn value and drop it immediately")
			}
		}
	}
	if hasFuncrefPayload && (refFuncCount != 1 || throwCount != 1) {
		return errors.New("bounded exception handling reference payload requires one ref.func and one throw")
	}
	_ = throwCount // retained for bounded support-scan accounting and diagnostics
	return nil
}

// compileWithFrontendFeatures is the internal staged path used to prove an
// implementation family before SupportedFeatures admits its public bit. Public
// entry points always validate RuntimeConfig first and pass its exact mapping.
type stagedNullReferenceProduct uint8

const (
	stagedNullReferenceProductFirst stagedNullReferenceProduct = iota + 1
	stagedNullReferenceProductBottomGlobals
)

func stagedNullReferenceProductShape(m *wasm.Module) (stagedNullReferenceProduct, error) {
	if m == nil || len(m.Imports) != 0 || m.Start != nil || m.TagCount() != 0 || m.MemCount() != 0 || m.TableCount() != 0 || len(m.Elements) != 0 || m.NumDataSegments() != 0 {
		return 0, errors.New("null-reference product requires only local functions and immutable local globals")
	}
	if len(m.Types) == 10 && m.FuncCount() == 9 && len(m.Code) == 9 && len(m.Globals) == 18 && len(m.Exports) == 9 {
		if err := stagedBottomNullReferenceProductShape(m); err != nil {
			return 0, err
		}
		return stagedNullReferenceProductBottomGlobals, nil
	}
	if len(m.Types) != 6 || m.FuncCount() != 5 || len(m.Code) != 5 || len(m.Globals) != 5 || len(m.Exports) != 5 {
		return 0, errors.New("null-reference product is not one of the two exact pinned module shapes")
	}
	var base wasm.CompType
	if !m.ResolveTypeFunc(0, &base) || len(base.Params) != 0 || len(base.Results) != 0 {
		return 0, errors.New("first null-reference product type 0 must be () -> ()")
	}
	indexed := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), false))
	results := []wasm.ValType{
		wasm.RefVal(wasm.AbsRef(wasm.HeapAny)),
		wasm.FuncRef,
		wasm.RefVal(wasm.AbsRef(wasm.HeapExn)),
		wasm.ExternRef,
		indexed,
	}
	heaps := []int64{-18, -16, -23, -17, 0}
	exports := []string{"anyref", "funcref", "exnref", "externref", "ref"}
	for i := range results {
		ft, found := m.FuncSignature(uint32(i))
		if !found || len(ft.Params) != 0 || len(ft.Results) != 1 || !wasm.EqualValType(ft.Results[0], results[i]) {
			return 0, fmt.Errorf("first null-reference product function %d has an unexpected signature", i)
		}
		if len(m.Code[i].Locals.Runs) != 0 || !isExactRefNullBody(m.Code[i].BodyBytes, heaps[i]) {
			return 0, fmt.Errorf("first null-reference product function %d must return exactly one null", i)
		}
		g := &m.Globals[i]
		if g.Type.Mutable || !wasm.EqualValType(g.Type.Type, results[i]) || !isExactRefNullBody(g.Init.BodyBytes, heaps[i]) {
			return 0, fmt.Errorf("first null-reference product global %d must be an immutable exact null", i)
		}
	}
	for i, ex := range m.Exports {
		if ex.Name != exports[i] || ex.Index.Kind != wasm.ExternFunc || int(ex.Index.Index) != i {
			return 0, fmt.Errorf("first null-reference product export %d is outside the exact function export set", i)
		}
	}
	return stagedNullReferenceProductFirst, nil
}

func stagedBottomNullReferenceProductShape(m *wasm.Module) error {
	var base wasm.CompType
	if !m.ResolveTypeFunc(0, &base) || len(base.Params) != 0 || len(base.Results) != 0 {
		return errors.New("bottom-global null-reference product type 0 must be () -> ()")
	}
	anyref := wasm.RefVal(wasm.AbsRef(wasm.HeapAny))
	nullref := wasm.RefVal(wasm.AbsRef(wasm.HeapNone))
	exnref := wasm.RefVal(wasm.AbsRef(wasm.HeapExn))
	nullexnref := wasm.RefVal(wasm.AbsRef(wasm.HeapNoExn))
	nullfuncref := wasm.RefVal(wasm.AbsRef(wasm.HeapNoFunc))
	nullexternref := wasm.RefVal(wasm.AbsRef(wasm.HeapNoExtern))
	indexed := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), false))
	results := []wasm.ValType{anyref, nullref, wasm.FuncRef, nullfuncref, exnref, nullexnref, wasm.ExternRef, nullexternref, indexed}
	globalGets := []uint32{0, 0, 1, 1, 2, 2, 3, 3, 1}
	exports := []string{"anyref", "nullref", "funcref", "nullfuncref", "exnref", "nullexnref", "externref", "nullexternref", "ref"}
	for i := range results {
		ft, found := m.FuncSignature(uint32(i))
		if !found || len(ft.Params) != 0 || len(ft.Results) != 1 || !wasm.EqualValType(ft.Results[0], results[i]) {
			return fmt.Errorf("bottom-global null-reference product function %d has an unexpected signature", i)
		}
		if len(m.Code[i].Locals.Runs) != 0 || !isExactGlobalGetBody(m.Code[i].BodyBytes, globalGets[i]) {
			return fmt.Errorf("bottom-global null-reference product function %d must return one exact immutable global", i)
		}
	}
	globalTypes := []wasm.ValType{
		nullref, nullfuncref, nullexnref, nullexternref,
		anyref, anyref, wasm.FuncRef, wasm.FuncRef, exnref, exnref, wasm.ExternRef, wasm.ExternRef,
		nullref, nullfuncref, nullexnref, nullexternref, indexed, indexed,
	}
	globalHeaps := []int64{-15, -13, -12, -14, -18, -15, -16, -13, -23, -12, -17, -14, -15, -13, -12, -14, 0, -13}
	for i := range globalTypes {
		g := &m.Globals[i]
		if g.Type.Mutable || !wasm.EqualValType(g.Type.Type, globalTypes[i]) || !isExactRefNullBody(g.Init.BodyBytes, globalHeaps[i]) {
			return fmt.Errorf("bottom-global null-reference product global %d must be an immutable exact null", i)
		}
	}
	for i, ex := range m.Exports {
		if ex.Name != exports[i] || ex.Index.Kind != wasm.ExternFunc || int(ex.Index.Index) != i {
			return fmt.Errorf("bottom-global null-reference product export %d is outside the exact function export set", i)
		}
	}
	return nil
}

func isExactRefNullBody(body []byte, heap int64) bool {
	r := wasm.NewReader(body)
	op, err := r.Byte()
	if err != nil || op != 0xd0 {
		return false
	}
	got, err := r.S33()
	if err != nil || got != heap {
		return false
	}
	end, err := r.Byte()
	return err == nil && end == 0x0b && r.BytesLeft() == 0
}

func isExactGlobalGetBody(body []byte, index uint32) bool {
	r := wasm.NewReader(body)
	op, err := r.Byte()
	if err != nil || op != 0x23 {
		return false
	}
	got, err := r.U32()
	if err != nil || got != index {
		return false
	}
	end, err := r.Byte()
	return err == nil && end == 0x0b && r.BytesLeft() == 0
}

func directCrossTailRegABI(ft *wasm.CompType) bool {
	if ft == nil || len(ft.Results) > 2 {
		return false
	}
	if len(ft.Results) == 2 && (!isIntegerWasmType(ft.Results[0]) || !isIntegerWasmType(ft.Results[1])) {
		return false
	}
	gp, fp := 0, 0
	for _, typ := range ft.Params {
		switch {
		case isIntegerWasmType(typ):
			gp++
		case wasm.EqualValType(typ, wasm.F32), wasm.EqualValType(typ, wasm.F64):
			fp++
		default:
			return false
		}
	}
	if gp > 7 || fp > 8 {
		return false
	}
	for _, typ := range ft.Results {
		if !isIntegerWasmType(typ) && !wasm.EqualValType(typ, wasm.F32) && !wasm.EqualValType(typ, wasm.F64) {
			return false
		}
	}
	return true
}

func isIntegerWasmType(typ wasm.ValType) bool {
	return wasm.EqualValType(typ, wasm.I32) || wasm.EqualValType(typ, wasm.I64)
}

func directCrossTailTargetABI(ft *wasm.CompType) bool {
	integerOnly := true
	for _, typ := range ft.Params {
		integerOnly = integerOnly && isIntegerWasmType(typ)
	}
	for _, typ := range ft.Results {
		integerOnly = integerOnly && isIntegerWasmType(typ)
	}
	if integerOnly {
		return true
	}
	if len(ft.Params) == 2 && wasm.EqualValType(ft.Params[0], wasm.I32) && wasm.EqualValType(ft.Params[1], wasm.F64) &&
		len(ft.Results) == 1 && wasm.EqualValType(ft.Results[0], wasm.F64) {
		return true
	}
	return len(ft.Params) == 1 && wasm.EqualValType(ft.Params[0], wasm.F64) &&
		len(ft.Results) == 1 && wasm.EqualValType(ft.Results[0], wasm.I32)
}

func unsafeDirectTailImportBitset(m *wasm.Module) ([]uint64, error) {
	imported := m.ImportedFuncCount()
	if imported == 0 {
		return nil, nil
	}
	var bits []uint64
	for localIdx := range m.Code {
		caller, ok := m.FuncSignature(uint32(imported + localIdx))
		if !ok {
			return nil, fmt.Errorf("function %d signature is unavailable", localIdx)
		}
		body := m.Code[localIdx].BodyBytes
		if len(body) == 0 {
			encoded, err := wasm.EncodeExpr(m.Code[localIdx].Body)
			if err != nil {
				return nil, fmt.Errorf("function %d body: %w", localIdx, err)
			}
			body = encoded
		}
		r := wasm.NewReader(body)
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				return nil, fmt.Errorf("function %d tail scan: %w", localIdx, err)
			}
			imm, err := wasm.ClassifyInstructionImmediate(r, op)
			if err != nil {
				return nil, fmt.Errorf("function %d tail scan: %w", localIdx, err)
			}
			if imm.Kind != wasm.InstrReturnCall || int(imm.Index) >= imported {
				continue
			}
			target, ok := m.FuncSignature(imm.Index)
			if !ok {
				return nil, fmt.Errorf("function %d return_call target %d signature is unavailable", localIdx, imm.Index)
			}
			if directCrossTailRegABI(caller) && directCrossTailRegABI(target) && directCrossTailTargetABI(target) {
				continue
			}
			if bits == nil {
				bits = make([]uint64, (imported+63)/64)
			}
			bits[imm.Index>>6] |= uint64(1) << (imm.Index & 63)
		}
	}
	return bits, nil
}

func validateThreadedExecutionBoundary(m *wasm.Module, bounds BoundsCheckMode, analyses ...*wasm.ValidatedModuleAnalysis) error {
	if m == nil {
		return errors.New("threads module is nil")
	}
	// Validation already requires a memory for every atomic access and wait.
	// atomic.fence is independent of linear memory and its ownership boundary.
	memories := m.MemCount()
	if memories == 0 {
		return nil
	}
	for i := 0; i < memories; i++ {
		mt, ok := m.MemoryType(uint32(i))
		if !ok || mt.Shared && !mt.Limits.HasMax {
			return errors.New("threads currently require shared memory with an exact maximum")
		}
	}
	_ = bounds
	if len(analyses) != 0 && analyses[0].ValidFor(m) {
		if analyses[0].Flags()&wasm.ValidatedFuncUsesNonAtomicMemory == 0 {
			return nil
		}
		// Preserve the exact instruction and function diagnostic on rejection.
	}
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	for function, fn := range m.Code {
		r := wasm.NewReader(fn.BodyBytes)
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				return err
			}
			var imm wasm.InstructionImmediate
			if err := classifier.ClassifyInto(r, op, &imm); err != nil {
				return err
			}
			// Memory accesses use the shared backing directory. Passive data
			// descriptors remain private to the instance control mapping.
			admittedMemory := op == 0xfe || op >= 0x28 && op <= 0x3e || op == 0xfd || imm.Kind == wasm.InstrMemorySize || imm.Kind == wasm.InstrMemoryCopy || imm.Kind == wasm.InstrMemoryFill || imm.Kind == wasm.InstrMemoryGrow || imm.Kind == wasm.InstrMemoryInit
			if (imm.TouchesMemory || imm.Kind == wasm.InstrMemoryGrow) && !admittedMemory {
				return fmt.Errorf("threads function %d uses %s outside the shared memory access boundary", function, imm.Kind.String())
			}
		}
	}
	return nil
}
