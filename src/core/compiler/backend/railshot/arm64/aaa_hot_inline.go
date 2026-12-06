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

func inlineOK(f inlineFacts, policy CodegenPolicy) bool {
	switch {
	case f.moduleEH:
		return false
	case policy.CompactNative:
		return compactInlineOK(f, policy)
	case f.hasControlCall, f.calleeCount > 0, !f.regABIIntOnly:
		return false
	case f.inlineIntegerTuple(policy):
		return true
	case f.hasLoop:
		return false
	case f.bodyBytes > inlineMaxBytes:
		return false
	default:
		return true
	}
}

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

func (ts inlineTargetTable) target(globalIdx int) *inlineTarget {
	localIdx := globalIdx - ts.first
	if ts.data == nil || localIdx < 0 || localIdx >= len(ts.data.slots) {
		return nil
	}
	slot := ts.data.slots[localIdx]
	if slot == 0 || slot&inlineTargetInvalid != 0 {
		return nil
	}
	return &ts.data.targets[slot-1]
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
func buildInlineTargets(m *wasm.Module, allHints []funcHints, policy CodegenPolicy, tailLoops ...bool) inlineTargetTable {
	allowTail := buildfeatures.TailCall != 0 && len(tailLoops) > 0 && tailLoops[0]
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
			zeroMask = tailInlineZeroMask(m.Code[i].BodyBytes, facts.params, int(h.localCount), targets.classifier)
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
			omitStandalone: policy.CompactNative &&
				h.inlineCallSites == 1 && h.directCallRefs == 1 && !h.flags.has(hintHasInlineLoopCall),
			scalarLeaf: facts.regABIIntOnly && facts.params <= 4 && facts.results == 1 && facts.declaredLocals == 0 &&
				!facts.hasControlFlow && !facts.touchesMem && !facts.touchesGlobal && readonlyIntegerScalarBody(m.Code[i].BodyBytes, targets.classifier),
			pairLeaf: facts.regABIIntOnly && facts.params <= 4 && facts.results == 2 && facts.declaredLocals == 0 &&
				facts.calleeCount == 0 && !facts.hasControlFlow && !facts.touchesMem && !facts.touchesGlobal && len(m.Code[i].BodyBytes) <= 16 &&
				shared.IsStraightLineBlock(wasm.NewReader(m.Code[i].BodyBytes), targets.classifier),
			tupleControl: (facts.hasLoop || facts.bodyBytes > inlineMaxBytes) && facts.inlineIntegerTuple(policy),
		})
		data.slots[i] = uint32(len(data.targets))
	}
	if policy.CompactNative {
		pruneNestedSizeInlineTargets(m, &targets)
	}
	return targets
}

func inlineTargetFacts(m *wasm.Module, allHints []funcHints, i int, policy CodegenPolicy, classifier wasm.ModuleInstructionClassifier, tailLoops ...bool) (*wasm.CompType, inlineFacts, bool) {
	ft, facts, ok := inlineTargetBaseFacts(m, allHints, i)
	if !ok {
		return nil, inlineFacts{}, false
	}
	facts.boundedTuple = boundedIntegerTupleBody(m.Code[i], facts, classifier)
	return ft, facts, inlineOK(facts, policy) || recursiveInlineCandidate(m, allHints, i, facts, policy) || buildfeatures.TailCall != 0 && len(tailLoops) > 0 && tailLoops[0] && tailLoopInlineCandidate(m, allHints, i, policy)
}

func inlineTargetBaseFacts(m *wasm.Module, allHints []funcHints, i int) (*wasm.CompType, inlineFacts, bool) {
	body := m.Code[i].BodyBytes
	if len(body) == 0 {
		return nil, inlineFacts{}, false
	}
	ft, ok := m.LocalFuncType(i)
	if !ok || ft == nil {
		return nil, inlineFacts{}, false
	}
	h := allHints[i]
	if h.flags.has(hintModuleEH) {
		return nil, inlineFacts{}, false
	}
	facts := inlineFacts{
		bodyBytes:      len(body),
		hasLoop:        h.flags.has(hintHasLoop),
		hasControlFlow: h.flags.has(hintHasControlFlow),
		touchesGlobal:  h.globalCount != 0,
		touchesMem:     h.flags.has(hintTouchesMemory | hintUsesBulkMem),
		params:         len(ft.Params),
		results:        len(ft.Results),
		declaredLocals: int(h.localCount) - len(ft.Params),
		callSites:      int(h.inlineCallSites),
		regABIIntOnly:  sigFitsRegABI(ft) && sigIsIntOnly(ft),
	}
	if h.flags.has(hintHasCall) {
		facts.calleeCount = 1
	}
	return ft, facts, true
}

func recursiveInlineCandidate(m *wasm.Module, allHints []funcHints, i int, facts inlineFacts, policy CodegenPolicy) bool {
	if !recursiveInlineEnabled || policy.CompactNative || len(m.Code) != 1 || m.ImportedFuncCount() != 0 || i != 0 {
		return false
	}
	h := allHints[i]
	return h.flags.has(hintCallsSelf) && !h.flags.has(hintHasLoop|hintTouchesMemory|hintUsesBulkMem|hintHasNonDirectCall|hintCallsImport|hintModuleEH) &&
		facts.regABIIntOnly && facts.declaredLocals == 0 && facts.bodyBytes <= 64 && h.callRelocSiteCount() <= 2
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
				f.locals = append(f.locals, localDef{reg: regNone, state: lsMem})
			}
		}
		if t.tailLoop() && !f.makesCalls {
			pool := gpPinPoolWithPolicy(nil, true, f.nParams, true, f.policy)
			for i := base; i < len(f.localType); i++ {
				for _, reg := range pool {
					if !f.reserved.has(reg) && !f.pinnedLocalMask.has(reg) {
						f.locals[i].reg = reg
						f.pinnedLocalMask = f.pinnedLocalMask.add(reg)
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
					f.locals[i].reg = reg
					f.pinnedLocalMask = f.pinnedLocalMask.add(reg)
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

// collectInlinedCallees scans the caller body once and returns the distinct
// inline targets it calls, in first-call order. Computed before frame setup so
// the caller's guard-page pin exclusion can be re-derived from the callees
// (whether any touches memory), and reused by reserveInlineLocals.
// planInlinedCallees gathers the targets and, when requested, proves that all
// calls can be spliced. Both consumers use the same decoded function walk.
func planInlinedCallees(caller *wasm.Func, targets inlineTargetTable, proveAll bool) ([]*inlineTarget, bool) {
	if targets.empty() || len(caller.BodyBytes) == 0 {
		return nil, false
	}
	var out []*inlineTarget
	var smallSeen [inlineLinearSeenTargets]int
	seenN := 0
	var largeSeen map[int]struct{}
	r := wasm.NewReader(caller.BodyBytes)
	var imm wasm.InstructionImmediate
	var controlLoops uint64
	controlDepth, loopDepth := 0, 0
	var deepControls []bool
	sawCall, allInline := false, true
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return out, false
		}
		if proveAll && allInline {
			switch op {
			case 0x02, 0x04:
				if controlDepth < 64 {
					controlLoops &^= uint64(1) << controlDepth
				} else {
					deepControls = append(deepControls, false)
				}
				controlDepth++
			case 0x03:
				if controlDepth < 64 {
					controlLoops |= uint64(1) << controlDepth
				} else {
					deepControls = append(deepControls, true)
				}
				controlDepth++
				loopDepth++
			case 0x0b:
				if controlDepth != 0 {
					controlDepth--
					var wasLoop bool
					if controlDepth < 64 {
						bit := uint64(1) << controlDepth
						wasLoop = controlLoops&bit != 0
						controlLoops &^= bit
					} else {
						i := controlDepth - 64
						wasLoop = deepControls[i]
						deepControls = deepControls[:i]
					}
					if wasLoop {
						loopDepth--
					}
				}
			}
		}
		if _, ok := wasm.ImmediateFreeInstructionKind(op); ok {
			continue
		}
		var t *inlineTarget
		if op == 0x10 { // call
			idx, err := r.U32()
			if err != nil {
				return out, false
			}
			sawCall = true
			t = targets.target(int(idx))
			if proveAll && (t == nil || t.recursive() || loopDepth != 0 && t.inlineInLoopIsRegressive()) {
				allInline = false
			}
		} else {
			switch op {
			case 0x05, 0x0b: // else, end
				continue
			case 0x08, 0x0c, 0x0d, 0x12, 0x14, 0x15,
				0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0xd2, 0xd5, 0xd6:
				if op == 0x12 || op == 0x14 || op == 0x15 {
					allInline = false
				}
				if _, err := r.U32(); err != nil {
					return out, false
				}
				continue
			case 0x41:
				if _, err := r.I32(); err != nil {
					return out, false
				}
				continue
			case 0x42:
				if _, err := r.I64(); err != nil {
					return out, false
				}
				continue
			case 0x43:
				if _, err := r.Bytes(4); err != nil {
					return out, false
				}
				continue
			case 0x44:
				if _, err := r.Bytes(8); err != nil {
					return out, false
				}
				continue
			}
			if err := targets.classifier.ClassifyInto(r, op, &imm); err != nil {
				return out, false
			}
			switch imm.Kind {
			case wasm.InstrReturnCall, wasm.InstrCallIndirect, wasm.InstrReturnCallIndirect, wasm.InstrCallRef, wasm.InstrReturnCallRef:
				allInline = false
			}
			if imm.Kind != wasm.InstrCall {
				continue
			}
			t = targets.target(int(imm.Index))
			sawCall = true
			if proveAll && (t == nil || t.recursive() || loopDepth != 0 && t.inlineInLoopIsRegressive()) {
				allInline = false
			}
		}
		if t == nil {
			continue
		}
		duplicate := false
		if largeSeen != nil {
			_, duplicate = largeSeen[t.globalIdx]
		} else {
			for _, globalIdx := range smallSeen[:seenN] {
				if globalIdx == t.globalIdx {
					duplicate = true
					break
				}
			}
		}
		if duplicate {
			continue
		}
		if largeSeen != nil {
			largeSeen[t.globalIdx] = struct{}{}
		} else if seenN < len(smallSeen) {
			smallSeen[seenN] = t.globalIdx
			seenN++
		} else {
			largeSeen = make(map[int]struct{}, 2*len(smallSeen))
			for _, globalIdx := range smallSeen {
				largeSeen[globalIdx] = struct{}{}
			}
			largeSeen[t.globalIdx] = struct{}{}
		}
		out = append(out, t)
	}
	return out, proveAll && sawCall && allInline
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

func tailLoopInlineCandidate(m *wasm.Module, h []funcHints, index int, policy CodegenPolicy) bool {
	ft, ok := m.LocalFuncType(index)
	if !ok || !h[index].hasTailTransfer() || policy.CompactNative || !(buildfeatures.TailCall != 0 && policy.EnabledOption(optTailLoopInline)) || !(buildfeatures.TailCall != 0 && policy.EnabledOption(optTailSelfLoop)) || len(ft.Results) > 1 || len(m.Code[index].BodyBytes) > 128 || h[index].localCount > 5 || h[index].globalCount != 0 || h[index].flags.has(hintTouchesMemory|hintUsesBulkMem|hintHasLoop|hintModuleEH) {
		return false
	}
	if policy.EnabledOption(optLinearIntegerTree) && affineTailSignature(ft) {
		self := uint32(index + m.ImportedFuncCount())
		if _, ok := inspectAffineTailSum(m.Code[index].BodyBytes, self); ok {
			// The standalone body uses the closed form. Inlining a tail loop
			// here would reintroduce a native iteration for every guest call.
			return false
		}
	}
	for _, run := range m.Code[index].Locals.Runs {
		if !wasm.EqualValType(run.Type, wasm.I32) && !wasm.EqualValType(run.Type, wasm.I64) {
			return false
		}
	}
	return proveTailLoopInlineCandidate(m, ft, index, policy)
}

func (f *fn) sourceLabelFrame(label uint32) int {
	frame := len(f.ctrl) - 1 - int(label)
	if f.inlineTailLoopFrame != 0 && frame == f.inlineTailLoopFrame-1 {
		return frame - 1
	}
	return frame
}
