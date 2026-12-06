// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

// Emit the common empty and single-move cases before constructing callbacks.
// The resolver can keep its full window for cycles and longer sequences.
func (f *fn) emitGPParallelMoves(moves []regMove) int {
	if len(moves) <= 1 {
		if len(moves) == 1 && moves[0].dst != moves[0].src {
			f.a.MovReg64(moves[0].dst, moves[0].src)
		}
		return 0
	}
	return f.emitGPParallelMoveWindow(moves)
}
