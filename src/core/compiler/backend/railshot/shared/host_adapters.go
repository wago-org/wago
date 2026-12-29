// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"fmt"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// HostAdapterSet returns the local functions that can be entered through the
// wrapper ABI. Valid WebAssembly requires every ref.func target to be declared
// by an export or initializer, so exports, start, element payloads, global
// initializers, and table initializers are the complete externally addressable
// set. Direct same-module calls use InternalEntry and do not need wrappers.
func HostAdapterSet(m *wasm.Module) ([]bool, error) {
	set := make([]bool, len(m.Code))
	imports := m.ImportedFuncCount()
	mark := func(index uint32) {
		local := int(index) - imports
		if local >= 0 && local < len(set) {
			set[local] = true
		}
	}
	for _, ex := range m.Exports {
		if ex.Index.Kind == wasm.ExternFunc {
			mark(ex.Index.Index)
		}
	}
	if m.Start != nil {
		mark(uint32(*m.Start))
	}
	for i := range m.Tables {
		if m.Tables[i].Init != nil {
			if err := walkConstRefFuncs(*m.Tables[i].Init, mark); err != nil {
				return nil, fmt.Errorf("table %d initializer: %w", i, err)
			}
		}
	}
	for i := range m.Globals {
		if err := walkConstRefFuncs(m.Globals[i].Init, mark); err != nil {
			return nil, fmt.Errorf("global %d initializer: %w", i, err)
		}
	}
	for i := range m.Elements {
		elem := &m.Elements[i]
		if elem.Kind.Kind == wasm.ElemFuncs {
			for _, index := range elem.Kind.Funcs {
				mark(uint32(index))
			}
			continue
		}
		for j := range elem.Kind.Exprs {
			if err := walkConstRefFuncs(elem.Kind.Exprs[j], mark); err != nil {
				return nil, fmt.Errorf("element %d expression %d: %w", i, j, err)
			}
		}
	}
	// The low-level backend historically exposes function zero as the invocation
	// seam for synthetic modules with no Wasm-visible entry at all. Preserve that
	// single test/tool entry while still eliding every direct-only callee.
	if len(set) != 0 {
		any := false
		for _, adapter := range set {
			any = any || adapter
		}
		if !any {
			set[0] = true
		}
	}
	return set, nil
}

func walkConstRefFuncs(expr wasm.Expr, mark func(uint32)) error {
	if len(expr.BodyBytes) == 0 {
		for i := range expr.Instrs {
			if expr.Instrs[i].Kind == wasm.InstrRefFunc {
				mark(expr.Instrs[i].Index)
			}
		}
		return nil
	}
	r := wasm.NewReader(expr.BodyBytes)
	for r.BytesLeft() != 0 {
		op, err := r.Byte()
		if err != nil {
			return err
		}
		if op == 0x0b {
			if r.BytesLeft() != 0 {
				return fmt.Errorf("trailing bytes after end")
			}
			return nil
		}
		imm, err := wasm.ClassifyInstructionImmediate(r, op)
		if err != nil {
			return err
		}
		if imm.Kind == wasm.InstrRefFunc {
			mark(imm.Index)
		}
	}
	return fmt.Errorf("missing end")
}

// LocalFuncRefsMayEscape reports whether instantiation may publish wrapper-ABI
// entries instead of FuncRefEntryInternal in the module's canonical funcref
// descriptors (and any tables populated from them). Callers that elide runtime
// home-tag checks on table 0 entries must require !LocalFuncRefsMayEscape(m).
//
// This mirrors instantiate.go's localFuncrefsMayEscape conservatively: returning
// true whenever a table, tag, imported/exported global, imported/exported
// function, or dynamic indirect/ref call signature carries any reference type.
func LocalFuncRefsMayEscape(m *wasm.Module) bool {
	if m == nil || m.ImportedTableCount() != 0 {
		return true
	}
	funcTypeHasRef := func(typeIdx uint32) bool {
		ft, ok := m.TypeFunc(typeIdx)
		if !ok {
			return true
		}
		for _, pt := range ft.Params {
			if pt.Kind() == wasm.ValRef {
				return true
			}
		}
		for _, rt := range ft.Results {
			if rt.Kind() == wasm.ValRef {
				return true
			}
		}
		return false
	}
	for i := range m.Imports {
		imp := &m.Imports[i]
		switch imp.Type.Kind {
		case wasm.ExternTable:
			return true
		case wasm.ExternGlobal:
			if imp.Type.GlobalType().Type.Kind() == wasm.ValRef {
				return true
			}
		case wasm.ExternFunc:
			if funcTypeHasRef(imp.Type.FuncType().Index) {
				return true
			}
		case wasm.ExternTag:
			if funcTypeHasRef(imp.Type.TagType().Type.Index) {
				return true
			}
		}
	}
	for i := range m.Tags {
		if funcTypeHasRef(m.Tags[i].Type.Index) {
			return true
		}
	}
	for i := range m.Exports {
		ex := &m.Exports[i]
		switch ex.Index.Kind {
		case wasm.ExternTable:
			return true
		case wasm.ExternGlobal:
			gt, ok := m.GlobalTypeByIndex(ex.Index.Index)
			if !ok || gt.Type.Kind() == wasm.ValRef {
				return true
			}
		case wasm.ExternFunc:
			ti, ok := m.FuncTypeIndex(ex.Index.Index)
			if !ok || funcTypeHasRef(ti.Index) {
				return true
			}
		}
	}
	// Match instantiate.go's c.dynamicFuncrefEscape for modules with tables.
	// Fast path: if no function type in the module mentions a ValRef, no dynamic
	// call instruction can carry a reference value.
	anyFuncTypeRef := false
	for i := range m.Types {
		for j := range m.Types[i].SubTypes {
			sub := &m.Types[i].SubTypes[j]
			if sub.Comp.Kind != wasm.CompFunc {
				continue
			}
			for _, pt := range sub.Comp.Params {
				if pt.Kind() == wasm.ValRef {
					anyFuncTypeRef = true
					break
				}
			}
			if !anyFuncTypeRef {
				for _, rt := range sub.Comp.Results {
					if rt.Kind() == wasm.ValRef {
						anyFuncTypeRef = true
						break
					}
				}
			}
			if anyFuncTypeRef {
				break
			}
		}
		if anyFuncTypeRef {
			break
		}
	}
	if !anyFuncTypeRef {
		return false
	}
	isDynamicCall := func(kind wasm.InstrKind) bool {
		switch kind {
		case wasm.InstrCallIndirect, wasm.InstrReturnCallIndirect, wasm.InstrCallRef, wasm.InstrReturnCallRef:
			return true
		default:
			return false
		}
	}
	var scanInstrs func([]wasm.Instruction) bool
	scanInstrs = func(instrs []wasm.Instruction) bool {
		for idx := range instrs {
			in := &instrs[idx]
			if isDynamicCall(in.Kind) && funcTypeHasRef(in.Index) {
				return true
			}
			if body := in.Body().Instrs; len(body) != 0 && scanInstrs(body) {
				return true
			}
			if thenInstrs := in.Then(); len(thenInstrs) != 0 && scanInstrs(thenInstrs) {
				return true
			}
			if elseInstrs := in.Else(); len(elseInstrs) != 0 && scanInstrs(elseInstrs) {
				return true
			}
		}
		return false
	}
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	for i := range m.Code {
		if body := m.Code[i].BodyBytes; len(body) != 0 {
			r := wasm.NewReader(body)
			var imm wasm.InstructionImmediate
			for r.HasNext() {
				op, err := r.Byte()
				if err != nil || classifier.ClassifyInto(r, op, &imm) != nil {
					return true
				}
				if isDynamicCall(imm.Kind) && funcTypeHasRef(imm.Index) {
					return true
				}
			}
			continue
		}
		if scanInstrs(m.Code[i].Body.Instrs) {
			return true
		}
	}
	return false
}
