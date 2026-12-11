// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime"
)

func newCallRelocTable(functions, capacity int) callRelocTable {
	if functions == 0 {
		return callRelocTable{}
	}
	return callRelocTable{
		offsets: make([]uint32, functions+1),
		data:    make([]callReloc, 0, capacity),
	}
}

func (t *callRelocTable) appendFunction(index int, relocs []callReloc) bool {
	if index < 0 || uint64(index) != uint64(t.next) || index+1 >= len(t.offsets) || uint64(len(t.data))+uint64(len(relocs)) > uint64(^uint32(0)) {
		return false
	}
	t.data = append(t.data, relocs...)
	t.offsets[index+1] = uint32(len(t.data))
	t.next++
	return true
}

// Hot finalization loops intentionally hoist the mode test and call these
// accessors directly. A combined accessor did not inline and cost 2.55% on the
// native many-functions compile benchmark.
func (t callRelocTable) serialFunction(index int) []callReloc {
	if index < 0 || index+1 >= len(t.offsets) {
		return nil
	}
	return t.data[t.offsets[index]:t.offsets[index+1]]
}

func (t callRelocTable) functions() int {
	if t.results != nil {
		return len(t.results)
	}
	if len(t.offsets) == 0 {
		return 0
	}
	return len(t.offsets) - 1
}

func isIntValType(t wasm.ValType) bool {
	return wasm.EqualValType(t, wasm.I32) || wasm.EqualValType(t, wasm.I64)
}

func preparedDirectIntSig(ft *wasm.CompType) bool {
	if len(ft.Params) > len(intArgRegs) || len(ft.Results) > len(intArgRegs) || len(ft.Results) > 2 && !registerQuadResultsSupported {
		return false
	}
	for _, typ := range ft.Params {
		if !isIntValType(typ) {
			return false
		}
	}
	for _, typ := range ft.Results {
		if !isIntValType(typ) {
			return false
		}
	}
	return true
}

func sigIsIntOnly(ft *wasm.CompType) bool {
	for _, t := range ft.Params {
		if !isIntValType(t) {
			return false
		}
	}
	for _, t := range ft.Results {
		if !isIntValType(t) {
			return false
		}
	}
	return true
}

// sigFitsRegABI reports whether a signature can use the register ABI: integer-
// and float params are assigned to separate GP/V banks; one result returns in
// X0/V0; two results use independent GP/FP banks, and integer-only signatures
// can return up to eight values in X0..X7; float-only signatures can likewise
// return in V0..V7. Mixed results use up to two registers in each bank.
func sigFitsRegABI(ft *wasm.CompType) bool {
	if len(ft.Results) > len(intArgRegs) && !(preparedDirectFloatSupported && len(ft.Results) <= len(fpArgRegs) && sigIsFloatOnly(ft)) ||
		len(ft.Results) > 2 && !registerQuadResultsSupported {
		return false
	}
	if len(ft.Results) > 2 && !sigIsIntOnly(ft) && !(preparedDirectFloatSupported && sigIsFloatOnly(ft)) && !sigHasMixedWideResults(ft) {
		return false
	}
	if len(ft.Results) == 2 && !((isIntValType(ft.Results[0]) && isIntValType(ft.Results[1])) ||
		(preparedDirectFloatSupported &&
			(isIntValType(ft.Results[0]) || isFloatValType(ft.Results[0])) &&
			(isIntValType(ft.Results[1]) || isFloatValType(ft.Results[1])))) {
		return false
	}
	gp, fp := 0, 0
	for _, t := range ft.Params {
		switch {
		case isIntValType(t):
			gp++
		case isFloatValType(t):
			fp++
		default:
			return false
		}
	}
	if gp > len(intArgRegs) || fp > len(fpArgRegs) {
		return false
	}
	for _, t := range ft.Results {
		if !isIntValType(t) && !isFloatValType(t) {
			return false
		}
	}
	return true
}

// sigFitsReferenceResultRegABI is the staged typed-tail extension of the native
// register ABI. It admits one funcref result in X0 with numeric parameters only.
// The descriptor pointer remains owned by the instance's bounded descriptor arena;
// no GC-managed reference or foreign wrapper result is admitted by this shape.
func sigFitsReferenceResultRegABI(ft *wasm.CompType) bool {
	if ft == nil || len(ft.Results) != 1 || !wasm.EqualValType(ft.Results[0], wasm.FuncRef) || len(ft.Params) > len(intArgRegs)+len(fpArgRegs) {
		return false
	}
	gp, fp := 0, 0
	for _, typ := range ft.Params {
		switch {
		case isIntValType(typ):
			gp++
		case isFloatValType(typ):
			fp++
		default:
			return false
		}
	}
	// Descriptor publication uses the cross-architecture staged classifier,
	// whose GP bank is capped at seven. Keep ARM64 aligned so eight-GP shapes
	// retain the wrapper fallback instead of requiring an unpublished internal tag.
	return gp < len(intArgRegs) && fp <= len(fpArgRegs)
}

// sigFitsV6RefRegABI reports whether a function signature containing at least
// one WasmRef parameter or result can use the ARM64 GP/FP register ABI in v6
// WasmGC mode (all WasmRefs are 32-bit GP values in X0..X7).
func sigFitsV6RefRegABI(ft *wasm.CompType) bool {
	if ft == nil || len(ft.Results) > 1 {
		return false
	}
	hasRef := false
	gp, fp := 0, 0
	for _, t := range ft.Params {
		switch {
		case isIntValType(t):
			gp++
		case t.Kind() == wasm.ValRef:
			gp++
			hasRef = true
		case isFloatValType(t):
			fp++
		default:
			return false
		}
	}
	if gp > len(intArgRegs) || fp > len(fpArgRegs) {
		return false
	}
	if len(ft.Results) == 1 {
		r := ft.Results[0]
		if r.Kind() == wasm.ValRef {
			hasRef = true
		} else if !isIntValType(r) && !isFloatValType(r) {
			return false
		}
	}
	return hasRef
}

// sigIsV6GPOnly reports whether every param and result in ft is a GP value
// (i32, i64, or any WasmRef) under the v6 WasmGC ABI.
func sigIsV6GPOnly(ft *wasm.CompType) bool {
	for _, t := range ft.Params {
		if !isIntValType(t) && t.Kind() != wasm.ValRef {
			return false
		}
	}
	for _, t := range ft.Results {
		if !isIntValType(t) && t.Kind() != wasm.ValRef {
			return false
		}
	}
	return true
}

// moduleUsesSyncHostCalls reports whether the module has any returning host
// import (a function import with results, not bound cross-instance). Such a
// module routes ALL host calls through the synchronous control frame, so the
// async host-call log and the control frame never both occupy offCustomCtx.
func moduleUsesSyncHostCalls(m *wasm.Module, bindings []ImportBinding) bool {
	imported := m.ImportedFuncCount()
	for i := 0; i < imported; i++ {
		if bindings != nil && i < len(bindings) && bindings[i].CrossInstance {
			continue
		}
		if ft, ok := m.FuncSignature(uint32(i)); ok && (len(ft.Results) != 0 || funcTypeUsesV128(ft)) {
			return true
		}
	}
	return false
}

// stageFlushSpills protects sources from the canonical stores in flushBelow.
func (f *fn) stageFlushSpills(belowSlots int, belowRoots []nodeID) {
	if belowSlots == 0 {
		return
	}
	nextSlot := f.spillFloor
	direct := true
	for pass := 0; pass < 2; pass++ {
		rootIndex := 0
		canonicalSlot := 0
		overlaps := false
		for next := f.s.head.next; next != sentinelNodeID; {
			id := next
			e := f.s.node(id)
			next = e.next
			canonical := false
			destination := -1
			if rootIndex < len(belowRoots) && id == belowRoots[rootIndex] {
				destination = canonicalSlot
				canonical = e.elemKind() == ekValue && e.st.kind == stSlot && e.st.slotIndex() == canonicalSlot
				canonicalSlot += rootMachineType(e).stackSlots()
				rootIndex++
			}
			if e.elemKind() != ekValue || e.st.kind != stSlot {
				continue
			}
			from, width := e.st.slotIndex(), e.st.typ.stackSlots()
			if pass == 0 && from+width > nextSlot {
				nextSlot = from + width
			}
			// A complete root already at its destination is skipped by the flush.
			// Deferred children and arguments never qualify for this exception.
			if from >= belowSlots || canonical {
				continue
			}
			overlaps = true
			if pass == 0 {
				direct = direct && destination >= from
				continue
			}
			for i := 0; i < width; i++ {
				f.ld64(X16, SP, f.spillOff(from+i))
				f.st64(SP, f.spillOff(nextSlot+i), X16)
			}
			e.st.aux = uint32(nextSlot)
			nextSlot += width
		}
		if !overlaps {
			return
		}
		if pass == 0 && direct {
			f.canonicalizeFlushSpills(belowSlots, belowRoots)
			break
		}
	}
	if nextSlot > f.maxSpill {
		f.maxSpill = nextSlot
	}
}

// beginNativeImportVariant selects the unchecked body only while every alias
// names the same immutable, runtime-admitted scalar native leaf. Such a body
// cannot enter Go or mutate its bindings; the ordinary body remains complete.
func (f *fn) beginNativeImportVariant() {
	if f.sc == nil || f.sc.nativeImportFast || !f.cacheNativeImportTarget {
		return
	}
	f.ld64(X16, linMemReg, -int32(offImportDispatchPtr))
	f.ld64(X17, X16, runtime.ImportDispatchCallerContextOffset)
	f.a.AndImm64(X17, X17, runtime.ImportDispatchCallerNativeLeafTag)
	f.nativeImportRouter = f.a.Cbnz64(X17)
	f.patchBranch19(f.nativeImportRouter, f.nativeImportRouter)
}
