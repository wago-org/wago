// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

const MaxIntegerInitializerBytes = 128
const MaxIntegerInitializerValues = 8

// ValidateIntegerInitializer checks the public integer constant-expression
// profile without evaluating values or allocating an operand stack. resolve
// supplies only immutable global types available in the initializer context.
// Source and artifact admission share this parser. A sealed standalone image
// limits it to the opcodes recorded in its retained expressions.
func ValidateIntegerInitializer(body []byte, expected wasm.ValType, resolve func(uint32) (wasm.ValType, bool)) error {
	const arithmetic = buildfeatures.StandaloneConstExprArithmeticOpcodes
	const i64Arithmetic = arithmetic & (7 << (0x7c - 0x40))
	if !scalarType(expected, false) || len(body) == 0 || len(body) > MaxIntegerInitializerBytes {
		return unsupported("bounded integer initializer required")
	}
	var stack [MaxIntegerInitializerValues]wasm.ValType
	depth := 0
	r := wasm.ReaderFrom(body)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return err
		}
		var typ wasm.ValType
		switch {
		case op == 0x0b:
			if r.HasNext() || depth != 1 || !wasm.EqualValType(stack[0], expected) {
				return unsupported("integer initializer result/end")
			}
			return nil
		case buildfeatures.StandaloneConstExprNumericOpcodes&(1<<(0x41-0x40)) != 0 && op == 0x41:
			_, err = r.I32()
			typ = wasm.I32
		case buildfeatures.StandaloneConstExprNumericOpcodes&(1<<(0x42-0x40)) != 0 && op == 0x42:
			_, err = r.I64()
			typ = wasm.I64
		case buildfeatures.StandaloneConstExprLowOpcodes&(1<<0x23) != 0 && op == 0x23:
			if resolve == nil {
				return unsupported("integer initializer has no available globals")
			}
			var index uint32
			index, err = r.U32()
			if err == nil {
				var ok bool
				typ, ok = resolve(index)
				if !ok || !scalarType(typ, false) {
					return unsupported("integer initializer requires an available immutable integer")
				}
			}
		case buildfeatures.ExtendedConstArithmetic && arithmetic != 0 && arithmetic&(uint64(1)<<(op-0x40)) != 0:
			typ = wasm.I32
			if i64Arithmetic != 0 && op >= 0x7c {
				typ = wasm.I64
			}
			if depth < 2 || !wasm.EqualValType(stack[depth-1], typ) || !wasm.EqualValType(stack[depth-2], typ) {
				return unsupported("integer initializer operand type/underflow")
			}
			depth--
			continue
		default:
			return unsupported("integer initializer opcode")
		}
		if err != nil {
			return err
		}
		if depth == len(stack) {
			return unsupported("integer initializer operand bound")
		}
		stack[depth] = typ
		depth++
	}
	return unsupported("integer initializer missing end")
}

func admitModuleIntegerInitializer(expr wasm.Expr, expected wasm.ValType, m *wasm.Module, limit int) error {
	if limit < 0 || limit > m.ImportedGlobalCount()+len(m.Globals) {
		return unsupported("initializer global scope")
	}
	if len(expr.Instrs) != 0 {
		return unsupported("integer initializer must be byte-backed")
	}
	return ValidateIntegerInitializer(expr.BodyBytes, expected, func(index uint32) (wasm.ValType, bool) {
		typ, ok := availableInitializerGlobal(m, index, limit)
		return typ.Type, ok
	})
}

// AdmitPublicInitializers runs on the original decoded expressions before
// frontend folding. Literal folding must not erase source resource limits.
func AdmitPublicInitializers(m *wasm.Module) error {
	immediate := buildfeatures.GC != 0 && admitRV64ImmediateReferenceModule(m)
	if m == nil || len(m.Imports) > MaxPublicImports || len(m.Memories) > MaxProductionMemories || m.MemCount() > MaxProductionMemories || m.TableCount() > MaxModuleTables || m.ImportedGlobalCount()+len(m.Globals) > MaxPublicGlobals || uint64(len(m.Data)) > uint64(MaxPublicCodeBytes)/16 || len(m.Elements) > MaxPublicElementSegments {
		return unsupported("public initializer count bound")
	}
	var aggregateParser *rootedScalarReferenceInitializer
	if buildfeatures.ReferenceSignatures {
		aggregateParser = newRootedScalarReferenceInitializer(m)
	}
	rootedInitializerEntries := uint64(0)
	rootedInitializerSegments := 0
	for _, table := range m.Tables {
		if !buildfeatures.ReferenceSignatures {
			if table.Init != nil {
				return unsupported("table initializer expression requires reference types")
			}
			continue
		}
		if table.Init != nil && table.Type.Ref.Nullable() && wasm.ExternReferenceType(wasm.RefVal(table.Type.Ref)) && rootedScalarAggregateNullExpression(*table.Init, table.Type.Ref) {
			continue
		}
		if table.Init != nil {
			if immediate && immediateCollectorType(wasm.RefVal(table.Type.Ref)) && immediateReferenceInitializer(*table.Init, m) {
				rootedInitializerSegments++
				rootedInitializerEntries += table.Type.Limits.Min
				if len(m.Elements)+rootedInitializerSegments > MaxPublicElementSegments || rootedInitializerEntries > MaxOwnedTableEntries {
					return unsupported("immediate table initializer retained bound")
				}
				continue
			}
			if rootedScalarTableReference(wasm.RefVal(table.Type.Ref), m) {
				if !aggregateParser.validateExpression(*table.Init, table.Type.Ref, m.ImportedGlobalCount()+len(m.Globals)) {
					return unsupported("aggregate table initializer expression")
				}
				if rootedScalarAggregateNullExpression(*table.Init, table.Type.Ref) {
					continue
				}
				rootedInitializerSegments++
				rootedInitializerEntries += table.Type.Limits.Min
				if len(m.Elements)+rootedInitializerSegments > MaxPublicElementSegments || rootedInitializerEntries > MaxOwnedTableEntries {
					return unsupported("aggregate table initializer retained bound")
				}
				continue
			}
			global := false
			var err error
			if buildfeatures.GC != 0 && admitRV64I31OfficialTableGlobalInitializer(m) {
				global = true
			} else {
				global, err = admitTableInitializer(*table.Init, m, table.Type.Ref)
			}
			if err != nil {
				return err
			}
			if global {
				if len(m.Elements) >= MaxPublicElementSegments || table.Type.Limits.Min > MaxOwnedTableEntries {
					return unsupported("table global initializer aggregate bound")
				}
				remaining := uint64(MaxOwnedTableEntries) - table.Type.Limits.Min
				for _, element := range m.Elements {
					entries := uint64(len(element.Kind.Funcs) + len(element.Kind.Exprs))
					if entries > remaining {
						return unsupported("table global initializer aggregate bound")
					}
					remaining -= entries
				}
			}
		}
	}
	localMutableReferences, err := admitLocalMutableFunctionGlobals(m)
	if err != nil {
		return err
	}
	hasReferenceGlobal := false
	for _, im := range m.Imports {
		if im.Type.Kind == wasm.ExternGlobal && wasm.EqualValType(im.Type.GlobalType().Type, wasm.FuncRef) {
			if !admitImportedFunctionGlobal(m, im.Type.GlobalType()) {
				return unsupported("reference global import requires immutable funcref and retained table")
			}
			hasReferenceGlobal = true
		}
	}
	for i, global := range m.Globals {
		if buildfeatures.ReferenceSignatures && abstractCollectorNullInitializer(global) || immediate && immediateCollectorType(global.Type.Type) && immediateReferenceInitializer(global.Init, m) {
			continue
		}
		if buildfeatures.ReferenceSignatures && rootedScalarReferenceGlobalInitializer(global, aggregateParser, m.ImportedGlobalCount()+i) {
			continue
		}
		if buildfeatures.GC != 0 && i == 0 && admitRV64I31OfficialGlobalInitializer(m) {
			continue
		}
		if wasm.EqualValType(global.Type.Type, wasm.FuncRef) {
			hasReferenceGlobal = true
			if admitPrimitiveReferenceGlobalInitializer(global, m, m.ImportedGlobalCount()+i) {
				continue
			}
			if err := admitLocalFunctionGlobal(global, m, m.ImportedGlobalCount()+i, localMutableReferences); err != nil {
				return err
			}
			continue
		}
		if _, ok := privateIndexedFunctionGlobal(global, m); ok {
			hasReferenceGlobal = true
			continue
		}
		if scalarType(global.Type.Type, false) {
			if err := admitModuleIntegerInitializer(global.Init, global.Type.Type, m, m.ImportedGlobalCount()+i); err != nil {
				return err
			}
		} else if len(global.Init.BodyBytes) > 0 && global.Init.BodyBytes[0] == 0x23 {
			if err := admitGlobalExpression(global.Init, m, global.Type.Type, m.ImportedGlobalCount()+i); err != nil {
				return err
			}
		}
	}
	if hasReferenceGlobal {
		if len(m.Exports) > MaxModuleExports {
			return unsupported("reference-global export count bound")
		}
		for _, ex := range m.Exports {
			if ex.Index.Kind == wasm.ExternGlobal {
				if typ, ok := m.GlobalTypeByIndex(ex.Index.Index); ok && wasm.EqualValType(typ.Type, wasm.FuncRef) {
					if err := admitReferenceGlobalExport(m, ex.Index.Index); err != nil {
						return err
					}
				}
			}
		}
	}
	for _, data := range m.Data {
		if data.Mode.Kind == wasm.DataActive {
			memory, ok := m.MemoryType(uint32(data.Mode.Mem))
			if !ok {
				return unsupported("active data memory index")
			}
			if err := admitMemoryType(memory, true, true); err != nil {
				return err
			}
			if err := admitModuleIntegerInitializer(data.Mode.Offset, wasm.MemoryAddrType(memory), m, m.ImportedGlobalCount()+len(m.Globals)); err != nil {
				return err
			}
		}
	}
	for _, element := range m.Elements {
		if element.Mode.Kind == wasm.ElemActive {
			offsetType := wasm.I32
			if table, ok := m.TableType(uint32(element.Mode.Table)); ok && table.Limits.Addr64 {
				offsetType = wasm.I64
			}
			if err := admitModuleIntegerInitializer(element.Mode.Offset, offsetType, m, m.ImportedGlobalCount()+len(m.Globals)); err != nil {
				return err
			}
		}
	}
	return nil
}

func admittedPublicScalarConst(expr wasm.Expr, typ wasm.ValType, production, public bool, imports []globalSpec) (uint64, error) {
	value, err := admittedScalarConst(expr, typ, production, imports)
	if err == nil || !public || !scalarType(typ, false) {
		return value, err
	}
	if len(expr.Instrs) != 0 {
		return 0, unsupported("integer initializer must be byte-backed")
	}
	err = ValidateIntegerInitializer(expr.BodyBytes, typ, func(index uint32) (wasm.ValType, bool) {
		if uint64(index) >= uint64(len(imports)) {
			return wasm.ValType{}, false
		}
		g := imports[index]
		return g.typ, !g.mutable
	})
	// Runtime metadata carries the original program; this value is typing only.
	return 0, err
}
