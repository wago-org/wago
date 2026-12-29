// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux

package wago

import (
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/frontend"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreplugins "github.com/wago-org/wago/src/core/plugins"
)

// Package-level hooks initialized in init() so TinyGo on ELF emits non-MVP
// GC/Table64/GC-frame-root/full-inst helpers as one contiguous cold island.
var (
	coldAnalyzeGCHook        func(*RuntimeConfig, []byte, *wasm.Module, *moduleRequirements, CoreFeatures, frontend.Features, map[uint32]coreplugins.Instruction) (gcCompileProducts, error)
	coldValidateTable64Hook  func(*wasm.Module) error
	coldOptimizeWasmGCHook   func(*wasm.Module) bool
	coldBuildGCOptionViewHk  func(*wasm.Module, uint32) (*gcOptionView, error)
	coldNewGCFrameRootsHook  func(*wasm.Module, bool, bool, *string, *wasm.ValidatedModuleAnalysis, map[uint32]railcore.CustomInstruction) *shared.GCModuleFrameRootPlan
	coldInstantiateFullHook  func(*instanceBuilder, *Compiled, *instanceConstructionCleanup, *Instance) (*Instance, error)
	coldStackSwitchInstHook  func(*stackSwitchingModule, resolvedImports) (*stackSwitchingInstance, error)
	coldValidateCompiledHook func(*instanceBuilder) error
)

func init() {
	coldAnalyzeGCHook = dispatchColdAnalyzeGC
	coldValidateTable64Hook = dispatchColdValidateTable64
	coldOptimizeWasmGCHook = dispatchColdOptimizeWasmGC
	coldBuildGCOptionViewHk = dispatchColdBuildGCOptionView
	coldNewGCFrameRootsHook = dispatchColdNewGCFrameRoots
	coldInstantiateFullHook = dispatchColdInstantiateFull
	coldStackSwitchInstHook = dispatchColdStackSwitchInst
	coldValidateCompiledHook = dispatchColdValidateCompiled
}

//go:noinline
func dispatchColdValidateCompiled(b *instanceBuilder) error {
	return b.validateCompiled()
}

//go:noinline
func dispatchColdInstantiateFull(b *instanceBuilder, mappingOwner *Compiled, cleanup *instanceConstructionCleanup, target *Instance) (*Instance, error) {
	return (&zColdInstBuilder{b}).instantiateFull(mappingOwner, cleanup, target)
}

//go:noinline
func dispatchColdStackSwitchInst(ss *stackSwitchingModule, imports resolvedImports) (*stackSwitchingInstance, error) {
	return ss.instantiate(imports)
}

//go:noinline
func dispatchColdAnalyzeGC(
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
func dispatchColdValidateTable64(m *wasm.Module) error {
	return (zColdCompile{}).validateCompileTable64(m)
}

//go:noinline
func dispatchColdOptimizeWasmGC(m *wasm.Module) bool {
	return shared.OptimizeWasmGCModuleInPlace(m)
}

//go:noinline
func dispatchColdBuildGCOptionView(m *wasm.Module, localLimit uint32) (*gcOptionView, error) {
	return (zColdCompile{}).buildGCOptionBodyViewWithLocalLimit(m, localLimit)
}

//go:noinline
func dispatchColdNewGCFrameRoots(
	m *wasm.Module,
	exact, generic bool,
	diagnostic *string,
	analysis *wasm.ValidatedModuleAnalysis,
	instructions map[uint32]railcore.CustomInstruction,
) *shared.GCModuleFrameRootPlan {
	return newGCFrameRootPlanWithInstructions(m, exact, generic, diagnostic, analysis, instructions)
}
