// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64 && !tinygo

package wasm

import (
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
)

// fastValidateModuleTables stores compact pre-encoded type/function/global
// lookup tables for validateFuncFastAsm without internal self-pointers so
// stack instances never escape to the heap.
type fastValidateModuleTables struct {
	localBuf      [256]effectValue
	cbuf          [64]uint64
	globalsBuf    [256]uint8
	globalsLen    int
	typeSigBuf    [64]uint64
	typeSigsHeap  []uint64
	typeSigsLen   int
	funcSigBuf    [256]uint64
	funcSigsHeap  []uint64
	funcSigsLen   int
	addrEff       effectValue
	table0FuncRef uint64
}

func (t *fastValidateModuleTables) release() {
	t.typeSigsHeap = nil
	t.funcSigsHeap = nil
}

func acquireFastValidateTables() *fastValidateModuleTables { return nil }

func encodeFastScalarSig(ft *CompType) uint64 {
	if len(ft.Params) > 16 || len(ft.Results) > 1 {
		return 0
	}
	var sig uint64 = (1 << 8) | uint64(len(ft.Params))
	for j, p := range ft.Params {
		pe := scalarLocalEffect(p)
		if pe == effectNone || pe == effectV128 {
			return 0
		}
		sig |= uint64(pe) << (9 + 3*uint(j))
	}
	if len(ft.Results) == 1 {
		re := scalarLocalEffect(ft.Results[0])
		if re == effectNone || re == effectV128 {
			return 0
		}
		sig |= uint64(re) << 5
	}
	return sig
}

func (v *moduleValidator) prepareFastValidateTables(t *fastValidateModuleTables) {
	t.addrEff = effectNone
	if properties, ok := v.memoryProperties(0); ok {
		t.addrEff = effectI32
		if properties&externTypeAddr64 != 0 {
			t.addrEff = effectI64
		}
	}
	t.table0FuncRef = 0
	if tt, ok := v.tableType(0); ok && tt.Ref == FuncRef.Ref() && !tt.Limits.Addr64 {
		t.table0FuncRef = 1
	}
	t.globalsLen = 0
	if len(v.importIndexes[ExternGlobal]) == 0 && len(v.m.Globals) <= len(t.globalsBuf) {
		t.globalsLen = len(v.m.Globals)
		for i := range v.m.Globals {
			eff := scalarLocalEffect(v.m.Globals[i].Type.Type)
			var entry uint8
			if eff != effectNone && eff != effectV128 {
				entry = uint8(eff)
				if v.m.Globals[i].Type.Mutable {
					entry |= 8
				}
			}
			t.globalsBuf[i] = entry
		}
	}

	numTypes := len(v.m.Types)
	plainTypes := true
	for i := 0; i < numTypes; i++ {
		if len(v.m.Types[i].SubTypes) != 1 || v.m.Types[i].SubTypes[0].Comp.Kind != CompFunc {
			plainTypes = false
			break
		}
	}
	if !plainTypes {
		t.typeSigsLen = 0
		t.funcSigsLen = 0
		return
	}

	t.typeSigsLen = numTypes
	var typeSigs []uint64
	if numTypes <= len(t.typeSigBuf) {
		typeSigs = t.typeSigBuf[:numTypes]
		t.typeSigsHeap = nil
	} else {
		if cap(t.typeSigsHeap) < numTypes {
			t.typeSigsHeap = make([]uint64, numTypes)
		} else {
			t.typeSigsHeap = t.typeSigsHeap[:numTypes]
		}
		typeSigs = t.typeSigsHeap
	}
	for i := 0; i < numTypes; i++ {
		typeSigs[i] = encodeFastScalarSig(&v.m.Types[i].SubTypes[0].Comp)
	}

	importedFuncIdxs := v.importIndexes[ExternFunc]
	importedFuncs := len(importedFuncIdxs)
	totalFuncs := importedFuncs + len(v.m.FuncTypes)
	t.funcSigsLen = totalFuncs
	var funcSigs []uint64
	if totalFuncs <= len(t.funcSigBuf) {
		funcSigs = t.funcSigBuf[:totalFuncs]
		t.funcSigsHeap = nil
	} else {
		if cap(t.funcSigsHeap) < totalFuncs {
			t.funcSigsHeap = make([]uint64, totalFuncs)
		} else {
			t.funcSigsHeap = t.funcSigsHeap[:totalFuncs]
		}
		funcSigs = t.funcSigsHeap
	}
	for i, impIdx := range importedFuncIdxs {
		ti := int(v.m.Imports[impIdx].Type.FuncType().Index)
		if uint(ti) < uint(numTypes) {
			funcSigs[i] = typeSigs[ti]
		} else {
			funcSigs[i] = 0
		}
	}
	for i, ftIdx := range v.m.FuncTypes {
		ti := int(ftIdx.Index)
		if uint(ti) < uint(numTypes) {
			funcSigs[importedFuncs+i] = typeSigs[ti]
		} else {
			funcSigs[importedFuncs+i] = 0
		}
	}
}

type fastValidateArgs struct {
	curPtr        uintptr // 0
	dataEnd       uintptr // 8
	localsPtr     uintptr // 16
	localsLen     int     // 24
	sbufPtr       uintptr // 32
	cbufPtr       uintptr // 40
	globalsPtr    uintptr // 48
	globalsLen    int     // 56
	funcSigsPtr   uintptr // 64
	funcSigsLen   int     // 72
	typeSigsPtr   uintptr // 80
	typeSigsLen   int     // 88
	address       uint64  // 96
	funcResEff    uint64  // 104
	table0FuncRef uint64  // 112
	clsPtr        uintptr // 120
	numPtr        uintptr // 128
	memPtr        uintptr // 136
	flagsOut      uint64  // 144
	okOut         uint64  // 152
}

//go:noescape
func validateFuncFastAsm(args *fastValidateArgs)

func (v *moduleValidator) tryValidateFuncFast(fn *Func, ft *CompType, scratch *scalarRunScratch, tables *fastValidateModuleTables) (ValidatedFuncFlags, bool) {
	if len(fn.BodyBytes) == 0 || len(ft.Results) > 1 {
		return 0, false
	}
	var resEff effectValue
	var extraFlags ValidatedFuncFlags
	if len(ft.Results) == 1 {
		resEff = scalarLocalEffect(ft.Results[0])
		if resEff == effectNone {
			return 0, false
		}
		if resEff == effectV128 {
			extraFlags |= ValidatedFuncUsesSIMD
		}
	}
	nParams := len(ft.Params)
	if nParams > len(tables.localBuf) {
		return 0, false
	}
	next := 0
	for _, p := range ft.Params {
		pe := scalarLocalEffect(p)
		if pe == effectNone {
			return 0, false
		}
		if pe == effectV128 {
			extraFlags |= ValidatedFuncUsesSIMD
		}
		tables.localBuf[next] = pe
		next++
	}
	for _, run := range fn.Locals.Runs {
		if run.Count > uint32(len(tables.localBuf)-next) {
			return 0, false
		}
		re := scalarLocalEffect(run.Type)
		if re == effectNone {
			return 0, false
		}
		if re == effectV128 {
			extraFlags |= ValidatedFuncUsesSIMD
		}
		end := next + int(run.Count)
		for ; next < end; next++ {
			tables.localBuf[next] = re
		}
	}
	if uint64(next) > uint64(v.limits.MaxFunctionLocals) {
		return 0, false
	}

	base := uintptr(unsafe.Pointer(unsafe.SliceData(fn.BodyBytes)))
	var locPtr uintptr
	if next > 0 {
		locPtr = uintptr(unsafe.Pointer(&tables.localBuf[0]))
	}
	var globPtr uintptr
	if tables.globalsLen > 0 {
		globPtr = uintptr(unsafe.Pointer(&tables.globalsBuf[0]))
	}
	var funcSigPtr uintptr
	if tables.funcSigsLen > 0 {
		if tables.funcSigsHeap != nil {
			funcSigPtr = uintptr(unsafe.Pointer(&tables.funcSigsHeap[0]))
		} else {
			funcSigPtr = uintptr(unsafe.Pointer(&tables.funcSigBuf[0]))
		}
	}
	var typeSigPtr uintptr
	if tables.typeSigsLen > 0 {
		if tables.typeSigsHeap != nil {
			typeSigPtr = uintptr(unsafe.Pointer(&tables.typeSigsHeap[0]))
		} else {
			typeSigPtr = uintptr(unsafe.Pointer(&tables.typeSigBuf[0]))
		}
	}
	args := fastValidateArgs{
		curPtr:        base,
		dataEnd:       base + uintptr(len(fn.BodyBytes)),
		localsPtr:     locPtr,
		localsLen:     next,
		sbufPtr:       uintptr(unsafe.Pointer(&scratch.sbuf[0])),
		cbufPtr:       uintptr(unsafe.Pointer(&tables.cbuf[0])),
		globalsPtr:    globPtr,
		globalsLen:    tables.globalsLen,
		funcSigsPtr:   funcSigPtr,
		funcSigsLen:   tables.funcSigsLen,
		typeSigsPtr:   typeSigPtr,
		typeSigsLen:   tables.typeSigsLen,
		address:       uint64(tables.addrEff),
		funcResEff:    uint64(resEff),
		table0FuncRef: tables.table0FuncRef,
		clsPtr:        uintptr(unsafe.Pointer(&scalarOpClass[0])),
		numPtr:        uintptr(unsafe.Pointer(&scalarNumericTable[0])),
		memPtr:        uintptr(unsafe.Pointer(&memScalarTable[0])),
	}
	validateFuncFastAsm(&args)
	if args.okOut == 0 {
		return 0, false
	}
	flags := extraFlags
	f := args.flagsOut
	if (buildfeatures.SignExtensionOps == 0 && f&2 != 0) ||
		(buildfeatures.NonTrappingFloatToIntConversion == 0 && f&128 != 0) ||
		(buildfeatures.BulkMemoryOperations == 0 && f&256 != 0) {
		return 0, false
	}
	if f&1 != 0 {
		flags |= ValidatedFuncTouchesMemory | ValidatedFuncUsesNonAtomicMemory
	}
	if f&2 != 0 {
		flags |= ValidatedFuncUsesSignExtension
	}
	if f&4 != 0 {
		flags |= ValidatedFuncHasControl
	}
	if f&8 != 0 {
		flags |= ValidatedFuncHasLoop
	}
	if f&16 != 0 {
		flags |= ValidatedFuncTouchesGlobal
	}
	if f&32 != 0 {
		flags |= ValidatedFuncHasDirectCall | ValidatedFuncMayCollect
	}
	if f&64 != 0 {
		flags |= ValidatedFuncUsesMemoryGrow
	}
	if f&128 != 0 {
		flags |= ValidatedFuncUsesSaturatingTrunc
	}
	if f&256 != 0 {
		flags |= ValidatedFuncUsesBulkMemory
	}
	if f&512 != 0 {
		flags |= ValidatedFuncHasIndirectCall | ValidatedFuncTouchesTable | ValidatedFuncMayCollect
	}
	return flags, true
}
