// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// GrowCallSummary collects reverse direct-call edges during an existing serial
// body walk. It is compile-scoped, bounded, and valid only for its immutable
// module. A failed or oversized collection uses the frontend's exact fallback.
type GrowCallSummary struct {
	module    *wasm.Module
	heads     []uint32
	edges     [][]growCallEdge
	edgeCount uint32
	complete  bool
	overflow  bool
}

type growCallEdge struct {
	caller uint32
	next   uint32
}

const (
	maxGrowCallEdges = 1 << 20 // at most 8 MiB of edge payload (allocated lazily in 16 KiB chunks)
	growCallChunk    = 1 << 11
)

func NewGrowCallSummary(m *wasm.Module) *GrowCallSummary {
	if len(m.Code) > 1<<18 {
		return nil
	}
	return &GrowCallSummary{module: m, heads: make([]uint32, len(m.Code))}
}

// Record is called in source order by the serial hint scanner for local calls.
func (s *GrowCallSummary) Record(caller, callee uint32) {
	if s == nil || s.overflow {
		return
	}
	if s.complete {
		s.complete = false
		s.overflow = true
		return
	}
	if caller >= uint32(len(s.heads)) || callee >= uint32(len(s.heads)) || s.edgeCount == maxGrowCallEdges {
		s.overflow = true
		return
	}
	// Record is called monotonically in caller order, so repeated calls from the
	// same caller to the same callee always match the current list head.
	if head := s.heads[callee]; head != 0 {
		h := head - 1
		if s.edges[h/growCallChunk][h%growCallChunk].caller == caller {
			return
		}
	}
	if s.edgeCount%growCallChunk == 0 {
		s.edges = append(s.edges, make([]growCallEdge, growCallChunk))
	}
	index := s.edgeCount
	s.edges[index/growCallChunk][index%growCallChunk] = growCallEdge{caller: caller, next: s.heads[callee]}
	s.edgeCount++
	s.heads[callee] = s.edgeCount
}

// Finish publishes the collected edges only after every body was scanned.
func (s *GrowCallSummary) Finish(m *wasm.Module) {
	if s != nil && s.module == m && !s.overflow {
		s.complete = true
	}
}

// Release drops the compile-scoped graph after the frontend consumes it.
func (s *GrowCallSummary) Release() {
	if s != nil {
		*s = GrowCallSummary{}
	}
}

// ScratchBytes reports the retained compile-scoped capacity for diagnostics.
func (s *GrowCallSummary) ScratchBytes() uint64 {
	if s == nil {
		return 0
	}
	return uint64(unsafe.Sizeof(*s)) + uint64(cap(s.heads))*uint64(unsafe.Sizeof(uint32(0))) +
		uint64(cap(s.edges))*uint64(unsafe.Sizeof([]growCallEdge{})) + uint64(len(s.edges)*growCallChunk)*uint64(unsafe.Sizeof(growCallEdge{}))
}

// GrowingFunctions computes the same direct-call transitive closure as the
// frontend scanner. The second result is false when the caller must fall back.
func (s *GrowCallSummary) GrowingFunctions(m *wasm.Module, analysis *wasm.ValidatedModuleAnalysis) ([]bool, bool) {
	if s == nil || s.module != m || !s.complete || !analysis.ValidFor(m) || len(s.heads) != len(m.Code) {
		return nil, false
	}
	grows := make([]bool, len(m.Code))
	queue := make([]uint32, 0, len(m.Code))
	for i := range m.Code {
		if analysis.Func(i).Flags&wasm.ValidatedFuncUsesMemoryGrow != 0 {
			grows[i] = true
			queue = append(queue, uint32(i))
		}
	}
	for len(queue) != 0 {
		callee := queue[0]
		queue = queue[1:]
		for edge := s.heads[callee]; edge != 0; {
			item := s.edges[(edge-1)/growCallChunk][(edge-1)%growCallChunk]
			caller := item.caller
			if !grows[caller] {
				grows[caller] = true
				queue = append(queue, caller)
			}
			edge = item.next
		}
	}
	return grows, true
}
