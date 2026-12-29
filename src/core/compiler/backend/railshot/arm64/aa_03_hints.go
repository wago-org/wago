// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"math/bits"
	"unsafe"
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

func (h funcHints) hasFuncEHOps() bool {
	return h.immediateFreeOps&funcEHOpsHintMask != 0
}

func (h funcHints) preservesFP() bool {
	return h.immediateFreeOps&calleePreservesFPHintMask != 0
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

func (h funcHints) hasNestedLoop() bool {
	return h.callRelocSites&callRelocNestedLoopMask != 0
}

func (h *funcHints) markNestedLoop() {
	h.callRelocSites |= callRelocNestedLoopMask
}

func (h *funcHints) markLoopIntConsts() {
	h.callRelocSites |= callRelocLoopIntConstMask
}

const maxScoredLocals = 512

func retainedLocalScoreCount(h funcHints) int {
	n := int(h.localCount)
	if n > maxScoredLocals && !h.flags.has(hintIntervalRegionStorage) {
		return maxScoredLocals
	}
	return n
}

func (s funcHintSidecar) viewAt(h funcHints, function int) funcHintView {
	nLocals := int(h.localCount)
	localStart := int(h.localStart)
	localEnd := localStart + retainedLocalScoreCount(h)
	var localLastGet []uint32
	if s.localLastGetRangeCount == 0 && len(s.localLastGet) == len(s.localScore) && localEnd <= len(s.localLastGet) {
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
	var called bool
	var term byte
	var err error
	if len(h.localScore) == 0 && h.localEvents == nil && !collectLoopIntConsts && !collectLoopMemoryBases && len(branchHints) == 0 && m != nil && s.growCalls == nil {
		called, term, err = s.scanExprFastLarge(body)
	} else {
		called, term, err = s.scanExpr()
	}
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
	if !s.usesFP &&
		!s.h.flags.has(hintUsesBulkMem|hintModuleSIMD|hintHasFloatConst|hintHasNonDirectCall|hintCallsImport|hintModuleEH|hintHasLoop) &&
		!s.h.hasTailTransfer() && !s.h.hasStreamingReduction() && !s.h.hasVectorConstCandidates() {
		s.h.immediateFreeOps |= calleePreservesFPHintMask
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
	case 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
		0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a:
		return bits < -0xfff || bits > 0xfff
	case 0x36, 0x37:
		return intConstWideMoveCost(bits, typ) >= 2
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

func (s *byteBodyScanner) expressionParent(inline *[inlineHintExprDepth]hintExprParent, depth int) *hintExprParent {
	if depth < len(inline) {
		return &inline[depth]
	}
	return &s.exprParentOverflow[depth-len(inline)]
}

func (s *byteBodyScanner) scanExprFastLarge(body []byte) (bool, byte, error) {
	var inlineParents [inlineHintExprDepth]hintExprParent
	depth, loopDepth := 0, 0
	useLoopMask := s.nGlobals <= 32
	var loopGlobals uint32
	hotnessWeight := loopWeight(0)
	subHasCall := false
	flags := s.h.flags
	usesFP := s.usesFP
	pos := 0
	n := len(body)
	var prevOp byte
	for pos < n {
		op := body[pos]
		pos++
		// Fast path: immediate-free scalar ALU/compare/conversion opcodes.
		if op >= 0x45 && op <= 0xc4 {
			if (op >= 0x5b && op <= 0x66) || (op >= 0x8b && op <= 0xbf) {
				usesFP = true
			}
			prevOp = op
			continue
		}
		switch op {
		case 0x20, 0x21, 0x22: // local.get/set/tee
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
		case 0x41, 0x42: // i32.const / i64.const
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
		case 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e:
			if op == 0x2a || op == 0x2b || op == 0x38 || op == 0x39 {
				usesFP = true
			}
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
			s.h.addMemOp()
			if loopDepth != 0 {
				s.h.markLoopMemory()
			}
		case 0x01, 0x1a, 0x1b: // nop, drop, select
		case 0x0b: // end
			if depth == 0 {
				s.h.flags = flags
				s.usesFP = usesFP
				s.r.Reader = wasm.ReaderFrom(body[pos:])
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
				hotnessWeight = loopWeight(loopDepth)
			}
			depth--
			subHasCall = subHasCall || parent.hasCall
			prevOp = parent.op
			continue
		case 0x05: // else
			flags.set(hintHasControlFlow)
			if depth == 0 {
				return true, op, s.r.err(wasm.ErrInvalidInstruction, pos-1)
			}
			parent := s.expressionParent(&inlineParents, depth-1)
			if !parent.elsePending {
				return true, op, s.r.err(wasm.ErrInvalidInstruction, pos-1)
			}
			parent.elsePending = false
			parent.hasCall = parent.hasCall || subHasCall
			subHasCall = false
			prevOp = 0
			continue
		case 0x02, 0x03, 0x04, 0x1f: // block, loop, if, try_table
			flags.set(hintHasControlFlow)
			s.h.noteControlDepth(depth + 1)
			if op == 0x1f {
				flags.set(hintModuleEH)
				s.h.immediateFreeOps |= funcEHOpsHintMask
			}
			if op != 0x1f && pos < n && (body[pos] == 0x40 || (body[pos] >= 0x7b && body[pos] <= 0x7f)) {
				pos++
			} else {
				s.r.Reader = wasm.ReaderFrom(body[pos:])
				if err := wasm.SkipInstructionImmediate(&s.r.Reader, op); err != nil {
					return true, 0, err
				}
				pos += s.r.Reader.Offset()
			}
			parent := hintExprParent{op: op, hasCall: subHasCall}
			if op == 0x03 {
				flags.set(hintHasLoop)
				if useLoopMask {
					parent.elseWeightOrLoopMask = loopGlobals
					loopGlobals = 0
				} else {
					s.elig.push()
				}
				loopDepth++
				if loopDepth >= 2 {
					s.h.markNestedLoop()
				}
				hotnessWeight = loopWeight(loopDepth)
			} else if op == 0x04 {
				parent.elsePending = true
			}
			if depth == 20000 {
				return true, 0, s.r.err(wasm.ErrInstructionNestingLimitExceeded, pos)
			}
			if depth < len(inlineParents) {
				inlineParents[depth] = parent
			} else if slot := depth - len(inlineParents); slot < len(s.exprParentOverflow) {
				s.exprParentOverflow[slot] = parent
			} else {
				s.exprParentOverflow = append(s.exprParentOverflow, parent)
			}
			depth++
			subHasCall = false
			prevOp = 0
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
		case 0x10, 0x12: // call, return_call
			if op == 0x12 {
				s.h.immediateFreeOps |= tailTransferHintMask
			}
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
			if int(idx) < s.importedFuncs {
				flags.set(hintCallsImport)
			}
			if loopDepth != 0 {
				flags.set(hintHasLoopCall)
			}
			subHasCall = true
			if op == 0x10 && idx == s.selfIdx {
				flags.set(hintCallsSelf)
			}
			coldTrap := op == 0x10 && pos < len(body) && body[pos] == 0x00
			s.noteDirectCallRef(idx, op == 0x10, loopDepth != 0, coldTrap)
		case 0x11, 0x13: // indirect calls
			if op == 0x13 {
				s.h.immediateFreeOps |= tailTransferHintMask
			}
			s.r.Reader = wasm.ReaderFrom(body[pos:])
			if err := s.skipHintImmediate(op); err != nil {
				return true, 0, err
			}
			pos += s.r.Reader.Offset()
			flags.set(hintHasCall | hintHasNonDirectCall)
			if loopDepth != 0 {
				flags.set(hintHasLoopCall)
			}
			subHasCall = true
		case 0x14, 0x15: // call_ref, return_call_ref
			s.r.Reader = wasm.ReaderFrom(body[pos:])
			if buildfeatures.TypedFunctionReferences == 0 || buildfeatures.TailCall == 0 && op == 0x15 {
				return true, 0, wasm.SkipInstructionImmediate(&s.r.Reader, op)
			}
			if _, err := s.r.U32(); err != nil {
				return true, 0, err
			}
			pos += s.r.Reader.Offset()
			flags.set(hintHasCall | hintHasNonDirectCall)
			s.h.markUnsupportedDynamicCall()
			if loopDepth != 0 {
				flags.set(hintHasLoopCall)
			}
			subHasCall = true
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
			if gt, ok := s.m.GlobalTypeByIndex(idx); !ok || !isIntValType(gt.Type) {
				usesFP = true
			}
			if int(idx) < s.nGlobals {
				if op == 0x24 {
					addGlobalHotness(s.globalHints, idx, 2*hotnessWeight)
					s.globalHints.MarkWritten(idx)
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
		case 0x43: // f32.const
			usesFP = true
			flags.set(hintHasFloatConst)
			if pos+4 > n {
				return true, 0, s.r.err(wasm.ErrIndexOutOfBounds, pos)
			}
			pos += 4
		case 0x44: // f64.const
			usesFP = true
			flags.set(hintHasFloatConst)
			if pos+8 > n {
				return true, 0, s.r.err(wasm.ErrIndexOutOfBounds, pos)
			}
			pos += 8
		case 0x25, 0x26: // table.get/set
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
			if op == 0x26 {
				flags.set(hintMutatesTable)
				if tableSetMayCall(s.m, idx) {
					flags.set(hintHasCall | hintHasNonDirectCall)
					s.h.markUnsupportedDynamicCall()
					if loopDepth != 0 {
						flags.set(hintHasLoopCall)
					}
					subHasCall = true
				}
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
			if op == 0x40 || op >= 0xfb {
				usesFP = true
			}
			s.h.flags = flags
			s.r.Reader = wasm.ReaderFrom(body[pos:])
			calls, err := s.noteMemoryInstructionHints(op, prevOp, ^uint32(0), loopDepth, depth, 1)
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
			if err := s.noteOtherInstructionHints(op); err != nil {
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
				s.h.immediateFreeOps |= funcEHOpsHintMask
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
				if loopDepth >= 2 {
					s.h.markNestedLoop()
				}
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
			nextB, hasNext := s.r.Peek()
			coldTrap := op == 0x10 && hasNext && nextB == 0x00
			s.noteDirectCallRef(idx, op == 0x10, loopDepth != 0, coldTrap)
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
						s.h.localLastGet[idx] = uint32(s.r.off())
					}
				} else {
					addHotness(s.h.localScore, idx, 2*hotnessWeight)
				}
			}
		case 0x23, 0x24: // global.get/set
			idx, err := s.r.U32()
			if err != nil {
				return true, 0, err
			}
			if s.m != nil {
				if gt, ok := s.m.GlobalTypeByIndex(idx); !ok || !isIntValType(gt.Type) {
					s.usesFP = true
				}
			}
			if int(idx) < s.nGlobals {
				if op == 0x24 {
					addGlobalHotness(s.globalHints, idx, 2*hotnessWeight)
					s.globalHints.MarkWritten(idx)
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
					value, valueType, needed := bits, typ, loopIntConstNeedsRegister(next, bits, typ)
					selectedRegister := loopIntConstNeedsMulAddRegister(prevOp, next, typ)
					if needed || selectedRegister {
						s.noteLoopIntConst(value, valueType, loopDepth, pathWeight, next, selectedRegister)
					}
				}
			}
		case 0x43: // f32.const
			s.usesFP = true
			s.h.flags.set(hintHasFloatConst)
			if _, err := s.r.Bytes(4); err != nil {
				return true, 0, err
			}
		case 0x44: // f64.const
			s.usesFP = true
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
			if op == 0x2a || op == 0x2b || op == 0x38 || op == 0x39 || op == 0x40 || op >= 0xfb {
				s.usesFP = true
			}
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
			s.h.immediateFreeOps |= funcEHOpsHintMask
		default:
			if op >= 0x5b && op <= 0x66 || op >= 0x8b && op <= 0xbf {
				s.usesFP = true
			}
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
		s.h.immediateFreeOps |= funcEHOpsHintMask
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

func (h *funcHintView) setLocalEventSummary(count int, overflow bool) {
	if count > int(localEventCountMask) {
		count = int(localEventCountMask)
	}
	h.localEventMeta = uint32(count)
	if overflow {
		h.localEventMeta |= localEventOverflow
	}
}

func (h *funcHintView) noteBoundaryEvent(kind shared.LocalEventKind, depth int) {
	if h.localEvents != nil {
		h.localEvents.Append(kind, shared.NoLocal, depth)
	}
}

func (h *funcHintView) markLoadDefined(idx uint32) {
	if int(idx) < len(h.localScore) {
		h.localScore[idx] |= localScoreLoadDefined
	}
}

func addGlobalHotness(accum *shared.GlobalHintAccumulator, idx uint32, delta int64) {
	accum.Add(idx, delta)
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

func (s *byteBodyScanner) noteDirectCallRef(globalIdx uint32, inline, inLoop, coldTrap bool) {
	local := int(globalIdx) - s.importedFuncs
	if local < 0 || local >= len(s.moduleHints) && local >= len(s.parallelCalls) {
		return
	}
	if s.growCalls != nil {
		s.growCalls.Record(s.selfIdx-uint32(s.importedFuncs), uint32(local))
	}
	if !coldTrap {
		if count := s.h.callRelocSiteCount(); count != callRelocSiteCountMask {
			s.h.callRelocSites = s.h.callRelocSites&(callRelocNestedLoopMask|callRelocLoopIntConstMask|callRelocUnsupportedDynamicMask) | count + 1
		}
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

var blockEntryInitEnabled = true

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
	loopWeightFactor    = 10
	maxLoopWeightDepth  = 6
	branchHintWeight    = 8
	maxBranchPathWeight = int64(1 << 20)
)

func weightedBranchPath(weight int64) int64 {
	if weight >= maxBranchPathWeight/branchHintWeight {
		return maxBranchPathWeight
	}
	return weight * branchHintWeight
}

type funcHintFlags uint16

const (
	hintHasCall funcHintFlags = 1 << iota
	hintCallsSelf
	hintHasLoop
	hintTouchesMemory
	hintHasInlineLoopCall
	hintUsesBulkMem
	hintMutatesTable
	hintHasControlFlow
	hintModuleEH
	hintHasFloatConst
	hintIntervalRegionStorage
	hintPreservesCallerPins
	hintHasLoopCall
	hintHasNonDirectCall
	hintCallsImport
	hintModuleSIMD
)

// funcHints is everything scanFuncBody yields.
type funcHints struct {
	// memOps packs a saturated memory-op count in the low 20 bits, exact
	// memory-zero offset+width=four accesses in the next 11 bits, and whether a
	// loop contains a memory operation in the high bit. Keeping the
	// secondary frequency in existing header storage preserves the 28-byte hint.
	memOps          uint32
	localStart      uint32
	globalStart     uint32
	globalCount     uint32
	localCount      uint16 // complete parameter-plus-declared-local population
	inlineCallSites uint16 // saturated ordinary direct call sites targeting this local function
	flags           funcHintFlags
	directCallRefs  uint8 // saturated call + return_call references targeting this local function
	// maxControlDepth stores the greatest simultaneously open structured-control
	// depth in its low seven bits. 127 is the saturated fallback sentinel; the
	// high bit records a hot scalar-result join without growing this fixed header.
	maxControlDepth uint8
	// callRelocSites packs a saturated direct-call count in the low 14 bits.
	// The high bits retain sparse loop-constant presence and fail closed for
	// non-table dynamic/helper calls without growing the compact hint record.
	callRelocSites   uint16
	immediateFreeOps uint16 // saturated density plus compact pattern flags
}

const (
	immediateFreeOpCountMask   = uint16(1<<9 - 1)
	vectorConstHintMask        = uint16(1 << 9)
	funcEHOpsHintMask          = uint16(1 << 10)
	calleePreservesFPHintMask  = uint16(1 << 11)
	tailTransferHintMask       = uint16(1 << 12)
	loopI32OneHintMask         = uint16(1 << 13)
	loopI64OneHintMask         = uint16(1 << 14)
	streamingReductionHintMask = uint16(1 << 15)
	loopIntOneHintMask         = loopI32OneHintMask | loopI64OneHintMask
)

const (
	callRelocSiteCountMask          = uint16(1<<13 - 1)
	callRelocNestedLoopMask         = uint16(1 << 13)
	callRelocLoopIntConstMask       = uint16(1 << 14)
	callRelocUnsupportedDynamicMask = uint16(1 << 15)
)

func (h *funcHints) markUnsupportedDynamicCall() {
	h.callRelocSites |= callRelocUnsupportedDynamicMask
}

// funcHintView reconstructs scan/compile slices on the stack. Only funcHints is
// retained per function; all variable-length data lives in one module sidecar.
type funcHintView struct {
	funcHints
	scalarMergeWeight uint32 // scan-only; retained as one threshold bit in maxControlDepth
	entryInitialized  uint64 // scan-local view; compilation decodes bits during pin planning
	paramAddressSeen  uint64 // scan-local first direct scalar-load use; second use is retained in localScore
	nLocals           int
	localScore        []uint32
	localLastGet      []uint32
	sparseGlobals     []shared.GlobalHint
	localEvents       *shared.LocalEventTape // scan-only, never copied into funcHints
	localEventMeta    uint32                 // reconstructed from the sparse sidecar
	residencyShadow   shared.ResidencyShadowSummary
	loopIntConst      [4]int64
	loopIntConstTypes uint8 // two bits per entry: 1=i32, 2=i64, 3=memory page base
	loopIntConstCount uint8
}

type loopIntConstHintEntry struct {
	function uint32
	bits     [4]int64
	types    uint8
	count    uint8
}

type funcHintSidecar struct {
	localScore             []uint32 // immutable after scanning; zero-score views may share backing
	localLastGet           []uint32
	sparseGlobals          []shared.GlobalHint
	localEventMeta         []uint32 // ordered localStart, packed event summary pairs
	residencyShadow        []shared.ResidencyShadowEntry
	loopIntConsts          []loopIntConstHintEntry
	privateGlobalOwner     []int32                   // per-global sole local funcIdx owner (-1 unused, -2 shared/imported/exported)
	globalInitOnlyWriter   []int32                   // per-global sole uncalled init writer (-1 never written, >=0 sole uncalled writer, -2 mutable)
	startGlobalConsts      []shared.StartGlobalConst // per-global constant written unconditionally by m.Start
	startReachable         []bool                    // local functions transitively reachable from m.Start
	startFuncIdx           int                       // local index of m.Start (-1 if none)
	localLastGetRangeCount uint32
	arena                  *coreruntime.ScratchArena
}

func (s *funcHintSidecar) close() {
	if s != nil && s.arena != nil {
		_ = s.arena.Close()
		s.arena = nil
	}
}

func (s funcHintSidecar) view(h funcHints) funcHintView {
	return s.viewAt(h, -1)
}

// immutableTableHint is one module-owned proof shared by every function
// compilation. It must not be copied into the retained per-function summaries.
type immutableTableHint struct {
	local             bool
	preparedLocal     bool
	internalEntries   bool
	preparedTargets   []uint64
	preparedIndex     *immutablePreparedIndex
	typeKey           uint64
	typed             bool
	monomorphicTarget int
}

const (
	hotScalarMergeBit       = uint8(0x80)
	hotScalarMergeThreshold = uint32(100)
)

func scalarMergeBlockType(bt wasm.BlockType) bool {
	return bt.Kind == wasm.BlockVal && (bt.Val == wasm.I32 || bt.Val == wasm.I64 || bt.Val == wasm.F32 || bt.Val == wasm.F64)
}

const (
	localEventCountMask = uint32(1<<17 - 1)
	localEventOverflow  = uint32(1 << 17)
)

func (h funcHintView) localEventCount() int { return int(h.localEventMeta & localEventCountMask) }
func (h funcHintView) localEventOverflowed() bool {
	return h.localEventMeta&localEventOverflow != 0
}

func newFuncHints(nLocals, nGlobals int) funcHintView {
	h := funcHintsWithStorage(make([]uint32, nLocals))
	h.localLastGet = make([]uint32, nLocals)
	h.localCount = uint16(nLocals)
	h.nLocals = nLocals
	return h
}

const (
	localScoreEntryInitialized = uint32(1 << 31)
	// A self-load-defined i32 local is a dependent-address carrier. Keeping an
	// explicit W-register rename before using it as an address shortens the load
	// dependency chain on Apple ARM cores, so retain this bounded provenance from
	// the existing body scan without allocating another sidecar.
	localScoreLoadDefined = uint32(1 << 30)
	// A parameter used directly as a scalar-load address at least twice can pay
	// one entry canonicalization instead of one canonicalization per load. The
	// first occurrence stays scan-local so the retained score spends one bit only
	// on proven reuse.
	localScoreParamAddressReuse = uint32(1 << 29)
	localScoreHotnessMask       = localScoreParamAddressReuse - 1
)

func finishGlobalHints(h funcHintView, accum *shared.GlobalHintAccumulator) funcHintView {
	h.sparseGlobals = accum.AppendTo(h.sparseGlobals[:0])
	h.globalCount = uint32(len(h.sparseGlobals))
	return h
}

func markGlobalEligible(accum *shared.GlobalHintAccumulator, idx uint32) {
	accum.MarkEligible(idx)
}

type globalEligibilityTracker struct {
	marks    []uint32
	nGlobals int
	epoch    uint32
	globals  []uint32
	frames   []globalEligibilityFrame
}

type globalEligibilityFrame struct {
	start int
	epoch uint32
}

func (t *globalEligibilityTracker) push() int {
	if len(t.marks) == 0 && t.nGlobals != 0 {
		t.marks = make([]uint32, t.nGlobals)
	}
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
func scanFuncBody(fn wasm.Func, nLocals, nGlobals int, selfIdx uint32, branchHints []wasm.BranchHint, m *wasm.Module) (funcHintView, error) {
	h := newFuncHints(nLocals, nGlobals)
	elig := newGlobalEligibilityTracker(nGlobals)
	var accum shared.GlobalHintAccumulator
	accum.Reset(nGlobals)
	var scanner byteBodyScanner
	h, err := scanner.scanFuncBodyIntoModule(fn, nLocals, nGlobals, selfIdx, branchHints, h, &elig, m, nil, nil, 0, &accum, true, loopMemoryBaseEnabled)
	return finishGlobalHints(h, &accum), err
}

// scanBody performs the AST pre-scan walk. selfIdx is the function's global
// function index (for callsSelf).
func scanBody(body wasm.Expr, nLocals, nGlobals int, selfIdx uint32) funcHintView {
	h := newFuncHints(nLocals, nGlobals)
	elig := newGlobalEligibilityTracker(nGlobals)
	var accum shared.GlobalHintAccumulator
	accum.Reset(nGlobals)
	return finishGlobalHints(scanBodyInto(body, nLocals, nGlobals, selfIdx, h, &elig, nil, &accum), &accum)
}

func noteASTPhysicalEvent(h *funcHintView, kind wasm.InstrKind, depth int) {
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
	default:
		if gcOrAtomicInstructionMayCall(kind) {
			event = shared.LocalEventCollection
		} else if wasm.IsSIMDValidationInstructionKind(kind) {
			event = shared.LocalEventPressure
		} else {
			return
		}
	}
	h.noteBoundaryEvent(event, depth)
}

func tableSetMayCall(m *wasm.Module, index uint32) bool {
	if m == nil {
		return true
	}
	tt, ok := m.TableType(index)
	if !ok {
		return true
	}
	// Only function and external references are certainly free of the GC write
	// barrier. Indexed reference types are conservatively treated as collector
	// references, without allocating a type lookup table during hint collection.
	if tt.Ref.Heap().Kind() == wasm.HeapAbs {
		switch tt.Ref.Heap().Abs() {
		case wasm.HeapFunc, wasm.HeapNoFunc, wasm.HeapExtern, wasm.HeapNoExtern:
			return false
		}
	}
	return true
}

func scanBodyInto(body wasm.Expr, nLocals, nGlobals int, selfIdx uint32, h funcHintView, elig *globalEligibilityTracker, m *wasm.Module, globalHints *shared.GlobalHintAccumulator) funcHintView {
	elig.reset()
	// walk returns whether the subtree contains a call. curLoop identifies the
	// innermost enclosing loop whose globals are being considered for eligibility.
	var walk func(instrs []wasm.Instruction, depth int, curLoop int) bool
	walk = func(instrs []wasm.Instruction, depth int, curLoop int) bool {
		w := loopWeight(depth)
		sub := false
		for i := range instrs {
			in := &instrs[i]
			if in.Kind == wasm.InstrReturnCall || in.Kind == wasm.InstrReturnCallIndirect {
				h.immediateFreeOps |= tailTransferHintMask
			}
			if i >= 2 && in.Kind == wasm.InstrI32Add && instrs[i-1].Kind == wasm.InstrI32Add && instrs[i-2].Kind == wasm.InstrI32Add {
				h.immediateFreeOps |= streamingReductionHintMask
			}
			if isExactBounds4Kind(in.Kind) {
				memarg := in.MemArg()
				if memarg.Offset == 0 && (memarg.Mem == nil || *memarg.Mem == 0) {
					h.addBounds4Op()
				}
			}
			if depth != 0 && (in.Kind == wasm.InstrBlock || in.Kind == wasm.InstrIf) && scalarMergeBlockType(in.BlockType()) {
				h.addScalarMergeWeight(loopWeight(depth))
			}
			noteASTPhysicalEvent(&h, in.Kind, depth)
			if in.Kind == wasm.InstrF32Const || in.Kind == wasm.InstrF64Const {
				h.flags.set(hintHasFloatConst)
			}
			if in.Kind == wasm.InstrV128Const || in.Kind == wasm.InstrI8x16Shuffle {
				h.immediateFreeOps |= vectorConstHintMask
			}
			if wasm.IsSIMDValidationInstructionKind(in.Kind) {
				h.flags.set(hintModuleSIMD)
			}
			if gcOrAtomicInstructionMayCall(in.Kind) || shared.SharedMemoryGrowMayCall(m, in.Kind, in.Index) {
				sub = true
				h.flags.set(hintHasCall)
				h.flags.set(hintHasNonDirectCall)
				h.markUnsupportedDynamicCall()
				if curLoop >= 0 {
					h.flags.set(hintHasLoopCall)
				}
			}
			if shared.InstructionNeedsInlineBoundary(0, in.Kind) {
				h.flags.set(hintHasControlFlow)
				if in.Kind == wasm.InstrLoop {
					h.flags.set(hintHasLoop)
				}
			}
			if shared.InstructionNeedsEHFrame(0, in.Kind) {
				h.flags.set(hintModuleEH)
			}
			if usesBulkScratch(in.Kind) {
				h.flags.set(hintUsesBulkMem)
			}
			switch in.Kind {
			case wasm.InstrCall, wasm.InstrReturnCall, wasm.InstrCallRef, wasm.InstrReturnCallRef:
				sub = true
				h.flags.set(hintHasCall)
				// The legacy AST view does not retain imported-function cardinality.
				// Fail closed for cold-local-call pinning; decoded byte bodies carry
				// the exact local/import distinction below.
				h.flags.set(hintHasNonDirectCall)
				h.markUnsupportedDynamicCall()
				if curLoop >= 0 {
					h.flags.set(hintHasLoopCall)
				}
				if in.Kind == wasm.InstrCall && in.Index == selfIdx {
					h.flags.set(hintCallsSelf)
				}
			case wasm.InstrCallIndirect, wasm.InstrReturnCallIndirect:
				sub = true
				h.flags.set(hintHasCall)
				h.flags.set(hintHasNonDirectCall)
				// Programmatic AST bodies are deliberately fail-closed: the byte
				// scanner is the production path that proves table-only dispatch.
				h.markUnsupportedDynamicCall()
				if curLoop >= 0 {
					h.flags.set(hintHasLoopCall)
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
			case wasm.InstrTableSet, wasm.InstrTableInit, wasm.InstrTableCopy,
				wasm.InstrTableGrow, wasm.InstrTableFill:
				h.flags.set(hintMutatesTable)
			default:
				if instrTouchesMemory(in.Kind) {
					h.flags.set(hintTouchesMemory)
					h.addMemOp()
					if curLoop >= 0 {
						h.markLoopMemory()
					}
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
	return scanBodyBytesWithHints(body, 0, nLocals, nGlobals, selfIdx, nil)
}

func scanBodyBytesWithHints(body []byte, localDeclBytes uint32, nLocals int, nGlobals int, selfIdx uint32, branchHints []wasm.BranchHint) (funcHintView, error) {
	h := newFuncHints(nLocals, nGlobals)
	elig := newGlobalEligibilityTracker(nGlobals)
	var accum shared.GlobalHintAccumulator
	accum.Reset(nGlobals)
	var scanner byteBodyScanner
	h, err := scanner.scanBodyBytesIntoModule(body, localDeclBytes, nLocals, nGlobals, selfIdx, branchHints, h, &elig, nil, nil, nil, nil, 0, &accum, true, loopMemoryBaseEnabled)
	return finishGlobalHints(h, &accum), err
}

type loopIntConstCandidate struct {
	bits      int64
	scoreType uint64 // saturated score in low 62 bits; value type in high 2 bits
}

const maxLoopIntConstCandidates = 8

const loopIntConstScoreMask = uint64(1<<62 - 1)

type byteBodyScanner struct {
	growCalls              *shared.GrowCallSummary
	exprParentOverflow     []hintExprParent
	r                      byteScanReader
	h                      funcHintView
	nLocals                int
	nGlobals               int
	selfIdx                uint32
	localDeclBytes         uint32
	branchHints            []wasm.BranchHint
	elig                   *globalEligibilityTracker
	globalHints            *shared.GlobalHintAccumulator
	m                      *wasm.Module
	classifier             wasm.ModuleInstructionClassifier
	moduleHints            []funcHints
	parallelCalls          []parallelCalleeHints
	importedFuncs          int
	entryPrefix            bool
	usesFP                 bool
	entrySeen              uint64
	entryBlockGP           uint64
	entryBlockTypesReady   bool
	collectLoopIntConsts   bool
	collectLoopMemoryBases bool
	loopIntConsts          [maxLoopIntConstCandidates]loopIntConstCandidate
	loopIntConstN          uint8
	loopMemoryGrow         bool
	loopMemoryBases        [4]loopIntConstCandidate
	loopMemoryBaseN        uint8
}

// hintExprParent holds the state needed to resume an expression after a nested
// block, loop or conditional. Deep Wasm nesting must not grow the host stack.
type hintExprParent struct {
	pathWeight           uint32 // weightedBranchPath caps path weights at 1 << 20
	elseWeightOrLoopMask uint32 // else weight or saved enclosing-loop globals
	prevIndex            uint32
	prevOp               byte
	op                   byte
	hasCall              bool
	elsePending          bool
}

const inlineHintExprDepth = 8

type byteScanReader struct{ wasm.Reader }

func (r *byteScanReader) err(code wasm.DecodeErrorCode, off int) error {
	return &wasm.DecodeError{Code: code, Offset: off}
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

const (
	memOpCountBits = 20
	memOpCountMask = uint32(1<<memOpCountBits - 1)
	loopMemoryMask = uint32(1 << 31)
	bounds4OpMask  = uint32(1<<(31-memOpCountBits) - 1)
)

func isExactBounds4Kind(k wasm.InstrKind) bool {
	switch k {
	case wasm.InstrI32Load, wasm.InstrF32Load, wasm.InstrI64Load32S, wasm.InstrI64Load32U,
		wasm.InstrI32Store, wasm.InstrF32Store, wasm.InstrI64Store32:
		return true
	default:
		return false
	}
}
