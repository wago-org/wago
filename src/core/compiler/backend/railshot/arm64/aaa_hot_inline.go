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
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func inlineOK(f inlineFacts, policy CodegenPolicy) bool {
	switch {
	case f.moduleEH:
		return false
	case policy.CompactNative:
		return compactInlineOK(f, policy)
	case f.hasControlCall, f.calleeCount > 0, !f.regABIFits:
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
		regABIFits:     sigFitsRegABI(ft),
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
	expandedGrowth := 0
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return out, false
		}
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
		if loopDepth != 0 && t.inlineInLoopIsRegressive() {
			continue
		}
		if t.usesExpandedBudget() {
			if expandedGrowth+len(t.body) > inlineMaxCallerGrowthBytes {
				if proveAll {
					allInline = false
				}
				continue
			}
			expandedGrowth += len(t.body)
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
