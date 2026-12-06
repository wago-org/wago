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

// skipExprOp skips exactly one already-prefixed instruction from r and returns
// its structural kind. It is allocation-free for vector immediates such as
// br_table labels and try_table catches.
func skipExprOp(r *reader) (directOpKind, error) {
	op, err := r.byte()
	if err != nil {
		return directInstr, err
	}
	return skipExprOpAfterOpcode(r, op)
}

func skipExprOpAfterOpcode(r *reader, op byte) (directOpKind, error) {
	var scratch InstructionImmediate
	return classifyExprOpAfterOpcode(r, op, &scratch)
}

// classifyExprOpAfterOpcode consumes op's immediates from r and writes the opcode
// metadata into *imm, returning the structural kind. It writes through a pointer
// to avoid copying the InstructionImmediate on this compile hot path. imm must be
// zero-valued on entry; error paths leave it unchanged (i.e. zero).
func classifyExprOpAfterOpcode(r *reader, op byte, imm *InstructionImmediate) (directOpKind, error) {
	return classifyExprOpAfterOpcodeWithMemarg64(r, op, imm, false)
}

func classifyExprOpAfterOpcodeWithMemarg64(r *reader, op byte, imm *InstructionImmediate, memarg64 bool) (directOpKind, error) {
	return classifyExprOpAfterOpcodeWithFeatures(r, op, imm, memarg64, false)
}

func classifyExprOpAfterOpcodeWithFeatures(r *reader, op byte, imm *InstructionImmediate, memarg64, multiMemory bool) (directOpKind, error) {
	return classifyExprOpAfterOpcodeWithWidths(r, op, imm, fixedMemargWidths(memarg64), multiMemory)
}

func classifyExprOpAfterOpcodeWithWidths(r *reader, op byte, imm *InstructionImmediate, widths memargWidths, multiMemory bool) (directOpKind, error) {
	if feature := disabledOpcodeFeature(op); feature != "" {
		return directInstr, disabledInstruction(feature, r.off()-1)
	}
	widths.multiMemory = multiMemory
	if spec := opcodeTable[op]; spec != 0 {
		kind := spec.kind()
		var index, second uint32
		var err error
		switch spec.shape() {
		case oneIndexOpcode:
			index, err = r.u32()
		case twoIndexOpcode:
			index, err = r.u32()
			if err != nil {
				return directInstr, err
			}
			second, err = r.u32()
		}
		imm.Kind, imm.Index, imm.Index2 = kind, index, second
		return directInstr, err
	}
	switch op {
	case 0x02, 0x03, 0x04:
		if _, err := decodeBlockType(r); err != nil {
			return directInstr, err
		}
		switch op {
		case 0x02:
			imm.Kind = InstrBlock
			return directBlock, nil
		case 0x03:
			imm.Kind = InstrLoop
			return directLoop, nil
		default:
			imm.Kind = InstrIf
			return directIf, nil
		}
	case 0x05:
		return directElse, nil
	case 0x0b:
		return directEnd, nil
	case 0x0e:
		n, err := r.u32()
		if err != nil {
			return directInstr, err
		}
		for i := uint32(0); i < n; i++ {
			if _, err := r.u32(); err != nil {
				return directInstr, err
			}
		}
		idx, err := r.u32()
		imm.Kind, imm.Index = InstrBrTable, idx
		return directInstr, err
	case 0x1c:
		imm.Kind = InstrSelect
		return directInstr, skipResultTypeBytes(r)
	case 0x1f:
		if _, err := decodeBlockType(r); err != nil {
			return directInstr, err
		}
		if err := skipCatchVecBytes(r); err != nil {
			return directInstr, err
		}
		imm.Kind = InstrTryTable
		return directTryTable, nil
	case 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e:
		imm.Kind, imm.TouchesMemory = memOpcodeKind[op], true
		return directInstr, classifyMemArgBytes(r, imm, widths)
	case 0x3f, 0x40:
		idx, err := readMemoryIndex(r, multiMemory)
		if err != nil {
			return directInstr, err
		}
		imm.Kind, imm.Index, imm.TouchesMemory = InstrMemorySize, idx, true
		if op == 0x40 {
			imm.Kind = InstrMemoryGrow
		}
		return directInstr, nil
	case 0x41:
		_, err := r.i32()
		imm.Kind = InstrI32Const
		return directInstr, err
	case 0x42:
		_, err := r.i64()
		imm.Kind = InstrI64Const
		return directInstr, err
	case 0x43:
		_, err := r.bytes(4)
		imm.Kind = InstrF32Const
		return directInstr, err
	case 0x44:
		_, err := r.bytes(8)
		imm.Kind = InstrF64Const
		return directInstr, err
	case 0xd0:
		imm.Kind = InstrRefNull
		return directInstr, skipRefHeapTypeBytes(r)
	case 0xd3:
		if buildfeatures.GC == 0 {
			return directInstr, disabledInstruction("gc", r.off()-1)
		}
		imm.Kind = InstrRefEq
		return directInstr, nil
	case 0xd4:
		if buildfeatures.TypedFunctionReferences == 0 {
			return directInstr, disabledInstruction("typed-function-references", r.off()-1)
		}
		imm.Kind = InstrRefAsNonNull
		return directInstr, nil
	case 0xd5, 0xd6:
		if buildfeatures.TypedFunctionReferences == 0 {
			return directInstr, disabledInstruction("typed-function-references", r.off()-1)
		}
		idx, err := r.u32()
		imm.Kind, imm.Index = InstrBrOnNull, idx
		if op == 0xd6 {
			imm.Kind = InstrBrOnNonNull
		}
		return directInstr, err
	case 0xfb:
		if buildfeatures.GC == 0 {
			return directInstr, disabledInstruction("gc", r.off()-1)
		}
		return directInstr, classifyFBBytes(r, imm)
	case 0xfc:
		return directInstr, classifyFCBytes(r, imm, multiMemory)
	case 0xfd:
		if buildfeatures.SIMD == 0 {
			return directInstr, disabledInstruction("simd", r.off()-1)
		}
		return directInstr, classifyFDBytes(r, imm, widths)
	case 0xfe:
		if buildfeatures.Threads == 0 {
			return directInstr, disabledInstruction("threads", r.off()-1)
		}
		return directInstr, classifyFEBytes(r, imm, widths)
	default:
		return directInstr, invalidInstructionError(op, r.off()-1)
	}
}

func classifyMemArgBytes(r *reader, imm *InstructionImmediate, widths memargWidths) error {
	n, err := r.u32()
	if err != nil {
		return err
	}
	memoryIndex := uint32(0)
	switch {
	case n < 64:
		imm.MemAlign = n
	case n < 128:
		if buildfeatures.MultiMemory == 0 || !widths.multiMemory {
			return &DecodeError{Code: ErrInvalidInstruction, Offset: r.off()}
		}
		imm.MemAlign = n - 64
		memoryIndex, err = r.u32()
		if err != nil {
			return err
		}
		imm.HasMemIndex = true
		imm.MemIndex = memoryIndex
	default:
		return &DecodeError{Code: ErrInvalidInstruction, Offset: r.off()}
	}
	if widths.offset64(memoryIndex) {
		imm.MemOffset, err = r.u64()
		return err
	}
	offset, err := r.u32()
	imm.MemOffset = uint64(offset)
	return err
}

func classifyFCBytes(r *reader, imm *InstructionImmediate, multiMemory bool) error {
	sub, err := readFCSubopcode(r)
	imm.Prefix, imm.Subopcode = 0xfc, sub
	if err != nil {
		return err
	}
	if k, ok := lookupFCNoImmediate(sub); ok {
		imm.Kind = k
		return nil
	}
	switch sub {
	case 8, 10, 12, 14:
		if buildfeatures.BulkMemoryOperations == 0 {
			break
		}
		imm.Kind = fcIndexedKind(sub)
		if sub == 10 {
			imm.Index, err = readMemoryIndex(r, multiMemory)
		} else {
			imm.Index, err = r.u32()
		}
		if err != nil {
			return err
		}
		if sub == 8 || sub == 10 {
			imm.Index2, err = readMemoryIndex(r, multiMemory)
		} else {
			imm.Index2, err = r.u32()
		}
		imm.TouchesMemory = sub == 8 || sub == 10
		imm.UsesBulkMemory = sub == 10
		return err
	case 9, 13, 15, 16, 17:
		if buildfeatures.BulkMemoryOperations|buildfeatures.ReferenceTypes == 0 {
			break
		}
		imm.Kind = fcIndexedKind(sub)
		imm.Index, err = r.u32()
		return err
	case 11:
		if buildfeatures.BulkMemoryOperations == 0 {
			break
		}
		imm.Kind = InstrMemoryFill
		imm.Index, err = readMemoryIndex(r, multiMemory)
		imm.TouchesMemory = true
		imm.UsesBulkMemory = true
		return err
	}
	return &DecodeError{Code: ErrInvalidInstruction, Offset: r.off()}
}

func fcIndexedKind(sub uint32) InstrKind {
	switch sub {
	case 8:
		return InstrMemoryInit
	case 9:
		return InstrDataDrop
	case 10:
		return InstrMemoryCopy
	case 12:
		return InstrTableInit
	case 13:
		return InstrElemDrop
	case 14:
		return InstrTableCopy
	case 15:
		return InstrTableGrow
	case 16:
		return InstrTableSize
	case 17:
		return InstrTableFill
	default:
		return InstrInvalid
	}
}
