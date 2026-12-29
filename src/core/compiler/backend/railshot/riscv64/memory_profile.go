// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

const memory64WidthWords = ((MaxProductionMemories + 63) / 64) * (buildfeatures.Memory64 / buildfeatures.Memory64Bit)

// One immutable imported-first directory drives operand types and memarg
// grammar in both admission and emission. Mixed modules cannot use one global
// offset-width flag. Count/shape bounds precede this classifier's construction.
type memoryProfile struct {
	shared     bool
	count      int
	indexed    bool
	memories   []wasm.MemType
	address64  [memory64WidthWords]uint64
	classifier wasm.ModuleInstructionClassifier
}

func makeMemoryProfile(memories []wasm.MemType, indexed bool) memoryProfile {
	p := memoryProfile{shared: len(memories) == 1 && memories[0].Shared, count: len(memories), indexed: indexed, memories: memories}
	if buildfeatures.Memory64 != 0 {
		for i, memory := range memories {
			if memory.Limits.Addr64 {
				p.address64[i>>6] |= uint64(1) << (uint(i) & 63)
			}
		}
	}
	p.classifier = wasm.NewModuleInstructionClassifier(&wasm.Module{Memories: memories}, indexed)
	return p
}

func (p memoryProfile) pageLog(index uint32) uint8 {
	if uint64(index) < uint64(len(p.memories)) {
		return p.memories[index].EffectivePageSizeLog2()
	}
	return 16
}

func (p memoryProfile) wide(index uint32) bool {
	return buildfeatures.Memory64 != 0 && uint64(index) < uint64(p.count) && p.address64[index>>6]&(uint64(1)<<(index&63)) != 0
}

// The caller has already admitted both memory indices. init's data source and
// count stay I32; copy's count is I64 only when both addresses are I64.
func (p memoryProfile) bulkWidths(kind wasm.InstrKind, dst, src uint32) [3]bool {
	if buildfeatures.Memory64 == 0 {
		return [3]bool{}
	}
	d := p.wide(dst)
	switch kind {
	case wasm.InstrMemoryInit:
		return [3]bool{d, false, false}
	case wasm.InstrMemoryCopy:
		s := p.wide(src)
		return [3]bool{d, s, d && s}
	default: // memory.fill: byte value remains I32.
		return [3]bool{d, false, d}
	}
}
