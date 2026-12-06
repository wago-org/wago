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

func decodeBlockType(r *reader) (BlockType, error) {
	b, ok := r.peek()
	if !ok {
		return BlockType{}, &DecodeError{Code: ErrInvalidBlockType, Offset: r.off()}
	}
	if b == 0x40 {
		_, _ = r.byte()
		return BlockType{Kind: BlockVoid}, nil
	}
	if isValTypeLead(b) {
		vt, err := decodeValType(r)
		return BlockType{Kind: BlockVal, Val: vt}, err
	}
	if buildfeatures.MultiValue == 0 {
		return BlockType{}, disabledInstruction("multi-value", r.off())
	}
	x, err := r.s33()
	if err != nil || x < 0 {
		return BlockType{}, &DecodeError{Code: ErrInvalidBlockType, Offset: r.off()}
	}
	return BlockType{Kind: BlockTypeIndex, Type: TypeIdx{Index: uint32(x)}}, nil
}

func isValTypeLead(b byte) bool {
	switch b {
	case 0x7f, 0x7e, 0x7d, 0x7c, 0x7b, 0x63, 0x64, 0x6f, 0x70, 0x6e, 0x6d, 0x6c, 0x6b, 0x6a, 0x69, 0x71, 0x72, 0x73, 0x74:
		return true
	}
	return false
}

// disabledOpcodeFeature checks fixed opcode forms before consuming immediates.
func disabledOpcodeFeature(op byte) string {
	if buildfeatures.SignExtensionOps == 0 && isSignExtensionOpcode(op) {
		return "sign-extension-ops"
	}
	if buildfeatures.ExceptionHandling == 0 && (op == 0x08 || op == 0x0a || op == 0x1f) {
		return "exception-handling"
	}
	if !buildfeatures.ReferenceSignatures && (op == 0x25 || op == 0x26 || op >= 0xd0 && op <= 0xd2) {
		return "reference-types"
	}
	if buildfeatures.TailCall == 0 && (op == 0x12 || op == 0x13 || op == 0x15) {
		return "tail-call"
	}
	if buildfeatures.TypedFunctionReferences == 0 && (op == 0x14 || op == 0x15 || op >= 0xd4 && op <= 0xd6) {
		return "typed-function-references"
	}
	return ""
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

func fixedMemargWidths(addr64 bool) memargWidths {
	return memargWidths{multiMemory: true, fixed64: addr64}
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

func (d opcodeDescription) kind() InstrKind { return InstrKind(d &^ opcodeShapeMask) }

func (d opcodeDescription) shape() opcodeDescription { return d & opcodeShapeMask }

func immediateFreeOpcode(op byte) InstrKind {
	d := opcodeTable[op]
	if d.shape() == 0 {
		return InstrKind(d)
	}
	return InstrInvalid
}
