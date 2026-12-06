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

// Only the first outermost loop is considered, bounding lookahead to one body
// and one prefix scan per function. A declared local never written before this
// entry is still zero. The matched latch proves either a non-wrapping bounded
// progression or one exact final wrap to zero.
// Later source reuse is outside this frame's facts.
func (f *fn) prepareRootLoopRange(r *wasm.Reader) {
	if len(f.ctrl) != 1 || f.ctrl[0].kind != cfFunc || f.inlineDepth != 0 || f.localBase != 0 || f.rootAddressLoopScanned {
		return
	}
	f.rootAddressLoopScanned = true
	if !f.opt(optMemoryMinimumBounds) || f.nLocals <= f.nParams || f.nLocals > 64 || f.moduleEH || len(f.customInstructions) != 0 {
		return
	}
	memory, ok := f.memoryType(0)
	if !ok || memory.Limits.Addr64 || memory.Limits.Min == 0 {
		return
	}
	index := int(f.traceFuncIdx) - f.importedFunctionCount()
	if index < 0 || index >= len(f.m.Code) {
		return
	}
	body := f.m.Code[index].BodyBytes
	if len(body) > 16<<10 || f.wasmPC < f.tracePCBase {
		return
	}
	start := int(f.wasmPC - f.tracePCBase)
	begin := r.Offset()
	if start < 0 || begin < start || begin > len(body) {
		return
	}
	var known uint64
	var entries [64]uint32
	for i := f.nParams; i < f.nLocals; i++ {
		if f.localType[i] == mtI32 {
			known |= uint64(1) << i
		}
	}
	prefix := wasm.ReaderFrom(body)
	depth := 0
	previousConst := false
	var previousValue uint32
	for prefix.Offset() < start {
		op, err := prefix.Byte()
		if err != nil {
			return
		}
		currentConst := false
		var currentValue uint32
		var localIndex uint32
		if op == 0x41 {
			value, e := prefix.I32()
			if e != nil {
				return
			}
			currentConst, currentValue = true, uint32(value)
		} else if op == 0x21 || op == 0x22 {
			localIndex, err = prefix.U32()
		} else {
			err = f.classifier.SkipImmediate(&prefix, op)
		}
		if err != nil {
			return
		}
		if op == 0x21 || op == 0x22 {
			if int(localIndex) >= f.nLocals {
				return
			}
			bit := uint64(1) << localIndex
			if depth == 0 && previousConst && f.localType[localIndex] == mtI32 {
				known |= bit
				entries[localIndex] = previousValue
			} else {
				known &^= bit
			}
		}
		switch op {
		case 0x02, 0x03, 0x04, 0x06, 0x1f:
			depth++
		case 0x0b:
			if depth > 0 {
				depth--
			}
		}
		previousConst, previousValue = currentConst, currentValue
	}
	if prefix.Offset() != start {
		return
	}
	f.rootLoopRangeLocal, f.rootLoopRangeMinimum, f.rootLoopRangeMaximum = f.scanRootLoopRange(body[begin:], known, &entries, true)
	if f.rootLoopRangeLocal != 0 {
		f.stats.peep("root-loop-address-range")
	}
	return
}
