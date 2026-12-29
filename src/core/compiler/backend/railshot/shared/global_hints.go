// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"math/bits"
)

// GlobalHintCapacity gives serial and parallel sidecars the same capacity
// contract. At most twice the live record count is retained. It does not depend
// on append batching; one referenced global reserves one record, not eight.
func GlobalHintCapacity(count int) int {
	if count <= 0 {
		return 0
	}
	shift := bits.Len(uint(count - 1))
	if shift >= bits.UintSize-1 {
		return count
	}
	return 1 << shift
}

// GlobalHint is the compact per-function record retained for a referenced
// global. Modules with sparse global use keep one record per actual use target
// instead of a functions-by-globals matrix.
type GlobalHint struct {
	Index    uint32
	Score    uint32
	Eligible bool
	Written  bool
}

// GlobalHintAccumulator provides dense O(globals) scratch while retaining only
// sparse records. One accumulator is reset and reused for every serially scanned
// function; epoch marks avoid clearing the dense scratch between functions.
type GlobalHintAccumulator struct {
	scores        []uint32
	marks         []uint32
	epoch         uint32
	touchedInline [32]uint32
	touchedN      uint8
	touchedExtra  []uint32
}

const (
	globalHintEligible  = uint32(1 << 31)
	globalHintWritten   = uint32(1 << 30)
	globalHintEpochMask = globalHintWritten - 1
)

// ResetWithScratch accepts caller-owned, exclusive scratch for initial dense
// storage. Short scratch keeps Reset's normal allocation fallback. Full-slice
// bounds prevent one worker's append from overwriting another worker's range.
func (a *GlobalHintAccumulator) ResetWithScratch(nGlobals int, scratch []uint32) {
	if len(a.scores) < nGlobals && nGlobals <= len(scratch)/2 {
		a.scores = scratch[:nGlobals:nGlobals]
		a.marks = scratch[nGlobals : 2*nGlobals : 2*nGlobals]
		clear(a.marks)
		a.epoch = 0
	}
	a.Reset(nGlobals)
}

func (a *GlobalHintAccumulator) Reset(nGlobals int) {
	if len(a.scores) < nGlobals {
		words := make([]uint32, 2*nGlobals)
		a.scores = words[:nGlobals:nGlobals]
		a.marks = words[nGlobals:]
	}
	a.epoch = (a.epoch + 1) & globalHintEpochMask
	if a.epoch == 0 {
		clear(a.marks)
		a.epoch = 1
	}
	a.touchedN = 0
	a.touchedExtra = a.touchedExtra[:0]
}

func (a *GlobalHintAccumulator) touch(index uint32) bool {
	if uint(index) >= uint(len(a.scores)) {
		return false
	}
	if a.marks[index]&globalHintEpochMask != a.epoch {
		a.marks[index] = a.epoch
		a.scores[index] = 0
		if int(a.touchedN) < len(a.touchedInline) {
			a.touchedInline[a.touchedN] = index
			a.touchedN++
		} else {
			a.touchedExtra = append(a.touchedExtra, index)
		}
	}
	return true
}

func (a *GlobalHintAccumulator) Add(index uint32, delta int64) {
	if delta <= 0 || !a.touch(index) {
		return
	}
	const max = ^uint32(0)
	if uint64(a.scores[index])+uint64(delta) >= uint64(max) {
		a.scores[index] = max
	} else {
		a.scores[index] += uint32(delta)
	}
}

func (a *GlobalHintAccumulator) MarkEligible(index uint32) {
	if a.touch(index) {
		a.marks[index] |= globalHintEligible
	}
}

func (a *GlobalHintAccumulator) MarkWritten(index uint32) {
	if a.touch(index) {
		a.marks[index] |= globalHintWritten
	}
}

// AppendTo appends deterministic index-sorted records to dst. Callers can keep
// offset ranges while dst grows, then publish slices after the final append.
func (a *GlobalHintAccumulator) AppendTo(dst []GlobalHint) []GlobalHint {
	if a.touchedN == 0 && len(a.touchedExtra) == 0 {
		return dst
	}
	needed := len(dst) + int(a.touchedN) + len(a.touchedExtra)
	if needed > cap(dst) {
		grown := make([]GlobalHint, len(dst), GlobalHintCapacity(needed))
		copy(grown, dst)
		dst = grown
	}
	inline := a.touchedInline[:a.touchedN]
	sortU32Shared(inline)
	sortU32Shared(a.touchedExtra)
	i, j := 0, 0
	for i < len(inline) && j < len(a.touchedExtra) {
		if inline[i] < a.touchedExtra[j] {
			dst = append(dst, a.hintAt(inline[i]))
			i++
		} else {
			dst = append(dst, a.hintAt(a.touchedExtra[j]))
			j++
		}
	}
	for ; i < len(inline); i++ {
		dst = append(dst, a.hintAt(inline[i]))
	}
	for ; j < len(a.touchedExtra); j++ {
		dst = append(dst, a.hintAt(a.touchedExtra[j]))
	}
	return dst
}

func sortU32Shared(s []uint32) {
	for i := 1; i < len(s); i++ {
		x := s[i]
		j := i - 1
		for j >= 0 && s[j] > x {
			s[j+1] = s[j]
			j--
		}
		s[j+1] = x
	}
}

func (a *GlobalHintAccumulator) hintAt(index uint32) GlobalHint {
	m := a.marks[index]
	return GlobalHint{Index: index, Score: a.scores[index], Eligible: m&globalHintEligible != 0, Written: m&globalHintWritten != 0}
}
