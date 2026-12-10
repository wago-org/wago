// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64 && !tinygo

#include "textflag.h"

// func computeTodoSIMD(todo, mark, scanned *[64]uint64) uint64
//
// Hybrid SWAR + SSE2 dual-issue kernel: processes 64 bytes (1 cache line) per
// iteration (8 iterations for 512 bytes) with zero data dependency between halves:
//   - Bytes [0..31]:  SSE2 vector pipes (X0..X7; X15 untouched)
//   - Bytes [32..63]: 64-bit integer ALU SWAR pipes (R8..R13, R15, AX, BX; R14 untouched)
// Returns non-zero if any todo bit is set.
TEXT ·computeTodoSIMD(SB), NOSPLIT, $0-32
	MOVQ	todo+0(FP), DI
	MOVQ	mark+8(FP), SI
	MOVQ	scanned+16(FP), DX
	MOVQ	$8, CX          // 8 x 64 bytes = 512 bytes
	PXOR	X6, X6          // SSE2 accumulator 0
	PXOR	X7, X7          // SSE2 accumulator 1
	XORQ	R15, R15        // 64-bit SWAR accumulator (R14 = g, untouched!)

loop:
	// --- SSE2 half: bytes [0..31] ---
	MOVOU	0(SI), X0       // X0 = mark[0..15]
	MOVOU	16(SI), X1      // X1 = mark[16..31]
	MOVOU	0(DX), X2       // X2 = scanned[0..15]
	MOVOU	16(DX), X3      // X3 = scanned[16..31]

	// --- SWAR half (independent): bytes [32..47] ---
	MOVQ	32(SI), R8      // R8  = mark[32..39]
	MOVQ	40(SI), R9      // R9  = mark[40..47]
	MOVQ	32(DX), R10     // R10 = scanned[32..39]
	MOVQ	40(DX), R11     // R11 = scanned[40..47]

	// SSE2: X4 = mark[0..15] &^ scanned[0..15], X5 = mark[16..31] &^ scanned[16..31]
	MOVO	X2, X4
	PANDN	X0, X4
	MOVO	X3, X5
	PANDN	X1, X5
	POR	X0, X2          // X2 = scanned[0..15] | mark[0..15]
	POR	X1, X3          // X3 = scanned[16..31] | mark[16..31]

	// SWAR bytes [32..47]
	MOVQ	R10, R12
	NOTQ	R12
	ANDQ	R8, R12         // R12 = todo[32..39]
	MOVQ	R11, R13
	NOTQ	R13
	ANDQ	R9, R13         // R13 = todo[40..47]
	ORQ	R8, R10         // R10 = scanned[32..39] | mark[32..39]
	ORQ	R9, R11         // R11 = scanned[40..47] | mark[40..47]

	// Store SSE2 + SWAR [32..47]
	MOVOU	X4, 0(DI)
	MOVOU	X5, 16(DI)
	MOVOU	X2, 0(DX)
	MOVOU	X3, 16(DX)
	MOVQ	R12, 32(DI)
	MOVQ	R13, 40(DI)
	MOVQ	R10, 32(DX)
	MOVQ	R11, 40(DX)

	// Accumulate SSE2 + SWAR [32..47]
	POR	X4, X6
	POR	X5, X7
	ORQ	R12, R15
	ORQ	R13, R15

	// --- SWAR half: bytes [48..63] ---
	MOVQ	48(SI), R8      // R8  = mark[48..55]
	MOVQ	56(SI), R9      // R9  = mark[56..63]
	MOVQ	48(DX), R10     // R10 = scanned[48..55]
	MOVQ	56(DX), R11     // R11 = scanned[56..63]

	MOVQ	R10, R12
	NOTQ	R12
	ANDQ	R8, R12         // R12 = todo[48..55]
	MOVQ	R11, R13
	NOTQ	R13
	ANDQ	R9, R13         // R13 = todo[56..63]
	ORQ	R8, R10
	ORQ	R9, R11

	MOVQ	R12, 48(DI)
	MOVQ	R13, 56(DI)
	MOVQ	R10, 48(DX)
	MOVQ	R11, 56(DX)
	ORQ	R12, R15
	ORQ	R13, R15

	ADDQ	$64, DI
	ADDQ	$64, SI
	ADDQ	$64, DX
	DECQ	CX
	JNZ	loop

	// Combine SSE2 accumulators (X6 | X7) + SWAR accumulator (R15)
	POR	X7, X6
	MOVQ	X6, AX
	PSRLDQ	$8, X6
	MOVQ	X6, BX
	ORQ	BX, AX
	ORQ	R15, AX
	MOVQ	AX, ret+24(FP)
	RET

// func hybridHasMinorDirtyCards(ptr *byte, n int) uint64
//
// Hybrid SWAR + SSE2 card scanner: inspects 64 cards (1 full block = 1 cache
// line) per iteration across both SSE2 (bytes 0..31) and 64-bit integer ALU
// (bytes 32..63), returning non-zero if any card has bit 0 (CardMinorDirty) set.
// Caller guarantees n >= 64 and handles any tail < 64 in SWAR.
TEXT ·hybridHasMinorDirtyCards(SB), NOSPLIT, $0-24
	MOVQ	ptr+0(FP), SI
	MOVQ	n+8(FP), CX
	SHRQ	$6, CX          // chunks of 64 bytes
	XORQ	AX, AX
	TESTQ	CX, CX
	JZ	done_minor
	PXOR	X2, X2          // SSE2 OR accumulator
	XORQ	R12, R12        // SWAR OR accumulator

loop_minor:
	MOVOU	0(SI), X0       // SSE2: bytes 0..15
	MOVOU	16(SI), X1      // SSE2: bytes 16..31
	MOVQ	32(SI), R8      // SWAR: bytes 32..39
	MOVQ	40(SI), R9      // SWAR: bytes 40..47
	MOVQ	48(SI), R10     // SWAR: bytes 48..55
	MOVQ	56(SI), R11     // SWAR: bytes 56..63
	POR	X1, X0
	ORQ	R9, R8
	ORQ	R11, R10
	POR	X0, X2
	ORQ	R10, R8
	ORQ	R8, R12
	ADDQ	$64, SI
	DECQ	CX
	JNZ	loop_minor

	MOVQ	X2, AX
	PSRLDQ	$8, X2
	MOVQ	X2, BX
	ORQ	BX, AX
	ORQ	R12, AX
	MOVQ	$0x0101010101010101, DX
	ANDQ	DX, AX

done_minor:
	MOVQ	AX, ret+16(FP)
	RET

// func hybridClearCycleDirtyCards(ptr *byte, n int)
//
// Hybrid SWAR + SSE2 card clearer: clears bit 1 (CardCycleDirty = 0x02) across
// 64 cards per iteration using SSE2 (bytes 0..31) and 64-bit SWAR (bytes 32..63).
TEXT ·hybridClearCycleDirtyCards(SB), NOSPLIT, $0-16
	MOVQ	ptr+0(FP), SI
	MOVQ	n+8(FP), CX
	SHRQ	$6, CX
	TESTQ	CX, CX
	JZ	done_clear
	MOVQ	$0xfdfdfdfdfdfdfdfd, R12 // ~0x02 repeated 8x
	MOVQ	R12, X2
	PUNPCKLQDQ X2, X2                // X2 = ~0x02 repeated 16x

loop_clear:
	MOVOU	0(SI), X0
	MOVOU	16(SI), X1
	MOVQ	32(SI), R8
	MOVQ	40(SI), R9
	MOVQ	48(SI), R10
	MOVQ	56(SI), R11
	PAND	X2, X0
	PAND	X2, X1
	ANDQ	R12, R8
	ANDQ	R12, R9
	ANDQ	R12, R10
	ANDQ	R12, R11
	MOVOU	X0, 0(SI)
	MOVOU	X1, 16(SI)
	MOVQ	R8, 32(SI)
	MOVQ	R9, 40(SI)
	MOVQ	R10, 48(SI)
	MOVQ	R11, 56(SI)
	ADDQ	$64, SI
	DECQ	CX
	JNZ	loop_clear

done_clear:
	RET
