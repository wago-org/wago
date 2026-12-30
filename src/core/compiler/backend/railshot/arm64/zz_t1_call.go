// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"encoding/binary"
	"fmt"
	"github.com/wago-org/wago/internal/buildfeatures"
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
	"math/bits"
	"os"
	"unsafe"
)

func newCallRelocTable(functions, capacity int) callRelocTable {
	if functions == 0 {
		return callRelocTable{}
	}
	if capacity >= 2048 {
		spanBytes := functions * int(unsafe.Sizeof(callRelocSpan{}))
		// Reserve ample virtual space (0 physical RSS until touched) so
		// inlined/saturated call sites never overflow and trigger a Go heap copy.
		dataCap := capacity*2 + 65536
		dataBytes := dataCap * int(unsafe.Sizeof(callReloc{}))
		if arena, err := runtime.NewScratchArena(spanBytes + dataBytes + 4096); err == nil && arena != nil {
			sb := arena.AllocAlignedZeroed(spanBytes, int(unsafe.Alignof(callRelocSpan{})))
			db := arena.AllocAligned(dataBytes, int(unsafe.Alignof(callReloc{})))
			if len(sb) == spanBytes && len(db) == dataBytes {
				return callRelocTable{
					spans: unsafe.Slice((*callRelocSpan)(unsafe.Pointer(&sb[0])), functions),
					data:  unsafe.Slice((*callReloc)(unsafe.Pointer(&db[0])), dataCap)[:0],
					arena: arena,
				}
			}
			_ = arena.Close()
		}
	}
	return callRelocTable{
		spans: make([]callRelocSpan, functions),
		data:  make([]callReloc, 0, capacity),
	}
}

func (t *callRelocTable) close() {
	if t != nil && t.arena != nil {
		t.spans = nil
		t.data = nil
		_ = t.arena.Close()
		t.arena = nil
	}
}

func (t *callRelocTable) appendFunction(index int, relocs []callReloc) bool {
	if index < 0 || index >= len(t.spans) || uint64(len(t.data))+uint64(len(relocs)) > uint64(^uint32(0)) {
		return false
	}
	if len(relocs) == 0 {
		t.spans[index] = callRelocSpan{}
		return true
	}
	start := uint32(len(t.data))
	if end := len(t.data) + len(relocs); end <= cap(t.data) {
		copy(t.data[len(t.data):end], relocs)
		t.data = t.data[:end]
	} else {
		t.data = append(t.data, relocs...)
	}
	t.spans[index] = callRelocSpan{start: start, end: uint32(len(t.data))}
	return true
}

// Hot finalization loops intentionally hoist the mode test and call these
// accessors directly. A combined accessor did not inline and cost 2.55% on the
// native many-functions compile benchmark.
func (t callRelocTable) serialFunction(index int) []callReloc {
	if index < 0 || index >= len(t.spans) {
		return nil
	}
	sp := t.spans[index]
	return t.data[sp.start:sp.end]
}

func (t callRelocTable) functions() int {
	return len(t.spans)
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
func (f *zT1Body) stageFlushSpills(belowSlots int, belowRoots []nodeID) {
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
func (f *zT1Body) beginNativeImportVariant() {
	if f.sc == nil || f.sc.nativeImportFast || !f.cacheNativeImportTarget {
		return
	}
	f.ld64(X16, linMemReg, -int32(offImportDispatchPtr))
	f.ld64(X17, X16, runtime.ImportDispatchCallerContextOffset)
	f.a.AndImm64(X17, X17, runtime.ImportDispatchCallerNativeLeafTag)
	f.nativeImportRouter = f.a.Cbnz64(X17)
	f.patchBranch19(f.nativeImportRouter, f.nativeImportRouter)
}

// invalidateGlobalsCache drops the cached global cell pointer (unpins its
// register). Called from flush, so the cache never spans a call/control boundary.
func (f *zT1Fn) invalidateGlobalsCache() {
	if f.globalCellReg != regNone {
		f.pinned = f.pinned.remove(f.globalCellReg)
		f.globalCellReg = regNone
		if regallocCheckEnabled {
			checkGlobalCell(f)
		}
	}
}

func (f *zT1Fn) replaceStorage(e *elem, st storage) {
	// Replacements move the same semantic value between registers, locals, and
	// spills. Preserve collector-root identity and semantic provenance unless a
	// producer explicitly marks a newly-created value.
	st.setGCRoot(st.hasGCRoot() || e.st.hasGCRoot())
	st.setValueFacts(st.valueFacts() | e.st.valueFacts())
	if st.typ == mtCustom && e.st.typ == mtCustom {
		st.cval = e.st.cval
	}
	e.st = st
	if regallocCheckEnabled {
		f.checkTrackMemRef(e)
	}
}

func (f *zT1Body) pushValue(st storage) *elem {
	e := f.s.pushValue(st)
	if regallocCheckEnabled {
		f.checkTrackMemRef(e)
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources && st.kind == stMemRef {
		f.rememberProfileNode(e)
	}
	return e
}

func (f *zT1Body) erase(e *elem) {
	if regallocCheckEnabled {
		f.checkConsumeMemRef(e)
	}
	f.s.clearElemCold(e)
	f.s.erase(e)
}

// globalCellPtr returns a register holding &global[x]'s cell (the pointer at
// [[linMemReg-GlobalsPtrOffset] + x*8]), caching it across a straight-line run. Both the
// array base and each cell pointer are loop-invariant, so a hot global reloads
// neither after its first access: the value load/store then reads/writes [cellReg]
// directly. Single-entry — a different global evicts the previous one. On arm64 the
// div/shift ops are fully orthogonal (SDIV/UDIV/LSLV/…), so — unlike amd64, which
// had to keep this pinned register clear of the fixed-role RAX/RCX/RDX (clobbered
// without consulting the operand model) — no allocation mask is needed. Invalidated
// at every flush, so it never spans a call or control-flow boundary; the pointer
// never changes, so re-deriving it after a boundary is always correct.
func (f *zT1Body) globalCellPtr(x uint32) Reg {
	if f.globalCellReg != regNone && f.globalCellIdx == x {
		return f.globalCellReg
	}
	f.invalidateGlobalsCache()                         // evict a stale cell for a different global
	r := f.allocReg(0)                                 // no fixed-register ALU roles on arm64
	f.ld64(r, linMemReg, -int32(abi.GlobalsPtrOffset)) // r = slot array (base), used transiently
	f.ld64(r, r, int32(x*8))                           // r = &global[x]
	f.pinned = f.pinned.add(r)
	f.globalCellReg, f.globalCellIdx = r, x
	if regallocCheckEnabled {
		checkGlobalCell(f.zT1Fn)
	}
	return r
}

func (f *zT1Body) compactCallRelocField(value int) uint32 {
	if value < 0 || uint64(value) >= uint64(invalidCallRelocField) {
		f.setRepresentationLimit(functionRepresentationCallReloc)
		return 0
	}
	return uint32(value)
}

func (f *zT1Body) newCallReloc(at, target int, internal bool) callReloc {
	return callReloc{
		at:       f.compactCallRelocField(at),
		target:   f.compactCallRelocField(target),
		internal: internal,
	}
}

func preparedDirectFloatSig(ft *wasm.CompType) bool {
	if len(ft.Params) > len(fpArgRegs) || len(ft.Results) > len(fpArgRegs) {
		return false
	}
	for _, typ := range ft.Params {
		if !isFloatValType(typ) {
			return false
		}
	}
	for _, typ := range ft.Results {
		if !isFloatValType(typ) {
			return false
		}
	}
	return true
}

func preparedDirectMixedSig(ft *wasm.CompType) bool {
	if len(ft.Params) > 4 || len(ft.Results) > 4 || len(ft.Results) > 2 && !sigHasMixedWideResults(ft) {
		return false
	}
	for _, typ := range ft.Params {
		if !isIntValType(typ) && !isFloatValType(typ) {
			return false
		}
	}
	for _, typ := range ft.Results {
		if !isIntValType(typ) && !isFloatValType(typ) {
			return false
		}
	}
	return !preparedDirectIntSig(ft) && !preparedDirectFloatSig(ft)
}

func stagedTailRegisterABI(ft *wasm.CompType, staged bool) bool {
	return sigFitsRegABI(ft) || staged && sigFitsReferenceResultRegABI(ft)
}

func (f *zT1Body) callOp(r *wasm.Reader) error {
	idx, err := r.U32()
	if err != nil {
		return err
	}
	ft, ok := f.functionSignature(idx)
	if !ok {
		return fmt.Errorf("call: unknown function %d", idx)
	}
	imported := f.importedFunctionCount()
	if int(idx) < imported && f.customInstructions != nil {
		if custom, ok := f.customInstructions[idx]; ok && (pluginARM64Lowering(custom) != nil || instructionRecipeEligible(custom)) {
			// Native lowering replaces the source call without a return address.
			// Consume its mask so later calls retain their source-site liveness.
			f.consumeGCFrameCallsite()
			return f.emitCustomInstruction(custom, ft)
		}
	}
	if int(idx) < imported {
		if f.importBindings != nil && int(idx) < len(f.importBindings) && (f.importBindings[idx].Dynamic || f.importBindings[idx].CrossInstance) {
			return f.emitDynamicHostOrCrossInstance(f.importBindings[idx], ft)
		}
		// A module with any returning host import uses the synchronous control
		// frame for ALL its host calls, so the async log and the control frame
		// never both occupy offCustomCtx. Otherwise void imports keep the cheaper
		// async log-and-replay path.
		if f.syncHostCalls || len(ft.Results) != 0 {
			return f.callHostSync(int(idx), ft) // synchronous re-entry
		}
		return f.callHost(int(idx), ft) // void: async log-and-replay
	}
	// `call f; local.set x` fusion: an int-only register-ABI call whose single
	// int result feeds a pinned local moves X0 straight into the local's
	// register — no intermediate result register, no separate set lowering.
	hint := -1
	if f.opt(optRegABI) && ((sigFitsRegABI(ft) && sigIsIntOnly(ft)) || (f.gcDisableLegacyHandleCast && !f.v6NoRefRegABI && sigFitsV6RefRegABI(ft) && sigIsV6GPOnly(ft))) && len(ft.Results) == 1 {
		r2 := *r // peek past the call without committing
		if b, err := r2.Byte(); err == nil && b == 0x21 {
			if x, err := r2.U32(); err == nil {
				if pr, isFloat, ok := f.pinReg(int(x)); ok && !isFloat && pr != regNone {
					// All operand-stack refs to x are flushed to slots by the call
					// sequence itself, so skipping setLocal's realizeLocalRefs is safe.
					f.stats.peep("call-localset-fuse")
					hint = int(x)
					if err := r.JumpTo(r2.Offset()); err != nil {
						return err
					}
				}
			}
		}
	}
	return f.callInternal(int(idx)-imported, ft, hint)
}

func (f *zT1Body) gcFramePrefixRoots(roots []nodeID, n int) []bool {
	if !f.tracksGCFrameRoots() || n <= 0 {
		return nil
	}
	flags := f.scratchState().tmpGCRoots2[:0]
	for _, id := range roots[:n] {
		root := f.s.node(id)
		flags = append(flags, root.elemKind() == ekValue && root.st.hasGCRoot())
	}
	f.scratchState().tmpGCRoots2 = flags
	return flags
}

// callInternal lowers a direct call to another local function. Integer-only
// callees use the fast register ABI (args/result in registers); others go
// through the wrapper (sp-buffer) ABI.
func (f *zT1Body) callInternal(localIdx int, ft *wasm.CompType, resHint int) error {
	calleeNoGC := f.gcDisableLegacyHandleCast && localIdx >= 0 && localIdx < len(f.v6FuncNoGC) && f.v6FuncNoGC[localIdx]
	var rootOffsets []uint32
	var recordRoots bool
	if buildfeatures.GC != 0 {
		if calleeNoGC {
			if f.gcFrameRoots != nil && f.gcFrameRoots.Candidate {
				f.gcCallsiteIndex++
			}
		} else {
			rootOffsets, recordRoots = f.prepareGCFrameCallsite(len(ft.Params))
			defer func() { f.gcCallDeadRefMask = 0 }()
		}
	}
	relocBase := len(f.relocs)
	finishRoots := func() {
		if !recordRoots {
			return
		}
		if len(f.relocs) != relocBase+1 {
			f.gcFrameRoots.Exact = false
			return
		}
		f.gcFrameRoots.RecordCallsite(uint32(f.relocs[relocBase].at+4), 0, rootOffsets)
	}
	f.flushV6HoistedAllocPtr()
	if f.opt(optRegABI) && (stagedTailRegisterABI(ft, f.stagedTailDescriptors) || (f.gcDisableLegacyHandleCast && !f.v6NoRefRegABI && sigFitsV6RefRegABI(ft))) {
		if sigIsIntOnly(ft) || (f.gcDisableLegacyHandleCast && sigIsV6GPOnly(ft)) {
			f.stats.call(callKindRegisterABI)
			preservesPins := f.directCalleePreservesPins(localIdx)
			if recordRoots {
				// Exact caller maps name frame slots. Force the ordinary spill-managed
				// call path even for a leaf that could otherwise preserve caller pins.
				preservesPins = false
			}
			f.emitRegisterCall(localIdx, ft, resHint, preservesPins)
		} else {
			f.stats.call(callKindMixed)
			f.emitMixedRegisterCall(localIdx, ft)
		}
		finishRoots()
		f.reloadV6HoistedAllocPtr()
		return nil
	}
	f.stats.call(callKindWrapper)
	f.emitWrapperCall(ft, func() {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		site := f.a.Bl()
		f.relocs = append(f.relocs, f.newCallReloc(site, localIdx, false))
	})
	finishRoots()
	f.reloadV6HoistedAllocPtr()
	return nil
}

func (f *zT1Body) prepareGCFrameCallsite(paramCount int) ([]uint32, bool) {
	if buildfeatures.GC == 0 {
		return nil, false
	}
	plan := f.gcFrameRoots
	if plan == nil || !plan.Candidate {
		return nil, false
	}
	siteIndex := f.gcCallsiteIndex
	f.gcCallsiteIndex++
	if siteIndex >= plan.CallMaskCount() {
		plan.Exact = false
		return nil, false
	}
	roots := f.rootsBottomToTop()
	if paramCount < 0 || paramCount > len(roots) {
		plan.Exact = false
		return nil, false
	}
	f.materializeGCFrameLocalsAt(siteIndex, true)
	offsets := f.scratchState().tmpGCOffsets[:0]
	defer func() {
		if uint64(cap(offsets))*4 <= shared.MaxRetainedGCCallsiteOffsetBytes {
			f.scratchState().tmpGCOffsets = offsets[:0]
		} else {
			f.scratchState().tmpGCOffsets = nil
		}
	}()
	f.gcCallDeadRefMask = 0
	if plan.Conservative {
		for _, loc := range plan.Locals {
			offsets = append(offsets, loc.Offset)
		}
	} else {
		var allRefMask, liveRefMask uint64
		for _, loc := range plan.Locals {
			if loc.Index < 64 {
				allRefMask |= 1 << loc.Index
			}
		}
		if !plan.VisitLiveLocals(siteIndex, true, func(root int) {
			loc := plan.Locals[root]
			offsets = append(offsets, loc.Offset)
			if loc.Index < 64 {
				liveRefMask |= 1 << loc.Index
			}
		}) {
			plan.Exact = false
			return nil, false
		}
		f.gcCallDeadRefMask = allRefMask &^ liveRefMask
	}
	hidden := len(roots) - paramCount
	slot := 0
	for i, id := range roots {
		root := f.s.node(id)
		if i < hidden && root.elemKind() == ekValue && root.st.hasGCRoot() {
			off := f.spillOff(slot)
			if off < 0 {
				plan.Exact = false
				return nil, false
			}
			offsets = append(offsets, uint32(off))
		}
		slot += rootMachineType(root).stackSlots()
	}
	for _, off := range plan.FixedOffsets() {
		offsets = append(offsets, off+uint32(f.calleeSaveBytes))
	}
	sortU32Arm64(offsets)
	return offsets, true
}

// emitRegisterCall lowers an internal call to a register-ABI function: the top p
// operands become the argument registers (via a parallel move), the callee is
// entered at its internal entry, and the single result is taken from X0.
// resHint >= 0 fuses a following `local.set resHint`: X0 moves straight into
// the pinned local's register instead of an allocated result register.
func (f *zT1Body) emitRegisterCall(localIdx int, ft *wasm.CompType, resHint int, preservesPins bool) {
	f.emitRegisterCallVia(ft, resHint, preservesPins, localIdx, regNone)
}

// emitRegisterCallVia emits either a direct internal BL (localIdx >= 0) or an
// indirect BLR. Explicit operands avoid allocating a closure at every wasm call.
func (f *zT1Body) emitRegisterCallVia(ft *wasm.CompType, resHint int, preservesPins bool, localIdx int, indirect Reg) uint32 {
	f.v6StructBaseLocal = 0
	f.v6LastRefTestX15 = false
	if indirect != regNone {
		// Argument staging owns X0-X7, including a target selected under pressure.
		f.a.MovReg64(X17, indirect)
		indirect = X17
	}
	p, rN := len(ft.Params), len(ft.Results)
	allRoots := f.rootsBottomToTop()
	d := len(allRoots)
	allTypes := f.logicalTypes(allRoots)
	belowTypes := append(f.scratchState().tmpTypes2[:0], allTypes[:d-p]...)
	f.scratchState().tmpTypes2 = belowTypes
	belowSlots := slotsOfTypes(belowTypes)
	belowGCRoots := f.gcFramePrefixRoots(allRoots, d-p)
	if !preservesPins {
		f.storePinnedGlobals(false) // spill value-pinned globals to their cells before the call (scratch is free here)
	}

	// Materialization preserves these roots without reusing their slice.
	argRoots := allRoots[d-p:]

	// Capture register args and overlapping slots before the lower stack flush.
	moves := f.scratchState().tmpMoves[:0]
	deferred := f.scratchState().tmpDeferred[:0]
	for i := 0; i < p; i++ {
		root := f.s.node(argRoots[i])
		if f.opt(optBorrowedRegisterArgs) && (ft.Params[i] == wasm.I32 || ft.Params[i] == wasm.I64) {
			if _, _, _, ok := f.pinnedImmediateCallArgument(root); ok {
				deferred = append(deferred, deferredArg{target: intArgRegs[i], root: argRoots[i]})
				f.stats.peep("register-call-immediate-arg")
				continue
			}
		}
		capture := root.isDeferred()
		if root.elemKind() == ekValue {
			switch root.st.kind {
			case stReg, stLocalReg, stGlobReg, stMemRef, stFPSpill:
				capture = true
			case stSlot:
				capture = root.st.slotIndex() < belowSlots
			}
		}
		if capture {
			var reg Reg
			if f.opt(optBorrowedRegisterArgs) && root.elemKind() == ekValue && root.st.kind == stLocalReg &&
				(ft.Params[i] == wasm.I32 || ft.Params[i] == wasm.I64 || (f.gcDisableLegacyHandleCast && ft.Params[i].Kind() == wasm.ValRef)) {
				// The local pin is stable through the lower-stack flush and
				// spillLocalsForCall only stores it. Parallel moves resolve
				// staging aliases before the callee can clobber this register.
				reg = root.st.reg
				f.stats.peep("register-call-borrowed-arg")
			} else {
				reg = f.materialize(root) // includes deferred loads
			}
			f.pinned = f.pinned.add(reg)
			moves = append(moves, regMove{dst: intArgRegs[i], src: reg})
		} else {
			deferred = append(deferred, deferredArg{target: intArgRegs[i], root: argRoots[i]})
		}
	}
	calleeNoGC := f.gcDisableLegacyHandleCast && localIdx >= 0 && localIdx < len(f.v6FuncNoGC) && f.v6FuncNoGC[localIdx]
	savedNoGC := f.v6NoGC
	if calleeNoGC {
		f.v6NoGC = true
	}
	var argResGP regMask
	for i := 0; i < p && i < len(intArgRegs); i++ {
		argResGP = argResGP.add(intArgRegs[i])
	}
	for i := 0; i < len(ft.Results) && i < len(intArgRegs); i++ {
		argResGP = argResGP.add(intArgRegs[i])
	}
	var skipBelowMask uint64
	var preservedBelow [8]storage
	if p > 0 {
		if f.ehTryDepth == 0 {
			nBelow := d - p
			if nBelow > len(preservedBelow) {
				nBelow = len(preservedBelow)
			}
			for i := 0; i < nBelow; i++ {
				br := f.s.node(allRoots[i])
				if br.elemKind() != ekValue {
					continue
				}
				if br.st.kind == stConst && br.st.typ != mtV128 && !br.st.hasGCRoot() {
					skipBelowMask |= uint64(1) << uint(i)
					preservedBelow[i] = br.st
					continue
				}
				if br.st.kind == stLocalReg && br.st.typ != mtV128 {
					locIdx := int(br.st.aux)
					if locIdx != resHint && locIdx < len(f.locals) && !(f.tracksGCFrameRoots() && f.gcFrameRoots.TracksLocal(uint32(locIdx))) {
						preserved := f.calleeSavedABI && f.isCalleeSavedLocalIndex(locIdx)
						if !preserved && localIdx >= 0 && localIdx < len(f.calleeClobbers) && f.calleeClobbers[localIdx].Valid {
							d := f.locals[locIdx]
							if d.reg != regNone {
								if d.isFloat {
									preserved = !regMask(f.calleeClobbers[localIdx].FP).has(d.reg)
								} else {
									preserved = !(regMask(f.calleeClobbers[localIdx].GP).union(argResGP)).has(d.reg)
								}
							}
						}
						if preserved {
							skipBelowMask |= uint64(1) << uint(i)
							preservedBelow[i] = br.st
						}
					}
				}
			}
		}
		f.stats.addCallFlush()
		f.flushBelowSkipping(f.s.node(argRoots[0]), skipBelowMask) // operands below the args → canonical slots
	} else {
		f.stats.addCallFlush()
		f.flush()
	}
	// Store dirty pinned locals BEFORE the argument staging: a pinned local may
	// live in an argument register (X5-X7 for 6+-arg calls) or be clobbered by the
	// staging below. Argument sources remain protected until the parallel moves
	// resolve all aliases. Lazy reload on the next read — WARP's STACK_REG model.
	reloadGP, reloadFP := ^regMask(0), ^regMask(0)
	if f.calleeSavedABI {
		reloadGP &^= f.calleeSavedGPMask
		reloadFP &^= f.calleeSavedFPMask
	}
	if !preservesPins {
		f.discardDeadTerminalCallLocals()
		if localIdx >= 0 && localIdx < len(f.calleeClobbers) && f.calleeClobbers[localIdx].Valid {
			// Wave-0 exact callee clobber summary: spill/invalidate only the
			// physical GP and FP registers actually written by this leaf callee
			// or by argument staging / return values.
			f.publishCalleeSavedLocalsForEH()
			gpClobbers := regMask(f.calleeClobbers[localIdx].GP).union(argResGP)
			fpClobbers := regMask(f.calleeClobbers[localIdx].FP)
			if f.calleeSavedABI {
				gpClobbers &^= f.calleeSavedGPMask
				fpClobbers &^= f.calleeSavedFPMask
			}
			reloadGP, reloadFP = gpClobbers, fpClobbers
			f.spillLocalsForClobbers(gpClobbers, fpClobbers)
			f.stats.peep("call-wave-clobber-mask")
		} else if localIdx >= 0 && f.directCalleePreservesFP(localIdx) {
			// Callee uses no V8..V31 registers (at most V0..V7 in integer NEON loops).
			// Spill/invalidate only caller-saved GP pins and V0..V7; preserve V8..V31 FP pins.
			f.publishCalleeSavedLocalsForEH()
			gpClobbers := ^regMask(0)
			if f.calleeSavedABI {
				gpClobbers &^= f.calleeSavedGPMask
			}
			reloadGP, reloadFP = gpClobbers, regMask(0xff)
			f.spillLocalsForClobbers(reloadGP, reloadFP)
			f.stats.peep("call-preserve-fp-pins")
		} else {
			f.spillLocalsForCall()
		}
	}
	f.v6NoGC = savedNoGC

	// Unpin the owned source registers, then resolve the parallel move into targets.
	for _, m := range moves {
		f.pinned = f.pinned.remove(m.src)
	}
	// AArch64 has no XCHG: a register swap goes through the backend scratch X16.
	var checkMoves func()
	if regallocCheckEnabled {
		checkMoves = f.checkBeginRegMoves(moves, false)
		defer checkMoves()
	}
	swapChains := f.emitGPParallelMoves(moves)
	if regallocCheckEnabled {
		checkMoves()
	}
	f.stats.peepN("machine-swap-chain", swapChains)
	f.scratchState().tmpMoves = moves[:0]
	for _, da := range deferred {
		root := f.s.node(da.root)
		if root.isDeferred() {
			source, immediate, wide, ok := f.pinnedImmediateCallArgument(root)
			if !ok || !f.addFoldImm3(da.target, source, immediate, wide) {
				panic("arm64: deferred immediate argument proof mismatch")
			}
			// This path emits without materialize/occupy. Retire the tree
			// explicitly before the canonical-stack reset abandons its nodes.
			f.consumeBlockBelow(root)
			f.erase(root)
			continue
		}
		switch root.st.kind {
		case stConst:
			f.loadConst(da.target, root.st)
		case stSlot:
			f.ld64(da.target, SP, f.spillOff(root.st.slotIndex()))
		case stLocalRef:
			f.ld64(da.target, SP, f.localOff(root.st.index()))
		}
	}
	f.scratchState().tmpDeferred = deferred[:0]

	// Consume the args while preserving v128 slot widths and collector identity.
	f.setDepthTypesWithGCRoots(belowTypes, belowGCRoots)
	if skipBelowMask != 0 {
		i := 0
		for e := f.s.next(f.s.head); e != f.s.head && i < len(preservedBelow); e = f.s.next(e) {
			if skipBelowMask&(uint64(1)<<uint(i)) != 0 {
				e.st = preservedBelow[i]
			}
			i++
		}
	}

	// No environment passing: linMemReg (linMem) is a whole-module invariant and the
	// trap cell pointer lives in basedata — the callee inherits both (WARP model).
	var returnOffset uint32
	if localIdx >= 0 {
		if regallocCheckEnabled {
			if preservesPins {
				f.checkCallClobberPreservingPins()
			} else {
				f.checkCallClobber()
			}
		}
		site := f.a.Bl()
		f.relocs = append(f.relocs, f.newCallReloc(site, localIdx, true))
		returnOffset = uint32(site + 4)
	} else {
		if regallocCheckEnabled {
			if preservesPins {
				f.checkCallClobberPreservingPins()
			} else {
				f.checkCallClobber()
			}
		}
		f.a.Blr(indirect)
		returnOffset = uint32(f.a.Len())
	}
	f.clearFrameForward()
	f.clearMemLoadCache()

	// A pin-preserving callee leaves the caller state untouched, so its result can
	// remain allocator-owned in X0. For direct internal calls in STACK_REG mode
	// with no non-module pinned globals, no post-call reload runs either, so X0/X1
	// can stay in place. (Indirect calls join a slow path that allocates via gpAlloc.)
	noPostCallReload := preservesPins
	if !noPostCallReload && localIdx >= 0 && f.usesCalls {
		noPostCallReload = true
		for _, global := range f.globalPinIndices[:f.nGlobalPins] {
			g := int(global)
			if globalRegValue(f.globalReg[g]) != regNone && !f.isModuleGlobal(g) {
				noPostCallReload = false
				break
			}
		}
	}
	resReg := regNone
	if rN == 1 && resHint < 0 {
		keepX0 := noPostCallReload || (indirect == regNone && f.usesCalls && len(f.globalReg) == 0)
		if keepX0 && !f.pinned.has(X0) && !f.pinnedLocalMask.has(X0) && !f.reserved.has(X0) && f.regUser[X0] == nilNodeID {
			resReg = X0
			f.stats.peep("call-result-x0")
		} else {
			resReg = f.allocReg(maskOf(X0))
			f.a.MovReg64(resReg, X0)
		}
		f.pinned = f.pinned.add(resReg)
	}
	var pairRes [2]Reg
	if rN == 2 && isIntValType(ft.Results[0]) {
		if noPostCallReload && !f.pinned.has(X0) && !f.pinned.has(X1) &&
			!f.pinnedLocalMask.has(X0) && !f.pinnedLocalMask.has(X1) &&
			!f.reserved.has(X0) && !f.reserved.has(X1) &&
			f.regUser[X0] == nilNodeID && f.regUser[X1] == nilNodeID {
			pairRes = [2]Reg{X0, X1}
		} else {
			pairRes[0] = f.allocReg(maskOf(X0, X1))
			f.pinned = f.pinned.add(pairRes[0])
			f.a.MovReg64(pairRes[0], X0)
			pairRes[1] = f.allocReg(maskOf(X0, X1))
			f.a.MovReg64(pairRes[1], X1)
		}
		f.pinned = f.pinned.add(pairRes[0]).add(pairRes[1])
	}
	var quadRes [8]Reg
	resultsInSlots := false
	if registerQuadResultsSupported && rN > 2 {
		// Results remain protected until local/global reloads finish. Whole-
		// function pins can leave fewer destinations than the result count.
		avoid := maskOf(X0, X1, X2, X3, X4, X5, X6, X7)
		blocked := avoid.union(f.pinned).union(f.pinnedLocalMask).union(f.reserved)
		available := 0
		for _, reg := range gpAlloc {
			if !blocked.has(reg) {
				available++
			}
		}
		resultsInSlots = available < rN
		base := 0
		if resultsInSlots {
			base = f.allocSpillSlots(rN)
		}
		for i, src := range []Reg{X0, X1, X2, X3, X4, X5, X6, X7}[:rN] {
			if resultsInSlots {
				f.st64(SP, f.spillOff(base+i), src)
				value := f.pushValue(storage{kind: stSlot, typ: mtOf(ft.Results[i]), aux: uint32(base + i)})
				value.st.setGCRoot(f.tracksGCFrameRoots() && arm64GCFrameRefType(f.m, ft.Results[i]))
			} else {
				quadRes[i] = f.allocReg(avoid)
				f.a.MovReg64(quadRes[i], src)
				f.pinned = f.pinned.add(quadRes[i])
			}
		}
	}
	if !preservesPins {
		f.reloadLocalsForClobbers(reloadGP, reloadFP) // non-STACK_REG model only
		f.derivePinnedGlobals()                       // reload value-pinned globals: the callee may have changed the shared cell
	}
	// No post-call trap check: a callee trap jumps straight back to enterNative
	// via emitTrap's handler-jump, so control never returns here with *trap set.

	if rN == 1 && resHint >= 0 {
		// Fused `local.set`: the result lands directly in the pinned local's
		// register — after any eager post-call reload, which would otherwise
		// overwrite it with the stale slot value.
		pr, _, _ := f.pinReg(resHint)
		if f.canonicalI32Local(resHint) && ft.Results[0] == wasm.I32 {
			f.a.MovReg32(pr, X0)
			f.stats.peep("local-i32-canonicalize")
		} else {
			f.a.MovReg64(pr, X0)
		}
		f.markLocalDirty(resHint)
	}

	if rN == 1 && resHint < 0 {
		f.pinned = f.pinned.remove(resReg)
		e := f.pushReg(resReg, mtOf(ft.Results[0]))
		if f.tracksGCFrameRoots() && arm64GCFrameRefType(f.m, ft.Results[0]) {
			e.st.setGCRoot(true)
		}
	}
	if preparedDirectFloatSupported && rN == 2 && isFloatValType(ft.Results[0]) {
		for i := range 2 {
			f.pushFReg(Reg(i), mtOf(ft.Results[i]))
		}
	} else if rN == 2 {
		for i, reg := range pairRes {
			f.pinned = f.pinned.remove(reg)
			f.pushReg(reg, mtOf(ft.Results[i]))
		}
	}
	if registerQuadResultsSupported && rN > 2 && !resultsInSlots {
		for i, reg := range quadRes[:rN] {
			f.pinned = f.pinned.remove(reg)
			f.pushReg(reg, mtOf(ft.Results[i]))
		}
	}
	return returnOffset
}

// directCalleePreservesPins returns the module-precomputed leaf classification
// for one direct target. This is compile-time only; execution stays a plain BL.
func (f *zT1Body) directCalleePreservesPins(localIdx int) bool {
	if f.ehTryDepth != 0 || f.pinnedLocalMask&regMask(0xff) != 0 {
		return false
	}
	if localIdx < 0 || localIdx >= len(f.calleeHints) {
		return false
	}
	if !f.calleeHints[localIdx].flags.has(hintPreservesCallerPins) {
		return false
	}
	if f.fpinnedLocalMask == 0 {
		return true
	}
	return f.fpinnedLocalMask&regMask(0xff) == 0 && f.calleeHints[localIdx].preservesFP()
}

// directCalleePreservesFP reports whether calling localIdx preserves V8..V31
// (no FP/SIMD ops in the callee or its transitive direct callees).
func (f *zT1Body) directCalleePreservesFP(localIdx int) bool {
	if f.ehTryDepth != 0 || f.fpinnedLocalMask == 0 {
		return false
	}
	if localIdx < 0 || localIdx >= len(f.calleeHints) {
		return false
	}
	return f.calleeHints[localIdx].preservesFP()
}

// immutableTableMonoTarget returns the unique local function index in the
// private immutable table whose declared structural type matches canon, or -1
// if 0 or >=2 table entries match.
func (f *zT1Body) immutableTableMonoTarget(typeIdx uint32, canon uint64) int {
	if !f.immutablePreparedTable || f.m.ImportedFuncCount() != 0 {
		return -1
	}
	target, ok := f.m.TypeSubType(typeIdx)
	if !ok || !target.Final {
		return -1
	}
	if f.immutableTableTyped && f.immutableTableType == canon && f.monomorphicTarget >= 0 {
		return f.monomorphicTarget
	}
	if idx := f.immutablePreparedIndex; idx != nil {
		if !idx.valid {
			return -1
		}
		if found, ok := idx.monoTarget[canon]; ok {
			return found
		}
		return -1
	}
	found := -1
	for local := range f.m.Code {
		if !directPreparedMarked(f.immutablePreparedTargets, local) {
			continue
		}
		declared, valid := f.m.FuncTypeIndex(uint32(local))
		if !valid {
			return -1
		}
		candidate, valid := f.m.StructuralTypeKeyChecked(declared.Index)
		if !valid || candidate != canon {
			continue
		}
		if found >= 0 && found != local {
			return -1
		}
		found = local
	}
	return found
}

// immutableTableTypeKeyBits returns the shortest little-endian key prefix that
// distinguishes this final call type from every other initialized type in the
// private immutable table. The runtime compares the same structural keys; a
// full-key match remains accepted, while any shorter-prefix collision makes the
// proof fall back to a wider load or the ordinary 64-bit check.
func (f *zT1Fn) immutableTableTypeKeyBits(typeIdx uint32, key uint64) int {
	if !f.opt(optImmutableTableType) || !f.immutablePreparedTable || f.m.ImportedFuncCount() != 0 {
		return 64
	}
	target, ok := f.m.TypeSubType(typeIdx)
	if !ok || !target.Final {
		return 64
	}
	if idx := f.immutablePreparedIndex; idx != nil {
		if !idx.valid {
			return 64
		}
		var self uint32
		if _, exists := idx.monoTarget[key]; exists {
			self = 1
		}
		if idx.c8[key&0xff] <= self {
			return 8
		}
		if idx.c16[uint16(key)] <= self {
			return 16
		}
		if idx.c32[uint32(key)] <= self {
			return 32
		}
		return 64
	}
	bits := 8
	for local := range f.calleeHints {
		if !directPreparedMarked(f.immutablePreparedTargets, local) {
			continue
		}
		declared, valid := f.m.FuncTypeIndex(uint32(f.m.ImportedFuncCount() + local))
		if !valid {
			return 64
		}
		candidate, valid := f.m.StructuralTypeKeyChecked(declared.Index)
		if !valid {
			return 64
		}
		if candidate == key {
			continue
		}
		if candidate&0xff == key&0xff {
			bits = max(bits, 16)
		}
		if candidate&0xffff == key&0xffff {
			bits = max(bits, 32)
		}
		if candidate&0xffffffff == key&0xffffffff {
			return 64
		}
	}
	return bits
}

func (f *zT1Body) emitImmutableTableTypeCheck(entry Reg, offset int32, key uint64, typeIdx uint32, avoid regMask) bool {
	bits := f.immutableTableTypeKeyBits(typeIdx, key)
	if bits == 64 {
		return false
	}
	got := f.allocReg(avoid)
	switch bits {
	case 8:
		f.a.Ldrb(got, entry, uint32(offset))
	case 16:
		f.a.Ldrh(got, entry, uint32(offset))
	case 32:
		f.ld32(got, entry, offset)
	}
	mask := uint64(1)<<bits - 1
	want := uint32(key & mask)
	if bits == 8 {
		f.cmpImm(got, want, false)
	} else {
		constant := f.allocReg(avoid.add(got))
		f.a.MovImm32(constant, int32(want))
		f.cmpRR(got, constant, false)
		f.release(constant)
	}
	f.release(got)
	f.trapIf(condNE, trapIndirectSig)
	f.stats.peep(fmt.Sprintf("immutable-table-type-key-%d", bits))
	return true
}

// callIndirect lowers call_indirect: bounds-check the table index, verify the
// entry's canonical type key, reject a null entry, then call the entry's code
// pointer via the wrapper ABI. Table layout matches the runtime (32-byte entries;
// +8 code ptr, +16 type key) with the descriptor pointer at [linMem-offTablePtr].
func (f *zT1Body) callIndirect(r *wasm.Reader) error {
	f.stats.call(callKindIndirect)
	typeIdx, err := r.U32()
	if err != nil {
		return err
	}
	tableIdx, err := r.U32()
	if err != nil {
		return err
	}
	ft, ok := f.m.TypeFunc(typeIdx)
	if !ok {
		return fmt.Errorf("call_indirect: bad type %d", typeIdx)
	}
	canon, ok := f.m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return fmt.Errorf("call_indirect: type %d exceeds bounded native identity", typeIdx)
	}

	f.materializePendingTraps()
	idxReg := f.materialize(f.popValue())
	var rootOffsets []uint32
	var recordRoots bool
	if buildfeatures.GC != 0 {
		rootOffsets, recordRoots = f.prepareGCFrameCallsite(len(ft.Params))
		defer func() { f.gcCallDeadRefMask = 0 }()
	}
	relocBase := len(f.relocs)
	f.canonicalizeTableOperand(idxReg, tableIdx)
	f.pinned = f.pinned.add(idxReg)
	tbl := f.allocReg(0)
	f.loadTableDescriptor(tbl, tableIdx)
	f.pinned = f.pinned.add(tbl)

	ln := f.allocReg(0)
	f.ld32(ln, tbl, 0) // table length
	f.cmpRR(idxReg, ln, f.tableAddr64(tableIdx))
	f.release(ln)
	f.trapIf(condAE, trapIndirectOOB) // idx >= length → cold stub

	// 64-bit pointer arithmetic: entry address = tbl + idx*32 (TableEntryBytes).
	f.a.AddShifted(idxReg, tbl, idxReg, 5, false) // idx = tbl + (idx << 5)
	f.pinned = f.pinned.remove(tbl)
	f.release(tbl)

	// Entry fields (folding the 8-byte descriptor header): +8 code, +16 type key,
	// +24 home linMem. Check null (uninitialized element) BEFORE the signature so a
	// zero-initialized entry traps as an empty slot, not a type mismatch.
	code := f.allocReg(0)
	f.ld64(code, idxReg, 8)                         // entry code ptr (offset-0 entry)
	f.trapIfZero(code, true, true, trapIndirectOOB) // null entry

	typedTableMatches := false
	if tt, ok := f.m.TableType(tableIdx); ok && tt.Ref.Heap().Kind() == wasm.HeapTypeIndex {
		tblTypeIdx := tt.Ref.Heap().Type().Index
		if tblTypeIdx == typeIdx {
			typedTableMatches = true
		}
	}
	if typedTableMatches {
		f.stats.peep("typed-table-type-check-elide")
	} else if f.gcTypeSubtypingRefTest {
		f.pinned = f.pinned.add(code)
		identity := f.allocReg(maskOf(idxReg, code))
		f.ld64(identity, idxReg, 8+runtime.TableEntryRefSlotOffset)
		f.emitLocalFunctionSubtypeIdentityCheck(identity, typeIdx, false, false, trapIndirectSig)
		f.release(identity)
		f.pinned = f.pinned.remove(code)
	} else if tableIdx == 0 && f.immutableTableTyped && f.immutableTableType == canon {
		f.stats.peep("immutable-table-type-check-elide")
	} else {
		if tableIdx != 0 || !f.emitImmutableTableTypeCheck(idxReg, 8+runtime.TableEntrySigKeyOffset, canon, typeIdx, maskOf(idxReg, code)) {
			f.checkCallType(idxReg, 8+runtime.TableEntrySigKeyOffset, canon, typeIdx, maskOf(idxReg, code))
		}
	}

	// With one private local immutable table and no function imports, every non-null
	// entry is necessarily a same-module internal entry. Avoid loading its home pointer,
	// testing the internal-entry tag, emitting the wrapper/cross-instance path, and
	// reconciling two compiler states. The ordinary OOB/null/type checks above are
	// still required and deliberately remain on this hot path.
	if tableIdx == 0 && f.opt(optRegABI) && f.immutablePreparedTable && f.monomorphicTarget >= 0 && sigFitsRegABI(ft) {
		f.pinned = f.pinned.remove(idxReg)
		f.release(idxReg)
		f.pinned = f.pinned.remove(code)
		f.release(code)
		f.stats.peep("monomorphic-call-indirect")
		if sigIsIntOnly(ft) {
			preservesPins := f.directCalleePreservesPins(f.monomorphicTarget)
			if recordRoots {
				preservesPins = false
			}
			f.emitRegisterCall(f.monomorphicTarget, ft, -1, preservesPins)
		} else {
			f.emitMixedRegisterCallVia(f.monomorphicTarget, regNone, ft)
		}
		if recordRoots {
			if len(f.relocs) != relocBase+1 {
				f.gcFrameRoots.Exact = false
			} else {
				f.gcFrameRoots.RecordCallsite(uint32(f.relocs[relocBase].at+4), 0, rootOffsets)
			}
		}
		return nil
	}
	// A private immutable table with no function imports and no escaping local
	// funcrefs can only contain this module's internal entries. The signature
	// check above still protects mixed-type tables; after it succeeds, call the
	// selected internal entry directly through the register ABI without
	// redundant home-tag validation.
	if tableIdx == 0 && f.opt(optRegABI) && f.immutableInternalEntries && f.m.ImportedFuncCount() == 0 && len(ft.Results) <= 2 && sigFitsRegABI(ft) {
		f.pinned = f.pinned.remove(idxReg)
		f.release(idxReg)
		f.pinned = f.pinned.add(code)
		f.stats.peep("internal-call-indirect-context-elide")
		f.stats.peep("immutable-local-indirect-descriptor-elide")
		f.stats.peep("immutable-local-call-indirect")
		var returnOffset uint32
		if sigIsIntOnly(ft) {
			preservesPins := f.ehTryDepth == 0 && f.fpinnedLocalMask == 0 && immutablePreparedTableTypePreservesPins(f.m, f.immutablePreparedTargets, f.immutablePreparedIndex, f.calleeHints, typeIdx)
			if preservesPins {
				f.stats.peep("immutable-local-call-preserve-pins")
			}
			returnOffset = f.emitRegisterCallVia(ft, -1, preservesPins, -1, code)
		} else {
			returnOffset = f.emitMixedRegisterCallVia(-1, code, ft)
		}
		if recordRoots {
			f.gcFrameRoots.RecordCallsite(returnOffset, 0, rootOffsets)
		}
		f.pinned = f.pinned.remove(code)
		f.release(code)
		return nil
	}
	home := f.allocReg(maskOf(idxReg, code))
	f.ld64(home, idxReg, 24) // entry home linMem base
	// The uniform private-table proof only accepts active function-index elements
	// and no table initializer. Without function imports, its non-null entries
	// therefore have valid local descriptors. Keep the entry cursor until the
	// wrapper arm needs that descriptor, while retaining the runtime ABI tag fork.
	localDescriptors := tableIdx == 0 && f.immutableLocalTable && f.immutableTableTyped && f.immutableTableType == canon && f.m.ImportedFuncCount() == 0
	v6RegCall := f.gcDisableLegacyHandleCast && !f.v6NoRefRegABI && sigFitsV6RefRegABI(ft)
	if f.opt(optRegABI) && (sigFitsRegABI(ft) || sigFitsReferenceResultRegABI(ft) || v6RegCall) {
		// Flush once, then emit both guarded paths from the same canonical stack
		// state. Keep targetContext loading and tag stripping exclusively in the
		// cold wrapper arm so same-instance regABI calls take the leanest path.
		roots := f.rootsBottomToTop()
		sc := f.scratchState()
		types := sc.tmpCallTypes[:0]
		gcRoots := f.gcRootFlags(roots)
		for _, id := range roots {
			root := f.s.node(id)
			types = append(types, root.st.typ)
		}
		sc.tmpCallTypes = types
		f.pinned = f.pinned.add(code).add(home).add(idxReg)
		f.flush()
		savedLocals := append(sc.tmpSavedLocals[:0], f.locals...)
		sc.tmpSavedLocals = savedLocals
		// FuncRefInternalHomeTag is bit 63 (sign bit): home < 0 iff internal regABI.
		f.a.CmpImm64(home, 0)
		wrapper := f.a.Bcond(condGE)
		f.stats.peep("internal-call-indirect-context-elide")
		if localDescriptors {
			f.stats.peep("immutable-local-indirect-descriptor-elide")
		}
		f.pinned = f.pinned.remove(home).remove(idxReg)
		var returnOffset uint32
		if sigIsIntOnly(ft) || (v6RegCall && sigIsV6GPOnly(ft)) {
			returnOffset = f.emitRegisterCallVia(ft, -1, false, -1, code)
		} else {
			returnOffset = f.emitMixedRegisterCallVia(-1, code, ft)
		}
		if recordRoots {
			f.gcFrameRoots.RecordCallsite(returnOffset, 0, rootOffsets)
		}
		f.pinned = f.pinned.remove(code)
		fastLocals := append(sc.tmpFastLocals[:0], f.locals...)
		sc.tmpFastLocals = fastLocals
		done := f.a.Branch()
		f.patchBranch19(wrapper, f.a.Len())
		f.locals = append(f.locals[:0], savedLocals...)
		f.setDepthTypesWithGCRoots(types, gcRoots)
		f.pinned = f.pinned.add(code).add(home).add(idxReg)
		targetContext := idxReg
		f.ld64(targetContext, targetContext, 32)
		f.trapIfZero(targetContext, true, true, trapIndirectOOB)
		f.ld64(targetContext, targetContext, runtime.FuncRefContextOffset)
		f.trapIfZero(targetContext, true, true, trapIndirectOOB)
		f.st64(linMemReg, -int32(offSpillRegion), code)
		f.pinned = f.pinned.remove(code)
		f.release(code)
		kind := f.descriptorEntryKind(home, maskOf(home, targetContext))
		f.stripDescriptorHomeTags(home)
		f.validateWrapperDescriptor(kind, home)
		f.release(kind)
		f.emitIndirectCallHomeAware(ft, home, targetContext, rootOffsets, recordRoots)
		f.reconcileWrapperCallLocals(fastLocals)
		f.patchBranch26(done, f.a.Len())
		return nil
	}
	targetContext := idxReg
	if !localDescriptors {
		targetContext = f.allocReg(maskOf(idxReg, code, home))
		f.ld64(targetContext, idxReg, 32) // canonical descriptor pointer
		f.trapIfZero(targetContext, true, true, trapIndirectOOB)
		f.pinned = f.pinned.remove(idxReg)
		f.release(idxReg)
	}

	// This signature always uses the wrapper entry and its descriptor context.
	if localDescriptors {
		f.ld64(targetContext, targetContext, 32)
		f.trapIfZero(targetContext, true, true, trapIndirectOOB)
	}
	f.ld64(targetContext, targetContext, runtime.FuncRefContextOffset)
	f.trapIfZero(targetContext, true, true, trapIndirectOOB)
	// Stash the code ptr in linMem scratch so it survives the call staging.
	kind := f.descriptorEntryKind(home, maskOf(code, home, targetContext))
	f.stripDescriptorHomeTags(home)
	f.validateWrapperDescriptor(kind, home)
	f.release(kind)
	f.st64(linMemReg, -int32(offSpillRegion), code)
	f.release(code)

	f.emitIndirectCallHomeAware(ft, home, targetContext, rootOffsets, recordRoots)
	return nil
}

// emitWrapperCall sets up the wrapper ABI registers (X0=args, X3=results,
// X1=linMem, X2=trap), runs emitCall, and loads the results back onto the
// operand stack. Frameless: the wrapper argument and result buffers are the
// operand SPILL SLOTS themselves — after the flush, the p arguments already sit
// contiguously and in order at their canonical spill slots (exactly the wrapper
// ABI layout the callee's prologue reads), and the results land in free slots
// just above the current operand slot top. So there is no separate native-stack
// buffer and no transient SubSP/AddSP — SP stays put for the whole call.
func (f *zT1Body) emitWrapperCall(ft *wasm.CompType, emitCall func()) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	d := len(roots)
	types := f.scratchState().tmpTypes[:0]
	slotOf := f.scratchState().tmpStackSlots[:0]
	slotTop := 0
	for _, id := range roots {
		root := f.s.node(id)
		typ := root.st.typ
		if root.elemKind() == ekDeferred && root.st.typ != mtNone {
			typ = root.st.typ
		}
		types = append(types, typ)
		slotOf = append(slotOf, uint32(slotTop))
		slotTop += typ.stackSlots()
	}
	f.scratchState().tmpTypes = types
	f.scratchState().tmpStackSlots = slotOf
	belowTypes := f.scratchState().tmpTypes2[:0]
	if cap(belowTypes) < d-p {
		belowTypes = make([]machineType, 0, d-p)
	}
	belowTypes = append(belowTypes, types[:d-p]...)
	f.scratchState().tmpTypes2 = belowTypes
	belowGCRoots := f.gcFramePrefixRoots(roots, d-p)
	resultSlot := slotTop
	resultSlots := 0
	for _, rt := range ft.Results {
		resultSlots += mtOf(rt).stackSlots()
	}

	f.flush() // all operands to canonical slots; args start at slotOf[d-p]
	// Store dirty pinned locals BEFORE storeModuleGlobals(X9) and call-setup
	// writes: a pinned local may reside in X9 and be clobbered by setup itself.
	f.spillLocalsForCall()
	f.storePinnedGlobals(false) // spill value-pinned globals to their cells before the call
	f.storeModuleGlobals(X9)    // wrapper callee's offset-0 prologue reloads from the cells

	// Reserve result slots above the full slot-width operand area, including v128 args.
	if need := resultSlot + resultSlots; need > f.maxSpill {
		f.maxSpill = need
	}
	argOff := f.spillOff(resultSlot) // p==0: unused, but a valid in-frame address
	if p > 0 {
		argOff = f.spillOff(int(slotOf[d-p]))
	}
	f.a.LeaSP(X0, argOff)                 // args = &first arg slot
	f.a.LeaSP(X3, f.spillOff(resultSlot)) // results = &slot top
	f.a.MovReg64(X1, linMemReg)           // linMem (kept in linMemReg); trap ptr lives in basedata
	emitCall()

	// No post-call trap check: a callee trap unwinds the whole native call tree
	// in one jump (emitTrap's handler-jump back to enterNative), so control never
	// returns here with *trap set.
	f.reloadLocalsForCall() // non-STACK_REG model only
	f.derivePinnedGlobals() // reload value-pinned globals: the callee may have changed the shared cell

	// Publish the wrapper results without imposing a physical-register arity limit.
	f.finishWrapperResultsWithRoots(belowTypes, belowGCRoots, resultSlot, ft.Results)
}

func (f *zT1Body) finishWrapperResultsWithRoots(belowTypes []machineType, belowGCRoots []bool, resultSlot int, results []wasm.ValType) {
	const maxRegisterResults = 12
	if len(results) > maxRegisterResults || !f.wrapperResultsFitRegisters(results) {
		f.adoptWideWrapperResults(belowTypes, belowGCRoots, resultSlot, results)
		return
	}

	f.setDepthTypesWithGCRoots(belowTypes, belowGCRoots)
	resultN := len(results)
	regs := f.scratchState().tmpRegs[:0]
	if cap(regs) < resultN {
		regs = make([]Reg, 0, resultN)
	}
	regs = regs[:resultN]
	f.scratchState().tmpRegs = regs
	types := f.scratchState().tmpTypes[:0]
	if cap(types) < resultN {
		types = make([]machineType, 0, resultN)
	}
	types = types[:resultN]
	f.scratchState().tmpTypes = types
	resultSlotCursor := resultSlot
	for i, result := range results {
		typ := mtOf(result)
		types[i] = typ
		switch {
		case typ.isV128():
			regs[i] = f.allocFReg(0)
			f.a.VMovdquLoadDisp(regs[i], SP, f.spillOff(resultSlotCursor))
			f.fpinned = f.fpinned.add(regs[i])
		case typ.isFloat():
			tmp := f.allocReg(0)
			f.ld64(tmp, SP, f.spillOff(resultSlotCursor))
			regs[i] = f.allocFReg(0)
			f.a.FmovFromGpr(regs[i], tmp, true)
			f.release(tmp)
			f.fpinned = f.fpinned.add(regs[i])
		default:
			regs[i] = f.allocReg(0)
			f.ld64(regs[i], SP, f.spillOff(resultSlotCursor))
			f.pinned = f.pinned.add(regs[i])
		}
		resultSlotCursor += typ.stackSlots()
	}
	for i, typ := range types {
		var value *elem
		switch {
		case typ.isV128():
			f.fpinned = f.fpinned.remove(regs[i])
			value = f.pushVReg(regs[i])
		case typ.isFloat():
			f.fpinned = f.fpinned.remove(regs[i])
			value = f.pushFReg(regs[i], typ)
		default:
			f.pinned = f.pinned.remove(regs[i])
			value = f.pushReg(regs[i], typ)
		}
		value.st.setGCRoot(f.tracksGCFrameRoots() && arm64GCFrameRefType(f.m, results[i]))
	}
}

// wrapperResultsFitRegisters mirrors the amd64 pressure gate. Wrapper results
// are pinned until all slot loads finish, while local/global reservations and FP
// constant registers remain unavailable after setDepthTypes. Scalar floats also
// need one temporary GPR for the slot-to-V-register move.
func (f *zT1Body) wrapperResultsFitRegisters(results []wasm.ValType) bool {
	gpNeed, fpNeed := 0, 0
	needsFloatTmp := false
	for _, result := range results {
		typ := mtOf(result)
		switch {
		case typ.isV128():
			fpNeed++
		case typ.isFloat():
			fpNeed++
			needsFloatTmp = true
		default:
			gpNeed++
		}
	}
	if needsFloatTmp {
		gpNeed++
	}
	gpBlock := f.pinnedLocalMask.union(f.reserved)
	gpAvail := 0
	for _, r := range gpAlloc {
		if !gpBlock.has(r) {
			gpAvail++
		}
	}
	fpBlock := f.fpinnedLocalMask.union(f.freserved).union(f.fconstMask())
	fpAvail := 0
	for _, r := range fpAllocRegs {
		if !fpBlock.has(r) {
			fpAvail++
		}
	}
	return gpNeed <= gpAvail && fpNeed <= fpAvail
}

// pinnedGlobalValueReg returns the register holding global x's live value, when x
// is value-pinned (a hot mutable scalar global). See
// assignPinnedLocals / loadPinnedGlobals / storePinnedGlobals.
func (f *zT1Body) pinnedGlobalValueReg(x uint32) (Reg, bool) {
	if int(x) < len(f.globalReg) {
		if reg := globalRegValue(f.globalReg[x]); reg != regNone {
			return reg, true
		}
	}
	return regNone, false
}

// immutableGlobalValue uses only literal initializers of locally defined,
// immutable globals. A link-time import or a mutable cell is never a constant.
func (f *zT1Body) immutableGlobalValue(index uint32) (storage, bool) {
	if !privateConstantsEnabled || !f.opt(optValueFacts) {
		return storage{}, false
	}
	local := int64(index) - int64(f.m.ImportedGlobalCount())
	if local < 0 || local >= int64(len(f.m.Globals)) {
		return storage{}, false
	}
	global := f.m.Globals[local]
	if global.Type.Mutable {
		return storage{}, false
	}
	return privateGlobalLiteral(global)
}

func (f *zT1Body) globalGet(r *wasm.Reader) error {
	x, err := r.U32()
	if err != nil {
		return err
	}
	return f.globalGetIndex(x)
}

func (f *zT1Body) globalGetIndex(x uint32) error {
	gt, ok := f.globalType(x)
	if !ok {
		return fmt.Errorf("arm64: unknown global %d", x)
	}
	gtv := wasm.GlobalValueType(gt)
	if value, literal := f.immutableGlobalValue(x); literal {
		f.pushValue(value)
		f.stats.peep("immutable-global-constant")
		return nil
	}
	// Value-pinned scalar global: the current value already lives in a register.
	// Push a borrowed reference (WARP liftToRegInPlace) — no copy, no memory access
	// at all — kept sound by realize-on-set (realizeGlobalRefs) and by flush/
	// flushBelow materializing it before a call or control-flow boundary.
	if reg, ok := f.pinnedGlobalValueReg(x); ok {
		typ := mtI32
		if wasm.EqualValType(gtv, wasm.I64) {
			typ = mtI64
		} else if wasm.EqualValType(gtv, wasm.F32) {
			typ = mtF32
		} else if wasm.EqualValType(gtv, wasm.F64) {
			typ = mtF64
		}
		f.pushValue(storage{kind: stGlobReg, typ: typ, reg: reg, aux: x})
		return nil
	}
	cell := f.globalCellPtr(x) // cached, pinned — read the value into a separate reg
	switch {
	case gtv.Kind() == wasm.ValRef:
		dst := f.allocReg(maskOf(cell))
		f.ld64(dst, cell, 0)
		f.pushReg(dst, mtI64).st.setGCRoot(f.tracksGCFrameRoots() && arm64GCFrameRefType(f.m, gtv))
	case wasm.EqualValType(gtv, wasm.I64):
		dst := f.allocReg(maskOf(cell))
		f.ld64(dst, cell, 0)
		f.pushReg(dst, mtI64)
	case wasm.EqualValType(gtv, wasm.I32):
		dst := f.allocReg(maskOf(cell))
		f.ld32(dst, cell, 0) // low half of the 8-byte cell
		f.pushReg(dst, mtI32)
	case wasm.EqualValType(gtv, wasm.F32) || wasm.EqualValType(gtv, wasm.F64):
		f64 := wasm.EqualValType(gtv, wasm.F64)
		xmm := f.allocFReg(0)
		if f64 {
			f.a.LdrD(xmm, cell, 0)
		} else {
			f.a.LdrS(xmm, cell, 0)
		}
		f.pushFReg(xmm, mtOf2(f64))
	case wasm.EqualValType(gtv, wasm.V128):
		xmm := f.allocFReg(0)
		f.a.LdrQ(xmm, cell, 0)
		f.pushVReg(xmm)
	default:
		return fmt.Errorf("arm64: global.get type %s not yet supported (global %d)", gtv.String(), x)
	}
	return nil
}

// realizeGlobalRefs forces any pending operand-stack references to value-pinned
// global x into registers before x's register is overwritten, mirroring
// realizeLocalRefs. skipFrom (non-nil) marks the base of the value-being-set's
// valent block for an in-place self-update (`global.set $x (binop (global.get
// $x) …)`): refs to x inside that block are consumed directly into x's register
// by condenseInto, so realizing them here would force a wasteful copy-out +
// copy-back. Refs BELOW it still need x's pre-set value and are realized.
func (f *zT1Body) realizeGlobalRefs(x uint32, skipFrom *elem) {
	for e := f.s.next(f.s.head); e != f.s.head; {
		if e == skipFrom {
			break
		}
		next := f.s.next(e)
		switch {
		case e.elemKind() == ekValue && e.st.kind == stGlobReg && e.st.aux == x:
			f.materializeByType(e)
		case e.elemKind() == ekDeferred && subtreeRefsGlobal(f.s, e, x):
			f.condense(e, regNone)
		}
		e = next
	}
}

func (f *zT1Body) globalSet(r *wasm.Reader) error {
	x, err := r.U32()
	if err != nil {
		return err
	}
	return f.globalSetIndex(x)
}

func (f *zT1Body) globalSetIndex(x uint32) error {
	f.invalidateBoundsCertFor(2, x)
	gt, ok := f.globalType(x)
	if !ok {
		return fmt.Errorf("arm64: unknown global %d", x)
	}
	f.materializePendingTraps()
	gtv := wasm.GlobalValueType(gt)
	if wasm.EqualValType(gtv, wasm.V128) {
		xmm := f.materializeV128(f.popValue())
		f.fpinned = f.fpinned.add(xmm)
		cell := f.globalCellPtr(x) // cached, pinned
		f.a.StrQ(cell, 0, xmm)
		f.fpinned = f.fpinned.remove(xmm)
		f.releaseF(xmm)
		return nil
	}
	if wasm.EqualValType(gtv, wasm.F32) || wasm.EqualValType(gtv, wasm.F64) {
		f64 := wasm.EqualValType(gtv, wasm.F64)
		if reg, ok := f.pinnedGlobalValueReg(x); ok {
			e := f.s.back()
			f.realizeGlobalRefs(x, f.s.baseOfValentBlock(e))
			if e.elemKind() == ekValue && (e.st.kind == stLocalReg || e.st.kind == stGlobReg) {
				if e.st.reg != reg {
					f.a.FmovReg(reg, e.st.reg, f64)
				}
			} else {
				src := f.materializeF(e)
				if src != reg {
					f.a.FmovReg(reg, src, f64)
				}
				f.releaseF(src)
			}
			f.erase(e)
			f.globalReg[x] |= globalRegDirty
			return nil
		}
		xmm := f.materializeF(f.popValue())
		f.fpinned = f.fpinned.add(xmm)
		cell := f.globalCellPtr(x) // cached, pinned
		if f64 {
			f.a.StrD(cell, 0, xmm)
		} else {
			f.a.StrS(cell, 0, xmm)
		}
		f.fpinned = f.fpinned.remove(xmm)
		f.releaseF(xmm)
		return nil
	}
	// Value-pinned (int) global: compute the new value straight into its register
	// (no memory write here — the coherent write-back to the cell happens once at the
	// function epilogue, since value-pinning is only used in call-free functions).
	if reg, ok := f.pinnedGlobalValueReg(x); ok {
		e := f.s.back()
		// In-place self-update `global.set $x (binop (global.get $x) …)`: let
		// condenseInto consume the top expression straight into x's register instead
		// of pre-copying its (global.get $x) operand (mirrors setLocal's skipFrom).
		var skipFrom *elem
		if e != nil && e.isDeferred() && isBinALU(e.deferredOp()) {
			skipFrom = f.s.baseOfValentBlock(e)
		}
		f.realizeGlobalRefs(x, skipFrom)
		f.condenseInto(e, reg)
		f.release(reg)
		f.erase(e)
		f.globalReg[x] |= globalRegDirty
		return nil
	}
	rg := f.materialize(f.popValue())
	f.pinned = f.pinned.add(rg)
	cell := f.globalCellPtr(x) // cached, pinned (rg excluded)
	switch {
	case wasm.EqualValType(gtv, wasm.I64) || gtv.Kind() == wasm.ValRef:
		if f.gcDisableLegacyHandleCast && v6ValTypeNeedsGlobalBarrier(f.m, gtv) {
			f.emitV6GlobalSetBarrier(cell)
		}
		f.st64(cell, 0, rg)
	case wasm.EqualValType(gtv, wasm.I32):
		f.st32(cell, 0, rg)
	default:
		f.pinned = f.pinned.remove(rg)
		f.release(rg)
		return fmt.Errorf("arm64: global.set type %s not yet supported (global %d)", gtv.String(), x)
	}
	f.pinned = f.pinned.remove(rg)
	f.release(rg)
	return nil
}

// A simple nontrapping immediate argument can be emitted after parallel moves
// when its permanent source pin is outside the argument/swap scratch banks.
// Regional pins and nested producers retain ordinary eager materialization.
func (f *zT1Body) pinnedImmediateCallArgument(root *elem) (source Reg, immediate int64, wide bool, ok bool) {
	if root == nil || !root.isDeferred() || (root.deferredOp() != opAdd && root.deferredOp() != opSub) ||
		(root.st.typ != mtI32 && root.st.typ != mtI64) {
		return regNone, 0, false, false
	}
	left, right := f.s.arg0(root), f.s.arg1(root)
	if left == nil || right == nil || left.elemKind() != ekValue || left.st.kind != stLocalReg ||
		right.elemKind() != ekValue || right.st.kind != stConst {
		return regNone, 0, false, false
	}
	source = left.st.reg
	if source < X19 || source > X27 || source == linMemReg || !f.pinnedLocalMask.has(source) {
		return regNone, 0, false, false
	}
	immediate = right.st.cval
	if root.deferredOp() == opSub {
		immediate = -immediate
	}
	return source, immediate, root.st.typ.is64(), f.fitsAddSubImmediate(immediate)
}

func (f *zT1Fn) loadTableDescriptor(dst Reg, tableIdx uint32) {
	if tableIdx == 0 {
		f.ld64(dst, linMemReg, -int32(offTablePtr))
		return
	}
	f.ld64(dst, linMemReg, -int32(offTableDirPtr))
	f.ld64(dst, dst, int32(tableIdx*8))
}

func (f *zT1Body) tableAddr64(tableIdx uint32) bool {
	if buildfeatures.Table64 == 0 {
		return false
	}
	tt, ok := f.m.TableType(tableIdx)
	return ok && tt.Limits.Addr64
}

// canonicalizeTableOperand zero-extends table32 operands through a W-register
// write before any X-width address arithmetic or loop use. Host-produced i32
// values may have arbitrary upper bits in their 64-bit ABI slots.
func (f *zT1Body) canonicalizeTableOperand(reg Reg, tableIdx uint32) {
	if !f.tableAddr64(tableIdx) {
		f.a.MovReg32(reg, reg)
	}
}

// refreshCachedMemoryBoundAfterExternalCall reestablishes the memory-zero
// bounds cache after a continuation resumes from code outside this compilation
// context. The external code may have grown an aliased memory, and a
// cross-instance continuation must read from the restored caller basedata.
func (f *zT1Body) refreshCachedMemoryBoundAfterExternalCall() {
	if f.memSizeReg != regNone {
		f.loadMemoryCache()
	}
}

var tailSelfLoopEnabled = true

// regABIEnabled turns on the register-based internal-call ABI (default on;
// WAGO_ARM64_NOREGABI=1 forces the wrapper ABI everywhere, for A/B measurement).
var borrowedRegisterArgsEnabled = true

var regABIEnabled = true

// noStackFence skips the per-entry stack-overflow fence check (A/B measurement).
var noStackFence = false

// noStackReg disables the WARP STACK_REG lazy local model (reverts to spill-all/
// reload-all around calls, no branch reconcile) — A/B measurement.
var noStackReg = false

// Function calls. Internal (wasm→wasm) calls use wago's WasmWrapper ABI: the
// arguments and result slots live in a native-stack buffer at SP; the callee is
// entered with X0=args, X1=linMem, X2=trap, X3=results — exactly what the
// prologue expects. Ported from WARP's call lowering but retargeted to wago's
// ABI/runtime (host imports adapt to wago's re-entry model, not WARP's
// synchronous native calls — the no-cgo constraint).

// callReloc records a Bl (BL) site whose imm26 must be patched to point at the
// target local function's entry once the module is laid out.
type callReloc struct {
	at                  uint32 // byte offset of the BL instruction within this function's code
	target              uint32 // target function index; gcObject uses the positive helper-fallback byte delta
	internal            bool   // target the callee's register-ABI internal entry (else offset 0)
	gcObject            bool   // target the module checked-object leaf (not a local function)
	tail                bool   // integer proper-tail transfer eligible for entry-test threading
	sharedAdapterReturn bool   // ADRP+ADD site targeting relocs.sharedAdapterReturnOff[target]
}

type callRelocSpan struct {
	start uint32
	end   uint32
}

// callRelocTable stores every module relocation in a single flat slice indexed
// by per-function spans. One pointer-free span per function replaces a retained
// slice header per function and supports emitting functions in arbitrary SCC
// wave order with zero intermediate copies.
type callRelocTable struct {
	spans                  []callRelocSpan
	data                   []callReloc
	arena                  *runtime.ScratchArena
	gcObjectEntry          int    // appended checked-object leaf; zero if not emitted
	sharedAdapterReturnOff [4]int // appended shared tail-adapter return stubs (void/gp/f32/f64)
}

func sharedTailAdapterShape(ft *wasm.CompType) int {
	if ft == nil {
		return -1
	}
	if len(ft.Results) == 0 {
		return 0
	}
	if len(ft.Results) == 1 {
		mt := mtOf(ft.Results[0])
		if mt == mtF32 {
			return 2
		}
		if mt == mtF64 {
			return 3
		}
		return 1
	}
	return -1
}

func (f *zT1Fn) emitSharedAdapterReturnAddr(rd Reg, shape int) {
	site := f.a.Len()
	// Placeholder ADRP rd, #0 + ADD rd, rd, #0; patched by module linker.
	f.a.B = binary.LittleEndian.AppendUint32(f.a.B, 0x90000000|uint32(rd&31))
	f.a.B = binary.LittleEndian.AppendUint32(f.a.B, 0x91000000|(uint32(rd&31)<<5)|uint32(rd&31))
	f.relocs = append(f.relocs, callReloc{
		at:                  uint32(site),
		target:              uint32(shape),
		sharedAdapterReturn: true,
	})
}

func needsSharedAdapterReturnStubs(relocs *callRelocTable) bool {
	if relocs == nil {
		return false
	}
	for i := range relocs.data {
		if relocs.data[i].sharedAdapterReturn {
			return true
		}
	}
	return false
}

func emitSharedTailAdapterReturnStubs(dst []byte, m *wasm.Module, modGlobals []moduleGlobalPin) ([]byte, [4]int) {
	a := a64.Asm{B: dst[:0]}
	stubFn := zT1Fn{m: m, a: &a, globalCellReg: regNone}
	stubFn.installModuleGlobals(modGlobals)
	var offs [4]int
	for s := range 4 {
		offs[s] = a.Len()
		a.LdpPost(LR, X3, SP, 16)
		stubFn.storeModuleGlobals(X2)
		switch s {
		case 1:
			stubFn.st64(X3, 0, X0)
		case 2:
			a.FStoreDisp(X3, 0, 0, false)
		case 3:
			a.FStoreDisp(X3, 0, 0, true)
		}
		a.Ret()
	}
	return a.B, offs
}

func patchSharedAdapterReturnAddr(asm *a64.Asm, site, target int) bool {
	if site < 0 || site+8 > len(asm.B) || target <= 0 || target >= len(asm.B) {
		return false
	}
	existing := binary.LittleEndian.Uint32(asm.B[site:])
	rd := existing & 31
	pageDelta := int64(target&^0xFFF) - int64(site&^0xFFF)
	imm21 := pageDelta >> 12
	if imm21 < -(1<<20) || imm21 >= (1<<20) {
		return false
	}
	u21 := uint32(imm21) & 0x1FFFFF
	adrpInsn := uint32(0x90000000) | ((u21 & 3) << 29) | (((u21 >> 2) & 0x7FFFF) << 5) | rd
	imm12 := uint32(target & 0xFFF)
	addInsn := uint32(0x91000000) | (imm12 << 10) | (rd << 5) | rd
	asm.PatchU32(site, adrpInsn)
	asm.PatchU32(site+4, addInsn)
	return true
}

const invalidCallRelocField = ^uint32(0)

// intArgRegs is the integer argument/result register order for the internal
// register-call ABI (our own convention, not the C ABI). X0/X1 carry args/linMem;
// X19-X23 hold pinned locals; linMemReg holds linMem. The single result returns in X0
// (AAPCS64 return register, also arg 0).
var intArgRegs = []Reg{X0, X1, X2, X3, X4, X5, X6, X7}
var fpArgRegs = []Reg{0, 1, 2, 3, 4, 5, 6, 7} // V0..V7; single float result returns in V0.

func isFloatValType(t wasm.ValType) bool {
	return wasm.EqualValType(t, wasm.F32) || wasm.EqualValType(t, wasm.F64)
}

func sigIsFloatOnly(ft *wasm.CompType) bool {
	for _, typ := range ft.Params {
		if !isFloatValType(typ) {
			return false
		}
	}
	for _, typ := range ft.Results {
		if !isFloatValType(typ) {
			return false
		}
	}
	return true
}

// sigHasMixedWideResults is the two-GP/two-FP register result shape also used
// by the bounded mixed prepared bridge. Results may interleave in Wasm order.
func sigHasMixedWideResults(ft *wasm.CompType) bool {
	if !preparedDirectFloatSupported || len(ft.Results) < 3 || len(ft.Results) > 4 {
		return false
	}
	gp, fp := 0, 0
	for _, typ := range ft.Results {
		switch {
		case isIntValType(typ):
			gp++
		case isFloatValType(typ):
			fp++
		default:
			return false
		}
	}
	return gp > 0 && fp > 0 && gp <= 2 && fp <= 2
}

func moduleHasTailTransfer(allHints []funcHints) bool {
	for i := range allHints {
		if allHints[i].hasTailTransfer() {
			return true
		}
	}
	return false
}

func (f *zT1Body) funcUsesTailRegisterABI(ft *wasm.CompType) bool {
	return stagedTailRegisterABI(ft, f.stagedTailDescriptors) || (f.gcDisableLegacyHandleCast && !f.v6NoRefRegABI && sigFitsV6RefRegABI(ft))
}

func (f *zT1Body) tailCallerUsesRegisterABI() bool {
	return f.opt(optRegABI) && f.funcUsesTailRegisterABI(f.ft)
}

func tailResultABICompatible(a, b []wasm.ValType) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		// Validation has already proved result subtyping. Native tail transfer only
		// needs the same physical register/slot class; all references are one i64
		// descriptor word even when their heap type or nullability differs.
		if mtOf(a[i]) != mtOf(b[i]) {
			return false
		}
	}
	return true
}

func sigFitsDirectCrossTailABI(ft *wasm.CompType) bool {
	return sigFitsRegABI(ft) && len(ft.Results) <= 2
}

// returnCall lowers local proper-tail calls. Register-ABI targets receive their
// arguments directly in X/V registers; wider signatures use the fixed basedata
// tail bank and jump to the target wrapper. Both paths release the current native
// frame before branching, so recursive tail chains remain stack bounded.
func (f *zT1Body) returnCall(r *wasm.Reader) error {
	idx, err := r.U32()
	if err != nil {
		return err
	}
	f.materializePendingTraps()
	return f.returnCallIndex(idx)
}

func (f *zT1Body) returnCallIndex(idx uint32) error {
	ft, ok := f.functionSignature(idx)
	if !ok {
		return fmt.Errorf("return_call: unknown function %d", idx)
	}
	if !tailResultABICompatible(f.ft.Results, ft.Results) {
		return fmt.Errorf("return_call: target %d result shape differs from caller", idx)
	}
	imported := f.importedFunctionCount()
	if int(idx) < imported {
		if custom, ok := f.customInstructions[idx]; ok && (pluginARM64Lowering(custom) != nil || instructionRecipeEligible(custom)) {
			// Custom bundles have no ordinary Wasm return-carrier conversion.
			// Their registered host shim is native-only, so it is not a fallback.
			if custom.CustomOutput != nil {
				return fmt.Errorf("return_call: custom output cannot cross a function boundary")
			}
			if err := f.emitCustomInstruction(custom, ft); err != nil {
				return err
			}
			return f.opReturn()
		}
		if f.importBindings != nil && int(idx) < len(f.importBindings) {
			binding := f.importBindings[idx]
			if binding.Dynamic || binding.CrossInstance {
				if !sigFitsDirectCrossTailABI(f.ft) || !sigFitsDirectCrossTailABI(ft) {
					return fmt.Errorf("return_call: imported target %d requires unsupported cross-instance tail ABI", idx)
				}
				return f.emitTailDynamicImportJump(ft, binding)
			}
		}
		var callErr error
		if f.syncHostCalls || len(ft.Results) != 0 {
			callErr = f.callHostSync(int(idx), ft)
		} else {
			callErr = f.callHost(int(idx), ft)
		}
		if callErr != nil {
			return callErr
		}
		return f.opReturn()
	}
	f.stats.call("tail-direct")
	target := int(idx) - imported
	callerRegisterABI := f.funcUsesTailRegisterABI(f.ft)
	targetRegisterABI := f.funcUsesTailRegisterABI(ft)
	if f.opt(optRegABI) && targetRegisterABI {
		jump := func() {
			site := f.a.Branch()
			rl := f.newCallReloc(site, target, true)
			rl.tail = f.canReuseSelfTailFrame() && sigIsIntOnly(ft)
			f.relocs = append(f.relocs, rl)
		}
		if callerRegisterABI {
			if int(idx) == int(f.traceFuncIdx) && f.canReuseSelfTailFrame() {
				// This native backedge no longer has a call relocation. Keep the
				// logical recursion visible to scheduler-bound finalization.
				f.hasLoop = true
				if f.sc != nil {
					f.sc.directPreparedBounded = false
				}
				entry := f.entryTrapEnd
				localEntry := f.selfTailLocalEntry()
				if localEntry != 0 {
					entry = localEntry
				}
				f.emitTailIntegerRegisterArgs(ft, localEntry != 0, func() {
					if f.threadSelfTailEntryTest(entry) {
						return
					}
					site := f.a.Branch()
					if !f.a.PatchBranch26(site, entry) {
						panic("arm64 self-tail backedge is out of range")
					}
				})
				f.stats.peep("tail-self-loop")
			} else if f.canReuseSelfTailFrame() && sigIsIntOnly(ft) {
				f.emitTailIntegerRegisterArgs(ft, false, func() { f.emitTailFrameRelease(); jump() })
			} else {
				f.emitTailRegisterJump(ft, jump)
			}
		} else {
			// Every return_call target has an offset-zero adapter, so a wrapper
			// caller enters it with the wrapper ABI and its own results buffer.
			// Unlike a trampoline record, the adapter record is discarded when
			// the target tails back to a wrapper, keeping tail cycles bounded.
			if slots := funcTypeSlots(ft.Params); slots > abi.TailArgsSlots {
				return fmt.Errorf("return_call: target %d requires %d wrapper argument slots, limit %d", idx, slots, abi.TailArgsSlots)
			}
			f.emitTailWrapperJump(ft, func() {
				site := f.a.Branch()
				f.relocs = append(f.relocs, f.newCallReloc(site, target, false))
			})
		}
	} else {
		if slots := funcTypeSlots(ft.Params); slots > abi.TailArgsSlots {
			return fmt.Errorf("return_call: target %d requires %d wrapper argument slots, limit %d", idx, slots, abi.TailArgsSlots)
		}
		f.emitTailWrapperJump(ft, func() {
			site := f.a.Branch()
			f.relocs = append(f.relocs, f.newCallReloc(site, target, false))
		})
	}
	f.unreachable = true
	return nil
}

func (f *zT1Body) discardEHHandlersForTail() {
	if f.ehTryDepth != 0 {
		// A tail transfer discards every record in this frame. Use the shared
		// large-frame-safe restore instead of addressing record zero from SP.
		f.restorePreviousEHHandler(f.ehRecordOff(0))
	}
}

func (f *zT1Body) emitTailFrameRelease() {
	f.discardEHHandlersForTail()
	f.emitCalleeRestoreEpilogue()
	at := f.a.Len()
	f.tailFrameSites = append(f.tailFrameSites, at)
	if f.smallFrameSlot {
		f.a.AddImm64(SP, SP, 0)
	} else {
		f.a.Movz64(X16, 0, 0)
		f.a.Movk64(X16, 0, 1)
		f.a.AddSPReg(X16)
	}
	if f.makesCalls {
		f.a.LdpPost(FP, LR, SP, 16)
	}
}

// canReuseSelfTailFrame admits the original non-GC register-ABI frame only.
// Re-entry starts before parameter setup and declared-local initialization.
// Interruptible/profiled functions retain their ordinary entry checks and maps.
func (f *zT1Body) canReuseSelfTailFrame() bool {
	return buildfeatures.TailCall != 0 && f.opt(optTailSelfLoop) && f.entryTrapEnd != 0 && f.localBase == 0 &&
		!f.loopInterruptible() && !profileEnabled && !f.moduleEH && f.gcFrameRoots == nil &&
		len(f.customInstructions) == 0 && len(f.intervalLast) == 0 && !f.lazyZero &&
		!f.scalarSummary.Eligible && sigIsIntOnly(f.ft)
}

func (f *zT1Body) emitTailRegisterJump(ft *wasm.CompType, emitJump func()) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	if len(roots) < p {
		panic("arm64 tail call operand underflow")
	}
	srcSlot := f.tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(X16)
	gp, fp := 0, 0
	for _, typ := range ft.Params {
		slot := srcSlot
		mt := mtOf(typ)
		if mt.isFloat() {
			f.fld(fpArgRegs[fp], SP, f.spillOff(slot), mt == mtF64)
			fp++
		} else {
			f.ld64(intArgRegs[gp], SP, f.spillOff(slot))
			gp++
		}
		srcSlot += mt.stackSlots()
	}
	f.emitTailFrameRelease()
	emitJump()
}

func (f *zT1Body) emitTailWrapperToRegisterJump(ft *wasm.CompType, emitJump func()) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	if len(roots) < p {
		panic("arm64 tail wrapper-to-register operand underflow")
	}
	srcSlot := f.tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(X16)
	gp, fp := 0, 0
	for _, typ := range ft.Params {
		slot := srcSlot
		mt := mtOf(typ)
		if mt.isFloat() {
			f.fld(fpArgRegs[fp], SP, f.spillOff(slot), mt == mtF64)
			fp++
		} else {
			f.ld64(intArgRegs[gp], SP, f.spillOff(slot))
			gp++
		}
		srcSlot += mt.stackSlots()
	}
	f.ld64(X12, SP, frResultsOff)
	f.emitTailFrameRelease()
	f.a.SubSP64(32)
	f.st64(SP, 8, X12)
	f.st64(SP, 24, LR)
	trampolineADR := f.a.Adr(LR)
	f.recordPCRelative(trampolineADR)
	emitJump()

	trampoline := f.a.Len()
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), 16)
	}
	f.a.PatchAdr(trampolineADR, trampoline)
	f.ld64(X9, SP, 8)
	f.emitTailTrampolineStoreResults(ft, X9)
	// The register-ABI target returns module pins in registers, but this
	// trampoline returns in place of the wrapper-ABI caller's epilogue, whose
	// callers expect coherent cells.
	f.storeModuleGlobals(X16)
	f.ld64(LR, SP, 24)
	f.a.AddSP64(32)
	f.a.Ret()
}

func tailRegABIResultBytes(ft *wasm.CompType) int {
	slots := 0
	for _, typ := range ft.Results {
		slots += mtOf(typ).stackSlots()
	}
	bytes := (slots*8 + 15) &^ 15
	if bytes < 16 {
		bytes = 16
	}
	return bytes
}

func (f *zT1Body) emitTailTrampolineStoreResults(ft *wasm.CompType, ptrReg Reg) {
	gp, fp, slot := 0, 0, 0
	for _, typ := range ft.Results {
		if isFloatValType(typ) {
			f.a.FStoreDisp(ptrReg, int32(slot*8), fpArgRegs[fp], wasm.EqualValType(typ, wasm.F64))
			fp++
		} else {
			f.st64(ptrReg, int32(slot*8), intArgRegs[gp])
			gp++
		}
		slot += mtOf(typ).stackSlots()
	}
}

func (f *zT1Body) emitTailTrampolineLoadResults(ft *wasm.CompType, baseOff int32) {
	gp, fp, slot := 0, 0, 0
	for _, typ := range ft.Results {
		if isFloatValType(typ) {
			f.fld(fpArgRegs[fp], SP, baseOff+int32(slot*8), wasm.EqualValType(typ, wasm.F64))
			fp++
		} else {
			f.ld64(intArgRegs[gp], SP, baseOff+int32(slot*8))
			gp++
		}
		slot += mtOf(typ).stackSlots()
	}
}

// emitTailWrapperToAdapterJump tail-enters the internal descriptor target in
// X17 from a wrapper-ABI caller. Its register-ABI internal entry would return in
// registers to a caller that expects a results buffer, so the transfer enters
// the target's offset-0 adapter instead, found through the backlink word below
// the internal entry, exactly like a direct wrapper-to-register return_call.
// The target's own later tails discard the adapter's record, so mixed
// register/wrapper tail loops stay stack-bounded.
func (f *zT1Body) emitTailWrapperToAdapterJump(ft *wasm.CompType) {
	f.emitTailWrapperJump(ft, func() {
		f.ld32(X16, X17, -4)
		f.a.Sub64(X17, X17, X16)
		f.a.Br(X17)
	})
}

func (f *zT1Body) emitTailWrapperJump(ft *wasm.CompType, emitJump func()) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	if len(roots) < p {
		panic("arm64 tail wrapper operand underflow")
	}
	srcSlot := f.tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(X16)
	f.a.MovReg64(X0, linMemReg)
	f.leaDisp(X0, X0, -int32(abi.TailArgsOffset), true)
	dstSlot := 0
	for _, typ := range ft.Params {
		n := mtOf(typ).stackSlots()
		for j := 0; j < n; j++ {
			f.ld64(X16, SP, f.spillOff(srcSlot+j))
			f.st64(X0, int32((dstSlot+j)*8), X16)
		}
		dstSlot += n
		srcSlot += n
	}
	f.ld64(X2, linMemReg, -int32(abi.TrapCellPtrOffset))
	f.a.MovReg64(X1, linMemReg)
	if !f.tailCallerUsesRegisterABI() {
		f.ld64(X3, SP, frResultsOff)
		f.emitTailFrameRelease()
		emitJump()
		return
	}

	f.emitTailFrameRelease()
	if f.sharedTailAdapterReturn {
		if shape := sharedTailAdapterShape(f.ft); shape >= 0 {
			f.emitSharedAdapterReturnAddr(X16, shape)
		} else {
			adapterPC := f.a.Adr(X16)
			f.recordPCRelative(adapterPC)
			f.patchAdr(adapterPC, f.adapterReturnOff)
			if f.policy.CompactNative {
				f.adapterReturnReferenced = true
			}
		}
	} else {
		adapterPC := f.a.Adr(X16)
		f.recordPCRelative(adapterPC)
		f.patchAdr(adapterPC, f.adapterReturnOff)
		if f.policy.CompactNative {
			f.adapterReturnReferenced = true
		}
	}
	f.cmpRR(LR, X16, true)
	nested := f.a.Bcond(condNE)
	f.a.LdpPost(LR, X3, SP, 16)
	emitJump()

	f.patchBranch19(nested, f.a.Len())
	resBytes := tailRegABIResultBytes(ft)
	frameBytes := resBytes + 16
	f.a.SubSP64(uint32(frameBytes))
	f.st64(SP, int32(frameBytes-8), LR)
	f.a.LeaSP(X3, 0)
	trampolineADR := f.a.Adr(LR)
	f.recordPCRelative(trampolineADR)
	emitJump()

	trampoline := f.a.Len()
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), uint32(frameBytes-16))
	}
	f.a.PatchAdr(trampolineADR, trampoline)
	f.ld64(LR, SP, int32(frameBytes-8))
	f.emitTailTrampolineLoadResults(ft, 0)
	f.a.AddSP64(uint32(frameBytes))
	f.a.Ret()
}

// emitTailDynamicImportJump transfers a register-ABI tail call through the
// runtime import-dispatch tuple. A target wrapper entered from another wrapper
// reuses that wrapper's LR/result record; a direct internal caller receives one
// fixed trampoline record that restores its instance context and result
// registers. Repeated cross-instance tails therefore do not accumulate frames.
func (f *zT1Body) emitTailDynamicImportJump(ft *wasm.CompType, b ImportBinding) error {
	if b.Dynamic && b.ImportIndex > uint32((1<<31-1-runtime.ImportDispatchCallerContextOffset)/runtime.ImportDispatchEntryBytes) {
		return fmt.Errorf("return_call: import dispatch index %d overflows displacement", b.ImportIndex)
	}
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	if len(roots) < p {
		panic("arm64 cross-tail operand underflow")
	}
	srcSlot := f.tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(X16)

	if b.Dynamic {
		disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
		f.ld64(X16, linMemReg, -int32(offImportDispatchPtr))
		f.ld64(X10, X16, disp+runtime.ImportDispatchHomeLinMemOffset)
		f.ld64(X11, X16, disp+runtime.ImportDispatchTargetContextOffset)
		f.ld64(X17, X16, disp+runtime.ImportDispatchCodePtrOffset)
		f.ld64(X12, X16, disp+runtime.ImportDispatchCallerContextOffset)
		f.a.AndImm64(X12, X12, ^runtime.ImportDispatchCallerTagMask)
	} else {
		f.a.MovImm64(X10, b.CalleeLinMem)
		f.a.MovImm64(X17, b.CalleeEntry)
		f.ld64(X12, linMemReg, -int32(offFuncRefDescPtr))
		f.ld64(X12, X12, runtime.FuncRefContextOffset)
		f.ld64(X11, X10, -int32(offFuncRefDescPtr))
		f.ld64(X11, X11, runtime.FuncRefContextOffset)
	}
	for _, reg := range []Reg{X10, X11, X12, X17} {
		f.pinned = f.pinned.add(reg)
	}
	// Publish the callee context once before staging and the root/nested split.
	// Its tag-directory cell is immediately outside the wrapper argument bank.
	f.copyInstanceContext(X10, X11)
	f.a.MovReg64(X0, X10)
	f.leaDisp(X0, X0, -int32(abi.TailArgsOffset), true)
	dstSlot := 0
	for _, typ := range ft.Params {
		n := mtOf(typ).stackSlots()
		for j := 0; j < n; j++ {
			f.ld64(X16, SP, f.spillOff(srcSlot+j))
			f.st64(X0, int32((dstSlot+j)*8), X16)
		}
		dstSlot += n
		srcSlot += n
	}
	for _, reg := range []Reg{X10, X11, X12, X17} {
		f.pinned = f.pinned.remove(reg)
	}
	f.emitTailFrameRelease()

	transfer := func() {
		f.ld64(X9, linMemReg, -int32(offTrapHandlerPtr))
		f.st64(X10, -int32(offTrapHandlerPtr), X9)
		f.ld64(X9, linMemReg, -int32(offTrapStackReentry))
		f.st64(X10, -int32(offTrapStackReentry), X9)
		f.ld64(X9, linMemReg, -int32(offStackFence))
		f.st64(X10, -int32(offStackFence), X9)
		f.ld64(X9, linMemReg, -int32(offTrapCellPtr))
		f.st64(X10, -int32(offTrapCellPtr), X9)
		f.a.MovReg64(X0, X10)
		f.leaDisp(X0, X0, -int32(abi.TailArgsOffset), true)
		f.a.MovReg64(X1, X10)
		f.ld64(X2, X10, -int32(offTrapCellPtr))
		f.a.Br(X17)
	}

	// A register-ABI function entered through its own wrapper can discard the
	// wrapper record as well, preserving the outer LR/results destination.
	if f.sharedTailAdapterReturn {
		if shape := sharedTailAdapterShape(f.ft); shape >= 0 {
			f.emitSharedAdapterReturnAddr(X16, shape)
		} else {
			adapterPC := f.a.Adr(X16)
			f.recordPCRelative(adapterPC)
			f.patchAdr(adapterPC, f.adapterReturnOff)
			if f.policy.CompactNative {
				f.adapterReturnReferenced = true
			}
		}
	} else {
		adapterPC := f.a.Adr(X16)
		f.recordPCRelative(adapterPC)
		f.patchAdr(adapterPC, f.adapterReturnOff)
		if f.policy.CompactNative {
			f.adapterReturnReferenced = true
		}
	}
	f.cmpRR(LR, X16, true)
	nested := f.a.Bcond(condNE)
	f.a.LdpPost(LR, X3, SP, 16)
	transfer()

	f.patchBranch19(nested, f.a.Len())
	// [caller linMem, caller context, results..., callee-saved..., pad, LR].
	csBytes := int(f.calleeSavedFullBytes())
	resBytes := tailRegABIResultBytes(ft)
	csOff := 16 + resBytes
	frameBytes := csOff + csBytes + 16
	f.a.SubSP64(uint32(frameBytes))
	f.st64(SP, 0, linMemReg)
	f.st64(SP, 8, X12)
	if csBytes != 0 {
		f.emitCalleeSaveMasksAt(f.calleeSavedGPMask, f.calleeSavedFPMask, int32(csOff))
	}
	f.st64(SP, int32(frameBytes-8), LR)
	f.a.LeaSP(X3, 16)
	trampolineADR := f.a.Adr(LR)
	f.recordPCRelative(trampolineADR)
	transfer()

	trampoline := f.a.Len()
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), uint32(frameBytes-16))
	}
	f.a.PatchAdr(trampolineADR, trampoline)
	f.ld64(LR, SP, int32(frameBytes-8))
	f.ld64(X10, SP, 0)
	f.ld64(X11, SP, 8)
	f.copyInstanceContext(X10, X11)
	f.a.MovReg64(linMemReg, X10)
	f.refreshCachedMemoryBoundAfterExternalCall()
	f.deriveModuleGlobals()
	f.derivePinnedGlobals()
	if csBytes != 0 {
		f.emitCalleeRestoreMasksAt(f.calleeSavedGPMask, f.calleeSavedFPMask, int32(csOff))
	}
	f.emitTailTrampolineLoadResults(ft, 16)
	f.a.AddSP64(uint32(frameBytes))
	f.a.Ret()
	f.unreachable = true
	return nil
}

func arm64FuncTypeCarriesGCRefs(m *wasm.Module, ft *wasm.CompType) bool {
	if ft == nil {
		return false
	}
	for _, typ := range ft.Params {
		if arm64GCFrameRefType(m, typ) {
			return true
		}
	}
	for _, typ := range ft.Results {
		if arm64GCFrameRefType(m, typ) {
			return true
		}
	}
	return false
}

func (f *zT1Body) returnCallRef(r *wasm.Reader) error {
	typeIdx, err := r.U32()
	if err != nil {
		return err
	}
	return f.returnCallRefType(typeIdx, false)
}

func (f *zT1Body) returnCallRefType(typeIdx uint32, checkSig bool) error {
	// The target null/type checks are later observable traps.
	f.materializePendingTraps()
	ft, ok := f.m.TypeFunc(typeIdx)
	if !ok {
		return fmt.Errorf("return_call_ref: bad type %d", typeIdx)
	}
	if !tailResultABICompatible(f.ft.Results, ft.Results) {
		return fmt.Errorf("return_call_ref: type %d result shape differs from caller", typeIdx)
	}
	callerRegABI := f.funcUsesTailRegisterABI(f.ft)
	targetRegABI := f.funcUsesTailRegisterABI(ft)
	canon, ok := f.m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return fmt.Errorf("return_call_ref: type %d exceeds bounded native identity", typeIdx)
	}
	refValue := f.popValue()
	if refValue.elemKind() == ekValue && refValue.st.kind == stFuncRef && refValue.st.aux < uint32(f.importedFunctionCount()) {
		importIndex := refValue.st.index()
		if f.importBindings != nil && importIndex < len(f.importBindings) {
			binding := f.importBindings[importIndex]
			if binding.Dynamic || binding.CrossInstance {
				if slots := funcTypeSlots(ft.Params); slots > abi.TailArgsSlots {
					return fmt.Errorf("return_call_ref: type %d requires %d wrapper argument slots, limit %d", typeIdx, slots, abi.TailArgsSlots)
				}
				f.stats.call("tail-ref-foreign")
				return f.emitTailDynamicImportJump(ft, binding)
			}
		}
		var callErr error
		if f.syncHostCalls || len(ft.Results) != 0 {
			callErr = f.callHostSync(importIndex, ft)
		} else {
			callErr = f.callHost(importIndex, ft)
		}
		if callErr != nil {
			return callErr
		}
		return f.opReturn()
	}

	if slots := funcTypeSlots(ft.Params); slots > abi.TailArgsSlots {
		return fmt.Errorf("return_call_ref: type %d requires %d wrapper argument slots, limit %d", typeIdx, slots, abi.TailArgsSlots)
	}
	ref := f.materialize(refValue)
	f.pinned = f.pinned.add(ref)
	f.trapIfZero(ref, true, true, trapIndirectOOB)
	code := f.allocReg(0)
	f.ld64(code, ref, runtime.TableEntryCodePtrOffset)
	f.trapIfZero(code, true, true, trapIndirectOOB)
	// Per the Wasm typed-function-references / WasmGC spec, call_ref is statically
	// typed by validation and only traps on null funcref; skip the redundant dynamic
	// signature-hash check under v6 GC ABI unless delegated from return_call_indirect.
	if checkSig || !f.gcDisableLegacyHandleCast {
		f.checkCallType(ref, runtime.TableEntrySigKeyOffset, canon, typeIdx, maskOf(ref, code))
	}
	home := f.allocReg(maskOf(ref, code))
	f.ld64(home, ref, runtime.TableEntryHomeLinMemOffset)
	targetContext := f.allocReg(maskOf(ref, code, home))
	f.ld64(targetContext, ref, runtime.FuncRefContextOffset)
	f.trapIfZero(targetContext, true, true, trapTailUnsupported)
	if arm64FuncTypeCarriesGCRefs(f.m, ft) {
		targetDomain := f.allocReg(maskOf(ref, code, home, targetContext))
		f.ld64(targetDomain, targetContext, runtime.InstanceContextGCDomainOffset)
		f.trapIfZero(targetDomain, true, true, trapTailUnsupported)
		callerDesc := f.allocReg(maskOf(ref, code, home, targetContext, targetDomain))
		f.ld64(callerDesc, linMemReg, -int32(offFuncRefDescPtr))
		f.trapIfZero(callerDesc, true, true, trapTailUnsupported)
		f.ld64(callerDesc, callerDesc, runtime.FuncRefContextOffset)
		f.ld64(callerDesc, callerDesc, runtime.InstanceContextGCDomainOffset)
		f.cmpRR(targetDomain, callerDesc, true)
		f.release(callerDesc)
		f.release(targetDomain)
		f.trapIf(condNE, trapTailUnsupported)
	}
	f.pinned = f.pinned.remove(ref)
	f.release(ref)

	roots := f.rootsBottomToTop()
	types := make([]machineType, len(roots))
	gcRoots := f.gcRootFlags(roots)
	for i, id := range roots {
		root := f.s.node(id)
		types[i] = rootMachineType(root)
	}
	f.pinned = f.pinned.add(code).add(home).add(targetContext)
	f.flush()
	savedLocals := append([]localDef(nil), f.locals...)
	// Move (code, home, targetContext) into (X17, X10, X11) without clobbering
	// aliases before extracting kind directly into X13 and stripping home tags.
	// X17 is outside gpAlloc so moving code first cannot clobber home or
	// targetContext.
	f.a.MovReg64(X17, code)
	switch {
	case home == X11 && targetContext == X10:
		f.a.MovReg64(X16, home)
		f.a.MovReg64(X11, targetContext)
		f.a.MovReg64(X10, X16)
	case targetContext == X10:
		f.a.MovReg64(X11, targetContext)
		if home != X10 {
			f.a.MovReg64(X10, home)
		}
	default:
		if home != X10 {
			f.a.MovReg64(X10, home)
		}
		if targetContext != X11 {
			f.a.MovReg64(X11, targetContext)
		}
	}
	f.a.LsrImm(X13, X10, abi.FuncRefEntryTagShift, false)
	f.stripDescriptorHomeTags(X10)
	f.pinned = f.pinned.remove(code).remove(home).remove(targetContext)
	f.release(code)
	f.release(home)
	f.release(targetContext)

	if f.opt(optRegABI) && targetRegABI {
		f.cmpImm(X13, uint32(abi.FuncRefInternalTagValue), true)
		wrapper := f.a.Bcond(condNE)
		f.cmpRR(X10, linMemReg, true)
		f.trapIf(condNE, trapTailUnsupported)
		if callerRegABI {
			f.emitTailRegisterJump(ft, func() { f.a.Br(X17) })
		} else {
			f.emitTailWrapperToAdapterJump(ft)
		}

		f.patchBranch19(wrapper, f.a.Len())
		f.locals = savedLocals
		f.setDepthTypesWithGCRoots(types, gcRoots)
	}
	f.validateWrapperDescriptor(X13, X10)
	if arm64FuncTypeCarriesGCRefs(f.m, ft) {
		// Runtime-owned GC host thunks use the active caller context and can
		// reuse the ordinary wrapper-tail result pointer without a restoration
		// record. Ordinary host descriptors fail the domain check above.
		f.cmpImm(X13, uint32(abi.FuncRefHostThunkTagValue), true)
		notHost := f.a.Bcond(condNE)
		f.emitTailWrapperJump(ft, func() { f.a.Br(X17) })

		f.patchBranch19(notHost, f.a.Len())
		f.locals = savedLocals
		f.setDepthTypesWithGCRoots(types, gcRoots)
	}
	f.emitTailDescriptorWrapperJump(ft)
	f.unreachable = true
	return nil
}

// emitTailDescriptorWrapperJump transfers the current activation through the
// descriptor target held in X17(code), X10(home linmem), and X11(context). It
// uses one fixed nested return record and therefore remains stack-bounded across
// arbitrary mutable-table and imported-reference tail chains.
func (f *zT1Body) emitTailDescriptorWrapperJump(ft *wasm.CompType) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	srcSlot := f.tailArgumentStartSlot(roots, p)
	f.flush()
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(X16)

	f.ld64(X12, linMemReg, -int32(offFuncRefDescPtr))
	f.ld64(X12, X12, runtime.FuncRefContextOffset)
	// Publish the callee context once before staging and the root/nested split.
	// Its tag-directory cell is immediately outside the wrapper argument bank.
	f.copyInstanceContext(X10, X11)
	f.a.MovReg64(X0, X10)
	f.leaDisp(X0, X0, -int32(abi.TailArgsOffset), true)
	dstSlot := 0
	for _, typ := range ft.Params {
		n := mtOf(typ).stackSlots()
		for j := 0; j < n; j++ {
			f.ld64(X16, SP, f.spillOff(srcSlot+j))
			f.st64(X0, int32((dstSlot+j)*8), X16)
		}
		dstSlot += n
		srcSlot += n
	}

	transfer := func() {
		f.ld64(X9, linMemReg, -int32(offTrapHandlerPtr))
		f.st64(X10, -int32(offTrapHandlerPtr), X9)
		f.ld64(X9, linMemReg, -int32(offTrapStackReentry))
		f.st64(X10, -int32(offTrapStackReentry), X9)
		f.ld64(X9, linMemReg, -int32(offStackFence))
		f.st64(X10, -int32(offStackFence), X9)
		f.ld64(X9, linMemReg, -int32(offTrapCellPtr))
		f.st64(X10, -int32(offTrapCellPtr), X9)
		f.a.MovReg64(X0, X10)
		f.leaDisp(X0, X0, -int32(abi.TailArgsOffset), true)
		f.a.MovReg64(X1, X10)
		f.ld64(X2, X10, -int32(offTrapCellPtr))
		f.a.Br(X17)
	}

	// A wrapper-ABI caller has no adapter record below its frame. Preserve its
	// original result destination from the frame header and tail-enter the target
	// wrapper directly. Register-ABI callers still need the run-time adapter/direct
	// distinction below because only adapter entry carries an outer X3 record.
	if !f.tailCallerUsesRegisterABI() {
		f.ld64(X3, SP, frResultsOff)
		f.emitTailFrameRelease()
		f.cmpRR(X10, linMemReg, true)
		foreign := f.a.Bcond(condNE)
		transfer()

		// A foreign target would return to our caller with its instance state
		// installed, and our caller may be same-instance code that relies on its
		// own. One fixed record [LR, caller linmem, caller context, pad] returns
		// through a trampoline that restores it, like a non-tail cross-instance
		// call; the target still writes our caller's results buffer.
		f.patchBranch19(foreign, f.a.Len())
		csBytes := f.calleeSavedFullBytes()
		f.a.SubSP64(uint32(32 + csBytes))
		f.st64(SP, 0, linMemReg)
		f.st64(SP, 8, X12)
		if csBytes != 0 {
			f.emitCalleeSaveMasksAt(f.calleeSavedGPMask, f.calleeSavedFPMask, 16)
		}
		f.st64(SP, int32(24+csBytes), LR)
		trampolineADR := f.a.Adr(LR)
		f.recordPCRelative(trampolineADR)
		transfer()

		trampoline := f.a.Len()
		if f.gcFrameRoots != nil {
			f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), uint32(16+csBytes))
		}
		f.a.PatchAdr(trampolineADR, trampoline)
		f.ld64(LR, SP, int32(24+csBytes))
		f.ld64(X10, SP, 0)
		f.ld64(X11, SP, 8)
		f.copyInstanceContext(X10, X11)
		f.a.MovReg64(linMemReg, X10)
		f.refreshCachedMemoryBoundAfterExternalCall()
		f.deriveModuleGlobals()
		f.derivePinnedGlobals()
		if csBytes != 0 {
			f.emitCalleeRestoreMasksAt(f.calleeSavedGPMask, f.calleeSavedFPMask, 16)
		}
		f.a.AddSP64(uint32(32 + csBytes))
		f.a.Ret()
		return
	}

	f.emitTailFrameRelease()
	if f.sharedTailAdapterReturn {
		if shape := sharedTailAdapterShape(f.ft); shape >= 0 {
			f.emitSharedAdapterReturnAddr(X16, shape)
		} else {
			adapterPC := f.a.Adr(X16)
			f.recordPCRelative(adapterPC)
			f.patchAdr(adapterPC, f.adapterReturnOff)
			if f.policy.CompactNative {
				f.adapterReturnReferenced = true
			}
		}
	} else {
		adapterPC := f.a.Adr(X16)
		f.recordPCRelative(adapterPC)
		f.patchAdr(adapterPC, f.adapterReturnOff)
		if f.policy.CompactNative {
			f.adapterReturnReferenced = true
		}
	}
	f.cmpRR(LR, X16, true)
	nested := f.a.Bcond(condNE)
	f.a.LdpPost(LR, X3, SP, 16)
	transfer()

	f.patchBranch19(nested, f.a.Len())
	csBytes := int(f.calleeSavedFullBytes())
	resBytes := tailRegABIResultBytes(ft)
	csOff := 16 + resBytes
	frameBytes := csOff + csBytes + 16
	f.a.SubSP64(uint32(frameBytes))
	f.st64(SP, 0, linMemReg)
	f.st64(SP, 8, X12)
	if csBytes != 0 {
		f.emitCalleeSaveMasksAt(f.calleeSavedGPMask, f.calleeSavedFPMask, int32(csOff))
	}
	f.st64(SP, int32(frameBytes-8), LR)
	f.a.LeaSP(X3, 16)
	trampolineADR := f.a.Adr(LR)
	f.recordPCRelative(trampolineADR)
	transfer()

	trampoline := f.a.Len()
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.RecordSyntheticFrameCallsite(uint32(trampoline), uint32(frameBytes-16))
	}
	f.a.PatchAdr(trampolineADR, trampoline)
	f.ld64(LR, SP, int32(frameBytes-8))
	f.ld64(X10, SP, 0)
	f.ld64(X11, SP, 8)
	f.copyInstanceContext(X10, X11)
	f.a.MovReg64(linMemReg, X10)
	f.refreshCachedMemoryBoundAfterExternalCall()
	f.deriveModuleGlobals()
	f.derivePinnedGlobals()
	if csBytes != 0 {
		f.emitCalleeRestoreMasksAt(f.calleeSavedGPMask, f.calleeSavedFPMask, int32(csOff))
	}
	f.emitTailTrampolineLoadResults(ft, 16)
	f.a.AddSP64(uint32(frameBytes))
	f.a.Ret()
}

func (f *zT1Body) returnCallIndirect(r *wasm.Reader) error {
	// Earlier operand traps precede table checks as well as callee effects.
	f.materializePendingTraps()
	typeIdx, err := r.U32()
	if err != nil {
		return err
	}
	tableIdx, err := r.U32()
	if err != nil {
		return err
	}
	ft, ok := f.m.TypeFunc(typeIdx)
	if !ok {
		return fmt.Errorf("return_call_indirect: bad type %d", typeIdx)
	}
	if !tailResultABICompatible(f.ft.Results, ft.Results) {
		return fmt.Errorf("return_call_indirect: type %d result shape differs from caller", typeIdx)
	}
	if index := f.s.back(); index != nil && index.elemKind() == ekValue && index.st.kind == stConst && index.st.typ == mtI32 {
		if target, ok := f.constantPrivateTailTarget(typeIdx, tableIdx, uint64(uint32(index.st.cval))); ok {
			f.erase(index)
			f.stats.peep("tail-constant-private-table")
			return f.returnCallIndex(uint32(target))
		}
	}
	callerRegisterTail := f.opt(optRegABI) && f.funcUsesTailRegisterABI(f.ft)
	targetRegisterTail := f.opt(optRegABI) && f.funcUsesTailRegisterABI(ft)
	if !targetRegisterTail && funcTypeSlots(ft.Params) > abi.TailArgsSlots {
		return fmt.Errorf("return_call_indirect: type %d requires %d wrapper argument slots, limit %d", typeIdx, funcTypeSlots(ft.Params), abi.TailArgsSlots)
	}
	if f.stagedTailDescriptors && f.importBindings != nil {
		idx := f.materialize(f.popValue())
		f.canonicalizeTableOperand(idx, tableIdx)
		f.pinned = f.pinned.add(idx)
		tbl := f.allocReg(0)
		f.loadTableDescriptor(tbl, tableIdx)
		ln := f.allocReg(maskOf(tbl))
		f.ld32(ln, tbl, 0)
		f.cmpRR(idx, ln, f.tableAddr64(tableIdx))
		f.release(ln)
		f.trapIf(condAE, trapIndirectOOB)
		f.a.LslImm64(idx, idx, 5)
		f.a.Add64(idx, idx, tbl)
		f.ld64(idx, idx, 8+runtime.TableEntryRefSlotOffset)
		f.release(tbl)
		f.pinned = f.pinned.remove(idx)
		f.pushReg(idx, mtI64)
		return f.returnCallRefType(typeIdx, true)
	}
	canon, ok := f.m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return fmt.Errorf("return_call_indirect: type %d exceeds bounded native identity", typeIdx)
	}
	idx := f.materialize(f.popValue())
	f.canonicalizeTableOperand(idx, tableIdx)
	f.pinned = f.pinned.add(idx)
	tbl := f.allocReg(0)
	f.loadTableDescriptor(tbl, tableIdx)
	ln := f.allocReg(maskOf(tbl))
	f.ld32(ln, tbl, 0)
	f.cmpRR(idx, ln, f.tableAddr64(tableIdx))
	f.release(ln)
	f.trapIf(condAE, trapIndirectOOB)
	f.a.LslImm64(idx, idx, 5)
	f.a.Add64(idx, idx, tbl)
	f.release(tbl)
	code := f.allocReg(maskOf(idx))
	f.ld64(code, idx, 8)
	f.trapIfZero(code, true, true, trapIndirectOOB)
	if !f.immutableTableTyped || f.immutableTableType != canon {
		f.checkCallType(idx, 8+runtime.TableEntrySigKeyOffset, canon, typeIdx, maskOf(idx, code))
	}
	home := f.allocReg(maskOf(idx, code))
	f.ld64(home, idx, 8+runtime.TableEntryHomeLinMemOffset)
	kind := f.descriptorEntryKind(home, maskOf(idx, code, home))
	f.stripDescriptorHomeTags(home)
	f.cmpRR(home, linMemReg, true)
	f.trapIf(condNE, trapTailUnsupported)
	wantKind := uint32(abi.FuncRefLocalWrapperTagValue)
	if targetRegisterTail {
		wantKind = uint32(abi.FuncRefInternalTagValue)
	}
	f.cmpImm(kind, wantKind, true)
	f.trapIf(condNE, trapTailUnsupported)
	f.release(kind)
	f.release(home)
	f.pinned = f.pinned.remove(idx)
	f.release(idx)
	f.st64(linMemReg, -int32(offSpillRegion), code)
	f.release(code)
	jump := func() {
		f.ld64(X16, linMemReg, -int32(offSpillRegion))
		f.a.Br(X16)
	}
	if targetRegisterTail {
		if callerRegisterTail {
			f.emitTailRegisterJump(ft, jump)
		} else {
			f.emitTailWrapperToRegisterJump(ft, jump)
		}
	} else {
		if slots := funcTypeSlots(ft.Params); slots > abi.TailArgsSlots {
			return fmt.Errorf("return_call_indirect: type %d requires %d wrapper argument slots, limit %d", typeIdx, slots, abi.TailArgsSlots)
		}
		f.emitTailWrapperJump(ft, jump)
	}
	f.unreachable = true
	return nil
}

func (f *zT1Body) emitCustomInstruction(custom railcore.CustomInstruction, ft *wasm.CompType) error {
	if pluginARM64Lowering(custom) == nil {
		return f.emitInstructionRecipe(custom, ft)
	}
	start := f.a.Len()
	err := f.emitPluginARM64(pluginARM64Lowering(custom), custom.InputWidths, custom.ResultWidth, len(ft.Results), custom.CustomInputs, custom.CustomOutput)
	if err == nil {
		f.recordOpaquePlugin(start, f.a.Len())
	}
	return err
}

// inCallSiteLoop reports whether the current call site is nested in a Wasm loop.
func (f *zT1Body) inCallSiteLoop() bool {
	for i := len(f.ctrl) - 1; i >= 0; i-- {
		if f.ctrl[i].kind == cfLoop {
			return true
		}
	}
	return false
}

// callHost lowers a call to a VOID imported (host) function. Native wasm code
// cannot call back into Go without cgo, so the call is LOGGED to an in-memory
// buffer (at [linMem-offCustomCtx]) and replayed on the Go stack after the wasm
// function returns. Fire-and-forget: no result. Returning imports take the
// synchronous re-entry path instead (callHostSync). The caller (emitCall) routes
// by result arity, so ft here always has zero results.
func (f *zT1Body) callHost(importIdx int, ft *wasm.CompType) error {
	f.stats.call(callKindHost)
	p := len(ft.Params)
	types, argSlot := f.flushSuffix(p)
	// The logger does not leave native execution; only its fixed X9-X11 scratch
	// bank needs preservation. Locals and value-pinned globals share that extended
	// pin bank, so home both before reusing it without evicting unrelated GP/FP pins.
	hostLogScratch := maskOf(X9, X10, X11)
	f.spillLocalsForClobbers(hostLogScratch, 0)
	f.storePinnedGlobalsIn(hostLogScratch, false)
	if p > 0 {
		f.ld32(X0, SP, f.spillOff(argSlot)) // first param
	} else {
		f.a.MovImm64(X0, 0) // zero (no flag side effect on arm64)
	}
	// The extended pin bank has already been homed, so X0/X9/X10/X11 are free
	// for the async host-log sequence below.
	f.ld64(X11, linMemReg, -int32(offCustomCtx)) // X11 = host-call log
	f.ld32(X9, X11, 0)                           // count
	f.a.AddShifted(X10, X11, X9, 3, false)       // entry = log + count*8
	f.leaDisp(X10, X10, 8, true)                 // + 8 header
	f.a.MovImm64(X16, uint64(uint32(importIdx)))
	f.st32(X10, 0, X16)
	f.st32(X10, 4, X0)
	f.a.AddImm32(X9, X9, 1) // count++
	f.st32(X11, 0, X9)
	f.dropFlushedSuffix(types, p)
	f.derivePinnedGlobalsIn(hostLogScratch)
	// The legacy non-STACK_REG model restores the selected local pins eagerly.
	// STACK_REG leaves them memory-resident and recovers each on its next read.
	f.reloadLocalsForClobbers(hostLogScratch, 0)
	return nil
}

func funcTypeUsesV128(ft *wasm.CompType) bool {
	for _, t := range ft.Params {
		if wasm.EqualValType(t, wasm.V128) {
			return true
		}
	}
	for _, t := range ft.Results {
		if wasm.EqualValType(t, wasm.V128) {
			return true
		}
	}
	return false
}

func funcTypeSlots(ts []wasm.ValType) int {
	n := 0
	for _, t := range ts {
		n += mtOf(t).stackSlots()
	}
	return n
}

func (f *zT1Body) syncHostAddress(base Reg, disp int32, size int) (Reg, int32) {
	if disp >= 0 && disp%int32(size) == 0 && disp/int32(size) <= 0xfff {
		return base, disp
	}
	f.a.MovImm64(X16, uint64(uint32(disp)))
	f.a.Add64(X16, base, X16)
	return X16, 0
}

func (f *zT1Body) syncHostStore64(base Reg, disp int32, src Reg) {
	addr, off := f.syncHostAddress(base, disp, 8)
	f.st64(addr, off, src)
}

func (f *zT1Body) syncHostLoad64(dst, base Reg, disp int32) {
	addr, off := f.syncHostAddress(base, disp, 8)
	f.ld64(dst, addr, off)
}

func (f *zT1Body) syncHostStoreV128(base Reg, disp int32, src Reg) {
	addr, off := f.syncHostAddress(base, disp, 16)
	f.a.VMovdquStoreDisp(addr, off, src)
}

func (f *zT1Body) syncHostLoadV128(dst, base Reg, disp int32) {
	addr, off := f.syncHostAddress(base, disp, 16)
	f.a.VMovdquLoadDisp(dst, addr, off)
}

// callHostSync lowers a call to a RETURNING imported (host) function via the
// synchronous re-entry protocol (see src/core/runtime/hostcall_arm64.go). The p
// params are marshaled into the off-heap control frame (at [linMem-offCustomCtx]);
// `blr [ctrl+hcTrampoline]` runs the shared hostCallStub, which saves the wasm
// register state and unwinds to Go; Go runs the host function, writes the
// results, and resumes here; the rN results are read out of the control frame
// onto the operand stack.
//
// hostCallStub saves and resumeNative restores the callee-saved registers
// (X19..linMemReg, low 64 bits of V8..V15), but the extended local-pin pool also
// uses caller-saved X8..X11 and vector values may occupy the full 128 bits.
// Pinned locals are therefore homed before the transition and restored under the
// old non-STACK_REG model. Value-pinned and module-pinned globals are also synced
// around the call: the host may read or write the instance's globals through
// their cells.
func (f *zT1Body) callHostSync(importIdx int, ft *wasm.CompType) error {
	f.v6StructBaseLocal = 0
	f.v6LastRefTestX15 = false
	nativeDeadStructType := f.nativeDeadStructType
	f.nativeDeadStructType = 0
	nativeDeadArrayBatchBytes := f.nativeDeadArrayBatchBytes
	f.nativeDeadArrayBatchBytes = 0
	nativeDeadStructBatchType := f.nativeDeadStructBatchType
	f.nativeDeadStructBatchType = 0
	nativeStructAllocation := f.nativeStructAllocation
	f.nativeStructAllocation = 0
	nativeArrayHelper, nativeArrayType := f.nativeArrayHelper, f.nativeArrayType
	f.nativeArrayHelper = 0
	nativeDeadArrayBytes := f.nativeDeadArrayBytes
	f.nativeDeadArrayBytes = 0
	f.stats.call(callKindHostSync)
	if buildfeatures.Threads != 0 && uint32(importIdx)&shared.AtomicWaitDispatchBit != 0 {
		f.atomicHelperUses |= shared.AtomicHelperBridgeUses(uint32(importIdx)&^shared.AtomicWaitDispatchBit, ft.Params)
	}
	// Blocking waits use the complete host frame and GC callsite maps. Other
	// atomic helpers retain the compact internal transition.
	atomicWait := uint32(importIdx)&shared.AtomicWaitDispatchBit != 0 &&
		(uint32(importIdx)&^shared.AtomicWaitDispatchBit == shared.AtomicHelperWait32 || uint32(importIdx)&^shared.AtomicWaitDispatchBit == shared.AtomicHelperWait64)
	internalGC := uint32(importIdx)&gcStructDispatchBit != 0 || uint32(importIdx)&shared.AtomicWaitDispatchBit != 0 && !atomicWait
	p := len(ft.Params)
	notifyIndex := uint32(0)
	notifyFast := uint32(importIdx) == shared.AtomicWaitDispatchBit|shared.AtomicHelperNotify && buildfeatures.Threads != 0 && f.opt(optAtomicNotifyEmpty) && (p == 3 || p == 4)
	if notifyFast && p == 4 {
		top := f.s.back()
		if top.st.kind != stConst {
			notifyFast = false
		} else {
			notifyIndex = uint32(top.st.cval)
		}
	}

	var rootOffsets []uint32
	recordRoots := false
	if buildfeatures.GC != 0 && !internalGC {
		rootOffsets, recordRoots = f.prepareGCFrameCallsite(p)
		defer func() { f.gcCallDeadRefMask = 0 }()
	}
	paramSlots := funcTypeSlots(ft.Params)
	resultSlots := funcTypeSlots(ft.Results)
	internalGCHelper := uint32(importIdx)&gcStructDispatchBit != 0
	slotLimit := maxSyncHostSlots
	if internalGCHelper {
		slotLimit = f.syncHostSlots
	}
	wide := internalGCHelper && (paramSlots > maxSyncHostSlots || resultSlots > maxSyncHostSlots)
	if paramSlots > slotLimit || resultSlots > slotLimit {
		return fmt.Errorf("host import %d uses %d param slot(s), %d result slot(s); synchronous host frame supports at most %d slots in each direction", importIdx, paramSlots, resultSlots, slotLimit)
	}

	roots := f.rootsBottomToTop()
	d := len(roots)
	types := f.scratchState().tmpTypes[:0]
	slotOf := f.scratchState().tmpStackSlots[:0]
	slotTop := 0
	for _, id := range roots {
		root := f.s.node(id)
		typ := root.st.typ
		if root.elemKind() == ekDeferred && root.st.typ != mtNone {
			typ = root.st.typ
		}
		types = append(types, typ)
		slotOf = append(slotOf, uint32(slotTop))
		slotTop += typ.stackSlots()
	}
	f.scratchState().tmpTypes = types
	f.scratchState().tmpStackSlots = slotOf
	// Dynamic wait mismatch can use any declared shared memory. Notify keeps
	// its existing compact admission; other notify forms are already native
	// after marshaling through notifyEmptyShortcut.
	atomicFast := d >= p && (atomicWait && (p == 4 || p == 5) ||
		f.threadedMemory0 && !f.memoryAddr64(0) && notifyFast && p == 3)
	atomicIndex, atomicOffset := uint32(0), uint64(0)
	if atomicFast {
		offsetSlot := d - 1
		if atomicWait && p == 5 {
			index := f.s.node(roots[d-1]).st
			atomicFast = index.kind == stConst && uint64(index.cval) <= 0xffffffff
			atomicIndex = uint32(index.cval)
			offsetSlot--
		}
		offset := f.s.node(roots[offsetSlot]).st
		atomicOffset = uint64(offset.cval)
		atomicFast = atomicFast && offset.kind == stConst && f.memoryShared(atomicIndex) &&
			(atomicWait || atomicOffset <= 0xffffffff)
	}
	growFast := uint32(importIdx) == shared.AtomicWaitDispatchBit|shared.AtomicHelperMemoryGrow &&
		(p == 1 || p == 2) && f.s.node(roots[d-p]).st.kind != stConst
	growIndex := uint32(0)
	if growFast && p == 2 {
		index := f.s.node(roots[d-1]).st
		growFast = index.kind == stConst
		growIndex = uint32(index.cval)
	}
	// Keep the helper when the selected directory entry exceeds scaled LDR64.
	growFast = growFast && uint64(growIndex)*abi.MemoryDirEntryBytes+abi.MemoryDirBaseOffset <= 0xfff*8
	belowTypes := f.scratchState().tmpTypes2[:0]
	if cap(belowTypes) < d-p {
		belowTypes = make([]machineType, 0, d-p)
	}
	belowTypes = append(belowTypes, types[:d-p]...)
	f.scratchState().tmpTypes2 = belowTypes
	belowGCRoots := f.gcFramePrefixRoots(roots, d-p)

	hostGPClobbers, hostFPClobbers := ^regMask(0), ^regMask(0)
	preserveHostGPPins := f.dynamicHostFast && f.cacheImportDispatch &&
		f.m.ImportedFuncCount() == 1 && importIdx == 0 && f.fpinnedLocalMask == 0 &&
		len(ft.Params) == 1 && ft.Params[0] == wasm.I32 &&
		len(ft.Results) == 1 && ft.Results[0] == wasm.I32
	if preserveHostGPPins {
		preserve := hostCallPreservedGP
		if f.tracksGCFrameRoots() {
			for x := 0; x < f.nLocals; x++ {
				if f.gcFrameLocal(x) {
					if reg, isFloat, ok := f.pinReg(x); ok && !isFloat {
						preserve = preserve.remove(reg)
					}
				}
			}
		}
		hostGPClobbers &^= preserve
	} else if internalGC && f.gcDisableLegacyHandleCast && f.tracksGCFrameRoots() {
		// Preserve non-GC integer locals in callee-saved registers across v6 GC
		// helpers, but ALWAYS spill GC-reference locals so gcHelperRoots sees
		// live references in their frame slots and can patch relocated pointers.
		preserve := hostCallPreservedGP
		for x := 0; x < f.nLocals; x++ {
			if f.gcFrameLocal(x) {
				if reg, isFloat, ok := f.pinReg(x); ok && !isFloat {
					preserve = preserve.remove(reg)
				}
			}
		}
		hostGPClobbers &^= preserve
	}

	// Zero-flush v6 struct.new / struct.set fast path: preserves operand-stack
	// values below the arguments (stConst, stSlot, stLocalRef, stLocalReg, and
	// non-scratch GP stReg) AND keeps pinned locals in registers on the fast
	// path! On the rare slow path (overflow/poll/null/SATB-full), f.flush() and
	// spillLocalsForClobbers home everything for exact GC root scanning, then
	// reload any clobbered below-regs and pinned locals before merging at done.
	// Record pending array-length local for dominating array.new_default / array.new
	// (used by v6 static loop bounds-check elision when immediately stored via local.set).
	f.v6PendingArrLen = 0
	if buildfeatures.GC != 0 && internalGC && f.gcDisableLegacyHandleCast && len(f.ctrl) == 1 && d >= p &&
		(nativeArrayHelper == gcArrayAllocDefault || nativeArrayHelper == gcArrayAllocUniform) {
		lenNodeIdx := d - 2 // args: [len, typeIdx] or [initVal, len, typeIdx]
		if lenNodeIdx >= 0 && lenNodeIdx < len(roots) {
			st := f.s.node(roots[lenNodeIdx]).st
			if (st.kind == stLocalRef || st.kind == stLocalReg) && st.aux < 64 {
				f.v6PendingArrLen = int16(st.aux) + 1
			}
		}
	}

	preFlushGCDone := -1
	preFlushDstReg := X0
	v6FusedSet := false
	var savedNullChecked uint64
	savedStructBase := 0
	f.v6LastPFCold = false
	f.v6LastPFFallbackN = 0
	var savedBelowBuf [8]storage
	var savedBelowSlotsBuf [8]uint32
	var savedLocalStatesBuf [64]locState
	var savedBelow []storage
	var savedBelowSlots []uint32
	var savedLocalStates []locState
	if buildfeatures.GC != 0 && internalGC && f.gcDisableLegacyHandleCast && !wide && d >= p && f.pinned == 0 && f.fpinned == 0 {
		helperID, _ := shared.DecodeGCDispatch(uint32(importIdx) &^ gcStructDispatchBit)
		canPreFlush := (nativeStructAllocation != 0 && helperID == gcStructAllocOne && d >= p && p > 1 && p-1 <= 16) ||
			(nativeStructAllocation != 0 && helperID == gcStructAllocDefault && d >= p && p == 1 && len(ft.Results) == 1) ||
			(nativeArrayHelper == gcArrayAllocDefault && d >= p && p == 2 && len(ft.Results) == 1) ||
			(nativeArrayHelper == gcArrayAllocUniform && d >= p && p == 3 && len(ft.Results) == 1) ||
			(helperID == gcArrayAllocFixed && d >= p && p >= 2 && p-2 <= 16 && len(ft.Results) == 1) ||
			(helperID == gcStructSet && p == 4 && len(ft.Results) == 0) ||
			(helperID == gcArraySet && p == 4 && len(ft.Results) == 0) ||
			((helperID == gcAnyConvertExtern || helperID == gcExternConvertAny) && d >= p && p == 1 && len(ft.Results) == 1)
		if canPreFlush {
			pfScratchMask := regMask(1)<<X12 | regMask(1)<<X13 | regMask(1)<<X14 | regMask(1)<<X16 | regMask(1)<<X17
			if helperID == gcAnyConvertExtern || helperID == gcExternConvertAny {
				pfScratchMask = regMask(1)<<X16 | regMask(1)<<X17
			} else if helperID == gcStructAllocOne || helperID == gcStructAllocDefault || nativeArrayHelper == gcArrayAllocDefault || helperID == gcArrayAllocFixed || helperID == gcStructSet || helperID == gcArraySet {
				pfScratchMask = regMask(1)<<X14 | regMask(1)<<X16 | regMask(1)<<X17
			}
			belowOK := f.pinnedLocalMask.union(f.reserved)&pfScratchMask == 0
			if belowOK {
				// Materialize any deferred expression nodes (e.g. i32.and, i32.shl,
				// i32.add) or deferred memory loads on the value stack into GP/FP
				// registers outside pfScratchMask so pre-flush shortcuts don't miss
				// and fall back to full f.flush() spills.
				f.pinned = pfScratchMask
				for i := 0; i < d; i++ {
					node := f.s.node(roots[i])
					if node.st.typ.isV128() {
						continue
					}
					if node.elemKind() == ekDeferred || node.st.kind == stMemRef {
						f.materializeByType(node)
					} else if node.elemKind() == ekValue && node.st.kind == stReg &&
						(node.st.typ == mtI32 || node.st.typ == mtI64) && pfScratchMask.has(node.st.reg) {
						if dst := f.allocRegOrNone(pfScratchMask); dst != regNone {
							old := node.st.reg
							f.a.MovReg64(dst, old)
							f.regUser[old] = nilNodeID
							f.regUser[dst] = roots[i]
							node.st.reg = dst
						}
					}
				}
				f.pinned = 0
			}
			var belowRegMask regMask
			var canonSlot uint32
			mayAlloc := arm64GCHelperMayAllocate(helperID) || arm64GCHelperMayAllocate(nativeArrayHelper)
			for i := 0; i < d-p; i++ {
				node := f.s.node(roots[i])
				if node.elemKind() != ekValue {
					belowOK = false
					break
				}
				st := node.st
				switch st.kind {
				case stConst:
				case stSlot:
					if st.aux != canonSlot {
						belowOK = false
					}
				case stLocalRef, stLocalReg, stGlobalRef:
					// Allocating slow paths flush below-args to spill slots (and relocate
					// those spill slots, not a dead local's home slot), so restorePreFlushStack
					// must not re-materialize a GC root from an un-relocated local/global ref.
					if mayAlloc && st.hasGCRoot() {
						belowOK = false
					}
				case stReg:
					if st.typ == mtF32 || st.typ == mtF64 {
						// Pre-flush shortcuts never touch FP registers.
					} else if (st.typ != mtI32 && st.typ != mtI64) || pfScratchMask.has(st.reg) {
						belowOK = false
					} else {
						belowRegMask = belowRegMask.add(st.reg)
					}
				default:
					belowOK = false
				}
				if st.typ.isV128() {
					canonSlot += 2
				} else {
					canonSlot++
				}
				if !belowOK {
					break
				}
			}
			// Pick a result register for struct.new that does not collide with
			// any stReg value below it or any pinned/reserved register.
			if belowOK && (helperID == gcStructAllocOne || helperID == gcStructAllocDefault || nativeArrayHelper == gcArrayAllocDefault || nativeArrayHelper == gcArrayAllocUniform || helperID == gcArrayAllocFixed || helperID == gcAnyConvertExtern || helperID == gcExternConvertAny) {
				if helperID == gcStructAllocOne && f.v6StructSetDstReg != regNone && d == p && !pfScratchMask.has(f.v6StructSetDstReg) {
					preFlushDstReg = f.v6StructSetDstReg
					v6FusedSet = true
				} else {
					blocked := belowRegMask.union(f.pinnedLocalMask).union(f.reserved).union(pfScratchMask)
					found := false
					for _, cand := range [...]Reg{X0, X1, X2, X3, X4, X5, X6, X7, X8, X9, X12, X13} {
						if !blocked.has(cand) {
							preFlushDstReg = cand
							found = true
							break
						}
					}
					if !found {
						belowOK = false
					}
				}
			}
			extractPFArg := func(id nodeID) (v6StructPreFlushArg, bool) {
				node := f.s.node(id)
				if node.elemKind() != ekValue {
					return v6StructPreFlushArg{}, false
				}
				st := node.st
				switch st.kind {
				case stConst:
					return v6StructPreFlushArg{kind: 0, constVal: uint64(st.cval)}, true
				case stLocalReg:
					if st.typ == mtF32 || st.typ == mtF64 {
						return v6StructPreFlushArg{kind: 5, reg: st.reg}, true
					}
					if st.typ != mtI32 && st.typ != mtI64 {
						return v6StructPreFlushArg{}, false
					}
					nn := st.aux < 64 && (f.v6NonNullLocalMask|f.v6NullCheckedLocalMask)&(1<<st.aux) != 0
					return v6StructPreFlushArg{kind: 1, reg: st.reg, nonNull: nn, localIdx: int(st.aux) + 1}, true
				case stReg:
					if st.typ == mtF32 || st.typ == mtF64 {
						return v6StructPreFlushArg{kind: 5, reg: st.reg}, true
					}
					if (st.typ != mtI32 && st.typ != mtI64) || pfScratchMask.has(st.reg) {
						return v6StructPreFlushArg{}, false
					}
					nn := f.v6NonNullStackID != nilNodeID && id == f.v6NonNullStackID
					return v6StructPreFlushArg{kind: 1, reg: st.reg, nonNull: nn}, true
				case stSlot:
					if st.typ != mtI32 && st.typ != mtI64 && st.typ != mtF32 && st.typ != mtF64 {
						return v6StructPreFlushArg{}, false
					}
					return v6StructPreFlushArg{kind: 2, slot: int(st.aux)}, true
				case stLocalRef:
					if st.typ != mtI32 && st.typ != mtI64 && st.typ != mtF32 && st.typ != mtF64 {
						return v6StructPreFlushArg{}, false
					}
					nn := st.aux < 64 && (f.v6NonNullLocalMask|f.v6NullCheckedLocalMask)&(1<<st.aux) != 0
					return v6StructPreFlushArg{kind: 3, slot: int(st.aux), nonNull: nn, localIdx: int(st.aux) + 1}, true
				case stGlobalRef:
					if (st.typ != mtI32 && st.typ != mtI64) || st.aux > 4095 {
						return v6StructPreFlushArg{}, false
					}
					return v6StructPreFlushArg{kind: 4, slot: int(st.aux)}, true
				default:
					return v6StructPreFlushArg{}, false
				}
			}
			if belowOK && helperID == gcStructAllocOne {
				var pfArgs [16]v6StructPreFlushArg
				nFields := p - 1
				okAll := true
				for i := 0; i < nFields; i++ {
					a, ok := extractPFArg(roots[d-p+i])
					if !ok {
						okAll = false
						break
					}
					pfArgs[i] = a
				}
				if okAll {
					preFlushGCDone = f.v6StructAllocPreFlushShortcut(nativeStructAllocation-1, pfArgs[:nFields], preFlushDstReg)
				}
			} else if belowOK && helperID == gcStructAllocDefault {
				preFlushGCDone = f.v6StructAllocDefaultPreFlushShortcut(nativeStructAllocation-1, preFlushDstReg)
			} else if belowOK && nativeArrayHelper == gcArrayAllocDefault {
				lenArg, ok1 := extractPFArg(roots[d-2])
				if ok1 {
					preFlushGCDone = f.v6ArrayAllocDefaultPreFlushShortcut(nativeArrayType, lenArg, preFlushDstReg)
				}
			} else if belowOK && nativeArrayHelper == gcArrayAllocUniform {
				initArg, ok1 := extractPFArg(roots[d-3])
				lenArg, ok2 := extractPFArg(roots[d-2])
				if ok1 && ok2 {
					preFlushGCDone = f.v6ArrayAllocUniformPreFlushShortcut(nativeArrayType, initArg, lenArg, preFlushDstReg)
				}
			} else if belowOK && helperID == gcArrayAllocFixed && f.s.node(roots[d-2]).st.kind == stConst && f.s.node(roots[d-1]).st.kind == stConst {
				arrType := uint32(f.s.node(roots[d-2]).st.cval)
				nElems := p - 2
				var pfArgs [16]v6StructPreFlushArg
				okAll := true
				for i := 0; i < nElems; i++ {
					a, ok := extractPFArg(roots[d-p+i])
					if !ok {
						okAll = false
						break
					}
					pfArgs[i] = a
				}
				if okAll {
					preFlushGCDone = f.v6ArrayAllocFixedPreFlushShortcut(arrType, pfArgs[:nElems], preFlushDstReg)
				}
			} else if belowOK && helperID == gcStructSet {
				refArg, ok1 := extractPFArg(roots[d-4])
				valArg, ok2 := extractPFArg(roots[d-3])
				if ok1 && ok2 {
					preFlushGCDone = f.v6StructSetPreFlushShortcut(f.nativeStructType, f.nativeStructField, refArg, valArg)
				}
			} else if belowOK && (helperID == gcAnyConvertExtern || helperID == gcExternConvertAny) {
				refArg, ok1 := extractPFArg(roots[d-1])
				if ok1 {
					preFlushGCDone = f.v6AnyConvertExternPreFlushShortcut(refArg, preFlushDstReg)
				}
			} else if belowOK && helperID == gcArraySet && f.s.node(roots[d-1]).st.kind == stConst {
				typeIndex := uint32(f.s.node(roots[d-1]).st.cval)
				refArg, ok1 := extractPFArg(roots[d-4])
				idxArg, ok2 := extractPFArg(roots[d-3])
				valArg, ok3 := extractPFArg(roots[d-2])
				if ok1 && ok2 && ok3 {
					preFlushGCDone = f.v6ArraySetPreFlushShortcut(typeIndex, refArg, idxArg, valArg)
				}
			}
			if preFlushGCDone >= 0 {
				savedNullChecked = f.v6NullCheckedLocalMask
				if helperID == gcStructSet && f.v6StructBaseLocal > 0 && f.v6StructBaseLocal-1 < f.nLocals {
					if d := f.locals[f.v6StructBaseLocal-1]; d.reg != regNone && (d.state == lsReg || d.state == lsStackReg) {
						savedStructBase = f.v6StructBaseLocal
					}
				}
				nBelow := d - p
				if nBelow <= len(savedBelowBuf) {
					savedBelow = savedBelowBuf[:nBelow]
					savedBelowSlots = savedBelowSlotsBuf[:nBelow]
				} else {
					savedBelow = make([]storage, nBelow)
					savedBelowSlots = make([]uint32, nBelow)
				}
				for i := 0; i < nBelow; i++ {
					savedBelow[i] = f.s.node(roots[i]).st
					savedBelowSlots[i] = slotOf[i]
				}
				if f.nLocals > 0 {
					if f.nLocals <= len(savedLocalStatesBuf) {
						savedLocalStates = savedLocalStatesBuf[:f.nLocals]
					} else {
						savedLocalStates = make([]locState, f.nLocals)
					}
					for x := 0; x < f.nLocals; x++ {
						savedLocalStates[x] = f.locals[x].state
					}
				}
			}
		}
	}

	// Capture pre-flush argument hints (constants & preserved pinned GP locals)
	// for v6 inline struct.new so the fast path avoids SP store-to-load stalls.
	var v6ArgHintsBuf [8]v6StructArgHint
	var v6ArgHints []v6StructArgHint
	if preFlushGCDone < 0 && buildfeatures.GC != 0 && nativeStructAllocation != 0 && f.gcDisableLegacyHandleCast && d >= p && p > 1 && p-1 <= len(v6ArgHintsBuf) {
		nFields := p - 1
		v6ArgHints = v6ArgHintsBuf[:nFields]
		for i := 0; i < nFields; i++ {
			st := f.s.node(roots[d-p+i]).st
			h := v6StructArgHint{pinReg: regNone}
			if st.kind == stConst {
				h.isConst = true
				h.constVal = uint64(st.cval)
			} else if st.kind == stLocalReg && hostCallPreservedGP.has(st.reg) && (st.typ == mtI32 || st.typ == mtI64) {
				h.pinReg = st.reg
			}
			v6ArgHints[i] = h
		}
	}

	pfColdActive := preFlushGCDone >= 0 && f.v6LastPFCold
	var pfMainBuf []byte
	pfStubOff := 0
	pfResumePC := 0
	pfColdRetOff := -1
	pfFloatSiteStart := 0
	if pfColdActive {
		pfResumePC = f.a.Len()
		pfMainBuf = f.a.B
		f.clearFrameForward()
		f.fpFrameForwardEnd = 0
		f.a.B = f.v6ColdBuf
		pfStubOff = f.a.Len()
		pfFloatSiteStart = len(f.scratchState().floatPoolSites)
	}

	f.flushV6HoistedAllocPtr()
	f.flush() // operands to canonical slot-width slots
	f.spillLocalsForClobbers(hostGPClobbers, hostFPClobbers)
	if regallocCheckEnabled {
		f.checkHostSyncHomes(hostGPClobbers, hostFPClobbers)
	}
	f.storePinnedGlobals(false) // coherence/preservation for value-pinned caller-saved globals
	if !internalGC {
		// Internal GC helpers cannot observe or mutate numeric module-global cells,
		// and their module-pinned registers are preserved by the parked transition.
		f.storeModuleGlobals(X9)
	}

	atomicDone := -1
	if buildfeatures.Threads != 0 && (atomicFast || growFast) {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		if growFast {
			atomicDone = f.emitSharedMemoryGrowZeroFastPath(int(slotOf[d-p]), growIndex)
		} else {
			atomicDone = f.emitAtomicWaitFastPath(uint32(importIdx)&^shared.AtomicWaitDispatchBit, int(slotOf[d-p]), atomicIndex, atomicOffset)
		}
		if notifyFast {
			f.stats.peep("atomic-notify-empty")
		}
	}

	gcDone := -1
	v6DirectX0 := false
	if buildfeatures.GC != 0 {
		if nativeDeadArrayBatchBytes != 0 && !wide {
			gcDone = f.deadObjectCountShortcut(nativeDeadArrayBatchBytes, 8, int(slotOf[d-p]))
		}
		if nativeDeadStructBatchType != 0 && !wide {
			gcDone = f.deadStructBatchShortcut(nativeDeadStructBatchType-1, int(slotOf[d-p]))
		}
		if nativeDeadStructType != 0 && !wide {
			gcDone = f.deadStructShortcut(nativeDeadStructType - 1)
		}

		if preFlushGCDone < 0 && nativeArrayHelper != 0 && !wide {
			if f.gcDisableLegacyHandleCast {
				if nativeArrayHelper == gcArrayAllocDefault || nativeArrayHelper == gcArrayAllocUniform {
					gcDone = f.v6ArrayAllocShortcut(nativeArrayHelper, nativeArrayType, int(slotOf[d-p]))
					v6DirectX0 = gcDone >= 0
				} else if nativeArrayHelper == gcArrayGet {
					gcDone = f.v6ArrayGetShortcut(nativeArrayType, int(slotOf[d-p]))
				} else if nativeArrayHelper == gcArraySet {
					gcDone = f.v6ArraySetShortcut(nativeArrayType, int(slotOf[d-p]))
				}
			} else if nativeDeadArrayBytes != 0 {
				gcDone = f.deadObjectShortcut(nativeDeadArrayBytes, 8)
			} else if nativeArrayHelper == gcArrayCopy {
				gcDone = f.arrayScalarCopyShortcut(nativeArrayType, int(slotOf[d-p]))
			} else if nativeArrayHelper == gcArrayAllocUniform || nativeArrayHelper == gcArrayAllocDefault {
				gcDone = f.arrayAllocationShortcut(nativeArrayHelper, nativeArrayType, int(slotOf[d-p]))
			} else {
				gcDone = f.arrayScalarShortcut(nativeArrayHelper, nativeArrayType, int(slotOf[d-p]))
				if gcDone < 0 && nativeArrayHelper == gcArraySet {
					gcDone = f.arrayReferenceStoreShortcut(nativeArrayType, int(slotOf[d-p]))
				}
			}
		}

		if preFlushGCDone < 0 && nativeStructAllocation != 0 && !wide {
			helperID, _ := shared.DecodeGCDispatch(uint32(importIdx) &^ gcStructDispatchBit)
			if f.gcDisableLegacyHandleCast {
				if helperID == gcStructAllocDefault {
					gcDone = f.v6StructAllocDefaultShortcut(nativeStructAllocation - 1)
					v6DirectX0 = gcDone >= 0
				} else if helperID == gcStructAllocOne {
					gcDone = f.v6StructAllocOneShortcut(nativeStructAllocation-1, int(slotOf[d-p]), v6ArgHints)
					v6DirectX0 = gcDone >= 0
				}
			} else if helperID == gcStructAllocOne {
				gcDone = f.structAllocationShortcut(nativeStructAllocation-1, int(slotOf[d-p]))
			}
		}

		if preFlushGCDone < 0 && gcDone < 0 && uint32(importIdx)&gcStructDispatchBit != 0 && !wide {
			helperID, _ := shared.DecodeGCDispatch(uint32(importIdx) &^ gcStructDispatchBit)
			switch helperID {
			case gcStructGet:
				if f.gcDisableLegacyHandleCast {
					gcDone = f.v6StructGetShortcut(f.nativeStructType, f.nativeStructField, int(slotOf[d-p]))
				} else {
					gcDone = f.structScalarShortcut(f.nativeStructType, f.nativeStructField, int(slotOf[d-p]))
				}
			case gcStructSet:
				if f.gcDisableLegacyHandleCast {
					gcDone = f.v6StructSetShortcut(f.nativeStructType, f.nativeStructField, int(slotOf[d-p]))
				}
			case gcArrayLen:
				if f.gcDisableLegacyHandleCast {
					gcDone = f.v6ArrayLenShortcut(int(slotOf[d-p]))
				} else {
					gcDone = f.arrayLenShortcut(int(slotOf[d-p]))
				}
			case gcArrayCopy:
				if f.gcDisableLegacyHandleCast && f.v6PendingArrayCopyRef {
					gcDone = f.v6ArrayCopyRefShortcut(int(slotOf[d-p]))
				}
			}
		}
	}

	// Marshal params into the control frame as wrapper-ABI slots. A v128 occupies
	// two adjacent little-endian uint64 slots, exactly like Invoke and cross-
	// instance wrapper calls.
	f.ld64(X11, linMemReg, -int32(offCustomCtx)) // X11 = control frame
	argsOffset, resultsOffset := int32(hcArgs), int32(hcResults)
	if wide {
		f.a.AddImm64(X11, X11, hcWideBase)
		argsOffset = hcWideArgs
		resultsOffset = hcWideArgs + int32(f.syncHostSlots)*8
	}
	argSlot, ctrlSlot := 0, 0
	if p > 0 {
		argSlot = int(slotOf[d-p])
	}
	for i := 0; i < p; i++ {
		mt := mtOf(ft.Params[i])
		if mt.isV128() {
			x := f.allocFReg(0)
			f.a.VMovdquLoadDisp(x, SP, f.spillOff(argSlot))
			f.syncHostStoreV128(X11, argsOffset+int32(ctrlSlot)*8, x)
			f.releaseF(x)
		} else if mt.is64() {
			f.ld64(X9, SP, f.spillOff(argSlot))
			f.syncHostStore64(X11, argsOffset+int32(ctrlSlot)*8, X9)
		} else {
			f.ld32(X9, SP, f.spillOff(argSlot)) // zero-extends into X9
			f.syncHostStore64(X11, argsOffset+int32(ctrlSlot)*8, X9)
		}
		argSlot += mt.stackSlots()
		ctrlSlot += mt.stackSlots()
	}
	if wide {
		f.ld64(X11, linMemReg, -int32(offCustomCtx))
	}
	f.a.MovImm64(X16, uint64(uint32(importIdx)))
	f.st32(X11, hcImportIdx, X16)
	// hcNArgs packs param slots (low 16) and result slots (high 16) so the Go
	// re-entry loop copies back only the real result count. Both fit uint16.
	f.a.MovImm64(X16, uint64(uint32(paramSlots)|uint32(resultSlots)<<16))
	f.st32(X11, hcNArgs, X16)

	notifyDone := -1
	if notifyFast && !atomicFast {
		notifyDone = f.notifyEmptyShortcut(notifyIndex)
	}
	// Park at the host call. Like the wrapper path, no post-call trap check: a
	// trap unwinds the whole native tree in one jump (it never returns here).
	f.ld64(X16, X11, hcTrampoline)
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	f.a.Blr(X16)
	if recordRoots {
		if pfColdActive {
			pfColdRetOff = f.a.Len()
		} else {
			f.gcFrameRoots.RecordCallsite(uint32(f.a.Len()), 0, rootOffsets)
		}
	}
	restorePreFlushSlow := func() {
		// Slow-path-only restore before merging with preFlushGCDone:
		// 1. Reload any stReg values below the arguments (getting relocated GC refs).
		for i, st := range savedBelow {
			if st.kind == stReg {
				if st.typ == mtF64 || st.typ == mtF32 {
					f.a.FLoadDisp(st.reg, SP, f.spillOff(int(savedBelowSlots[i])), st.typ == mtF64)
				} else if st.typ == mtI64 {
					f.ld64(st.reg, SP, f.spillOff(int(savedBelowSlots[i])))
				} else {
					f.ld32(st.reg, SP, f.spillOff(int(savedBelowSlots[i])))
				}
			}
		}
		// 2. Reload any pinned locals that were in registers before preFlushGCDone
		//    and clobbered by the slow path so both paths match the pre-call register state.
		if len(savedLocalStates) == f.nLocals {
			for x := 0; x < f.nLocals; x++ {
				if (savedLocalStates[x] == lsReg || savedLocalStates[x] == lsStackReg) && f.locals[x].state == lsMem {
					if reg, isFloat, ok := f.pinReg(x); ok {
						f.loadLocalReg(x, reg, isFloat)
						f.locals[x].state = savedLocalStates[x]
					}
				}
			}
		}
		// 3. Reload loop-hoisted AllocPtr/AllocLimit if active.
		f.reloadV6HoistedAllocPtr()
	}
	restorePreFlushStack := func() {
		f.v6NullCheckedLocalMask = savedNullChecked
		f.s.head.prev, f.s.head.next = sentinelNodeID, sentinelNodeID
		clear(f.regUser[:])
		clear(f.fregUser[:])
		f.pinned = 0
		f.fpinned = 0
		f.s.rewindPending = f.s.cur != 0
		for _, st := range savedBelow {
			if st.kind == stReg {
				if st.typ == mtF32 || st.typ == mtF64 {
					f.pushFReg(st.reg, st.typ)
				} else {
					e := f.pushReg(st.reg, st.typ)
					e.st.setGCRoot(st.hasGCRoot())
				}
			} else {
				f.pushValue(st)
			}
		}
	}
	if (v6DirectX0 || preFlushGCDone >= 0) && len(ft.Results) == 1 {
		// Slow path only: load WasmRef result into dstReg from [ctrl + hcResults].
		dstReg := X0
		if preFlushGCDone >= 0 {
			dstReg = preFlushDstReg
		}
		fusedPF := v6FusedSet && preFlushGCDone >= 0
		if !fusedPF {
			f.ld64(X11, linMemReg, -int32(offCustomCtx))
			f.syncHostLoad64(dstReg, X11, resultsOffset)
		}
		if gcDone >= 0 {
			f.patchBranch26(gcDone, f.a.Len())
		}
		f.reloadLocalsForClobbers(hostGPClobbers, hostFPClobbers)
		f.derivePinnedGlobals()
		if preFlushGCDone >= 0 {
			restorePreFlushSlow()
			if fusedPF {
				// Load result into pinned local reg AFTER restorePreFlushSlow so the
				// local reload does not clobber the newly allocated WasmRef.
				// Use scratch X16 (never X11, which may hold a reloaded pinned local!).
				f.ld64(X16, linMemReg, -int32(offCustomCtx))
				f.syncHostLoad64(dstReg, X16, resultsOffset)
			}
			if pfColdActive {
				backBranch := f.a.Branch()
				f.v6ColdBuf = f.a.B
				f.clearFrameForward()
				f.fpFrameForwardEnd = 0
				f.a.B = pfMainBuf
				f.recordV6ColdStub(pfStubOff, backBranch, pfResumePC, recordRoots, pfColdRetOff, rootOffsets, pfFloatSiteStart, len(f.scratchState().floatPoolSites))
			} else {
				f.patchBranch26(preFlushGCDone, f.a.Len())
			}
			restorePreFlushStack()
		} else {
			f.reloadV6HoistedAllocPtr()
			f.setDepthTypesWithGCRoots(belowTypes, belowGCRoots)
		}
		if fusedPF {
			f.v6StructSetFused = true
			return nil
		}
		value := f.pushReg(dstReg, mtOf(ft.Results[0]))
		value.st.setGCRoot(f.tracksGCFrameRoots() && arm64GCFrameRefType(f.m, ft.Results[0]))
		return nil
	}
	if gcDone >= 0 {
		f.patchBranch26(gcDone, f.a.Len())
	}
	if notifyDone >= 0 {
		f.patchBranch26(notifyDone, f.a.Len())
	}
	if atomicDone >= 0 {
		f.patchBranch26(atomicDone, f.a.Len())
	}
	if preFlushGCDone >= 0 && len(ft.Results) == 0 {
		f.reloadLocalsForClobbers(hostGPClobbers, hostFPClobbers)
		f.derivePinnedGlobals()
		restorePreFlushSlow()
		if savedStructBase > 0 {
			f.a.AddShifted(X15, gcCageBaseReg, f.locals[savedStructBase-1].reg, 2, false)
		}
		if pfColdActive {
			backBranch := f.a.Branch()
			f.v6ColdBuf = f.a.B
			f.clearFrameForward()
			f.fpFrameForwardEnd = 0
			f.a.B = pfMainBuf
			f.recordV6ColdStub(pfStubOff, backBranch, pfResumePC, recordRoots, pfColdRetOff, rootOffsets, pfFloatSiteStart, len(f.scratchState().floatPoolSites))
		} else {
			f.patchBranch26(preFlushGCDone, f.a.Len())
		}
		restorePreFlushStack()
		if savedStructBase > 0 {
			f.v6StructBaseLocal = savedStructBase
		}
		return nil
	}
	f.reloadV6HoistedAllocPtr()
	f.setDepthTypesWithGCRoots(belowTypes, belowGCRoots)

	// Publish each result immediately so later loads can spill it to the existing
	// operand frame. Pin only the control pointer, never the whole result set.
	// setDepthTypesWithGCRoots clears transient pins, so reserve X11 after it.
	savedPins := f.pinned
	f.pinned = f.pinned.add(X11)
	f.ld64(X11, linMemReg, -int32(offCustomCtx))
	if wide {
		f.a.AddImm64(X11, X11, hcWideBase)
	}
	ctrlSlot = 0
	for _, result := range ft.Results {
		rt := mtOf(result)
		var value *elem
		switch {
		case rt.isV128():
			r := f.allocFReg(0)
			f.syncHostLoadV128(r, X11, resultsOffset+int32(ctrlSlot)*8)
			value = f.pushVReg(r)
		case rt.isFloat():
			tmp := f.allocReg(0)
			f.syncHostLoad64(tmp, X11, resultsOffset+int32(ctrlSlot)*8)
			r := f.allocFReg(0)
			f.a.FmovFromGpr(r, tmp, true)
			f.release(tmp)
			value = f.pushFReg(r, rt)
		default:
			r := f.allocReg(0)
			f.syncHostLoad64(r, X11, resultsOffset+int32(ctrlSlot)*8)
			value = f.pushReg(r, rt)
		}
		value.st.setGCRoot(f.tracksGCFrameRoots() && arm64GCFrameRefType(f.m, result))
		ctrlSlot += rt.stackSlots()
	}
	f.pinned = savedPins
	// A restored local or value-pinned global can occupy X11. Restore these
	// only after the final control-frame load. Their registers remain reserved
	// from result allocation throughout the reconstruction.
	f.reloadLocalsForClobbers(hostGPClobbers, hostFPClobbers)
	if !internalGC {
		f.deriveModuleGlobals()
	}
	f.derivePinnedGlobals()
	// Arbitrary host code can synchronously re-enter this instance and grow its
	// memory. Reload after reconstructing the operand stack so the continuation
	// cannot retain the parked activation's pre-call size.
	f.refreshCachedMemoryBoundAfterExternalCall()
	return nil
}

// HostIndirectThunk returns standalone machine code that logs a deferred host
// event for importIdx and returns. It is entered with the wrapper ABI (X1 =
// linMem, X0 = args buffer), appends (importIdx, first-arg-i32) to the host-call
// log at [linMem-offCustomCtx] exactly like callHost, and returns void, so the
// normal post-invoke replay delivers the event. Emitted per host funcref into
// a per-instance mapping; the same code is instance-independent (it reads the log
// pointer from X1 at run time).
func HostIndirectThunk(importIdx uint32) []byte {
	// Preserve the ordinary encoding; module functions opt into logical MOVs
	// through their policy.
	a := &a64.Asm{DisableLogicalMoveImmediate: true}
	a.Load32(X9, X0, 0)               // X9 = first arg (i32; a harmless slot read for 0-param funcs)
	a.SubImm64(X10, X1, offCustomCtx) // X10 = &host-call log (X1 = linMem in the wrapper ABI)
	a.Load64(X10, X10, 0)
	a.Load32(X11, X10, 0) // count
	a.CmpImm32LSL12(X11, runtime.HostCallLogEntries)
	full := a.Bcond(condAE)
	a.AddShifted(X12, X10, X11, 3, false) // entry = log + count*8
	a.AddImm64(X12, X12, 8)               // + 8 header
	a.MovImm64(X16, uint64(uint32(importIdx)))
	a.Store32(X16, X12, 0)
	a.Store32(X9, X12, 4)   // arg
	a.AddImm32(X11, X11, 1) // count++
	a.Store32(X11, X10, 0)
	a.Ret()
	if !a.PatchBranch19(full, a.Len()) {
		panic("arm64: fixed host thunk branch exceeds instruction range")
	}
	a.SubImm64(X10, X1, offTrapCellPtr)
	a.Load64(X10, X10, 0)
	a.MovImm64(X16, uint64(runtime.TrapHostEventOverflow))
	a.Store32(X16, X10, 0)
	a.SubImm64(X10, X1, offTrapStackReentry)
	a.Load64(X10, X10, 0)
	a.SubImm64(X11, X1, offTrapHandlerPtr)
	a.Load64(LR, X11, 0)
	a.AddImm64(SP, X10, 0)
	a.Ret()
	return a.B
}

// HostIndirectSyncThunk returns standalone machine code for a sync-mode host
// import reached through call_indirect. It is entered with the wrapper ABI
// (X0=args, X3=results, X1=home linMem). Unlike HostIndirectThunk, it must not
// touch the async host log at offCustomCtx; sync-mode instances store the
// host-call control frame there. The thunk marshals raw uint64 wrapper slots into
// the control frame, parks via hostCallStub, then copies result slots back into
// the wrapper results buffer before returning to the wasm caller.
func HostIndirectSyncThunk(importIdx uint32, paramSlots, resultSlots int) []byte {
	return hostIndirectSyncThunk(importIdx, paramSlots, resultSlots, true)
}

// HostIndirectOwnedSyncThunk uses the active caller's control frame so an
// explicitly owned host funcref can be invoked from another same-store instance.
func HostIndirectOwnedSyncThunk(importIdx uint32, paramSlots, resultSlots int) []byte {
	return hostIndirectSyncThunk(importIdx, paramSlots, resultSlots, false)
}

// emitHostThunkTransfers rebases each cursor at the 32 KiB scaled-offset
// boundary. This keeps every LDR/STR encodable without materializing a large
// address for each remaining slot.
func emitHostThunkTransfers(a *a64.Asm, value, loadBase, storeBase Reg, loadOffset, storeOffset uint32, slots int) {
	const offsetWindow = uint32(0x1000 * 8)
	for range slots {
		if loadOffset >= offsetWindow {
			a.AddImm64LSL12(loadBase, loadBase, offsetWindow)
			loadOffset -= offsetWindow
		}
		if storeOffset >= offsetWindow {
			a.AddImm64LSL12(storeBase, storeBase, offsetWindow)
			storeOffset -= offsetWindow
		}
		if !a.Load64(value, loadBase, loadOffset) {
			panic("arm64: host thunk load offset out of range")
		}
		if !a.Store64(value, storeBase, storeOffset) {
			panic("arm64: host thunk store offset out of range")
		}
		loadOffset += 8
		storeOffset += 8
	}
}

func hostIndirectSyncThunk(importIdx uint32, paramSlots, resultSlots int, useHome bool) []byte {
	// Preserve the ordinary encoding; module functions opt into logical MOVs
	// through their policy.
	a := &a64.Asm{DisableLogicalMoveImmediate: true}
	// The host-call round trip preserves only callee-saved registers recorded by
	// hostCallStub. Save the caller's linMemReg (active linMem), the wrapper result
	// pointer, and this thunk's incoming LR across the park/resume; set linMemReg to the
	// funcref's home linMem so the shared hostCallStub reads the correct basedata
	// control cells.
	a.StpPre(linMemReg, X3, SP, -32) // [SP]=linMemReg, [SP+8]=X3, [SP+16]=LR
	a.Store64(LR, SP, 16)
	if useHome {
		a.MovReg64(linMemReg, X1)
	}
	a.SubImm64(X10, linMemReg, offCustomCtx)
	a.Load64(X10, X10, 0) // X10 = sync host-call control frame
	wide := paramSlots > maxSyncHostSlots || resultSlots > maxSyncHostSlots
	argBase := X10
	argOffset := uint32(hcArgs)
	if wide {
		argBase = X11
		argOffset = 0
		a.AddImm64(X11, X10, uint32(hcWideBase+hcWideArgs))
	}
	emitHostThunkTransfers(a, X9, X0, argBase, 0, argOffset, paramSlots)
	a.MovImm64(X16, uint64(uint32(importIdx)))
	a.Store32(X16, X10, hcImportIdx)
	a.MovImm64(X16, uint64(uint32(paramSlots)|uint32(resultSlots)<<16)) // low16 params, high16 results
	a.Store32(X16, X10, hcNArgs)
	a.Load64(X16, X10, hcTrampoline)
	a.Blr(X16)

	// resumeNative returns here with linMemReg restored to the home linMem saved by
	// hostCallStub. Reload the control frame (caller-saved registers were
	// clobbered), restore the result pointer from the saved slot, copy result
	// slots, then restore the caller's original linMemReg (and balance SP) and return.
	a.SubImm64(X10, linMemReg, offCustomCtx)
	a.Load64(X10, X10, 0)
	a.Load64(X3, SP, 8) // reload the wrapper results pointer from the saved slot
	resultBase := X10
	resultOffset := uint32(hcResults)
	if wide {
		resultBase = X11
		resultOffset = 0
		a.Load32(X11, X10, uint32(hcWideBase+4))
		a.AddShifted(X11, X10, X11, 3, false)
		a.AddImm64(X11, X11, uint32(hcWideBase+hcWideArgs))
	}
	emitHostThunkTransfers(a, X9, resultBase, X3, resultOffset, 0, resultSlots)
	a.Load64(LR, SP, 16)
	a.LdpPost(linMemReg, X3, SP, 32) // restore caller linMemReg (X3 reload is harmless), SP += 32
	a.Ret()
	return a.B
}

// Basedata scratch offsets (negative from the linMem base), matching the runtime
// and backend/railshot/arm64: a scratch cell to carry the indirect code pointer
// across the flush, and the indirect-call table descriptor pointer.
const (
	offCustomCtx    = 40 // host-call log pointer / sync host-call control frame
	offSpillRegion  = 48 // 8B scratch
	offStackFence   = 72 // low stack bound for the fence check
	offTablePtr     = 80 // table descriptor pointer
	offMemoryDirPtr = abi.MemoryDirPtrOffset
	// offTrapHandlerPtr (32), offTrapStackReentry (24), and offTrapCellPtr
	// (== abi.TrapCellPtrOffset) are defined in memory.go.
)

// Control-frame field offsets for the synchronous host-call protocol. A
// returning host import needs no async log, so it reuses the customCtx slot
// (offCustomCtx) for its control frame. These MUST match
// src/core/runtime/hostcall_arm64.go (hcSavedSP..hcResults, maxHostArity=64).
const (
	hcTrampoline           = 176 // u64: hostCallStub address (published per-instance by CallWithHost)
	hcImportIdx            = 184 // u32: native -> Go
	hcNArgs                = 188 // u32: low 16 bits = param slots, high 16 bits = result slots
	hcArgs                 = 192 // [64]u64: native -> Go
	hcResults              = 704 // [64]u64: Go -> native (== hcArgs + 64*8)
	hcWideBase             = hcResults + maxSyncHostSlots*8
	hcWideArgs       int32 = 8
	maxSyncHostSlots       = 64 // must match runtime.MaxHostArity / maxHostArity
)

// copyInstanceContext runs only at flushed cross-instance transfer boundaries;
// X8 and X9 are therefore free call-clobbered scratch registers. The GC native
// view lives 280 bytes below linMem, outside STUR's signed 9-bit range, so form
// that destination address explicitly without clobbering the live dispatch
// pointer in X16 or target entry in X17.
func (f *zT1Body) copyInstanceContext(dst, src Reg) {
	// The source descriptor is contiguous. Pair its loads, and pair the two
	// destination runs whose basedata cells are contiguous as well. The register
	// order in the first STP is reversed because basedata grows toward lower
	// addresses from dst.
	f.ld64(X9, src, 0)
	f.st64(dst, -offCustomCtx, X9)
	f.a.LdpOffset(X8, X9, src, 8)
	f.a.StpOffset(X9, X8, dst, -int32(offFuncRefDescPtr))
	f.a.LdpOffset(X8, X9, src, 24)
	f.a.StpOffset(X8, X9, dst, -int32(offPassiveElemPtr))
	f.a.LdpOffset(X8, X9, src, 40)
	f.st64(dst, -int32(offPassiveDataPtr), X8)
	f.st64(dst, -int32(offTableDirPtr), X9)
	f.a.LdpOffset(X8, X9, src, 56)
	f.st64(dst, -int32(offMemoryDirPtr), X8)
	f.st64(dst, -int32(offImportDispatchPtr), X9)
	// Exception tag identities follow the callee instance, not shared Memory.
	// This cell is immediately outside the wrapper tail bank so context and all
	// staged arguments remain valid together during wrapper entry.
	f.ld64(X9, src, runtime.InstanceContextEHTagDirOffset)
	f.st64(dst, -int32(abi.EHTagDirPtrOffset), X9)
	f.ld64(X9, src, runtime.InstanceContextGCNativeViewOffset)
	f.a.SubImm64(X8, dst, uint32(abi.GCNativeViewPtrOffset))
	f.a.Store64(X9, X8, 0)
}

// A bound ordinary Go thunk can use its known control-frame ABI directly.
// The instance's tagged dispatch word proves this is not a same-context Wasm
// target. Both alternatives join with canonical operands and homed locals.
func (f *zT1Body) emitDynamicHostOrCrossInstance(b ImportBinding, ft *wasm.CompType) error {
	if !b.Dynamic || !f.dynamicHostFast || f.gcFrameRoots != nil && f.gcFrameRoots.Candidate || funcTypeSlots(ft.Params) > maxSyncHostSlots || funcTypeSlots(ft.Results) > maxSyncHostSlots {
		return f.emitCrossInstanceCall(b, ft)
	}
	for _, typ := range ft.Params {
		if typ.Kind() != wasm.ValNum || mtOf(typ) == mtV128 {
			return f.emitCrossInstanceCall(b, ft)
		}
	}
	for _, typ := range ft.Results {
		if typ.Kind() != wasm.ValNum || mtOf(typ) == mtV128 {
			return f.emitCrossInstanceCall(b, ft)
		}
	}
	roots := f.rootsBottomToTop()
	types := append([]machineType(nil), f.logicalTypes(roots)...)
	rootFlags := f.gcRootFlags(roots)
	if f.emitGuardedNativeImportCall(ft, roots, types) {
		f.stats.call(callKindImportDispatch)
		return nil
	}
	f.flush()

	locals := append([]localDef(nil), f.locals...)
	if b.ImportIndex > uint32((1<<31-1-runtime.ImportDispatchCallerContextOffset)/runtime.ImportDispatchEntryBytes) {
		return fmt.Errorf("import dispatch index overflows displacement")
	}
	disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
	f.loadImportDispatchBase(X16)
	f.ld64(X12, X16, disp+runtime.ImportDispatchCallerContextOffset)
	nativeEarly := f.nativeLeafContextShortcut(b, ft, false) && f.m.ImportedFuncCount() > 1 && f.m.GlobalCount() == 0 && f.usesCalls && !f.pinnedLocalMask.has(X16) && !f.pinnedLocalMask.has(X17)
	nativeBranch := -1
	if nativeEarly {
		f.a.AndImm64(X17, X12, runtime.ImportDispatchCallerNativeLeafTag)
		nativeBranch = f.a.Cbnz64(X17)
	}
	f.a.AndImm64(X12, X12, runtime.ImportDispatchCallerGoHostTag)
	slow := f.a.Cbz64(X12)
	if err := f.callHostSync(int(b.ImportIndex), ft); err != nil {
		return err
	}
	if f.preserveNativeImportLocals(f.nativeLeafContextShortcut(b, ft, false)) {
		var saved packedLocStates
		for m := f.pinSlotMask; m != 0; m &= m - 1 {
			slot := bits.TrailingZeros64(m)
			x := int(f.pinnedLocals[slot])
			saved.set(slot, locals[x].state)
		}
		f.restoreNativeLeafPreservedLocals(saved)
	}
	f.flush()
	resultTypes := append([]machineType(nil), f.logicalTypes(f.rootsBottomToTop())...)
	resultFlags := f.gcRootFlags(f.rootsBottomToTop())
	fastLocals := append([]localDef(nil), f.locals...)
	done := f.a.Branch()
	f.patchBranch19(slow, f.a.Len())
	copy(f.locals, locals)
	f.setDepthTypesWithGCRoots(types, rootFlags)
	if err := f.emitCrossInstanceCall(b, ft); err != nil {
		return err
	}
	f.flush()
	for i := range f.locals {
		state := fastLocals[i].state
		if f.locals[i].state == state {
			continue
		}
		reg, fp, ok := f.pinReg(i)
		if !ok || state != lsReg && state != lsStackReg {
			return fmt.Errorf("direct Go import local-state join differs at local %d", i)
		}
		// The cold cross-instance branch published every local before its
		// arbitrary callee. Reconstruct only the register states retained by the
		// direct host branch so the join does not add work to the hot path.
		f.loadLocalReg(i, reg, fp)
		f.locals[i].state = state
	}
	if nativeBranch >= 0 {
		crossDone := f.a.Branch()
		f.patchBranch19(nativeBranch, f.a.Len())
		copy(f.locals, locals)
		f.setDepthTypesWithGCRoots(types, rootFlags)
		// This branch is an already-verified native leaf. Load its target
		// before local stores and large SP-address calculations use X16.
		target := X17
		if f.cacheNativeImportTarget {
			target = X24
		} else {
			f.ld64(X17, X16, disp+runtime.ImportDispatchCodePtrOffset)
		}
		f.spillLocalsForClobbers((1<<18)-1, 0)
		argSlot := slotsOfTypes(types[:len(types)-len(ft.Params)])
		f.ld32(X0, SP, f.spillOff(argSlot))
		if len(ft.Params) == 2 {
			f.ld32(X1, SP, f.spillOff(argSlot+1))
		}
		if !f.cacheNativeImportTarget {
			f.a.AddImm64(X17, X17, runtime.NativeScalarLeafRegisterEntryOffset)
		}
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		f.stats.call(callKindImportDispatch)
		f.a.Blr(target)
		f.st64(SP, f.spillOff(argSlot), X0)
		for i := range f.locals {
			if f.locals[i].state != fastLocals[i].state {
				return fmt.Errorf("native import local-state join differs at local %d", i)
			}
		}
		f.patchBranch26(crossDone, f.a.Len())
	}
	f.patchBranch26(done, f.a.Len())
	f.setDepthTypesWithGCRoots(resultTypes, resultFlags)
	return nil
}

// emitGuardedNativeImportCall is reachable only inside the entry-guarded body.
// Its immutable native tag excludes Go/foreign dispatch for every import alias.
// This emitter canonicalizes older values; native leaves preserve their pins.
func (f *zT1Body) emitGuardedNativeImportCall(ft *wasm.CompType, roots []nodeID, types []machineType) bool {
	if !f.cacheNativeImportTarget || f.sc == nil || !f.sc.nativeImportFast {
		return false
	}
	p := len(ft.Params)
	argSlot := slotsOfTypes(types[:len(types)-p])
	directArg := f.threadedMemory0 && p == 1 && f.pinned == 0 && len(f.intervalLast) == 0 && f.pinnedLocalMask&((1<<18)-1) == 0 && f.nativeSharedArgPrefixSafe(roots) && os.Getenv("WAGO_ARM64_SHARED_IMPORT_ARG_REG") != "0"
	var arg Reg
	var owned bool
	savedPinned := f.pinned
	if directArg {
		arg, owned = f.materializeRead(f.popValue())
		f.pinned = f.pinned.add(arg)
	}
	f.flush()
	f.spillLocalsForClobbers((1<<18)-1, 0)
	if directArg {
		f.a.MovReg32(X0, arg)
		f.pinned = savedPinned
		if owned {
			f.release(arg)
		}
		f.stats.peep("shared-native-register-argument")
	} else {
		f.ld32(X0, SP, f.spillOff(argSlot))
		if p == 2 {
			f.ld32(X1, SP, f.spillOff(argSlot+1))
		}
	}
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	f.a.Blr(X24)
	if f.threadedMemory0 && os.Getenv("WAGO_ARM64_SHARED_IMPORT_RESULT_REG") != "0" {
		// The guarded native body cannot enter Go; X0 is the live i32 result.
		f.setDepthTypesWithGCRoots(types[:len(types)-p], nil)
		f.pushReg(X0, mtI32)
		f.stats.peep("shared-native-register-result")
	} else {
		if need := argSlot + 1; need > f.maxSpill {
			f.maxSpill = need
		}
		f.st64(SP, f.spillOff(argSlot), X0)
		f.setDepthTypesWithGCRoots(append(types[:len(types)-p], mtI32), nil)
	}
	return true
}

func (f *zT1Body) nativeLeafContextShortcut(b ImportBinding, ft *wasm.CompType, recordRoots bool) bool {
	p := len(ft.Params)
	contextShortcut := len(f.m.Imports) > 1 || len(f.m.Memories) > 0 || len(f.m.Globals) > 0 || len(f.m.Tables) > 0
	return contextShortcut && b.Dynamic && !recordRoots && p >= 1 && p <= 2 && len(ft.Results) == 1 && ft.Results[0] == wasm.I32 && ft.Params[0] == wasm.I32 && (p == 1 || ft.Params[1] == wasm.I32)
}

func (f *zT1Body) restoreNativeLeafPreservedLocals(saved packedLocStates) {
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		d := f.locals[x]
		if !d.isFloat && d.reg < 18 {
			continue
		}
		st := saved.get(slot)
		if st == lsReg || st == lsStackReg {
			f.loadLocalReg(x, d.reg, d.isFloat)
		}
		f.locals[x].state = st
	}
}

// emitCrossInstanceCall lowers a call to an imported function that is bound to
// another instance's function (cross-instance linking). Unlike a host import
// (which logs and returns void), this is a real native call into the callee
// instance, staying on the same foreign stack. The callee's offset-0 entry
// re-establishes ITS module context from X1=linMem (linMemReg, memSize X27, module
// globals X23-X25), so the caller's whole-module-invariant registers are
// preserved across the call by STP/LDP; the three per-execution control words
// (trap re-entry, stack fence, trap cell) are copied caller→callee so a trap in
// the callee unwinds to this execution's enterNative. Production code loads the
// callee entry, home memory, and target/caller contexts from the import dispatch
// cell; the immediate form remains only for focused backend callers.
func (f *zT1Body) emitCrossInstanceCall(b ImportBinding, ft *wasm.CompType) error {
	var rootOffsets []uint32
	var recordRoots bool
	if buildfeatures.GC != 0 {
		rootOffsets, recordRoots = f.prepareGCFrameCallsite(len(ft.Params))
		defer func() { f.gcCallDeadRefMask = 0 }()
	}
	kind := callKindCrossInstance
	if b.Dynamic {
		kind = callKindImportDispatch
	}
	f.stats.call(kind)
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	d := len(roots)
	types := f.scratchState().tmpTypes[:0]
	slotOf := f.scratchState().tmpStackSlots[:0]
	slotTop := 0
	for _, id := range roots {
		root := f.s.node(id)
		typ := root.st.typ
		if root.elemKind() == ekDeferred && root.st.typ != mtNone {
			typ = root.st.typ
		}
		types = append(types, typ)
		slotOf = append(slotOf, uint32(slotTop))
		slotTop += typ.stackSlots()
	}
	f.scratchState().tmpTypes = types
	f.scratchState().tmpStackSlots = slotOf
	belowTypes := f.scratchState().tmpTypes2[:0]
	if cap(belowTypes) < d-p {
		belowTypes = make([]machineType, 0, d-p)
	}
	belowTypes = append(belowTypes, types[:d-p]...)
	f.scratchState().tmpTypes2 = belowTypes
	belowGCRoots := f.gcFramePrefixRoots(roots, d-p)
	resultSlot := slotTop
	resultSlots := funcTypeSlots(ft.Results)

	if f.emitGuardedNativeImportCall(ft, roots, types) {
		return nil
	}
	f.flush()
	f.storePinnedGlobals(false) // value-pinned globals → cells (reloaded after; callee can't touch B's cells)

	if need := resultSlot + resultSlots; need > f.maxSpill {
		f.maxSpill = need
	}
	argOff := f.spillOff(resultSlot) // p==0: unused, but a valid in-frame address
	if p > 0 {
		argOff = f.spillOff(int(slotOf[d-p]))
	}
	nativeCandidate := f.nativeLeafContextShortcut(b, ft, recordRoots)
	var nativeLocals packedLocStates
	// Import aliases and proven fixed shared loops preserve native callee-saved
	// pins. Every dynamic alternative joins with this same saved local state.
	preserveNativeLocals := f.preserveNativeImportLocals(nativeCandidate)
	if preserveNativeLocals {
		// Native leaf validation excludes every FP instruction and GP registers
		// X18 and above. Home only the local pins its wrapper can overwrite.
		f.spillLocalsForClobbers((1<<18)-1, 0)
		nativeLocals, _ = f.snapshotLocalStates()
	} else {
		f.spillLocalsForClobbers(^regMask(0), ^regMask(0))
	}
	f.storeModuleGlobals(X9) // cross-instance boundary: shared globals must be cell-coherent

	// Only a runtime-verified native leaf may bypass context publication. Its
	// wrapper ABI and caller-clobbered register set stay unchanged. Operands
	// are homed above; proven preserved local pins can remain in registers.
	nativeLeaf := -1
	goDirect := -1
	directSharedGo := f.opt(optDirectGoHostImport) && f.cacheImportDispatch && f.threadedMemory0 && f.m.ImportedFuncCount() == 1 && !recordRoots && len(ft.Params) == 1 && ft.Params[0] == wasm.I32 && len(ft.Results) == 1 && ft.Results[0] == wasm.I32 && os.Getenv("WAGO_ARM64_FIXED_SHARED_GOCALL") != "0"
	// A single-import resource-free module retains its lean existing wrapper
	// route: the extra dispatch branch regresses short dependent callback loops.
	// Stateful modules and import aliases amortize this branch against context
	// publication, while keeping the same native-leaf contract.
	if nativeCandidate {
		disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
		f.loadImportDispatchBase(X16)
		f.ld64(X12, X16, disp+runtime.ImportDispatchCallerContextOffset)
		if directSharedGo {
			f.a.AndImm64(X17, X12, runtime.ImportDispatchCallerNativeLeafTag)
			nativeLeaf = f.a.Cbnz64(X17)
			f.a.AndImm64(X12, X12, runtime.ImportDispatchCallerGoHostTag)
			goDirect = f.a.Cbnz64(X12)
		} else {
			f.a.AndImm64(X12, X12, runtime.ImportDispatchCallerNativeLeafTag)
			nativeLeaf = f.a.Cbnz64(X12)
		}
	}
	// Only wrapper calls need buffer pointers. The native register branch
	// skips this setup and loads its canonical i32 arguments directly.
	f.a.LeaSP(X0, argOff)
	f.a.LeaSP(X3, f.spillOff(resultSlot))
	if preserveNativeLocals {
		f.spillLocalsForClobbers(^regMask(0), ^regMask(0))
	}

	// Preserve the caller's module-invariant registers (linMemReg=linMem, X27=memSize,
	// X23-X25=module globals), and X22=the active EH record (3 STP pairs =
	// 48 bytes, so SP stays 16-aligned). An exception-enabled callee inherits X22;
	// a non-EH callee may use it as a local pin, so restore it on normal return.
	f.a.StpPre(linMemReg, X24, SP, -16)
	f.a.StpPre(X25, X23, SP, -16)
	f.a.StpPre(X27, ehReg, SP, -16)

	sameContext := -1
	if b.Dynamic {
		if b.ImportIndex > uint32((1<<31-1-runtime.ImportDispatchCallerContextOffset)/runtime.ImportDispatchEntryBytes) {
			return fmt.Errorf("import dispatch index %d overflows displacement", b.ImportIndex)
		}
		disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
		f.loadImportDispatchBase(X16)
		f.ld64(X1, X16, disp+runtime.ImportDispatchHomeLinMemOffset)     // wrapper-ABI arg 1
		f.ld64(X10, X16, disp+runtime.ImportDispatchTargetContextOffset) // target context
		f.ld64(X17, X16, disp+runtime.ImportDispatchCodePtrOffset)       // wrapper entry
		f.ld64(X12, X16, disp+runtime.ImportDispatchCallerContextOffset)
		f.a.AndImm64(X12, X12, ^runtime.ImportDispatchCallerTagMask)
		// Ordinary host imports target this exact instance context. Its basedata
		// is already installed, so publish neither a context image nor identical
		// trap words. Equal linear memory alone is insufficient for aliased
		// instances: their context identities must also match.
		f.cmpRR(X1, linMemReg, true)
		differentHome := f.a.Bcond(condNE)
		f.cmpRR(X10, X12, true)
		differentContext := f.a.Bcond(condNE)
		f.a.StpPre(ZR, X17, SP, -16) // zero caller context means no switch occurred
		sameContext = f.a.Branch()
		f.patchBranch19(differentHome, f.a.Len())
		f.patchBranch19(differentContext, f.a.Len())
		f.copyInstanceContext(X1, X10)
		f.a.StpPre(X12, X17, SP, -16)
		// The forward branch skips the per-execution control-word copies below.

	} else {
		f.a.MovImm64(X1, b.CalleeLinMem) // callee linMem base (wrapper-ABI arg 1)
	}
	// Copy the per-execution control words caller(linMemReg)→callee(X1).
	f.ld64(X9, linMemReg, -int32(offTrapHandlerPtr))
	f.st64(X1, -int32(offTrapHandlerPtr), X9)
	f.ld64(X9, linMemReg, -int32(offTrapStackReentry))
	f.st64(X1, -int32(offTrapStackReentry), X9)
	f.ld64(X9, linMemReg, -int32(offStackFence))
	f.st64(X1, -int32(offStackFence), X9)
	f.ld64(X9, linMemReg, -int32(offTrapCellPtr))
	f.st64(X1, -int32(offTrapCellPtr), X9)

	if sameContext >= 0 {
		f.patchBranch26(sameContext, f.a.Len())
	}

	if b.Dynamic {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		f.a.Blr(X17)
	} else {
		f.a.MovImm64(X9, b.CalleeEntry)
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		f.a.Blr(X9)
	}
	if recordRoots {
		stackAdjust := uint32(48)
		if b.Dynamic {
			stackAdjust = 64
		}
		f.gcFrameRoots.RecordCallsite(uint32(f.a.Len()), stackAdjust, rootOffsets)
	}

	if b.Dynamic {
		f.a.LdpPost(X16, X17, SP, 16) // caller context + saved target
	}
	f.a.LdpPost(X27, ehReg, SP, 16)
	f.a.LdpPost(X25, X23, SP, 16)
	f.a.LdpPost(linMemReg, X24, SP, 16)
	if b.Dynamic {
		unchanged := f.a.Cbz64(X16)
		f.copyInstanceContext(linMemReg, X16)
		f.patchBranch19(unchanged, f.a.Len())
	}
	// A dynamic target may be arbitrary host code that synchronously re-enters
	// this caller and grows its memory. Reload from the restored caller context
	// before its continuation resumes.
	f.refreshCachedMemoryBoundAfterExternalCall()
	if preserveNativeLocals {
		// The ordinary branch may clobber every pin. Restore its original
		// register state before joining the native branch, where those values
		// never left their registers. Dirty slots remain conservatively dirty.
		f.restoreNativeLeafPreservedLocals(nativeLocals)
	}
	if nativeLeaf >= 0 {
		done := f.a.Branch()
		goDone := -1
		if goDirect >= 0 {
			f.patchBranch19(goDirect, f.a.Len())
			// The host bridge already saves these integer pins. FP pins and
			// registers outside its saved bank use the normal local homes.
			homePins := preserveNativeLocals && (f.pinnedLocalMask&^hostCallPreservedGP != 0 || f.fpinnedLocalMask != 0)
			if homePins {
				f.spillLocalsForCall()
			}
			// The fixed shared import-only proof excludes helper/foreign guest
			// calls and GC roots. The runtime Go-host tag selects ordinary
			// rooted Go dispatch, with unchanged parked ownership and traps.
			f.ld64(X11, linMemReg, -int32(offCustomCtx))
			f.ld32(X9, SP, argOff)
			f.syncHostStore64(X11, hcArgs, X9)
			// The bridge validates the index and both slot counts as one word.
			const slots = 1 | 1<<16
			f.a.MovImm64(X16, uint64(b.ImportIndex)|uint64(slots)<<32)
			f.st64(X11, hcImportIdx, X16)
			f.ld64(X16, X11, hcTrampoline)
			if regallocCheckEnabled {
				f.checkCallClobber()
			}
			f.a.Blr(X16)
			f.ld64(X11, linMemReg, -int32(offCustomCtx))
			f.syncHostLoad64(X9, X11, hcResults)
			f.st64(SP, f.spillOff(resultSlot), X9)
			// The bridge preserves X27. A fixed shared memory retains its
			// backing and size even if the Go callback re-enters the guest.
			if memory, ok := f.m.MemoryType(0); !ok || !memory.Limits.HasMax || memory.Limits.Min != memory.Limits.Max {
				f.refreshCachedMemoryBoundAfterExternalCall()
			}
			if homePins {
				f.restoreNativeLeafPreservedLocals(nativeLocals)
			}
			f.stats.peep("fixed-shared-direct-go")
			goDone = f.a.Branch()
		}
		f.patchBranch19(nativeLeaf, f.a.Len())
		// Reload the cell target after the tag test. Native leaves keep this
		// instance's basedata and cached memory bound intact.
		disp := int32(b.ImportIndex * runtime.ImportDispatchEntryBytes)
		f.ld64(X17, X16, disp+runtime.ImportDispatchCodePtrOffset)
		f.ld32(X0, SP, argOff)
		if p == 2 {
			f.ld32(X1, SP, argOff+8)
		}
		f.a.AddImm64(X17, X17, runtime.NativeScalarLeafRegisterEntryOffset)
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		f.a.Blr(X17)
		f.st64(SP, f.spillOff(resultSlot), X0)
		f.patchBranch26(done, f.a.Len())
		if goDone >= 0 {
			f.patchBranch26(goDone, f.a.Len())
		}
	}

	f.reloadLocalsForCall() // non-STACK_REG model only
	f.deriveModuleGlobals() // cross-instance callee may have written shared global cells
	f.derivePinnedGlobals() // reload value-pinned globals from B's cells

	// Pop the arguments and publish the wrapper results without imposing a
	// physical-register arity limit.
	f.finishWrapperResultsWithRoots(belowTypes, belowGCRoots, resultSlot, ft.Results)
	return nil
}

// consumeGCFrameCallsite advances the source-level call-liveness stream for a
// local call removed by inlining. The splice is a leaf and cannot suspend, so it
// needs no native return-PC map, but later real calls must still use their own
// source call masks.
func (f *zT1Body) consumeGCFrameCallsite() {
	plan := f.gcFrameRoots
	if plan == nil || !plan.Candidate {
		return
	}
	if f.gcCallsiteIndex >= plan.CallMaskCount() {
		plan.Exact = false
		return
	}
	f.gcCallsiteIndex++
}

// emitMixedRegisterCall uses the register ABI for signatures containing floats.
// GP and FP arguments are staged independently as parallel moves, so values that
// are already resident in registers do not round-trip through canonical slots.
func (f *zT1Body) emitMixedRegisterCall(localIdx int, ft *wasm.CompType) {
	f.emitMixedRegisterCallVia(localIdx, regNone, ft)
}

// When every overlapping source is a complete prefix root at or below its own
// destination, copy backwards directly to canonical homes. Each write then lies
// above all earlier sources; no temporary spill range or second copy is needed.
func (f *zT1Body) canonicalizeFlushSpills(slot int, roots []nodeID) {
	limit := slot
	for i := len(roots) - 1; i >= 0; i-- {
		root := f.s.node(roots[i])
		width := rootMachineType(root).stackSlots()
		slot -= width
		if root.elemKind() != ekValue || root.st.kind != stSlot {
			continue
		}
		from := root.st.slotIndex()
		if from >= limit || from == slot {
			continue
		}
		// Copy both halves backwards when a vector overlaps its new home.
		for j := width - 1; j >= 0; j-- {
			f.ld64(X16, SP, f.spillOff(from+j))
			f.st64(SP, f.spillOff(slot+j), X16)
		}
		root.st.aux = uint32(slot)
	}
}

func (f *zT1Body) emitMixedRegisterCallVia(localIdx int, indirect Reg, ft *wasm.CompType) uint32 {
	f.v6StructBaseLocal = 0
	f.v6LastRefTestX15 = false
	if indirect != regNone {
		// GP argument staging owns X0-X7. Preserve a descriptor target selected in
		// that bank before parallel moves and deferred loads overwrite it.
		f.a.MovReg64(X17, indirect)
		indirect = X17
	}
	p, rN := len(ft.Params), len(ft.Results)
	allRoots := f.rootsBottomToTop()
	d := len(allRoots)
	allTypes := f.logicalTypes(allRoots)
	belowTypes := append(f.scratchState().tmpTypes2[:0], allTypes[:d-p]...)
	f.scratchState().tmpTypes2 = belowTypes
	// Existing and new spills must stay above slots written by flushBelow.
	oldSpillFloor := f.spillFloor
	belowSlots := 0
	for _, typ := range belowTypes {
		belowSlots += typ.stackSlots()
	}
	if belowSlots > f.spillFloor {
		f.spillFloor = belowSlots
	}
	belowGCRoots := f.gcFramePrefixRoots(allRoots, d-p)

	f.storePinnedGlobals(false) // spill value-pinned globals to their cells before the call
	// Materializing arguments preserves these roots and does not reuse tmpRoots.
	argRoots := allRoots[d-p:]
	type deferredMixedArg struct {
		root   nodeID
		target Reg
		float  bool
	}
	var gpBuf, fpBuf [8]regMove
	var deferredBuf [16]deferredMixedArg
	gpMoves, fpMoves := gpBuf[:0], fpBuf[:0]
	deferred := deferredBuf[:0]
	var gpPinnedArgs, fpPinnedArgs regMask
	var gpArgResMask, fpArgResMask regMask
	gp, fp := 0, 0
	for i, t := range ft.Params {
		mt := mtOf(t)
		root := f.s.node(argRoots[i])
		if mt.isFloat() {
			target := fpArgRegs[fp]
			fpArgResMask = fpArgResMask.add(target)
			if root.elemKind() == ekValue && (root.st.kind == stLocalReg || root.st.kind == stGlobReg) {
				// Borrow pinned float local/global directly into the parallel move
				// without copying into a temporary V register (pin until moves emit).
				f.fpinned = f.fpinned.add(root.st.reg)
				fpPinnedArgs = fpPinnedArgs.add(root.st.reg)
				fpMoves = append(fpMoves, regMove{dst: target, src: root.st.reg})
				f.stats.peep("mixed-call-reg-arg")
			} else if root.isDeferred() || (root.elemKind() == ekValue && (root.st.kind == stReg || root.st.kind == stMemRef)) {
				reg := f.materializeF(root)
				// Keep one V register for later arguments and the below-call flush.
				// Reload overflow arguments after the parallel register moves.
				if uint32(f.blockedFRegs(maskOf(reg))) == ^uint32(0) {
					f.spillF(root)
					deferred = append(deferred, deferredMixedArg{target: target, root: argRoots[i], float: true})
				} else {
					f.fpinned = f.fpinned.add(reg)
					fpPinnedArgs = fpPinnedArgs.add(reg)
					fpMoves = append(fpMoves, regMove{dst: target, src: reg})
					f.stats.peep("mixed-call-reg-arg")
				}
			} else {
				deferred = append(deferred, deferredMixedArg{target: target, root: argRoots[i], float: true})
			}
			fp++
		} else {
			target := intArgRegs[gp]
			gpArgResMask = gpArgResMask.add(target)
			if root.elemKind() == ekValue && (root.st.kind == stLocalReg || root.st.kind == stGlobReg) {
				// Borrow pinned GP local/global directly into the parallel move
				// without copying into a temporary GP register (pin until moves emit).
				f.pinned = f.pinned.add(root.st.reg)
				gpPinnedArgs = gpPinnedArgs.add(root.st.reg)
				gpMoves = append(gpMoves, regMove{dst: target, src: root.st.reg})
				f.stats.peep("mixed-call-reg-arg")
			} else if root.isDeferred() || (root.elemKind() == ekValue && (root.st.kind == stReg || root.st.kind == stMemRef)) {
				reg := f.materialize(root)
				f.pinned = f.pinned.add(reg)
				gpPinnedArgs = gpPinnedArgs.add(reg)
				gpMoves = append(gpMoves, regMove{dst: target, src: reg})
				f.stats.peep("mixed-call-reg-arg")
			} else {
				deferred = append(deferred, deferredMixedArg{target: target, root: argRoots[i]})
			}
			gp++
		}
	}
	{
		gpRes, fpRes := 0, 0
		for _, rt := range ft.Results {
			if isFloatValType(rt) {
				if fpRes < len(fpArgRegs) {
					fpArgResMask = fpArgResMask.add(fpArgRegs[fpRes])
					fpRes++
				}
			} else {
				if gpRes < len(intArgRegs) {
					gpArgResMask = gpArgResMask.add(intArgRegs[gpRes])
					gpRes++
				}
			}
		}
	}
	var skipBelowMask uint64
	var preservedBelow [8]storage
	if p > 0 {
		if !f.tracksGCFrameRoots() && f.ehTryDepth == 0 {
			nBelow := d - p
			if nBelow > len(preservedBelow) {
				nBelow = len(preservedBelow)
			}
			for i := 0; i < nBelow; i++ {
				br := f.s.node(allRoots[i])
				if br.elemKind() != ekValue {
					continue
				}
				if br.st.kind == stConst && br.st.typ != mtV128 {
					skipBelowMask |= uint64(1) << uint(i)
					preservedBelow[i] = br.st
					continue
				}
				if br.st.kind == stLocalReg && br.st.typ != mtV128 {
					locIdx := int(br.st.aux)
					if locIdx < len(f.locals) && !(f.tracksGCFrameRoots() && f.gcFrameRoots.TracksLocal(uint32(locIdx))) {
						d := f.locals[locIdx]
						preserved := f.calleeSavedABI && f.isCalleeSavedLocalIndex(locIdx)
						if !preserved && localIdx >= 0 && localIdx < len(f.calleeClobbers) && f.calleeClobbers[localIdx].Valid && d.reg != regNone {
							if d.isFloat {
								preserved = !regMask(f.calleeClobbers[localIdx].FP).has(d.reg) && !fpArgResMask.has(d.reg)
							} else {
								preserved = !regMask(f.calleeClobbers[localIdx].GP).has(d.reg) && !gpArgResMask.has(d.reg)
							}
						}
						if preserved {
							skipBelowMask |= uint64(1) << uint(i)
							preservedBelow[i] = br.st
						}
					}
				}
			}
		}
		f.stats.addCallFlush()
		f.flushBelowSkipping(f.s.node(argRoots[0]), skipBelowMask)
	} else {
		f.stageFlushSpills(belowSlots, allRoots[:d-p])
		f.stats.addCallFlush()
		f.flush()
	}
	// Save dirty locals before register moves or deferred local-home loads.
	reloadGP, reloadFP := ^regMask(0), ^regMask(0)
	if f.calleeSavedABI {
		reloadGP &^= f.calleeSavedGPMask
		reloadFP &^= f.calleeSavedFPMask
	}
	if localIdx >= 0 && localIdx < len(f.calleeClobbers) && f.calleeClobbers[localIdx].Valid {
		f.publishCalleeSavedLocalsForEH()
		gpClobbers := regMask(f.calleeClobbers[localIdx].GP) | gpArgResMask
		fpClobbers := regMask(f.calleeClobbers[localIdx].FP) | fpArgResMask
		if f.calleeSavedABI {
			gpClobbers &^= f.calleeSavedGPMask
			fpClobbers &^= f.calleeSavedFPMask
		}
		reloadGP, reloadFP = gpClobbers, fpClobbers
		f.spillLocalsForClobbers(gpClobbers, fpClobbers)
		f.stats.peep("call-wave-clobber-mask")
	} else if localIdx >= 0 && f.directCalleePreservesFP(localIdx) {
		f.publishCalleeSavedLocalsForEH()
		gpClobbers := ^regMask(0)
		if f.calleeSavedABI {
			gpClobbers &^= f.calleeSavedGPMask
		}
		reloadGP, reloadFP = gpClobbers, regMask(0xff)|fpArgResMask
		f.spillLocalsForClobbers(reloadGP, reloadFP)
		f.stats.peep("call-preserve-fp-pins")
	} else {
		f.spillLocalsForCall()
	}
	f.pinned = f.pinned &^ gpPinnedArgs
	var checkGPMoves func()
	if regallocCheckEnabled {
		checkGPMoves = f.checkBeginRegMoves(gpMoves, false)
		defer checkGPMoves()
	}
	gpSwapChains := f.emitGPParallelMoves(gpMoves)
	if regallocCheckEnabled {
		checkGPMoves()
	}
	f.stats.peepN("machine-swap-chain", gpSwapChains)
	f.fpinned = f.fpinned &^ fpPinnedArgs
	fpSwapSlot := -1
	var checkFPMoves func()
	if regallocCheckEnabled {
		checkFPMoves = f.checkBeginRegMoves(fpMoves, true)
		defer checkFPMoves()
	}
	fpSwapChains := resolveRegMovesWindow(fpMoves,
		func(dst, src Reg) { f.a.FmovReg(dst, src, true) },
		func(x, y Reg) {
			if fpSwapSlot < 0 {
				fpSwapSlot = f.allocSpillSlot()
			}
			off := f.spillOff(fpSwapSlot)
			f.fst(SP, off, x, true)
			f.a.FmovReg(x, y, true)
			f.fld(y, SP, off, true)
		},
		func(a, b, c Reg) {
			if fpSwapSlot < 0 {
				fpSwapSlot = f.allocSpillSlot()
			}
			off := f.spillOff(fpSwapSlot)
			f.fst(SP, off, a, true)
			f.a.FmovReg(a, b, true)
			f.a.FmovReg(b, c, true)
			f.fld(c, SP, off, true)
		})
	if regallocCheckEnabled {
		checkFPMoves()
	}
	f.stats.peepN("machine-swap-chain", fpSwapChains)
	for _, da := range deferred {
		root := f.s.node(da.root)
		if da.float {
			switch root.st.kind {
			case stConst:
				if root.st.typ == mtF64 {
					f.a.MovImm64(X16, uint64(root.st.cval))
					f.a.FmovFromGpr(da.target, X16, true)
				} else {
					f.a.MovImm32(X16, int32(uint32(root.st.cval)))
					f.a.FmovFromGpr(da.target, X16, false)
				}
			case stSlot:
				// Scalar FP operand spill slots are eight bytes, including f32.
				f.fld(da.target, SP, f.spillOff(root.st.slotIndex()), true)
			case stLocalRef, stLocalReg:
				f.fld(da.target, SP, f.localOff(root.st.index()), root.st.typ == mtF64)
			}
			continue
		}
		switch root.st.kind {
		case stConst:
			f.loadConst(da.target, root.st)
		case stSlot:
			f.ld64(da.target, SP, f.spillOff(root.st.slotIndex()))
		case stLocalRef:
			f.ld64(da.target, SP, f.localOff(root.st.index()))
		}
	}
	f.setDepthTypesWithGCRoots(belowTypes, belowGCRoots)
	if skipBelowMask != 0 {
		i := 0
		for e := f.s.next(f.s.head); e != f.s.head && i < len(preservedBelow); e = f.s.next(e) {
			if skipBelowMask&(uint64(1)<<uint(i)) != 0 {
				e.st = preservedBelow[i]
			}
			i++
		}
	}
	// Standalone emitter fixtures can omit a physical caller frame record.
	lrSlot := -1
	if !f.makesCalls {
		lrSlot = f.allocSpillSlot()
		f.st64(SP, f.spillOff(lrSlot), LR)
	}
	f.spillFloor = oldSpillFloor

	var returnOffset uint32
	if localIdx >= 0 {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		site := f.a.Bl()
		f.relocs = append(f.relocs, f.newCallReloc(site, localIdx, true))
		returnOffset = uint32(site + 4)
	} else {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		f.a.Blr(indirect)
		returnOffset = uint32(f.a.Len())
	}
	mixedPair := preparedDirectFloatSupported && rN == 2 && isFloatValType(ft.Results[0]) != isFloatValType(ft.Results[1])
	mixedIntReg := regNone
	if mixedPair {
		mixedIntReg = f.allocReg(maskOf(X0))
		f.a.MovReg64(mixedIntReg, X0)
		f.pinned = f.pinned.add(mixedIntReg)
	}
	mixedWideInts := [2]Reg{regNone, regNone}
	if sigHasMixedWideResults(ft) {
		gp := 0
		for _, typ := range ft.Results {
			if isFloatValType(typ) {
				continue
			}
			reg := f.allocReg(maskOf(X0, X1))
			f.a.MovReg64(reg, []Reg{X0, X1}[gp])
			f.pinned = f.pinned.add(reg)
			mixedWideInts[gp] = reg
			gp++
		}
	}
	if lrSlot >= 0 {
		f.ld64(LR, SP, f.spillOff(lrSlot))
	}
	f.reloadLocalsForClobbers(reloadGP, reloadFP) // non-STACK_REG model only
	f.derivePinnedGlobals()                       // reload value-pinned globals: the callee may have changed the shared cell

	if rN == 1 {
		rt := mtOf(ft.Results[0])
		if rt.isFloat() {
			f.pushFReg(0, rt) // V0
		} else {
			resReg := f.allocReg(maskOf(X0))
			f.a.MovReg64(resReg, X0)
			e := f.pushReg(resReg, rt)
			if f.tracksGCFrameRoots() && arm64GCFrameRefType(f.m, ft.Results[0]) {
				e.st.setGCRoot(true)
			}
		}
	}
	if mixedPair {
		for _, typ := range ft.Results {
			if isFloatValType(typ) {
				f.pushFReg(0, mtOf(typ))
			} else {
				f.pinned = f.pinned.remove(mixedIntReg)
				f.pushReg(mixedIntReg, mtOf(typ))
			}
		}
	} else if preparedDirectFloatSupported && rN == 2 && isFloatValType(ft.Results[0]) {
		f.pushFReg(0, mtOf(ft.Results[0]))
		f.pushFReg(1, mtOf(ft.Results[1]))
	} else if rN == 2 {
		// Two-int register return (X0/X1): a mixed sig has float params but may
		// still return two integers, e.g. (f64,i64,i64)->(i64,i64).
		var pairRes [2]Reg
		pairRes[0] = f.allocReg(maskOf(X0, X1))
		f.pinned = f.pinned.add(pairRes[0])
		f.a.MovReg64(pairRes[0], X0)
		pairRes[1] = f.allocReg(maskOf(X0, X1))
		f.a.MovReg64(pairRes[1], X1)
		f.pinned = f.pinned.add(pairRes[1])
		for i, reg := range pairRes {
			f.pinned = f.pinned.remove(reg)
			f.pushReg(reg, mtOf(ft.Results[i]))
		}
	}
	if sigHasMixedWideResults(ft) {
		gp, fp := 0, 0
		for _, typ := range ft.Results {
			if isFloatValType(typ) {
				f.pushFReg(Reg(fp), mtOf(typ))
				fp++
			} else {
				reg := mixedWideInts[gp]
				f.pinned = f.pinned.remove(reg)
				f.pushReg(reg, mtOf(typ))
				gp++
			}
		}
	} else if preparedDirectFloatSupported && rN > 2 {
		for i, typ := range ft.Results {
			f.pushFReg(Reg(i), mtOf(typ))
		}
	}
	return returnOffset
}

func (f *zT1Body) descriptorEntryKind(home Reg, avoid regMask) Reg {
	kind := f.allocReg(avoid)
	f.a.LsrImm(kind, home, abi.FuncRefEntryTagShift, false)
	return kind
}

func (f *zT1Body) stripDescriptorHomeTags(home Reg) {
	f.a.AndImm64(home, home, ^uint64(abi.FuncRefHomeTagMask))
}

func (f *zT1Body) validateWrapperDescriptor(kind, home Reg) {
	// Valid wrapper tags are host=0, local=1, and cross=2. A retained local
	// wrapper may appear in another instance; home-aware dispatch decides whether
	// to switch contexts.
	f.cmpImm(kind, uint32(abi.FuncRefCrossInstanceTagValue), true)
	f.trapIf(condA, trapIndirectSig)
}

func (f *zT1Body) checkCallType(entry Reg, offset int32, key uint64, typeIdx uint32, avoid regMask) {
	got := f.allocReg(avoid)
	f.ld64(got, entry, offset)
	want := f.allocReg(avoid.add(got))
	f.a.MovImm64(want, key)
	f.cmpRR(got, want, true)
	var matches []int
	if target, ok := f.m.TypeSubType(typeIdx); ok && !target.Final {
		subtypes, _ := f.m.FunctionSubtypeTypeIndexes(typeIdx)
		for _, subtype := range subtypes {
			candidate, valid := f.m.StructuralTypeKeyChecked(subtype)
			if !valid || candidate == key {
				continue
			}
			matches = append(matches, f.a.Bcond(condE))
			f.a.MovImm64(want, candidate)
			f.cmpRR(got, want, true)
		}
	}
	f.release(want)
	f.release(got)
	f.trapIf(condNE, trapIndirectSig)
	for _, match := range matches {
		f.patchBranch19(match, f.a.Len())
	}
}

// moduleHasOnlyLocalFuncRefs reports whether no foreign reference (funcref or
// host externref/anyref) can ever enter this module via imports or exports
// (no imported funcs/tables/globals, no exported function taking a reference
// parameter, no exported mutable reference global, and no exported reference table).
func (f *zT1Body) moduleHasOnlyLocalFuncRefs() bool {
	if f.m.ImportedFuncCount() != 0 || f.m.ImportedTableCount() != 0 || f.m.ImportedGlobalCount() != 0 {
		return false
	}
	for _, exp := range f.m.Exports {
		switch exp.Index.Kind {
		case wasm.ExternFunc:
			eIdx := int(exp.Index.Index)
			if eIdx >= len(f.m.FuncTypes) {
				continue
			}
			if eft, ok := f.m.TypeFunc(f.m.FuncTypes[eIdx].Index); ok {
				for _, pt := range eft.Params {
					if pt.Kind() == wasm.ValRef {
						return false
					}
				}
			}
		case wasm.ExternGlobal:
			gIdx := int(exp.Index.Index)
			if gIdx < len(f.m.Globals) {
				gt := f.m.Globals[gIdx].Type
				if gt.Mutable && gt.Type.Kind() == wasm.ValRef {
					return false
				}
			}
		case wasm.ExternTable:
			return false
		}
	}
	return true
}

// moduleFuncrefsStrictlyInternal reports whether every local funcref descriptor
// with a regABI signature is guaranteed to use FuncRefEntryInternal (matching
// instantiate.go's !localFuncrefsMayEscape && eager compile invariant).
func (f *zT1Body) moduleFuncrefsStrictlyInternal() bool {
	if f.sc == nil || f.sc.lazyCompile || !f.gcDisableLegacyHandleCast || len(f.m.Tables) != 0 || f.gcStructHelpers || f.gcArrayHelpers || f.moduleEH || len(f.m.Tags) != 0 || f.m.ImportedTagCount() != 0 || !f.moduleHasOnlyLocalFuncRefs() {
		return false
	}
	for _, exp := range f.m.Exports {
		switch exp.Index.Kind {
		case wasm.ExternGlobal:
			gIdx := int(exp.Index.Index)
			if gIdx < len(f.m.Globals) && f.m.Globals[gIdx].Type.Type.Kind() == wasm.ValRef {
				return false
			}
		case wasm.ExternFunc:
			eIdx := int(exp.Index.Index)
			if eIdx < len(f.m.FuncTypes) {
				if eft, ok := f.m.TypeFunc(f.m.FuncTypes[eIdx].Index); ok {
					for _, rt := range eft.Results {
						if rt.Kind() == wasm.ValRef {
							return false
						}
					}
				}
			}
		}
	}
	return true
}

func (f *zT1Body) allLocalFunctionsOfTypePreservePins(typeIdx uint32) bool {
	if len(f.calleeHints) == 0 {
		return false
	}
	key, ok := f.m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return false
	}
	accepted := []uint64{key}
	if target, subtype := f.m.TypeSubType(typeIdx); subtype && !target.Final {
		subtypes, _ := f.m.FunctionSubtypeTypeIndexes(typeIdx)
		for _, subtypeIdx := range subtypes {
			if candidate, valid := f.m.StructuralTypeKeyChecked(subtypeIdx); valid && candidate != key {
				accepted = append(accepted, candidate)
			}
		}
	}
	impN := f.m.ImportedFuncCount()
	for target := range f.calleeHints {
		declared, valid := f.m.FuncTypeIndex(uint32(impN + target))
		if !valid {
			return false
		}
		candidate, valid := f.m.StructuralTypeKeyChecked(declared.Index)
		if !valid {
			return false
		}
		for _, acceptedKey := range accepted {
			if candidate == acceptedKey && !f.calleeHints[target].flags.has(hintPreservesCallerPins) {
				return false
			}
		}
	}
	return true
}

func (f *zT1Body) callRef(r *wasm.Reader) error {
	f.stats.call("ref")
	typeIdx, err := r.U32()
	if err != nil {
		return err
	}
	ft, ok := f.m.TypeFunc(typeIdx)
	if !ok {
		return fmt.Errorf("call_ref: bad type %d", typeIdx)
	}
	canon, ok := f.m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return fmt.Errorf("call_ref: type %d exceeds bounded native identity", typeIdx)
	}

	f.materializePendingTraps()
	ref := f.materialize(f.popValue())
	var rootOffsets []uint32
	var recordRoots bool
	if buildfeatures.GC != 0 {
		rootOffsets, recordRoots = f.prepareGCFrameCallsite(len(ft.Params))
		defer func() { f.gcCallDeadRefMask = 0 }()
	}
	f.pinned = f.pinned.add(ref)
	f.trapIfZero(ref, true, true, trapIndirectOOB)
	code := f.allocReg(0)
	f.ld64(code, ref, runtime.TableEntryCodePtrOffset)
	f.trapIfZero(code, true, true, trapIndirectOOB)
	// Per the Wasm typed-function-references / WasmGC spec, call_ref is statically
	// typed by validation and only traps on null funcref; skip the redundant dynamic
	// signature-hash check under v6 GC ABI.
	if !f.gcDisableLegacyHandleCast {
		f.checkCallType(ref, runtime.TableEntrySigKeyOffset, canon, typeIdx, maskOf(ref, code))
	}
	v6RegCall := f.gcDisableLegacyHandleCast && !f.v6NoRefRegABI && sigFitsV6RefRegABI(ft)
	// Eager self-contained v6 module fast path: every non-null funcref with a
	// regABI signature is statically guaranteed to be FuncRefEntryInternal
	// (no lazy stubs, no escaping funcrefs), so skip home load and wrapper diamond.
	if !f.moduleEH && f.opt(optRegABI) && len(ft.Results) <= 2 &&
		(sigFitsRegABI(ft) || v6RegCall) && f.moduleFuncrefsStrictlyInternal() {
		f.pinned = f.pinned.remove(ref)
		f.release(ref)
		f.pinned = f.pinned.add(code)
		f.stats.peep("local-only-call-ref")
		preservesPins := f.ehTryDepth == 0 && !recordRoots && f.fpinnedLocalMask == 0 && f.pinnedLocalMask&regMask(0xff) == 0 && f.allLocalFunctionsOfTypePreservePins(typeIdx)
		var returnOffset uint32
		if sigIsIntOnly(ft) || (v6RegCall && sigIsV6GPOnly(ft)) {
			returnOffset = f.emitRegisterCallVia(ft, -1, preservesPins, -1, code)
		} else {
			returnOffset = f.emitMixedRegisterCallVia(-1, code, ft)
		}
		if recordRoots {
			f.gcFrameRoots.RecordCallsite(returnOffset, 0, rootOffsets)
		}
		f.pinned = f.pinned.remove(code)
		f.release(code)
		return nil
	}
	home := f.allocReg(maskOf(ref, code))
	f.ld64(home, ref, runtime.TableEntryHomeLinMemOffset)

	if (f.opt(optRegABI) && (sigFitsRegABI(ft) || sigFitsReferenceResultRegABI(ft))) || v6RegCall {
		roots := f.rootsBottomToTop()
		types := make([]machineType, len(roots))
		var gcRoots []bool
		if f.tracksGCFrameRoots() {
			gcRoots = f.gcRootFlags(roots)
		}
		var preservedArgRegs [8]Reg
		pCount := len(ft.Params)
		canForwardArgs := false
		for i, id := range roots {
			root := f.s.node(id)
			types[i] = rootMachineType(root)
			if canForwardArgs && i >= len(roots)-pCount {
				if root.elemKind() == ekValue && root.st.kind == stLocalReg &&
					hostCallPreservedGP.has(root.st.reg) && (root.st.typ == mtI32 || root.st.typ == mtI64) {
					preservedArgRegs[i-(len(roots)-pCount)] = root.st.reg
				}
			}
		}
		f.pinned = f.pinned.add(code).add(home)
		f.flush()
		savedLocals := append([]localDef(nil), f.locals...)
		kind := f.descriptorEntryKind(home, maskOf(ref, code, home))
		f.cmpImm(kind, uint32(abi.FuncRefInternalTagValue), true)
		wrapper := f.a.Bcond(condNE)
		// Defense in depth: verify the internal descriptor's home matches this instance.
		f.a.AndImm64(X16, home, ^uint64(abi.FuncRefHomeTagMask))
		f.cmpRR(X16, linMemReg, true)
		wrapperForeign := f.a.Bcond(condNE)
		f.pinned = f.pinned.remove(ref).remove(home)
		f.release(ref)
		f.release(home)
		f.release(kind)
		// Forward preserved-register args directly on the internal call_ref fast
		// path to avoid a store-to-load stall against the stack slot just written
		// by f.flush() (needed only on the cold cross-instance wrapper path).
		if canForwardArgs {
			flushedRoots := f.rootsBottomToTop()
			if len(flushedRoots) >= pCount {
				for i := 0; i < pCount; i++ {
					if reg := preservedArgRegs[i]; reg != regNone && reg != code {
						n := f.s.node(flushedRoots[len(flushedRoots)-pCount+i])
						n.st.kind = stLocalReg
						n.st.reg = reg
					}
				}
			}
		}
		var returnOffset uint32
		if sigIsIntOnly(ft) || (v6RegCall && sigIsV6GPOnly(ft)) {
			returnOffset = f.emitRegisterCallVia(ft, -1, false, -1, code)
		} else {
			returnOffset = f.emitMixedRegisterCallVia(-1, code, ft)
		}
		if recordRoots {
			f.gcFrameRoots.RecordCallsite(returnOffset, 0, rootOffsets)
		}
		f.pinned = f.pinned.remove(code)
		f.release(code)
		fastLocals := append([]localDef(nil), f.locals...)
		done := f.a.Branch()

		f.patchBranch19(wrapper, f.a.Len())
		f.patchBranch19(wrapperForeign, f.a.Len())
		f.locals = savedLocals
		f.setDepthTypesWithGCRoots(types, gcRoots)
		targetContext := f.allocReg(maskOf(ref, code, home, kind))
		f.ld64(targetContext, ref, runtime.FuncRefContextOffset)
		f.trapIfZero(targetContext, true, true, trapIndirectOOB)
		f.release(ref)
		f.stripDescriptorHomeTags(home)
		f.validateWrapperDescriptor(kind, home)
		f.release(kind)
		f.st64(linMemReg, -int32(offSpillRegion), code)
		f.release(code)
		f.emitIndirectCallHomeAware(ft, home, targetContext, rootOffsets, recordRoots)
		f.reconcileWrapperCallLocals(fastLocals)
		f.patchBranch26(done, f.a.Len())
		return nil
	}

	targetContext := f.allocReg(maskOf(ref, code, home))
	f.ld64(targetContext, ref, runtime.FuncRefContextOffset)
	f.trapIfZero(targetContext, true, true, trapIndirectOOB)
	f.pinned = f.pinned.remove(ref)
	f.release(ref)

	kind := f.descriptorEntryKind(home, maskOf(code, home, targetContext))
	f.stripDescriptorHomeTags(home)
	f.validateWrapperDescriptor(kind, home)
	f.release(kind)
	f.st64(linMemReg, -int32(offSpillRegion), code)
	f.release(code)
	f.emitIndirectCallHomeAware(ft, home, targetContext, rootOffsets, recordRoots)
	return nil
}

// emitIndirectCallHomeAware makes the indirect call to the code ptr stashed at
// [linMem-offSpillRegion], running the funcref in its home instance's context.
// homeReg holds the entry's home linMem base and targetContextReg identifies its
// owning instance. Matching caller/target contexts take the plain frameless
// wrapper path, even when memory aliases are possible. Otherwise preserve the caller's
// whole-module-invariant registers (linMemReg, X23-X25, X27), copy the per-execution control
// words caller→callee, and enter the callee's offset-0 entry with X1 = its linMem
// (the same context-swap as emitCrossInstanceCall, selected at run time).
func (f *zT1Body) emitIndirectCallHomeAware(ft *wasm.CompType, homeReg, targetContextReg Reg, rootOffsets []uint32, recordRoots bool) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	d := len(roots)
	types := f.scratchState().tmpTypes[:0]
	slotOf := f.scratchState().tmpStackSlots[:0]
	slotTop := 0
	for _, id := range roots {
		root := f.s.node(id)
		typ := root.st.typ
		if root.elemKind() == ekDeferred && root.st.typ != mtNone {
			typ = root.st.typ
		}
		types = append(types, typ)
		slotOf = append(slotOf, uint32(slotTop))
		slotTop += typ.stackSlots()
	}
	f.scratchState().tmpTypes = types
	f.scratchState().tmpStackSlots = slotOf
	belowTypes := f.scratchState().tmpTypes2[:0]
	if cap(belowTypes) < d-p {
		belowTypes = make([]machineType, 0, d-p)
	}
	belowTypes = append(belowTypes, types[:d-p]...)
	f.scratchState().tmpTypes2 = belowTypes
	belowGCRoots := f.gcFramePrefixRoots(roots, d-p)
	resultSlot := slotTop
	resultSlots := 0
	for _, rt := range ft.Results {
		resultSlots += mtOf(rt).stackSlots()
	}

	// Stash the home linear-memory and target-context pointers above the results.
	// The frame is stable during the frameless call, so both survive arg staging
	// and the cross-instance path's SP changes. Reserve the whole scratch range
	// through spillFloor while flushing: maxSpill sizes the frame, but curSpillSlot
	// deliberately does not treat that high-water mark as live storage. In
	// particular, flushWideStack stages above the current operand extent and would
	// otherwise overwrite these manually written slots.
	homeSlot := resultSlot + resultSlots
	targetContextSlot := homeSlot + 1
	scratchEnd := targetContextSlot + 1
	if scratchEnd > f.maxSpill {
		f.maxSpill = scratchEnd
	}
	f.st64(SP, f.spillOff(homeSlot), homeReg)
	f.st64(SP, f.spillOff(targetContextSlot), targetContextReg)
	f.release(homeReg)
	f.release(targetContextReg)

	oldSpillFloor := f.spillFloor
	if scratchEnd > f.spillFloor {
		f.spillFloor = scratchEnd
	}
	f.flush() // args → canonical slot-width slots
	f.spillFloor = oldSpillFloor
	// Wrapper descriptor calls may enter a host import or foreign-instance
	// function that does not preserve this module's internal callee-saved ABI.
	f.spillLocalsForClobbers(^regMask(0), ^regMask(0))
	f.storePinnedGlobals(false)      // value-pinned globals → cells
	f.storeModuleGlobals(X9)         // same-instance callee's offset-0 prologue reloads from cells
	argOff := f.spillOff(resultSlot) // p==0: unused, but a valid in-frame address
	if p > 0 {
		argOff = f.spillOff(int(slotOf[d-p]))
	}
	f.a.LeaSP(X0, argOff)                 // args = &first arg slot
	f.a.LeaSP(X3, f.spillOff(resultSlot)) // results = &slot top

	f.ld64(X11, SP, f.spillOff(homeSlot))          // target home linMem
	f.ld64(X12, SP, f.spillOff(targetContextSlot)) // target instance context
	f.ld64(X13, linMemReg, -int32(offFuncRefDescPtr))
	f.ld64(X13, X13, runtime.FuncRefContextOffset) // caller instance context
	f.cmpRR(X12, X13, true)
	jne := f.a.Bcond(condNE)
	// Same instance: establish the complete wrapper ABI and call directly.
	f.a.MovReg64(X1, linMemReg)
	f.ld64(X2, linMemReg, -int32(offTrapCellPtr))
	f.ld64(X16, linMemReg, -int32(offSpillRegion))
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	f.a.Blr(X16)
	if recordRoots {
		f.gcFrameRoots.RecordCallsite(uint32(f.a.Len()), 0, rootOffsets)
	}
	jdone := f.a.Branch()
	// Cross-instance: preserve the caller's invariants (+ one alignment pad), copy
	// the control words caller→callee, enter with X1 = callee linMem, then restore.
	f.patchBranch19(jne, f.a.Len()) // the false edge is a B.cond (imm19)
	f.a.StpPre(linMemReg, X24, SP, -16)
	f.a.StpPre(X25, X23, SP, -16)
	f.a.StpPre(X27, ehReg, SP, -16)
	f.a.StpPre(X13, X12, SP, -16)
	f.copyInstanceContext(X11, X12)
	f.ld64(X9, linMemReg, -int32(offTrapHandlerPtr))
	f.st64(X11, -int32(offTrapHandlerPtr), X9)
	f.ld64(X9, linMemReg, -int32(offTrapStackReentry))
	f.st64(X11, -int32(offTrapStackReentry), X9)
	f.ld64(X9, linMemReg, -int32(offStackFence))
	f.st64(X11, -int32(offStackFence), X9)
	f.ld64(X9, linMemReg, -int32(offTrapCellPtr))
	f.st64(X11, -int32(offTrapCellPtr), X9)
	f.a.MovReg64(X1, X11)
	f.ld64(X2, X11, -int32(offTrapCellPtr))
	f.ld64(X16, linMemReg, -int32(offSpillRegion)) // linMemReg unchanged by the pushes
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	f.a.Blr(X16)
	if recordRoots {
		// Four 16-byte records preserve caller invariants while the foreign
		// wrapper runs. Frame walking adds this adjustment to recover the
		// caller's stable post-prologue SP.
		f.gcFrameRoots.RecordCallsite(uint32(f.a.Len()), 64, rootOffsets)
	}
	f.a.LdpPost(X13, X12, SP, 16)
	f.a.LdpPost(X27, ehReg, SP, 16)
	f.a.LdpPost(X25, X23, SP, 16)
	f.a.LdpPost(linMemReg, X24, SP, 16)
	f.copyInstanceContext(linMemReg, X13)
	f.refreshCachedMemoryBoundAfterExternalCall()
	f.deriveModuleGlobals()           // cross-instance callee may have written shared global cells
	f.patchBranch26(jdone, f.a.Len()) // fr.jdone is an unconditional B (imm26)
	f.clearFrameForward()
	f.clearMemLoadCache()

	f.reloadLocalsForClobbers(^regMask(0), ^regMask(0))
	f.derivePinnedGlobals()

	// Publish the wrapper results without imposing a physical-register arity limit.
	f.finishWrapperResultsWithRoots(belowTypes, belowGCRoots, resultSlot, ft.Results)
}

// finishWrapperResults removes consumed arguments and publishes wrapper-ABI
// results on the operand stack. Common narrow signatures retain the established
// register-resident path. Very wide signatures stay in canonical slots so legal
// multi-value calls are not limited by the physical register file.
func (f *zT1Body) finishWrapperResults(belowTypes []machineType, resultSlot int, results []wasm.ValType) {
	f.finishWrapperResultsWithRoots(belowTypes, nil, resultSlot, results)
}

func (f *zT1Body) adoptWideWrapperResults(belowTypes []machineType, belowGCRoots []bool, resultSlot int, results []wasm.ValType) {
	dstSlot := 0
	for _, typ := range belowTypes {
		dstSlot += typ.stackSlots()
	}
	resultSlots := funcTypeSlots(results)
	f.moveSlots(resultSlot, dstSlot, resultSlots)

	types := f.scratchState().tmpTypes[:0]
	if need := len(belowTypes) + len(results); cap(types) < need {
		types = make([]machineType, 0, need)
	}
	types = append(types, belowTypes...)
	for _, result := range results {
		types = append(types, mtOf(result))
	}
	f.scratchState().tmpTypes = types
	if !f.tracksGCFrameRoots() {
		f.setDepthTypes(types)
		return
	}
	gcRoots := f.scratchState().tmpGCRoots[:0]
	gcRoots = append(gcRoots, belowGCRoots...)
	for _, result := range results {
		gcRoots = append(gcRoots, arm64GCFrameRefType(f.m, result))
	}
	f.scratchState().tmpGCRoots = gcRoots
	f.setDepthTypesWithGCRoots(types, gcRoots)
}

// loadImportDispatchBase uses the function-local cache only for the import-only
// call graph whose entry establishes it.
func (f *zT1Body) loadImportDispatchBase(dst Reg) {
	if f.cacheImportDispatch {
		f.a.MovReg64(dst, X25)
	} else {
		f.ld64(dst, linMemReg, -int32(offImportDispatchPtr))
	}
}

// nativeI32ImportAliases admits identical scalar imports or one scalar import in a shared-memory
// module, whose body must also pass nativeImportVariantEligible. A
// runtime native-leaf tag still guards entry to the specialized body.
func nativeI32ImportAliases(m *wasm.Module) bool {
	if len(m.Imports) < 2 && !(len(m.Imports) == 1 && len(m.Memories) == 1 && m.Memories[0].Shared) {
		return false
	}
	first := m.Imports[0]
	if first.Type.Kind != wasm.ExternFunc {
		return false
	}
	ft, ok := m.ImportFuncType(0)
	if !ok || len(ft.Params) < 1 || len(ft.Params) > 2 || len(ft.Results) != 1 || ft.Results[0] != wasm.I32 {
		return false
	}
	for _, param := range ft.Params {
		if param != wasm.I32 {
			return false
		}
	}
	for _, imp := range m.Imports[1:] {
		if imp.Module != first.Module || imp.Name != first.Name || imp.Type != first.Type {
			return false
		}
	}
	return true
}

func (f *zT1Body) nativeImportVariantEligible(body []byte) bool {
	if len(f.m.Memories) != 0 {
		mt := f.m.Memories[0]
		if f.guardMode || len(f.m.Memories) != 1 || !mt.Shared || mt.Limits.Addr64 || !mt.Limits.HasMax || mt.Limits.Min != mt.Limits.Max {
			return false
		}
		if bounded, _ := shared.BoundedFixedSharedHostSegments(body, uint32(f.m.ImportedFuncCount()), 0); !bounded {
			return false
		}
	}
	if profileEnabled || len(body) > 384 || len(f.m.Tables) != 0 || len(f.m.Tags) != 0 || f.gcFrameRoots != nil && f.gcFrameRoots.Candidate || len(f.ft.Params) != 1 || f.ft.Params[0] != wasm.I32 || len(f.ft.Results) != 1 || f.ft.Results[0] != wasm.I32 || len(f.importBindings) != f.m.ImportedFuncCount() {
		return false
	}
	for i, binding := range f.importBindings {
		if !binding.Dynamic || binding.ImportIndex != uint32(i) {
			return false
		}
	}
	return nativeImportIntegerBody(f.zT1Fn, body)
}

func nativeImportIntegerBody(f *zT1Fn, body []byte) bool {
	for _, typ := range f.localType {
		if typ != mtI32 && typ != mtI64 {
			return false
		}
	}
	r := wasm.ReaderFrom(body)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		var imm wasm.InstructionImmediate
		if wasm.ClassifyInstructionImmediateInto(&r, op, &imm) != nil {
			return false
		}
		switch {
		case op == 0 || op == 1 || op >= 2 && op <= 5 || op >= 0x0b && op <= 0x10 || op == 0x1a || op == 0x1b || op >= 0x20 && op <= 0x22:
		case op == 0x28 || op == 0x29 || op >= 0x2c && op <= 0x37 || op >= 0x3a && op <= 0x3e:
			if len(f.m.Memories) != 1 || !f.threadedMemory0 {
				return false
			}
		case op == 0x41 || op == 0x42 || op >= 0x45 && op <= 0x5a || op >= 0x67 && op <= 0x8a || op == 0xa7 || op == 0xac || op == 0xad || op >= 0xc0 && op <= 0xc4:
		default:
			return false
		}
	}
	return true
}

// The ordinary and integer host park/resume bridges both save X19–X27.
const hostCallPreservedGP regMask = (1 << (X27 + 1)) - (1 << X19)

// Snapshot the choice once at function setup so all dynamic import alternatives
// agree on their local-state join. A clobbering branch homes live pins.
func (f *zT1Body) preserveNativeImportLocals(nativeCandidate bool) bool {
	return nativeCandidate && f.usesCalls && (f.m.ImportedFuncCount() > 1 || f.sharedNativePins)
}

// Keep source trap/load order and reject overlapping noncanonical homes.
func (f *zT1Body) nativeSharedArgPrefixSafe(roots []nodeID) bool {
	const params = 1
	if params < 1 || params > 2 || len(roots) < params || len(roots) > len(intArgRegs) {
		return false
	}
	for i, id := range roots[:len(roots)-params] {
		root := f.s.node(id)
		plain := root.st.kind == stLocalReg || root.st.kind == stConst || root.st.kind == stSlot && root.st.slotIndex() == i
		if root.elemKind() != ekValue || !plain || root.st.typ != mtI32 && root.st.typ != mtI64 {
			return false
		}
	}
	for i, id := range roots[len(roots)-params:] {
		root := f.s.node(id)
		if root.elemKind() == ekValue && root.st.kind == stSlot && root.st.slotIndex() != len(roots)-params+i {
			return false
		}
	}
	return true
}

// Compute the argument prefix before flush reuses the operand-root scratch.
func (f *zT1Body) tailArgumentStartSlot(roots []nodeID, params int) int {
	prefix := roots[:len(roots)-params]
	// Every operand occupies one slot; v128 occupies one additional slot.
	slot := len(prefix)
	for _, id := range prefix {
		root := f.s.node(id)
		if rootMachineType(root) == mtV128 {
			slot++
		}
	}
	return slot
}

// Globals. Each instance holds a globals slot-array pointer in basedata at
// [linMem - GlobalsPtrOffset]; entry x is an 8-byte pointer to global x's cell.
// Scalar globals use an 8-byte cell (i32/f32 in the low half); v128 globals use
// a 16-byte cell. Matches src/core/encoder/arm64's layout against this runtime.

// subtreeRefsGlobal reports whether the valent block rooted at e reads
// value-pinned global x.
func subtreeRefsGlobal(s *stack, e *elem, x uint32) bool {
	if e == nil {
		return false
	}
	if e.elemKind() == ekValue {
		return e.st.kind == stGlobReg && e.st.aux == x
	}
	if e.elemKind() == ekDeferred {
		return subtreeRefsGlobal(s, s.arg0(e), x) || subtreeRefsGlobal(s, s.arg1(e), x)
	}
	return false
}

const (
	maxInstructionRecipeNodes = 128
	maxInstructionRecipeWork  = 256
	maxInstructionRecipeDepth = 32
)

// instructionRecipeEligible bounds the expression tree emitted from a recipe
// DAG. Shared parents can otherwise multiply a small recipe into large code.
// Prepared nodes are topological; fixed arrays keep this check allocation-free.
func instructionRecipeEligible(custom railcore.CustomInstruction) bool {
	if len(custom.Nodes) == 0 || len(custom.Nodes) > maxInstructionRecipeNodes || custom.Output < 0 || custom.Output >= len(custom.Nodes) {
		return false
	}
	var work [maxInstructionRecipeNodes]uint16
	var depth [maxInstructionRecipeNodes]uint8
	for id, node := range custom.Nodes {
		count, height := uint32(1), uint8(1)
		var children [3]int
		n := 0
		switch node.Op {
		case railcore.CustomInstructionInput, railcore.CustomInstructionConst:
		case railcore.CustomInstructionNot, railcore.CustomInstructionIsZero:
			children[0], n = node.A, 1
		case railcore.CustomInstructionSelect:
			children, n = [3]int{node.A, node.B, node.C}, 3
		default:
			if node.Op < railcore.CustomInstructionAdd || node.Op > railcore.CustomInstructionGeS {
				return false
			}
			children[0], children[1], n = node.A, node.B, 2
		}
		for _, child := range children[:n] {
			if child < 0 || child >= id {
				return false
			}
			count += uint32(work[child])
			if depth[child]+1 > height {
				height = depth[child] + 1
			}
		}
		if count > maxInstructionRecipeWork || height > maxInstructionRecipeDepth {
			return false
		}
		work[id], depth[id] = uint16(count), height
	}
	return true
}

func (f *zT1Body) emitInstructionRecipe(custom railcore.CustomInstruction, ft *wasm.CompType) error {
	if len(ft.Results) != 1 || !wasm.EqualValType(ft.Results[0], wasm.I32) {
		return fmt.Errorf("custom instruction %d must return one i32", f.traceFuncIdx)
	}
	// Snapshot physical arguments into stable frame slots. Recipes are expression
	// DAGs, not a postfix-only macro: an input may be reused, reordered, or omitted.
	// Keeping the original argument nodes on the operand stack reserves the slots
	// until the result has been fully materialized.
	var args []*elem
	var argSlots []int
	if !custom.StackCompatible {
		roots := f.rootsBottomToTop()
		if len(roots) < len(ft.Params) {
			return fmt.Errorf("custom instruction %d has %d stack argument(s), want %d", f.traceFuncIdx, len(roots), len(ft.Params))
		}
		// Snapshotting an argument can trap before an earlier deferred stack
		// value. Resolve pending traps in bytecode order before visiting arguments.
		f.materializePendingTraps()
		args = make([]*elem, len(ft.Params))
		for i, id := range roots[len(roots)-len(ft.Params):] {
			args[i] = f.s.node(id)
		}
		argSlots = make([]int, len(args))
		for i, arg := range args {
			f.materialize(arg)
			f.spill(arg)
			argSlots[i] = arg.st.slotIndex()
		}
	}

	maskTop := func(width int32) {
		if width >= 32 {
			return
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64((uint64(1) << uint(width)) - 1)})
		f.pushBinOp(opAnd, mtI32)
	}
	signExtendTop := func(width int32) {
		if width >= 32 {
			return
		}
		shift := int64(32 - width)
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: shift})
		f.pushBinOp(opShl, mtI32)
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: shift})
		f.pushBinOp(opShrS, mtI32)
	}
	var emit func(int) error
	emit = func(id int) error {
		if id < 0 || id >= len(custom.Nodes) {
			return fmt.Errorf("custom instruction node %d out of range", id)
		}
		n := custom.Nodes[id]
		switch n.Op {
		case railcore.CustomInstructionInput:
			if custom.StackCompatible {
				return nil // physical parameters already occupy the operand stack
			}
			if n.Input < 0 || n.Input >= len(argSlots) {
				return fmt.Errorf("custom instruction input %d out of range", n.Input)
			}
			f.pushValue(storage{kind: stSlot, typ: mtI32, aux: uint32(argSlots[n.Input])})
			maskTop(n.Width)
			return nil
		case railcore.CustomInstructionConst:
			f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(n.Const)})
			return nil
		case railcore.CustomInstructionNot:
			if err := emit(n.A); err != nil {
				return err
			}
			f.pushValue(storage{kind: stConst, typ: mtI32, cval: -1})
			f.pushBinOp(opXor, mtI32)
			maskTop(n.Width)
		case railcore.CustomInstructionIsZero:
			if err := emit(n.A); err != nil {
				return err
			}
			f.pushUnOp(opEqz, mtI32)
		case railcore.CustomInstructionSelect:
			if err := emit(n.A); err != nil {
				return err
			}
			if err := emit(n.B); err != nil {
				return err
			}
			if err := emit(n.C); err != nil {
				return err
			}
			f.emitSelect()
			maskTop(n.Width)
		default:
			if err := emit(n.A); err != nil {
				return err
			}
			operandWidth := custom.Nodes[n.A].Width
			signed := n.Op == railcore.CustomInstructionShrS || n.Op == railcore.CustomInstructionLtS || n.Op == railcore.CustomInstructionLeS || n.Op == railcore.CustomInstructionGtS || n.Op == railcore.CustomInstructionGeS
			if signed {
				signExtendTop(operandWidth)
			}
			if err := emit(n.B); err != nil {
				return err
			}
			if signed && n.Op != railcore.CustomInstructionShrS {
				signExtendTop(operandWidth)
			}
			if n.Op == railcore.CustomInstructionShl || n.Op == railcore.CustomInstructionShrU || n.Op == railcore.CustomInstructionShrS {
				if operandWidth < 32 {
					f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(operandWidth)})
					f.pushBinOp(opRemU, mtI32)
				}
			}
			var op wOp
			switch n.Op {
			case railcore.CustomInstructionAdd:
				op = opAdd
			case railcore.CustomInstructionSub:
				op = opSub
			case railcore.CustomInstructionMul:
				op = opMul
			case railcore.CustomInstructionAnd:
				op = opAnd
			case railcore.CustomInstructionOr:
				op = opOr
			case railcore.CustomInstructionXor:
				op = opXor
			case railcore.CustomInstructionShl:
				op = opShl
			case railcore.CustomInstructionShrU:
				op = opShrU
			case railcore.CustomInstructionShrS:
				op = opShrS
			case railcore.CustomInstructionEq:
				op = opEq
			case railcore.CustomInstructionNe:
				op = opNe
			case railcore.CustomInstructionLtU:
				op = opLtU
			case railcore.CustomInstructionLtS:
				op = opLtS
			case railcore.CustomInstructionLeU:
				op = opLeU
			case railcore.CustomInstructionLeS:
				op = opLeS
			case railcore.CustomInstructionGtU:
				op = opGtU
			case railcore.CustomInstructionGtS:
				op = opGtS
			case railcore.CustomInstructionGeU:
				op = opGeU
			case railcore.CustomInstructionGeS:
				op = opGeS
			default:
				return fmt.Errorf("unsupported custom instruction operation %d", n.Op)
			}
			f.pushBinOp(op, mtI32)
			if !isCompare(op) {
				maskTop(n.Width)
			}
		}
		return nil
	}
	if err := emit(custom.Output); err != nil {
		return err
	}
	// A recipe may return its single input without an arithmetic node.
	// Its physical i32 argument still needs the logical output-width mask.
	if custom.StackCompatible && custom.Nodes[custom.Output].Op == railcore.CustomInstructionInput {
		maskTop(custom.ResultWidth)
	}
	if !custom.StackCompatible {
		result := f.popValue()
		for _, arg := range args {
			f.erase(arg)
		}
		if result.st.kind == stReg {
			f.pushReg(result.st.reg, mtI32)
		} else {
			f.pushValue(result.st)
		}
	}
	f.stats.call("custom")
	return nil
}

const (
	offFuncRefDescPtr    = abi.FuncRefDescPtrOffset
	offPassiveElemPtr    = abi.PassiveElemPtrOffset
	offTableDirPtr       = abi.TableDirPtrOffset
	offImportDispatchPtr = abi.ImportDispatchPtrOffset
	offGlobalsPtr        = abi.GlobalsPtrOffset
)

// The table bulk operations use a fixed set of scratch registers, mirroring the
// amd64 backend's use of the x86 string/scratch registers (RDI/RSI/RCX/RAX/RDX/R8).
// AArch64 has no `rep movsb`, so the copy/fill loops are emitted explicitly (§4f)
// over these registers; they are the caller-saved / call-scratch registers the
// `usesBulkMem` hint already reserves out of the pinned-local pool, exactly as
// memory.copy/fill do:
//
//	amd64 RDI (dst)   -> X9
//	amd64 RSI (src)   -> X10
//	amd64 RCX (count) -> X11
//	amd64 RAX (temp)  -> X12
//	amd64 RDX (temp)  -> X13
//	amd64 R8  (base)  -> X14

func readSingleTableIndex(r *wasm.Reader) (uint32, error) {
	return r.U32()
}

func readTablePairIndexes(r *wasm.Reader) (uint32, uint32, error) {
	idx0, err := r.U32()
	if err != nil {
		return 0, 0, err
	}
	idx1, err := r.U32()
	if err != nil {
		return 0, 0, err
	}
	return idx0, idx1, nil
}

// tableEntryAddr computes dst = tbl.entries + dst*TableEntryBytes. x86 folded the
// scale/base/disp into an LEA; on arm64 there is no memory operand or LEA, so it
// lowers to a shift + add + displacement add (§4e).
func (f *zT1Body) tableEntryAddr(dst, tbl Reg) {
	f.shiftImm(shLSL, dst, 5, true) // dst *= 32 (TableEntryBytes); was ShiftImm(4,…)
	f.a.Add64(dst, dst, tbl)        // dst += tbl (3-operand in-place)
	f.leaDisp(dst, dst, 8, true)    // dst += 8 (skip the header to the entries array)
}

// tableIsExternref retains its historical name but reports every exact staged
// 8-byte compact-reference table. Funcref descriptors remain 32 bytes.
func (f *zT1Body) tableIsExternref(tableIdx uint32) bool {
	tt, ok := f.m.TableType(tableIdx)
	if !ok {
		return false
	}
	return t2.TableTypeIsCompactRef(f.m, tt)
}

func moduleHasFuncRefTable(m *wasm.Module) bool {
	if m == nil {
		return false
	}
	for i := range m.Tables {
		if !t2.TableTypeIsCompactRef(m, m.Tables[i].Type) {
			return true
		}
	}
	return false
}

func moduleHasCallIndirect(m *wasm.Module) bool {
	if !moduleHasFuncRefTable(m) {
		return false
	}
	for i := range m.Code {
		r := wasm.NewReader(m.Code[i].BodyBytes)
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				return true
			}
			if op == 0x11 || op == 0x13 {
				return true
			}
			if err := wasm.SkipInstructionImmediate(r, op); err != nil {
				return true
			}
		}
	}
	return false
}

func (f *zT1Body) tableIsGCFrameRef(tableIdx uint32) bool {
	tt, ok := f.m.TableType(tableIdx)
	return ok && arm64GCFrameRefType(f.m, wasm.RefVal(tt.Ref))
}

func (f *zT1Body) tableIsGCObjectRef(tableIdx uint32) bool {
	tt, ok := f.m.TableType(tableIdx)
	if !ok {
		return false
	}
	if tt.Ref.Heap().Kind() == wasm.HeapTypeIndex {
		sub, ok := f.m.TypeSubType(tt.Ref.Heap().Type().Index)
		return ok && (sub.Comp.Kind == wasm.CompStruct || sub.Comp.Kind == wasm.CompArray)
	}
	if tt.Ref.Exact() || tt.Ref.Heap().Kind() != wasm.HeapAbs {
		return false
	}
	switch tt.Ref.Heap().Abs() {
	case wasm.HeapAny, wasm.HeapEq, wasm.HeapStruct, wasm.HeapArray, wasm.HeapNone:
		return true
	default:
		return false
	}
}

func (f *zT1Body) typedTableEntryAddr(dst, tbl Reg, tableIdx uint32) {
	shift := byte(5)
	if f.tableIsExternref(tableIdx) {
		shift = 3
	}
	f.shiftImm(shLSL, dst, shift, true)
	f.a.Add64(dst, dst, tbl)
	f.leaDisp(dst, dst, 8, true)
}

func entryStrideShift(externref bool) byte {
	if externref {
		return 3
	}
	return 5
}

func (f *zT1Body) entryArrayAddr(dst, base Reg, externref bool) {
	f.shiftImm(shLSL, dst, entryStrideShift(externref), true)
	f.a.Add64(dst, dst, base)
}

func (f *zT1Body) trapTableUnlessLE(value, limit Reg) {
	f.cmpRR(value, limit, true)
	f.trapIf(condA, trapTableOOB)
}

func (f *zT1Body) tableRangeEnd(dst, start, count Reg, addr64 bool) {
	if addr64 {
		f.a.Adds64(dst, start, count)
		f.trapIf(condAE, trapTableOOB) // unsigned addition carry
		return
	}
	f.leaScaled(dst, start, count, 0, 0, true)
}

func (f *zT1Body) tableSize(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	tbl := f.allocReg(0)
	f.loadTableDescriptor(tbl, tableIdx)
	f.ld32(tbl, tbl, 0)
	if f.tableAddr64(tableIdx) {
		f.pushReg(tbl, mtI64)
	} else {
		f.pushReg(tbl, mtI32)
	}
	return nil
}

func (f *zT1Body) tableInit(r *wasm.Reader) error {
	elemIdx, err := r.U32()
	if err != nil {
		return err
	}
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	countArg := f.s.back()
	valueArg := f.s.prev(countArg)
	dstArg := f.s.prev(valueArg)
	f.ld64(X9, SP, f.spillOff(dstArg.st.slotIndex()))    // dst table offset
	f.ld64(X10, SP, f.spillOff(valueArg.st.slotIndex())) // src element offset
	f.ld64(X11, SP, f.spillOff(countArg.st.slotIndex())) // n entries
	f.canonicalizeTableOperand(X9, tableIdx)
	// Element segment source indexes and lengths are always i32.
	f.a.MovReg32(X10, X10)
	f.a.MovReg32(X11, X11)

	f.loadTableDescriptor(X14, tableIdx)
	f.ld32(X12, X14, 0)
	f.tableRangeEnd(X13, X9, X11, f.tableAddr64(tableIdx))
	f.trapTableUnlessLE(X13, X12)
	externref := f.tableIsExternref(tableIdx)
	f.typedTableEntryAddr(X9, X14, tableIdx)

	disp := int32(elemIdx) * runtime.PassiveElemDescBytes
	f.ld64(X14, linMemReg, -int32(offPassiveElemPtr))
	f.ld32(X12, X14, disp+8)
	f.tableRangeEnd(X13, X10, X11, false)
	f.trapTableUnlessLE(X13, X12)
	f.ld64(X14, X14, disp)
	f.entryArrayAddr(X10, X14, externref)
	f.shiftImm(shLSL, X11, entryStrideShift(externref), true)
	if f.gcDisableLegacyHandleCast && externref {
		f.emitV6TableBulkBarrier(X9, X11, true)
	}
	f.copyFwdLoop(X9, X10, X11) // was RepMovsb — forward byte copy (§4f)
	f.setDepth(d - 3)
	return nil
}

func (f *zT1Body) elemDrop(r *wasm.Reader) error {
	elemIdx, err := r.U32()
	if err != nil {
		return err
	}
	f.materializePendingLoads()
	f.flush()
	disp := int32(elemIdx)*runtime.PassiveElemDescBytes + 8
	f.ld64(X14, linMemReg, -int32(offPassiveElemPtr))
	f.st32(X14, disp, ZR) // store WZR — arm64 has no store-immediate (was StoreImm32Mem …,0)
	return nil
}

func (f *zT1Body) tableCopy(r *wasm.Reader) error {
	dstTableIdx, srcTableIdx, err := readTablePairIndexes(r)
	if err != nil {
		return err
	}
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	countArg := f.s.back()
	valueArg := f.s.prev(countArg)
	dstArg := f.s.prev(valueArg)
	f.ld64(X9, SP, f.spillOff(dstArg.st.slotIndex()))
	f.ld64(X10, SP, f.spillOff(valueArg.st.slotIndex()))
	f.ld64(X11, SP, f.spillOff(countArg.st.slotIndex()))
	f.canonicalizeTableOperand(X9, dstTableIdx)
	f.canonicalizeTableOperand(X10, srcTableIdx)
	if !f.tableAddr64(dstTableIdx) || !f.tableAddr64(srcTableIdx) {
		f.a.MovReg32(X11, X11)
	}
	f.loadTableDescriptor(X14, dstTableIdx)
	f.ld32(X12, X14, 0)
	f.tableRangeEnd(X13, X9, X11, f.tableAddr64(dstTableIdx))
	f.trapTableUnlessLE(X13, X12)
	f.typedTableEntryAddr(X9, X14, dstTableIdx)
	f.loadTableDescriptor(X14, srcTableIdx)
	f.ld32(X12, X14, 0)
	f.tableRangeEnd(X13, X10, X11, f.tableAddr64(srcTableIdx))
	f.trapTableUnlessLE(X13, X12)
	f.typedTableEntryAddr(X10, X14, srcTableIdx)
	externref := f.tableIsExternref(dstTableIdx)
	f.shiftImm(shLSL, X11, entryStrideShift(externref), true)
	if f.gcDisableLegacyHandleCast && externref {
		f.emitV6TableBulkBarrier(X9, X11, true)
	}
	f.cmpRR(X9, X10, true)
	fwd := f.a.Bcond(condBE) // dst <= src → a forward copy cannot overwrite unread source
	f.leaScaled(X13, X10, X11, 0, 0, true)
	f.cmpRR(X9, X13, true)
	fwdDisjoint := f.a.Bcond(condAE) // dst >= src+n → disjoint, forward-safe
	// dst ahead of src and overlapping → copy backward. copyBackLoop takes the
	// start pointers and walks from the last byte down, so unlike amd64 (which
	// pre-adjusted RDI/RSI to the last byte for `std; rep movsb`) no LEA-to-last-byte
	// fixup is emitted here.
	f.copyBackLoop(X9, X10, X11)
	done := f.a.Branch() // unconditional (imm26)
	f.patchBranch19(fwd, f.a.Len())
	f.patchBranch19(fwdDisjoint, f.a.Len())
	f.copyFwdLoop(X9, X10, X11) // forward byte copy (was RepMovsb)
	f.patchBranch26(done, f.a.Len())
	f.setDepth(d - 3)
	return nil
}

func (f *zT1Body) tableFill(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	if f.tableIsExternref(tableIdx) {
		return f.externrefTableFill(tableIdx)
	}
	f.materializePendingLoads()
	f.flush()
	vec0 := f.allocFReg(0)
	vec1 := f.allocFReg(maskOf(vec0))
	d := f.depth()
	countArg := f.s.back()
	valueArg := f.s.prev(countArg)
	dstArg := f.s.prev(valueArg)
	valSlot := f.allocSpillSlots(runtime.TableEntryBytes / 8)
	f.ld64(X9, SP, f.spillOff(dstArg.st.slotIndex()))
	f.ld64(X12, SP, f.spillOff(valueArg.st.slotIndex()))
	f.ld64(X11, SP, f.spillOff(countArg.st.slotIndex()))
	f.canonicalizeTableOperand(X9, tableIdx)
	f.canonicalizeTableOperand(X11, tableIdx)
	f.loadTableDescriptor(X14, tableIdx)
	f.ld32(X13, X14, 0)
	f.tableRangeEnd(X9, X9, X11, f.tableAddr64(tableIdx))
	f.trapTableUnlessLE(X9, X13)
	f.ld64(X9, SP, f.spillOff(dstArg.st.slotIndex()))
	f.canonicalizeTableOperand(X9, tableIdx)
	f.tableEntryAddr(X9, X14)
	// snapshotFuncrefDescriptor uses the register allocator internally. Keep the
	// fixed destination/count registers live across it so descriptor snapshotting
	// cannot clobber the table.fill loop operands.
	f.pinned = f.pinned.add(X9).add(X11)
	f.snapshotFuncrefDescriptor(X12, valSlot)
	f.fillTableEntries(X9, X11, valSlot, vec0, vec1)
	f.pinned = f.pinned.remove(X11).remove(X9)
	f.setDepth(d - 3)
	return nil
}

func (f *zT1Body) externrefTableFill(tableIdx uint32) error {
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	countArg := f.s.back()
	valueArg := f.s.prev(countArg)
	dstArg := f.s.prev(valueArg)
	f.ld64(X9, SP, f.spillOff(dstArg.st.slotIndex()))
	f.ld64(X12, SP, f.spillOff(valueArg.st.slotIndex()))
	f.ld64(X11, SP, f.spillOff(countArg.st.slotIndex()))
	f.canonicalizeTableOperand(X9, tableIdx)
	f.canonicalizeTableOperand(X11, tableIdx)
	f.loadTableDescriptor(X14, tableIdx)
	f.ld32(X13, X14, 0)
	f.tableRangeEnd(X9, X9, X11, f.tableAddr64(tableIdx))
	f.trapTableUnlessLE(X9, X13)
	f.ld64(X9, SP, f.spillOff(dstArg.st.slotIndex()))
	f.canonicalizeTableOperand(X9, tableIdx)
	f.typedTableEntryAddr(X9, X14, tableIdx)
	if f.gcDisableLegacyHandleCast {
		f.emitV6TableBulkBarrier(X9, X11, false)
	}
	f.fillExternrefEntries(X9, X11, X12)
	f.setDepth(d - 3)
	return nil
}

func (f *zT1Body) tableGrow(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	if f.tableIsExternref(tableIdx) {
		return f.externrefTableGrow(tableIdx)
	}
	f.materializePendingLoads()
	f.flush()
	vec0 := f.allocFReg(0)
	vec1 := f.allocFReg(maskOf(vec0))
	delta := f.materialize(f.popValue())
	f.canonicalizeTableOperand(delta, tableIdx)
	f.pinned = f.pinned.add(delta)
	ref := f.materialize(f.popValue())
	f.pinned = f.pinned.add(ref)
	valSlot := f.allocSpillSlots(runtime.TableEntryBytes / 8)
	tbl := f.allocReg(maskOf(delta).add(ref))
	f.loadTableDescriptor(tbl, tableIdx)
	old := f.allocReg(maskOf(delta).add(ref).add(tbl))
	f.ld32(old, tbl, 0)
	nw := f.allocReg(maskOf(delta).add(ref).add(tbl).add(old))
	// Allocate dst before any conditional branch so eviction spills execute
	// unconditionally on every path. Reuse dst for the max bound check,
	// descriptor snapshotting, and the destination entry cursor.
	dst := f.allocReg(maskOf(delta).add(ref).add(tbl).add(old).add(nw))
	addr64 := f.tableAddr64(tableIdx)
	if addr64 {
		f.a.MovReg64(nw, old)
		f.a.Adds64(nw, nw, delta)
	} else {
		f.a.MovReg32(nw, old)
		f.a.Adds32(nw, nw, delta)
	}
	// ADDS carry set is unsigned overflow at either operand width.
	failOverflow := f.a.Bcond(a64.CondCS)
	f.ld32(dst, tbl, 4)
	f.cmpRR(nw, dst, addr64)
	failMax := f.a.Bcond(condA)
	// table.grow keeps the descriptor pointer, old length, and new length live
	// across descriptor snapshotting and the fill loop.
	f.pinned = f.pinned.add(tbl).add(old).add(nw)
	f.snapshotFuncrefDescriptorWithTmp(ref, valSlot, dst)
	f.a.MovReg32(dst, old)
	f.tableEntryAddr(dst, tbl)
	f.fillTableEntries(dst, delta, valSlot, vec0, vec1)
	f.st32(tbl, 0, nw)
	f.pinned = f.pinned.remove(nw).remove(old).remove(tbl)
	done := f.a.Branch()
	f.patchBranch19(failOverflow, f.a.Len())
	f.patchBranch19(failMax, f.a.Len())
	if addr64 {
		f.a.MovImm64(old, ^uint64(0))
	} else {
		f.a.MovImm64(old, 0xFFFFFFFF)
	}
	f.patchBranch26(done, f.a.Len())
	f.pinned = f.pinned.remove(delta)
	f.pinned = f.pinned.remove(ref)
	f.release(delta)
	f.release(ref)
	f.release(tbl)
	f.release(nw)
	f.release(dst)
	f.releaseF(vec0)
	f.releaseF(vec1)
	if addr64 {
		f.pushReg(old, mtI64)
	} else {
		f.pushReg(old, mtI32)
	}
	return nil
}

func (f *zT1Body) externrefTableGrow(tableIdx uint32) error {
	f.materializePendingLoads()
	f.flush()
	delta := f.materialize(f.popValue())
	f.canonicalizeTableOperand(delta, tableIdx)
	f.pinned = f.pinned.add(delta)
	ref := f.materialize(f.popValue())
	f.pinned = f.pinned.add(ref)
	tbl := f.allocReg(maskOf(delta).add(ref))
	f.loadTableDescriptor(tbl, tableIdx)
	old := f.allocReg(maskOf(delta).add(ref).add(tbl))
	f.ld32(old, tbl, 0)
	nw := f.allocReg(maskOf(delta).add(ref).add(tbl).add(old))
	dst := f.allocReg(maskOf(delta).add(ref).add(tbl).add(old).add(nw))
	addr64 := f.tableAddr64(tableIdx)
	if addr64 {
		f.a.MovReg64(nw, old)
		f.a.Adds64(nw, nw, delta)
	} else {
		f.a.MovReg32(nw, old)
		f.a.Adds32(nw, nw, delta)
	}
	failOverflow := f.a.Bcond(a64.CondCS)
	f.ld32(dst, tbl, 4)
	f.cmpRR(nw, dst, addr64)
	failMax := f.a.Bcond(condA)
	f.pinned = f.pinned.add(tbl).add(old).add(nw)
	f.a.MovReg32(dst, old)
	f.typedTableEntryAddr(dst, tbl, tableIdx)
	if f.gcDisableLegacyHandleCast {
		f.emitV6MarkDirtyGlobals()
	}
	f.fillExternrefEntries(dst, delta, ref)
	f.st32(tbl, 0, nw)
	f.pinned = f.pinned.remove(nw).remove(old).remove(tbl)
	done := f.a.Branch()
	f.patchBranch19(failOverflow, f.a.Len())
	f.patchBranch19(failMax, f.a.Len())
	if addr64 {
		f.a.MovImm64(old, ^uint64(0))
	} else {
		f.a.MovImm64(old, 0xFFFFFFFF)
	}
	f.patchBranch26(done, f.a.Len())
	f.pinned = f.pinned.remove(delta).remove(ref)
	f.release(delta)
	f.release(ref)
	f.release(tbl)
	f.release(nw)
	f.release(dst)
	if addr64 {
		f.pushReg(old, mtI64)
	} else {
		f.pushReg(old, mtI32)
	}
	return nil
}

func (f *zT1Body) tableGet(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	f.materializePendingTraps()
	if f.tableIsExternref(tableIdx) {
		index, owned := f.materializeRead(f.popValue())
		wide := f.tableAddr64(tableIdx)
		table := f.checkedTableIndex(index, tableIdx, wide)
		if wide {
			f.a.AddShifted(table, table, index, 3, false)
		} else {
			f.a.AddExtUXTWShift(table, table, index, 3)
		}
		// The entries start after the eight-byte descriptor header.
		f.ld64(table, table, 8)
		if owned {
			f.release(index)
		}
		f.pushReg(table, mtI64).st.setGCRoot(f.tracksGCFrameRoots() && f.tableIsGCFrameRef(tableIdx))
		return nil
	}
	entry, tbl := f.checkedTableEntryAddr(f.materialize(f.popValue()), tableIdx)
	f.pinned = f.pinned.add(entry)
	slot := f.allocReg(0)
	f.ld64(slot, entry, runtime.TableEntryRefSlotOffset)
	f.pinned = f.pinned.remove(entry)
	f.release(entry)
	f.release(tbl)
	f.pushReg(slot, mtI64).st.setGCRoot(f.tracksGCFrameRoots() && f.tableIsGCFrameRef(tableIdx))
	return nil
}

func (f *zT1Body) tableSet(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	f.materializePendingTraps()
	if (f.gcStructHelpers && f.tableIsGCObjectRef(tableIdx)) || (f.gcDisableLegacyHandleCast && f.tableIsExternref(tableIdx)) {
		if f.gcDisableLegacyHandleCast && f.tableIsExternref(tableIdx) {
			ref := f.materialize(f.popValue())
			f.pinned = f.pinned.add(ref)
			entry, tbl := f.checkedTableEntryAddr(f.materialize(f.popValue()), tableIdx)
			f.pinned = f.pinned.add(entry)
			f.emitV6GlobalSetBarrier(entry)
			f.st64(entry, 0, ref)
			f.pinned = f.pinned.remove(entry)
			f.pinned = f.pinned.remove(ref)
			f.release(entry)
			f.release(tbl)
			f.release(ref)
			f.stats.peep("gc-v6-inline-table-set")
			return nil
		}
		tt, ok := f.m.TableType(tableIdx)
		if !ok {
			return fmt.Errorf("arm64: GC table.set table %d type is unavailable", tableIdx)
		}
		indexType := wasm.I32
		if tt.Limits.Addr64 {
			indexType = wasm.I64
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(tableIdx)})
		return f.callGCStructHelper(gcStructTableSet, []wasm.ValType{indexType, wasm.RefVal(tt.Ref), wasm.I32}, nil)
	}
	ref := f.materialize(f.popValue())
	f.pinned = f.pinned.add(ref)
	entry, tbl := f.checkedTableEntryAddr(f.materialize(f.popValue()), tableIdx)
	f.pinned = f.pinned.add(entry)
	if f.tableIsExternref(tableIdx) {
		f.st64(entry, 0, ref)
	} else {
		f.copyFuncrefToEntry(ref, entry)
	}
	f.pinned = f.pinned.remove(entry)
	f.pinned = f.pinned.remove(ref)
	f.release(entry)
	f.release(tbl)
	f.release(ref)
	return nil
}

func (f *zT1Body) refNull(r *wasm.Reader) error {
	if err := skipRefHeapTypeImmediate(r); err != nil {
		return err
	}
	f.pushValue(storage{kind: stConst, typ: mtI64, cval: 0})
	return nil
}

// Funcref values are descriptor pointers (0 = null, non-zero = immutable
// descriptor for a function). Using a globally meaningful handle lets funcrefs
// round-trip through imported/shared tables: table.get returns the producing
// instance's descriptor pointer and table.set/fill/grow copy that descriptor
// back without reinterpreting it in the current instance's function index space.
func (f *zT1Body) refFunc(r *wasm.Reader) error {
	idx, err := r.U32()
	if err != nil {
		return err
	}
	if f.gcTypeSubtypingRefTest {
		f.pushValue(storage{kind: stFuncRef, typ: mtI64, aux: idx})
		return nil
	}
	ref := f.allocReg(0)
	f.ld64(ref, linMemReg, -int32(offFuncRefDescPtr))
	f.trapIfZero(ref, true, true, trapIndirectOOB)
	f.leaDisp(ref, ref, int32((idx+1)*runtime.FuncRefDescBytes), true)
	f.pushReg(ref, mtI64)
	return nil
}

func (f *zT1Body) refAsNonNull(r *wasm.Reader) {
	f.materializePendingTraps()
	// Under v6 GC with hardware 64 KiB null guard page, if ref.as_non_null is
	// immediately followed by struct.get* (offset+16 <= 65536) or array.len,
	// the very next instruction dereferences the cage object directly and faults
	// to TrapNullReference on null with zero intervening side effects.
	if f.gcDisableLegacyHandleCast && f.guardMode && r != nil {
		peek := *r
		if op, err := peek.Byte(); err == nil && op == 0xfb {
			if sub, err := peek.U32(); err == nil {
				elide := false
				if sub == 15 { // array.len (reads offset 4 < 65536)
					elide = true
				} else if sub == 2 || sub == 3 || sub == 4 { // struct.get / get_s / get_u
					if tidx, err := peek.U32(); err == nil {
						if fidx, err := peek.U32(); err == nil {
							if off, _, ok := f.v6StructFieldOffset(tidx, fidx); ok && off+16 <= 65536 {
								elide = true
							}
						}
					}
				}
				if elide {
					f.stats.peep("gc-v6-ref-as-non-null-guard-elide")
					return
				}
			}
		}
	}
	value := f.popValue()
	if f.gcDisableLegacyHandleCast && value.elemKind() == ekValue &&
		(value.st.kind == stLocalReg || value.st.kind == stLocalRef) &&
		f.v6IsLocalNonNull(int(value.st.aux)) {
		f.pushValue(value.st)
		f.stats.peep("gc-v6-ref-as-non-null-elide")
		return
	}
	root := value.st.hasGCRoot()
	ref := f.materialize(value)
	f.trapIfZero(ref, true, true, trapNullReference)
	e := f.pushReg(ref, mtI64)
	e.st.setGCRoot(root)
	if f.gcDisableLegacyHandleCast {
		f.v6NonNullStackID = f.s.id(e)
	}
}

func (f *zT1Body) refEq() {
	right := f.materialize(f.popValue())
	f.pinned = f.pinned.add(right)
	left := f.materialize(f.popValue())
	f.cmpRR(left, right, true)
	f.pinned = f.pinned.remove(right)
	f.release(right)
	f.a.Cset32(left, condE) // left = (left == right) ? 1 : 0 (was SetccReg)
	f.pushReg(left, mtI32)
}

func (f *zT1Body) snapshotFuncrefDescriptor(ref Reg, slot int) {
	tmp := f.allocReg(maskOf(ref))
	f.snapshotFuncrefDescriptorWithTmp(ref, slot, tmp)
	f.release(tmp)
}

func (f *zT1Body) snapshotFuncrefDescriptorWithTmp(ref Reg, slot int, tmp Reg) {
	null := f.zeroBranch(ref, true, true)
	f.ld64(tmp, ref, runtime.TableEntryCodePtrOffset)
	f.trapIfZero(tmp, true, true, trapIndirectOOB)
	f.st64(SP, f.spillOff(slot), tmp)
	for i, off := 1, int32(8); off < runtime.TableEntryBytes; i, off = i+1, off+8 {
		f.ld64(tmp, ref, off)
		f.st64(SP, f.spillOff(slot+i), tmp)
	}
	ready := f.a.Branch() // imm26
	f.patchBranch19(null, f.a.Len())
	f.a.MovImm64(ref, 0) // zero the descriptor register (was XorSelf32)
	for i := 0; i < runtime.TableEntryBytes/8; i++ {
		f.st64(SP, f.spillOff(slot+i), ref)
	}
	f.patchBranch26(ready, f.a.Len())
}

func (f *zT1Body) fillTableEntries(dst, count Reg, slot int, vec0, vec1 Reg) {
	done := f.zeroBranch(count, true, true)
	// Snapshot the 32-byte descriptor once. Reloading four words from the spill
	// slot for every table element adds unnecessary stack traffic to large fills.
	f.a.LdrQ(vec0, SP, f.spillOff(slot))
	f.a.LdrQ(vec1, SP, f.spillOff(slot)+16)
	loop := f.a.Len()
	f.a.StpQ(vec0, vec1, dst, 0)
	f.leaDisp(dst, dst, runtime.TableEntryBytes, true)
	f.a.SubsImm64(count, count, 1) // count-- and set flags (was AluRI(5,count,1,true))
	f.patchBranch19(f.a.Bcond(condNE), loop)
	f.patchBranch19(done, f.a.Len())
}

func (f *zT1Body) fillExternrefEntries(dst, count, ref Reg) {
	done := f.zeroBranch(count, true, true)
	loop := f.a.Len()
	f.st64(dst, 0, ref)
	f.leaDisp(dst, dst, 8, true)
	f.a.SubsImm64(count, count, 1)
	f.patchBranch19(f.a.Bcond(condNE), loop)
	f.patchBranch19(done, f.a.Len())
}

func (f *zT1Body) copyFuncrefToEntry(ref, entry Reg) {
	valSlot := f.allocSpillSlots(runtime.TableEntryBytes / 8)
	f.snapshotFuncrefDescriptor(ref, valSlot)
	tmp := f.allocReg(maskOf(ref).add(entry))
	for i, off := 0, int32(0); off < runtime.TableEntryBytes; i, off = i+1, off+8 {
		f.ld64(tmp, SP, f.spillOff(valSlot+i))
		f.st64(entry, off, tmp)
	}
	f.release(tmp)
}

func (f *zT1Body) checkedTableEntryAddr(idxReg Reg, tableIdx uint32) (entry Reg, table Reg) {
	f.canonicalizeTableOperand(idxReg, tableIdx)
	tbl := f.checkedTableIndex(idxReg, tableIdx, f.tableAddr64(tableIdx))
	f.typedTableEntryAddr(idxReg, tbl, tableIdx)
	return idxReg, tbl
}

func (f *zT1Body) checkedTableIndex(idxReg Reg, tableIdx uint32, wide bool) Reg {
	savedPinned := f.pinned
	f.pinned = f.pinned.add(idxReg)
	tbl := f.allocReg(0)
	f.loadTableDescriptor(tbl, tableIdx)
	f.pinned = f.pinned.add(tbl)
	ln := f.allocReg(0)
	f.ld32(ln, tbl, 0)
	f.cmpRR(idxReg, ln, wide)
	f.release(ln)
	f.trapIf(condAE, trapTableOOB)
	f.pinned = savedPinned
	return tbl
}

func readRefHeapTypeImmediate(r *wasm.Reader) (heap int64, exact bool, err error) {
	if b, ok := r.Peek(); ok && b == 0x62 { // exact indexed heap prefix
		_, _ = r.Byte()
		exact = true
	}
	heap, err = r.S33()
	if err != nil {
		return 0, false, err
	}
	if exact && heap < 0 {
		return 0, false, fmt.Errorf("arm64: exact reference heap type %d is not indexed", heap)
	}
	return heap, exact, nil
}

func skipRefHeapTypeImmediate(r *wasm.Reader) error {
	_, _, err := readRefHeapTypeImmediate(r)
	return err
}

func (f *zT1Body) privateMonomorphicTailTarget(typ, table uint32) (int, bool) {
	if !(buildfeatures.TailCall != 0 && f.opt(optTailSelfLoop)) || !f.opt(optRegABI) || profileEnabled || f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 ||
		table != 0 || !f.immutableLocalTable || !f.immutableTableTyped || f.monomorphicTarget < 0 || len(f.m.Tables) != 1 || f.m.ImportedFuncCount() != 0 ||
		f.m.Tables[0].Init != nil || f.m.Tables[0].Type.Limits.Addr64 {
		return 0, false
	}
	ft, ok := f.m.TypeFunc(typ)
	if !ok || !sigFitsRegABI(ft) || !sigIsIntOnly(ft) {
		return 0, false
	}
	key, ok := f.m.StructuralTypeKeyChecked(typ)
	if !ok || key != f.immutableTableType {
		return 0, false
	}
	return f.monomorphicTarget, true
}

func (f *zT1Body) constantPrivateTailTarget(typ, table uint32, slot uint64) (int, bool) {
	target, ok := f.privateMonomorphicTailTarget(typ, table)
	if !ok {
		return 0, false
	}
	return shared.ConstantPrivateTailTarget(f.m, target, slot)
}

// Integer tail arguments need no round trip through the outgoing frame. Capture
// live register/deferred roots first, resolve register cycles, then load homes
// and constants. This is the same staging order as ordinary integer calls;
// locals need no preservation because re-entry initializes the whole function.
func (f *zT1Body) emitTailIntegerRegisterArgs(ft *wasm.CompType, localHomes bool, jump func()) {
	roots := f.rootsBottomToTop()
	p := len(ft.Params)
	base := len(roots) - p
	belowSlots := slotsOfTypes(f.logicalTypes(roots[:base]))
	oldFloor := f.spillFloor
	f.spillFloor = max(f.spillFloor, belowSlots)
	defer func() { f.spillFloor = oldFloor }()
	args := roots[base:]
	// Physical leaves can keep each parameter in its own ABI register. Use
	// ordinary local assignment sinking there: it realizes old local reads
	// before overwriting them, so simultaneous argument permutations remain
	// correct while arithmetic can write directly into the final register.
	direct := (localHomes || f.preserveCallerPins) && len(ft.Params) == len(f.ft.Params)
	for i := range ft.Params {
		if i >= len(f.ft.Params) || !wasm.EqualValType(ft.Params[i], f.ft.Params[i]) {
			direct = false
			break
		}
	}
	for i := range ft.Params {
		reg, floating, pinned := f.pinReg(i)
		if !pinned || floating || !localHomes && reg != intArgRegs[i] {
			direct = false
			break
		}
	}
	if direct {
		if p > 0 {
			f.flushBelow(f.s.node(args[0]))
		} else {
			f.flush()
		}
		for i := p - 1; i >= 0; i-- {
			root := f.s.back()
			// An unchanged local is already in its final home. If a later
			// assignment captured its old value, realizeLocalRefs has replaced
			// this root with owned storage and the ordinary assignment remains.
			if root != nil && root.elemKind() == ekValue && root.st.kind == stLocalReg && root.st.index() == i {
				f.erase(root)
				continue
			}
			f.setLocal(nil, i, false)
		}
		f.storePinnedGlobals(false)
		f.storeModuleGlobals(X16)
		f.stats.peep("tail-self-local-args")
		jump()
		return
	}
	moves := f.scratchState().tmpMoves[:0]
	deferred := f.scratchState().tmpDeferred[:0]
	for i, id := range args {
		root := f.s.node(id)
		capture := root.isDeferred()
		if root.elemKind() == ekValue {
			switch root.st.kind {
			case stReg, stLocalReg, stGlobReg, stMemRef, stFPSpill:
				capture = true
			case stSlot:
				capture = root.st.slotIndex() < belowSlots
			}
		}
		if capture {
			reg, owned := f.materializeRead(root)
			// A physical leaf may already keep its locals in argument regs.
			// Retain scratch headroom for subsequent argument expressions;
			// reload overflow values only after resolving all parallel moves.
			block := f.pinned.union(f.pinnedLocalMask).union(f.reserved).union(maskOf(reg))
			free := 0
			for _, r := range gpAlloc {
				if f.regUser[r] == nilNodeID && !block.has(r) {
					free++
				}
			}
			if owned && free < 3 {
				f.spill(root)
				deferred = append(deferred, deferredArg{target: intArgRegs[i], root: id})
			} else {
				f.pinned = f.pinned.add(reg)
				moves = append(moves, regMove{dst: intArgRegs[i], src: reg})
			}
		} else {
			deferred = append(deferred, deferredArg{target: intArgRegs[i], root: id})
		}
	}
	if p > 0 {
		f.flushBelow(f.s.node(args[0]))
	} else {
		f.flush()
	}
	f.storePinnedGlobals(false)
	f.storeModuleGlobals(X16)
	for _, m := range moves {
		f.pinned = f.pinned.remove(m.src)
	}
	var checkMoves func()
	if regallocCheckEnabled {
		checkMoves = f.checkBeginRegMoves(moves, false)
		defer checkMoves()
	}
	swaps := f.emitGPParallelMoves(moves)
	if regallocCheckEnabled {
		checkMoves()
	}
	f.stats.peepN("machine-swap-chain", swaps)
	f.scratchState().tmpMoves = moves[:0]
	for _, a := range deferred {
		root := f.s.node(a.root)
		switch root.st.kind {
		case stConst:
			f.loadConst(a.target, root.st)
		case stSlot:
			f.ld64(a.target, SP, f.spillOff(root.st.slotIndex()))
		case stLocalRef:
			f.ld64(a.target, SP, f.localOff(root.st.index()))
		}
	}
	f.scratchState().tmpDeferred = deferred[:0]
	jump()
}

// A body containing only local register-ABI tail transfers makes no native calls.
// Classifying it as a physical leaf enables argument-register homes. Preserve
// call relocations so recursive cycles remain visible to scheduler admission.
// Helpers and indirect transfers retain ordinary call/frame planning.
func (f *zT1Body) onlyLocalTailTransfers(body []byte) bool { return f.tailTransferLeaf(body, false) }
func (f *zT1Body) onlySelfTailTransfers(body []byte) bool  { return f.tailTransferLeaf(body, true) }
func (f *zT1Body) tailTransferLeaf(body []byte, selfOnly bool) bool {
	if !(buildfeatures.TailCall != 0 && f.opt(optTailSelfLoop)) || !f.opt(optRegABI) || profileEnabled || f.interruptible || f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 || !sigFitsRegABI(f.ft) || !sigIsIntOnly(f.ft) {
		return false
	}
	r := wasm.ReaderFrom(body)
	found := false
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x13:
			typ, err := r.U32()
			if err != nil {
				return false
			}
			table, err := r.U32()
			if err != nil {
				return false
			}
			target, ok := f.privateMonomorphicTailTarget(typ, table)
			if !ok || target != int(f.traceFuncIdx) {
				return false
			}
			found = true
			continue
		case 0x23, 0x24:
			index, err := r.U32()
			if err != nil {
				return false
			}
			global, ok := f.globalType(index)
			if !ok || global.Type.Kind() != wasm.ValNum || global.Type == wasm.V128 {
				return false
			}
			continue
		case 0x12:
			target, err := r.U32()
			if err != nil {
				return false
			}
			ft, ok := f.functionSignature(target)
			if selfOnly && target != f.traceFuncIdx {
				return false
			}
			if !ok || int(target) < f.importedFunctionCount() || !sigFitsRegABI(ft) || !sigIsIntOnly(ft) || !tailResultABICompatible(f.ft.Results, ft.Results) {
				return false
			}
			found = true
			continue
		}
		// Fail closed for helpers, reference operations and future extensions.
		ordinary := op <= 0x05 || op >= 0x0b && op <= 0x0f ||
			op >= 0x1a && op <= 0x1c || op >= 0x20 && op <= 0x24 ||
			op >= 0x28 && op <= 0x3f || op >= 0x41 && op <= 0xc4
		if !ordinary {
			return false
		}
		if err := f.classifier.SkipImmediate(&r, op); err != nil {
			return false
		}
	}
	return found
}

// Thread a self-tail backedge through an entry's standalone zero test. A hot
// iteration then takes one conditional branch instead of an unconditional
// backedge followed by a taken conditional branch. No entry initialization is
// skipped: the test must be the first word at the existing re-entry point.
func (f *zT1Body) threadSelfTailEntryTest(entry int) bool {
	at := f.a.Len()
	if entry < 0 || entry+4 > at {
		return false
	}
	word := rdWord(f.a.B, entry)
	if word&0x7e000000 != 0x34000000 {
		return false
	}
	target, ok := branchTarget(entry, word)
	if !ok || target <= entry+4 || target >= at || (target-at)/4 < -(1<<18) {
		return false
	}
	reg := Reg(word & 31)
	var site int
	if word&(1<<31) != 0 {
		if word&(1<<24) != 0 {
			site = f.a.Cbnz64(reg)
		} else {
			site = f.a.Cbz64(reg)
		}
	} else {
		if word&(1<<24) != 0 {
			site = f.a.Cbnz32(reg)
		} else {
			site = f.a.Cbz32(reg)
		}
	}
	f.patchBranch19(site, target)
	cold := f.a.Branch()
	if !f.a.PatchBranch26(cold, entry+4) {
		panic("arm64 self-tail cold edge is out of range")
	}
	f.stats.peep("tail-self-entry-test")
	return true
}

// Reuse two words of a zero-frame tail release for the callee's entry test.
// Both sides must have the exact three-NOP frame reservation, excluding saved
// LR/FP, initialization, stack checks and nonzero frames. Keep the original B
// and its relocation, so call-graph admission still sees recursive cycles.
// Final module layout is fixed here; no code moves or grows.
func threadTailEntryTest(code []byte, site, target int) bool {
	const nop = 0xd503201f
	if site < 12 || site+4 > len(code) || target < 0 || target+20 > len(code) || site%4 != 0 || target%4 != 0 || rdWord(code, site)&0xfc000000 != 0x14000000 {
		return false
	}
	for off := 0; off < 12; off += 4 {
		if rdWord(code, site-12+off) != nop || rdWord(code, target+off) != nop {
			return false
		}
	}
	entry := target + 12
	word := rdWord(code, entry)
	if word&0x7e000000 != 0x34000000 {
		return false
	}
	hot, ok := branchTarget(entry, word)
	first, second := site-12, site-8
	delta := hot - first
	coldDelta := entry + 4 - second
	if !ok || hot <= entry+4 || hot >= len(code) || delta%4 != 0 || delta/4 < -(1<<18) || delta/4 >= 1<<18 || coldDelta/4 < -(1<<25) || coldDelta/4 >= 1<<25 {
		return false
	}
	binary.LittleEndian.PutUint32(code[first:], word&^(0x7ffff<<5)|(uint32(delta/4)&0x7ffff)<<5)
	binary.LittleEndian.PutUint32(code[second:], 0x14000000|uint32(coldDelta/4)&0x3ffffff)
	return true
}

// Every incoming parameter has a permanent integer local home. A self-tail
// transfer can assign those homes directly, then re-enter before declared-local
// initialization rather than shuttling through the public argument registers.
func (f *zT1Body) selfTailLocalEntry() int {
	if f.entryLocalsInit == 0 {
		return 0
	}
	for i := range f.ft.Params {
		if _, floating, ok := f.pinReg(i); !ok || floating {
			return 0
		}
	}
	return f.entryLocalsInit
}
