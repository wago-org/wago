// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// computePrivateGlobalOwners identifies non-imported, non-exported mutable scalar
// globals referenced by at most one local function in the module. Returns a slice
// indexed by global index: local funcIdx if uniquely owned, -1 if unused, -2 if
// shared across multiple functions, imported, exported, immutable, or non-scalar.
func computePrivateGlobalOwners(m *wasm.Module, nGlobals int, allHints []funcHints, sparseGlobals []shared.GlobalHint) []int32 {
	if nGlobals <= 0 || len(allHints) == 0 || len(sparseGlobals) == 0 {
		return nil
	}
	owner := make([]int32, nGlobals)
	for i := range owner {
		owner[i] = -1
	}
	importedGlobals := m.ImportedGlobalCount()
	for g := 0; g < nGlobals; g++ {
		if g < importedGlobals {
			owner[g] = -2
			continue
		}
		gt, ok := m.GlobalTypeByIndex(uint32(g))
		if !ok || !gt.Mutable {
			owner[g] = -2
			continue
		}
		vt := wasm.GlobalValueType(gt)
		if vt.Kind() == wasm.ValRef {
			owner[g] = -2
			continue
		}
		switch mtOf(vt) {
		case mtI32, mtI64, mtF32, mtF64:
		default:
			owner[g] = -2
		}
	}
	for _, ex := range m.Exports {
		if ex.Index.Kind == wasm.ExternGlobal && int(ex.Index.Index) < nGlobals {
			owner[ex.Index.Index] = -2
		}
	}
	for fnIdx := range allHints {
		s := allHints[fnIdx].globalStart
		c := allHints[fnIdx].globalCount
		if c == 0 {
			continue
		}
		for _, gh := range sparseGlobals[s : s+c] {
			g := int(gh.Index)
			if g < 0 || g >= nGlobals || owner[g] == -2 {
				continue
			}
			if owner[g] == -1 {
				owner[g] = int32(fnIdx)
			} else if owner[g] != int32(fnIdx) {
				owner[g] = -2
			}
		}
	}
	return owner
}

// computeGlobalInitOnlyWriters identifies non-imported, non-exported globals
// that are either never written by any global.set (-1) or only written by a
// single uncalled, non-table-referenced local function W (when the module has
// no imported functions that could re-enter W). For every function funcIdx != W,
// such globals are immutable for the entire duration of the call.
func computeGlobalInitOnlyWriters(m *wasm.Module, nGlobals int, allHints []funcHints, sparseGlobals []shared.GlobalHint) []int32 {
	if nGlobals <= 0 || len(allHints) == 0 || len(sparseGlobals) == 0 {
		return nil
	}
	writer := make([]int32, nGlobals)
	for i := range writer {
		writer[i] = -1
	}
	importedGlobals := m.ImportedGlobalCount()
	for g := 0; g < nGlobals; g++ {
		if g < importedGlobals {
			writer[g] = -2
			continue
		}
		gt, ok := m.GlobalTypeByIndex(uint32(g))
		if !ok {
			writer[g] = -2
			continue
		}
		if !gt.Mutable {
			writer[g] = -1
		}
	}
	for _, ex := range m.Exports {
		if ex.Index.Kind == wasm.ExternGlobal && int(ex.Index.Index) < nGlobals {
			if gt, ok := m.GlobalTypeByIndex(uint32(ex.Index.Index)); ok && gt.Mutable {
				writer[ex.Index.Index] = -2
			}
		}
	}
	for fnIdx := range allHints {
		s := allHints[fnIdx].globalStart
		c := allHints[fnIdx].globalCount
		if c == 0 {
			continue
		}
		for _, gh := range sparseGlobals[s : s+c] {
			if !gh.Written {
				continue
			}
			g := int(gh.Index)
			if g < 0 || g >= nGlobals || writer[g] == -2 {
				continue
			}
			if writer[g] == -1 {
				writer[g] = int32(fnIdx)
			} else if writer[g] != int32(fnIdx) {
				writer[g] = -2
			}
		}
	}
	hasCandidate := false
	for g := 0; g < nGlobals; g++ {
		if writer[g] >= 0 {
			hasCandidate = true
			break
		}
	}
	hasImports := m.ImportedFuncCount() > 0
	var inTable []bool
	var exportedFuncs []bool
	nonFuncElems := false
	if hasCandidate && !hasImports {
		importedFuncs := m.ImportedFuncCount()
		if m.TableCount() > 0 {
			for _, ex := range m.Exports {
				if ex.Index.Kind == wasm.ExternFunc {
					li := int(ex.Index.Index) - importedFuncs
					if li >= 0 && li < len(allHints) {
						if exportedFuncs == nil {
							exportedFuncs = make([]bool, len(allHints))
						}
						exportedFuncs[li] = true
					}
				}
			}
		}
		for _, e := range m.Elements {
			if e.Kind.Kind != wasm.ElemFuncs {
				nonFuncElems = true
				break
			}
			for _, fidx := range e.Kind.Funcs {
				li := int(fidx) - importedFuncs
				if li >= 0 && li < len(allHints) {
					if inTable == nil {
						inTable = make([]bool, len(allHints))
					}
					inTable[li] = true
				}
			}
		}
		if !nonFuncElems {
			cl := wasm.NewModuleInstructionClassifier(m, true)
			exprHasRefFunc := func(e wasm.Expr) bool {
				if shared.BodyHasRefFunc(e.BodyBytes, &cl) {
					return true
				}
				for _, in := range e.Instrs {
					if in.Kind == wasm.InstrRefFunc {
						return true
					}
				}
				return false
			}
			for i := range m.Globals {
				if exprHasRefFunc(m.Globals[i].Init) {
					nonFuncElems = true
					break
				}
			}
			if !nonFuncElems {
				for i := range m.Tables {
					if m.Tables[i].Init != nil && exprHasRefFunc(*m.Tables[i].Init) {
						nonFuncElems = true
						break
					}
				}
			}
			if !nonFuncElems {
				for i := range m.Code {
					if exprHasRefFunc(m.Code[i].Body) || shared.BodyHasRefFunc(m.Code[i].BodyBytes, &cl) {
						nonFuncElems = true
						break
					}
				}
			}
		}
	}
	anyUseful := false
	for g := 0; g < nGlobals; g++ {
		w := writer[g]
		if w >= 0 {
			if hasImports || nonFuncElems || int(w) >= len(allHints) || allHints[w].inlineCallSites != 0 ||
				(inTable != nil && inTable[w]) || (exportedFuncs != nil && exportedFuncs[w]) {
				writer[g] = -2
			} else {
				anyUseful = true
			}
		} else if w == -1 {
			if gt, ok := m.GlobalTypeByIndex(uint32(g)); ok && gt.Mutable {
				anyUseful = true
			}
		}
	}
	if !anyUseful {
		return nil
	}
	return writer
}

// promotePrivateGlobals promotes dead-on-entry single-function private globals in
