// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func insertLocalCandidate(storage []uint16, count int, candidate uint16, scores []uint32) int {
	top := storage[:count]
	position := len(top)
	candidateScore := localHotness(scores[candidate])
	for i, local := range top {
		score := localHotness(scores[local])
		if candidateScore > score || candidateScore == score && candidate < local {
			position = i
			break
		}
	}
	if position == len(storage) {
		return count
	}
	if count < len(storage) {
		count++
	}
	copy(storage[position+1:count], storage[position:count-1])
	storage[position] = candidate
	return count
}

func (sc *scratch) cacheInitialStackChunk() {
	if cap(sc.stack.first) != defaultStackArenaCap {
		return
	}
	sc.resetOperandScratch()
	sc.stack.cacheInitialChunk()
}

func globalRegIsDirty(state Reg) bool {
	return state != regNone && state&globalRegDirty != 0
}
