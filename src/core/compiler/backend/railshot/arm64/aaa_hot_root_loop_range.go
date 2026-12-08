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

// allowSuffix lets the source lookahead stop at the loop's end without first
// decoding the body merely to find that end. Nested control still rejects.
func (f *fn) scanRootLoopRange(body []byte, known uint64, entries *[64]uint32, allowSuffix bool) (local uint8, minimum, maximum uint32) {
	if len(body) > 16<<10 {
		return
	}
	type instruction struct {
		op       byte
		index    uint32
		constant int32
	}
	var recent [8]instruction
	var writes [64]uint16
	count, branches := 0, 0
	r := wasm.ReaderFrom(body)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return
		}
		if !(op == 0x01 || op == 0x1a || op == 0x1b || op == 0x0d || op == 0x0b || op >= 0x20 && op <= 0x22 || op >= 0x28 && op <= 0x3e || op >= 0x41 && op <= 0xc4) {
			return
		}
		in := instruction{op: op}
		switch op {
		case 0x41:
			in.constant, err = r.I32()
		case 0x20, 0x21, 0x22, 0x0d:
			in.index, err = r.U32()
		default:
			err = f.classifier.SkipImmediate(&r, op)
		}
		if err != nil {
			return
		}
		if op == 0x21 || op == 0x22 {
			if int(in.index) >= f.nLocals || in.index >= 64 {
				return
			}
			writes[in.index]++
		}
		if op == 0x0d {
			branches++
		}
		if op == 0x0b && r.HasNext() && !allowSuffix {
			return
		}
		recent[count%len(recent)] = in
		count++
		if op == 0x0b {
			break
		}
	}
	if count < 6 || branches != 1 {
		return
	}
	var tail [8]instruction
	limitForm := count >= len(tail)
	if limitForm {
		for i := range tail {
			tail[i] = recent[(count-len(tail)+i)%len(recent)]
		}
	}
	if limitForm {
		for i, op := range []byte{0x20, 0x41, 0x6a, 0x22, 0x41, 0x47, 0x0d, 0x0b} {
			if tail[i].op != op {
				limitForm = false
				break
			}
		}
	}
	zeroForm := false
	if !limitForm {
		var short [6]instruction
		for i := range short {
			short[i] = recent[(count-6+i)%len(recent)]
		}
		zeroForm = true
		for i, op := range []byte{0x20, 0x41, 0x6a, 0x22, 0x0d, 0x0b} {
			if short[i].op != op {
				zeroForm = false
				break
			}
		}
		if zeroForm {
			tail[0], tail[1], tail[2], tail[3], tail[6], tail[7] = short[0], short[1], short[2], short[3], short[4], short[5]
		}
	}
	if !limitForm && !zeroForm {
		return
	}
	index := tail[0].index
	if index >= 64 || int(index) >= f.nLocals || int(index) < f.nParams || f.localType[index] != mtI32 || known&(uint64(1)<<index) == 0 || tail[3].index != index || writes[index] != 1 || tail[6].index != 0 {
		return
	}
	start := entries[index]
	stride := tail[1].constant
	if stride <= 0 {
		return
	}
	step := uint64(uint32(stride))
	if limitForm {
		limit := uint32(tail[4].constant)
		if start >= limit || uint64(limit-start)%step != 0 {
			return
		}
		return uint8(index + 1), start, limit
	}
	if start == 0 {
		return
	}
	distance := uint64(1<<32) - uint64(start)
	if step > distance || distance%step != 0 {
		return
	}
	return uint8(index + 1), start, uint32(uint64(start) + distance - step)
}
