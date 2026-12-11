// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "github.com/wago-org/wago/src/core/compiler/wasm"

// propagateCalleePreservesFP finalizes the per-function calleePreservesFPHintMask
// summary across the module. On entry, calleePreservesFPHintMask is set for
// byte-backed functions whose own body contains no FP/SIMD/bulk/indirect/import/EH
// opcodes. This pass validates that their signatures and declared locals are
// integer-only, clears the bit for non-leaf functions that may reach an FP-using
// callee, and propagates transitively through direct local calls.
func propagateCalleePreservesFP(m *wasm.Module, allHints []funcHints) {
	n := len(allHints)
	if n == 0 {
		return
	}
	imported := m.ImportedFuncCount()
	// Pass 1: validate signature and declared locals; separate leaf vs calling candidates.
	var calling []int
	for i := 0; i < n; i++ {
		if !allHints[i].preservesFP() {
			continue
		}
		ft, ok := m.LocalFuncType(i)
		if !ok || !sigIsIntOnly(ft) || !funcLocalsIntOnly(m.Code[i].Locals) {
			allHints[i].immediateFreeOps &^= calleePreservesFPHintMask
			continue
		}
		if allHints[i].flags.has(hintHasCall) {
			// Optimistically keep bit set during fixed-point pruning, or clear if
			// body is too large / exceeds bounded scan budget.
			if len(calling) >= 512 || len(m.Code[i].BodyBytes) > 4096 {
				allHints[i].immediateFreeOps &^= calleePreservesFPHintMask
				continue
			}
			calling = append(calling, i)
		}
	}
	if len(calling) == 0 {
		return
	}
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	// Fixed-point pruning (at most 4 passes): clear any calling function that
	// directly calls a function whose preservesFP bit is false.
	for pass := 0; pass < 4; pass++ {
		changed := false
		for _, i := range calling {
			if !allHints[i].preservesFP() {
				continue
			}
			if !allDirectCalleesPreserveFP(m.Code[i].BodyBytes, &classifier, imported, allHints) {
				allHints[i].immediateFreeOps &^= calleePreservesFPHintMask
				changed = true
			}
		}
		if !changed {
			return
		}
	}
	// If fixed-point did not stabilize in 4 passes, conservatively clear remaining
	// calling functions (leaf functions remain unaffected).
	for _, i := range calling {
		if allHints[i].preservesFP() && !allDirectCalleesPreserveFP(m.Code[i].BodyBytes, &classifier, imported, allHints) {
			allHints[i].immediateFreeOps &^= calleePreservesFPHintMask
		}
	}
}

func funcLocalsIntOnly(locals wasm.Locals) bool {
	for _, r := range locals.Runs {
		if !isIntValType(r.Type) {
			return false
		}
	}
	return true
}

func allDirectCalleesPreserveFP(body []byte, classifier *wasm.ModuleInstructionClassifier, imported int, allHints []funcHints) bool {
	r := wasm.ReaderFrom(body)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		if op == 0x10 { // call
			idx, err := r.U32()
			if err != nil {
				return false
			}
			localIdx := int(idx) - imported
			if localIdx < 0 || localIdx >= len(allHints) || !allHints[localIdx].preservesFP() {
				return false
			}
			continue
		}
		if err := classifier.SkipImmediate(&r, op); err != nil {
			return false
		}
	}
	return true
}
