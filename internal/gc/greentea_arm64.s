// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !tinygo

#include "textflag.h"

// func computeTodoSIMD(todo, mark, scanned *[64]uint64) uint64
//
// Hybrid SWAR + NEON dual-issue kernel: processes 64 bytes per iteration (8
// iterations for 512 bytes) with zero data dependency between halves:
//   - Bytes [0..31]:  NEON vector pipes (V0..V7)
//   - Bytes [32..63]: 64-bit integer ALU SWAR pipes (R4..R16)
// Returns non-zero if any todo bit is set.
TEXT ·computeTodoSIMD(SB), NOSPLIT, $0-32
	MOVD	todo+0(FP), R0
	MOVD	mark+8(FP), R1
	MOVD	scanned+16(FP), R2
	MOVD	$8, R3                 // 8 x 64 bytes = 512 bytes
	VEOR	V6.B16, V6.B16, V6.B16 // NEON accumulator 0
	VEOR	V7.B16, V7.B16, V7.B16 // NEON accumulator 1
	MOVD	ZR, R16                // 64-bit SWAR accumulator

loop:
	// --- NEON half: bytes [0..31] ---
	VLD1	(R1), [V0.B16, V1.B16]   // V0,V1 = mark[0..31]
	VLD1	(R2), [V2.B16, V3.B16]   // V2,V3 = scanned[0..31]
	// --- SWAR ALU half (independent): bytes [32..63] ---
	LDP	32(R1), (R4, R5)         // R4,R5 = mark[32..47]
	LDP	48(R1), (R6, R7)         // R6,R7 = mark[48..63]
	LDP	32(R2), (R8, R9)         // R8,R9 = scanned[32..47]
	LDP	48(R2), (R10, R11)       // R10,R11 = scanned[48..63]

	// NEON: V4 = V0 &^ V2, V5 = V1 &^ V3
	// ARM64 BIC Vd.16B, Vn.16B, Vm.16B = 0x4E601C00 | (Rm<<16) | (Rn<<5) | Rd
	// V4 = BIC(V0, V2): Rm=2, Rn=0, Rd=4 => 0x4E621C04
	// V5 = BIC(V1, V3): Rm=3, Rn=1, Rd=5 => 0x4E631C25
	WORD	$0x4E621C04
	WORD	$0x4E631C25
	// SWAR: R12..R15 = mark &^ scanned (interleaved on integer ALU pipes)
	BIC	R8, R4, R12
	BIC	R9, R5, R13
	BIC	R10, R6, R14
	BIC	R11, R7, R15

	// NEON: scanned |= mark
	VORR	V2.B16, V0.B16, V2.B16
	VORR	V3.B16, V1.B16, V3.B16
	// SWAR: scanned |= mark
	ORR	R4, R8, R8
	ORR	R5, R9, R9
	ORR	R6, R10, R10
	ORR	R7, R11, R11

	// Store todo & updated scanned (NEON + SWAR)
	VST1	[V4.B16, V5.B16], (R0)
	VST1	[V2.B16, V3.B16], (R2)
	STP	(R12, R13), 32(R0)
	STP	(R14, R15), 48(R0)
	STP	(R8, R9), 32(R2)
	STP	(R10, R11), 48(R2)

	// Accumulate non-zero check (NEON + SWAR)
	VORR	V6.B16, V4.B16, V6.B16
	VORR	V7.B16, V5.B16, V7.B16
	ORR	R12, R13, R12
	ORR	R14, R15, R14
	ORR	R12, R14, R12
	ORR	R12, R16, R16

	ADD	$64, R0, R0
	ADD	$64, R1, R1
	ADD	$64, R2, R2
	SUBS	$1, R3, R3
	BNE	loop

	// Combine NEON accumulators (V6 | V7) with SWAR accumulator (R16)
	VORR	V6.B16, V7.B16, V6.B16
	VMOV	V6.D[0], R4
	VMOV	V6.D[1], R5
	ORR	R5, R4, R4
	ORR	R16, R4, R4
	MOVD	R4, ret+24(FP)
	RET

// func hybridHasMinorDirtyCards(ptr *byte, n int) uint64
//
// Hybrid SWAR + NEON card scanner: inspects 64 cards (1 full block = 1 cache
// line) per iteration across both NEON (bytes 0..31) and 64-bit integer ALU
// (bytes 32..63), returning non-zero if any card has bit 0 (CardMinorDirty) set.
// Caller guarantees n >= 64 and handles any tail < 64 in SWAR.
TEXT ·hybridHasMinorDirtyCards(SB), NOSPLIT, $0-24
	MOVD	ptr+0(FP), R0
	MOVD	n+8(FP), R1
	LSR	$6, R1, R1             // chunks of 64 bytes
	VEOR	V2.B16, V2.B16, V2.B16 // NEON OR accumulator
	MOVD	ZR, R8                 // SWAR OR accumulator

loop_minor:
	VLD1	(R0), [V0.B16, V1.B16] // NEON: bytes 0..31
	LDP	32(R0), (R4, R5)       // SWAR: bytes 32..47
	LDP	48(R0), (R6, R7)       // SWAR: bytes 48..63
	VORR	V0.B16, V1.B16, V0.B16
	ORR	R4, R5, R4
	ORR	R6, R7, R6
	VORR	V2.B16, V0.B16, V2.B16
	ORR	R4, R6, R4
	ORR	R4, R8, R8
	ADD	$64, R0, R0
	SUBS	$1, R1, R1
	BNE	loop_minor

	VMOV	V2.D[0], R4
	VMOV	V2.D[1], R5
	ORR	R5, R4, R4
	ORR	R8, R4, R4
	MOVD	$0x0101010101010101, R5
	AND	R5, R4, R4
	MOVD	R4, ret+16(FP)
	RET

// func hybridClearCycleDirtyCards(ptr *byte, n int)
//
// Hybrid SWAR + NEON card clearer: clears bit 1 (CardCycleDirty = 0x02) across
// 64 cards per iteration using NEON (bytes 0..31) and 64-bit SWAR (bytes 32..63).
TEXT ·hybridClearCycleDirtyCards(SB), NOSPLIT, $0-16
	MOVD	ptr+0(FP), R0
	MOVD	n+8(FP), R1
	LSR	$6, R1, R1
	MOVD	$0x0202020202020202, R9
	VDUP	R9, V3.D2              // V3 = all-0x02 mask for NEON BIC

loop_clear:
	VLD1	(R0), [V0.B16, V1.B16]
	LDP	32(R0), (R4, R5)
	LDP	48(R0), (R6, R7)
	// V0 = V0 &^ V3 (Rm=3, Rn=0, Rd=0 => 0x4E631C00)
	// V1 = V1 &^ V3 (Rm=3, Rn=1, Rd=1 => 0x4E631C21)
	WORD	$0x4E631C00
	WORD	$0x4E631C21
	BIC	R9, R4, R4
	BIC	R9, R5, R5
	BIC	R9, R6, R6
	BIC	R9, R7, R7
	VST1	[V0.B16, V1.B16], (R0)
	STP	(R4, R5), 32(R0)
	STP	(R6, R7), 48(R0)
	ADD	$64, R0, R0
	SUBS	$1, R1, R1
	BNE	loop_clear
	RET
