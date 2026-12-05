// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"bytes"
	"os"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var guardVectorCacheEnabled = os.Getenv("WAGO_AMD64_NO_GUARD_VECTOR_CACHE") != "1"

// moduleNeedsGuardVectorCache uses existing loop proofs to reserve the memory
// extent register module-wide only when a vector lowering can use it. Its
// module-wide ABI is restricted to direct local calls and unshared local memory.
func moduleNeedsGuardVectorCache(m *wasm.Module, hints []funcHints, classifier wasm.ModuleInstructionClassifier, features shared.AMD64Features) bool {
	mt, ok := m.MemoryType(0)
	if !ok || mt.Shared || mt.Limits.Addr64 || len(m.Memories) == 0 ||
		m.ImportedFuncCount() != 0 || m.ImportedMemCount() != 0 || m.TableCount() != 0 {
		return false
	}
	for i := range m.Code {
		if hints[i].flags.has(hintModuleEH) || hints[i].hasNonDirectCall() || hints[i].hasUnsupportedDynamicCall() {
			return false
		}
	}
	budget := 256
	screen := fn{m: m}
	for i, body := range m.Code {
		if budget == 0 {
			return false
		}
		if !hints[i].flags.has(hintHasLoop) || len(body.BodyBytes) > 32768 {
			continue
		}
		data := body.BodyBytes
		if bytes.IndexByte(data, 0x03) < 0 || bytes.IndexByte(data, 0x28) < 0 {
			continue
		}
		tryInt := integerMapLoopEnabled && features.Has(shared.AMD64SSE41) && bytes.IndexByte(data, 0x36) >= 0
		tryAbs := absReduceLoopEnabled && features.Has(shared.AMD64SSSE3) && bytes.IndexByte(data, 0x75) >= 0
		if !tryInt && !tryAbs {
			continue
		}
		ft, ok := m.LocalFuncType(i)
		if !ok {
			continue
		}
		var types [256]machineType
		n := 0
		for _, param := range ft.Params {
			if n == len(types) {
				break
			}
			types[n] = mtOf(param)
			n++
		}
		if n != len(ft.Params) {
			continue
		}
		valid := true
		for _, run := range body.Locals.Runs {
			if uint64(n)+uint64(run.Count) > uint64(len(types)) {
				valid = false
				break
			}
			for j := uint32(0); j < run.Count; j++ {
				types[n] = mtOf(run.Type)
				n++
			}
		}
		if !valid {
			continue
		}
		allI32 := n <= 32
		for _, typ := range types[:n] {
			allI32 = allI32 && typ == mtI32
		}
		r := wasm.ReaderFrom(data)
		var immediate wasm.InstructionImmediate
		for probes := 0; r.HasNext() && probes < 64 && budget > 0; {
			op, err := r.Byte()
			if err != nil {
				break
			}
			blockType, hasBlockType := r.Peek()
			if err = classifier.ClassifyInto(&r, op, &immediate); err != nil {
				break
			}
			if op != 0x03 || !hasBlockType || blockType != 0x40 {
				continue
			}
			probes++
			budget--
			if tryAbs && allI32 {
				if _, ok := shared.InspectAbsReduceLoop(&r, n, classifier); ok {
					return true
				}
			}
			if tryInt {
				screen.integerMapWork = 0
				// The normal integer-map screen consumes the block type first.
				start := r.Offset() - 1
				if start >= 0 && screen.integerMapScreen(wasm.ReaderFrom(data[start:])) && guardVectorIntegerPlan(r, types[:n], classifier) {
					return true
				}
			}
		}
	}
	return false
}

//go:noinline
func guardVectorIntegerPlan(r wasm.Reader, types []machineType, classifier wasm.ModuleInstructionClassifier) bool {
	var p integerMapPlan
	if !inspectIntegerMapLoop(r, types, classifier, &p) {
		return false
	}
	facts := p.affineFacts()
	ind, ok := p.induction(&facts)
	if !ok {
		return false
	}
	used := p.requiredNodes()
	guards, ok := p.guardPlan(&facts, ind, &used)
	if !ok {
		return false
	}
	recipe, ok := p.buildIntegerMapRecipe(ind, &guards.memory, &facts)
	return ok && integerMapBodySupported(&p, &guards, &recipe)
}
