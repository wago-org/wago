// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"math/bits"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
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

func (f funcHintFlags) has(flag funcHintFlags) bool { return f&flag != 0 }

func (f *funcHintFlags) set(flag funcHintFlags) { *f |= flag }

func (f *funcHintFlags) assign(flag funcHintFlags, value bool) {
	if value {
		*f |= flag
	} else {
		*f &^= flag
	}
}

func (h funcHints) immediateFreeOpCount() uint16 {
	return h.immediateFreeOps & immediateFreeOpCountMask
}

func (h funcHints) hasVectorConstCandidates() bool {
	return h.immediateFreeOps&vectorConstHintMask != 0
}

func (h funcHints) hasTailTransfer() bool {
	return h.immediateFreeOps&tailTransferHintMask != 0
}

func (h funcHints) hasStreamingReduction() bool {
	return h.immediateFreeOps&streamingReductionHintMask != 0
}

func (h funcHints) loopIntOneHints() uint16 {
	return h.immediateFreeOps & loopIntOneHintMask
}

func (h funcHints) callRelocSiteCount() uint16 { return h.callRelocSites & callRelocSiteCountMask }

func (h funcHints) hasUnsupportedDynamicCall() bool {
	return h.callRelocSites&callRelocUnsupportedDynamicMask != 0
}

func (h funcHints) hasLoopIntConsts() bool {
	return h.callRelocSites&callRelocLoopIntConstMask != 0
}

func (h *funcHints) markLoopIntConsts() {
	h.callRelocSites |= callRelocLoopIntConstMask
}

func retainedLocalScoreCount(h funcHints) int {
	n := int(h.localCount)
	if n > 64 && !h.flags.has(hintIntervalRegionStorage) {
		return 64
	}
	return n
}

func (s funcHintSidecar) viewAt(h funcHints, function int) funcHintView {
	nLocals := int(h.localCount)
	localStart := int(h.localStart)
	localEnd := localStart + retainedLocalScoreCount(h)
	var localLastGet []uint32
	if s.localLastGetRangeCount == 0 && len(s.localLastGet) == len(s.localScore) {
		localLastGet = s.localLastGet[localStart:localEnd]
	} else if s.localLastGetRangeCount != 0 {
		// Sparse ranges are ordered by localStart because module hints are
		// appended in function order. Each pair at the front of localLastGet
		// names the dense score offset and its compact last-get offset. Keeping
		// ranges and values in one backing avoids another slice allocation.
		// Binary search remains independent of parallel worker scheduling.
		key := uint32(h.localStart)
		lo, hi := 0, int(s.localLastGetRangeCount)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if s.localLastGet[mid*2] < key {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo < int(s.localLastGetRangeCount) && s.localLastGet[lo*2] == key {
			start := int(s.localLastGet[lo*2+1])
			localLastGet = s.localLastGet[start : start+nLocals]
		}
	}
	globalStart := int(h.globalStart)
	globalEnd := globalStart + int(h.globalCount)
	eventMeta := shared.FindLocalEventMeta(s.localEventMeta, h.localStart)
	shadow := shared.FindResidencyShadow(s.residencyShadow, h.localStart)
	view := funcHintView{
		funcHints:       h,
		nLocals:         nLocals,
		localScore:      s.localScore[localStart:localEnd],
		localLastGet:    localLastGet,
		sparseGlobals:   s.sparseGlobals[globalStart:globalEnd],
		localEventMeta:  eventMeta,
		residencyShadow: shadow,
	}
	// Loop constants are sparse. Most functions in application modules have no
	// loop at all, so avoid a binary search for entries they cannot own.
	if function < 0 || !h.hasLoopIntConsts() || len(s.loopIntConsts) == 0 {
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
		entry := s.loopIntConsts[lo]
		view.loopIntConst = entry.bits
		view.loopIntConstTypes = entry.types
		view.loopIntConstCount = entry.count
	}
	return view
}

func (h *funcHints) noteControlDepth(depth int) {
	const depthMask = uint8(0x7f)
	flags := h.maxControlDepth &^ depthMask
	current := h.maxControlDepth & depthMask
	if depth >= int(depthMask) {
		current = depthMask
	} else if d := uint8(depth); d > current {
		current = d
	}
	h.maxControlDepth = flags | current
}

func (h funcHints) controlDepth() int {
	depth := h.maxControlDepth &^ hotScalarMergeBit
	if depth == 0x7f {
		return 255
	}
	return int(depth)
}

func (h funcHints) hasHotScalarMerge() bool { return h.maxControlDepth&hotScalarMergeBit != 0 }

func (h *funcHintView) addScalarMergeWeight(weight int64) {
	if weight <= 0 {
		return
	}
	if uint64(weight) >= uint64(^uint32(0)-h.scalarMergeWeight) {
		h.scalarMergeWeight = ^uint32(0)
	} else {
		h.scalarMergeWeight += uint32(weight)
	}
	if h.scalarMergeWeight >= hotScalarMergeThreshold {
		h.maxControlDepth |= hotScalarMergeBit
	}
}

func encodedScalarMergeBlockType(r wasm.Reader, m *wasm.Module) bool {
	x, err := r.S33()
	if err != nil {
		return false
	}
	switch x {
	case -1, -2, -3, -4: // i32, i64, f32, f64
		return true
	case -64: // empty block type
		return false
	}
	if x < 0 || m == nil {
		return false
	}
	ft, ok := m.TypeFunc(uint32(x))
	if !ok || len(ft.Results) != 1 {
		return false
	}
	typ := ft.Results[0]
	return typ == wasm.I32 || typ == wasm.I64 || typ == wasm.F32 || typ == wasm.F64
}

func (h *funcHintView) setLocalEventSummary(count int, overflow bool) {
	if count > int(localEventCountMask) {
		count = int(localEventCountMask)
	}
	h.localEventMeta = uint32(count)
	if overflow {
		h.localEventMeta |= localEventOverflow
	}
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

func funcHintsWithStorage(localScore []uint32) funcHintView {
	return funcHintView{nLocals: len(localScore), localScore: localScore}
}

func localHotness(score uint32) uint32 { return score & localScoreHotnessMask }

func loadDefinedLocalMask(scores []uint32) uint64 {
	var mask uint64
	for i, score := range scores[:min(len(scores), 64)] {
		if score&localScoreLoadDefined != 0 {
			mask |= uint64(1) << uint(i)
		}
	}
	return mask
}

func loadDefinedLocalMaskForHints(h *funcHintView) uint64 {
	// Load-defined provenance only affects address formation. Functions that do
	// not touch linear memory cannot consume it, so skip walking their local
	// scores during compilation.
	if !h.flags.has(hintTouchesMemory) {
		return 0
	}
	return loadDefinedLocalMask(h.localScore)
}

func (h *funcHintView) markEntryInitialized(idx uint32) {
	if idx >= 64 || int(idx) >= len(h.localScore) {
		return
	}
	h.entryInitialized |= uint64(1) << idx
	h.localScore[idx] |= localScoreEntryInitialized
}

func (h *funcHintView) markLoadDefined(idx uint32) {
	if int(idx) < len(h.localScore) {
		h.localScore[idx] |= localScoreLoadDefined
	}
}

func (h *funcHintView) noteParamAddress(idx uint32) {
	if idx >= 64 || int(idx) >= len(h.localScore) {
		return
	}
	bit := uint64(1) << idx
	if h.paramAddressSeen&bit != 0 {
		h.localScore[idx] |= localScoreParamAddressReuse
	} else {
		h.paramAddressSeen |= bit
	}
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

func newGlobalEligibilityTracker(nGlobals int) globalEligibilityTracker {
	return globalEligibilityTracker{nGlobals: nGlobals}
}

func (t *globalEligibilityTracker) reset() {
	t.globals = t.globals[:0]
	t.frames = t.frames[:0]
}

func (s *byteBodyScanner) scanFuncBodyIntoModule(fn wasm.Func, nLocals, nGlobals int, selfIdx uint32, branchHints []wasm.BranchHint, h funcHintView, elig *globalEligibilityTracker, m *wasm.Module, classifier *wasm.ModuleInstructionClassifier, moduleHints []funcHints, importedFuncs int, globalHints *shared.GlobalHintAccumulator, collectLoopIntConsts, collectLoopMemoryBases bool) (funcHintView, error) {
	if len(fn.BodyBytes) != 0 {
		return s.scanBodyBytesIntoModule(fn.BodyBytes, fn.LocalDeclBytes, nLocals, nGlobals, selfIdx, branchHints, h, elig, m, classifier, moduleHints, nil, importedFuncs, globalHints, collectLoopIntConsts, collectLoopMemoryBases)
	}
	return scanBodyInto(fn.Body, nLocals, nGlobals, selfIdx, h, elig, m, globalHints), nil
}

func gcOrAtomicInstructionMayCall(kind wasm.InstrKind) bool {
	switch kind {
	// GC-reference table.set can enter the collector's write-barrier helper.
	// Conservatively include it even when table types/helper admission are absent.
	case wasm.InstrTableSet:
		return true
	case wasm.InstrStructNew, wasm.InstrStructNewDefault, wasm.InstrStructNewDesc, wasm.InstrStructNewDefaultDesc,
		wasm.InstrStructGet, wasm.InstrStructGetS, wasm.InstrStructGetU, wasm.InstrStructAtomicGet, wasm.InstrStructAtomicGetS, wasm.InstrStructAtomicGetU, wasm.InstrStructSet,
		wasm.InstrArrayNew, wasm.InstrArrayNewDefault, wasm.InstrArrayNewFixed, wasm.InstrArrayNewData, wasm.InstrArrayNewElem,
		wasm.InstrArrayGet, wasm.InstrArrayGetS, wasm.InstrArrayGetU, wasm.InstrArraySet, wasm.InstrArrayLen,
		wasm.InstrArrayFill, wasm.InstrArrayCopy, wasm.InstrArrayInitData, wasm.InstrArrayInitElem,
		wasm.InstrRefGetDesc, wasm.InstrRefTest, wasm.InstrRefCast, wasm.InstrRefTestDesc, wasm.InstrRefCastDescEq, wasm.InstrBrOnCast, wasm.InstrBrOnCastFail,
		wasm.InstrAnyConvertExtern, wasm.InstrExternConvertAny, wasm.InstrRefI31, wasm.InstrI31GetS, wasm.InstrI31GetU,
		wasm.InstrMemoryAtomicNotify, wasm.InstrMemoryAtomicWait32, wasm.InstrMemoryAtomicWait64:
		return true
	default:
		return false
	}
}

// usesBulkScratch describes ARM64 lowering, not just the Wasm memory proposal.
// These helpers write fixed registers in X9-X14 after flushing stack operands;
// that flush does not evict long-lived local/global pins. Segment drops matter
// even in modules with no memory or table, and table helpers share the same pool.
func usesBulkScratch(kind wasm.InstrKind) bool {
	switch kind {
	case wasm.InstrMemoryInit, wasm.InstrDataDrop, wasm.InstrMemoryCopy, wasm.InstrMemoryFill,
		wasm.InstrTableInit, wasm.InstrElemDrop, wasm.InstrTableCopy, wasm.InstrTableFill:
		return true
	default:
		return false
	}
}

func (s *byteBodyScanner) scanBodyBytesIntoModule(body []byte, localDeclBytes uint32, nLocals int, nGlobals int, selfIdx uint32, branchHints []wasm.BranchHint, h funcHintView, elig *globalEligibilityTracker, m *wasm.Module, classifier *wasm.ModuleInstructionClassifier, moduleHints []funcHints, parallelCalls []parallelCalleeHints, importedFuncs int, globalHints *shared.GlobalHintAccumulator, collectLoopIntConsts, collectLoopMemoryBases bool) (funcHintView, error) {
	elig.reset()
	r := wasm.ReaderFrom(body)
	var cached wasm.ModuleInstructionClassifier
	if classifier != nil {
		cached = *classifier
	} else {
		cached = wasm.NewModuleInstructionClassifier(m, true)
	}
	*s = byteBodyScanner{r: byteScanReader{Reader: r}, exprParentOverflow: s.exprParentOverflow, h: h, nLocals: nLocals, nGlobals: nGlobals, selfIdx: selfIdx, localDeclBytes: localDeclBytes, branchHints: branchHints, elig: elig, globalHints: globalHints, m: m, classifier: cached, moduleHints: moduleHints, parallelCalls: parallelCalls, importedFuncs: importedFuncs, entryPrefix: true, collectLoopIntConsts: collectLoopIntConsts, collectLoopMemoryBases: collectLoopMemoryBases, growCalls: s.growCalls}
	called, term, err := s.scanExpr()
	if err != nil {
		return s.h, err
	}
	if called {
		s.h.flags.set(hintHasCall)
	}
	if term != 0x0b || s.r.has() {
		return s.h, s.r.err(wasm.ErrInvalidInstruction, s.r.off())
	}
	if s.loopIntConstN != 0 || s.loopMemoryBaseN != 0 {
		s.finishLoopIntConsts()
	}
	return s.h, nil
}

func newLoopIntConstCandidate(bits int64, score uint64, typ uint8) loopIntConstCandidate {
	return loopIntConstCandidate{bits: bits, scoreType: min(score, loopIntConstScoreMask) | uint64(typ&3)<<62}
}

func (c loopIntConstCandidate) typ() uint8 { return uint8(c.scoreType >> 62) }

func (c loopIntConstCandidate) score() uint64 { return c.scoreType & loopIntConstScoreMask }

func (c *loopIntConstCandidate) addScore(score uint64) {
	current := c.score()
	if score > loopIntConstScoreMask-current {
		current = loopIntConstScoreMask
	} else {
		current += score
	}
	c.scoreType = current | uint64(c.typ())<<62
}

func intConstWideMoveCost(bits int64, typ uint8) int {
	words := 4
	v := uint64(bits)
	if typ == 1 {
		words, v = 2, uint64(uint32(bits))
	}
	zeros, ones := 0, 0
	for i := 0; i < words; i++ {
		h := uint16(v >> (16 * i))
		if h == 0 {
			zeros++
		} else if h == 0xffff {
			ones++
		}
	}
	cost := words - zeros
	if words-ones < cost {
		cost = words - ones
	}
	if cost == 0 {
		return 1
	}
	return cost
}

func loopIntConstNeedsRegister(next byte, bits int64, typ uint8) bool {
	switch next {
	case 0x6c, 0x7e: // i32/i64.mul have no immediate form.
		return true
	case 0x6a, 0x6b, 0x7c, 0x7d: // add/sub admit a signed +/- 12-bit magnitude.
		return bits < -0xfff || bits > 0xfff
	case 0x71, 0x72, 0x73: // i32 and/or/xor logical immediate.
		return typ == 1 && !a64.LogicalImmediate32(uint32(bits))
	case 0x83, 0x84, 0x85: // i64 and/or/xor logical immediate.
		return typ == 2 && !a64.LogicalImmediate64(uint64(bits))
	default:
		return false
	}
}

// A constant addend is an immediate in isolation, but the normal tree selector
// folds `mul; const; add` into MADD, whose accumulator is a register. Account for
// that selected instruction during the existing loop-constant prepass so equal
// addends can share one immutable lease across iterations.
func loopIntConstNeedsMulAddRegister(previous, next byte, typ uint8) bool {
	return typ == 1 && previous == 0x6c && next == 0x6a || // i32.mul, i32.add
		typ == 2 && previous == 0x7e && next == 0x7c // i64.mul, i64.add
}

func (s *byteBodyScanner) noteLoopIntConst(bits int64, typ uint8, loopDepth int, pathWeight int64, consumer byte, selectedRegister bool) {
	if loopDepth == 0 {
		return
	}
	cost := intConstWideMoveCost(bits, typ)
	score := uint64(pathWeight * loopWeight(loopDepth) * int64(cost))
	// Keep the bounded discovery frontier stable. An immediate-only use still
	// occupies its original candidate slot, but cannot displace a costly use.
	// A later multiply of the same value contributes its ordinary score.
	if !selectedRegister && discountShiftedImmediateHint(consumer, bits) {
		score = 0
	}
	for i := 0; i < int(s.loopIntConstN); i++ {
		c := &s.loopIntConsts[i]
		if c.bits == bits && c.typ() == typ {
			c.addScore(score)
			return
		}
	}
	if int(s.loopIntConstN) == len(s.loopIntConsts) {
		return
	}
	s.loopIntConsts[s.loopIntConstN] = newLoopIntConstCandidate(bits, score, typ)
	s.loopIntConstN++
}

func (s *byteBodyScanner) finishLoopIntConsts() {
	addresses := s.loopMemoryBaseN != 0 && !s.loopMemoryGrow && !s.h.flags.has(hintHasCall|hintUsesBulkMem|hintMutatesTable|hintModuleEH)
	if addresses && s.m != nil {
		mt, ok := s.m.MemoryType(0)
		addresses = addresses && ok && !mt.Shared && !mt.Limits.Addr64 && len(s.m.Tables) == 0
	}
	for out := 0; out < len(s.h.loopIntConst); out++ {
		var best *loopIntConstCandidate
		for i := 0; i < int(s.loopIntConstN); i++ {
			c := &s.loopIntConsts[i]
			if c.typ() != 0 && c.score() != 0 && (best == nil || c.score() > best.score()) {
				best = c
			}
		}
		if addresses {
			for i := 0; i < int(s.loopMemoryBaseN); i++ {
				c := &s.loopMemoryBases[i]
				if c.typ() != 0 && c.score() != 0 && (best == nil || c.score() > best.score()) {
					best = c
				}
			}
		}
		if best == nil {
			break
		}
		s.h.loopIntConst[out] = best.bits
		s.h.loopIntConstTypes |= best.typ() << (2 * out)
		s.h.loopIntConstCount++
		best.scoreType = 0
	}
	if s.h.loopIntConstCount == 0 {
		return
	}
	// The fused accumulator value one needs no payload bits. When every selected
	// loop constant is that value, retain its type(s) in otherwise unused bits of
	// the fixed function header. Arbitrary constants and mixed selections continue
	// to use the ranked sparse sidecar unchanged.
	inline := uint16(0)
	for i := 0; i < int(s.h.loopIntConstCount); i++ {
		if s.h.loopIntConst[i] != 1 {
			inline = 0
			break
		}
		switch s.h.loopIntConstTypes >> (2 * i) & 3 {
		case 1:
			inline |= loopI32OneHintMask
		case 2:
			inline |= loopI64OneHintMask
		default:
			inline = 0
		}
		if inline == 0 {
			break
		}
	}
	if inline != 0 {
		s.h.immediateFreeOps |= inline
		s.h.loopIntConst = [4]int64{}
		s.h.loopIntConstTypes = 0
		s.h.loopIntConstCount = 0
		return
	}
	s.h.markLoopIntConsts()
}

func (s *byteBodyScanner) notePhysicalEvent(op byte, depth int) {
	var kind shared.LocalEventKind
	switch op {
	case 0x02, 0x1f:
		kind = shared.LocalEventBlock
	case 0x03:
		kind = shared.LocalEventLoop
	case 0x04:
		kind = shared.LocalEventIf
	case 0x05:
		kind = shared.LocalEventElse
	case 0x0b:
		kind = shared.LocalEventEnd
	case 0x08, 0x09, 0x0a, 0x0c, 0x0d, 0x0e, 0x0f:
		kind = shared.LocalEventBranch
	case 0x10, 0x11, 0x12, 0x13:
		kind = shared.LocalEventCall
	case 0x24, 0x26, 0x40:
		kind = shared.LocalEventInvalidate
	case 0xfd:
		kind = shared.LocalEventPressure
	default:
		return
	}
	s.h.noteBoundaryEvent(kind, depth)
}

func (s *byteBodyScanner) expressionParent(inline *[inlineHintExprDepth]hintExprParent, depth int) *hintExprParent {
	if depth < len(inline) {
		return &inline[depth]
	}
	return &s.exprParentOverflow[depth-len(inline)]
}

func (s *byteBodyScanner) noteLocalInstruction(op byte, idx uint32, prevOp, prevPrevOp byte, prevPrevIndex uint32, depth int, hotnessWeight int64, endOffset uint32) {
	if int(idx) < s.nLocals {
		// Recognize a true dependent pointer recurrence:
		// local.get x; scalar load; local.set/tee x. Broader
		// "assigned by any load" marking retains dependency-breaking
		// renames in unrelated codec temporaries and loses their gain.
		if prevOp == 0x28 && op != 0x20 &&
			prevPrevOp == 0x20 && prevPrevIndex == idx {
			s.h.markLoadDefined(idx)
		}
		kind := shared.LocalEventDefine
		if op == 0x20 {
			kind = shared.LocalEventRead
		}
		s.h.noteLocalEvent(kind, idx, depth)
		if s.entryPrefix && idx < 64 {
			bit := uint64(1) << idx
			if s.entrySeen&bit == 0 {
				s.entrySeen |= bit
				if op != 0x20 && (depth == 0 || s.blockEntryLocalEligible(idx)) {
					s.h.markEntryInitialized(idx)
				}
			}
		}
		if op == 0x20 {
			addHotness(s.h.localScore, idx, hotnessWeight)
			if int(idx) < len(s.h.localLastGet) {
				s.h.localLastGet[idx] = endOffset
			}
		} else {
			addHotness(s.h.localScore, idx, 2*hotnessWeight)
		}
	}
}

func (s *byteBodyScanner) scanExpr() (bool, byte, error) {
	var inlineParents [inlineHintExprDepth]hintExprParent
	depth, loopDepth := 0, 0
	useLoopMask := s.nGlobals <= 32
	var loopGlobals uint32
	pathWeight, hotnessWeight := int64(1), loopWeight(0)
	subHasCall := false
	var prevOp, prevPrevOp byte
	var prevIndex, prevPrevIndex uint32
	for {
		op, err := s.r.byte()
		if err != nil {
			return true, 0, err
		}
		// Three consecutive decoded additions are necessary for the bounded
		// product-sum recognizer. Immediate bytes never participate in this hint.
		if op == 0x6a && prevOp == 0x6a && prevPrevOp == 0x6a {
			s.h.immediateFreeOps |= streamingReductionHintMask
		}
		curIndex := ^uint32(0)
		if s.h.localEvents != nil {
			s.notePhysicalEvent(op, depth)
		}
		switch op {
		case 0x00: // unreachable
			s.h.flags.set(hintHasControlFlow)
			s.entryPrefix = false
		case 0x0b: // end
			if depth == 0 {
				return subHasCall, op, nil
			}
			parent := *s.expressionParent(&inlineParents, depth-1)
			if parent.op == 0x03 {
				if useLoopMask {
					if !subHasCall {
						for mask := loopGlobals; mask != 0; mask &= mask - 1 {
							markGlobalEligible(s.globalHints, uint32(bits.TrailingZeros32(mask)))
						}
					}
					loopGlobals = parent.elseWeightOrLoopMask
				} else {
					if !subHasCall {
						for _, g := range s.elig.globalsIn(loopDepth - 1) {
							markGlobalEligible(s.globalHints, g)
						}
					}
					s.elig.pop(loopDepth - 1)
				}
				loopDepth--
			}
			depth--
			pathWeight = int64(parent.pathWeight)
			hotnessWeight = pathWeight * loopWeight(loopDepth)
			subHasCall = subHasCall || parent.hasCall
			prevPrevOp, prevPrevIndex = parent.prevOp, parent.prevIndex
			prevOp, prevIndex = parent.op, ^uint32(0)
			continue
		case 0x05: // else
			s.h.flags.set(hintHasControlFlow)
			s.entryPrefix = false
			if depth == 0 {
				return true, op, s.r.err(wasm.ErrInvalidInstruction, s.r.off()-1)
			}
			parent := s.expressionParent(&inlineParents, depth-1)
			if !parent.elsePending {
				return true, op, s.r.err(wasm.ErrInvalidInstruction, s.r.off()-1)
			}
			parent.elsePending = false
			parent.hasCall = parent.hasCall || subHasCall
			pathWeight = int64(parent.elseWeightOrLoopMask)
			hotnessWeight = pathWeight * loopWeight(loopDepth)
			subHasCall = false
			prevOp, prevPrevOp, prevIndex, prevPrevIndex = 0, 0, 0, 0
			continue
		case 0x02, 0x03, 0x04, 0x1f: // block, loop, if, try_table
			s.h.flags.set(hintHasControlFlow)
			// An unconditional block may preserve the entry initialization prefix.
			if op != 0x02 || !blockEntryInitEnabled {
				s.entryPrefix = false
			}
			opOffset := s.localDeclBytes + uint32(s.r.off()-1)
			s.h.noteControlDepth(depth + 1)
			if op == 0x1f {
				s.h.flags.set(hintModuleEH)
			} else if loopDepth != 0 && op != 0x03 && encodedScalarMergeBlockType(s.r.Reader, s.m) {
				s.h.addScalarMergeWeight(pathWeight * loopWeight(loopDepth))
			}
			if err := wasm.SkipInstructionImmediate(&s.r.Reader, op); err != nil {
				return true, 0, err
			}
			parent := hintExprParent{
				pathWeight: uint32(pathWeight),
				prevOp:     prevOp, prevIndex: prevIndex, op: op, hasCall: subHasCall,
			}
			switch op {
			case 0x03:
				s.h.flags.set(hintHasLoop)
				if useLoopMask {
					parent.elseWeightOrLoopMask = loopGlobals
					loopGlobals = 0
				} else {
					s.elig.push()
				}
				loopDepth++
			case 0x04:
				parent.elsePending = true
				parent.elseWeightOrLoopMask = uint32(pathWeight)
				if likely, ok := s.branchHintAt(opOffset); ok {
					if likely {
						pathWeight = weightedBranchPath(pathWeight)
					} else {
						parent.elseWeightOrLoopMask = uint32(weightedBranchPath(pathWeight))
					}
				}
			}
			if depth == 20000 {
				return true, 0, s.r.err(wasm.ErrInstructionNestingLimitExceeded, s.r.off())
			}
			if depth < len(inlineParents) {
				inlineParents[depth] = parent
			} else if slot := depth - len(inlineParents); slot < len(s.exprParentOverflow) {
				s.exprParentOverflow[slot] = parent
			} else {
				s.exprParentOverflow = append(s.exprParentOverflow, parent)
			}
			depth++
			hotnessWeight = pathWeight * loopWeight(loopDepth)
			subHasCall = false
			prevOp, prevPrevOp, prevIndex, prevPrevIndex = 0, 0, 0, 0
			continue
		case 0x10, 0x12: // call, return_call
			if op == 0x12 {
				s.h.immediateFreeOps |= tailTransferHintMask
			}
			idx, err := s.r.U32()
			if err != nil {
				return true, 0, err
			}
			s.h.flags.set(hintHasCall)
			if int(idx) < s.importedFuncs {
				s.h.flags.set(hintCallsImport)
			}
			if loopDepth != 0 {
				s.h.flags.set(hintHasLoopCall)
			}
			subHasCall = true
			if op == 0x10 && idx == s.selfIdx {
				s.h.flags.set(hintCallsSelf)
			}
			s.noteDirectCallRef(idx, op == 0x10, loopDepth != 0)
		case 0x11, 0x13: // indirect calls
			if op == 0x13 {
				s.h.immediateFreeOps |= tailTransferHintMask
			}
			if err := s.skipHintImmediate(op); err != nil {
				return true, 0, err
			}
			s.h.flags.set(hintHasCall)
			s.h.flags.set(hintHasNonDirectCall)
			if loopDepth != 0 {
				s.h.flags.set(hintHasLoopCall)
			}
			subHasCall = true
		case 0x14, 0x15: // call_ref, return_call_ref
			if buildfeatures.TypedFunctionReferences == 0 || buildfeatures.TailCall == 0 && op == 0x15 {
				return true, 0, wasm.SkipInstructionImmediate(&s.r.Reader, op)
			}
			s.h.noteBoundaryEvent(shared.LocalEventCall, depth)
			if _, err := s.r.U32(); err != nil {
				return true, 0, err
			}
			s.h.flags.set(hintHasCall)
			s.h.flags.set(hintHasNonDirectCall)
			s.h.markUnsupportedDynamicCall()
			if loopDepth != 0 {
				s.h.flags.set(hintHasLoopCall)
			}
			subHasCall = true
		case 0x20, 0x21, 0x22: // local.get/set/tee
			idx, err := s.r.U32()
			if err != nil {
				return true, 0, err
			}
			curIndex = idx
			s.noteLocalInstruction(op, idx, prevOp, prevPrevOp, prevPrevIndex, depth, hotnessWeight, uint32(s.r.off()))
		case 0x23, 0x24: // global.get/set
			idx, err := s.r.U32()
			if err != nil {
				return true, 0, err
			}
			if int(idx) < s.nGlobals {
				if op == 0x24 {
					addGlobalHotness(s.globalHints, idx, 2*hotnessWeight)
				} else {
					addGlobalHotness(s.globalHints, idx, hotnessWeight)
				}
				if useLoopMask {
					if loopDepth != 0 {
						loopGlobals |= uint32(1) << idx
					}
				} else {
					s.elig.add(loopDepth-1, idx)
				}
			}
		case 0x41, 0x42: // i32.const, i64.const
			var bits int64
			var typ uint8
			if op == 0x41 {
				v, err := s.r.I32()
				if err != nil {
					return true, 0, err
				}
				bits, typ = int64(v), 1
			} else {
				v, err := s.r.I64()
				if err != nil {
					return true, 0, err
				}
				bits, typ = v, 2
			}
			if s.collectLoopIntConsts && loopDepth != 0 {
				if next, ok := s.r.Reader.Peek(); ok {
					value, valueType, needed := loopIntConstRegisterValue(next, bits, typ)
					selectedRegister := loopIntConstNeedsMulAddRegister(prevOp, next, typ)
					if needed || selectedRegister {
						s.noteLoopIntConst(value, valueType, loopDepth, pathWeight, next, selectedRegister)
					}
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
		case 0x0f: // return
			s.h.flags.set(hintHasControlFlow)
			s.entryPrefix = false
		case 0x25, 0x26: // table.get/set
			index, err := s.r.U32()
			if err != nil {
				return true, 0, err
			}
			if op == 0x26 {
				s.h.flags.set(hintMutatesTable)
				if tableSetMayCall(s.m, index) {
					s.h.flags.set(hintHasCall | hintHasNonDirectCall)
					s.h.markUnsupportedDynamicCall()
					if loopDepth != 0 {
						s.h.flags.set(hintHasLoopCall)
					}
					subHasCall = true
				}
			}
		case 0xd2, 0xd5, 0xd6: // ref.func, br_on_null, br_on_non_null
			if _, err := s.r.U32(); err != nil {
				return true, 0, err
			}
			if op != 0xd2 {
				s.h.flags.set(hintHasControlFlow)
				s.entryPrefix = false
			}
		case 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e, 0x3f, 0x40, 0xfc, 0xfd, 0xfe, 0xfb:
			if op <= 0x3e && s.consumeShortMemoryHints(op, prevOp, prevIndex, loopDepth) {
				break
			}
			calls, err := s.noteMemoryInstructionHints(op, prevOp, prevIndex, loopDepth, depth, pathWeight)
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
		default:
			if _, ok := wasm.ImmediateFreeInstructionKind(op); ok {
				if s.h.immediateFreeOpCount() < defaultStackArenaCap {
					s.h.immediateFreeOps++
				}
				break
			}
			if err := s.noteOtherInstructionHints(op); err != nil {
				return true, 0, err
			}
		}
		prevPrevOp, prevPrevIndex = prevOp, prevIndex
		prevOp, prevIndex = op, curIndex
	}
}

// The common implicit-memory memarg has two bytes and no large base offset.
// Record only the hints it can contribute; all other encodings retain the full
// module-aware classifier, including its malformed-input cursor behavior.
func (s *byteBodyScanner) consumeShortMemoryHints(op, previous byte, local uint32, loopDepth int) bool {
	scan := s.r.Reader
	alignment, err := scan.Byte()
	if err != nil || alignment >= 64 {
		return false
	}
	offset, err := scan.Byte()
	if err != nil || offset >= 128 {
		return false
	}
	_ = s.r.Step(2)
	s.h.flags.set(hintTouchesMemory)
	s.h.addMemOp()
	if loopDepth != 0 {
		s.h.markLoopMemory()
	}
	if isExactBounds4Opcode(op) && offset == 0 {
		s.h.addBounds4Op()
	}
	if op <= 0x35 && previous == 0x20 {
		s.h.noteParamAddress(local)
	}
	return true
}

// Keep full instruction metadata outside the recursive scanner frame.
func (s *byteBodyScanner) noteMemoryInstructionHints(op, previous byte, local uint32, loopDepth, depth int, pathWeight int64) (calls bool, err error) {
	if op == 0xfd {
		s.h.flags.set(hintModuleSIMD)
	}
	var imm wasm.InstructionImmediate
	err = s.classifyInstructionInto(op, &imm)
	if err != nil {
		return false, err
	}
	// The classifier records the SIMD subopcode for these immediates.
	if op == 0xfd && (imm.Subopcode == 12 || imm.Subopcode == 13) { // v128.const or i8x16.shuffle
		s.h.immediateFreeOps |= vectorConstHintMask
	}
	if shared.InstructionNeedsInlineBoundary(op, imm.Kind) {
		s.h.flags.set(hintHasControlFlow)
		s.entryPrefix = false
	}
	if shared.InstructionNeedsEHFrame(op, imm.Kind) {
		s.h.flags.set(hintModuleEH)
		s.entryPrefix = false
	}
	if op == 0xfb {
		s.h.noteBoundaryEvent(shared.LocalEventCollection, depth)
		// Collector-backed GC instructions may enter the synchronous Go
		// helper bridge. Preserve LR and use call-safe local state for the
		// whole family; direct-only subopcodes pay only the frame-record cost.
		s.h.flags.set(hintHasCall)
		s.h.flags.set(hintHasNonDirectCall)
		s.h.markUnsupportedDynamicCall()
		if loopDepth != 0 {
			s.h.flags.set(hintHasLoopCall)
		}
		calls = true
	}
	switch imm.Kind {
	case wasm.InstrMemoryGrow:
		if !shared.SharedMemoryGrowMayCall(s.m, imm.Kind, imm.Index) {
			break
		}
		fallthrough
	case wasm.InstrMemoryAtomicNotify, wasm.InstrMemoryAtomicWait32, wasm.InstrMemoryAtomicWait64:
		s.h.noteBoundaryEvent(shared.LocalEventCollection, depth)
		s.h.flags.set(hintHasCall)
		s.h.flags.set(hintHasNonDirectCall)
		s.h.markUnsupportedDynamicCall()
		if loopDepth != 0 {
			s.h.flags.set(hintHasLoopCall)
		}
		calls = true
	}
	if op == 0x40 {
		s.loopMemoryGrow = true
	}
	if s.collectLoopMemoryBases && s.collectLoopIntConsts && loopDepth != 0 &&
		(op == 0x28 || op == 0x29 || op >= 0x2c && op <= 0x37 || op >= 0x3a && op <= 0x3e) &&
		(!imm.HasMemIndex || imm.MemIndex == 0) && imm.MemOffset >= 0x1000 && imm.MemOffset <= 0x7fffffff {
		s.noteLoopMemoryBase(int64(imm.MemOffset&^0xfff), loopDepth, pathWeight)
	}
	if imm.TouchesMemory {
		s.h.flags.set(hintTouchesMemory)
		s.h.addMemOp()
		if loopDepth != 0 {
			s.h.markLoopMemory()
		}
		if isExactBounds4Opcode(op) && imm.MemOffset == 0 && (!imm.HasMemIndex || imm.MemIndex == 0) {
			s.h.addBounds4Op()
		}
		if op >= 0x28 && op <= 0x35 && previous == 0x20 {
			s.h.noteParamAddress(local)
		}
	}
	if usesBulkScratch(imm.Kind) {
		s.h.noteBoundaryEvent(shared.LocalEventInvalidate, depth)
		s.h.flags.set(hintUsesBulkMem)
	}
	return calls, nil
}

func (s *byteBodyScanner) skipHintImmediate(op byte) error {
	if s.m != nil {
		return s.classifier.SkipImmediate(&s.r.Reader, op)
	}
	var imm wasm.InstructionImmediate
	return s.classifyInstructionInto(op, &imm)
}

func (s *byteBodyScanner) noteOtherInstructionHints(op byte) error {
	var imm wasm.InstructionImmediate
	err := s.classifyInstructionInto(op, &imm)
	if err != nil {
		return err
	}
	if shared.InstructionNeedsInlineBoundary(op, imm.Kind) {
		s.h.flags.set(hintHasControlFlow)
		s.entryPrefix = false
	}
	if shared.InstructionNeedsEHFrame(op, imm.Kind) {
		s.h.flags.set(hintModuleEH)
		s.entryPrefix = false
	}
	if imm.TouchesMemory {
		s.h.flags.set(hintTouchesMemory)
		s.h.addMemOp()
	}
	if usesBulkScratch(imm.Kind) {
		s.h.flags.set(hintUsesBulkMem)
	}
	return nil
}

func (s *byteBodyScanner) noteDirectCallRef(globalIdx uint32, inline, inLoop bool) {
	local := int(globalIdx) - s.importedFuncs
	if local < 0 || local >= len(s.moduleHints) && local >= len(s.parallelCalls) {
		return
	}
	if s.growCalls != nil {
		s.growCalls.Record(s.selfIdx-uint32(s.importedFuncs), uint32(local))
	}
	if count := s.h.callRelocSiteCount(); count != callRelocSiteCountMask {
		s.h.callRelocSites = s.h.callRelocSites&(callRelocLoopIntConstMask|callRelocUnsupportedDynamicMask) | count + 1
	}
	if len(s.parallelCalls) != 0 {
		target := &s.parallelCalls[local]
		target.direct.Add(1)
		if inline {
			target.inline.Add(1)
			if inLoop {
				target.loop.Store(true)
			}
		}
		return
	}
	target := &s.moduleHints[local]
	if target.directCallRefs != ^uint8(0) {
		target.directCallRefs++
	}
	if inline && target.inlineCallSites != ^uint16(0) {
		target.inlineCallSites++
	}
	if inline && inLoop {
		target.flags.set(hintHasInlineLoopCall)
	}
}

func (s *byteBodyScanner) branchHintAt(offset uint32) (bool, bool) {
	// The scanner visits instructions in bytecode order.
	for len(s.branchHints) > 0 && s.branchHints[0].Offset < offset {
		s.branchHints = s.branchHints[1:]
	}
	if len(s.branchHints) > 0 && s.branchHints[0].Offset == offset {
		return s.branchHints[0].Likely, true
	}
	return false, false
}

func (s *byteBodyScanner) classifyInstructionInto(op byte, imm *wasm.InstructionImmediate) error {
	var err error
	if s.m != nil {
		err = s.classifier.ClassifyInto(&s.r.Reader, op, imm)
	} else {
		start := s.r.Offset()
		err = wasm.ClassifyInstructionImmediateInto(&s.r.Reader, op, imm)
		if err != nil {
			// Legacy unit scanners may not carry a module. Retain their validated
			// single-memory memory64 retry without weakening module-aware walks.
			s.r.JumpTo(start)
			err = wasm.ClassifyInstructionImmediateIntoWithMemarg64(&s.r.Reader, op, imm, true)
		}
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

func (r *byteScanReader) has() bool { return r.HasNext() }

func (r *byteScanReader) off() int { return r.Offset() }

func (r *byteScanReader) byte() (byte, error) { return r.Byte() }

func shouldSkipStackFence(hasCall bool, nLocalSlots int, bodyBytesLen int) bool {
	return !hasCall && frameHdrBytes+8*nLocalSlots+8*bodyBytesLen <= 4096
}

func (h funcHints) memOpCount() uint32 { return h.memOps & memOpCountMask }

func (h funcHints) bounds4OpCount() uint32 { return h.memOps >> memOpCountBits & bounds4OpMask }

func (h funcHints) hasLoopMemory() bool { return h.memOps&loopMemoryMask != 0 }

func (h *funcHintView) markLoopMemory() { h.memOps |= loopMemoryMask }

func (h *funcHintView) addMemOp() {
	if h.memOpCount() != memOpCountMask {
		h.memOps++
	}
}

func (h *funcHintView) addBounds4Op() {
	if h.bounds4OpCount() != bounds4OpMask {
		h.memOps += 1 << memOpCountBits
	}
}

func isExactBounds4Opcode(op byte) bool {
	switch op {
	case 0x28, 0x2a, 0x34, 0x35, 0x36, 0x38, 0x3e:
		return true
	default:
		return false
	}
}
