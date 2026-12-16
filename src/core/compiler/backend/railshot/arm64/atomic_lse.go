// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

var atomicLSEEnabled = true

func (f *fn) cpuHas(features shared.ARM64Features) bool {
	if f == nil || f.sc == nil {
		return shared.ARM64HostFeatures().Has(features)
	}
	return f.sc.arm64Features.Has(features)
}

func (f *fn) useAtomicLSE() bool {
	return buildfeatures.Threads != 0 && f.opt(optAtomicLSE) && f.cpuHas(shared.ARM64LSE)
}

func (f *fn) atomicRMWLSE(d shared.Atomic, value, old, addr Reg) {
	op := a64.LSEAdd
	src := value
	if d.Operation == shared.AtomicSub || d.Operation == shared.AtomicAnd {
		// Borrowed source registers must survive subtraction/complement. The
		// hardware operation truncates the transformed value to the memory width.
		src = f.allocReg(maskOf(value, old, addr))
		if d.Operation == shared.AtomicSub {
			if d.Size == 8 {
				f.a.Sub64(src, ZR, value)
			} else {
				f.a.Sub32(src, ZR, value)
			}
		} else {
			op = a64.LSEClear
			f.a.MovImm64(src, ^uint64(0))
			if d.Size == 8 {
				f.a.Eor64(src, src, value)
			} else {
				f.a.Eor32(src, src, value)
			}
		}
	} else {
		switch d.Operation {
		case shared.AtomicAdd:
		case shared.AtomicOr:
			op = a64.LSESet
		case shared.AtomicXor:
			op = a64.LSEXor
		case shared.AtomicXchg:
			op = a64.LSESwap
		default:
			panic("arm64: invalid LSE atomic RMW operation")
		}
	}
	f.a.AtomicRMWAL(op, src, old, addr, int(d.Size))
	if src != value {
		f.release(src)
	}
	f.requiresLSE = true
	f.usedARM64Features |= shared.ARM64LSE
}
