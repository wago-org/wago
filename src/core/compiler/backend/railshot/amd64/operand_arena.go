// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"runtime"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"

	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

// operandArena owns stable RW storage for operand nodes. Nodes contain only
// scalar storage and coordinates into the worker-owned operand tape;
// plugin-owned Go values remain in stack.cold, which is scanned normally.
type operandArena = coreruntime.CodeBuffer

func shouldMapOperands(bodyBytes int) bool {
	// Large bodies can grow their tape outside the Go heap.
	return bodyBytes >= 8<<10
}

func closeOperandArena(arena *operandArena) {
	if err := arena.Close(); err != nil && runtime.Compiler == "tinygo" {
		// Scratch normally closes before leaving its worker. Keep the fallback
		// for a failed unmap without starting TinyGo's finalizer task on success.
		runtime.SetFinalizer(arena, finalizeOperandArena)
	}
}

func finalizeOperandArena(arena *operandArena) { _ = arena.Close() }

func operandArenaChunk(a *operandArena, capacity int) []elem {
	if a != nil {
		bytes := capacity * int(unsafe.Sizeof(elem{}))
		// Keep allocated chunks in place for the life of the worker.
		if bytes <= len(a.Mapping())-len(a.Bytes()) {
			storage, err := a.AppendSpace(bytes)
			if err == nil {
				return unsafe.Slice((*elem)(unsafe.Pointer(unsafe.SliceData(storage))), capacity)[:0:capacity]
			}
		}
	}
	return make([]elem, 0, capacity)
}

// activeOperandMappingEnd ignores heap-backed overflow and unused chunk tails.
func (s *stack) activeOperandMappingEnd() int {
	if s.arena == nil {
		return 0
	}
	mapping := s.arena.Mapping()
	end := 0
	for _, chunk := range s.chunks[:s.cur+1] {
		end = max(end, shared.OperandChunkMappingEnd(mapping, chunk))
	}
	return end
}
