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

func (w *machineWindow) append(op machineOp) {
	if int(w.n) == len(w.ops) {
		w.flush()
	}
	w.ops[w.n] = op
	w.n++
}

func (w *machineWindow) flush() {
	for i := uint8(0); i < w.n; {
		op := w.ops[i]
		if w.swapChain != nil && i+1 < w.n {
			next := w.ops[i+1]
			if op.kind == machineSwap && next.kind == machineSwap && op.src == next.dst && op.dst != next.src {
				w.swapChain(op.dst, op.src, next.src)
				w.rewrites++
				i += 2
				continue
			}
		}
		if op.kind == machineSwap {
			w.swap(op.dst, op.src)
		} else {
			w.move(op.dst, op.src)
		}
		i++
	}
	w.n = 0
}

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

func (f *fn) emitGPParallelMoveWindow(moves []regMove) int {
	return resolveRegMovesWindow(moves,
		func(dst, src Reg) { f.a.MovReg64(dst, src) },
		func(x, y Reg) {
			f.a.MovReg64(X16, x)
			f.a.MovReg64(x, y)
			f.a.MovReg64(y, X16)
		},
		func(a, b, c Reg) {
			f.a.MovReg64(X16, a)
			f.a.MovReg64(a, b)
			f.a.MovReg64(b, c)
			f.a.MovReg64(c, X16)
		})
}

func resolveRegMovesWindow(moves []regMove, emitMove func(dst, src Reg), emitSwap func(a, b Reg), emitSwapChain func(a, b, c Reg)) int {

	// No adjacent swap chain is possible with fewer than three requests. Avoid
	// building and flushing a symbolic window for the common empty/single moves.
	switch len(moves) {
	case 0:
		return 0
	case 1:
		if m := moves[0]; m.dst != m.src {
			emitMove(m.dst, m.src)
		}
		return 0
	case 2:
		resolveRegMoves(moves, emitMove, emitSwap)
		return 0
	}

	w := machineWindow{move: emitMove, swap: emitSwap, swapChain: emitSwapChain}
	resolveRegMoves(moves,
		func(dst, src Reg) { w.append(machineOp{kind: machineMove, dst: dst, src: src}) },
		func(a, b Reg) { w.append(machineOp{kind: machineSwap, dst: a, src: b}) })
	w.flush()
	return w.rewrites
}

// resolveRegMoves emits the moves in a safe order via emitMove (dst = src) and
// emitSwap (exchange). The move set must be a function from dst to src (each
// register written at most once), which holds for ABI argument placement.
//
// The pending graph is held as a fixed src[dst] array plus a `pending` bitmask.
// Besides avoiding a hot-path map allocation, walking destinations by increasing
// register number keeps emitted code independent of Go map iteration order and
// therefore identical between serial and parallel function compilation.
func resolveRegMoves(moves []regMove, emitMove func(dst, src Reg), emitSwap func(a, b Reg)) {
	shared.ResolveRegMoves(len(moves), func(i int) (Reg, Reg) { return moves[i].dst, moves[i].src }, emitMove, emitSwap)
}
