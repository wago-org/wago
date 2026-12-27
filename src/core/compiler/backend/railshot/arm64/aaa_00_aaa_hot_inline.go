// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"strings"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// envDefaultOn parses a default-on (opt-out) boolean knob: empty/unset means
// enabled; 0/false/off/no disables it.
func envDefaultOn(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

func (ts inlineTargetTable) empty() bool { return ts.data == nil || len(ts.data.targets) == 0 }

func (ts inlineTargetTable) omitStandaloneBody(localIdx int, hostAdapter bool) bool {
	if !inlineDeadBodyEnabled || hostAdapter {
		return false
	}
	t := ts.target(ts.first + localIdx)
	return t != nil && t.omitStandalone
}

// buildInlineTargets returns the straight-line leaf inline candidates keyed by
// GLOBAL function index, or an empty table when inlining is disabled. Candidacy
// here is a property of the callee alone (the call-site count only mattered for the report),
// so a call to one of these can be spliced wherever it appears.
func inlineBodyContainsUnreachable(body []byte, classifier wasm.ModuleInstructionClassifier) bool {
	r := wasm.NewReader(body)
	var imm wasm.InstructionImmediate
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return true
		}
		if op == 0x00 {
			return true
		}
		if err := classifier.ClassifyInto(r, op, &imm); err != nil {
			return true
		}
	}
	return false
}

func buildInlineTargets(m *wasm.Module, allHints []funcHints, policy CodegenPolicy, tailLoops ...bool) inlineTargetTable {
	allowTail := buildfeatures.TailCall != 0 && len(tailLoops) > 0 && tailLoops[0]
	forbidUnreachable := len(tailLoops) > 1 && tailLoops[1]
	if !policy.EnabledOption(optInline) {
		return inlineTargetTable{}
	}
	hasCall := false
	for i := range allHints {
		if allHints[i].flags.has(hintHasCall) {
			hasCall = true
			break
		}
	}
	if !hasCall {
		return inlineTargetTable{}
	}
	importedFuncs := m.ImportedFuncCount()
	if uint64(len(m.Code)) > uint64(^uint32(0)) {
		return inlineTargetTable{}
	}
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	candidateCount, typeCount := 0, 0
	var slots []uint32
	for i := range m.Code {
		ft, facts, ok := inlineTargetFacts(m, allHints, i, policy, classifier, allowTail)
		if !ok {
			continue
		}
		if forbidUnreachable && inlineBodyContainsUnreachable(m.Code[i].BodyBytes, classifier) {
			continue
		}
		if slots == nil {
			slots = make([]uint32, len(m.Code))
		}
		// Reuse the final index as temporary candidate metadata. Zero still
		// means absent; distinguish the tuple proof until the target is built.
		slots[i] = 1
		if facts.boundedTuple {
			slots[i] = 2
		}
		candidateCount++
		add := int(allHints[i].localCount) + len(ft.Results)
		if add < 0 || typeCount > int(^uint32(0))-add {
			// Inlining is optional. Fall back to direct calls instead of retaining a
			// sidecar whose compact 32-bit ranges cannot represent this module.
			return inlineTargetTable{}
		}
		typeCount += add
	}
	if candidateCount == 0 || candidateCount >= int(inlineTargetInvalid) {
		return inlineTargetTable{}
	}
	data := &inlineTargetData{
		slots:   slots,
		targets: make([]inlineTarget, 0, candidateCount),
		types:   make([]machineType, 0, typeCount),
	}
	targets := inlineTargetTable{first: importedFuncs, data: data, classifier: classifier}
	for i := range m.Code {
		candidate := slots[i]
		if candidate == 0 {
			continue
		}
		appendInlineTargetEntry(m, allHints, i, candidate, importedFuncs, policy, targets.classifier, allowTail, true, data)
	}
	if policy.CompactNative {
		pruneNestedSizeInlineTargets(m, &targets)
	}
	return targets
}

// appendInlineTargetEntry materializes one admitted inline candidate into data.
// Shared by eager buildInlineTargets and lazy buildInlineTargetsForBatch.
func appendInlineTargetEntry(m *wasm.Module, allHints []funcHints, i int, candidate uint32, importedFuncs int, policy CodegenPolicy, classifier wasm.ModuleInstructionClassifier, allowTail, allowOmitStandalone bool, data *inlineTargetData) {
	ft, facts, _ := inlineTargetBaseFacts(m, allHints, i)
	facts.boundedTuple = candidate == 2
	h := allHints[i]
	localStart := len(data.types)
	for _, p := range ft.Params {
		data.types = append(data.types, mtOf(p))
	}
	for _, run := range m.Code[i].Locals.Runs {
		for k := 0; k < int(run.Count); k++ {
			data.types = append(data.types, mtOf(run.Type))
		}
	}
	localEnd := len(data.types)
	for _, result := range ft.Results {
		data.types = append(data.types, mtOf(result))
	}
	resultEnd := len(data.types)
	res0 := mtNone
	if len(ft.Results) > 0 {
		res0 = data.types[localEnd]
	}
	params := uint32(facts.params)
	if allowTail && tailLoopInlineCandidate(m, allHints, i, policy) {
		params |= inlineTailLoopFlag
		facts.hasControlFlow = true
	}
	if recursiveInlineCandidate(m, allHints, i, facts, policy) {
		params |= inlineRecursiveFlag
	}
	zeroMask := uint8(0)
	if buildfeatures.TailCall != 0 && params&inlineTailLoopFlag != 0 {
		zeroMask = tailInlineZeroMask(m.Code[i].BodyBytes, facts.params, int(h.localCount), classifier)
	}
	data.targets = append(data.targets, inlineTarget{
		body:           m.Code[i].BodyBytes,
		globalIdx:      importedFuncs + i,
		localDeclBytes: m.Code[i].LocalDeclBytes,
		typeStart:      uint32(localStart),
		localTypeEnd:   uint32(localEnd),
		resultTypeEnd:  uint32(resultEnd),
		params:         params,
		res0:           res0,
		tailZeroMask:   zeroMask,
		touchesMem:     facts.touchesMem,
		touchesGlob:    facts.touchesGlobal,
		hasCtrl:        facts.hasControlFlow,
		omitStandalone: allowOmitStandalone && policy.CompactNative &&
			h.inlineCallSites == 1 && h.directCallRefs == 1 && !h.flags.has(hintHasInlineLoopCall),
		scalarLeaf: facts.regABIFits && facts.params <= 8 && facts.results == 1 && facts.declaredLocals == 0 &&
			!facts.hasControlFlow && !facts.touchesMem && !facts.touchesGlobal && readonlyIntegerScalarBody(m.Code[i].BodyBytes, classifier),
		pairLeaf: facts.regABIIntOnly && facts.params <= 4 && facts.results == 2 && facts.declaredLocals == 0 &&
			facts.calleeCount == 0 && !facts.hasControlFlow && !facts.touchesMem && !facts.touchesGlobal && len(m.Code[i].BodyBytes) <= 16 &&
			shared.IsStraightLineBlock(wasm.NewReader(m.Code[i].BodyBytes), &classifier),
		tupleControl: (facts.hasLoop || facts.bodyBytes > inlineSmallBodyBytes) && facts.inlineIntegerTuple(policy),
	})
	data.slots[i] = uint32(len(data.targets))
}

// reserveInlineLocals scans the caller body for calls to inline targets and, for
// each distinct spliced callee, reserves its params+locals as fresh frame locals
// PAST f.nLocals (so the prologue's zeroDeclaredLocals — bounded by f.nLocals —
// never touches them; each splice binds/zeroes them itself). Records the base for
// callOp. Must run after assignPinnedLocals (which sizes f.locals): the reserved
// locals normally remain unpinned; bounded integer tuples can use spare pins in
// a call-free caller that does not advertise preserving its caller's pins.
// All splice sites share one region. setLocal preserves outstanding references
// before rebinding it, and declared-local callees eagerly realize their results.
// Recursive targets reserve one region per admitted depth so nested splices
// cannot overwrite an outer parameter home.
func (f *fn) reserveInlineLocals(callees []*inlineTarget, targets inlineTargetTable) {
	if len(callees) == 0 {
		return
	}
	f.inlineTargets = targets
	if len(callees) <= maxRetainedInlineBases {
		clear(f.scratchState().inlineBasePool)
		if f.scratchState().inlineBasePool == nil {
			f.scratchState().inlineBasePool = make(map[int]int, len(callees))
		}
		f.inlineBase = f.scratchState().inlineBasePool
	} else {
		f.inlineBase = make(map[int]int, len(callees))
	}
	for _, t := range callees {
		if t.tupleControl && f.makesCalls {
			continue
		}
		base := len(f.localType)
		depth := 1
		if t.recursive() {
			depth = recursiveInlineDepth
		}
		for level := 0; level < depth; level++ {
			for _, lt := range targets.localTypes(t) {
				f.localType = append(f.localType, lt)
				// compileFuncAttempt rejects the completed frame before any of these
				// homes are consumed. Accepted native frames are far below uint32
				// slots, so this representation is exact on every successful path.
				f.localSlot = append(f.localSlot, uint32(f.nLocalSlots))
				f.nLocalSlots += lt.stackSlots()
				f.locals = append(f.locals, localDef{reg: regNone, state: lsMem, pinSlot: unpinnedSlot})
			}
		}
		if t.tailLoop() && !f.makesCalls {
			pool := gpPinPoolWithPolicy(nil, true, f.nParams, true, f.policy)
			for i := base; i < len(f.localType); i++ {
				for _, reg := range pool {
					if !f.reserved.has(reg) && !f.pinnedLocalMask.has(reg) {
						f.setLocalPin(i, reg, false)
						break
					}
				}
			}
		}
		if t.tailLoop() {
			f.noteTailInlineDivConstants(t.body)
		}
		f.inlineBase[t.globalIdx] = base
		if (t.integerPairLeaf() || t.tupleControl) && !f.makesCalls && !f.preserveCallerPins && !f.policy.CompactNative {
			// Respect the caller's fixed roles and existing pins, including the
			// scalar merge register. Preserve the allocator's transient budget.
			var storage [24]Reg
			pool := gpPinPoolWithPolicy(storage[:0], true, f.nParams, true, f.policy)
			for i := base; i < len(f.locals); i++ {
				for _, reg := range pool {
					if reg == mergeReg || f.reserved.has(reg) || f.pinnedLocalMask.has(reg) || f.pinnedLocalMask.count() >= gpPinLimit(f.reserved) {
						continue
					}
					f.setLocalPin(i, reg, false)
					if t.tupleControl {
						f.stats.peep("inline-integer-tuple-local-pin")
					} else {
						f.stats.peep("inline-integer-pair-param-pin")
					}
					break
				}
			}
		}
	}
	if f.pinnedLocalMask.has(mergeReg) {
		f.regMerge = false
	}
}

// inlinePlanTouchesMemory reports whether any spliced callee touches linear
// memory — used to extend the caller's touchesMemory for the guard-page pin
// exclusion, since the spliced memory ops run in the caller's frame.
func inlinePlanTouchesMemory(callees []*inlineTarget) bool {
	for _, t := range callees {
		if t.touchesMem {
			return true
		}
	}
	return false
}

func (f *fn) sourceLabelFrame(label uint32) int {
	frame := len(f.ctrl) - 1 - int(label)
	if f.inlineTailLoopFrame != 0 && frame == f.inlineTailLoopFrame-1 {
		return frame - 1
	}
	return frame
}
