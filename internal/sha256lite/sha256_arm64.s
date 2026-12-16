// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && !tinygo && !wago_cpu_baseline

#include "textflag.h"

// func sha256BlockARM64(h *[8]uint32, p *byte, k *[64]uint32)
//
// Single-block (64-byte) FIPS 180-4 SHA-256 compression using ARMv8 SHA2
// hardware instructions (guaranteed on all Apple Silicon darwin/arm64 CPUs).
// Zero external dependencies (no crypto/internal/fips140).
#define SHA256_ROUND_4(W0, W1, W2, W3) \
	VLD1.P	16(R2), [V16.S4] ; \
	VADD	W0.S4, V16.S4, V16.S4 ; \
	VMOV	V0.B16, V17.B16 ; \
	SHA256H	V16, V1, V0 ; \
	SHA256H2	V16, V17, V1 ; \
	SHA256SU0	W1.S4, W0.S4 ; \
	SHA256SU1	W3.S4, W2.S4, W0.S4

#define SHA256_ROUND_4_LAST(W0) \
	VLD1.P	16(R2), [V16.S4] ; \
	VADD	W0.S4, V16.S4, V16.S4 ; \
	VMOV	V0.B16, V17.B16 ; \
	SHA256H	V16, V1, V0 ; \
	SHA256H2	V16, V17, V1

TEXT ·sha256BlockARM64(SB), NOSPLIT, $0-24
	MOVD	h+0(FP), R0
	MOVD	p+8(FP), R1
	MOVD	k+16(FP), R2

	VLD1	(R0), [V0.S4, V1.S4]     // V0 = {a,b,c,d}, V1 = {e,f,g,h}
	VMOV	V0.B16, V2.B16           // save initial state
	VMOV	V1.B16, V3.B16

	VLD1	(R1), [V4.B16, V5.B16, V6.B16, V7.B16]
	VREV32	V4.B16, V4.B16           // big-endian -> little-endian uint32
	VREV32	V5.B16, V5.B16
	VREV32	V6.B16, V6.B16
	VREV32	V7.B16, V7.B16

	// Rounds 0..47 (12 groups of 4, updating message schedule W0..W3)
	SHA256_ROUND_4(V4, V5, V6, V7)
	SHA256_ROUND_4(V5, V6, V7, V4)
	SHA256_ROUND_4(V6, V7, V4, V5)
	SHA256_ROUND_4(V7, V4, V5, V6)

	SHA256_ROUND_4(V4, V5, V6, V7)
	SHA256_ROUND_4(V5, V6, V7, V4)
	SHA256_ROUND_4(V6, V7, V4, V5)
	SHA256_ROUND_4(V7, V4, V5, V6)

	SHA256_ROUND_4(V4, V5, V6, V7)
	SHA256_ROUND_4(V5, V6, V7, V4)
	SHA256_ROUND_4(V6, V7, V4, V5)
	SHA256_ROUND_4(V7, V4, V5, V6)

	// Rounds 48..63 (final 4 groups of 4, no schedule update needed)
	SHA256_ROUND_4_LAST(V4)
	SHA256_ROUND_4_LAST(V5)
	SHA256_ROUND_4_LAST(V6)
	SHA256_ROUND_4_LAST(V7)

	VADD	V2.S4, V0.S4, V0.S4
	VADD	V3.S4, V1.S4, V1.S4
	VST1	[V0.S4, V1.S4], (R0)
	RET
