// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func (p *floatMapPlan) spend() bool {
	if !p.integer && !p.normalizedInduction {
		return true
	}
	p.work++
	return p.work <= p.workLimit
}

func (f *fn) emitIntegerLoadMap(source *wasm.Reader) {
	if !integerLoadMapEnabled || !f.opt(optDotLoopVector) || f.loopInterruptible() || f.moduleEH || f.localBase != 0 || len(f.customInstructions) != 0 || f.memoryAddr64(0) || f.threadedMemory0 {
		return
	}
	if len(f.intervalLast) != 0 && (!integerMapIntervalsEnabled || !f.intervalControl || f.intervalActive != 0) {
		return
	}
	// Bound failed screens and all admitted planning walks across this function.
	// The large candidate frame is reached only after finding a typed load.
	scan := *source
	for ops := 0; ops < 24 && f.integerLoadMapWork < integerLoadMapWorkLimit; ops++ {
		f.integerLoadMapWork++
		op, e := scan.Byte()
		if e != nil {
			return
		}
		if op == 0x28 {
			f.emitFloatMapBody(source, true)
			return
		}
		switch op {
		case 0x20, 0x21, 0x22:
			if _, e := scan.U32(); e != nil {
				return
			}
		case 0x41:
			if _, e := scan.I32(); e != nil {
				return
			}
		case 0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73:
			// These fixed-width operators have no immediates. Keeping the
			// tiny screen concrete avoids making its copied reader escape
			// through the generic classifier on every rejected loop.
		default:
			return
		}
	}
}
