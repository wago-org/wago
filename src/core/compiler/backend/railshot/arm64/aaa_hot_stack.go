// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

func (st storage) slotIndex() int { return int(st.aux) }

func (st storage) withMemUXTW() storage {
	st.cval |= 0x200 << 32
	return st
}

func (e *elem) setChildren(arg0, arg1 nodeID) {
	e.st.cval = shared.PackOperandPair(arg0, arg1)
}

// reset rewinds the stack to empty for reuse by the next function in a module
// compile, preserving the arena's backing capacity so the common case allocates
// nothing per function. The prior function's nodes are dead by the time this is
// called (its code is already emitted). alloc rezeroes every reused chunk slot,
// so no stale fields survive.
func (s *stack) reset() {
	if s.sidecar != nil {
		clear(s.sidecar.cold[:cap(s.sidecar.cold)])
		s.sidecar.cold = s.sidecar.cold[:0]
	}
	s.initSentinel()
}

func (s *stack) overflowNode(id nodeID) *elem {
	if id <= sentinelNodeID {
		return nil
	}
	return &s.sidecar.overflow[id.Chunk()-1][id.Slot()]
}

// grow advances to an empty overflow chunk, retaining existing node addresses.
func (s *stack) grow() *[]elem {
	if s.cur == shared.MaxOperandChunk {
		panic("arm64: operand arena exceeds compact chunk domain")
	}
	if s.sidecar == nil {
		s.sidecar = &stackSidecar{}
	}
	index := int(s.cur)
	if index == len(s.sidecar.overflow) {
		s.sidecar.overflow = append(s.sidecar.overflow, operandArenaChunk(s.sidecar.arena, int(s.nextChunkCap)))
		s.nextChunkCap = s.nextGeometricCap
		if s.nextGeometricCap < maxStackChunkCap {
			s.nextGeometricCap = min(s.nextGeometricCap*2, maxStackChunkCap)
		}
	}
	s.cur++
	// The driver attempts reclamation after the current instruction returns.
	if !profileEnabled && !regallocCheckEnabled {
		s.rewindPending = true
	}
	chunk := &s.sidecar.overflow[index]
	*chunk = (*chunk)[:0]
	return chunk
}

func log2u(v uint64) int {
	n := 0
	for v > 1 {
		v >>= 1
		n++
	}
	return n
}
