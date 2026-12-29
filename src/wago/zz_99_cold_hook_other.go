// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !linux

package wago

import (
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/frontend"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreplugins "github.com/wago-org/wago/src/core/plugins"
)

//go:noinline
func coldValidateCompiledHook(b *instanceBuilder) error {
	return b.validateCompiled()
}

//go:noinline
func coldInstantiateFullHook(b *instanceBuilder, mappingOwner *Compiled, cleanup *instanceConstructionCleanup, target *Instance) (*Instance, error) {
	return (&zColdInstBuilder{b}).instantiateFull(mappingOwner, cleanup, target)
}

//go:noinline
func coldStackSwitchInstHook(ss *stackSwitchingModule, imports resolvedImports) (*stackSwitchingInstance, error) {
	return ss.instantiate(imports)
}

//go:noinline
func coldAnalyzeGCHook(
	cfg *RuntimeConfig,
	wasmBytes []byte,
	m *wasm.Module,
	requirements *moduleRequirements,
	requiredByModule CoreFeatures,
	features frontend.Features,
	customInstructions map[uint32]coreplugins.Instruction,
) (gcCompileProducts, error) {
	return (zColdCompile{}).analyzeGCCompileProducts(cfg, wasmBytes, m, requirements, requiredByModule, features, customInstructions)
}

//go:noinline
func coldValidateTable64Hook(m *wasm.Module) error {
	return (zColdCompile{}).validateCompileTable64(m)
}

//go:noinline
func coldOptimizeWasmGCHook(m *wasm.Module) bool {
	return shared.OptimizeWasmGCModuleInPlace(m)
}

//go:noinline
func coldBuildGCOptionViewHk(m *wasm.Module, localLimit uint32) (*gcOptionView, error) {
	return (zColdCompile{}).buildGCOptionBodyViewWithLocalLimit(m, localLimit)
}

//go:noinline
func coldNewGCFrameRootsHook(
	m *wasm.Module,
	exact, generic bool,
	diagnostic *string,
	analysis *wasm.ValidatedModuleAnalysis,
	instructions map[uint32]railcore.CustomInstruction,
) *shared.GCModuleFrameRootPlan {
	return newGCFrameRootPlanWithInstructions(m, exact, generic, diagnostic, analysis, instructions)
}
