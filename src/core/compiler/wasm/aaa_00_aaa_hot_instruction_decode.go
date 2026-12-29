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
	if buildfeatures.StackSwitching == 0 && op >= 0xe0 && op <= 0xe6 {
		return "stack-switching"
	}
	return ""
}

func fixedMemargWidths(addr64 bool) memargWidths {
	return memargWidths{multiMemory: true, fixed64: addr64}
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
