// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

func funcHintStorageBytes(hints []funcHints, sidecar funcHintSidecar) (headers, sidecars uint64) {
	headers = uint64(cap(hints)) * uint64(unsafe.Sizeof(funcHints{}))
	sidecars = uint64(cap(sidecar.localScore)+cap(sidecar.localLastGet)+cap(sidecar.localEventMeta))*uint64(unsafe.Sizeof(uint32(0))) +
		uint64(cap(sidecar.sparseGlobals))*uint64(unsafe.Sizeof(shared.GlobalHint{})) +
		uint64(cap(sidecar.residencyShadow))*uint64(unsafe.Sizeof(shared.ResidencyShadowEntry{})) +
		uint64(cap(sidecar.loopIntConsts))*uint64(unsafe.Sizeof(loopIntConstHintEntry{}))
	return
}

// Function pre-scan (OPTIMIZATIONS.md "FuncHints"): one allocation-conscious
// walk collects call/memory shape and loop-weighted hotness scores for register
// pinning. DecodeModule keeps only Func.BodyBytes, so normal decoded modules use
// the byte scanner; programmatically constructed modules that supply decoded
// instructions use the AST scanner.

const (
	loopWeightFactor   = 10
	maxLoopWeightDepth = 6
)

func loopWeight(depth int) int64 {
	if depth > maxLoopWeightDepth {
		depth = maxLoopWeightDepth
	}
	w := int64(1)
	for i := 0; i < depth; i++ {
		w *= loopWeightFactor
	}
	return w
}

type funcHintFlags uint16

const (
	hintHasCall funcHintFlags = 1 << iota
	hintHasTailCall
	hintCallsSelf
	hintTouchesMemory
	hintUsesBulkMem
	hintMutatesTable
	hintGCSharedResolver
	hintHasLoop
	hintHasJumpTableData
	hintHasControlFlow
	hintModuleEH
	hintHasFloatConst
	hintHasSIMD
	hintDeepVariableShift
	hintGCDeferredResolver
	hintIntervalRegionStorage
)

func (f funcHintFlags) has(flag funcHintFlags) bool { return f&flag != 0 }

func (f *funcHintFlags) set(flag funcHintFlags) { *f |= flag }

func (f *funcHintFlags) assign(flag funcHintFlags, value bool) {
	if value {
		*f |= flag
	} else {
		*f &^= flag
	}
}

// funcHints is everything scanFuncBody yields.
type funcHints struct {
	// gcResolverAndRelocs packs a saturated 21-bit GC resolver-site count, three
	// exact flags, and an 8-bit outgoing call-relocation reservation hint.
	gcResolverAndRelocs uint32
	localStart          uint32
	lastGetStartPlus1   uint32 // zero when interval-region side storage was not retained
	globalStart         uint32
	globalCount         uint32

	localCount uint16 // complete parameter-plus-declared-local population
	// flags retain exact call, memory, control, inline-candidacy, and scan-gating
	// facts in the word defined above; no fact is reconstructed heuristically.
	flags funcHintFlags
	// maxControlDepth is the greatest simultaneously open structured-control
	// depth, excluding the implicit function frame. Byte-backed production
	// modules populate it during the existing one-pass hint scan. The byte uses
	// existing alignment padding; 255 is a saturated fallback sentinel.
	maxControlDepth uint8
	// inlineCallSites packs a saturated 6-bit ordinary-call count (0..63), bit 6
	// recording any call from inside a loop, and bit 7 recording any return_call
	// reference to this local function.
	inlineCallSites uint8
	// Saturated sizing hint only; stable arena growth handles underestimates.
	// Uses the final two padding bytes, without widening the retained header.
	immediateFreeOps uint16
}

const (
	// The resolver-site count is a saturated sizing hint. Its upper three bits
	// record exact side-storage and dynamic-call facts without widening the header.
	gcResolverSiteMask         = uint32(1<<21 - 1)
	wideLocalScoreMask         = uint32(1 << 21)
	nonDirectCallMask          = uint32(1 << 22)
	unsupportedDynamicCallMask = uint32(1 << 23)
)

func (h funcHints) hasWideLocalScores() bool { return h.gcResolverAndRelocs&wideLocalScoreMask != 0 }
func (h *funcHints) setWideLocalScores(enabled bool) {
	if enabled {
		h.gcResolverAndRelocs |= wideLocalScoreMask
	} else {
		h.gcResolverAndRelocs &^= wideLocalScoreMask
	}
}

func (h *funcHints) addGCResolverSite() {
	if h.gcResolverAndRelocs&gcResolverSiteMask != gcResolverSiteMask {
		h.gcResolverAndRelocs++
	}
}

func (h *funcHints) addCallRelocSite() {
	if h.gcResolverAndRelocs>>24 != ^uint32(0)>>24 {
		h.gcResolverAndRelocs += 1 << 24
	}
}

func (h funcHints) gcResolverSiteCount() uint32 { return h.gcResolverAndRelocs & gcResolverSiteMask }
func (h funcHints) callRelocSiteCount() uint8   { return uint8(h.gcResolverAndRelocs >> 24) }

func (h funcHints) hasNonDirectCall() bool {
	return h.gcResolverAndRelocs&nonDirectCallMask != 0
}

func (h *funcHints) markNonDirectCall() {
	h.gcResolverAndRelocs |= nonDirectCallMask
}

func (h funcHints) hasUnsupportedDynamicCall() bool {
	return h.gcResolverAndRelocs&unsupportedDynamicCallMask != 0
}

func (h *funcHints) markUnsupportedDynamicCall() {
	h.gcResolverAndRelocs |= unsupportedDynamicCallMask
}

// funcHintView reconstructs scan/compile slices on the stack. Only funcHints is
// retained per function; all variable-length data lives in one module sidecar.
type funcHintView struct {
	funcHints
	entryInitialized uint64 // scan-local view; compilation decodes bits during pin planning
	nLocals          int
	localScore       []uint32
	localLastGet     []uint32
	sparseGlobals    []shared.GlobalHint
	localEvents      *shared.LocalEventTape // scan-only, never copied into funcHints
	localEventMeta   uint32                 // reconstructed from the sparse sidecar
	residencyShadow  shared.ResidencyShadowSummary
	loopIntConsts    *loopIntConstHintEntry
}

type loopIntConstHintEntry struct {
	function uint32
	bits     [2]int64
	count    uint8
}

type funcHintSidecar struct {
	localScore           []uint32
	localLastGet         []uint32
	localEventMeta       []uint32 // ordered localStart, packed event summary pairs
	sparseGlobals        []shared.GlobalHint
	residencyShadow      []shared.ResidencyShadowEntry
	loopIntConsts        []loopIntConstHintEntry
	privateGlobalOwner   []int32
	globalInitOnlyWriter []int32
	startGlobalConsts    []shared.StartGlobalConst
	startReachable       []bool
	startFuncIdx         int
	arena                *coreruntime.ScratchArena
}

func (s *funcHintSidecar) close() {
	if s != nil && s.arena != nil {
		_ = s.arena.Close()
		s.arena = nil
	}
}

const maxScoredLocals = 512

func retainedLocalScoreCount(h funcHints) int {
	n := int(h.localCount)
	if n > maxScoredLocals && !h.flags.has(hintIntervalRegionStorage) && !h.hasWideLocalScores() {
		return maxScoredLocals
	}
	return n
}

func (s funcHintSidecar) view(h funcHints) funcHintView {
	return s.viewAt(h, -1)
}

func (s funcHintSidecar) viewAt(h funcHints, function int) funcHintView {
	nLocals := int(h.localCount)
	localStart := int(h.localStart)
	localEnd := localStart + retainedLocalScoreCount(h)
	var localLastGet []uint32
	if h.lastGetStartPlus1 != 0 {
		lastGetStart := int(h.lastGetStartPlus1 - 1)
		localLastGet = s.localLastGet[lastGetStart : lastGetStart+nLocals]
	}
	globalStart := int(h.globalStart)
	globalEnd := globalStart + int(h.globalCount)
	eventMeta := shared.FindLocalEventMeta(s.localEventMeta, h.localStart)
	shadow := shared.FindResidencyShadow(s.residencyShadow, h.localStart)
	var localScoreSlice []uint32
	if localEnd <= len(s.localScore) {
		localScoreSlice = s.localScore[localStart:localEnd]
	}
	view := funcHintView{
		funcHints:       h,
		nLocals:         nLocals,
		localScore:      localScoreSlice,
		localLastGet:    localLastGet,
		sparseGlobals:   s.sparseGlobals[globalStart:globalEnd],
		localEventMeta:  eventMeta,
		residencyShadow: shadow,
	}
	if function < 0 || !h.flags.has(hintHasLoop) || len(s.loopIntConsts) == 0 {
		return view
	}
	lo, hi := 0, len(s.loopIntConsts)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if int(s.loopIntConsts[mid].function) < function {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(s.loopIntConsts) && int(s.loopIntConsts[lo].function) == function {
		view.loopIntConsts = &s.loopIntConsts[lo]
	}
	return view
}

func (h *funcHints) noteDeepVariableShift() { h.flags.set(hintDeepVariableShift) }

func (h funcHints) hasDeepVariableShift() bool { return h.flags.has(hintDeepVariableShift) }

const (
	fixedScratchLeaseMask  = uint16(1 << 15)
	funcEHOpsHintMask      = uint16(1 << 14)
	funcTailCallHintMask   = uint16(1 << 13)
	funcNestedLoopHintMask = uint16(1 << 12)
	immFreeCountMask       = uint16(1<<12 - 1)
)

func (h funcHints) hasNestedLoop() bool {
	return h.immediateFreeOps&funcNestedLoopHintMask != 0
}

func (h *funcHints) markNestedLoop() {
	h.immediateFreeOps |= funcNestedLoopHintMask
}

func (h *funcHints) noteFixedScratchLease() { h.immediateFreeOps |= fixedScratchLeaseMask }

func (h funcHints) hasFixedScratchLease() bool {
	return h.immediateFreeOps&fixedScratchLeaseMask != 0
}

func (h funcHints) hasFuncEHOps() bool {
	return h.immediateFreeOps&funcEHOpsHintMask != 0
}

func (h funcHints) hasFuncTailCall() bool {
	return h.immediateFreeOps&funcTailCallHintMask != 0
}

func (h funcHints) immediateFreeOpCount() uint16 {
	return h.immediateFreeOps & immFreeCountMask
}

func (h *funcHints) noteControlDepth(depth int) {
	if depth >= 255 {
		h.maxControlDepth = 255
	} else if d := uint8(depth); d > h.maxControlDepth {
		h.maxControlDepth = d
	}
}

const (
	localEventCountMask = uint32(1<<17 - 1)
	localEventOverflow  = uint32(1 << 17)
)

func (h *funcHintView) setLocalEventSummary(count int, overflow bool) {
	if count > int(localEventCountMask) {
		count = int(localEventCountMask)
	}
	h.localEventMeta = uint32(count)
	if overflow {
		h.localEventMeta |= localEventOverflow
	}
}

func (h funcHintView) localEventCount() int { return int(h.localEventMeta & localEventCountMask) }
func (h funcHintView) localEventOverflowed() bool {
	return h.localEventMeta&localEventOverflow != 0
}

func (h *funcHintView) noteLocalEvent(kind shared.LocalEventKind, local uint32, depth int) {
	if h.localEvents == nil {
		return
	}
	if local > uint32(^uint16(0)-1) {
		h.localEvents.Overflow = true
		return
	}
	h.localEvents.Append(kind, uint16(local), depth)
}

func (h *funcHintView) noteBoundaryEvent(kind shared.LocalEventKind, depth int) {
	if h.localEvents != nil {
		h.localEvents.Append(kind, shared.NoLocal, depth)
	}
}

func newFuncHints(nLocals, nGlobals int) funcHintView {
	h := funcHintsWithStorage(make([]uint32, nLocals))
	h.localLastGet = make([]uint32, nLocals)
	h.localCount = uint16(nLocals)
	h.nLocals = nLocals
	return h
}

func funcHintsWithStorage(localScore []uint32) funcHintView {
	return funcHintView{nLocals: len(localScore), localScore: localScore}
}

const (
	localScoreEntryInitialized = uint32(1 << 31)
	localScoreHotnessMask      = localScoreEntryInitialized - 1
)

func localHotness(score uint32) uint32 { return score & localScoreHotnessMask }

func (h *funcHintView) markEntryInitialized(idx uint32) {
	if idx >= 64 || int(idx) >= len(h.localScore) {
		return
	}
	h.entryInitialized |= uint64(1) << idx
	h.localScore[idx] |= localScoreEntryInitialized
}

func finishGlobalHints(h funcHintView, accum *shared.GlobalHintAccumulator) funcHintView {
	h.sparseGlobals = accum.AppendTo(h.sparseGlobals[:0])
	h.globalCount = uint32(len(h.sparseGlobals))
	return h
}

func addHotness(scores []uint32, idx uint32, delta int64) {
	if int(idx) >= len(scores) || delta <= 0 {
		return
	}
	flags, score := scores[idx]&^localScoreHotnessMask, localHotness(scores[idx])
	if uint64(score)+uint64(delta) >= uint64(localScoreHotnessMask) {
		scores[idx] = flags | localScoreHotnessMask
	} else {
		scores[idx] = flags | (score + uint32(delta))
	}
}

func addGlobalHotness(accum *shared.GlobalHintAccumulator, idx uint32, delta int64) {
	accum.Add(idx, delta)
}

func markGlobalEligible(accum *shared.GlobalHintAccumulator, idx uint32) {
	accum.MarkEligible(idx)
}

type immutableTableHint struct {
	local           bool
	internalEntries bool
	// Temporary proof fields occupy existing padding and are cleared before publication.
	proofState        uint8
	lastType          uint32
	typeKey           uint64
	typed             bool
	monomorphicTarget int // local function index when every non-null entry is identical; -1 otherwise
}

type globalEligibilityTracker struct {
	marks   []uint32
	epoch   uint32
	globals []uint32
	frames  []globalEligibilityFrame
}

type globalEligibilityFrame struct {
	start int
	epoch uint32
}

func newGlobalEligibilityTracker(nGlobals int) globalEligibilityTracker {
	return globalEligibilityTracker{marks: make([]uint32, nGlobals)}
}

func (t *globalEligibilityTracker) reset() {
	t.globals = t.globals[:0]
	t.frames = t.frames[:0]
}

func (t *globalEligibilityTracker) push() int {
	t.epoch++
	if t.epoch == 0 {
		for i := range t.marks {
			t.marks[i] = 0
		}
		t.epoch = 1
	}
	t.frames = append(t.frames, globalEligibilityFrame{start: len(t.globals), epoch: t.epoch})
	return len(t.frames) - 1
}

func (t *globalEligibilityTracker) add(frame int, global uint32) {
	if frame < 0 || frame >= len(t.frames) || int(global) >= len(t.marks) {
		return
	}
	epoch := t.frames[frame].epoch
	if t.marks[global] == epoch {
		return
	}
	t.marks[global] = epoch
	t.globals = append(t.globals, global)
}

func (t *globalEligibilityTracker) globalsIn(frame int) []uint32 {
	if frame < 0 || frame >= len(t.frames) {
		return nil
	}
	return t.globals[t.frames[frame].start:]
}

func (t *globalEligibilityTracker) pop(frame int) {
	if frame < 0 || frame != len(t.frames)-1 {
		return
	}
	start := t.frames[frame].start
	t.globals = t.globals[:start]
	t.frames = t.frames[:frame]
}

// scanFuncBody chooses the byte-backed scanner used for decoded modules, falling
// back to the AST scanner for tests or callers that construct Func.Body directly.
func scanFuncBody(fn wasm.Func, nLocals, nGlobals int, selfIdx uint32) (funcHintView, error) {
	h := newFuncHints(nLocals, nGlobals)
	elig := newGlobalEligibilityTracker(nGlobals)
	var accum shared.GlobalHintAccumulator
	accum.Reset(nGlobals)
	h, err := scanFuncBodyIntoMemory64WithModuleCalls(fn, nLocals, nGlobals, selfIdx, h, &elig, false, nil, nil, nil, false, nil, 0, &accum)
	return finishGlobalHints(h, &accum), err
}

func scanFuncBodyIntoMemory64WithModuleCalls(fn wasm.Func, nLocals, nGlobals int, selfIdx uint32, h funcHintView, elig *globalEligibilityTracker, memory64 bool, m *wasm.Module, classifier *wasm.ModuleInstructionClassifier, gcTypeLayouts []codegen.GCTypeLayout, gcStructHelpers bool, moduleHints []funcHints, importedFuncs int, globalHints *shared.GlobalHintAccumulator) (funcHintView, error) {
	if len(fn.BodyBytes) != 0 {
		return scanBodyBytesIntoMemory64WithModuleCalls(fn.BodyBytes, nLocals, nGlobals, selfIdx, h, elig, memory64, m, classifier, gcTypeLayouts, gcStructHelpers, moduleHints, nil, importedFuncs, globalHints)
	}
	return scanBodyInto(fn.Body, nLocals, nGlobals, selfIdx, h, elig, m, gcTypeLayouts, gcStructHelpers, globalHints), nil
}

func (s *byteBodyScanner) scanFuncBodyWithLoopIntConsts(fn wasm.Func, nLocals, nGlobals int, selfIdx uint32, h funcHintView, elig *globalEligibilityTracker, memory64 bool, m *wasm.Module, classifier *wasm.ModuleInstructionClassifier, gcTypeLayouts []codegen.GCTypeLayout, gcStructHelpers bool, moduleHints []funcHints, importedFuncs int, globalHints *shared.GlobalHintAccumulator, collect bool) (funcHintView, [2]int64, uint8, error) {
	if len(fn.BodyBytes) == 0 {
		view := scanBodyInto(fn.Body, nLocals, nGlobals, selfIdx, h, elig, m, gcTypeLayouts, gcStructHelpers, globalHints)
		return view, [2]int64{}, 0, nil
	}
	return s.scanBodyBytesWithLoopIntConsts(fn.BodyBytes, nLocals, nGlobals, selfIdx, h, elig, memory64, m, classifier, gcTypeLayouts, gcStructHelpers, moduleHints, nil, importedFuncs, globalHints, collect)
}

func gcOrAtomicInstructionMayCall(kind wasm.InstrKind, gcStructHelpers bool) bool {
	switch kind {
	case wasm.InstrStructNew, wasm.InstrStructNewDefault, wasm.InstrStructNewDesc, wasm.InstrStructNewDefaultDesc,
		wasm.InstrStructGet, wasm.InstrStructGetS, wasm.InstrStructGetU, wasm.InstrStructAtomicGet, wasm.InstrStructAtomicGetS, wasm.InstrStructAtomicGetU, wasm.InstrStructSet,
		wasm.InstrArrayNew, wasm.InstrArrayNewDefault, wasm.InstrArrayNewFixed, wasm.InstrArrayNewData, wasm.InstrArrayNewElem,
		wasm.InstrArrayGet, wasm.InstrArrayGetS, wasm.InstrArrayGetU, wasm.InstrArraySet, wasm.InstrArrayLen,
		wasm.InstrArrayFill, wasm.InstrArrayCopy, wasm.InstrArrayInitData, wasm.InstrArrayInitElem,
		wasm.InstrMemoryAtomicNotify, wasm.InstrMemoryAtomicWait32, wasm.InstrMemoryAtomicWait64:
		return true
	case wasm.InstrRefGetDesc, wasm.InstrRefTest, wasm.InstrRefCast, wasm.InstrRefTestDesc, wasm.InstrRefCastDescEq, wasm.InstrBrOnCast, wasm.InstrBrOnCastFail,
		wasm.InstrAnyConvertExtern, wasm.InstrExternConvertAny, wasm.InstrRefI31, wasm.InstrI31GetS, wasm.InstrI31GetU:
		return gcStructHelpers
	default:
		return false
	}
}

func directGCResolverInstruction(m *wasm.Module, gcTypeLayouts []codegen.GCTypeLayout, kind wasm.InstrKind, typeIndex, fieldIndex uint32) bool {
	if m == nil {
		switch kind {
		case wasm.InstrStructGet, wasm.InstrStructGetS, wasm.InstrStructGetU, wasm.InstrStructSet,
			wasm.InstrArrayGet, wasm.InstrArrayGetS, wasm.InstrArrayGetU, wasm.InstrArraySet, wasm.InstrArrayLen:
			return true
		default:
			return false
		}
	}
	switch kind {
	case wasm.InstrStructGet, wasm.InstrStructGetS, wasm.InstrStructGetU, wasm.InstrStructSet:
		if int(typeIndex) < len(gcTypeLayouts) {
			layout := gcTypeLayouts[typeIndex]
			if layout.Type != nil && layout.Type.Comp.Kind == wasm.CompStruct && int(fieldIndex) < len(layout.FieldLayout) {
				_, ok := directGCScalarStorage(layout.Type.Comp.Fields[fieldIndex].Storage())
				return ok && layout.Type.Final
			}
		}
		_, _, final, ok := directGCStructLayout(m, typeIndex, fieldIndex)
		return ok && final
	case wasm.InstrArrayGet, wasm.InstrArrayGetS, wasm.InstrArrayGetU, wasm.InstrArraySet:
		if int(typeIndex) < len(gcTypeLayouts) {
			layout := gcTypeLayouts[typeIndex]
			if layout.Type != nil && layout.Type.Comp.Kind == wasm.CompArray {
				_, ok := directGCScalarStorage(layout.Type.Comp.Array.Storage())
				return ok && layout.Type.Final
			}
		}
		_, final, ok := directGCArrayLayout(m, typeIndex)
		return ok && final
	case wasm.InstrArrayLen:
		// array.len has no type immediate. Exact-local dataflow may still select the
		// direct path, but counting it here can turn one real site plus one abstract
		// helper site into a code-growing shared island. Keep the crossover strict.
		return false
	default:
		return false
	}
}

// Count only constant numeric fills that lowering can turn into native stores.
// Dynamic and helper-only fills must not force a shared resolver island.
func directGCArrayFillResolver(m *wasm.Module, layouts []codegen.GCTypeLayout, typeIndex uint32, count int32) bool {
	var scalar directGCScalar
	var final, ok bool
	if int(typeIndex) < len(layouts) && layouts[typeIndex].Type != nil {
		t := layouts[typeIndex].Type
		if t.Comp.Kind != wasm.CompArray {
			return false
		}
		scalar, ok = directGCScalarStorage(t.Comp.Array.Storage())
		final = t.Final
	} else {
		if m == nil {
			return false
		}
		scalar, final, ok = directGCArrayLayout(m, typeIndex)
	}
	return ok && final && directGCArrayFillCount(uint32(count), scalar.size)
}

// scanBody performs the AST pre-scan walk. selfIdx is the function's global
// function index (for callsSelf).
func scanBody(body wasm.Expr, nLocals, nGlobals int, selfIdx uint32) funcHintView {
	h := newFuncHints(nLocals, nGlobals)
	elig := newGlobalEligibilityTracker(nGlobals)
	var accum shared.GlobalHintAccumulator
	accum.Reset(nGlobals)
	return finishGlobalHints(scanBodyInto(body, nLocals, nGlobals, selfIdx, h, &elig, nil, nil, false, &accum), &accum)
}

func noteASTPhysicalEvent(h *funcHintView, kind wasm.InstrKind, depth int, gcStructHelpers bool) {
	var event shared.LocalEventKind
	switch kind {
	case wasm.InstrBlock, wasm.InstrTryTable:
		event = shared.LocalEventBlock
	case wasm.InstrLoop:
		event = shared.LocalEventLoop
	case wasm.InstrIf:
		event = shared.LocalEventIf
	case wasm.InstrBr, wasm.InstrBrIf, wasm.InstrBrTable, wasm.InstrReturn:
		event = shared.LocalEventBranch
	case wasm.InstrCall, wasm.InstrCallIndirect, wasm.InstrReturnCall,
		wasm.InstrReturnCallIndirect, wasm.InstrCallRef, wasm.InstrReturnCallRef:
		event = shared.LocalEventCall
	case wasm.InstrGlobalSet, wasm.InstrTableSet, wasm.InstrMemoryGrow,
		wasm.InstrMemoryInit, wasm.InstrMemoryCopy, wasm.InstrMemoryFill,
		wasm.InstrTableInit, wasm.InstrTableCopy, wasm.InstrTableGrow, wasm.InstrTableFill:
		event = shared.LocalEventInvalidate
	case wasm.InstrI64MulWideS, wasm.InstrI64MulWideU:
		if buildfeatures.WideArithmetic == 0 {
			return
		}
		event = shared.LocalEventFixedReg
		h.noteFixedScratchLease()
	case wasm.InstrI32DivS, wasm.InstrI32DivU, wasm.InstrI32RemS, wasm.InstrI32RemU,
		wasm.InstrI32Shl, wasm.InstrI32ShrS, wasm.InstrI32ShrU, wasm.InstrI32Rotl, wasm.InstrI32Rotr,
		wasm.InstrI64DivS, wasm.InstrI64DivU, wasm.InstrI64RemS, wasm.InstrI64RemU,
		wasm.InstrI64Shl, wasm.InstrI64ShrS, wasm.InstrI64ShrU, wasm.InstrI64Rotl, wasm.InstrI64Rotr:
		event = shared.LocalEventFixedReg
	default:
		if gcOrAtomicInstructionMayCall(kind, gcStructHelpers) {
			event = shared.LocalEventCollection
		} else if wasm.IsSIMDValidationInstructionKind(kind) {
			event = shared.LocalEventPressure
		} else {
			return
		}
	}
	switch kind {
	case wasm.InstrI32DivS, wasm.InstrI32DivU, wasm.InstrI32RemS, wasm.InstrI32RemU,
		wasm.InstrI64DivS, wasm.InstrI64DivU, wasm.InstrI64RemS, wasm.InstrI64RemU:
		h.noteFixedScratchLease()
	}
	h.noteBoundaryEvent(event, depth)
}

func scanBodyInto(body wasm.Expr, nLocals, nGlobals int, selfIdx uint32, h funcHintView, elig *globalEligibilityTracker, m *wasm.Module, gcTypeLayouts []codegen.GCTypeLayout, gcStructHelpers bool, globalHints *shared.GlobalHintAccumulator) funcHintView {
	elig.reset()
	// walk returns whether the subtree contains a call. curLoop identifies the
	// innermost enclosing loop whose globals are being considered for eligibility.
	var walk func(instrs []wasm.Instruction, depth int, curLoop int) bool
	walk = func(instrs []wasm.Instruction, depth int, curLoop int) bool {
		w := loopWeight(depth)
		sub := false
		for i := range instrs {
			in := &instrs[i]
			noteASTPhysicalEvent(&h, in.Kind, depth, gcStructHelpers)
			if in.Kind == wasm.InstrF32Const || in.Kind == wasm.InstrF64Const {
				h.flags.set(hintHasFloatConst)
			}
			if wasm.IsSIMDValidationInstructionKind(in.Kind) {
				h.flags.set(hintHasSIMD)
			}
			if shared.InstructionNeedsEHFrame(0, in.Kind) {
				h.flags.set(hintModuleEH)
			}
			if gcOrAtomicInstructionMayCall(in.Kind, gcStructHelpers) || shared.SharedMemoryGrowMayCall(m, in.Kind, in.Index) {
				h.flags.set(hintHasCall)
				h.markUnsupportedDynamicCall()
				sub = true
			}
			if shared.InstructionNeedsInlineBoundary(0, in.Kind) {
				h.flags.set(hintHasControlFlow)
				if in.Kind == wasm.InstrLoop {
					h.flags.set(hintHasLoop)
				} else if in.Kind == wasm.InstrBrTable && len(in.Indices()) >= brTableJumpMin {
					h.flags.set(hintHasJumpTableData)
				}
			}
			switch in.Kind {
			case wasm.InstrCall, wasm.InstrReturnCall, wasm.InstrCallRef, wasm.InstrReturnCallRef:
				sub = true
				h.flags.set(hintHasCall)
				if in.Kind == wasm.InstrCallRef || in.Kind == wasm.InstrReturnCallRef {
					h.markNonDirectCall()
					h.markUnsupportedDynamicCall()
				}
				if in.Kind == wasm.InstrReturnCall || in.Kind == wasm.InstrReturnCallRef {
					h.flags.set(hintHasTailCall)
				}
				if in.Kind == wasm.InstrCall && in.Index == selfIdx {
					h.flags.set(hintCallsSelf)
				}
			case wasm.InstrCallIndirect, wasm.InstrReturnCallIndirect:
				sub = true
				h.flags.set(hintHasCall)
				h.markNonDirectCall()
				if in.Kind == wasm.InstrReturnCallIndirect {
					h.flags.set(hintHasTailCall)
				}
			case wasm.InstrLocalGet:
				if int(in.Index) < nLocals {
					h.noteLocalEvent(shared.LocalEventRead, in.Index, depth)
					addHotness(h.localScore, in.Index, w)
				}
			case wasm.InstrLocalSet, wasm.InstrLocalTee:
				if int(in.Index) < nLocals {
					h.noteLocalEvent(shared.LocalEventDefine, in.Index, depth)
					addHotness(h.localScore, in.Index, 2*w)
				}
			case wasm.InstrGlobalGet, wasm.InstrGlobalSet:
				if int(in.Index) < nGlobals {
					if in.Kind == wasm.InstrGlobalSet {
						addGlobalHotness(globalHints, in.Index, 2*w)
						globalHints.MarkWritten(in.Index)
					} else {
						addGlobalHotness(globalHints, in.Index, w)
					}
					elig.add(curLoop, in.Index)
				}
			case wasm.InstrLoop:
				loop := elig.push()
				if walk(in.Body().Instrs, depth+1, loop) {
					sub = true // call inside: its globals are not eligible
				} else {
					for _, g := range elig.globalsIn(loop) {
						markGlobalEligible(globalHints, g)
					}
				}
				elig.pop(loop)
				h.noteBoundaryEvent(shared.LocalEventEnd, depth)
			case wasm.InstrBlock, wasm.InstrTryTable:
				if walk(in.Body().Instrs, depth, curLoop) {
					sub = true
				}
				h.noteBoundaryEvent(shared.LocalEventEnd, depth)
			case wasm.InstrIf:
				if walk(in.Then(), depth, curLoop) {
					sub = true
				}
				h.noteBoundaryEvent(shared.LocalEventElse, depth)
				if walk(in.Else(), depth, curLoop) {
					sub = true
				}
				h.noteBoundaryEvent(shared.LocalEventEnd, depth)
			case wasm.InstrMemoryInit, wasm.InstrMemoryCopy, wasm.InstrMemoryFill:
				h.flags.set(hintUsesBulkMem | hintTouchesMemory)
			case wasm.InstrStructNew, wasm.InstrStructNewDefault, wasm.InstrStructGet, wasm.InstrStructGetS, wasm.InstrStructGetU, wasm.InstrStructSet:
				if directGCResolverInstruction(m, gcTypeLayouts, in.Kind, in.Index, in.Index2) {
					h.addGCResolverSite()
				}
			case wasm.InstrArrayGet, wasm.InstrArrayGetS, wasm.InstrArrayGetU, wasm.InstrArraySet, wasm.InstrArrayLen:
				if directGCResolverInstruction(m, gcTypeLayouts, in.Kind, in.Index, in.Index2) {
					h.addGCResolverSite()
				}
			case wasm.InstrArrayFill:
				if i > 0 && instrs[i-1].Kind == wasm.InstrI32Const && directGCArrayFillResolver(m, gcTypeLayouts, in.Index, instrs[i-1].I32) {
					h.addGCResolverSite()
				}
			case wasm.InstrTableSet, wasm.InstrTableInit, wasm.InstrTableCopy,
				wasm.InstrTableGrow, wasm.InstrTableFill:
				h.flags.set(hintMutatesTable)
			default:
				if instrTouchesMemory(in.Kind) {
					h.flags.set(hintTouchesMemory)
				}
			}
		}
		return sub
	}
	walk(body.Instrs, 0, -1)
	return h
}

func scanFuncGlobalScores(m *wasm.Module, classifier *wasm.ModuleInstructionClassifier, fn wasm.Func, nGlobals int, add func(g uint32, score int64)) error {
	if len(fn.BodyBytes) != 0 {
		return scanBodyBytesGlobalScores(m, classifier, fn.BodyBytes, nGlobals, add)
	}
	scanBodyGlobalScores(fn.Body, nGlobals, add)
	return nil
}

func scanBodyGlobalScores(body wasm.Expr, nGlobals int, add func(g uint32, score int64)) {
	var walk func(instrs []wasm.Instruction, depth int)
	walk = func(instrs []wasm.Instruction, depth int) {
		w := loopWeight(depth)
		for i := range instrs {
			in := &instrs[i]
			switch in.Kind {
			case wasm.InstrGlobalGet, wasm.InstrGlobalSet:
				if int(in.Index) < nGlobals {
					score := w
					if in.Kind == wasm.InstrGlobalSet {
						score = 2 * w
					}
					add(in.Index, score)
				}
			case wasm.InstrLoop:
				walk(in.Body().Instrs, depth+1)
			case wasm.InstrBlock, wasm.InstrTryTable:
				walk(in.Body().Instrs, depth)
			case wasm.InstrIf:
				walk(in.Then(), depth)
				walk(in.Else(), depth)
			}
		}
	}
	walk(body.Instrs, 0)
}

func scanBodyBytesGlobalScores(m *wasm.Module, classifier *wasm.ModuleInstructionClassifier, body []byte, nGlobals int, add func(g uint32, score int64)) error {
	r := wasm.ReaderFrom(body)
	var cached wasm.ModuleInstructionClassifier
	if classifier != nil {
		cached = *classifier
	} else {
		cached = wasm.NewModuleInstructionClassifier(m, true)
	}
	s := globalScoreByteScanner{r: byteScanReader{Reader: r}, nGlobals: nGlobals, add: add, m: m, classifier: cached}
	term, err := s.scanExpr()
	if err != nil {
		return err
	}
	if term != 0x0b || s.r.has() {
		return s.r.err(wasm.ErrInvalidInstruction, s.r.off())
	}
	return nil
}

type globalScoreByteScanner struct {
	r          byteScanReader
	nGlobals   int
	add        func(g uint32, score int64)
	m          *wasm.Module
	classifier wasm.ModuleInstructionClassifier
}

func (s *globalScoreByteScanner) scanExpr() (byte, error) {
	const (
		frameBlock  uint8 = 0
		frameLoop   uint8 = 1
		frameIfThen uint8 = 2
	)
	var inlineFrames [64]uint8
	var overflow []uint8
	depth, loopDepth := 0, 0
	var imm wasm.InstructionImmediate
	for {
		op, err := s.r.byte()
		if err != nil {
			return 0, err
		}
		switch op {
		case 0x0b: // end
			if depth == 0 {
				return op, nil
			}
			depth--
			var frame uint8
			if depth < len(inlineFrames) {
				frame = inlineFrames[depth]
			} else {
				frame = overflow[depth-len(inlineFrames)]
			}
			if frame == frameLoop {
				loopDepth--
			}
		case 0x05: // else
			if depth == 0 {
				return op, s.r.err(wasm.ErrInvalidInstruction, s.r.off()-1)
			}
			idx := depth - 1
			if idx < len(inlineFrames) {
				if inlineFrames[idx] != frameIfThen {
					return op, s.r.err(wasm.ErrInvalidInstruction, s.r.off()-1)
				}
				inlineFrames[idx] = frameBlock
			} else {
				oIdx := idx - len(inlineFrames)
				if overflow[oIdx] != frameIfThen {
					return op, s.r.err(wasm.ErrInvalidInstruction, s.r.off()-1)
				}
				overflow[oIdx] = frameBlock
			}
		case 0x02, 0x03, 0x04, 0x1f: // block, loop, if, try_table
			if err := s.classifyInstructionInto(op, &imm); err != nil {
				return 0, err
			}
			if depth >= 20000 {
				return 0, s.r.err(wasm.ErrInstructionNestingLimitExceeded, s.r.off())
			}
			frame := frameBlock
			if op == 0x03 {
				frame = frameLoop
				loopDepth++
			} else if op == 0x04 {
				frame = frameIfThen
			}
			if depth < len(inlineFrames) {
				inlineFrames[depth] = frame
			} else {
				oIdx := depth - len(inlineFrames)
				if oIdx < len(overflow) {
					overflow[oIdx] = frame
				} else {
					overflow = append(overflow, frame)
				}
			}
			depth++
		case 0x23, 0x24: // global.get/set
			err := s.classifyInstructionInto(op, &imm)
			if err != nil {
				return 0, err
			}
			idx := imm.Index
			if int(idx) < s.nGlobals {
				score := loopWeight(loopDepth)
				if op == 0x24 {
					score *= 2
				}
				s.add(idx, score)
			}
		default:
			if err := s.classifyInstructionInto(op, &imm); err != nil {
				return 0, err
			}
		}
	}
}

func (s *globalScoreByteScanner) classifyInstructionInto(op byte, imm *wasm.InstructionImmediate) error {
	if s.m != nil {
		return s.classifier.ClassifyInto(&s.r.Reader, op, imm)
	}
	return wasm.ClassifyInstructionImmediateInto(&s.r.Reader, op, imm)
}

// scanBodyBytes performs the same pre-scan over raw expression bytecode without
// allocating Instruction trees. body includes the terminating end opcode and
// excludes local declarations.
func scanBodyBytes(body []byte, nLocals int, nGlobals int, selfIdx uint32) (funcHintView, error) {
	return scanBodyBytesMemory64(body, nLocals, nGlobals, selfIdx, false)
}

func scanBodyBytesMemory64(body []byte, nLocals int, nGlobals int, selfIdx uint32, memory64 bool) (funcHintView, error) {
	h := newFuncHints(nLocals, nGlobals)
	elig := newGlobalEligibilityTracker(nGlobals)
	var accum shared.GlobalHintAccumulator
	accum.Reset(nGlobals)
	h, err := scanBodyBytesIntoMemory64WithModuleCalls(body, nLocals, nGlobals, selfIdx, h, &elig, memory64, nil, nil, nil, false, nil, nil, 0, &accum)
	return finishGlobalHints(h, &accum), err
}

func scanBodyBytesIntoMemory64WithModuleCalls(body []byte, nLocals int, nGlobals int, selfIdx uint32, h funcHintView, elig *globalEligibilityTracker, memory64 bool, m *wasm.Module, classifier *wasm.ModuleInstructionClassifier, gcTypeLayouts []codegen.GCTypeLayout, gcStructHelpers bool, moduleHints []funcHints, parallelCalls []parallelCalleeHints, importedFuncs int, globalHints *shared.GlobalHintAccumulator, collectLoopIntConsts ...bool) (funcHintView, error) {
	var s byteBodyScanner
	view, _, _, err := s.scanBodyBytesWithLoopIntConsts(body, nLocals, nGlobals, selfIdx, h, elig, memory64, m, classifier, gcTypeLayouts, gcStructHelpers, moduleHints, parallelCalls, importedFuncs, globalHints, len(collectLoopIntConsts) != 0 && collectLoopIntConsts[0])
	return view, err
}

func (s *byteBodyScanner) scanBodyBytesWithLoopIntConsts(body []byte, nLocals int, nGlobals int, selfIdx uint32, h funcHintView, elig *globalEligibilityTracker, memory64 bool, m *wasm.Module, classifier *wasm.ModuleInstructionClassifier, gcTypeLayouts []codegen.GCTypeLayout, gcStructHelpers bool, moduleHints []funcHints, parallelCalls []parallelCalleeHints, importedFuncs int, globalHints *shared.GlobalHintAccumulator, collect bool) (funcHintView, [2]int64, uint8, error) {
	elig.reset()
	r := wasm.ReaderFrom(body)
	var cached wasm.ModuleInstructionClassifier
	if classifier != nil {
		cached = *classifier
	} else {
		cached = wasm.NewModuleInstructionClassifier(m, true)
	}
	*s = byteBodyScanner{r: byteScanReader{Reader: r}, h: h, nLocals: nLocals, nGlobals: nGlobals, selfIdx: selfIdx, elig: elig, globalHints: globalHints, entryPrefix: true, memory64: memory64, m: m, classifier: cached, gcTypeLayouts: gcTypeLayouts, gcStructHelpers: gcStructHelpers, moduleHints: moduleHints, parallelCalls: parallelCalls, importedFuncs: importedFuncs, collectLoopIntConsts: collect}
	var called bool
	var term byte
	var err error
	if len(h.localScore) == 0 && h.localEvents == nil && !collect && !memory64 && m != nil && len(gcTypeLayouts) == 0 {
		called, term, err = s.scanExprFastLarge(body)
	} else {
		called, term, err = s.scanExpr()
	}
	if err != nil {
		return s.h, s.selectedLoopIntConsts, s.selectedLoopIntConstN, err
	}
	if called {
		s.h.flags.set(hintHasCall)
	}
	if term != 0x0b || s.r.has() {
		return s.h, s.selectedLoopIntConsts, s.selectedLoopIntConstN, s.r.err(wasm.ErrInvalidInstruction, s.r.off())
	}
	if s.loopIntConstN != 0 {
		s.finishLoopIntConsts()
	}
	return s.h, s.selectedLoopIntConsts, s.selectedLoopIntConstN, nil
}

type loopIntConstCandidate struct {
	bits  int64
	score uint64
}

const maxLoopIntConstCandidates = 8

func amd64LoopIntConstNeedsRegister(next byte, bits int64, typ uint8) bool {
	if typ != 2 || fitsImm32(bits) {
		return false
	}
	switch next {
	case 0x7c, 0x7d, 0x7e, 0x83, 0x84, 0x85: // i64 add/sub/mul/and/or/xor
		return true
	default:
		return false
	}
}

func (s *byteBodyScanner) noteLoopIntConst(bits int64, loopDepth int) {
	if loopDepth == 0 {
		return
	}
	score := uint64(loopWeight(loopDepth))
	for i := 0; i < int(s.loopIntConstN); i++ {
		if s.loopIntConsts[i].bits == bits {
			if ^uint64(0)-s.loopIntConsts[i].score < score {
				s.loopIntConsts[i].score = ^uint64(0)
			} else {
				s.loopIntConsts[i].score += score
			}
			return
		}
	}
	if int(s.loopIntConstN) == len(s.loopIntConsts) {
		return
	}
	s.loopIntConsts[s.loopIntConstN] = loopIntConstCandidate{bits: bits, score: score}
	s.loopIntConstN++
}

func (s *byteBodyScanner) finishLoopIntConsts() {
	for out := range s.selectedLoopIntConsts {
		best := -1
		for i := 0; i < int(s.loopIntConstN); i++ {
			if s.loopIntConsts[i].score != 0 && (best < 0 || s.loopIntConsts[i].score > s.loopIntConsts[best].score) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		s.selectedLoopIntConsts[out] = s.loopIntConsts[best].bits
		s.selectedLoopIntConstN++
		s.loopIntConsts[best].score = 0
	}
}

type byteBodyScanner struct {
	r           byteScanReader
	h           funcHintView
	nLocals     int
	nGlobals    int
	selfIdx     uint32
	elig        *globalEligibilityTracker
	globalHints *shared.GlobalHintAccumulator

	entryPrefix           bool
	entrySeen             uint64
	memory64              bool
	m                     *wasm.Module
	classifier            wasm.ModuleInstructionClassifier
	gcTypeLayouts         []codegen.GCTypeLayout
	gcStructHelpers       bool
	moduleHints           []funcHints
	parallelCalls         []parallelCalleeHints
	importedFuncs         int
	collectLoopIntConsts  bool
	loopIntConsts         [maxLoopIntConstCandidates]loopIntConstCandidate
	loopIntConstN         uint8
	selectedLoopIntConsts [2]int64
	selectedLoopIntConstN uint8
}

// Zero marks ordinary opcodes that produce no physical-planning event.
var physicalEventByOpcode = [256]shared.LocalEventKind{
	0x02: shared.LocalEventBlock, 0x1f: shared.LocalEventBlock,
	0x03: shared.LocalEventLoop, 0x04: shared.LocalEventIf,
	0x05: shared.LocalEventElse, 0x0b: shared.LocalEventEnd,
	0x08: shared.LocalEventBranch, 0x09: shared.LocalEventBranch,
	0x0a: shared.LocalEventBranch, 0x0c: shared.LocalEventBranch,
	0x0d: shared.LocalEventBranch, 0x0e: shared.LocalEventBranch, 0x0f: shared.LocalEventBranch,
	0x10: shared.LocalEventCall, 0x11: shared.LocalEventCall,
	0x12: shared.LocalEventCall, 0x13: shared.LocalEventCall,
	0x24: shared.LocalEventInvalidate, 0x26: shared.LocalEventInvalidate, 0x40: shared.LocalEventInvalidate,
	0x6d: shared.LocalEventFixedReg, 0x6e: shared.LocalEventFixedReg,
	0x6f: shared.LocalEventFixedReg, 0x70: shared.LocalEventFixedReg,
	0x74: shared.LocalEventFixedReg, 0x75: shared.LocalEventFixedReg,
	0x76: shared.LocalEventFixedReg, 0x77: shared.LocalEventFixedReg, 0x78: shared.LocalEventFixedReg,
	0x7f: shared.LocalEventFixedReg, 0x80: shared.LocalEventFixedReg,
	0x81: shared.LocalEventFixedReg, 0x82: shared.LocalEventFixedReg,
	0x86: shared.LocalEventFixedReg, 0x87: shared.LocalEventFixedReg,
	0x88: shared.LocalEventFixedReg, 0x89: shared.LocalEventFixedReg, 0x8a: shared.LocalEventFixedReg,
	0xfd: shared.LocalEventPressure,
}

// Keep the common event-free opcode path small enough to inline into the walk.
func (s *byteBodyScanner) notePhysicalEvent(op byte, depth int) {
	if kind := physicalEventByOpcode[op]; kind != 0 {
		s.recordPhysicalEvent(op, kind, depth)
	}
}

func (s *byteBodyScanner) recordPhysicalEvent(op byte, kind shared.LocalEventKind, depth int) {
	if op >= 0x6d && op <= 0x70 || op >= 0x7f && op <= 0x82 {
		s.h.noteFixedScratchLease()
	}
	s.h.noteBoundaryEvent(kind, depth)
}

type amd64ScanFrame struct {
	op               byte
	elsePending      bool
	parentSubHasCall bool
	parentLoop       int
	thisLoop         int
	prevI32          int32
}

// scanExprFastLarge scans a function body in largeFastHints mode (no per-local
// scoring, no local event tape, no loop-int-const collection, no GC layouts,
// 32-bit memory) using direct byte indexing over body.
func (s *byteBodyScanner) scanExprFastLarge(body []byte) (bool, byte, error) {
	var inlineFrames [64]amd64ScanFrame
	var overflow []amd64ScanFrame
	depth, loopDepth, curLoop := 0, 0, -1
	subHasCall := false
	weight := loopWeight(0)
	flags := s.h.flags
	maxDepth := s.h.maxControlDepth
	pos := 0
	n := len(body)
	var prevOp byte
	var prevI32 int32
	for pos < n {
		op := body[pos]
		pos++
		// Fast path: immediate-free scalar ALU/compare/conversion opcodes (~45% of body).
		if op >= 0x45 && op <= 0xc4 {
			prevOp = op
			continue
		}
		switch op {
		case 0x20, 0x21, 0x22: // local.get/set/tee — skip U32 LEB
			if pos < n && body[pos] < 0x80 {
				pos++
			} else {
				for pos < n && body[pos]&0x80 != 0 {
					pos++
				}
				if pos >= n {
					return true, 0, s.r.err(wasm.ErrIndexOutOfBounds, pos)
				}
				pos++
			}
		case 0x41, 0x42: // i32.const / i64.const — skip SLEB
			if pos < n && body[pos] < 0x80 {
				if op == 0x41 {
					v := int32(body[pos])
					if v&0x40 != 0 {
						v |= ^int32(0x7f)
					}
					prevI32 = v
				}
				pos++
			} else {
				for pos < n && body[pos]&0x80 != 0 {
					pos++
				}
				if pos >= n {
					return true, 0, s.r.err(wasm.ErrIndexOutOfBounds, pos)
				}
				pos++
			}
		case 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e:
			// Ordinary scalar memory op: memarg = align(u32) [+ memIdx(u32) if align>=64] + offset(u32).
			if pos+1 < n && body[pos] < 0x40 && body[pos+1] < 0x80 {
				pos += 2
			} else {
				s.r.Reader = wasm.ReaderFrom(body[pos:])
				if err := s.classifier.SkipScalarMemoryImmediate(&s.r.Reader); err != nil {
					return true, 0, err
				}
				pos += s.r.Reader.Offset()
			}
			flags.set(hintTouchesMemory)
		case 0x01, 0x1a, 0x1b: // nop, drop, select
		case 0x0b: // end
			if depth == 0 {
				s.h.flags = flags
				s.h.maxControlDepth = maxDepth
				s.r.Reader = wasm.ReaderFrom(body[pos:])
				return subHasCall, op, nil
			}
			depth--
			var frame amd64ScanFrame
			if depth < len(inlineFrames) {
				frame = inlineFrames[depth]
			} else {
				frame = overflow[depth-len(inlineFrames)]
			}
			if frame.op == 0x03 {
				if !subHasCall {
					for _, g := range s.elig.globalsIn(frame.thisLoop) {
						markGlobalEligible(s.globalHints, g)
					}
				}
				s.elig.pop(frame.thisLoop)
				loopDepth--
				weight = loopWeight(loopDepth)
				curLoop = frame.parentLoop
			}
			subHasCall = frame.parentSubHasCall || subHasCall
			prevOp = frame.op
			prevI32 = frame.prevI32
			continue
		case 0x05: // else
			if depth == 0 {
				return true, op, s.r.err(wasm.ErrInvalidInstruction, pos-1)
			}
			idx := depth - 1
			var frame *amd64ScanFrame
			if idx < len(inlineFrames) {
				frame = &inlineFrames[idx]
			} else {
				frame = &overflow[idx-len(inlineFrames)]
			}
			if !frame.elsePending {
				return true, op, s.r.err(wasm.ErrInvalidInstruction, pos-1)
			}
			frame.elsePending = false
			frame.parentSubHasCall = frame.parentSubHasCall || subHasCall
			subHasCall = false
			prevOp = 0
			prevI32 = 0
			continue
		case 0x02, 0x03, 0x04, 0x1f: // block, loop, if, try_table
			flags.set(hintHasControlFlow)
			if op == 0x03 {
				flags.set(hintHasLoop)
				if loopDepth >= 1 {
					s.h.markNestedLoop()
				}
			} else if op == 0x1f {
				flags.set(hintModuleEH)
				s.h.immediateFreeOps |= funcEHOpsHintMask
			}
			if d := depth + 1; d >= 255 {
				maxDepth = 255
			} else if uint8(d) > maxDepth {
				maxDepth = uint8(d)
			}
			// Fast single-byte blocktype (0x40 void, 0x7c..0x7f scalar valtypes).
			if op != 0x1f && pos < n && (body[pos] == 0x40 || (body[pos] >= 0x7b && body[pos] <= 0x7f)) {
				pos++
			} else {
				s.r.Reader = wasm.ReaderFrom(body[pos:])
				if err := wasm.SkipInstructionImmediate(&s.r.Reader, op); err != nil {
					return true, 0, err
				}
				pos += s.r.Reader.Offset()
			}
			if depth >= 20000 {
				return true, 0, s.r.err(wasm.ErrInstructionNestingLimitExceeded, pos)
			}
			frame := amd64ScanFrame{
				op:               op,
				elsePending:      op == 0x04,
				parentSubHasCall: subHasCall,
				parentLoop:       curLoop,
				thisLoop:         curLoop,
				prevI32:          prevI32,
			}
			if op == 0x03 {
				loop := s.elig.push()
				frame.thisLoop = loop
				curLoop = loop
				loopDepth++
				weight = loopWeight(loopDepth)
			}
			if depth < len(inlineFrames) {
				inlineFrames[depth] = frame
			} else {
				oIdx := depth - len(inlineFrames)
				if oIdx < len(overflow) {
					overflow[oIdx] = frame
				} else {
					overflow = append(overflow, frame)
				}
			}
			depth++
			subHasCall = false
			prevOp = 0
			prevI32 = 0
			continue
		case 0x0c, 0x0d: // br, br_if
			flags.set(hintHasControlFlow)
			if pos < n && body[pos] < 0x80 {
				pos++
			} else {
				for pos < n && body[pos]&0x80 != 0 {
					pos++
				}
				if pos >= n {
					return true, 0, s.r.err(wasm.ErrIndexOutOfBounds, pos)
				}
				pos++
			}
		case 0x00, 0x0f: // unreachable, return
			flags.set(hintHasControlFlow)
		case 0x0e: // br_table
			flags.set(hintHasControlFlow)
			s.r.Reader = wasm.ReaderFrom(body[pos:])
			cnt, err := s.r.U32()
			if err != nil {
				return true, 0, err
			}
			if cnt >= brTableJumpMin {
				flags.set(hintHasJumpTableData)
			}
			for i := uint32(0); i <= cnt; i++ {
				if _, err := s.r.U32(); err != nil {
					return true, 0, err
				}
			}
			pos += s.r.Reader.Offset()
		case 0x10, 0x12: // call, return_call
			var idx uint32
			if pos < n && body[pos] < 0x80 {
				idx = uint32(body[pos])
				pos++
			} else {
				s.r.Reader = wasm.ReaderFrom(body[pos:])
				var err error
				idx, err = s.r.U32()
				if err != nil {
					return true, 0, err
				}
				pos += s.r.Reader.Offset()
			}
			flags.set(hintHasCall)
			subHasCall = true
			if op == 0x12 {
				flags.set(hintHasTailCall)
			}
			if op == 0x10 && idx == s.selfIdx {
				flags.set(hintCallsSelf)
			}
			coldTrap := op == 0x10 && pos < len(body) && body[pos] == 0x00
			s.noteDirectCallRef(idx, op == 0x10, loopDepth > 0, coldTrap)
		case 0x11, 0x13: // call_indirect, return_call_indirect
			s.r.Reader = wasm.ReaderFrom(body[pos:])
			var imm wasm.InstructionImmediate
			if err := s.classifyInstructionInto(op, &imm); err != nil {
				return true, 0, err
			}
			pos += s.r.Reader.Offset()
			flags.set(hintHasCall)
			s.h.markNonDirectCall()
			subHasCall = true
			if op == 0x13 {
				flags.set(hintHasTailCall)
			}
		case 0x14, 0x15: // call_ref, return_call_ref
			s.r.Reader = wasm.ReaderFrom(body[pos:])
			if buildfeatures.TypedFunctionReferences == 0 || buildfeatures.TailCall == 0 && op == 0x15 {
				return true, 0, wasm.SkipInstructionImmediate(&s.r.Reader, op)
			}
			if _, err := s.r.U32(); err != nil {
				return true, 0, err
			}
			pos += s.r.Reader.Offset()
			flags.set(hintHasCall)
			s.h.markNonDirectCall()
			s.h.markUnsupportedDynamicCall()
			subHasCall = true
			if op == 0x15 {
				flags.set(hintHasTailCall)
			}
		case 0x23, 0x24: // global.get/set
			var idx uint32
			if pos < n && body[pos] < 0x80 {
				idx = uint32(body[pos])
				pos++
			} else {
				s.r.Reader = wasm.ReaderFrom(body[pos:])
				var err error
				idx, err = s.r.U32()
				if err != nil {
					return true, 0, err
				}
				pos += s.r.Reader.Offset()
			}
			if int(idx) < s.nGlobals {
				if op == 0x24 {
					addGlobalHotness(s.globalHints, idx, 2*weight)
					s.globalHints.MarkWritten(idx)
				} else {
					addGlobalHotness(s.globalHints, idx, weight)
				}
				s.elig.add(curLoop, idx)
			}
		case 0x43: // f32.const
			flags.set(hintHasFloatConst)
			if pos+4 > n {
				return true, 0, s.r.err(wasm.ErrIndexOutOfBounds, pos)
			}
			pos += 4
		case 0x44: // f64.const
			flags.set(hintHasFloatConst)
			if pos+8 > n {
				return true, 0, s.r.err(wasm.ErrIndexOutOfBounds, pos)
			}
			pos += 8
		case 0x25, 0x26: // table.get/set
			if pos < n && body[pos] < 0x80 {
				pos++
			} else {
				for pos < n && body[pos]&0x80 != 0 {
					pos++
				}
				if pos >= n {
					return true, 0, s.r.err(wasm.ErrIndexOutOfBounds, pos)
				}
				pos++
			}
			if op == 0x26 {
				flags.set(hintMutatesTable)
			}
		case 0xd2, 0xd5, 0xd6: // ref.func, br_on_null, br_on_non_null
			if pos < n && body[pos] < 0x80 {
				pos++
			} else {
				for pos < n && body[pos]&0x80 != 0 {
					pos++
				}
				if pos >= n {
					return true, 0, s.r.err(wasm.ErrIndexOutOfBounds, pos)
				}
				pos++
			}
			if op != 0xd2 {
				flags.set(hintHasControlFlow)
			}
		case 0x3f, 0x40, 0xfc, 0xfd, 0xfe, 0xfb:
			s.h.flags = flags
			s.r.Reader = wasm.ReaderFrom(body[pos:])
			calls, err := s.scanExtendedHint(op, depth, prevOp, prevI32)
			if err != nil {
				return true, 0, err
			}
			flags = s.h.flags
			pos += s.r.Reader.Offset()
			subHasCall = subHasCall || calls
		case 0x08: // throw
			flags.set(hintModuleEH)
			s.r.Reader = wasm.ReaderFrom(body[pos:])
			if _, err := s.r.U32(); err != nil {
				return true, 0, err
			}
			pos += s.r.Reader.Offset()
		case 0x0a: // throw_ref
			flags.set(hintModuleEH)
			s.h.immediateFreeOps |= funcEHOpsHintMask
		default:
			if _, ok := wasm.ImmediateFreeInstructionKind(op); ok {
				break
			}
			s.h.flags = flags
			s.r.Reader = wasm.ReaderFrom(body[pos:])
			if err := s.scanFallbackHint(op); err != nil {
				return true, 0, err
			}
			flags = s.h.flags
			pos += s.r.Reader.Offset()
		}
		prevOp = op
	}
	return true, 0, s.r.err(wasm.ErrIndexOutOfBounds, pos)
}

func (s *byteBodyScanner) scanExpr() (bool, byte, error) {
	var inlineFrames [64]amd64ScanFrame
	var overflow []amd64ScanFrame
	depth, loopDepth, curLoop := 0, 0, -1
	subHasCall := false
	weight := loopWeight(0)
	var prevOp byte
	var prevI32 int32
	var variableShiftDepth uint8
	for {
		op, err := s.r.byte()
		if err != nil {
			return true, 0, err
		}
		s.notePhysicalEvent(op, depth)
		switch op {
		case 0x0b: // end
			if depth == 0 {
				return subHasCall, op, nil
			}
			depth--
			var frame amd64ScanFrame
			if depth < len(inlineFrames) {
				frame = inlineFrames[depth]
			} else {
				frame = overflow[depth-len(inlineFrames)]
			}
			if frame.op == 0x03 {
				if !subHasCall {
					for _, g := range s.elig.globalsIn(frame.thisLoop) {
						markGlobalEligible(s.globalHints, g)
					}
				}
				s.elig.pop(frame.thisLoop)
				loopDepth--
				weight = loopWeight(loopDepth)
				curLoop = frame.parentLoop
			}
			subHasCall = frame.parentSubHasCall || subHasCall
			variableShiftDepth = 0
			prevOp = frame.op
			prevI32 = frame.prevI32
			continue
		case 0x05: // else
			if depth == 0 {
				return true, op, s.r.err(wasm.ErrInvalidInstruction, s.r.off()-1)
			}
			idx := depth - 1
			var frame *amd64ScanFrame
			if idx < len(inlineFrames) {
				frame = &inlineFrames[idx]
			} else {
				frame = &overflow[idx-len(inlineFrames)]
			}
			if !frame.elsePending {
				return true, op, s.r.err(wasm.ErrInvalidInstruction, s.r.off()-1)
			}
			frame.elsePending = false
			frame.parentSubHasCall = frame.parentSubHasCall || subHasCall
			subHasCall = false
			prevOp = 0
			prevI32 = 0
			variableShiftDepth = 0
			continue
		case 0x0e: // br_table: exact jump-table-data admission hint
			s.h.flags.set(hintHasControlFlow)
			s.entryPrefix = false
			n, err := s.r.U32()
			if err != nil {
				return true, 0, err
			}
			if n >= brTableJumpMin {
				s.h.flags.set(hintHasJumpTableData)
			}
			for i := uint32(0); i < n; i++ {
				if _, err := s.r.U32(); err != nil {
					return true, 0, err
				}
			}
			if _, err := s.r.U32(); err != nil { // default label
				return true, 0, err
			}
		case 0x02, 0x03, 0x04, 0x1f: // block, loop, if, try_table
			s.h.flags.set(hintHasControlFlow)
			s.entryPrefix = false
			if op == 0x03 {
				s.h.flags.set(hintHasLoop)
				if loopDepth >= 1 {
					s.h.markNestedLoop()
				}
			} else if op == 0x1f {
				s.h.flags.set(hintModuleEH)
				s.h.immediateFreeOps |= funcEHOpsHintMask
			}
			s.h.noteControlDepth(depth + 1)
			if err := wasm.SkipInstructionImmediate(&s.r.Reader, op); err != nil {
				return true, 0, err
			}
			if depth >= 20000 {
				return true, 0, s.r.err(wasm.ErrInstructionNestingLimitExceeded, s.r.off())
			}
			frame := amd64ScanFrame{
				op:               op,
				elsePending:      op == 0x04,
				parentSubHasCall: subHasCall,
				parentLoop:       curLoop,
				thisLoop:         curLoop,
				prevI32:          prevI32,
			}
			if op == 0x03 {
				loop := s.elig.push()
				frame.thisLoop = loop
				curLoop = loop
				loopDepth++
				weight = loopWeight(loopDepth)
			}
			if depth < len(inlineFrames) {
				inlineFrames[depth] = frame
			} else {
				oIdx := depth - len(inlineFrames)
				if oIdx < len(overflow) {
					overflow[oIdx] = frame
				} else {
					overflow = append(overflow, frame)
				}
			}
			depth++
			subHasCall = false
			prevOp = 0
			prevI32 = 0
			variableShiftDepth = 0
			continue
		case 0x10, 0x12: // call, return_call
			idx, err := s.r.U32()
			if err != nil {
				return true, 0, err
			}
			s.h.flags.set(hintHasCall)
			subHasCall = true
			if op == 0x12 {
				s.h.flags.set(hintHasTailCall)
			}
			if op == 0x10 && idx == s.selfIdx {
				s.h.flags.set(hintCallsSelf)
			}
			nextB, hasNext := s.r.Peek()
			coldTrap := op == 0x10 && hasNext && nextB == 0x00
			s.noteDirectCallRef(idx, op == 0x10, loopDepth > 0, coldTrap)
		case 0x11, 0x13: // indirect calls
			var imm wasm.InstructionImmediate
			err := s.classifyInstructionInto(op, &imm)
			if err != nil {
				return true, 0, err
			}
			s.h.flags.set(hintHasCall)
			s.h.markNonDirectCall()
			subHasCall = true
			if op == 0x13 {
				s.h.flags.set(hintHasTailCall)
			}
		case 0x14, 0x15: // call_ref, return_call_ref
			if buildfeatures.TypedFunctionReferences == 0 || buildfeatures.TailCall == 0 && op == 0x15 {
				return true, 0, wasm.SkipInstructionImmediate(&s.r.Reader, op)
			}
			s.h.noteBoundaryEvent(shared.LocalEventCall, depth)
			if _, err := s.r.U32(); err != nil {
				return true, 0, err
			}
			s.h.flags.set(hintHasCall)
			s.h.markNonDirectCall()
			s.h.markUnsupportedDynamicCall()
			subHasCall = true
			if op == 0x15 {
				s.h.flags.set(hintHasTailCall)
			}
		case 0x20, 0x21, 0x22: // local.get/set/tee
			idx, err := s.r.U32()
			if err != nil {
				return true, 0, err
			}
			if int(idx) < s.nLocals {
				kind := shared.LocalEventDefine
				if op == 0x20 {
					kind = shared.LocalEventRead
				}
				s.h.noteLocalEvent(kind, idx, depth)
				if s.entryPrefix && idx < 64 {
					bit := uint64(1) << idx
					if s.entrySeen&bit == 0 {
						s.entrySeen |= bit
						if op != 0x20 {
							s.h.markEntryInitialized(idx)
						}
					}
				}
				if op == 0x20 {
					addHotness(s.h.localScore, idx, weight)
					if int(idx) < len(s.h.localLastGet) {
						s.h.localLastGet[idx] = uint32(s.r.off())
					}
				} else {
					addHotness(s.h.localScore, idx, 2*weight)
				}
			}
		case 0x23, 0x24: // global.get/set
			idx, err := s.r.U32()
			if err != nil {
				return true, 0, err
			}
			if int(idx) < s.nGlobals {
				if op == 0x24 {
					addGlobalHotness(s.globalHints, idx, 2*weight)
					s.globalHints.MarkWritten(idx)
				} else {
					addGlobalHotness(s.globalHints, idx, weight)
				}
				s.elig.add(curLoop, idx)
			}
		case 0x41, 0x42: // i32.const, i64.const
			var bits int64
			var typ uint8
			if op == 0x41 {
				v, err := s.r.Reader.I32()
				if err != nil {
					return true, 0, err
				}
				bits, typ = int64(v), 1
				prevI32 = v
			} else {
				v, err := s.r.Reader.I64()
				if err != nil {
					return true, 0, err
				}
				bits, typ = v, 2
			}
			if s.collectLoopIntConsts && loopDepth != 0 {
				if next, ok := s.r.Reader.Peek(); ok && amd64LoopIntConstNeedsRegister(next, bits, typ) {
					s.noteLoopIntConst(bits, loopDepth)
				}
			}
		case 0x43: // f32.const
			s.h.flags.set(hintHasFloatConst)
			if _, err := s.r.Bytes(4); err != nil {
				return true, 0, err
			}
		case 0x44: // f64.const
			s.h.flags.set(hintHasFloatConst)
			if _, err := s.r.Bytes(8); err != nil {
				return true, 0, err
			}
		case 0x0c, 0x0d: // br, br_if
			s.h.flags.set(hintHasControlFlow)
			s.entryPrefix = false
			if _, err := s.r.U32(); err != nil {
				return true, 0, err
			}
		case 0x00, 0x0f: // unreachable, return
			s.h.flags.set(hintHasControlFlow)
			s.entryPrefix = false
		case 0x25, 0x26: // table.get/set
			if _, err := s.r.U32(); err != nil {
				return true, 0, err
			}
			if op == 0x26 {
				s.h.flags.set(hintMutatesTable)
			}
		case 0xd2, 0xd5, 0xd6: // ref.func, br_on_null, br_on_non_null
			if _, err := s.r.U32(); err != nil {
				return true, 0, err
			}
			if op != 0xd2 {
				s.h.flags.set(hintHasControlFlow)
				s.entryPrefix = false
			}
		case 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e:
			// Ordinary scalar accesses cannot call, collect, mutate tables or create
			// GC resolver sites. Consume just their memarg instead of constructing
			// the full proposal classifier payload and rechecking those properties.
			var err error
			if s.m != nil {
				err = s.classifier.SkipScalarMemoryImmediate(&s.r.Reader)
			} else {
				err = s.classifyUnboundHintMemory(op)
			}
			if err != nil {
				return true, 0, err
			}
			s.h.flags.set(hintTouchesMemory)
		case 0x3f, 0x40, 0xfc, 0xfd, 0xfe, 0xfb:
			calls, err := s.scanExtendedHint(op, depth, prevOp, prevI32)
			if err != nil {
				return true, 0, err
			}
			subHasCall = subHasCall || calls
		case 0x08: // throw
			s.h.flags.set(hintModuleEH)
			if _, err := s.r.U32(); err != nil {
				return true, 0, err
			}
		case 0x0a: // throw_ref
			s.h.flags.set(hintModuleEH)
			s.h.immediateFreeOps |= funcEHOpsHintMask
		default:
			if _, ok := wasm.ImmediateFreeInstructionKind(op); ok {
				if count := s.h.immediateFreeOpCount(); count < defaultStackArenaCap {
					s.h.immediateFreeOps = (s.h.immediateFreeOps &^ immFreeCountMask) | (count + 1)
				}
				break
			}
			if err := s.scanFallbackHint(op); err != nil {
				return true, 0, err
			}
		}
		if variableShiftOpcode(op) && prevOp != 0x41 && prevOp != 0x42 {
			if variableShiftDepth < maxDeferDepth {
				variableShiftDepth++
			}
			if variableShiftDepth >= maxDeferDepth {
				s.h.noteDeepVariableShift()
			}
		} else if op != 0x20 { // local.get may supply the next variable shift count.
			variableShiftDepth = 0
		}
		prevOp = op
	}
}

// Proposal payloads are cold for ordinary scalar functions. Keep them out of
// every recursive scanExpr frame while preserving the same classifier and hints.
//
//go:noinline
func (s *byteBodyScanner) scanExtendedHint(op byte, depth int, prevOp byte, prevI32 int32) (bool, error) {
	calls := false
	var imm wasm.InstructionImmediate
	err := s.classifyInstructionInto(op, &imm)
	if err != nil {
		return false, err
	}
	if op == 0xfd {
		s.h.flags.set(hintHasSIMD)
	}
	if buildfeatures.WideArithmetic != 0 && (imm.Kind == wasm.InstrI64MulWideS || imm.Kind == wasm.InstrI64MulWideU) {
		s.h.noteFixedScratchLease()
		s.h.noteBoundaryEvent(shared.LocalEventFixedReg, depth)
	}
	if shared.InstructionNeedsInlineBoundary(op, imm.Kind) {
		s.h.flags.set(hintHasControlFlow)
	}
	if shared.InstructionNeedsEHFrame(op, imm.Kind) {
		s.h.flags.set(hintModuleEH)
		s.h.immediateFreeOps |= funcEHOpsHintMask
	}
	if gcOrAtomicInstructionMayCall(imm.Kind, s.gcStructHelpers) || shared.SharedMemoryGrowMayCall(s.m, imm.Kind, imm.Index) {
		s.h.noteBoundaryEvent(shared.LocalEventCollection, depth)
		s.h.flags.set(hintHasCall)
		s.h.markUnsupportedDynamicCall()
		calls = true
	}
	if buildfeatures.GC != 0 && op == 0xfb {
		switch imm.Kind {
		case wasm.InstrArrayFill:
			if prevOp == 0x41 && directGCArrayFillResolver(s.m, s.gcTypeLayouts, imm.Index, prevI32) {
				s.h.addGCResolverSite()
			}
		case wasm.InstrStructGet, wasm.InstrStructGetS, wasm.InstrStructGetU, wasm.InstrStructSet,
			wasm.InstrArrayGet, wasm.InstrArrayGetS, wasm.InstrArrayGetU, wasm.InstrArraySet, wasm.InstrArrayLen:
			if directGCResolverInstruction(s.m, s.gcTypeLayouts, imm.Kind, imm.Index, imm.Index2) {
				s.h.addGCResolverSite()
			}
		}
	}
	if imm.TouchesMemory {
		s.h.flags.set(hintTouchesMemory)
	}
	if imm.UsesBulkMemory || imm.Kind == wasm.InstrMemoryInit {
		s.h.noteBoundaryEvent(shared.LocalEventInvalidate, depth)
		s.h.flags.set(hintUsesBulkMem)
	}
	return calls, nil
}

//go:noinline
func (s *byteBodyScanner) scanFallbackHint(op byte) error {
	var imm wasm.InstructionImmediate
	err := s.classifyInstructionInto(op, &imm)
	if err != nil {
		return err
	}
	if shared.InstructionNeedsInlineBoundary(op, imm.Kind) {
		s.h.flags.set(hintHasControlFlow)
	}
	if shared.InstructionNeedsEHFrame(op, imm.Kind) {
		s.h.flags.set(hintModuleEH)
		s.h.immediateFreeOps |= funcEHOpsHintMask
	}
	if imm.TouchesMemory {
		s.h.flags.set(hintTouchesMemory)
	}
	if imm.UsesBulkMemory || imm.Kind == wasm.InstrMemoryInit {
		s.h.flags.set(hintUsesBulkMem)
	}
	return nil
}

// Tests and programmatic callers may scan without a module width classifier.
//
//go:noinline
func (s *byteBodyScanner) classifyUnboundHintMemory(op byte) error {
	var imm wasm.InstructionImmediate
	return s.classifyInstructionInto(op, &imm)
}

func variableShiftOpcode(op byte) bool {
	return op >= 0x74 && op <= 0x78 || op >= 0x86 && op <= 0x8a
}

func (s *byteBodyScanner) noteDirectCallRef(globalIdx uint32, inline, inLoop, coldTrap bool) {
	local := int(globalIdx) - s.importedFuncs
	if local < 0 || local >= len(s.moduleHints) && local >= len(s.parallelCalls) {
		return
	}
	if !coldTrap {
		s.h.addCallRelocSite()
	}
	if len(s.parallelCalls) != 0 {
		target := &s.parallelCalls[local]
		if inline {
			target.inline.Add(1)
			if inLoop {
				target.loop.Store(true)
			}
		} else {
			target.tail.Store(true)
		}
		return
	}
	target := &s.moduleHints[local]
	if !inline {
		target.inlineCallSites |= 0x80
		return
	}
	if inLoop {
		target.inlineCallSites |= 0x40
	}
	count := target.inlineCallSites & 0x3f
	if count != 0x3f {
		target.inlineCallSites = target.inlineCallSites&0xc0 | count + 1
	}
}

func (h funcHints) inlineCallSiteCount() uint8 { return h.inlineCallSites & 0x3f }

func (h funcHints) calledInLoop() bool { return h.inlineCallSites&0x40 != 0 }

// tailWrapperRequired reports incoming tails and eligible reference tail sources.
func (h funcHints) tailWrapperRequired() bool { return h.inlineCallSites&0x80 != 0 }

func (s *byteBodyScanner) classifyInstructionInto(op byte, imm *wasm.InstructionImmediate) error {
	var err error
	if s.m != nil {
		err = s.classifier.ClassifyInto(&s.r.Reader, op, imm)
	} else {
		err = wasm.ClassifyInstructionImmediateIntoWithFeatures(&s.r.Reader, op, imm, s.memory64, true)
	}
	if err == nil && isTableMutation(imm.Kind) {
		s.h.flags.set(hintMutatesTable)
	}
	return err
}

func isTableMutation(kind wasm.InstrKind) bool {
	switch kind {
	case wasm.InstrTableSet, wasm.InstrTableInit, wasm.InstrTableCopy,
		wasm.InstrTableGrow, wasm.InstrTableFill:
		return true
	default:
		return false
	}
}

type byteScanReader struct{ wasm.Reader }

func (r *byteScanReader) has() bool { return r.HasNext() }
func (r *byteScanReader) off() int  { return r.Offset() }
func (r *byteScanReader) err(code wasm.DecodeErrorCode, off int) error {
	return &wasm.DecodeError{Code: code, Offset: off}
}
func (r *byteScanReader) byte() (byte, error) { return r.Byte() }

func shouldSkipStackFence(hasCall bool, nLocalSlots int, bodyBytesLen int) bool {
	return !hasCall && frameHdrBytes+8*nLocalSlots+8*bodyBytesLen <= 4096
}

func instrTouchesMemory(k wasm.InstrKind) bool {
	switch k {
	case wasm.InstrI32Load, wasm.InstrI64Load, wasm.InstrF32Load, wasm.InstrF64Load,
		wasm.InstrI32Load8S, wasm.InstrI32Load8U, wasm.InstrI32Load16S, wasm.InstrI32Load16U,
		wasm.InstrI64Load8S, wasm.InstrI64Load8U, wasm.InstrI64Load16S, wasm.InstrI64Load16U,
		wasm.InstrI64Load32S, wasm.InstrI64Load32U,
		wasm.InstrI32Store, wasm.InstrI64Store, wasm.InstrF32Store, wasm.InstrF64Store,
		wasm.InstrI32Store8, wasm.InstrI32Store16, wasm.InstrI64Store8, wasm.InstrI64Store16,
		wasm.InstrI64Store32,
		wasm.InstrMemorySize, wasm.InstrMemoryGrow, wasm.InstrMemoryInit, wasm.InstrMemoryCopy, wasm.InstrMemoryFill:
		return true
	default:
		return false
	}
}
