// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "github.com/wago-org/wago/src/core/compiler/wasm"

// buildInlineTargetsForBatch mirrors buildInlineTargets over a lazy batch
// (plus previously-compiled batch callees in candidates) in O(len(candidates))
// time, keeping standalone bodies available for future batches.
func buildInlineTargetsForBatch(m *wasm.Module, allHints []funcHints, batch, candidates []int, policy CodegenPolicy, classifier wasm.ModuleInstructionClassifier, allowTail bool) inlineTargetTable {
	if !policy.EnabledOption(optInline) || len(batch) == 0 || len(candidates) == 0 {
		return inlineTargetTable{}
	}
	hasCall := false
	for _, i := range batch {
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
	candidateCount, typeCount := 0, 0
	var slots []uint32
	for _, i := range candidates {
		ft, facts, ok := inlineTargetFacts(m, allHints, i, policy, classifier, allowTail)
		if !ok {
			continue
		}
		if slots == nil {
			slots = make([]uint32, len(m.Code))
		}
		slots[i] = 1
		if facts.boundedTuple {
			slots[i] = 2
		}
		candidateCount++
		add := int(allHints[i].localCount) + len(ft.Results)
		if add < 0 || typeCount > int(^uint32(0))-add {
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
	for _, i := range candidates {
		if candidate := slots[i]; candidate != 0 {
			appendInlineTargetEntry(m, allHints, i, candidate, importedFuncs, policy, targets.classifier, allowTail, false, data)
		}
	}
	return targets
}

// resolveBatchBoundedPreparedEntriesLocked mirrors resolveBoundedPreparedEntries
// across lazy batches so bounded direct/call_indirect dispatchers (e.g.
// immutable-table dispatchers compiled after their table targets) receive
// directPreparedBounded parity with eager compilation without scanning dead functions.
func (lc *LazyCompiler) resolveBatchBoundedPreparedEntriesLocked(hints []funcHints, results []lazyCompiledFunc) {
	candidates := lc.directPreparedBound
	if len(candidates) == 0 || len(results) == 0 || len(hints) == 0 {
		return
	}
	m := lc.m
	n := len(m.Code)
	var tableTargets []uint64
	var tableTargetsOK bool
	for i := range results {
		fIdx := results[i].localIdx
		if directPreparedMarked(candidates, fIdx) && fIdx < len(hints) && hints[fIdx].flags.has(hintHasNonDirectCall) {
			tableTargets, tableTargetsOK = immutablePreparedTableTargets(m, lc.immutableTable)
			break
		}
	}
	if lc.boundedSafe == nil {
		lc.boundedSafe = make([]uint64, len(candidates))
		lc.boundedWork = make([]uint16, n)
		lc.boundedDepth = make([]uint8, n)
	}
	safe, work, depth := lc.boundedSafe, lc.boundedWork, lc.boundedDepth
	for i := range results {
		if results[i].directPreparedBounded {
			fIdx := results[i].localIdx
			if bodyBytes := len(m.Code[fIdx].BodyBytes); bodyBytes > 0 && bodyBytes <= maxBoundedPreparedBodyBytes {
				safe[fIdx>>6] |= uint64(1) << uint(fIdx&63)
				work[fIdx] = uint16(bodyBytes)
				depth[fIdx] = 1
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for i := range results {
			fIdx := results[i].localIdx
			if !directPreparedMarked(candidates, fIdx) || directPreparedMarked(safe, fIdx) || fIdx >= len(hints) {
				continue
			}
			h := hints[fIdx]
			if h.hasUnsupportedDynamicCall() || h.flags.has(hintHasLoop) {
				continue
			}
			bodyBytes := len(m.Code[fIdx].BodyBytes)
			if bodyBytes == 0 || bodyBytes > maxBoundedPreparedBodyBytes {
				continue
			}
			candidateWork, candidateDepth := bodyBytes, 1
			admit := true
			for _, rl := range results[i].relocs {
				target := int(rl.target)
				if rl.target == invalidCallRelocField || target >= n || !directPreparedMarked(safe, target) {
					admit = false
					break
				}
				candidateWork += int(work[target])
				candidateDepth = max(candidateDepth, int(depth[target])+1)
			}
			if !admit {
				continue
			}
			if h.flags.has(hintHasNonDirectCall) {
				if !tableTargetsOK {
					continue
				}
				maxTargetWork, maxTargetDepth := 0, 0
				for target := 0; target < n; target++ {
					if !directPreparedMarked(tableTargets, target) {
						continue
					}
					if !directPreparedMarked(safe, target) {
						admit = false
						break
					}
					maxTargetWork = max(maxTargetWork, int(work[target]))
					maxTargetDepth = max(maxTargetDepth, int(depth[target]))
				}
				if !admit {
					continue
				}
				candidateWork += maxTargetWork * (bodyBytes / 2)
				candidateDepth = max(candidateDepth, maxTargetDepth+1)
			}
			if candidateWork > maxBoundedPreparedWorkBytes || candidateDepth > maxBoundedPreparedCallDepth {
				continue
			}
			safe[fIdx>>6] |= uint64(1) << uint(fIdx&63)
			work[fIdx] = uint16(candidateWork)
			depth[fIdx] = uint8(candidateDepth)
			results[i].directPreparedBounded = true
			changed = true
		}
	}
}
