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

func (f *fn) hasMaxSumPrefix(source *wasm.Reader) bool {
	r := *source
	var imm wasm.InstructionImmediate
	load := false
	for ops := 0; ops < 48 && f.maxSumWork < maxSumWorkLimit; ops++ {
		f.maxSumWork++
		op, e := r.Byte()
		if e != nil {
			return false
		}
		if op == 0x1b {
			return load
		}
		switch op {
		case 0x20, 0x21, 0x22, 0x41, 0x6a, 0x47, 0x48, 0x4a, 0x28:
			if op == 0x28 {
				load = true
			}
			if f.classifier.ClassifyInto(&r, op, &imm) != nil {
				return false
			}
		default:
			return false
		}
	}
	return false
}

func (f *fn) emitMaxSumLoop(source *wasm.Reader) {
	if !maxSumLoopEnabled || !f.opt(optDotLoopVector) || f.loopInterruptible() || f.moduleEH || f.localBase != 0 || len(f.customInstructions) != 0 || f.tracksGCFrameRoots() || f.memoryAddr64(0) || f.threadedMemory0 || f.a.Len() > 64<<10 {
		return
	}
	if len(f.intervalLast) != 0 && (!integerMapIntervalsEnabled || !f.intervalControl || f.intervalActive != 0) {
		return
	}
	if !f.hasMaxSumPrefix(source) {
		return
	}
	f.emitMaxSumBody(source)
}

func (f *fn) emitMaxSumBody(source *wasm.Reader) {
	p, ok := f.inspectMaxSumLoop(source)
	if !ok {
		return
	}
	f.stats.peep("max-sum-recognized")
	f.emitMaxSumPlan(&p)
}
