// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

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
