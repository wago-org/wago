// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64 && !wago_standalone

package wago

import (
	"fmt"
	railshot "github.com/wago-org/wago/src/core/compiler/backend/railshot/amd64"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	encoderamd64 "github.com/wago-org/wago/src/core/encoder/amd64"
)

type railshotImportBinding = railshot.ImportBinding
type railshotCompileOptions = railshot.CompileOptions
type railshotCompiledModule = encoderamd64.CompiledModule
type railshotKnobInfo = railshot.KnobInfo
type railshotOptimizationSnapshot = railshot.OptimizationSnapshot
type railshotModuleStats = railshot.ModuleStats

func railshotOptKnobs() []railshotKnobInfo { return railshot.OptKnobs() }
func railshotOptKnobSnapshot() ([]railshotKnobInfo, railshotOptimizationSnapshot) {
	return railshot.OptKnobSnapshot()
}
func railshotCurrentOptKnobSnapshot() railshotOptimizationSnapshot {
	return railshot.CurrentOptKnobSnapshot()
}
func railshotSetOptKnob(name string, on bool) bool { return railshot.SetOptKnob(name, on) }

func railshotEnableStaging(*railshotCompileOptions) {}

func railshotConfigureCPUFeatures(cfg *RuntimeConfig, opts *railshotCompileOptions) error {
	features, ok := cachedAMD64CPUFeatures()
	if !ok {
		return fmt.Errorf("amd64: CPU capability detection failed")
	}
	if !hostSupportsBMI2() {
		features &^= shared.AMD64BMI2
	}
	selected := resolveAMD64CompileFeatures(cfg, features)
	opts.AMD64FeaturesSet = true
	opts.AMD64Features = selected
	opts.BitCountFeatures &= selected.BitCountCapabilities()
	return nil
}

func railshotCompileModuleWith(m *wasm.Module, opts railshotCompileOptions) (*railshotCompiledModule, error) {
	opts.MapDeferredCode = compilerCodeStaging
	features, ok := cachedAMD64CPUFeatures()
	if !ok {
		return nil, fmt.Errorf("amd64: CPU capability detection failed")
	}
	if !hostSupportsBMI2() {
		features &^= shared.AMD64BMI2
	}
	if !opts.AMD64FeaturesSet {
		opts.AMD64FeaturesSet = true
		opts.AMD64Features = selectedAMD64CompileFeatures(features)
	}
	return railshot.CompileModuleWith(m, opts)
}

func railshotGCNativeCodeTelemetry(stats *railshotModuleStats) GCNativeCodeTelemetry {
	var out GCNativeCodeTelemetry
	if stats == nil {
		return out
	}
	out.SharedStubBytes = uint64(stats.GCSharedStubBytes)
	for _, function := range stats.Funcs {
		if function == nil {
			continue
		}
		b := function.GCCodeBytes
		out.Add(GCNativeCodeTelemetry{
			TotalBytes:            uint64(b.Total),
			AllocationBytes:       uint64(b.Allocation),
			HandleResolutionBytes: uint64(b.HandleResolution),
			TypeCastBytes:         uint64(b.TypeCast),
			NullCheckBytes:        uint64(b.NullCheck),
			BoundsCheckBytes:      uint64(b.BoundsCheck),
			BarrierBytes:          uint64(b.Barrier),
			SpillReloadBytes:      uint64(b.SpillReload),
			HelperCallBytes:       uint64(b.HelperCall),
			SharedStubBytes:       uint64(b.SharedStub),
			TrapStubBytes:         uint64(b.TrapStub),
			RootMapBytes:          uint64(b.RootMap),
		})
	}
	return out
}

func railshotHostIndirectThunk(importIdx uint32) []byte {
	return railshot.HostIndirectThunk(importIdx)
}

func railshotHostIndirectSyncThunk(importIdx uint32, paramSlots, resultSlots int) []byte {
	return railshot.HostIndirectSyncThunk(importIdx, paramSlots, resultSlots)
}

func railshotHostIndirectOwnedSyncThunk(importIdx uint32, paramSlots, resultSlots int) []byte {
	return railshot.HostIndirectOwnedSyncThunk(importIdx, paramSlots, resultSlots)
}
