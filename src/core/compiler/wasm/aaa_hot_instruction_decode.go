// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"github.com/wago-org/wago/internal/buildfeatures"
)

func isValTypeLead(b byte) bool {
	switch b {
	case 0x7f, 0x7e, 0x7d, 0x7c, 0x7b, 0x63, 0x64, 0x68, 0x6f, 0x70, 0x6e, 0x6d, 0x6c, 0x6b, 0x6a, 0x69, 0x71, 0x72, 0x73, 0x74, 0x75:
		return true
	}
	return false
}

func indexInst(r *reader, k InstrKind) (Instruction, error) {
	x, err := r.u32()
	return Instruction{Kind: k, Index: x}, err
}

func twoIndexInst(r *reader, k InstrKind) (Instruction, error) {
	a, err := r.u32()
	if err != nil {
		return Instruction{}, err
	}
	b, err := r.u32()
	return Instruction{Kind: k, Index: a, Index2: b}, err
}

func decodeMemorySizeGrow(r *reader, opcode byte, multiMemory bool) (Instruction, error) {
	kind := InstrMemorySize
	if opcode == 0x40 {
		kind = InstrMemoryGrow
	}
	if buildfeatures.MultiMemory != 0 && multiMemory {
		return indexInst(r, kind)
	}
	if err := readReservedZeroByte(r); err != nil {
		return Instruction{}, err
	}
	return Instruction{Kind: kind}, nil
}

func decodeMemArgWithWidths(r *reader, widths memargWidths) (MemArg, error) {
	n, err := r.u32()
	if err != nil {
		return MemArg{}, err
	}
	ma := MemArg{}
	if n >= 64 && n < 128 {
		if buildfeatures.MultiMemory == 0 || !widths.multiMemory {
			return MemArg{}, &DecodeError{Code: ErrInvalidInstruction, Offset: r.off()}
		}
		ma.Align = n - 64
		mi, err := r.u32()
		if err != nil {
			return ma, err
		}
		m := MemIdx(mi)
		ma.Mem = &m
	} else if n < 64 {
		ma.Align = n
	} else {
		return ma, &DecodeError{Code: ErrInvalidInstruction, Offset: r.off()}
	}
	memoryIndex := uint32(0)
	if ma.Mem != nil {
		memoryIndex = uint32(*ma.Mem)
	}
	if widths.offset64(memoryIndex) {
		off, err := r.u64()
		ma.Offset = off
		return ma, err
	}
	off, err := r.u32()
	ma.Offset = uint64(off)
	return ma, err
}
