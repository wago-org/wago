// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build race

package gc

import (
	"sync/atomic"

	"github.com/wago-org/wago/internal/gc/cage"
)

// computeTodoParallel uses explicit atomic.LoadUint64 under -race so Go's race
// detector observes synchronization with concurrent SetMarkBitAtomic writers.
func (s *Store) computeTodoParallel(todo *[cage.BitmapWords]uint64, blk *cage.BlockHeader) uint64 {
	var any uint64
	for w := cage.FirstUsableGran >> 6; w < cage.BitmapWords; w++ {
		m := atomic.LoadUint64(&blk.MarkBits[w])
		sc := blk.ScannedBits[w]
		t := m &^ sc
		todo[w] = t
		blk.ScannedBits[w] = sc | t
		any |= t
	}
	return any
}
