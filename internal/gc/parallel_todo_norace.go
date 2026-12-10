// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !race

package gc

import "github.com/wago-org/wago/internal/gc/cage"

// computeTodoParallel computes todo = MarkBits &^ ScannedBits and updates
// ScannedBits |= todo using the NEON/AVX2 SIMD kernel (or 64-bit SWAR fallback).
// Aligned 64-bit loads from MarkBits are single-copy atomic on arm64/amd64/riscv64,
// and ScannedBits has a single writer (the worker owning ScanState == scanning).
func (s *Store) computeTodoParallel(todo *[cage.BitmapWords]uint64, blk *cage.BlockHeader) uint64 {
	if s.cfg.UsePureGoScanner {
		return computeTodoPureGo(todo, &blk.MarkBits, &blk.ScannedBits)
	}
	return computeTodoSIMD(todo, &blk.MarkBits, &blk.ScannedBits)
}
